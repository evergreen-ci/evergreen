package units

import (
	"cmp"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/cloud/parameterstore/fakeparameter"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/build"
	"github.com/evergreen-ci/evergreen/model/distro"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/manifest"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/amboy/registry"
	"github.com/mongodb/grip/message"
	"github.com/mongodb/grip/send"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

type PatchIntentUnitsSuite struct {
	sender         *send.InternalSender
	env            *mock.Environment
	originalEnv    evergreen.Environment
	originalConfig *evergreen.Settings
	suiteCtx       context.Context
	cancel         context.CancelFunc
	ctx            context.Context

	repo            string
	headRepo        string
	prNumber        int
	user            string
	hash            string
	baseHash        string
	desc            string
	project         string
	variants        []string
	tasks           []string
	githubPatchData thirdparty.GithubPatch

	suite.Suite
}

func TestPatchIntentUnitsSuite(t *testing.T) {
	s := new(PatchIntentUnitsSuite)
	s.suiteCtx, s.cancel = context.WithCancel(context.Background())
	s.suiteCtx = testutil.TestSpan(s.suiteCtx, t)
	suite.Run(t, s)
}

func (s *PatchIntentUnitsSuite) TearDownSuite() {
	s.cancel()
}

func (s *PatchIntentUnitsSuite) TearDownTest() {
	if s.originalEnv != nil {
		evergreen.SetEnvironment(s.originalEnv)
	}
	if s.originalConfig != nil {
		s.NoError(evergreen.UpdateConfig(s.ctx, s.originalConfig))
	}
}

func (s *PatchIntentUnitsSuite) SetupTest() {
	s.sender = send.MakeInternalLogger()
	s.env = &mock.Environment{}

	s.ctx = testutil.TestSpan(s.suiteCtx, s.T())
	s.Require().NoError(s.env.Configure(s.ctx))

	testutil.ConfigureIntegrationTest(s.T(), s.env.Settings())
	s.NotNil(s.env.Settings())

	// This setup has to both:
	// 1. update the admin settings in the DB and
	// 2. set the global environment.
	//
	// Both are necessary because deep down in the logic to set up GitHub merge
	// queue subscriptions, it ignores the job's environment and instead:
	// 1. loads the GitHub app settings directly from the DB to check branch
	//       protection settings (so it's using the DB settings) and
	// 2. calls evergreen.GetEnvironment directly to send a pending status to
	//       GitHub (so it's using the global testing environment).
	s.originalEnv = evergreen.GetEnvironment()
	originalConfig, err := evergreen.GetConfig(s.ctx)
	s.Require().NoError(err)
	s.originalConfig = originalConfig
	evergreen.SetEnvironment(s.env)
	s.NoError(evergreen.UpdateConfig(s.ctx, s.env.Settings()))

	s.NoError(db.ClearCollections(evergreen.ConfigCollection, task.Collection, model.ProjectVarsCollection, fakeparameter.Collection,
		model.ParserProjectCollection, model.VersionCollection, user.Collection, model.ProjectRefCollection,
		model.ProjectAliasCollection, patch.Collection, patch.IntentCollection, event.SubscriptionsCollection, distro.Collection))
	s.NoError(db.ClearGridCollections(patch.GridFSPrefix))

	_, err = evergreen.GetEnvironment().DB().Collection(task.Collection).Indexes().CreateOne(s.ctx, mongo.IndexModel{Keys: task.TaskHistoricalDataIndex})
	s.NoError(err)

	s.NoError((&model.ProjectRef{
		Owner:            "evergreen-ci",
		Repo:             "evergreen",
		Id:               "mci",
		Enabled:          true,
		PatchingDisabled: utility.FalsePtr(),
		Branch:           "main",
		RemotePath:       "self-tests.yml",
		PRTestingEnabled: utility.TruePtr(),
		CommitQueue: model.CommitQueueParams{
			Enabled: utility.TruePtr(),
		},
		PatchTriggerAliases: []patch.PatchTriggerDefinition{
			{
				Alias:          "patch-alias",
				ChildProject:   "childProj",
				TaskSpecifiers: []patch.TaskSpecifier{{PatchAlias: "childProj-patch-alias"}},
			},
		},
	}).Insert(s.ctx))

	s.NoError((&model.ProjectRef{
		Owner:            "evergreen-ci",
		Repo:             "commit-queue-sandbox",
		Id:               "commit-queue-sandbox",
		Enabled:          true,
		PatchingDisabled: utility.FalsePtr(),
		Branch:           "main",
		RemotePath:       "evergreen.yml",
		PRTestingEnabled: utility.TruePtr(),
		CommitQueue: model.CommitQueueParams{
			Enabled: utility.TruePtr(),
		},
		OldestAllowedMergeBase: "536cde7f7b29f7e117371a48a3e59540a44af1ac",
	}).Insert(s.ctx))

	s.NoError((&model.ProjectRef{
		Id:         "childProj",
		Identifier: "childProj",
		Owner:      "evergreen-ci",
		Repo:       "evergreen",
		Branch:     "main",
		Enabled:    true,
		RemotePath: "self-tests.yml",
	}).Insert(s.ctx))

	s.NoError((&user.DBUser{
		Id: evergreen.GithubPatchUser,
	}).Insert(s.ctx))

	s.NoError((&model.ProjectVars{
		Id: "mci",
	}).Insert(s.ctx))

	s.NoError((&model.ProjectAlias{
		ProjectID: "mci",
		Alias:     evergreen.GithubPRAlias,
		Variant:   "ubuntu.*",
		Task:      "dist.*",
	}).Upsert(s.ctx))
	s.NoError((&model.ProjectAlias{
		ProjectID: "mci",
		Alias:     evergreen.GithubPRAlias,
		Variant:   "race.*",
		Task:      "dist.*",
	}).Upsert(s.ctx))
	s.NoError((&model.ProjectAlias{
		ProjectID: "mci",
		Alias:     "doesntexist",
		Variant:   "fake",
		Task:      "fake",
	}).Upsert(s.ctx))
	s.NoError((&model.ProjectAlias{
		ProjectID: "commit-queue-sandbox",
		Alias:     evergreen.CommitQueueAlias,
		Variant:   "^ubuntu2004$",
		Task:      "^bynntask$",
	}).Upsert(s.ctx))

	s.NoError((&distro.Distro{Id: "ubuntu1604-test"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "ubuntu1604-build"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "archlinux-test"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "archlinux-build"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "windows-64-vs2015-small"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "rhel71-power8-test"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "rhel72-zseries-test"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "ubuntu1604-arm64-small"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "rhel62-test"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "rhel70-small"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "rhel62-small"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "linux-64-amzn-test"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "debian81-test"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "debian71-test"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "ubuntu1404-test"}).Insert(s.ctx))
	s.NoError((&distro.Distro{Id: "macos-1012"}).Insert(s.ctx))

	s.repo = "hadjri/evergreen"
	s.headRepo = "tychoish/evergreen"
	s.prNumber = 5290
	s.user = evergreen.GithubPatchUser
	s.hash = "8b9b7ee42ef46d40e391910e3afd00e187a9dae8"
	s.baseHash = "7c38f3f63c05675329518c148d3a176e1da6ec2d"
	s.githubPatchData = thirdparty.GithubPatch{
		PRNumber:   448,
		BaseOwner:  "evergreen-ci",
		BaseRepo:   "evergreen",
		BaseBranch: "main",
		HeadOwner:  "richardsamuels",
		HeadRepo:   "evergreen",
		HeadHash:   "something",
		Author:     "richardsamuels",
	}
	s.desc = "Test!"
	s.project = "mci"
	s.variants = []string{"ubuntu1604", "ubuntu1604-arm64", "ubuntu1604-debug", "race-detector"}
	s.tasks = []string{"dist", "dist-test"}

	s.NoError((&model.Version{
		Identifier: s.project,
		CreateTime: time.Now(),
		Revision:   s.hash,
		Requester:  evergreen.RepotrackerVersionRequester,
	}).Insert(s.ctx))

	factory, err := registry.GetJobFactory(patchIntentJobName)
	s.NoError(err)
	s.NotNil(factory)
	s.NotNil(factory())
	s.Equal(patchIntentJobName, factory().Type().Name)
}

func TestReportGitHubProcessingError(t *testing.T) {
	ctx := testutil.TestSpan(t.Context(), t)
	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))
	require.NoError(t, (&evergreen.UIConfig{Url: "https://example.com"}).Set(ctx))
	require.NoError(t, evergreen.SetServiceFlags(ctx, evergreen.ServiceFlags{}))

	originalEnv := evergreen.GetEnvironment()
	evergreen.SetEnvironment(env)
	t.Cleanup(func() {
		evergreen.SetEnvironment(originalEnv)
	})

	require.NoError(t, db.ClearCollections(patch.IntentCollection, patch.Collection, patch.GitHubIntentInfoCollection))
	intent, err := patch.NewGithubIntent(ctx, "1", "", "", "", "", testutil.NewGithubPR(1, "evergreen-ci/evergreen", "base-hash", "octocat/evergreen", "head-hash", "octocat", "PR title"))
	require.NoError(t, err)
	require.NoError(t, intent.Insert(ctx))

	j, ok := NewGitHubPatchIntentProcessor(env, mgobson.NewObjectId(), intent, "project-id").(*patchIntentProcessor)
	require.True(t, ok)
	j.gitHubError = OtherErrors
	patchDoc := intent.NewPatch()
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	j.reportGitHubProcessingError(cancelledCtx, patchDoc, assert.AnError)

	var found []patch.GitHubIntentInfo
	err = db.FindAllQ(ctx, patch.GitHubIntentInfoCollection, db.Query(nil), &found)
	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Equal(t, "project-id", found[0].ProjectID)
	assert.Equal(t, intent.ID(), found[0].IntentID)
	assert.Equal(t, assert.AnError.Error(), found[0].Message)
	status := j.env.(*mock.Environment).InternalSender
	msg, ok := status.GetMessageSafe()
	require.True(t, ok)
	githubStatus, ok := msg.Message.Raw().(*message.GithubStatus)
	require.True(t, ok)
	assert.Equal(t, "/rest/v2/github/intent-processing-errors/"+found[0].ID, strings.TrimPrefix(githubStatus.URL, "https://example.com"))

	t.Run("MissingProjectSendsStatusWithoutURL", func(t *testing.T) {
		require.NoError(t, db.ClearCollections(patch.GitHubIntentInfoCollection))
		j.ProjectID = ""
		j.reportGitHubProcessingError(ctx, patchDoc, assert.AnError)

		var stored []patch.GitHubIntentInfo
		require.NoError(t, db.FindAllQ(ctx, patch.GitHubIntentInfoCollection, db.Query(nil), &stored))
		assert.Empty(t, stored)
		msg, ok := status.GetMessageSafe()
		require.True(t, ok)
		githubStatus, ok := msg.Message.Raw().(*message.GithubStatus)
		require.True(t, ok)
		assert.Empty(t, githubStatus.URL)
	})
}

const (
	mergeGroupTestProjectID = "mq-project"
	mergeGroupTestOrg       = "evergreen-ci"
	mergeGroupTestRepo      = "commit-queue-sandbox"
	mergeGroupTestHeadSHA   = "d2a90288ad96adca4a7d0122d8d4fd1deb24db11"
)

// setupMergeGroupDedupeTest sets up a merge queue project and returns a mock environment that's also set as the
// global environment, since GitHub statuses are sent through the global environment.
func setupMergeGroupDedupeTest(t *testing.T) *mock.Environment {
	ctx := t.Context()
	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))
	require.NoError(t, (&evergreen.UIConfig{Url: "https://example.com"}).Set(ctx))

	originalEnv := evergreen.GetEnvironment()
	evergreen.SetEnvironment(env)
	collections := []string{model.ProjectRefCollection, patch.Collection, patch.IntentCollection,
		patch.GitHubIntentInfoCollection, event.SubscriptionsCollection, user.Collection}
	require.NoError(t, db.ClearCollections(collections...))
	t.Cleanup(func() {
		evergreen.SetEnvironment(originalEnv)
		assert.NoError(t, db.ClearCollections(collections...))
	})

	require.NoError(t, (&model.ProjectRef{
		Id:          mergeGroupTestProjectID,
		Enabled:     true,
		Owner:       mergeGroupTestOrg,
		Repo:        mergeGroupTestRepo,
		Branch:      "main",
		CommitQueue: model.CommitQueueParams{Enabled: utility.TruePtr()},
	}).Replace(ctx))
	return env
}

func insertMergeGroupTestIntent(t *testing.T, msgID string) patch.Intent {
	headRef := "refs/heads/gh-readonly-queue/main/pr-515-9cd8a2532bcddf58369aa82eb66ba88e2323c056"
	baseSHA := "7a45fe6ea28f5969d885bc913e551b8b3c4f09d1"
	mge := github.MergeGroupEvent{
		MergeGroup: &github.MergeGroup{
			HeadSHA: utility.ToStringPtr(mergeGroupTestHeadSHA),
			HeadRef: &headRef,
			BaseSHA: &baseSHA,
		},
		Org:  &github.Organization{Login: utility.ToStringPtr(mergeGroupTestOrg)},
		Repo: &github.Repository{Name: utility.ToStringPtr(mergeGroupTestRepo)},
	}
	intent, err := patch.NewGithubMergeIntent(t.Context(), msgID, patch.AutomatedCaller, &mge)
	require.NoError(t, err)
	require.NoError(t, intent.Insert(t.Context()))
	return intent
}

func insertMergeGroupTestPatch(t *testing.T, id mgobson.ObjectId) patch.Patch {
	p := patch.Patch{
		Id:         id,
		Project:    mergeGroupTestProjectID,
		Alias:      evergreen.CommitQueueAlias,
		Version:    id.Hex(),
		Status:     evergreen.VersionStarted,
		CreateTime: time.Now(),
		GithubMergeData: thirdparty.GithubMergeGroup{
			Org:     mergeGroupTestOrg,
			Repo:    mergeGroupTestRepo,
			HeadSHA: mergeGroupTestHeadSHA,
		},
	}
	require.NoError(t, p.Insert(t.Context()))
	return p
}

func TestBuildGithubMergeDocWithExistingPatchForSameHeadSHASkipsPatchWithoutGitHubStatus(t *testing.T) {
	ctx := testutil.TestSpan(t.Context(), t)
	env := setupMergeGroupDedupeTest(t)
	existingPatch := insertMergeGroupTestPatch(t, mgobson.NewObjectId())

	intent := insertMergeGroupTestIntent(t, "merge-queue-patch-recovery-duplicate")
	j, ok := NewGitHubPatchIntentProcessor(env, mgobson.NewObjectId(), intent, mergeGroupTestProjectID).(*patchIntentProcessor)
	require.True(t, ok)
	j.Run(ctx)
	require.NoError(t, j.Error())
	assert.Empty(t, j.gitHubError)

	patches, err := patch.Find(ctx, db.Query(bson.M{}))
	require.NoError(t, err)
	require.Len(t, patches, 1)
	assert.Equal(t, existingPatch.Id, patches[0].Id)

	dbIntent, err := patch.FindIntent(ctx, intent.ID(), patch.GithubMergeIntentType)
	require.NoError(t, err)
	require.NotNil(t, dbIntent)
	assert.True(t, dbIntent.IsProcessed())

	var intentInfos []patch.GitHubIntentInfo
	require.NoError(t, db.FindAllQ(ctx, patch.GitHubIntentInfoCollection, db.Query(nil), &intentInfos))
	assert.Empty(t, intentInfos)
	var subscriptions []event.Subscription
	require.NoError(t, db.FindAllQ(ctx, event.SubscriptionsCollection, db.Query(nil), &subscriptions))
	assert.Empty(t, subscriptions)
	assert.False(t, env.InternalSender.HasMessage(), "should not send a GitHub status")
}

func TestBuildGithubMergeDocOnRetryWithOwnPatchAlreadyInsertedDoesNotSkip(t *testing.T) {
	ctx, cancel := context.WithTimeout(testutil.TestSpan(t.Context(), t), 30*time.Second)
	defer cancel()
	env := setupMergeGroupDedupeTest(t)

	intent := insertMergeGroupTestIntent(t, "merge-group-webhook")
	j, ok := NewGitHubPatchIntentProcessor(env, mgobson.NewObjectId(), intent, mergeGroupTestProjectID).(*patchIntentProcessor)
	require.True(t, ok)
	insertMergeGroupTestPatch(t, j.PatchID)

	patchDoc := intent.NewPatch()
	// Getting the changed files calls GitHub, which may fail locally, so only check that the job got past the
	// duplicate check.
	_, _ = j.buildGithubMergeDoc(ctx, patchDoc)
	assert.Equal(t, evergreen.GithubMergeUser, patchDoc.Author)
	assert.Equal(t, mergeGroupTestProjectID, patchDoc.Project)
}

func TestBuildGithubMergeDocTriggerAliasesFromProjectConfig(t *testing.T) {
	for tName, tCase := range map[string]struct {
		versionControlEnabled bool
		expectedAliases       []string
	}{
		"VersionControlEnabledUsesYAMLAliases": {
			versionControlEnabled: true,
			expectedAliases:       []string{"yaml-mq-alias"},
		},
		"VersionControlDisabledIgnoresYAMLAliases": {
			versionControlEnabled: false,
		},
	} {
		t.Run(tName, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(testutil.TestSpan(t.Context(), t), 30*time.Second)
			defer cancel()
			require.NoError(t, db.ClearCollections(model.ProjectConfigCollection))
			t.Cleanup(func() {
				assert.NoError(t, db.ClearCollections(model.ProjectConfigCollection))
			})
			env := setupMergeGroupDedupeTest(t)
			require.NoError(t, (&model.ProjectConfig{
				Id:      "project-config",
				Project: mergeGroupTestProjectID,
				ProjectConfigFields: model.ProjectConfigFields{
					GithubMQTriggerAliases: []string{"yaml-mq-alias"},
				},
			}).Insert(ctx))

			pRef, err := model.FindBranchProjectRef(ctx, mergeGroupTestProjectID)
			require.NoError(t, err)
			require.NotNil(t, pRef)
			pRef.VersionControlEnabled = utility.ToBoolPtr(tCase.versionControlEnabled)
			require.NoError(t, pRef.Replace(ctx))

			intent := insertMergeGroupTestIntent(t, "merge-group-webhook")
			j, ok := NewGitHubPatchIntentProcessor(env, mgobson.NewObjectId(), intent, mergeGroupTestProjectID).(*patchIntentProcessor)
			require.True(t, ok)

			patchDoc := intent.NewPatch()
			_, _ = j.buildGithubMergeDoc(ctx, patchDoc)
			assert.Equal(t, mergeGroupTestProjectID, patchDoc.Project)
			assert.Equal(t, tCase.expectedAliases, patchDoc.Triggers.Aliases)
		})
	}
}

func TestBuildGithubPatchDocTriggerAliasesFromProjectConfig(t *testing.T) {
	const projectID = "pr-project"
	for tName, tCase := range map[string]struct {
		versionControlEnabled bool
		expectedAliases       []string
	}{
		"VersionControlEnabledUsesYAMLAliases": {
			versionControlEnabled: true,
			expectedAliases:       []string{"yaml-pr-alias"},
		},
		"VersionControlDisabledIgnoresYAMLAliases": {
			versionControlEnabled: false,
		},
	} {
		t.Run(tName, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(testutil.TestSpan(t.Context(), t), 30*time.Second)
			defer cancel()
			env := &mock.Environment{}
			require.NoError(t, env.Configure(ctx))
			env.EvergreenSettings.GithubPRCreatorOrg = "evergreen-ci"

			collections := []string{model.ProjectRefCollection, model.ProjectConfigCollection, patch.IntentCollection}
			require.NoError(t, db.ClearCollections(collections...))
			t.Cleanup(func() {
				assert.NoError(t, db.ClearCollections(collections...))
			})
			require.NoError(t, (&model.ProjectConfig{
				Id:      "project-config",
				Project: projectID,
				ProjectConfigFields: model.ProjectConfigFields{
					GithubPRTriggerAliases: []string{"yaml-pr-alias"},
				},
			}).Insert(ctx))
			require.NoError(t, (&model.ProjectRef{
				Id:                    projectID,
				Enabled:               true,
				Owner:                 "evergreen-ci",
				Repo:                  "commit-queue-sandbox",
				Branch:                "main",
				PRTestingEnabled:      utility.TruePtr(),
				VersionControlEnabled: utility.ToBoolPtr(tCase.versionControlEnabled),
			}).Replace(ctx))

			pr := &github.PullRequest{
				Title: utility.ToStringPtr("Test title"),
				Base: &github.PullRequestBranch{
					SHA:  utility.ToStringPtr("ed42b5e51e81724c5258686a0b9d515a99696eac"),
					Repo: &github.Repository{FullName: utility.ToStringPtr("evergreen-ci/commit-queue-sandbox")},
					Ref:  utility.ToStringPtr("main"),
				},
				Head: &github.PullRequestBranch{
					SHA:  utility.ToStringPtr("ed42b5e51e81724c5258686a0b9d515a99696eac"),
					Repo: &github.Repository{FullName: utility.ToStringPtr("evergreen-ci/commit-queue-sandbox")},
					Ref:  utility.ToStringPtr("feature"),
				},
				User: &github.User{
					ID:    github.Int64(1),
					Login: utility.ToStringPtr("octocat"),
				},
				Number: github.Int(1),
			}
			intent, err := patch.NewGithubIntent(ctx, "delivery-id", "", patch.AutomatedCaller, "", "", pr)
			require.NoError(t, err)
			require.NoError(t, intent.Insert(ctx))
			j, ok := NewPatchIntentProcessor(env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
			require.True(t, ok)

			patchDoc := intent.NewPatch()
			_, _ = j.buildGithubPatchDoc(ctx, patchDoc)
			assert.Equal(t, tCase.expectedAliases, patchDoc.Triggers.Aliases)
		})
	}
}

