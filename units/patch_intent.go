package units

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/evergreen/validator"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/amboy"
	"github.com/mongodb/amboy/job"
	"github.com/mongodb/amboy/registry"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/mongodb/grip/sometimes"
	"github.com/pkg/errors"
	"go.mongodb.org/mongo-driver/mongo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	patchIntentJobName         = "patch-intent-processor"
	githubDependabotUserID     = 49699333
	githubActionsUserID        = 41898282
	BuildTasksAndVariantsError = "building tasks and variants"
	maxPatchIntentJobTime      = 10 * time.Minute
	githubIntentInfoPathPrefix = "/rest/v2/github/intent-processing-errors/"
)

var (
	githubUserInOrganization     = thirdparty.GithubUserInOrganization
	appAuthorizedForOrg          = thirdparty.AppAuthorizedForOrg
	githubUserHasWritePermission = thirdparty.GitHubUserHasWritePermission
	getGitHubUserByID            = thirdparty.GetGitHubUserByID
)

func init() {
	registry.AddJobType(patchIntentJobName,
		func() amboy.Job { return makePatchIntentProcessor() })
}

type patchIntentProcessor struct {
	job.Base `bson:"job_base" json:"job_base" yaml:"job_base"`
	env      evergreen.Environment

	IntentID   string           `bson:"intent_id" json:"intent_id" yaml:"intent_id"`
	IntentType string           `bson:"intent_type" json:"intent_type" yaml:"intent_type"`
	PatchID    mgobson.ObjectId `bson:"patch_id,omitempty" json:"patch_id" yaml:"patch_id"`
	ProjectID  string           `bson:"project_id,omitempty" json:"project_id" yaml:"project_id"`

	user   *user.DBUser
	intent patch.Intent

	gitHubError string
}

// NewPatchIntentProcessor creates an amboy job to create a patch from the
// given patch intent. The patch ID is the new ID for the patch to be created,
// not the patch intent.
func NewPatchIntentProcessor(env evergreen.Environment, patchID mgobson.ObjectId, intent patch.Intent) amboy.Job {
	j := makePatchIntentProcessor()
	j.IntentID = intent.ID()
	j.IntentType = intent.GetType()
	j.PatchID = patchID
	j.intent = intent
	j.env = env

	j.SetID(patchIntentProcessorJobID(j.IntentType, j.IntentID))
	j.UpdateTimeInfo(amboy.JobTimeInfo{
		MaxTime: maxPatchIntentJobTime,
	})
	return j
}

// NewGitHubPatchIntentProcessor creates a project-scoped processor for a GitHub intent.
func NewGitHubPatchIntentProcessor(env evergreen.Environment, patchID mgobson.ObjectId, intent patch.Intent, projectID string) amboy.Job {
	j := NewPatchIntentProcessor(env, patchID, intent).(*patchIntentProcessor)
	j.ProjectID = projectID
	return j
}

func patchIntentProcessorJobID(intentType, intentID string) string {
	return fmt.Sprintf("%s-%s-%s", patchIntentJobName, intentType, intentID)
}

func makePatchIntentProcessor() *patchIntentProcessor {
	j := &patchIntentProcessor{
		Base: job.Base{
			JobType: amboy.JobType{
				Name:    patchIntentJobName,
				Version: 1,
			},
		},
	}
	return j
}

func (j *patchIntentProcessor) Run(ctx context.Context) {
	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(ctx)
	defer cancel()
	defer j.MarkComplete()

	if j.env == nil {
		j.env = evergreen.GetEnvironment()
	}

	var err error
	if j.intent == nil {
		j.intent, err = patch.FindIntent(ctx, j.IntentID, j.IntentType)
		if err != nil {
			j.AddError(errors.Wrapf(err, "finding patch intent '%s'", j.IntentID))
			return
		}
		j.IntentType = j.intent.GetType()
	}

	patchDoc := j.intent.NewPatch()

	// set owner and repo for child patches
	if j.IntentType == patch.TriggerIntentType || j.IntentType == patch.CliIntentType {
		if patchDoc.Project == "" {
			j.AddError(errors.New("cannot search for an empty project"))
			return
		}
		p, err := model.FindBranchProjectRef(ctx, patchDoc.Project)
		if err != nil {
			j.AddError(errors.Wrapf(err, "finding project '%s'", patchDoc.Project))
			return
		}
		if p == nil {
			j.AddError(errors.Errorf("child project '%s' not found", patchDoc.Project))
			return
		}
		if j.IntentType == patch.TriggerIntentType {
			parentProject, err := model.FindBranchProjectRef(ctx, patchDoc.Triggers.ParentProjectID)
			if err != nil {
				j.AddError(errors.Wrapf(err, "finding project '%s'", patchDoc.Project))
				return
			}
			if parentProject == nil {
				j.AddError(errors.Errorf("parent project '%s' not found", patchDoc.Triggers.ParentPatch))
				return
			}
			if p.Owner == parentProject.Owner && p.Repo == parentProject.Repo &&
				p.Branch == parentProject.Branch {
				patchDoc.Triggers.SameBranchAsParent = true
			}
		}
		patchDoc.GithubPatchData.BaseOwner = p.Owner
		patchDoc.GithubPatchData.BaseRepo = p.Repo
	}

	if err = j.finishPatch(ctx, patchDoc); err != nil {
		if j.IntentType == patch.GithubIntentType || j.IntentType == patch.GithubMergeIntentType {
			if j.gitHubError == "" {
				j.gitHubError = OtherErrors
			}
			j.reportGitHubProcessingError(ctx, patchDoc, err)
			msg := message.Fields{
				"job":          j.ID(),
				"message":      "sent GitHub status error",
				"github_error": j.gitHubError,
				"intent_type":  j.IntentType,
			}
			if j.IntentType == patch.GithubIntentType {
				msg["owner"] = patchDoc.GithubPatchData.BaseOwner
				msg["repo"] = patchDoc.GithubPatchData.BaseRepo
				msg["pr_number"] = patchDoc.GithubPatchData.PRNumber
				msg["commit"] = patchDoc.GithubPatchData.HeadHash
			} else if j.IntentType == patch.GithubMergeIntentType {
				msg["owner"] = patchDoc.GithubMergeData.Org
				msg["repo"] = patchDoc.GithubMergeData.Repo
				msg["base_branch"] = patchDoc.GithubMergeData.BaseBranch
				msg["head_branch"] = patchDoc.GithubMergeData.HeadBranch
				msg["head_sha"] = patchDoc.GithubMergeData.HeadSHA
			}
			grip.Error(ctx, message.WrapError(err, msg))
		}
		j.AddError(err)
		return
	}

	if j.IntentType == patch.GithubIntentType {
		var update amboy.Job
		if len(patchDoc.Version) == 0 {
			update = NewGithubStatusUpdateJobForExternalPatch(patchDoc.Id.Hex())

		} else {
			update = NewGithubStatusUpdateJobForNewPatch(patchDoc.Id.Hex())
		}
		update.Run(ctx)
		j.AddError(update.Error())
		grip.Error(ctx, message.WrapError(update.Error(), message.Fields{
			"message":            "failed to queue status update",
			"job":                j.ID(),
			"patch_id":           j.PatchID,
			"update_id":          update.ID(),
			"update_for_version": patchDoc.Version,
			"intent_type":        j.IntentType,
			"intent_id":          j.IntentID,
			"source":             "patch intents",
		}))

		j.AddError(model.AbortPatchesWithGithubPatchData(ctx, patchDoc.CreateTime,
			false, patchDoc.Id.Hex(), patchDoc.GithubPatchData.BaseOwner,
			patchDoc.GithubPatchData.BaseRepo, patchDoc.GithubPatchData.PRNumber))
	}
}

