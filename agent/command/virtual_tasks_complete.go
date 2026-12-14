package command

import (
	"context"
	"os"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/agent/internal"
	"github.com/evergreen-ci/evergreen/agent/internal/client"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/utility"
	"github.com/mitchellh/mapstructure"
	"github.com/mongodb/grip"
	"github.com/pkg/errors"
)

type completeVirtualTasks struct {
	Files    []string `mapstructure:"files" plugin:"expand"`
	Optional bool     `mapstructure:"optional"`
	base
}

// virtualTaskCompletionFile is a single virtual task completion as read from a
// completion file.
type virtualTaskCompletionFile struct {
	TaskID           string                               `json:"task_id"`
	Execution        int                                  `json:"execution"`
	Status           string                               `json:"status"`
	TestResults      *VirtualTaskTestResultsInput         `json:"test_results,omitempty"`
	Artifacts        []apimodels.VirtualTaskArtifact      `json:"artifacts,omitempty"`
	ExternalMetadata *apimodels.ExternalExecutionMetadata `json:"external_metadata,omitempty"`
	// TaskLogFile is the path (absolute or relative to the working directory)
	// of a file to upload as the virtual task's task log.
	TaskLogFile string `json:"task_log_file,omitempty"`
}

// hasUploads returns whether the virtual task has any output that must be
// uploaded on its behalf before it is push-completed.
func (e virtualTaskCompletionFile) hasUploads() bool {
	return e.TestResults != nil || e.TaskLogFile != ""
}

// VirtualTaskTestResultsInput describes the test result files to parse and upload
// for a virtual task.
type VirtualTaskTestResultsInput struct {
	Files     []VirtualTaskTestResultFileGroup `json:"files"`
	CreatedAt time.Time                        `json:"created_at,omitzero"`
	// LogDir is the dir containing the test log files referenced by
	// native test results' log_info. It must be set if any are referenced.
	LogDir string `json:"log_dir,omitempty"`
}

// GetCreatedAt returns the time the test results were created.
func (tr VirtualTaskTestResultsInput) GetCreatedAt() time.Time {
	if !utility.IsZeroTime(tr.CreatedAt) {
		return tr.CreatedAt
	}
	return time.Now()
}

// VirtualTaskTestResultFileGroup is a group of files of a single test result type.
type VirtualTaskTestResultFileGroup struct {
	Type  string   `json:"type"`
	Files []string `json:"files"`
}

// Validate checks that the test results input is well-formed.
func (tr VirtualTaskTestResultsInput) Validate() error {
	catcher := grip.NewBasicCatcher()
	catcher.NewWhen(len(tr.Files) == 0, "test_results must specify at least one file group")
	for _, group := range tr.Files {
		catcher.ErrorfWhen(len(group.Files) == 0, "test result file group '%s' must specify at least one file", group.Type)
		switch group.Type {
		case virtualTestResultTypeNative, virtualTestResultTypeGo, virtualTestResultTypeXUnit:
		default:
			catcher.Errorf("unrecognized test result type '%s'", group.Type)
		}
	}
	return catcher.Resolve()
}

// toCompletion converts a virtual task's completion file data to the API model
// for push-completing the task.
func (e virtualTaskCompletionFile) toCompletion(tr *apimodels.VirtualTaskTestResults) apimodels.VirtualTaskCompletion {
	return apimodels.VirtualTaskCompletion{
		TaskID:           e.TaskID,
		Execution:        e.Execution,
		Status:           e.Status,
		Artifacts:        e.Artifacts,
		ExternalMetadata: e.ExternalMetadata,
		TestResults:      tr,
	}
}

func completeVirtualTasksFactory() Command   { return &completeVirtualTasks{} }
func (c *completeVirtualTasks) Name() string { return "virtual_tasks.complete" }

