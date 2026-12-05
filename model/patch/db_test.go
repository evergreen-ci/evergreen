package patch

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/mongo"
)

func TestMostRecentByUserAndProject(t *testing.T) {
	assert.NoError(t, db.ClearCollections(Collection))

	now := time.Now()
	previousPatch := Patch{
		Id:         bson.NewObjectId(),
		Project:    "correct",
		Author:     "me",
		CreateTime: now,
		Activated:  true,
	}
	assert.NoError(t, previousPatch.Insert(t.Context()))
	yourPatch := Patch{
		Id:         bson.NewObjectId(),
		Project:    "correct",
		Author:     "you",
		CreateTime: now,
		Activated:  true,
	}
	assert.NoError(t, yourPatch.Insert(t.Context()))
	notActivatedPatch := Patch{
		Id:         bson.NewObjectId(),
		Project:    "correct",
		Author:     "you",
		CreateTime: now,
		Activated:  false,
	}
	assert.NoError(t, notActivatedPatch.Insert(t.Context()))
	wrongPatch := Patch{
		Id:         bson.NewObjectId(),
		Project:    "wrong",
		Author:     "me",
		CreateTime: now,
		Activated:  true,
	}
	assert.NoError(t, wrongPatch.Insert(t.Context()))
	prPatch := Patch{
		Id:         bson.NewObjectId(),
		Project:    "correct",
		Author:     "me",
		CreateTime: now,
		Alias:      evergreen.GithubPRAlias,
		Activated:  true,
	}
	assert.NoError(t, prPatch.Insert(t.Context()))
	oldPatch := Patch{
		Id:         bson.NewObjectId(),
		Project:    "correct",
		Author:     "me",
		CreateTime: now.Add(-time.Minute),
		Activated:  true,
	}
	assert.NoError(t, oldPatch.Insert(t.Context()))

	p, err := FindOne(t.Context(), MostRecentPatchByUserAndProject("me", "correct"))
	assert.NoError(t, err)
	assert.NotNil(t, p)
	assert.Equal(t, p.Id, previousPatch.Id)
}
func TestProjectOrUserPatchesRequestersOption(t *testing.T) {
	assert.NoError(t, db.EnsureIndex(Collection, mongo.IndexModel{Keys: ProjectCreateTimeIndex}))

	for tName, tCase := range map[string]func(ctx context.Context, t *testing.T){
		"EmptyRequestersList": func(ctx context.Context, t *testing.T) {
			opts := ProjectOrUserPatchesOptions{
				Project:    utility.ToStringPtr("evergreen"),
				Requesters: []string{},
				CountLimit: 10000,
			}

			patches, err := ProjectOrUserPatchesPage(ctx, opts)
			assert.NoError(t, err)
			require.Len(t, patches, 3)

			count, err := ProjectOrUserPatchesCount(ctx, opts)
			assert.NoError(t, err)
			assert.Equal(t, 3, count)
		},
		"GithubPRRequester": func(ctx context.Context, t *testing.T) {
			opts := ProjectOrUserPatchesOptions{
				Project:    utility.ToStringPtr("evergreen"),
				Requesters: []string{evergreen.GithubPRRequester},
				CountLimit: 10000,
			}
			patches, err := ProjectOrUserPatchesPage(ctx, opts)
			assert.NoError(t, err)
			require.Len(t, patches, 1)
			assert.Equal(t, "GH PR Patch", patches[0].Description)

			count, err := ProjectOrUserPatchesCount(ctx, opts)
			assert.NoError(t, err)
			assert.Equal(t, 1, count)
		},
		"GithubMergeRequester": func(ctx context.Context, t *testing.T) {
			opts := ProjectOrUserPatchesOptions{
				Project:    utility.ToStringPtr("evergreen"),
				Requesters: []string{evergreen.GithubMergeRequester},
				CountLimit: 10000,
			}
			patches, err := ProjectOrUserPatchesPage(ctx, opts)
			assert.NoError(t, err)
			require.Len(t, patches, 1)
			assert.Equal(t, "GH Merge Patch", patches[0].Description)

			count, err := ProjectOrUserPatchesCount(ctx, opts)
			assert.NoError(t, err)
			assert.Equal(t, 1, count)
		},
		"PatchVersionRequester": func(ctx context.Context, t *testing.T) {
			opts := ProjectOrUserPatchesOptions{
				Project:    utility.ToStringPtr("evergreen"),
				Requesters: []string{evergreen.PatchVersionRequester},
				CountLimit: 10000,
			}
			patches, err := ProjectOrUserPatchesPage(ctx, opts)
			assert.NoError(t, err)
			require.Len(t, patches, 1)
			assert.Equal(t, "Patch Request Patch", patches[0].Description)

			count, err := ProjectOrUserPatchesCount(ctx, opts)
			assert.NoError(t, err)
			assert.Equal(t, 1, count)
		},
		"MultipleRequesters": func(ctx context.Context, t *testing.T) {
			opts := ProjectOrUserPatchesOptions{
				Project:    utility.ToStringPtr("evergreen"),
				Requesters: []string{evergreen.PatchVersionRequester, evergreen.GithubMergeRequester},
				CountLimit: 10000,
			}
			patches, err := ProjectOrUserPatchesPage(ctx, opts)
			assert.NoError(t, err)
			require.Len(t, patches, 2)
			assert.Equal(t, "GH Merge Patch", patches[0].Description)
			assert.Equal(t, "Patch Request Patch", patches[1].Description)

			count, err := ProjectOrUserPatchesCount(ctx, opts)
			assert.NoError(t, err)
			assert.Equal(t, 2, count)
		},
		"NoRequestersList": func(ctx context.Context, t *testing.T) {
			opts := ProjectOrUserPatchesOptions{
				Project:    utility.ToStringPtr("evergreen"),
				CountLimit: 10000,
			}
			patches, err := ProjectOrUserPatchesPage(ctx, opts)
			assert.NoError(t, err)
			require.Len(t, patches, 3)

			count, err := ProjectOrUserPatchesCount(ctx, opts)
			assert.NoError(t, err)
			assert.Equal(t, 3, count)

			opts = ProjectOrUserPatchesOptions{
				Project:    utility.ToStringPtr("evergreen"),
				Requesters: []string{},
				CountLimit: 10000,
			}
			patches, err = ProjectOrUserPatchesPage(ctx, opts)
			assert.NoError(t, err)
			require.Len(t, patches, 3)

			count, err = ProjectOrUserPatchesCount(ctx, opts)
			assert.NoError(t, err)
			assert.Equal(t, 3, count)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			ctx := t.Context()
			assert.NoError(t, db.ClearCollections(Collection))
			ghPRPatch := Patch{
				Id:          bson.NewObjectId(),
				Project:     "evergreen",
				Description: "GH PR Patch",
				GithubPatchData: thirdparty.GithubPatch{
					HeadOwner: "me", // indicates github_pull_request requester
				},
			}
			assert.NoError(t, ghPRPatch.Insert(t.Context()))
			ghMergePatch := Patch{
				Id:          bson.NewObjectId(),
				Project:     "evergreen",
				Description: "GH Merge Patch",
				GithubMergeData: thirdparty.GithubMergeGroup{
					HeadSHA: "head_sha_value", // indicates github_merge_test requester
				},
			}
			assert.NoError(t, ghMergePatch.Insert(t.Context()))

			patchRequestPatch := Patch{
				Id:          bson.NewObjectId(),
				Project:     "evergreen",
				Description: "Patch Request Patch", // patch_request requester
			}
			assert.NoError(t, patchRequestPatch.Insert(t.Context()))
			tCase(ctx, t)
		})
	}
}
func TestProjectOrUserPatchesRequestersMergeQueueTestPR(t *testing.T) {
	require.NoError(t, db.ClearCollections(Collection))
	require.NoError(t, db.EnsureIndex(Collection, mongo.IndexModel{Keys: ProjectCreateTimeIndex}))

	ghPRPatch := Patch{
		Id:          bson.NewObjectId(),
		Project:     "evergreen",
		Description: "GH PR Patch",
		GithubPatchData: thirdparty.GithubPatch{
			HeadOwner:  "me",
			Author:     "octocat",
			HeadBranch: "trunk-merge/pr-42/0d4f0f6a",
		},
	}
	require.NoError(t, ghPRPatch.Insert(t.Context()))
	mergeQueueTestPRPatch := Patch{
		Id:          bson.NewObjectId(),
		Project:     "evergreen",
		Description: "Merge Queue Test PR Patch",
		GithubPatchData: thirdparty.GithubPatch{
			HeadOwner:  "me",
			Author:     "trunk-io[bot]",
			HeadBranch: "trunk-merge/pr-42/0d4f0f6a",
		},
	}
	require.NoError(t, mergeQueueTestPRPatch.Insert(t.Context()))
	require.Equal(t, evergreen.GithubPRRequester, ghPRPatch.GetRequester())
	require.Equal(t, evergreen.GithubMergeRequester, mergeQueueTestPRPatch.GetRequester())

	for requesters, description := range map[string]string{
		// The merge queue requester alone is filtered without the requester expression.
		evergreen.GithubMergeRequester:                                         mergeQueueTestPRPatch.Description,
		evergreen.GithubMergeRequester + "," + evergreen.PatchVersionRequester: mergeQueueTestPRPatch.Description,
		evergreen.GithubPRRequester:                                            ghPRPatch.Description,
	} {
		t.Run(requesters, func(t *testing.T) {
			opts := ProjectOrUserPatchesOptions{
				Project:    utility.ToStringPtr("evergreen"),
				Requesters: strings.Split(requesters, ","),
				CountLimit: 10000,
			}
			patches, err := ProjectOrUserPatchesPage(t.Context(), opts)
			require.NoError(t, err)
			require.Len(t, patches, 1)
			assert.Equal(t, description, patches[0].Description)

			count, err := ProjectOrUserPatchesCount(t.Context(), opts)
			require.NoError(t, err)
			assert.Equal(t, 1, count)
		})
	}
}

