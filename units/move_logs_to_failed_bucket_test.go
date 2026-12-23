package units

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/mongodb/amboy"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/level"
	"github.com/mongodb/grip/send"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewMoveLogsToFailedBucketJob(t *testing.T) {
	env := &mock.Environment{}
	require.NoError(t, env.Configure(t.Context()))

	sourceCfg := evergreen.BucketConfig{Name: "test-source-bucket", Type: "s3"}

	t.Run("DefaultTimeout", func(t *testing.T) {
		job := NewMoveLogsToFailedBucketJob(env, "task-123", "2025-01-16", sourceCfg, MoveLogsTriggerTaskEnd, false)
		require.NotNil(t, job)

		moveJob, ok := job.(*moveLogsToFailedBucketJob)
		require.True(t, ok)
		assert.Equal(t, "task-123", moveJob.TaskID)
		assert.Equal(t, MoveLogsTriggerTaskEnd, moveJob.Trigger)
		assert.Equal(t, sourceCfg, moveJob.SourceBucketCfg)
		assert.False(t, moveJob.RunInOldTaskCollection)
		assert.Zero(t, moveJob.Timeout)
		assert.Equal(t, fetchTimeout, job.TimeInfo().MaxTime)
	})

	t.Run("RunInOldTaskCollection", func(t *testing.T) {
		job := NewMoveLogsToFailedBucketJob(env, "task-old-789", "2025-01-16", sourceCfg, MoveLogsTriggerHourlyRetry, true)
		require.NotNil(t, job)

		moveJob, ok := job.(*moveLogsToFailedBucketJob)
		require.True(t, ok)
		assert.Equal(t, "task-old-789", moveJob.TaskID)
		assert.Equal(t, MoveLogsTriggerHourlyRetry, moveJob.Trigger)
		assert.Equal(t, sourceCfg, moveJob.SourceBucketCfg)
		assert.True(t, moveJob.RunInOldTaskCollection)
		assert.Zero(t, moveJob.Timeout)
		assert.Equal(t, fetchTimeout, job.TimeInfo().MaxTime)
	})

	t.Run("CustomTimeout", func(t *testing.T) {
		customTimeout := 60 * time.Minute
		job := NewMoveLogsToFailedBucketJob(env, "task-456", "2025-01-16", sourceCfg, MoveLogsTriggerTaskEnd, false, customTimeout)
		require.NotNil(t, job)

		moveJob, ok := job.(*moveLogsToFailedBucketJob)
		require.True(t, ok)
		assert.Equal(t, "task-456", moveJob.TaskID)
		assert.False(t, moveJob.RunInOldTaskCollection)
		assert.Equal(t, customTimeout, moveJob.Timeout)
		assert.Equal(t, customTimeout, job.TimeInfo().MaxTime)
	})

	t.Run("CustomTimeoutRunInOldTaskCollection", func(t *testing.T) {
		customTimeout := 60 * time.Minute
		job := NewMoveLogsToFailedBucketJob(env, "task-old-999", "2025-01-16", sourceCfg, MoveLogsTriggerHourlyRetry, true, customTimeout)
		require.NotNil(t, job)

		moveJob, ok := job.(*moveLogsToFailedBucketJob)
		require.True(t, ok)
		assert.Equal(t, "task-old-999", moveJob.TaskID)
		assert.Equal(t, MoveLogsTriggerHourlyRetry, moveJob.Trigger)
		assert.True(t, moveJob.RunInOldTaskCollection)
		assert.Equal(t, customTimeout, moveJob.Timeout)
		assert.Equal(t, customTimeout, job.TimeInfo().MaxTime)
	})
}

func TestMoveLogsToFailedBucketFailureSeverity(t *testing.T) {
	env := &mock.Environment{}
	require.NoError(t, env.Configure(t.Context()))
	testTask := task.Task{
		Id: "log-move-failure-severity",
		TaskOutputInfo: &task.TaskOutput{
			TaskLogs: task.TaskLogOutput{BucketConfig: evergreen.BucketConfig{Name: "task-logs"}},
			TestLogs: task.TestLogOutput{BucketConfig: evergreen.BucketConfig{Name: "test-logs"}},
		},
	}
	require.NoError(t, testTask.Insert(t.Context()))
	t.Cleanup(func() { assert.NoError(t, task.Remove(context.WithoutCancel(t.Context()), testTask.Id)) })

	for _, test := range []struct {
		name     string
		attempt  int
		priority level.Priority
	}{
		{"FailureWithRetriesRemainingShouldLogWarning", 0, level.Warning},
		{"FinalFailureShouldLogError", moveLogsToFailedBucketMaxAttempts - 1, level.Error},
	} {
		t.Run(test.name, func(t *testing.T) {
			originalSender := grip.GetSender()
			sender := send.MakeInternalLogger()
			require.NoError(t, grip.SetSender(sender))
			t.Cleanup(func() { assert.NoError(t, grip.SetSender(originalSender)) })

			job := NewMoveLogsToFailedBucketJob(env, testTask.Id, "test", testTask.TaskOutputInfo.TaskLogs.BucketConfig, MoveLogsTriggerTaskEnd, false)
			job.UpdateRetryInfo(amboy.JobRetryOptions{CurrentAttempt: &test.attempt})
			job.Run(t.Context())
			require.ErrorContains(t, job.Error(), "test log and task log buckets do not match")

			var moveLog *send.InternalMessage
			for logged, ok := sender.GetMessageSafe(); ok; logged, ok = sender.GetMessageSafe() {
				if strings.Contains(logged.Rendered, "test log and task log buckets do not match") {
					moveLog = logged
					break
				}
			}
			require.NotNil(t, moveLog)
			assert.Equal(t, test.priority, moveLog.Priority)
		})
	}
}
