package route

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/cloud/parameterstore/fakeparameter"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	serviceModel "github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/build"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/rest/data"
	"github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.mongodb.org/mongo-driver/mongo"
)

////////////////////////////////////////////////////////////////////////
//
// Tests for PATCH /rest/v2/projects/{project_id}

type ProjectPatchByIDSuite struct {
	rm     gimlet.RouteHandler
	env    evergreen.Environment
	cancel context.CancelFunc

	suite.Suite
}

func TestProjectPatchSuite(t *testing.T) {
	ctx := t.Context()
	s := &ProjectPatchByIDSuite{
		env: testutil.NewEnvironment(ctx, t),
	}
	suite.Run(t, s)
}

func (s *ProjectPatchByIDSuite) SetupTest() {
	s.NoError(db.ClearCollections(serviceModel.RepoRefCollection, user.Collection, serviceModel.ProjectRefCollection, serviceModel.ProjectVarsCollection, fakeparameter.Collection, serviceModel.RepositoriesCollection, serviceModel.ProjectAliasCollection,
		evergreen.ScopeCollection, evergreen.RoleCollection, evergreen.ConfigCollection, event.EventCollection))
	user := user.DBUser{
		Id:          "langdon.alger",
		SystemRoles: []string{"admin"},
	}
	s.NoError(user.Insert(s.T().Context()))
	s.NoError(getTestProjectRef().Add(s.T().Context(), &user))
	project2 := getTestProjectRef()
	project2.Id = "project2"
	project2.Identifier = "project2"
	s.NoError(project2.Add(s.T().Context(), &user))

	_, err := getTestVar().Upsert(s.T().Context())
	s.NoError(err)
	aliases := getTestAliases()
	for _, alias := range aliases {
		s.NoError(alias.Upsert(s.T().Context()))
	}
	s.NoError(db.Insert(s.T().Context(), serviceModel.RepositoriesCollection, serviceModel.Repository{
		Project:      "dimoxinil",
		LastRevision: "something",
	}))

	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	env := testutil.NewEnvironment(ctx, s.T())
	settings := env.Settings()
	settings.GithubOrgs = []string{getTestProjectRef().Owner}
	projectSetting := evergreen.ProjectCreationConfig{
		RepoProjectLimit: 1,
	}
	s.NoError(projectSetting.Set(ctx))
	s.rm = makePatchProjectByID(settings).(*projectIDPatchHandler)
	projectAdminRole := gimlet.Role{
		ID:    "dimoxinil",
		Scope: "project_scope",
		Permissions: gimlet.Permissions{
			evergreen.PermissionProjectSettings: evergreen.ProjectSettingsEdit.Value,
			evergreen.PermissionTasks:           evergreen.TasksAdmin.Value,
			evergreen.PermissionPatches:         evergreen.PatchSubmit.Value,
			evergreen.PermissionLogs:            evergreen.LogsView.Value,
		},
	}
	roleManager := s.env.RoleManager()
	s.NoError(roleManager.UpdateRole(ctx, projectAdminRole))
	adminScope := gimlet.Scope{
		ID:        "project_scope",
		Type:      evergreen.ProjectResourceType,
		Resources: []string{"dimoxinil", "other_project", "branch_project"},
	}
	s.NoError(roleManager.AddScope(ctx, adminScope))
}

func (s *ProjectPatchByIDSuite) TearDownTest() {
	s.cancel()
}

func (s *ProjectPatchByIDSuite) TestParse() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "Test1"})

	json := []byte(`{"private": false, "task_annotation_settings": {"web_hook": {"secret": "{REDACTED}"}}}`)
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(json))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err := s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)
	s.Equal("file-ticket-secret", s.rm.(*projectIDPatchHandler).newProjectRef.TaskAnnotationSettings.FileTicketWebhook.Secret)
}

// Artifact credentials are settable here but not in the project settings UI, and
// this route replaces the whole document, so a later patch must not drop them.
func (s *ProjectPatchByIDSuite) TestRunSetsAndPreservesArtifactCredentials() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "Test1"})

	patch := func(body string) gimlet.Responder {
		req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBufferString(body))
		req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
		s.Require().NoError(s.rm.Parse(ctx, req))
		return s.rm.Run(ctx)
	}
	credentials := serviceModel.ArtifactCredentialSettings{AWSKeyVarName: "aws_key", AWSSecretVarName: "aws_secret"}

	resp := patch(`{"artifact_credentials": {"aws_key_var_name": "aws_key", "aws_secret_var_name": "aws_secret"}}`)
	s.Equal(http.StatusOK, resp.Status())
	pRef, err := serviceModel.FindBranchProjectRef(ctx, "dimoxinil")
	s.NoError(err)
	s.Require().NotNil(pRef)
	s.Equal(credentials, pRef.ArtifactCredentials)

	resp = patch(`{"batch_time": 55}`)
	s.Equal(http.StatusOK, resp.Status())
	pRef, err = serviceModel.FindBranchProjectRef(ctx, "dimoxinil")
	s.NoError(err)
	s.Require().NotNil(pRef)
	s.Equal(credentials, pRef.ArtifactCredentials)
	s.Equal(55, pRef.BatchTime)

	// Half a pair resolves to nothing, leaving artifacts on stale stored credentials.
	resp = patch(`{"artifact_credentials": {"aws_key_var_name": "only_key", "aws_secret_var_name": ""}}`)
	s.Equal(http.StatusBadRequest, resp.Status())
}

func (s *ProjectPatchByIDSuite) TestRunInvalidIdentifierChange() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "Test1"})
	json := []byte(`{"id": "Verboten"}`)
	h := s.rm.(*projectIDPatchHandler)
	h.user = &user.DBUser{Id: "me"}
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(json))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err := s.rm.Parse(ctx, req)
	s.Error(err)
	s.Contains(err.Error(), "project ID is immutable")
}

func (s *ProjectPatchByIDSuite) TestRunRejectsPathCharactersInIdentifier() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "Test1"})

	for _, identifier := range []string{"../evil", "a/b", `/a\b`, "/etc/passwd", ".", "..", ""} {
		json := []byte(fmt.Sprintf(`{"identifier": %q}`, identifier))
		req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(json))
		req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
		s.Require().NoError(s.rm.Parse(ctx, req))
		resp := s.rm.Run(ctx)
		s.Equal(http.StatusBadRequest, resp.Status(), "identifier %q should be rejected", identifier)
	}
}

func (s *ProjectPatchByIDSuite) TestRunInvalidNonExistingId() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "Test1"})
	json := []byte(`{"display_name": "This is a display name"}`)
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/non-existent", bytes.NewBuffer(json))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "non-existent"})
	err := s.rm.Parse(ctx, req)
	s.Require().Error(err)
	s.Contains(err.Error(), "finding original project")
}

func (s *ProjectPatchByIDSuite) TestRunProjectCreateValidationFail() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "Test1"})
	json := []byte(`{"enabled": true}`)
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(json))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err := s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)
	resp := s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Equal(http.StatusOK, resp.Status())
	req, _ = http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/project2", bytes.NewBuffer(json))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "project2"})
	err = s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)
	resp = s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Equal(http.StatusBadRequest, resp.Status())
}

// setupRepoChangeFixture inserts repo refs for the project's current repo and a
// destination repo, and attaches the project to the current one.
func (s *ProjectPatchByIDSuite) setupRepoChangeFixture() {
	ctx := s.T().Context()
	for _, repoRef := range []serviceModel.RepoRef{
		{ProjectRef: serviceModel.ProjectRef{Id: "old_repo_ref", Owner: "dimoxinil", Repo: "dimoxinil-enterprise-repo"}},
		{ProjectRef: serviceModel.ProjectRef{Id: "dest_repo_ref", Owner: "dimoxinil", Repo: "dest-repo"}},
	} {
		s.Require().NoError(db.Insert(ctx, serviceModel.RepoRefCollection, repoRef))
	}
	pRef, err := serviceModel.FindBranchProjectRef(ctx, "dimoxinil")
	s.Require().NoError(err)
	s.Require().NotNil(pRef)
	pRef.RepoRefId = "old_repo_ref"
	s.Require().NoError(pRef.Replace(ctx))
	rm := s.env.RoleManager()
	s.Require().NoError(rm.AddScope(ctx, gimlet.Scope{
		ID:        serviceModel.GetRepoAdminScope("old_repo_ref"),
		Type:      evergreen.ProjectResourceType,
		Resources: []string{"old_repo_ref"},
	}))
	s.Require().NoError(rm.AddResourceToScope(ctx, serviceModel.GetRepoAdminScope("old_repo_ref"), "dimoxinil"))
}

func (s *ProjectPatchByIDSuite) patchOwnerRepo(ctx context.Context, owner, repo string) gimlet.Responder {
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil",
		bytes.NewBufferString(fmt.Sprintf(`{"owner_name": "%s", "repo_name": "%s"}`, owner, repo)))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	s.Require().NoError(s.rm.Parse(ctx, req))
	return s.rm.Run(ctx)
}

func (s *ProjectPatchByIDSuite) TestRunRepoChangeWithoutDestinationRepoAdminIsRejectedAndKeepsOldScope() {
	rm := s.env.RoleManager()
	ctx := s.T().Context()
	s.setupRepoChangeFixture()

	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "attacker"})
	s.Equal(http.StatusForbidden, s.patchOwnerRepo(ctx, "dimoxinil", "dest-repo").Status())

	pRefFromDB, err := serviceModel.FindBranchProjectRef(ctx, "dimoxinil")
	s.Require().NoError(err)
	s.Require().NotNil(pRefFromDB)
	s.Equal("old_repo_ref", pRefFromDB.RepoRefId)
	scope, err := rm.GetScope(ctx, serviceModel.GetRepoAdminScope("old_repo_ref"))
	s.Require().NoError(err)
	s.Require().NotNil(scope)
	s.Contains(scope.Resources, "dimoxinil")
}

func (s *ProjectPatchByIDSuite) TestRunRepoChangeWithDestinationRepoAdminReattachesAndLogsEvent() {
	rm := s.env.RoleManager()
	ctx := s.T().Context()
	s.setupRepoChangeFixture()
	s.Require().NoError(rm.AddScope(ctx, gimlet.Scope{
		ID:        serviceModel.GetRepoAdminScope("dest_repo_ref"),
		Type:      evergreen.ProjectResourceType,
		Resources: []string{"dest_repo_ref"},
	}))
	s.Require().NoError(rm.UpdateRole(ctx, gimlet.Role{
		ID:          "dest_repo_admin",
		Scope:       serviceModel.GetRepoAdminScope("dest_repo_ref"),
		Permissions: gimlet.Permissions{evergreen.PermissionProjectSettings: evergreen.ProjectSettingsEdit.Value},
	}))

	repoAdmin := user.DBUser{Id: "repo_admin", SystemRoles: []string{"dest_repo_admin"}}
	s.Require().NoError(repoAdmin.Insert(ctx))
	ctx = gimlet.AttachUser(ctx, &repoAdmin)
	s.Equal(http.StatusOK, s.patchOwnerRepo(ctx, "dimoxinil", "dest-repo").Status())

	pRefFromDB, err := serviceModel.FindBranchProjectRef(ctx, "dimoxinil")
	s.Require().NoError(err)
	s.Require().NotNil(pRefFromDB)
	s.Equal("dest_repo_ref", pRefFromDB.RepoRefId)
	s.Equal("dest-repo", pRefFromDB.Repo)
	scope, err := rm.GetScope(ctx, serviceModel.GetRepoAdminScope("dest_repo_ref"))
	s.Require().NoError(err)
	s.Require().NotNil(scope)
	s.Contains(scope.Resources, "dimoxinil")

	events, err := serviceModel.MostRecentProjectEvents(ctx, "dimoxinil", 10)
	s.Require().NoError(err)
	found := false
	for _, e := range events {
		if e.EventType == event.EventTypeProjectAttachedToRepo {
			found = true
		}
	}
	s.True(found, "expected a project attached-to-repo event")
}

