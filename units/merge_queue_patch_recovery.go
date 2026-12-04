package units

import (
	"context"
	"fmt"
	"time"

	"github.com/evergreen-ci/evergreen"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/githubapp"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/utility"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/amboy"
	"github.com/mongodb/amboy/job"
	"github.com/mongodb/amboy/registry"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
)

const (
	mergeQueuePatchRecoveryJobName = "merge-queue-patch-recovery"
	minimumStuckTime               = 5 * time.Minute
	// pendingIntentMaxAge is how long an unprocessed merge intent is treated as
	// in flight regardless of its processor job. After that, it's only in flight
	// if its processor job is still in the queue and not completed; otherwise
	// the job was lost (e.g. never enqueued or crashed) and the intent would
	// block recovery indefinitely.
	pendingIntentMaxAge = 30 * time.Minute
	// unprocessedIntentLookback bounds how far back to look for unprocessed
	// merge intents. It matches GitHub's maximum merge queue status check
	// timeout, after which the merge group is removed from the queue anyway.
	unprocessedIntentLookback = 6 * time.Hour
)

func init() {
	registry.AddJobType(mergeQueuePatchRecoveryJobName, NewMergeQueuePatchRecoveryJob)
}

type mergeQueuePatchRecoveryJob struct {
	job.Base `bson:"job_base" json:"job_base" yaml:"job_base"`
	env      evergreen.Environment
}

// NewMergeQueuePatchRecoveryJob returns a job that checks every project with the
// GitHub merge queue enabled for merge groups GitHub has staged but that have no
// Evergreen patch. It only runs if the GitHub recovery app is configured, and
// skips projects whose repo doesn't have it installed.
func NewMergeQueuePatchRecoveryJob() amboy.Job {
	j := &mergeQueuePatchRecoveryJob{
		Base: job.Base{
			JobType: amboy.JobType{
				Name:    mergeQueuePatchRecoveryJobName,
				Version: 0,
			},
		},
	}
	j.SetID(fmt.Sprintf("%s.%s", mergeQueuePatchRecoveryJobName, utility.RoundPartOfHour(5).Format(TSFormat)))
	const maxAttempts = 3
	const maxTime = 2 * time.Minute
	j.SetScopes([]string{mergeQueuePatchRecoveryJobName})
	j.SetEnqueueAllScopes(true)
	j.SetTimeInfo(amboy.JobTimeInfo{MaxTime: maxTime})
	j.UpdateRetryInfo(amboy.JobRetryOptions{
		Retryable:   utility.TruePtr(),
		MaxAttempts: utility.ToIntPtr(maxAttempts),
	})
	return j
}

func (j *mergeQueuePatchRecoveryJob) Run(ctx context.Context) {
	defer j.MarkComplete()
	if j.env == nil {
		j.env = evergreen.GetEnvironment()
	}

	recoveryAppAuth, err := getGitHubRecoveryAppAuth(ctx)
	if err != nil {
		j.AddRetryableError(err)
		return
	}
	if recoveryAppAuth == nil {
		grip.Info(ctx, message.Fields{
			"message": "GitHub recovery app is not configured, skipping merge queue patch recovery",
			"job_id":  j.ID(),
		})
		return
	}

	projectRefs, err := model.FindProjectRefsWithMergeQueueEnabled(ctx)
	if err != nil {
		j.AddRetryableError(errors.Wrap(err, "finding projects with merge queue enabled"))
		return
	}

	// A merge group whose intent has been received but not yet processed into
	// a patch already has a pending intent. Treat the head SHAs of intents that
	// are still in flight as covered so we never create a second patch for the
	// same merge group.
	now := time.Now()
	unprocessedIntents, err := patch.FindUnprocessedGithubMergeIntents(ctx, now.Add(-unprocessedIntentLookback))
	if err != nil {
		j.AddRetryableError(errors.Wrap(err, "finding unprocessed merge queue intents"))
		return
	}
	pending := map[string]bool{}
	for _, intent := range unprocessedIntents {
		if isMergeIntentInFlight(ctx, j.env.RemoteQueue(), intent, now) {
			pending[intent.HeadSHA] = true
		}
	}

	for i := range projectRefs {
		projectRef := &projectRefs[i]
		if isRecoveryAppKnownNotInstalled(ctx, recoveryAppAuth, projectRef.Owner, projectRef.Repo) {
			continue
		}
		if err := j.recoverProject(ctx, recoveryAppAuth, projectRef, pending); err != nil {
			if handleRecoveryAppNotInstalled(ctx, recoveryAppAuth, projectRef.Owner, projectRef.Repo, err) {
				continue
			}
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"message":    "recovering missing merge queue patches for project",
				"project_id": projectRef.Id,
				"job_id":     j.ID(),
			}))
			j.AddRetryableError(err)
		}
	}
}

// isMergeIntentInFlight returns whether an unprocessed merge intent may still be
// processed into a patch, either because it's recent or because its processor
// job is still waiting or running in the queue.
func isMergeIntentInFlight(ctx context.Context, q amboy.Queue, intent patch.UnprocessedMergeIntent, now time.Time) bool {
	if now.Sub(intent.CreatedAt) < pendingIntentMaxAge {
		return true
	}
	processor, ok := q.Get(ctx, patchIntentProcessorJobID(patch.GithubMergeIntentType, intent.ID))
	return ok && !processor.Status().Completed
}

