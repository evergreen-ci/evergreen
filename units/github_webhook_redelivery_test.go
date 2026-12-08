package units

import (
	"context"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/amboy/pool"
	"github.com/mongodb/amboy/queue"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func TestFailedPRDeliveries(t *testing.T) {
	now := time.Now()
	ago := func(minutes int) time.Time {
		return now.Add(-time.Duration(minutes) * time.Minute)
	}
	delivery := func(id int64, guid, event, action string, statusCode int, redelivery bool, deliveredAt time.Time) *github.HookDelivery {
		return &github.HookDelivery{
			ID:          github.Ptr(id),
			GUID:        github.Ptr(guid),
			Event:       github.Ptr(event),
			Action:      github.Ptr(action),
			StatusCode:  github.Ptr(statusCode),
			Redelivery:  github.Ptr(redelivery),
			DeliveredAt: &github.Timestamp{Time: deliveredAt},
		}
	}

	for tName, tCase := range map[string]struct {
		deliveries  []*github.HookDelivery
		expectedIDs []int64
	}{
		"FailedPatchActionsAreRedelivered": {
			deliveries: []*github.HookDelivery{
				delivery(1, "failed", "pull_request", "synchronize", 502, false, ago(6)),
				delivery(2, "timed_out", "pull_request", "opened", 0, false, ago(6)),
				delivery(3, "bad_request", "pull_request", "reopened", 400, false, ago(6)),
			},
			expectedIDs: []int64{1, 2, 3},
		},
		"SuccessfulDeliveriesAreNotRedelivered": {
			deliveries: []*github.HookDelivery{
				delivery(1, "succeeded", "pull_request", "synchronize", 200, false, ago(6)),
				delivery(2, "redirected", "pull_request", "synchronize", 302, false, ago(6)),
			},
		},
		"SuccessfulRedeliveryIsNotRedelivered": {
			deliveries: []*github.HookDelivery{
				delivery(2, "guid", "pull_request", "synchronize", 200, true, ago(30)),
				delivery(1, "guid", "pull_request", "synchronize", 502, false, ago(40)),
			},
		},
		"RecentFailureIsNotRedelivered": {
			deliveries: []*github.HookDelivery{
				delivery(1, "guid", "pull_request", "synchronize", 502, false, ago(4)),
			},
		},
		"NonPatchActionsAreNotRedelivered": {
			deliveries: []*github.HookDelivery{
				delivery(1, "closed", "pull_request", "closed", 500, false, ago(6)),
				delivery(2, "comment", "issue_comment", "created", 500, false, ago(6)),
			},
		},
		"FailedRedeliveryPastBackoffIsRedeliveredAgain": {
			deliveries: []*github.HookDelivery{
				delivery(2, "guid", "pull_request", "synchronize", 502, true, ago(11)),
				delivery(1, "guid", "pull_request", "synchronize", 502, false, ago(20)),
			},
			expectedIDs: []int64{2},
		},
		"FailedRedeliveryWithinBackoffIsNotRedelivered": {
			deliveries: []*github.HookDelivery{
				delivery(2, "guid", "pull_request", "synchronize", 502, true, ago(9)),
				delivery(1, "guid", "pull_request", "synchronize", 502, false, ago(20)),
			},
		},
		"MaxRedeliveriesIsNotRedelivered": {
			deliveries: []*github.HookDelivery{
				delivery(4, "guid", "pull_request", "synchronize", 502, true, ago(25)),
				delivery(3, "guid", "pull_request", "synchronize", 502, true, ago(35)),
				delivery(2, "guid", "pull_request", "synchronize", 502, true, ago(45)),
				delivery(1, "guid", "pull_request", "synchronize", 502, false, ago(50)),
			},
		},
		"RedeliveryWithoutOriginalIsNotRedelivered": {
			deliveries: []*github.HookDelivery{
				delivery(2, "guid", "pull_request", "synchronize", 502, true, ago(30)),
			},
		},
	} {
		t.Run(tName, func(t *testing.T) {
			var ids []int64
			for _, d := range failedPRDeliveries(tCase.deliveries, now) {
				ids = append(ids, d.GetID())
			}
			assert.Equal(t, tCase.expectedIDs, ids)
		})
	}
}

func newTestPR(number int, headSHA, baseRef, state string) *github.PullRequest {
	return &github.PullRequest{
		Number: github.Ptr(number),
		State:  github.Ptr(state),
		Head:   &github.PullRequestBranch{SHA: github.Ptr(headSHA)},
		Base: &github.PullRequestBranch{
			Ref: github.Ptr(baseRef),
			Repo: &github.Repository{
				FullName: github.Ptr("evergreen-ci/evergreen"),
				Owner:    &github.User{Login: github.Ptr("evergreen-ci")},
				Name:     github.Ptr("evergreen"),
			},
		},
	}
}

func TestIsPRUnchanged(t *testing.T) {
	deliveryPR := newTestPR(1, "sha", "main", "open")
	for tName, tCase := range map[string]struct {
		current   *github.PullRequest
		unchanged bool
	}{
		"SameCommitAndBaseIsUnchanged":  {current: newTestPR(1, "sha", "main", "open"), unchanged: true},
		"NewCommitIsChanged":            {current: newTestPR(1, "new_sha", "main", "open")},
		"RetargetedBaseBranchIsChanged": {current: newTestPR(1, "sha", "release", "open")},
		"ClosedPRIsChanged":             {current: newTestPR(1, "sha", "main", "closed")},
	} {
		t.Run(tName, func(t *testing.T) {
			assert.Equal(t, tCase.unchanged, isPRUnchanged(deliveryPR, tCase.current))
		})
	}
}

func TestIsPatchForDelivery(t *testing.T) {
	eventTime := time.Now().Add(-time.Hour)
	deliveryPR := newTestPR(1, "sha", "main", "open")
	deliveryPR.UpdatedAt = &github.Timestamp{Time: eventTime}
	prPatch := func(headSHA string, createTime time.Time) *patch.Patch {
		return &patch.Patch{
			CreateTime:      createTime,
			GithubPatchData: thirdparty.GithubPatch{HeadHash: headSHA},
		}
	}

	for tName, tCase := range map[string]struct {
		patch    *patch.Patch
		expected bool
	}{
		"NoPatchIsNotForDelivery":                  {},
		"PatchForOtherCommitIsNotForDelivery":      {patch: prPatch("other_sha", eventTime.Add(time.Minute))},
		"PatchCreatedAfterEventIsForDelivery":      {patch: prPatch("sha", eventTime.Add(time.Minute)), expected: true},
		"PatchCreatedBeforeReopenIsNotForDelivery": {patch: prPatch("sha", eventTime.Add(-time.Minute))},
	} {
		t.Run(tName, func(t *testing.T) {
			assert.Equal(t, tCase.expected, isPatchForDelivery(tCase.patch, deliveryPR))
		})
	}
}

func TestRedeliverIfUntested(t *testing.T) {
	const guid = "delivery_guid"
	pr := newTestPR(1, "sha", "main", "open")
	pr.UpdatedAt = &github.Timestamp{Time: time.Now().Add(-time.Minute)}
	d := &github.HookDelivery{ID: github.Ptr(int64(1)), GUID: github.Ptr(guid)}

	insertIntent := func(t *testing.T, createdAt time.Time, processed bool) {
		intent, err := patch.NewGithubIntent(t.Context(), guid, "", patch.AutomatedCaller, "", "", testutil.NewGithubPR(1, "evergreen-ci/evergreen", "base_hash", "octocat/evergreen", "sha", "octocat", "title"))
		require.NoError(t, err)
		require.NoError(t, intent.Insert(t.Context()))
		require.NoError(t, db.UpdateId(t.Context(), patch.IntentCollection, guid, bson.M{"$set": bson.M{"created_at": createdAt}}))
		if processed {
			require.NoError(t, intent.SetProcessed(t.Context()))
		}
	}
	makeJob := func(t *testing.T) *githubWebhookRedeliveryJob {
		q := queue.NewLocalLimitedSize(1, 10)
		// Use a no-op runner so queued jobs stay pending.
		runner := pool.NewNoop()
		require.NoError(t, runner.SetQueue(q))
		require.NoError(t, q.SetRunner(runner))
		require.NoError(t, q.Start(t.Context()))
		return &githubWebhookRedeliveryJob{env: &mock.Environment{Remote: q}}
	}
	oldIntentTime := time.Now().Add(-2 * pendingIntentMaxAge)

	// If these don't skip, they check the PR on GitHub, which fails in tests.
	for tName, tCase := range map[string]func(t *testing.T, j *githubWebhookRedeliveryJob){
		"PatchForDeliverySkips": func(t *testing.T, j *githubWebhookRedeliveryJob) {
			p := patch.Patch{
				Id:         mgobson.NewObjectId(),
				CreateTime: time.Now(),
				GithubPatchData: thirdparty.GithubPatch{
					BaseOwner: "evergreen-ci",
					BaseRepo:  "evergreen",
					PRNumber:  1,
					HeadHash:  "sha",
				},
			}
			require.NoError(t, p.Insert(t.Context()))
			assert.NoError(t, j.redeliverIfUntested(t.Context(), nil, d, pr))
		},
		"ProcessedIntentSkips": func(t *testing.T, j *githubWebhookRedeliveryJob) {
			insertIntent(t, oldIntentTime, true)
			assert.NoError(t, j.redeliverIfUntested(t.Context(), nil, d, pr))
		},
		"RecentUnprocessedIntentSkips": func(t *testing.T, j *githubWebhookRedeliveryJob) {
			insertIntent(t, time.Now(), false)
			assert.NoError(t, j.redeliverIfUntested(t.Context(), nil, d, pr))
		},
		"OldUnprocessedIntentWithPendingJobSkips": func(t *testing.T, j *githubWebhookRedeliveryJob) {
			insertIntent(t, oldIntentTime, false)
			processor := makePatchIntentProcessor()
			processor.SetID(patchIntentProcessorJobID(patch.GithubIntentType, guid))
			require.NoError(t, j.env.RemoteQueue().Put(t.Context(), processor))
			assert.NoError(t, j.redeliverIfUntested(t.Context(), nil, d, pr))
		},
		"StaleIntentDoesNotSkip": func(t *testing.T, j *githubWebhookRedeliveryJob) {
			insertIntent(t, oldIntentTime, false)
			assert.ErrorContains(t, j.redeliverIfUntested(t.Context(), nil, d, pr), "getting PR")
		},
		"NoPatchOrIntentDoesNotSkip": func(t *testing.T, j *githubWebhookRedeliveryJob) {
			assert.ErrorContains(t, j.redeliverIfUntested(t.Context(), nil, d, pr), "getting PR")
		},
	} {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(patch.Collection, patch.IntentCollection))
			t.Cleanup(func() {
				assert.NoError(t, db.ClearCollections(patch.Collection, patch.IntentCollection))
			})
			tCase(t, makeJob(t))
		})
	}
}

