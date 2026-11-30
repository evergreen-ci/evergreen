package units

import (
	"context"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/utility"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/amboy"
	"github.com/mongodb/amboy/pool"
	"github.com/mongodb/amboy/queue"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFirstParentSHA(t *testing.T) {
	t.Run("ReturnsFirstParentSHA", func(t *testing.T) {
		commit := &github.RepositoryCommit{Parents: []*github.Commit{
			{SHA: github.Ptr("base-sha")},
			{SHA: github.Ptr("second-parent")},
		}}
		assert.Equal(t, "base-sha", firstParentSHA(commit))
	})
	t.Run("NilCommitReturnsEmpty", func(t *testing.T) {
		assert.Empty(t, firstParentSHA(nil))
	})
	t.Run("NoParentsReturnsEmpty", func(t *testing.T) {
		assert.Empty(t, firstParentSHA(&github.RepositoryCommit{}))
	})
}

func TestNewMergeGroupEvent(t *testing.T) {
	headCommit := &github.RepositoryCommit{Commit: &github.Commit{Message: github.Ptr("merge commit")}}
	event := newMergeGroupEvent("evergreen-ci", "evergreen", "refs/heads/gh-readonly-queue/main/pr-1-abc", "head-sha", "base-sha", headCommit)

	// These are the fields NewGithubMergeIntent reads and validates, so they must
	// all be populated for the reconstructed event to be accepted.
	assert.Equal(t, "evergreen-ci", event.GetOrg().GetLogin())
	assert.Equal(t, "evergreen", event.GetRepo().GetName())
	require.NotNil(t, event.GetMergeGroup())
	assert.Equal(t, "refs/heads/gh-readonly-queue/main/pr-1-abc", event.GetMergeGroup().GetHeadRef())
	assert.Equal(t, "head-sha", event.GetMergeGroup().GetHeadSHA())
	assert.Equal(t, "base-sha", event.GetMergeGroup().GetBaseSHA())
	assert.Equal(t, "merge commit", event.GetMergeGroup().GetHeadCommit().GetMessage())
}

func TestNewMergeGroupEventNilHeadCommit(t *testing.T) {
	event := newMergeGroupEvent("evergreen-ci", "evergreen", "refs/heads/gh-readonly-queue/main/pr-1-abc", "head-sha", "base-sha", nil)
	assert.Nil(t, event.GetMergeGroup().HeadCommit)
	assert.Equal(t, "head-sha", event.GetMergeGroup().GetHeadSHA())
}

func TestMergeGroupStagedAt(t *testing.T) {
	committerTime := time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC)
	authorTime := time.Date(2026, 6, 29, 12, 0, 0, 0, time.UTC)
	t.Run("PrefersCommitterDate", func(t *testing.T) {
		commit := &github.RepositoryCommit{Commit: &github.Commit{
			Committer: &github.CommitAuthor{Date: &github.Timestamp{Time: committerTime}},
			Author:    &github.CommitAuthor{Date: &github.Timestamp{Time: authorTime}},
		}}
		assert.Equal(t, committerTime, mergeGroupStagedAt(commit))
	})
	t.Run("FallsBackToAuthorDateWhenNoCommitterDate", func(t *testing.T) {
		commit := &github.RepositoryCommit{Commit: &github.Commit{
			Author: &github.CommitAuthor{Date: &github.Timestamp{Time: authorTime}},
		}}
		assert.Equal(t, authorTime, mergeGroupStagedAt(commit))
	})
	t.Run("NilCommitReturnsZero", func(t *testing.T) {
		assert.True(t, mergeGroupStagedAt(nil).IsZero())
		assert.True(t, mergeGroupStagedAt(&github.RepositoryCommit{}).IsZero())
	})
}