func (s *ProjectPatchByIDSuite) TestRunValid() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "me"})
	json := []byte(`{"enabled": true, "revision": "my_revision", "variables": {"vars_to_delete": ["apple"]} }`)
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(json))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err := s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)
	resp := s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Equal(http.StatusOK, resp.Status())
	vars, err := data.FindProjectVarsById(s.T().Context(), "dimoxinil", "", false)
	s.NoError(err)
	_, ok := vars.Vars["apple"]
	s.False(ok)
	_, ok = vars.Vars["banana"]
	s.True(ok)
}

func (s *ProjectPatchByIDSuite) TestRunWithCommitQueueEnabled() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "Test1"})
	jsonBody := []byte(`{"enabled": true, "commit_queue": {"enabled": true}}`)
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err := s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)

	resp := s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Require().Equal(http.StatusBadRequest, resp.Status())
	errResp := (resp.Data()).(gimlet.ErrorResponse)
	s.Equal("cannot enable commit queue without a commit queue patch definition", errResp.Message)
}

func (s *ProjectPatchByIDSuite) clearFileTicketWebhook(ctx context.Context) {
	pRef, err := serviceModel.FindBranchProjectRef(ctx, "dimoxinil")
	s.Require().NoError(err)
	s.Require().NotNil(pRef)
	pRef.TaskAnnotationSettings = evergreen.AnnotationsSettings{}
	s.Require().NoError(pRef.Replace(ctx))
}

func (s *ProjectPatchByIDSuite) TestRunWithValidBbConfig() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "Test1"})
	s.clearFileTicketWebhook(ctx)
	jsonBody := []byte(`{"enabled": true, "build_baron_settings": {"ticket_create_project": "EVG", "ticket_search_projects": ["EVG"]}}`)
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err := s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)

	resp := s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Require().Equal(http.StatusOK, resp.Status(), resp.Data())
	pRef, err := data.FindProjectById(s.T().Context(), "dimoxinil", false, false)
	s.NoError(err)
	s.Require().Equal("EVG", pRef.BuildBaronSettings.TicketCreateProject)
}

func (s *ProjectPatchByIDSuite) TestRunWithInvalidBbConfig() {
	ctx := gimlet.AttachUser(s.T().Context(), &user.DBUser{Id: "Test1"})
	s.clearFileTicketWebhook(ctx)
	jsonBody := []byte(`{"enabled": true, "build_baron_settings": {"ticket_create_project": "EVG"}}`)
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err := s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)

	resp := s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Require().Equal(http.StatusBadRequest, resp.Status())
	errResp := (resp.Data()).(gimlet.ErrorResponse)
	s.Contains(errResp.Message, "validating build baron config: Must provide projects to search")
}

func (s *ProjectPatchByIDSuite) TestGitTagVersionsEnabled() {
	ctx := gimlet.AttachUser(s.T().Context(), &user.DBUser{Id: "Test1"})
	jsonBody := []byte(`{"enabled": true, "git_tag_versions_enabled": true, "aliases": [{"alias": "__git_tag", "git_tag": "my_git_tag", "variant": ".*", "task": ".*", "tag": ".*"}]}`)
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err := s.rm.Parse(ctx, req)
	s.NoError(err)
	h := s.rm.(*projectIDPatchHandler)
	s.NotNil(h.user)

	repoRef := serviceModel.RepoRef{ProjectRef: serviceModel.ProjectRef{
		Id:                    mgobson.NewObjectId().Hex(),
		Owner:                 h.originalProject.Owner,
		Repo:                  h.originalProject.Repo,
		GitTagAuthorizedUsers: []string{"special"},
		Restricted:            utility.FalsePtr(),
	}}
	s.NoError(repoRef.Add(s.T().Context(), nil))

	jsonBody = []byte(`{"enabled": true, "git_tag_versions_enabled": true, "aliases": [{"alias": "__git_tag", "git_tag": "my_git_tag", "variant": ".*", "task": ".*", "tag": ".*"}]}`)
	req, _ = http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err = s.rm.Parse(ctx, req)
	s.NoError(err)

	resp := s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Require().Equal(http.StatusOK, resp.Status())

	// verify that the repo fields weren't saved with the branch
	p, err := data.FindProjectById(s.T().Context(), "dimoxinil", false, false)
	s.NoError(err)
	s.Require().NotNil(p)
	s.Empty(p.GitTagAuthorizedUsers)
	s.Nil(p.Restricted)
}

func (s *ProjectPatchByIDSuite) TestUpdateParsleyFilters() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "Test1"})

	// fail - empty expression
	jsonBody := []byte(`{"parsley_filters": [{"expression": "", "case_sensitive": true, "exact_match": false}]}`)
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err := s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)

	resp := s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Require().Equal(http.StatusBadRequest, resp.Status())
	errResp := (resp.Data()).(gimlet.ErrorResponse)
	s.Contains(errResp.Message, "filter expression must be non-empty")

	// fail - invalid regular expression
	jsonBody = []byte(`{"parsley_filters": [{"expression": "*", "case_sensitive": true, "exact_match": false}]}`)
	req, _ = http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err = s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)

	resp = s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Require().Equal(http.StatusBadRequest, resp.Status())
	errResp = (resp.Data()).(gimlet.ErrorResponse)
	s.Contains(errResp.Message, "filter expression '*' is invalid regexp")

	// fail - duplicate filters
	jsonBody = []byte(`{"parsley_filters": [
		{"expression": "dupe", "case_sensitive": true, "exact_match": false}, 
		{"expression": "dupe", "case_sensitive": true, "exact_match": false},
		{"expression": "also_a_dupe", "case_sensitive": true, "exact_match": false},
		{"expression": "also_a_dupe", "case_sensitive": true, "exact_match": false}
	]}`)
	req, _ = http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err = s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)

	resp = s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Require().Equal(http.StatusBadRequest, resp.Status())
	errResp = (resp.Data()).(gimlet.ErrorResponse)
	s.Contains(errResp.Message, "duplicate filter with expression 'dupe'")
	s.Contains(errResp.Message, "duplicate filter with expression 'also_a_dupe'")

	// success
	jsonBody = []byte(`{"parsley_filters": [{"expression": "filter1", "case_sensitive": true, "exact_match": false}, {"expression": "filter2", "case_sensitive": true, "exact_match": false}]}`)
	req, _ = http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err = s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)

	resp = s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Equal(http.StatusOK, resp.Status(), resp.Data())

	p, err := data.FindProjectById(s.T().Context(), "dimoxinil", true, false)
	s.NoError(err)
	s.NotNil(p)
	s.Len(p.ParsleyFilters, 2)
}

func (s *ProjectPatchByIDSuite) TestPatchTriggerAliases() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "Test1"})
	h := s.rm.(*projectIDPatchHandler)
	h.user = &user.DBUser{Id: "me"}

	jsonBody := []byte(`{"patch_trigger_aliases": [{"child_project_identifier": "child", "task_specifiers": [ {"task_regex": ".*", "variant_regex": ".*" }]}]}`)
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	s.NoError(s.rm.Parse(ctx, req))
	s.NotNil(s.rm.(*projectIDPatchHandler).user)

	resp := s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Equal(http.StatusBadRequest, resp.Status()) // child project doesn't exist yet

	childProject := serviceModel.ProjectRef{
		Id:         "firstborn",
		Identifier: "child",
	}
	s.NoError(childProject.Insert(s.T().Context()))
	resp = s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Equal(http.StatusOK, resp.Status())

	p, err := data.FindProjectById(s.T().Context(), "dimoxinil", true, false)
	s.NoError(err)
	s.NotEqual(p.PatchTriggerAliases, nil)
	s.Len(p.PatchTriggerAliases, 1)
	s.Equal("firstborn", p.PatchTriggerAliases[0].ChildProject) // saves ID

	jsonBody = []byte(`{"patch_trigger_aliases": []}`) // empty list isn't nil
	req, _ = http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	s.NoError(s.rm.Parse(ctx, req))
	s.NotNil(s.rm.(*projectIDPatchHandler).user)

	resp = s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Equal(http.StatusOK, resp.Status())

	p, err = data.FindProjectById(s.T().Context(), "dimoxinil", true, false)
	s.NoError(err)
	s.NotNil(p.PatchTriggerAliases)
	s.Empty(p.PatchTriggerAliases)

	jsonBody = []byte(`{"patch_trigger_aliases": null}`)
	req, _ = http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	s.NoError(s.rm.Parse(ctx, req))
	s.NotNil(s.rm.(*projectIDPatchHandler).user)
	resp = s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Equal(http.StatusOK, resp.Status())

	p, err = data.FindProjectById(s.T().Context(), "dimoxinil", true, false)
	s.NoError(err)
	s.Nil(p.PatchTriggerAliases)
}

func (s *ProjectPatchByIDSuite) TestRunWithTestSelection() {
	ctx := s.T().Context()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "Test1"})
	jsonBody := []byte(`{"enabled": true, "test_selection": {"allowed": true, "default_enabled": true, "mainline_default_enabled": true}}`)
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err := s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)

	resp := s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Require().Equal(http.StatusOK, resp.Status())

	pRef, err := data.FindProjectById(s.T().Context(), "dimoxinil", false, false)
	s.NoError(err)
	s.Require().NotNil(pRef.TestSelection.Allowed)
	s.True(*pRef.TestSelection.Allowed)
	s.Require().NotNil(pRef.TestSelection.DefaultEnabled)
	s.True(*pRef.TestSelection.DefaultEnabled)
	s.Require().NotNil(pRef.TestSelection.MainlineDefaultEnabled)
	s.True(*pRef.TestSelection.MainlineDefaultEnabled)
}

func (s *ProjectPatchByIDSuite) TestRunEveryMainlineCommit() {
	ctx := s.T().Context()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "Test1"})
	jsonBody := []byte(`{"enabled": true, "run_every_mainline_commit": true, "run_every_mainline_commit_limit": 5}`)
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err := s.rm.Parse(ctx, req)
	s.NoError(err)
	s.NotNil(s.rm.(*projectIDPatchHandler).user)

	resp := s.rm.Run(ctx)
	s.NotNil(resp)
	s.NotNil(resp.Data())
	s.Require().Equal(http.StatusOK, resp.Status())

	pRef, err := data.FindProjectById(s.T().Context(), "dimoxinil", false, false)
	s.NoError(err)
	s.NotNil(pRef.RunEveryMainlineCommit)
	s.True(*pRef.RunEveryMainlineCommit)
}

func (s *ProjectPatchByIDSuite) TestEventLogCapturesOriginalProjectSettings() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "me"})

	originalDisplayName := "Dimoxinil"

	newDisplayName := "New Display Name"
	jsonBody := []byte(fmt.Sprintf(`{"display_name": %q}`, newDisplayName))
	req, _ := http.NewRequest(http.MethodPatch, "http://example.com/api/rest/v2/projects/dimoxinil", bytes.NewBuffer(jsonBody))
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "dimoxinil"})
	err := s.rm.Parse(ctx, req)
	s.NoError(err)

	resp := s.rm.Run(ctx)
	s.Require().Equal(http.StatusOK, resp.Status())

	events, err := serviceModel.MostRecentProjectEvents(s.T().Context(), "dimoxinil", 1)
	s.NoError(err)
	s.Require().Len(events, 1)

	eventData, ok := events[0].Data.(*serviceModel.ProjectChangeEvent)
	s.Require().True(ok)
	s.Equal(originalDisplayName, eventData.Before.ProjectRef.DisplayName, "before snapshot should have the original display name")
	s.Equal(newDisplayName, eventData.After.ProjectRef.DisplayName, "after snapshot should have the new display name")
}

////////////////////////////////////////////////////////////////////////
//
// Tests for PUT /rest/v2/projects/{project_id}

type ProjectPutSuite struct {
	rm       gimlet.RouteHandler
	env      evergreen.Environment
	settings *evergreen.Settings

	suite.Suite
}

func TestProjectPutSuite(t *testing.T) {
	ctx := t.Context()

	s := &ProjectPutSuite{
		env: testutil.NewEnvironment(ctx, t),
	}
	suite.Run(t, s)
}

