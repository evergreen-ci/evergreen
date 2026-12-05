package route

import (
	"context"
	"fmt"
	"net/http"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	adb "github.com/mongodb/anser/db"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
)

const (
	// maxEngFlowInvocationIDs bounds how many invocation IDs a report may name, like
	// MaxVirtualTaskBatchSize bounds a virtual task batch, since the IDs are logged.
	maxEngFlowInvocationIDs = evergreen.MaxVirtualTaskBatchSize
	// maxEngFlowInvocationIDLength bounds one invocation ID. EngFlow invocation IDs are UUIDs.
	maxEngFlowInvocationIDLength = 128

	// The upper bounds below are sanity checks on what one task reports, far above any real value, so
	// a unit mistake cannot distort the version's total.
	maxEngFlowCostUSD              = 1_000_000
	maxEngFlowWorkerHours          = 10_000_000
	maxEngFlowRateUSDPerWorkerHour = 10_000
)

// POST /task/{task_id}/engflow_cost
type reportTaskEngFlowCostHandler struct {
	taskID string
	body   apimodels.ReportEngFlowCostRequest
}

func makeReportTaskEngFlowCost() gimlet.RouteHandler {
	return &reportTaskEngFlowCostHandler{}
}

// Factory creates an instance of the handler.
//
//	@Summary		Report the EngFlow cost of a task
//	@Description	Sets the EngFlow remote execution cost of a host task's current execution, which overwrites any cost reported before. Virtual tasks report their cost when they are push-completed instead. The route accepts task auth (the task must be the one in the URL) or service user auth (must have task admin permissions). A report for an execution other than the task's current one no-ops. If the task's version already finished, its costs are recalculated to include the report. At most 100 invocation IDs of at most 128 characters are accepted, and the amounts are bounded.
//	@Tags			tasks
//	@Router			/task/{task_id}/engflow_cost [post]
//	@Security		Api-User || Api-Key
//	@Param			task_id		path		string								true	"the task ID"
//	@Param			{object}	body		apimodels.ReportEngFlowCostRequest	true	"the task's EngFlow cost"
//	@Success		200			{object}	apimodels.ReportEngFlowCostResponse
func (h *reportTaskEngFlowCostHandler) Factory() gimlet.RouteHandler {
	return &reportTaskEngFlowCostHandler{}
}

func (h *reportTaskEngFlowCostHandler) Parse(ctx context.Context, r *http.Request) error {
	if h.taskID = gimlet.GetVars(r)["task_id"]; h.taskID == "" {
		return errors.New("missing task ID")
	}
	if err := utility.ReadJSON(r.Body, &h.body); err != nil {
		return errors.Wrapf(err, "reading EngFlow cost of task '%s'", h.taskID)
	}
	return nil
}

func (h *reportTaskEngFlowCostHandler) Run(ctx context.Context) gimlet.Responder {
	if errResp := h.validate(); errResp != nil {
		return errResp
	}

	t, err := task.FindOneId(ctx, h.taskID)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding task '%s'", h.taskID))
	}
	if t == nil {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("task '%s' not found", h.taskID),
		})
	}
	if errResp := authorizeEngFlowCostReport(ctx, t); errResp != nil {
		return errResp
	}
	if t.IsVirtual {
		return badRequest(fmt.Sprintf("task '%s' is a virtual task, which reports its EngFlow cost when it is push-completed", t.Id))
	}

	if h.body.Execution != t.Execution {
		return h.ignored(ctx, t, fmt.Sprintf("completion is for execution %d but the task is on execution %d", h.body.Execution, t.Execution))
	}
	return h.report(ctx, t)
}

// validate checks the body of the report. A non-nil responder means that the request should fail.
func (h *reportTaskEngFlowCostHandler) validate() gimlet.Responder {
	if !validEngFlowAmount(h.body.EstimatedCostUSD, maxEngFlowCostUSD) {
		return badRequest(fmt.Sprintf("estimated_cost_usd must be a finite number from 0 to %d", maxEngFlowCostUSD))
	}
	if !validEngFlowAmount(h.body.WorkerHours, maxEngFlowWorkerHours) {
		return badRequest(fmt.Sprintf("worker_hours must be a finite number from 0 to %d", maxEngFlowWorkerHours))
	}
	if !validEngFlowAmount(h.body.RateUSDPerWorkerHour, maxEngFlowRateUSDPerWorkerHour) {
		return badRequest(fmt.Sprintf("rate_usd_per_worker_hour must be a finite number from 0 to %d", maxEngFlowRateUSDPerWorkerHour))
	}
	if len(h.body.EngFlowInvocationIDs) > maxEngFlowInvocationIDs {
		return badRequest(fmt.Sprintf("engflow_invocation_ids has %d entries, but at most %d are allowed", len(h.body.EngFlowInvocationIDs), maxEngFlowInvocationIDs))
	}
	for _, id := range h.body.EngFlowInvocationIDs {
		if len(id) > maxEngFlowInvocationIDLength {
			return badRequest(fmt.Sprintf("engflow_invocation_ids entries can be at most %d characters long", maxEngFlowInvocationIDLength))
		}
	}
	return nil
}

