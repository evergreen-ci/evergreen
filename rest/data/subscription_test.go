package data

import (
	"net/http"
	"testing"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	restModel "github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetSubscriptions(t *testing.T) {
	assert := assert.New(t)
	assert.NoError(db.ClearCollections(event.SubscriptionsCollection))

	subs := []event.Subscription{
		{
			ID:           mgobson.NewObjectId().Hex(),
			Owner:        "someone",
			OwnerType:    event.OwnerTypePerson,
			ResourceType: event.ResourceTypePatch,
			Trigger:      "outcome",
			Selectors: []event.Selector{
				{
					Type: "id",
					Data: "1234",
				},
			},
			Subscriber: event.Subscriber{
				Type:   event.EmailSubscriberType,
				Target: "a@domain.invalid",
			},
		},
		{
			ID:           mgobson.NewObjectId().Hex(),
			Owner:        "someoneelse",
			OwnerType:    event.OwnerTypePerson,
			ResourceType: event.ResourceTypePatch,
			Trigger:      "outcomeelse",
			Selectors: []event.Selector{
				{
					Type: "id",
					Data: "1234",
				},
			},
			Subscriber: event.Subscriber{
				Type:   event.EmailSubscriberType,
				Target: "a@domain.invalid",
			},
		},
	}

	for i := range subs {
		assert.NoError(subs[i].Upsert(t.Context()))
	}

	apiSubs, err := GetSubscriptions(t.Context(), "someone", event.OwnerTypePerson)
	assert.NoError(err)
	assert.Len(apiSubs, 1)

	apiSubs, err = GetSubscriptions(t.Context(), "someoneelse", event.OwnerTypePerson)
	assert.NoError(err)
	assert.Len(apiSubs, 1)

	apiSubs, err = GetSubscriptions(t.Context(), "who", event.OwnerTypePerson)
	assert.NoError(err)
	assert.Empty(apiSubs)

	apiSubs, err = GetSubscriptions(t.Context(), "", event.OwnerTypePerson)
	assert.EqualError(err, "400 (Bad Request): no subscription owner provided")
	assert.Empty(apiSubs)
}

func TestConvertVersionSubscription(t *testing.T) {
	for name, test := range map[string]func(t *testing.T){
		"ProjectSubscription": func(t *testing.T) {
			subscription := event.Subscription{
				ResourceType: event.ResourceTypeVersion,
				Trigger:      event.TriggerFailure,
				Owner:        "project",
				OwnerType:    event.OwnerTypeProject,
				Selectors: []event.Selector{
					{
						Type: event.SelectorRequester,
						Data: evergreen.PatchVersionRequester,
					},
				},
				Subscriber: event.Subscriber{
					Type:   event.EmailSubscriberType,
					Target: "a@domain.invalid",
				},
			}
			assert.NoError(t, convertVersionSubscription(t.Context(), &subscription))
			assert.Equal(t, event.TriggerFamilyFailure, subscription.Trigger)
		},
		"PersonalSubscription": func(t *testing.T) {
			subscription := event.Subscription{
				ResourceType: event.ResourceTypeVersion,
				Trigger:      event.TriggerFailure,
				Owner:        "me",
				OwnerType:    event.OwnerTypePerson,
				Selectors: []event.Selector{
					{
						Type: event.SelectorObject,
						Data: event.ObjectVersion,
					},
					{
						Type: event.SelectorID,
						Data: "version_id",
					},
				},
				Subscriber: event.Subscriber{
					Type:   event.EmailSubscriberType,
					Target: "a@domain.invalid",
				},
			}
			assert.NoError(t, convertVersionSubscription(t.Context(), &subscription))
			assert.Equal(t, event.TriggerFamilyFailure, subscription.Trigger)
		},
		"PersonalSubscriptionVersionNotFound": func(t *testing.T) {
			subscription := event.Subscription{
				ResourceType: event.ResourceTypeVersion,
				Trigger:      event.TriggerFailure,
				Owner:        "me",
				OwnerType:    event.OwnerTypePerson,
				Selectors: []event.Selector{
					{
						Type: event.SelectorObject,
						Data: event.ObjectVersion,
					},
					{
						Type: event.SelectorID,
						Data: "version_1",
					},
				},
				Subscriber: event.Subscriber{
					Type:   event.EmailSubscriberType,
					Target: "a@domain.invalid",
				},
			}
			assert.Error(t, convertVersionSubscription(t.Context(), &subscription))
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, db.ClearCollections(event.SubscriptionsCollection, model.VersionCollection))

			v := &model.Version{
				Id:        "version_id",
				Requester: evergreen.GithubPRRequester,
			}
			require.NoError(t, v.Insert(t.Context()))

			test(t)
		})
	}
}

