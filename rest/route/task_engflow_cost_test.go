package route

import (
	"context"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/cost"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/gimlet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReportTaskEngFlowCost(t *testing.T) {
	const (
		projectID   = "engflow_project"
		hostTaskID  = "host_task"
		otherTaskID = "other_host_task"
		virtualID   = "virtual_task"
	)

	for tName, tCase := range map[string]func(ctx context.Context, t *testing.T, env evergreen.Environment){
		"TaskReportsItsOwnCost": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			resp := run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{
				Execution:            2,
				EngFlowInvocationIDs: []string{"inv-1", "inv-2"},
				EstimatedCostUSD:     1.25,
				WorkerHours:          10,
				RateUSDPerWorkerHour: 0.125,
			})
			require.Equal(t, http.StatusOK, resp.Status())
			assert.Equal(t, apimodels.ReportEngFlowCostResponse{Outcome: apimodels.VirtualTaskCompletionOutcomeSuccess}, resp.Data())
			assert.Equal(t, 1.25, engFlowCost(ctx, t, hostTaskID))
		},
		"ReportOverwritesInsteadOfAdding": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			for _, usd := range []float64{1.25, 0.75} {
				resp := run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: usd})
				require.Equal(t, http.StatusOK, resp.Status())
			}
			assert.Equal(t, 0.75, engFlowCost(ctx, t, hostTaskID))
		},
		"ReportLeavesTheOtherCostFieldsAlone": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			resp := run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: 3})
			require.Equal(t, http.StatusOK, resp.Status())
			tsk, err := task.FindOneId(ctx, hostTaskID)
			require.NoError(t, err)
			require.NotNil(t, tsk)
			assert.Equal(t, 4.0, tsk.TaskCost.AdjustedEC2Cost)
			assert.Equal(t, 5.0, tsk.TaskCost.OnDemandEC2Cost)
			assert.Equal(t, 3.0, tsk.TaskCost.AdjustedEngFlowCost)
		},
		"ZeroCostIsAccepted": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			require.Equal(t, http.StatusOK, run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: 2}).Status())
			require.Equal(t, http.StatusOK, run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2}).Status())
			assert.Zero(t, engFlowCost(ctx, t, hostTaskID))
		},
		"OtherExecutionNoOps": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			resp := run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 1, EstimatedCostUSD: 9})
			require.Equal(t, http.StatusOK, resp.Status())
			data, ok := resp.Data().(apimodels.ReportEngFlowCostResponse)
			require.True(t, ok)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, data.Outcome)
			assert.Equal(t, "completion is for execution 1 but the task is on execution 2", data.Reason)
			assert.Zero(t, engFlowCost(ctx, t, hostTaskID))
		},
		"InvalidCostsAreRejected": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			for name, req := range map[string]apimodels.ReportEngFlowCostRequest{
				"NegativeCost":  {Execution: 2, EstimatedCostUSD: -1},
				"NaNCost":       {Execution: 2, EstimatedCostUSD: math.NaN()},
				"InfCost":       {Execution: 2, EstimatedCostUSD: math.Inf(1)},
				"NegativeHours": {Execution: 2, EstimatedCostUSD: 1, WorkerHours: -1},
				"InfRate":       {Execution: 2, EstimatedCostUSD: 1, RateUSDPerWorkerHour: math.Inf(1)},
			} {
				t.Run(name, func(t *testing.T) {
					resp := run(ctx, hostTaskID, req)
					assert.Equal(t, http.StatusBadRequest, resp.Status())
					assert.Zero(t, engFlowCost(ctx, t, hostTaskID))
				})
			}
		},
		"TooManyInvocationIDsAreRejected": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			ids := make([]string, maxEngFlowInvocationIDs+1)
			for i := range ids {
				ids[i] = "inv"
			}
			resp := run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: 1, EngFlowInvocationIDs: ids})
			assert.Equal(t, http.StatusBadRequest, resp.Status())
			assert.Zero(t, engFlowCost(ctx, t, hostTaskID))

			resp = run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: 1, EngFlowInvocationIDs: ids[:maxEngFlowInvocationIDs]})
			assert.Equal(t, http.StatusOK, resp.Status(), "the limit itself is allowed")
		},
		"LongInvocationIDIsRejected": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			resp := run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: 1, EngFlowInvocationIDs: []string{strings.Repeat("x", maxEngFlowInvocationIDLength+1)}})
			assert.Equal(t, http.StatusBadRequest, resp.Status())
			assert.Zero(t, engFlowCost(ctx, t, hostTaskID))

			resp = run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: 1, EngFlowInvocationIDs: []string{strings.Repeat("x", maxEngFlowInvocationIDLength)}})
			assert.Equal(t, http.StatusOK, resp.Status(), "the limit itself is allowed")
		},
		"AbsurdValuesAreRejected": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			for name, req := range map[string]apimodels.ReportEngFlowCostRequest{
				"Cost":  {Execution: 2, EstimatedCostUSD: maxEngFlowCostUSD + 1},
				"Hours": {Execution: 2, EstimatedCostUSD: 1, WorkerHours: maxEngFlowWorkerHours + 1},
				"Rate":  {Execution: 2, EstimatedCostUSD: 1, RateUSDPerWorkerHour: maxEngFlowRateUSDPerWorkerHour + 1},
			} {
				t.Run(name, func(t *testing.T) {
					assert.Equal(t, http.StatusBadRequest, run(ctx, hostTaskID, req).Status())
					assert.Zero(t, engFlowCost(ctx, t, hostTaskID))
				})
			}
			resp := run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{
				Execution:            2,
				EstimatedCostUSD:     maxEngFlowCostUSD,
				WorkerHours:          maxEngFlowWorkerHours,
				RateUSDPerWorkerHour: maxEngFlowRateUSDPerWorkerHour,
			})
			assert.Equal(t, http.StatusOK, resp.Status(), "the limits themselves are allowed")
		},
		"RestartBetweenTheLookupAndTheWriteNoOps": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			stale, err := task.FindOneId(ctx, hostTaskID)
			require.NoError(t, err)
			require.NotNil(t, stale)
			// The task restarts after the handler looked it up.
			require.NoError(t, task.UpdateOne(ctx, map[string]any{task.IdKey: hostTaskID}, map[string]any{"$set": map[string]any{task.ExecutionKey: 3}}))

			h := &reportTaskEngFlowCostHandler{taskID: hostTaskID, body: apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: 9}}
			resp := h.report(ctx, stale)
			require.Equal(t, http.StatusOK, resp.Status())
			data, ok := resp.Data().(apimodels.ReportEngFlowCostResponse)
			require.True(t, ok)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, data.Outcome)
			assert.Equal(t, "the task is no longer on execution 2", data.Reason)
			assert.Zero(t, engFlowCost(ctx, t, hostTaskID))
		},
		"ReportAfterTheVersionFinishedUpdatesTheVersionTotal": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			require.NoError(t, (&model.Version{Id: "finished_version", Status: evergreen.VersionSucceeded}).Insert(ctx))
			require.NoError(t, task.UpdateOne(ctx, map[string]any{task.IdKey: hostTaskID}, map[string]any{"$set": map[string]any{task.VersionKey: "finished_version"}}))

			resp := run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: 7.5})
			require.Equal(t, http.StatusOK, resp.Status())

			v, err := model.VersionFindOneId(ctx, "finished_version")
			require.NoError(t, err)
			require.NotNil(t, v)
			assert.Equal(t, 7.5, v.Cost.AdjustedEngFlowCost)
		},
		"ReportBeforeTheVersionFinishedLeavesTheVersionTotal": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			require.NoError(t, (&model.Version{Id: "running_version", Status: evergreen.VersionStarted}).Insert(ctx))
			require.NoError(t, task.UpdateOne(ctx, map[string]any{task.IdKey: hostTaskID}, map[string]any{"$set": map[string]any{task.VersionKey: "running_version"}}))

			resp := run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: 7.5})
			require.Equal(t, http.StatusOK, resp.Status())

			v, err := model.VersionFindOneId(ctx, "running_version")
			require.NoError(t, err)
			require.NotNil(t, v)
			assert.Zero(t, v.Cost.AdjustedEngFlowCost, "the version aggregates its tasks' costs when it finishes")
		},
		"UnknownTaskIsNotFound": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			assert.Equal(t, http.StatusNotFound, run(ctx, "missing", apimodels.ReportEngFlowCostRequest{Execution: 0, EstimatedCostUSD: 1}).Status())
		},
		"VirtualTaskIsRejected": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			ctx = gimlet.AttachUser(ctx, userWithTaskAdmin(ctx, t, env))
			resp := run(ctx, virtualID, apimodels.ReportEngFlowCostRequest{Execution: 0, EstimatedCostUSD: 1})
			assert.Equal(t, http.StatusBadRequest, resp.Status())
		},
		"TaskCannotReportAnotherTasksCost": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			resp := run(ctx, otherTaskID, apimodels.ReportEngFlowCostRequest{Execution: 0, EstimatedCostUSD: 1})
			assert.Equal(t, http.StatusForbidden, resp.Status())
			assert.Zero(t, engFlowCost(ctx, t, otherTaskID))
		},
		"UnauthenticatedCallerIsForbidden": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			ctx = context.WithValue(ctx, model.ApiTaskKey, (*task.Task)(nil))
			resp := run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: 1})
			assert.Equal(t, http.StatusForbidden, resp.Status())
		},
		"UserWithoutTaskAdminIsForbidden": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "nobody"})
			resp := run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: 1})
			assert.Equal(t, http.StatusForbidden, resp.Status())
			assert.Zero(t, engFlowCost(ctx, t, hostTaskID))
		},
		"UserWithTaskAdminCanReportAnyTaskOfTheProject": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			ctx = gimlet.AttachUser(ctx, userWithTaskAdmin(ctx, t, env))
			resp := run(ctx, otherTaskID, apimodels.ReportEngFlowCostRequest{Execution: 0, EstimatedCostUSD: 6})
			require.Equal(t, http.StatusOK, resp.Status())
			assert.Equal(t, 6.0, engFlowCost(ctx, t, otherTaskID))
		},
		"ReportAfterTheTaskFinishedStillLands": func(ctx context.Context, t *testing.T, env evergreen.Environment) {
			ctx = gimlet.AttachUser(ctx, userWithTaskAdmin(ctx, t, env))
			require.NoError(t, task.UpdateOne(ctx, map[string]any{task.IdKey: hostTaskID}, map[string]any{"$set": map[string]any{task.StatusKey: evergreen.TaskSucceeded}}))
			resp := run(ctx, hostTaskID, apimodels.ReportEngFlowCostRequest{Execution: 2, EstimatedCostUSD: 7})
			require.Equal(t, http.StatusOK, resp.Status())
			assert.Equal(t, 7.0, engFlowCost(ctx, t, hostTaskID))
		},
	} {
		t.Run(tName, func(t *testing.T) {
			ctx := t.Context()
			env := testutil.NewEnvironment(ctx, t)
			collections := []string{task.Collection, task.OldCollection, model.VersionCollection, user.Collection, evergreen.RoleCollection, evergreen.ScopeCollection}
			require.NoError(t, db.ClearCollections(collections...))
			require.NoError(t, db.CreateCollections(evergreen.ScopeCollection))
			t.Cleanup(func() { assert.NoError(t, db.ClearCollections(collections...)) })

			hostTask := task.Task{
				Id:        hostTaskID,
				Project:   projectID,
				Execution: 2,
				TaskCost:  cost.Cost{AdjustedEC2Cost: 4, OnDemandEC2Cost: 5},
			}
			require.NoError(t, hostTask.Insert(ctx))
			require.NoError(t, (&task.Task{Id: otherTaskID, Project: projectID}).Insert(ctx))
			require.NoError(t, (&task.Task{Id: virtualID, Project: projectID, IsVirtual: true}).Insert(ctx))

			// By default the caller is the host task itself, as when the task reports over task auth.
			ctx = context.WithValue(ctx, model.ApiTaskKey, &hostTask)
			tCase(ctx, t, env)
		})
	}
}

