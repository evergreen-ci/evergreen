package taskoutput

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/agent/internal/redactor"
	"github.com/evergreen-ci/evergreen/agent/util"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUploadTaskLogFileForOutput(t *testing.T) {
	setup := func(t *testing.T) task.Task {
		// An undispatched task has no task output of its own, so this checks
		// that the log is written through the explicit output.
		return task.Task{
			Id:        "virtual",
			Project:   "project",
			Execution: 1,
			Status:    evergreen.TaskUndispatched,
			TaskOutputInfo: &task.TaskOutput{
				TaskLogs: task.TaskLogOutput{
					Version: 1,
					BucketConfig: evergreen.BucketConfig{
						Name: t.TempDir(),
						Type: evergreen.BucketTypeLocal,
					},
				},
			},
		}
	}
	getTaskLog := func(t *testing.T, vTask task.Task) []string {
		vTask.Status = evergreen.TaskFailed
		it, err := vTask.GetTaskLogs(t.Context(), task.TaskLogGetOptions{LogType: task.TaskLogTypeTask})
		require.NoError(t, err)
		var data []string
		for it.Next() {
			data = append(data, it.Item().Data)
		}
		assert.NoError(t, it.Close())
		require.NoError(t, it.Err())
		return data
	}
	writeFile := func(t *testing.T, contents string) string {
		path := filepath.Join(t.TempDir(), "task.log")
		require.NoError(t, os.WriteFile(path, []byte(contents), 0777))
		return path
	}

	t.Run("UploadsFileLinesAsTaskLog", func(t *testing.T) {
		vTask := setup(t)
		path := writeFile(t, "shard 1 passed\r\n\nshard 2 could not be fetched\nno trailing newline")

		require.NoError(t, UploadTaskLogFileForOutput(t.Context(), vTask, vTask.TaskOutputInfo.TaskLogs, path, redactor.RedactionOptions{}, nil))

		assert.Equal(t, []string{"shard 1 passed", "shard 2 could not be fetched", "no trailing newline"}, getTaskLog(t, vTask))
	})
	t.Run("RedactsTaskLog", func(t *testing.T) {
		vTask := setup(t)
		path := writeFile(t, "secret DEADBEEF\n")
		opts := redactor.RedactionOptions{
			Expansions: util.NewDynamicExpansions(map[string]string{"secret_name": "DEADBEEF"}),
			Redacted:   []string{"secret_name"},
		}

		require.NoError(t, UploadTaskLogFileForOutput(t.Context(), vTask, vTask.TaskOutputInfo.TaskLogs, path, opts, nil))

		assert.Equal(t, []string{"secret <REDACTED:secret_name>"}, getTaskLog(t, vTask))
	})
}