func TestProjectOrUserPatchesCombined(t *testing.T) {
	assert.NoError(t, db.ClearCollections(Collection))
	assert.NoError(t, db.EnsureIndex(Collection, mongo.IndexModel{Keys: ProjectCreateTimeIndex}))

	now := time.Now()
	for i := range 10 {
		isCommitQueue := i%2 == 0
		createTime := time.Duration(i) * time.Minute

		patch := Patch{
			Id:          bson.NewObjectId(),
			Project:     "evergreen",
			CreateTime:  now.Add(-createTime),
			Description: fmt.Sprintf("patch %d", i),
		}
		if isCommitQueue {
			patch.Alias = evergreen.CommitQueueAlias
			patch.GithubMergeData.HeadSHA = "head_sha_value"
		}
		assert.NoError(t, patch.Insert(t.Context()))
	}
	opts := ProjectOrUserPatchesOptions{
		Project:    utility.ToStringPtr("evergreen"),
		CountLimit: 10000,
	}
	ctx := context.TODO()
	patches, err := ProjectOrUserPatchesPage(ctx, opts)
	assert.NoError(t, err)
	assert.Len(t, patches, 10)

	count, err := ProjectOrUserPatchesCount(ctx, opts)
	assert.NoError(t, err)
	assert.Equal(t, 10, count)

	// Test pagination
	opts = ProjectOrUserPatchesOptions{
		Project:    utility.ToStringPtr("evergreen"),
		Limit:      5,
		Page:       0,
		CountLimit: 10000,
	}
	patches, err = ProjectOrUserPatchesPage(ctx, opts)
	assert.NoError(t, err)
	assert.Len(t, patches, 5)
	assert.Equal(t, "patch 0", patches[0].Description)

	count, err = ProjectOrUserPatchesCount(ctx, opts)
	assert.NoError(t, err)
	assert.Equal(t, 10, count)

	opts = ProjectOrUserPatchesOptions{
		Project:    utility.ToStringPtr("evergreen"),
		Limit:      5,
		Page:       1,
		CountLimit: 10000,
	}
	patches, err = ProjectOrUserPatchesPage(ctx, opts)
	assert.NoError(t, err)
	assert.Len(t, patches, 5)
	assert.Equal(t, "patch 5", patches[0].Description)

	count, err = ProjectOrUserPatchesCount(ctx, opts)
	assert.NoError(t, err)
	assert.Equal(t, 10, count)

	opts = ProjectOrUserPatchesOptions{
		Project:    utility.ToStringPtr("evergreen"),
		Requesters: []string{evergreen.GithubMergeRequester},
		CountLimit: 10000,
	}
	patches, err = ProjectOrUserPatchesPage(ctx, opts)
	assert.NoError(t, err)
	assert.Len(t, patches, 5)
	for _, patch := range patches {
		assert.True(t, evergreen.IsGithubMergeQueueRequester(patch.GetRequester()))
	}

	count, err = ProjectOrUserPatchesCount(ctx, opts)
	assert.NoError(t, err)
	assert.Equal(t, 5, count)
}

