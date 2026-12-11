package trigger

import (
	"context"
	"fmt"

	"github.com/evergreen-ci/evergreen"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/notification"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	restModel "github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/utility"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
)

type patchTriggers struct {
	event    *event.EventLogEntry
	data     *event.PatchEventData
	patch    *patch.Patch
	repoId   string
	uiConfig evergreen.UIConfig

	base
}

func makePatchTriggers() eventHandler {
	t := &patchTriggers{}
	t.base.triggers = map[string]trigger{
		event.TriggerFamilyOutcome: t.patchFamilyOutcome,
		event.TriggerFamilyFailure: t.patchFamilyFailure,
		event.TriggerFamilySuccess: t.patchFamilySuccess,
		event.TriggerOutcome:       t.patchOutcome,
		event.TriggerFailure:       t.patchFailure,
		event.TriggerSuccess:       t.patchSuccess,
		event.TriggerPatchStarted:  t.patchStarted,
	}
	return t
}

func (t *patchTriggers) Fetch(ctx context.Context, e *event.EventLogEntry) error {
	var err error
	if err = t.uiConfig.Get(ctx); err != nil {
		return errors.Wrap(err, "fetching UI config")
	}

	oid := mgobson.ObjectIdHex(e.ResourceId)

	t.patch, err = patch.FindOne(ctx, patch.ById(oid))
	if err != nil {
		return errors.Wrapf(err, "finding patch '%s'", e.ResourceId)
	}
	if t.patch == nil {
		return errors.Errorf("patch '%s' not found", e.ResourceId)
	}
	var ok bool
	t.data, ok = e.Data.(*event.PatchEventData)
	if !ok {
		return errors.Errorf("patch '%s' contains unexpected data with type '%T'", e.ResourceId, e.Data)
	}
	t.event = e

	projectRef, err := model.FindBranchProjectRef(ctx, t.patch.Project)
	if err != nil {
		return errors.Wrapf(err, "finding project ref '%s'", t.patch.Project)
	}
	if projectRef != nil {
		t.repoId = projectRef.RepoRefId
	}

	return nil
}

func (t *patchTriggers) Attributes() event.Attributes {
	owner := []string{t.patch.Author}
	if t.event.EventType == event.PatchChildrenCompletion {
		eventData := t.event.Data.(*event.PatchEventData)
		owner = []string{eventData.Author}
	}
	project := []string{t.patch.Project}
	if t.repoId != "" {
		project = append(project, t.repoId)
	}
	return event.Attributes{
		ID:      []string{t.patch.Id.Hex()},
		Object:  []string{event.ObjectPatch},
		Project: project,
		Owner:   owner,
		Status:  []string{t.patch.Status},
	}
}

func (t *patchTriggers) patchOutcome(ctx context.Context, sub *event.Subscription) (*notification.Notification, error) {
	if !evergreen.IsFinishedVersionStatus(t.data.Status) || t.event.EventType == event.PatchChildrenCompletion {
		return nil, nil
	}

	if sub.Subscriber.Type == event.RunChildPatchSubscriberType {
		target, ok := sub.Subscriber.Target.(*event.ChildPatchSubscriber)
		if !ok {
			return nil, errors.Errorf("target '%s' had unexpected type %T", sub.Subscriber.Target, sub.Subscriber.Target)
		}
		if model.ParentPatchStatusMatches(target.ParentStatus, t.data.Status) {
			suppressable, err := t.isNotificationSuppressableForAbort(ctx, sub)
			if err != nil {
				return nil, errors.Wrapf(err, "getting aborted status for patch '%s'", t.patch.Id.Hex())
			}
			if suppressable {
				return nil, nil
			}
			err = finalizeChildPatch(ctx, sub, t.patch.Id.Hex())

			if err != nil {
				return nil, errors.Wrap(err, "finalizing child patch")
			}
			return nil, nil
		}
	}
	return t.generate(ctx, sub)
}

// isNotificationSuppressableForAbort checks if a user-owned patch was aborted
// and allows the notification to be suppressed. Users generally don't want to
// be informed of the patch completion if it was aborted.
func (t *patchTriggers) isNotificationSuppressableForAbort(ctx context.Context, sub *event.Subscription) (bool, error) {
	if sub.Subscriber.Type == event.GithubMergeSubscriberType {
		// If this is a GitHub merge queue patch and the subscription is for
		// GitHub merge queue status checks, never suppress the notification
		// because the patch still needs to send required status checks back to
		// the GitHub merge queue.
		return false, nil
	}
	if sub.Subscriber.Type == event.GithubPullRequestSubscriberType && t.patch.GithubPatchData.TrunkMergeQueuePR {
		// Trunk merge queue PRs get their status on the PR, and failing fast
		// aborts the rest of the run.
		return false, nil
	}
	versionID := t.patch.Id.Hex()
	v, err := model.VersionFindOneId(ctx, versionID)
	if err != nil {
		return false, errors.Errorf("finding version '%s'", versionID)
	}
	if v == nil {
		return false, errors.Errorf("version '%s' not found", versionID)
	}
	return v.Aborted, nil
}

