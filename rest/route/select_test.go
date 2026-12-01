package route

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/mock"
	dbModel "github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/gimlet"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSelectTestsHandler(t *testing.T) {
	ctx := gimlet.AttachUser(t.Context(), setupSelectTestsPermissions(t))

	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))
	j := []byte(`{
		"project_id": "my-project",
		"requester": "patch",
		"build_variant": "variant",
		"task_id": "my-task-1234",
		"task_name": "my-task",
		"display_task_name": "my-display-task",
		"tests": ["test1", "test2", "test3"]
	}`)
	req, _ := http.NewRequest(http.MethodPost, "/select/tests", bytes.NewBuffer(j))
	sth := makeSelectTestsHandler(env)
	require.NoError(t, sth.Parse(ctx, req), "request should parse successfully")
	handler, ok := sth.(*selectTestsHandler)
	require.True(t, ok)
	assert.Equal(t, "my-display-task", handler.selectTests.DisplayTaskName)

	j = []byte(`{
		"project_id": "my-project",
		"requester": "patch",
		"build_variant": "variant",
		"task_id": "my-task-1234",
		"task_name": "my-task"
	}`)
	req, _ = http.NewRequest(http.MethodPost, "/select/tests", bytes.NewBuffer(j))
	sth = makeSelectTestsHandler(env)
	require.NoError(t, sth.Parse(ctx, req), "request should parse successfully when tests is missing")

	j = []byte(`{
		"project_id": "",
		"requester": "patch",
		"build_variant": "variant",
		"task_id": "my-task-1234",
		"task_name": "my-task",
		"tests": ["test1", "test2", "test3"]
	}`)
	req, _ = http.NewRequest(http.MethodPost, "/select/tests", bytes.NewBuffer(j))
	sth = makeSelectTestsHandler(env)
	require.Error(t, sth.Parse(ctx, req), "request should fail to parse when project is missing")

	j = []byte(`{
		"project_id": "my-project",
		"requester": "",
		"build_variant": "variant",
		"task_id": "my-task-1234",
		"task_name": "my-task",
		"tests": ["test1", "test2", "test3"]
	}`)
	req, _ = http.NewRequest(http.MethodPost, "/select/tests", bytes.NewBuffer(j))
	sth = makeSelectTestsHandler(env)
	require.Error(t, sth.Parse(ctx, req), "request should fail to parse when requester is missing")

	j = []byte(`{
		"project_id": "my-project",
		"requester": "patch",
		"build_variant": "",
		"task_id": "my-task-1234",
		"task_name": "my-task",
		"tests": ["test1", "test2", "test3"]
	}`)
	req, _ = http.NewRequest(http.MethodPost, "/select/tests", bytes.NewBuffer(j))
	sth = makeSelectTestsHandler(env)
	require.Error(t, sth.Parse(ctx, req))

	j = []byte(`{
		"project_id": "my-project",
		"requester": "patch",
		"build_variant": "variant",
		"task_id": "",
		"task_name": "my-task",
		"tests": ["test1", "test2", "test3"]
	}`)
	req, _ = http.NewRequest(http.MethodPost, "/select/tests", bytes.NewBuffer(j))
	sth = makeSelectTestsHandler(env)
	require.Error(t, sth.Parse(ctx, req), "request should fail to parse when task ID is missing")

	j = []byte(`{
		"project_id": "my-project",
		"requester": "patch",
		"build_variant": "variant",
		"task_id": "my-task-1234",
		"task_name": "",
		"tests": ["test1", "test2", "test3"]
	}`)
	req, _ = http.NewRequest(http.MethodPost, "/select/tests", bytes.NewBuffer(j))
	sth = makeSelectTestsHandler(env)
	require.Error(t, sth.Parse(ctx, req), "request should fail to parse when task name is missing")
}

func TestMakeSelectTestsErrorResponse(t *testing.T) {
	t.Run("DeadlineExceededShouldReturnFailedDependency", func(t *testing.T) {
		resp := makeSelectTestsErrorResponse(errors.Wrap(context.DeadlineExceeded, "selecting tests"))
		assert.Equal(t, http.StatusFailedDependency, resp.Status())
	})

	t.Run("OtherErrorsShouldReturnInternalServerError", func(t *testing.T) {
		resp := makeSelectTestsErrorResponse(errors.New("selecting tests"))
		assert.Equal(t, http.StatusInternalServerError, resp.Status())
	})
}