func TestProjectOrUserPatchesPermittedProjects(t *testing.T) {
	assert.NoError(t, db.ClearCollections(Collection))

	now := time.Now()
	patches := []Patch{
		{Id: bson.NewObjectId(), Project: "allowed", Author: "me", CreateTime: now},
		{Id: bson.NewObjectId(), Project: "restricted", Author: "me", CreateTime: now},
	}
	for _, p := range patches {
		assert.NoError(t, p.Insert(t.Context()))
	}

	for tName, tCase := range map[string]func(ctx context.Context, t *testing.T){
		"NilPermittedProjectsAppliesNoFilter": func(ctx context.Context, t *testing.T) {
			opts := ProjectOrUserPatchesOptions{
				Author:     utility.ToStringPtr("me"),
				CountLimit: 10000,
			}
			found, err := ProjectOrUserPatchesPage(ctx, opts)
			assert.NoError(t, err)
			assert.Len(t, found, 2)

			count, err := ProjectOrUserPatchesCount(ctx, opts)
			assert.NoError(t, err)
			assert.Equal(t, 2, count)
		},
		"PopulatedPermittedProjectsFiltersToThoseProjects": func(ctx context.Context, t *testing.T) {
			opts := ProjectOrUserPatchesOptions{
				Author:            utility.ToStringPtr("me"),
				PermittedProjects: []string{"allowed"},
				CountLimit:        10000,
			}
			found, err := ProjectOrUserPatchesPage(ctx, opts)
			assert.NoError(t, err)
			require.Len(t, found, 1)
			assert.Equal(t, "allowed", found[0].Project)

			count, err := ProjectOrUserPatchesCount(ctx, opts)
			assert.NoError(t, err)
			assert.Equal(t, 1, count)
		},
		"EmptyPermittedProjectsMatchesNothing": func(ctx context.Context, t *testing.T) {
			opts := ProjectOrUserPatchesOptions{
				Author:            utility.ToStringPtr("me"),
				PermittedProjects: []string{},
				CountLimit:        10000,
			}
			found, err := ProjectOrUserPatchesPage(ctx, opts)
			assert.NoError(t, err)
			assert.Len(t, found, 0)

			count, err := ProjectOrUserPatchesCount(ctx, opts)
			assert.NoError(t, err)
			assert.Equal(t, 0, count)
		},
		"ProjectAndPermittedProjectsAreANDed": func(ctx context.Context, t *testing.T) {
			opts := ProjectOrUserPatchesOptions{
				Project:           utility.ToStringPtr("restricted"),
				PermittedProjects: []string{"allowed", "restricted"},
				CountLimit:        10000,
			}
			found, err := ProjectOrUserPatchesPage(ctx, opts)
			assert.NoError(t, err)
			require.Len(t, found, 1)
			assert.Equal(t, "restricted", found[0].Project)

			count, err := ProjectOrUserPatchesCount(ctx, opts)
			assert.NoError(t, err)
			assert.Equal(t, 1, count)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			tCase(t.Context(), t)
		})
	}
}

func TestProjectOrUserPatchesResults(t *testing.T) {
	assert.NoError(t, db.ClearCollections(Collection))
	assert.NoError(t, db.EnsureIndex(Collection, mongo.IndexModel{Keys: ProjectCreateTimeIndex}))

	now := time.Now()
	for i := range 10 {
		isCommitQueue := i%2 == 0
		createTime := time.Duration(i) * time.Minute

		patch := Patch{
			Id:          bson.NewObjectId(),
			Project:     "evergreen",
			CreateTime:  now.Add(-createTime),
			Description: fmt.Sprintf("patch %d", i),
		}
		if isCommitQueue {
			patch.Alias = evergreen.CommitQueueAlias
			patch.GithubMergeData.HeadSHA = "head_sha_value"
		}
		assert.NoError(t, patch.Insert(t.Context()))
	}

	ctx := context.TODO()

	t.Run("ReturnsAllPatches", func(t *testing.T) {
		opts := ProjectOrUserPatchesOptions{
			Project: utility.ToStringPtr("evergreen"),
		}
		patches, err := ProjectOrUserPatchesPage(ctx, opts)
		assert.NoError(t, err)
		assert.Len(t, patches, 10)
	})

	t.Run("Pagination", func(t *testing.T) {
		opts := ProjectOrUserPatchesOptions{
			Project: utility.ToStringPtr("evergreen"),
			Limit:   5,
			Page:    0,
		}
		patches, err := ProjectOrUserPatchesPage(ctx, opts)
		assert.NoError(t, err)
		assert.Len(t, patches, 5)
		assert.Equal(t, "patch 0", patches[0].Description)

		opts.Page = 1
		patches, err = ProjectOrUserPatchesPage(ctx, opts)
		assert.NoError(t, err)
		assert.Len(t, patches, 5)
		assert.Equal(t, "patch 5", patches[0].Description)
	})

	t.Run("FiltersMergeQueuePatches", func(t *testing.T) {
		opts := ProjectOrUserPatchesOptions{
			Project:    utility.ToStringPtr("evergreen"),
			Requesters: []string{evergreen.GithubMergeRequester},
		}
		patches, err := ProjectOrUserPatchesPage(ctx, opts)
		assert.NoError(t, err)
		assert.Len(t, patches, 5)
		for _, patch := range patches {
			assert.True(t, evergreen.IsGithubMergeQueueRequester(patch.GetRequester()))
		}
	})

	t.Run("ExcludesPatchDiff", func(t *testing.T) {
		// Insert a patch with large diff data
		patchWithDiff := Patch{
			Id:          bson.NewObjectId(),
			Project:     "evergreen",
			CreateTime:  now,
			Description: "patch with diff",
			Patches: []ModulePatch{
				{
					PatchSet: PatchSet{
						Patch: "large diff content here",
					},
				},
			},
		}
		assert.NoError(t, patchWithDiff.Insert(t.Context()))

		opts := ProjectOrUserPatchesOptions{
			Project:   utility.ToStringPtr("evergreen"),
			PatchName: "patch with diff",
		}
		patches, err := ProjectOrUserPatchesPage(ctx, opts)
		assert.NoError(t, err)
		require.Len(t, patches, 1)
		// Verify that the diff data was excluded
		assert.Empty(t, patches[0].Patches[0].PatchSet.Patch)
	})
}

