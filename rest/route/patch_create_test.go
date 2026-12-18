package route

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeCreatePatchRequest(t *testing.T, projectID, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/rest/v2/projects/p/patches", strings.NewReader(body))
	return gimlet.SetURLVars(req, map[string]string{"project_id": projectID})
}

func parseCreatePatchBody(t *testing.T, body string) apimodels.CreatePatchRequest {
	var req apimodels.CreatePatchRequest
	require.NoError(t, json.Unmarshal([]byte(body), &req))
	require.NoError(t, req.Validate())
	return req
}

func TestPatchCreateParseValidation(t *testing.T) {
	h := &patchCreateHandler{}

	for testName, testCase := range map[string]struct {
		projectID   string
		body        string
		expectedErr string
	}{
		"MissingProjectID": {
			projectID:   "",
			body:        `{"base_githash": "abc"}`,
			expectedErr: "missing project ID",
		},
		"MissingBaseGithash": {
			projectID:   "p",
			body:        `{"description": "no base"}`,
			expectedErr: "must specify 'base_githash'",
		},
		"MultipleRepeatOptions": {
			projectID:   "p",
			body:        `{"base_githash": "abc", "repeat_last_patch": true, "repeat_patch_id": "1234"}`,
			expectedErr: "mutually exclusive",
		},
		"EmptyModuleName": {
			projectID:   "p",
			body:        `{"base_githash": "abc", "modules": [{"module_name": "", "githash": "def", "patch": "x"}]}`,
			expectedErr: "module_name must not be empty",
		},
		"DuplicateModuleNames": {
			projectID:   "p",
			body:        `{"base_githash": "abc", "modules": [{"module_name": "m", "githash": "def", "patch": "x"}, {"module_name": "m", "githash": "def", "patch": "y"}]}`,
			expectedErr: "specified more than once",
		},
		"EmptyParameterKey": {
			projectID:   "p",
			body:        `{"base_githash": "abc", "parameters": [{"key": "", "value": "v"}]}`,
			expectedErr: "parameter key must not be empty",
		},
		"FinalizeWithoutTasksOrVariants": {
			projectID:   "p",
			body:        `{"base_githash": "abc", "finalize": true}`,
			expectedErr: "cannot finalize a patch with no variants",
		},
		"ValidRequestWithoutDiff": {
			projectID: "p",
			body:      `{"base_githash": "abc"}`,
		},
	} {
		t.Run(testName, func(t *testing.T) {
			h.body = apimodels.CreatePatchRequest{}
			err := h.Parse(context.Background(), makeCreatePatchRequest(t, testCase.projectID, testCase.body))
			if testCase.expectedErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, testCase.expectedErr)
			}
		})
	}
}

func TestPatchCreateRun(t *testing.T) {
	ctx := t.Context()

	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))

	require.NoError(t, db.ClearCollections(model.ProjectRefCollection, user.Collection, model.VersionCollection,
		patch.Collection, patch.IntentCollection))

	require.NoError(t, (&model.ProjectRef{
		Id:         "enabled_project",
		Identifier: "enabled_project",
		Enabled:    true,
		Owner:      "evergreen-ci",
		Repo:       "evergreen",
	}).Insert(ctx))
	require.NoError(t, (&model.ProjectRef{
		Id:               "disabled_project",
		Identifier:       "disabled_project",
		Enabled:          true,
		PatchingDisabled: utility.TruePtr(),
		Owner:            "evergreen-ci",
		Repo:             "evergreen",
	}).Insert(ctx))

	usr := &user.DBUser{Id: "testuser"}

	handler := makeCreatePatchHandler(env).(*patchCreateHandler)

	t.Run("ProjectNotFound", func(t *testing.T) {
		handler.projectID = "no_such_project"
		handler.body = parseCreatePatchBody(t, `{"base_githash": "abc"}`)
		res := handler.Run(gimlet.AttachUser(ctx, usr))
		assert.Equal(t, http.StatusNotFound, res.Status())
	})

	t.Run("PatchingDisabled", func(t *testing.T) {
		handler.projectID = "disabled_project"
		handler.body = parseCreatePatchBody(t, `{"base_githash": "abc"}`)
		res := handler.Run(gimlet.AttachUser(ctx, usr))
		assert.Equal(t, http.StatusBadRequest, res.Status())
	})

	t.Run("ImpersonationWithoutPermission", func(t *testing.T) {
		handler.projectID = "enabled_project"
		handler.body = parseCreatePatchBody(t, `{"base_githash": "abc", "author": "someone_else"}`)
		res := handler.Run(gimlet.AttachUser(ctx, usr))
		assert.Equal(t, http.StatusForbidden, res.Status())
	})

	t.Run("BadModuleGithashCreatesNothing", func(t *testing.T) {
		handler.projectID = "enabled_project"
		handler.body = parseCreatePatchBody(t, `{"base_githash": "abc", "modules": [{"module_name": "m", "githash": "$(id)", "patch": "x"}]}`)
		res := handler.Run(gimlet.AttachUser(ctx, usr))
		assert.Equal(t, http.StatusBadRequest, res.Status())

		// The githash check runs before the intent is inserted, so nothing is created.
		patches, err := patch.Find(ctx, db.Query(nil))
		require.NoError(t, err)
		assert.Empty(t, patches)
		intentCount, err := db.Count(ctx, patch.IntentCollection, mgobson.M{})
		require.NoError(t, err)
		assert.Zero(t, intentCount)
	})
}
