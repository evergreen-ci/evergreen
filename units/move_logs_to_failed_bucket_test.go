package units

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/mongodb/amboy/queue"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/level"
	"github.com/mongodb/grip/message"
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

// InternalSender tries to render even the nil errors Amboy sends on success.
type loggableOnlySender struct{ *send.InternalSender }

func (s loggableOnlySender) Send(ctx context.Context, msg message.Composer) {
	if msg.Loggable() {
		s.InternalSender.Send(ctx, msg)
	}
}

func TestMoveLogsToFailedBucketFailureSeverity(t *testing.T) {
	ctx := t.Context()
	testTask := task.Task{
		Id: "log-move-failure-severity",
		TaskOutputInfo: &task.TaskOutput{
			TaskLogs: task.TaskLogOutput{BucketConfig: evergreen.BucketConfig{Name: "task-logs"}},
			TestLogs: task.TestLogOutput{BucketConfig: evergreen.BucketConfig{Name: "test-logs"}},
		},
	}
	require.NoError(t, testTask.Insert(ctx))
	t.Cleanup(func() { assert.NoError(t, task.Remove(context.WithoutCancel(ctx), testTask.Id)) })

	originalSender := grip.GetSender()
	sender := loggableOnlySender{send.MakeInternalLogger()}
	require.NoError(t, grip.SetSender(sender))
	t.Cleanup(func() { assert.NoError(t, grip.SetSender(originalSender)) })

	jobs, err := queue.NewLocalLimitedSizeSerializable(1, 16)
	require.NoError(t, err)
	require.NoError(t, jobs.Start(ctx))
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		jobs.Close(closeCtx)
	})
	job := NewMoveLogsToFailedBucketJob(evergreen.GetEnvironment(), testTask.Id, "test", testTask.TaskOutputInfo.TaskLogs.BucketConfig, MoveLogsTriggerTaskEnd, false)
	require.NoError(t, jobs.Put(ctx, job))

	const moveError = "test log and task log buckets do not match"
	var loggedPriorities []level.Priority
	require.Eventually(t, func() bool {
		for logged, ok := sender.GetMessageSafe(); ok; logged, ok = sender.GetMessageSafe() {
			if strings.Contains(logged.Rendered, moveError) {
				loggedPriorities = append(loggedPriorities, logged.Priority)
			}
		}
		finalAttempt, err := jobs.GetAttempt(ctx, job.ID(), moveLogsToFailedBucketMaxAttempts-1)
		return err == nil && finalAttempt.Status().Completed && len(loggedPriorities) >= moveLogsToFailedBucketMaxAttempts+1
	}, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, []level.Priority{level.Warning, level.Warning, level.Error, level.Error}, loggedPriorities)

	attempts, err := jobs.GetAllAttempts(ctx, job.ID())
	require.NoError(t, err)
	require.Len(t, attempts, moveLogsToFailedBucketMaxAttempts)
	for _, attempt := range attempts[:len(attempts)-1] {
		assert.NoError(t, attempt.Error())
	}
	finalAttempt := attempts[len(attempts)-1]
	assert.ErrorContains(t, finalAttempt.Error(), moveError)
	assert.False(t, finalAttempt.RetryInfo().ShouldRetry())
}
