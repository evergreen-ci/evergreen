package route

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/cloud"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/host"
	"github.com/evergreen-ci/evergreen/model/manifest"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/gimlet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	sourceCacheTaskID    = "source_cache_task"
	sourceCacheHostID    = "source_cache_host"
	sourceCacheProjectID = "source_cache_project"
	// sourceCachePRHeadHash is a plausible PR head the plan can key a restore key on.
	sourceCachePRHeadHash = "55ca6286e3e4f4fba5d0448333fa99fc5a404a73"
	// sourceCacheMainlineVersionID mirrors a mainline version id: {project}_{revision}.
	sourceCacheMainlineVersionID = "evg_0b229da6b6304a3f8e5c9d1f"
)

func sourceCacheTestSettings() *evergreen.Settings {
	return &evergreen.Settings{
		Buckets: evergreen.BucketsConfig{
			SourceCacheBucket: evergreen.BucketConfig{Name: "source-cache", RoleARN: "role_arn"},
		},
	}
}

func newSourceCacheCredentialsRequest(t *testing.T) *http.Request {
	request, err := http.NewRequest(http.MethodPost, "/task/"+sourceCacheTaskID+"/source_cache/credentials", strings.NewReader(`{}`))
	require.NoError(t, err)
	request = gimlet.SetURLVars(request, map[string]string{"task_id": sourceCacheTaskID})
	request.Header.Set(evergreen.HostHeader, sourceCacheHostID)
	return request
}

func setupSourceCacheCredentialsHandler(t *testing.T, settings *evergreen.Settings) *sourceCacheCredentials {
	require.NoError(t, db.ClearCollections(task.Collection, model.ProjectRefCollection, host.Collection, patch.Collection))

	env := &mock.Environment{}
	require.NoError(t, env.Configure(t.Context()))

	h := host.Host{Id: sourceCacheHostID, Status: evergreen.HostRunning, RunningTask: sourceCacheTaskID}
	require.NoError(t, h.Insert(t.Context()))

	handler, ok := makeSourceCacheCredentials(settings, cloud.GetSTSManager(true)).(*sourceCacheCredentials)
	require.True(t, ok)
	return handler
}

// insertSourceCacheTask inserts a task and its project ref. An empty owner or repo
// leaves them unset on the project ref.
func insertSourceCacheTask(t *testing.T, requester, versionID, revision, owner, repo string) {
	tsk := task.Task{Id: sourceCacheTaskID, Project: sourceCacheProjectID, Requester: requester, Version: versionID, Revision: revision}
	require.NoError(t, tsk.Insert(t.Context()))
	pRef := model.ProjectRef{Id: sourceCacheProjectID, Owner: owner, Repo: repo}
	require.NoError(t, pRef.Insert(t.Context()))
}

func TestSourceCacheCredentialsParse(t *testing.T) {
	handler := &sourceCacheCredentials{}
	require.NoError(t, handler.Parse(t.Context(), newSourceCacheCredentialsRequest(t)))
	assert.Equal(t, sourceCacheTaskID, handler.taskID)
	assert.Equal(t, sourceCacheHostID, handler.hostID)
}

