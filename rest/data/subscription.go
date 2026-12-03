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
// given user u. If isProjectOwner is true, owner is a project or repo ID and
// every subscription is saved as owned by that project or repo, regardless of
// the owner in the subscription itself. In that case, the caller must have
// already checked that u can edit the project or repo's settings.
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

		err = dbSubscription.Validate()
		if err != nil {
			return gimlet.ErrorResponse{
				StatusCode: http.StatusBadRequest,
				Message:    errors.Wrap(err, "invalid subscription").Error(),
			}
		}

		if err = authorizeSubscription(ctx, u, dbSubscription, isProjectOwner); err != nil {
			return err
		}

		dbSubscriptions = append(dbSubscriptions, dbSubscription)

	}

	catcher := grip.NewSimpleCatcher()
	for _, subscription := range dbSubscriptions {
		catcher.Add(subscription.Upsert(ctx))
	}
	return catcher.Resolve()
}

// authorizeSubscription checks that the user is allowed to save the
// subscription. If isProjectOwner is true, it's assumed that the user has edit
// project settings permission in the project that owns the subscription.
func authorizeSubscription(ctx context.Context, u *user.DBUser, sub event.Subscription, isProjectOwner bool) error {
	if err := authorizeSubscriptionOwner(ctx, u, sub, isProjectOwner); err != nil {
		return err
	}
	return validateProjectSubscriptions(sub)
}

// authorizeSubscriptionOwner checks that users only save their own personal
// subscriptions and that saving a project subscription requires permission to
// edit the project's settings. It also checks that the subscription doesn't
// overwrite an existing subscription that belongs to a different owner.
func authorizeSubscriptionOwner(ctx context.Context, u *user.DBUser, sub event.Subscription, isProjectOwner bool) error {
	if sub.OwnerType == event.OwnerTypePerson && sub.Owner != u.Username() {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusUnauthorized,
			Message:    "cannot change subscriptions for anyone other than yourself",
		}
	}

	if sub.OwnerType == event.OwnerTypeProject && !isProjectOwner {
		if !u.HasPermission(ctx, gimlet.PermissionOpts{
			Resource:      sub.Owner,
			ResourceType:  evergreen.ProjectResourceType,
			Permission:    evergreen.PermissionProjectSettings,
			RequiredLevel: evergreen.ProjectSettingsEdit.Value,
		}) {
			return gimlet.ErrorResponse{
				StatusCode: http.StatusUnauthorized,
				Message:    fmt.Sprintf("user '%s' does not have permission to manage subscriptions for project '%s'", u.Username(), sub.Owner),
			}
		}
	}

	if sub.ID == "" {
		return nil
	}
	existing, err := event.FindSubscriptionByID(ctx, sub.ID)
	if err != nil {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    errors.Wrap(err, "checking subscription ownership").Error(),
		}
	}
	if existing != nil && existing.Owner != sub.Owner {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusUnauthorized,
			Message:    "cannot modify a subscription owned by another user or project",
		}
	}
	return nil
}

// validateProjectSubscriptions checks that webhook and Jira ticket
// subscriptions are project-level subscriptions that select the project that
// owns them.
func validateProjectSubscriptions(sub event.Subscription) error {
	if sub.Subscriber.Type != event.EvergreenWebhookSubscriberType && sub.Subscriber.Type != event.JIRAIssueSubscriberType {
		return nil
	}

	if sub.OwnerType != event.OwnerTypeProject {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    fmt.Sprintf("subscriber type '%s' is only supported for project-level subscriptions", sub.Subscriber.Type),
		}
	}
	if sub.Filter.Project != sub.Owner {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    fmt.Sprintf("subscriber type '%s' requires the subscription to select the project '%s' that owns it", sub.Subscriber.Type, sub.Owner),
		}
	}
	return nil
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