func (c *completeVirtualTasks) ParseParams(params map[string]any) error {
	if err := mapstructure.Decode(params, c); err != nil {
		return errors.Wrap(err, "decoding mapstructure params")
	}
	if len(c.Files) == 0 {
		return errors.New("must provide at least 1 file containing virtual task completions")
	}
	return nil
}

func (c *completeVirtualTasks) Execute(ctx context.Context, comm client.Communicator, logger client.LoggerProducer, conf *internal.TaskConfig) error {
	if err := util.ExpandValues(c, &conf.Expansions); err != nil {
		return errors.Wrap(err, "applying expansions")
	}

	include := utility.NewGitIgnoreFileMatcher(conf.WorkDir, c.Files...)
	b := utility.FileListBuilder{
		WorkingDir: conf.WorkDir,
		Include:    include,
	}
	var err error
	if c.Files, err = b.Build(); err != nil {
		return errors.Wrap(err, "building wildcard paths")
	}

	if len(c.Files) == 0 {
		if c.Optional {
			logger.Task().Infof(ctx, "No files found and optional is true, skipping command '%s'.", c.Name())
			return nil
		}
		return errors.Errorf("no files found for command '%s'", c.Name())
	}

	var entries []virtualTaskCompletionFile
	catcher := grip.NewBasicCatcher()
	for _, fn := range c.Files {
		if ctx.Err() != nil {
			catcher.Wrapf(ctx.Err(), "cancelled before processing file '%s'", fn)
			break
		}
		fileEntries, err := readVirtualTaskCompletionsFile(conf, fn)
		if err != nil {
			catcher.Wrap(err, "reading virtual task completions files")
			continue
		}
		entries = append(entries, fileEntries...)
	}
	if catcher.HasErrors() {
		return errors.WithStack(catcher.Resolve())
	}

	if len(entries) == 0 {
		logger.Task().Warning(ctx, "No virtual task completions found in files.")
		return nil
	}

	logger.Task().Infof(ctx, "Completing %d virtual task(s).", len(entries))

	catcher.Wrap(processVirtualTaskCompletions(ctx, comm, logger, conf, entries), "processing virtual task completions")

	return errors.WithStack(catcher.Resolve())
}

// processVirtualTaskCompletions uploads task logs and test results and
// push-completes the provided virtual task completion entries.
func processVirtualTaskCompletions(ctx context.Context, comm client.Communicator, logger client.LoggerProducer, conf *internal.TaskConfig, entries []virtualTaskCompletionFile) error {
	catcher := grip.NewBasicCatcher()

	withoutUploads, withUploads, err := partitionCompletions(entries)
	catcher.Wrap(err, "partitioning virtual task completions")

	if len(withoutUploads) > 0 {
		catcher.Wrap(completeVirtualTaskBatches(ctx, comm, logger, conf, withoutUploads), "push-completing virtual tasks without uploads")
	}

	for i := 0; i < len(withUploads); i += evergreen.MaxVirtualTaskBatchSize {
		end := min(i+evergreen.MaxVirtualTaskBatchSize, len(withUploads))
		batch := withUploads[i:end]

		completions, err := uploadForCompletions(ctx, comm, logger, conf, batch)
		catcher.Wrapf(err, "uploading task logs and test results for virtual tasks (batch between indexes %d-%d)", i, end)

		if len(completions) > 0 {
			catcher.Wrapf(completeVirtualTaskBatches(ctx, comm, logger, conf, completions), "push-completing virtual tasks with uploads (batch between indexes %d-%d)", i, end)
		}
	}

	return catcher.Resolve()
}

