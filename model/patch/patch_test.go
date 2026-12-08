package patch

import (
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/mongodb/grip/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
)

func TestAliasesToResolve(t *testing.T) {
	for name, tc := range map[string]struct {
		patch    Patch
		expected []string
	}{
		"MultipleAliases":     {patch: Patch{Aliases: []string{"x", "y"}}, expected: []string{"x", "y"}},
		"SingleAliasMirrored": {patch: Patch{Alias: "a", Aliases: []string{"a"}}, expected: []string{"a"}},
		"OnlyAliasSet":        {patch: Patch{Alias: "a"}, expected: []string{"a"}},
		"EmptyWhenNeitherSet": {patch: Patch{}, expected: nil},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.expected, tc.patch.AliasesToResolve())
		})
	}
}

func TestConfigChanged(t *testing.T) {
	assert := assert.New(t)
	remoteConfigPath := "config/evergreen.yml"
	p := &Patch{
		Patches: []ModulePatch{{
			PatchSet: PatchSet{
				Summary: []thirdparty.Summary{{
					Name:      remoteConfigPath,
					Additions: 3,
					Deletions: 3,
				}},
			},
		}},
	}

	assert.True(p.ConfigChanged(remoteConfigPath))

	p.Patches[0].PatchSet.Summary[0].Name = "dakar"
	assert.False(p.ConfigChanged(remoteConfigPath))
}

func TestShouldPatchFileWithDiff(t *testing.T) {
	remoteConfigPath := "config/evergreen.yml"

	for name, tc := range map[string]struct {
		patch                   *Patch
		shouldPatchFileWithDiff bool
	}{
		"RegularPatchWithConfigChanged": {
			patch: &Patch{
				Patches: []ModulePatch{{
					PatchSet: PatchSet{
						Summary: []thirdparty.Summary{{
							Name:      remoteConfigPath,
							Additions: 3,
							Deletions: 3,
						}},
					},
				}},
			},
			shouldPatchFileWithDiff: true,
		},
		"RegularPatchWithConfigNotChanged": {
			patch: &Patch{
				Patches: []ModulePatch{{
					PatchSet: PatchSet{
						Summary: []thirdparty.Summary{{
							Name:      "other/file.yml",
							Additions: 3,
							Deletions: 3,
						}},
					},
				}},
			},
			shouldPatchFileWithDiff: false,
		},
		"GitHubPRPatchWithConfigChanged": {
			patch: &Patch{
				GithubPatchData: thirdparty.GithubPatch{
					HeadOwner: "owner",
				},
				Patches: []ModulePatch{{
					PatchSet: PatchSet{
						Summary: []thirdparty.Summary{{
							Name:      remoteConfigPath,
							Additions: 3,
							Deletions: 3,
						}},
					},
				}},
			},
			shouldPatchFileWithDiff: false,
		},
		"MergeQueuePatchWithConfigChangedViaAlias": {
			patch: &Patch{
				Alias: evergreen.CommitQueueAlias,
				Patches: []ModulePatch{{
					PatchSet: PatchSet{
						Summary: []thirdparty.Summary{{
							Name:      remoteConfigPath,
							Additions: 3,
							Deletions: 3,
						}},
					},
				}},
			},
			shouldPatchFileWithDiff: false,
		},
		"MergeQueuePatchWithConfigChangedViaHeadSHA": {
			patch: &Patch{
				GithubMergeData: thirdparty.GithubMergeGroup{
					HeadSHA: "abc123",
				},
				Patches: []ModulePatch{{
					PatchSet: PatchSet{
						Summary: []thirdparty.Summary{{
							Name:      remoteConfigPath,
							Additions: 3,
							Deletions: 3,
						}},
					},
				}},
			},
			shouldPatchFileWithDiff: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.shouldPatchFileWithDiff, tc.patch.ShouldPatchFileWithDiff(remoteConfigPath))
		})
	}
}

type patchSuite struct {
	suite.Suite
	testConfig *evergreen.Settings

	patches []*Patch
	time    time.Time
}

func TestPatchSuite(t *testing.T) {
	suite.Run(t, new(patchSuite))
}

