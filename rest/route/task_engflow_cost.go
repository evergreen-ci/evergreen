package route

import (
	"context"
	"fmt"
	"net/http"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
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
//	@Description	Sets the EngFlow remote execution cost of a host task's current execution, which overwrites any cost reported before. Virtual tasks report their cost when they are push-completed instead. The route accepts task auth (the task must be the one in the URL) or service user auth (must have task admin permissions). A report for an execution other than the task's current one no-ops.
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
	if !validCostUSD(h.body.EstimatedCostUSD) {
		return badRequest("estimated_cost_usd must be a finite non-negative number")
	}
	if !validCostUSD(h.body.WorkerHours) {
		return badRequest("worker_hours must be a finite non-negative number")
	}
	if !validCostUSD(h.body.RateUSDPerWorkerHour) {
		return badRequest("rate_usd_per_worker_hour must be a finite non-negative number")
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
		return gimlet.NewJSONResponse(apimodels.ReportEngFlowCostResponse{
			Outcome: apimodels.VirtualTaskCompletionOutcomeSuccess,
			Reason:  fmt.Sprintf("completion is for execution %d but the task is on execution %d", h.body.Execution, t.Execution),
		})
	}
	if err := t.SetEngFlowCost(ctx, h.body.EstimatedCostUSD); err != nil {
		return gimlet.MakeJSONInternalErrorResponder(err)
	}

	grip.Info(ctx, message.Fields{
		"message":                "reported EngFlow cost of task",
		"task_id":                t.Id,
		"execution":              t.Execution,
		"estimated_cost_usd":     h.body.EstimatedCostUSD,
		"worker_hours":           h.body.WorkerHours,
		"rate_usd_per_worker_hr": h.body.RateUSDPerWorkerHour,
		"engflow_invocation_ids": h.body.EngFlowInvocationIDs,
	})
	return gimlet.NewJSONResponse(apimodels.ReportEngFlowCostResponse{Outcome: apimodels.VirtualTaskCompletionOutcomeSuccess})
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
