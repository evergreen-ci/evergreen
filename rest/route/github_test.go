package route

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/rest/data"
	restModel "github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/evergreen/units"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/amboy"
	"github.com/mongodb/amboy/queue"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.mongodb.org/mongo-driver/bson"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type GithubWebhookRouteSuite struct {
	sc                     *data.DBConnector
	mockSc                 *data.MockGitHubConnector
	rm                     gimlet.RouteHandler
	mockRm                 gimlet.RouteHandler
	canceler               context.CancelFunc
	conf                   *evergreen.Settings
	prBody                 []byte
	pushBody               []byte
	commitQueueCommentBody []byte
	retryCommentBody       []byte
	patchCommentBody       []byte
	h                      *githubHookApi
	mock                   *githubHookApi
	queue                  amboy.Queue
	env                    evergreen.Environment
	suite.Suite
}

func (s *GithubWebhookRouteSuite) SetupSuite() {
	ctx, cancel := context.WithCancel(context.Background())
	s.canceler = cancel

	env := &mock.Environment{}
	s.Require().NoError(env.Configure(ctx))
	s.env = env
	s.NotNil(s.env.Settings())
	s.NotEmpty(s.env.Settings().GithubWebhookSecret)

	s.conf = testutil.TestConfig()
	s.NotNil(s.conf)
	testutil.ConfigureIntegrationTest(s.T(), s.conf)
}

func (s *GithubWebhookRouteSuite) TearDownSuite() {
	s.canceler()
}

func (s *GithubWebhookRouteSuite) SetupTest() {
	s.NoError(db.Clear(model.ProjectRefCollection))

	s.queue = s.env.LocalQueue()
	s.mockSc = &data.MockGitHubConnector{
		MockGitHubConnectorImpl: data.MockGitHubConnectorImpl{},
	}

	s.rm = makeGithubHooksRoute(s.sc, s.queue, []byte(s.conf.GithubWebhookSecret), s.env.Settings())
	s.mockRm = makeGithubHooksRoute(s.mockSc, s.queue, []byte(s.conf.GithubWebhookSecret), s.env.Settings())

	var err error
	s.prBody, err = os.ReadFile(filepath.Join(testutil.GetDirectoryOfFile(), "testdata", "pull_request.json"))
	s.NoError(err)
	s.Len(s.prBody, 32977)
	s.pushBody, err = os.ReadFile(filepath.Join(testutil.GetDirectoryOfFile(), "testdata", "push_event.json"))
	s.NoError(err)
	s.Len(s.pushBody, 7378)
	s.commitQueueCommentBody, err = os.ReadFile(filepath.Join(testutil.GetDirectoryOfFile(), "testdata", "commit_queue_comment_event.json"))
	s.NoError(err)
	s.Len(s.commitQueueCommentBody, 11494)
	s.retryCommentBody, err = os.ReadFile(filepath.Join(testutil.GetDirectoryOfFile(), "testdata", "retry_comment_event.json"))
	s.NoError(err)
	s.Len(s.retryCommentBody, 11468)
	s.patchCommentBody, err = os.ReadFile(filepath.Join(testutil.GetDirectoryOfFile(), "testdata", "patch_comment_event.json"))
	s.NoError(err)
	s.Len(s.patchCommentBody, 11468)

	var ok bool
	s.h, ok = s.rm.Factory().(*githubHookApi)
	s.True(ok)
	s.mock, ok = s.mockRm.Factory().(*githubHookApi)
	s.True(ok)
}

func TestGithubWebhookRouteSuite(t *testing.T) {
	s := new(GithubWebhookRouteSuite)

	suite.Run(t, s)
}

func (s *GithubWebhookRouteSuite) TestAddIntentAndFailsWithDuplicate() {
	s.NoError(db.ClearCollections(model.ProjectRefCollection, patch.IntentCollection))

	doc := &model.ProjectRef{
		Owner:            "evergreen-ci",
		Repo:             "evergreen",
		Branch:           "main",
		Enabled:          true,
		BatchTime:        10,
		Id:               "ident0",
		PRTestingEnabled: utility.TruePtr(),
	}
	s.NoError(doc.Insert(s.T().Context()))
	event, err := github.ParseWebHook("pull_request", s.prBody)
	s.NotNil(event)
	s.NoError(err)

	s.h.event = event
	s.h.msgID = "1"

	resp := s.h.Run(s.T().Context())
	s.Equal(http.StatusOK, resp.Status())
	count, err := db.CountQ(s.T().Context(), patch.IntentCollection, db.Query(bson.M{}))
	s.NoError(err)
	s.Equal(1, count)

	intent, err := patch.FindIntent(s.T().Context(), "1", patch.GithubIntentType)
	s.NoError(err)
	s.Require().NotNil(intent)
	patchDoc := intent.NewPatch()
	s.Equal("ZackarySantana", patchDoc.GithubPatchData.Author)

	resp = s.h.Run(s.T().Context())
	s.NotEqual(http.StatusOK, resp.Status())
	count, err = db.CountQ(s.T().Context(), patch.IntentCollection, db.Query(bson.M{}))
	s.NoError(err)
	s.Equal(1, count)
}

func (s *GithubWebhookRouteSuite) TestMergeWhenReadyAddsIntentOnlyForUntestedHead() {
	s.Require().NoError(db.ClearCollections(model.ProjectRefCollection, patch.IntentCollection, patch.Collection))

	doc := &model.ProjectRef{
		Owner:            "evergreen-ci",
		Repo:             "evergreen",
		Branch:           "main",
		Enabled:          true,
		BatchTime:        10,
		Id:               "ident0",
		PRTestingEnabled: utility.TruePtr(),
	}
	s.Require().NoError(doc.Insert(s.T().Context()))
	event, err := github.ParseWebHook("pull_request", s.prBody)
	s.Require().NoError(err)
	prEvent, ok := event.(*github.PullRequestEvent)
	s.Require().True(ok)
	prEvent.Action = utility.ToStringPtr(githubActionAutoMergeEnabled)

	// The opened webhook for the PR was lost, so its head commit has no patch.
	s.h.event = prEvent
	s.h.msgID = "merge-when-ready-1"
	resp := s.h.Run(s.T().Context())
	s.Equal(http.StatusOK, resp.Status())
	count, err := db.CountQ(s.T().Context(), patch.IntentCollection, db.Query(bson.M{}))
	s.NoError(err)
	s.Equal(1, count)

	// A patch for the head commit is now on the way, so nothing more is added.
	s.h.msgID = "merge-when-ready-2"
	resp = s.h.Run(s.T().Context())
	s.Equal(http.StatusOK, resp.Status())
	count, err = db.CountQ(s.T().Context(), patch.IntentCollection, db.Query(bson.M{}))
	s.NoError(err)
	s.Equal(1, count)
}