func TestSaveProjectSubscriptions(t *testing.T) {
	testUser := &user.DBUser{
		Id: "me",
	}
	for name, test := range map[string]func(t *testing.T){
		"InvalidSubscription": func(t *testing.T) {
			subscription := restModel.APISubscription{
				ResourceType: utility.ToStringPtr(event.ResourceTypeTask),
				Trigger:      utility.ToStringPtr(event.TriggerOutcome),
				Owner:        utility.ToStringPtr("project"),
				OwnerType:    utility.ToStringPtr(string(event.OwnerTypeProject)),
				Selectors: []restModel.APISelector{
					{
						Type: utility.ToStringPtr(event.SelectorObject),
						Data: utility.ToStringPtr(""),
					},
				},
				Subscriber: restModel.APISubscriber{
					Type:   utility.ToStringPtr(event.EmailSubscriberType),
					Target: "a@domain.invalid",
				},
			}
			assert.Error(t, SaveSubscriptions(t.Context(), testUser, utility.FromStringPtr(subscription.Owner), []restModel.APISubscription{subscription}, true))
		},
		"VersionRequesterSubscription": func(t *testing.T) {
			subscription := restModel.APISubscription{
				ResourceType: utility.ToStringPtr(event.ResourceTypeVersion),
				Trigger:      utility.ToStringPtr(event.TriggerOutcome),
				Owner:        utility.ToStringPtr("project"),
				OwnerType:    utility.ToStringPtr(string(event.OwnerTypeProject)),
				Selectors: []restModel.APISelector{
					{
						Type: utility.ToStringPtr(event.SelectorRequester),
						Data: utility.ToStringPtr(evergreen.AdHocRequester),
					},
				},
				Subscriber: restModel.APISubscriber{
					Type:   utility.ToStringPtr(event.EmailSubscriberType),
					Target: "a@domain.invalid",
				},
			}
			assert.NoError(t, SaveSubscriptions(t.Context(), testUser,
				utility.FromStringPtr(subscription.Owner),
				[]restModel.APISubscription{subscription},
				true))

			dbSubs, err := GetSubscriptions(t.Context(), utility.FromStringPtr(subscription.Owner), event.OwnerTypeProject)
			assert.NoError(t, err)
			require.Len(t, dbSubs, 1)
			require.Equal(t, event.TriggerOutcome, utility.FromStringPtr(dbSubs[0].Trigger))
		},
		"PatchRequesterSubscription": func(t *testing.T) {
			subscription := restModel.APISubscription{
				ResourceType: utility.ToStringPtr(event.ResourceTypeVersion),
				Trigger:      utility.ToStringPtr(event.TriggerOutcome),
				Owner:        utility.ToStringPtr("project"),
				OwnerType:    utility.ToStringPtr(string(event.OwnerTypeProject)),
				Selectors: []restModel.APISelector{
					{
						Type: utility.ToStringPtr(event.SelectorRequester),
						Data: utility.ToStringPtr(evergreen.GithubPRRequester),
					},
				},
				Subscriber: restModel.APISubscriber{
					Type:   utility.ToStringPtr(event.EmailSubscriberType),
					Target: "a@domain.invalid",
				},
			}
			assert.NoError(t, SaveSubscriptions(t.Context(), testUser,
				utility.FromStringPtr(subscription.Owner),
				[]restModel.APISubscription{subscription},
				true))

			dbSubs, err := GetSubscriptions(t.Context(), utility.FromStringPtr(subscription.Owner), event.OwnerTypeProject)
			assert.NoError(t, err)
			require.Len(t, dbSubs, 1)
			require.Equal(t, event.TriggerFamilyOutcome, utility.FromStringPtr(dbSubs[0].Trigger))
		},
		"ModifyExistingSubscription": func(t *testing.T) {
			subscription := restModel.APISubscription{
				ID:           utility.ToStringPtr("existing_subscription"),
				ResourceType: utility.ToStringPtr(event.ResourceTypeTask),
				Trigger:      utility.ToStringPtr(event.TriggerOutcome),
				Owner:        utility.ToStringPtr("existing_subscription_project"),
				OwnerType:    utility.ToStringPtr(string(event.OwnerTypeProject)),
				Selectors: []restModel.APISelector{
					{
						Type: utility.ToStringPtr(event.SelectorObject),
						Data: utility.ToStringPtr(event.ObjectTask),
					},
					{
						Type: utility.ToStringPtr(event.SelectorID),
						Data: utility.ToStringPtr("task-1"),
					},
				},
				Subscriber: restModel.APISubscriber{
					Type:   utility.ToStringPtr(event.EmailSubscriberType),
					Target: "a@domain.invalid",
				},
			}
			newData := utility.ToStringPtr("5678")
			subscription.Selectors[0].Data = newData
			assert.NoError(t, SaveSubscriptions(t.Context(), testUser, utility.FromStringPtr(subscription.Owner), []restModel.APISubscription{subscription}, true))

			dbSubs, err := GetSubscriptions(t.Context(), utility.FromStringPtr(subscription.Owner), event.OwnerTypeProject)
			assert.NoError(t, err)
			require.Len(t, dbSubs, 1)
			require.Equal(t, dbSubs[0].Selectors[0].Data, newData)
		},
		"DisallowedSubscription": func(t *testing.T) {
			subscription := restModel.APISubscription{
				ResourceType: utility.ToStringPtr(event.ResourceTypeTask),
				Trigger:      utility.ToStringPtr(event.TriggerOutcome),
				Owner:        utility.ToStringPtr("project"),
				OwnerType:    utility.ToStringPtr(string(event.OwnerTypeProject)),
				Selectors:    []restModel.APISelector{},
				Subscriber: restModel.APISubscriber{
					Type:   utility.ToStringPtr(event.JIRACommentSubscriberType),
					Target: "ticket",
				},
			}
			assert.Error(t, SaveSubscriptions(t.Context(), testUser, utility.FromStringPtr(subscription.Owner), []restModel.APISubscription{subscription}, true))
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, db.ClearCollections(event.SubscriptionsCollection))
			projectSubscription := event.Subscription{
				ID:           "existing_subscription",
				Owner:        "existing_subscription_project",
				OwnerType:    event.OwnerTypeProject,
				ResourceType: event.ResourceTypeTask,
				Trigger:      event.TriggerOutcome,
				Selectors: []event.Selector{
					{
						Type: event.SelectorObject,
						Data: event.ObjectTask,
					},
					{
						Type: event.SelectorID,
						Data: "task-1",
					},
				},
				Subscriber: event.Subscriber{
					Type:   event.EmailSubscriberType,
					Target: "a@domain.invalid",
				},
			}
			assert.NoError(t, projectSubscription.Upsert(t.Context()))
			test(t)
		})
	}
}