func (j *patchIntentProcessor) finishPatch(ctx context.Context, patchDoc *patch.Patch) error {
	catcher := grip.NewBasicCatcher()

	canFinalize := true
	var err error
	var patchedProject *model.Project
	var patchedParserProject *model.ParserProject
	switch j.IntentType {
	case patch.CliIntentType:
		catcher.Wrap(j.buildCliPatchDoc(ctx, patchDoc), "building CLI patch document")
	case patch.GithubIntentType:
		canFinalize, err = j.buildGithubPatchDoc(ctx, patchDoc)
		if err != nil {
			if strings.Contains(err.Error(), thirdparty.Github502Error) {
				j.gitHubError = GitHubInternalError
			}
			if strings.Contains(err.Error(), evergreen.SettingsContextCancelledErr) {
				j.gitHubError = ContextCancelledError
			}
		}
		catcher.Wrap(err, "building GitHub patch document")
	case patch.GithubMergeIntentType:
		var shouldCreatePatch bool
		shouldCreatePatch, err = j.buildGithubMergeDoc(ctx, patchDoc)
		if err != nil {
			catcher.Wrap(err, "building GitHub merge queue patch document")
		} else if !shouldCreatePatch {
			return nil
		}
	case patch.TriggerIntentType:
		patchedProject, patchedParserProject, err = j.buildTriggerPatchDoc(ctx, patchDoc)
		catcher.Wrap(err, "building trigger patch document")
	default:
		return errors.Errorf("intent type '%s' is unknown", j.IntentType)
	}

	if err = catcher.Resolve(); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message":      "failed to build patch document",
			"job":          j.ID(),
			"patch_id":     j.PatchID,
			"intent_type":  j.IntentType,
			"intent_id":    j.IntentID,
			"github_error": j.gitHubError,
			"source":       "patch intents",
		}))

		return err
	}

	if j.user == nil {
		j.user, err = user.FindOne(ctx, user.ById(patchDoc.Author))
		if err != nil {
			return errors.Wrapf(err, "finding patch author '%s'", patchDoc.Author)
		}
		if j.user == nil {
			return errors.Errorf("patch author '%s' not found", patchDoc.Author)
		}
	}

	if j.user.Settings.UseSpruceOptions.SpruceV1 {
		patchDoc.DisplayNewUI = true
	}

	pref, err := model.FindMergedProjectRef(ctx, patchDoc.Project, patchDoc.Version, true)
	if err != nil {
		return errors.Wrap(err, "finding project for patch")
	}
	if pref == nil {
		return errors.Errorf("project ref '%s' not found", patchDoc.Project)
	}
	patchDoc.Branch = pref.Branch

	// hidden projects can only run PR patches
	if !pref.Enabled && (j.IntentType != patch.GithubIntentType || !pref.IsHidden()) {
		j.gitHubError = ProjectDisabled
		return errors.New("project is disabled")
	}

	if pref.IsPatchingDisabled() {
		j.gitHubError = PatchingDisabled
		return errors.New("patching is disabled for project")
	}

	if j.IntentType == patch.GithubIntentType && pref.OldestAllowedMergeBase != "" {
		isMergeBaseAllowed, err := thirdparty.IsMergeBaseAllowed(ctx, patchDoc.GithubPatchData.BaseOwner, patchDoc.GithubPatchData.BaseRepo, pref.OldestAllowedMergeBase, patchDoc.GithubPatchData.MergeBase)
		if err != nil {
			return errors.Wrap(err, "checking if merge base is allowed")
		}
		if !isMergeBaseAllowed {
			j.gitHubError = MergeBaseTooOld
			return errors.New("merge base is older than the oldest allowed merge base in project settings")
		}
	}

	validationCatcher := grip.NewBasicCatcher()
	// Get and validate patched config
	var patchedProjectConfig string
	if patchedParserProject != nil {
		patchedProjectConfig, err = model.GetPatchedProjectConfig(ctx, patchDoc)
		if err != nil {
			return errors.Wrap(j.setGitHubPatchingError(err), "getting patched project config")
		}
	} else {
		var patchConfig *model.PatchConfig
		repeatPatchID, shouldRepeat := j.intent.RepeatPreviousPatchDefinition()
		if shouldRepeat {
			// When we create Manifests, their ID is set to the patch/version
			// they are created from.
			patchDoc.ReferenceManifestID = repeatPatchID
		}
		patchedProject, patchConfig, err = model.GetPatchedProject(ctx, j.env.Settings(), patchDoc)
		if err != nil {
			return errors.Wrap(j.setGitHubPatchingError(err), "getting patched project")
		}
		patchedParserProject = patchConfig.PatchedParserProject
		patchedProjectConfig = patchConfig.PatchedProjectConfig
	}
	vErrs := validator.CheckProjectErrors(ctx, patchedProject)
	vErrs = append(vErrs, validator.CheckProjectMixedValidations(ctx, patchedProject).AtLevel(validator.Error)...)
	if len(vErrs) != 0 {
		validationCatcher.Errorf("invalid patched config syntax: %s", validator.ValidationErrorsToString(vErrs))
	}
	if errs := validator.CheckProjectSettings(ctx, j.env.Settings(), patchedProject, pref, false).AtLevel(validator.Error); len(errs) != 0 {
		validationCatcher.Errorf("invalid patched config for current project settings: %s", validator.ValidationErrorsToString(errs))
	}

	if errs := validator.CheckPatchedProjectConfigErrors(ctx, patchedProjectConfig).AtLevel(validator.Error); len(errs) != 0 {
		validationCatcher.Errorf("invalid patched project config syntax: %s", validator.ValidationErrorsToString(errs))
	}
	if validationCatcher.HasErrors() {
		j.gitHubError = ProjectFailsValidation
		return errors.Wrapf(validationCatcher.Resolve(), "invalid patched project config")
	}
	if err = model.ValidatePatchModuleRepos(ctx, patchDoc, pref, patchedProject.Modules); err != nil {
		if model.IsUntrustedModuleReposError(err) {
			j.gitHubError = untrustedModuleRepos
		}
		return errors.Wrap(err, "validating module repos")
	}
	// Don't create patches for github PRs if the only changes are in ignored files.
	if patchDoc.IsGithubPRPatch() && patchedProject.IgnoresAllFiles(patchDoc.FilesChanged()) {
		j.sendGitHubSuccessMessages(ctx, patchDoc, pref)
		return nil
	}

	patchDoc.PatchedProjectConfig = patchedProjectConfig

	for _, modulePatch := range patchDoc.Patches {
		if modulePatch.ModuleName != "" {
			// validate the module exists
			var module *model.Module
			module, err = patchedProject.GetModuleByName(modulePatch.ModuleName)
			if err != nil {
				return errors.Wrapf(err, "finding module '%s'", modulePatch.ModuleName)
			}
			if module == nil {
				return errors.Errorf("module '%s' not found", modulePatch.ModuleName)
			}
		}
	}
	if err = j.verifyValidAliases(ctx, pref.Id, patchDoc.AliasesToResolve(), patchDoc.PatchedProjectConfig); err != nil {
		j.gitHubError = invalidAlias
		return err
	}

	if err = j.buildTasksAndVariants(ctx, patchDoc, patchedProject); err != nil {
		if strings.Contains(err.Error(), "compiling") && strings.Contains(err.Error(), "regex") {
			j.gitHubError = invalidRegexPattern
		}
		return errors.Wrap(err, BuildTasksAndVariantsError)
	}

	ignoredVariants := j.filterOutIgnoredVariants(ctx, patchDoc, patchedProject)
	// If all variants were filtered out, send success messages and don't create the patch.
	if len(patchDoc.VariantsTasks) == 0 && len(ignoredVariants) > 0 {
		j.sendGitHubSuccessMessages(ctx, patchDoc, pref)
		j.sendGitHubSuccessMessageForIgnoredVariants(ctx, patchDoc, ignoredVariants)
		return nil
	}

	if (j.intent.ShouldFinalizePatch() || patchDoc.IsMergeQueuePatch()) &&
		len(patchDoc.VariantsTasks) == 0 {
		j.gitHubError = NoTasksOrVariants
		return errors.New("patch has no build variants or tasks")
	}

	// Check again right before inserting because another intent for the same merge group may have
	// created its patch while this one was talking to GitHub.
	if patchDoc.IsMergeQueuePatch() && j.hasDuplicateMergeQueuePatch(ctx, patchDoc, pref.Id) {
		return nil
	}

	// set the patch number based on patch author
	patchDoc.PatchNumber, err = j.user.IncPatchNumber(ctx)
	if err != nil {
		return errors.Wrap(err, "computing patch number")
	}

	if patchDoc.CreateTime.IsZero() {
		patchDoc.CreateTime = time.Now()
	}
	// Set the new patch ID here because the ID for the patch created in this
	// job differs from the patch intent ID. Presumably, this is because the
	// patch intent and the actual patch are separate documents.
	patchDoc.Id = j.PatchID

	// Ensure that the patched parser project's ID agrees with the patch that's
	// about to be created, rather than the patch intent.
	patchedParserProject.Init(j.PatchID.Hex(), patchDoc.CreateTime)

	ppStorageMethod, err := model.ParserProjectUpsertOneWithS3Fallback(ctx, j.env.Settings(), evergreen.ProjectStorageMethodDB, patchedParserProject)
	if err != nil {
		return errors.Wrapf(err, "upserting parser project '%s' for patch", patchedParserProject.Id)
	}
	patchDoc.ProjectStorageMethod = ppStorageMethod

	if err = patchDoc.Insert(ctx); err != nil {
		// If this is a duplicate key error, we already inserted the patch
		// in to the DB but it failed later in the patch intent job (i.e.
		// context cancelling early from deploy). To reduce stuck patches,
		// we continue on duplicate key errors. Since the workaround is a new
		// patch, GH merge queue patches getting stuck do not have an
		// easy workaround.
		if !mongo.IsDuplicateKeyError(err) {
			return errors.Wrapf(err, "inserting patch '%s'", patchDoc.Id.Hex())
		}
	}
	if err = processTriggerAliases(ctx, patchDoc, pref, j.env, patchDoc.Triggers.Aliases, j.intent.GetSubmittedBy()); err != nil {
		if strings.Contains(err.Error(), noChildPatchTasksOrVariants) {
			j.gitHubError = noChildPatchTasksOrVariants
		} else if strings.Contains(err.Error(), "not authorized to submit patches on child project") {
			j.gitHubError = insufficientChildPatchPermissions
		}
		return errors.Wrap(err, "processing trigger aliases")
	}

	if patchDoc.IsGithubPRPatch() {
		numCheckRuns := patchedProject.GetNumCheckRunsFromVariantTasks(patchDoc.VariantsTasks)
		if err := model.VerifyCheckRunLimit(numCheckRuns, j.env.Settings().GitHubCheckRun.CheckRunLimit, pref.HasGitHubAppAuth(ctx)); err != nil {
			j.gitHubError = checkRunLimitExceeded
			return err
		}
		catcher.Wrap(j.createGitHubSubscriptions(ctx, patchDoc), "creating GitHub PR patch subscriptions")
	}

	if patchDoc.IsMergeQueuePatch() {
		catcher.Wrap(j.createGitHubMergeSubscription(ctx, patchDoc), "creating GitHub merge queue subscriptions")
	}
	// If some variants were filtered out, send success messages for those variants.
	// Send this after creating subscriptions so the success messages aren't overwritten.
	if len(ignoredVariants) > 0 {
		j.sendGitHubSuccessMessageForIgnoredVariants(ctx, patchDoc, ignoredVariants)
	}

	if catcher.HasErrors() {
		grip.Error(ctx, message.WrapError(catcher.Resolve(), message.Fields{
			"message":     "failed to save subscription, patch will not notify",
			"job":         j.ID(),
			"patch_id":    j.PatchID,
			"intent_type": j.IntentType,
			"intent_id":   j.IntentID,
			"source":      "patch intents",
		}))
	}
	event.LogPatchStateChangeEvent(ctx, patchDoc.Id.Hex(), patchDoc.Status)

	if canFinalize && j.intent.ShouldFinalizePatch() {
		if _, err = model.FinalizePatch(ctx, patchDoc, j.intent.RequesterIdentity(), nil); err != nil {
			if strings.Contains(err.Error(), thirdparty.Github502Error) {
				j.gitHubError = GitHubInternalError
			}
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"message":     "failed to finalize patch document",
				"job":         j.ID(),
				"patch_id":    j.PatchID,
				"intent_type": j.IntentType,
				"intent_id":   j.IntentID,
				"source":      "patch intents",
			}))
			return err
		}
		if j.IntentType == patch.CliIntentType {
			grip.Info(ctx, message.Fields{
				"operation":     "patch creation",
				"message":       "finalized patch at time of patch creation",
				"from":          "CLI",
				"job":           j.ID(),
				"patch_id":      patchDoc.Id,
				"variants":      patchDoc.BuildVariants,
				"tasks":         patchDoc.Tasks,
				"variant_tasks": patchDoc.VariantsTasks,
				"alias":         patchDoc.Alias,
			})
		}
	}

	return catcher.Resolve()
}

// setGitHubPatchingError sets the GitHub error message and returns it if
// loading the patched project errored.
func (j *patchIntentProcessor) setGitHubPatchingError(err error) error {
	if err == nil {
		return nil
	}

	switch {
	// Check for GitHub failures first because a failure to retrieve an
	// included file is also wrapped as a load project error.
	case thirdparty.IsGitHubUnavailableError(err):
		j.gitHubError = GitHubInternalError
	case strings.Contains(err.Error(), model.LoadProjectError),
		strings.Contains(err.Error(), model.TranslateProjectConfigError):
		// We use the same GitHub error in these cases, because the remedy is the same.
		j.gitHubError = InvalidConfig
	case strings.Contains(err.Error(), model.EmptyConfigurationError):
		j.gitHubError = EmptyConfig
	}
	return err
}

// createGitHubSubscriptions creates subscriptions for notifications related to
// GitHub PR patches.
func (j *patchIntentProcessor) createGitHubSubscriptions(ctx context.Context, p *patch.Patch) error {
	catcher := grip.NewBasicCatcher()
	ghSub := event.NewGithubStatusAPISubscriber(event.GithubPullRequestSubscriber{
		Owner:    p.GithubPatchData.BaseOwner,
		Repo:     p.GithubPatchData.BaseRepo,
		PRNumber: p.GithubPatchData.PRNumber,
		Ref:      p.GithubPatchData.HeadHash,
	})
	patchSub := event.NewExpiringPatchOutcomeSubscription(j.PatchID.Hex(), ghSub)
	catcher.Wrap(patchSub.Upsert(ctx), "inserting patch subscription for GitHub PR")
	buildSub := event.NewExpiringBuildOutcomeSubscriptionByVersion(j.PatchID.Hex(), ghSub)
	catcher.Wrap(buildSub.Upsert(ctx), "inserting build subscription for GitHub PR")
	catcher.Add(createGitHubChildPatchSubscriptions(ctx, p, p.Triggers.ChildPatches))
	return catcher.Resolve()
}

// createGitHubChildPatchSubscriptions subscribes the PR to each child patch's
// outcome.
func createGitHubChildPatchSubscriptions(ctx context.Context, p *patch.Patch, childPatchIDs []string) error {
	catcher := grip.NewBasicCatcher()
	for _, childPatch := range childPatchIDs {
		childGhStatusSub := event.NewGithubStatusAPISubscriber(event.GithubPullRequestSubscriber{
			Owner:    p.GithubPatchData.BaseOwner,
			Repo:     p.GithubPatchData.BaseRepo,
			PRNumber: p.GithubPatchData.PRNumber,
			Ref:      p.GithubPatchData.HeadHash,
			ChildId:  childPatch,
		})
		patchSub := event.NewExpiringPatchChildOutcomeSubscription(childPatch, childGhStatusSub)
		catcher.Wrap(patchSub.Upsert(ctx), "inserting child patch subscription for GitHub PR")
	}
	return catcher.Resolve()
}