// fetchDiffContent returns the vendored fixture diff, so the suite does not
// depend on GitHub's diff endpoint, whose 503s broke CI.
func (s *PatchIntentUnitsSuite) fetchDiffContent() string {
	body, err := os.ReadFile(filepath.Join("testdata", "cli-patch.diff"))
	s.Require().NoError(err)
	return string(body)
}

func (s *PatchIntentUnitsSuite) TestCantFinalizePatchWithNoTasksAndVariants() {
	body := s.fetchDiffContent()

	intent, err := patch.NewCliIntent(patch.CLIIntentParams{
		User:         s.user,
		Project:      s.project,
		BaseGitHash:  s.hash,
		PatchContent: body,
		Description:  s.desc,
		Finalize:     true,
		Alias:        "doesntexist",
	})
	s.NoError(err)
	s.Require().NotNil(intent)
	s.NoError(intent.Insert(s.ctx))

	testutil.ConfigureIntegrationTest(s.T(), s.env.Settings())
	j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
	j.env = s.env

	patchDoc := intent.NewPatch()
	err = j.finishPatch(s.ctx, patchDoc)
	s.Require().Error(err)
	s.Equal("patch has no build variants or tasks", err.Error())
}

func (s *PatchIntentUnitsSuite) TestBuildCliPatchDocStoresBaseSHAOnBaseDiff() {
	body := s.fetchDiffContent()

	// Resolving a branch or tag base needs GitHub App credentials, so use a
	// full SHA as the base to keep the test hermetic.
	intent, err := patch.NewCliIntent(patch.CLIIntentParams{
		User:         s.user,
		Project:      s.project,
		BaseGitHash:  s.hash,
		PatchContent: body,
		Description:  s.desc,
	})
	s.NoError(err)
	s.Require().NotNil(intent)
	s.NoError(intent.Insert(s.ctx))

	j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
	patchDoc := intent.NewPatch()
	s.Require().Equal(s.hash, patchDoc.Patches[0].Githash)
	s.NoError(j.buildCliPatchDoc(s.ctx, patchDoc))

	s.Equal(s.hash, patchDoc.Githash)
	s.Require().NotEmpty(patchDoc.Patches)
	s.Equal(s.hash, patchDoc.Patches[0].Githash)
}

func (s *PatchIntentUnitsSuite) TestCantFinalizePatchWithBadAlias() {
	body := s.fetchDiffContent()

	intent, err := patch.NewCliIntent(patch.CLIIntentParams{
		User:         s.user,
		Project:      s.project,
		BaseGitHash:  s.hash,
		PatchContent: body,
		Description:  s.desc,
		Finalize:     true,
		Alias:        "typo",
	})
	s.NoError(err)
	s.Require().NotNil(intent)
	s.NoError(intent.Insert(s.ctx))

	testutil.ConfigureIntegrationTest(s.T(), s.env.Settings())
	j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
	j.env = s.env

	patchDoc := intent.NewPatch()
	err = j.finishPatch(s.ctx, patchDoc)
	s.Require().Error(err)
	s.Equal("alias 'typo' could not be found on project 'mci'", err.Error())
}

func (s *PatchIntentUnitsSuite) TestCantFinishCommitQueuePatchWithNoTasksAndVariants() {
	body := s.fetchDiffContent()

	s.NoError(db.ClearCollections(model.ProjectAliasCollection))

	s.NoError((&model.ProjectAlias{
		ProjectID: s.project,
		Alias:     evergreen.CommitQueueAlias,
	}).Upsert(s.ctx))

	intent, err := patch.NewCliIntent(patch.CLIIntentParams{
		User:         s.user,
		Project:      s.project,
		BaseGitHash:  s.hash,
		PatchContent: body,
		Description:  s.desc,
		Alias:        evergreen.CommitQueueAlias,
	})
	s.NoError(err)
	s.Require().NotNil(intent)
	s.NoError(intent.Insert(s.ctx))
	testutil.ConfigureIntegrationTest(s.T(), s.env.Settings())
	j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
	j.env = s.env

	patchDoc := intent.NewPatch()
	err = j.finishPatch(s.ctx, patchDoc)
	s.Require().Error(err)
	s.Equal("patch has no build variants or tasks", err.Error())
}

func (s *PatchIntentUnitsSuite) TestCantFinalizePatchWithDisabledCommitQueue() {
	testutil.ConfigureIntegrationTest(s.T(), s.env.Settings())
	headRef := "refs/heads/gh-readonly-queue/main/pr-515-9cd8a2532bcddf58369aa82eb66ba88e2323c056"
	orgName := "evergreen-ci"
	repoName := "commit-queue-sandbox"
	headSHA := "foo"
	baseSHA := "bar"

	disabledMergeQueueProject := model.ProjectRef{
		Id:      repoName,
		Enabled: true,
		Owner:   orgName,
		Repo:    repoName,
		Branch:  "main",
		CommitQueue: model.CommitQueueParams{
			Enabled: utility.FalsePtr(),
		},
	}
	s.Require().NoError(disabledMergeQueueProject.Replace(s.ctx))

	org := github.Organization{
		Login: &orgName,
	}
	repo := github.Repository{
		Name: &repoName,
	}
	mg := github.MergeGroup{
		HeadSHA: &headSHA,
		HeadRef: &headRef,
		BaseSHA: &baseSHA,
	}
	mge := github.MergeGroupEvent{
		MergeGroup: &mg,
		Org:        &org,
		Repo:       &repo,
	}
	intent, err := patch.NewGithubMergeIntent(s.ctx, "id", "auto", &mge)

	s.NoError(err)
	s.Require().NotNil(intent)
	s.NoError(intent.Insert(s.ctx))

	j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)

	patchDoc := intent.NewPatch()
	err = j.finishPatch(s.ctx, patchDoc)
	s.Error(err)
	s.NotEmpty(j.gitHubError)
	s.Equal(mergeQueueDisabled, j.gitHubError)
}

func (s *PatchIntentUnitsSuite) TestSetToPreviousPatchDefinition() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	patchId := mgobson.NewObjectId().Hex()
	previousPatchDoc := &patch.Patch{
		Id:         patch.NewId(patchId),
		Activated:  true,
		Status:     evergreen.VersionFailed,
		Project:    s.project,
		CreateTime: time.Now(),
		Author:     "me",
		Version:    "v1",
		VariantsTasks: []patch.VariantTasks{
			{
				Variant: "bv1",
				Tasks:   []string{"t1", "t2", "tgt1", "tgt2", "tgt3", "tgt4", "not_activated"},
			},
			{
				Variant:      "bv2",
				DisplayTasks: []patch.DisplayTask{{Name: "dt1", ExecTasks: []string{"et1"}}},
				Tasks:        []string{"et1"},
			},
			{
				Variant:      "bv3",
				DisplayTasks: []patch.DisplayTask{{Name: "dt2", ExecTasks: []string{"et2"}}},
				Tasks:        []string{"et2"},
			},
		},
		Tasks:         []string{"t1", "t2", "tgt1", "tgt2", "tgt3", "tgt4", "dt1", "et1", "dt2", "et2", "not_activated"},
		BuildVariants: []string{"bv1", "bv2", "bv3"},
		RegexTasks:    []string{"1$"},
	}
	s.NoError((previousPatchDoc).Insert(s.ctx))

	reusePatchId := mgobson.NewObjectId().Hex()
	reusePatchDoc := &patch.Patch{
		Id:         patch.NewId(reusePatchId),
		Activated:  true,
		Status:     evergreen.VersionFailed,
		Project:    s.project,
		CreateTime: time.Now().Add(-time.Hour),
		Author:     "me",
		Version:    "diffVersion",
		VariantsTasks: []patch.VariantTasks{
			{
				Variant: "bv1",
				Tasks:   []string{"diffTask1", "diffTask2"},
			},
		},
		Tasks:         []string{"diffTask1", "diffTask2"},
		BuildVariants: []string{"bv1"},
	}
	s.NoError((reusePatchDoc).Insert(s.ctx))

	project := model.Project{Identifier: s.project, BuildVariants: model.BuildVariants{
		{
			Name: "bv1",
			Tasks: []model.BuildVariantTaskUnit{
				{Name: "t1", Variant: "bv1"},
				{Name: "t2", Variant: "bv1"},
				{Name: "tg", Variant: "bv1", IsGroup: true},
				{Name: "tg2", Variant: "bv1", IsGroup: true},
				{Name: "diffTask1", Variant: "bv1"},
				{Name: "diffTask2", Variant: "bv1"},
			},
		},
		{
			Name:         "bv2",
			DisplayTasks: []patch.DisplayTask{{Name: "dt1", ExecTasks: []string{"et1"}}},
			Tasks: []model.BuildVariantTaskUnit{
				{Name: "et1", Variant: "bv2"},
			},
		},
		{
			Name:         "bv3",
			DisplayTasks: []patch.DisplayTask{{Name: "dt2", ExecTasks: []string{"et2"}}},
		},
	},
		TaskGroups: []model.TaskGroup{
			{
				Name:     "tg",
				Tasks:    []string{"tgt1", "tgt2"},
				MaxHosts: 1,
			},
			{
				Name:  "tg2",
				Tasks: []string{"tgt3", "tgt4"},
			},
		},
	}
	for testName, testCase := range map[string]func(*patchIntentProcessor, *patch.Patch){
		"previous/reuse": func(j *patchIntentProcessor, currentPatchDoc *patch.Patch) {
			err := j.setToPreviousPatchDefinition(ctx, currentPatchDoc, &project, "", false)
			s.NoError(err)
			sort.Strings(previousPatchDoc.Tasks)
			sort.Strings(previousPatchDoc.BuildVariants)
			sort.Strings(currentPatchDoc.Tasks)
			sort.Strings(currentPatchDoc.BuildVariants)

			s.Equal(previousPatchDoc.BuildVariants, currentPatchDoc.BuildVariants)
			s.Equal([]string{"et1", "t1", "t2", "tgt1", "tgt2", "tgt4"}, currentPatchDoc.Tasks)

		},
		"previous/reuse failed": func(j *patchIntentProcessor, currentPatchDoc *patch.Patch) {
			err := j.setToPreviousPatchDefinition(ctx, currentPatchDoc, &project, "", true)
			s.NoError(err)
			sort.Strings(previousPatchDoc.BuildVariants)
			sort.Strings(currentPatchDoc.BuildVariants)
			s.Equal(previousPatchDoc.BuildVariants, currentPatchDoc.BuildVariants)
			sort.Strings(currentPatchDoc.Tasks)
			s.Equal([]string{"et1", "t1", "tgt1", "tgt2", "tgt4"}, currentPatchDoc.Tasks)
		},
		"specific patch/reuse": func(j *patchIntentProcessor, currentPatchDoc *patch.Patch) {
			err := j.setToPreviousPatchDefinition(ctx, currentPatchDoc, &project, reusePatchId, false)
			s.NoError(err)

			s.Equal(currentPatchDoc.BuildVariants, reusePatchDoc.BuildVariants)
			s.Equal([]string{"diffTask1", "diffTask2"}, currentPatchDoc.Tasks)

		},
		"specific patch/reuse failed": func(j *patchIntentProcessor, currentPatchDoc *patch.Patch) {
			err := j.setToPreviousPatchDefinition(ctx, currentPatchDoc, &project, reusePatchId, true)
			s.NoError(err)
			s.Equal(currentPatchDoc.BuildVariants, reusePatchDoc.BuildVariants)
			s.Equal([]string{"diffTask1"}, currentPatchDoc.Tasks)
		},
		"MainlineVersionIDBuildsPerVariantMapping": func(j *patchIntentProcessor, currentPatchDoc *patch.Patch) {
			err := j.setToPreviousPatchDefinition(ctx, currentPatchDoc, &project, "v1", false)
			s.NoError(err)

			s.Equal([]string{"bv1", "bv2"}, currentPatchDoc.BuildVariants)
			s.Equal([]string{"et1", "t1", "t2", "tgt1", "tgt2", "tgt4"}, currentPatchDoc.Tasks)
			s.Require().Len(currentPatchDoc.VariantsTasks, 2)
			s.Equal(patch.VariantTasks{Variant: "bv1", Tasks: []string{"t1", "t2", "tgt1", "tgt2", "tgt4"}}, currentPatchDoc.VariantsTasks[0])
			s.Equal(patch.VariantTasks{Variant: "bv2", Tasks: []string{"et1"}}, currentPatchDoc.VariantsTasks[1])
		},
		"MainlineVersionIDWithFailedOnlyErrors": func(j *patchIntentProcessor, currentPatchDoc *patch.Patch) {
			err := j.setToPreviousPatchDefinition(ctx, currentPatchDoc, &project, "v1", true)
			s.Require().Error(err)
			s.Contains(err.Error(), "not supported")
		},
		"MainlineVersionIDWithNoActivatedTasksErrors": func(j *patchIntentProcessor, currentPatchDoc *patch.Patch) {
			err := j.setToPreviousPatchDefinition(ctx, currentPatchDoc, &project, "nonexistent_version", false)
			s.Require().Error(err)
			s.Contains(err.Error(), "no activated tasks found")
		},
	} {
		s.NoError(db.ClearCollections(task.Collection))
		t1 := task.Task{
			Id:           "t1",
			DisplayName:  "t1",
			Version:      "v1",
			BuildVariant: "bv1",
			Status:       evergreen.TaskFailed,
			Activated:    true,
		}
		t2 := task.Task{
			Id:           "t2",
			DisplayName:  "t2",
			Version:      "v1",
			BuildVariant: "bv1",
			Status:       evergreen.TaskSucceeded,
			Activated:    true,
		}
		tgt1 := task.Task{
			Id:                "tgt1",
			DisplayName:       "tgt1",
			Version:           "v1",
			BuildVariant:      "bv1",
			TaskGroup:         "tg",
			TaskGroupMaxHosts: 1,
			Status:            evergreen.TaskSucceeded,
			Activated:         true,
		}
		tgt2 := task.Task{
			Id:                "tgt2",
			DisplayName:       "tgt2",
			Version:           "v1",
			BuildVariant:      "bv1",
			TaskGroup:         "tg",
			TaskGroupMaxHosts: 1,
			Status:            evergreen.TaskFailed,
			Activated:         true,
		}
		tgt3 := task.Task{
			Id:           "tgt3",
			DisplayName:  "tgt3",
			Version:      "v1",
			BuildVariant: "bv1",
			TaskGroup:    "tg2",
			Status:       evergreen.TaskSucceeded,
			Activated:    false,
		}
		tgt4 := task.Task{
			Id:           "tgt4",
			DisplayName:  "tgt4",
			Version:      "v1",
			BuildVariant: "bv1",
			TaskGroup:    "tg2",
			Status:       evergreen.TaskFailed,
			Activated:    true,
		}
		notActivated := task.Task{
			Id:           "not_activated",
			DisplayName:  "not_activated",
			Version:      "v1",
			BuildVariant: "bv1",
			Status:       evergreen.TaskInactive,
			Activated:    false,
		}
		dt1 := task.Task{
			Id:             "dt1",
			DisplayName:    "dt1",
			Version:        "v1",
			BuildVariant:   "bv2",
			DisplayOnly:    true,
			ExecutionTasks: []string{"et1"},
			Status:         evergreen.TaskFailed,
			Activated:      true,
		}
		et1 := task.Task{
			Id:            "et1",
			DisplayName:   "et1",
			Version:       "v1",
			BuildVariant:  "bv2",
			DisplayTaskId: utility.ToStringPtr("dt1"),
			Status:        evergreen.TaskFailed,
			Activated:     true,
		}
		dt2 := task.Task{
			Id:             "dt2",
			DisplayName:    "dt2",
			Version:        "v1",
			BuildVariant:   "bv3",
			DisplayOnly:    true,
			ExecutionTasks: []string{"et2"},
			Status:         evergreen.TaskSucceeded,
			Activated:      true,
		}
		et2 := task.Task{
			Id:            "et2",
			DisplayName:   "et2",
			Version:       "v1",
			BuildVariant:  "bv3",
			DisplayTaskId: utility.ToStringPtr("dt2"),
			Status:        evergreen.TaskSucceeded,
			Activated:     false,
		}
		diffTask1 := task.Task{
			Id:           "diffTask1",
			DisplayName:  "diffTask1",
			Version:      "diffVersion",
			BuildVariant: "bv1",
			Status:       evergreen.TaskFailed,
			Activated:    true,
		}
		diffTask2 := task.Task{
			Id:           "diffTask2",
			DisplayName:  "diffTask2",
			Version:      "diffVersion",
			BuildVariant: "bv1",
			Status:       evergreen.TaskSucceeded,
			Activated:    true,
		}
		s.NoError(db.InsertMany(s.ctx, task.Collection, t1, t2, tgt1, tgt2, tgt3, tgt4,
			dt1, et1, dt2, et2, notActivated, diffTask1, diffTask2))

		intent, err := patch.NewCliIntent(patch.CLIIntentParams{
			User:             "me",
			Project:          s.project,
			BaseGitHash:      s.hash,
			Description:      s.desc,
			RepeatDefinition: true,
		})
		s.NoError(err)
		j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
		j.user = &user.DBUser{Id: "me"}

		currentPatchDoc := intent.NewPatch()
		s.Run(testName, func() {
			testCase(j, currentPatchDoc)
		})
	}
}