func (s *ProjectPutSuite) SetupTest() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s.NoError(db.ClearCollections(serviceModel.ProjectRefCollection, serviceModel.ProjectVarsCollection, fakeparameter.Collection, user.Collection))
	s.NoError(getTestProjectRef().Insert(s.T().Context()))

	settings := s.env.Settings()
	s.settings = settings
	settings.GithubOrgs = []string{"Rembrandt Q. Einstein"}
	s.NoError(evergreen.UpdateConfig(ctx, settings))

	s.rm = makePutProjectByID(s.env).(*projectIDPutHandler)
}

func (s *ProjectPutSuite) TestParse() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	json := []byte(
		`{
				"owner_name": "Rembrandt Q. Einstein",
				"repo_name": "nutsandgum",
				"branch_name": "main",
				"enabled": false,
				"private": true,
				"batch_time": 0,
				"remote_path": "evergreen.yml",
				"display_name": "Nuts and Gum: together at last!",
				"local_config": "",
				"deactivate_previous": true,
				"pr_testing_enabled": true,
				"commitq_enabled": true,
				"hidden": true,
				"patching_disabled": true,
				"admins": ["Apu DeBeaumarchais"],
				"notify_on_failure": true
		}`)

	req, _ := http.NewRequest(http.MethodPut, "http://example.com/api/rest/v2/projects/nutsandgum", bytes.NewBuffer(json))
	err := s.rm.Parse(ctx, req)
	s.NoError(err)
}

func (s *ProjectPutSuite) TestRunNewWithValidEntity() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "user"})
	u := user.DBUser{
		Id: "user",
	}
	s.NoError(u.Insert(s.T().Context()))
	json := []byte(
		`{
				"owner_name": "Rembrandt Q. Einstein",
				"repo_name": "nutsandgum",
				"branch_name": "main",
				"enabled": false,
				"private": true,
				"batch_time": 0,
				"remote_path": "evergreen.yml",
				"display_name": "Nuts and Gum: together at last!",
				"local_config": "",
				"deactivate_previous": true,
				"pr_testing_enabled": true,
				"commitq_enabled": true,
				"hidden": true,
				"patching_disabled": true,
				"admins": ["Apu DeBeaumarchais"],
				"notify_on_failure": true
		}`)

	h := s.rm.(*projectIDPutHandler)
	h.projectName = "nutsandgum"
	h.project = model.APIProjectRef{
		Owner: utility.ToStringPtr("Rembrandt Q. Einstein"),
		Repo:  utility.ToStringPtr("nutsandgum"),
	}
	h.body = json

	resp := s.rm.Run(ctx)
	s.NotNil(resp.Data())
	s.Equal(http.StatusCreated, resp.Status())

	p, err := data.FindProjectById(s.T().Context(), "nutsandgum", false, false)
	s.NoError(err)
	s.Require().NotNil(p)
	s.NotEqual("nutsandgum", p.Id)
	s.Equal("nutsandgum", p.Identifier)
}

func (s *ProjectPutSuite) TestRunExistingFails() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	json := []byte(
		`{
				"owner_name": "Rembrandt Q. Einstein",
				"repo_name": "nutsandgum",
		}`)

	h := s.rm.(*projectIDPutHandler)
	h.projectName = "dimoxinil"
	h.body = json

	resp := s.rm.Run(ctx)
	s.NotNil(resp.Data())
	s.Equal(http.StatusBadRequest, resp.Status())

}

////////////////////////////////////////////////////////////////////////
//
// Tests for GET /rest/v2/projects/{project_id}

type ProjectGetByIDSuite struct {
	rm gimlet.RouteHandler

	suite.Suite
}

func TestProjectGetByIDSuite(t *testing.T) {
	suite.Run(t, new(ProjectGetByIDSuite))
}

func (s *ProjectGetByIDSuite) SetupTest() {
	s.NoError(db.ClearCollections(serviceModel.ProjectRefCollection, serviceModel.ProjectVarsCollection, fakeparameter.Collection, serviceModel.ProjectConfigCollection, evergreen.ScopeCollection, evergreen.RoleCollection))
	s.NoError(getTestProjectRef().Insert(s.T().Context()))
	s.NoError(getTestVar().Insert(s.T().Context()))
	s.NoError(getTestProjectConfig().Insert(s.T().Context()))
	s.NoError(evergreen.GetEnvironment().RoleManager().AddScope(s.T().Context(), gimlet.Scope{
		ID:        "project-admin-scope",
		Type:      evergreen.ProjectResourceType,
		Resources: []string{"dimoxinil"},
	}))
	s.NoError(evergreen.GetEnvironment().RoleManager().UpdateRole(s.T().Context(), gimlet.Role{
		ID:    "project-admin",
		Scope: "project-admin-scope",
		Permissions: gimlet.Permissions{
			evergreen.PermissionProjectSettings: evergreen.ProjectSettingsEdit.Value,
		},
	}))
	s.rm = makeGetProjectByID().(*projectIDGetHandler)
}

func (s *ProjectGetByIDSuite) TestRunNonExistingId() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := s.rm.(*projectIDGetHandler)
	h.projectName = "non-existent"

	resp := s.rm.Run(ctx)
	s.NotNil(resp.Data())
	s.Equal(http.StatusNotFound, resp.Status())
}

func (s *ProjectGetByIDSuite) TestRunExistingId() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := s.rm.(*projectIDGetHandler)
	h.projectName = "dimoxinil"
	h.includeProjectConfig = true

	resp := s.rm.Run(ctx)
	s.Require().NotNil(resp.Data())
	s.Equal(http.StatusOK, resp.Status())

	projectRef, ok := resp.Data().(*model.APIProjectRef)
	s.Require().True(ok)
	s.Equal(evergreen.CommitQueueAlias, utility.FromStringPtr(projectRef.Aliases[0].Alias))
	cachedProject, err := data.FindProjectById(s.T().Context(), h.projectName, false, false)
	s.NoError(err)
	s.Equal(cachedProject.Repo, utility.FromStringPtr(projectRef.Repo))
	s.Equal(cachedProject.Owner, utility.FromStringPtr(projectRef.Owner))
	s.Equal(cachedProject.Branch, utility.FromStringPtr(projectRef.Branch))
	s.Equal(cachedProject.Enabled, utility.FromBoolPtr(projectRef.Enabled))
	s.Equal(cachedProject.BatchTime, projectRef.BatchTime)
	s.Equal(cachedProject.RemotePath, utility.FromStringPtr(projectRef.RemotePath))
	s.Equal(cachedProject.Id, utility.FromStringPtr(projectRef.Id))
	s.Equal(cachedProject.DisplayName, utility.FromStringPtr(projectRef.DisplayName))
	s.Equal(cachedProject.DeactivatePrevious, projectRef.DeactivatePrevious)
	s.Equal(cachedProject.PRTestingEnabled, projectRef.PRTestingEnabled)
	s.Equal(cachedProject.CommitQueue.Enabled, projectRef.CommitQueue.Enabled)
	s.Equal(cachedProject.Hidden, projectRef.Hidden)
	s.Equal(cachedProject.PatchingDisabled, projectRef.PatchingDisabled)
	s.Equal(cachedProject.Admins, utility.FromStringPtrSlice(projectRef.Admins))
	s.Equal(cachedProject.NotifyOnBuildFailure, projectRef.NotifyOnBuildFailure)
	s.Equal(cachedProject.DisabledStatsCache, projectRef.DisabledStatsCache)
	s.Equal(cachedProject.DebugSpawnHostsDisabled, projectRef.DebugSpawnHostsDisabled)
	s.Equal(cachedProject.TaskAnnotationSettings.FileTicketWebhook.Endpoint, utility.FromStringPtr(projectRef.TaskAnnotationSettings.FileTicketWebhook.Endpoint))
	s.Equal(evergreen.RedactedValue, utility.FromStringPtr(projectRef.TaskAnnotationSettings.FileTicketWebhook.Secret))
}

func (s *ProjectGetByIDSuite) TestRunExistingIDAsAdminRedactsWebhookSecret() {
	ctx := gimlet.AttachUser(s.T().Context(), &user.DBUser{Id: "admin", SystemRoles: []string{"project-admin"}})
	h := s.rm.(*projectIDGetHandler)
	h.projectName = "dimoxinil"

	resp := s.rm.Run(ctx)
	s.Require().NotNil(resp.Data())
	s.Equal(http.StatusOK, resp.Status())

	projectRef, ok := resp.Data().(*model.APIProjectRef)
	s.Require().True(ok)
	s.Equal(evergreen.RedactedValue, utility.FromStringPtr(projectRef.TaskAnnotationSettings.FileTicketWebhook.Secret))
}

////////////////////////////////////////////////////////////////////////
//
// Tests for GET /rest/v2/projects

type ProjectGetSuite struct {
	route *projectGetHandler

	suite.Suite
}

func TestProjectGetSuite(t *testing.T) {
	suite.Run(t, new(ProjectGetSuite))
}

func (s *ProjectGetSuite) SetupSuite() {
	pRefs := []serviceModel.ProjectRef{
		{
			Id:         "projectA",
			Identifier: "projectA",
		},
		{
			Id:         "projectB",
			Identifier: "projectB",
		},
		{
			Id:         "projectC",
			Identifier: "projectC",
		},
		{
			Id:         "projectD",
			Identifier: "projectD",
		},
		{
			Id:         "projectE",
			Identifier: "projectE",
		},
		{
			Id:         "projectF",
			Identifier: "projectF",
		},
	}
	for _, pRef := range pRefs {
		s.NoError(pRef.Insert(s.T().Context()))
	}
}

func (s *ProjectGetSuite) SetupTest() {
	s.route = &projectGetHandler{
		url: "http://evergreen.example.net/",
	}
}

func (s *ProjectGetSuite) TestPaginatorShouldErrorIfNoResults() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.route.key = "zzz"
	s.route.limit = 1

	resp := s.route.Run(ctx)
	s.Equal(http.StatusNotFound, resp.Status())
	s.Contains(resp.Data().(gimlet.ErrorResponse).Message, "no projects found")
}

func (s *ProjectGetSuite) TestPaginatorShouldReturnResultsIfDataExists() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.route.key = "projectC"
	s.route.limit = 1
	s.route.url = "http://evergreen.example.net/"

	resp := s.route.Run(ctx)
	s.NotNil(resp)
	payload := resp.Data().([]any)

	s.Len(payload, 1)
	s.Equal(utility.ToStringPtr("projectC"), (payload[0]).(*model.APIProjectRef).Id)

	pageData := resp.Pages()
	s.Nil(pageData.Prev)
	s.NotNil(pageData.Next)

	s.Equal("projectD", pageData.Next.Key)
}

func (s *ProjectGetSuite) TestPaginatorShouldReturnEmptyResultsIfDataIsEmpty() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.route.key = "projectA"
	s.route.limit = 100

	resp := s.route.Run(ctx)
	s.NotNil(resp)
	payload := resp.Data().([]any)

	s.Len(payload, 6)
	s.Equal(utility.ToStringPtr("projectA"), (payload[0]).(*model.APIProjectRef).Id, payload[0])
	s.Equal(utility.ToStringPtr("projectB"), (payload[1]).(*model.APIProjectRef).Id, payload[1])

	s.Nil(resp.Pages())
}

func (s *ProjectGetSuite) TestGetRecentVersions() {
	getVersions := makeFetchProjectVersionsLegacy()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// valid request with defaults
	request, err := http.NewRequest(http.MethodGet, "/projects/projectA/recent_versions", bytes.NewReader(nil))
	s.NoError(err)
	s.NoError(getVersions.Parse(ctx, request))

	// invalid limit
	request, err = http.NewRequest(http.MethodGet, "/projects/projectA/recent_versions?limit=asdf", bytes.NewReader(nil))
	s.NoError(err)
	err = getVersions.Parse(ctx, request)
	s.Require().Error(err)
	s.Contains(err.Error(), "invalid limit")

	// invalid offset
	request, err = http.NewRequest(http.MethodGet, "/projects/projectA/recent_versions?offset=idk", bytes.NewReader(nil))
	s.NoError(err)
	err = getVersions.Parse(ctx, request)
	s.Require().Error(err)
	s.Contains(err.Error(), "invalid offset")
}