func (s *patchSuite) SetupTest() {
	s.testConfig = testutil.TestConfig()

	s.NoError(db.ClearCollections(Collection))
	s.time = time.Now().Add(-12 * time.Hour)
	s.patches = []*Patch{
		{
			Author:     "octocat",
			CreateTime: s.time,
			GithubPatchData: thirdparty.GithubPatch{
				PRNumber:  9001,
				Author:    "octocat",
				BaseOwner: "evergreen-ci",
				BaseRepo:  "evergreen",
				HeadOwner: "octocat",
				HeadRepo:  "evergreen",
			},
		},
		{
			CreateTime: s.time.Add(-time.Hour),
			GithubPatchData: thirdparty.GithubPatch{
				PRNumber:  9001,
				Author:    "octocat",
				BaseOwner: "evergreen-ci",
				BaseRepo:  "evergreen",
				HeadOwner: "octocat",
				HeadRepo:  "evergreen",
			},
		},
		{
			CreateTime: s.time.Add(time.Hour),
			GithubPatchData: thirdparty.GithubPatch{
				PRNumber:  9001,
				Author:    "octocat",
				BaseOwner: "evergreen-ci",
				BaseRepo:  "evergreen",
				HeadOwner: "octocat",
				HeadRepo:  "evergreen",
			},
		},
		{
			CreateTime: s.time.Add(time.Hour),
			GithubPatchData: thirdparty.GithubPatch{
				PRNumber:  9002,
				Author:    "octodog",
				BaseOwner: "evergreen-ci",
				BaseRepo:  "evergreen",
				HeadOwner: "octocat",
				HeadRepo:  "evergreen",
			},
		},
		{
			CreateTime: s.time,
			GithubPatchData: thirdparty.GithubPatch{
				PRNumber: 9002,
				Author:   "octodog",
			},
		},
	}

	for _, patch := range s.patches {
		s.NoError(patch.Insert(s.T().Context()))
	}

	s.True(s.patches[0].IsGithubPRPatch())
	s.True(s.patches[1].IsGithubPRPatch())
	s.True(s.patches[2].IsGithubPRPatch())
	s.True(s.patches[3].IsGithubPRPatch())
	s.False(s.patches[4].IsGithubPRPatch())
}

func (s *patchSuite) TestByGithubPRAndCreatedBefore() {
	patches, err := Find(s.T().Context(), ByGithubPRAndCreatedBefore(time.Now(), "evergreen-ci", "evergreen", 1))
	s.NoError(err)
	s.Empty(patches)

	patches, err = Find(s.T().Context(), ByGithubPRAndCreatedBefore(time.Now(), "octodog", "evergreen", 9002))
	s.NoError(err)
	s.Empty(patches)

	patches, err = Find(s.T().Context(), ByGithubPRAndCreatedBefore(time.Now(), "", "", 0))
	s.NoError(err)
	s.Empty(patches)

	patches, err = Find(s.T().Context(), ByGithubPRAndCreatedBefore(s.patches[2].CreateTime, "evergreen-ci", "evergreen", 9001))
	s.NoError(err)
	s.Len(patches, 2)

	patches, err = Find(s.T().Context(), ByGithubPRAndCreatedBefore(s.time, "evergreen-ci", "evergreen", 9001))
	s.NoError(err)
	s.Len(patches, 1)
}

func (s *patchSuite) TestUpdateGithashProjectAndTasks() {
	patch, err := FindOne(s.T().Context(), ByUserAndCommitQueue("octocat", false))
	s.NoError(err)
	s.Empty(patch.Githash)
	s.Empty(patch.VariantsTasks)
	s.Empty(patch.Tasks)
	s.Empty(patch.BuildVariants)

	patch.Githash = "abcdef"
	patch.Patches = []ModulePatch{{Githash: "abcdef"}}
	patch.Tasks = append(patch.Tasks, "task1")
	patch.BuildVariants = append(patch.BuildVariants, "bv1")
	patch.VariantsTasks = []VariantTasks{
		{
			Variant: "variant1",
		},
	}

	s.NoError(patch.UpdateGithashProjectAndTasks(s.T().Context()))

	dbPatch, err := FindOne(s.T().Context(), ById(patch.Id))
	s.NoError(err)

	s.Equal("abcdef", dbPatch.Githash)

	s.Require().Len(dbPatch.Patches, 1)
	s.Equal("abcdef", dbPatch.Patches[0].Githash)

	s.Require().NotEmpty(patch.Tasks)
	s.Equal("task1", dbPatch.Tasks[0])

	s.Require().NotEmpty(patch.BuildVariants)
	s.Equal("bv1", dbPatch.BuildVariants[0])

	s.Require().NotEmpty(patch.VariantsTasks)
	s.Equal("variant1", dbPatch.VariantsTasks[0].Variant)
}

