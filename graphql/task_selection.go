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
	taskErrors := make([]*TaskError, 0, len(tasks))
	for _, t := range tasks {
		if reason := op.rejectReason(t); reason != "" {
			err := &TaskError{TaskID: t.Id, Reason: reason}
			taskErrors = append(taskErrors, err)
			continue
		}
		eligible = append(eligible, t)
	}
	result.TaskErrors = taskErrors

	if len(eligible) == 0 {
		return result, nil
	}

	modified, err := op.applyOperation(ctx, eligible)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("applying %s to tasks: %s", op.name, err.Error()))
	}
	result.ModifiedTasks = modified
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

// getTaskIDsToSchedule returns the unique IDs of the tasks to schedule.
func getTaskIDsToSchedule(tasks []task.Task) []string {
	taskIDs := make([]string, 0, len(tasks))
	for _, t := range tasks {
		id := t.Id
		if displayTaskID := utility.FromStringPtr(t.DisplayTaskId); displayTaskID != "" {
			id = displayTaskID
		}
		taskIDs = append(taskIDs, id)
	}
	return utility.UniqueStrings(taskIDs)
}

// scheduleSelectedTasks schedules the schedulable tasks among the selected tasks and reports the rest as task errors.
func scheduleSelectedTasks(ctx context.Context, selectedTasks []task.Task) (*BulkTaskOperationResult, error) {
	logURL := evergreen.GetEnvironment().Settings().Ui.LogUrl
	return runBulkTaskOperation(ctx, getTaskIDsToSchedule(selectedTasks), scheduleOperation(logURL))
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
		applyOperation: func(ctx context.Context, tasks []task.Task) ([]*restModel.APITask, error) {
			modified, err := setTasksScheduled(ctx, logURL, false, tasks)
			if err != nil {
				return nil, err
			}

			var inProgressIDs []string
			for _, t := range tasks {
				if t.Status != evergreen.TaskUndispatched {
					inProgressIDs = append(inProgressIDs, t.Id)
				}
			}
			if len(inProgressIDs) == 0 {
				return modified, nil
			}
			if err := abortTasksByIDs(ctx, inProgressIDs); err != nil {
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
	taskIDs := make([]string, 0, len(selectedTasks))
	for _, t := range selectedTasks {
		taskIDs = append(taskIDs, t.Id)
	}
	logURL := evergreen.GetEnvironment().Settings().Ui.LogUrl
	return runBulkTaskOperation(ctx, taskIDs, unscheduleOperation(logURL, abort))
}