// report stores the cost of the task, which must be on the execution the report is for.
func (h *reportTaskEngFlowCostHandler) report(ctx context.Context, t *task.Task) gimlet.Responder {
	if err := t.SetEngFlowCost(ctx, h.body.EstimatedCostUSD); err != nil {
		if adb.ResultsNotFound(err) {
			// The task restarted between the lookup and the write. A retry would see the new execution
			// and no-op, so report that now instead of failing.
			return h.ignored(ctx, t, fmt.Sprintf("the task is no longer on execution %d", t.Execution))
		}
		return gimlet.MakeJSONInternalErrorResponder(err)
	}

	// A version that already finished aggregated its tasks' costs without this report.
	if err := model.RefreshFinishedVersionCosts(ctx, t.Version); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message":    "refreshing the costs of the finished version after an EngFlow cost report",
			"task_id":    t.Id,
			"version_id": t.Version,
		}))
	}

	grip.Info(ctx, message.Fields{
		"message":                  "reported EngFlow cost of task",
		"task_id":                  t.Id,
		"execution":                t.Execution,
		"estimated_cost_usd":       h.body.EstimatedCostUSD,
		"worker_hours":             h.body.WorkerHours,
		"rate_usd_per_worker_hour": h.body.RateUSDPerWorkerHour,
		"engflow_invocation_ids":   h.body.EngFlowInvocationIDs,
	})
	return gimlet.NewJSONResponse(apimodels.ReportEngFlowCostResponse{Outcome: apimodels.VirtualTaskCompletionOutcomeSuccess})
}

// ignored answers a report that changed nothing because the task is not on the execution it is for.
func (h *reportTaskEngFlowCostHandler) ignored(ctx context.Context, t *task.Task, reason string) gimlet.Responder {
	grip.Info(ctx, message.Fields{
		"message":            "ignored EngFlow cost report for another execution of the task",
		"task_id":            t.Id,
		"reported_execution": h.body.Execution,
		"reason":             reason,
	})
	return gimlet.NewJSONResponse(apimodels.ReportEngFlowCostResponse{
		Outcome: apimodels.VirtualTaskCompletionOutcomeSuccess,
		Reason:  reason,
	})
}

// validEngFlowAmount reports whether v is a finite amount from 0 up to limit.
func validEngFlowAmount(v, limit float64) bool {
	return validCostUSD(v) && v <= limit
}

// authorizeEngFlowCostReport checks that the caller may report the cost of the task. A non-nil
// responder means that the request should fail.
func authorizeEngFlowCostReport(ctx context.Context, t *task.Task) gimlet.Responder {
	// Task-authenticated requests have no user attached; the authenticated task must be the one
	// reporting its own cost.
	usr := gimlet.GetUser(ctx)
	if usr == nil {
		if authenticated := GetTask(ctx); authenticated == nil || authenticated.Id != t.Id {
			return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
				StatusCode: http.StatusForbidden,
				Message:    fmt.Sprintf("a task can only report its own EngFlow cost, not that of task '%s'", t.Id),
			})
		}
		return nil
	}
	if !usr.HasPermission(ctx, gimlet.PermissionOpts{
		Resource:      t.Project,
		ResourceType:  evergreen.ProjectResourceType,
		Permission:    evergreen.PermissionTasks,
		RequiredLevel: evergreen.TasksAdmin.Value,
	}) {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusForbidden,
			Message:    fmt.Sprintf("user '%s' does not have permission to report the EngFlow cost of tasks in project '%s'", usr.Username(), t.Project),
		})
	}
	return nil
}

func badRequest(msg string) gimlet.Responder {
	return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
		StatusCode: http.StatusBadRequest,
		Message:    msg,
	})
}