func TestSourceCacheCredentialsRun(t *testing.T) {
	for tName, tCase := range map[string]struct {
		mutateSettings  func(*evergreen.Settings)
		insertTask      bool
		requester       string
		versionID       string
		revision        string
		insertPatchDoc  func(t *testing.T, versionID string)
		owner, repo     string
		noFlag          bool
		expectedStatus  int
		wantRestoreKeys [][2]string
	}{
		"UnknownTaskIsNotFound": {
			expectedStatus: http.StatusNotFound,
		},
		"ProjectIsRefusedWhenFleetFlagDisabled": {
			insertTask: true, owner: "some-org", repo: "some-repo",
			noFlag:         true,
			expectedStatus: http.StatusConflict,
		},
		"OptedOutProjectIsRefusedEvenWithFlag": {
			insertTask: true, revision: "abc123", owner: "some-org", repo: "some-repo",
			mutateSettings: func(s *evergreen.Settings) {
				s.Buckets.SourceCacheOptOutProjects = []string{sourceCacheProjectID}
			},
			expectedStatus: http.StatusConflict,
		},
		"OptedOutProjectIsRefusedWithoutFlag": {
			insertTask: true, revision: "abc123", owner: "some-org", repo: "some-repo",
			mutateSettings: func(s *evergreen.Settings) {
				s.Buckets.SourceCacheOptOutProjects = []string{sourceCacheProjectID}
			},
			noFlag:         true,
			expectedStatus: http.StatusConflict,
		},
		"BucketWithNoRoleIsRefused": {
			mutateSettings: func(s *evergreen.Settings) { s.Buckets.SourceCacheBucket.RoleARN = "" },
			insertTask:     true, owner: "some-org", repo: "some-repo",
			expectedStatus: http.StatusConflict,
		},
		// With no prefix to scope to, unscoped credentials must not be handed out.
		"ProjectWithNoOwnerAndRepoIsRefused": {
			insertTask:     true,
			expectedStatus: http.StatusConflict,
		},
		// An owner or repo that could widen the IAM resource pattern or escape the
		// repo prefix must not be used to build the policy.
		"ProjectWithATraversalOwnerIsRefused": {
			insertTask: true, owner: "..", repo: "some-repo",
			expectedStatus: http.StatusConflict,
		},
		"ProjectWithAWildcardRepoIsRefused": {
			insertTask: true, owner: "some-org", repo: "*",
			expectedStatus: http.StatusConflict,
		},
		"ProjectWithASeparatorOwnerIsRefused": {
			insertTask: true, owner: "some/org", repo: "some-repo",
			expectedStatus: http.StatusConflict,
		},
		"MainlineTaskGetsARestorePlan": {
			insertTask: true, revision: "abc123", owner: "some-org", repo: "some-repo",
			expectedStatus:  http.StatusOK,
			wantRestoreKeys: [][2]string{{"base", "abc123"}},
		},
		"PullRequestTaskGetsARestorePlan": {
			insertTask: true, requester: evergreen.GithubPRRequester, revision: "abc123", owner: "some-org", repo: "some-repo",
			expectedStatus:  http.StatusOK,
			wantRestoreKeys: [][2]string{{"pr", "abc123"}, {"base", "abc123"}},
		},
		// Mainline version ids are {project}_{revision} and must never hit the ObjectId-only patch lookup.
		"MainlineTaskPlansBaseNamespaceKeyedOnRevision": {
			insertTask: true, requester: evergreen.RepotrackerVersionRequester, versionID: sourceCacheMainlineVersionID,
			revision: "abc123", owner: "some-org", repo: "some-repo",
			expectedStatus:  http.StatusOK,
			wantRestoreKeys: [][2]string{{"base", "abc123"}},
		},
		// Merge queue tasks are finalized from patches like PRs, so their version id is the patch's ObjectId.
		"MergeQueueTaskResolvesMergeHead": {
			insertTask: true, requester: evergreen.GithubMergeRequester, revision: "abc123", owner: "some-org", repo: "some-repo",
			expectedStatus: http.StatusOK,
			insertPatchDoc: func(t *testing.T, versionID string) {
				patchDoc := patch.Patch{
					Id:              mgobson.ObjectIdHex(versionID),
					GithubMergeData: thirdparty.GithubMergeGroup{HeadSHA: sourceCachePRHeadHash},
				}
				require.NoError(t, patchDoc.Insert(t.Context()))
			},
			wantRestoreKeys: [][2]string{{"pr", sourceCachePRHeadHash}, {"base", "abc123"}},
		},
		// ObjectId versions must keep resolving the PR head so the requester guards don't break the PR path.
		"PRTaskStillResolvesPatchHead": {
			insertTask: true, requester: evergreen.GithubPRRequester, revision: "abc123", owner: "some-org", repo: "some-repo",
			expectedStatus: http.StatusOK,
			insertPatchDoc: func(t *testing.T, versionID string) {
				patchDoc := patch.Patch{
					Id:              mgobson.ObjectIdHex(versionID),
					GithubPatchData: thirdparty.GithubPatch{PRNumber: 1, HeadOwner: "some-org", HeadHash: sourceCachePRHeadHash},
				}
				require.NoError(t, patchDoc.Insert(t.Context()))
			},
			wantRestoreKeys: [][2]string{{"pr", sourceCachePRHeadHash}, {"base", "abc123"}},
		},
		// A patch with PR data checks out the PR head however it was finalized, so the cache must key on it too.
		"PatchTaskWithPRDataResolvesPatchHead": {
			insertTask: true, requester: evergreen.PatchVersionRequester, revision: "abc123", owner: "some-org", repo: "some-repo",
			expectedStatus: http.StatusOK,
			insertPatchDoc: func(t *testing.T, versionID string) {
				patchDoc := patch.Patch{
					Id:              mgobson.ObjectIdHex(versionID),
					GithubPatchData: thirdparty.GithubPatch{PRNumber: 1, HeadOwner: "some-org", HeadHash: sourceCachePRHeadHash},
				}
				require.NoError(t, patchDoc.Insert(t.Context()))
			},
			wantRestoreKeys: [][2]string{{"cli", sourceCachePRHeadHash}, {"base", "abc123"}},
		},
		// Merge queues like Trunk's finalize with only PR data, so the cache must key on the PR head.
		"MergeQueueTaskWithPRDataResolvesPRHead": {
			insertTask: true, requester: evergreen.GithubMergeRequester, revision: "abc123", owner: "some-org", repo: "some-repo",
			expectedStatus: http.StatusOK,
			insertPatchDoc: func(t *testing.T, versionID string) {
				patchDoc := patch.Patch{
					Id:              mgobson.ObjectIdHex(versionID),
					GithubPatchData: thirdparty.GithubPatch{PRNumber: 1, HeadOwner: "some-org", HeadHash: sourceCachePRHeadHash},
				}
				require.NoError(t, patchDoc.Insert(t.Context()))
			},
			wantRestoreKeys: [][2]string{{"pr", sourceCachePRHeadHash}, {"base", "abc123"}},
		},
		// A plan that can never be built is permanent; the agent must not retry it through backoff.
		"PermanentPlanErrorReturnsConflict": {
			insertTask: true, revision: "", owner: "some-org", repo: "some-repo",
			expectedStatus: http.StatusConflict,
		},
	} {
		t.Run(tName, func(t *testing.T) {
			settings := sourceCacheTestSettings()
			if tCase.mutateSettings != nil {
				tCase.mutateSettings(settings)
			}
			handler := setupSourceCacheCredentialsHandler(t, settings)
			if !tCase.noFlag {
				flags := evergreen.ServiceFlags{SourceCacheAllProjectsEnabled: true}
				require.NoError(t, flags.Set(t.Context()))
				t.Cleanup(func() {
					require.NoError(t, (&evergreen.ServiceFlags{}).Set(context.Background()))
				})
			}
			if tCase.insertTask {
				requester := tCase.requester
				if requester == "" {
					requester = evergreen.RepotrackerVersionRequester
				}
				versionID := tCase.versionID
				if versionID == "" {
					versionID = "5bedc62ee4055d31f0340b1d"
				}
				insertSourceCacheTask(t, requester, versionID, tCase.revision, tCase.owner, tCase.repo)
				if tCase.insertPatchDoc != nil {
					tCase.insertPatchDoc(t, versionID)
				}
			}
			require.NoError(t, handler.Parse(t.Context(), newSourceCacheCredentialsRequest(t)))

			resp := handler.Run(t.Context())
			require.NotNil(t, resp)
			require.Equal(t, tCase.expectedStatus, resp.Status(), resp.Data())
			if tCase.expectedStatus != http.StatusOK {
				return
			}

			creds, ok := resp.Data().(apimodels.SourceCacheCredentialsResponse)
			require.True(t, ok)
			assert.NotEmpty(t, creds.AccessKeyID)
			assert.NotEmpty(t, creds.SessionToken)
			// The fixed external ID lets the role's trust policy reject the generic route.
			assert.Equal(t, evergreen.SourceCacheExternalID, creds.ExternalID)
			require.NotEmpty(t, creds.RestoreKeys)
			assert.Equal(t, creds.RestoreKeys[0], creds.SaveKey)
			assert.True(t, strings.HasPrefix(creds.SaveKey.Key, "source_cache/v1/source_cache_project/some-org/some-repo/"))
			assert.True(t, strings.HasSuffix(creds.SaveKey.Key, ".tgz"))
			for i, want := range tCase.wantRestoreKeys {
				namespace, revision := sourceCachePlanKeyParts(creds.RestoreKeys[i].Key)
				assert.Equal(t, want[0], namespace)
				assert.Equal(t, want[1], revision)
			}
		})
	}
}