func TestSaveTaskSubscriptions(t *testing.T) {
	testUser := &user.DBUser{
		Id: "me",
	}
	for name, test := range map[string]func(t *testing.T){
		"ValidSubscription": func(t *testing.T) {
			subscription := restModel.APISubscription{
				ResourceType: utility.ToStringPtr(event.ResourceTypeTask),
				Trigger:      utility.ToStringPtr(event.TriggerOutcome),
				Owner:        utility.ToStringPtr("me"),
				OwnerType:    utility.ToStringPtr(string(event.OwnerTypePerson)),
				Selectors: []restModel.APISelector{
					{
						Type: utility.ToStringPtr(event.SelectorObject),
						Data: utility.ToStringPtr(event.ObjectTask),
					},
					{
						Type: utility.ToStringPtr(event.SelectorID),
						Data: utility.ToStringPtr("task-1"),
					},
				},
				Subscriber: restModel.APISubscriber{
					Type:   utility.ToStringPtr(event.EmailSubscriberType),
					Target: "a@domain.invalid",
				},
			}
			assert.NoError(t, SaveSubscriptions(t.Context(), testUser, "me", []restModel.APISubscription{subscription}, false))
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, db.ClearCollections(event.SubscriptionsCollection))
			test(t)
		})
	}
}