// partitionCompletions splits entries into completions that have nothing to
// upload and those with a task log or test results to upload. Tasks that are
// duplicate or contain invalid test results are dropped and reported as errors.
func partitionCompletions(entries []virtualTaskCompletionFile) (withoutUploads []apimodels.VirtualTaskCompletion, withUploads []virtualTaskCompletionFile, err error) {
	catcher := grip.NewBasicCatcher()
	withoutUploads = make([]apimodels.VirtualTaskCompletion, 0, len(entries))
	seenUploads := map[string]bool{}
	for _, entry := range entries {
		if !entry.hasUploads() {
			withoutUploads = append(withoutUploads, entry.toCompletion(nil))
			continue
		}
		if entry.TestResults != nil {
			if err := entry.TestResults.Validate(); err != nil {
				catcher.Wrapf(err, "virtual task '%s'", entry.TaskID)
				continue
			}
		}
		if seenUploads[entry.TaskID] {
			catcher.Errorf("virtual task '%s' specifies test results or a task log more than once", entry.TaskID)
			continue
		}
		seenUploads[entry.TaskID] = true
		withUploads = append(withUploads, entry)
	}
	return withoutUploads, withUploads, catcher.Resolve()
}

// uploadForCompletions prepares each entry's virtual task, uploads its task log
// and test results, and returns the completions to push. Tasks that fail to
// prepare are logged and skipped.
func uploadForCompletions(ctx context.Context, comm client.Communicator, logger client.LoggerProducer, conf *internal.TaskConfig, entries []virtualTaskCompletionFile) ([]apimodels.VirtualTaskCompletion, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	catcher := grip.NewBasicCatcher()

	td := client.TaskData{ID: conf.Task.Id, Secret: conf.Task.Secret}
	prepared, err := prepareVirtualTasks(ctx, comm, td, logger, entries)
	catcher.Wrap(err, "preparing virtual tasks for upload")

	completions := make([]apimodels.VirtualTaskCompletion, 0, len(entries))
	for _, entry := range entries {
		prep, ok := prepared[entry.TaskID]
		if !ok {
			// The task could not be prepared for upload, so it cannot safely
			// have its task log or test results pushed.
			logger.Task().Warningf(ctx, "Skipping virtual task '%s' because it could not be prepared for upload.", entry.TaskID)
			continue
		}
		if prep.Reason != "" {
			logger.Task().Infof(ctx, "Skipping uploads for virtual task '%s': %s", entry.TaskID, prep.Reason)
			continue
		}

		completion, err := uploadEntryOutputs(ctx, logger, conf, entry, prep)
		if err != nil {
			logger.Task().Errorf(ctx, "Upload for virtual task '%s' failed: %s", entry.TaskID, err)
			catcher.Errorf("virtual task '%s': %s", entry.TaskID, err)
		}
		// Push-complete the task with its declared status even if an upload
		// failed. This avoids leaving the task stuck in an intermediate state
		// where the virtual task has CompletedBy set but no finished state.
		completions = append(completions, completion)
	}
	return completions, catcher.Resolve()
}

// uploadEntryOutputs uploads the task log and test results for a virtual task
// and returns its push-completion data, including test result stats. The
// completion is returned even if an upload fails, in which case it only has
// the outputs that were uploaded successfully.
func uploadEntryOutputs(ctx context.Context, logger client.LoggerProducer, conf *internal.TaskConfig, entry virtualTaskCompletionFile, prep apimodels.VirtualTaskPreparationResult) (apimodels.VirtualTaskCompletion, error) {
	catcher := grip.NewBasicCatcher()
	if entry.TaskLogFile != "" {
		catcher.Wrap(UploadVirtualTaskLog(ctx, conf, *prep.TestResultsInfo, entry.TaskLogFile), "uploading task log")
	}

	var stats *apimodels.VirtualTaskTestResults
	if entry.TestResults != nil {
		var err error
		stats, err = ProcessVirtualTaskTestResultFiles(ctx, conf, logger, *prep.TestResultsInfo, prep.TaskCreateTime, *entry.TestResults)
		catcher.Wrap(err, "uploading test results")
	}

	return entry.toCompletion(stats), catcher.Resolve()
}