// createGithubMergeSubscription creates a subscription on a commit for the GitHub merge queue.
func (j *patchIntentProcessor) createGitHubMergeSubscription(ctx context.Context, p *patch.Patch) error {
	catcher := grip.NewBasicCatcher()
	mergeGroupTarget := event.GithubMergeSubscriber{
		Owner: p.GithubMergeData.Org,
		Repo:  p.GithubMergeData.Repo,
		Ref:   p.GithubMergeData.HeadSHA,
	}
	ghSub := event.NewGithubMergeAPISubscriber(mergeGroupTarget)

	patchSub := event.NewExpiringPatchOutcomeSubscription(j.PatchID.Hex(), ghSub)
	catcher.Wrap(patchSub.Upsert(ctx), "inserting patch subscription for GitHub merge queue")
	buildSub := event.NewExpiringBuildOutcomeSubscriptionByVersion(j.PatchID.Hex(), ghSub)
	catcher.Wrap(buildSub.Upsert(ctx), "inserting build subscription for GitHub merge queue")

	if p.IsParent() {
		// add a subscription on each child patch to report its status to github when it's done.
		for _, childPatch := range p.Triggers.ChildPatches {
			childTarget := mergeGroupTarget
			childTarget.ChildId = childPatch
			childGhStatusSub := event.NewGithubMergeAPISubscriber(childTarget)
			patchSub := event.NewExpiringPatchChildOutcomeSubscription(childPatch, childGhStatusSub)
			catcher.Wrap(patchSub.Upsert(ctx), "inserting child patch subscription for GitHub MQ")
		}
	}

	input := thirdparty.SendGithubStatusInput{
		VersionId: j.PatchID.Hex(),
		Owner:     p.GithubMergeData.Org,
		Repo:      p.GithubMergeData.Repo,
		Ref:       p.GithubMergeData.HeadSHA,
		Desc:      "patch created",
		Caller:    j.Name,
	}

	rules := j.getEvergreenRulesForStatuses(ctx, p.GithubMergeData.Org, p.GithubMergeData.Repo, p.GithubMergeData.BaseBranch)
	for i, rule := range rules {
		if i >= 10 {
			break
		}
		input.Context = rule
		catcher.Wrap(thirdparty.SendPendingStatusToGithub(ctx, input, j.env.Settings().Ui.Url), "failed to send pending status to GitHub")
	}

	return catcher.Resolve()
}

func (j *patchIntentProcessor) buildTasksAndVariants(ctx context.Context, patchDoc *patch.Patch, project *model.Project) error {
	var err error
	var reuseDef bool
	reusePatchId, failedOnly := j.intent.RepeatFailedTasksAndVariants()
	if !failedOnly {
		reusePatchId, reuseDef = j.intent.RepeatPreviousPatchDefinition()
	}

	if reuseDef || failedOnly {
		err = j.setToPreviousPatchDefinition(ctx, patchDoc, project, reusePatchId, failedOnly)
		if err != nil {
			return err
		}
		if j.IntentType == patch.GithubIntentType {
			patchDoc.GithubPatchData.RepeatPatchIdNextPatch = reusePatchId
		}
		return nil
	}

	// Verify that all variants exists
	for _, buildVariant := range patchDoc.BuildVariants {
		if buildVariant == "all" || buildVariant == "" {
			continue
		}
		bv := project.FindBuildVariant(buildVariant)
		if bv == nil {
			return errors.Errorf("no such buildvariant matching '%s'", buildVariant)
		}
	}

	for _, bv := range patchDoc.RegexBuildVariants {
		if _, err := regexp.Compile(bv); err != nil {
			return errors.Wrapf(err, "compiling buildvariant regex '%s'", bv)
		}
	}
	for _, t := range patchDoc.RegexTasks {
		if _, err := regexp.Compile(t); err != nil {
			return errors.Wrapf(err, "compiling task regex '%s'", t)
		}
	}

	for _, bv := range patchDoc.RegexTestSelectionBuildVariants {
		if _, err := regexp.Compile(bv); err != nil {
			return errors.Wrapf(err, "compiling test selection buildvariant regex '%s'", bv)
		}
	}
	for _, bv := range patchDoc.RegexTestSelectionExcludedBuildVariants {
		if _, err := regexp.Compile(bv); err != nil {
			return errors.Wrapf(err, "compiling test selection exclude buildvariant regex '%s'", bv)
		}
	}
	for _, t := range patchDoc.RegexTestSelectionTasks {
		if _, err := regexp.Compile(t); err != nil {
			return errors.Wrapf(err, "compiling test selection task regex '%s'", t)
		}
	}
	for _, t := range patchDoc.RegexTestSelectionExcludedTasks {
		if _, err := regexp.Compile(t); err != nil {
			return errors.Wrapf(err, "compiling test selection exclude task regex '%s'", t)
		}
	}

	if len(patchDoc.VariantsTasks) == 0 {
		project.BuildProjectTVPairs(ctx, patchDoc, patchDoc.AliasesToResolve())
	}
	return nil
}

// setToFilteredTasks sets the tasks/variants to a previous patch's activated tasks (filtered on failures if requested)
// and adds dependencies and task group tasks as needed.
func setToFilteredTasks(ctx context.Context, patchDoc, reusePatch *patch.Patch, project *model.Project, failedOnly bool) error {
	activatedTasks, err := task.FindActivatedByVersionWithoutDisplay(ctx, reusePatch.Version)
	if err != nil {
		return errors.Wrap(err, "filtering to activated tasks")
	}

	activatedTasksDisplayNames := []string{}
	failedTaskDisplayNames := []string{}
	failedTasks := []task.Task{}
	for _, t := range activatedTasks {
		activatedTasksDisplayNames = append(activatedTasksDisplayNames, t.DisplayName)
		if failedOnly && evergreen.IsFailedTaskStatus(t.Status) {
			// If the task is generated by another task, we need to schedule the generator.
			if t.GeneratedBy != "" {
				generatedTask, err := task.FindOneId(ctx, t.GeneratedBy)
				if err != nil {
					return errors.Wrapf(err, "finding generator task '%s' for generated task '%s'", t.GeneratedBy, t.Id)
				}
				if generatedTask == nil {
					return errors.Errorf("generator task '%s' not found for generated task '%s'", t.GeneratedBy, t.Id)
				}
				failedTasks = append(failedTasks, *generatedTask)
				failedTaskDisplayNames = append(failedTaskDisplayNames, generatedTask.DisplayName)
			} else {
				failedTasks = append(failedTasks, t)
				failedTaskDisplayNames = append(failedTaskDisplayNames, t.DisplayName)
			}

		}
	}
	filteredTasks := activatedTasksDisplayNames
	if failedOnly {
		filteredTasks = failedTaskDisplayNames
	}

	filteredVariantTasks := []patch.VariantTasks{}
	for _, vt := range reusePatch.VariantsTasks {
		// Limit it to tasks that are failed or who have failed tasks depending on them.
		// We only need to add dependencies and task group tasks for failed tasks because otherwise
		// we can rely on them being there from the previous patch.
		if failedOnly {
			failedPlusNeeded, err := addDependenciesAndTaskGroups(ctx, failedTasks, failedTaskDisplayNames, project, vt)
			if err != nil {
				return errors.Wrap(err, "getting dependencies and task groups for activated tasks")
			}
			filteredTasks = append(filteredTasks, failedPlusNeeded...)
		}

		variantTask := vt
		variantTask.Tasks = utility.StringSliceIntersection(filteredTasks, vt.Tasks)

		// only add build variants and variant tasks if there are tasks in them that are being reused
		if len(variantTask.Tasks) != 0 || len(variantTask.DisplayTasks) != 0 {
			filteredVariantTasks = append(filteredVariantTasks, variantTask)
			patchDoc.BuildVariants = append(patchDoc.BuildVariants, vt.Variant)
		}

	}

	patchDoc.Tasks = filteredTasks
	patchDoc.VariantsTasks = filteredVariantTasks

	return nil
}

// addDependenciesAndTaskGroups adds dependencies and tasks from single host task groups for the given tasks.
func addDependenciesAndTaskGroups(ctx context.Context, tasks []task.Task, taskDisplayNames []string, project *model.Project, vt patch.VariantTasks) ([]string, error) {
	// only add tasks if they are in the current project definition
	tasksInProjectVariant := project.FindTasksForVariant(vt.Variant)
	tasksToAdd := []string{}
	// add dependencies of failed tasks
	taskDependencies, err := task.GetRecursiveDependenciesUp(ctx, tasks, nil)
	if err != nil {
		return nil, errors.Wrap(err, "getting dependencies for activated tasks")
	}
	for _, t := range taskDependencies {
		if slices.Contains(tasksInProjectVariant, t.DisplayName) && !slices.Contains(taskDisplayNames, t.DisplayName) {
			tasksToAdd = append(tasksToAdd, t.DisplayName)
		}
	}

	for _, t := range tasks {
		// Schedule all tasks in a single host task group because they may need to execute together to order to succeed.
		if slices.Contains(tasksInProjectVariant, t.TaskGroup) && t.TaskGroup != "" && t.IsPartOfSingleHostTaskGroup() {
			taskGroup := project.FindTaskGroup(t.TaskGroup)
			for _, t := range taskGroup.Tasks {
				if !slices.Contains(taskDisplayNames, t) {
					tasksToAdd = append(tasksToAdd, t)
				}
			}
		}
	}

	return tasksToAdd, nil

}

// setToPreviousPatchDefinition sets the tasks/variants based on a previous patch.
// If failedOnly is set, we only use the tasks/variants that failed.
// If patchId isn't set, we just use the most recent patch for the project.
func (j *patchIntentProcessor) setToPreviousPatchDefinition(ctx context.Context, patchDoc *patch.Patch,
	project *model.Project, patchId string, failedOnly bool) error {
	var reusePatch *patch.Patch
	var err error
	if patchId == "" {
		reusePatch, err = patch.FindOne(ctx, patch.MostRecentPatchByUserAndProject(j.user.Username(), project.Identifier))
		if err != nil {
			return errors.Wrap(err, "querying for most recent patch")
		}
		if reusePatch == nil {
			return errors.Errorf("no previous patch available")
		}
	} else if !patch.IsValidId(patchId) {
		// Mainline (waterfall) version IDs have no patch document; reconstruct VariantsTasks from activated tasks.
		if failedOnly {
			return errors.Errorf("repeating failed tasks from mainline version '%s' is not supported", patchId)
		}
		return setToPreviousMainlineVersionDefinition(ctx, patchDoc, patchId)
	} else {
		reusePatch, err = patch.FindOneId(ctx, patchId)
		if err != nil {
			return errors.Wrapf(err, "querying for patch '%s'", patchId)
		}
		if reusePatch == nil {
			return errors.Errorf("patch '%s' not found", patchId)
		}
	}

	if j.IntentType == patch.GithubIntentType {
		patchDoc.Tasks = reusePatch.Tasks
		patchDoc.BuildVariants = reusePatch.BuildVariants
		patchDoc.VariantsTasks = reusePatch.VariantsTasks
		return nil
	}

	if err = setToFilteredTasks(ctx, patchDoc, reusePatch, project, failedOnly); err != nil {
		return errors.Wrapf(err, "filtering tasks for '%s'", patchId)
	}

	return nil
}