func (s *GithubWebhookRouteSuite) TestParseAndValidateFailsWithoutSignature() {
	ctx := context.Background()
	secret := []byte(s.conf.GithubWebhookSecret)
	req, err := makeRequest("1", "pull_request", s.prBody, secret)
	s.NoError(err)
	req.Header.Del("X-Hub-Signature")

	err = s.h.Parse(ctx, req)
	s.Equal("pull_request", s.h.eventType)
	s.Error(err)
}

func (s *GithubWebhookRouteSuite) TestParseAndValidate() {
	ctx := context.Background()
	secret := []byte(s.conf.GithubWebhookSecret)
	req, err := makeRequest("1", "pull_request", s.prBody, secret)
	req = setGitHubPayload(req, s.prBody)
	s.NoError(err)

	err = s.h.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.h.event)
	s.Equal("pull_request", s.h.eventType)
	s.Equal("1", s.h.msgID)

	req, err = makeRequest("2", "push", s.pushBody, secret)
	req = setGitHubPayload(req, s.pushBody)
	s.NoError(err)
	s.NotNil(req)

	err = s.h.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.h.event)
	s.Equal("push", s.h.eventType)
	s.Equal("2", s.h.msgID)

	req, err = makeRequest("3", "issue_comment", s.commitQueueCommentBody, secret)
	req = setGitHubPayload(req, s.commitQueueCommentBody)
	s.NoError(err)
	s.NotNil(req)

	err = s.h.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.h.event)
	s.Equal("issue_comment", s.h.eventType)
	s.Equal("3", s.h.msgID)
}

func makeRequest(uid, event string, body, secret []byte) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodPost, "http://example.com/rest/v2/hooks/github", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	signature, err := util.CalculateHMACHash(secret, body)
	if err != nil {
		return nil, err
	}

	req.Header.Add("Content-type", "application/json")
	req.Header.Add("X-Github-Event", event)
	req.Header.Add("X-GitHub-Delivery", uid)
	req.Header.Add("X-Hub-Signature", signature)
	return req, nil
}

func (s *GithubWebhookRouteSuite) TestPushEventTriggersRepoTracker() {
	ref := &model.ProjectRef{
		Id:      "meh",
		Enabled: true,
		Owner:   "evergreen-ci",
		Repo:    "public-repo",
		Branch:  "changes",
	}
	s.Require().NoError(ref.Insert(s.T().Context()))
	event, err := github.ParseWebHook("push", s.pushBody)
	s.NotNil(event)
	s.NoError(err)

	s.h.event = event
	s.h.msgID = "1"

	ctx := context.Background()

	resp := s.h.Run(ctx)
	if s.NotNil(resp) {
		s.Equal(http.StatusOK, resp.Status())
	}
}

func (s *GithubWebhookRouteSuite) TestRetryCommentTrigger() {
	event, err := github.ParseWebHook("issue_comment", s.retryCommentBody)
	s.NoError(err)
	s.NotNil(event)

	issueComment, ok := event.(*github.IssueCommentEvent)
	s.True(ok)
	commentString := issueComment.Comment.GetBody()
	s.Equal(retryComment, commentString)

	s.True(triggersPatch(commentString))

	//test whitespace trimming
	s.True(triggersPatch("  evergreen retry "))
}

func (s *GithubWebhookRouteSuite) TestRefreshStatusTrigger() {
	s.True(triggersStatusRefresh(refreshStatusComment))
	s.False(triggersStatusRefresh(retryComment))

	//test whitespace trimming
	s.True(triggersStatusRefresh("  evergreen refresh "))
}

func (s *GithubWebhookRouteSuite) TestPatchCommentTrigger() {
	event, err := github.ParseWebHook("issue_comment", s.patchCommentBody)
	s.NoError(err)
	s.NotNil(event)

	issueComment, ok := event.(*github.IssueCommentEvent)
	s.True(ok)
	commentString := issueComment.Comment.GetBody()
	s.Equal(patchComment, commentString)

	s.True(triggersPatch(commentString))

	// test whitespace trimming
	s.True(triggersPatch("  evergreen patch "))

	// test --alias behavior
	s.True(triggersPatch(commentString))
	commentString = "  evergreen patch --alias patch-alias "
	s.True(triggersPatch(commentString))
	s.Equal(patch.ManualCaller, parsePRCommentForCaller(commentString))
	s.Equal("patch-alias", parsePRCommentForAlias(commentString))
}

func (s *GithubWebhookRouteSuite) TestCommentCleanup() {
	legacyStr := " \n Evergreen       \n  Merge \n It's me, hi, I'm the comment it's me \n "
	patchStr := " \n Evergreen       \n  Patch \n "
	retryStr := " \n Evergreen       \n  Retry \n "

	s.False(isPatchComment(retryStr))
	s.False(isRetryComment(legacyStr))

	s.True(isPatchComment(patchStr))
	s.True(isRetryComment(retryStr))
}

func (s *GithubWebhookRouteSuite) TestUnknownEventType() {
	var emptyPayload []byte
	event, err := github.ParseWebHook("unknown_type", emptyPayload)
	s.Error(err)
	s.Nil(event)

	s.h.event = event
	ctx := context.Background()
	resp := s.h.Run(ctx)
	if s.NotNil(resp) {
		s.Equal(http.StatusOK, resp.Status())
	}
}

func (s *GithubWebhookRouteSuite) TestCreateVersionForTag() {
	s.NoError(db.ClearCollections(model.ProjectRefCollection, model.VersionCollection, model.ProjectAliasCollection))
	tag := model.GitTag{
		Tag:    "release",
		Pusher: "release-bot",
	}
	s.mockSc.Aliases = []restModel.APIProjectAlias{
		{
			Alias:      utility.ToStringPtr(evergreen.GitTagAlias),
			GitTag:     utility.ToStringPtr("release"),
			RemotePath: utility.ToStringPtr("rest/route/testdata/release.yml"),
		},
	}
	pRef := model.ProjectRef{
		Id:                    "my-project",
		GitTagAuthorizedUsers: []string{"release-bot", "not-release-bot"},
		GitTagVersionsEnabled: utility.TruePtr(),
	}
	projectAlias := model.ProjectAlias{
		ProjectID:  "my-project",
		Alias:      evergreen.GitTagAlias,
		GitTag:     "release",
		RemotePath: "rest/route/testdata/release.yml",
	}
	s.NoError(pRef.Insert(s.T().Context()))
	s.NoError(projectAlias.Upsert(s.T().Context()))

	v, err := s.mock.createVersionForTag(context.Background(), pRef, nil, model.Revision{}, tag)
	s.NoError(err)
	s.NotNil(v)
}

