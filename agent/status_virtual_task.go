package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/agent/command"
	"github.com/evergreen-ci/evergreen/agent/internal/client"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/mongodb/grip"
	"github.com/pkg/errors"
)

// virtualTaskTestResultsRequest is the request body for uploading virtual
// tasks' test results using the agent's local status server.
type virtualTaskTestResultsRequest struct {
	Tasks []virtualTaskTestResults `json:"tasks"`
}

type virtualTaskTestResults struct {
	TaskID      string                               `json:"task_id"`
	Execution   int                                  `json:"execution"`
	TestResults *command.VirtualTaskTestResultsInput `json:"test_results,omitempty"`
	// TaskLogFile is the path (absolute or relative to the working directory)
	// of a file to upload as the virtual task's task log.
	TaskLogFile string `json:"task_log_file,omitempty"`
}

// virtualTaskTestResultsResponse contains the per-virtual-task outcomes of
// test results upload.
type virtualTaskTestResultsResponse struct {
	Results []virtualTaskTestResultsResult `json:"results"`
}

type virtualTaskTestResultsResult struct {
	TaskID      string                            `json:"task_id"`
	TestResults *apimodels.VirtualTaskTestResults `json:"test_results,omitempty"`
	Error       string                            `json:"error,omitempty"`
}

// uploadVirtualTaskTestResultsHandler uploads test results and task logs for
// virtual tasks. It returns each task's test result stats so the caller can
// push-complete the tasks itself.
// Callers are expected to upload all test results for a virtual task in a
// single request.
func (a *Agent) uploadVirtualTaskTestResultsHandler(w http.ResponseWriter, r *http.Request) {
	payload, err := io.ReadAll(r.Body)
	if err != nil {
		writeAgentHandlerError(w, http.StatusInternalServerError, errors.Wrap(err, "reading virtual task test results request body"))
		return
	}
	var req virtualTaskTestResultsRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		writeAgentHandlerError(w, http.StatusBadRequest, errors.Wrap(err, "unmarshalling virtual task test results request body as JSON"))
		return
	}

	catcher := grip.NewBasicCatcher()
	catcher.NewWhen(len(req.Tasks) == 0, "must specify at least one virtual task")
	for _, task := range req.Tasks {
		if task.TestResults == nil {
			catcher.ErrorfWhen(task.TaskLogFile == "", "virtual task '%s' must specify test_results or task_log_file", task.TaskID)
			continue
		}
		catcher.Wrapf(task.TestResults.Validate(), "virtual task '%s'", task.TaskID)
	}
	if catcher.HasErrors() {
		writeAgentHandlerError(w, http.StatusBadRequest, errors.Wrap(catcher.Resolve(), "validating virtual task test results"))
		return
	}

	a.uploadVirtualTaskTestResultsMutex.RLock()
	upload := a.uploadVirtualTaskTestResults
	a.uploadVirtualTaskTestResultsMutex.RUnlock()
	if upload == nil {
		writeAgentHandlerError(w, http.StatusInternalServerError, errors.New("no task is currently running"))
		return
	}

	// Bound the number of test result uploads running at once so a task can't
	// overwhelm the host by uploading many test results simultaneously.
	select {
	case a.virtualTaskTestResultsRequestSem <- struct{}{}:
		defer func() { <-a.virtualTaskTestResultsRequestSem }()
	case <-r.Context().Done():
		writeAgentHandlerError(w, http.StatusServiceUnavailable, errors.Wrap(r.Context().Err(), "waiting to upload virtual task test results"))
		return
	}

	resp, err := upload(r.Context(), req)
	if err != nil {
		writeAgentHandlerError(w, http.StatusInternalServerError, err)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		grip.Error(r.Context(), errors.Wrap(err, "writing virtual task test results response"))
	}
}

// uploadVirtualTaskTestResults prepares and uploads test results and task logs
// for each of the given virtual tasks using the runner's task output, and
// returns the per-task outcomes. A failure to upload an individual task's
// outputs is reported in that task's result rather than failing the whole
// request.
func (tc *taskContext) uploadVirtualTaskTestResults(ctx context.Context, comm client.Communicator, req virtualTaskTestResultsRequest) (*virtualTaskTestResultsResponse, error) {
	prepared := make(map[string]apimodels.VirtualTaskPreparationResult, len(req.Tasks))
	for i := 0; i < len(req.Tasks); i += evergreen.MaxVirtualTaskBatchSize {
		end := min(i+evergreen.MaxVirtualTaskBatchSize, len(req.Tasks))
		batch := req.Tasks[i:end]

		preparations := make([]apimodels.VirtualTaskPreparation, len(batch))
		for j, task := range batch {
			preparations[j] = apimodels.VirtualTaskPreparation{TaskID: task.TaskID, Execution: task.Execution}
		}

		prep, err := comm.PrepareVirtualTasks(ctx, tc.task, preparations)
		if err != nil {
			return nil, errors.Wrapf(err, "preparing virtual tasks (batch between indexes %d-%d)", i, end)
		}
		for _, result := range prep.Results {
			prepared[result.TaskID] = result
		}
	}

	resp := &virtualTaskTestResultsResponse{Results: make([]virtualTaskTestResultsResult, 0, len(req.Tasks))}
	for _, task := range req.Tasks {
		resp.Results = append(resp.Results, tc.uploadEntryTestResults(ctx, prepared[task.TaskID], task))
	}
	return resp, nil
}

func (tc *taskContext) uploadEntryTestResults(ctx context.Context, prep apimodels.VirtualTaskPreparationResult, task virtualTaskTestResults) virtualTaskTestResultsResult {
	result := virtualTaskTestResultsResult{TaskID: task.TaskID}

	if prep.TaskID == "" {
		result.Error = "virtual task was not prepared for upload"
		return result
	}
	if prep.Outcome != apimodels.VirtualTaskCompletionOutcomeSuccess || prep.Reason != "" {
		result.Error = errors.Errorf("cannot upload for virtual task '%s': %s", task.TaskID, prep.Reason).Error()
		return result
	}

	catcher := grip.NewBasicCatcher()
	if task.TaskLogFile != "" {
		catcher.Wrap(command.UploadVirtualTaskLog(ctx, tc.taskConfig, *prep.TestResultsInfo, task.TaskLogFile), "uploading task log")
	}
	if task.TestResults != nil {
		stats, err := command.ProcessVirtualTaskTestResultFiles(ctx, tc.taskConfig, tc.logger, *prep.TestResultsInfo, prep.TaskCreateTime, *task.TestResults)
		catcher.Wrap(err, "uploading test results")
		result.TestResults = stats
	}
	if catcher.HasErrors() {
		result.Error = catcher.Resolve().Error()
	}
	return result
}