// setToPreviousMainlineVersionDefinition reproduces a mainline (waterfall) version's
// per-variant task mapping on patchDoc. Display-task wrappers are not reconstructed;
// execution tasks are scheduled directly.
func setToPreviousMainlineVersionDefinition(ctx context.Context, patchDoc *patch.Patch, versionId string) error {
	activatedTasks, err := task.FindActivatedByVersionWithoutDisplay(ctx, versionId)
	if err != nil {
		return errors.Wrapf(err, "querying activated tasks for version '%s'", versionId)
	}
	if len(activatedTasks) == 0 {
		return errors.Errorf("no activated tasks found for version '%s'", versionId)
	}

	variantToTasks := map[string][]string{}
	var allTasks []string
	for _, t := range activatedTasks {
		variantToTasks[t.BuildVariant] = append(variantToTasks[t.BuildVariant], t.DisplayName)
		allTasks = append(allTasks, t.DisplayName)
	}

	buildVariants := make([]string, 0, len(variantToTasks))
	for variant := range variantToTasks {
		buildVariants = append(buildVariants, variant)
	}
	sort.Strings(buildVariants)
	sort.Strings(allTasks)

	variantsTasks := make([]patch.VariantTasks, 0, len(buildVariants))
	for _, variant := range buildVariants {
		tasks := variantToTasks[variant]
		sort.Strings(tasks)
		variantsTasks = append(variantsTasks, patch.VariantTasks{Variant: variant, Tasks: tasks})
	}

	patchDoc.Tasks = allTasks
	patchDoc.BuildVariants = buildVariants
	patchDoc.VariantsTasks = variantsTasks
	return nil
}

func processTriggerAliases(ctx context.Context, p *patch.Patch, projectRef *model.ProjectRef, env evergreen.Environment, aliasNames []string, submittedBy string) error {
	definitions := make([]patch.PatchTriggerDefinition, 0, len(aliasNames))
	for _, aliasName := range aliasNames {
		alias, found := projectRef.GetPatchTriggerAlias(aliasName)
		if !found {
			return errors.Errorf("patch trigger alias '%s' is not defined", aliasName)
		}
		definitions = append(definitions, alias)
	}
	return processTriggerDefinitions(ctx, p, env, definitions, submittedBy)
}

// triggerAliasGroup identifies the trigger definitions that share a single
// child patch.
type triggerAliasGroup struct {
	project            string
	status             string
	parentAsModule     string
	downstreamRevision string
}

func groupTriggerDefinitions(definitions []patch.PatchTriggerDefinition) map[triggerAliasGroup][]patch.PatchTriggerDefinition {
	groups := make(map[triggerAliasGroup][]patch.PatchTriggerDefinition)
	for _, def := range definitions {
		group := triggerAliasGroup{
			project:            def.ChildProject,
			status:             def.Status,
			parentAsModule:     def.ParentAsModule,
			downstreamRevision: def.DownstreamRevision,
		}
		groups[group] = append(groups[group], def)
	}
	return groups
}

// processTriggerDefinitions creates a child patch for each group of trigger
// definitions that share a child project, parent status, parent module, and
// downstream revision.
func processTriggerDefinitions(ctx context.Context, p *patch.Patch, env evergreen.Environment, definitions []patch.PatchTriggerDefinition, submittedBy string) error {
	if len(definitions) == 0 {
		return nil
	}

	ctx, span := tracer.Start(ctx, "process-trigger-aliases", trace.WithAttributes(
		attribute.String(evergreen.PatchIDOtelAttribute, p.Id.Hex()),
		attribute.Int("evergreen.patch.num_trigger_aliases", len(definitions)),
	))
	defer span.End()

	// The authenticated submitter is checked first; when a patch is created on someone else's behalf, the submitter
	// and the author can differ, and either having access is sufficient.
	var submitter *user.DBUser
	var u *user.DBUser
	var err error
	if submittedBy != "" {
		submitter, err = user.FindOneById(ctx, submittedBy)
		if err != nil {
			return errors.Wrap(err, "getting submitting user")
		}
	}
	if p.Author != "" {
		u, err = user.FindOneById(ctx, p.Author)
		if err != nil {
			return errors.Wrap(err, "getting user")
		}
	}

	for _, alias := range definitions {
		opts := gimlet.PermissionOpts{
			Resource:      alias.ChildProject,
			ResourceType:  evergreen.ProjectResourceType,
			Permission:    evergreen.PermissionPatches,
			RequiredLevel: evergreen.PatchSubmit.Value,
		}
		if submitter == nil || !submitter.HasPermission(ctx, opts) {
			if u != nil && !u.HasPermission(ctx, opts) {
				return errors.Errorf("user '%s' is not authorized to submit patches on child project '%s'", u.Id, alias.ChildProject)
			}
		}
	}

	aliasGroups := groupTriggerDefinitions(definitions)
	triggerIntents := make([]patch.Intent, 0, len(aliasGroups))
	for group, definitions := range aliasGroups {
		triggerIntent := patch.NewTriggerIntent(patch.TriggerIntentOptions{
			ParentID:           p.Id.Hex(),
			ParentProjectID:    p.Project,
			ParentStatus:       group.status,
			ProjectID:          group.project,
			ParentAsModule:     group.parentAsModule,
			DownstreamRevision: group.downstreamRevision,
			Requester:          p.GetRequester(),
			Author:             p.Author,
			Definitions:        definitions,
		})

		if err := triggerIntent.Insert(ctx); err != nil {
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"message":            "inserting trigger intent for child patch",
				"source":             "patch-trigger",
				"parent_patch_id":    p.Id.Hex(),
				"downstream_project": group.project,
			}))
			return errors.Wrap(err, "inserting trigger intent")
		}

		triggerIntents = append(triggerIntents, triggerIntent)
		p.Triggers.ChildPatches = append(p.Triggers.ChildPatches, triggerIntent.ID())
	}
	if err := p.SetChildPatches(ctx); err != nil {
		return errors.Wrap(err, "setting child patch IDs")
	}
	grip.Info(ctx, message.Fields{
		"message":           "created downstream patch trigger intents",
		"source":            "patch-trigger",
		"parent_patch_id":   p.Id.Hex(),
		"parent_project_id": p.Project,
		"author":            p.Author,
		"child_patch_ids":   p.Triggers.ChildPatches,
		"num_children":      len(p.Triggers.ChildPatches),
	})

	for _, intent := range triggerIntents {
		triggerIntent, ok := intent.(*patch.TriggerIntent)
		if !ok {
			return errors.Errorf("intent '%s' didn't not have expected type '%T'", intent.ID(), intent)
		}

		job := NewPatchIntentProcessor(env, mgobson.ObjectIdHex(intent.ID()), intent)
		if triggerIntent.ParentStatus == "" {
			// In order to be able to finalize a patch from the CLI,
			// we need the child patch intents to exist when the parent patch is finalized.
			job.Run(ctx)
			if err := job.Error(); err != nil {
				grip.Error(ctx, message.WrapError(err, message.Fields{
					"message":         "processing child patch",
					"source":          "patch-trigger",
					"parent_patch_id": p.Id.Hex(),
					"child_patch_id":  intent.ID(),
				}))
				return errors.Wrap(err, "processing child patch")
			}
		} else {
			if err := env.RemoteQueue().Put(ctx, job); err != nil {
				return errors.Wrap(err, "enqueueing child patch processing")
			}
		}
	}

	return nil
}