func TestSaveVersionSubscriptions(t *testing.T) {
	testUser := &user.DBUser{
		Id: "me",
	}
	for name, test := range map[string]func(t *testing.T){
		"VersionRequester": func(t *testing.T) {
			subscription := restModel.APISubscription{
				ResourceType: utility.ToStringPtr(event.ResourceTypeVersion),
				Trigger:      utility.ToStringPtr(event.TriggerOutcome),
				Owner:        utility.ToStringPtr("me"),
				OwnerType:    utility.ToStringPtr(string(event.OwnerTypePerson)),
				Selectors: []restModel.APISelector{
					{
						Type: utility.ToStringPtr(event.SelectorObject),
						Data: utility.ToStringPtr(event.ObjectVersion),
					},
					{
						Type: utility.ToStringPtr(event.SelectorID),
						Data: utility.ToStringPtr("version-1"),
					},
				},
				Subscriber: restModel.APISubscriber{
					Type:   utility.ToStringPtr(event.EmailSubscriberType),
					Target: "a@domain.invalid",
				},
			}
			assert.NoError(t, SaveSubscriptions(t.Context(), testUser, "me", []restModel.APISubscription{subscription}, false))

			dbSubs, err := GetSubscriptions(t.Context(), "me", event.OwnerTypePerson)
			assert.NoError(t, err)
			require.Len(t, dbSubs, 1)
			require.Equal(t, event.TriggerOutcome, utility.FromStringPtr(dbSubs[0].Trigger))
		},
		"PatchRequester": func(t *testing.T) {
			subscription := restModel.APISubscription{
				ResourceType: utility.ToStringPtr(event.ResourceTypeVersion),
				Trigger:      utility.ToStringPtr(event.TriggerOutcome),
				Owner:        utility.ToStringPtr("me"),
				OwnerType:    utility.ToStringPtr(string(event.OwnerTypePerson)),
				Selectors: []restModel.APISelector{
					{
						Type: utility.ToStringPtr(event.SelectorObject),
						Data: utility.ToStringPtr(event.ObjectVersion),
					},
					{
						Type: utility.ToStringPtr(event.SelectorID),
						Data: utility.ToStringPtr("version-2"),
					},
				},
				Subscriber: restModel.APISubscriber{
					Type:   utility.ToStringPtr(event.EmailSubscriberType),
					Target: "a@domain.invalid",
				},
			}
			assert.NoError(t, SaveSubscriptions(t.Context(), testUser, "me", []restModel.APISubscription{subscription}, false))

			dbSubs, err := GetSubscriptions(t.Context(), "me", event.OwnerTypePerson)
			assert.NoError(t, err)
			require.Len(t, dbSubs, 1)
			require.Equal(t, event.TriggerFamilyOutcome, utility.FromStringPtr(dbSubs[0].Trigger))
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, db.ClearCollections(event.SubscriptionsCollection, model.VersionCollection))

			v1 := &model.Version{
				Id:        "version-1",
				Requester: evergreen.AdHocRequester,
			}
			require.NoError(t, v1.Insert(t.Context()))

			v2 := &model.Version{
				Id:        "version-2",
				Requester: evergreen.PatchVersionRequester,
			}
			require.NoError(t, v2.Insert(t.Context()))

			test(t)
		})
	}
}

func TestSaveSubscriptionsRejectsOtherOwnersSubscription(t *testing.T) {
	require.NoError(t, db.ClearCollections(event.SubscriptionsCollection))

	victimSub := event.Subscription{
		ID:           "victim-sub-id",
		Owner:        "victim-user",
		OwnerType:    event.OwnerTypePerson,
		ResourceType: event.ResourceTypePatch,
		Trigger:      event.TriggerOutcome,
		Selectors:    []event.Selector{{Type: event.SelectorID, Data: "1234"}},
		Filter:       event.Filter{ID: "1234"},
		Subscriber: event.Subscriber{
			Type:   event.EmailSubscriberType,
			Target: "victim@domain.invalid",
		},
	}
	require.NoError(t, victimSub.Upsert(t.Context()))

	attackerSubscription := restModel.APISubscription{
		ID:           utility.ToStringPtr("victim-sub-id"),
		ResourceType: utility.ToStringPtr(event.ResourceTypePatch),
		Trigger:      utility.ToStringPtr(event.TriggerOutcome),
		Owner:        utility.ToStringPtr("attacker-user"),
		OwnerType:    utility.ToStringPtr(string(event.OwnerTypePerson)),
		Selectors: []restModel.APISelector{
			{
				Type: utility.ToStringPtr(event.SelectorID),
				Data: utility.ToStringPtr("1234"),
			},
		},
		Subscriber: restModel.APISubscriber{
			Type:   utility.ToStringPtr(event.EmailSubscriberType),
			Target: "attacker@domain.invalid",
		},
	}
	attacker := &user.DBUser{
		Id: "attacker-user",
	}
	err := SaveSubscriptions(t.Context(), attacker, "attacker-user", []restModel.APISubscription{attackerSubscription}, false)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cannot modify a subscription owned by another user or project")
}

