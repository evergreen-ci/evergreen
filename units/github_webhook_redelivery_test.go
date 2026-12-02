package units

import (
	"context"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/amboy/pool"
	"github.com/mongodb/amboy/queue"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
			Ref:  github.Ptr(baseRef),
			Repo: &github.Repository{FullName: github.Ptr("evergreen-ci/evergreen")},
		},
	}
}

func TestNewestPerPRCommit(t *testing.T) {
	deliveries := []prDelivery{
		{id: 3, pr: newTestPR(1, "sha", "main", "open")},
		{id: 2, pr: newTestPR(1, "sha", "main", "open")},
		{id: 1, pr: newTestPR(1, "other_sha", "main", "open")},
		{id: 0, pr: newTestPR(2, "sha", "main", "open")},
	}

	var ids []int64
	for _, d := range newestPerPRCommit(deliveries) {
		ids = append(ids, d.id)
	}
	assert.Equal(t, []int64{3, 1, 0}, ids)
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
