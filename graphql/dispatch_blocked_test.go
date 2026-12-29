package graphql

import (
	"context"
	"testing"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/graphql/loaders"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/build"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const dispatchTestProjectID = "dispatch_project"

// Patch versions share their ID with their patch, so it must be a valid ObjectId.
var dispatchTestVersionID = mgobson.NewObjectId().Hex()

func dispatchTestContext(t *testing.T) context.Context {
	return loaders.Inject(getContext(t))
}

// insertDispatchFixtures inserts a project with an unscheduled task and a failed task of the given requester.
func insertDispatchFixtures(t *testing.T, pRef model.ProjectRef, requester string) (unscheduled, failed task.Task) {
	require.NoError(t, db.ClearCollections(model.ProjectRefCollection, model.VersionCollection, task.Collection,
		task.OldCollection, build.Collection, patch.Collection, event.EventCollection))
	pRef.Id = dispatchTestProjectID
	require.NoError(t, pRef.Insert(t.Context()))
	v := model.Version{Id: dispatchTestVersionID, Identifier: pRef.Id, Requester: requester, BuildIds: []string{"dispatch_build"}}
	require.NoError(t, v.Insert(t.Context()))
	if evergreen.IsPatchRequester(requester) {
		p := patch.Patch{Id: patch.NewId(v.Id), Project: pRef.Id, Version: v.Id}
		require.NoError(t, p.Insert(t.Context()))
	}
	b := build.Build{Id: "dispatch_build", Version: v.Id}
	require.NoError(t, b.Insert(t.Context()))

	unscheduled = task.Task{
		Id:            "unscheduled",
		Project:       pRef.Id,
		Version:       v.Id,
		BuildId:       b.Id,
		Requester:     requester,
		Status:        evergreen.TaskUndispatched,
		DisplayStatus: evergreen.TaskUnscheduled,
		DisplayTaskId: utility.ToStringPtr(""),
	}
	require.NoError(t, unscheduled.Insert(t.Context()))
	failed = task.Task{
		Id:            "failed",
		Project:       pRef.Id,
		Version:       v.Id,
		BuildId:       b.Id,
		Requester:     requester,
		Activated:     true,
		Status:        evergreen.TaskFailed,
		DisplayStatus: evergreen.TaskFailed,
		DisplayTaskId: utility.ToStringPtr(""),
	}
	require.NoError(t, failed.Insert(t.Context()))
	return unscheduled, failed
}

func TestRestartAndScheduleOnProjectsThatCannotDispatch(t *testing.T) {
	disabled := model.ProjectRef{Enabled: false}
	dispatchingDisabled := model.ProjectRef{Enabled: true, DispatchingDisabled: utility.TruePtr()}
	patchingDisabled := model.ProjectRef{Enabled: true, PatchingDisabled: utility.TruePtr()}
	hiddenDisabled := model.ProjectRef{Enabled: false, Hidden: utility.TruePtr()}

	for testName, testCase := range map[string]struct {
		pRef      model.ProjectRef
		requester string
		reason    string
	}{
		"DisabledProjectIsBlocked": {
			pRef:      disabled,
			requester: evergreen.RepotrackerVersionRequester,
			reason:    "project is disabled",
		},
		"DispatchingDisabledProjectIsBlocked": {
			pRef:      dispatchingDisabled,
			requester: evergreen.RepotrackerVersionRequester,
			reason:    "task dispatching is disabled",
		},
		"PatchingDisabledProjectBlocksPatchTasks": {
			pRef:      patchingDisabled,
			requester: evergreen.PatchVersionRequester,
			reason:    "patch testing is disabled",
		},
		"PatchingDisabledProjectAllowsMainlineTasks": {
			pRef:      patchingDisabled,
			requester: evergreen.RepotrackerVersionRequester,
		},
		"HiddenDisabledProjectAllowsGitHubPRTasks": {
			pRef:      hiddenDisabled,
			requester: evergreen.GithubPRRequester,
		},
		"EnabledProjectIsAllowed": {
			pRef:      model.ProjectRef{Enabled: true},
			requester: evergreen.RepotrackerVersionRequester,
		},
	} {
		t.Run(testName, func(t *testing.T) {
			check := func(t *testing.T, err error) {
				if testCase.reason == "" {
					assert.NoError(t, err)
				} else {
					assert.ErrorContains(t, err, testCase.reason)
				}
			}
			r := &mutationResolver{}

			t.Run("CanRestartAndCanSchedule", func(t *testing.T) {
				unscheduled, failed := insertDispatchFixtures(t, testCase.pRef, testCase.requester)
				ctx := loaders.Inject(t.Context())
				assert.Equal(t, testCase.reason == "", canScheduleTask(ctx, &unscheduled))
				assert.Equal(t, testCase.reason == "", canRestartTask(ctx, &failed))
			})
			t.Run("RestartTask", func(t *testing.T) {
				_, failed := insertDispatchFixtures(t, testCase.pRef, testCase.requester)
				_, err := r.RestartTask(dispatchTestContext(t), failed.Id, false, nil)
				check(t, err)
			})
			t.Run("ScheduleTasks", func(t *testing.T) {
				unscheduled, _ := insertDispatchFixtures(t, testCase.pRef, testCase.requester)
				_, err := r.ScheduleTasks(dispatchTestContext(t), dispatchTestVersionID, []string{unscheduled.Id})
				check(t, err)
			})
			t.Run("ScheduleTasksByIds", func(t *testing.T) {
				unscheduled, _ := insertDispatchFixtures(t, testCase.pRef, testCase.requester)
				result, err := r.ScheduleTasksByIds(dispatchTestContext(t), []string{unscheduled.Id})
				require.NoError(t, err)
				if testCase.reason == "" {
					assert.Empty(t, result.TaskErrors)
					assert.Len(t, result.ModifiedTasks, 1)
				} else {
					require.Len(t, result.TaskErrors, 1)
					assert.Contains(t, result.TaskErrors[0].Reason, testCase.reason)
					assert.Empty(t, result.ModifiedTasks)
				}
			})
			t.Run("RestartVersions", func(t *testing.T) {
				_, failed := insertDispatchFixtures(t, testCase.pRef, testCase.requester)
				_, err := r.RestartVersions(dispatchTestContext(t), dispatchTestVersionID, false,
					[]*model.VersionToRestart{{VersionId: utility.ToStringPtr(dispatchTestVersionID), TaskIds: []string{failed.Id}}})
				check(t, err)
			})
		})
	}
}

func TestUnschedulingAndAbortingAreAllowedOnProjectsThatCannotDispatch(t *testing.T) {
	_, failed := insertDispatchFixtures(t, model.ProjectRef{Enabled: false}, evergreen.RepotrackerVersionRequester)
	scheduled := failed
	scheduled.Id = "scheduled"
	scheduled.Status = evergreen.TaskUndispatched
	scheduled.DisplayStatus = evergreen.TaskWillRun
	require.NoError(t, scheduled.Insert(t.Context()))

	running := failed
	running.Id = "running"
	running.Status = evergreen.TaskStarted
	running.DisplayStatus = evergreen.TaskStarted
	require.NoError(t, running.Insert(t.Context()))

	result, err := (&mutationResolver{}).UnscheduleTasksByIds(dispatchTestContext(t), []string{scheduled.Id, running.Id}, true)
	require.NoError(t, err)
	assert.Empty(t, result.TaskErrors)
	assert.Len(t, result.ModifiedTasks, 2)
}

func TestBulkScheduleSkipsOnlyBlockedTasks(t *testing.T) {
	allowed, _ := insertDispatchFixtures(t, model.ProjectRef{Enabled: true}, evergreen.RepotrackerVersionRequester)
	disabled := model.ProjectRef{Id: "disabled_project"}
	require.NoError(t, disabled.Insert(t.Context()))
	blocked := allowed
	blocked.Id = "blocked"
	blocked.Project = disabled.Id
	require.NoError(t, blocked.Insert(t.Context()))

	result, err := (&mutationResolver{}).ScheduleTasksByIds(dispatchTestContext(t), []string{allowed.Id, blocked.Id})
	require.NoError(t, err)
	require.Len(t, result.ModifiedTasks, 1)
	assert.Equal(t, allowed.Id, utility.FromStringPtr(result.ModifiedTasks[0].Id))
	require.Len(t, result.TaskErrors, 1)
	assert.Equal(t, blocked.Id, result.TaskErrors[0].TaskID)
}

func TestScheduleBaseTasksOnDisabledProject(t *testing.T) {
	insertDispatchFixtures(t, model.ProjectRef{Enabled: false}, evergreen.RepotrackerVersionRequester)

	_, err := (&mutationResolver{}).ScheduleUndispatchedBaseTasks(dispatchTestContext(t), dispatchTestVersionID)
	assert.ErrorContains(t, err, "project is disabled")
}

func TestSchedulePatchOnDisabledProject(t *testing.T) {
	patchID := mgobson.NewObjectId()
	insert := func(t *testing.T, versionID string) {
		insertDispatchFixtures(t, model.ProjectRef{Enabled: false}, evergreen.PatchVersionRequester)
		require.NoError(t, db.Clear(model.ParserProjectCollection))
		p := patch.Patch{Id: patchID, Project: dispatchTestProjectID, Version: versionID, ProjectStorageMethod: evergreen.ProjectStorageMethodDB}
		require.NoError(t, p.Insert(t.Context()))
	}
	withTasks := PatchConfigure{VariantsTasks: []*VariantTasks{{Variant: "variant", Tasks: []string{"task"}}}}

	t.Run("FirstScheduleIsBlocked", func(t *testing.T) {
		insert(t, "")
		_, err := (&mutationResolver{}).SchedulePatch(dispatchTestContext(t), patchID.Hex(), withTasks)
		assert.ErrorContains(t, err, "project is disabled")
	})
	t.Run("ReconfigureWithTasksIsBlocked", func(t *testing.T) {
		insert(t, dispatchTestVersionID)
		_, err := (&mutationResolver{}).SchedulePatch(dispatchTestContext(t), patchID.Hex(), withTasks)
		assert.ErrorContains(t, err, "project is disabled")
	})
	t.Run("RenameIsAllowed", func(t *testing.T) {
		insert(t, patchID.Hex())
		v := model.Version{Id: patchID.Hex(), Identifier: dispatchTestProjectID, Requester: evergreen.PatchVersionRequester}
		require.NoError(t, v.Insert(t.Context()))
		pp := model.ParserProject{Id: patchID.Hex()}
		require.NoError(t, pp.Insert(t.Context()))

		_, err := (&mutationResolver{}).SchedulePatch(dispatchTestContext(t), patchID.Hex(),
			PatchConfigure{Description: "renamed", VariantsTasks: []*VariantTasks{}})
		assert.NoError(t, err)
	})
}

func TestSchedulePatchWithTriggerAliases(t *testing.T) {
	for testName, testCase := range map[string]struct {
		child        model.ProjectRef
		parentStatus string
		blocked      bool
	}{
		"DispatchingDisabledChildProjectIsBlocked": {
			child:   model.ProjectRef{Enabled: true, DispatchingDisabled: utility.TruePtr()},
			blocked: true,
		},
		"ChildPatchThatWaitsForTheParentIsAllowed": {
			child:        model.ProjectRef{Enabled: true, DispatchingDisabled: utility.TruePtr()},
			parentStatus: evergreen.VersionSucceeded,
		},
		"EnabledChildProjectIsAllowed": {
			child: model.ProjectRef{Enabled: true},
		},
	} {
		t.Run(testName, func(t *testing.T) {
			insertDispatchFixtures(t, model.ProjectRef{
				Enabled:             true,
				PatchTriggerAliases: []patch.PatchTriggerDefinition{{Alias: "alias", ChildProject: "child_project", Status: testCase.parentStatus}},
			}, evergreen.PatchVersionRequester)
			testCase.child.Id = "child_project"
			require.NoError(t, testCase.child.Insert(t.Context()))
			p := patch.Patch{Id: mgobson.NewObjectId(), Project: dispatchTestProjectID}
			require.NoError(t, p.Insert(t.Context()))

			_, err := (&mutationResolver{}).SchedulePatch(dispatchTestContext(t), p.Id.Hex(), PatchConfigure{
				VariantsTasks:       []*VariantTasks{{Variant: "variant", Tasks: []string{"task"}}},
				PatchTriggerAliases: []string{"alias"},
			})
			// The patch has no project configuration, so scheduling fails later even when it isn't blocked.
			require.Error(t, err)
			if testCase.blocked {
				assert.Contains(t, err.Error(), "child project 'child_project' cannot run tasks")
			} else {
				assert.NotContains(t, err.Error(), "cannot run")
			}
		})
	}
}