func TestGetStaleQueueItems(t *testing.T) {
	now := time.Now()
	oldEntryTime := now.Add(-2 * minQueueAge)
	freshEntryTime := now.Add(-(minQueueAge - time.Minute))

	for _, tc := range []struct {
		name          string
		patches       []patch.Patch
		githubEntries map[string]bool
		expected      []string
	}{
		{
			name: "AbsentFromGitHubEntriesAndOldIsStale",
			patches: []patch.Patch{{
				GithubMergeData: thirdparty.GithubMergeGroup{HeadSHA: "stale-sha", HeadCommitDate: oldEntryTime},
			}},
			githubEntries: map[string]bool{"other-sha": true},
			expected:      []string{"stale-sha"},
		},
		{
			name: "AbsentFromGitHubEntriesButFreshIsNotStale",
			patches: []patch.Patch{{
				GithubMergeData: thirdparty.GithubMergeGroup{HeadSHA: "fresh-sha", HeadCommitDate: freshEntryTime},
			}},
			githubEntries: map[string]bool{},
			expected:      nil,
		},
		{
			name: "StillInGitHubEntriesIsNotStale",
			patches: []patch.Patch{{
				GithubMergeData: thirdparty.GithubMergeGroup{HeadSHA: "queued-sha", HeadCommitDate: oldEntryTime},
			}},
			githubEntries: map[string]bool{"queued-sha": true},
			expected:      nil,
		},
		{
			name: "ZeroHeadCommitDateFallsBackToCreateTime",
			patches: []patch.Patch{{
				CreateTime:      oldEntryTime,
				GithubMergeData: thirdparty.GithubMergeGroup{HeadSHA: "stale-sha"},
			}},
			githubEntries: map[string]bool{},
			expected:      []string{"stale-sha"},
		},
		{
			name: "FreshCreateTimeWithZeroHeadCommitDateIsNotStale",
			patches: []patch.Patch{{
				CreateTime:      freshEntryTime,
				GithubMergeData: thirdparty.GithubMergeGroup{HeadSHA: "fresh-sha"},
			}},
			githubEntries: map[string]bool{},
			expected:      nil,
		},
		{
			name: "DuplicateHeadSHAIsDeduplicated",
			patches: []patch.Patch{
				{GithubMergeData: thirdparty.GithubMergeGroup{HeadSHA: "stale-sha", HeadCommitDate: oldEntryTime}},
				{GithubMergeData: thirdparty.GithubMergeGroup{HeadSHA: "stale-sha", HeadCommitDate: oldEntryTime}},
			},
			githubEntries: map[string]bool{},
			expected:      []string{"stale-sha"},
		},
		{
			name: "EmptyHeadSHAIsSkipped",
			patches: []patch.Patch{{
				CreateTime:      oldEntryTime,
				GithubMergeData: thirdparty.GithubMergeGroup{HeadCommitDate: oldEntryTime},
			}},
			githubEntries: map[string]bool{},
			expected:      nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, getStaleQueueItems(tc.patches, tc.githubEntries, now))
		})
	}
}