func (s *PatchIntentUnitsSuite) TestBuildTasksAndVariantsWithRepeatFailed() {
	patchId := "aaaaaaaaaaff001122334455"

	s.Run("SchedulesFailedTaskAndDependencies", func() {
		s.NoError(db.ClearCollections(task.Collection, patch.Collection))

		tasks := []task.Task{
			{
				Id:           "t1",
				Activated:    true,
				DependsOn:    []task.Dependency{{TaskId: "t3", Status: evergreen.TaskSucceeded}},
				Version:      patchId,
				BuildVariant: "bv1",
				BuildId:      "b0",
				Status:       evergreen.TaskFailed,
				Project:      s.project,
				DisplayName:  "t1",
			},
			{
				Id:           "t2",
				Activated:    true,
				BuildVariant: "bv1",
				BuildId:      "b0",
				Version:      patchId,
				Status:       evergreen.TaskSucceeded,
				Project:      s.project,
				DisplayName:  "t2",
			},
			{
				Id:           "t3",
				Activated:    true,
				DependsOn:    []task.Dependency{{TaskId: "t4", Status: evergreen.TaskSucceeded}},
				Version:      patchId,
				BuildVariant: "bv1",
				BuildId:      "b0",
				Status:       evergreen.TaskSucceeded,
				Project:      s.project,
				DisplayName:  "t3",
			},
			{
				Id:           "t4",
				Activated:    true,
				Version:      patchId,
				BuildVariant: "bv1",
				BuildId:      "b0",
				Status:       evergreen.TaskSucceeded,
				Project:      s.project,
				DisplayName:  "t4",
			},
		}
		for _, t := range tasks {
			s.NoError(t.Insert(s.ctx))
		}

		previousPatchDoc := &patch.Patch{
			Id:            patch.NewId(patchId),
			Activated:     true,
			Status:        evergreen.VersionFailed,
			Project:       s.project,
			CreateTime:    time.Now(),
			Author:        s.user,
			Version:       patchId,
			Tasks:         []string{"t1", "t2", "t3", "t4"},
			BuildVariants: []string{"bv1"},
			VariantsTasks: []patch.VariantTasks{
				{
					Variant: "bv1",
					Tasks:   []string{"t1", "t2", "t3", "t4"},
				},
			},
		}
		s.NoError(previousPatchDoc.Insert(s.ctx))

		project := model.Project{
			Identifier: s.project,
			BuildVariants: model.BuildVariants{
				{
					Name: "bv1",
					Tasks: []model.BuildVariantTaskUnit{
						{
							Name:    "t1",
							Variant: "bv1",
							DependsOn: []model.TaskUnitDependency{
								{Name: "t3", Status: evergreen.TaskSucceeded},
							},
						},
						{
							Name:    "t2",
							Variant: "bv1",
						},
						{
							Name:    "t3",
							Variant: "bv1",
							DependsOn: []model.TaskUnitDependency{
								{Name: "t4", Status: evergreen.TaskFailed},
							},
						},
						{
							Name:    "t4",
							Variant: "bv1",
						}},
				},
			},
			Tasks: []model.ProjectTask{
				{Name: "t1"},
				{Name: "t2"},
				{Name: "t3"},
				{Name: "t4"},
			},
		}

		intent, err := patch.NewCliIntent(patch.CLIIntentParams{
			User:         s.user,
			Project:      s.project,
			BaseGitHash:  s.hash,
			Description:  s.desc,
			RepeatFailed: true,
		})
		s.NoError(err)
		j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
		j.user = &user.DBUser{Id: s.user}

		currentPatchDoc := intent.NewPatch()
		err = j.buildTasksAndVariants(s.ctx, currentPatchDoc, &project)
		s.NoError(err)
		sort.Strings(currentPatchDoc.Tasks)
		s.Equal([]string{"t1", "t3", "t4"}, currentPatchDoc.Tasks)
	})

	s.Run("SchedulesGeneratorForFailedGeneratedTask", func() {
		s.NoError(db.ClearCollections(task.Collection, patch.Collection))

		tasks := []task.Task{
			{
				Id:           "generator",
				Activated:    true,
				Version:      patchId,
				BuildVariant: "bv1",
				BuildId:      "b0",
				Status:       evergreen.TaskSucceeded,
				Project:      s.project,
				DisplayName:  "generator",
			},
			{
				Id:           "generated",
				Activated:    true,
				BuildVariant: "bv1",
				BuildId:      "b0",
				Version:      patchId,
				Status:       evergreen.TaskFailed,
				Project:      s.project,
				DisplayName:  "generated",
				GeneratedBy:  "generator",
			},
		}
		for _, t := range tasks {
			s.NoError(t.Insert(s.ctx))
		}

		previousPatchDoc := &patch.Patch{
			Id:            patch.NewId(patchId),
			Activated:     true,
			Status:        evergreen.VersionFailed,
			Project:       s.project,
			CreateTime:    time.Now(),
			Author:        s.user,
			Version:       patchId,
			Tasks:         []string{"generator", "generated"},
			BuildVariants: []string{"bv1"},
			VariantsTasks: []patch.VariantTasks{
				{
					Variant: "bv1",
					Tasks:   []string{"generator", "generated"},
				},
			},
		}
		s.NoError(previousPatchDoc.Insert(s.ctx))

		project := model.Project{
			Identifier: s.project,
			BuildVariants: model.BuildVariants{
				{
					Name: "bv1",
					Tasks: []model.BuildVariantTaskUnit{
						{
							Name:    "generator",
							Variant: "bv1",
						},
						{
							Name:    "generated",
							Variant: "bv1",
						}},
				},
			},
			Tasks: []model.ProjectTask{
				{Name: "generator"},
				{Name: "generated"},
			},
		}

		intent, err := patch.NewCliIntent(patch.CLIIntentParams{
			User:         s.user,
			Project:      s.project,
			BaseGitHash:  s.hash,
			Description:  s.desc,
			RepeatFailed: true,
		})
		s.NoError(err)
		j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
		j.user = &user.DBUser{Id: s.user}

		currentPatchDoc := intent.NewPatch()
		err = j.buildTasksAndVariants(s.ctx, currentPatchDoc, &project)
		s.NoError(err)
		sort.Strings(currentPatchDoc.Tasks)
		s.Equal([]string{"generator"}, currentPatchDoc.Tasks)
	})
}

func (s *PatchIntentUnitsSuite) TestBuildTasksAndVariantsWithReuse() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	patchId := "aaaaaaaaaaff001122334455"
	tasks := []task.Task{
		{
			Id:           "t1",
			Activated:    true,
			DependsOn:    []task.Dependency{{TaskId: "t3", Status: evergreen.TaskSucceeded}},
			Version:      patchId,
			BuildVariant: "bv1",
			BuildId:      "b0",
			Status:       evergreen.TaskFailed,
			Project:      s.project,
			DisplayName:  "t1",
		},
		{
			Id:           "t2",
			Activated:    true,
			BuildVariant: "bv2",
			BuildId:      "b0",
			Version:      patchId,
			Status:       evergreen.TaskSucceeded,
			Project:      s.project,
			DisplayName:  "t2",
		},
		{
			Id:           "t3",
			Activated:    true,
			BuildVariant: "bv2",
			BuildId:      "b0",
			Version:      patchId,
			Status:       evergreen.TaskSucceeded,
			Project:      s.project,
			DisplayName:  "t3",
		},
		{
			Id:           "t4",
			Activated:    true,
			BuildVariant: "bv2",
			BuildId:      "b0",
			Version:      patchId,
			Status:       evergreen.TaskSucceeded,
			Project:      s.project,
			DisplayName:  "t4",
		},
	}

	for _, t := range tasks {
		s.NoError(t.Insert(s.ctx))
	}

	previousPatchDoc := &patch.Patch{
		Id:            patch.NewId(patchId),
		Activated:     true,
		Status:        evergreen.VersionFailed,
		Project:       s.project,
		CreateTime:    time.Now(),
		Author:        s.user,
		Version:       patchId,
		Tasks:         []string{"t1", "t2", "t3,", "t4"},
		BuildVariants: []string{"bv1", "bv2"},
		VariantsTasks: []patch.VariantTasks{
			{
				Variant: "bv1",
				Tasks:   []string{"t1", "t3", "t4"},
			},
			{
				Variant: "bv2",
				Tasks:   []string{"t2"},
			},
		},
	}
	s.NoError((previousPatchDoc).Insert(s.ctx))

	intent, err := patch.NewCliIntent(patch.CLIIntentParams{
		User:        s.user,
		Project:     s.project,
		BaseGitHash: s.hash,
		Description: s.desc,
		// --reuse flag
		RepeatDefinition: true,
	})
	s.NoError(err)
	j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
	j.user = &user.DBUser{Id: s.user}

	project := model.Project{
		Identifier: s.project,
		BuildVariants: model.BuildVariants{
			{
				Name: "bv1",
				Tasks: []model.BuildVariantTaskUnit{
					{
						Name:    "t1",
						Variant: "bv1",
						DependsOn: []model.TaskUnitDependency{
							{Name: "t3", Status: evergreen.TaskFailed},
						},
					},
					{
						Name:    "t2",
						Variant: "bv1",
					},
					{
						Name:    "t3",
						Variant: "bv1",
						DependsOn: []model.TaskUnitDependency{
							{Name: "t4", Status: evergreen.TaskFailed},
						},
					},
					{
						Name:    "t4",
						Variant: "bv1",
					}},
			},
			{
				Name: "bv2",
				Tasks: []model.BuildVariantTaskUnit{
					{
						Name:    "t1",
						Variant: "bv2",
						DependsOn: []model.TaskUnitDependency{
							{Name: "t3", Status: evergreen.TaskFailed},
						},
					},
					{
						Name:    "t2",
						Variant: "bv2",
					},
					{
						Name:    "t3",
						Variant: "bv2",
						DependsOn: []model.TaskUnitDependency{
							{Name: "t4", Status: evergreen.TaskFailed},
						},
					},
					{
						Name:    "t4",
						Variant: "bv2",
					}},
			},
		},
		Tasks: []model.ProjectTask{
			{Name: "t1"},
			{Name: "t2"},
			{Name: "t3"},
			{Name: "t4"},
		},
	}

	currentPatchDoc := intent.NewPatch()

	s.NoError(err)

	// test --reuse
	err = j.buildTasksAndVariants(ctx, currentPatchDoc, &project)
	s.NoError(err)
	sort.Strings(currentPatchDoc.Tasks)
	s.Equal([]string{"t1", "t2", "t3", "t4"}, currentPatchDoc.Tasks)

	// ensure tasks are not duplicated to buildvariants when they are not in the previous patch
	s.NotContains("bv1", currentPatchDoc.VariantsTasks[0])
	s.NotContains("bv2", currentPatchDoc.VariantsTasks[1])

	s.Equal([]string{"t1", "t3", "t4"}, currentPatchDoc.VariantsTasks[0].Tasks)
	s.Equal([]string{"t2"}, currentPatchDoc.VariantsTasks[1].Tasks)
}

func (s *PatchIntentUnitsSuite) TestBuildTasksAndVariantsWithReusePatchId() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	earlierPatchId := mgobson.NewObjectId().Hex()
	tasks := []task.Task{
		{
			Id:           "t1",
			Activated:    true,
			DependsOn:    []task.Dependency{{TaskId: "t3", Status: evergreen.TaskSucceeded}},
			Version:      earlierPatchId,
			BuildVariant: "bv1",
			BuildId:      "b0",
			Status:       evergreen.TaskFailed,
			Project:      s.project,
			DisplayName:  "t1",
		},
		{
			Id:           "t2",
			Activated:    true,
			BuildVariant: "bv1",
			BuildId:      "b0",
			Version:      earlierPatchId,
			Status:       evergreen.TaskSucceeded,
			Project:      s.project,
			DisplayName:  "t2",
		},
		{
			Id:           "t3",
			Activated:    true,
			Version:      earlierPatchId,
			DependsOn:    []task.Dependency{{TaskId: "t4", Status: evergreen.TaskSucceeded}},
			BuildVariant: "bv1",
			BuildId:      "b00",
			Status:       evergreen.TaskFailed,
			Project:      s.project,
			DisplayName:  "t3",
		},
		{
			Id:           "t4",
			Activated:    true,
			BuildVariant: "bv1",
			BuildId:      "b00",
			Version:      earlierPatchId,
			Status:       evergreen.TaskFailed,
			Project:      s.project,
			DisplayName:  "t4",
		},
	}

	for _, t := range tasks {
		s.NoError(t.Insert(s.ctx))
	}

	// Add a more recent patch to ensure that it uses the passed
	// in patchId and not just the latest.
	prevPatchId := mgobson.NewObjectId().Hex()
	previousPatchDoc := &patch.Patch{
		Id:            patch.NewId(prevPatchId),
		Activated:     true,
		Status:        evergreen.VersionFailed,
		Project:       s.project,
		CreateTime:    time.Now(),
		Author:        s.user,
		Version:       prevPatchId,
		Tasks:         []string{"t1", "t2"},
		BuildVariants: []string{"bv1"},
		VariantsTasks: []patch.VariantTasks{
			{
				Variant: "bv1",
				Tasks:   []string{"prevPatchTask"},
			},
		},
	}
	s.NoError((previousPatchDoc).Insert(s.ctx))

	earlierPatchDoc := &patch.Patch{
		Id:            patch.NewId(earlierPatchId),
		Activated:     true,
		Status:        evergreen.VersionFailed,
		Project:       s.project,
		CreateTime:    time.Now().Add(-time.Hour),
		Author:        s.user,
		Version:       earlierPatchId,
		Tasks:         []string{"t1", "t2", "t3", "t4"},
		BuildVariants: []string{"bv1"},
		VariantsTasks: []patch.VariantTasks{
			{
				Variant: "bv1",
				Tasks:   []string{"t1", "t2", "t3", "t4"},
			},
		},
	}
	s.NoError((earlierPatchDoc).Insert(s.ctx))

	intent, err := patch.NewCliIntent(patch.CLIIntentParams{
		User:        s.user,
		Project:     s.project,
		BaseGitHash: s.hash,
		Description: s.desc,
		// --reuse flag with patch ID
		RepeatDefinition: true,
		RepeatPatchId:    earlierPatchId,
	})
	s.NoError(err)
	j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
	j.user = &user.DBUser{Id: s.user}

	project := model.Project{
		Identifier: s.project,
		BuildVariants: model.BuildVariants{
			{
				Name: "bv1",
				Tasks: []model.BuildVariantTaskUnit{
					{
						Name:    "t1",
						Variant: "bv1",
						DependsOn: []model.TaskUnitDependency{
							{Name: "t3", Status: evergreen.TaskFailed},
						},
					},
					{
						Name:    "t2",
						Variant: "bv1",
					},
					{
						Name:    "t3",
						Variant: "bv1",
						DependsOn: []model.TaskUnitDependency{
							{Name: "t4", Status: evergreen.TaskFailed},
						},
					},
					{
						Name:    "t4",
						Variant: "bv1",
					},
					{
						Name:    "prevPatchTask",
						Variant: "bv1",
					},
				},
			},
		},
		Tasks: []model.ProjectTask{
			{Name: "t1"},
			{Name: "t2"},
			{Name: "t3"},
			{Name: "t4"},
			{Name: "prevPatchTask"},
		},
	}

	currentPatchDoc := intent.NewPatch()

	s.NoError(err)

	// test --reuse with patch ID
	err = j.buildTasksAndVariants(ctx, currentPatchDoc, &project)
	s.NoError(err)
	sort.Strings(currentPatchDoc.Tasks)
	s.Equal([]string{"t1", "t2", "t3", "t4"}, currentPatchDoc.Tasks)
}

func (s *PatchIntentUnitsSuite) TestProcessMergeGroupIntent() {
	testutil.ConfigureIntegrationTest(s.T(), s.env.Settings())
	headRef := "refs/heads/gh-readonly-queue/main/pr-515-9cd8a2532bcddf58369aa82eb66ba88e2323c056"
	orgName := "evergreen-ci"
	repoName := "commit-queue-sandbox"
	headSHA := "d2a90288ad96adca4a7d0122d8d4fd1deb24db11"
	baseSHA := "7a45fe6ea28f5969d885bc913e551b8b3c4f09d1"
	org := github.Organization{
		Login: &orgName,
	}
	repo := github.Repository{
		Name: &repoName,
	}
	mg := github.MergeGroup{
		HeadSHA: &headSHA,
		HeadRef: &headRef,
		BaseSHA: &baseSHA,
	}
	mge := github.MergeGroupEvent{
		MergeGroup: &mg,
		Org:        &org,
		Repo:       &repo,
	}
	intent, err := patch.NewGithubMergeIntent(s.ctx, "id", "auto", &mge)

	s.NoError(err)
	s.Require().NotNil(intent)
	s.NoError(intent.Insert(s.ctx))

	j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)

	patchDoc := intent.NewPatch()
	s.NoError(j.finishPatch(s.ctx, patchDoc))

	s.NoError(j.Error())
	s.False(j.HasErrors())

	dbPatch, err := patch.FindOne(s.ctx, patch.ById(j.PatchID))
	s.NoError(err)
	s.Require().NotNil(dbPatch)
	s.True(patchDoc.Activated, "patch should be finalized")

	variants := []string{"ubuntu2004"}
	tasks := []string{"bynntask"}
	s.verifyPatchDoc(dbPatch, j.PatchID, baseSHA, false, variants, tasks)
	s.projectExists(j.PatchID.Hex())
	s.Equal("main", dbPatch.Branch)

	s.Zero(dbPatch.ProjectStorageMethod, "patch's project storage method should be unset after patch is finalized")
	s.verifyParserProjectDoc(dbPatch, 4)

	s.verifyVersionDoc(dbPatch, evergreen.GithubMergeRequester, evergreen.GithubMergeUser, baseSHA, 1)

	out := []event.Subscription{}
	s.NoError(db.FindAllQ(s.ctx, event.SubscriptionsCollection, db.Query(bson.M{}), &out))
	s.Len(out, 2)
	for _, subscription := range out {
		s.Equal("github_merge", subscription.Subscriber.Type)
	}

	// Attempting to finalize again should result in no errors
	// The below is to clear what is set in a transaction.
	s.NoError(db.ClearCollections(model.VersionCollection, model.ProjectConfigCollection, manifest.Collection, build.Collection,
		task.Collection))
	patchDoc.Version = ""
	s.NoError(j.finishPatch(s.ctx, patchDoc))

	s.NoError(j.Error())
	s.False(j.HasErrors())
}

func (s *PatchIntentUnitsSuite) TestProcessGitHubIntentWithMergeBase() {
	pr := &github.PullRequest{
		Title: utility.ToStringPtr("Test title"),
		Base: &github.PullRequestBranch{
			SHA: github.String("ed42b5e51e81724c5258686a0b9d515a99696eac"),
			Repo: &github.Repository{
				FullName: utility.ToStringPtr("evergreen-ci/commit-queue-sandbox"),
			},
			Ref: utility.ToStringPtr("main"),
		},
		Head: &github.PullRequestBranch{
			SHA: github.String("ed42b5e51e81724c5258686a0b9d515a99696eac"),
			Repo: &github.Repository{
				FullName: utility.ToStringPtr("evergreen-ci/DEVPROD-123"),
			},
			Ref: utility.ToStringPtr("abc"),
		},
		User: &github.User{
			ID:    github.Int64(1),
			Login: utility.ToStringPtr("abc"),
		},
		Number:         github.Int(1),
		MergeCommitSHA: github.String("abcdef"),
	}
	testutil.ConfigureIntegrationTest(s.T(), s.env.Settings())
	// SHA ed42b5e51e81724c5258686a0b9d515a99696eac is newer than the oldest allowed merge base and should be accepted
	intent, err := patch.NewGithubIntent(s.ctx, "id", "auto", "", "", "ed42b5e51e81724c5258686a0b9d515a99696eac", pr)

	s.NoError(err)
	s.Require().NotNil(intent)
	s.NoError(intent.Insert(s.ctx))
	j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
	patchDoc := intent.NewPatch()
	s.NoError(j.finishPatch(s.ctx, patchDoc))
	s.Empty(j.gitHubError)

	s.Equal("main", patchDoc.Branch)

	// SHA 4aa79c5e7ef7af351764b843a2c05fab98c23881 is older than the oldest allowed merge base and should be rejected
	intent, err = patch.NewGithubIntent(s.ctx, "another_id", "auto", "", "", "4aa79c5e7ef7af351764b843a2c05fab98c23881", pr)

	s.NoError(err)
	s.Require().NotNil(intent)
	s.NoError(intent.Insert(s.ctx))
	j = NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
	patchDoc = intent.NewPatch()
	s.Error(j.finishPatch(s.ctx, patchDoc))
	s.NotEmpty(j.gitHubError)
	s.Equal(MergeBaseTooOld, j.gitHubError)
}