func TestPatchSortByCreateTime(t *testing.T) {
	assert := assert.New(t)
	patches := PatchesByCreateTime{
		{PatchNumber: 5, CreateTime: time.Now().Add(time.Hour * 3)},
		{PatchNumber: 3, CreateTime: time.Now().Add(time.Hour)},
		{PatchNumber: 1, CreateTime: time.Now()},
		{PatchNumber: 4, CreateTime: time.Now().Add(time.Hour * 2)},
		{PatchNumber: 100, CreateTime: time.Now().Add(time.Hour * 4)},
	}
	sort.Sort(patches)
	assert.Equal(1, patches[0].PatchNumber)
	assert.Equal(3, patches[1].PatchNumber)
	assert.Equal(4, patches[2].PatchNumber)
	assert.Equal(5, patches[3].PatchNumber)
	assert.Equal(100, patches[4].PatchNumber)
}

func TestSetParametersFromParent(t *testing.T) {
	assert := assert.New(t)
	assert.NoError(db.ClearCollections(Collection))
	parentPatchID := bson.NewObjectId()
	parentPatch := Patch{
		Id: parentPatchID,
		Triggers: TriggerInfo{
			DownstreamParameters: []Parameter{
				{
					Key:   "hello",
					Value: "notHello",
				},
			},
		},
	}
	assert.NoError(parentPatch.Insert(t.Context()))
	p := Patch{
		Id: bson.NewObjectId(),
		Triggers: TriggerInfo{
			ParentPatch: parentPatchID.Hex(),
		},
	}
	assert.NoError(p.Insert(t.Context()))
	_, err := p.SetParametersFromParent(t.Context())
	assert.NoError(err)
	assert.Equal(parentPatch.Triggers.DownstreamParameters[0].Key, p.Parameters[0].Key)
}

func TestSetDownstreamParameters(t *testing.T) {
	assert := assert.New(t)
	assert.NoError(db.ClearCollections(Collection))

	p := Patch{
		Id: bson.NewObjectId(),
		Triggers: TriggerInfo{
			DownstreamParameters: []Parameter{
				{
					Key:   "key_0",
					Value: "value_0",
				},
			},
		},
	}
	assert.NoError(p.Insert(t.Context()))

	paramsToAdd := []Parameter{
		{
			Key:   "key_1",
			Value: "value_1",
		},
		{
			Key:   "key_2",
			Value: "value_2",
		},
	}

	assert.NoError(p.SetDownstreamParameters(t.Context(), paramsToAdd))
	assert.Equal("key_0", p.Triggers.DownstreamParameters[0].Key)
	assert.Equal("key_1", p.Triggers.DownstreamParameters[1].Key)
	assert.Equal("key_2", p.Triggers.DownstreamParameters[2].Key)
}

func TestSetTriggerAliases(t *testing.T) {
	assert := assert.New(t)
	assert.NoError(db.ClearCollections(Collection))

	p := Patch{
		Id: bson.NewObjectId(),
		Triggers: TriggerInfo{
			Aliases: []string{"alias_0"},
		},
	}
	assert.NoError(p.Insert(t.Context()))

	p.Triggers.Aliases = []string{
		"alias_1",
		"alias_2",
	}

	assert.NoError(p.SetTriggerAliases(t.Context()))

	dbPatch, err := FindOne(t.Context(), ById(p.Id))
	assert.NoError(err)
	assert.Equal("alias_0", dbPatch.Triggers.Aliases[0])
	assert.Equal("alias_1", dbPatch.Triggers.Aliases[1])
	assert.Equal("alias_2", dbPatch.Triggers.Aliases[2])
}

func TestSetChildPatches(t *testing.T) {
	assert := assert.New(t)
	assert.NoError(db.ClearCollections(Collection))

	p := Patch{
		Id: bson.NewObjectId(),
		Triggers: TriggerInfo{
			ChildPatches: []string{"id_0"},
		},
	}
	assert.NoError(p.Insert(t.Context()))

	p.Triggers.ChildPatches = []string{
		"id_1",
		"id_2",
	}

	assert.NoError(p.SetChildPatches(t.Context()))

	dbPatch, err := FindOne(t.Context(), ById(p.Id))
	assert.NoError(err)
	assert.Equal("id_0", dbPatch.Triggers.ChildPatches[0])
	assert.Equal("id_1", dbPatch.Triggers.ChildPatches[1])
	assert.Equal("id_2", dbPatch.Triggers.ChildPatches[2])
}