func TestGetHelpTextFromProjects(t *testing.T) {
	prEnabledProject := model.ProjectRef{
		Id:               "prEnabled",
		Enabled:          true,
		PRTestingEnabled: utility.TruePtr(),
	}
	manualPRProject := model.ProjectRef{
		Id:                     "manualEnabled",
		Enabled:                true,
		ManualPRTestingEnabled: utility.TruePtr(),
	}
	prTestingDefaultProject := model.ProjectRef{
		Id:      "defaulted-project",
		Enabled: true,
	}
	disabledProject := model.ProjectRef{
		Id:      "disabled",
		Enabled: false,
	}
	repoRefWithPRTesting := &model.RepoRef{ProjectRef: model.ProjectRef{
		Id:                     "enabled",
		PRTestingEnabled:       utility.TruePtr(),
		ManualPRTestingEnabled: utility.TruePtr(),
	}}
	repoRefWithoutPRTesting := &model.RepoRef{ProjectRef: model.ProjectRef{
		Id:               "notEnabled",
		PRTestingEnabled: nil,
	}}

	for testCase, test := range map[string]func(*testing.T){
		"manualAndAutomaticPRTestingEnabled": func(t *testing.T) {
			pRefs := []model.ProjectRef{prEnabledProject, manualPRProject}
			helpText := getHelpTextFromProjects(nil, pRefs)
			assert.Contains(t, helpText, refreshStatusComment)
			assert.Contains(t, helpText, patchComment)
			assert.Contains(t, helpText, retryComment)
		},
		"manualPRTestingEnabled": func(t *testing.T) {
			pRefs := []model.ProjectRef{manualPRProject}
			helpText := getHelpTextFromProjects(nil, pRefs)
			assert.Contains(t, helpText, refreshStatusComment)
			assert.Contains(t, helpText, patchComment)
			assert.NotContains(t, helpText, retryComment)
		},
		"repoPRTestingEnabled": func(t *testing.T) {
			pRefs := []model.ProjectRef{prTestingDefaultProject}
			helpText := getHelpTextFromProjects(repoRefWithPRTesting, pRefs)
			assert.Contains(t, helpText, prTestingDefaultProject.CommitQueue.Message)
			assert.Contains(t, helpText, refreshStatusComment)
			assert.Contains(t, helpText, patchComment)
			assert.Contains(t, helpText, retryComment)
		},
		"repoNoTestingEnabled": func(t *testing.T) {
			pRefs := []model.ProjectRef{prTestingDefaultProject}
			helpText := getHelpTextFromProjects(repoRefWithoutPRTesting, pRefs)
			assert.Contains(t, helpText, prTestingDefaultProject.CommitQueue.Message)
			assert.NotContains(t, helpText, refreshStatusComment)
			assert.NotContains(t, helpText, patchComment)
			assert.NotContains(t, helpText, retryComment)
		},
		"repoPRTestingNotUsed": func(t *testing.T) {
			// We only use repo PR testing if there are no disabled projects.
			pRefs := []model.ProjectRef{disabledProject}
			helpText := getHelpTextFromProjects(repoRefWithPRTesting, pRefs)
			assert.NotContains(t, helpText, refreshStatusComment)
			assert.NotContains(t, helpText, patchComment)
			assert.NotContains(t, helpText, retryComment)
		},
	} {

		t.Run(testCase, test)
	}
}

func TestPRDef(t *testing.T) {
	assert.NoError(t, db.Clear(patch.Collection))
	owner := "owner"
	repo := "repo"
	patchId := mgobson.ObjectIdHex("5aeb4514f27e4f9984646d97")
	p := &patch.Patch{
		Id:      patchId,
		Project: "mci",
		GithubPatchData: thirdparty.GithubPatch{
			PRNumber:               5,
			BaseOwner:              owner,
			BaseRepo:               repo,
			RepeatPatchIdNextPatch: patchId.Hex(),
		},
	}
	assert.NoError(t, p.Insert(t.Context()))
	gh := &githubHookApi{sc: &data.MockGitHubConnector{}}
	err := gh.keepPRPatchDefinition(t.Context(), owner, repo, 5)
	assert.NoError(t, err)

	p, err = patch.FindOne(t.Context(), patch.ById(patchId))
	assert.NoError(t, err)
	assert.Equal(t, patchId.Hex(), p.GithubPatchData.RepeatPatchIdNextPatch)

	err = gh.resetPRPatchDefinition(t.Context(), owner, repo, 5)
	assert.NoError(t, err)

	p, err = patch.FindOne(t.Context(), patch.ById(patchId))
	assert.NoError(t, err)
	assert.Equal(t, "", p.GithubPatchData.RepeatPatchIdNextPatch)

}

// commentRecordingConnector records the comments added to PRs.
type commentRecordingConnector struct {
	data.MockGitHubConnector
	comments []string
}

func (c *commentRecordingConnector) AddCommentToPR(_ context.Context, _, _ string, _ int, comment string) error {
	c.comments = append(c.comments, comment)
	return nil
}

func TestPRDefRejectsMergeQueueTestPRs(t *testing.T) {
	owner := "owner"
	repo := "repo"
	for name, update := range map[string]func(ctx context.Context, gh *githubHookApi) error{
		"KeepDefinitionsIsRejected": func(ctx context.Context, gh *githubHookApi) error {
			return gh.keepPRPatchDefinition(ctx, owner, repo, 5)
		},
		"ResetDefinitionsIsRejected": func(ctx context.Context, gh *githubHookApi) error {
			return gh.resetPRPatchDefinition(ctx, owner, repo, 5)
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, db.Clear(patch.Collection))
			p := &patch.Patch{
				Id:      mgobson.NewObjectId(),
				Project: "mci",
				GithubPatchData: thirdparty.GithubPatch{
					PRNumber:               5,
					BaseOwner:              owner,
					BaseRepo:               repo,
					HeadOwner:              owner,
					HeadBranch:             thirdparty.TrunkMergeQueueTestBranchPrefix + "pr-1/0d4f0f6a",
					Author:                 thirdparty.TrunkGitHubAppLogin,
					MergeQueueTestPR:       true,
					RepeatPatchIdNextPatch: "previous_patch",
				},
			}
			require.NoError(t, p.Insert(t.Context()))
			sc := &commentRecordingConnector{}

			require.NoError(t, update(t.Context(), &githubHookApi{sc: sc}))
			assert.Equal(t, []string{mergeQueueTestPRDefinitionsComment}, sc.comments)

			dbPatch, err := patch.FindOneId(t.Context(), p.Id.Hex())
			require.NoError(t, err)
			require.NotNil(t, dbPatch)
			assert.Equal(t, "previous_patch", dbPatch.GithubPatchData.RepeatPatchIdNextPatch)
		})
	}
}