func (s *PatchIntentUnitsSuite) TestProcessGitHubIntentForTrunkMergeQueuePRCreatesMergeQueueVersion() {
	testutil.ConfigureIntegrationTest(s.T(), s.env.Settings())

	pRef, err := model.FindBranchProjectRef(s.ctx, s.project)
	s.Require().NoError(err)
	s.Require().NotNil(pRef)
	pRef.CommitQueue.TrunkEnabled = utility.TruePtr()
	s.Require().NoError(pRef.Replace(s.ctx))

	const trunkUID = 1234
	originalGetGitHubUserByID := getGitHubUserByID
	originalGitHubUserInOrganization := githubUserInOrganization
	originalAppAuthorizedForOrg := appAuthorizedForOrg
	s.T().Cleanup(func() {
		getGitHubUserByID = originalGetGitHubUserByID
		githubUserInOrganization = originalGitHubUserInOrganization
		appAuthorizedForOrg = originalAppAuthorizedForOrg
	})
	getGitHubUserByID = func(ctx context.Context, userID int) (*github.User, error) {
		return &github.User{ID: utility.ToInt64Ptr(int64(userID)), Login: utility.ToStringPtr(thirdparty.TrunkGitHubAppLogin), Type: utility.ToStringPtr("Bot")}, nil
	}
	githubUserInOrganization = func(ctx context.Context, org, username string) (bool, error) {
		return false, nil
	}
	appAuthorizedForOrg = func(ctx context.Context, org string, userID int) (bool, error) {
		return userID == trunkUID, nil
	}

	headBranch := thirdparty.TrunkMergeQueueTestBranchPrefix + "pr-1/0d4f0f6a"
	pr := &github.PullRequest{
		Title:  utility.ToStringPtr("Trunk merge queue test PR"),
		Number: github.Int(s.githubPatchData.PRNumber),
		Base: &github.PullRequestBranch{
			SHA:  github.String(s.hash),
			Ref:  github.String("main"),
			Repo: &github.Repository{FullName: github.String("evergreen-ci/evergreen")},
		},
		Head: &github.PullRequestBranch{
			SHA:  github.String(s.hash),
			Ref:  github.String(headBranch),
			Repo: &github.Repository{FullName: github.String("evergreen-ci/evergreen")},
		},
		User: &github.User{
			ID:    github.Int64(trunkUID),
			Login: github.String(thirdparty.TrunkGitHubAppLogin),
		},
	}
	intent, err := patch.NewGithubIntent(s.ctx, "id", "", "", "", s.hash, pr)
	s.Require().NoError(err)
	s.Require().NotNil(intent)
	s.Require().NoError(intent.Insert(s.ctx))

	j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
	patchDoc := intent.NewPatch()
	s.Require().NoError(j.finishPatch(s.ctx, patchDoc))
	s.Empty(j.gitHubError)

	dbPatch, err := patch.FindOne(s.ctx, patch.ById(j.PatchID))
	s.Require().NoError(err)
	s.Require().NotNil(dbPatch)
	s.True(dbPatch.GithubPatchData.MergeQueueTestPR)
	s.Equal(evergreen.GithubPRAlias, dbPatch.Alias)

	subs, err := event.FindSubscriptionsByAttributes(s.ctx, event.ResourceTypePatch, event.Attributes{ID: []string{dbPatch.Id.Hex()}})
	s.Require().NoError(err)
	s.Require().NotEmpty(subs)
	for _, sub := range subs {
		s.Equal(event.GithubPullRequestSubscriberType, sub.Subscriber.Type)
	}

	tasks, err := task.Find(s.ctx, task.ByVersion(dbPatch.Version))
	s.Require().NoError(err)
	s.Require().NotEmpty(tasks)
	for _, tsk := range tasks {
		s.Equal(evergreen.GithubMergeRequester, tsk.Requester)
		if tsk.Activated && !tsk.DisplayOnly {
			s.True(tsk.IsEssentialToSucceed, "activated task '%s' should be essential to succeed", tsk.Id)
		}
	}
}

func (s *PatchIntentUnitsSuite) TestProcessCliPatchIntent() {
	flags := evergreen.ServiceFlags{
		GithubPRTestingDisabled: true,
	}
	s.NoError(evergreen.SetServiceFlags(s.ctx, flags))

	testutil.ConfigureIntegrationTest(s.T(), s.env.Settings())
	patchContent, summaries, err := thirdparty.GetGithubPullRequestDiff(s.ctx, s.githubPatchData)
	s.Require().NoError(err)
	s.Require().Len(summaries, 2)
	s.NotEmpty(patchContent)
	s.NotEqual("{", patchContent[0])

	s.Equal("cli/host.go", summaries[0].Name)
	s.Equal(2, summaries[0].Additions)
	s.Equal(6, summaries[0].Deletions)

	s.Equal("cli/keys.go", summaries[1].Name)
	s.Equal(1, summaries[1].Additions)
	s.Equal(3, summaries[1].Deletions)

	intent, err := patch.NewCliIntent(patch.CLIIntentParams{
		User:         s.user,
		Project:      s.project,
		BaseGitHash:  s.hash,
		PatchContent: patchContent,
		Description:  s.desc,
		Finalize:     true,
		Variants:     s.variants,
		Tasks:        s.tasks,
	})
	s.NoError(err)
	s.Require().NotNil(intent)
	s.NoError(intent.Insert(s.ctx))

	j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
	j.env = s.env

	patchDoc := intent.NewPatch()
	s.NoError(j.finishPatch(s.ctx, patchDoc))

	s.NoError(j.Error())
	s.False(j.HasErrors())

	dbPatch, err := patch.FindOne(s.ctx, patch.ById(j.PatchID))
	s.NoError(err)
	s.Require().NotNil(dbPatch)
	s.True(patchDoc.Activated, "patch should be finalized")
	s.Equal("main", patchDoc.Branch)

	variants := []string{"ubuntu1604", "ubuntu1604-arm64", "ubuntu1604-debug", "race-detector"}
	tasks := []string{"dist", "dist-test"}
	s.verifyPatchDoc(dbPatch, j.PatchID, s.hash, true, variants, tasks)
	s.projectExists(j.PatchID.Hex())

	s.Zero(dbPatch.ProjectStorageMethod, "patch's project storage method should be unset after patch is finalized")
	s.verifyParserProjectDoc(dbPatch, 8)

	s.verifyVersionDoc(dbPatch, evergreen.PatchVersionRequester, s.user, s.hash, 4)

	s.gridFSFileExists(dbPatch.Patches[0].PatchSet.PatchFileId)

	out := []event.Subscription{}
	s.NoError(db.FindAllQ(s.ctx, event.SubscriptionsCollection, db.Query(bson.M{}), &out))
	s.Require().Empty(out)
}

func (s *PatchIntentUnitsSuite) TestProcessCliPatchIntentWithoutFinalizing() {
	flags := evergreen.ServiceFlags{
		GithubPRTestingDisabled: true,
	}
	s.NoError(evergreen.SetServiceFlags(s.ctx, flags))

	testutil.ConfigureIntegrationTest(s.T(), s.env.Settings())

	patchContent, summaries, err := thirdparty.GetGithubPullRequestDiff(s.ctx, s.githubPatchData)
	s.Require().NoError(err)
	s.Require().Len(summaries, 2)
	s.NotEmpty(patchContent)
	s.NotEqual("{", patchContent[0])

	s.Equal("cli/host.go", summaries[0].Name)
	s.Equal(2, summaries[0].Additions)
	s.Equal(6, summaries[0].Deletions)

	s.Equal("cli/keys.go", summaries[1].Name)
	s.Equal(1, summaries[1].Additions)
	s.Equal(3, summaries[1].Deletions)

	intent, err := patch.NewCliIntent(patch.CLIIntentParams{
		User:         s.user,
		Project:      s.project,
		BaseGitHash:  s.hash,
		PatchContent: patchContent,
		Description:  s.desc,
		Variants:     s.variants,
		Tasks:        s.tasks,
	})
	s.NoError(err)
	s.Require().NotNil(intent)
	s.NoError(intent.Insert(s.ctx))

	j := NewPatchIntentProcessor(s.env, mgobson.NewObjectId(), intent).(*patchIntentProcessor)
	j.env = s.env

	patchDoc := intent.NewPatch()
	s.NoError(j.finishPatch(s.ctx, patchDoc))

	s.NoError(j.Error())
	s.False(j.HasErrors())

	dbPatch, err := patch.FindOne(s.ctx, patch.ById(j.PatchID))
	s.NoError(err)
	s.Require().NotNil(dbPatch)
	s.False(patchDoc.Activated, "patch should not be finalized")
	s.Equal("main", patchDoc.Branch)

	variants := []string{"ubuntu1604", "ubuntu1604-arm64", "ubuntu1604-debug", "race-detector"}
	tasks := []string{"dist", "dist-test"}
	s.verifyPatchDoc(dbPatch, j.PatchID, s.hash, true, variants, tasks)
	s.projectExists(j.PatchID.Hex())

	s.Equal(evergreen.ProjectStorageMethodDB, dbPatch.ProjectStorageMethod, "unfinalized patch should have project storage method set")
	s.verifyParserProjectDoc(dbPatch, 8)

	dbVersion, err := model.VersionFindOne(s.ctx, model.VersionById(patchDoc.Id.Hex()))
	s.NoError(err)
	s.Zero(dbVersion, "should not create version for unfinalized patch")

	s.gridFSFileExists(dbPatch.Patches[0].PatchSet.PatchFileId)

	out := []event.Subscription{}
	s.NoError(db.FindAllQ(s.ctx, event.SubscriptionsCollection, db.Query(bson.M{}), &out))
	s.Require().Empty(out)
}

func (s *PatchIntentUnitsSuite) TestFindEvergreenUserForPR() {
	dbUser := user.DBUser{
		Id: "testuser",
		Settings: user.UserSettings{
			GithubUser: user.GithubUser{
				UID:         1234,
				LastKnownAs: "somebody",
			},
		},
	}
	s.NoError(dbUser.Insert(s.ctx))

	u, err := findEvergreenUserForPR(s.ctx, 1234)
	s.NoError(err)
	s.Require().NotNil(u)
	s.Equal("testuser", u.Id)

	u, err = findEvergreenUserForPR(s.ctx, 123)
	s.NoError(err)
	s.Require().NotNil(u)
	s.Equal(evergreen.GithubPatchUser, u.Id)
}

func (s *PatchIntentUnitsSuite) TestFindEvergreenUserForGithubMergeGroup() {
	u, err := findEvergreenUserForGithubMergeGroup(s.ctx)
	s.NoError(err)
	s.Require().NotNil(u)
	s.Equal(evergreen.GithubMergeUser, u.Id)
}

func (s *PatchIntentUnitsSuite) verifyPatchDoc(patchDoc *patch.Patch, expectedPatchID mgobson.ObjectId, hash string, verifyModules bool, variants []string, tasks []string) {
	s.Equal(evergreen.VersionCreated, patchDoc.Status)
	s.Equal(expectedPatchID, patchDoc.Id)
	if verifyModules {
		s.NotEmpty(patchDoc.Patches)
	}
	s.NotZero(patchDoc.CreateTime)
	s.Zero(patchDoc.GithubPatchData)
	s.Zero(patchDoc.StartTime)
	s.Zero(patchDoc.FinishTime)
	s.NotEqual(0, patchDoc.PatchNumber)
	s.Equal(hash, patchDoc.Githash)

	if verifyModules {
		s.Len(patchDoc.Patches, 1)
		s.Empty(patchDoc.Patches[0].ModuleName)
		s.Equal(hash, patchDoc.Patches[0].Githash)
		s.Empty(patchDoc.Patches[0].PatchSet.Patch)
		s.NotEmpty(patchDoc.Patches[0].PatchSet.PatchFileId)
		s.Len(patchDoc.Patches[0].PatchSet.Summary, 2)
	}

	s.Len(patchDoc.BuildVariants, len(variants))
	for _, v := range variants {
		s.Contains(patchDoc.BuildVariants, v)
	}
	s.Len(patchDoc.Tasks, len(tasks))
	for _, t := range tasks {
		s.Contains(patchDoc.Tasks, t)
	}
	s.NotZero(patchDoc.CreateTime)
}

func (s *PatchIntentUnitsSuite) verifyParserProjectDoc(p *patch.Patch, variants int) {
	_, dbParserProject, err := model.FindAndTranslateProjectForPatch(s.ctx, s.env.Settings(), p)
	s.Require().NoError(err)
	s.Require().NotZero(dbParserProject)
	s.Len(dbParserProject.BuildVariants, variants)
}

func (s *PatchIntentUnitsSuite) projectExists(projectId string) {
	pp, err := model.ParserProjectFindOneByID(s.ctx, s.env.Settings(), evergreen.ProjectStorageMethodDB, projectId)
	s.NoError(err)
	s.NotNil(pp)
}

func (s *PatchIntentUnitsSuite) verifyVersionDoc(patchDoc *patch.Patch, expectedRequester, expectedUser, hash string, builds int) {
	versionDoc, err := model.VersionFindOne(s.ctx, model.VersionById(patchDoc.Id.Hex()))
	s.NoError(err)
	s.Require().NotNil(versionDoc)

	s.NotZero(versionDoc.CreateTime)
	s.Zero(versionDoc.StartTime)
	s.Zero(versionDoc.FinishTime)
	s.Equal(hash, versionDoc.Revision)
	s.Equal(patchDoc.Description, versionDoc.Message)
	s.Equal(expectedUser, versionDoc.Author)
	s.Len(versionDoc.BuildIds, builds)

	s.Require().Len(versionDoc.BuildVariants, builds)

	for i := range builds {
		s.True(versionDoc.BuildVariants[i].Activated)
		s.Zero(versionDoc.BuildVariants[i].ActivateAt)
		s.NotEmpty(versionDoc.BuildVariants[i].BuildId)
		s.Contains(versionDoc.BuildIds, versionDoc.BuildVariants[i].BuildId)
	}

	s.Equal(expectedRequester, versionDoc.Requester)
	s.Empty(versionDoc.Errors)
	s.Empty(versionDoc.Warnings)
	s.Empty(versionDoc.Owner)
	s.Empty(versionDoc.Repo)
	s.Equal(versionDoc.Id, patchDoc.Version)
}

func (s *PatchIntentUnitsSuite) gridFSFileExists(patchFileID string) {
	patchContents, err := patch.FetchPatchContents(s.ctx, patchFileID)
	s.Require().NoError(err)
	s.NotEmpty(patchContents)
}

func (s *PatchIntentUnitsSuite) TestRunInDegradedModeWithGithubIntent() {
	flags := evergreen.ServiceFlags{
		GithubPRTestingDisabled: true,
	}
	s.NoError(evergreen.SetServiceFlags(s.ctx, flags))

	intent, err := patch.NewGithubIntent(s.ctx, "1", "", "", "", "", testutil.NewGithubPR(s.prNumber, s.repo, s.baseHash, s.headRepo, s.hash, "tychoish", "title1"))
	s.NoError(err)
	s.NotNil(intent)
	s.NoError(intent.Insert(s.ctx))

	patchID := mgobson.NewObjectId()
	j, ok := NewPatchIntentProcessor(s.env, patchID, intent).(*patchIntentProcessor)
	j.env = s.env
	s.True(ok)
	s.NotNil(j)
	j.Run(s.ctx)
	s.Error(j.Error())
	s.Contains(j.Error().Error(), "not processing PR because GitHub PR testing is disabled")

	patchDoc, err := patch.FindOne(s.ctx, patch.ById(patchID))
	s.NoError(err)
	s.Nil(patchDoc)

	unprocessedIntents, err := patch.FindUnprocessedGithubIntents(s.ctx)
	s.Require().NoError(err)
	s.Require().Len(unprocessedIntents, 1)

	s.Equal(intent.ID(), unprocessedIntents[0].ID())
}

func (s *PatchIntentUnitsSuite) TestGithubPRTestFromUnknownUserDoesntCreateVersions() {
	flags := evergreen.ServiceFlags{
		GithubStatusAPIDisabled: true,
	}
	s.Require().NoError(evergreen.SetServiceFlags(s.ctx, flags))

	testutil.ConfigureIntegrationTest(s.T(), s.env.Settings())
	intent, err := patch.NewGithubIntent(s.ctx, "1", "", "", "", "", testutil.NewGithubPR(s.prNumber, "evergreen-ci/evergreen", s.baseHash, s.headRepo, "8a425038834326c212d65289e0c9e80e48d07e7e", "octocat", "title1"))
	s.NoError(err)
	s.NotNil(intent)
	s.NoError(intent.Insert(s.ctx))

	patchID := mgobson.NewObjectId()
	j, ok := NewPatchIntentProcessor(s.env, patchID, intent).(*patchIntentProcessor)
	j.env = s.env
	s.True(ok)
	s.NotNil(j)
	j.Run(s.ctx)
	s.Error(j.Error())
	filter := patch.ById(patchID)
	patchDoc, err := patch.FindOne(s.ctx, filter)
	s.NoError(err)
	s.Require().NotNil(patchDoc)
	s.Empty(patchDoc.Version)

	versionDoc, err := model.VersionFindOne(s.ctx, model.VersionById(patchID.Hex()))
	s.NoError(err)
	s.Nil(versionDoc)

	unprocessedIntents, err := patch.FindUnprocessedGithubIntents(s.ctx)
	s.NoError(err)
	s.Require().Empty(unprocessedIntents)
}

func (s *PatchIntentUnitsSuite) TestGetModulePatch() {
	s.Require().NoError(db.ClearGridCollections(patch.GridFSPrefix))
	patchString := `diff --git a/test.txt b/test.txt
index ca20f6c..224168e 100644
--- a/test.txt
+++ b/test.txt
@@ -15,1 +15,1 @@ func myFunc() {
-  old line",
+  new line",

`
	s.Require().NoError(db.WriteGridFile(s.ctx, patch.GridFSPrefix, "testPatch", strings.NewReader(patchString)))

	modulePatch := patch.ModulePatch{}
	modulePatch.PatchSet.PatchFileId = "testPatch"
	modulePatch, err := getModulePatch(s.ctx, modulePatch)
	s.NotEmpty(modulePatch.PatchSet.Summary)
	s.NoError(err)
}

func (s *PatchIntentUnitsSuite) TestProcessTriggerAliases() {
	roleManager := s.env.RoleManager()
	childProjScope := gimlet.Scope{
		ID:        "childProjScope",
		Type:      evergreen.ProjectResourceType,
		Resources: []string{"childProj"},
	}
	s.Require().NoError(roleManager.AddScope(s.ctx, childProjScope))

	childProjRole := gimlet.Role{
		ID:          "childProj_patcher",
		Scope:       childProjScope.ID,
		Permissions: gimlet.Permissions{evergreen.PermissionPatches: evergreen.PatchSubmit.Value},
	}
	s.Require().NoError(roleManager.UpdateRole(s.ctx, childProjRole))

	githubUser := &user.DBUser{Id: evergreen.GithubPatchUser}
	s.Require().NoError(githubUser.AddRole(s.ctx, childProjRole.ID))

	latestVersion := model.Version{
		Id:         "childProj-some-version",
		Identifier: "childProj",
		Requester:  evergreen.RepotrackerVersionRequester,
	}
	s.Require().NoError(latestVersion.Insert(s.ctx))

	latestVersionParserProject := &model.ParserProject{}
	s.Require().NoError(util.UnmarshalYAMLWithFallback([]byte(`
buildvariants:
- name: my-build-variant
  display_name: my-build-variant
  run_on:
    - some-distro
  tasks:
    - my-task
tasks:
- name: my-task`), latestVersionParserProject))
	latestVersionParserProject.Id = latestVersion.Id
	s.Require().NoError(latestVersionParserProject.Insert(s.ctx))

	childPatchAlias := model.ProjectAlias{
		ProjectID: "childProj",
		Alias:     "childProj-patch-alias",
		Task:      "my-task",
		Variant:   "my-build-variant",
	}
	s.Require().NoError(childPatchAlias.Upsert(s.ctx))

	p := &patch.Patch{
		Id:      mgobson.NewObjectId(),
		Project: s.project,
		Author:  evergreen.GithubPatchUser,
		Githash: s.hash,
	}
	s.NoError(p.Insert(s.ctx))
	pp := &model.ParserProject{
		Id: p.Id.Hex(),
	}
	s.NoError(pp.Insert(s.ctx))

	u := &user.DBUser{
		Id: evergreen.ParentPatchUser,
	}
	s.NoError(u.Insert(s.ctx))

	projectRef, err := model.FindBranchProjectRef(s.ctx, s.project)
	s.Require().NotNil(projectRef)
	s.NoError(err)

	s.Empty(p.Triggers.ChildPatches)
	s.NoError(processTriggerAliases(s.ctx, p, projectRef, s.env, []string{"patch-alias"}, ""))

	dbPatch, err := patch.FindOneId(s.ctx, p.Id.Hex())
	s.NoError(err)
	s.Require().NotZero(dbPatch)
	s.Equal(p.Triggers.ChildPatches, dbPatch.Triggers.ChildPatches)

	s.Require().Len(dbPatch.Triggers.ChildPatches, 1)
	dbChildPatch, err := patch.FindOneId(s.ctx, dbPatch.Triggers.ChildPatches[0])
	s.NoError(err)
	s.Require().NotZero(dbChildPatch)
	s.Require().Len(dbChildPatch.VariantsTasks, 1, "child patch with valid trigger alias in the child project must have the expected variants and tasks")
	s.Equal("my-build-variant", dbChildPatch.VariantsTasks[0].Variant)
	s.Require().Len(dbChildPatch.VariantsTasks[0].Tasks, 1, "child patch with valid trigger alias in the child project must have the expected variants and tasks")
	s.Equal("my-task", dbChildPatch.VariantsTasks[0].Tasks[0])
}