func TestSaveSubscriptionsRejectsRunChildPatchSubscriber(t *testing.T) {
	require.NoError(t, db.ClearCollections(event.SubscriptionsCollection))

	subscription := restModel.APISubscription{
		ResourceType: utility.ToStringPtr(event.ResourceTypePatch),
		Trigger:      utility.ToStringPtr(event.TriggerOutcome),
		Owner:        utility.ToStringPtr("regular-user"),
		OwnerType:    utility.ToStringPtr(string(event.OwnerTypePerson)),
		Selectors: []restModel.APISelector{
			{
				Type: utility.ToStringPtr(event.SelectorObject),
				Data: utility.ToStringPtr(event.ObjectPatch),
			},
		},
		Subscriber: restModel.APISubscriber{
			Type: utility.ToStringPtr(event.RunChildPatchSubscriberType),
			Target: map[string]any{
				"parent_status":  "*",
				"child_patch_id": "5aab4514f27e4f9984646d97",
				"requester":      evergreen.TriggerRequester,
			},
		},
	}

	regularUser := &user.DBUser{
		Id: "regular-user",
	}
	err := SaveSubscriptions(t.Context(), regularUser, "regular-user", []restModel.APISubscription{subscription}, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "reserved for internal use")

	subs, err := event.FindSubscriptionsByOwner(t.Context(), "regular-user", event.OwnerTypePerson)
	assert.NoError(t, err)
	assert.Empty(t, subs)
}

func TestSaveProjectSubscriptionAuthorization(t *testing.T) {
	env := testutil.NewEnvironment(t.Context(), t)
	rm := env.RoleManager()

	require.NoError(t, db.ClearCollections(event.SubscriptionsCollection, user.Collection, evergreen.ScopeCollection, evergreen.RoleCollection))
	require.NoError(t, db.CreateCollections(evergreen.ScopeCollection))

	require.NoError(t, rm.AddScope(t.Context(), gimlet.Scope{
		ID:        "project_scope",
		Resources: []string{"my-project"},
		Type:      evergreen.ProjectResourceType,
	}))
	require.NoError(t, rm.UpdateRole(t.Context(), gimlet.Role{
		ID:    "project_edit_role",
		Scope: "project_scope",
		Permissions: gimlet.Permissions{
			evergreen.PermissionProjectSettings: evergreen.ProjectSettingsEdit.Value,
		},
	}))

	authorizedUser := &user.DBUser{
		Id:          "admin-user",
		SystemRoles: []string{"project_edit_role"},
	}
	require.NoError(t, authorizedUser.Insert(t.Context()))

	unauthorizedUser := &user.DBUser{Id: "basic-user"}
	require.NoError(t, unauthorizedUser.Insert(t.Context()))

	projectSubscription := restModel.APISubscription{
		ResourceType: utility.ToStringPtr(event.ResourceTypeTask),
		Trigger:      utility.ToStringPtr(event.TriggerOutcome),
		Owner:        utility.ToStringPtr("my-project"),
		OwnerType:    utility.ToStringPtr(string(event.OwnerTypeProject)),
		Selectors: []restModel.APISelector{
			{
				Type: utility.ToStringPtr(event.SelectorObject),
				Data: utility.ToStringPtr(event.ObjectTask),
			},
			{
				Type: utility.ToStringPtr(event.SelectorID),
				Data: utility.ToStringPtr("task-1"),
			},
		},
		Subscriber: restModel.APISubscriber{
			Type:   utility.ToStringPtr(event.EmailSubscriberType),
			Target: "a@domain.invalid",
		},
	}

	t.Run("UnauthorizedUserCannotSaveProjectSubscription", func(t *testing.T) {
		require.NoError(t, db.ClearCollections(event.SubscriptionsCollection))
		err := SaveSubscriptions(t.Context(), unauthorizedUser, unauthorizedUser.Id, []restModel.APISubscription{projectSubscription}, false)
		require.Error(t, err)
		gimletErr, ok := err.(gimlet.ErrorResponse)
		require.True(t, ok)
		assert.Equal(t, 401, gimletErr.StatusCode)
	})

	t.Run("AuthorizedUserCanSaveProjectSubscription", func(t *testing.T) {
		require.NoError(t, db.ClearCollections(event.SubscriptionsCollection))
		err := SaveSubscriptions(t.Context(), authorizedUser, authorizedUser.Id, []restModel.APISubscription{projectSubscription}, false)
		assert.NoError(t, err)
	})
}