// AddLabelTriggeredChildPatches starts child patches for the GitHub PR trigger
// aliases that match the PR labels and haven't already run for the finalized
// patch. If a child patch can't be started, its aliases are removed from the
// patch so that labeling the PR again retries them.
func AddLabelTriggeredChildPatches(ctx context.Context, env evergreen.Environment, p *patch.Patch, v *model.Version, projectRef *model.ProjectRef, prLabels []string) error {
	defs := projectRef.LabelGatedGithubPRTriggerAliases(prLabels)
	if len(defs) == 0 {
		return nil
	}

	// The caller's patch was read before the label's tasks were added.
	patchID := p.Id.Hex()
	p, err := patch.FindOneId(ctx, patchID)
	if err != nil {
		return errors.Wrapf(err, "finding patch '%s'", patchID)
	}
	if p == nil {
		return errors.Errorf("patch '%s' not found", patchID)
	}
	parentFinished, err := isParentPatchFinished(ctx, p)
	if err != nil {
		return err
	}

	var definitions []patch.PatchTriggerDefinition
	for _, def := range defs {
		if slices.Contains(p.Triggers.Aliases, def.Alias) {
			continue
		}
		if parentFinished && def.Status != "" {
			if v.Aborted || !parentStatusMatches(def.Status, p.Status) {
				continue
			}
			// The parent outcome the child waits on already happened.
			def.Status = ""
		}
		claimed, err := p.AddTriggerAliasIfMissing(ctx, def.Alias)
		if err != nil {
			return errors.Wrapf(err, "adding trigger alias '%s' to patch '%s'", def.Alias, patchID)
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
	if parentFinished && startedChild {
		// The parent's last GitHub status didn't include the new child patches.
		catcher.Wrap(amboy.EnqueueUniqueJob(ctx, env.RemoteQueue(), NewGithubStatusRefreshJob(p)), "enqueueing GitHub status refresh job")
	}
	return catcher.Resolve()
}

// startLabelTriggeredChildPatch starts one child patch for the trigger
// definitions. If it fails, it removes their aliases and the child patch from
// the parent.
func startLabelTriggeredChildPatch(ctx context.Context, env evergreen.Environment, p *patch.Patch, definitions []patch.PatchTriggerDefinition) error {
	numExistingChildren := len(p.Triggers.ChildPatches)
	err := processTriggerDefinitions(ctx, p, env, definitions, "")
	// Clone since removing the child patches from p modifies the same array.
	childPatchIDs := slices.Clone(p.Triggers.ChildPatches[numExistingChildren:])
	if err == nil {
		err = scheduleLabelTriggeredChildPatches(ctx, p, childPatchIDs)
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

func scheduleLabelTriggeredChildPatches(ctx context.Context, p *patch.Patch, childPatchIDs []string) error {
	if err := createGitHubChildPatchSubscriptions(ctx, p, childPatchIDs); err != nil {
		return errors.Wrap(err, "creating GitHub subscriptions for child patches")
	}
	for _, childPatchID := range childPatchIDs {
		if err := model.FinalizeOrSubscribeChildPatch(ctx, childPatchID, p, p.GetRequester()); err != nil {
			return errors.Wrapf(err, "finalizing child patch '%s'", childPatchID)
		}
	}
	return nil
}

// isParentPatchFinished returns whether the patch has finished with no activated
// tasks left to run. Tasks added to a finished patch don't change its status
// until they start.
func isParentPatchFinished(ctx context.Context, p *patch.Patch) (bool, error) {
	if !p.IsFinished() {
		return false, nil
	}
	hasUnfinishedTasks, err := task.HasActivatedUnfinishedTasksForVersion(ctx, p.Version)
	if err != nil {
		return false, errors.Wrapf(err, "checking for unfinished tasks in version '%s'", p.Version)
	}
	return !hasUnfinishedTasks, nil
}

// parentStatusMatches returns whether a finished parent's status matches the
// status that a trigger alias waits on.
func parentStatusMatches(waitOnStatus, parentStatus string) bool {
	switch waitOnStatus {
	case model.AllStatuses:
		return true
	case evergreen.VersionSucceeded, evergreen.VersionFailed:
		return waitOnStatus == parentStatus
	default:
		return false
	}
}

func (j *patchIntentProcessor) buildCliPatchDoc(ctx context.Context, patchDoc *patch.Patch) error {
	defer func() {
		grip.Error(ctx, message.WrapError(j.intent.SetProcessed(ctx), message.Fields{
			"message":     "could not mark patch intent as processed",
			"intent_id":   j.IntentID,
			"intent_type": j.IntentType,
			"patch_id":    j.PatchID,
			"source":      "patch intents",
			"job":         j.ID(),
		}))
	}()

	projectRef, err := model.FindMergedProjectRef(ctx, patchDoc.Project, patchDoc.Version, true)
	if err != nil {
		return errors.Wrapf(err, "finding project ref '%s'", patchDoc.Project)
	}
	if projectRef == nil {
		return errors.Errorf("project ref '%s' not found", patchDoc.Project)
	}

	// With `evergreen patch-file`, a user can pass a branch name, tag, or
	// short hash instead of a full hash. We must normalize this to a full
	// lowercase hash before storing the patch doc.
	if thirdparty.IsFullCommitSHA(patchDoc.Githash) {
		patchDoc.Githash = strings.ToLower(patchDoc.Githash)
	} else {
		sha, err := resolveCliPatchBaseRevision(ctx, projectRef, patchDoc.Githash)
		if err != nil {
			return err
		}
		patchDoc.Githash = sha
	}

	// Store the resolved SHA on the base diff too, so the agent's reset targets
	// the exact commit even if the branch or tag the user passed moves.
	for i := range patchDoc.Patches {
		if patchDoc.Patches[i].ModuleName == "" {
			patchDoc.Patches[i].Githash = patchDoc.Githash
		}
	}

	if len(patchDoc.Patches) > 0 {
		if patchDoc.Patches[0], err = getModulePatch(ctx, patchDoc.Patches[0]); err != nil {
			return errors.Wrap(err, "getting module patch from GridFS")
		}
	}

	return nil
}

// resolveCliPatchBaseRevision resolves a base revision that isn't a full commit
// hash using git so that it doesn't depend on the GitHub API being available.
// Like the GitHub API, branches take precedence over tags with the same name.
// It falls back to the GitHub API for revisions git can't resolve, such as
// short hashes.
func resolveCliPatchBaseRevision(ctx context.Context, projectRef *model.ProjectRef, revision string) (string, error) {
	sha, gitErr := thirdparty.GitLsRemote(ctx, projectRef.Owner, projectRef.Repo, "refs/heads/"+revision, "refs/tags/"+revision)
	if gitErr == nil {
		return sha, nil
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	commit, err := thirdparty.GetCommitEvent(ctx, projectRef.Owner, projectRef.Repo, revision)
	if err != nil {
		catcher := grip.NewBasicCatcher()
		catcher.Add(gitErr)
		catcher.Add(err)
		return "", errors.Wrapf(catcher.Resolve(), "finding base revision '%s' for project '%s'", revision, projectRef.Id)
	}
	if commit == nil || commit.SHA == nil {
		return "", errors.Errorf("base revision '%s' for project '%s' not found", revision, projectRef.Id)
	}
	return *commit.SHA, nil
}

// getModulePatch reads the patch from GridFS, processes it, and
// stores the resulting summaries in the returned ModulePatch
func getModulePatch(ctx context.Context, modulePatch patch.ModulePatch) (patch.ModulePatch, error) {
	patchContents, err := patch.FetchPatchContents(ctx, modulePatch.PatchSet.PatchFileId)
	if err != nil {
		return modulePatch, errors.Wrap(err, "fetching patch contents")
	}

	modulePatch.ModuleName = ""
	modulePatch.PatchSet.Summary, err = thirdparty.GetPatchSummaries(ctx, patchContents)
	if err != nil {
		return modulePatch, errors.Wrap(err, "getting patch summaries")
	}

	return modulePatch, nil
}

func (j *patchIntentProcessor) buildGithubPatchDoc(ctx context.Context, patchDoc *patch.Patch) (bool, error) {
	flags, err := evergreen.GetServiceFlags(ctx)
	if err != nil {
		return false, errors.Wrap(err, "checking if GitHub PR testing is disabled")
	}
	if flags.GithubPRTestingDisabled {
		grip.InfoWhen(ctx, sometimes.Percent(evergreen.DegradedLoggingPercent), message.Fields{
			"job":     patchIntentJobName,
			"message": "GitHub PR testing is disabled, not processing pull request",

			"intent_type": j.IntentType,
			"intent_id":   j.IntentID,
		})
		return false, errors.New("not processing PR because GitHub PR testing is disabled")
	}
	defer func() {
		grip.Error(ctx, message.WrapError(j.intent.SetProcessed(ctx), message.Fields{
			"message":     "could not mark patch intent as processed",
			"intent_id":   j.IntentID,
			"intent_type": j.IntentType,
			"patch_id":    j.PatchID,
			"source":      "patch intents",
			"job":         j.ID(),
		}))
	}()

	mustBeMemberOfOrg := j.env.Settings().GithubPRCreatorOrg
	if mustBeMemberOfOrg == "" {
		return false, errors.New("GitHub PR testing is not configured correctly because it requires a GitHub org to authenticate against")
	}

	projectRef, err := model.FindOneProjectRefByRepoAndBranchWithPRTesting(ctx, patchDoc.GithubPatchData.BaseOwner,
		patchDoc.GithubPatchData.BaseRepo, patchDoc.GithubPatchData.BaseBranch, j.intent.GetCalledBy())
	if err != nil {
		return false, errors.Wrapf(err, "fetching project ref for repo '%s/%s' with branch '%s'",
			patchDoc.GithubPatchData.BaseOwner, patchDoc.GithubPatchData.BaseRepo,
			patchDoc.GithubPatchData.BaseBranch)
	}
	if projectRef == nil {
		return false, errors.Errorf("project ref for repo '%s/%s' with branch '%s' not found",
			patchDoc.GithubPatchData.BaseOwner, patchDoc.GithubPatchData.BaseRepo,
			patchDoc.GithubPatchData.BaseBranch)
	}

	if triggerAliases := projectRef.GithubPRTriggerAliasesForLabels(patchDoc.GithubPatchData.Labels); len(triggerAliases) > 0 {
		patchDoc.Triggers = patch.TriggerInfo{Aliases: triggerAliases}
	}

	isMember, err := j.isUserAuthorized(ctx, patchDoc, mustBeMemberOfOrg)
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message":     "GitHub API failure",
			"source":      "patch intents",
			"job":         j.ID(),
			"patch_id":    j.PatchID,
			"base_repo":   fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.BaseOwner, patchDoc.GithubPatchData.BaseRepo),
			"head_repo":   fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.HeadOwner, patchDoc.GithubPatchData.HeadRepo),
			"pr_number":   patchDoc.GithubPatchData.PRNumber,
			"intent_type": j.IntentType,
			"intent_id":   j.IntentID,
		}))
		j.gitHubError = gitHubPermissionDenied
		return false, err
	} else if !isMember {
		grip.Debug(ctx, message.Fields{
			"message":     "user unauthorized to start patch",
			"user":        patchDoc.GithubPatchData.Author,
			"source":      "patch intents",
			"job":         j.ID(),
			"patch_id":    j.PatchID,
			"pr_number":   patchDoc.GithubPatchData.PRNumber,
			"head_repo":   fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.HeadOwner, patchDoc.GithubPatchData.HeadRepo),
			"intent_type": j.IntentType,
			"intent_id":   j.IntentID,
		})
	}

	j.user, err = findEvergreenUserForPR(ctx, patchDoc.GithubPatchData.AuthorUID)
	if err != nil {
		return isMember, errors.Wrapf(err, "finding user associated with GitHub UID '%d'", patchDoc.GithubPatchData.AuthorUID)
	}
	patchDoc.Author = j.user.Id
	patchDoc.Project = projectRef.Id
	j.ProjectID = projectRef.Id

	// Skip creating a patch for the superseded commit to avoid testing with the
	// wrong diff; the newer push creates its own intent that builds the correct
	// patch.
	isSuperseded, err := patch.HasNewerGithubIntent(ctx,
		fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.BaseOwner, patchDoc.GithubPatchData.BaseRepo),
		patchDoc.GithubPatchData.PRNumber, patchDoc.GithubPatchData.HeadHash, patchDoc.CreateTime)
	if err != nil {
		// Fall back to building the patch as before rather than failing PR
		// testing because the staleness check could not run.
		grip.Warning(ctx, message.WrapError(err, message.Fields{
			"message":     "could not check if the PR head has moved, building patch anyway",
			"job":         j.ID(),
			"patch_id":    j.PatchID,
			"pr_number":   patchDoc.GithubPatchData.PRNumber,
			"intent_type": j.IntentType,
			"intent_id":   j.IntentID,
			"source":      "patch intents",
		}))
	} else if isSuperseded {
		j.gitHubError = SupersededByNewerPush
		return isMember, errors.New("not creating a patch because the pull request has newer commits")
	}

	patchContent, summaries, err := thirdparty.GetGithubPullRequestDiff(ctx, patchDoc.GithubPatchData)
	if err != nil {
		// Expected error when the PR diff is more than 3000 lines or 300 files.
		if strings.Contains(err.Error(), thirdparty.PRDiffTooLargeErrorMessage) {
			// If the entire diff can't be retrieved, fall back to trying to get
			// just the list of changed files. Having the names of changed files
			// (even if not the entire diff) is important for path filtering.
			return isMember, j.getChangedFilenamesForLargePRs(ctx, patchDoc)
		}

		return isMember, err
	}

	patchFileID := fmt.Sprintf("%s_%s", patchDoc.Id.Hex(), patchDoc.Githash)
	patchDoc.Patches = append(patchDoc.Patches, patch.ModulePatch{
		ModuleName: "",
		Githash:    patchDoc.Githash,
		PatchSet: patch.PatchSet{
			PatchFileId: patchFileID,
			Summary:     summaries,
		},
	})

	if err = db.WriteGridFile(ctx, patch.GridFSPrefix, patchFileID, strings.NewReader(patchContent)); err != nil {
		return isMember, errors.Wrap(err, "writing patch file to DB")
	}

	return isMember, nil
}

// getChangedFilenamesForLargePRs attempts to populate the patch with the list
// of changed filenames when the PR contains too many changes to get the full
// diff. If it can successfully retrieve all changed files, it will populate the
// names of changed files for the patch. The file diffs will not be available
// for the patch, even if this succeeds.
func (j *patchIntentProcessor) getChangedFilenamesForLargePRs(ctx context.Context, patchDoc *patch.Patch) error {
	summaries, err := thirdparty.GetGitHubPullRequestFiles(ctx, patchDoc.GithubPatchData)
	if err != nil {
		return errors.Wrap(err, "getting files for large PR")
	}
	if len(summaries) >= thirdparty.MaxGitHubPRFilesListLength {
		// If the PR is extremely large (>=3k files changed), Evergreen cannot
		// retrieve all of the changed files from GitHub. Rather than partially
		// populating the patch's file list (which can cause bugs), it's
		// preferable to just not show any patch changes at all for such a large
		// PR.
		grip.Warning(ctx, message.Fields{
			"message":     fmt.Sprintf("GitHub PR is very large (>=%d files) and Evergreen cannot retrieve all of its changed files, refusing to set partial list of changed files for the patch. Patch will not have changed files available.", thirdparty.MaxGitHubPRFilesListLength),
			"owner":       patchDoc.GithubPatchData.BaseOwner,
			"repo":        patchDoc.GithubPatchData.BaseRepo,
			"pr_number":   patchDoc.GithubPatchData.PRNumber,
			"num_files":   len(summaries),
			"job":         j.ID(),
			"base_repo":   fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.BaseOwner, patchDoc.GithubPatchData.BaseRepo),
			"patch_id":    j.PatchID,
			"intent_id":   j.IntentID,
			"intent_type": j.IntentType,
		})
		return nil
	}

	patchDoc.Patches = append(patchDoc.Patches, patch.ModulePatch{
		ModuleName: "",
		Githash:    patchDoc.Githash,
		PatchSet: patch.PatchSet{
			// This is intentionally not setting the patch file ID because the
			// GitHub API for listing PR files does not provide enough
			// information to create a diff.
			PatchFileId: "",
			Summary:     summaries,
		},
	})

	return nil
}

