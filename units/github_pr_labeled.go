package units

import (
	"context"
	"fmt"
	"slices"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/utility"
	"github.com/mongodb/amboy"
	"github.com/mongodb/amboy/job"
	"github.com/mongodb/amboy/registry"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
)

const githubPRLabeledJobName = "github-pr-labeled"

func init() {
	registry.AddJobType(githubPRLabeledJobName, func() amboy.Job { return makeGithubPRLabeledJob() })
}

type githubPRLabeledJob struct {
	job.Base   `bson:"job_base" json:"job_base" yaml:"job_base"`
	Owner      string   `bson:"owner" json:"owner" yaml:"owner"`
	Repo       string   `bson:"repo" json:"repo" yaml:"repo"`
	BaseBranch string   `bson:"base_branch" json:"base_branch" yaml:"base_branch"`
	PRNumber   int      `bson:"pr_number" json:"pr_number" yaml:"pr_number"`
	HeadSHA    string   `bson:"head_sha" json:"head_sha" yaml:"head_sha"`
	Labels     []string `bson:"labels" json:"labels" yaml:"labels"`

	env evergreen.Environment
}

func makeGithubPRLabeledJob() *githubPRLabeledJob {
	return &githubPRLabeledJob{
		Base: job.Base{
			JobType: amboy.JobType{
				Name:    githubPRLabeledJobName,
				Version: 0,
			},
		},
	}
}

// NewGithubPRLabeledJob returns a job that adds the tasks and child patches
// that the PR's labels apply to the finalized patch for the PR's head SHA.
func NewGithubPRLabeledJob(msgID, owner, repo, baseBranch string, prNumber int, headSHA string, labels []string) amboy.Job {
	j := makeGithubPRLabeledJob()
	j.Owner = owner
	j.Repo = repo
	j.BaseBranch = baseBranch
	j.PRNumber = prNumber
	j.HeadSHA = headSHA
	j.Labels = labels
	j.SetID(fmt.Sprintf("%s.%s", githubPRLabeledJobName, msgID))
	j.SetScopes([]string{fmt.Sprintf("%s.%s.%s.%d", githubPRLabeledJobName, owner, repo, prNumber)})
	j.UpdateRetryInfo(amboy.JobRetryOptions{
		Retryable:   utility.TruePtr(),
		MaxAttempts: utility.ToIntPtr(3),
	})
	return j
}

func (j *githubPRLabeledJob) Run(ctx context.Context) {
	defer j.MarkComplete()
	if j.env == nil {
		j.env = evergreen.GetEnvironment()
	}

	projectRef, err := model.FindOneProjectRefByRepoAndBranchWithPRTesting(ctx, j.Owner, j.Repo, j.BaseBranch, patch.AutomatedCaller)
	if err != nil {
		j.AddRetryableError(errors.Wrap(err, "finding project ref"))
		return
	}
	if projectRef == nil {
		return
	}
	p, err := patch.FindFinalizedGithubPRPatchForHeadSHA(ctx, j.Owner, j.Repo, j.PRNumber, j.HeadSHA)
	if err != nil {
		j.AddRetryableError(errors.Wrap(err, "finding patch for head SHA"))
		return
	}
	if p == nil {
		grip.Debug(ctx, message.Fields{
			"message":   "no finalized patch for head SHA, skipping labeled event",
			"job":       j.ID(),
			"owner":     j.Owner,
			"repo":      j.Repo,
			"pr_number": j.PRNumber,
			"head_sha":  j.HeadSHA,
		})
		return
	}
	v, err := model.VersionFindOneId(ctx, p.Version)
	if err != nil {
		j.AddRetryableError(errors.Wrapf(err, "finding version '%s'", p.Version))
		return
	}
	if v == nil {
		j.AddError(errors.Errorf("version '%s' not found", p.Version))
		return
	}

	if err := projectRef.MergeWithVersionControlledConfig(ctx, ""); err != nil {
		j.AddRetryableError(err)
		return
	}
	if err := model.AddLabelTriggeredTasksForPatch(ctx, j.env.Settings(), p, v, projectRef, j.Labels); err != nil {
		j.AddRetryableError(errors.Wrap(err, "adding label-triggered tasks"))
		return
	}
	if err := addLabelTriggeredChildPatches(ctx, j.env, p, projectRef, j.Labels); err != nil {
		j.AddRetryableError(errors.Wrap(err, "adding label-triggered child patches"))
	}
}

