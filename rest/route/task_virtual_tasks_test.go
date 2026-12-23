package route

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/artifact"
	"github.com/evergreen-ci/evergreen/model/build"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/testresult"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func TestCompleteVirtualTasks(t *testing.T) {
	const (
		projectID     = "virtual_project"
		versionID     = "virtual_version"
		buildID       = "virtual_build"
		runnerTaskID  = "runner_task"
		virtualTaskID = "virtual_task"
		distroID      = "virtual_distro"
	)

	successfulCompletion := func() apimodels.VirtualTaskCompletion {
		return apimodels.VirtualTaskCompletion{
			TaskID: virtualTaskID,
			Status: evergreen.TaskSucceeded,
		}
	}
	requireResults := func(t *testing.T, resp gimlet.Responder, numResults int) []apimodels.VirtualTaskCompletionResult {
		require.NotNil(t, resp)
		require.Equal(t, http.StatusCreated, resp.Status())
		data, ok := resp.Data().(apimodels.CompleteVirtualTasksResponse)
		require.True(t, ok)
		require.Len(t, data.Results, numResults)
		return data.Results
	}

	for tName, tCase := range map[string]func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment){
		"UnsafeArtifactShouldFailBeforeClaimingOrWritingResults": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			completion := successfulCompletion()
			completion.Artifacts = []apimodels.VirtualTaskArtifact{
				{Name: "SafeReport", URL: "https://example.com/report.html"},
				{Name: "UnsafeReport", URL: "JaVaScRiPt:alert(document.domain)//%2F"},
			}
			completion.TestResults = &apimodels.VirtualTaskTestResults{Stats: testresult.TaskTestResultsStats{TotalCount: 1}}
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{completion}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeFailed, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "validating link for artifact 'UnsafeReport'")
			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.Equal(t, evergreen.TaskUndispatched, vt.Status)
			assert.Empty(t, vt.CompletedBy)
			assert.Nil(t, vt.TaskOutputInfo)
			entry, err := artifact.FindOne(ctx, artifact.ByTaskIdAndExecution(virtualTaskID, 0))
			require.NoError(t, err)
			assert.Nil(t, entry)
			count, err := env.CedarDB().Collection(testresult.Collection).CountDocuments(ctx, bson.M{})
			require.NoError(t, err)
			assert.Zero(t, count)
		},
		"SignedArtifactWithStaticCredentialsStoresPresignFields": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			completion := successfulCompletion()
			completion.Artifacts = []apimodels.VirtualTaskArtifact{
				{
					Name:             "report.log",
					URL:              "https://bucket.s3.amazonaws.com/report.log",
					Visibility:       artifact.Signed,
					Bucket:           "bucket",
					FileKey:          "report.log",
					AWSKeyVarName:    "aws_key",
					AWSSecretVarName: "aws_secret",
					PresignDuration:  "1h",
					Region:           "us-east-2",
				},
			}
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{completion}}

			results := requireResults(t, h.Run(ctx), 1)
			require.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)

			entry, err := artifact.FindOne(ctx, artifact.ByTaskIdAndExecution(virtualTaskID, 0))
			require.NoError(t, err)
			require.NotNil(t, entry)
			require.Len(t, entry.Files, 1)
			assert.Equal(t, "bucket", entry.Files[0].Bucket)
			assert.Equal(t, "report.log", entry.Files[0].FileKey)
			assert.Equal(t, "aws_key", entry.Files[0].AWSKeyVarName)
			assert.Equal(t, "aws_secret", entry.Files[0].AWSSecretVarName)
			assert.Equal(t, time.Hour, entry.Files[0].PresignDuration)
			assert.Equal(t, "us-east-2", entry.Files[0].Region)
			assert.Empty(t, entry.Files[0].ExternalID)
		},
		"SignedArtifactWithRoleARNStoresRunnerExternalID": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			completion := successfulCompletion()
			completion.Artifacts = []apimodels.VirtualTaskArtifact{
				{
					Name:       "report.log",
					URL:        "https://bucket.s3.amazonaws.com/report.log",
					Visibility: artifact.Signed,
					Bucket:     "bucket",
					FileKey:    "report.log",
					AWSRoleARN: "arn:aws:iam::123456789012:role/test-role",
				},
			}
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{completion}}

			results := requireResults(t, h.Run(ctx), 1)
			require.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)

			entry, err := artifact.FindOne(ctx, artifact.ByTaskIdAndExecution(virtualTaskID, 0))
			require.NoError(t, err)
			require.NotNil(t, entry)
			require.Len(t, entry.Files, 1)
			assert.Equal(t, "arn:aws:iam::123456789012:role/test-role", entry.Files[0].AWSRoleARN)
			assert.Equal(t, projectID+"-"+evergreen.PatchVersionRequester, entry.Files[0].ExternalID)
			assert.Empty(t, entry.Files[0].Region)
		},
		"SignedArtifactMissingS3LocationFailsBeforeClaiming": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			completion := successfulCompletion()
			completion.Artifacts = []apimodels.VirtualTaskArtifact{
				{Name: "report.log", URL: "https://bucket.s3.amazonaws.com/report.log", Visibility: artifact.Signed},
			}
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{completion}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeFailed, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "must specify bucket")
			assert.Contains(t, results[0].Reason, "must specify file_key")

			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.Equal(t, evergreen.TaskUndispatched, vt.Status)
			assert.Empty(t, vt.CompletedBy)
			entry, err := artifact.FindOne(ctx, artifact.ByTaskIdAndExecution(virtualTaskID, 0))
			require.NoError(t, err)
			assert.Nil(t, entry)
		},
		"SignedArtifactWithUnpairedKeyVarNameFails": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			completion := successfulCompletion()
			completion.Artifacts = []apimodels.VirtualTaskArtifact{
				{
					Name:          "report.log",
					URL:           "https://bucket.s3.amazonaws.com/report.log",
					Visibility:    artifact.Signed,
					Bucket:        "bucket",
					FileKey:       "report.log",
					AWSKeyVarName: "aws_key",
				},
			}
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{completion}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeFailed, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "must specify aws_key_var_name and aws_secret_var_name together")
		},
		"SignedArtifactWithRoleAndKeyVarNamesFails": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			completion := successfulCompletion()
			completion.Artifacts = []apimodels.VirtualTaskArtifact{
				{
					Name:             "report.log",
					URL:              "https://bucket.s3.amazonaws.com/report.log",
					Visibility:       artifact.Signed,
					Bucket:           "bucket",
					FileKey:          "report.log",
					AWSRoleARN:       "arn:aws:iam::123456789012:role/test-role",
					AWSKeyVarName:    "aws_key",
					AWSSecretVarName: "aws_secret",
				},
			}
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{completion}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeFailed, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "cannot combine aws_role_arn with aws_key_var_name/aws_secret_var_name")
		},
		"SignedArtifactWithRoleAndPresignDurationFails": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			completion := successfulCompletion()
			completion.Artifacts = []apimodels.VirtualTaskArtifact{
				{
					Name:            "report.log",
					URL:             "https://bucket.s3.amazonaws.com/report.log",
					Visibility:      artifact.Signed,
					Bucket:          "bucket",
					FileKey:         "report.log",
					AWSRoleARN:      "arn:aws:iam::123456789012:role/test-role",
					PresignDuration: "1h",
				},
			}
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{completion}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeFailed, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "cannot combine aws_role_arn with presign_duration")
		},
		"SignedArtifactWithInvalidRegionFails": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			completion := successfulCompletion()
			completion.Artifacts = []apimodels.VirtualTaskArtifact{
				{
					Name:       "report.log",
					URL:        "https://bucket.s3.amazonaws.com/report.log",
					Visibility: artifact.Signed,
					Bucket:     "bucket",
					FileKey:    "report.log",
					AWSRoleARN: "arn:aws:iam::123456789012:role/test-role",
					Region:     "example.com/us-east-2",
				},
			}
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{completion}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeFailed, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "not a valid AWS region")
		},
		"NegativeEstimatedCostUSDFails": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			completion := successfulCompletion()
			completion.ExternalMetadata = &apimodels.ExternalExecutionMetadata{EstimatedCostUSD: -5}
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{completion}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeFailed, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "estimated_cost_usd must be a finite non-negative number")
		},
		"PushCompletesVirtualTaskWithResultsAndArtifacts": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			createdAt := time.Now().UTC().Round(time.Millisecond)
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{
				{
					TaskID: virtualTaskID,
					Status: evergreen.TaskSucceeded,
					TestResults: &apimodels.VirtualTaskTestResults{
						Stats:        testresult.TaskTestResultsStats{TotalCount: 3, FailedCount: 1},
						FailedSample: []string{"failed_test"},
						CreatedAt:    createdAt,
					},
					Artifacts: []apimodels.VirtualTaskArtifact{
						{Name: "test.log", URL: "https://example.com/test.log", Visibility: artifact.Public},
					},
					ExternalMetadata: &apimodels.ExternalExecutionMetadata{
						EngFlowInvocationID:  "inv-xyz",
						ShardID:              "shard-3",
						EstimatedCostUSD:     0.38,
						WorkerHours:          2.4,
						RateUSDPerWorkerHour: 0.157,
					},
				},
			}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
			assert.Empty(t, results[0].Reason)

			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.Equal(t, evergreen.TaskSucceeded, vt.Status)
			assert.Equal(t, evergreen.TaskSucceeded, vt.Details.Status)
			assert.EqualValues(t, task.ExecutionPlatformHost, vt.Details.ExecutionPlatform, "a push-completed task should preserve its execution platform (which is irrelevant since it didn't run)")
			assert.Equal(t, runnerTaskID, vt.CompletedBy)
			assert.True(t, vt.StartTime.Equal(vt.FinishTime), "a push-completed task should have no duration of its own")
			assert.Zero(t, vt.TimeTaken)
			assert.True(t, vt.Activated)
			assert.False(t, utility.IsZeroTime(vt.ActivatedTime))
			assert.Empty(t, vt.ActivatedBy)
			assert.Empty(t, vt.HostId)
			require.NotNil(t, vt.Details.ExternalExecutionMetadata)
			assert.Equal(t, "inv-xyz", vt.Details.ExternalExecutionMetadata.EngFlowInvocationID)
			assert.Equal(t, "shard-3", vt.Details.ExternalExecutionMetadata.ShardID)
			assert.Equal(t, 0.38, vt.Details.ExternalExecutionMetadata.EstimatedCostUSD)
			assert.Equal(t, 0.38, vt.TaskCost.AdjustedEngFlowCost, "the producer's estimate should be stored as the task's EngFlow cost component")
			assert.NotNil(t, vt.TaskOutputInfo, "the task output info should be set so pushed results can be located")
			assert.True(t, vt.HasTestResults)
			assert.True(t, vt.ResultsFailed)

			var record testresult.DbTaskTestResults
			require.NoError(t, env.CedarDB().Collection(testresult.Collection).FindOne(ctx, task.ByTaskIDAndExecution(virtualTaskID, 0)).Decode(&record))
			assert.Equal(t, 3, record.Stats.TotalCount)
			assert.Equal(t, 1, record.Stats.FailedCount)
			assert.Equal(t, []string{"failed_test"}, record.FailedTestsSample)
			assert.True(t, createdAt.Equal(record.CreatedAt))

			entry, err := artifact.FindOne(ctx, artifact.ByTaskIdAndExecution(virtualTaskID, 0))
			require.NoError(t, err)
			require.NotNil(t, entry)
			require.Len(t, entry.Files, 1)
			assert.Equal(t, "test.log", entry.Files[0].Name)
			assert.Equal(t, "https://example.com/test.log", entry.Files[0].Link)
		},
		"PushCompletesVirtualTaskAsFailed": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{
				{TaskID: virtualTaskID, Status: evergreen.TaskFailed},
			}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)

			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.Equal(t, evergreen.TaskFailed, vt.Status)
			assert.Equal(t, evergreen.TaskFailed, vt.GetDisplayStatus())
			assert.Equal(t, runnerTaskID, vt.CompletedBy)
		},
		"FinalResultsReplacePartialResultsInTheSameExecution": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			// The final results can be pushed on a later day, which changes where
			// they are stored.
			partialCreatedAt := time.Now().UTC().Round(time.Millisecond).Add(-24 * time.Hour)
			finalCreatedAt := partialCreatedAt.Add(24 * time.Hour)
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{{
				TaskID:  virtualTaskID,
				Status:  evergreen.TaskFailed,
				Partial: true,
				TestResults: &apimodels.VirtualTaskTestResults{
					Stats:        testresult.TaskTestResultsStats{TotalCount: 2, FailedCount: 1},
					FailedSample: []string{"first_failed_test"},
					CreatedAt:    partialCreatedAt,
				},
				Artifacts:        []apimodels.VirtualTaskArtifact{{Name: "still running", URL: "https://example.com/runner"}},
				ExternalMetadata: &apimodels.ExternalExecutionMetadata{EngFlowInvocationID: "inv-xyz"},
			}}}

			results := requireResults(t, h.Run(ctx), 1)
			require.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome, results[0].Reason)
			require.Empty(t, results[0].Reason)
			partial, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, partial)
			assert.Equal(t, evergreen.TaskFailed, partial.Status)
			assert.True(t, partial.PartialResults)

			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{{
				TaskID: virtualTaskID,
				Status: evergreen.TaskFailed,
				TestResults: &apimodels.VirtualTaskTestResults{
					Stats:        testresult.TaskTestResultsStats{TotalCount: 10, FailedCount: 2},
					FailedSample: []string{"first_failed_test", "second_failed_test"},
					CreatedAt:    finalCreatedAt,
				},
				Artifacts:        []apimodels.VirtualTaskArtifact{{Name: "test.log", URL: "https://example.com/test.log"}},
				ExternalMetadata: &apimodels.ExternalExecutionMetadata{EngFlowInvocationID: "inv-xyz", EstimatedCostUSD: 0.38},
			}}}

			results = requireResults(t, h.Run(ctx), 1)
			require.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome, results[0].Reason)
			assert.Empty(t, results[0].Reason)

			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.Equal(t, evergreen.TaskFailed, vt.Status)
			assert.Equal(t, evergreen.TaskFailed, vt.GetDisplayStatus())
			assert.Zero(t, vt.Execution)
			assert.False(t, vt.PartialResults)
			assert.True(t, vt.FinishTime.Equal(partial.FinishTime), "the task should stay finished at the time it failed")
			assert.Equal(t, 0.38, vt.TaskCost.AdjustedEngFlowCost)
			require.NotNil(t, vt.Details.ExternalExecutionMetadata)
			assert.Equal(t, 0.38, vt.Details.ExternalExecutionMetadata.EstimatedCostUSD)

			var record testresult.DbTaskTestResults
			require.NoError(t, env.CedarDB().Collection(testresult.Collection).FindOne(ctx, task.ByTaskIDAndExecution(virtualTaskID, 0)).Decode(&record))
			assert.Equal(t, 10, record.Stats.TotalCount)
			assert.Equal(t, 2, record.Stats.FailedCount)
			assert.Equal(t, []string{"first_failed_test", "second_failed_test"}, record.FailedTestsSample)
			assert.True(t, finalCreatedAt.Equal(record.CreatedAt), "the record should point to where the final results are stored")

			entry, err := artifact.FindOne(ctx, artifact.ByTaskIdAndExecution(virtualTaskID, 0))
			require.NoError(t, err)
			require.NotNil(t, entry)
			require.Len(t, entry.Files, 1)
			assert.Equal(t, "test.log", entry.Files[0].Name)

			finishedEvents, err := event.Find(ctx, db.Query(bson.M{event.ResourceIdKey: virtualTaskID, event.TypeKey: event.TaskFinished}))
			require.NoError(t, err)
			assert.Len(t, finishedEvents, 1, "the task should only finish once")

			results = requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "already finished", "the final results should not be replaceable")
		},
		"PartialResultsCanBePushedRepeatedly": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{
				{TaskID: virtualTaskID, Status: evergreen.TaskFailed, Partial: true},
			}}
			for range 2 {
				results := requireResults(t, h.Run(ctx), 1)
				assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
				assert.Empty(t, results[0].Reason)

				vt, err := task.FindOneId(ctx, virtualTaskID)
				require.NoError(t, err)
				require.NotNil(t, vt)
				assert.True(t, vt.PartialResults)
			}
		},
		"PartialSuccessFails": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			completion := successfulCompletion()
			completion.Partial = true
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{completion}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeFailed, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "partial results")

			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.Equal(t, evergreen.TaskUndispatched, vt.Status)
			assert.Empty(t, vt.CompletedBy)
		},
		"TaskWithPartialResultsCannotSucceed": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			require.NoError(t, task.UpdateOne(ctx, task.ById(virtualTaskID), bson.M{
				"$set": bson.M{task.StatusKey: evergreen.TaskFailed, task.CompletedByKey: runnerTaskID, task.PartialResultsKey: true},
			}))
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{successfulCompletion()}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeFailed, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "partial results")

			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.Equal(t, evergreen.TaskFailed, vt.Status)
			assert.True(t, vt.PartialResults)
		},
		"OtherRunnerCannotReplacePartialResults": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			require.NoError(t, task.UpdateOne(ctx, task.ById(virtualTaskID), bson.M{
				"$set": bson.M{task.StatusKey: evergreen.TaskFailed, task.CompletedByKey: "other_runner", task.PartialResultsKey: true},
			}))
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{
				{TaskID: virtualTaskID, Status: evergreen.TaskFailed},
			}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "already finished")

			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.True(t, vt.PartialResults)
		},
		"RunningTaskNoOps": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			require.NoError(t, task.UpdateOne(ctx, task.ById(virtualTaskID), bson.M{
				"$set": bson.M{task.StatusKey: evergreen.TaskStarted, task.ActivatedKey: true},
			}))
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{successfulCompletion()}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "already running")

			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.Equal(t, evergreen.TaskStarted, vt.Status)
			assert.Empty(t, vt.CompletedBy)
		},
		"ActivatedUndispatchedTaskIsDequeuedAndCompleted": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			require.NoError(t, task.UpdateOne(ctx, task.ById(virtualTaskID), bson.M{
				"$set": bson.M{task.ActivatedKey: true},
			}))
			queue := model.NewTaskQueue(distroID, []model.TaskQueueItem{{Id: virtualTaskID}}, model.DistroQueueInfo{})
			require.NoError(t, queue.Save(ctx))
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{successfulCompletion()}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)

			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.Equal(t, evergreen.TaskSucceeded, vt.Status)

			dbQueue, err := model.LoadTaskQueue(ctx, distroID)
			require.NoError(t, err)
			assert.Zero(t, dbQueue.Length())
		},
		"AlreadyClaimedBySameRunnerProceeds": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			require.NoError(t, task.UpdateOne(ctx, task.ById(virtualTaskID), bson.M{
				"$set": bson.M{task.CompletedByKey: runnerTaskID},
			}))
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{successfulCompletion()}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
			assert.Empty(t, results[0].Reason)

			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.Equal(t, evergreen.TaskSucceeded, vt.Status)
		},
		"ClaimedByOtherRunnerNoOps": func(ctx context.Context, t *testing.T, h *completeVirtualTasksHandler, env evergreen.Environment) {
			require.NoError(t, task.UpdateOne(ctx, task.ById(virtualTaskID), bson.M{
				"$set": bson.M{task.CompletedByKey: "other_runner"},
			}))
			h.body = apimodels.CompleteVirtualTasksRequest{Tasks: []apimodels.VirtualTaskCompletion{successfulCompletion()}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "other_runner")

			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.Equal(t, evergreen.TaskUndispatched, vt.Status)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			ctx := t.Context()

			colls := []string{task.Collection, build.Collection, model.VersionCollection, model.ParserProjectCollection, model.ProjectRefCollection, model.TaskQueuesCollection, artifact.Collection, event.EventCollection, evergreen.ScopeCollection, evergreen.RoleCollection}
			require.NoError(t, db.ClearCollections(colls...))
			t.Cleanup(func() {
				assert.NoError(t, db.ClearCollections(colls...))
			})

			env := testutil.NewEnvironment(ctx, t)
			require.NoError(t, task.ClearTestResults(ctx, env))
			t.Cleanup(func() {
				assert.NoError(t, task.ClearTestResults(context.Background(), env))
			})

			pRef := model.ProjectRef{
				Id:         projectID,
				Identifier: "virtual-project",
				Enabled:    true,
			}
			require.NoError(t, pRef.Insert(ctx))
			parserProj := model.ParserProject{Id: versionID}
			require.NoError(t, parserProj.Insert(ctx))
			testVersion := model.Version{Id: versionID, Branch: projectID}
			require.NoError(t, testVersion.Insert(ctx))
			testBuild := build.Build{Id: buildID, Project: projectID, Version: versionID}
			require.NoError(t, testBuild.Insert(ctx))

			runnerTask := task.Task{
				Id:                runnerTaskID,
				Status:            evergreen.TaskStarted,
				Activated:         true,
				ExecutionPlatform: task.ExecutionPlatformHost,
				HostId:            "runner_host",
				Project:           projectID,
				BuildId:           buildID,
				Version:           versionID,
				Requester:         evergreen.PatchVersionRequester,
				TaskOutputInfo:    task.InitializeTaskOutput(env, projectID),
			}
			require.NoError(t, runnerTask.Insert(ctx))
			virtualTask := task.Task{
				Id:                virtualTaskID,
				DisplayName:       "virtual_task_display_name",
				Status:            evergreen.TaskUndispatched,
				Activated:         false,
				IsVirtual:         true,
				ExecutionPlatform: task.ExecutionPlatformHost,
				Project:           projectID,
				BuildVariant:      "bv",
				BuildId:           buildID,
				Version:           versionID,
				DistroId:          distroID,
				CreateTime:        time.Now(),
				Requester:         evergreen.PatchVersionRequester,
			}
			require.NoError(t, virtualTask.Insert(ctx))

			h, ok := makeCompleteVirtualTasks(env).(*completeVirtualTasksHandler)
			require.True(t, ok)
			h.taskID = runnerTaskID
			ctx = context.WithValue(ctx, model.ApiTaskKey, &runnerTask)
			tCase(ctx, t, h, env)
		})
	}
}