func TestProjectOrUserPatchesCount(t *testing.T) {
	assert.NoError(t, db.ClearCollections(Collection))
	assert.NoError(t, db.EnsureIndex(Collection, mongo.IndexModel{Keys: ProjectCreateTimeIndex}))

	now := time.Now()
	for i := range 10 {
		isCommitQueue := i%2 == 0
		createTime := time.Duration(i) * time.Minute

		patch := Patch{
			Id:          bson.NewObjectId(),
			Project:     "evergreen",
			CreateTime:  now.Add(-createTime),
			Description: fmt.Sprintf("patch %d", i),
		}
		if isCommitQueue {
			patch.Alias = evergreen.CommitQueueAlias
			patch.GithubMergeData.HeadSHA = "head_sha_value"
		}
		assert.NoError(t, patch.Insert(t.Context()))
	}

	ctx := context.TODO()

	t.Run("CountsAllPatches", func(t *testing.T) {
		opts := ProjectOrUserPatchesOptions{
			Project:    utility.ToStringPtr("evergreen"),
			CountLimit: 10000,
		}
		count, err := ProjectOrUserPatchesCount(ctx, opts)
		assert.NoError(t, err)
		assert.Equal(t, 10, count)
	})

	t.Run("CountsMergeQueuePatches", func(t *testing.T) {
		opts := ProjectOrUserPatchesOptions{
			Project:    utility.ToStringPtr("evergreen"),
			Requesters: []string{evergreen.GithubMergeRequester},
			CountLimit: 10000,
		}
		count, err := ProjectOrUserPatchesCount(ctx, opts)
		assert.NoError(t, err)
		assert.Equal(t, 5, count)
	})

	t.Run("CountsWithPatchNameFilter", func(t *testing.T) {
		opts := ProjectOrUserPatchesOptions{
			Project:    utility.ToStringPtr("evergreen"),
			PatchName:  "patch 5",
			CountLimit: 10000,
		}
		count, err := ProjectOrUserPatchesCount(ctx, opts)
		assert.NoError(t, err)
		assert.Equal(t, 1, count)
	})

	t.Run("ReturnsZeroForNoMatches", func(t *testing.T) {
		opts := ProjectOrUserPatchesOptions{
			Project:    utility.ToStringPtr("nonexistent"),
			PatchName:  "nonexistent patch",
			CountLimit: 10000,
		}
		count, err := ProjectOrUserPatchesCount(ctx, opts)
		assert.NoError(t, err)
		assert.Equal(t, 0, count)
	})

	t.Run("ReturnsMaxInt32WhenHittingLimit", func(t *testing.T) {
		opts := ProjectOrUserPatchesOptions{
			Project:    utility.ToStringPtr("evergreen"),
			CountLimit: 5, // Set limit lower than actual count
		}
		count, err := ProjectOrUserPatchesCount(ctx, opts)
		assert.NoError(t, err)
		assert.Equal(t, math.MaxInt32, count)
	})
}

func TestGetFinalizedChildPatchIdsForPatch(t *testing.T) {
	childPatch := Patch{
		Id:      bson.NewObjectId(),
		Version: "myVersion",
	}
	childPatch2 := Patch{
		Id: bson.NewObjectId(), // not yet finalized
	}

	p := Patch{
		Id: bson.NewObjectId(),
		Triggers: TriggerInfo{
			ChildPatches: []string{childPatch.Id.Hex(), childPatch2.Id.Hex()},
		},
	}

	assert.NoError(t, db.InsertMany(t.Context(), Collection, p, childPatch, childPatch2))
	childPatchIds, err := GetFinalizedChildPatchIdsForPatch(t.Context(), p.Id.Hex())
	assert.NoError(t, err)
	require.Len(t, childPatchIds, 1)
	assert.Equal(t, childPatchIds[0], childPatch.Id.Hex())
}

func TestLatestGithubPRPatch(t *testing.T) {
	assert.NoError(t, db.ClearCollections(Collection))
	patch1 := Patch{
		Id:         bson.NewObjectId(),
		CreateTime: time.Now().Add(-time.Hour),
		GithubPatchData: thirdparty.GithubPatch{
			BaseOwner: "parks",
			BaseRepo:  "rec",
			PRNumber:  12,
		},
	}
	patch2 := Patch{
		Id:         bson.NewObjectId(),
		CreateTime: time.Now(),
		GithubPatchData: thirdparty.GithubPatch{
			BaseOwner: "parks",
			BaseRepo:  "rec",
			PRNumber:  12,
		},
	}
	cqPatch := Patch{
		Id:         bson.NewObjectId(),
		CreateTime: time.Now().Add(time.Hour),
		Alias:      evergreen.CommitQueueAlias,
		GithubPatchData: thirdparty.GithubPatch{
			BaseOwner: "parks",
			BaseRepo:  "rec",
			PRNumber:  12,
		},
	}
	wrongPRPatch := Patch{
		Id:         bson.NewObjectId(),
		CreateTime: time.Now(),
		GithubPatchData: thirdparty.GithubPatch{
			BaseOwner: "parks",
			BaseRepo:  "rec",
			PRNumber:  14,
		},
	}

	assert.NoError(t, db.InsertMany(t.Context(), Collection, patch1, patch2, cqPatch, wrongPRPatch))
	p, err := FindLatestGithubPRPatch(t.Context(), "parks", "rec", 12)
	assert.NoError(t, err)
	require.NotNil(t, p)
	assert.Equal(t, p.Id.Hex(), patch2.Id.Hex())
}

func TestConsolidatePatchesForUser(t *testing.T) {
	assert.NoError(t, db.ClearCollections(Collection, user.Collection))
	p1 := Patch{
		Id:          bson.NewObjectId(),
		Author:      "me",
		PatchNumber: 6,
	}
	p2 := Patch{
		Id:          bson.NewObjectId(),
		Author:      "me",
		PatchNumber: 7,
	}
	pNew := Patch{
		Id:          bson.NewObjectId(),
		Author:      "new_me",
		PatchNumber: 1,
	}
	pNewAlso := Patch{
		Id:          bson.NewObjectId(),
		Author:      "new_me",
		PatchNumber: 2,
	}
	assert.NoError(t, db.InsertMany(t.Context(), Collection, p1, p2, pNew, pNewAlso))

	newUsr := &user.DBUser{
		Id:          "new_me",
		PatchNumber: 7,
	}
	assert.NoError(t, db.Insert(t.Context(), user.Collection, newUsr))
	assert.NoError(t, ConsolidatePatchesForUser(t.Context(), "me", newUsr))

	patchFromDB, err := FindOneId(t.Context(), p1.Id.Hex())
	assert.NoError(t, err)
	require.NotNil(t, patchFromDB)
	assert.Equal(t, "new_me", patchFromDB.Author)
	assert.Equal(t, p1.PatchNumber, patchFromDB.PatchNumber)

	patchFromDB, err = FindOneId(t.Context(), p2.Id.Hex())
	assert.NoError(t, err)
	require.NotNil(t, patchFromDB)
	assert.Equal(t, "new_me", patchFromDB.Author)
	assert.Equal(t, p2.PatchNumber, patchFromDB.PatchNumber)

	patchFromDB, err = FindOneId(t.Context(), pNew.Id.Hex())
	assert.NoError(t, err)
	require.NotNil(t, patchFromDB)
	assert.Equal(t, "new_me", patchFromDB.Author)
	assert.Equal(t, 8, patchFromDB.PatchNumber)

	patchFromDB, err = FindOneId(t.Context(), pNewAlso.Id.Hex())
	assert.NoError(t, err)
	require.NotNil(t, patchFromDB)
	assert.Equal(t, "new_me", patchFromDB.Author)
	assert.Equal(t, 9, patchFromDB.PatchNumber)

	usr, err := user.FindOneById(t.Context(), "new_me")
	assert.NoError(t, err)
	require.NotNil(t, usr)
	assert.Equal(t, 9, usr.PatchNumber)
}