// addLabelTriggeredChildPatches starts child patches for the GitHub PR trigger
// aliases that match the PR labels and haven't already run for the patch.
func addLabelTriggeredChildPatches(ctx context.Context, env evergreen.Environment, p *patch.Patch, projectRef *model.ProjectRef, prLabels []string) error {
	// Merge queue runs don't have child patches.
	if p.GithubPatchData.MergeQueueTestPR {
		return nil
	}
	defs := projectRef.LabelGatedGithubPRTriggerAliases(prLabels)
	if len(defs) == 0 {
		return nil
	}

	p, parentStatus, err := findParentPatch(ctx, p.Id.Hex())
	if err != nil {
		return err
	}
	if parentStatus == evergreen.VersionAborted {
		return nil
	}

	var definitions []patch.PatchTriggerDefinition
	for _, def := range defs {
		if slices.Contains(p.Triggers.Aliases, def.Alias) {
			continue
		}
		// The child patch would wait on a parent outcome that already happened.
		if parentStatus != "" && def.Status != "" && !model.ParentPatchStatusMatches(def.Status, parentStatus) {
			continue
		}
		claimed, err := p.AddTriggerAliasIfMissing(ctx, def.Alias)
		if err != nil {
			return errors.Wrapf(err, "adding trigger alias '%s' to patch '%s'", def.Alias, p.Id.Hex())
		}
		if claimed {
			definitions = append(definitions, def)
		}
	}

	catcher := grip.NewBasicCatcher()
	startedChild := false
	for _, group := range groupTriggerDefinitions(definitions) {
		err := startLabelTriggeredChildPatch(ctx, env, p, group)
		catcher.Add(err)
		startedChild = startedChild || err == nil
	}
	if startedChild {
		catcher.Wrap(amboy.EnqueueUniqueJob(ctx, env.RemoteQueue(), NewGithubStatusRefreshJob(p)), "enqueueing GitHub status refresh job")
	}
	return catcher.Resolve()
}

// startLabelTriggeredChildPatch starts one child patch for the trigger definitions.
func startLabelTriggeredChildPatch(ctx context.Context, env evergreen.Environment, p *patch.Patch, definitions []patch.PatchTriggerDefinition) error {
	numExistingChildren := len(p.Triggers.ChildPatches)
	err := processTriggerDefinitions(ctx, p, env, definitions, "", true)
	childPatchIDs := slices.Clone(p.Triggers.ChildPatches[numExistingChildren:])
	if err == nil {
		err = scheduleLabelTriggeredChildPatches(ctx, p, childPatchIDs, definitions[0].Status)
	}
	if err == nil {
		return nil
	}

	aliases := make([]string, 0, len(definitions))
	for _, def := range definitions {
		aliases = append(aliases, def.Alias)
	}
	catcher := grip.NewBasicCatcher()
	catcher.Wrapf(err, "starting child patch for trigger aliases %v", aliases)
	catcher.Wrap(p.RemoveTriggerAliasesAndChildPatches(ctx, aliases, childPatchIDs), "removing trigger aliases and child patches from parent patch")
	return catcher.Resolve()
}

func scheduleLabelTriggeredChildPatches(ctx context.Context, p *patch.Patch, childPatchIDs []string, waitOnStatus string) error {
	if err := createGitHubChildPatchSubscriptions(ctx, p, childPatchIDs); err != nil {
		return errors.Wrap(err, "creating GitHub subscriptions for child patches")
	}
	for _, childPatchID := range childPatchIDs {
		if err := model.FinalizeOrSubscribeChildPatch(ctx, childPatchID, p, p.GetRequester()); err != nil {
			return errors.Wrapf(err, "finalizing child patch '%s'", childPatchID)
		}
	}
	if waitOnStatus == "" {
		return nil
	}

	// If the parent finished before the child patches subscribed to its
	// outcome, the outcome won't start them.
	_, parentStatus, err := findParentPatch(ctx, p.Id.Hex())
	if err != nil {
		return err
	}
	if !model.ParentPatchStatusMatches(waitOnStatus, parentStatus) {
		return nil
	}
	for _, childPatchID := range childPatchIDs {
		childPatch, err := patch.FindOneId(ctx, childPatchID)
		if err != nil {
			return errors.Wrapf(err, "finding child patch '%s'", childPatchID)
		}
		if childPatch == nil {
			return errors.Errorf("child patch '%s' not found", childPatchID)
		}
		if childPatch.Version != "" {
			continue
		}
		if _, err := model.FinalizePatch(ctx, childPatch, childPatch.GetRequester(), nil); err != nil {
			return errors.Wrapf(err, "finalizing child patch '%s'", childPatchID)
		}
	}
	return nil
}

func findParentPatch(ctx context.Context, patchID string) (*patch.Patch, string, error) {
	p, err := patch.FindOneId(ctx, patchID)
	if err != nil {
		return nil, "", errors.Wrapf(err, "finding patch '%s'", patchID)
	}
	if p == nil {
		return nil, "", errors.Errorf("patch '%s' not found", patchID)
	}
	v, err := model.VersionFindOneId(ctx, p.Version)
	if err != nil {
		return nil, "", errors.Wrapf(err, "finding version '%s'", p.Version)
	}
	if v == nil {
		return nil, "", errors.Errorf("version '%s' not found", p.Version)
	}
	if v.Aborted {
		return p, evergreen.VersionAborted, nil
	}
	if !p.IsFinished() {
		return p, "", nil
	}
	hasUnfinishedTasks, err := task.HasActivatedUnfinishedTasksForVersion(ctx, p.Version)
	if err != nil {
		return nil, "", errors.Wrapf(err, "checking for unfinished tasks in version '%s'", p.Version)
	}
	if hasUnfinishedTasks {
		return p, "", nil
	}
	return p, p.Status, nil
}