func (s *PatchIntentUnitsSuite) TestTriggerAliasWithDownstreamRevision() {
	roleManager := s.env.RoleManager()
	childProjScope := gimlet.Scope{
		ID:        "childProjScope2",
		Type:      evergreen.ProjectResourceType,
		Resources: []string{"childProj"},
	}
	s.Require().NoError(roleManager.AddScope(s.ctx, childProjScope))

	childProjRole := gimlet.Role{
		ID:          "childProj_patcher2",
		Scope:       childProjScope.ID,
		Permissions: gimlet.Permissions{evergreen.PermissionPatches: evergreen.PatchSubmit.Value},
	}
	s.Require().NoError(roleManager.UpdateRole(s.ctx, childProjRole))

	githubUser := &user.DBUser{Id: evergreen.GithubPatchUser}
	s.Require().NoError(githubUser.AddRole(s.ctx, childProjRole.ID))

	specificRevision := model.Version{
		Id:         "childProj-some-version",
		Identifier: "childProj",
		Revision:   "abc",
		Requester:  evergreen.RepotrackerVersionRequester,
	}
	s.Require().NoError(specificRevision.Insert(s.ctx))

	specificVersionParserProject := &model.ParserProject{}
	s.Require().NoError(util.UnmarshalYAMLWithFallback([]byte(`
buildvariants:
- name: my-build-variant
  display_name: my-build-variant
  run_on:
    - some-distro
  tasks:
    - my-task
tasks:
- name: my-task`), specificVersionParserProject))
	specificVersionParserProject.Id = specificRevision.Id
	s.Require().NoError(specificVersionParserProject.Insert(s.ctx))

	childPatchAlias := model.ProjectAlias{
		ProjectID: "childProj",
		Alias:     "childProj-patch-alias",
		Task:      "my-task",
		Variant:   "my-build-variant",
	}
	s.Require().NoError(childPatchAlias.Upsert(s.ctx))

	p := &patch.Patch{
		Id:      mgobson.NewObjectId(),
		Project: s.project,
		Author:  evergreen.GithubPatchUser,
		Githash: s.hash,
	}
	s.NoError(p.Insert(s.ctx))

	u := &user.DBUser{
		Id: evergreen.ParentPatchUser,
	}
	s.NoError(u.Insert(s.ctx))

	projectRef, err := model.FindBranchProjectRef(s.ctx, s.project)
	s.Require().NotNil(projectRef)
	s.NoError(err)
	s.Require().Len(projectRef.PatchTriggerAliases, 1)
	projectRef.PatchTriggerAliases[0].DownstreamRevision = "abc"

	s.NoError(processTriggerAliases(s.ctx, p, projectRef, s.env, []string{"patch-alias"}, ""))

	dbPatch, err := patch.FindOneId(s.ctx, p.Id.Hex())
	s.NoError(err)
	s.Require().NotZero(dbPatch)
	s.Equal(p.Triggers.ChildPatches, dbPatch.Triggers.ChildPatches)

	s.Require().Len(dbPatch.Triggers.ChildPatches, 1)
	dbChildPatch, err := patch.FindOneId(s.ctx, dbPatch.Triggers.ChildPatches[0])
	s.NoError(err)
	s.Require().NotZero(dbChildPatch)
	s.Require().Len(dbChildPatch.VariantsTasks, 1, "child patch with valid trigger alias in the child project must have the expected variants and tasks")
	s.Equal("my-build-variant", dbChildPatch.VariantsTasks[0].Variant)
	s.Require().Len(dbChildPatch.VariantsTasks[0].Tasks, 1, "child patch with valid trigger alias in the child project must have the expected variants and tasks")
	s.Equal("my-task", dbChildPatch.VariantsTasks[0].Tasks[0])
}

func (s *PatchIntentUnitsSuite) TestBuildTriggerPatchDocGithubPRParentModule() {
	latestVersion := model.Version{
		Id:         "childProj-pr-module-version",
		Identifier: "childProj",
		Requester:  evergreen.RepotrackerVersionRequester,
	}
	s.Require().NoError(latestVersion.Insert(s.ctx))

	latestVersionParserProject := &model.ParserProject{}
	s.Require().NoError(util.UnmarshalYAMLWithFallback([]byte(`
buildvariants:
- name: my-build-variant
  display_name: my-build-variant
  run_on:
    - some-distro
  tasks:
    - my-task
tasks:
- name: my-task`), latestVersionParserProject))
	latestVersionParserProject.Id = latestVersion.Id
	s.Require().NoError(latestVersionParserProject.Insert(s.ctx))

	parentPatch := &patch.Patch{
		Id:              mgobson.NewObjectId(),
		Project:         s.project,
		Author:          evergreen.GithubPatchUser,
		Githash:         s.hash,
		GithubPatchData: s.githubPatchData,
		Patches: []patch.ModulePatch{{
			Githash: s.hash,
			PatchSet: patch.PatchSet{
				PatchFileId: "parent-patch-file-id",
				Summary: []thirdparty.Summary{{
					Name:      "file",
					Additions: 1,
				}},
			},
		}},
	}
	s.Require().NoError(parentPatch.Insert(s.ctx))

	intent := patch.NewTriggerIntent(patch.TriggerIntentOptions{
		ParentID:        parentPatch.Id.Hex(),
		ParentProjectID: s.project,
		ProjectID:       "childProj",
		ParentAsModule:  "module1",
		Requester:       evergreen.GithubPRRequester,
		Author:          evergreen.ParentPatchUser,
		Definitions: []patch.PatchTriggerDefinition{{
			Alias:        "patch-alias",
			ChildProject: "childProj",
			TaskSpecifiers: []patch.TaskSpecifier{{
				VariantRegex: "my-build-variant",
				TaskRegex:    "my-task",
			}},
		}},
	})

	childPatch := intent.NewPatch()
	j, ok := NewPatchIntentProcessor(s.env, mgobson.ObjectIdHex(intent.ID()), intent).(*patchIntentProcessor)
	s.Require().True(ok)
	_, _, err := j.buildTriggerPatchDoc(s.ctx, childPatch)
	s.NoError(err)
	s.Zero(childPatch.GithubPatchData)
	s.Require().NotNil(childPatch.GitHubParentPRCheckout)
	s.Equal(s.githubPatchData.PRNumber, childPatch.GitHubParentPRCheckout.PRNumber)
	s.Equal(s.githubPatchData.HeadHash, childPatch.GitHubParentPRCheckout.HeadHash)
	s.Equal("module1", childPatch.GitHubParentPRCheckout.ForModule)
	s.False(childPatch.GitHubParentPRCheckout.ForSource)
	s.Require().Len(childPatch.Patches, 1)
	s.Equal("module1", childPatch.Patches[0].ModuleName)
	s.Empty(childPatch.Patches[0].PatchSet.Patch)
	s.Empty(childPatch.Patches[0].PatchSet.PatchFileId)
	s.Require().Len(childPatch.Patches[0].PatchSet.Summary, 1)
}

func (s *PatchIntentUnitsSuite) TestBuildTriggerPatchDocGithubPRParentSameBranch() {
	latestVersion := model.Version{
		Id:         "childProj-pr-same-branch-version",
		Identifier: "childProj",
		Requester:  evergreen.RepotrackerVersionRequester,
	}
	s.Require().NoError(latestVersion.Insert(s.ctx))

	latestVersionParserProject := &model.ParserProject{}
	s.Require().NoError(util.UnmarshalYAMLWithFallback([]byte(`
buildvariants:
- name: my-build-variant
  display_name: my-build-variant
  run_on:
    - some-distro
  tasks:
    - my-task
tasks:
- name: my-task`), latestVersionParserProject))
	latestVersionParserProject.Id = latestVersion.Id
	s.Require().NoError(latestVersionParserProject.Insert(s.ctx))

	parentPatch := &patch.Patch{
		Id:              mgobson.NewObjectId(),
		Project:         s.project,
		Author:          evergreen.GithubPatchUser,
		Githash:         s.hash,
		GithubPatchData: s.githubPatchData,
		Patches: []patch.ModulePatch{{
			Githash: s.hash,
			PatchSet: patch.PatchSet{
				PatchFileId: "parent-patch-file-id",
				Summary: []thirdparty.Summary{{
					Name:      "file",
					Additions: 1,
				}},
			},
		}},
	}
	s.Require().NoError(parentPatch.Insert(s.ctx))

	intent := patch.NewTriggerIntent(patch.TriggerIntentOptions{
		ParentID:        parentPatch.Id.Hex(),
		ParentProjectID: s.project,
		ProjectID:       "childProj",
		Requester:       evergreen.GithubPRRequester,
		Author:          evergreen.ParentPatchUser,
		Definitions: []patch.PatchTriggerDefinition{{
			Alias:        "patch-alias",
			ChildProject: "childProj",
			TaskSpecifiers: []patch.TaskSpecifier{{
				VariantRegex: "my-build-variant",
				TaskRegex:    "my-task",
			}},
		}},
	})

	childPatch := intent.NewPatch()
	childPatch.Triggers.SameBranchAsParent = true
	j, ok := NewPatchIntentProcessor(s.env, mgobson.ObjectIdHex(intent.ID()), intent).(*patchIntentProcessor)
	s.Require().True(ok)
	_, _, err := j.buildTriggerPatchDoc(s.ctx, childPatch)
	s.NoError(err)
	s.Zero(childPatch.GithubPatchData)
	s.Require().NotNil(childPatch.GitHubParentPRCheckout)
	s.Equal(s.githubPatchData.PRNumber, childPatch.GitHubParentPRCheckout.PRNumber)
	s.Equal(s.githubPatchData.HeadHash, childPatch.GitHubParentPRCheckout.HeadHash)
	s.Empty(childPatch.GitHubParentPRCheckout.ForModule)
	s.True(childPatch.GitHubParentPRCheckout.ForSource)
	s.Equal(parentPatch.Githash, childPatch.Githash)
	s.Require().Len(childPatch.Patches, 1)
	s.Empty(childPatch.Patches[0].ModuleName)
	s.Empty(childPatch.Patches[0].PatchSet.Patch)
	s.Empty(childPatch.Patches[0].PatchSet.PatchFileId)
	s.Require().Len(childPatch.Patches[0].PatchSet.Summary, 1)
}

func (s *PatchIntentUnitsSuite) TestProcessTriggerAliasesWithAliasThatDoesNotMatchAnyVariantTasks() {
	roleManager := s.env.RoleManager()
	childProjScope := gimlet.Scope{
		ID:        "childProjScope3",
		Type:      evergreen.ProjectResourceType,
		Resources: []string{"childProj"},
	}
	s.Require().NoError(roleManager.AddScope(s.ctx, childProjScope))

	childProjRole := gimlet.Role{
		ID:          "childProj_patcher3",
		Scope:       childProjScope.ID,
		Permissions: gimlet.Permissions{evergreen.PermissionPatches: evergreen.PatchSubmit.Value},
	}
	s.Require().NoError(roleManager.UpdateRole(s.ctx, childProjRole))

	githubUser := &user.DBUser{Id: evergreen.GithubPatchUser}
	s.Require().NoError(githubUser.AddRole(s.ctx, childProjRole.ID))

	p := &patch.Patch{
		Id:      mgobson.NewObjectId(),
		Project: s.project,
		Author:  evergreen.GithubPatchUser,
		Githash: s.hash,
	}
	s.NoError(p.Insert(s.ctx))
	pp := &model.ParserProject{
		Id: p.Id.Hex(),
	}
	s.NoError(pp.Insert(s.ctx))
	latestVersion := model.Version{
		Id:         "childProj-some-version",
		Identifier: "childProj",
		Requester:  evergreen.RepotrackerVersionRequester,
	}
	s.Require().NoError(latestVersion.Insert(s.ctx))

	latestVersionParserProject := &model.ParserProject{}
	s.Require().NoError(util.UnmarshalYAMLWithFallback([]byte(`
buildvariants:
- name: my-build-variant
  display_name: my-build-variant
  run_on:
    - some-distro
  tasks:
    - my-task
tasks:
- name: my-task`), latestVersionParserProject))
	latestVersionParserProject.Id = latestVersion.Id
	s.Require().NoError(latestVersionParserProject.Insert(s.ctx))

	u := &user.DBUser{
		Id: evergreen.ParentPatchUser,
	}
	s.NoError(u.Insert(s.ctx))

	projectRef, err := model.FindBranchProjectRef(s.ctx, s.project)
	s.Require().NotNil(projectRef)
	s.NoError(err)

	s.Empty(p.Triggers.ChildPatches)
	s.Error(processTriggerAliases(s.ctx, p, projectRef, s.env, []string{"patch-alias"}, ""), "should error if no tasks/variants match")
	s.Len(p.Triggers.ChildPatches, 1)

	dbPatch, err := patch.FindOneId(s.ctx, p.Id.Hex())
	s.NoError(err)
	s.Equal(p.Triggers.ChildPatches, dbPatch.Triggers.ChildPatches)
}

func (s *PatchIntentUnitsSuite) TestProcessTriggerAliasesWithInadequatePermissions() {
	roleManager := s.env.RoleManager()
	childProjScope := gimlet.Scope{
		ID:        "childProjScope4",
		Type:      evergreen.ProjectResourceType,
		Resources: []string{"childProj"},
	}
	s.Require().NoError(roleManager.AddScope(s.ctx, childProjScope))

	childProjRole := gimlet.Role{
		ID:          "childProj_viewer",
		Scope:       childProjScope.ID,
		Permissions: gimlet.Permissions{evergreen.PermissionProjectSettings: evergreen.ProjectSettingsView.Value},
	}
	s.Require().NoError(roleManager.UpdateRole(s.ctx, childProjRole))

	testUser := &user.DBUser{
		Id: "test-user-no-permissions",
	}
	s.Require().NoError(testUser.Insert(s.ctx))
	s.Require().NoError(testUser.AddRole(s.ctx, childProjRole.ID))

	p := &patch.Patch{
		Id:      mgobson.NewObjectId(),
		Project: s.project,
		Author:  testUser.Id,
		Githash: s.hash,
	}
	s.NoError(p.Insert(s.ctx))
	pp := &model.ParserProject{
		Id: p.Id.Hex(),
	}
	s.NoError(pp.Insert(s.ctx))

	latestVersion := model.Version{
		Id:         "childProj-some-version-4",
		Identifier: "childProj",
		Requester:  evergreen.RepotrackerVersionRequester,
	}
	s.Require().NoError(latestVersion.Insert(s.ctx))

	latestVersionParserProject := &model.ParserProject{}
	s.Require().NoError(util.UnmarshalYAMLWithFallback([]byte(`
buildvariants:
- name: my-build-variant
  display_name: my-build-variant
  run_on:
    - some-distro
  tasks:
    - my-task
tasks:
- name: my-task`), latestVersionParserProject))
	latestVersionParserProject.Id = latestVersion.Id
	s.Require().NoError(latestVersionParserProject.Insert(s.ctx))

	projectRef, err := model.FindBranchProjectRef(s.ctx, s.project)
	s.Require().NotNil(projectRef)
	s.NoError(err)

	s.Empty(p.Triggers.ChildPatches)

	err = processTriggerAliases(s.ctx, p, projectRef, s.env, []string{"patch-alias"}, "")
	s.Error(err, "should error when user doesn't have adequate permissions")
	s.Contains(err.Error(), "not authorized to submit patches on child project")

	s.Empty(p.Triggers.ChildPatches)

	dbPatch, err := patch.FindOneId(s.ctx, p.Id.Hex())
	s.NoError(err)
	s.Empty(dbPatch.Triggers.ChildPatches)
}

func TestSetGithubPRProjectSettings(t *testing.T) {
	trunkPR := thirdparty.GithubPatch{
		PRNumber:   2,
		HeadOwner:  "evergreen-ci",
		HeadBranch: thirdparty.TrunkMergeQueueTestBranchPrefix + "pr-1/0d4f0f6a",
		Author:     thirdparty.TrunkGitHubAppLogin,
	}
	otherPR := thirdparty.GithubPatch{PRNumber: 1, HeadOwner: "octocat", HeadBranch: "feature", Author: "octocat"}
	for tName, tCase := range map[string]struct {
		trunkEnabled             *bool
		githubPatchData          thirdparty.GithubPatch
		expectedMergeQueueTestPR bool
	}{
		"TrunkEnabledAndTrunkPRIsMergeQueueTestPRWithoutChildPatches": {
			trunkEnabled:             utility.TruePtr(),
			githubPatchData:          trunkPR,
			expectedMergeQueueTestPR: true,
		},
		"TrunkDisabledAndTrunkPRIsNotMergeQueueTestPR": {
			trunkEnabled:    utility.FalsePtr(),
			githubPatchData: trunkPR,
		},
		"TrunkUnsetAndTrunkPRIsNotMergeQueueTestPR": {
			githubPatchData: trunkPR,
		},
		"TrunkEnabledAndOtherPRIsNotMergeQueueTestPR": {
			trunkEnabled:    utility.TruePtr(),
			githubPatchData: otherPR,
		},
	} {
		t.Run(tName, func(t *testing.T) {
			patchDoc := &patch.Patch{GithubPatchData: tCase.githubPatchData}
			pRef := &model.ProjectRef{
				CommitQueue:            model.CommitQueueParams{TrunkEnabled: tCase.trunkEnabled},
				GithubPRTriggerAliases: []string{"child"},
			}
			setGithubPRProjectSettings(patchDoc, pRef)
			assert.Equal(t, tCase.expectedMergeQueueTestPR, patchDoc.GithubPatchData.MergeQueueTestPR)
			if tCase.expectedMergeQueueTestPR {
				assert.Empty(t, patchDoc.Triggers.Aliases)
			} else {
				assert.Equal(t, []string{"child"}, patchDoc.Triggers.Aliases)
			}
		})
	}
}

func TestSetGitHubPatchingError(t *testing.T) {
	for tName, tCase := range map[string]struct {
		err      error
		expected string
	}{
		"IncludeFetchGitHubServerErrorShouldSetGitHubInternalError": {
			err:      errors.Wrapf(thirdparty.APIRequestError{StatusCode: http.StatusBadGateway, Message: "Server Error"}, "%s: retrieving file for include 'foo.yml'", model.LoadProjectError),
			expected: GitHubInternalError,
		},
		"LoadProjectErrorShouldSetInvalidConfig": {
			err:      errors.Wrap(errors.New("yaml: line 3: mapping values are not allowed"), model.LoadProjectError),
			expected: InvalidConfig,
		},
		"TranslateProjectConfigErrorShouldSetInvalidConfig": {
			err:      errors.Wrap(errors.New("unknown field"), model.TranslateProjectConfigError),
			expected: InvalidConfig,
		},
		"EmptyConfigErrorShouldSetEmptyConfig": {
			err:      errors.New(model.EmptyConfigurationError),
			expected: EmptyConfig,
		},
		"UnrecognizedErrorShouldNotSetGitHubError": {
			err:      errors.New("something else"),
			expected: "",
		},
	} {
		t.Run(tName, func(t *testing.T) {
			j := &patchIntentProcessor{}
			assert.Equal(t, tCase.err, j.setGitHubPatchingError(tCase.err))
			assert.Equal(t, tCase.expected, j.gitHubError)
		})
	}
}

func TestMakeMergeQueueDescription(t *testing.T) {
	mergeGroup := thirdparty.GithubMergeGroup{
		HeadSHA:    "0e312ffabcdefghijklmnop",
		HeadCommit: "I'm a commit!",
		BaseSHA:    "abcdef0123456789deadbeef",
	}
	assert.Equal(t,
		"GitHub Merge Queue: I'm a commit! (0e312ff) [merge-base abcdef0]",
		makeMergeQueueDescription(mergeGroup))
}

func TestMakeMergeQueueDescriptionOmitsMergeBaseWhenEmpty(t *testing.T) {
	mergeGroup := thirdparty.GithubMergeGroup{HeadSHA: "0e312ffabcdefghijklmnop", HeadCommit: "I'm a commit!"}
	assert.Equal(t, "GitHub Merge Queue: I'm a commit! (0e312ff)", makeMergeQueueDescription(mergeGroup))
}

