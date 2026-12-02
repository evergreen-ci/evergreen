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
	name           string
	rejectReason   func(t task.Task) string
	applyOperation func(ctx context.Context, tasks []task.Task) ([]*restModel.APITask, error)
}

// runBulkTaskOperation applies the operation to the tasks with the given IDs and reports the tasks it rejected as task
// errors.
func runBulkTaskOperation(ctx context.Context, taskIDs []string, op bulkTaskOperation) (*BulkTaskOperationResult, error) {
	result := &BulkTaskOperationResult{
		ModifiedTasks: []*restModel.APITask{},
		TaskErrors:    []*TaskError{},
	}

	taskIDs = utility.UniqueStrings(taskIDs)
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
	errors := make([]*TaskError, 0, len(tasks))
	for _, t := range tasks {
		if reason := op.rejectReason(t); reason != "" {
			err := &TaskError{TaskID: t.Id, Reason: reason}
			errors = append(errors, err)
			continue
		}
		eligible = append(eligible, t)
	}

	modified, err := op.applyOperation(ctx, eligible)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("applying %s to tasks: %s", op.name, err.Error()))
	}
	result.ModifiedTasks = modified
	result.TaskErrors = errors
	return result, nil
}

func scheduleOperation(logURL string) bulkTaskOperation {
	return bulkTaskOperation{
		name: "schedule",
		rejectReason: func(t task.Task) string {
			if evergreen.IsGithubMergeQueueRequester(t.Requester) {
				return "merge queue tasks cannot be manually scheduled"
			}
			if !t.IsUnscheduled() {
				return "task is already scheduled or has already run"
			}
			return ""
		},
		applyOperation: func(ctx context.Context, tasks []task.Task) ([]*restModel.APITask, error) {
			return setTasksScheduled(ctx, logURL, true, tasks)
		},
	}
}

// scheduleSelectedTasks schedules the schedulable tasks among the selected tasks and reports the rest as task errors.
func scheduleSelectedTasks(ctx context.Context, selectedTasks []task.Task) (*BulkTaskOperationResult, error) {
	taskIDs := make([]string, 0, len(selectedTasks))
	for _, t := range selectedTasks {
		id := t.Id
		// Execution tasks can't be scheduled individually, use display task ID instead.
		if displayTaskID := utility.FromStringPtr(t.DisplayTaskId); displayTaskID != "" {
			id = displayTaskID
		}
		taskIDs = append(taskIDs, id)
	}
	logURL := evergreen.GetEnvironment().Settings().Ui.LogUrl
	return runBulkTaskOperation(ctx, taskIDs, scheduleOperation(logURL))
}

// unscheduleOperation unschedules scheduled tasks. If abort is true, it also aborts tasks that are in progress.
func unscheduleOperation(logURL string, abort bool) bulkTaskOperation {
	return bulkTaskOperation{
		name: "unschedule",
		rejectReason: func(t task.Task) string {
			if abort && utility.StringSliceContains(evergreen.TaskInProgressStatuses, t.Status) {
				return ""
			}
			if !t.Activated || t.Status != evergreen.TaskUndispatched {
				return "task is not scheduled"
			}
			return ""
		},
		applyOperation: func(ctx context.Context, tasks []task.Task) ([]*restModel.APITask, error) {
			var scheduledIDs []task.Task
			var inProgressIDs []string
			for _, t := range tasks {
				if t.Status == evergreen.TaskUndispatched {
					scheduledIDs = append(scheduledIDs, t)
				} else {
					inProgressIDs = append(inProgressIDs, t.Id)
				}
			}

			modified := []*restModel.APITask{}
			if len(scheduledIDs) > 0 {
				unscheduled, err := setTasksScheduled(ctx, logURL, false, scheduledIDs)
				if err != nil {
					return nil, err
				}
				modified = append(modified, unscheduled...)
			}
			if len(inProgressIDs) > 0 {
				abortInfo := task.AbortInfo{User: mustHaveUser(ctx).Username()}
				if err := task.AbortTasksByIDs(ctx, inProgressIDs, abortInfo); err != nil {
					return nil, err
				}
				aborted, err := findAPITasksByIDs(ctx, logURL, inProgressIDs)
				if err != nil {
					return nil, err
				}
				modified = append(modified, aborted...)
			}
			return modified, nil
		},
	}
}

// unscheduleSelectedTasks unschedules the scheduled tasks among the selected tasks and reports the rest as task
// errors. If abort is true, the selected tasks that are in progress are aborted.
func unscheduleSelectedTasks(ctx context.Context, selectedTasks []task.Task, abort bool) (*BulkTaskOperationResult, error) {
	taskIDs := make([]string, 0, len(selectedTasks))
	for _, t := range selectedTasks {
		taskIDs = append(taskIDs, t.Id)
	}
	logURL := evergreen.GetEnvironment().Settings().Ui.LogUrl
	return runBulkTaskOperation(ctx, taskIDs, unscheduleOperation(logURL, abort))
}