func TestGetCollectiveStatusFromPatchStatuses(t *testing.T) {
	successful := []string{evergreen.VersionSucceeded}
	assert.Equal(t, evergreen.VersionSucceeded, GetCollectiveStatusFromPatchStatuses(t.Context(), successful))

	assert.Equal(t, evergreen.VersionSucceeded, GetCollectiveStatusFromPatchStatuses(t.Context(), successful))
	failed := []string{evergreen.VersionSucceeded, evergreen.VersionFailed}
	assert.Equal(t, evergreen.VersionFailed, GetCollectiveStatusFromPatchStatuses(t.Context(), failed))

	started := []string{evergreen.VersionStarted, evergreen.VersionSucceeded, evergreen.VersionFailed}
	assert.Equal(t, evergreen.VersionStarted, GetCollectiveStatusFromPatchStatuses(t.Context(), started))

	started = []string{evergreen.VersionCreated, evergreen.VersionSucceeded, evergreen.VersionFailed}
	assert.Equal(t, evergreen.VersionStarted, GetCollectiveStatusFromPatchStatuses(t.Context(), started))

	createdAfterFailure := []string{evergreen.VersionCreated, evergreen.VersionFailed}
	assert.Equal(t, evergreen.VersionFailed, GetCollectiveStatusFromPatchStatuses(t.Context(), createdAfterFailure))

	aborted := []string{evergreen.VersionSucceeded, evergreen.VersionAborted}
	assert.Equal(t, evergreen.VersionAborted, GetCollectiveStatusFromPatchStatuses(t.Context(), aborted))

	created := []string{evergreen.VersionCreated}
	assert.Equal(t, evergreen.VersionCreated, GetCollectiveStatusFromPatchStatuses(t.Context(), created))
}

func TestGetGitHubStateAndDescription(t *testing.T) {
	startTime := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	finishTime := startTime.Add(10 * time.Minute)

	t.Run("SucceededReturnsSuccessWithDuration", func(t *testing.T) {
		state, description := GetGitHubStateAndDescription(evergreen.VersionSucceeded, startTime, finishTime)
		assert.Equal(t, message.GithubStateSuccess, state)
		assert.Equal(t, "patch finished in 10m0s", description)
	})
	t.Run("FailedReturnsFailureWithDuration", func(t *testing.T) {
		state, description := GetGitHubStateAndDescription(evergreen.VersionFailed, startTime, finishTime)
		assert.Equal(t, message.GithubStateFailure, state)
		assert.Equal(t, "patch finished in 10m0s", description)
	})
	for name, status := range map[string]string{
		"StartedReturnsPending": evergreen.VersionStarted,
		"CreatedReturnsPending": evergreen.VersionCreated,
		"AbortedReturnsPending": evergreen.VersionAborted,
	} {
		t.Run(name, func(t *testing.T) {
			state, description := GetGitHubStateAndDescription(status, startTime, finishTime)
			assert.Equal(t, message.GithubStatePending, state)
			assert.Equal(t, evergreen.PRTasksRunningDescription, description)
		})
	}
	t.Run("ZeroFinishTimeUsesCurrentTime", func(t *testing.T) {
		recentStart := time.Now().Add(-time.Minute)
		state, description := GetGitHubStateAndDescription(evergreen.VersionSucceeded, recentStart, time.Time{})
		assert.Equal(t, message.GithubStateSuccess, state)
		require.True(t, strings.HasPrefix(description, "patch finished in "))
		duration, err := time.ParseDuration(strings.TrimPrefix(description, "patch finished in "))
		require.NoError(t, err)
		assert.GreaterOrEqual(t, duration, time.Minute)
	})
}