func run(ctx context.Context, taskID string, body apimodels.ReportEngFlowCostRequest) gimlet.Responder {
	h := &reportTaskEngFlowCostHandler{taskID: taskID, body: body}
	return h.Run(ctx)
}

func engFlowCost(ctx context.Context, t *testing.T, taskID string) float64 {
	tsk, err := task.FindOneId(ctx, taskID)
	require.NoError(t, err)
	require.NotNil(t, tsk)
	return tsk.TaskCost.AdjustedEngFlowCost
}

// userWithTaskAdmin returns a user who is a task admin of the test project.
func userWithTaskAdmin(ctx context.Context, t *testing.T, env evergreen.Environment) *user.DBUser {
	const (
		scopeID = "engflow_cost_scope"
		roleID  = "engflow_cost_role"
	)
	rm := env.RoleManager()
	require.NoError(t, rm.AddScope(ctx, gimlet.Scope{ID: scopeID, Resources: []string{"engflow_project"}, Type: evergreen.ProjectResourceType}))
	require.NoError(t, rm.UpdateRole(ctx, gimlet.Role{
		ID:          roleID,
		Scope:       scopeID,
		Permissions: gimlet.Permissions{evergreen.PermissionTasks: evergreen.TasksAdmin.Value},
	}))
	return &user.DBUser{Id: "task_admin", SystemRoles: []string{roleID}}
}