// prepareVirtualTasks prepares virtual tasks for uploads by validating and
// locking them. If the preparation succeeds and the task is ready for uploads,
// it returns all the prepared virtual tasks and their task info.
func prepareVirtualTasks(ctx context.Context, comm client.Communicator, td client.TaskData, logger client.LoggerProducer, entries []virtualTaskCompletionFile) (map[string]apimodels.VirtualTaskPreparationResult, error) {
	preparations := make([]apimodels.VirtualTaskPreparation, len(entries))
	for i, entry := range entries {
		preparations[i] = apimodels.VirtualTaskPreparation{
			TaskID:    entry.TaskID,
			Execution: entry.Execution,
		}
	}

	catcher := grip.NewBasicCatcher()
	prepared := map[string]apimodels.VirtualTaskPreparationResult{}
	for i := 0; i < len(preparations); i += evergreen.MaxVirtualTaskBatchSize {
		end := min(i+evergreen.MaxVirtualTaskBatchSize, len(preparations))
		batch := preparations[i:end]

		resp, err := comm.PrepareVirtualTasks(ctx, td, batch)
		if err != nil {
			catcher.Wrapf(err, "preparing virtual tasks (batch between indexes %d-%d)", i, end)
			continue
		}
		for _, result := range resp.Results {
			switch result.Outcome {
			case apimodels.VirtualTaskCompletionOutcomeFailed:
				logger.Task().Errorf(ctx, "Virtual task '%s' preparation failed: %s", result.TaskID, result.Reason)
				catcher.Errorf("virtual task '%s': %s", result.TaskID, result.Reason)
			case apimodels.VirtualTaskCompletionOutcomeSuccess:
				prepared[result.TaskID] = result
			default:
				catcher.Errorf("virtual task '%s': unrecognized preparation outcome '%s'", result.TaskID, result.Outcome)
			}
		}
	}
	return prepared, catcher.Resolve()
}

// completeVirtualTaskBatches push-completes the given virtual tasks in batches.
func completeVirtualTaskBatches(ctx context.Context, comm client.Communicator, logger client.LoggerProducer, conf *internal.TaskConfig, completions []apimodels.VirtualTaskCompletion) error {
	td := client.TaskData{ID: conf.Task.Id, Secret: conf.Task.Secret}
	catcher := grip.NewBasicCatcher()
	for i := 0; i < len(completions); i += evergreen.MaxVirtualTaskBatchSize {
		end := min(i+evergreen.MaxVirtualTaskBatchSize, len(completions))
		batch := completions[i:end]

		resp, err := comm.CompleteVirtualTasks(ctx, td, batch)
		if err != nil {
			catcher.Wrapf(err, "completing virtual tasks (batch between indexes %d-%d)", i, end)
			continue
		}

		for _, result := range resp.Results {
			if result.Outcome == apimodels.VirtualTaskCompletionOutcomeFailed {
				logger.Task().Errorf(ctx, "Virtual task '%s' completion failed: %s", result.TaskID, result.Reason)
				catcher.Errorf("virtual task '%s': %s", result.TaskID, result.Reason)
			} else if result.Reason != "" {
				logger.Task().Infof(ctx, "Skipping push-completion for virtual task '%s', no-opping: %s", result.TaskID, result.Reason)
			} else {
				logger.Task().Infof(ctx, "Virtual task '%s' completed successfully.", result.TaskID)
			}
		}
	}
	return catcher.Resolve()
}

func readVirtualTaskCompletionsFile(conf *internal.TaskConfig, fn string) ([]virtualTaskCompletionFile, error) {
	fileLoc := GetWorkingDirectory(conf, fn)
	f, err := os.Open(fileLoc)
	if err != nil {
		return nil, errors.Wrapf(err, "opening file '%s'", fn)
	}
	defer f.Close()

	var completions []virtualTaskCompletionFile
	if err := utility.ReadJSON(f, &completions); err != nil {
		return nil, errors.Wrapf(err, "reading JSON from file '%s'", fn)
	}
	return completions, nil
}