func getTestVar() *serviceModel.ProjectVars {
	return &serviceModel.ProjectVars{
		Id:   "dimoxinil",
		Vars: map[string]string{"apple": "green", "banana": "yellow", "lemon": "yellow"},
	}
}

func getTestProjectConfig() *serviceModel.ProjectConfig {
	return &serviceModel.ProjectConfig{
		Id:      "dimoxinil",
		Project: "dimoxinil",
		ProjectConfigFields: serviceModel.ProjectConfigFields{
			CommitQueueAliases: []serviceModel.ProjectAlias{
				{
					ID:        mgobson.NewObjectId(),
					ProjectID: "dimoxinil",
					Alias:     evergreen.CommitQueueAlias,
				},
			},
		}}
}

func getTestAliases() []serviceModel.ProjectAlias {
	return []serviceModel.ProjectAlias{
		{
			ProjectID: "dimoxinil",
			Task:      ".*",
			Variant:   ".*",
			Alias:     evergreen.GithubPRAlias,
		},
		{
			ProjectID:   "dimoxinil",
			Task:        ".*",
			VariantTags: []string{"v1"},
			Alias:       evergreen.GitTagAlias,
		},
	}
}

func getTestProjectRef() *serviceModel.ProjectRef {
	return &serviceModel.ProjectRef{
		Owner:                 "dimoxinil",
		Repo:                  "dimoxinil-enterprise-repo",
		Branch:                "main",
		Enabled:               false,
		BatchTime:             0,
		RemotePath:            "evergreen.yml",
		Id:                    "dimoxinil",
		Identifier:            "dimoxinil",
		DisplayName:           "Dimoxinil",
		DeactivatePrevious:    utility.FalsePtr(),
		PRTestingEnabled:      utility.FalsePtr(),
		VersionControlEnabled: utility.TruePtr(),
		CommitQueue: serviceModel.CommitQueueParams{
			Enabled: utility.FalsePtr(),
		},
		Hidden:                  utility.FalsePtr(),
		PatchingDisabled:        utility.FalsePtr(),
		Admins:                  []string{"langdon.alger"},
		NotifyOnBuildFailure:    utility.FalsePtr(),
		DisabledStatsCache:      utility.TruePtr(),
		DebugSpawnHostsDisabled: utility.TruePtr(),
		TaskAnnotationSettings: evergreen.AnnotationsSettings{
			FileTicketWebhook: evergreen.WebHook{
				Endpoint: "https://example.com/file-ticket",
				Secret:   "file-ticket-secret",
			},
		},
	}
}

func TestGetProjectTasks(t *testing.T) {
	assert := assert.New(t)
	ctx := t.Context()
	assert.NoError(db.ClearCollections(task.Collection, serviceModel.ProjectRefCollection, serviceModel.RepositoriesCollection))
	const projectId = "proj"
	project := serviceModel.ProjectRef{
		Id:         projectId,
		Identifier: "p1",
	}
	assert.NoError(project.Insert(t.Context()))
	assert.NoError(db.Insert(t.Context(), serviceModel.RepositoriesCollection, serviceModel.Repository{
		Project:             projectId,
		RevisionOrderNumber: 20,
	}))
	for i := 0; i <= 20; i++ {
		myTask := task.Task{
			Id:                  fmt.Sprintf("t%d", i),
			RevisionOrderNumber: 20 - i%2,
			DisplayName:         "t1",
			Project:             projectId,
			Status:              evergreen.TaskSucceeded,
			Requester:           evergreen.RepotrackerVersionRequester,
		}
		assert.NoError(myTask.Insert(t.Context()))
	}

	h := getProjectTasksHandler{
		projectName: "p1",
		taskName:    "t1",
		opts: model.GetProjectTasksOpts{
			Limit: 10,
		},
	}

	resp := h.Run(ctx)
	assert.Equal(http.StatusOK, resp.Status())
	assert.Len(resp.Data(), 21)
}

func TestGetProjectTasksCursorMode(t *testing.T) {
	ctx := t.Context()
	require.NoError(t, db.ClearCollections(task.Collection, serviceModel.ProjectRefCollection))
	require.NoError(t, db.EnsureIndex(task.Collection, mongo.IndexModel{Keys: serviceModel.TaskHistoryIndex}))
	require.NoError(t, (&serviceModel.ProjectRef{Id: "proj", Identifier: "p1"}).Insert(ctx))
	require.NoError(t, (&serviceModel.ProjectRef{Id: "other", Identifier: "p2"}).Insert(ctx))
	for i := 1; i <= 6; i++ {
		require.NoError(t, (&task.Task{
			Id:                  fmt.Sprintf("t%d", i),
			RevisionOrderNumber: i,
			DisplayName:         "t1",
			BuildVariant:        "bv",
			Project:             "proj",
			Status:              evergreen.TaskUndispatched,
			Activated:           i%2 == 0,
			Requester:           evergreen.RepotrackerVersionRequester,
		}).Insert(ctx))
	}
	require.NoError(t, (&task.Task{
		Id: "foreign", RevisionOrderNumber: 3, DisplayName: "t1", BuildVariant: "bv", Project: "other",
		Requester: evergreen.RepotrackerVersionRequester,
	}).Insert(ctx))

	makeHandler := func(t *testing.T, query string) *getProjectTasksHandler {
		h := &getProjectTasksHandler{}
		req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/p1/tasks/t1?"+query, http.NoBody)
		require.NoError(t, err)
		req = gimlet.SetURLVars(req, map[string]string{"project_id": "p1", "task_name": "t1"})
		require.NoError(t, h.Parse(ctx, req))
		return h
	}

	t.Run("BeforeCursorReturnsOlderTasksIncludingUnfinishedAndLinksToNextPage", func(t *testing.T) {
		resp := makeHandler(t, "task_id=t6&direction=before&build_variant=bv&limit=1").Run(ctx)
		require.Equal(t, http.StatusOK, resp.Status())
		tasks, ok := resp.Data().([]model.APITask)
		require.True(t, ok)
		// The one active task (t4) comes with the inactive tasks around it, matching GraphQL taskHistory.
		require.Len(t, tasks, 3)
		assert.Equal(t, "t5", utility.FromStringPtr(tasks[0].Id))
		assert.Equal(t, "t4", utility.FromStringPtr(tasks[1].Id))
		assert.Equal(t, "t3", utility.FromStringPtr(tasks[2].Id))
		require.NotNil(t, resp.Pages())
		require.NotNil(t, resp.Pages().Next)
		assert.Equal(t, "next_task_id", resp.Pages().Next.KeyQueryParam)
		assert.Equal(t, "t3", resp.Pages().Next.Key)
	})
	t.Run("NoLinkWhenHistoryIsExhausted", func(t *testing.T) {
		resp := makeHandler(t, "task_id=t3&direction=before&build_variant=bv").Run(ctx)
		require.Equal(t, http.StatusOK, resp.Status())
		assert.Len(t, resp.Data(), 2)
		assert.Nil(t, resp.Pages())
	})
	t.Run("AfterCursorWithIncludeCursorReturnsNewerTasks", func(t *testing.T) {
		resp := makeHandler(t, "task_id=t4&direction=after&include_cursor=true&build_variant=bv").Run(ctx)
		require.Equal(t, http.StatusOK, resp.Status())
		tasks, ok := resp.Data().([]model.APITask)
		require.True(t, ok)
		require.Len(t, tasks, 3)
		assert.Equal(t, "t6", utility.FromStringPtr(tasks[0].Id))
		assert.Equal(t, "t4", utility.FromStringPtr(tasks[2].Id))
	})
	t.Run("NextTaskIDIsAlwaysExclusive", func(t *testing.T) {
		resp := makeHandler(t, "task_id=t6&next_task_id=t4&include_cursor=true&direction=before&build_variant=bv").Run(ctx)
		tasks, ok := resp.Data().([]model.APITask)
		require.True(t, ok)
		require.NotEmpty(t, tasks)
		assert.Equal(t, "t3", utility.FromStringPtr(tasks[0].Id))
	})
	t.Run("CursorTaskInAnotherProjectShouldReturnNotFound", func(t *testing.T) {
		resp := makeHandler(t, "task_id=foreign&direction=before&build_variant=bv").Run(ctx)
		assert.Equal(t, http.StatusNotFound, resp.Status())
	})
	t.Run("MissingCursorTaskShouldReturnNotFound", func(t *testing.T) {
		resp := makeHandler(t, "task_id=nonexistent&direction=before&build_variant=bv").Run(ctx)
		assert.Equal(t, http.StatusNotFound, resp.Status())
	})
}

func TestGetProjectTasksCursorModeParseErrors(t *testing.T) {
	for name, tc := range map[string]struct{ query, errContains string }{
		"MissingBuildVariantShouldError":  {"task_id=t&direction=before", "build_variant is required"},
		"MissingDirectionShouldError":     {"task_id=t&build_variant=bv", "direction must be"},
		"InvalidDirectionShouldError":     {"task_id=t&build_variant=bv&direction=sideways", "direction must be"},
		"InvalidIncludeCursorShouldError": {"task_id=t&build_variant=bv&direction=before&include_cursor=x", "include_cursor"},
		"LimitAboveMaxShouldError":        {"task_id=t&build_variant=bv&direction=before&limit=201", "limit must be between"},
		"ZeroLimitShouldError":            {"task_id=t&build_variant=bv&direction=before&limit=0", "limit must be between"},
	} {
		t.Run(name, func(t *testing.T) {
			h := &getProjectTasksHandler{}
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/p/tasks/t?"+tc.query, http.NoBody)
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "p", "task_name": "t"})
			err = h.Parse(t.Context(), req)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.errContains)
		})
	}
}

func TestGetProjectTasksParse(t *testing.T) {
	ctx := t.Context()

	for testName, testCase := range map[string]func(*testing.T){
		"DefaultsWhenNoOptionsSpecified": func(t *testing.T) {
			h := &getProjectTasksHandler{}
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/tasks/task", http.NoBody)
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj", "task_name": "task"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, defaultVersionLimit, h.opts.Limit)
		},
		"AcceptsBodyOptions": func(t *testing.T) {
			h := &getProjectTasksHandler{}
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/tasks/task", bytes.NewBufferString(`{"num_versions":10,"build_variant":"variant","start_at":20,"requesters":["ad_hoc"]}`))
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj", "task_name": "task"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, model.GetProjectTasksOpts{
				Limit:        10,
				BuildVariant: "variant",
				StartAt:      20,
				Requesters:   []string{evergreen.AdHocRequester},
			}, h.opts)
		},
		"AcceptsQueryOptions": func(t *testing.T) {
			h := &getProjectTasksHandler{}
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/tasks/task?num_versions=10&build_variant=variant&start_at=20&requesters=ad_hoc&requesters=gitter_request", http.NoBody)
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj", "task_name": "task"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, model.GetProjectTasksOpts{
				Limit:        10,
				BuildVariant: "variant",
				StartAt:      20,
				Requesters:   []string{evergreen.AdHocRequester, evergreen.RepotrackerVersionRequester},
			}, h.opts)
		},
		"AcceptsCommaSeparatedRequesters": func(t *testing.T) {
			h := &getProjectTasksHandler{}
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/tasks/task?requesters=ad_hoc,gitter_request", http.NoBody)
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj", "task_name": "task"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, []string{evergreen.AdHocRequester, evergreen.RepotrackerVersionRequester}, h.opts.Requesters)
		},
		"QueryOptionsOverrideBodyOptions": func(t *testing.T) {
			h := &getProjectTasksHandler{}
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/tasks/task?num_versions=10&build_variant=query_variant&start_at=20&requesters=gitter_request", bytes.NewBufferString(`{"num_versions":5,"build_variant":"body_variant","start_at":10,"requesters":["ad_hoc"]}`))
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj", "task_name": "task"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, model.GetProjectTasksOpts{
				Limit:        10,
				BuildVariant: "query_variant",
				StartAt:      20,
				Requesters:   []string{evergreen.RepotrackerVersionRequester},
			}, h.opts)
		},
		"RejectsInvalidQueryOptions": func(t *testing.T) {
			for _, query := range []string{
				"num_versions=not_an_int",
				"num_versions=-1",
				"start_at=not_an_int",
				"start_at=-1",
				"requesters=invalid",
			} {
				h := &getProjectTasksHandler{}
				req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/tasks/task?"+query, http.NoBody)
				require.NoError(t, err)
				req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj", "task_name": "task"})
				assert.Error(t, h.Parse(ctx, req))
			}
		},
	} {
		t.Run(testName, testCase)
	}
}