func TestRemoveStalePatches(t *testing.T) {
	t.Cleanup(func() { require.NoError(t, db.ClearCollections(patch.Collection)) })
	require.NoError(t, db.ClearCollections(patch.Collection))

	now := time.Now()
	projectRef := &model.ProjectRef{Id: "project", Owner: "evergreen-ci", Repo: "evergreen", Branch: "main"}
	newPatch := func(headSHA string, headCommitDate time.Time) patch.Patch {
		return patch.Patch{
			Id:         mgobson.NewObjectId(),
			Project:    projectRef.Id,
			Alias:      evergreen.CommitQueueAlias,
			Status:     evergreen.VersionCreated,
			CreateTime: now.Add(-time.Hour),
			GithubMergeData: thirdparty.GithubMergeGroup{
				Org:            projectRef.Owner,
				Repo:           projectRef.Repo,
				BaseBranch:     projectRef.Branch,
				HeadSHA:        headSHA,
				HeadCommitDate: headCommitDate,
			},
		}
	}
	stale := newPatch("stale-sha", now.Add(-2*minQueueAge))
	queued := newPatch("queued-sha", now.Add(-2*minQueueAge))
	fresh := newPatch("fresh-sha", now.Add(-time.Minute))
	for _, p := range []patch.Patch{stale, queued, fresh} {
		require.NoError(t, db.Insert(t.Context(), patch.Collection, p))
	}

	j, ok := NewMergeQueuePatchRecoveryJob().(*mergeQueuePatchRecoveryJob)
	require.True(t, ok)
	entries := []thirdparty.MergeQueueEntry{{HeadSHA: "queued-sha"}}
	require.NoError(t, j.removeStalePatches(t.Context(), projectRef, entries))

	dbStale, err := patch.FindOneId(t.Context(), stale.Id.Hex())
	require.NoError(t, err)
	require.NotNil(t, dbStale)
	assert.False(t, utility.IsZeroTime(dbStale.GithubMergeData.RemovedFromQueueAt))
	assert.Equal(t, thirdparty.MergeQueueReasonRecovered, dbStale.GithubMergeData.RemovalReason)

	for _, id := range []string{queued.Id.Hex(), fresh.Id.Hex()} {
		dbPatch, err := patch.FindOneId(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, dbPatch)
		assert.True(t, utility.IsZeroTime(dbPatch.GithubMergeData.RemovedFromQueueAt), id)
	}

	t.Run("SecondRunLeavesRemovedPatchUnchanged", func(t *testing.T) {
		require.NoError(t, j.removeStalePatches(t.Context(), projectRef, entries))
		dbStaleAgain, err := patch.FindOneId(t.Context(), stale.Id.Hex())
		require.NoError(t, err)
		require.NotNil(t, dbStaleAgain)
		assert.True(t, dbStale.GithubMergeData.RemovedFromQueueAt.Equal(dbStaleAgain.GithubMergeData.RemovedFromQueueAt))
	})
}

func TestIsMergeIntentInFlight(t *testing.T) {
	now := time.Now()
	oldIntent := patch.UnprocessedMergeIntent{
		ID:        "intent",
		HeadSHA:   "sha",
		CreatedAt: now.Add(-2 * pendingIntentMaxAge),
	}

	makeQueue := func(t *testing.T) amboy.Queue {
		q := queue.NewLocalLimitedSize(1, 10)
		// Use a no-op runner so queued jobs stay pending.
		runner := pool.NewNoop()
		require.NoError(t, runner.SetQueue(q))
		require.NoError(t, q.SetRunner(runner))
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		require.NoError(t, q.Start(ctx))
		return q
	}
	makeProcessor := func(intentID string) *patchIntentProcessor {
		j := makePatchIntentProcessor()
		j.SetID(patchIntentProcessorJobID(patch.GithubMergeIntentType, intentID))
		return j
	}

	t.Run("RecentIntentWithNoJobIsInFlight", func(t *testing.T) {
		intent := patch.UnprocessedMergeIntent{ID: "intent", HeadSHA: "sha", CreatedAt: now.Add(-time.Minute)}
		assert.True(t, isMergeIntentInFlight(t.Context(), makeQueue(t), intent, now))
	})
	t.Run("OldIntentWithQueuedJobIsInFlight", func(t *testing.T) {
		q := makeQueue(t)
		require.NoError(t, q.Put(t.Context(), makeProcessor(oldIntent.ID)))
		assert.True(t, isMergeIntentInFlight(t.Context(), q, oldIntent, now))
	})
	t.Run("OldIntentWithNoJobIsStale", func(t *testing.T) {
		assert.False(t, isMergeIntentInFlight(t.Context(), makeQueue(t), oldIntent, now))
	})
	t.Run("OldIntentWithCompletedJobIsStale", func(t *testing.T) {
		q := makeQueue(t)
		j := makeProcessor(oldIntent.ID)
		require.NoError(t, q.Put(t.Context(), j))
		j.MarkComplete()
		assert.False(t, isMergeIntentInFlight(t.Context(), q, oldIntent, now))
	})
	t.Run("OldIntentWithJobForDifferentIntentIsStale", func(t *testing.T) {
		q := makeQueue(t)
		require.NoError(t, q.Put(t.Context(), makeProcessor("other_intent")))
		assert.False(t, isMergeIntentInFlight(t.Context(), q, oldIntent, now))
	})
}