func TestMarkMergeQueuePatchesRemovedFromQueue(t *testing.T) {
	assert.NoError(t, db.ClearCollections(Collection, "versions"))

	originalTime := time.Now().Add(-time.Hour).UTC().Round(time.Millisecond)

	// Create test versions for version status checks
	version1 := bson.NewObjectId().Hex() // succeeded version
	version2 := bson.NewObjectId().Hex() // failed version
	version3 := bson.NewObjectId().Hex() // running version

	assert.NoError(t, db.Insert(t.Context(), "versions", bson.M{
		"_id":         version1,
		"status":      evergreen.VersionSucceeded,
		"finish_time": time.Now(),
	}))
	assert.NoError(t, db.Insert(t.Context(), "versions", bson.M{
		"_id":         version2,
		"status":      evergreen.VersionFailed,
		"finish_time": time.Now(),
	}))
	assert.NoError(t, db.Insert(t.Context(), "versions", bson.M{
		"_id":         version3,
		"status":      evergreen.VersionStarted,
		"finish_time": time.Time{},
	}))

	finishedTime := time.Now()

	patches := []Patch{
		{
			//GitRefNotFound + invalidated
			Id: bson.NewObjectId(),
			GithubMergeData: thirdparty.GithubMergeGroup{
				Org:            "mongodb",
				Repo:           "mongo",
				HeadSHA:        "abc123",
				GitRefNotFound: true,
			},
			Version:    version2,
			Status:     evergreen.VersionFailed,
			FinishTime: finishedTime,
		},
		{
			// Version succeeded + invalidated
			Id: bson.NewObjectId(),
			GithubMergeData: thirdparty.GithubMergeGroup{
				Org:     "mongodb",
				Repo:    "mongo",
				HeadSHA: "abc123",
			},
			Version:    version1,
			Status:     evergreen.VersionSucceeded,
			FinishTime: finishedTime,
		},
		{
			// Version failed + invalidated (no git error)
			Id: bson.NewObjectId(),
			GithubMergeData: thirdparty.GithubMergeGroup{
				Org:     "mongodb",
				Repo:    "mongo",
				HeadSHA: "abc123",
			},
			Version:    version2,
			Status:     evergreen.VersionFailed,
			FinishTime: finishedTime,
		},
		{
			// Version failed but removed before finish (invalidated while running)
			Id: bson.NewObjectId(),
			GithubMergeData: thirdparty.GithubMergeGroup{
				Org:     "mongodb",
				Repo:    "mongo",
				HeadSHA: "abc123",
			},
			Version:    version2,
			Status:     evergreen.VersionFailed,
			FinishTime: time.Now().Add(time.Hour), // Finish time is in the future relative to removal time
		},
		{
			// No version yet + invalidated
			Id: bson.NewObjectId(),
			GithubMergeData: thirdparty.GithubMergeGroup{
				Org:     "mongodb",
				Repo:    "mongo",
				HeadSHA: "abc123",
			},
		},
		{
			// Running version + invalidated
			Id: bson.NewObjectId(),
			GithubMergeData: thirdparty.GithubMergeGroup{
				Org:     "mongodb",
				Repo:    "mongo",
				HeadSHA: "abc123",
			},
			Version: version3,
			Status:  evergreen.VersionStarted,
		},
		{
			Id: bson.NewObjectId(),
			GithubMergeData: thirdparty.GithubMergeGroup{
				Org:                "mongodb",
				Repo:               "mongo",
				HeadSHA:            "abc123",
				RemovedFromQueueAt: originalTime,
				RemovalReason:      "original reason",
			},
		},
		{
			Id: bson.NewObjectId(),
			GithubMergeData: thirdparty.GithubMergeGroup{
				Org:     "other-org",
				Repo:    "mongo",
				HeadSHA: "abc123",
			},
		},
	}
	for _, p := range patches {
		assert.NoError(t, db.Insert(t.Context(), Collection, p))
	}

	updatedPatches, err := MarkMergeQueuePatchesRemovedFromQueue(t.Context(), "mongodb", "mongo", "abc123", thirdparty.MergeQueueReasonInvalidated)
	assert.NoError(t, err)
	assert.Len(t, updatedPatches, 6)

	// GitRefNotFound + invalidated
	p, err := FindOneId(t.Context(), patches[0].Id.Hex())
	assert.NoError(t, err)
	require.NotNil(t, p)
	assert.False(t, p.GithubMergeData.RemovedFromQueueAt.IsZero())
	assert.Equal(t, thirdparty.MergeQueueReasonInvalidated, p.GithubMergeData.RemovalReason)
	assert.True(t, p.GithubMergeData.InvalidatedByUpstream)

	// Version succeeded + invalidated
	p, err = FindOneId(t.Context(), patches[1].Id.Hex())
	assert.NoError(t, err)
	require.NotNil(t, p)
	assert.True(t, p.GithubMergeData.InvalidatedByUpstream)

	// Version failed + invalidated
	p, err = FindOneId(t.Context(), patches[2].Id.Hex())
	assert.NoError(t, err)
	require.NotNil(t, p)
	assert.False(t, p.GithubMergeData.InvalidatedByUpstream)

	// Version failed but removed before finish (invalidated while running)
	p, err = FindOneId(t.Context(), patches[3].Id.Hex())
	assert.NoError(t, err)
	require.NotNil(t, p)
	assert.True(t, p.GithubMergeData.InvalidatedByUpstream)

	// No version yet + invalidated
	p, err = FindOneId(t.Context(), patches[4].Id.Hex())
	assert.NoError(t, err)
	require.NotNil(t, p)
	assert.True(t, p.GithubMergeData.InvalidatedByUpstream)

	// Running version + invalidated
	p, err = FindOneId(t.Context(), patches[5].Id.Hex())
	assert.NoError(t, err)
	require.NotNil(t, p)
	assert.True(t, p.GithubMergeData.InvalidatedByUpstream)

	// Already removed patch should not be updated
	p, err = FindOneId(t.Context(), patches[6].Id.Hex())
	assert.NoError(t, err)
	require.NotNil(t, p)
	assert.Equal(t, originalTime, p.GithubMergeData.RemovedFromQueueAt.UTC())
	assert.Equal(t, "original reason", p.GithubMergeData.RemovalReason)

	// Different org patch should not be updated
	p, err = FindOneId(t.Context(), patches[7].Id.Hex())
	assert.NoError(t, err)
	require.NotNil(t, p)
	assert.True(t, p.GithubMergeData.RemovedFromQueueAt.IsZero())

	updatedPatches, err = MarkMergeQueuePatchesRemovedFromQueue(t.Context(), "mongodb", "mongo", "different-sha", "reason")
	assert.NoError(t, err)
	assert.Len(t, updatedPatches, 0)

	_, err = MarkMergeQueuePatchesRemovedFromQueue(t.Context(), "mongodb", "mongo", "", "reason")
	assert.Error(t, err)

	_, err = MarkMergeQueuePatchesRemovedFromQueue(t.Context(), "mongodb", "mongo", "abc123", "")
	assert.Error(t, err)
}