// buildGithubMergeDoc populates the merge queue patch document. It returns false if the patch should not be
// created because another patch already exists for the same merge group.
func (j *patchIntentProcessor) buildGithubMergeDoc(ctx context.Context, patchDoc *patch.Patch) (bool, error) {
	defer func() {
		grip.Error(ctx, message.WrapError(j.intent.SetProcessed(ctx), message.Fields{
			"message":     "could not mark patch intent as processed",
			"intent_id":   j.IntentID,
			"intent_type": j.IntentType,
			"patch_id":    j.PatchID,
			"source":      "patch intents",
			"job":         j.ID(),
		}))
	}()

	githubHeadPRURL := thirdparty.BuildGithubHeadPRURL(patchDoc.GithubMergeData.Org, patchDoc.GithubMergeData.Repo, patchDoc.GithubMergeData.HeadBranch)

	baseAttrs := patch.BuildMergeQueueSpanAttributes(
		patchDoc.GithubMergeData.Org,
		patchDoc.GithubMergeData.Repo,
		patchDoc.GithubMergeData.BaseBranch,
		patchDoc.GithubMergeData.HeadSHA,
		githubHeadPRURL,
	)
	baseAttrs = append(baseAttrs, attribute.String(patch.MergeQueueAttrPatchID, j.PatchID.Hex()))
	ctx, span := tracer.Start(ctx, patch.MergeQueuePatchProcessingSpan,
		trace.WithAttributes(baseAttrs...))
	defer span.End()

	projectRef, err := model.FindOneProjectRefWithCommitQueueByOwnerRepoAndBranch(ctx, patchDoc.GithubMergeData.Org,
		patchDoc.GithubMergeData.Repo, patchDoc.GithubMergeData.BaseBranch)
	if err != nil {
		return false, errors.Wrapf(err, "fetching project ref for repo '%s/%s' with branch '%s'",
			patchDoc.GithubMergeData.Org, patchDoc.GithubMergeData.Repo, patchDoc.GithubMergeData.BaseBranch,
		)
	}
	if projectRef == nil {
		j.gitHubError = mergeQueueDisabled
		return false, errors.Errorf("project ref for repo '%s/%s' with branch '%s' and merge queue enabled not found",
			patchDoc.GithubMergeData.Org, patchDoc.GithubMergeData.Repo, patchDoc.GithubMergeData.BaseBranch)
	}

	span.SetAttributes(attribute.String(patch.MergeQueueAttrProjectID, projectRef.Identifier))

	if j.hasDuplicateMergeQueuePatch(ctx, patchDoc, projectRef.Id) {
		return false, nil
	}

	j.user, err = findEvergreenUserForGithubMergeGroup(ctx)
	if err != nil {
		return false, errors.Wrap(err, "finding GitHub merge queue user")
	}
	patchDoc.Author = j.user.Id
	patchDoc.Project = projectRef.Id
	j.ProjectID = projectRef.Id
	patchDoc.Description = makeMergeQueueDescription(patchDoc.GithubMergeData)

	if len(projectRef.GithubMQTriggerAliases) > 0 {
		patchDoc.Triggers = patch.TriggerInfo{Aliases: projectRef.GithubMQTriggerAliases}
	}

	// Get changed files to use for variant filtering.
	if err = j.getChangedFilesForGithubMerge(ctx, patchDoc); err != nil {
		return false, errors.Wrap(err, "getting changed files")
	}

	return true, nil
}

// hasDuplicateMergeQueuePatch reports whether another patch already exists for this merge queue patch's merge
// group. The same merge group can arrive more than once, for example when merge queue recovery creates a patch
// and the delayed GitHub webhook arrives afterwards. A second patch would run every task again and post a
// competing status for the same commit, so callers should skip it without reporting anything to GitHub.
func (j *patchIntentProcessor) hasDuplicateMergeQueuePatch(ctx context.Context, patchDoc *patch.Patch, projectID string) bool {
	// We use the patch intent job's timeout as the grace period because once it has passed, the job that
	// inserted the patch has been cancelled, so an older unfinalized patch is a leftover and shouldn't block a new one.
	existingPatchID, err := patch.FindDuplicateMergeQueuePatchID(ctx, projectID, patchDoc.GithubMergeData.Org,
		patchDoc.GithubMergeData.Repo, patchDoc.GithubMergeData.HeadSHA, j.PatchID, maxPatchIntentJobTime)
	if err != nil {
		grip.Warning(ctx, message.WrapError(err, message.Fields{
			"message":     "could not check for an existing merge queue patch, creating patch anyway",
			"job":         j.ID(),
			"patch_id":    j.PatchID,
			"project_id":  projectID,
			"head_sha":    patchDoc.GithubMergeData.HeadSHA,
			"intent_type": j.IntentType,
			"intent_id":   j.IntentID,
			"source":      "patch intents",
		}))
		return false
	}
	if existingPatchID == "" {
		return false
	}

	trace.SpanFromContext(ctx).SetAttributes(attribute.String(patch.MergeQueueAttrDuplicateOfPatchID, existingPatchID))
	grip.Info(ctx, message.Fields{
		"message":           "skipping duplicate merge queue patch because one already exists for the merge group",
		"job":               j.ID(),
		"patch_id":          j.PatchID,
		"existing_patch_id": existingPatchID,
		"project_id":        projectID,
		"head_sha":          patchDoc.GithubMergeData.HeadSHA,
		"intent_id":         j.IntentID,
		"source":            "patch intents",
	})
	return true
}

func (j *patchIntentProcessor) getChangedFilesForGithubMerge(ctx context.Context, patchDoc *patch.Patch) error {
	summaries, err := thirdparty.GetChangedFilesBetweenCommits(ctx, patchDoc.GithubMergeData.Org, patchDoc.GithubMergeData.Repo, patchDoc.Githash, patchDoc.GithubMergeData.HeadSHA)
	if err != nil {
		return errors.Wrapf(err, "getting changed files for merge queue patch '%s'", patchDoc.Id.Hex())
	}
	patchDoc.Patches = append(patchDoc.Patches, patch.ModulePatch{
		ModuleName: "",
		Githash:    patchDoc.Githash,
		PatchSet: patch.PatchSet{
			Summary: summaries,
		},
	})
	return nil
}

// makeMergeQueueDescription returns a new description for a merge queue patch using the merge group.
func makeMergeQueueDescription(mergeGroup thirdparty.GithubMergeGroup) string {
	headShort := mergeGroup.HeadSHA
	if len(headShort) > 7 {
		headShort = headShort[:7]
	}
	desc := "GitHub Merge Queue: " + mergeGroup.HeadCommit + " (" + headShort + ")"
	if mergeGroup.BaseSHA != "" {
		baseShort := mergeGroup.BaseSHA
		if len(baseShort) > 7 {
			baseShort = baseShort[:7]
		}
		desc += " [merge-base " + baseShort + "]"
	}
	return desc
}

func (j *patchIntentProcessor) buildTriggerPatchDoc(ctx context.Context, patchDoc *patch.Patch) (*model.Project, *model.ParserProject, error) {
	defer func() {
		grip.Error(ctx, message.WrapError(j.intent.SetProcessed(ctx), message.Fields{
			"message":     "could not mark patch intent as processed",
			"intent_id":   j.IntentID,
			"intent_type": j.IntentType,
			"patch_id":    j.PatchID,
			"source":      "patch intents",
			"job":         j.ID(),
		}))
	}()

	intent, ok := j.intent.(*patch.TriggerIntent)
	if !ok {
		return nil, nil, errors.Errorf("programmatic error: expected intent '%s' to be a trigger intent type but instead got '%T'", j.IntentID, j.intent)
	}
	v, project, pp, err := fetchTriggerVersionInfo(ctx, patchDoc)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "getting latest version for project '%s'", patchDoc.Project)
	}

	patchDoc.Githash = v.Revision
	matchingTasks, err := project.VariantTasksForSelectors(ctx, intent.Definitions, patchDoc.GetRequester())
	if err != nil {
		return nil, nil, errors.Wrap(err, "matching tasks to alias definitions")
	}
	if len(matchingTasks) == 0 {
		// Adding to Github error here directly doesn't work, since we need the parent patch to send the
		// error to the Github PR, so instead we return it as an error that we case on.
		return nil, nil, errors.New(noChildPatchTasksOrVariants)
	}

	patchDoc.VariantsTasks = matchingTasks
	if intent.ParentAsModule != "" || patchDoc.Triggers.SameBranchAsParent {
		parentPatch, err := patch.FindOneId(ctx, patchDoc.Triggers.ParentPatch)
		if err != nil {
			return nil, nil, errors.Wrapf(err, "getting parent patch '%s'", patchDoc.Triggers.ParentPatch)
		}
		if parentPatch == nil {
			return nil, nil, errors.Errorf("parent patch '%s' not found", patchDoc.Triggers.ParentPatch)
		}
		if parentPatch.IsGithubPRPatch() {
			patchDoc.GitHubParentPRCheckout = &patch.GitHubParentPRCheckout{
				PRNumber:  parentPatch.GithubPatchData.PRNumber,
				BaseOwner: parentPatch.GithubPatchData.BaseOwner,
				BaseRepo:  parentPatch.GithubPatchData.BaseRepo,
				HeadOwner: parentPatch.GithubPatchData.HeadOwner,
				HeadRepo:  parentPatch.GithubPatchData.HeadRepo,
				HeadHash:  parentPatch.GithubPatchData.HeadHash,
			}
			if patchDoc.Triggers.SameBranchAsParent {
				patchDoc.GitHubParentPRCheckout.ForSource = true
			} else {
				patchDoc.GitHubParentPRCheckout.ForModule = intent.ParentAsModule
			}
		}
		for _, p := range parentPatch.Patches {
			if p.ModuleName == "" {
				moduleName := intent.ParentAsModule
				if patchDoc.Triggers.SameBranchAsParent {
					// If the parent patch uses the same repo and branch as the child project,
					// make the child patch use the same revision and patches as the parent patch.
					patchDoc.Githash = parentPatch.Githash
					moduleName = ""
				}
				patchSet := p.PatchSet
				if parentPatch.IsGithubPRPatch() {
					// GitHub PR diffs are applied on the agent via pull/N/head, not git apply.
					patchSet.Patch = ""
					patchSet.PatchFileId = ""
				}
				patchDoc.Patches = append(patchDoc.Patches, patch.ModulePatch{
					// Apply the parent patch's changes if both child and parent are using the
					// same repo/project/branch
					ModuleName: moduleName,
					PatchSet:   patchSet,
					Githash:    parentPatch.Githash,
				})
				break
			}
		}
	}
	return project, pp, nil
}