// The key's tenant is the project's own identity, not the self-declared owner/repo
// an attacker can copy, so one project cannot read or overwrite another's cache.
func TestSourceCacheKeysAreIsolatedPerProject(t *testing.T) {
	ctx := t.Context()
	settings := sourceCacheTestSettings()
	flags := evergreen.ServiceFlags{SourceCacheAllProjectsEnabled: true}
	require.NoError(t, flags.Set(ctx))
	t.Cleanup(func() {
		require.NoError(t, (&evergreen.ServiceFlags{}).Set(context.Background()))
	})
	handler := setupSourceCacheCredentialsHandler(t, settings)

	getSaveKey := func(t *testing.T, projectID, taskID, versionID string) string {
		tsk := task.Task{Id: taskID, Project: projectID, Requester: evergreen.RepotrackerVersionRequester, Version: versionID, Revision: "abc123"}
		require.NoError(t, tsk.Insert(ctx))
		pRef := model.ProjectRef{Id: projectID, Owner: "some-org", Repo: "some-repo"}
		require.NoError(t, pRef.Insert(ctx))

		request, err := http.NewRequest(http.MethodPost, "/task/"+taskID+"/source_cache/credentials", strings.NewReader(`{}`))
		require.NoError(t, err)
		request = gimlet.SetURLVars(request, map[string]string{"task_id": taskID})
		request.Header.Set(evergreen.HostHeader, sourceCacheHostID)
		require.NoError(t, handler.Parse(ctx, request))
		resp := handler.Run(ctx)
		require.Equal(t, http.StatusOK, resp.Status(), resp.Data())
		creds, ok := resp.Data().(apimodels.SourceCacheCredentialsResponse)
		require.True(t, ok)
		return creds.SaveKey.Key
	}

	first := getSaveKey(t, "first_project", "first_task", "first_5bedc62ee4055d31f0340b1d")
	second := getSaveKey(t, "second_project", "second_task", "second_5bedc62ee4055d31f0340b1d")
	assert.NotEqual(t, first, second)
}

