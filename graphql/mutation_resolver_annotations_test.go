package graphql

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/graphql/loaders"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/rest/data"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBbCreateTicket(t *testing.T) {
	for tName, tCase := range map[string]func(ctx context.Context, t *testing.T, r *mutationResolver) (bool, error){
		"DeprecatedArgumentsFileTicketForTask": func(ctx context.Context, t *testing.T, r *mutationResolver) (bool, error) {
			return r.BbCreateTicket(ctx, utility.ToStringPtr("t1"), utility.ToIntPtr(1), nil)
		},
		"OptsFileTicketForTask": func(ctx context.Context, t *testing.T, r *mutationResolver) (bool, error) {
			return r.BbCreateTicket(ctx, nil, nil, &BbCreateTicketInput{TaskID: "t1", Execution: 1})
		},
	} {
		t.Run(tName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(user.Collection, evergreen.RoleCollection, evergreen.ScopeCollection, task.Collection, model.ProjectRefCollection))

			var received data.FailingTaskData
			webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				assert.NoError(t, json.NewDecoder(req.Body).Decode(&received))
			}))
			t.Cleanup(webhook.Close)

			pRef := model.ProjectRef{
				Id:                     "project",
				TaskAnnotationSettings: evergreen.AnnotationsSettings{FileTicketWebhook: evergreen.WebHook{Endpoint: webhook.URL}},
			}
			require.NoError(t, pRef.Insert(t.Context()))
			tsk := task.Task{Id: "t1", Execution: 1, Project: "project"}
			require.NoError(t, tsk.Insert(t.Context()))

			usr := user.DBUser{Id: "basic_user"}
			require.NoError(t, usr.Insert(t.Context()))
			ctx := loaders.Inject(gimlet.AttachUser(t.Context(), &usr))
			roleManager := evergreen.GetEnvironment().RoleManager()
			require.NoError(t, roleManager.AddScope(ctx, gimlet.Scope{
				ID:        "project_scope",
				Type:      evergreen.ProjectResourceType,
				Resources: []string{"project"},
			}))
			require.NoError(t, roleManager.UpdateRole(ctx, gimlet.Role{
				ID:          "modify_annotations",
				Scope:       "project_scope",
				Permissions: map[string]int{evergreen.PermissionAnnotations: evergreen.AnnotationsModify.Value},
			}))
			require.NoError(t, usr.AddRole(t.Context(), "modify_annotations"))

			filed, err := tCase(ctx, t, &mutationResolver{&Resolver{}})
			require.NoError(t, err)
			assert.True(t, filed)
			assert.Equal(t, "t1", received.TaskId)
			assert.Equal(t, 1, received.Execution)
		})
	}
}