func TestGetCollectiveGitHubStatus(t *testing.T) {
	startTime := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	makePatches := func(parentStatus, childStatus string) (*Patch, []Patch) {
		child := Patch{
			Id:         bson.NewObjectId(),
			Status:     childStatus,
			StartTime:  startTime.Add(-time.Minute),
			FinishTime: startTime.Add(20 * time.Minute),
		}
		parent := &Patch{
			Id:         bson.NewObjectId(),
			Status:     parentStatus,
			StartTime:  startTime,
			FinishTime: startTime.Add(10 * time.Minute),
			Triggers:   TriggerInfo{ChildPatches: []string{child.Id.Hex()}},
		}
		return parent, []Patch{child}
	}

	t.Run("AllSucceededReturnsSuccessWithCollectiveDuration", func(t *testing.T) {
		parent, children := makePatches(evergreen.VersionSucceeded, evergreen.VersionSucceeded)
		collective, err := GetCollectiveGitHubStatus(t.Context(), parent, children)
		require.NoError(t, err)
		assert.Equal(t, evergreen.VersionSucceeded, collective.Status)
		assert.Equal(t, message.GithubStateSuccess, collective.State)
		assert.Equal(t, "patch finished in 21m0s", collective.Description)
	})
	t.Run("FailedChildReturnsFailure", func(t *testing.T) {
		parent, children := makePatches(evergreen.VersionSucceeded, evergreen.VersionFailed)
		collective, err := GetCollectiveGitHubStatus(t.Context(), parent, children)
		require.NoError(t, err)
		assert.Equal(t, evergreen.VersionFailed, collective.Status)
		assert.Equal(t, message.GithubStateFailure, collective.State)
		assert.Equal(t, "patch finished in 21m0s", collective.Description)
	})
	t.Run("RunningChildReturnsPending", func(t *testing.T) {
		parent, children := makePatches(evergreen.VersionSucceeded, evergreen.VersionStarted)
		collective, err := GetCollectiveGitHubStatus(t.Context(), parent, children)
		require.NoError(t, err)
		assert.Equal(t, evergreen.VersionStarted, collective.Status)
		assert.Equal(t, message.GithubStatePending, collective.State)
		assert.Equal(t, evergreen.PRTasksRunningDescription, collective.Description)
	})
	t.Run("MissingChildErrors", func(t *testing.T) {
		parent, _ := makePatches(evergreen.VersionSucceeded, evergreen.VersionSucceeded)
		collective, err := GetCollectiveGitHubStatus(t.Context(), parent, nil)
		assert.Error(t, err)
		assert.Nil(t, collective)
	})
}

func TestGetRequester(t *testing.T) {
	require.NoError(t, db.ClearCollections(Collection))

	p1 := Patch{
		Id:    bson.NewObjectId(),
		Alias: "",
		GithubPatchData: thirdparty.GithubPatch{
			HeadOwner: "me",
		},
	}
	require.NoError(t, p1.Insert(t.Context()))

	p2 := Patch{
		Id:    bson.NewObjectId(),
		Alias: evergreen.CommitQueueAlias,
		GithubMergeData: thirdparty.GithubMergeGroup{
			HeadSHA: "1234567",
		},
	}
	require.NoError(t, p2.Insert(t.Context()))

	p3 := Patch{
		Id:    bson.NewObjectId(),
		Alias: "",
	}
	require.NoError(t, p3.Insert(t.Context()))

	trunkPatch := Patch{
		Id: bson.NewObjectId(),
		GithubPatchData: thirdparty.GithubPatch{
			HeadOwner:        "me",
			HeadBranch:       "trunk-merge/pr-1/0d4f0f6a",
			Author:           thirdparty.TrunkGitHubAppLogin,
			MergeQueueTestPR: true,
		},
	}

	prPatchWithMergeQueueAlias := Patch{
		Id:              bson.NewObjectId(),
		Alias:           evergreen.CommitQueueAlias,
		GithubPatchData: thirdparty.GithubPatch{HeadOwner: "me"},
	}

	require.Equal(t, evergreen.GithubPRRequester, p1.GetRequester())
	require.Equal(t, evergreen.GithubMergeRequester, p2.GetRequester())
	require.Equal(t, evergreen.PatchVersionRequester, p3.GetRequester())
	require.Equal(t, evergreen.GithubMergeRequester, trunkPatch.GetRequester())
	require.Equal(t, evergreen.GithubPRRequester, prPatchWithMergeQueueAlias.GetRequester())

	assert.False(t, p1.IsMergeQueuePatch())
	assert.True(t, p2.IsMergeQueuePatch())
	assert.False(t, p3.IsMergeQueuePatch())
	assert.True(t, trunkPatch.IsMergeQueuePatch())
}

func TestMergeQueueHeadBranch(t *testing.T) {
	mergeGroupPatch := Patch{
		Alias:           evergreen.CommitQueueAlias,
		GithubMergeData: thirdparty.GithubMergeGroup{HeadSHA: "1234567", HeadBranch: "gh-readonly-queue/main/pr-1-1234567"},
	}
	assert.Equal(t, "gh-readonly-queue/main/pr-1-1234567", mergeGroupPatch.MergeQueueHeadBranch())

	trunkPatch := Patch{
		GithubPatchData: thirdparty.GithubPatch{
			HeadOwner:        "me",
			HeadBranch:       "trunk-merge/pr-1/0d4f0f6a",
			Author:           thirdparty.TrunkGitHubAppLogin,
			MergeQueueTestPR: true,
		},
	}
	assert.Equal(t, "trunk-merge/pr-1/0d4f0f6a", trunkPatch.MergeQueueHeadBranch())
}