func TestHandleGitHubMergeGroup(t *testing.T) {
	org := "evergreen-ci"
	repo := "evergreen"
	branch := "main"
	baseRef := "refs/heads/main"
	baseSha := "d2a90288ad96adca4a7d0122d8d4fd1deb24db11"
	headRef := "refs/heads/gh-readonly-queue/main/pr-515-9cd8a2532bcddf58369aa82eb66ba88e2323c056"
	trueBool := true
	event := &github.MergeGroupEvent{
		Org: &github.Organization{
			Login: &org,
		},
		Repo: &github.Repository{
			Name: &repo,
		},
		MergeGroup: &github.MergeGroup{
			BaseRef: &baseRef,
			BaseSHA: &baseSha,
			HeadRef: &headRef,
		},
	}
	gh := &githubHookApi{}
	p := model.ProjectRef{
		Owner:   org,
		Repo:    repo,
		Branch:  branch,
		Enabled: true,
		CommitQueue: model.CommitQueueParams{
			Enabled: &trueBool,
		},
	}
	for testCase, test := range map[string]func(*testing.T){
		"githubMergeQueueSelected": func(t *testing.T) {
			p.CommitQueue.Enabled = utility.TruePtr()
			require.NoError(t, p.Insert(t.Context()))
			response := gh.handleMergeGroupChecksRequested(t.Context(), event)
			// check for error returned by GitHub merge queue handler
			str := fmt.Sprintf("%#v", response)
			assert.Contains(t, str, "message ID cannot be empty")
			assert.NotContains(t, str, "200")
		},
		"githubMergeQueueDisabled": func(t *testing.T) {
			p.CommitQueue.Enabled = utility.FalsePtr()
			require.NoError(t, p.Insert(t.Context()))
			response := gh.handleMergeGroupChecksRequested(t.Context(), event)
			assert.Nil(t, response)
		},
		"nonexistentProject": func(t *testing.T) {
			response := gh.handleMergeGroupChecksRequested(t.Context(), event)
			assert.Nil(t, response)
		},
	} {
		require.NoError(t, db.ClearCollections(model.ProjectRefCollection))
		t.Run(testCase, test)
	}
}

func TestHandleMergeGroupDestroyedCancelsPatches(t *testing.T) {
	ctx := t.Context()
	assert.NoError(t, db.ClearCollections(patch.Collection, model.VersionCollection, model.ProjectRefCollection))

	org := "mongodb"
	repo := "mongo"
	headSHA := "abc123"
	headRef := "refs/heads/gh-readonly-queue/main/pr-515-9cd8a2532bcddf58369aa82eb66ba88e2323c056"
	versionID := "version1"
	projectID := "my-project"
	reason := "dequeued"

	projectRef := &model.ProjectRef{
		Id:      projectID,
		Owner:   org,
		Repo:    repo,
		Enabled: true,
	}
	assert.NoError(t, projectRef.Insert(ctx))

	assert.NoError(t, db.Insert(ctx, model.VersionCollection, bson.M{
		"_id":    versionID,
		"status": evergreen.VersionStarted,
	}))

	patchDoc := patch.Patch{
		Id:      mgobson.NewObjectId(),
		Project: projectID,
		GithubMergeData: thirdparty.GithubMergeGroup{
			Org:     org,
			Repo:    repo,
			HeadSHA: headSHA,
		},
		Version: versionID,
		Status:  evergreen.VersionStarted,
	}
	assert.NoError(t, db.Insert(ctx, patch.Collection, patchDoc))

	q := queue.NewLocalLimitedSize(1, 10)
	require.NoError(t, q.Start(ctx))
	gh := &githubHookApi{
		msgID:     "test-msg-id",
		eventType: "merge_group",
		queue:     q,
	}

	event := &github.MergeGroupEvent{
		Org:  &github.Organization{Login: &org},
		Repo: &github.Repository{Name: &repo},
		MergeGroup: &github.MergeGroup{
			HeadSHA: &headSHA,
			HeadRef: &headRef,
		},
		Reason: &reason,
	}

	resp := gh.handleMergeGroupDestroyed(ctx, event)
	require.NotNil(t, resp)
	assert.Equal(t, 200, resp.Status())

	v, err := model.VersionFindOneId(ctx, versionID)
	assert.NoError(t, err)
	require.NotNil(t, v)
	assert.False(t, utility.FromBoolPtr(v.Activated))

	_, ok := q.Get(ctx, units.NewMergeQueueRemovalDetailJob(projectID, org, repo, headRef, headSHA, reason, time.Time{}).ID())
	assert.True(t, ok)
}

func TestHandleMergeGroupDestroyedMergedShouldNotEnqueueRemovalDetailJob(t *testing.T) {
	ctx := t.Context()
	require.NoError(t, db.ClearCollections(patch.Collection))
	t.Cleanup(func() { require.NoError(t, db.ClearCollections(patch.Collection)) })

	org := "mongodb"
	repo := "mongo"
	headSHA := "abc123"
	headRef := "refs/heads/gh-readonly-queue/main/pr-515-9cd8a2532bcddf58369aa82eb66ba88e2323c056"
	reason := thirdparty.MergeQueueReasonMerged

	require.NoError(t, db.Insert(ctx, patch.Collection, patch.Patch{
		Id:              mgobson.NewObjectId(),
		GithubMergeData: thirdparty.GithubMergeGroup{Org: org, Repo: repo, HeadSHA: headSHA},
	}))

	q := queue.NewLocalLimitedSize(1, 10)
	require.NoError(t, q.Start(ctx))
	gh := &githubHookApi{msgID: "test-msg-id", eventType: "merge_group", queue: q}

	resp := gh.handleMergeGroupDestroyed(ctx, &github.MergeGroupEvent{
		Org:        &github.Organization{Login: &org},
		Repo:       &github.Repository{Name: &repo},
		MergeGroup: &github.MergeGroup{HeadSHA: &headSHA, HeadRef: &headRef},
		Reason:     &reason,
	})
	require.NotNil(t, resp)
	assert.Equal(t, 200, resp.Status())
	assert.Zero(t, q.Stats(ctx).Total)
}

func TestRefreshPatchStatusReturnsJobError(t *testing.T) {
	ctx := t.Context()
	require.NoError(t, db.ClearCollections(patch.Collection))

	owner := "evergreen-ci"
	repo := "evergreen"
	prNumber := 1234
	patchDoc := patch.Patch{
		Id:      mgobson.NewObjectId(),
		Version: "version1",
		GithubPatchData: thirdparty.GithubPatch{
			BaseOwner: owner,
			BaseRepo:  repo,
			PRNumber:  prNumber,
		},
	}
	require.NoError(t, patchDoc.Insert(ctx))

	gh := &githubHookApi{}
	err := gh.refreshPatchStatus(ctx, owner, repo, prNumber)
	require.Error(t, err)
	assert.Contains(t, err.Error(), patchDoc.Id.Hex())
}