func TestGroupTriggerDefinitions(t *testing.T) {
	// childContexts creates a child patch for each group of definitions, in
	// order, and returns each child's GitHub status context by alias.
	childContexts := func(t *testing.T, definitions []patch.PatchTriggerDefinition) map[string]string {
		parent := &patch.Patch{Id: mgobson.NewObjectId()}
		var children []patch.Patch
		var aliases []string
		for _, group := range groupTriggerDefinitions(definitions) {
			require.NotEmpty(t, group)
			child := patch.Patch{
				Id:       mgobson.NewObjectId(),
				Project:  group[0].ChildProject,
				Triggers: patch.TriggerInfo{ParentPatch: parent.Id.Hex()},
			}
			children = append(children, child)
			aliases = append(aliases, group[0].Alias)
			parent.Triggers.ChildPatches = append(parent.Triggers.ChildPatches, child.Id.Hex())
		}
		contexts := map[string]string{}
		for i, child := range children {
			githubContext, err := patch.GetGithubContextForChildPatch(child.Project, parent, &child, children)
			require.NoError(t, err)
			contexts[aliases[i]] = githubContext
		}
		return contexts
	}

	for name, tc := range map[string]struct {
		definitions []patch.PatchTriggerDefinition
		expected    map[string]string
	}{
		"ChildrenOfDifferentProjectsShouldNotBeNumbered": {
			definitions: []patch.PatchTriggerDefinition{
				{Alias: "pine", ChildProject: "Pine"},
				{Alias: "spruce", ChildProject: "Spruce"},
			},
			expected: map[string]string{
				"pine":   "evergreen/downstream/Pine",
				"spruce": "evergreen/downstream/Spruce",
			},
		},
		"ChildrenOfSameProjectShouldBeNumberedWithinThatProject": {
			definitions: []patch.PatchTriggerDefinition{
				{Alias: "pine", ChildProject: "Pine"},
				{Alias: "spruce", ChildProject: "Spruce"},
				{Alias: "pine-on-failure", ChildProject: "Pine", Status: evergreen.VersionFailed},
			},
			expected: map[string]string{
				"pine":            "evergreen/downstream/Pine",
				"spruce":          "evergreen/downstream/Spruce",
				"pine-on-failure": "evergreen/downstream/Pine/2",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			reversed := slices.Clone(tc.definitions)
			slices.Reverse(reversed)
			// Grouping used to iterate over a map, so repeat to make sure the
			// contexts don't depend on the order of the groups.
			for range 20 {
				assert.Equal(t, tc.expected, childContexts(t, tc.definitions))
				assert.Equal(t, tc.expected, childContexts(t, reversed))
			}
		})
	}
}

func (s *PatchIntentUnitsSuite) TestFilterOutIgnoredVariants() {
	testCases := []struct {
		name                    string
		patchDoc                *patch.Patch
		project                 *model.Project
		expectedIgnoredVariants []string
		expectedVariantsTasks   int
		expectedBuildVariants   int
		expectedTasks           int
		expectedVariantNames    []string
		expectedTaskNames       []string
		// expectedVariantTasks, when set, asserts the exact tasks kept for each
		// named variant regardless of variant ordering.
		expectedVariantTasks map[string][]string
		// expectedVariantDisplayTasks, when set, asserts the exact display tasks
		// kept for each named variant regardless of variant ordering.
		expectedVariantDisplayTasks map[string][]string
	}{
		{
			name: "NonGitHubPRPatch",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				VariantsTasks: []patch.VariantTasks{
					{Variant: "variant1", Tasks: []string{"task1"}},
					{Variant: "variant2", Tasks: []string{"task2"}},
				},
				BuildVariants: []string{"variant1", "variant2"},
				Tasks:         []string{"task1", "task2"},
			},
			project: &model.Project{
				Identifier: s.project,
				BuildVariants: model.BuildVariants{
					{Name: "variant1", Paths: []string{"src/**"}},
					{Name: "variant2", Paths: []string{"docs/**"}},
				},
			},
			expectedIgnoredVariants: []string{},
			expectedVariantsTasks:   2,
			expectedBuildVariants:   2,
			expectedTasks:           2,
		},
		{
			name: "NoChangedFiles",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:  123,
					BaseOwner: "owner",
					BaseRepo:  "repo",
					HeadOwner: "contributor",
					HeadRepo:  "repo",
				},
				VariantsTasks: []patch.VariantTasks{
					{Variant: "variant1", Tasks: []string{"task1"}},
				},
				BuildVariants: []string{"variant1"},
				Tasks:         []string{"task1"},
			},
			project: &model.Project{
				Identifier: s.project,
				BuildVariants: model.BuildVariants{
					{Name: "variant1", Paths: []string{"src/**"}},
				},
			},
			expectedIgnoredVariants: []string{},
			expectedVariantsTasks:   1,
			expectedBuildVariants:   1,
			expectedTasks:           1,
		},
		{
			name: "VariantsWithoutPaths",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:  123,
					BaseOwner: "owner",
					BaseRepo:  "repo",
					HeadOwner: "contributor",
					HeadRepo:  "repo",
				},
				Patches: []patch.ModulePatch{
					{
						PatchSet: patch.PatchSet{
							Summary: []thirdparty.Summary{
								{Name: "docs/README.md", Additions: 1, Deletions: 0},
							},
						},
					},
				},
				VariantsTasks: []patch.VariantTasks{
					{Variant: "variant1", Tasks: []string{"task1"}},
					{Variant: "variant2", Tasks: []string{"task2"}},
				},
				BuildVariants: []string{"variant1", "variant2"},
				Tasks:         []string{"task1", "task2"},
			},
			project: &model.Project{
				Identifier: s.project,
				BuildVariants: model.BuildVariants{
					{Name: "variant1"}, // No paths specified
					{Name: "variant2"}, // No paths specified
				},
			},
			expectedIgnoredVariants: []string{},
			expectedVariantsTasks:   2,
			expectedBuildVariants:   2,
			expectedTasks:           2,
		},
		{
			name: "SomeVariantsFiltered",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:  123,
					BaseOwner: "owner",
					BaseRepo:  "repo",
					HeadOwner: "contributor",
					HeadRepo:  "repo",
				},
				Patches: []patch.ModulePatch{
					{
						PatchSet: patch.PatchSet{
							Summary: []thirdparty.Summary{
								{Name: "src/main.go", Additions: 5, Deletions: 2},
								{Name: "src/util.go", Additions: 3, Deletions: 1},
							},
						},
					},
				},
				VariantsTasks: []patch.VariantTasks{
					{Variant: "frontend", Tasks: []string{"frontend-test"}},
					{Variant: "backend", Tasks: []string{"backend-test"}},
					{Variant: "docs", Tasks: []string{"docs-build"}},
				},
				BuildVariants: []string{"frontend", "backend", "docs"},
				Tasks:         []string{"frontend-test", "backend-test", "docs-build"},
			},
			project: &model.Project{
				Identifier: s.project,
				BuildVariants: model.BuildVariants{
					{Name: "frontend", Paths: []string{"frontend/**", "shared/**"}},
					{Name: "backend", Paths: []string{"src/**", "shared/**"}},
					{Name: "docs", Paths: []string{"docs/**"}},
				},
			},
			expectedIgnoredVariants: []string{"frontend", "docs"},
			expectedVariantsTasks:   1,
			expectedBuildVariants:   1,
			expectedTasks:           1,
			expectedVariantNames:    []string{"backend"},
			expectedTaskNames:       []string{"backend-test"},
		},
		{
			name: "AllVariantsFiltered",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:  123,
					BaseOwner: "owner",
					BaseRepo:  "repo",
					HeadOwner: "contributor",
					HeadRepo:  "repo",
				},
				Patches: []patch.ModulePatch{
					{
						PatchSet: patch.PatchSet{
							Summary: []thirdparty.Summary{
								{Name: "unrelated/file.txt", Additions: 1, Deletions: 0},
							},
						},
					},
				},
				VariantsTasks: []patch.VariantTasks{
					{Variant: "frontend", Tasks: []string{"frontend-test"}},
					{Variant: "backend", Tasks: []string{"backend-test"}},
				},
				BuildVariants: []string{"frontend", "backend"},
				Tasks:         []string{"frontend-test", "backend-test"},
			},
			project: &model.Project{
				Identifier: s.project,
				BuildVariants: model.BuildVariants{
					{Name: "frontend", Paths: []string{"frontend/**"}},
					{Name: "backend", Paths: []string{"src/**"}},
				},
			},
			expectedIgnoredVariants: []string{"frontend", "backend"},
			expectedVariantsTasks:   0,
			expectedBuildVariants:   0,
			expectedTasks:           0,
		},
		{
			name: "WithDisplayTasks",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:  123,
					BaseOwner: "owner",
					BaseRepo:  "repo",
					HeadOwner: "contributor",
					HeadRepo:  "repo",
				},
				Patches: []patch.ModulePatch{
					{
						PatchSet: patch.PatchSet{
							Summary: []thirdparty.Summary{
								{Name: "src/main.go", Additions: 5, Deletions: 2},
							},
						},
					},
				},
				VariantsTasks: []patch.VariantTasks{
					{
						Variant: "backend",
						Tasks:   []string{"unit-test"},
						DisplayTasks: []patch.DisplayTask{
							{Name: "test-suite", ExecTasks: []string{"unit-test", "integration-test"}},
						},
					},
				},
				BuildVariants: []string{"backend"},
				Tasks:         []string{"unit-test", "test-suite"},
			},
			project: &model.Project{
				Identifier: s.project,
				BuildVariants: model.BuildVariants{
					{Name: "backend", Paths: []string{"src/**"}},
				},
			},
			expectedIgnoredVariants: []string{},
			expectedVariantsTasks:   1,
			expectedBuildVariants:   1,
			expectedTasks:           2,
			expectedTaskNames:       []string{"unit-test", "test-suite"},
		},
		{
			name: "MissingBuildVariant",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:  123,
					BaseOwner: "owner",
					BaseRepo:  "repo",
					HeadOwner: "contributor",
					HeadRepo:  "repo",
				},
				Patches: []patch.ModulePatch{
					{
						PatchSet: patch.PatchSet{
							Summary: []thirdparty.Summary{
								{Name: "docs/README.md", Additions: 1, Deletions: 0},
							},
						},
					},
				},
				VariantsTasks: []patch.VariantTasks{
					{Variant: "nonexistent", Tasks: []string{"task1"}},
				},
				BuildVariants: []string{"nonexistent"},
				Tasks:         []string{"task1"},
			},
			project: &model.Project{
				Identifier:    s.project,
				BuildVariants: model.BuildVariants{}, // No build variants defined
			},
			expectedIgnoredVariants: []string{},
			expectedVariantsTasks:   1,
			expectedBuildVariants:   1,
			expectedTasks:           1,
			expectedVariantNames:    []string{"nonexistent"},
			expectedTaskNames:       []string{"task1"},
		},
		{
			name: "VariantWithNegatedPathRunsIfOtherFilesChanged",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:  123,
					BaseOwner: "owner",
					BaseRepo:  "repo",
					HeadOwner: "contributor",
					HeadRepo:  "repo",
				},
				Patches: []patch.ModulePatch{
					{
						PatchSet: patch.PatchSet{
							Summary: []thirdparty.Summary{
								{Name: "evergreen.yml", Additions: 1, Deletions: 0},
							},
						},
					},
				},
				VariantsTasks: []patch.VariantTasks{
					{Variant: "backend", Tasks: []string{"backend-test"}},
				},
				BuildVariants: []string{"backend"},
				Tasks:         []string{"backend-test"},
			},
			project: &model.Project{
				Identifier: s.project,
				BuildVariants: model.BuildVariants{
					{Name: "backend", Paths: []string{"!README.md"}},
				},
			},
			expectedIgnoredVariants: []string{},
			expectedVariantsTasks:   1,
			expectedBuildVariants:   1,
			expectedTasks:           1,
		},
		{
			name: "MergeQueueWithDisabledMergeQueuePathFiltering",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubMergeData: thirdparty.GithubMergeGroup{
					Org:        "owner",
					Repo:       "repo",
					HeadBranch: "gh-readonly-queue/main/pr-123-abc123",
					HeadSHA:    "abc123",
				},
				Patches: []patch.ModulePatch{
					{
						PatchSet: patch.PatchSet{
							Summary: []thirdparty.Summary{
								{Name: "unrelated/file.txt", Additions: 1, Deletions: 0},
							},
						},
					},
				},
				VariantsTasks: []patch.VariantTasks{
					{Variant: "backend", Tasks: []string{"backend-test"}},
					{Variant: "frontend", Tasks: []string{"frontend-test"}},
				},
				BuildVariants: []string{"backend", "frontend"},
				Tasks:         []string{"backend-test", "frontend-test"},
			},
			project: &model.Project{
				Identifier:                     s.project,
				DisableMergeQueuePathFiltering: true,
				BuildVariants: model.BuildVariants{
					{Name: "backend", Paths: []string{"src/**"}},
					{Name: "frontend", Paths: []string{"frontend/**"}},
				},
			},
			// All variants should be kept because DisableMergeQueuePathFiltering is true.
			expectedIgnoredVariants: []string{},
			expectedVariantsTasks:   2,
			expectedBuildVariants:   2,
			expectedTasks:           2,
		},
		{
			name: "TrunkMergeQueueTestPRWithDisabledMergeQueuePathFiltering",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:         123,
					BaseOwner:        "owner",
					BaseRepo:         "repo",
					HeadOwner:        "owner",
					HeadRepo:         "repo",
					HeadBranch:       thirdparty.TrunkMergeQueueTestBranchPrefix + "pr-1/0d4f0f6a",
					Author:           thirdparty.TrunkGitHubAppLogin,
					MergeQueueTestPR: true,
				},
				Patches: []patch.ModulePatch{
					{
						PatchSet: patch.PatchSet{
							Summary: []thirdparty.Summary{
								{Name: "unrelated/file.txt", Additions: 1, Deletions: 0},
							},
						},
					},
				},
				VariantsTasks: []patch.VariantTasks{
					{Variant: "backend", Tasks: []string{"backend-test"}},
					{Variant: "frontend", Tasks: []string{"frontend-test"}},
				},
				BuildVariants: []string{"backend", "frontend"},
				Tasks:         []string{"backend-test", "frontend-test"},
			},
			project: &model.Project{
				Identifier:                     s.project,
				DisableMergeQueuePathFiltering: true,
				BuildVariants: model.BuildVariants{
					{Name: "backend", Paths: []string{"src/**"}},
					{Name: "frontend", Paths: []string{"frontend/**"}},
				},
			},
			// Trunk runs follow the merge queue path filtering settings.
			expectedIgnoredVariants: []string{},
			expectedVariantsTasks:   2,
			expectedBuildVariants:   2,
			expectedTasks:           2,
		},
		{
			name: "CrossVariantDependencyIntoIgnoredVariantIsPreserved",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:  123,
					BaseOwner: "owner",
					BaseRepo:  "repo",
					HeadOwner: "contributor",
					HeadRepo:  "repo",
				},
				Patches: []patch.ModulePatch{
					{
						PatchSet: patch.PatchSet{
							Summary: []thirdparty.Summary{
								{Name: "docs/README.md", Additions: 1, Deletions: 0},
							},
						},
					},
				},
				VariantsTasks: []patch.VariantTasks{
					{Variant: "bvA", Tasks: []string{"taskA", "taskX"}},
					{Variant: "bvB", Tasks: []string{"taskB"}},
				},
				BuildVariants: []string{"bvA", "bvB"},
				Tasks:         []string{"taskA", "taskX", "taskB"},
			},
			project: &model.Project{
				Identifier: s.project,
				Tasks: []model.ProjectTask{
					{Name: "taskA"},
					{Name: "taskX"},
					{Name: "taskB"},
				},
				BuildVariants: model.BuildVariants{
					{
						Name:  "bvA",
						Paths: []string{"src/**"},
						Tasks: []model.BuildVariantTaskUnit{
							{Name: "taskA", Variant: "bvA"},
							{Name: "taskX", Variant: "bvA"},
						},
					},
					{
						Name: "bvB",
						Tasks: []model.BuildVariantTaskUnit{
							{Name: "taskB", Variant: "bvB", DependsOn: []model.TaskUnitDependency{
								{Name: "taskA", Variant: "bvA"},
							}},
						},
					},
				},
			},
			// Only taskA is depended on, so taskX in the path-filtered bvA is
			// still dropped while taskA is reinstated.
			expectedIgnoredVariants: []string{},
			expectedVariantsTasks:   2,
			expectedBuildVariants:   2,
			expectedTasks:           2,
			expectedVariantTasks: map[string][]string{
				"bvA": {"taskA"},
				"bvB": {"taskB"},
			},
		},
		{
			name: "TransitiveCrossVariantDependencyIntoIgnoredVariantPreserved",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:  123,
					BaseOwner: "owner",
					BaseRepo:  "repo",
					HeadOwner: "contributor",
					HeadRepo:  "repo",
				},
				Patches: []patch.ModulePatch{
					{
						PatchSet: patch.PatchSet{
							Summary: []thirdparty.Summary{
								{Name: "docs/README.md", Additions: 1, Deletions: 0},
							},
						},
					},
				},
				VariantsTasks: []patch.VariantTasks{
					{Variant: "bvA", Tasks: []string{"taskA"}},
					{Variant: "bvB", Tasks: []string{"taskB"}},
					{Variant: "bvC", Tasks: []string{"taskC"}},
				},
				BuildVariants: []string{"bvA", "bvB", "bvC"},
				Tasks:         []string{"taskA", "taskB", "taskC"},
			},
			project: &model.Project{
				Identifier: s.project,
				Tasks: []model.ProjectTask{
					{Name: "taskA"},
					{Name: "taskB"},
					{Name: "taskC"},
				},
				BuildVariants: model.BuildVariants{
					{
						Name: "bvA",
						Tasks: []model.BuildVariantTaskUnit{
							{Name: "taskA", Variant: "bvA", DependsOn: []model.TaskUnitDependency{
								{Name: "taskB", Variant: "bvB"},
							}},
						},
					},
					{
						Name:  "bvB",
						Paths: []string{"lib/**"},
						Tasks: []model.BuildVariantTaskUnit{
							{Name: "taskB", Variant: "bvB", DependsOn: []model.TaskUnitDependency{
								{Name: "taskC", Variant: "bvC"},
							}},
						},
					},
					{
						Name:  "bvC",
						Paths: []string{"src/**"},
						Tasks: []model.BuildVariantTaskUnit{
							{Name: "taskC", Variant: "bvC"},
						},
					},
				},
			},
			// taskA depends on taskB (bvB) which depends on taskC (bvC); both
			// path-filtered variants must be reinstated transitively.
			expectedIgnoredVariants: []string{},
			expectedVariantsTasks:   3,
			expectedBuildVariants:   3,
			expectedTasks:           3,
			expectedVariantTasks: map[string][]string{
				"bvA": {"taskA"},
				"bvB": {"taskB"},
				"bvC": {"taskC"},
			},
		},
		{
			name: "DisplayTaskPreservedForCrossVariantDependencyIntoIgnoredVariant",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:  123,
					BaseOwner: "owner",
					BaseRepo:  "repo",
					HeadOwner: "contributor",
					HeadRepo:  "repo",
				},
				Patches: []patch.ModulePatch{
					{
						PatchSet: patch.PatchSet{
							Summary: []thirdparty.Summary{
								{Name: "docs/README.md", Additions: 1, Deletions: 0},
							},
						},
					},
				},
				VariantsTasks: []patch.VariantTasks{
					{
						Variant: "bvA",
						Tasks:   []string{"unit-test", "integration-test"},
						DisplayTasks: []patch.DisplayTask{
							{Name: "suite", ExecTasks: []string{"unit-test", "integration-test"}},
						},
					},
					{Variant: "bvB", Tasks: []string{"taskB"}},
				},
				BuildVariants: []string{"bvA", "bvB"},
				Tasks:         []string{"unit-test", "integration-test", "taskB", "suite"},
			},
			project: &model.Project{
				Identifier: s.project,
				Tasks: []model.ProjectTask{
					{Name: "unit-test"},
					{Name: "integration-test"},
					{Name: "taskB"},
				},
				BuildVariants: model.BuildVariants{
					{
						Name:  "bvA",
						Paths: []string{"src/**"},
						Tasks: []model.BuildVariantTaskUnit{
							{Name: "unit-test", Variant: "bvA"},
							{Name: "integration-test", Variant: "bvA"},
						},
						DisplayTasks: []patch.DisplayTask{
							{Name: "suite", ExecTasks: []string{"unit-test", "integration-test"}},
						},
					},
					{
						Name: "bvB",
						Tasks: []model.BuildVariantTaskUnit{
							{Name: "taskB", Variant: "bvB", DependsOn: []model.TaskUnitDependency{
								{Name: "unit-test", Variant: "bvA"},
							}},
						},
					},
				},
			},
			// taskB depends on unit-test, which is grouped under the "suite"
			// display task, so the display task wrapper is preserved even though
			// integration-test is dropped.
			expectedIgnoredVariants: []string{},
			expectedVariantsTasks:   2,
			expectedBuildVariants:   2,
			// patchDoc.Tasks keeps unit-test (reinstated), taskB, and the "suite"
			// display task, dropping the unneeded integration-test.
			expectedTasks: 3,
			expectedVariantTasks: map[string][]string{
				"bvA": {"unit-test"},
				"bvB": {"taskB"},
			},
			expectedVariantDisplayTasks: map[string][]string{
				"bvA": {"suite"},
				"bvB": {},
			},
		},
		{
			name: "IgnoredVariantWithNoDependentsStillIgnored",
			patchDoc: &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: s.project,
				Author:  s.user,
				Githash: s.hash,
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:  123,
					BaseOwner: "owner",
					BaseRepo:  "repo",
					HeadOwner: "contributor",
					HeadRepo:  "repo",
				},
				Patches: []patch.ModulePatch{
					{
						PatchSet: patch.PatchSet{
							Summary: []thirdparty.Summary{
								{Name: "src/main.go", Additions: 1, Deletions: 0},
							},
						},
					},
				},
				VariantsTasks: []patch.VariantTasks{
					{Variant: "bvA", Tasks: []string{"taskA"}},
					{Variant: "bvB", Tasks: []string{"taskB"}},
				},
				BuildVariants: []string{"bvA", "bvB"},
				Tasks:         []string{"taskA", "taskB"},
			},
			project: &model.Project{
				Identifier: s.project,
				Tasks: []model.ProjectTask{
					{Name: "taskA"},
					{Name: "taskB"},
				},
				BuildVariants: model.BuildVariants{
					{
						Name:  "bvA",
						Paths: []string{"src/**"},
						Tasks: []model.BuildVariantTaskUnit{
							{Name: "taskA", Variant: "bvA"},
						},
					},
					{
						Name:  "bvB",
						Paths: []string{"docs/**"},
						Tasks: []model.BuildVariantTaskUnit{
							{Name: "taskB", Variant: "bvB"},
						},
					},
				},
			},
			// bvB has no changed files matching its paths and nothing depends on
			// taskB, so it is still ignored.
			expectedIgnoredVariants: []string{"bvB"},
			expectedVariantsTasks:   1,
			expectedBuildVariants:   1,
			expectedTasks:           1,
			expectedVariantNames:    []string{"bvA"},
			expectedTaskNames:       []string{"taskA"},
		},
	}

	for _, tc := range testCases {
		s.T().Run(tc.name, func(t *testing.T) {
			j := &patchIntentProcessor{}
			ctx := t.Context()
			ignoredVariants := j.filterOutIgnoredVariants(ctx, tc.patchDoc, tc.project)

			assert.Equal(t, tc.expectedIgnoredVariants, ignoredVariants)
			assert.Len(t, tc.patchDoc.VariantsTasks, tc.expectedVariantsTasks)
			assert.Len(t, tc.patchDoc.BuildVariants, tc.expectedBuildVariants)
			assert.Len(t, tc.patchDoc.Tasks, tc.expectedTasks)

			if tc.expectedVariantNames != nil {
				actualVariantNames := make([]string, len(tc.patchDoc.VariantsTasks))
				for i, vt := range tc.patchDoc.VariantsTasks {
					actualVariantNames[i] = vt.Variant
				}
				assert.Equal(t, tc.expectedVariantNames, actualVariantNames)
			}

			if tc.expectedTaskNames != nil {
				assert.Equal(t, tc.expectedTaskNames, tc.patchDoc.Tasks)
			}

			if tc.expectedVariantTasks != nil {
				actualVariantTasks := map[string][]string{}
				for _, vt := range tc.patchDoc.VariantsTasks {
					actualVariantTasks[vt.Variant] = vt.Tasks
				}
				assert.Len(t, actualVariantTasks, len(tc.expectedVariantTasks))
				for variant, expectedTasks := range tc.expectedVariantTasks {
					assert.ElementsMatch(t, expectedTasks, actualVariantTasks[variant], "variant '%s'", variant)
				}
			}

			if tc.expectedVariantDisplayTasks != nil {
				actualDisplayTasks := map[string][]string{}
				for _, vt := range tc.patchDoc.VariantsTasks {
					for _, dt := range vt.DisplayTasks {
						actualDisplayTasks[vt.Variant] = append(actualDisplayTasks[vt.Variant], dt.Name)
					}
				}
				for variant, expectedDisplayTasks := range tc.expectedVariantDisplayTasks {
					assert.ElementsMatch(t, expectedDisplayTasks, actualDisplayTasks[variant], "variant '%s'", variant)
				}
			}
		})
	}
}

