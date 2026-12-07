package route

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/evergreen-ci/evergreen"
	serviceModel "github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/gimlet"
	"github.com/pkg/errors"
)

// taskRestartHandler implements the route POST /tasks/{task_id}/restart. It
// fetches the task and project and calls the service function to restart the
// task (or display task).
//
// Restart requests made while a display task reset is pending are additive: a
// full restart supersedes a pending restart of specific execution tasks, and
// restarts of specific execution tasks are merged together. FailedOnly and
// ExecutionTaskIDs are mutually exclusive and overwrite one another.
type taskRestartHandler struct {
	// If set for a display task, restarts only failed execution tasks. When
	// used with a non-display task, this parameter has no effect. Mutually
	// exclusive with ExecutionTaskIDs.
	FailedOnly bool `json:"failed_only"`
	// If set for a display task, restarts only the execution tasks with these
	// IDs, regardless of whether they failed. Each ID must be an execution task
	// of the display task. Mutually exclusive with FailedOnly.
	ExecutionTaskIDs []string `json:"execution_task_ids,omitempty"`

	taskId   string
	username string
}

func makeTaskRestartHandler() gimlet.RouteHandler {
	return &taskRestartHandler{}
}

// Factory creates an instance of the handler.
//
//	@Summary		Restart a task
//	@Description	Restarts the task of the given ID. For a display task, "failed_only" restarts only failed execution tasks and "execution_task_ids" restarts only the listed execution tasks; these options are mutually exclusive.
//	@Tags			tasks
//	@Router			/tasks/{task_id}/restart [post]
//	@Security		Api-User || Api-Key
//	@Param			task_id		path		string				true	"task ID"
//	@Param			{object}	body		taskRestartHandler	false	"parameters"
//	@Success		200			{object}	model.APITask
func (trh *taskRestartHandler) Factory() gimlet.RouteHandler {
	return &taskRestartHandler{}
}

// ParseAndValidate fetches the taskId and Project from the request context and
// sets them on the taskRestartHandler to be used by Execute.
func (trh *taskRestartHandler) Parse(ctx context.Context, r *http.Request) error {
	projCtx := MustHaveProjectContext(ctx)
	if projCtx.Task == nil {
		return gimlet.ErrorResponse{
			Message:    "task not found",
			StatusCode: http.StatusNotFound,
		}
	}
	if projCtx.ProjectRef == nil {
		return gimlet.ErrorResponse{
			Message:    "project not found",
			StatusCode: http.StatusNotFound,
		}
	}
	trh.taskId = projCtx.Task.Id
	u := MustHaveUser(ctx)
	trh.username = u.Username()

	b, err := io.ReadAll(r.Body)
	if err != nil {
		return errors.Wrapf(err, "reading body")
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, trh); err != nil {
			return errors.Wrapf(err, "parsing request's body as JSON for following task ID: '%s'.", trh.taskId)
		}
	}

	return nil
}

// Execute calls the data ResetTask function and returns the refreshed
// task from the service.
func (trh *taskRestartHandler) Run(ctx context.Context) gimlet.Responder {
	err := resetTask(ctx, evergreen.GetEnvironment().Settings(), trh.taskId, trh.username, trh.FailedOnly, trh.ExecutionTaskIDs)
	if err != nil {
		return gimlet.MakeJSONErrorResponder(err)
	}

	refreshedTask, err := task.FindOneId(ctx, trh.taskId)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding updated task '%s'", trh.taskId))
	}
	if refreshedTask == nil {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("task '%s' not found", trh.taskId),
		})
	}

	taskModel := &model.APITask{}
	err = taskModel.BuildFromService(ctx, refreshedTask, &model.APITaskArgs{IncludeProjectIdentifier: true, IncludeAMI: true})
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "converting task '%s' to API model", trh.taskId))
	}
	return gimlet.NewJSONResponse(taskModel)
}

// resetTask sets the task to be in an unexecuted state and prepares it to be run again.
// If given an execution task, marks the display task for reset. If execTaskIDs is set, only
// those execution tasks of the display task are restarted.
func resetTask(ctx context.Context, settings *evergreen.Settings, taskId, username string, failedOnly bool, execTaskIDs []string) error {
	t, err := task.FindOneId(ctx, taskId)
	if err != nil {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    errors.Wrapf(err, "finding task '%s'", t).Error(),
		}
	}
	if t == nil {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("task '%s' not found", taskId),
		}
	}
	if evergreen.IsGithubMergeQueueRequester(t.Requester) {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    "merge queue tasks cannot be manually restarted",
		}
	}
	if failedOnly && len(execTaskIDs) > 0 {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    "cannot restart only failed execution tasks and a specific set of execution tasks at the same time",
		}
	}
	if err := serviceModel.ValidateExecutionTasksToRestart(t, execTaskIDs); err != nil {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    err.Error(),
		}
	}
	return errors.Wrapf(serviceModel.ResetTaskOrDisplayTask(ctx, settings, t, serviceModel.ResetTaskOptions{
		User:             username,
		Origin:           evergreen.RESTV2Package,
		FailedOnly:       failedOnly,
		ExecutionTaskIDs: execTaskIDs,
	}), "resetting task '%s'", taskId)
}