func TestSourceCacheNamespaceForTask(t *testing.T) {
	for tName, tCase := range map[string]struct {
		requester     string
		insertPatch   bool
		wantNamespace string
	}{
		"MainlineCommitGetsTheBaseNamespace": {
			requester:     evergreen.RepotrackerVersionRequester,
			wantNamespace: evergreen.SourceCacheBaseNamespace,
		},
		"PullRequestGetsThePRNamespace": {
			requester:     evergreen.GithubPRRequester,
			wantNamespace: evergreen.SourceCachePRNamespace,
		},
		"MergeQueueGetsThePRNamespace": {
			requester:     evergreen.GithubMergeRequester,
			wantNamespace: evergreen.SourceCachePRNamespace,
		},
		"CLIPatchGetsTheCLINamespace": {
			requester:     evergreen.PatchVersionRequester,
			insertPatch:   true,
			wantNamespace: evergreen.SourceCacheCLINamespace,
		},
		"PatchWithNoPatchDocumentGetsTheCLINamespace": {
			requester:     evergreen.PatchVersionRequester,
			wantNamespace: evergreen.SourceCacheCLINamespace,
		},
	} {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(patch.Collection))

			const versionID = "5bedc62ee4055d31f0340b1d"
			if tCase.insertPatch {
				patchDoc := patch.Patch{Id: mgobson.ObjectIdHex(versionID)}
				require.NoError(t, patchDoc.Insert(t.Context()))
			}

			tsk := &task.Task{Id: sourceCacheTaskID, Requester: tCase.requester, Version: versionID}
			assert.Equal(t, tCase.wantNamespace, sourceCacheNamespaceForTask(tsk))
		})
	}
}

