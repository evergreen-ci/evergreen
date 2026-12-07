package units

import (
	"context"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/build"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/githubapp"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/utility"
	"github.com/evergreen-ci/utility/ttlcache"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/amboy"
	"github.com/mongodb/amboy/pool"
	"github.com/mongodb/amboy/queue"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergeQueuePatchRecoveryJobRecoveryApp(t *testing.T) {
	configuredApp := evergreen.GitHubRecoveryAppConfig{AppID: 1234, PrivateKey: "key"}
	pRef := model.ProjectRef{
		Id:          "merge-queue-project",
		Owner:       "owner",
		Repo:        "repo",
		Branch:      "main",
		Enabled:     true,
		CommitQueue: model.CommitQueueParams{Enabled: utility.TruePtr()},
	}

	for tName, tCase := range map[string]struct {
		recoveryApp             evergreen.GitHubRecoveryAppConfig
		knownNotInstalled       bool
		expectError             bool
		expectKnownNotInstalled bool
	}{
		"UnconfiguredAppShouldNoop": {},
		"KnownNotInstalledRepoShouldBeSkipped": {
			recoveryApp:             configuredApp,
			knownNotInstalled:       true,
			expectKnownNotInstalled: true,
		},
		"OtherErrorShouldFailWithoutSkippingRepo": {
			recoveryApp: configuredApp,
			expectError: true,
		},
	} {
		t.Run(tName, func(t *testing.T) {
			ctx := t.Context()
			original := evergreen.GitHubRecoveryAppConfig{}
			require.NoError(t, original.Get(ctx))
			require.NoError(t, tCase.recoveryApp.Set(ctx))
			originalCache := recoveryAppNotInstalledCache
			recoveryAppNotInstalledCache = ttlcache.NewInMemory[bool]()
			t.Cleanup(func() {
				recoveryAppNotInstalledCache = originalCache
				assert.NoError(t, original.Set(context.Background()))
				assert.NoError(t, db.ClearCollections(model.ProjectRefCollection, githubapp.GitHubAppCollection))
			})
			require.NoError(t, db.ClearCollections(model.ProjectRefCollection, githubapp.GitHubAppCollection))
			require.NoError(t, pRef.Insert(ctx))

			recoveryAppAuth := &githubapp.GithubAppAuth{AppID: configuredApp.AppID, PrivateKey: []byte(configuredApp.PrivateKey)}
			if tCase.knownNotInstalled {
				require.True(t, handleRecoveryAppNotInstalled(ctx, recoveryAppAuth, pRef.Owner, pRef.Repo, githubapp.ErrGitHubAppNotInstalled))
			}

			j, ok := NewMergeQueuePatchRecoveryJob().(*mergeQueuePatchRecoveryJob)
			require.True(t, ok)
			j.Run(ctx)
			if tCase.expectError {
				assert.Error(t, j.Error())
			} else {
				assert.NoError(t, j.Error())
			}
			assert.Equal(t, tCase.expectKnownNotInstalled, isRecoveryAppKnownNotInstalled(ctx, recoveryAppAuth, pRef.Owner, pRef.Repo))
		})
	}
}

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
	projectRef := &model.ProjectRef{Id: "project", Owner: "evergreen-ci", Repo: "evergreen", Branch: "main"}

	matchingMergeGroup := thirdparty.GithubMergeGroup{
		Org:        projectRef.Owner,
		Repo:       projectRef.Repo,
		BaseBranch: projectRef.Branch,
	}
	newPatch := func(mergeGroup thirdparty.GithubMergeGroup) patch.Patch {
		return patch.Patch{
			Id:              mgobson.NewObjectId(),
			CreateTime:      now.Add(-time.Hour),
			GithubMergeData: mergeGroup,
		}
	}
	withHeadSHA := func(headSHA string) thirdparty.GithubMergeGroup {
		mergeGroup := matchingMergeGroup
		mergeGroup.HeadSHA = headSHA
		return mergeGroup
	}

	for _, tc := range []struct {
		name          string
		patches       []patch.Patch
		githubEntries map[string]bool
		// patchCreateTime overrides the CreateTime of every patch when set.
		patchCreateTime time.Time
		// The expected newly missing and reappeared patches are indexes into patches.
		expectedNewlyMissing []int
		expectedReappeared   []int
		expectedConfirmedSHA []string
	}{
		{
			name:                 "AbsentWithOldCreateTimeAndNoMissingTimeIsNewlyMissing",
			patches:              []patch.Patch{newPatch(withHeadSHA("missing-sha"))},
			githubEntries:        map[string]bool{"other-sha": true},
			expectedNewlyMissing: []int{0},
		},
		{
			name: "AbsentWithOldMissingTimeIsConfirmedMissing",
			patches: []patch.Patch{newPatch(func() thirdparty.GithubMergeGroup {
				mergeGroup := withHeadSHA("missing-sha")
				mergeGroup.MissingFromQueueAt = now.Add(-2 * missingFromQueueConfirmationAge)
				return mergeGroup
			}())},
			githubEntries:        map[string]bool{},
			expectedConfirmedSHA: []string{"missing-sha"},
		},
		{
			name: "AbsentWithRecentMissingTimeIsIgnored",
			patches: []patch.Patch{newPatch(func() thirdparty.GithubMergeGroup {
				mergeGroup := withHeadSHA("missing-sha")
				mergeGroup.MissingFromQueueAt = now.Add(-(missingFromQueueConfirmationAge - time.Minute))
				return mergeGroup
			}())},
			githubEntries: map[string]bool{},
		},
		{
			// The head commit can be much older than the patch, so its date must not count towards the patch's age.
			name: "AbsentWithRecentCreateTimeAndOldHeadCommitDateIsIgnored",
			patches: []patch.Patch{newPatch(func() thirdparty.GithubMergeGroup {
				mergeGroup := withHeadSHA("young-sha")
				mergeGroup.HeadCommitDate = now.Add(-72 * time.Hour)
				return mergeGroup
			}())},
			githubEntries:   map[string]bool{},
			patchCreateTime: now.Add(-(minQueueAge - time.Minute)),
		},
		{
			name: "PresentInEntriesWithMissingTimeReappeared",
			patches: []patch.Patch{newPatch(func() thirdparty.GithubMergeGroup {
				mergeGroup := withHeadSHA("queued-sha")
				mergeGroup.MissingFromQueueAt = now.Add(-time.Hour)
				return mergeGroup
			}())},
			githubEntries:      map[string]bool{"queued-sha": true},
			expectedReappeared: []int{0},
		},
		{
			name:          "PresentInEntriesWithoutMissingTimeIsIgnored",
			patches:       []patch.Patch{newPatch(withHeadSHA("queued-sha"))},
			githubEntries: map[string]bool{"queued-sha": true},
		},
		{
			name: "DuplicateHeadSHAsYieldOneConfirmedMissing",
			patches: []patch.Patch{
				newPatch(func() thirdparty.GithubMergeGroup {
					mergeGroup := withHeadSHA("missing-sha")
					mergeGroup.MissingFromQueueAt = now.Add(-2 * missingFromQueueConfirmationAge)
					return mergeGroup
				}()),
				newPatch(func() thirdparty.GithubMergeGroup {
					mergeGroup := withHeadSHA("missing-sha")
					mergeGroup.MissingFromQueueAt = now.Add(-2 * missingFromQueueConfirmationAge)
					return mergeGroup
				}()),
			},
			githubEntries:        map[string]bool{},
			expectedConfirmedSHA: []string{"missing-sha"},
		},
		{
			name: "EmptyHeadSHAIsIgnored",
			patches: []patch.Patch{newPatch(func() thirdparty.GithubMergeGroup {
				mergeGroup := matchingMergeGroup
				mergeGroup.MissingFromQueueAt = now.Add(-2 * missingFromQueueConfirmationAge)
				return mergeGroup
			}())},
			githubEntries: map[string]bool{},
		},
		{
			name: "DifferentStoredBaseBranchIsIgnored",
			patches: []patch.Patch{newPatch(func() thirdparty.GithubMergeGroup {
				mergeGroup := withHeadSHA("moved-sha")
				mergeGroup.BaseBranch = "other"
				mergeGroup.MissingFromQueueAt = now.Add(-2 * missingFromQueueConfirmationAge)
				return mergeGroup
			}())},
			githubEntries: map[string]bool{},
		},
		{
			name: "DifferentStoredOrgIsIgnored",
			patches: []patch.Patch{newPatch(func() thirdparty.GithubMergeGroup {
				mergeGroup := withHeadSHA("moved-sha")
				mergeGroup.Org = "other-org"
				mergeGroup.MissingFromQueueAt = now.Add(-2 * missingFromQueueConfirmationAge)
				return mergeGroup
			}())},
			githubEntries: map[string]bool{},
		},
		{
			name: "DifferentStoredRepoIsIgnored",
			patches: []patch.Patch{newPatch(func() thirdparty.GithubMergeGroup {
				mergeGroup := withHeadSHA("moved-sha")
				mergeGroup.Repo = "other-repo"
				mergeGroup.MissingFromQueueAt = now.Add(-2 * missingFromQueueConfirmationAge)
				return mergeGroup
			}())},
			githubEntries: map[string]bool{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !utility.IsZeroTime(tc.patchCreateTime) {
				for i := range tc.patches {
					tc.patches[i].CreateTime = tc.patchCreateTime
				}
			}
			items := getStaleQueueItems(tc.patches, projectRef, tc.githubEntries, now)

			ids := func(indices []int) []mgobson.ObjectId {
				var out []mgobson.ObjectId
				for _, i := range indices {
					out = append(out, tc.patches[i].Id)
				}
				return out
			}
			assert.Equal(t, ids(tc.expectedNewlyMissing), items.newlyMissing)
			assert.Equal(t, ids(tc.expectedReappeared), items.reappeared)

			var confirmedSHAs []string
			for _, p := range items.confirmedMissing {
				confirmedSHAs = append(confirmedSHAs, p.GithubMergeData.HeadSHA)
			}
			assert.Equal(t, tc.expectedConfirmedSHA, confirmedSHAs)
		})
	}
}