// Regression guard: user-authenticated requests must reach the handler.
// Previously NewUserOrTaskAuthMiddleware short-circuited them on a missing
// {task_id} URL var that /select/tests doesn't have.
func TestSelectTestsRouteUserAuth(t *testing.T) {
	ctx := gimlet.AttachUser(context.Background(), &user.DBUser{Id: "test-user"})
	body := []byte(`{
		"project_id": "my-project",
		"requester": "patch",
		"build_variant": "variant",
		"task_id": "my-task-1234",
		"task_name": "my-task",
		"tests": ["test1"]
	}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/select/tests", bytes.NewBuffer(body))
	require.NoError(t, err)

	rw := httptest.NewRecorder()
	called := false
	NewUserOrTaskAuthOnlyMiddleware().ServeHTTP(rw, req, func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})

	assert.True(t, called, "next handler should run for a user-authenticated request")
	assert.Equal(t, http.StatusOK, rw.Code, "middleware should not short-circuit user-authenticated requests")
}

// Unauthenticated requests should be rejected with 401.
func TestSelectTestsRouteUnauthenticated(t *testing.T) {
	body := []byte(`{
		"project_id": "my-project",
		"requester": "patch",
		"build_variant": "variant",
		"task_id": "my-task-1234",
		"task_name": "my-task",
		"tests": ["test1"]
	}`)
	req, err := http.NewRequest(http.MethodPost, "/select/tests", bytes.NewBuffer(body))
	require.NoError(t, err)

	rw := httptest.NewRecorder()
	called := false
	NewUserOrTaskAuthOnlyMiddleware().ServeHTTP(rw, req, func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})

	assert.False(t, called, "next handler should not run for unauthenticated requests")
	assert.Equal(t, http.StatusUnauthorized, rw.Code, "unauthenticated requests should be rejected with 401")
}

func TestSelectTestsHandlerAcceptsLegacyProjectKey(t *testing.T) {
	ctx := gimlet.AttachUser(t.Context(), setupSelectTestsPermissions(t))

	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))

	j := []byte(`{
		"project": "my-project",
		"requester": "patch",
		"build_variant": "variant",
		"task_id": "my-task-1234",
		"task_name": "my-task",
		"tests": ["test1"]
	}`)
	req, _ := http.NewRequest(http.MethodPost, "/select/tests", bytes.NewBuffer(j))
	sth := makeSelectTestsHandler(env)
	require.NoError(t, sth.Parse(ctx, req), "request should parse with legacy 'project' key")
}

func TestSelectTestsHandlerAuthorization(t *testing.T) {
	authorizedUser := setupSelectTestsPermissions(t)
	tsk := &task.Task{Id: "my-task-1234", Project: "my-project"}

	parse := func(ctx context.Context, t *testing.T, project, taskID string) error {
		body := fmt.Sprintf(`{
			"project_id": "%s",
			"requester": "patch",
			"build_variant": "variant",
			"task_id": "%s",
			"task_name": "my-task"
		}`, project, taskID)
		req, err := http.NewRequest(http.MethodPost, "/select/tests", bytes.NewBufferString(body))
		require.NoError(t, err)
		return makeSelectTestsHandler(&mock.Environment{}).Parse(ctx, req)
	}
	requireStatus := func(t *testing.T, err error, status int) {
		var errResp gimlet.ErrorResponse
		require.ErrorAs(t, err, &errResp)
		assert.Equal(t, status, errResp.StatusCode)
	}

	t.Run("UserWithViewPermissionShouldBeAllowed", func(t *testing.T) {
		ctx := gimlet.AttachUser(t.Context(), authorizedUser)
		assert.NoError(t, parse(ctx, t, "my-project-identifier", "any-task"))
	})
	t.Run("UserWithoutViewPermissionShouldBeDenied", func(t *testing.T) {
		ctx := gimlet.AttachUser(t.Context(), authorizedUser)
		requireStatus(t, parse(ctx, t, "other-project", "any-task"), http.StatusUnauthorized)
	})
	t.Run("NonexistentProjectShouldReturnNotFound", func(t *testing.T) {
		ctx := gimlet.AttachUser(t.Context(), authorizedUser)
		requireStatus(t, parse(ctx, t, "nonexistent", "any-task"), http.StatusNotFound)
	})
	t.Run("TaskSelectingForItselfShouldBeAllowed", func(t *testing.T) {
		ctx := context.WithValue(t.Context(), dbModel.ApiTaskKey, tsk)
		assert.NoError(t, parse(ctx, t, "my-project", "my-task-1234"))
	})
	t.Run("TaskSelectingForOtherProjectShouldBeBadRequest", func(t *testing.T) {
		ctx := context.WithValue(t.Context(), dbModel.ApiTaskKey, tsk)
		requireStatus(t, parse(ctx, t, "other-project", "my-task-1234"), http.StatusBadRequest)
	})
	t.Run("TaskSelectingForOtherTaskShouldBeBadRequest", func(t *testing.T) {
		ctx := context.WithValue(t.Context(), dbModel.ApiTaskKey, tsk)
		requireStatus(t, parse(ctx, t, "my-project", "other-task"), http.StatusBadRequest)
	})
}

// setupSelectTestsPermissions inserts the projects "my-project" and
// "other-project" and returns a user who can only view tasks in "my-project".
func setupSelectTestsPermissions(t *testing.T) *user.DBUser {
	testutil.NewEnvironment(t.Context(), t)
	require.NoError(t, db.ClearCollections(dbModel.ProjectRefCollection, evergreen.ScopeCollection, evergreen.RoleCollection))
	require.NoError(t, db.CreateCollections(evergreen.ScopeCollection))
	require.NoError(t, (&dbModel.ProjectRef{Id: "my-project", Identifier: "my-project-identifier"}).Insert(t.Context()))
	require.NoError(t, (&dbModel.ProjectRef{Id: "other-project"}).Insert(t.Context()))

	scope := gimlet.Scope{ID: "my-project-scope", Type: evergreen.ProjectResourceType, Resources: []string{"my-project"}}
	require.NoError(t, db.Insert(t.Context(), evergreen.ScopeCollection, scope))
	role := gimlet.Role{
		ID:          "my-project-task-viewer",
		Scope:       scope.ID,
		Permissions: gimlet.Permissions{evergreen.PermissionTasks: evergreen.TasksView.Value},
	}
	require.NoError(t, db.Insert(t.Context(), evergreen.RoleCollection, role))

	return &user.DBUser{Id: "authorized", SystemRoles: []string{role.ID}}
}