func TestGetProjectVersions(t *testing.T) {
	assert := assert.New(t)
	ctx := t.Context()
	assert.NoError(db.ClearCollections(serviceModel.VersionCollection, serviceModel.ProjectRefCollection))

	const projectId = "proj"
	project := serviceModel.ProjectRef{
		Id:         projectId,
		Identifier: "something-else",
	}
	assert.NoError(project.Insert(t.Context()))
	v1 := serviceModel.Version{
		Id:                  "v1",
		Identifier:          projectId,
		Requester:           evergreen.AdHocRequester,
		RevisionOrderNumber: 1,
	}
	assert.NoError(v1.Insert(t.Context()))
	v2 := serviceModel.Version{
		Id:                  "v2",
		Identifier:          projectId,
		Requester:           evergreen.AdHocRequester,
		RevisionOrderNumber: 2,
	}
	assert.NoError(v2.Insert(t.Context()))
	v3 := serviceModel.Version{
		Id:                  "v3",
		Identifier:          projectId,
		Requester:           evergreen.RepotrackerVersionRequester,
		RevisionOrderNumber: 3,
	}
	assert.NoError(v3.Insert(t.Context()))
	v4 := serviceModel.Version{
		Id:                  "v4",
		Identifier:          projectId,
		Requester:           evergreen.AdHocRequester,
		RevisionOrderNumber: 4,
	}
	assert.NoError(v4.Insert(t.Context()))

	h := getProjectVersionsHandler{
		projectName: "something-else",
		opts: serviceModel.GetVersionsOptions{
			Requesters: []string{evergreen.AdHocRequester},
			Limit:      20,
		},
	}
	resp := h.Run(ctx)
	respJson, err := json.Marshal(resp.Data())
	assert.NoError(err)
	assert.Contains(string(respJson), `"version_id":"v4"`)
	assert.NotContains(string(respJson), `"version_id":"v3"`)

	body := []byte(`{"revision_end": 1, "start": 4}`)
	url := "https://example.com/rest/v2/projects/something-else/versions"
	req, err := http.NewRequest(http.MethodGet, url, bytes.NewReader(body))
	assert.NoError(err)
	req = gimlet.SetURLVars(req, map[string]string{"project_id": projectId})
	err = h.Parse(ctx, req)
	assert.NoError(err)
	assert.Contains(string(respJson), `"version_id":"v4"`)
	assert.Contains(string(respJson), `"version_id":"v1"`)
}

func TestGetProjectVersionsScanLimitExceededReturnsBadRequest(t *testing.T) {
	require.NoError(t, db.ClearCollections(serviceModel.VersionCollection, serviceModel.ProjectRefCollection, build.Collection, task.Collection))
	project := serviceModel.ProjectRef{
		Id:         "proj",
		Identifier: "proj_ident",
	}
	require.NoError(t, project.Insert(t.Context()))
	versions := []any{}
	for i := 1; i <= 1001; i++ {
		versions = append(versions, serviceModel.Version{
			Id:                  fmt.Sprintf("v%d", i),
			Identifier:          "proj",
			Requester:           evergreen.RepotrackerVersionRequester,
			RevisionOrderNumber: i,
		})
	}
	require.NoError(t, db.InsertMany(t.Context(), serviceModel.VersionCollection, versions...))

	h := &getProjectVersionsHandler{}
	body := []byte(`{"include_builds": true, "include_tasks": true, "by_task": "nonexistent"}`)
	req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj_ident/versions", bytes.NewReader(body))
	require.NoError(t, err)
	req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj_ident"})
	require.NoError(t, h.Parse(t.Context(), req))

	resp := h.Run(t.Context())
	assert.Equal(t, http.StatusBadRequest, resp.Status())
	errResp, ok := resp.Data().(gimlet.ErrorResponse)
	require.True(t, ok)
	assert.Contains(t, errResp.Message, "narrow the search with start or revision_end")
}

func TestGetProjectVersionsParseRequesters(t *testing.T) {
	ctx := t.Context()

	for tName, tCase := range map[string]func(t *testing.T){
		"SingleRequesterQueryParam": func(t *testing.T) {
			h := &getProjectVersionsHandler{}
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/versions?requester=ad_hoc", http.NoBody)
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, []string{evergreen.AdHocRequester}, h.opts.Requesters)
		},
		"MultipleRequesterQueryParams": func(t *testing.T) {
			h := &getProjectVersionsHandler{}
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/versions?requester=gitter_request&requester=ad_hoc", http.NoBody)
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, []string{evergreen.RepotrackerVersionRequester, evergreen.AdHocRequester}, h.opts.Requesters)
		},
		"DefaultsToRepotrackerWhenNoRequesterSpecified": func(t *testing.T) {
			h := &getProjectVersionsHandler{}
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/versions", http.NoBody)
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, []string{evergreen.RepotrackerVersionRequester}, h.opts.Requesters)
		},
		"RequestersInBodyUsedWhenNoQueryParam": func(t *testing.T) {
			h := &getProjectVersionsHandler{}
			body := []byte(`{"requesters": ["ad_hoc"]}`)
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/versions", bytes.NewReader(body))
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, []string{evergreen.AdHocRequester}, h.opts.Requesters)
		},
		"LegacyRequesterInBodyUsedWhenNoQueryParam": func(t *testing.T) {
			h := &getProjectVersionsHandler{}
			body := []byte(`{"requester": "ad_hoc"}`)
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/versions", bytes.NewReader(body))
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, []string{evergreen.AdHocRequester}, h.opts.Requesters)
		},
		"QueryParamOverridesBodyRequesters": func(t *testing.T) {
			h := &getProjectVersionsHandler{}
			body := []byte(`{"requesters": ["ad_hoc"]}`)
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/versions?requester=gitter_request", bytes.NewReader(body))
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, []string{evergreen.RepotrackerVersionRequester}, h.opts.Requesters)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			tCase(t)
		})
	}
}

func TestGetProjectVersionsParseSkip(t *testing.T) {
	parse := func(t *testing.T, body string) error {
		h := &getProjectVersionsHandler{}
		req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/versions", strings.NewReader(body))
		require.NoError(t, err)
		req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
		return h.Parse(t.Context(), req)
	}

	t.Run("SkipAboveMaxWithBuildsShouldError", func(t *testing.T) {
		body := fmt.Sprintf(`{"include_builds": true, "skip": %d}`, serviceModel.MaxVersionsScannedWithBuilds+1)
		assert.ErrorContains(t, parse(t, body), "skip cannot exceed")
	})
	t.Run("SkipAtMaxWithBuildsShouldSucceed", func(t *testing.T) {
		body := fmt.Sprintf(`{"include_builds": true, "skip": %d}`, serviceModel.MaxVersionsScannedWithBuilds)
		assert.NoError(t, parse(t, body))
	})
	t.Run("SkipAboveMaxWithoutBuildsShouldSucceed", func(t *testing.T) {
		body := fmt.Sprintf(`{"skip": %d}`, serviceModel.MaxVersionsScannedWithBuilds+1)
		assert.NoError(t, parse(t, body))
	})
}

func TestGetProjectVersionsParseBodySize(t *testing.T) {
	makeBody := func(size int) []byte {
		prefix, suffix := `{"requesters": ["`, `"]}`
		return []byte(prefix + strings.Repeat("a", size-len(prefix)-len(suffix)) + suffix)
	}
	parse := func(t *testing.T, body []byte) error {
		h := &getProjectVersionsHandler{}
		req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/versions", bytes.NewReader(body))
		require.NoError(t, err)
		req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
		return h.Parse(t.Context(), req)
	}

	t.Run("BodyAtMaxSizeShouldSucceed", func(t *testing.T) {
		assert.NoError(t, parse(t, makeBody(maxVersionsBodySize)))
	})
	t.Run("BodyOverMaxSizeShouldError", func(t *testing.T) {
		assert.ErrorContains(t, parse(t, makeBody(maxVersionsBodySize+1)), "request body cannot exceed")
	})
}

func TestGetProjectVersionsParseLimit(t *testing.T) {
	ctx := t.Context()

	for tName, tCase := range map[string]func(t *testing.T){
		"DefaultsWhenUnset": func(t *testing.T) {
			h := &getProjectVersionsHandler{}
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/versions", http.NoBody)
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, defaultVersionLimit, h.opts.Limit)
		},
		"AcceptsLimitAtMax": func(t *testing.T) {
			h := &getProjectVersionsHandler{}
			req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://example.com/rest/v2/projects/proj/versions?limit=%d", maxVersionLimit), http.NoBody)
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, maxVersionLimit, h.opts.Limit)
		},
		"RejectsLimitAboveMax": func(t *testing.T) {
			h := &getProjectVersionsHandler{}
			req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://example.com/rest/v2/projects/proj/versions?limit=%d", maxVersionLimit+1), http.NoBody)
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
			assert.Error(t, h.Parse(ctx, req))
		},
		"ZeroLimitDefaults": func(t *testing.T) {
			h := &getProjectVersionsHandler{}
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/versions?limit=0", http.NoBody)
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
			require.NoError(t, h.Parse(ctx, req))
			assert.Equal(t, defaultVersionLimit, h.opts.Limit)
		},
		"RejectsNegativeLimit": func(t *testing.T) {
			h := &getProjectVersionsHandler{}
			req, err := http.NewRequest(http.MethodGet, "https://example.com/rest/v2/projects/proj/versions?limit=-1", http.NoBody)
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})
			assert.Error(t, h.Parse(ctx, req))
		},
	} {
		t.Run(tName, func(t *testing.T) {
			tCase(t)
		})
	}
}