func TestSetMergeQueueMetricsEmitStatusPersistsStatus(t *testing.T) {
	t.Cleanup(func() { require.NoError(t, db.ClearCollections(Collection)) })

	p := Patch{Id: bson.NewObjectId()}
	require.NoError(t, db.Insert(t.Context(), Collection, p))

	require.NoError(t, SetMergeQueueMetricsEmitStatus(t.Context(), p.Id, MergeQueueMetricsEmitStatusSuccess))

	updated, err := FindOneId(t.Context(), p.Id.Hex())
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, MergeQueueMetricsEmitStatusSuccess, updated.MergeQueueMetricsEmitStatus)
}

func TestClaimMergeQueueMetricsEmitSucceedsWhenStatusUnset(t *testing.T) {
	t.Cleanup(func() { require.NoError(t, db.ClearCollections(Collection)) })

	p := Patch{Id: bson.NewObjectId()}
	require.NoError(t, db.Insert(t.Context(), Collection, p))

	claimed, err := ClaimMergeQueueMetricsEmit(t.Context(), p.Id)
	require.NoError(t, err)
	assert.True(t, claimed)

	updated, err := FindOneId(t.Context(), p.Id.Hex())
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, MergeQueueMetricsEmitStatusSuccess, updated.MergeQueueMetricsEmitStatus)
}

func TestClaimMergeQueueMetricsEmitFailsWhenAlreadySuccess(t *testing.T) {
	t.Cleanup(func() { require.NoError(t, db.ClearCollections(Collection)) })

	p := Patch{
		Id:                          bson.NewObjectId(),
		MergeQueueMetricsEmitStatus: MergeQueueMetricsEmitStatusSuccess,
	}
	require.NoError(t, db.Insert(t.Context(), Collection, p))

	claimed, err := ClaimMergeQueueMetricsEmit(t.Context(), p.Id)
	require.NoError(t, err)
	assert.False(t, claimed)
}

func TestClaimMergeQueueMetricsEmitFailsWhenAlreadyFailed(t *testing.T) {
	t.Cleanup(func() { require.NoError(t, db.ClearCollections(Collection)) })

	p := Patch{
		Id:                          bson.NewObjectId(),
		MergeQueueMetricsEmitStatus: MergeQueueMetricsEmitStatusFailed,
	}
	require.NoError(t, db.Insert(t.Context(), Collection, p))

	claimed, err := ClaimMergeQueueMetricsEmit(t.Context(), p.Id)
	require.NoError(t, err)
	assert.False(t, claimed)
}

func TestFindFinalizedMergeQueuePatchesMissingCompletionMetricsExcludesNonEligiblePatches(t *testing.T) {
	t.Cleanup(func() { require.NoError(t, db.ClearCollections(Collection)) })

	projectID := "my-project"
	now := time.Now()

	eligible := Patch{
		Id:         bson.NewObjectId(),
		Project:    projectID,
		Alias:      evergreen.CommitQueueAlias,
		Status:     evergreen.VersionSucceeded,
		CreateTime: now,
		FinishTime: now,
	}
	stillRunning := Patch{
		Id:         bson.NewObjectId(),
		Project:    projectID,
		Alias:      evergreen.CommitQueueAlias,
		Status:     evergreen.VersionStarted,
		CreateTime: now,
	}
	webhookReceived := Patch{
		Id:         bson.NewObjectId(),
		Project:    projectID,
		Alias:      evergreen.CommitQueueAlias,
		Status:     evergreen.VersionSucceeded,
		CreateTime: now,
		FinishTime: now,
		GithubMergeData: thirdparty.GithubMergeGroup{
			RemovedFromQueueAt: now.Add(-5 * time.Minute),
		},
	}
	alreadyEmitted := Patch{
		Id:                          bson.NewObjectId(),
		Project:                     projectID,
		Alias:                       evergreen.CommitQueueAlias,
		Status:                      evergreen.VersionSucceeded,
		CreateTime:                  now,
		FinishTime:                  now,
		MergeQueueMetricsEmitStatus: MergeQueueMetricsEmitStatusSuccess,
	}
	failedEmit := Patch{
		Id:                          bson.NewObjectId(),
		Project:                     projectID,
		Alias:                       evergreen.CommitQueueAlias,
		Status:                      evergreen.VersionSucceeded,
		CreateTime:                  now,
		FinishTime:                  now,
		MergeQueueMetricsEmitStatus: MergeQueueMetricsEmitStatusFailed,
	}
	require.NoError(t, db.InsertMany(t.Context(), Collection, eligible, stillRunning, webhookReceived, alreadyEmitted, failedEmit))

	patches, err := FindFinalizedMergeQueuePatchesMissingCompletionMetrics(t.Context(), projectID)
	require.NoError(t, err)
	require.Len(t, patches, 2)
	patchIDs := []bson.ObjectId{patches[0].Id, patches[1].Id}
	assert.Contains(t, patchIDs, eligible.Id)
	assert.Contains(t, patchIDs, failedEmit.Id)
}