func TestPrepareVirtualTasks(t *testing.T) {
	const (
		projectID     = "virtual_project"
		versionID     = "virtual_version"
		buildID       = "virtual_build"
		runnerTaskID  = "runner_task"
		virtualTaskID = "virtual_task"
		distroID      = "virtual_distro"
	)

	requireResults := func(t *testing.T, resp gimlet.Responder, numResults int) []apimodels.VirtualTaskPreparationResult {
		require.NotNil(t, resp)
		require.Equal(t, http.StatusOK, resp.Status())
		data, ok := resp.Data().(apimodels.PrepareVirtualTasksResponse)
		require.True(t, ok)
		require.Len(t, data.Results, numResults)
		return data.Results
	}

	for tName, tCase := range map[string]func(ctx context.Context, t *testing.T, h *prepareVirtualTasksHandler, env evergreen.Environment){
		"PreparesAndLocksVirtualTask": func(ctx context.Context, t *testing.T, h *prepareVirtualTasksHandler, env evergreen.Environment) {
			h.body = apimodels.PrepareVirtualTasksRequest{Tasks: []apimodels.VirtualTaskPreparation{{TaskID: virtualTaskID}}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
			assert.Empty(t, results[0].Reason)
			require.NotNil(t, results[0].TestResultsInfo)
			assert.Equal(t, virtualTaskID, results[0].TestResultsInfo.TaskID)
			assert.Equal(t, "virtual_task_display_name", results[0].TestResultsInfo.TaskName)

			vt, err := task.FindOneId(ctx, virtualTaskID)
			require.NoError(t, err)
			require.NotNil(t, vt)
			assert.Equal(t, runnerTaskID, vt.CompletedBy)
			assert.Equal(t, evergreen.TaskUndispatched, vt.Status)
		},
		"AlreadyPreparedBySameRunnerIsIdempotent": func(ctx context.Context, t *testing.T, h *prepareVirtualTasksHandler, env evergreen.Environment) {
			require.NoError(t, task.UpdateOne(ctx, task.ById(virtualTaskID), bson.M{
				"$set": bson.M{task.CompletedByKey: runnerTaskID},
			}))
			h.body = apimodels.PrepareVirtualTasksRequest{Tasks: []apimodels.VirtualTaskPreparation{{TaskID: virtualTaskID}}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
			assert.Empty(t, results[0].Reason)
			assert.NotNil(t, results[0].TestResultsInfo)
		},
		"ClaimedByOtherRunnerNoOps": func(ctx context.Context, t *testing.T, h *prepareVirtualTasksHandler, env evergreen.Environment) {
			require.NoError(t, task.UpdateOne(ctx, task.ById(virtualTaskID), bson.M{
				"$set": bson.M{task.CompletedByKey: "other_runner"},
			}))
			h.body = apimodels.PrepareVirtualTasksRequest{Tasks: []apimodels.VirtualTaskPreparation{{TaskID: virtualTaskID}}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "other_runner")
			assert.Nil(t, results[0].TestResultsInfo)
		},
		"RunningTaskNoOps": func(ctx context.Context, t *testing.T, h *prepareVirtualTasksHandler, env evergreen.Environment) {
			require.NoError(t, task.UpdateOne(ctx, task.ById(virtualTaskID), bson.M{
				"$set": bson.M{task.StatusKey: evergreen.TaskStarted},
			}))
			h.body = apimodels.PrepareVirtualTasksRequest{Tasks: []apimodels.VirtualTaskPreparation{{TaskID: virtualTaskID}}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "already running")
			assert.Nil(t, results[0].TestResultsInfo)
		},
		"TaskWithPartialResultsCanBePreparedForItsFinalResults": func(ctx context.Context, t *testing.T, h *prepareVirtualTasksHandler, env evergreen.Environment) {
			require.NoError(t, task.UpdateOne(ctx, task.ById(virtualTaskID), bson.M{
				"$set": bson.M{task.StatusKey: evergreen.TaskFailed, task.CompletedByKey: runnerTaskID, task.PartialResultsKey: true},
			}))
			h.body = apimodels.PrepareVirtualTasksRequest{Tasks: []apimodels.VirtualTaskPreparation{{TaskID: virtualTaskID}}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
			assert.Empty(t, results[0].Reason)
			assert.NotNil(t, results[0].TestResultsInfo)
		},
		"FinishedTaskNoOps": func(ctx context.Context, t *testing.T, h *prepareVirtualTasksHandler, env evergreen.Environment) {
			require.NoError(t, task.UpdateOne(ctx, task.ById(virtualTaskID), bson.M{
				"$set": bson.M{task.StatusKey: evergreen.TaskSucceeded},
			}))
			h.body = apimodels.PrepareVirtualTasksRequest{Tasks: []apimodels.VirtualTaskPreparation{{TaskID: virtualTaskID}}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeSuccess, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "already finished")
			assert.Nil(t, results[0].TestResultsInfo)
		},
		"NonVirtualTaskFails": func(ctx context.Context, t *testing.T, h *prepareVirtualTasksHandler, env evergreen.Environment) {
			h.body = apimodels.PrepareVirtualTasksRequest{Tasks: []apimodels.VirtualTaskPreparation{{TaskID: runnerTaskID}}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeFailed, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "not a virtual task")
		},
		"WrongVersionFails": func(ctx context.Context, t *testing.T, h *prepareVirtualTasksHandler, env evergreen.Environment) {
			otherTask := task.Task{
				Id:        "other_virtual_task",
				Status:    evergreen.TaskUndispatched,
				IsVirtual: true,
				Project:   projectID,
				Version:   "other_version",
			}
			require.NoError(t, otherTask.Insert(ctx))
			h.body = apimodels.PrepareVirtualTasksRequest{Tasks: []apimodels.VirtualTaskPreparation{{TaskID: otherTask.Id}}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeFailed, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "same version")
		},
		"TaskNotFoundFails": func(ctx context.Context, t *testing.T, h *prepareVirtualTasksHandler, env evergreen.Environment) {
			h.body = apimodels.PrepareVirtualTasksRequest{Tasks: []apimodels.VirtualTaskPreparation{{TaskID: "nonexistent"}}}

			results := requireResults(t, h.Run(ctx), 1)
			assert.Equal(t, apimodels.VirtualTaskCompletionOutcomeFailed, results[0].Outcome)
			assert.Contains(t, results[0].Reason, "not found")
		},
	} {
		t.Run(tName, func(t *testing.T) {
			ctx := t.Context()

			colls := []string{task.Collection, build.Collection, model.VersionCollection, model.ParserProjectCollection, model.ProjectRefCollection, model.TaskQueuesCollection, artifact.Collection, event.EventCollection, evergreen.ScopeCollection, evergreen.RoleCollection}
			require.NoError(t, db.ClearCollections(colls...))
			t.Cleanup(func() {
				assert.NoError(t, db.ClearCollections(colls...))
			})

			env := testutil.NewEnvironment(ctx, t)
			require.NoError(t, task.ClearTestResults(ctx, env))
			t.Cleanup(func() {
				assert.NoError(t, task.ClearTestResults(context.Background(), env))
			})

			pRef := model.ProjectRef{
				Id:         projectID,
				Identifier: "virtual-project",
				Enabled:    true,
			}
			require.NoError(t, pRef.Insert(ctx))
			parserProj := model.ParserProject{Id: versionID}
			require.NoError(t, parserProj.Insert(ctx))
			testVersion := model.Version{Id: versionID, Branch: projectID}
			require.NoError(t, testVersion.Insert(ctx))
			testBuild := build.Build{Id: buildID, Project: projectID, Version: versionID}
			require.NoError(t, testBuild.Insert(ctx))

			runnerTask := task.Task{
				Id:                runnerTaskID,
				Status:            evergreen.TaskStarted,
				Activated:         true,
				ExecutionPlatform: task.ExecutionPlatformHost,
				HostId:            "runner_host",
				Project:           projectID,
				BuildId:           buildID,
				Version:           versionID,
				Requester:         evergreen.PatchVersionRequester,
				TaskOutputInfo:    task.InitializeTaskOutput(env, projectID),
			}
			require.NoError(t, runnerTask.Insert(ctx))
			virtualTask := task.Task{
				Id:                virtualTaskID,
				DisplayName:       "virtual_task_display_name",
				Status:            evergreen.TaskUndispatched,
				Activated:         false,
				IsVirtual:         true,
				ExecutionPlatform: task.ExecutionPlatformHost,
				Project:           projectID,
				BuildVariant:      "bv",
				BuildId:           buildID,
				Version:           versionID,
				DistroId:          distroID,
				CreateTime:        time.Now(),
				Requester:         evergreen.PatchVersionRequester,
			}
			require.NoError(t, virtualTask.Insert(ctx))

			h, ok := makePrepareVirtualTasks(env).(*prepareVirtualTasksHandler)
			require.True(t, ok)
			h.taskID = runnerTaskID
			ctx = context.WithValue(ctx, model.ApiTaskKey, &runnerTask)
			tCase(ctx, t, h, env)
		})
	}
}