func TestDeleteProjectSubscriptions(t *testing.T) {
	for name, test := range map[string]func(t *testing.T, ids []string){
		"InvalidOwner": func(t *testing.T, ids []string) {
			assert.Error(t, DeleteSubscriptions(t.Context(), "my-project", ids))
		},
		"ValidOwner": func(t *testing.T, ids []string) {
			assert.NoError(t, DeleteSubscriptions(t.Context(), "my-project", []string{ids[0]}))
			subs, err := event.FindSubscriptionsByOwner(t.Context(), "my-project", event.OwnerTypeProject)
			assert.NoError(t, err)
			assert.Empty(t, subs)
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, db.ClearCollections(event.SubscriptionsCollection))
			subs := []event.Subscription{
				{
					ID:           mgobson.NewObjectId().Hex(),
					Owner:        "my-project",
					OwnerType:    event.OwnerTypeProject,
					ResourceType: event.ResourceTypePatch,
					Trigger:      "outcome",
					Selectors: []event.Selector{
						{
							Type: "id",
							Data: "1234",
						},
					},
					Subscriber: event.Subscriber{
						Type:   event.EmailSubscriberType,
						Target: "a@domain.invalid",
					},
				},
				{
					ID:           mgobson.NewObjectId().Hex(),
					Owner:        "not-my-project",
					OwnerType:    event.OwnerTypeProject,
					ResourceType: event.ResourceTypePatch,
					Trigger:      "outcome",
					Selectors: []event.Selector{
						{
							Type: "id",
							Data: "1234",
						},
					},
					Subscriber: event.Subscriber{
						Type:   event.EmailSubscriberType,
						Target: "a@domain.invalid",
					},
				},
			}
			toDelete := []string{}
			for _, sub := range subs {
				assert.NoError(t, sub.Upsert(t.Context()))
				toDelete = append(toDelete, sub.ID)
			}
			test(t, toDelete)
		})
	}
}

