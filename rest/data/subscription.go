package data

import (
	"context"
	"fmt"
	"net/http"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/user"
	restModel "github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/evergreen/trigger"
	"github.com/evergreen-ci/gimlet"
	"github.com/mongodb/grip"
	"github.com/pkg/errors"
)

// There are special requirements for the VERSION resource type. Patch requesters should use family triggers
// when possible, while non-patch requesters should use regular triggers. The content of selectors changes based
// on the owner type.
func convertVersionSubscription(ctx context.Context, s *event.Subscription) error {
	var requester string

	if s.OwnerType == event.OwnerTypeProject { // Handle project subscriptions.
		for _, selector := range s.Selectors {
			if selector.Type == event.SelectorRequester {
				requester = selector.Data
				break
			}
		}
	} else if s.OwnerType == event.OwnerTypePerson { // Handle personal subscriptions.
		for _, selector := range s.Selectors {
			if selector.Type == event.SelectorID {
				versionId := selector.Data
				v, err := model.VersionFindOneId(ctx, versionId)
				if err != nil {
					return errors.Wrapf(err, "retrieving version '%s'", versionId)
				}
				if v == nil {
					return errors.Errorf("version '%s' not found", versionId)
				}
				requester = v.Requester
				break
			}
		}
	}

	if evergreen.IsPatchRequester(requester) {
		s.Trigger = trigger.ConvertToFamilyTrigger(s.Trigger)
	}
	return nil
}

// SaveSubscriptions validates and saves the subscriptions on behalf of the
// given user u.
func SaveSubscriptions(ctx context.Context, u *user.DBUser, owner string, subscriptions []restModel.APISubscription, isProjectOwner bool) error {
	dbSubscriptions := []event.Subscription{}
	for _, subscription := range subscriptions {
		dbSubscription, err := subscription.ToService()
		if err != nil {
			return gimlet.ErrorResponse{
				StatusCode: http.StatusBadRequest,
				Message:    errors.Wrap(err, "converting subscription to service model").Error(),
			}
		}
		if event.IsGitHubSubscriberType(dbSubscription.Subscriber.Type) {
			return gimlet.ErrorResponse{
				StatusCode: http.StatusBadRequest,
				Message:    "GitHub subscriber types cannot be created through the API",
			}
		}

		if isProjectOwner {
			dbSubscription.OwnerType = event.OwnerTypeProject
			dbSubscription.Owner = owner
		}

		if dbSubscription.ResourceType == event.ResourceTypeVersion {
			if err = convertVersionSubscription(ctx, &dbSubscription); err != nil {
				return gimlet.ErrorResponse{
					StatusCode: http.StatusInternalServerError,
					Message:    errors.Wrap(err, "converting version subscription").Error(),
				}
			}
		}

		// The run-child-patch subscriber is only ever created internally, from a
		// verified parent/child trigger relationship.
		if dbSubscription.Subscriber.Type == event.RunChildPatchSubscriberType {
			return gimlet.ErrorResponse{
				StatusCode: http.StatusBadRequest,
				Message:    fmt.Sprintf("subscriber type '%s' is reserved for internal use", event.RunChildPatchSubscriberType),
			}
		}

		if !trigger.ValidateTrigger(dbSubscription.ResourceType, dbSubscription.Trigger) {
			return gimlet.ErrorResponse{
				StatusCode: http.StatusBadRequest,
				Message:    fmt.Sprintf("subscription type/trigger is invalid: %s/%s", dbSubscription.ResourceType, dbSubscription.Trigger),
			}
		}

		if dbSubscription.OwnerType == event.OwnerTypePerson && dbSubscription.Owner == "" {
			dbSubscription.Owner = owner // default the current user
		}

		if dbSubscription.OwnerType == event.OwnerTypePerson && dbSubscription.Owner != owner {
			return gimlet.ErrorResponse{
				StatusCode: http.StatusUnauthorized,
				Message:    "cannot change subscriptions for anyone other than yourself",
			}
		}

		if dbSubscription.OwnerType == event.OwnerTypeProject && !isProjectOwner {
			if !u.HasPermission(ctx, gimlet.PermissionOpts{
				Resource:      dbSubscription.Owner,
				ResourceType:  evergreen.ProjectResourceType,
				Permission:    evergreen.PermissionProjectSettings,
				RequiredLevel: evergreen.ProjectSettingsEdit.Value,
			}) {
				return gimlet.ErrorResponse{
					StatusCode: http.StatusUnauthorized,
					Message:    fmt.Sprintf("user '%s' does not have permission to manage subscriptions for project '%s'", u.Username(), dbSubscription.Owner),
				}
			}
		}

		err = dbSubscription.Validate()
		if err != nil {
			return gimlet.ErrorResponse{
				StatusCode: http.StatusBadRequest,
				Message:    errors.Wrap(err, "invalid subscription").Error(),
			}
		}

		if err = authorizeSubscription(ctx, u, dbSubscription); err != nil {
			return err
		}

		dbSubscriptions = append(dbSubscriptions, dbSubscription)

	}

	for _, subscription := range dbSubscriptions {
		if subscription.ID != "" {
			existing, err := event.FindSubscriptionByID(ctx, subscription.ID)
			if err != nil {
				return gimlet.ErrorResponse{
					StatusCode: http.StatusInternalServerError,
					Message:    errors.Wrap(err, "checking subscription ownership").Error(),
				}
			}
			if existing != nil && existing.Owner != subscription.Owner {
				return gimlet.ErrorResponse{
					StatusCode: http.StatusUnauthorized,
					Message:    "cannot modify a subscription owned by another user or project",
				}
			}
		}
	}

	catcher := grip.NewSimpleCatcher()
	for _, subscription := range dbSubscriptions {
		catcher.Add(subscription.Upsert(ctx))
	}
	return catcher.Resolve()
}