func TestFindDuplicateMergeQueuePatchID(t *testing.T) {
	newMergeQueuePatch := func(headSHA string) Patch {
		return Patch{
			Id:              bson.NewObjectId(),
			Project:         "my-project",
			Alias:           evergreen.CommitQueueAlias,
			Version:         "version-id",
			Status:          evergreen.VersionSucceeded,
			CreateTime:      time.Now().Add(-time.Hour),
			GithubMergeData: thirdparty.GithubMergeGroup{Org: "10gen", Repo: "mongo", HeadSHA: headSHA},
		}
	}

	for tName, tCase := range map[string]struct {
		modify     func(p *Patch)
		excludeOwn bool
		headSHA    string
		expectDup  bool
	}{
		"FinalizedPatchWithSameHeadSHAShouldBeFound": {
			expectDup: true,
		},
		"DifferentHeadSHAShouldNotBeFound": {
			headSHA: "other-head-sha",
		},
		"ExcludedPatchIDShouldNotBeFound": {
			excludeOwn: true,
		},
		"DifferentProjectShouldNotBeFound": {
			modify: func(p *Patch) { p.Project = "other-project" },
		},
		"NonMergeQueueAliasShouldNotBeFound": {
			modify: func(p *Patch) { p.Alias = evergreen.GithubPRAlias },
		},
		"PatchOlderThanOneDayShouldNotBeFound": {
			modify: func(p *Patch) { p.CreateTime = time.Now().Add(-25 * time.Hour) },
		},
		"OldUnfinalizedPatchShouldNotBeFound": {
			modify: func(p *Patch) {
				p.Version = ""
				p.Status = evergreen.VersionCreated
				p.CreateTime = time.Now().Add(-time.Hour)
			},
		},
		"RecentUnfinalizedPatchShouldBeFound": {
			modify: func(p *Patch) {
				p.Version = ""
				p.Status = evergreen.VersionCreated
				p.CreateTime = time.Now().Add(-time.Minute)
			},
			expectDup: true,
		},
	} {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(Collection))
			t.Cleanup(func() { require.NoError(t, db.ClearCollections(Collection)) })

			p := newMergeQueuePatch("head-sha")
			if tCase.modify != nil {
				tCase.modify(&p)
			}
			require.NoError(t, db.Insert(t.Context(), Collection, p))

			headSHA := "head-sha"
			if tCase.headSHA != "" {
				headSHA = tCase.headSHA
			}
			var excludeID bson.ObjectId
			if tCase.excludeOwn {
				excludeID = p.Id
			}
			existingID, err := FindDuplicateMergeQueuePatchID(t.Context(), "my-project", "10gen", "mongo", headSHA, excludeID, 10*time.Minute)
			require.NoError(t, err)
			if tCase.expectDup {
				assert.Equal(t, p.Id.Hex(), existingID)
			} else {
				assert.Empty(t, existingID)
			}
		})
	}
}

func TestResolveMergeQueueStatsWindow(t *testing.T) {
	end := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)

	t.Run("ExplicitRangeIsUsed", func(t *testing.T) {
		start := end.Add(-12 * time.Hour)
		resolvedStart, resolvedEnd, err := ResolveMergeQueueStatsWindow(&start, &end)
		require.NoError(t, err)
		assert.True(t, start.Equal(resolvedStart))
		assert.True(t, end.Equal(resolvedEnd))
	})

	t.Run("MissingStartDefaultsToOneDayBeforeEnd", func(t *testing.T) {
		resolvedStart, resolvedEnd, err := ResolveMergeQueueStatsWindow(nil, &end)
		require.NoError(t, err)
		assert.True(t, end.Add(-24*time.Hour).Equal(resolvedStart))
		assert.True(t, end.Equal(resolvedEnd))
	})

	t.Run("MissingStartAndEndDefaultsToLastDay", func(t *testing.T) {
		before := time.Now()
		resolvedStart, resolvedEnd, err := ResolveMergeQueueStatsWindow(nil, nil)
		after := time.Now()
		require.NoError(t, err)
		assert.False(t, resolvedEnd.Before(before))
		assert.False(t, resolvedEnd.After(after))
		assert.True(t, resolvedEnd.Add(-24*time.Hour).Equal(resolvedStart))
	})

	t.Run("MaxRangeIsAllowed", func(t *testing.T) {
		start := end.Add(-MaxMergeQueueStatsWindow)
		_, _, err := ResolveMergeQueueStatsWindow(&start, &end)
		assert.NoError(t, err)
	})

	t.Run("StartAfterEndShouldError", func(t *testing.T) {
		start := end.Add(time.Hour)
		_, _, err := ResolveMergeQueueStatsWindow(&start, &end)
		assert.Error(t, err)
	})

	t.Run("StartEqualToEndShouldError", func(t *testing.T) {
		_, _, err := ResolveMergeQueueStatsWindow(&end, &end)
		assert.Error(t, err)
	})

	t.Run("RangeLongerThanMaxShouldError", func(t *testing.T) {
		start := end.Add(-MaxMergeQueueStatsWindow - time.Millisecond)
		_, _, err := ResolveMergeQueueStatsWindow(&start, &end)
		assert.Error(t, err)
	})
}