func TestGitHubStatusRuleTarget(t *testing.T) {
	projectRef := &model.ProjectRef{
		Owner:  "project-owner",
		Repo:   "project-repo",
		Branch: "project-branch",
	}

	t.Run("MergeQueuePatchUsesMergeQueueRepository", func(t *testing.T) {
		j := &patchIntentProcessor{IntentType: patch.GithubMergeIntentType}
		patchDoc := &patch.Patch{
			GithubMergeData: thirdparty.GithubMergeGroup{
				Org:        "merge-owner",
				Repo:       "merge-repo",
				BaseBranch: "merge-base-branch",
			},
		}

		owner, repo, branch := j.gitHubStatusRuleTarget(patchDoc, projectRef)
		assert.Equal(t, "merge-owner", owner)
		assert.Equal(t, "merge-repo", repo)
		assert.Equal(t, "merge-base-branch", branch)
	})

	t.Run("GitHubPRPatchUsesExistingPRTarget", func(t *testing.T) {
		j := &patchIntentProcessor{IntentType: patch.GithubIntentType}
		patchDoc := &patch.Patch{
			GithubPatchData: thirdparty.GithubPatch{
				BaseOwner: "pr-owner",
				BaseRepo:  "pr-repo",
			},
		}

		owner, repo, branch := j.gitHubStatusRuleTarget(patchDoc, projectRef)
		assert.Equal(t, "pr-owner", owner)
		assert.Equal(t, "project-repo", repo)
		assert.Equal(t, "project-branch", branch)
	})
}

func TestCreateGitHubMergeSubscriptionTargetsMergeGroupForChildPatches(t *testing.T) {
	ctx := t.Context()
	require.NoError(t, db.ClearCollections(event.SubscriptionsCollection, evergreen.ConfigCollection))
	t.Cleanup(func() {
		assert.NoError(t, db.ClearCollections(event.SubscriptionsCollection, evergreen.ConfigCollection))
	})
	require.NoError(t, evergreen.SetServiceFlags(ctx, evergreen.ServiceFlags{GithubStatusAPIDisabled: true}))

	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))

	patchID := mgobson.NewObjectId()
	childIDs := []string{mgobson.NewObjectId().Hex(), mgobson.NewObjectId().Hex()}
	p := &patch.Patch{
		Id: patchID,
		GithubMergeData: thirdparty.GithubMergeGroup{
			Org:        "merge-owner",
			Repo:       "merge-repo",
			BaseBranch: "main",
			HeadSHA:    "merge-head-sha",
		},
		Triggers: patch.TriggerInfo{ChildPatches: childIDs},
	}
	j := &patchIntentProcessor{PatchID: patchID, env: env}

	require.NoError(t, j.createGitHubMergeSubscription(ctx, p))

	subs := []event.Subscription{}
	require.NoError(t, db.FindAllQ(ctx, event.SubscriptionsCollection, db.Query(bson.M{}), &subs))
	// The parent has a patch and a build subscription, plus one per child.
	require.Len(t, subs, 2+len(childIDs))

	var foundChildIDs []string
	for _, sub := range subs {
		require.Equal(t, event.GithubMergeSubscriberType, sub.Subscriber.Type)
		target, ok := sub.Subscriber.Target.(*event.GithubMergeSubscriber)
		require.True(t, ok)
		assert.Equal(t, "merge-owner", target.Owner)
		assert.Equal(t, "merge-repo", target.Repo)
		assert.Equal(t, "merge-head-sha", target.Ref)
		if target.ChildId == "" {
			continue
		}
		foundChildIDs = append(foundChildIDs, target.ChildId)
		assert.Equal(t, target.ChildId, sub.Filter.ID)
		assert.Equal(t, event.ResourceTypePatch, sub.ResourceType)
		assert.Equal(t, event.TriggerOutcome, sub.Trigger)
	}
	assert.ElementsMatch(t, childIDs, foundChildIDs)
}

func TestIsGitHubUserAuthorizedForCI(t *testing.T) {
	origInOrg, origWrite, origApp := githubUserInOrganization, githubUserHasWritePermission, appAuthorizedForOrg
	t.Cleanup(func() {
		githubUserInOrganization, githubUserHasWritePermission, appAuthorizedForOrg = origInOrg, origWrite, origApp
	})
	mockGitHub := func(inOrg, hasWrite, appAuthorized bool, appChecked *bool) {
		githubUserInOrganization = func(context.Context, string, string) (bool, error) { return inOrg, nil }
		githubUserHasWritePermission = func(context.Context, string, string, string) (bool, error) { return hasWrite, nil }
		appAuthorizedForOrg = func(context.Context, string, int) (bool, error) {
			if appChecked != nil {
				*appChecked = true
			}
			return appAuthorized, nil
		}
	}
	user := func(login string, id int64, userType string) *github.User {
		return &github.User{Login: utility.ToStringPtr(login), ID: utility.ToInt64Ptr(id), Type: utility.ToStringPtr(userType)}
	}

	t.Run("NilUserIsRefused", func(t *testing.T) {
		mockGitHub(true, true, true, nil)
		authorized, err := IsGitHubUserAuthorizedForCI(t.Context(), "mongodb", "evergreen-ci", "evergreen", nil)
		require.NoError(t, err)
		assert.False(t, authorized)
	})
	t.Run("OrgMemberIsAuthorized", func(t *testing.T) {
		mockGitHub(true, false, false, nil)
		authorized, err := IsGitHubUserAuthorizedForCI(t.Context(), "mongodb", "evergreen-ci", "evergreen", user("member", 1, "User"))
		require.NoError(t, err)
		assert.True(t, authorized)
	})
	t.Run("WriteCollaboratorIsAuthorized", func(t *testing.T) {
		mockGitHub(false, true, false, nil)
		authorized, err := IsGitHubUserAuthorizedForCI(t.Context(), "mongodb", "evergreen-ci", "evergreen", user("collaborator", 1, "User"))
		require.NoError(t, err)
		assert.True(t, authorized)
	})
	t.Run("TriageUserIsRefused", func(t *testing.T) {
		appChecked := false
		mockGitHub(false, false, true, &appChecked)
		authorized, err := IsGitHubUserAuthorizedForCI(t.Context(), "mongodb", "evergreen-ci", "evergreen", user("triager", 1, "User"))
		require.NoError(t, err)
		assert.False(t, authorized)
		assert.False(t, appChecked, "app authorization should only be checked for bots")
	})
	t.Run("OrgInstalledAppIsAuthorized", func(t *testing.T) {
		mockGitHub(false, false, true, nil)
		authorized, err := IsGitHubUserAuthorizedForCI(t.Context(), "mongodb", "evergreen-ci", "evergreen", user("some-app[bot]", 123456, "Bot"))
		require.NoError(t, err)
		assert.True(t, authorized)
	})
	t.Run("UnknownAppIsRefused", func(t *testing.T) {
		mockGitHub(false, false, false, nil)
		authorized, err := IsGitHubUserAuthorizedForCI(t.Context(), "mongodb", "evergreen-ci", "evergreen", user("some-app[bot]", 123456, "Bot"))
		require.NoError(t, err)
		assert.False(t, authorized)
	})
	t.Run("WritePermissionLookupFailureIsUnauthorized", func(t *testing.T) {
		mockGitHub(false, false, false, nil)
		githubUserHasWritePermission = func(context.Context, string, string, string) (bool, error) {
			return false, errors.New("GitHub API unavailable")
		}
		authorized, err := IsGitHubUserAuthorizedForCI(t.Context(), "mongodb", "evergreen-ci", "evergreen", user("collaborator", 1, "User"))
		assert.NoError(t, err)
		assert.False(t, authorized)
	})
}

func TestCreateGitHubSubscriptionsOnlyNotifiesForRequiredVariants(t *testing.T) {
	for tName, tCase := range map[string]struct {
		requiredContexts []string
		notifiedVariants []string
		ignoredVariants  []string
	}{
		"NoRequiredContextsShouldNotifyForEveryVariant": {
			notifiedVariants: []string{"ubuntu", "windows"},
		},
		"RequiredVariantsShouldOnlyNotifyForThoseVariants": {
			requiredContexts: []string{"evergreen", "evergreen/ubuntu", "evergreen/rhel.8"},
			notifiedVariants: []string{"ubuntu", "rhel.8"},
			ignoredVariants:  []string{"windows", "rhel88", "ubuntu-arm"},
		},
		"OnlyDefaultContextShouldNotNotifyForAnyVariant": {
			requiredContexts: []string{"evergreen"},
			ignoredVariants:  []string{"ubuntu", "windows"},
		},
	} {
		t.Run(tName, func(t *testing.T) {
			ctx := t.Context()
			require.NoError(t, db.ClearCollections(event.SubscriptionsCollection))
			t.Cleanup(func() {
				assert.NoError(t, db.ClearCollections(event.SubscriptionsCollection))
			})

			patchID := mgobson.NewObjectId()
			p := &patch.Patch{
				Id: patchID,
				GithubPatchData: thirdparty.GithubPatch{
					BaseOwner:              "owner",
					BaseRepo:               "repo",
					PRNumber:               1,
					HeadHash:               "head-hash",
					RequiredStatusContexts: tCase.requiredContexts,
				},
			}
			j := &patchIntentProcessor{PatchID: patchID}
			require.NoError(t, j.createGitHubSubscriptions(ctx, p))

			buildSubsForVariant := func(variant string) []event.Subscription {
				subs, err := event.FindSubscriptionsByAttributes(ctx, event.ResourceTypeBuild, event.Attributes{
					Object:       []string{event.ObjectBuild},
					InVersion:    []string{patchID.Hex()},
					BuildVariant: []string{variant},
				})
				require.NoError(t, err)
				return subs
			}
			for _, variant := range tCase.notifiedVariants {
				assert.Len(t, buildSubsForVariant(variant), 1, variant)
			}
			for _, variant := range tCase.ignoredVariants {
				assert.Empty(t, buildSubsForVariant(variant), variant)
			}
		})
	}
}