func TestRemoveStalePatches(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	projectRef := &model.ProjectRef{Id: "project", Owner: "evergreen-ci", Repo: "evergreen", Branch: "main"}
	collections := []string{patch.Collection, model.VersionCollection, build.Collection, task.Collection, event.EventCollection, model.ProjectRefCollection}

	newMergeQueuePatch := func(headSHA string) patch.Patch {
		return patch.Patch{
			Id:         mgobson.NewObjectId(),
			Project:    projectRef.Id,
			Alias:      evergreen.CommitQueueAlias,
			Status:     evergreen.VersionCreated,
			CreateTime: now.Add(-time.Hour),
			GithubMergeData: thirdparty.GithubMergeGroup{
				Org:        projectRef.Owner,
				Repo:       projectRef.Repo,
				BaseBranch: projectRef.Branch,
				HeadSHA:    headSHA,
			},
		}
	}
	findPatch := func(t *testing.T, id mgobson.ObjectId) *patch.Patch {
		p, err := patch.FindOneId(ctx, id.Hex())
		require.NoError(t, err)
		require.NotNil(t, p)
		return p
	}
	runJob := func(t *testing.T, entries []thirdparty.MergeQueueEntry) *mock.Environment {
		env := &mock.Environment{}
		require.NoError(t, env.Configure(ctx))
		j, ok := NewMergeQueuePatchRecoveryJob().(*mergeQueuePatchRecoveryJob)
		require.True(t, ok)
		j.env = env
		require.NoError(t, j.removeStalePatches(ctx, projectRef, entries))
		return env
	}
	detailJobID := func(headSHA string) string {
		return NewMergeQueueRemovalDetailJob(projectRef.Id, projectRef.Owner, projectRef.Repo, "", headSHA, thirdparty.MergeQueueReasonRecovered, time.Time{}).ID()
	}
	insertProjectRef := func(t *testing.T) {
		// EmitMergeQueueCompletionMetrics looks up the project ref by ID.
		pRef := &model.ProjectRef{Id: projectRef.Id, Identifier: projectRef.Id, Owner: projectRef.Owner, Repo: projectRef.Repo, Branch: projectRef.Branch}
		require.NoError(t, pRef.Insert(ctx))
	}

	t.Run("FirstRunOnlyRecordsMissingGroup", func(t *testing.T) {
		require.NoError(t, db.ClearCollections(collections...))
		t.Cleanup(func() { require.NoError(t, db.ClearCollections(collections...)) })

		p := newMergeQueuePatch("missing-sha")
		require.NoError(t, db.Insert(ctx, patch.Collection, p))

		env := runJob(t, nil)

		dbPatch := findPatch(t, p.Id)
		assert.False(t, utility.IsZeroTime(dbPatch.GithubMergeData.MissingFromQueueAt))
		assert.True(t, utility.IsZeroTime(dbPatch.GithubMergeData.RemovedFromQueueAt))
		_, ok := env.RemoteQueue().Get(ctx, detailJobID("missing-sha"))
		assert.False(t, ok)
	})

	t.Run("SecondRunRemovesGroupStillMissingAndAbortsRunningTask", func(t *testing.T) {
		require.NoError(t, db.ClearCollections(collections...))
		t.Cleanup(func() { require.NoError(t, db.ClearCollections(collections...)) })

		versionID := mgobson.NewObjectId().Hex()
		p := newMergeQueuePatch("missing-sha")
		p.Version = versionID
		p.GithubMergeData.HeadBranch = "refs/heads/gh-readonly-queue/main/pr-515-9cd8a2532bcddf58369aa82eb66ba88e2323c056"
		p.GithubMergeData.MissingFromQueueAt = now.Add(-2 * missingFromQueueConfirmationAge)
		require.NoError(t, db.Insert(ctx, patch.Collection, p))
		insertProjectRef(t)

		v := &model.Version{
			Id:        versionID,
			Requester: evergreen.GithubMergeRequester,
			Status:    evergreen.VersionCreated,
			Activated: utility.TruePtr(),
		}
		require.NoError(t, v.Insert(ctx))
		b := &build.Build{
			Id:           "build",
			BuildVariant: "buildvariant",
			Version:      versionID,
			Status:       evergreen.BuildStarted,
			Activated:    true,
		}
		require.NoError(t, b.Insert(ctx))
		runningTask := task.Task{
			Id:        "running-task",
			Version:   versionID,
			BuildId:   b.Id,
			Project:   projectRef.Id,
			Requester: evergreen.GithubMergeRequester,
			Status:    evergreen.TaskStarted,
			Activated: true,
		}
		require.NoError(t, runningTask.Insert(ctx))
		undispatchedTask := task.Task{
			Id:        "undispatched-task",
			Version:   versionID,
			BuildId:   b.Id,
			Project:   projectRef.Id,
			Requester: evergreen.GithubMergeRequester,
			Status:    evergreen.TaskUndispatched,
			Activated: true,
		}
		require.NoError(t, undispatchedTask.Insert(ctx))

		env := runJob(t, nil)

		dbPatch := findPatch(t, p.Id)
		assert.False(t, utility.IsZeroTime(dbPatch.GithubMergeData.RemovedFromQueueAt))
		assert.Equal(t, thirdparty.MergeQueueReasonRecovered, dbPatch.GithubMergeData.RemovalReason)

		dbRunningTask, err := task.FindOneId(ctx, "running-task")
		require.NoError(t, err)
		require.NotNil(t, dbRunningTask)
		assert.True(t, dbRunningTask.Aborted)

		dbUndispatchedTask, err := task.FindOneId(ctx, "undispatched-task")
		require.NoError(t, err)
		require.NotNil(t, dbUndispatchedTask)
		assert.False(t, dbUndispatchedTask.Activated)

		dbBuild, err := build.FindOneId(ctx, b.Id)
		require.NoError(t, err)
		require.NotNil(t, dbBuild)
		assert.False(t, dbBuild.Activated)

		_, ok := env.RemoteQueue().Get(ctx, detailJobID("missing-sha"))
		assert.True(t, ok)
	})

	t.Run("UnfinalizedPatchIsMarkedRemovedNotDeleted", func(t *testing.T) {
		require.NoError(t, db.ClearCollections(collections...))
		t.Cleanup(func() { require.NoError(t, db.ClearCollections(collections...)) })

		p := newMergeQueuePatch("unfinalized-sha")
		p.GithubMergeData.MissingFromQueueAt = now.Add(-2 * missingFromQueueConfirmationAge)
		require.NoError(t, db.Insert(ctx, patch.Collection, p))
		insertProjectRef(t)

		runJob(t, nil)

		dbPatch := findPatch(t, p.Id)
		assert.False(t, utility.IsZeroTime(dbPatch.GithubMergeData.RemovedFromQueueAt))
		assert.Equal(t, thirdparty.MergeQueueReasonRecovered, dbPatch.GithubMergeData.RemovalReason)
	})

	t.Run("ReappearedGroupClearsMissingTimestamp", func(t *testing.T) {
		require.NoError(t, db.ClearCollections(collections...))
		t.Cleanup(func() { require.NoError(t, db.ClearCollections(collections...)) })

		p := newMergeQueuePatch("queued-sha")
		p.GithubMergeData.MissingFromQueueAt = now.Add(-time.Hour)
		require.NoError(t, db.Insert(ctx, patch.Collection, p))

		runJob(t, []thirdparty.MergeQueueEntry{{HeadRef: "refs/heads/gh-readonly-queue/main/pr-1-abc", HeadSHA: "queued-sha"}})

		dbPatch := findPatch(t, p.Id)
		assert.True(t, utility.IsZeroTime(dbPatch.GithubMergeData.MissingFromQueueAt))
		assert.True(t, utility.IsZeroTime(dbPatch.GithubMergeData.RemovedFromQueueAt))
	})

	t.Run("RecentlyCreatedPatchIsLeftAlone", func(t *testing.T) {
		require.NoError(t, db.ClearCollections(collections...))
		t.Cleanup(func() { require.NoError(t, db.ClearCollections(collections...)) })

		p := newMergeQueuePatch("fresh-sha")
		p.CreateTime = now.Add(-time.Minute)
		require.NoError(t, db.Insert(ctx, patch.Collection, p))

		runJob(t, nil)

		dbPatch := findPatch(t, p.Id)
		assert.True(t, utility.IsZeroTime(dbPatch.GithubMergeData.MissingFromQueueAt))
		assert.True(t, utility.IsZeroTime(dbPatch.GithubMergeData.RemovedFromQueueAt))
	})

	t.Run("DifferentStoredBaseBranchIsLeftAlone", func(t *testing.T) {
		require.NoError(t, db.ClearCollections(collections...))
		t.Cleanup(func() { require.NoError(t, db.ClearCollections(collections...)) })

		p := newMergeQueuePatch("moved-sha")
		p.GithubMergeData.BaseBranch = "other"
		p.GithubMergeData.MissingFromQueueAt = now.Add(-2 * missingFromQueueConfirmationAge)
		require.NoError(t, db.Insert(ctx, patch.Collection, p))

		runJob(t, nil)

		dbPatch := findPatch(t, p.Id)
		// The patch is untouched, so its recorded missing time survives.
		assert.False(t, utility.IsZeroTime(dbPatch.GithubMergeData.MissingFromQueueAt))
		assert.True(t, utility.IsZeroTime(dbPatch.GithubMergeData.RemovedFromQueueAt))
		assert.Empty(t, dbPatch.GithubMergeData.RemovalReason)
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