func TestShouldSkipWebhookPersonalStaging(t *testing.T) {
	ctx := t.Context()

	for testCase, tc := range map[string]struct {
		stagingEnvironment string
		fromApp            bool
		expectSkip         bool
	}{
		"PersonalStagingSkipsAppWebhook": {
			stagingEnvironment: "mine",
			fromApp:            true,
			expectSkip:         true,
		},
		"PersonalStagingAcceptsRepoWebhook": {
			stagingEnvironment: "mine",
			fromApp:            false,
			expectSkip:         false,
		},
	} {
		t.Run(testCase, func(t *testing.T) {
			handler := &githubHookApi{
				settings: &evergreen.Settings{
					Ui: evergreen.UIConfig{StagingEnvironment: tc.stagingEnvironment},
				},
			}
			result := handler.shouldSkipWebhook(ctx, "owner", "repo", tc.fromApp)
			assert.Equal(t, tc.expectSkip, result)
		})
	}
}

func TestGetOtherPatchesWithHash(t *testing.T) {
	ctx := t.Context()
	require.NoError(t, db.Clear(patch.Collection))

	sha := "abc123def456"
	makePatch := func(owner, repo string, prNum int) patch.Patch {
		return patch.Patch{
			Id:              mgobson.NewObjectId(),
			GithubPatchData: thirdparty.GithubPatch{BaseOwner: owner, BaseRepo: repo, HeadHash: sha, PRNumber: prNum},
		}
	}
	require.NoError(t, db.InsertMany(ctx, patch.Collection,
		makePatch("evergreen-ci", "evergreen", 10),
		makePatch("evergreen-ci", "evergreen", 5),
		makePatch("other-org", "other-repo", 20),
	))

	t.Run("CrossRepoExcluded", func(t *testing.T) {
		patches, err := getOtherPatchesWithHash(ctx, sha, "evergreen-ci", "evergreen", 999)
		require.NoError(t, err)
		assert.Len(t, patches, 2)
	})
	t.Run("SamePRFilteredOut", func(t *testing.T) {
		patches, err := getOtherPatchesWithHash(ctx, sha, "evergreen-ci", "evergreen", 10)
		require.NoError(t, err)
		assert.Len(t, patches, 1)
		assert.Equal(t, 5, patches[0].GithubPatchData.PRNumber)
	})
}

func TestPRHeadNeedsPatch(t *testing.T) {
	const (
		owner   = "evergreen-ci"
		repo    = "evergreen"
		prNum   = 10
		headSHA = "abc123def456"
	)
	makePR := func() *github.PullRequest {
		pr := testutil.NewGithubPR(prNum, owner+"/"+repo, "basehash", "fork/evergreen", headSHA, "octocat", "title")
		pr.Base.Repo.Owner = &github.User{Login: utility.ToStringPtr(owner)}
		pr.Base.Repo.Name = utility.ToStringPtr(repo)
		return pr
	}
	makePatch := func(headHash string, createTime time.Time) patch.Patch {
		return patch.Patch{
			Id:              mgobson.NewObjectId(),
			CreateTime:      createTime,
			GithubPatchData: thirdparty.GithubPatch{BaseOwner: owner, BaseRepo: repo, HeadHash: headHash, PRNumber: prNum},
		}
	}

	for tName, tCase := range map[string]func(ctx context.Context, t *testing.T){
		"NoPatchOrIntentNeedsPatch": func(ctx context.Context, t *testing.T) {
			needsPatch, err := prHeadNeedsPatch(ctx, makePR())
			require.NoError(t, err)
			assert.True(t, needsPatch)
		},
		"LatestPatchForHeadDoesNotNeedPatch": func(ctx context.Context, t *testing.T) {
			require.NoError(t, db.InsertMany(ctx, patch.Collection,
				makePatch("olderhash", time.Now().Add(-time.Hour)),
				makePatch(headSHA, time.Now()),
			))
			needsPatch, err := prHeadNeedsPatch(ctx, makePR())
			require.NoError(t, err)
			assert.False(t, needsPatch)
		},
		"LatestPatchForOtherCommitNeedsPatch": func(ctx context.Context, t *testing.T) {
			require.NoError(t, db.InsertMany(ctx, patch.Collection,
				makePatch(headSHA, time.Now().Add(-time.Hour)),
				makePatch("newerhash", time.Now()),
			))
			needsPatch, err := prHeadNeedsPatch(ctx, makePR())
			require.NoError(t, err)
			assert.True(t, needsPatch)
		},
		"RecentIntentForHeadDoesNotNeedPatch": func(ctx context.Context, t *testing.T) {
			intent, err := patch.NewGithubIntent(ctx, "1", "", "", "", "", makePR())
			require.NoError(t, err)
			require.NoError(t, intent.Insert(ctx))
			needsPatch, err := prHeadNeedsPatch(ctx, makePR())
			require.NoError(t, err)
			assert.False(t, needsPatch)
		},
		"IncompletePRErrors": func(ctx context.Context, t *testing.T) {
			_, err := prHeadNeedsPatch(ctx, &github.PullRequest{})
			assert.Error(t, err)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(patch.Collection, patch.IntentCollection))
			tCase(t.Context(), t)
		})
	}
}

func TestAddIntentForPRSenderAuthorization(t *testing.T) {
	owner := "evergreen-ci"
	repoName := "evergreen"
	fullName := owner + "/" + repoName
	branch := "main"
	prNum := 42
	headSHA := "abc123"
	prUser := "pr-author"
	makePR := func() *github.PullRequest {
		return &github.PullRequest{
			Number: &prNum,
			User:   &github.User{Login: &prUser},
			Base:   &github.PullRequestBranch{Ref: &branch, Repo: &github.Repository{FullName: &fullName, Name: &repoName}, User: &github.User{Login: &owner}},
			Head:   &github.PullRequestBranch{SHA: &headSHA, Ref: &branch},
		}
	}
	insertProjectRef := func(t *testing.T) {
		require.NoError(t, (&model.ProjectRef{
			Id: "test-project", Owner: owner, Repo: repoName, Branch: branch, Enabled: true, PRTestingEnabled: utility.TruePtr(),
		}).Insert(t.Context()))
	}

	t.Run("UnauthorizedSenderIsRejected", func(t *testing.T) {
		require.NoError(t, db.ClearCollections(model.ProjectRefCollection))
		insertProjectRef(t)
		gh := &githubHookApi{
			sc:       &data.MockGitHubConnector{MockGitHubConnectorImpl: data.MockGitHubConnectorImpl{}},
			settings: &evergreen.Settings{GithubPRCreatorOrg: "mongodb"},
			isGitHubUserAuthorized: func(ctx context.Context, requiredOrg, owner, repo string, sender *github.User) (bool, error) {
				return false, nil
			},
		}
		err := gh.AddIntentForPR(t.Context(), makePR(), prUser, patch.AllCallers, "", &github.User{Login: utility.ToStringPtr("attacker")}, true)
		assert.NoError(t, err)
	})
	t.Run("AuthorizedSenderProceeds", func(t *testing.T) {
		require.NoError(t, db.ClearCollections(model.ProjectRefCollection))
		insertProjectRef(t)
		gh := &githubHookApi{
			settings: &evergreen.Settings{GithubPRCreatorOrg: "mongodb"},
			isGitHubUserAuthorized: func(ctx context.Context, requiredOrg, owner, repo string, sender *github.User) (bool, error) {
				return true, nil
			},
		}
		err := gh.AddIntentForPR(t.Context(), makePR(), prUser, patch.AllCallers, "", &github.User{Login: utility.ToStringPtr("member")}, true)
		assert.Error(t, err)
	})
	t.Run("NilSenderSkipsCheck", func(t *testing.T) {
		require.NoError(t, db.ClearCollections(model.ProjectRefCollection))
		gh := &githubHookApi{
			settings: &evergreen.Settings{GithubPRCreatorOrg: "mongodb"},
			isGitHubUserAuthorized: func(ctx context.Context, requiredOrg, owner, repo string, sender *github.User) (bool, error) {
				t.Error("should not be called for nil sender")
				return false, nil
			},
		}
		err := gh.AddIntentForPR(t.Context(), makePR(), prUser, patch.AutomatedCaller, "", nil, false)
		assert.NoError(t, err)
	})
}