func TestPopulateGitHubWebhookRedeliveryJobs(t *testing.T) {
	require.NoError(t, db.ClearCollections(evergreen.ConfigCollection))
	t.Cleanup(func() {
		assert.NoError(t, db.ClearCollections(evergreen.ConfigCollection))
	})

	for tName, tCase := range map[string]struct {
		flags        evergreen.ServiceFlags
		expectedJobs int
	}{
		"RedeliveryNotEnabledEnqueuesNoJob": {},
		"PRTestingDisabledEnqueuesNoJob":    {flags: evergreen.ServiceFlags{GitHubWebhookRedeliveryEnabled: true, GithubPRTestingDisabled: true}},
		"RedeliveryEnabledEnqueuesJob":      {flags: evergreen.ServiceFlags{GitHubWebhookRedeliveryEnabled: true}, expectedJobs: 1},
	} {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, evergreen.SetServiceFlags(t.Context(), tCase.flags))
			t.Cleanup(func() {
				assert.NoError(t, evergreen.SetServiceFlags(context.Background(), evergreen.ServiceFlags{}))
			})
			q := queue.NewLocalLimitedSize(1, 10)
			// Use a no-op runner so the job doesn't run against GitHub.
			runner := pool.NewNoop()
			require.NoError(t, runner.SetQueue(q))
			require.NoError(t, q.SetRunner(runner))
			require.NoError(t, q.Start(t.Context()))

			require.NoError(t, PopulateGitHubWebhookRedeliveryJobs()(t.Context(), q))
			assert.Equal(t, tCase.expectedJobs, q.Stats(t.Context()).Total)
		})
	}
}
