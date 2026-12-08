package units

import (
	"context"
	"fmt"
	"slices"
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
	// pendingIntentMaxAge is how long an unprocessed intent is treated as in
	// flight regardless of its processor job. After that, it's only in flight
	// if its processor job is still in the queue and not completed; otherwise
	// the job was lost (e.g. never enqueued or crashed) and the intent would
	// block recovery indefinitely.
	pendingIntentMaxAge = 30 * time.Minute
	// unprocessedIntentLookback bounds how far back to look for unprocessed
	// merge intents. It matches GitHub's maximum merge queue status check
	// timeout, after which the merge group is removed from the queue anyway.
	unprocessedIntentLookback = 6 * time.Hour
	// minQueueAge is how long ago a merge queue patch must have been created before the job treats its merge group
	// as missing from GitHub's merge queue.
	minQueueAge = 10 * time.Minute
	// missingFromQueueConfirmationAge is how long a merge group must have been recorded as missing from GitHub's
	// merge queue before the job removes its patches. It's shorter than the job's interval, so the next run can
	// confirm, and longer than the gap before a retry of the same run.
	missingFromQueueConfirmationAge = 3 * time.Minute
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
// Evergreen patch, and for Evergreen patches whose merge group GitHub no longer
// shows as queued. It only runs if the GitHub recovery app is configured, and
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
		if err := j.syncProject(ctx, recoveryAppAuth, projectRef, pending); err != nil {
			if handleRecoveryAppNotInstalled(ctx, recoveryAppAuth, projectRef.Owner, projectRef.Repo, err) {
				continue
			}
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"message":    "syncing merge queue patches with GitHub merge queue for project",
				"project_id": projectRef.Id,
				"job_id":     j.ID(),
			}))
			j.AddRetryableError(err)
		}
	}
}

// syncProject fetches the project's GitHub merge queue once, then recovers a missing patch for the
// front entry and removes patches that GitHub no longer shows as queued.
func (j *mergeQueuePatchRecoveryJob) syncProject(ctx context.Context, recoveryAppAuth *githubapp.GithubAppAuth, projectRef *model.ProjectRef, pending map[string]bool) error {
	entries, ok, err := thirdparty.GetMergeQueueEntries(ctx, projectRef.Owner, projectRef.Repo, projectRef.Branch, recoveryAppAuth)
	if err != nil {
		return errors.Wrap(err, "getting merge queue entries")
	}
	// Without a merge queue on the branch, every patch would look stale, so there is nothing to sync.
	if !ok {
		return nil
	}

	catcher := grip.NewSimpleCatcher()
	if len(entries) > 0 {
		catcher.Wrap(j.recoverProject(ctx, recoveryAppAuth, projectRef, entries[0], pending), "recovering merge queue front entry")
	}
	catcher.Wrap(j.removeStalePatches(ctx, projectRef, entries), "removing patches missing from the merge queue")
	return catcher.Resolve()
}

// isMergeIntentInFlight returns whether an unprocessed merge intent may still be
// processed into a patch, either because it's recent or because its processor
// job is still waiting or running in the queue.
func isMergeIntentInFlight(ctx context.Context, q amboy.Queue, intent patch.UnprocessedMergeIntent, now time.Time) bool {
	return isIntentInFlight(ctx, q, patch.GithubMergeIntentType, intent.ID, intent.CreatedAt, now)
}

// isIntentInFlight returns whether an unprocessed intent may still be
// processed into a patch, either because it's recent or because its processor
// job is still pending in the queue.
func isIntentInFlight(ctx context.Context, q amboy.Queue, intentType, intentID string, createdAt, now time.Time) bool {
	if now.Sub(createdAt) < pendingIntentMaxAge {
		return true
	}
	processor, ok := q.Get(ctx, patchIntentProcessorJobID(intentType, intentID))
	return ok && !processor.Status().Completed
}