// recoverProject creates a patch for the merge group at the front of the project's GitHub merge
// queue (queue position 1) if it has neither an active patch nor a pending intent.
func (j *mergeQueuePatchRecoveryJob) recoverProject(ctx context.Context, recoveryAppAuth *githubapp.GithubAppAuth, projectRef *model.ProjectRef, pending map[string]bool) error {
	frontRef, frontSHA, ok, err := thirdparty.GetMergeQueueFrontEntry(ctx, projectRef.Owner, projectRef.Repo, projectRef.Branch, recoveryAppAuth)
	if err != nil {
		return errors.Wrap(err, "getting merge queue front entry")
	}
	if !ok || pending[frontSHA] {
		return nil
	}

	// We use the patch intent job's timeout as the grace period because once it has passed, the job that
	// inserted the patch has been cancelled, so an older unfinalized patch is a leftover and shouldn't block a new one.
	existingPatchID, err := patch.FindDuplicateMergeQueuePatchID(ctx, projectRef.Id, projectRef.Owner, projectRef.Repo, frontSHA, "", maxPatchIntentJobTime)
	if err != nil {
		return errors.Wrap(err, "checking for an existing merge queue patch")
	}
	if existingPatchID != "" {
		return nil
	}

	if err := j.recoverMergeGroup(ctx, recoveryAppAuth, projectRef, frontRef, frontSHA); err != nil {
		return errors.Wrapf(err, "recovering merge group with head SHA '%s'", frontSHA)
	}
	return nil
}

// recoverMergeGroup creates a patch for a staged merge group that has no
// Evergreen patch.
func (j *mergeQueuePatchRecoveryJob) recoverMergeGroup(ctx context.Context, recoveryAppAuth *githubapp.GithubAppAuth, projectRef *model.ProjectRef, headRef, headSHA string) error {
	headCommit, err := thirdparty.GetCommitEvent(ctx, projectRef.Owner, projectRef.Repo, headSHA, recoveryAppAuth)
	if err != nil {
		return errors.Wrap(err, "getting merge group head commit")
	}

	stagedAt := mergeGroupStagedAt(headCommit)
	// Only recover a patch if the queue doesn't have patch since the last recover job.
	if !stagedAt.IsZero() && time.Since(stagedAt) < minimumStuckTime {
		return nil
	}

	baseSHA := firstParentSHA(headCommit)
	if baseSHA == "" {
		return errors.Errorf("merge group head commit '%s' has no parent to use as the base SHA", headSHA)
	}

	event := newMergeGroupEvent(projectRef.Owner, projectRef.Repo, headRef, headSHA, baseSHA, headCommit)
	msgID := fmt.Sprintf("%s-%s-%s", mergeQueuePatchRecoveryJobName, headSHA, mgobson.NewObjectId().Hex())
	intent, err := patch.NewGithubMergeIntent(ctx, msgID, patch.AutomatedCaller, event)
	if err != nil {
		return errors.Wrap(err, "creating merge intent")
	}
	if err := intent.Insert(ctx); err != nil {
		return errors.Wrap(err, "inserting merge intent")
	}
	processor := NewGitHubPatchIntentProcessor(j.env, mgobson.NewObjectId(), intent, projectRef.Id)
	if err := j.env.RemoteQueue().Put(ctx, processor); err != nil {
		return errors.Wrap(err, "enqueueing merge queue patch intent processor")
	}

	grip.Info(ctx, message.Fields{
		"message":    "created missing merge queue patch",
		"project_id": projectRef.Id,
		"head_ref":   headRef,
		"head_sha":   headSHA,
		"job_id":     j.ID(),
	})
	return nil
}

// mergeGroupStagedAt returns when GitHub created the merge group's commit, which
// approximates when the merge group entered the queue. It prefers the committer
// date (set by GitHub when it forms the group) and falls back to the author date.
func mergeGroupStagedAt(commit *github.RepositoryCommit) time.Time {
	if commit == nil || commit.Commit == nil {
		return time.Time{}
	}
	if committer := commit.Commit.GetCommitter(); committer != nil && !committer.GetDate().Time.IsZero() {
		return committer.GetDate().Time
	}
	return commit.Commit.GetAuthor().GetDate().Time
}

// firstParentSHA returns the SHA of the merge group commit's first parent, which
// is the base commit the merge group was built on.
func firstParentSHA(commit *github.RepositoryCommit) string {
	if commit == nil || len(commit.Parents) == 0 {
		return ""
	}
	return commit.Parents[0].GetSHA()
}

// newMergeGroupEvent builds the GitHub merge_group event that the patch-creation
// path expects, from data reconstructed via the GitHub API rather than a webhook.
func newMergeGroupEvent(owner, repo, headRef, headSHA, baseSHA string, headCommit *github.RepositoryCommit) *github.MergeGroupEvent {
	mergeGroup := &github.MergeGroup{
		HeadRef: github.Ptr(headRef),
		HeadSHA: github.Ptr(headSHA),
		BaseSHA: github.Ptr(baseSHA),
	}
	if headCommit != nil {
		mergeGroup.HeadCommit = headCommit.Commit
	}
	return &github.MergeGroupEvent{
		Org:        &github.Organization{Login: github.Ptr(owner)},
		Repo:       &github.Repository{Name: github.Ptr(repo)},
		MergeGroup: mergeGroup,
	}
}

// PopulateMergeQueuePatchRecoveryJobs enqueues the merge queue patch recovery
// job. It is gated behind a service flag so it can be turned off without a deploy.
func PopulateMergeQueuePatchRecoveryJobs() amboy.QueueOperation {
	return func(ctx context.Context, queue amboy.Queue) error {
		flags, err := evergreen.GetServiceFlags(ctx)
		if err != nil {
			return errors.Wrap(err, "getting service flags")
		}
		if !flags.MergeQueueRecoveryEnabled {
			return nil
		}
		return queue.Put(ctx, NewMergeQueuePatchRecoveryJob())
	}
}