func TestDeleteProject(t *testing.T) {
	ctx := t.Context()
	assert.NoError(t, db.ClearCollections(
		serviceModel.ProjectRefCollection,
		serviceModel.RepoRefCollection,
		fakeparameter.Collection,
		serviceModel.ProjectAliasCollection,
		serviceModel.ProjectVarsCollection,
		evergreen.ScopeCollection,
		user.Collection,
	))

	rm := testutil.NewEnvironment(ctx, t).RoleManager()
	assert.NoError(t, rm.AddScope(ctx, gimlet.Scope{
		ID:        serviceModel.GetRepoAdminScope("repo_ref"),
		Type:      evergreen.ProjectResourceType,
		Resources: []string{"repo_ref"},
	}))
	assert.NoError(t, rm.UpdateRole(ctx, gimlet.Role{
		ID:          serviceModel.GetRepoAdminRole("repo_ref"),
		Scope:       serviceModel.GetRepoAdminScope("repo_ref"),
		Permissions: gimlet.Permissions{evergreen.PermissionProjectSettings: evergreen.ProjectSettingsEdit.Value},
	}))

	u := user.DBUser{
		Id:          "me",
		SystemRoles: []string{serviceModel.GetRepoAdminRole("repo_ref")},
	}
	require.NoError(t, u.Insert(t.Context()))

	repo := serviceModel.RepoRef{
		ProjectRef: serviceModel.ProjectRef{
			Id:    "repo_ref",
			Owner: "mongodb",
			Repo:  "test_repo",
		},
	}
	assert.NoError(t, repo.Replace(t.Context()))

	// Projects expected to be successfully deleted
	numGoodProjects := 2
	var projects []serviceModel.ProjectRef
	for i := range numGoodProjects {
		project := serviceModel.ProjectRef{
			Id:                   fmt.Sprintf("id_%d", i),
			Owner:                "mongodb",
			Repo:                 "test_repo",
			Branch:               fmt.Sprintf("branch_%d", i),
			Enabled:              true,
			DisplayName:          fmt.Sprintf("display_%d", i),
			RepoRefId:            "repo_ref",
			PRTestingEnabled:     utility.TruePtr(),
			Admins:               []string{"admin0", "admin1"},
			NotifyOnBuildFailure: utility.TruePtr(),
		}

		projects = append(projects, project)
		require.NoError(t, project.Add(t.Context(), &u))
	}

	numAliases := 2
	for i := range numAliases {
		projAlias := serviceModel.ProjectAlias{
			ProjectID: projects[0].Id,
			Alias:     fmt.Sprintf("alias_%d", i),
			Variant:   fmt.Sprintf("variant_%d", i),
			Task:      fmt.Sprintf("task_%d", i),
		}

		require.NoError(t, projAlias.Upsert(t.Context()))
	}

	projVars := serviceModel.ProjectVars{
		Id:   projects[0].Id,
		Vars: map[string]string{"hello": "world"},
	}
	_, err := projVars.Upsert(t.Context())
	require.NoError(t, err)

	pdh := projectDeleteHandler{}

	// Test cases:
	// 0) Project with 2 ProjectAliases and a ProjectVars
	// 1) Project with 0 ProjectAliases and no ProjectVars
	for i := range numGoodProjects {
		pdh.projectName = projects[i].Id
		resp := pdh.Run(ctx)
		assert.Equal(t, http.StatusOK, resp.Status())

		hiddenProj, err := serviceModel.FindMergedProjectRef(t.Context(), projects[i].Id, "", true)
		assert.NoError(t, err)
		skeletonProj := serviceModel.ProjectRef{
			Id:        projects[i].Id,
			Owner:     repo.Owner,
			Repo:      repo.Repo,
			Branch:    projects[i].Branch,
			RepoRefId: repo.Id,
			Enabled:   false,
			Hidden:    utility.TruePtr(),
		}
		assert.Equal(t, skeletonProj, *hiddenProj)

		projAliases, err := serviceModel.FindAliasesForProjectFromDb(t.Context(), projects[i].Id)
		assert.NoError(t, err)
		assert.Empty(t, projAliases)

		skeletonProjVars := serviceModel.ProjectVars{
			Id:   projects[i].Id,
			Vars: map[string]string{},
		}
		projVars, err := serviceModel.FindOneProjectVars(t.Context(), projects[i].Id)
		assert.NoError(t, err)
		assert.Equal(t, skeletonProjVars, *projVars)
	}

	// Testing projects ineligible for deletion
	// Project that's already hidden
	pdh.projectName = projects[0].Id
	resp := pdh.Run(ctx)
	assert.Equal(t, http.StatusBadRequest, resp.Status())

	// Non-existent project
	pdh.projectName = "bad_project"
	resp = pdh.Run(ctx)
	assert.Equal(t, http.StatusBadRequest, resp.Status())

	// Project with UseRepoSettings == false
	nonTrackingProject := serviceModel.ProjectRef{
		Id:        "non_tracking_project",
		RepoRefId: "",
	}
	require.NoError(t, nonTrackingProject.Insert(t.Context()))
	pdh.projectName = nonTrackingProject.Id
	resp = pdh.Run(ctx)
	assert.Equal(t, http.StatusOK, resp.Status())
}