func TestDefaultIsGitHubUserAuthorized(t *testing.T) {
	// These cases return before any GitHub call is made. The rest of the logic
	// is covered by TestIsGitHubUserAuthorizedForCI in the units package.
	t.Run("NilSenderIsRefused", func(t *testing.T) {
		authorized, err := defaultIsGitHubUserAuthorized(t.Context(), "mongodb", "evergreen-ci", "evergreen", nil)
		require.NoError(t, err)
		assert.False(t, authorized)
	})
	t.Run("GitHubActionsBotIsAuthorized", func(t *testing.T) {
		sender := &github.User{Login: utility.ToStringPtr("github-actions[bot]"), ID: utility.ToInt64Ptr(thirdparty.GitHubActionsUserID), Type: utility.ToStringPtr("Bot")}
		authorized, err := defaultIsGitHubUserAuthorized(t.Context(), "mongodb", "evergreen-ci", "evergreen", sender)
		require.NoError(t, err)
		assert.True(t, authorized)
	})
}

func TestPREventSenderAuthorization(t *testing.T) {
	owner := "evergreen-ci"
	repoName := "evergreen"
	fullName := owner + "/" + repoName
	branch := "main"
	prNum := 42
	headSHA := "abc123"
	prUser := "pr-author"
	sender := "triage-user"

	for action, shouldCheckSender := range map[string]bool{
		thirdparty.GithubPRActionOpened:      false,
		thirdparty.GithubPRActionSynchronize: false,
		thirdparty.GithubPRActionReopened:    true,
	} {
		t.Run(action, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(model.ProjectRefCollection, patch.IntentCollection))
			require.NoError(t, (&model.ProjectRef{
				Id: "test-project", Owner: owner, Repo: repoName, Branch: branch, Enabled: true, PRTestingEnabled: utility.TruePtr(),
			}).Insert(t.Context()))
			checkedSender := ""
			gh := &githubHookApi{
				sc:        &data.MockGitHubConnector{MockGitHubConnectorImpl: data.MockGitHubConnectorImpl{}},
				settings:  &evergreen.Settings{GithubPRCreatorOrg: "mongodb", Ui: evergreen.UIConfig{StagingEnvironment: "test"}},
				eventType: "pull_request",
				event: &github.PullRequestEvent{
					Action: utility.ToStringPtr(action),
					Repo:   &github.Repository{Name: &repoName, Owner: &github.User{Login: &owner}},
					Sender: &github.User{Login: &sender},
					PullRequest: &github.PullRequest{
						Number: &prNum,
						User:   &github.User{Login: &prUser},
						Base:   &github.PullRequestBranch{Ref: &branch, Repo: &github.Repository{FullName: &fullName, Name: &repoName}, User: &github.User{Login: &owner}},
						Head:   &github.PullRequestBranch{SHA: &headSHA, Ref: &branch},
					},
				},
				isGitHubUserAuthorized: func(ctx context.Context, requiredOrg, owner, repo string, sender *github.User) (bool, error) {
					checkedSender = sender.GetLogin()
					return false, nil
				},
			}

			resp := gh.Run(t.Context())
			if shouldCheckSender {
				assert.Equal(t, http.StatusOK, resp.Status())
				assert.Equal(t, sender, checkedSender)
			} else {
				// Opened and synchronize go on to create an intent, which fails here
				// because the test has no GitHub access.
				assert.Empty(t, checkedSender)
			}
			count, err := db.CountQ(t.Context(), patch.IntentCollection, db.Query(bson.M{}))
			require.NoError(t, err)
			assert.Zero(t, count)
		})
	}
}

func TestHandlePRLabeledSenderAuthorization(t *testing.T) {
	owner := "evergreen-ci"
	repoName := "evergreen"
	fullName := owner + "/" + repoName
	branch := "main"
	prNum := 42
	headSHA := "abc123"
	sender := "triage-user"
	makeEvent := func() *github.PullRequestEvent {
		return &github.PullRequestEvent{
			Action: utility.ToStringPtr(thirdparty.GithubPRActionLabeled),
			Sender: &github.User{Login: &sender},
			PullRequest: &github.PullRequest{
				Number: &prNum,
				Base:   &github.PullRequestBranch{Ref: &branch, Repo: &github.Repository{FullName: &fullName, Name: &repoName, Owner: &github.User{Login: &owner}}},
				Head:   &github.PullRequestBranch{SHA: &headSHA, Ref: &branch},
			},
		}
	}
	setup := func(t *testing.T, insertProjectRef bool) {
		require.NoError(t, db.ClearCollections(model.ProjectRefCollection, patch.Collection))
		if insertProjectRef {
			require.NoError(t, (&model.ProjectRef{
				Id: "test-project", Owner: owner, Repo: repoName, Branch: branch, Enabled: true, PRTestingEnabled: utility.TruePtr(),
			}).Insert(t.Context()))
		}
	}
	makeHook := func(t *testing.T, authorized bool, checkedSender *string) *githubHookApi {
		q := queue.NewLocalLimitedSize(1, 10)
		require.NoError(t, q.Start(t.Context()))
		return &githubHookApi{
			msgID:    "test-msg-id",
			queue:    q,
			sc:       &data.MockGitHubConnector{MockGitHubConnectorImpl: data.MockGitHubConnectorImpl{}},
			settings: &evergreen.Settings{GithubPRCreatorOrg: "mongodb"},
			isGitHubUserAuthorized: func(ctx context.Context, requiredOrg, owner, repo string, sender *github.User) (bool, error) {
				*checkedSender = sender.GetLogin()
				return authorized, nil
			},
		}
	}

	t.Run("UnauthorizedSenderIsRejected", func(t *testing.T) {
		setup(t, true)
		checkedSender := ""
		gh := makeHook(t, false, &checkedSender)
		assert.NoError(t, gh.handlePRLabeled(t.Context(), makeEvent()))
		assert.Equal(t, sender, checkedSender)
		assert.Zero(t, gh.queue.Stats(t.Context()).Total)
	})
	t.Run("AuthorizedSenderEnqueuesJob", func(t *testing.T) {
		setup(t, true)
		checkedSender := ""
		gh := makeHook(t, true, &checkedSender)
		assert.NoError(t, gh.handlePRLabeled(t.Context(), makeEvent()))
		assert.Equal(t, sender, checkedSender)
		assert.Equal(t, 1, gh.queue.Stats(t.Context()).Total)
	})
	t.Run("NoPRTestingSkipsCheck", func(t *testing.T) {
		setup(t, false)
		checkedSender := ""
		gh := makeHook(t, false, &checkedSender)
		assert.NoError(t, gh.handlePRLabeled(t.Context(), makeEvent()))
		assert.Empty(t, checkedSender)
		assert.Zero(t, gh.queue.Stats(t.Context()).Total)
	})
}