func TestIsUserAuthorized(t *testing.T) {
	t.Run("ForkPRExternalCollaboratorPermissionChecksBaseRepository", func(t *testing.T) {
		originalGitHubUserInOrganization := githubUserInOrganization
		originalAppAuthorizedForOrg := appAuthorizedForOrg
		originalGitHubUserHasWritePermission := githubUserHasWritePermission
		originalGetGitHubUserByID := getGitHubUserByID
		t.Cleanup(func() {
			githubUserInOrganization = originalGitHubUserInOrganization
			appAuthorizedForOrg = originalAppAuthorizedForOrg
			githubUserHasWritePermission = originalGitHubUserHasWritePermission
			getGitHubUserByID = originalGetGitHubUserByID
		})
		getGitHubUserByID = func(ctx context.Context, userID int) (*github.User, error) {
			assert.Equal(t, 12345, userID)
			return &github.User{ID: utility.ToInt64Ptr(int64(userID)), Login: utility.ToStringPtr("external-user"), Type: utility.ToStringPtr("User")}, nil
		}

		githubUserInOrganization = func(ctx context.Context, org, username string) (bool, error) {
			assert.Equal(t, "required-org", org)
			assert.Equal(t, "external-user", username)
			return false, nil
		}
		appAuthorizedForOrg = func(ctx context.Context, org string, userID int) (bool, error) {
			t.Fatal("regular users must not be checked as GitHub Apps")
			return false, nil
		}

		var checkedOwner, checkedRepo string
		githubUserHasWritePermission = func(ctx context.Context, owner, repo, username string) (bool, error) {
			checkedOwner = owner
			checkedRepo = repo
			assert.Equal(t, "external-user", username)
			return owner == "base-owner" && repo == "base-repo", nil
		}

		j := &patchIntentProcessor{}
		patchDoc := &patch.Patch{
			GithubPatchData: thirdparty.GithubPatch{
				BaseOwner: "base-owner",
				BaseRepo:  "base-repo",
				HeadOwner: "fork-owner",
				HeadRepo:  "fork-repo",
				PRNumber:  123,
				Author:    "external-user",
				AuthorUID: 12345,
			},
		}

		authorized, err := j.isUserAuthorized(t.Context(), patchDoc, "required-org")

		assert.NoError(t, err)
		assert.True(t, authorized)
		assert.Equal(t, "base-owner", checkedOwner)
		assert.Equal(t, "base-repo", checkedRepo)
	})

	t.Run("ExternalForkAuthorWithoutAccessIsUnauthorized", func(t *testing.T) {
		originalGitHubUserInOrganization := githubUserInOrganization
		originalAppAuthorizedForOrg := appAuthorizedForOrg
		originalGitHubUserHasWritePermission := githubUserHasWritePermission
		originalGetGitHubUserByID := getGitHubUserByID
		t.Cleanup(func() {
			githubUserInOrganization = originalGitHubUserInOrganization
			appAuthorizedForOrg = originalAppAuthorizedForOrg
			githubUserHasWritePermission = originalGitHubUserHasWritePermission
			getGitHubUserByID = originalGetGitHubUserByID
		})
		getGitHubUserByID = func(ctx context.Context, userID int) (*github.User, error) {
			return &github.User{ID: utility.ToInt64Ptr(int64(userID)), Login: utility.ToStringPtr("external-user"), Type: utility.ToStringPtr("User")}, nil
		}

		githubUserInOrganization = func(ctx context.Context, org, username string) (bool, error) {
			return false, nil
		}
		appAuthorizedForOrg = func(ctx context.Context, org string, userID int) (bool, error) {
			return false, nil
		}
		var checkedOwner, checkedRepo string
		githubUserHasWritePermission = func(ctx context.Context, owner, repo, username string) (bool, error) {
			checkedOwner = owner
			checkedRepo = repo
			return false, nil
		}

		j := &patchIntentProcessor{}
		patchDoc := &patch.Patch{
			GithubPatchData: thirdparty.GithubPatch{
				BaseOwner: "base-owner",
				BaseRepo:  "base-repo",
				HeadOwner: "fork-owner",
				HeadRepo:  "fork-repo",
				PRNumber:  123,
				Author:    "external-user",
				AuthorUID: 12345,
			},
		}

		authorized, err := j.isUserAuthorized(t.Context(), patchDoc, "required-org")

		assert.NoError(t, err)
		assert.False(t, authorized)
		assert.Equal(t, "base-owner", checkedOwner)
		assert.Equal(t, "base-repo", checkedRepo)
	})

	t.Run("AutoAuthorizesDependabot", func(t *testing.T) {
		originalGitHubUserInOrganization := githubUserInOrganization
		originalAppAuthorizedForOrg := appAuthorizedForOrg
		originalGitHubUserHasWritePermission := githubUserHasWritePermission
		originalGetGitHubUserByID := getGitHubUserByID
		t.Cleanup(func() {
			githubUserInOrganization = originalGitHubUserInOrganization
			appAuthorizedForOrg = originalAppAuthorizedForOrg
			githubUserHasWritePermission = originalGitHubUserHasWritePermission
			getGitHubUserByID = originalGetGitHubUserByID
		})
		getGitHubUserByID = func(ctx context.Context, userID int) (*github.User, error) {
			return &github.User{ID: utility.ToInt64Ptr(int64(userID)), Login: utility.ToStringPtr("dependabot[bot]"), Type: utility.ToStringPtr("Bot")}, nil
		}
		var consultedFallback bool
		githubUserInOrganization = func(ctx context.Context, org, username string) (bool, error) {
			consultedFallback = true
			return false, nil
		}
		appAuthorizedForOrg = func(ctx context.Context, org string, userID int) (bool, error) {
			consultedFallback = true
			return false, nil
		}
		githubUserHasWritePermission = func(ctx context.Context, owner, repo, username string) (bool, error) {
			consultedFallback = true
			return false, nil
		}

		j := &patchIntentProcessor{}
		patchDoc := &patch.Patch{
			GithubPatchData: thirdparty.GithubPatch{
				BaseOwner: "base-owner",
				BaseRepo:  "base-repo",
				HeadOwner: "base-owner",
				HeadRepo:  "base-repo",
				PRNumber:  123,
				Author:    "untrusted-name",
				AuthorUID: thirdparty.GitHubDependabotUserID,
			},
		}

		authorized, err := j.isUserAuthorized(t.Context(), patchDoc, "required-org")

		assert.NoError(t, err)
		assert.True(t, authorized)
		assert.False(t, consultedFallback)
	})

	t.Run("DoesNotAutoAuthorizeForkDependabot", func(t *testing.T) {
		originalGitHubUserInOrganization := githubUserInOrganization
		originalAppAuthorizedForOrg := appAuthorizedForOrg
		originalGitHubUserHasWritePermission := githubUserHasWritePermission
		originalGetGitHubUserByID := getGitHubUserByID
		t.Cleanup(func() {
			githubUserInOrganization = originalGitHubUserInOrganization
			appAuthorizedForOrg = originalAppAuthorizedForOrg
			githubUserHasWritePermission = originalGitHubUserHasWritePermission
			getGitHubUserByID = originalGetGitHubUserByID
		})
		getGitHubUserByID = func(ctx context.Context, userID int) (*github.User, error) {
			return &github.User{ID: utility.ToInt64Ptr(int64(userID)), Login: utility.ToStringPtr("dependabot[bot]"), Type: utility.ToStringPtr("Bot")}, nil
		}
		githubUserInOrganization = func(ctx context.Context, org, username string) (bool, error) {
			return false, nil
		}
		appAuthorizedForOrg = func(ctx context.Context, org string, userID int) (bool, error) {
			return false, nil
		}
		var consultedWritePermission bool
		githubUserHasWritePermission = func(ctx context.Context, owner, repo, username string) (bool, error) {
			consultedWritePermission = true
			return false, nil
		}

		j := &patchIntentProcessor{}
		patchDoc := &patch.Patch{
			GithubPatchData: thirdparty.GithubPatch{
				BaseOwner: "base-owner",
				BaseRepo:  "base-repo",
				HeadOwner: "fork-owner",
				HeadRepo:  "fork-repo",
				PRNumber:  123,
				Author:    "untrusted-name",
				AuthorUID: thirdparty.GitHubDependabotUserID,
			},
		}

		authorized, err := j.isUserAuthorized(t.Context(), patchDoc, "required-org")

		assert.NoError(t, err)
		assert.False(t, authorized)
		assert.True(t, consultedWritePermission)
	})

	t.Run("MatchingStoredNameWithDifferentIDIsUnauthorized", func(t *testing.T) {
		originalGitHubUserInOrganization := githubUserInOrganization
		originalAppAuthorizedForOrg := appAuthorizedForOrg
		originalGitHubUserHasWritePermission := githubUserHasWritePermission
		originalGetGitHubUserByID := getGitHubUserByID
		t.Cleanup(func() {
			githubUserInOrganization = originalGitHubUserInOrganization
			appAuthorizedForOrg = originalAppAuthorizedForOrg
			githubUserHasWritePermission = originalGitHubUserHasWritePermission
			getGitHubUserByID = originalGetGitHubUserByID
		})

		getGitHubUserByID = func(ctx context.Context, userID int) (*github.User, error) {
			assert.Equal(t, 98765, userID)
			return &github.User{ID: utility.ToInt64Ptr(int64(userID)), Login: utility.ToStringPtr("untrusted-user"), Type: utility.ToStringPtr("User")}, nil
		}
		githubUserInOrganization = func(ctx context.Context, org, username string) (bool, error) {
			assert.Equal(t, "untrusted-user", username)
			return false, nil
		}
		appAuthorizedForOrg = func(ctx context.Context, org string, userID int) (bool, error) {
			t.Fatal("regular users must not be checked as GitHub Apps")
			return false, nil
		}
		githubUserHasWritePermission = func(ctx context.Context, owner, repo, username string) (bool, error) {
			assert.Equal(t, "untrusted-user", username)
			return false, nil
		}

		j := &patchIntentProcessor{}
		patchDoc := &patch.Patch{GithubPatchData: thirdparty.GithubPatch{
			BaseOwner: "base-owner",
			BaseRepo:  "base-repo",
			HeadOwner: "fork-owner",
			HeadRepo:  "fork-repo",
			Author:    "trusted-app[bot]",
			AuthorUID: 98765,
		}}

		authorized, err := j.isUserAuthorized(t.Context(), patchDoc, "required-org")
		assert.NoError(t, err)
		assert.False(t, authorized)
	})

	t.Run("MatchingStoredAppNameWithDifferentIDIsDeniedByAppCheck", func(t *testing.T) {
		originalGitHubUserInOrganization := githubUserInOrganization
		originalAppAuthorizedForOrg := appAuthorizedForOrg
		originalGitHubUserHasWritePermission := githubUserHasWritePermission
		originalGetGitHubUserByID := getGitHubUserByID
		t.Cleanup(func() {
			githubUserInOrganization = originalGitHubUserInOrganization
			appAuthorizedForOrg = originalAppAuthorizedForOrg
			githubUserHasWritePermission = originalGitHubUserHasWritePermission
			getGitHubUserByID = originalGetGitHubUserByID
		})

		getGitHubUserByID = func(ctx context.Context, userID int) (*github.User, error) {
			return &github.User{ID: utility.ToInt64Ptr(int64(userID)), Login: utility.ToStringPtr("trusted-app[bot]"), Type: utility.ToStringPtr("Bot")}, nil
		}
		githubUserInOrganization = func(ctx context.Context, org, username string) (bool, error) {
			return false, nil
		}
		appAuthorizedForOrg = func(ctx context.Context, org string, userID int) (bool, error) {
			assert.Equal(t, 98765, userID)
			return false, nil
		}
		githubUserHasWritePermission = func(ctx context.Context, owner, repo, username string) (bool, error) {
			return false, nil
		}

		j := &patchIntentProcessor{}
		patchDoc := &patch.Patch{GithubPatchData: thirdparty.GithubPatch{
			BaseOwner: "base-owner",
			BaseRepo:  "base-repo",
			HeadOwner: "fork-owner",
			HeadRepo:  "fork-repo",
			Author:    "trusted-app[bot]",
			AuthorUID: 98765,
		}}

		authorized, err := j.isUserAuthorized(t.Context(), patchDoc, "required-org")
		assert.NoError(t, err)
		assert.False(t, authorized)
	})

	t.Run("AppVerificationFailureFailsClosed", func(t *testing.T) {
		originalGitHubUserInOrganization := githubUserInOrganization
		originalAppAuthorizedForOrg := appAuthorizedForOrg
		originalGitHubUserHasWritePermission := githubUserHasWritePermission
		originalGetGitHubUserByID := getGitHubUserByID
		t.Cleanup(func() {
			githubUserInOrganization = originalGitHubUserInOrganization
			appAuthorizedForOrg = originalAppAuthorizedForOrg
			githubUserHasWritePermission = originalGitHubUserHasWritePermission
			getGitHubUserByID = originalGetGitHubUserByID
		})

		getGitHubUserByID = func(ctx context.Context, userID int) (*github.User, error) {
			return &github.User{ID: utility.ToInt64Ptr(int64(userID)), Login: utility.ToStringPtr("trusted-app[bot]"), Type: utility.ToStringPtr("Bot")}, nil
		}
		githubUserInOrganization = func(ctx context.Context, org, username string) (bool, error) {
			return false, nil
		}
		appAuthorizedForOrg = func(ctx context.Context, org string, userID int) (bool, error) {
			return false, errors.New("GitHub API unavailable")
		}
		githubUserHasWritePermission = func(ctx context.Context, owner, repo, username string) (bool, error) {
			t.Fatal("write permission must not be used after App verification fails")
			return true, nil
		}

		j := &patchIntentProcessor{}
		patchDoc := &patch.Patch{GithubPatchData: thirdparty.GithubPatch{
			BaseOwner: "base-owner",
			BaseRepo:  "base-repo",
			HeadOwner: "fork-owner",
			HeadRepo:  "fork-repo",
			AuthorUID: 98765,
		}}

		authorized, err := j.isUserAuthorized(t.Context(), patchDoc, "required-org")
		assert.Error(t, err)
		assert.False(t, authorized)
	})

	t.Run("MissingAuthorIDIsUnauthorized", func(t *testing.T) {
		j := &patchIntentProcessor{}
		authorized, err := j.isUserAuthorized(t.Context(), &patch.Patch{}, "required-org")
		assert.Error(t, err)
		assert.False(t, authorized)
	})
}

func TestResolveGitHubPRAuthor(t *testing.T) {
	originalGetGitHubUserByID := getGitHubUserByID
	t.Cleanup(func() {
		getGitHubUserByID = originalGetGitHubUserByID
	})

	t.Run("MissingAuthorIDErrors", func(t *testing.T) {
		resolvedUser, err := resolveGitHubPRAuthor(t.Context(), 0)
		assert.Error(t, err)
		assert.Nil(t, resolvedUser)
	})

	t.Run("LookupFailureErrors", func(t *testing.T) {
		getGitHubUserByID = func(ctx context.Context, userID int) (*github.User, error) {
			return nil, errors.New("GitHub API unavailable")
		}

		resolvedUser, err := resolveGitHubPRAuthor(t.Context(), 12345)
		assert.Error(t, err)
		assert.Nil(t, resolvedUser)
	})

	t.Run("MissingLoginErrors", func(t *testing.T) {
		getGitHubUserByID = func(ctx context.Context, userID int) (*github.User, error) {
			return &github.User{ID: utility.ToInt64Ptr(int64(userID))}, nil
		}

		resolvedUser, err := resolveGitHubPRAuthor(t.Context(), 12345)
		assert.Error(t, err)
		assert.Nil(t, resolvedUser)
	})

	t.Run("ResolvedAuthorReturnsUser", func(t *testing.T) {
		getGitHubUserByID = func(ctx context.Context, userID int) (*github.User, error) {
			return &github.User{ID: utility.ToInt64Ptr(int64(userID)), Login: utility.ToStringPtr("github-user")}, nil
		}

		resolvedUser, err := resolveGitHubPRAuthor(t.Context(), 12345)
		assert.NoError(t, err)
		assert.Equal(t, "github-user", resolvedUser.GetLogin())
	})
}

func TestResolveCliPatchBaseRevision(t *testing.T) {
	env := &mock.Environment{}
	require.NoError(t, env.Configure(t.Context()))
	testutil.ConfigureIntegrationTest(t, env.Settings())

	const tagCommit = "da7cb3cbbce495e7bb66602d2c4cd79ae64ce668"
	projectRef := &model.ProjectRef{Id: "evergreen", Owner: "evergreen-ci", Repo: "evergreen"}

	t.Run("TagShouldResolveToCommit", func(t *testing.T) {
		sha, err := resolveCliPatchBaseRevision(t.Context(), projectRef, "v1")
		require.NoError(t, err)
		assert.Equal(t, tagCommit, sha)
	})
	t.Run("ShortSHAShouldFallBackToGitHubAPI", func(t *testing.T) {
		sha, err := resolveCliPatchBaseRevision(t.Context(), projectRef, tagCommit[:7])
		require.NoError(t, err)
		assert.Equal(t, tagCommit, sha)
	})
	t.Run("BranchShouldTakePrecedenceOverTagLikeGitHubAPI", func(t *testing.T) {
		// commit-queue-sandbox has both a branch and a tag named demo that
		// point to different commits.
		sandboxRef := &model.ProjectRef{Id: "commit-queue-sandbox", Owner: "evergreen-ci", Repo: "commit-queue-sandbox"}
		sha, err := resolveCliPatchBaseRevision(t.Context(), sandboxRef, "demo")
		require.NoError(t, err)

		commit, err := thirdparty.GetCommitEvent(t.Context(), sandboxRef.Owner, sandboxRef.Repo, "demo", nil)
		require.NoError(t, err)
		assert.Equal(t, commit.GetSHA(), sha)
	})
	t.Run("NonexistentRefShouldError", func(t *testing.T) {
		_, err := resolveCliPatchBaseRevision(t.Context(), projectRef, "nonexistent-ref")
		assert.Error(t, err)
	})
}

func (s *PatchIntentUnitsSuite) TestAddLabelTriggeredChildPatches() {
	s.Require().NoError(db.ClearCollections(evergreen.ScopeCollection, evergreen.RoleCollection))
	roleManager := s.env.RoleManager()
	s.Require().NoError(roleManager.AddScope(s.ctx, gimlet.Scope{
		ID:        "childProjLabelScope",
		Type:      evergreen.ProjectResourceType,
		Resources: []string{"childProj"},
	}))
	s.Require().NoError(roleManager.UpdateRole(s.ctx, gimlet.Role{
		ID:          "childProj_label_patcher",
		Scope:       "childProjLabelScope",
		Permissions: gimlet.Permissions{evergreen.PermissionPatches: evergreen.PatchSubmit.Value},
	}))
	s.Require().NoError((&user.DBUser{Id: evergreen.GithubPatchUser}).AddRole(s.ctx, "childProj_label_patcher"))
	s.Require().NoError((&user.DBUser{Id: evergreen.ParentPatchUser}).Insert(s.ctx))

	childVersion := model.Version{
		Id:         "childProj-label-version",
		Identifier: "childProj",
		Requester:  evergreen.RepotrackerVersionRequester,
	}
	s.Require().NoError(childVersion.Insert(s.ctx))
	childParserProject := &model.ParserProject{}
	s.Require().NoError(util.UnmarshalYAMLWithFallback([]byte(`
buildvariants:
- name: my-build-variant
  display_name: my-build-variant
  run_on:
    - some-distro
  tasks:
    - my-task
tasks:
- name: my-task`), childParserProject))
	childParserProject.Id = childVersion.Id
	s.Require().NoError(childParserProject.Insert(s.ctx))
	s.Require().NoError((&model.ProjectAlias{
		ProjectID: "childProj",
		Alias:     "childProj-patch-alias",
		Task:      "my-task",
		Variant:   "my-build-variant",
	}).Upsert(s.ctx))

	baseProjectRef, err := model.FindBranchProjectRef(s.ctx, s.project)
	s.Require().NoError(err)
	s.Require().NotNil(baseProjectRef)
	baseProjectRef.GithubPRTriggerAliases = []string{"patch-alias", "e2e-alias"}

	for _, tc := range []struct {
		name              string
		aliasStatus       string
		childPatchAlias   string
		parentStatus      string
		aborted           bool
		hasUnfinishedTask bool
		labels            []string
		expectErr         bool
		expectChild       bool
		expectedWaitOn    string
		expectFinalized   bool
	}{
		{name: "RunningParentSubscribesChildToParentOutcome", aliasStatus: evergreen.VersionSucceeded, parentStatus: evergreen.VersionStarted, labels: []string{"e2e"}, expectChild: true, expectedWaitOn: evergreen.VersionSucceeded},
		{name: "FinishedParentWithMatchingStatusRunsChildImmediately", aliasStatus: model.AllStatuses, parentStatus: evergreen.VersionFailed, labels: []string{"e2e"}, expectChild: true, expectedWaitOn: model.AllStatuses, expectFinalized: true},
		{name: "FinishedParentWithNonMatchingStatusSkipsAlias", aliasStatus: evergreen.VersionSucceeded, parentStatus: evergreen.VersionFailed, labels: []string{"e2e"}},
		{name: "AbortedParentSkipsAlias", aliasStatus: model.AllStatuses, parentStatus: evergreen.VersionFailed, aborted: true, labels: []string{"e2e"}},
		{name: "AbortedParentSkipsAliasWithoutWaitOnStatus", parentStatus: evergreen.VersionFailed, aborted: true, labels: []string{"e2e"}},
		{name: "FinishedParentWithNewTasksWaitsOnParentOutcome", aliasStatus: evergreen.VersionSucceeded, parentStatus: evergreen.VersionSucceeded, hasUnfinishedTask: true, labels: []string{"e2e"}, expectChild: true, expectedWaitOn: evergreen.VersionSucceeded},
		{name: "FailedChildPatchErrorsAndRemovesAliasAndChild", parentStatus: evergreen.VersionStarted, childPatchAlias: "nonexistent-alias", labels: []string{"e2e"}, expectErr: true},
	} {
		s.Run(tc.name, func() {
			projectRef := *baseProjectRef
			projectRef.PatchTriggerAliases = append(slices.Clone(baseProjectRef.PatchTriggerAliases), patch.PatchTriggerDefinition{
				Alias:          "e2e-alias",
				ChildProject:   "childProj",
				Status:         tc.aliasStatus,
				RequiredLabels: []string{"e2e"},
				TaskSpecifiers: []patch.TaskSpecifier{{PatchAlias: cmp.Or(tc.childPatchAlias, "childProj-patch-alias")}},
			})
			p := &patch.Patch{
				Id:              mgobson.NewObjectId(),
				Project:         s.project,
				Author:          evergreen.GithubPatchUser,
				Githash:         s.hash,
				Status:          tc.parentStatus,
				GithubPatchData: s.githubPatchData,
				Triggers:        patch.TriggerInfo{Aliases: []string{"patch-alias"}},
			}
			p.Version = p.Id.Hex()
			s.Require().NoError(p.Insert(s.ctx))
			v := &model.Version{Id: p.Version, Status: tc.parentStatus, Aborted: tc.aborted}
			s.Require().NoError(v.Insert(s.ctx))
			if tc.hasUnfinishedTask {
				s.Require().NoError((&task.Task{Id: "label-added-" + v.Id, Version: v.Id, Activated: true, Status: evergreen.TaskUndispatched}).Insert(s.ctx))
			}

			err := addLabelTriggeredChildPatches(s.ctx, s.env, p, &projectRef, tc.labels)
			if tc.expectErr {
				s.Error(err)
			} else {
				s.NoError(err)
			}

			dbPatch, err := patch.FindOneId(s.ctx, p.Id.Hex())
			s.Require().NoError(err)
			s.Require().NotNil(dbPatch)
			if !tc.expectChild {
				s.Equal([]string{"patch-alias"}, dbPatch.Triggers.Aliases, "alias should run if the PR is labeled again")
				s.Empty(dbPatch.Triggers.ChildPatches)
				return
			}

			s.ElementsMatch([]string{"patch-alias", "e2e-alias"}, dbPatch.Triggers.Aliases)
			s.Require().Len(dbPatch.Triggers.ChildPatches, 1)
			childID := dbPatch.Triggers.ChildPatches[0]
			intent, err := patch.FindIntent(s.ctx, childID, patch.TriggerIntentType)
			s.Require().NoError(err)
			triggerIntent, ok := intent.(*patch.TriggerIntent)
			s.Require().True(ok)
			s.Equal(tc.expectedWaitOn, triggerIntent.ParentStatus)

			childSubs, err := event.FindSubscriptionsByAttributes(s.ctx, event.ResourceTypePatch, event.Attributes{ID: []string{childID}})
			s.Require().NoError(err)
			s.Require().Len(childSubs, 1)
			s.Equal(event.GithubPullRequestSubscriberType, childSubs[0].Subscriber.Type)
			parentSubs, err := event.FindSubscriptionsByAttributes(s.ctx, event.ResourceTypePatch, event.Attributes{ID: []string{p.Id.Hex()}})
			s.Require().NoError(err)
			s.Require().Len(parentSubs, 1)
			s.Equal(event.RunChildPatchSubscriberType, parentSubs[0].Subscriber.Type)
			childPatch, err := patch.FindOneId(s.ctx, childID)
			s.Require().NoError(err)
			s.Require().NotNil(childPatch)
			s.Equal(tc.expectFinalized, childPatch.Version != "")

			s.Require().NoError(addLabelTriggeredChildPatches(s.ctx, s.env, dbPatch, &projectRef, tc.labels))
			dbPatch, err = patch.FindOneId(s.ctx, p.Id.Hex())
			s.Require().NoError(err)
			s.Require().NotNil(dbPatch)
			s.Len(dbPatch.Triggers.ChildPatches, 1, "labeling the PR again should not start another child patch")
		})
	}
}