func TestValidateSourceCacheRepoComponents(t *testing.T) {
	for tName, tCase := range map[string]struct {
		owner, repo string
		expectError bool
	}{
		"ValidOwnerAndRepo": {
			owner: "some-org", repo: "some-repo",
		},
		"ValidOwnerAndRepoWithUnderlines": {
			owner: "org_name", repo: "repo_name",
		},
		"SingleDotOwnerFails":        {owner: ".", repo: "some-repo", expectError: true},
		"ParentDirOwnerFails":        {owner: "..", repo: "some-repo", expectError: true},
		"ParentDirRepoFails":         {owner: "some-org", repo: "..", expectError: true},
		"SlashInOwnerFails":          {owner: "some/org", repo: "some-repo", expectError: true},
		"IAMWildcardInRepoFails":     {owner: "some-org", repo: "some*", expectError: true},
		"IAMSingleCharWildcardFails": {owner: "some-org", repo: "some?", expectError: true},
		"EmptyOwnerFails":            {owner: "", repo: "some-repo", expectError: true},
		"NonASCIIRepoFails":          {owner: "some-org", repo: "répo", expectError: true},
	} {
		t.Run(tName, func(t *testing.T) {
			err := validateSourceCacheRepoComponents(tCase.owner, tCase.repo)
			if tCase.expectError {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestSourceCacheSessionPolicy(t *testing.T) {
	restoreKeys := []apimodels.SourceCacheRestoreKey{
		{Revision: "pr-head", Key: "source_cache/v1/some-org/some-repo/pr/pr-head/k1.tgz"},
		{Revision: "abc123", Key: "source_cache/v1/some-org/some-repo/base/abc123/k2.tgz"},
	}
	policy, err := sourceCacheSessionPolicy("source-cache", restoreKeys, restoreKeys[0])
	require.NoError(t, err)

	// Reads are the exact restore keys and writes are the exact save key, so a
	// session cannot touch any other artifact.
	assert.JSONEq(t, `{
		"Version": "2012-10-17",
		"Statement": [
			{
				"Sid": "SourceCacheRead",
				"Effect": "Allow",
				"Action": ["s3:GetObject"],
				"Resource": [
					"arn:aws:s3:::source-cache/source_cache/v1/some-org/some-repo/pr/pr-head/k1.tgz",
					"arn:aws:s3:::source-cache/source_cache/v1/some-org/some-repo/base/abc123/k2.tgz"
				]
			},
			{
				"Sid": "SourceCacheWrite",
				"Effect": "Allow",
				"Action": ["s3:PutObject", "s3:AbortMultipartUpload"],
				"Resource": ["arn:aws:s3:::source-cache/source_cache/v1/some-org/some-repo/pr/pr-head/k1.tgz"]
			}
		]
	}`, policy)
}

// sourceCachePlanKeyParts returns the namespace and revision the key's object sits under.
func sourceCachePlanKeyParts(key string) (namespace, revision string) {
	// source_cache/v1/<tenant>/<owner>/<repo>/<namespace>/<revision>/<hash>.tgz
	parts := strings.Split(key, "/")
	return parts[5], parts[6]
}

func TestSourceCachePlan(t *testing.T) {
	for tName, tCase := range map[string]struct {
		requester    string
		head         string
		insertPatch  bool
		want         [][2]string
		tagTriggered bool
	}{
		"MainlineRestoresTheBaseArtifact": {
			requester: evergreen.RepotrackerVersionRequester,
			want:      [][2]string{{"base", "abc123"}},
		},
		"GitTagBuildIsMarkedTagTriggered": {
			requester:    evergreen.GitTagRequester,
			want:         [][2]string{{"base", "abc123"}},
			tagTriggered: true,
		},
		"PullRequestRestoresThePRHeadThenTheBaseArtifact": {
			requester: evergreen.GithubPRRequester,
			head:      "55ca6286e3e4f4fba5d0448333fa99fc5a404a73",
			want:      [][2]string{{"pr", "55ca6286e3e4f4fba5d0448333fa99fc5a404a73"}, {"base", "abc123"}},
		},
		"CLIPatchRestoresTheCLIArtifactThenTheBaseArtifact": {
			requester:   evergreen.PatchVersionRequester,
			insertPatch: true,
			want:        [][2]string{{"cli", "abc123"}, {"base", "abc123"}},
		},
	} {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(task.Collection, model.ProjectRefCollection, patch.Collection))
			const versionID = "5bedc62ee4055d31f0340b1d"
			if tCase.insertPatch {
				patchDoc := patch.Patch{Id: mgobson.ObjectIdHex(versionID)}
				require.NoError(t, patchDoc.Insert(t.Context()))
			}
			if tCase.head != "" {
				patchDoc := patch.Patch{
					Id:              mgobson.ObjectIdHex(versionID),
					GithubPatchData: thirdparty.GithubPatch{PRNumber: 1, HeadOwner: "some-org", HeadHash: tCase.head},
				}
				require.NoError(t, patchDoc.Insert(t.Context()))
			}
			tsk := &task.Task{Id: sourceCacheTaskID, Requester: tCase.requester, Version: versionID, Revision: "abc123"}
			pRef := &model.ProjectRef{Id: sourceCacheProjectID, Owner: "some-org", Repo: "some-repo"}

			plan, err := buildSourceCachePlan(t.Context(), tsk, pRef, apimodels.SourceCacheCredentialsRequest{Branch: "main", CloneDepth: 1000})
			require.NoError(t, err)
			require.Len(t, plan.restoreKeys, len(tCase.want))
			for i, want := range tCase.want {
				namespace, revision := sourceCachePlanKeyParts(plan.restoreKeys[i].Key)
				assert.Equal(t, want[0], namespace)
				assert.Equal(t, want[1], revision)
			}
			assert.Equal(t, plan.restoreKeys[0], plan.saveKey)
			// The PR checkout flag is server-derived: only a restore key whose tree
			// is not the tested revision needs a PR checked out over it.
			for _, restoreKey := range plan.restoreKeys {
				assert.Equal(t, restoreKey.Revision != plan.saveKey.Revision, restoreKey.PRCheckout)
				assert.Equal(t, tCase.tagTriggered, restoreKey.TagTriggered)
			}
		})
	}
}

// TestSourceCachePlanStackedPRsKeyOnDistinctHeads verifies that two stacked PRs
// that test different code resolve to different source cache artifacts, so the
// cache can never serve one PR's tree from another PR's saved source.
func TestSourceCachePlanStackedPRsKeyOnDistinctHeads(t *testing.T) {
	require.NoError(t, db.ClearCollections(task.Collection, model.ProjectRefCollection, patch.Collection))

	const baseVersionID = "5bedc62ee4055d31f0340b1d"
	const upstackVersionID = "6b2d0c2c4055d31f0340b1ed"
	const baseHead = sourceCachePRHeadHash
	const upstackHead = "0000aaaa1111bbbb2222cccc3333dddd4444eeee"

	// The base PR and the upstack PR are ordinary PRs; each patch carries its own head.
	basePatch := patch.Patch{
		Id:              mgobson.ObjectIdHex(baseVersionID),
		GithubPatchData: thirdparty.GithubPatch{PRNumber: 1, HeadOwner: "some-org", HeadHash: baseHead},
	}
	require.NoError(t, basePatch.Insert(t.Context()))
	upstackPatch := patch.Patch{
		Id:              mgobson.ObjectIdHex(upstackVersionID),
		GithubPatchData: thirdparty.GithubPatch{PRNumber: 2, HeadOwner: "some-org", HeadHash: upstackHead},
	}
	require.NoError(t, upstackPatch.Insert(t.Context()))

	baseTask := &task.Task{
		Id:        sourceCacheTaskID + "_base",
		Requester: evergreen.GithubPRRequester,
		Version:   baseVersionID,
		Revision:  baseHead,
	}
	upstackTask := &task.Task{
		Id:        sourceCacheTaskID + "_up",
		Requester: evergreen.GithubPRRequester,
		Version:   upstackVersionID,
		Revision:  upstackHead,
	}
	pRef := &model.ProjectRef{
		Id:    sourceCacheProjectID,
		Owner: "some-org",
		Repo:  "some-repo",
	}
	req := apimodels.SourceCacheCredentialsRequest{Branch: "main", CloneDepth: 1000}

	basePlan, err := buildSourceCachePlan(t.Context(), baseTask, pRef, req)
	require.NoError(t, err)
	upstackPlan, err := buildSourceCachePlan(t.Context(), upstackTask, pRef, req)
	require.NoError(t, err)

	// Each PR keys on its own head, so different code resolves to a different object.
	_, upstackRevision := sourceCachePlanKeyParts(upstackPlan.saveKey.Key)
	assert.Equal(t, upstackHead, upstackRevision)
	assert.NotEqual(t, basePlan.saveKey.Key, upstackPlan.saveKey.Key)
}

// TestSourceCachePlanParentCheckoutKeysOnTheParentHead verifies that a task checked
// out from a parent PR keys its artifact on the parent head. Its git.get_project
// checks out the parent's ref and its tree is exactly the parent's tree, so the
// parent head is the content-address for the artifact it would save.
func TestSourceCachePlanParentCheckoutKeysOnTheParentHead(t *testing.T) {
	require.NoError(t, db.ClearCollections(task.Collection, model.ProjectRefCollection, patch.Collection))

	const upstackVersionID = "6b2d0c2c4055d31f0340b1ed"
	const parentHead = sourceCachePRHeadHash
	const upstackHead = "0000aaaa1111bbbb2222cccc3333dddd4444eeee"

	upstackPatch := patch.Patch{
		Id: mgobson.ObjectIdHex(upstackVersionID),
		GitHubParentPRCheckout: &patch.GitHubParentPRCheckout{
			PRNumber:  2,
			HeadHash:  parentHead,
			ForSource: true,
		},
	}
	require.NoError(t, upstackPatch.Insert(t.Context()))

	tsk := &task.Task{
		Id:        sourceCacheTaskID + "_up",
		Requester: evergreen.PatchVersionRequester,
		Version:   upstackVersionID,
		Revision:  upstackHead,
	}
	pRef := &model.ProjectRef{
		Id:    sourceCacheProjectID,
		Owner: "some-org",
		Repo:  "some-repo",
	}

	plan, err := buildSourceCachePlan(t.Context(), tsk, pRef, apimodels.SourceCacheCredentialsRequest{Branch: "main", CloneDepth: 1000})
	require.NoError(t, err)

	// The saved tree is the parent's, so the artifact is keyed on the parent head.
	_, saveRevision := sourceCachePlanKeyParts(plan.saveKey.Key)
	assert.Equal(t, parentHead, saveRevision)
}

const (
	sourceCacheModuleSHA         = "0123456789abcdef0123456789abcdef01234567"
	sourceCacheModuleManifestSHA = "fedcba9876543210fedcba9876543210fedcba98"
)

func insertModuleManifest(t *testing.T, versionID, moduleName, owner, repo, revision string) {
	mfest := manifest.Manifest{
		Id:          versionID,
		ProjectName: sourceCacheProjectID,
		Modules: map[string]*manifest.Module{
			moduleName: {Owner: owner, Repo: repo, Revision: revision},
		},
	}
	require.NoError(t, mfest.Insert(t.Context()))
}

func newModuleSourceCacheCredentialsRequest(t *testing.T, moduleName, revision string) *http.Request {
	body := fmt.Sprintf(`{"module": %q, "revision": %q, "clone_depth": 50}`, moduleName, revision)
	request, err := http.NewRequest(http.MethodPost, "/task/"+sourceCacheTaskID+"/source_cache/credentials", strings.NewReader(body))
	require.NoError(t, err)
	request = gimlet.SetURLVars(request, map[string]string{"task_id": sourceCacheTaskID})
	request.Header.Set(evergreen.HostHeader, sourceCacheHostID)
	return request
}

func TestModuleSourceCacheCredentialsRun(t *testing.T) {
	const versionID = "5bedc62ee4055d31f0340b1d"
	for tName, tCase := range map[string]struct {
		moduleName          string
		requester           string
		requestRevision     string
		manifestOwner       string
		manifestRepo        string
		manifestRevision    string
		expectedStatus      int
		wantNamespace       string
		wantKeyRevision     string
		wantOwnerAndRepo    string
		wantRestoreKeyCount int
		insertPatchDoc      func(t *testing.T, versionID string)
	}{
		"ModuleMatchingTheManifestGetsABaseKeyUnderTheManifestRepo": {
			moduleName: "module1", requestRevision: sourceCacheModuleSHA,
			manifestOwner: "module-org", manifestRepo: "module-repo", manifestRevision: sourceCacheModuleSHA,
			expectedStatus:   http.StatusOK,
			wantNamespace:    "base",
			wantKeyRevision:  sourceCacheModuleSHA,
			wantOwnerAndRepo: "module-org/module-repo",
		},
		"ModuleRevisionDisagreeingWithTheManifestStillKeysOnTheRequester": {
			moduleName: "module1", requestRevision: sourceCacheModuleManifestSHA,
			manifestOwner: "module-org", manifestRepo: "module-repo", manifestRevision: sourceCacheModuleSHA,
			expectedStatus:   http.StatusOK,
			wantNamespace:    "base",
			wantKeyRevision:  sourceCacheModuleManifestSHA,
			wantOwnerAndRepo: "module-org/module-repo",
		},
		"PatchRequesterMatchingTheManifestGetsACLIKeyAndABaseRestoreKey": {
			moduleName: "module1", requester: evergreen.PatchVersionRequester, requestRevision: sourceCacheModuleSHA,
			manifestOwner: "module-org", manifestRepo: "module-repo", manifestRevision: sourceCacheModuleSHA,
			expectedStatus:      http.StatusOK,
			wantNamespace:       "cli",
			wantKeyRevision:     sourceCacheModuleSHA,
			wantOwnerAndRepo:    "module-org/module-repo",
			wantRestoreKeyCount: 2,
			insertPatchDoc: func(t *testing.T, versionID string) {
				patchDoc := patch.Patch{Id: mgobson.ObjectIdHex(versionID)}
				require.NoError(t, patchDoc.Insert(t.Context()))
			},
		},
		"BranchResolvedRevisionIsRefused": {
			moduleName: "module1", requestRevision: "main",
			manifestOwner: "module-org", manifestRepo: "module-repo", manifestRevision: sourceCacheModuleSHA,
			expectedStatus: http.StatusConflict,
		},
		"UppercaseRevisionIsRefused": {
			moduleName: "module1", requestRevision: "0123456789ABCDEF0123456789ABCDEF01234567",
			manifestOwner: "module-org", manifestRepo: "module-repo", manifestRevision: sourceCacheModuleSHA,
			expectedStatus: http.StatusConflict,
		},
		"WikiModuleIsRefused": {
			moduleName: "module1", requestRevision: sourceCacheModuleSHA,
			manifestOwner: "module-org", manifestRepo: "module-repo.wiki", manifestRevision: sourceCacheModuleSHA,
			expectedStatus: http.StatusConflict,
		},
		"ModuleAbsentFromTheManifestIsRefused": {
			moduleName: "not-a-module", requestRevision: sourceCacheModuleSHA,
			manifestOwner: "module-org", manifestRepo: "module-repo", manifestRevision: sourceCacheModuleSHA,
			expectedStatus: http.StatusConflict,
		},
		"ManifestRevisionThatIsNotASHAIsRefused": {
			moduleName: "module1", requestRevision: sourceCacheModuleSHA,
			manifestOwner: "module-org", manifestRepo: "module-repo", manifestRevision: "main",
			expectedStatus: http.StatusConflict,
		},
		"ManifestOwnerThatCannotAppearInAPolicyIsRefused": {
			moduleName: "module1", requestRevision: sourceCacheModuleSHA,
			manifestOwner: "*", manifestRepo: "module-repo", manifestRevision: sourceCacheModuleSHA,
			expectedStatus: http.StatusConflict,
		},
	} {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(task.Collection, model.ProjectRefCollection, host.Collection, manifest.Collection))
			handler := setupSourceCacheCredentialsHandler(t, sourceCacheTestSettings())
			flags := evergreen.ServiceFlags{SourceCacheAllProjectsEnabled: true}
			require.NoError(t, flags.Set(t.Context()))
			t.Cleanup(func() {
				require.NoError(t, (&evergreen.ServiceFlags{}).Set(context.Background()))
			})
			requester := tCase.requester
			if requester == "" {
				requester = evergreen.RepotrackerVersionRequester
			}
			insertSourceCacheTask(t, requester, versionID, "abc123", "some-org", "some-repo")
			insertModuleManifest(t, versionID, "module1", tCase.manifestOwner, tCase.manifestRepo, tCase.manifestRevision)
			if tCase.insertPatchDoc != nil {
				tCase.insertPatchDoc(t, versionID)
			}

			require.NoError(t, handler.Parse(t.Context(), newModuleSourceCacheCredentialsRequest(t, tCase.moduleName, tCase.requestRevision)))
			resp := handler.Run(t.Context())
			require.NotNil(t, resp)
			require.Equal(t, tCase.expectedStatus, resp.Status(), resp.Data())
			if tCase.expectedStatus != http.StatusOK {
				return
			}

			creds, ok := resp.Data().(apimodels.SourceCacheCredentialsResponse)
			require.True(t, ok)
			require.Len(t, creds.RestoreKeys, max(tCase.wantRestoreKeyCount, 1))
			assert.Equal(t, creds.RestoreKeys[0], creds.SaveKey)
			namespace, revision := sourceCachePlanKeyParts(creds.RestoreKeys[0].Key)
			assert.Equal(t, tCase.wantNamespace, namespace)
			assert.Equal(t, tCase.wantKeyRevision, revision)
			assert.True(t, strings.HasPrefix(creds.SaveKey.Key, "source_cache/v1/"+sourceCacheProjectID+"/"+tCase.wantOwnerAndRepo+"/"),
				"the key must be scoped to the task's tenant and the manifest's repo: %s", creds.SaveKey.Key)
		})
	}
}