func TestAddIntentForPRRejectsCommentsOnMergeQueueTestPRs(t *testing.T) {
	owner := "evergreen-ci"
	repoName := "evergreen"
	fullName := owner + "/" + repoName
	baseBranch := "main"
	headBranch := thirdparty.TrunkMergeQueueTestBranchPrefix + "pr-1/0d4f0f6a"
	prNum := 42
	headSHA := "abc123"
	prUser := thirdparty.TrunkGitHubAppLogin
	// Getting far enough to create an intent needs GitHub, so the Trunk
	// disabled case rejects the commenter to show that the handler got past
	// the Trunk check.
	for name, tCase := range map[string]struct {
		trunkEnabled        bool
		expectedAuthChecked bool
		expectedComments    []string
	}{
		"TrunkEnabledRejectsComment": {
			trunkEnabled:     true,
			expectedComments: []string{mergeQueueTestPRPatchComment},
		},
		"TrunkDisabledChecksCommenter": {
			expectedAuthChecked: true,
			expectedComments:    []string{"GitHub user member is not authorized to trigger Evergreen CI."},
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(model.ProjectRefCollection, patch.IntentCollection))
			require.NoError(t, (&model.ProjectRef{
				Id: "test-project", Owner: owner, Repo: repoName, Branch: baseBranch, Enabled: true, PRTestingEnabled: utility.TruePtr(),
				CommitQueue: model.CommitQueueParams{TrunkEnabled: utility.ToBoolPtr(tCase.trunkEnabled)},
			}).Insert(t.Context()))
			pr := &github.PullRequest{
				Number: &prNum,
				User:   &github.User{Login: &prUser},
				Base:   &github.PullRequestBranch{Ref: &baseBranch, Repo: &github.Repository{FullName: &fullName, Name: &repoName}, User: &github.User{Login: &owner}},
				Head:   &github.PullRequestBranch{SHA: &headSHA, Ref: &headBranch},
			}
			sc := &commentRecordingConnector{}
			authChecked := false
			gh := &githubHookApi{
				sc:       sc,
				settings: &evergreen.Settings{GithubPRCreatorOrg: "mongodb"},
				isGitHubUserAuthorized: func(ctx context.Context, requiredOrg, owner, repo string, sender *github.User) (bool, error) {
					if tCase.trunkEnabled {
						t.Error("should not check the sender on a merge queue test PR")
					}
					authChecked = true
					return false, nil
				},
			}

			require.NoError(t, gh.AddIntentForPR(t.Context(), pr, prUser, patch.AllCallers, "", &github.User{Login: utility.ToStringPtr("member")}, true))
			assert.Equal(t, tCase.expectedAuthChecked, authChecked)
			assert.Equal(t, tCase.expectedComments, sc.comments)
			count, err := db.Count(t.Context(), patch.IntentCollection, bson.M{})
			require.NoError(t, err)
			assert.Zero(t, count)
		})
	}
}

func TestGitHubWebhookLag(t *testing.T) {
	receivedAt := time.Now()
	sentAt := receivedAt.Add(-30 * time.Second)
	ts := func(t time.Time) *github.Timestamp { return &github.Timestamp{Time: t} }
	prEvent := func(action string, updatedAt time.Time) *github.PullRequestEvent {
		return &github.PullRequestEvent{
			Action:      utility.ToStringPtr(action),
			PullRequest: &github.PullRequest{UpdatedAt: ts(updatedAt)},
		}
	}
	commentEvent := func(action string) *github.IssueCommentEvent {
		return &github.IssueCommentEvent{
			Action:  utility.ToStringPtr(action),
			Comment: &github.IssueComment{CreatedAt: ts(sentAt)},
		}
	}

	for name, tc := range map[string]struct {
		event       any
		expectOK    bool
		expectedLag time.Duration
	}{
		"PullRequestOpenedUsesUpdatedAt": {
			event:       prEvent(thirdparty.GithubPRActionOpened, sentAt),
			expectOK:    true,
			expectedLag: 30 * time.Second,
		},
		"PullRequestClosedUsesUpdatedAt": {
			event:       prEvent(thirdparty.GithubPRActionClosed, sentAt),
			expectOK:    true,
			expectedLag: 30 * time.Second,
		},
		"PullRequestIgnoredActionHasNoLag": {
			event: prEvent("edited", sentAt),
		},
		"PushUsesRepoPushedAt": {
			event:       &github.PushEvent{Repo: &github.PushEventRepository{PushedAt: ts(sentAt)}},
			expectOK:    true,
			expectedLag: 30 * time.Second,
		},
		"DeletedBranchPushHasNoLag": {
			event: &github.PushEvent{
				Deleted: utility.TruePtr(),
				Repo:    &github.PushEventRepository{PushedAt: ts(sentAt)},
			},
		},
		"CreatedIssueCommentUsesCreatedAt": {
			event:       commentEvent(githubActionCreated),
			expectOK:    true,
			expectedLag: 30 * time.Second,
		},
		"EditedIssueCommentHasNoLag": {
			event: commentEvent("edited"),
		},
		"MergeGroupHasNoLag": {
			event: &github.MergeGroupEvent{
				Action:     utility.ToStringPtr(githubActionChecksRequested),
				MergeGroup: &github.MergeGroup{HeadCommit: &github.Commit{Committer: &github.CommitAuthor{Date: ts(sentAt)}}},
			},
		},
		"MissingTimestampHasNoLag": {
			event: &github.PullRequestEvent{Action: utility.ToStringPtr(thirdparty.GithubPRActionOpened)},
		},
		"ZeroLagIsAccepted": {
			event:       prEvent(thirdparty.GithubPRActionOpened, receivedAt),
			expectOK:    true,
			expectedLag: 0,
		},
		"LagAtMaxIsAccepted": {
			event:       prEvent(thirdparty.GithubPRActionOpened, receivedAt.Add(-maxGitHubWebhookLag)),
			expectOK:    true,
			expectedLag: maxGitHubWebhookLag,
		},
		"FutureTimestampIsDiscarded": {
			event: prEvent(thirdparty.GithubPRActionOpened, receivedAt.Add(time.Minute)),
		},
		"LagOverMaxIsDiscarded": {
			event: prEvent(thirdparty.GithubPRActionOpened, receivedAt.Add(-maxGitHubWebhookLag-time.Second)),
		},
	} {
		t.Run(name, func(t *testing.T) {
			lag, ok := githubWebhookLag(tc.event, receivedAt)
			require.Equal(t, tc.expectOK, ok)
			if tc.expectOK {
				assert.Equal(t, tc.expectedLag, lag)
			}
		})
	}
}