// authorizeSubscription checks for subscription permissions. In particular, if
// it's a webhook or Jira ticket subscription, the user must have project
// settings edit permissions and the owner must be the project itself (i.e. it
// can't be a personal subscription for the user).
func authorizeSubscription(ctx context.Context, u *user.DBUser, sub event.Subscription) error {
	if sub.Subscriber.Type != event.EvergreenWebhookSubscriberType && sub.Subscriber.Type != event.JIRAIssueSubscriberType {
		return nil
	}

	if sub.OwnerType != event.OwnerTypeProject {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    fmt.Sprintf("subscriber type '%s' is only supported for project-level subscriptions", sub.Subscriber.Type),
		}
	}
	if sub.Filter.Project == "" {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    fmt.Sprintf("subscriber type '%s' requires the subscription to select a project", sub.Subscriber.Type),
		}
	}
	projectID, err := findProjectOrRepo(ctx, sub.Filter.Project)
	if err != nil {
		return err
	}
	if !u.HasPermission(ctx, gimlet.PermissionOpts{
		Resource:      projectID,
		ResourceType:  evergreen.ProjectResourceType,
		Permission:    evergreen.PermissionProjectSettings,
		RequiredLevel: evergreen.ProjectSettingsEdit.Value,
	}) {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusUnauthorized,
			Message:    fmt.Sprintf("user '%s' does not have permission to create '%s' subscriptions for project '%s'", u.Username(), sub.Subscriber.Type, projectID),
		}
	}
	return nil
}

// findProjectOrRepo returns the ID of the project or repo that the given
// identifier refers to.
func findProjectOrRepo(ctx context.Context, id string) (string, error) {
	pRef, err := model.FindBranchProjectRef(ctx, id)
	if err != nil {
		return "", gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    errors.Wrapf(err, "finding project '%s'", id).Error(),
		}
	}
	if pRef != nil {
		return pRef.Id, nil
	}

	repoRef, err := model.FindOneRepoRef(ctx, id)
	if err != nil {
		return "", gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    errors.Wrapf(err, "finding repo '%s'", id).Error(),
		}
	}
	if repoRef == nil {
		return "", gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("project/repo '%s' not found", id),
		}
	}
	return repoRef.Id, nil
}

// GetSubscriptions returns the subscriptions that belong to a user
func GetSubscriptions(ctx context.Context, owner string, ownerType event.OwnerType) ([]restModel.APISubscription, error) {
	if len(owner) == 0 {
		return nil, gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    "no subscription owner provided",
		}
	}

	subs, err := event.FindSubscriptionsByOwner(ctx, owner, ownerType)
	if err != nil {
		return nil, errors.Wrapf(err, "finding subscriptions for user '%s'", owner)
	}

	apiSubs := make([]restModel.APISubscription, len(subs))

	for i := range subs {
		err = apiSubs[i].BuildFromService(subs[i])
		if err != nil {
			return nil, errors.Wrapf(err, "converting subscription '%s' to API model", subs[i].ID)
		}
	}

	return apiSubs, nil
}

func DeleteSubscriptions(ctx context.Context, owner string, ids []string) error {
	for _, id := range ids {
		subscription, err := event.FindSubscriptionByID(ctx, id)
		if err != nil {
			return gimlet.ErrorResponse{
				StatusCode: http.StatusInternalServerError,
				Message:    err.Error(),
			}
		}
		if subscription == nil {
			return gimlet.ErrorResponse{
				StatusCode: http.StatusNotFound,
				Message:    "subscription not found",
			}
		}
		if subscription.Owner != owner {
			return gimlet.ErrorResponse{
				StatusCode: http.StatusUnauthorized,
				Message:    "cannot delete subscriptions for someone other than yourself",
			}
		}
	}

	catcher := grip.NewBasicCatcher()
	for _, id := range ids {
		catcher.Wrapf(event.RemoveSubscription(ctx, id), "removing subscription '%s'", id)
	}
	return catcher.Resolve()
}