// recoverProject creates a patch for the merge group at the front of the project's GitHub merge
// queue (queue position 1) if it has neither an active patch nor a pending intent.
func (j *mergeQueuePatchRecoveryJob) recoverProject(ctx context.Context, recoveryAppAuth *githubapp.GithubAppAuth, projectRef *model.ProjectRef, front thirdparty.MergeQueueEntry, pending map[string]bool) error {
	frontRef, frontSHA := front.HeadRef, front.HeadSHA
	if pending[frontSHA] {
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

// removeStalePatches removes the project's merge queue patches whose merge group GitHub's merge queue no longer
// shows. A merge group is only removed once two checks in a row have found it missing, so that its destroyed
// webhook, which carries the real removal reason, has time to arrive first.
func (j *mergeQueuePatchRecoveryJob) removeStalePatches(ctx context.Context, projectRef *model.ProjectRef, entries []thirdparty.MergeQueueEntry) error {
	patches, err := patch.FindMergeQueuePatchesByProject(ctx, projectRef.Id)
	if err != nil {
		return errors.Wrap(err, "finding merge queue patches")
	}
	githubEntries := make(map[string]bool, len(entries))
	for _, entry := range entries {
		githubEntries[entry.HeadSHA] = true
	}

	now := time.Now()
	items := getStaleQueueItems(patches, projectRef, githubEntries, now)
	catcher := grip.NewSimpleCatcher()
	catcher.Wrap(patch.SetMergeQueuePatchesMissingFromQueueAt(ctx, items.newlyMissing, now), "recording merge groups missing from the merge queue")
	catcher.Wrap(patch.SetMergeQueuePatchesMissingFromQueueAt(ctx, items.reappeared, time.Time{}), "clearing merge groups that are back in the merge queue")

	reason := thirdparty.MergeQueueReasonRecovered
	for i := range items.confirmedMissing {
		mergeGroup := items.confirmedMissing[i].GithubMergeData
		updatedPatches, err := model.RemoveMergeGroupFromQueue(ctx, model.MergeGroupRemovalOptions{
			Org:           mergeGroup.Org,
			Repo:          mergeGroup.Repo,
			HeadSHA:       mergeGroup.HeadSHA,
			HeadRef:       mergeGroup.HeadBranch,
			Reason:        reason,
			EndTimeSource: patch.MergeQueueEndTimeSourceQueueSync,
		})
		if err != nil {
			catcher.Wrapf(err, "removing merge group with head SHA '%s' from the merge queue", mergeGroup.HeadSHA)
			continue
		}
		if len(updatedPatches) == 0 {
			continue
		}

		// The recovered reason can't tell a merge from a removal, so look up whether GitHub recorded a removal for
		// the PR. The merge group could have left the queue any time after its patch was created.
		if rootPatchIdx := slices.IndexFunc(updatedPatches, func(p patch.Patch) bool { return !p.IsChild() }); rootPatchIdx >= 0 {
			rootPatch := updatedPatches[rootPatchIdx]
			removalDetailJob := NewMergeQueueRemovalDetailJob(rootPatch.Project, mergeGroup.Org, mergeGroup.Repo, mergeGroup.HeadBranch, mergeGroup.HeadSHA, reason, rootPatch.CreateTime)
			catcher.Wrapf(amboy.EnqueueUniqueJob(ctx, j.env.RemoteQueue(), removalDetailJob), "enqueueing merge queue removal detail job for head SHA '%s'", mergeGroup.HeadSHA)
		}

		grip.Info(ctx, message.Fields{
			"message":         "removed merge queue patches missing from GitHub merge queue",
			"project_id":      projectRef.Id,
			"head_sha":        mergeGroup.HeadSHA,
			"head_ref":        mergeGroup.HeadBranch,
			"patches_updated": len(updatedPatches),
			"job_id":          j.ID(),
		})
	}
	return catcher.Resolve()
}

// staleQueueItems sorts a project's merge queue patches by what GitHub's merge queue says about their merge group.
type staleQueueItems struct {
	// newlyMissing are the patches whose merge group has just been found missing from GitHub's merge queue.
	newlyMissing []mgobson.ObjectId
	// reappeared are the patches recorded as missing whose merge group is in GitHub's merge queue again.
	reappeared []mgobson.ObjectId
	// confirmedMissing has one patch for each merge group that was recorded as missing at least
	// missingFromQueueConfirmationAge ago and is still missing.
	confirmedMissing []patch.Patch
}

// getStaleQueueItems compares the patches that the database shows as in the merge queue with GitHub's merge queue
// entries for the project's branch. It ignores patches created less than minQueueAge ago and patches created for
// a different repo or base branch than the project's current one.
func getStaleQueueItems(patches []patch.Patch, projectRef *model.ProjectRef, githubEntries map[string]bool, now time.Time) staleQueueItems {
	var items staleQueueItems
	confirmed := make(map[string]bool, len(patches))
	for i := range patches {
		p := &patches[i]
		mergeGroup := p.GithubMergeData
		// GitHub's entries only cover the project's current repo and branch, so they say nothing about a patch
		// created before the project was pointed somewhere else.
		if mergeGroup.HeadSHA == "" || mergeGroup.Org != projectRef.Owner || mergeGroup.Repo != projectRef.Repo || mergeGroup.BaseBranch != projectRef.Branch {
			continue
		}
		wasMissing := !utility.IsZeroTime(mergeGroup.MissingFromQueueAt)
		if githubEntries[mergeGroup.HeadSHA] {
			if wasMissing {
				items.reappeared = append(items.reappeared, p.Id)
			}
			continue
		}
		if now.Sub(p.CreateTime) < minQueueAge {
			continue
		}
		if !wasMissing {
			items.newlyMissing = append(items.newlyMissing, p.Id)
			continue
		}
		if now.Sub(mergeGroup.MissingFromQueueAt) >= missingFromQueueConfirmationAge && !confirmed[mergeGroup.HeadSHA] {
			confirmed[mergeGroup.HeadSHA] = true
			items.confirmedMissing = append(items.confirmedMissing, *p)
		}
	}
	return items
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
