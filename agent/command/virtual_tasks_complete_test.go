package command

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/agent/internal"
	"github.com/evergreen-ci/evergreen/agent/internal/client"
	agentutil "github.com/evergreen-ci/evergreen/agent/internal/testutil"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompleteVirtualTasksParseParams(t *testing.T) {
	t.Run("NoFilesShouldError", func(t *testing.T) {
		cmd := &completeVirtualTasks{}
		require.Error(t, cmd.ParseParams(map[string]any{}))
	})
	t.Run("ValidParamsDecodeCorrectly", func(t *testing.T) {
		cmd := &completeVirtualTasks{}
		require.NoError(t, cmd.ParseParams(map[string]any{
			"files":    []string{"results.json"},
			"optional": true,
		}))
		assert.Equal(t, []string{"results.json"}, cmd.Files)
		assert.True(t, cmd.Optional)
	})
}

func TestCompleteVirtualTasksExecute(t *testing.T) {
	for tName, tCase := range map[string]func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig){
		"FileNotFoundShouldError": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			cmd := &completeVirtualTasks{Files: []string{"nonexistent.json"}}
			require.Error(t, cmd.Execute(ctx, comm, logger, conf))
		},
		"OptionalNoFilesSucceeds": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			cmd := &completeVirtualTasks{Files: []string{"nonexistent_*.json"}, Optional: true}
			assert.NoError(t, cmd.Execute(ctx, comm, logger, conf))
		},
		"SingleFileSuccess": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			completions := []apimodels.VirtualTaskCompletion{
				{TaskID: "task1", Execution: 0, Status: evergreen.TaskSucceeded},
				{TaskID: "task2", Execution: 0, Status: evergreen.TaskFailed},
			}
			path := filepath.Join(conf.WorkDir, "results.json")
			require.NoError(t, utility.WriteJSONFile(path, completions))

			cmd := &completeVirtualTasks{Files: []string{"results.json"}}
			require.NoError(t, cmd.Execute(ctx, comm, logger, conf))

			assert.Len(t, comm.CompleteVirtualTasksCompletions, 2)
			assert.Equal(t, "task1", comm.CompleteVirtualTasksCompletions[0].TaskID)
			assert.Equal(t, "task2", comm.CompleteVirtualTasksCompletions[1].TaskID)
		},
		"MultipleFilesAggregated": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			require.NoError(t, utility.WriteJSONFile(
				filepath.Join(conf.WorkDir, "results1.json"),
				[]apimodels.VirtualTaskCompletion{{TaskID: "task1", Execution: 0, Status: evergreen.TaskSucceeded}},
			))
			require.NoError(t, utility.WriteJSONFile(
				filepath.Join(conf.WorkDir, "results2.json"),
				[]apimodels.VirtualTaskCompletion{{TaskID: "task2", Execution: 0, Status: evergreen.TaskSucceeded}},
			))

			cmd := &completeVirtualTasks{Files: []string{"results1.json", "results2.json"}}
			require.NoError(t, cmd.Execute(ctx, comm, logger, conf))

			assert.Len(t, comm.CompleteVirtualTasksCompletions, 2)
		},
		"BatchesOver100": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			completions := make([]apimodels.VirtualTaskCompletion, 150)
			for i := range completions {
				completions[i] = apimodels.VirtualTaskCompletion{TaskID: "task", Execution: 0, Status: evergreen.TaskSucceeded}
			}
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "results.json"), completions))

			cmd := &completeVirtualTasks{Files: []string{"results.json"}}
			require.NoError(t, cmd.Execute(ctx, comm, logger, conf))

			assert.Len(t, comm.CompleteVirtualTasksCompletions, 150)
			assert.Equal(t, 2, comm.CompleteVirtualTasksCallCount)
		},
		"APIFailureReturnsError": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			require.NoError(t, utility.WriteJSONFile(
				filepath.Join(conf.WorkDir, "results.json"),
				[]apimodels.VirtualTaskCompletion{{TaskID: "task1", Execution: 0, Status: evergreen.TaskSucceeded}},
			))
			comm.CompleteVirtualTasksShouldFail = true

			cmd := &completeVirtualTasks{Files: []string{"results.json"}}
			assert.Error(t, cmd.Execute(ctx, comm, logger, conf))
		},
		"PartialTaskFailureReturnsError": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			require.NoError(t, utility.WriteJSONFile(
				filepath.Join(conf.WorkDir, "results.json"),
				[]apimodels.VirtualTaskCompletion{
					{TaskID: "task1", Execution: 0, Status: evergreen.TaskSucceeded},
					{TaskID: "task2", Execution: 0, Status: evergreen.TaskSucceeded},
				},
			))
			comm.CompleteVirtualTasksResponse = &apimodels.CompleteVirtualTasksResponse{
				Results: []apimodels.VirtualTaskCompletionResult{
					{TaskID: "task1", Outcome: apimodels.VirtualTaskCompletionOutcomeSuccess},
					{TaskID: "task2", Outcome: apimodels.VirtualTaskCompletionOutcomeFailed, Reason: "task is not a virtual task"},
				},
			}

			cmd := &completeVirtualTasks{Files: []string{"results.json"}}
			err := cmd.Execute(ctx, comm, logger, conf)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "task2")
		},
		"InvalidJSONShouldError": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			path := filepath.Join(conf.WorkDir, "bad.json")
			require.NoError(t, utility.WriteFile(path, "not valid json"))

			cmd := &completeVirtualTasks{Files: []string{"bad.json"}}
			assert.Error(t, cmd.Execute(ctx, comm, logger, conf))
		},
		"EmptyCompletionsArraySucceeds": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			require.NoError(t, utility.WriteJSONFile(
				filepath.Join(conf.WorkDir, "empty.json"),
				[]apimodels.VirtualTaskCompletion{},
			))

			cmd := &completeVirtualTasks{Files: []string{"empty.json"}}
			require.NoError(t, cmd.Execute(ctx, comm, logger, conf))

			assert.Empty(t, comm.CompleteVirtualTasksCompletions)
		},
		"TestResultsUploadedAndTaskPushCompletedWithStats": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			conf.Task.TaskOutputInfo = agentutil.InitializeTaskOutput(t)
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "native.json"), nativeTestResults{Results: []nativeTestResult{
				{TestFile: "test1", Status: evergreen.TestSucceededStatus},
			}}))
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "results.json"), []virtualTaskCompletionFile{
				{
					TaskID:    "task1",
					Execution: 0,
					Status:    evergreen.TaskSucceeded,
					TestResults: &VirtualTaskTestResultsInput{
						Files: []VirtualTaskTestResultFileGroup{
							{
								Type:  virtualTestResultTypeNative,
								Files: []string{"native.json"},
							},
						},
					},
				},
			}))

			cmd := &completeVirtualTasks{Files: []string{"results.json"}}
			require.NoError(t, cmd.Execute(ctx, comm, logger, conf))

			assert.Equal(t, 1, comm.PrepareVirtualTasksCallCount)
			assert.Equal(t, 1, comm.CompleteVirtualTasksCallCount)
			require.Len(t, comm.CompleteVirtualTasksCompletions, 1)
			require.NotNil(t, comm.CompleteVirtualTasksCompletions[0].TestResults)
			assert.Equal(t, 1, comm.CompleteVirtualTasksCompletions[0].TestResults.Stats.TotalCount)
		},
		"PrepareFailureSkipsTaskAndErrors": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			comm.PrepareVirtualTasksResponse = &apimodels.PrepareVirtualTasksResponse{Results: []apimodels.VirtualTaskPreparationResult{
				{TaskID: "task1", Outcome: apimodels.VirtualTaskCompletionOutcomeFailed, Reason: "task is not a virtual task"},
			}}
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "results.json"), []virtualTaskCompletionFile{
				{
					TaskID:    "task1",
					Execution: 0,
					Status:    evergreen.TaskSucceeded,
					TestResults: &VirtualTaskTestResultsInput{
						Files: []VirtualTaskTestResultFileGroup{
							{
								Type:  virtualTestResultTypeNative,
								Files: []string{"native.json"},
							},
						},
					},
				},
			}))

			cmd := &completeVirtualTasks{Files: []string{"results.json"}}
			err := cmd.Execute(ctx, comm, logger, conf)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "task1")
			assert.Equal(t, 1, comm.PrepareVirtualTasksCallCount)
			assert.Zero(t, comm.CompleteVirtualTasksCallCount)
		},
		"PrepareNoopSkipsUploadAndCompletion": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			comm.PrepareVirtualTasksResponse = &apimodels.PrepareVirtualTasksResponse{Results: []apimodels.VirtualTaskPreparationResult{
				{TaskID: "task1", Outcome: apimodels.VirtualTaskCompletionOutcomeSuccess, Reason: "task is already finished"},
			}}
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "results.json"), []virtualTaskCompletionFile{
				{
					TaskID:    "task1",
					Execution: 0,
					Status:    evergreen.TaskSucceeded,
					TestResults: &VirtualTaskTestResultsInput{
						Files: []VirtualTaskTestResultFileGroup{
							{
								Type:  virtualTestResultTypeNative,
								Files: []string{"native.json"},
							},
						},
					},
				},
			}))

			cmd := &completeVirtualTasks{Files: []string{"results.json"}}
			require.NoError(t, cmd.Execute(ctx, comm, logger, conf))
			assert.Equal(t, 1, comm.PrepareVirtualTasksCallCount)
			assert.Zero(t, comm.CompleteVirtualTasksCallCount)
		},
		"DuplicateTestResultTaskIDsError": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			conf.Task.TaskOutputInfo = agentutil.InitializeTaskOutput(t)
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "native.json"), nativeTestResults{Results: []nativeTestResult{
				{TestFile: "test1", Status: evergreen.TestSucceededStatus},
			}}))
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "results.json"), []virtualTaskCompletionFile{
				{
					TaskID:    "task1",
					Execution: 0,
					Status:    evergreen.TaskSucceeded,
					TestResults: &VirtualTaskTestResultsInput{
						Files: []VirtualTaskTestResultFileGroup{
							{
								Type:  virtualTestResultTypeNative,
								Files: []string{"native.json"},
							},
						},
					},
				},
				{
					TaskID:    "task1",
					Execution: 0,
					Status:    evergreen.TaskSucceeded,
					TestResults: &VirtualTaskTestResultsInput{
						Files: []VirtualTaskTestResultFileGroup{
							{
								Type:  virtualTestResultTypeNative,
								Files: []string{"native.json"},
							},
						},
					},
				},
			}))

			cmd := &completeVirtualTasks{Files: []string{"results.json"}}
			err := cmd.Execute(ctx, comm, logger, conf)
			assert.Error(t, err)
			assert.Equal(t, 1, comm.PrepareVirtualTasksCallCount)
			assert.Equal(t, 1, comm.CompleteVirtualTasksCallCount)
		},
		"TestResultsUploadFailureStillCompletesAndErrors": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "native.json"), nativeTestResults{Results: []nativeTestResult{
				{TestFile: "test1", Status: evergreen.TestSucceededStatus},
			}}))
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "results.json"), []virtualTaskCompletionFile{
				{
					TaskID:    "task1",
					Execution: 0,
					Status:    evergreen.TaskSucceeded,
					TestResults: &VirtualTaskTestResultsInput{Files: []VirtualTaskTestResultFileGroup{
						{Type: virtualTestResultTypeNative, Files: []string{"native.json"}},
					}},
				},
			}))

			cmd := &completeVirtualTasks{Files: []string{"results.json"}}
			err := cmd.Execute(ctx, comm, logger, conf)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "task1")
			assert.Equal(t, 1, comm.PrepareVirtualTasksCallCount)
			assert.Equal(t, 1, comm.CompleteVirtualTasksCallCount)
			require.Len(t, comm.CompleteVirtualTasksCompletions, 1)
			assert.Nil(t, comm.CompleteVirtualTasksCompletions[0].TestResults)
		},
		"TaskLogUploadedUnderVirtualTaskAndTaskPushCompleted": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			conf.Task.TaskOutputInfo = agentutil.InitializeTaskOutput(t)
			require.NoError(t, os.WriteFile(filepath.Join(conf.WorkDir, "fetch.log"), []byte("shard 1 could not be fetched\n"), 0644))
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "results.json"), []virtualTaskCompletionFile{
				{
					TaskID:      "task1",
					Execution:   0,
					Status:      evergreen.TaskFailed,
					TaskLogFile: "fetch.log",
				},
			}))

			cmd := &completeVirtualTasks{Files: []string{"results.json"}}
			require.NoError(t, cmd.Execute(ctx, comm, logger, conf))

			assert.Equal(t, 1, comm.PrepareVirtualTasksCallCount)
			assert.Equal(t, 1, comm.CompleteVirtualTasksCallCount)

			vTask := task.Task{Id: "task1", Status: evergreen.TaskFailed, TaskOutputInfo: conf.Task.TaskOutputInfo}
			it, err := vTask.GetTaskLogs(ctx, task.TaskLogGetOptions{LogType: task.TaskLogTypeTask})
			require.NoError(t, err)
			var lines []string
			for it.Next() {
				lines = append(lines, it.Item().Data)
			}
			assert.NoError(t, it.Close())
			require.NoError(t, it.Err())
			assert.Equal(t, []string{"shard 1 could not be fetched"}, lines)
		},
		"TaskLogUploadFailureStillCompletesWithTestResultsAndErrors": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			conf.Task.TaskOutputInfo = agentutil.InitializeTaskOutput(t)
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "native.json"), nativeTestResults{Results: []nativeTestResult{
				{TestFile: "test1", Status: evergreen.TestSucceededStatus},
			}}))
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "results.json"), []virtualTaskCompletionFile{
				{
					TaskID:    "task1",
					Execution: 0,
					Status:    evergreen.TaskSucceeded,
					TestResults: &VirtualTaskTestResultsInput{Files: []VirtualTaskTestResultFileGroup{
						{Type: virtualTestResultTypeNative, Files: []string{"native.json"}},
					}},
					TaskLogFile: "missing.log",
				},
			}))

			cmd := &completeVirtualTasks{Files: []string{"results.json"}}
			err := cmd.Execute(ctx, comm, logger, conf)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "uploading task log")
			assert.Equal(t, 1, comm.CompleteVirtualTasksCallCount)
			require.Len(t, comm.CompleteVirtualTasksCompletions, 1)
			require.NotNil(t, comm.CompleteVirtualTasksCompletions[0].TestResults)
			assert.Equal(t, 1, comm.CompleteVirtualTasksCompletions[0].TestResults.Stats.TotalCount)
		},
		"InvalidTestResultTypeErrorsWithoutPreparing": func(ctx context.Context, t *testing.T, comm *client.Mock, logger client.LoggerProducer, conf *internal.TaskConfig) {
			require.NoError(t, utility.WriteJSONFile(filepath.Join(conf.WorkDir, "results.json"), []virtualTaskCompletionFile{
				{
					TaskID:      "task1",
					Execution:   0,
					Status:      evergreen.TaskSucceeded,
					TestResults: &VirtualTaskTestResultsInput{Files: []VirtualTaskTestResultFileGroup{{Type: "bogus", Files: []string{"native.json"}}}},
				},
			}))

			cmd := &completeVirtualTasks{Files: []string{"results.json"}}
			err := cmd.Execute(ctx, comm, logger, conf)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unrecognized test result type")
			assert.Zero(t, comm.PrepareVirtualTasksCallCount)
			assert.Zero(t, comm.CompleteVirtualTasksCallCount)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			ctx := t.Context()
			tmpDir := t.TempDir()

			conf := &internal.TaskConfig{
				Task: task.Task{
					Id:     "mock_id",
					Secret: "mock_secret",
				},
				BuildVariant: model.BuildVariant{
					Name: "build_variant",
				},
				Expansions: util.Expansions{},
				WorkDir:    tmpDir,
			}

			comm := client.NewMock("localhost")
			logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
			require.NoError(t, err)

			tCase(ctx, t, comm, logger, conf)
		})
	}
}