func TestGetMergeQueueStats(t *testing.T) {
	require.NoError(t, db.ClearCollections(Collection))
	t.Cleanup(func() { require.NoError(t, db.ClearCollections(Collection)) })

	end := time.Now().Round(time.Millisecond)
	start := end.Add(-24 * time.Hour)
	newMergeQueuePatch := func(status string, modify func(p *Patch)) Patch {
		p := Patch{
			Id:         bson.NewObjectId(),
			Project:    "my-project",
			Alias:      evergreen.CommitQueueAlias,
			Status:     status,
			CreateTime: end.Add(-time.Hour),
		}
		if modify != nil {
			modify(&p)
		}
		return p
	}
	invalidatedByUpstream := func(p *Patch) { p.GithubMergeData.InvalidatedByUpstream = true }
	merged := func(p *Patch) { p.GithubMergeData.RemovalReason = thirdparty.MergeQueueReasonMerged }

	for _, p := range []Patch{
		newMergeQueuePatch(evergreen.VersionSucceeded, nil),
		newMergeQueuePatch(evergreen.VersionFailed, merged),
		newMergeQueuePatch(evergreen.VersionStarted, merged),
		newMergeQueuePatch(evergreen.VersionSucceeded, invalidatedByUpstream),
		newMergeQueuePatch(evergreen.VersionFailed, func(p *Patch) { p.CreateTime = start }),
		newMergeQueuePatch(evergreen.VersionFailed, invalidatedByUpstream),
		newMergeQueuePatch(evergreen.VersionCreated, invalidatedByUpstream),
		newMergeQueuePatch(evergreen.VersionStarted, nil),
		newMergeQueuePatch(evergreen.VersionFailed, func(p *Patch) { p.Project = "other-project" }),
		newMergeQueuePatch(evergreen.VersionFailed, func(p *Patch) { p.Alias = evergreen.GithubPRAlias }),
		newMergeQueuePatch(evergreen.VersionFailed, func(p *Patch) { p.CreateTime = start.Add(-time.Minute) }),
		newMergeQueuePatch(evergreen.VersionFailed, func(p *Patch) { p.CreateTime = end }),
	} {
		require.NoError(t, db.Insert(t.Context(), Collection, p))
	}

	t.Run("CountsMergeQueuePatchesInWindow", func(t *testing.T) {
		stats, err := GetMergeQueueStats(t.Context(), "my-project", start, end, 1)
		require.NoError(t, err)
		require.Len(t, stats, 1)
		assert.True(t, start.Equal(stats[0].StartTime))
		assert.True(t, end.Equal(stats[0].EndTime))
		assert.Equal(t, MergeQueueStats{Succeeded: 3, Failed: 1, InvalidatedByUpstream: 3}, stats[0].MergeQueueStats)
	})

	t.Run("NoPatchesReturnsZeroCounts", func(t *testing.T) {
		stats, err := GetMergeQueueStats(t.Context(), "nonexistent", start, end, 1)
		require.NoError(t, err)
		require.Len(t, stats, 1)
		assert.Zero(t, stats[0].MergeQueueStats)
	})

	t.Run("StartNotBeforeEndShouldError", func(t *testing.T) {
		_, err := GetMergeQueueStats(t.Context(), "my-project", end, end, 1)
		assert.Error(t, err)
	})

	t.Run("ZeroPeriodsShouldError", func(t *testing.T) {
		_, err := GetMergeQueueStats(t.Context(), "my-project", start, end, 0)
		assert.Error(t, err)
	})
}

func TestGetMergeQueueStatsSplitsIntoPeriods(t *testing.T) {
	require.NoError(t, db.ClearCollections(Collection))
	t.Cleanup(func() { require.NoError(t, db.ClearCollections(Collection)) })

	end := time.Now().Round(time.Millisecond)
	const day = 24 * time.Hour
	newMergeQueuePatch := func(status string, createTime time.Time, invalidated bool) Patch {
		p := Patch{
			Id:         bson.NewObjectId(),
			Project:    "my-project",
			Alias:      evergreen.CommitQueueAlias,
			Status:     status,
			CreateTime: createTime,
		}
		p.GithubMergeData.InvalidatedByUpstream = invalidated
		return p
	}
	for _, p := range []Patch{
		newMergeQueuePatch(evergreen.VersionSucceeded, end.Add(-time.Hour), false),
		newMergeQueuePatch(evergreen.VersionSucceeded, end.Add(-day+time.Millisecond), false),
		newMergeQueuePatch(evergreen.VersionFailed, end.Add(-day), false),
		newMergeQueuePatch(evergreen.VersionFailed, end.Add(-3*day+time.Hour), true),
		newMergeQueuePatch(evergreen.VersionFailed, end.Add(-3*day-time.Hour), false),
		newMergeQueuePatch(evergreen.VersionSucceeded, end, false),
	} {
		require.NoError(t, db.Insert(t.Context(), Collection, p))
	}

	dailyStats, err := GetMergeQueueStats(t.Context(), "my-project", end.Add(-3*day), end, 3)
	require.NoError(t, err)
	require.Len(t, dailyStats, 3)

	expected := []MergeQueueStats{
		{InvalidatedByUpstream: 1},
		{},
		{Succeeded: 2, Failed: 1},
	}
	for i, dayStats := range dailyStats {
		assert.True(t, end.Add(time.Duration(i-3)*day).Equal(dayStats.StartTime), "period %d start", i)
		assert.True(t, end.Add(time.Duration(i-2)*day).Equal(dayStats.EndTime), "period %d end", i)
		assert.Equal(t, expected[i], dayStats.MergeQueueStats, "period %d", i)
	}
}

func TestGetCachedDailyMergeQueueStats(t *testing.T) {
	require.NoError(t, db.ClearCollections(Collection))
	clearCache := func() {
		mergeQueueStatsCache.Delete(t.Context(), "my-project-1")
		mergeQueueStatsCache.Delete(t.Context(), "my-project-7")
	}
	clearCache()
	t.Cleanup(func() {
		require.NoError(t, db.ClearCollections(Collection))
		clearCache()
	})

	insertSucceededPatch := func() {
		require.NoError(t, db.Insert(t.Context(), Collection, Patch{
			Id:         bson.NewObjectId(),
			Project:    "my-project",
			Alias:      evergreen.CommitQueueAlias,
			Status:     evergreen.VersionSucceeded,
			CreateTime: time.Now().Add(-time.Hour),
		}))
	}
	lastDaySucceeded := func(stats []*MergeQueueStatsPeriod) int {
		require.NotEmpty(t, stats)
		return stats[len(stats)-1].Succeeded
	}

	insertSucceededPatch()
	first, err := GetCachedDailyMergeQueueStats(t.Context(), "my-project", 1)
	require.NoError(t, err)
	require.Len(t, first, 1)
	assert.Equal(t, 1, lastDaySucceeded(first))

	insertSucceededPatch()

	t.Run("ReturnsCachedStats", func(t *testing.T) {
		stats, err := GetCachedDailyMergeQueueStats(t.Context(), "my-project", 1)
		require.NoError(t, err)
		assert.Equal(t, first, stats)
	})

	t.Run("CachesEachNumberOfDaysSeparately", func(t *testing.T) {
		stats, err := GetCachedDailyMergeQueueStats(t.Context(), "my-project", 7)
		require.NoError(t, err)
		require.Len(t, stats, 7)
		assert.Equal(t, 2, lastDaySucceeded(stats))
	})

	t.Run("RecomputesAfterCacheCleared", func(t *testing.T) {
		clearCache()
		stats, err := GetCachedDailyMergeQueueStats(t.Context(), "my-project", 1)
		require.NoError(t, err)
		assert.Equal(t, 2, lastDaySucceeded(stats))
	})
}