func TestPRCheckoutCommit(t *testing.T) {
	const (
		parentHead = "7a45fe6ea28f5969d885bc913e551b8b3c4f09d1"
		prHead     = "55ca6286e3e4f4fba5d0448333fa99fc5a404a73"
		mergeHead  = "d2a90288ad96adca4a7d0122d8d4fd1deb24db11"
	)
	prData := thirdparty.GithubPatch{PRNumber: 1, HeadOwner: "octocat", HeadHash: prHead}
	mergeData := thirdparty.GithubMergeGroup{HeadSHA: mergeHead}
	for name, tc := range map[string]struct {
		parentCheckout *GitHubParentPRCheckout
		prData         thirdparty.GithubPatch
		mergeData      thirdparty.GithubMergeGroup
		expected       string
	}{
		"ParentPRCheckoutForSourceReturnsParentHead": {
			parentCheckout: &GitHubParentPRCheckout{PRNumber: 2, HeadHash: parentHead, ForSource: true},
			prData:         prData,
			expected:       parentHead,
		},
		"ParentPRCheckoutForModuleReturnsNothing": {
			parentCheckout: &GitHubParentPRCheckout{PRNumber: 2, HeadHash: parentHead, ForModule: "module"},
		},
		"MergeGroupDataReturnsMergeGroupHead": {mergeData: mergeData, expected: mergeHead},
		"PRDataReturnsPRHead":                 {prData: prData, expected: prHead},
		"NoPROrMergeGroupDataReturnsNothing":  {},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.expected, PRCheckoutCommit(tc.parentCheckout, tc.prData, tc.mergeData))
		})
	}
}

func TestIsPendingGithubPRAuthorization(t *testing.T) {
	for testName, testCase := range map[string]struct {
		patch    Patch
		expected bool
	}{
		"UnfinalizedPRPatchShouldBePending": {
			patch:    Patch{GithubPatchData: thirdparty.GithubPatch{HeadOwner: "owner"}},
			expected: true,
		},
		"FinalizedPRPatchShouldNotBePending": {
			patch: Patch{GithubPatchData: thirdparty.GithubPatch{HeadOwner: "owner"}, Version: "version"},
		},
		"UnfinalizedNonPRPatchShouldNotBePending": {
			patch: Patch{},
		},
	} {
		t.Run(testName, func(t *testing.T) {
			assert.Equal(t, testCase.expected, testCase.patch.IsPendingGithubPRAuthorization())
		})
	}
}

func TestValidateGithash(t *testing.T) {
	for testName, testCase := range map[string]struct {
		githash  string
		expected bool
	}{
		"EmptyShouldBeValid":                {githash: "", expected: true},
		"CommitSHAShouldBeValid":            {githash: "0123456789abcdef0123456789abcdef01234567", expected: true},
		"SlashedBranchShouldBeValid":        {githash: "release/v9.0", expected: true},
		"RevisionSyntaxShouldBeValid":       {githash: "HEAD~1^2:main", expected: true},
		"ShellInjectionPayloadShouldFail":   {githash: "HEAD';touch /tmp/pwned;echo '", expected: false},
		"CommandSubstitutionShouldFail":     {githash: "$(id)", expected: false},
		"BacktickShouldFail":                {githash: "`id`", expected: false},
		"WhitespaceShouldFail":              {githash: "ab cd", expected: false},
		"BackslashShouldFail":               {githash: `ab\cd`, expected: false},
		"LeadingDashShouldFail":             {githash: "-dashbranch", expected: false},
		"DotDotShouldFail":                  {githash: "ab..cd", expected: false},
		"AtBraceShouldFail":                 {githash: "HEAD@{1}", expected: false},
		"LeadingDotShouldFail":              {githash: ".hidden", expected: false},
		"TrailingDotLockShouldFail":         {githash: "branch.lock", expected: false},
		"LeadingAndTrailingSlashShouldFail": {githash: "/main/", expected: false},
		"ControlCharacterShouldFail":        {githash: "ab\x01cd", expected: false},
	} {
		t.Run(testName, func(t *testing.T) {
			err := ValidateGithash(testCase.githash)
			if testCase.expected {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}