func TestSaveSubscriberAuthorization(t *testing.T) {
	const (
		viewableProject = "viewable-project"
		adminProject    = "admin-project"
		repoID          = "repo-id"
	)

	clearCollections := func(t *testing.T) {
		require.NoError(t, db.ClearCollections(event.SubscriptionsCollection, user.Collection, evergreen.ScopeCollection, evergreen.RoleCollection,
			model.ProjectRefCollection, model.RepoRefCollection, task.Collection))
		require.NoError(t, db.CreateCollections(evergreen.ScopeCollection))
	}

	setup := func(t *testing.T) (viewer, admin *user.DBUser) {
		clearCollections(t)
		t.Cleanup(func() { clearCollections(t) })

		viewablePRef := model.ProjectRef{
			Id:        viewableProject,
			RepoRefId: repoID,
		}
		require.NoError(t, viewablePRef.Insert(t.Context()))
		adminPRef := model.ProjectRef{
			Id:        adminProject,
			RepoRefId: repoID,
		}
		require.NoError(t, adminPRef.Insert(t.Context()))
		repoRef := model.RepoRef{ProjectRef: model.ProjectRef{
			Id: repoID,
		}}
		require.NoError(t, repoRef.Replace(t.Context()))
		tsk := task.Task{
			Id:      viewableProject + "-task",
			Project: viewableProject,
		}
		require.NoError(t, tsk.Insert(t.Context()))

		rm := evergreen.GetEnvironment().RoleManager()
		require.NoError(t, rm.AddScope(t.Context(), gimlet.Scope{
			ID:        "all_test_projects_scope",
			Resources: []string{viewableProject, adminProject, repoID},
			Type:      evergreen.ProjectResourceType,
		}))
		require.NoError(t, rm.UpdateRole(t.Context(), gimlet.Role{
			ID:    "view_role",
			Scope: "all_test_projects_scope",
			Permissions: gimlet.Permissions{
				evergreen.PermissionProjectSettings: evergreen.ProjectSettingsView.Value,
				evergreen.PermissionTasks:           evergreen.TasksAdmin.Value,
			},
		}))
		require.NoError(t, rm.AddScope(t.Context(), gimlet.Scope{
			ID:        "admin_scope",
			Resources: []string{adminProject, repoID},
			Type:      evergreen.ProjectResourceType,
		}))
		require.NoError(t, rm.UpdateRole(t.Context(), gimlet.Role{
			ID:    "admin_role",
			Scope: "admin_scope",
			Permissions: gimlet.Permissions{
				evergreen.PermissionProjectSettings: evergreen.ProjectSettingsEdit.Value,
			},
		}))

		viewer = &user.DBUser{
			Id:          "viewer",
			SystemRoles: []string{"view_role"},
		}
		require.NoError(t, viewer.Insert(t.Context()))
		admin = &user.DBUser{
			Id:          "project-admin",
			SystemRoles: []string{"view_role", "admin_role"},
		}
		require.NoError(t, admin.Insert(t.Context()))
		return viewer, admin
	}

	makeSubscription := func(resourceType, subscriberType string, selectors map[string]string) restModel.APISubscription {
		sub := restModel.APISubscription{
			ResourceType: utility.ToStringPtr(resourceType),
			Trigger:      utility.ToStringPtr(event.TriggerOutcome),
			OwnerType:    utility.ToStringPtr(string(event.OwnerTypePerson)),
			Subscriber: restModel.APISubscriber{
				Type:   utility.ToStringPtr(subscriberType),
				Target: "a@domain.invalid",
			},
		}
		switch subscriberType {
		case event.EvergreenWebhookSubscriberType:
			webhookSubscriber := restModel.APIWebhookSubscriber{
				URL:    utility.ToStringPtr("https://example.com"),
				Secret: utility.ToStringPtr("webhook_secret"),
			}
			sub.Subscriber.Target = webhookSubscriber
			sub.Subscriber.WebhookSubscriber = &webhookSubscriber
		case event.JIRAIssueSubscriberType:
			jiraIssueSubscriber := restModel.APIJIRAIssueSubscriber{
				Project:   utility.ToStringPtr("PROJ"),
				IssueType: utility.ToStringPtr("Bug"),
			}
			sub.Subscriber.Target = jiraIssueSubscriber
			sub.Subscriber.JiraIssueSubscriber = &jiraIssueSubscriber
		}
		for selectorType, data := range selectors {
			sub.Selectors = append(sub.Selectors, restModel.APISelector{
				Type: utility.ToStringPtr(selectorType),
				Data: utility.ToStringPtr(data),
			})
		}
		return sub
	}

	for tName, tCase := range map[string]struct {
		asAdmin            bool
		ownerProject       string
		viaProjectSettings bool
		subscription       restModel.APISubscription
		expectedStatus     int
	}{
		"PersonalWebhookFails": {
			asAdmin: true,
			subscription: makeSubscription(event.ResourceTypeTask, event.EvergreenWebhookSubscriberType, map[string]string{
				event.SelectorProject: adminProject,
			}),
			expectedStatus: http.StatusBadRequest,
		},
		"PersonalJiraIssueFails": {
			asAdmin: true,
			subscription: makeSubscription(event.ResourceTypeTask, event.JIRAIssueSubscriberType, map[string]string{
				event.SelectorProject: adminProject,
			}),
			expectedStatus: http.StatusBadRequest,
		},
		"ProjectWebhookWithSettingsEditSucceeds": {
			asAdmin:      true,
			ownerProject: adminProject,
			subscription: makeSubscription(event.ResourceTypeTask, event.EvergreenWebhookSubscriberType, map[string]string{
				event.SelectorProject: adminProject,
			}),
		},
		"ProjectWebhookViaProjectSettingsWithSettingsEditSucceeds": {
			asAdmin:            true,
			ownerProject:       adminProject,
			viaProjectSettings: true,
			subscription: makeSubscription(event.ResourceTypeTask, event.EvergreenWebhookSubscriberType, map[string]string{
				event.SelectorProject: adminProject,
			}),
		},
		"ProjectWebhookWithoutSettingsEditFails": {
			ownerProject: viewableProject,
			subscription: makeSubscription(event.ResourceTypeTask, event.EvergreenWebhookSubscriberType, map[string]string{
				event.SelectorProject: viewableProject,
			}),
			expectedStatus: http.StatusUnauthorized,
		},
		"ProjectWebhookForOtherProjectWithoutSettingsEditFails": {
			asAdmin:            true,
			ownerProject:       adminProject,
			viaProjectSettings: true,
			subscription: makeSubscription(event.ResourceTypeTask, event.EvergreenWebhookSubscriberType, map[string]string{
				event.SelectorProject: viewableProject,
			}),
			expectedStatus: http.StatusUnauthorized,
		},
		"RepoWebhookWithRepoSettingsEditSucceeds": {
			asAdmin:            true,
			ownerProject:       repoID,
			viaProjectSettings: true,
			subscription: makeSubscription(event.ResourceTypeTask, event.EvergreenWebhookSubscriberType, map[string]string{
				event.SelectorProject: repoID,
			}),
		},
		"ProjectWebhookForNonexistentProjectFails": {
			asAdmin:      true,
			ownerProject: adminProject,
			subscription: makeSubscription(event.ResourceTypeTask, event.EvergreenWebhookSubscriberType, map[string]string{
				event.SelectorProject: "nonexistent-project",
			}),
			expectedStatus: http.StatusNotFound,
		},
		"ProjectWebhookWithoutProjectSelectorFails": {
			asAdmin:      true,
			ownerProject: adminProject,
			subscription: makeSubscription(event.ResourceTypeTask, event.EvergreenWebhookSubscriberType, map[string]string{
				event.SelectorID: viewableProject + "-task",
			}),
			expectedStatus: http.StatusBadRequest,
		},
		"ProjectWebhookWithSettingsEditAndTaskInOtherProjectSucceeds": {
			asAdmin:      true,
			ownerProject: adminProject,
			subscription: makeSubscription(event.ResourceTypeTask, event.EvergreenWebhookSubscriberType, map[string]string{
				event.SelectorProject: adminProject,
				event.SelectorID:      viewableProject + "-task",
			}),
		},
		"ProjectJiraIssueWithSettingsEditSucceeds": {
			asAdmin:      true,
			ownerProject: adminProject,
			subscription: makeSubscription(event.ResourceTypeVersion, event.JIRAIssueSubscriberType, map[string]string{
				event.SelectorProject: adminProject,
			}),
		},
		"ProjectJiraIssueForOtherProjectWithoutSettingsEditFails": {
			asAdmin:            true,
			ownerProject:       adminProject,
			viaProjectSettings: true,
			subscription: makeSubscription(event.ResourceTypeVersion, event.JIRAIssueSubscriberType, map[string]string{
				event.SelectorProject: viewableProject,
			}),
			expectedStatus: http.StatusUnauthorized,
		},
		"ProjectJiraIssueWithoutProjectSelectorFails": {
			asAdmin:      true,
			ownerProject: adminProject,
			subscription: makeSubscription(event.ResourceTypeVersion, event.JIRAIssueSubscriberType, map[string]string{
				event.SelectorRequester: evergreen.RepotrackerVersionRequester,
			}),
			expectedStatus: http.StatusBadRequest,
		},
		"PersonalEmailForProjectWithoutSettingsEditSucceeds": {
			subscription: makeSubscription(event.ResourceTypeTask, event.EmailSubscriberType, map[string]string{
				event.SelectorProject: viewableProject,
			}),
		},
		"PersonalSlackForTaskWithoutSettingsEditSucceeds": {
			subscription: makeSubscription(event.ResourceTypeTask, event.SlackSubscriberType, map[string]string{
				event.SelectorID: viewableProject + "-task",
			}),
		},
	} {
		t.Run(tName, func(t *testing.T) {
			viewer, admin := setup(t)
			u := viewer
			if tCase.asAdmin {
				u = admin
			}

			subscription := tCase.subscription
			owner := u.Id
			ownerType := event.OwnerTypePerson
			if tCase.ownerProject != "" {
				owner = tCase.ownerProject
				ownerType = event.OwnerTypeProject
				subscription.Owner = utility.ToStringPtr(owner)
				subscription.OwnerType = utility.ToStringPtr(string(ownerType))
			}
			callerOwner := u.Id
			if tCase.viaProjectSettings {
				callerOwner = tCase.ownerProject
			}

			err := SaveSubscriptions(t.Context(), u, callerOwner, []restModel.APISubscription{subscription}, tCase.viaProjectSettings)
			subs, findErr := event.FindSubscriptionsByOwner(t.Context(), owner, ownerType)
			require.NoError(t, findErr)
			if tCase.expectedStatus == 0 {
				require.NoError(t, err)
				assert.Len(t, subs, 1)
				return
			}
			require.Error(t, err)
			gimletErr, ok := err.(gimlet.ErrorResponse)
			require.True(t, ok, "error should be a gimlet error response")
			assert.Equal(t, tCase.expectedStatus, gimletErr.StatusCode, gimletErr.Message)
			assert.Empty(t, subs, "rejected subscription should not be saved")
		})
	}
}