func TestRecordWebhookLag(t *testing.T) {
	receivedAt := time.Now()
	repo := &github.Repository{FullName: utility.ToStringPtr("evergreen-ci/evergreen")}

	recordAttributes := func(t *testing.T, gh *githubHookApi) map[attribute.Key]attribute.Value {
		spanRecorder := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
		ctx, span := tp.Tracer("test").Start(t.Context(), "request")
		gh.recordWebhookLag(ctx)
		span.End()

		ended := spanRecorder.Ended()
		require.Len(t, ended, 1)
		attrs := map[attribute.Key]attribute.Value{}
		for _, kv := range ended[0].Attributes() {
			attrs[kv.Key] = kv.Value
		}
		return attrs
	}

	t.Run("MeasurableLagSetsAllAttributes", func(t *testing.T) {
		attrs := recordAttributes(t, &githubHookApi{
			eventType: "pull_request",
			event: &github.PullRequestEvent{
				Action:      utility.ToStringPtr(thirdparty.GithubPRActionOpened),
				Repo:        repo,
				PullRequest: &github.PullRequest{UpdatedAt: &github.Timestamp{Time: receivedAt.Add(-2 * time.Second)}},
			},
			receivedAt: receivedAt,
		})
		assert.Equal(t, "pull_request", attrs[githubWebhookEventOtelAttribute].AsString())
		assert.Equal(t, "evergreen-ci/evergreen", attrs[githubWebhookRepoOtelAttribute].AsString())
		require.Contains(t, attrs, attribute.Key(githubWebhookLagMsOtelAttribute))
		assert.EqualValues(t, 2000, attrs[githubWebhookLagMsOtelAttribute].AsInt64())
	})
	t.Run("UnmeasurableLagOmitsLagAttribute", func(t *testing.T) {
		attrs := recordAttributes(t, &githubHookApi{
			eventType: "merge_group",
			event: &github.MergeGroupEvent{
				Action: utility.ToStringPtr(githubActionChecksRequested),
				Repo:   repo,
			},
			receivedAt: receivedAt,
		})
		assert.Equal(t, "merge_group", attrs[githubWebhookEventOtelAttribute].AsString())
		assert.Equal(t, "evergreen-ci/evergreen", attrs[githubWebhookRepoOtelAttribute].AsString())
		assert.NotContains(t, attrs, attribute.Key(githubWebhookLagMsOtelAttribute))
	})
}

func TestHandleCommentDefinitionsSenderAuthorization(t *testing.T) {
	owner := "evergreen-ci"
	repoName := "evergreen"
	prNum := 42
	makeEvent := func(body string) *github.IssueCommentEvent {
		return &github.IssueCommentEvent{
			Action:  utility.ToStringPtr("created"),
			Issue:   &github.Issue{Number: &prNum, PullRequestLinks: &github.PullRequestLinks{}},
			Comment: &github.IssueComment{Body: &body},
			Repo:    &github.Repository{Name: &repoName, Owner: &github.User{Login: &owner}},
			Sender:  &github.User{Login: utility.ToStringPtr("sender")},
		}
	}
	insertPatch := func(t *testing.T, repeatPatchID string) patch.Patch {
		require.NoError(t, db.Clear(patch.Collection))
		p := patch.Patch{
			Id: mgobson.NewObjectId(),
			GithubPatchData: thirdparty.GithubPatch{
				BaseOwner:              owner,
				BaseRepo:               repoName,
				PRNumber:               prNum,
				RepeatPatchIdNextPatch: repeatPatchID,
			},
		}
		require.NoError(t, p.Insert(t.Context()))
		return p
	}
	makeHookAPI := func(authorized bool) *githubHookApi {
		return &githubHookApi{
			sc:       &data.MockGitHubConnector{MockGitHubConnectorImpl: data.MockGitHubConnectorImpl{}},
			settings: &evergreen.Settings{GithubPRCreatorOrg: "mongodb"},
			isGitHubUserAuthorized: func(ctx context.Context, requiredOrg, owner, repo string, sender *github.User) (bool, error) {
				return authorized, nil
			},
		}
	}
	getRepeatPatchID := func(t *testing.T, id mgobson.ObjectId) string {
		p, err := patch.FindOneId(t.Context(), id.Hex())
		require.NoError(t, err)
		require.NotNil(t, p)
		return p.GithubPatchData.RepeatPatchIdNextPatch
	}

	t.Run("UnauthorizedKeepDefinitionsDoesNotPinPatch", func(t *testing.T) {
		p := insertPatch(t, "")
		require.NoError(t, makeHookAPI(false).handleComment(t.Context(), makeEvent(keepDefinitionsComment)))
		assert.Empty(t, getRepeatPatchID(t, p.Id))
	})
	t.Run("AuthorizedKeepDefinitionsPinsPatch", func(t *testing.T) {
		p := insertPatch(t, "")
		require.NoError(t, makeHookAPI(true).handleComment(t.Context(), makeEvent(keepDefinitionsComment)))
		assert.Equal(t, p.Id.Hex(), getRepeatPatchID(t, p.Id))
	})
	t.Run("UnauthorizedResetDefinitionsDoesNotClearPin", func(t *testing.T) {
		p := insertPatch(t, "pinned")
		require.NoError(t, makeHookAPI(false).handleComment(t.Context(), makeEvent(resetDefinitionsComment)))
		assert.Equal(t, "pinned", getRepeatPatchID(t, p.Id))
	})
	t.Run("AuthorizedResetDefinitionsClearsPin", func(t *testing.T) {
		p := insertPatch(t, "pinned")
		require.NoError(t, makeHookAPI(true).handleComment(t.Context(), makeEvent(resetDefinitionsComment)))
		assert.Empty(t, getRepeatPatchID(t, p.Id))
	})
}