func fetchTriggerVersionInfo(ctx context.Context, patchDoc *patch.Patch) (*model.Version, *model.Project, *model.ParserProject, error) {
	if patchDoc.Triggers.DownstreamRevision != "" {
		v, err := model.VersionFindOne(ctx, model.BaseVersionByProjectIdAndRevision(patchDoc.Project, patchDoc.Triggers.DownstreamRevision))
		if err != nil {
			return nil, nil, nil, errors.Wrapf(err, "getting version at revision '%s'", patchDoc.Triggers.DownstreamRevision)
		}
		if v == nil {
			return nil, nil, nil, errors.Errorf("version at revision '%s' not found", patchDoc.Triggers.DownstreamRevision)
		}
		// Opt out of read coalescing: this pp is later mutated via Init and re-upserted, so it must
		// not share the pointer with concurrent readers.
		project, pp, err := model.FindAndTranslateProjectForVersionWithOpts(ctx, evergreen.GetEnvironment().Settings(), v, true, false)
		if err != nil {
			return nil, nil, nil, errors.Wrapf(err, "getting downstream version at revision '%s' to use for patch '%s'", patchDoc.Triggers.DownstreamRevision, patchDoc.Id.Hex())
		}
		return v, project, pp, nil
	}
	v, project, pp, err := model.FindLatestVersionWithValidProject(ctx, patchDoc.Project, true)
	if err != nil {
		return nil, nil, nil, errors.Wrapf(err, "getting downstream version to use for patch '%s'", patchDoc.Id.Hex())
	}
	return v, project, pp, nil
}

func (j *patchIntentProcessor) verifyValidAliases(ctx context.Context, projectId string, aliases []string, configStr string) error {
	if len(aliases) == 0 {
		return nil
	}
	var projectConfig *model.ProjectConfig
	if configStr != "" {
		var err error
		projectConfig, err = model.CreateProjectConfig([]byte(configStr), "")
		if err != nil {
			return errors.Wrap(err, "creating project config")
		}
	}
	for _, alias := range aliases {
		found, err := model.FindAliasInProjectRepoOrProjectConfig(ctx, projectId, alias, projectConfig)
		if err != nil {
			return errors.Wrapf(err, "retrieving aliases for project '%s'", projectId)
		}
		if len(found) == 0 {
			return errors.Errorf("alias '%s' could not be found on project '%s'", alias, projectId)
		}
	}
	return nil
}

func findEvergreenUserForPR(ctx context.Context, githubUID int) (*user.DBUser, error) {
	// try and find a user by GitHub UID
	u, err := user.FindByGithubUID(ctx, githubUID)
	if err != nil {
		return nil, err
	}
	if u != nil {
		return u, nil
	}

	// Otherwise, use the GitHub patch user
	u, err = user.FindOne(ctx, user.ById(evergreen.GithubPatchUser))
	if err != nil {
		return u, errors.Wrap(err, "finding GitHub patch user")
	}
	// and if that user doesn't exist, make it
	if u == nil {
		u = &user.DBUser{
			Id:       evergreen.GithubPatchUser,
			DispName: "GitHub Pull Requests",
			APIKey:   utility.RandomString(),
		}
		if err = u.Insert(ctx); err != nil {
			return nil, errors.Wrap(err, "inserting GitHub patch user")
		}
	}

	return u, err
}

func findEvergreenUserForGithubMergeGroup(ctx context.Context) (*user.DBUser, error) {
	u, err := user.FindOne(ctx, user.ById(evergreen.GithubMergeUser))
	if err != nil {
		return u, errors.Wrap(err, "finding GitHub merge queue user")
	}
	// and if that user doesn't exist, make it
	if u == nil {
		u = &user.DBUser{
			Id:       evergreen.GithubMergeUser,
			DispName: "GitHub Merge Queue",
			APIKey:   utility.RandomString(),
		}
		if err = u.Insert(ctx); err != nil {
			return nil, errors.Wrap(err, "inserting GitHub patch user")
		}
	}

	return u, err
}

func (j *patchIntentProcessor) isUserAuthorized(ctx context.Context, patchDoc *patch.Patch, requiredOrganization string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	githubUserID := patchDoc.GithubPatchData.AuthorUID
	resolvedUser, err := resolveGitHubPRAuthor(ctx, githubUserID)
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"job":        j.ID(),
			"message":    "failed to resolve GitHub PR author",
			"source":     "patch intents",
			"creator_id": githubUserID,
			"base_repo":  fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.BaseOwner, patchDoc.GithubPatchData.BaseRepo),
			"head_repo":  fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.HeadOwner, patchDoc.GithubPatchData.HeadRepo),
			"pr_number":  patchDoc.GithubPatchData.PRNumber,
		}))
		return false, err
	}
	githubUser := resolvedUser.GetLogin()

	// Dependabot and GitHub Actions patches are automatically authorized, but
	// only for same-repo PRs to ensure we never auto-authorize code originating from an external fork.
	isSameRepoPR := strings.EqualFold(patchDoc.GithubPatchData.HeadOwner, patchDoc.GithubPatchData.BaseOwner) &&
		strings.EqualFold(patchDoc.GithubPatchData.HeadRepo, patchDoc.GithubPatchData.BaseRepo)
	if isSameRepoPR && (githubUserID == githubDependabotUserID || githubUserID == githubActionsUserID) {
		grip.Info(ctx, message.Fields{
			"job":       j.ID(),
			"message":   fmt.Sprintf("authorizing patch from special user '%s'", githubUser),
			"source":    "patch intents",
			"base_repo": fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.BaseOwner, patchDoc.GithubPatchData.BaseRepo),
			"head_repo": fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.HeadOwner, patchDoc.GithubPatchData.HeadRepo),
			"pr_number": patchDoc.GithubPatchData.PRNumber,
		})
		return true, nil
	}
	// Checking if the GitHub user is in the organization is more permissive than checking permission level
	// for the owner/repo specified, however this is okay since for the purposes of this check its to run patches.
	isMember, err := githubUserInOrganization(ctx, requiredOrganization, githubUser)
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"job":          j.ID(),
			"message":      "failed to authenticate GitHub PR",
			"source":       "patch intents",
			"creator":      githubUser,
			"required_org": requiredOrganization,
			"base_repo":    fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.BaseOwner, patchDoc.GithubPatchData.BaseRepo),
			"head_repo":    fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.HeadOwner, patchDoc.GithubPatchData.HeadRepo),
			"pr_number":    patchDoc.GithubPatchData.PRNumber,
		}))
		return false, err
	}
	if isMember {
		return isMember, nil
	}

	if resolvedUser.GetType() == "Bot" {
		isAuthorizedForOrg, err := appAuthorizedForOrg(ctx, requiredOrganization, githubUserID)
		if err != nil {
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"job":          j.ID(),
				"message":      "failed to check if user is an authorized app",
				"source":       "patch intents",
				"creator":      githubUser,
				"creator_id":   githubUserID,
				"required_org": requiredOrganization,
				"base_repo":    fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.BaseOwner, patchDoc.GithubPatchData.BaseRepo),
				"head_repo":    fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.HeadOwner, patchDoc.GithubPatchData.HeadRepo),
				"pr_number":    patchDoc.GithubPatchData.PRNumber,
			}))
			return false, err
		}
		if isAuthorizedForOrg {
			return true, nil
		}
	}

	// Verify external collaborators against the base repository.
	hasWritePermission, err := githubUserHasWritePermission(ctx,
		patchDoc.GithubPatchData.BaseOwner, patchDoc.GithubPatchData.BaseRepo, githubUser)
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"job":       j.ID(),
			"message":   "failed to check if user has write permission for repo",
			"source":    "patch intents",
			"creator":   githubUser,
			"base_repo": fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.BaseOwner, patchDoc.GithubPatchData.BaseRepo),
			"head_repo": fmt.Sprintf("%s/%s", patchDoc.GithubPatchData.HeadOwner, patchDoc.GithubPatchData.HeadRepo),
			"pr_number": patchDoc.GithubPatchData.PRNumber,
		}))
	}
	return hasWritePermission, nil
}

func resolveGitHubPRAuthor(ctx context.Context, githubUserID int) (*github.User, error) {
	if githubUserID == 0 {
		return nil, errors.New("GitHub PR author ID is missing")
	}
	resolvedUser, err := getGitHubUserByID(ctx, githubUserID)
	if err != nil {
		return nil, errors.Wrapf(err, "resolving GitHub PR author ID '%d'", githubUserID)
	}
	if resolvedUser.GetLogin() == "" {
		return nil, errors.Errorf("GitHub PR author ID '%d' has no login", githubUserID)
	}
	return resolvedUser, nil
}

func (j *patchIntentProcessor) sendGitHubErrorStatus(ctx context.Context, patchDoc *patch.Patch, intentInfoID string) {
	targetPath := ""
	if intentInfoID != "" {
		targetPath = githubIntentInfoPathPrefix + intentInfoID
	}

	if j.IntentType == patch.GithubIntentType {
		update := NewGithubStatusUpdateJobForProcessingError(
			thirdparty.GithubStatusDefaultContext,
			patchDoc.GithubPatchData.BaseOwner,
			patchDoc.GithubPatchData.BaseRepo,
			patchDoc.GithubPatchData.HeadHash,
			j.gitHubError,
			targetPath,
		)
		update.Run(ctx)
		j.AddError(update.Error())
	} else if j.IntentType == patch.GithubMergeIntentType {
		// For merge queue items, we need to send error statuses for all required checks.
		rules := j.getEvergreenRulesForStatuses(ctx, patchDoc.GithubMergeData.Org, patchDoc.GithubMergeData.Repo, patchDoc.GithubMergeData.BaseBranch)
		for _, rule := range rules {
			update := NewGithubStatusUpdateJobForProcessingError(
				rule,
				patchDoc.GithubMergeData.Org,
				patchDoc.GithubMergeData.Repo,
				patchDoc.GithubMergeData.HeadSHA,
				j.gitHubError,
				targetPath,
			)
			update.Run(ctx)
			j.AddError(update.Error())
		}
	} else {
		j.AddError(errors.Errorf("unexpected intent type '%s'", j.IntentType))
		return
	}
}

func (j *patchIntentProcessor) reportGitHubProcessingError(ctx context.Context, patchDoc *patch.Patch, processingErr error) {
	reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	intentInfoID := j.storeGitHubIntentInfo(reportCtx, processingErr)
	j.sendGitHubErrorStatus(reportCtx, patchDoc, intentInfoID)
}

// storeGitHubIntentInfo stores the error that prevented the GitHub intent from creating a patch and
// returns the stored info's ID. It returns an empty ID if the project is unknown or the info cannot
// be stored.
func (j *patchIntentProcessor) storeGitHubIntentInfo(ctx context.Context, processingErr error) string {
	if j.ProjectID == "" {
		return ""
	}

	intentInfo, err := patch.InsertGitHubIntentInfo(ctx, j.ProjectID, j.IntentID, processingErr.Error())
	if err != nil {
		j.AddError(errors.Wrap(err, "saving GitHub intent info"))
		return ""
	}
	return intentInfo.ID
}

// sendGitHubSuccessMessageForIgnoredVariants sends GitHub success messages for variants that were ignored
// due to path filtering.
func (j *patchIntentProcessor) sendGitHubSuccessMessageForIgnoredVariants(ctx context.Context, patchDoc *patch.Patch, ignoredVariants []string) {
	for _, variant := range ignoredVariants {
		// Create a context that includes the variant name
		variantContext := fmt.Sprintf("%s/%s", thirdparty.GithubStatusDefaultContext, variant)
		var update amboy.Job
		if j.IntentType == patch.GithubIntentType {
			update = NewGithubStatusUpdateJobWithSuccessMessage(
				variantContext,
				patchDoc.GithubPatchData.BaseOwner,
				patchDoc.GithubPatchData.BaseRepo,
				patchDoc.GithubPatchData.HeadHash,
				ignoredFilesForVariant,
			)
		} else if j.IntentType == patch.GithubMergeIntentType {
			update = NewGithubStatusUpdateJobWithSuccessMessage(
				variantContext,
				patchDoc.GithubMergeData.Org,
				patchDoc.GithubMergeData.Repo,
				patchDoc.GithubMergeData.HeadSHA,
				ignoredFilesForVariant,
			)
		} else {
			j.AddError(errors.Errorf("unexpected intent type '%s'", j.IntentType))
			return
		}
		update.Run(ctx)
		j.AddError(update.Error())
	}
}

