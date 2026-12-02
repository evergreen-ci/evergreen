package graphql

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/graphql/loaders"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/build"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/gimlet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpstreamProjectRequiresUpstreamTaskViewPermission(t *testing.T) {
	setupPermissions(t)
	ctx := t.Context()

	upstream := model.ProjectRef{Id: "project_id", Identifier: "upstream"}
	downstream := model.ProjectRef{Id: "downstream_id", Identifier: "downstream"}
	require.NoError(t, upstream.Insert(ctx))
	require.NoError(t, downstream.Insert(ctx))

	roleManager := evergreen.GetEnvironment().RoleManager()
	downstreamScope := gimlet.Scope{
		ID:        "downstream_scope",
		Type:      evergreen.ProjectResourceType,
		Resources: []string{downstream.Id},
	}
	require.NoError(t, roleManager.AddScope(ctx, downstreamScope))
	downstreamViewRole := gimlet.Role{
		ID:          "view_downstream_tasks",
		Scope:       downstreamScope.ID,
		Permissions: map[string]int{evergreen.PermissionTasks: evergreen.TasksView.Value},
	}
	require.NoError(t, roleManager.UpdateRole(ctx, downstreamViewRole))

	upstreamVersion := model.Version{Id: "upstream_version", Identifier: upstream.Id}
	upstreamBuild := build.Build{Id: "upstream_build", Version: upstreamVersion.Id, Project: upstream.Id}
	upstreamTask := task.Task{Id: "upstream_task", Version: upstreamVersion.Id, BuildId: upstreamBuild.Id, Project: upstream.Id}
	require.NoError(t, upstreamVersion.Insert(ctx))
	require.NoError(t, upstreamBuild.Insert(ctx))
	require.NoError(t, upstreamTask.Insert(ctx))

	srv := loaders.Middleware(handler.NewDefaultServer(NewExecutableSchema(New("/graphql"))))
	for _, trigger := range []struct {
		name string
		kind string
		id   string
	}{
		{name: "TaskTrigger", kind: model.ProjectTriggerLevelTask, id: upstreamTask.Id},
		{name: "BuildTrigger", kind: model.ProjectTriggerLevelBuild, id: upstreamBuild.Id},
		{name: "PushTrigger", kind: model.ProjectTriggerLevelPush, id: upstream.Id},
	} {
		t.Run(trigger.name, func(t *testing.T) {
			version := model.Version{
				Id:          "downstream_" + trigger.kind,
				Identifier:  downstream.Id,
				Requester:   evergreen.TriggerRequester,
				TriggerType: trigger.kind,
				TriggerID:   trigger.id,
			}
			require.NoError(t, version.Insert(t.Context()))
			payload, err := json.Marshal(map[string]any{
				"query":     `query($id: String!) { version(versionId: $id) { id upstreamProject { project } } }`,
				"variables": map[string]string{"id": version.Id},
			})
			require.NoError(t, err)

			for _, viewer := range []struct {
				name        string
				roles       []string
				wantProject string
			}{
				{name: "DownstreamViewerReceivesNull", roles: []string{downstreamViewRole.ID}},
				{name: "UpstreamViewerReceivesProject", roles: []string{downstreamViewRole.ID, "view_task"}, wantProject: upstream.Identifier},
			} {
				t.Run(viewer.name, func(t *testing.T) {
					usr := &user.DBUser{Id: viewer.name, SystemRoles: viewer.roles}
					reqCtx := gimlet.AttachUser(t.Context(), usr)
					req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/graphql/query", bytes.NewReader(payload))
					req.Header.Set("Content-Type", "application/json")
					recorder := httptest.NewRecorder()
					srv.ServeHTTP(recorder, req)

					require.Equal(t, http.StatusOK, recorder.Code)
					var response struct {
						Data struct {
							Version struct {
								ID              string
								UpstreamProject *struct{ Project string }
							}
						}
						Errors []json.RawMessage
					}
					require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
					require.Empty(t, response.Errors, recorder.Body.String())
					assert.Equal(t, version.Id, response.Data.Version.ID)
					if viewer.wantProject == "" {
						assert.Nil(t, response.Data.Version.UpstreamProject)
						return
					}
					require.NotNil(t, response.Data.Version.UpstreamProject)
					assert.Equal(t, viewer.wantProject, response.Data.Version.UpstreamProject.Project)
				})
			}
		})
	}
}
