package graphql

import (
	"context"
	"fmt"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/task"
	restModel "github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/utility"
)

const (
	maxTasksToModify = 1000
)

// resolveTasksByIDs returns the tasks with the given IDs, which may belong to different versions.
func resolveTasksByIDs(ctx context.Context, taskIDs []string) ([]task.Task, error) {
	if len(taskIDs) > maxTasksToModify {
		return nil, InputValidationError.Send(ctx, fmt.Sprintf("cannot select more than %d tasks by ID, use a filter instead", maxTasksToModify))
	}
	return findAllTasksByIds(ctx, taskIDs...)
}

// resolveTasksByFilter returns the tasks in the version that match the filter.
func resolveTasksByFilter(ctx context.Context, versionID string, f TaskFilterOptions) ([]task.Task, error) {
	v, err := model.VersionFindOneId(ctx, versionID)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("finding version '%s': %s", versionID, err.Error()))
	}
	if v == nil {
		return nil, ResourceNotFound.Send(ctx, fmt.Sprintf("version '%s' not found", versionID))
	}

	opts, err := getTasksByVersionOptions(ctx, v, f)
	if err != nil {
		return nil, err
	}
	opts.FieldsToProject = []string{
		task.IdKey,
		task.StatusKey,
		task.ActivatedKey,
		task.RequesterKey,
		task.DisplayTaskIdKey,
	}

	tasks, _, err := task.GetTasksByVersion(ctx, versionID, opts)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("getting tasks for version '%s': %s", versionID, err.Error()))
	}
	return tasks, nil
}

// bulkTaskOperation is an operation that can be applied to a set of tasks.
type bulkTaskOperation struct {
	name          string
	resolveTaskID func(t task.Task) string
	rejectReason  func(t task.Task) string
	apply         func(ctx context.Context, tasks []task.Task) ([]*restModel.APITask, error)
}

// resolveTaskIDs returns the unique IDs of the tasks the operation acts on for the selected tasks.
func (op bulkTaskOperation) resolveTaskIDs(selectedTasks []task.Task) []string {
	taskIDs := make([]string, 0, len(selectedTasks))
	for _, t := range selectedTasks {
		id := t.Id
		if op.resolveTaskID != nil {
			id = op.resolveTaskID(t)
		}
		taskIDs = append(taskIDs, id)
	}
	return utility.UniqueStrings(taskIDs)
}

// run applies the operation to the selected tasks and reports the tasks it rejected as task errors.
func (op bulkTaskOperation) run(ctx context.Context, selectedTasks []task.Task) (*BulkTaskOperationResult, error) {
	result := &BulkTaskOperationResult{
		ModifiedTasks: []*restModel.APITask{},
		TaskErrors:    []*TaskError{},
	}

	taskIDs := op.resolveTaskIDs(selectedTasks)
	if len(taskIDs) == 0 {
		return result, nil
	}
	if len(taskIDs) > maxTasksToModify {
		return nil, InputValidationError.Send(ctx, fmt.Sprintf("cannot %s more than %d tasks at once, but the selection contains %d tasks; narrow the selection", op.name, maxTasksToModify, len(taskIDs)))
	}
	tasks, err := findAllTasksByIds(ctx, taskIDs...)
	if err != nil {
		return nil, err
	}

	eligible := make([]task.Task, 0, len(tasks))
	taskErrors := make([]*TaskError, 0, len(tasks))
	for _, t := range tasks {
		if reason := op.rejectReason(t); reason != "" {
			taskErrors = append(taskErrors, &TaskError{TaskID: t.Id, Reason: reason})
			continue
		}
		eligible = append(eligible, t)
	}
	result.TaskErrors = taskErrors

	if len(eligible) == 0 {
		return result, nil
	}

	modified, err := op.apply(ctx, eligible)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("applying %s to tasks: %s", op.name, err.Error()))
	}
	result.ModifiedTasks = modified
	return result, nil
}

func scheduleOperation(ctx context.Context, logURL string) bulkTaskOperation {
	return bulkTaskOperation{
		name: "schedule",
		resolveTaskID: func(t task.Task) string {
			if displayTaskID := utility.FromStringPtr(t.DisplayTaskId); displayTaskID != "" {
				return displayTaskID
			}
			return t.Id
		},
		rejectReason: func(t task.Task) string {
			if evergreen.IsGithubMergeQueueRequester(t.Requester) {
				return "merge queue tasks cannot be manually scheduled"
			}
			if !t.IsUnscheduled() {
				return "task is already scheduled or has already run"
			}
			disabled, err := isDisabledForRequester(ctx, t.Project, t.Requester)
			if err != nil {
				return err.Error()
			}
			if disabled {
				return "project is disabled"
			}
			return ""
		},
		apply: func(ctx context.Context, tasks []task.Task) ([]*restModel.APITask, error) {
			return setTasksScheduled(ctx, logURL, true, tasks)
		},
	}
}

// scheduleSelectedTasks schedules the schedulable tasks among the selected tasks and reports the rest as task errors.
func scheduleSelectedTasks(ctx context.Context, selectedTasks []task.Task) (*BulkTaskOperationResult, error) {
	logURL := evergreen.GetEnvironment().Settings().Ui.LogUrl
	return scheduleOperation(ctx, logURL).run(ctx, selectedTasks)
}

// unscheduleOperation unschedules scheduled tasks. If abort is true, it also aborts tasks that are in progress.
func unscheduleOperation(logURL string, abort bool) bulkTaskOperation {
	return bulkTaskOperation{
		name: "unschedule",
		rejectReason: func(t task.Task) string {
			if evergreen.IsGithubMergeQueueRequester(t.Requester) {
				return "merge queue tasks cannot be manually unscheduled"
			}
			if abort && utility.StringSliceContains(evergreen.TaskInProgressStatuses, t.Status) {
				return ""
			}
			if !t.Activated || t.Status != evergreen.TaskUndispatched {
				return "task is not scheduled"
			}
			return ""
		},
		apply: func(ctx context.Context, tasks []task.Task) ([]*restModel.APITask, error) {
			modified, err := setTasksScheduled(ctx, logURL, false, tasks)
			if err != nil {
				return nil, err
			}

			var toAbort []string
			for _, t := range tasks {
				if t.Status != evergreen.TaskUndispatched {
					toAbort = append(toAbort, t.Id)
				}
			}
			if len(toAbort) == 0 {
				return modified, nil
			}
			if err := abortTasksByIDs(ctx, toAbort); err != nil {
				return nil, err
			}

			taskIDs := make([]string, 0, len(tasks))
			for _, t := range tasks {
				taskIDs = append(taskIDs, t.Id)
			}
			return findAPITasksByIDs(ctx, logURL, taskIDs)
		},
	}
}

// unscheduleSelectedTasks unschedules the scheduled tasks among the selected tasks and reports the rest as task
// errors. If abort is true, the selected tasks that are in progress are aborted.
func unscheduleSelectedTasks(ctx context.Context, selectedTasks []task.Task, abort bool) (*BulkTaskOperationResult, error) {
	logURL := evergreen.GetEnvironment().Settings().Ui.LogUrl
	return unscheduleOperation(logURL, abort).run(ctx, selectedTasks)
}