func TestGetProjectTaskExecutions(t *testing.T) {
	assert.NoError(t, db.ClearCollections(task.Collection, task.OldCollection, serviceModel.ProjectRefCollection))
	projRef := serviceModel.ProjectRef{
		Id:         "123",
		Identifier: "myProject",
	}
	assert.NoError(t, projRef.Insert(t.Context()))

	assert.NoError(t, db.ClearCollections(task.Collection, task.OldCollection))

	now := time.Now()
	earlier := time.Now().Add(-time.Hour)
	reallyEarly := now.Add(-12 * time.Hour)
	tasks := []task.Task{
		{
			Id:           "notFinished",
			Project:      "123",
			Status:       evergreen.TaskStarted,
			Requester:    evergreen.RepotrackerVersionRequester,
			BuildVariant: "bv1",
			DisplayName:  "task1",
			Execution:    1,
		},
		{
			Id:           "finished",
			Project:      "123",
			Status:       evergreen.TaskFailed,
			Requester:    evergreen.RepotrackerVersionRequester,
			BuildVariant: "bv1",
			DisplayName:  "task1",
			FinishTime:   now,
			Execution:    1,
		},
		{
			Id:           "finishedEarlier",
			Project:      "123",
			Status:       evergreen.TaskFailed,
			Requester:    evergreen.RepotrackerVersionRequester,
			BuildVariant: "bv1",
			DisplayName:  "task1",
			FinishTime:   earlier,
			Execution:    1,
		},
		{
			Id:           "patch",
			Project:      "123",
			Status:       evergreen.TaskSucceeded,
			Requester:    evergreen.PatchVersionRequester,
			BuildVariant: "bv1",
			DisplayName:  "task1",
			FinishTime:   now,
			Execution:    1,
		},
		{
			Id:           "tooEarly",
			Project:      "123",
			Status:       evergreen.TaskSucceeded,
			Requester:    evergreen.RepotrackerVersionRequester,
			BuildVariant: "bv1",
			DisplayName:  "task1",
			FinishTime:   reallyEarly,
			Execution:    1,
		},
		{
			Id:           "wrongTask",
			Project:      "123",
			Status:       evergreen.TaskFailed,
			Requester:    evergreen.RepotrackerVersionRequester,
			BuildVariant: "bv1",
			DisplayName:  "task2",
			FinishTime:   now,
			Execution:    1,
		},
		{
			Id:           "wrongVariant",
			Project:      "123",
			Status:       evergreen.TaskFailed,
			Requester:    evergreen.RepotrackerVersionRequester,
			BuildVariant: "bv2",
			DisplayName:  "task1",
			FinishTime:   now,
			Execution:    1,
		},
	}
	for _, each := range tasks {
		assert.NoError(t, each.Insert(t.Context()))
		each.Execution = 0
		// Duplicate everything for the old task collection to ensure this is working.
		assert.NoError(t, db.Insert(t.Context(), task.OldCollection, each))
	}
	for testName, test := range map[string]func(*testing.T, *getProjectTaskExecutionsHandler){
		"parseSuccess": func(t *testing.T, rm *getProjectTaskExecutionsHandler) {
			body := []byte(
				`{
                     "task_name": "t1",
                     "build_variant": "bv1",
                     "requesters": ["gitter_request"],
                     "start_time": "2022-11-02T00:00:00.000Z",
                     "end_time": "2022-11-03T00:00:00.000Z"
                 }`)
			req, _ := http.NewRequest(http.MethodGet, "https://example.com/api/rest/v2/projects/myProject/excutions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "myProject"})

			err := rm.Parse(context.Background(), req)

			assert.NoError(t, err)
			assert.Equal(t, "123", rm.projectId)
			assert.Equal(t, "t1", rm.opts.TaskName)
			assert.Equal(t, "bv1", rm.opts.BuildVariant)
			assert.Equal(t, []string{"gitter_request"}, rm.opts.Requesters)
			assert.Equal(t, time.Date(2022, 11, 02, 0, 0, 0, 0, time.UTC), rm.startTime)
			assert.Equal(t, time.Date(2022, 11, 03, 0, 0, 0, 0, time.UTC), rm.endTime)
		},
		"parseNoStartErrors": func(t *testing.T, rm *getProjectTaskExecutionsHandler) {
			body := []byte(
				`{
                     "task_name": "t1",
                     "build_variant": "bv1",
                     "requesters": ["gitter_request"],
                     "end_time": "2022-11-03T00:00:00.000Z"
                 }`)
			req, _ := http.NewRequest(http.MethodGet, "https://example.com/api/rest/v2/projects/myProject/excutions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "myProject"})

			err := rm.Parse(context.Background(), req)
			assert.Error(t, err)
		},
		"parseNoEndSucceeds": func(t *testing.T, rm *getProjectTaskExecutionsHandler) {
			body := []byte(
				`{
                     "task_name": "t1",
                     "build_variant": "bv1",
                     "requesters": ["gitter_request"],
                     "start_time": "2022-11-02T00:00:00.000Z"
                 }`)
			req, _ := http.NewRequest(http.MethodGet, "https://example.com/api/rest/v2/projects/myProject/excutions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "myProject"})

			err := rm.Parse(context.Background(), req)
			assert.NoError(t, err)
			assert.Equal(t, "123", rm.projectId)
			assert.Equal(t, "t1", rm.opts.TaskName)
			assert.Equal(t, "bv1", rm.opts.BuildVariant)
			assert.Equal(t, []string{"gitter_request"}, rm.opts.Requesters)
			assert.Equal(t, time.Date(2022, 11, 02, 0, 0, 0, 0, time.UTC), rm.startTime)
			assert.True(t, utility.IsZeroTime(rm.endTime))
		},
		"parseNoRequesterSuccess": func(t *testing.T, rm *getProjectTaskExecutionsHandler) {
			body := []byte(
				`{
                     "task_name": "t1",
                     "build_variant": "bv1",
                     "start_time": "2022-11-02T00:00:00.000Z",
                     "end_time": "2022-11-03T00:00:00.000Z"
                 }`)
			req, _ := http.NewRequest(http.MethodGet, "https://example.com/api/rest/v2/projects/myProject/executions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "myProject"})

			err := rm.Parse(context.Background(), req)
			assert.NoError(t, err)
		},
		"parseInvalidRequester": func(t *testing.T, rm *getProjectTaskExecutionsHandler) {
			body := []byte(
				`{
                     "task_name": "t1",
                     "build_variant": "bv1",
                     "requesters": ["what_am_i"],
                     "start_time": "2022-11-02T00:00:00.000Z",
                     "end_time": "2022-11-03T00:00:00.000Z"
                 }`)
			req, _ := http.NewRequest(http.MethodGet, "https://example.com/api/rest/v2/projects/proj/num_excutions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "proj"})

			err := rm.Parse(context.Background(), req)
			assert.Error(t, err)
		},
		"parseInvalidTime": func(t *testing.T, rm *getProjectTaskExecutionsHandler) {
			body := []byte(
				`{
                     "task_name": "t1",
                     "build_variant": "bv1",
                     "requesters": ["gitter_request"],
                     "start_time": "2022-11-02T00:00:00",
                     "end_time": "2022-11-03T00:00:00"
                 }`)
			req, _ := http.NewRequest(http.MethodGet, "https://example.com/api/rest/v2/projects/myProject/excutions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "myProject"})

			err := rm.Parse(context.Background(), req)
			assert.Error(t, err)
		},
		"parseInvalidTimeRange": func(t *testing.T, rm *getProjectTaskExecutionsHandler) {
			body := []byte(
				`{
                     "task_name": "t1",
                     "build_variant": "bv1",
                     "requesters": ["gitter_request"],
                     "start_time": "2022-11-04T00:00:00.000Z",
                     "end_time": "2022-11-03T00:00:00.000Z"
                 }`)
			req, _ := http.NewRequest(http.MethodGet, "https://example.com/api/rest/v2/projects/myProject/excutions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "myProject"})

			err := rm.Parse(context.Background(), req)
			assert.Error(t, err)
		},
		"parseNoBuildVariant": func(t *testing.T, rm *getProjectTaskExecutionsHandler) {
			body := []byte(
				`{
                     "task_name": "t1",
                     "requesters": ["gitter_request"],
                     "start_time": "2022-11-02T00:00:00.000Z",
                     "end_time": "2022-11-03T00:00:00.000Z"
                 }`)
			req, _ := http.NewRequest(http.MethodGet, "https://example.com/api/rest/v2/projects/myProject/excutions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": "myProject"})

			err := rm.Parse(context.Background(), req)
			assert.Error(t, err)
		},
		"successfulRun": func(t *testing.T, rm *getProjectTaskExecutionsHandler) {
			rm.projectId = "123"
			rm.opts.BuildVariant = "bv1"
			rm.opts.TaskName = "task1"
			rm.startTime = now.Add(-20 * time.Hour)

			// Should include the finished tasks in both new and old.
			resp := rm.Run(context.Background())
			assert.NotNil(t, resp)
			assert.NotNil(t, resp.Data())
			respModel := resp.Data().(model.ProjectTaskExecutionResp)
			assert.Equal(t, 6, respModel.NumCompleted)
		},
		"emptyRun": func(t *testing.T, rm *getProjectTaskExecutionsHandler) {
			rm.projectId = "nothing"
			rm.opts.BuildVariant = "bv1"
			rm.opts.TaskName = "task1"
			rm.startTime = now.Add(-20 * time.Hour)

			resp := rm.Run(context.Background())
			assert.NotNil(t, resp)
			assert.NotNil(t, resp.Data())
			respModel := resp.Data().(model.ProjectTaskExecutionResp)
			assert.Equal(t, 0, respModel.NumCompleted)
		},
	} {
		t.Run(testName, func(t *testing.T) {
			rm := makeGetProjectTaskExecutionsHandler().(*getProjectTaskExecutionsHandler)
			test(t, rm)
		})
	}
}

func TestModifyProjectVersions(t *testing.T) {
	ctx := context.Background()
	ctx = gimlet.AttachUser(ctx, &user.DBUser{Id: "user"})
	assert := assert.New(t)
	assert.NoError(db.ClearCollections(serviceModel.ProjectRefCollection))
	const projectId = "proj"
	project := serviceModel.ProjectRef{
		Id: projectId,
	}
	assert.NoError(project.Insert(t.Context()))
	for testName, test := range map[string]func(*testing.T, *modifyProjectVersionsHandler){
		"parseSuccess": func(t *testing.T, rm *modifyProjectVersionsHandler) {
			body := []byte(`
{
	"priority": -1,
	"revision_start": 4,
	"revision_end": 1
}
			`)
			req, _ := http.NewRequest(http.MethodPatch, "https://example.com/rest/v2/projects/something-else/versions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": projectId})
			err := rm.Parse(ctx, req)
			assert.NoError(err)
			assert.Equal(evergreen.DisabledTaskPriority, utility.FromInt64Ptr(rm.opts.Priority))
			assert.Equal(4, rm.opts.RevisionStart)
			assert.Equal(1, rm.opts.RevisionEnd)
		},
		"parseSuccessTimestamp": func(t *testing.T, rm *modifyProjectVersionsHandler) {
			body := []byte(`
{
	"priority": -1,
	"start_time_str": "2022-11-02T00:00:00.000Z",
	"end_time_str": "2022-11-03T00:00:00.000Z"
}
			`)
			req, _ := http.NewRequest(http.MethodPatch, "https://example.com/rest/v2/projects/something-else/versions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": projectId})
			err := rm.Parse(ctx, req)
			assert.NoError(err)
			assert.Equal(evergreen.DisabledTaskPriority, utility.FromInt64Ptr(rm.opts.Priority))
			assert.Equal(time.Date(2022, 11, 2, 0, 0, 0, 0, time.UTC), rm.startTime)
			assert.Equal(time.Date(2022, 11, 3, 0, 0, 0, 0, time.UTC), rm.endTime)
		},
		"parseFaiWithNoPriority": func(t *testing.T, rm *modifyProjectVersionsHandler) {
			body := []byte(`
{
	"revision_start": 4,
	"revision_end": 1
}
			`)
			req, _ := http.NewRequest(http.MethodPatch, "https://example.com/rest/v2/projects/something-else/versions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": projectId})
			err := rm.Parse(ctx, req)
			assert.Error(err)
		},
		"parseFaiWithInvalidStartAndEnd": func(t *testing.T, rm *modifyProjectVersionsHandler) {
			body := []byte(`
{
	"priority": -1,
	"revision_start": 1,
	"revision_end": 4
}
			`)
			req, _ := http.NewRequest(http.MethodPatch, "https://example.com/rest/v2/projects/something-else/versions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": projectId})
			err := rm.Parse(ctx, req)
			assert.Error(err)
		},
		"parseFaiWithTimeStampAndOrder": func(t *testing.T, rm *modifyProjectVersionsHandler) {
			body := []byte(`
{
	"priority": -1,
	"revision_start": 1,
	"revision_end": 4
	"start_time_str": "2022-11-02T00:00:00.000Z",
	"end_time_str": "2022-11-03T00:00:00.000Z"
}
			`)
			req, _ := http.NewRequest(http.MethodPatch, "https://example.com/rest/v2/projects/something-else/versions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": projectId})
			err := rm.Parse(ctx, req)
			assert.Error(err)
		},
		"parseFaiWithInvalidTimeStamp": func(t *testing.T, rm *modifyProjectVersionsHandler) {
			body := []byte(`
{
	"priority": -1,
	"revision_start": 1,
	"revision_end": 4
	"start_time_str": "2022-11-03T00:00:00.000Z",
	"end_time_str": "2022-11-02T00:00:00.000Z"
}
			`)
			req, _ := http.NewRequest(http.MethodPatch, "https://example.com/rest/v2/projects/something-else/versions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": projectId})
			err := rm.Parse(ctx, req)
			assert.Error(err)
		},
		"parseFaiWithNoTimestampOrOrder": func(t *testing.T, rm *modifyProjectVersionsHandler) {
			body := []byte(`
{
	"priority": -1,
}
			`)
			req, _ := http.NewRequest(http.MethodPost, "https://example.com/rest/v2/projects/something-else/versions", bytes.NewBuffer(body))
			req = gimlet.SetURLVars(req, map[string]string{"project_id": projectId})
			err := rm.Parse(ctx, req)
			assert.Error(err)
		},
		"runSucceeds": func(t *testing.T, rm *modifyProjectVersionsHandler) {
			rm.projectId = projectId
			rm.opts = serviceModel.ModifyVersionsOptions{
				Priority:      utility.ToInt64Ptr(evergreen.DisabledTaskPriority),
				RevisionStart: 4,
				RevisionEnd:   1,
				Requester:     evergreen.RepotrackerVersionRequester,
			}
			resp := rm.Run(ctx)
			assert.NotNil(resp)
			assert.Equal(http.StatusOK, resp.Status())
			foundTasks, err := task.FindWithFields(ctx, task.ByVersions([]string{"v1", "v2", "v3", "v4"}), task.IdKey, task.PriorityKey, task.ActivatedKey)
			assert.NoError(err)
			assert.Len(foundTasks, 4)
			var count int
			for _, tsk := range foundTasks {
				if tsk.Priority == evergreen.DisabledTaskPriority && !tsk.Activated {
					count++
				}
			}
			assert.Equal(4, count)
		},
		"runSucceedsTimeStamp": func(t *testing.T, rm *modifyProjectVersionsHandler) {
			rm.projectId = projectId
			rm.opts = serviceModel.ModifyVersionsOptions{
				Priority:  utility.ToInt64Ptr(evergreen.DisabledTaskPriority),
				Requester: evergreen.RepotrackerVersionRequester,
			}
			rm.startTime = time.Date(2022, 11, 2, 0, 0, 0, 0, time.UTC)
			rm.endTime = time.Date(2022, 11, 3, 0, 0, 0, 0, time.UTC)
			resp := rm.Run(ctx)
			assert.NotNil(resp)
			assert.Equal(http.StatusOK, resp.Status())
			foundTasks, err := task.FindWithFields(ctx, task.ByVersions([]string{"v1", "v2", "v3", "v4"}), task.IdKey, task.PriorityKey, task.ActivatedKey)
			assert.NoError(err)
			assert.Len(foundTasks, 4)
			var count int
			for _, tsk := range foundTasks {
				if tsk.Priority == evergreen.DisabledTaskPriority && !tsk.Activated {
					count++
				}
			}
			assert.Equal(2, count)
		},
	} {
		t.Run(testName, func(t *testing.T) {
			assert.NoError(db.ClearCollections(serviceModel.VersionCollection, task.Collection, build.Collection))
			v1 := serviceModel.Version{
				Id:                  "v1",
				Identifier:          projectId,
				Requester:           evergreen.RepotrackerVersionRequester,
				RevisionOrderNumber: 1,
				CreateTime:          time.Date(2022, time.November, 1, 0, 0, 0, 0, time.UTC),
			}
			assert.NoError(v1.Insert(t.Context()))
			v2 := serviceModel.Version{
				Id:                  "v2",
				Identifier:          projectId,
				Requester:           evergreen.RepotrackerVersionRequester,
				RevisionOrderNumber: 2,
				CreateTime:          time.Date(2022, time.November, 2, 0, 0, 0, 0, time.UTC),
			}
			assert.NoError(v2.Insert(t.Context()))
			v3 := serviceModel.Version{
				Id:                  "v3",
				Identifier:          projectId,
				Requester:           evergreen.RepotrackerVersionRequester,
				RevisionOrderNumber: 3,
				CreateTime:          time.Date(2022, time.November, 3, 0, 0, 0, 0, time.UTC),
			}
			assert.NoError(v3.Insert(t.Context()))
			v4 := serviceModel.Version{
				Id:                  "v4",
				Identifier:          projectId,
				Requester:           evergreen.RepotrackerVersionRequester,
				RevisionOrderNumber: 4,
				CreateTime:          time.Date(2022, time.November, 4, 0, 0, 0, 0, time.UTC),
			}
			assert.NoError(v4.Insert(t.Context()))
			tasks := []task.Task{
				{
					Version:   "v1",
					BuildId:   "b1",
					Id:        "t1",
					Activated: true,
				},
				{
					Version:   "v2",
					BuildId:   "b2",
					Id:        "t2",
					Activated: true,
				},
				{
					Version:   "v3",
					BuildId:   "b3",
					Id:        "t3",
					Activated: true,
				},
				{
					Version:   "v4",
					BuildId:   "b4",
					Id:        "t4",
					Activated: true,
				},
			}
			builds := []build.Build{
				{
					Id:      "b1",
					Version: "v1",
				},
				{
					Id:      "b2",
					Version: "v2",
				},
				{
					Id:      "b3",
					Version: "v3",
				},
				{
					Id:      "b4",
					Version: "v4",
				},
			}
			for _, tsk := range tasks {
				assert.NoError(tsk.Insert(t.Context()))
			}
			for _, b := range builds {
				assert.NoError(b.Insert(t.Context()))
			}
			rm := makeModifyProjectVersionsHandler().(*modifyProjectVersionsHandler)
			test(t, rm)
		})
	}
}