func (t *patchTriggers) patchFailure(ctx context.Context, sub *event.Subscription) (*notification.Notification, error) {
	if t.data.Status != evergreen.VersionFailed || t.event.EventType == event.PatchChildrenCompletion {
		return nil, nil
	}

	return t.generate(ctx, sub)
}

// finalizeChildPatch finalizes the subscription's target patch. parentPatchID is the patch
// that the event fired for; only a child of that patch may be finalized here.
func finalizeChildPatch(ctx context.Context, sub *event.Subscription, parentPatchID string) error {
	target, ok := sub.Subscriber.Target.(*event.ChildPatchSubscriber)
	if !ok {
		return errors.Errorf("target '%s' had unexpected type %T", sub.Subscriber.Target, sub.Subscriber.Target)
	}
	childPatch, err := patch.FindOneId(ctx, target.ChildPatchId)
	if err != nil {
		return errors.Wrap(err, "finding child patch")
	}
	if childPatch == nil {
		return errors.Errorf("child patch '%s' not found", target.ChildPatchId)
	}
	if !childPatch.IsChild() || childPatch.Triggers.ParentPatch != parentPatchID {
		return errors.Errorf("patch '%s' is not a child of patch '%s'", childPatch.Id.Hex(), parentPatchID)
	}
	// Return if patch is already finalized
	if childPatch.Version != "" {
		return nil
	}

	ctx, cancel := evergreen.GetEnvironment().Context()
	defer cancel()

	if _, err := model.FinalizePatch(ctx, childPatch, childPatch.GetRequester(), nil); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message":       "Failed to finalize patch document",
			"source":        target.Requester,
			"patch_id":      childPatch.Id,
			"variants":      childPatch.BuildVariants,
			"tasks":         childPatch.Tasks,
			"variant_tasks": childPatch.VariantsTasks,
			"alias":         childPatch.Alias,
		}))
		return err
	}
	return nil
}

func (t *patchTriggers) patchSuccess(ctx context.Context, sub *event.Subscription) (*notification.Notification, error) {
	if t.data.Status != evergreen.VersionSucceeded || t.event.EventType == event.PatchChildrenCompletion {
		return nil, nil
	}

	return t.generate(ctx, sub)
}

func (t *patchTriggers) patchStarted(ctx context.Context, sub *event.Subscription) (*notification.Notification, error) {
	if t.data.Status != evergreen.VersionStarted {
		return nil, nil
	}

	return t.generate(ctx, sub)
}

func (t *patchTriggers) makeData(ctx context.Context, sub *event.Subscription) (*commonTemplateData, error) {
	api := restModel.APIPatch{}
	if err := api.BuildFromService(ctx, *t.patch, &restModel.APIPatchArgs{
		IncludeProjectIdentifier: true,
	}); err != nil {
		return nil, errors.Wrap(err, "building patch args from service model")
	}
	projectName := t.patch.Project
	if api.ProjectIdentifier != nil {
		projectName = utility.FromStringPtr(api.ProjectIdentifier)
	}

	// For child patches, we only want to look at its own status because the collective status will be affected
	// by other child patches' and the parent's status
	collectiveStatus := t.data.Status
	githubState, githubDescription := patch.GetGitHubStateAndDescription(collectiveStatus, t.patch.StartTime, t.patch.FinishTime)
	if t.patch.IsParent() {
		childPatches, err := patch.Find(ctx, patch.ByStringIds(ctx, t.patch.Triggers.ChildPatches))
		if err != nil {
			return nil, errors.Wrapf(err, "getting child patches for patch '%s'", t.patch.Id)
		}
		collective, err := patch.GetCollectiveGitHubStatus(ctx, t.patch, childPatches)
		if err != nil {
			return nil, errors.Wrapf(err, "getting collective status for patch '%s'", t.patch.Id)
		}
		collectiveStatus = collective.Status
		githubState, githubDescription = collective.State, collective.Description
	}

	grip.NoticeWhen(ctx, collectiveStatus != t.data.Status, message.Fields{
		"message":                 "patch's current collective status does not match the patch event data's status",
		"patch_collective_status": collectiveStatus,
		"patch_status":            t.patch.Status,
		"patch_event_status":      t.data.Status,
		"patch":                   t.patch.Id.Hex(),
		"subscription":            sub.ID,
	})

	data := commonTemplateData{
		ID:                t.patch.Id.Hex(),
		EventID:           t.event.ID,
		SubscriptionID:    sub.ID,
		DisplayName:       t.patch.Id.Hex(),
		Description:       t.patch.Description,
		Object:            event.ObjectPatch,
		Project:           projectName,
		PastTenseStatus:   collectiveStatus,
		apiModel:          &api,
		githubState:       githubState,
		githubDescription: githubDescription,
	}

	if t.patch.IsChild() {
		githubContext, err := t.getGithubContext(ctx, projectName)
		if err != nil {
			return nil, errors.Wrapf(err, "getting GitHub context for patch '%s'", t.patch.Id)
		}
		data.githubContext = githubContext
		data.URL = versionLink(
			versionLinkInput{
				uiBase:    t.uiConfig.UIv2Url,
				versionID: t.patch.Triggers.ParentPatch,
				hasPatch:  false,
				isChild:   true,
			},
		)
	} else {
		data.githubContext = thirdparty.GithubStatusDefaultContext
		data.URL = versionLink(
			versionLinkInput{
				uiBase:    t.uiConfig.Url,
				versionID: t.patch.Version,
				hasPatch:  true,
				isChild:   false,
			},
		)
	}

	slackColor := evergreenFailColor
	if collectiveStatus == evergreen.VersionSucceeded {
		data.PastTenseStatus = "succeeded"
		slackColor = evergreenSuccessColor
	}

	if t.patch.IsGithubPRPatch() {
		data.slack = append(data.slack, message.SlackAttachment{
			Title:     "GitHub Pull Request",
			TitleLink: fmt.Sprintf("https://github.com/%s/%s/pull/%d#partial-pull-merging", t.patch.GithubPatchData.BaseOwner, t.patch.GithubPatchData.BaseRepo, t.patch.GithubPatchData.PRNumber),
			Color:     slackColor,
		})
	}

	tasks, err := task.Find(ctx, task.ByVersionWithChildTasks(t.patch.Id.Hex()))
	if err != nil {
		return nil, errors.Wrapf(err, "getting tasks for patch '%s'", t.patch.Id)
	}
	if tasks == nil {
		return nil, errors.Errorf("no tasks found for patch '%s'", t.patch.Id)
	}
	_, makespan := task.GetFormattedTimeSpent(tasks)

	data.slack = append(data.slack, message.SlackAttachment{
		Title:     "Evergreen Patch",
		TitleLink: data.URL,
		Text:      t.patch.Description,
		Color:     slackColor,
		Fields: []*message.SlackAttachmentField{
			{
				Title: "Time Taken",
				Value: makespan,
			},
		},
	})
	return &data, nil
}

