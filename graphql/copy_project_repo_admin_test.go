package graphql

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/gimlet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCopyProjectRequiresSourceRepoAdmin verifies that project admin access alone is not
// sufficient to copy a project attached to a repo the user does not administer, and that
// the same request succeeds once the user is an admin of that repo.
func TestCopyProjectRequiresSourceRepoAdmin(t *testing.T) {
	setupPermissions(t)

	usr := &user.DBUser{
		Id:          testUser,
		SystemRoles: []string{"admin_project"},
	}
	require.NoError(t, usr.Insert(t.Context()))

	repoRef := model.RepoRef{ProjectRef: model.ProjectRef{
		Id:    "repo_id",
		Owner: "repo-owner",
		Repo:  "repo-name",
	}}
	require.NoError(t, repoRef.Replace(t.Context()))

	projectRef := model.ProjectRef{
		Id:         "project_id",
		Identifier: "project_identifier",
		Owner:      repoRef.Owner,
		Repo:       repoRef.Repo,
		Branch:     "main",
		RepoRefId:  repoRef.Id,
	}
	require.NoError(t, projectRef.Insert(t.Context()))

	runCopyProject := func() []struct {
		Message string `json:"message"`
	} {
		payload, err := json.Marshal(map[string]any{
			"operationName": "CopyProject",
			"query": `mutation CopyProject($project: CopyProjectInput!) {
				copyProject(project: $project) {
					id
				}
			}`,
			"variables": map[string]any{
				"project": map[string]any{
					"projectIdToCopy":      projectRef.Id,
					"newProjectIdentifier": "copied_project_identifier",
				},
			},
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/graphql/query", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(gimlet.AttachUser(req.Context(), usr))
		recorder := httptest.NewRecorder()
		handler.NewDefaultServer(NewExecutableSchema(NewConfig())).ServeHTTP(recorder, req)

		require.Equal(t, http.StatusOK, recorder.Code)
		var response struct {
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
		return response.Errors
	}

	errors := runCopyProject()
	require.Len(t, errors, 1)
	assert.Contains(t, errors[0].Message, "is not an admin of repo 'repo-owner/repo-name'")

	copied, err := model.FindBranchProjectRef(t.Context(), "copied_project_identifier")
	require.NoError(t, err)
	assert.Nil(t, copied, "project should not be created for a non-repo-admin")

	// Making the user an admin of the repo allows the same request to succeed.
	rm := evergreen.GetEnvironment().RoleManager()
	require.NoError(t, rm.AddScope(t.Context(), gimlet.Scope{
		ID:        model.GetRepoAdminScope(repoRef.Id),
		Type:      evergreen.ProjectResourceType,
		Resources: []string{repoRef.Id},
	}))
	require.NoError(t, rm.AddScope(t.Context(), gimlet.Scope{
		ID:        model.GetUnrestrictedBranchProjectsScope(repoRef.Id),
		Type:      evergreen.ProjectResourceType,
		Resources: []string{repoRef.Id},
	}))
	require.NoError(t, rm.UpdateRole(t.Context(), gimlet.Role{
		ID:          model.GetRepoAdminRole(repoRef.Id),
		Scope:       model.GetRepoAdminScope(repoRef.Id),
		Permissions: gimlet.Permissions{evergreen.PermissionProjectSettings: evergreen.ProjectSettingsEdit.Value},
	}))
	require.NoError(t, usr.AddRole(t.Context(), model.GetRepoAdminRole(repoRef.Id)))

	errors = runCopyProject()
	require.Empty(t, errors, "response errors: %v", errors)

	copied, err = model.FindBranchProjectRef(t.Context(), "copied_project_identifier")
	require.NoError(t, err)
	require.NotNil(t, copied)
	assert.Equal(t, repoRef.Id, copied.RepoRefId)
}