func TestPostBackstageVariables(t *testing.T) {
	t.Cleanup(func() {
		require.NoError(t, db.ClearCollections(serviceModel.RepoRefCollection, serviceModel.ProjectRefCollection, serviceModel.ProjectVarsCollection, event.EventCollection))
	})

	for tName, tCase := range map[string]func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars){
		"ParseSucceedsWithValidVariablesToAdd": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			body := []byte(`{
                "vars": [
                    {"name": "__default_bucket", "value": "updated_bucket"},
                    {"name": "__default_bucket_role_arn", "value": "arn:aws:iam::123456789:role/test"}
                ]
            }`)

			req, err := http.NewRequest(http.MethodPost, "http://example.com/api/rest/v2/projects/test_project/backstage_variables", bytes.NewBuffer(body))
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": pRef.Id})

			ctx := gimlet.AttachUser(t.Context(), &user.DBUser{Id: backstageUser})

			require.NoError(t, h.Parse(ctx, req))

			assert.Equal(t, pRef.Id, h.projectID)
			assert.Equal(t, backstageUser, h.userID)
			require.Len(t, h.opts.Vars, 2)
			assert.Equal(t, "__default_bucket", h.opts.Vars[0].Name)
			assert.Equal(t, "updated_bucket", h.opts.Vars[0].Value)
			assert.Equal(t, "__default_bucket_role_arn", h.opts.Vars[1].Name)
			assert.Equal(t, "arn:aws:iam::123456789:role/test", h.opts.Vars[1].Value)
			assert.Empty(t, h.opts.VarsToDelete)
		},
		"ParseSucceedsWithValidVariablesToDelete": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			body := []byte(`{
                "vars_to_delete": ["__default_bucket", "__default_bucket_role_arn"]
            }`)

			req, err := http.NewRequest(http.MethodPost, "http://example.com/api/rest/v2/projects/test_project/backstage_variables", bytes.NewBuffer(body))
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": pRef.Id})

			ctx := gimlet.AttachUser(t.Context(), &user.DBUser{Id: backstageUser})

			require.NoError(t, h.Parse(ctx, req))

			assert.Equal(t, pRef.Id, h.projectID)
			assert.Empty(t, h.opts.Vars)
			require.Len(t, h.opts.VarsToDelete, 2)
			assert.Equal(t, "__default_bucket", h.opts.VarsToDelete[0])
			assert.Equal(t, "__default_bucket_role_arn", h.opts.VarsToDelete[1])
		},
		"ParseFailsWithNoVarsToModify": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			body := []byte(`{
                "vars": [],
                "vars_to_delete": []
            }`)

			req, err := http.NewRequest(http.MethodPost, "http://example.com/api/rest/v2/projects/test_project/backstage_variables", bytes.NewBuffer(body))
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": pRef.Id})

			ctx := gimlet.AttachUser(t.Context(), &user.DBUser{Id: backstageUser})

			assert.Error(t, h.Parse(ctx, req))
		},
		"ParseFailsWithInvalidJSON": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			body := []byte(`{invalid json`)

			req, err := http.NewRequest(http.MethodPost, "http://example.com/api/rest/v2/projects/test_project/backstage_variables", bytes.NewBuffer(body))
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": pRef.Id})

			ctx := gimlet.AttachUser(t.Context(), &user.DBUser{Id: backstageUser})

			assert.Error(t, h.Parse(ctx, req))
		},
		"ParseFailsWithUnauthorizedVariableNameToAdd": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			body := []byte(`{
                "vars": [
                    {"name": "unauthorized_var", "value": "some_value"}
                ]
            }`)

			req, err := http.NewRequest(http.MethodPost, "http://example.com/api/rest/v2/projects/test_project/backstage_variables", bytes.NewBuffer(body))
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": pRef.Id})

			ctx := gimlet.AttachUser(t.Context(), &user.DBUser{Id: backstageUser})

			assert.Error(t, h.Parse(ctx, req))
		},
		"ParseFailsWithUnauthorizedVariableNameToDelete": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			body := []byte(`{
                "vars_to_delete": ["existing_var"]
            }`)

			req, err := http.NewRequest(http.MethodPost, "http://example.com/api/rest/v2/projects/test_project/backstage_variables", bytes.NewBuffer(body))
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": pRef.Id})

			ctx := gimlet.AttachUser(t.Context(), &user.DBUser{Id: backstageUser})

			assert.Error(t, h.Parse(ctx, req))
		},
		"ParseFailsWithMixOfAuthorizedAndUnauthorizedVariables": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			body := []byte(`{
                "vars": [
                    {"name": "__default_bucket", "value": "updated_bucket"},
                    {"name": "unauthorized_var", "value": "some_value"}
                ]
            }`)

			req, err := http.NewRequest(http.MethodPost, "http://example.com/api/rest/v2/projects/test_project/backstage_variables", bytes.NewBuffer(body))
			require.NoError(t, err)
			req = gimlet.SetURLVars(req, map[string]string{"project_id": pRef.Id})

			ctx := gimlet.AttachUser(t.Context(), &user.DBUser{Id: backstageUser})

			assert.Error(t, h.Parse(ctx, req))
		},
		"RunSucceedsWithNewAndUpdatedVars": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			h.projectID = pRef.Id
			h.userID = backstageUser
			h.opts = backstageProjectVarsPostOptions{
				Vars: []backstageProjectVar{
					{Name: "__default_bucket", Value: "updated_bucket"},
					{Name: "__default_bucket_role_arn", Value: "arn:aws:iam::123456789:role/new"},
				},
			}

			resp := h.Run(t.Context())
			require.NotZero(t, resp)
			assert.Equal(t, http.StatusOK, resp.Status())

			updatedVars, err := serviceModel.FindOneProjectVars(t.Context(), pRef.Id)
			assert.NoError(t, err)
			require.NotZero(t, updatedVars)
			assert.Equal(t, "updated_bucket", updatedVars.Vars["__default_bucket"])
			assert.Equal(t, "arn:aws:iam::123456789:role/new", updatedVars.Vars["__default_bucket_role_arn"])
			assert.Equal(t, originalVars.Vars["existing_var"], updatedVars.Vars["existing_var"])

			events, err := serviceModel.MostRecentProjectEvents(t.Context(), pRef.Id, 1)
			require.NoError(t, err)
			require.Len(t, events, 1)
			assert.Equal(t, events[0].ResourceId, pRef.Id)
			assert.Equal(t, events[0].ResourceType, event.EventResourceTypeProject)
			assert.Equal(t, events[0].EventType, event.EventTypeProjectModified)
		},
		"RunSucceedsWithDeletes": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			h.projectID = pRef.Id
			h.userID = backstageUser
			h.opts = backstageProjectVarsPostOptions{
				VarsToDelete: []string{"__default_bucket"},
			}

			resp := h.Run(t.Context())
			require.NotZero(t, resp)
			assert.Equal(t, http.StatusOK, resp.Status())

			updatedVars, err := serviceModel.FindOneProjectVars(t.Context(), h.projectID)
			assert.NoError(t, err)
			require.NotZero(t, updatedVars)
			_, ok := updatedVars.Vars["__default_bucket"]
			assert.False(t, ok)
			assert.Equal(t, originalVars.Vars["existing_var"], updatedVars.Vars["existing_var"])

			events, err := serviceModel.MostRecentProjectEvents(t.Context(), pRef.Id, 1)
			require.NoError(t, err)
			require.Len(t, events, 1)
			assert.Equal(t, events[0].ResourceId, pRef.Id)
			assert.Equal(t, events[0].ResourceType, event.EventResourceTypeProject)
			assert.Equal(t, events[0].EventType, event.EventTypeProjectModified)
		},
		"RunCanModifyRepoVars": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			h.projectID = pRef.RepoRefId
			h.opts = backstageProjectVarsPostOptions{
				Vars: []backstageProjectVar{
					{Name: "__default_bucket", Value: "repo_level_bucket"},
				},
			}

			resp := h.Run(t.Context())
			require.NotZero(t, resp)
			assert.Equal(t, http.StatusOK, resp.Status())

			updatedVars, err := serviceModel.FindOneProjectVars(t.Context(), pRef.RepoRefId)
			assert.NoError(t, err)
			require.NotZero(t, updatedVars)
			assert.Equal(t, "repo_level_bucket", updatedVars.Vars["__default_bucket"])

			events, err := serviceModel.MostRecentProjectEvents(t.Context(), pRef.RepoRefId, 1)
			require.NoError(t, err)
			require.Len(t, events, 1)
			assert.Equal(t, events[0].ResourceId, pRef.RepoRefId)
			assert.Equal(t, events[0].ResourceType, event.EventResourceTypeProject)
			assert.Equal(t, events[0].EventType, event.EventTypeProjectModified)
		},
		"RunDoesNotModifyRepoVarsWhenTargetingBranchProject": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			h.projectID = pRef.Id
			h.opts = backstageProjectVarsPostOptions{
				VarsToDelete: []string{"__default_bucket_role_arn"},
			}

			resp := h.Run(t.Context())
			require.NotZero(t, resp)
			assert.Equal(t, http.StatusOK, resp.Status())

			currentVars, err := serviceModel.FindOneProjectVars(t.Context(), pRef.Id)
			assert.NoError(t, err)
			require.NotZero(t, currentVars)
			assert.Equal(t, originalVars.Vars, currentVars.Vars)

			events, err := serviceModel.MostRecentProjectEvents(t.Context(), pRef.Id, 1)
			require.NoError(t, err)
			assert.Len(t, events, 0, "should not log an event because branch project being modified does not have the variable to delete")
		},
		"RunNoopsWithNoChanges": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			h.projectID = pRef.Id
			h.opts = backstageProjectVarsPostOptions{
				VarsToDelete: []string{"__default_bucket_role_arn"},
			}

			resp := h.Run(t.Context())
			require.NotZero(t, resp)
			assert.Equal(t, http.StatusOK, resp.Status())

			currentVars, err := serviceModel.FindOneProjectVars(t.Context(), pRef.Id)
			assert.NoError(t, err)
			require.NotZero(t, currentVars)
			assert.Equal(t, originalVars.Vars, currentVars.Vars)

			events, err := serviceModel.MostRecentProjectEvents(t.Context(), pRef.Id, 1)
			require.NoError(t, err)
			assert.Len(t, events, 0, "should not log an event when no project vars were modified")
		},
		"RunFailsWithNonexistentProject": func(t *testing.T, h *backstageVariablesPostHandler, pRef *serviceModel.ProjectRef, originalVars *serviceModel.ProjectVars) {
			h.projectID = "nonexistent_project"
			h.opts = backstageProjectVarsPostOptions{
				Vars: []backstageProjectVar{
					{Name: "__default_bucket", Value: "some_bucket"},
				},
			}

			resp := h.Run(t.Context())
			require.NotZero(t, resp)
			assert.Equal(t, http.StatusNotFound, resp.Status())
		},
	} {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(serviceModel.RepoRefCollection, serviceModel.ProjectRefCollection, serviceModel.ProjectVarsCollection, event.EventCollection))

			repoRef := &serviceModel.RepoRef{
				ProjectRef: serviceModel.ProjectRef{
					Id: "test_repo",
				},
			}
			require.NoError(t, repoRef.Replace(t.Context()))

			pRef := &serviceModel.ProjectRef{
				Id:        "test_project",
				RepoRefId: repoRef.Id,
			}
			require.NoError(t, pRef.Insert(t.Context()))
			vars := &serviceModel.ProjectVars{
				Id: pRef.Id,
				Vars: map[string]string{
					"existing_var":     "existing_value",
					"__default_bucket": "project_bucket",
				},
			}
			_, err := vars.Upsert(t.Context())
			require.NoError(t, err)

			h, ok := makeBackstageVariablesPost().(*backstageVariablesPostHandler)
			require.True(t, ok)

			tCase(t, h, pRef, vars)
		})
	}
}

func TestMergeListWithDeletions(t *testing.T) {
	t.Run("NoChangesPreservesOriginalOrder", func(t *testing.T) {
		result := mergeListWithDeletions([]string{"d", "b", "a"}, nil, nil)
		assert.Equal(t, []string{"d", "b", "a"}, result)
	})
	t.Run("AdditionsAppendedAtEnd", func(t *testing.T) {
		result := mergeListWithDeletions([]string{"d", "b", "a"}, []string{"c"}, nil)
		assert.Equal(t, []string{"d", "b", "a", "c"}, result)
	})
	t.Run("DeletionsRemoveWithoutReordering", func(t *testing.T) {
		result := mergeListWithDeletions([]string{"d", "b", "a"}, nil, []string{"b"})
		assert.Equal(t, []string{"d", "a"}, result)
	})
	t.Run("AddAndDeleteSimultaneously", func(t *testing.T) {
		result := mergeListWithDeletions([]string{"d", "b", "a"}, []string{"c"}, []string{"b"})
		assert.Equal(t, []string{"d", "a", "c"}, result)
	})
	t.Run("DuplicatesInOriginalAreDeduped", func(t *testing.T) {
		result := mergeListWithDeletions([]string{"a", "b", "a"}, []string{"c"}, nil)
		assert.Equal(t, []string{"a", "b", "c"}, result)
	})
	t.Run("AddingExistingItemIsNoOp", func(t *testing.T) {
		result := mergeListWithDeletions([]string{"d", "b", "a"}, []string{"b"}, nil)
		assert.Equal(t, []string{"d", "b", "a"}, result)
	})
}