func (t *patchTriggers) generate(ctx context.Context, sub *event.Subscription) (*notification.Notification, error) {
	data, err := t.makeData(ctx, sub)
	if err != nil {
		return nil, errors.Wrap(err, "collecting patch data")
	}

	payload, err := makeCommonPayload(sub, t.Attributes(), data)
	if err != nil {
		return nil, errors.Wrap(err, "building notification")
	}
	if payload == nil {
		return nil, nil
	}
	n, err := notification.New(t.event.ID, sub.Trigger, &sub.Subscriber, payload)
	if err != nil {
		return nil, err
	}
	if isGitHubStatusSubscriber(sub.Subscriber.Type) {
		// Child patch statuses are reported on the parent patch's PR or merge group.
		n.Metadata.PatchID = t.patch.Id.Hex()
		if t.patch.IsChild() {
			n.Metadata.PatchID = t.patch.Triggers.ParentPatch
		}
	}
	return n, nil
}

func (t *patchTriggers) getGithubContext(ctx context.Context, projectIdentifier string) (string, error) {
	parentPatch, err := patch.FindOneId(ctx, t.patch.Triggers.ParentPatch)
	if err != nil {
		return "", errors.Wrapf(err, "getting parent patch '%s'", t.patch.Triggers.ParentPatch)
	}
	if parentPatch == nil {
		return "", errors.Errorf("parent patch '%s' not found", t.patch.Triggers.ParentPatch)
	}
	childPatches, err := patch.Find(ctx, patch.ByStringIds(ctx, parentPatch.Triggers.ChildPatches).WithFields(patch.ProjectKey))
	if err != nil {
		return "", errors.Wrapf(err, "finding child patches of parent patch '%s'", parentPatch.Id.Hex())
	}
	return patch.GetGithubContextForChildPatch(projectIdentifier, parentPatch, t.patch, childPatches)
}

func (t *patchTriggers) patchFamilyOutcome(ctx context.Context, sub *event.Subscription) (*notification.Notification, error) {
	if !evergreen.IsFinishedVersionStatus(t.data.Status) {
		return nil, nil
	}
	if t.event.EventType != event.PatchChildrenCompletion {
		return nil, nil
	}

	suppressable, err := t.isNotificationSuppressableForAbort(ctx, sub)
	if err != nil {
		return nil, errors.Wrapf(err, "getting aborted status for patch '%s'", t.patch.Id.Hex())
	}
	if suppressable {
		return nil, nil
	}

	return t.generate(ctx, sub)
}

func (t *patchTriggers) patchFamilySuccess(ctx context.Context, sub *event.Subscription) (*notification.Notification, error) {
	if !evergreen.IsFinishedVersionStatus(t.data.Status) || t.event.EventType != event.PatchChildrenCompletion {
		return nil, nil
	}

	return t.generate(ctx, sub)
}

func (t *patchTriggers) patchFamilyFailure(ctx context.Context, sub *event.Subscription) (*notification.Notification, error) {
	if t.data.Status != evergreen.VersionFailed || t.event.EventType != event.PatchChildrenCompletion {
		return nil, nil
	}
	return t.generate(ctx, sub)
}