// sendGitHubSuccessMessages sends a successful status to GitHub with the given message for all
// Evergreen rules configured for the given project.
func (j *patchIntentProcessor) sendGitHubSuccessMessages(ctx context.Context, patchDoc *patch.Patch, projectRef *model.ProjectRef) {
	owner, repo, branch := j.gitHubStatusRuleTarget(patchDoc, projectRef)
	rules := j.getEvergreenRulesForStatuses(ctx, owner, repo, branch)
	for _, rule := range rules {
		var update amboy.Job
		if j.IntentType == patch.GithubIntentType {
			update = NewGithubStatusUpdateJobWithSuccessMessage(
				rule,
				patchDoc.GithubPatchData.BaseOwner,
				patchDoc.GithubPatchData.BaseRepo,
				patchDoc.GithubPatchData.HeadHash,
				ignoredFiles,
			)
		} else if j.IntentType == patch.GithubMergeIntentType {
			update = NewGithubStatusUpdateJobWithSuccessMessage(
				rule,
				patchDoc.GithubMergeData.Org,
				patchDoc.GithubMergeData.Repo,
				patchDoc.GithubMergeData.HeadSHA,
				ignoredFiles,
			)
		} else {
			j.AddError(errors.Errorf("unexpected intent type '%s'", j.IntentType))
			return
		}
		update.Run(ctx)
		j.AddError(update.Error())
	}
}

func (j *patchIntentProcessor) gitHubStatusRuleTarget(patchDoc *patch.Patch, projectRef *model.ProjectRef) (owner, repo, branch string) {
	if j.IntentType == patch.GithubMergeIntentType {
		return patchDoc.GithubMergeData.Org, patchDoc.GithubMergeData.Repo, patchDoc.GithubMergeData.BaseBranch
	}

	return patchDoc.GithubPatchData.BaseOwner, projectRef.Repo, projectRef.Branch
}

// getEvergreenRulesForStatuses returns the rules we want to send Evergreen statuses for.
// If we don't find rules, we'll send the status default context. We log the error but don't
// return it, because we might have permission to send statuses but not to get the rules.
func (j *patchIntentProcessor) getEvergreenRulesForStatuses(ctx context.Context, owner, repo, branch string) []string {
	branchProtectionRules, err := thirdparty.GetEvergreenBranchProtectionRules(ctx, owner, repo, branch)
	grip.Error(ctx, message.WrapError(err, message.Fields{
		"job":      j.ID(),
		"job_type": j.Type,
		"message":  "failed to get branch protection rules",
		"org":      owner,
		"repo":     repo,
		"branch":   branch,
		"patch":    j.PatchID.Hex(),
	}))

	rulesetRules, err := thirdparty.GetEvergreenRulesetRules(ctx, owner, repo, branch)
	grip.Error(ctx, message.WrapError(err, message.Fields{
		"job":      j.ID(),
		"job_type": j.Type,
		"message":  "failed to get ruleset rules",
		"org":      owner,
		"repo":     repo,
		"branch":   branch,
		"patch":    j.PatchID.Hex(),
	}))

	allRules := append([]string{thirdparty.GithubStatusDefaultContext}, branchProtectionRules...)
	allRules = append(allRules, rulesetRules...)

	return utility.UniqueStrings(allRules)
}

// filterOutIgnoredVariants checks which variants should be ignored based on
// their path patterns and the changed files in the patch. If a variant is
// ignored by path filtering but has tasks that are required for cross-variant
// dependencies, those dependencies will not be ignored (in other words,
// dependencies can override path filtering). It removes ignored variants from
// all relevant patch fields and returns the list of ignored variant names.
func (j *patchIntentProcessor) filterOutIgnoredVariants(ctx context.Context, patchDoc *patch.Patch, patchedProject *model.Project) []string {
	ignoredVariants := []string{}
	if j.skipFilteringIgnoredVariants(ctx, patchDoc, patchedProject) {
		return ignoredVariants
	}

	vtsNotIgnored, candidateVTsToIgnore := partitionVariantsByPathFilter(patchDoc, patchedProject)

	filteredVTs := vtsNotIgnored
	if len(candidateVTsToIgnore) > 0 {
		// A task that's not ignored may have a cross-variant dependency on a
		// task in a variant that path filtering would otherwise ignore.
		// Cross-variant dependencies must be preserved regardless of path
		// filtering, so determine which tasks in the ignored variants need to
		// be kept for cross-variant dependencies.
		variantsToNeededTasks := j.getTasksAndDependencies(ctx, patchDoc, patchedProject, vtsNotIgnored)
		for _, vt := range candidateVTsToIgnore {
			neededTasks := variantsToNeededTasks[vt.Variant]
			if len(neededTasks) == 0 {
				// The variant is path-filtered out and none of its tasks are
				// depended on by a non-ignored task, so it's safe to ignore the
				// entire variant.
				ignoredVariants = append(ignoredVariants, vt.Variant)
				continue
			}

			// The variant is path-filtered but holds tasks that a non-ignored
			// task in another variant depends on, so reinstate specifically
			// those tasks (not the entire variant).
			depVT := reinstateDependenciesForVariant(patchedProject, vt, neededTasks)

			filteredVTs = append(filteredVTs, depVT)
		}
	}

	setFilteredVariantsTasks(patchDoc, filteredVTs)

	return ignoredVariants
}

// partitionVariantsByPathFilter splits the patch's variant tasks into those
// that are kept and those that can potentially be ignored. A variant is a
// candidate to be ignored when it has path filters and none of the patch's
// changed files match them.
func partitionVariantsByPathFilter(patchDoc *patch.Patch, patchedProject *model.Project) (vtsNotIgnored, candidateVTsToIgnore []patch.VariantTasks) {
	changedFiles := patchDoc.FilesChanged()
	for _, vt := range patchDoc.VariantsTasks {
		bv := patchedProject.FindBuildVariant(vt.Variant)
		if bv != nil && len(bv.Paths) > 0 && !bv.ChangedFilesMatchPaths(changedFiles) {
			candidateVTsToIgnore = append(candidateVTsToIgnore, vt)
			continue
		}
		vtsNotIgnored = append(vtsNotIgnored, vt)
	}
	return vtsNotIgnored, candidateVTsToIgnore
}

// getTasksAndDependencies returns a map of variants to the set of tasks that
// should run in those variants. This includes:
// 1. the initial set of variants and tasks in vts and
// 2. variants and tasks that are required dependencies of tasks in vts.
func (j *patchIntentProcessor) getTasksAndDependencies(ctx context.Context, patchDoc *patch.Patch, patchedProject *model.Project, vts []patch.VariantTasks) map[string]map[string]bool {
	tvPairs := model.VariantTasksToTVPairs(vts)
	requiredTasksAndDependencies, err := model.IncludeDependencies(patchedProject, tvPairs.ExecTasks, patchDoc.GetRequester(), "", nil)
	grip.Warning(ctx, message.WrapError(err, message.Fields{
		"message":  "error resolving cross-variant dependencies on path-filtered variants",
		"job":      j.ID(),
		"patch_id": patchDoc.Id.Hex(),
	}))

	variantsToNeededTasks := map[string]map[string]bool{}
	for _, pair := range requiredTasksAndDependencies {
		if variantsToNeededTasks[pair.Variant] == nil {
			variantsToNeededTasks[pair.Variant] = map[string]bool{}
		}
		variantsToNeededTasks[pair.Variant][pair.TaskName] = true
	}
	return variantsToNeededTasks
}

// reinstateDependenciesForVariant builds the subset of neededTasksInVariant
// (and their parent display tasks) that are needed as a dependency for a task
// in vt. This includes all regular tasks, execution tasks, and parent display
// tasks needed for dependencies.
// A reinstated display task includes only the minimal set of tasks that are
// needed as dependencies, so not all of display task's execution tasks are
// guaranteed to be included.
func reinstateDependenciesForVariant(patchedProject *model.Project, vt patch.VariantTasks, neededTasksInVariant map[string]bool) patch.VariantTasks {
	depVT := patch.VariantTasks{Variant: vt.Variant}
	for _, t := range vt.Tasks {
		if neededTasksInVariant[t] {
			depVT.Tasks = append(depVT.Tasks, t)
		}
	}

	bv := patchedProject.FindBuildVariant(vt.Variant)
	if bv == nil {
		return depVT
	}
	for _, dt := range vt.DisplayTasks {
		projectDT := bv.GetDisplayTask(dt.Name)
		if projectDT == nil {
			continue
		}
		for _, et := range projectDT.ExecTasks {
			if neededTasksInVariant[et] {
				depVT.DisplayTasks = append(depVT.DisplayTasks, patch.DisplayTask{Name: dt.Name})
				break
			}
		}
	}
	return depVT
}

// setFilteredVariantsTasks updates the patch document to only include the given
// variant tasks, pruning the build variants and tasks that are no longer used.
func setFilteredVariantsTasks(patchDoc *patch.Patch, filteredVTs []patch.VariantTasks) {
	filteredBuildVariants := make([]string, 0, len(filteredVTs))
	usedTasks := map[string]bool{}
	for _, vt := range filteredVTs {
		filteredBuildVariants = append(filteredBuildVariants, vt.Variant)
		for _, t := range vt.Tasks {
			usedTasks[t] = true
		}
		for _, dt := range vt.DisplayTasks {
			usedTasks[dt.Name] = true
		}
	}

	filteredTasks := []string{}
	for _, t := range patchDoc.Tasks {
		if usedTasks[t] {
			filteredTasks = append(filteredTasks, t)
		}
	}

	patchDoc.VariantsTasks = filteredVTs
	patchDoc.BuildVariants = filteredBuildVariants
	patchDoc.Tasks = filteredTasks
}

// skipFilteringIgnoredVariants verifies that the patch should apply filtering, i.e. there are changed files,
// this is a PR or merge queue patch, and path filtering for the merge queue is enabled.
func (j *patchIntentProcessor) skipFilteringIgnoredVariants(ctx context.Context, patchDoc *patch.Patch, patchedProject *model.Project) bool {
	if !patchDoc.IsGithubPRPatch() && !patchDoc.IsMergeQueuePatch() {
		return true
	}
	if patchDoc.IsMergeQueuePatch() {
		// Check project-level setting first.
		if patchedProject != nil && patchedProject.DisableMergeQueuePathFiltering {
			return true
		}
		// Check global service flag.
		flags, err := evergreen.GetServiceFlags(ctx)
		if err != nil {
			grip.Debug(ctx, message.WrapError(err, message.Fields{
				"message":  "failed to get service flags",
				"job":      j.ID(),
				"patch_id": patchDoc.Id.Hex(),
			}))
			return true
		}
		if flags.UseMergeQueuePathFilteringDisabled {
			return true
		}
	}
	if len(patchDoc.FilesChanged()) == 0 {
		grip.Info(ctx, message.Fields{
			"message":     "patch has no changed files, skip path filtering",
			"patch_id":    patchDoc.Id.Hex(),
			"intent_type": j.IntentType,
		})
		// The changed files might be missing if either the patch has no changes
		// or the changes are too large to load from GitHub. If the changed
		// files can't be retrieved, be on the conservative side and don't
		// filter out any variants.
		return true
	}
	return false
}
