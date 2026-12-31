package graphql

import (
	"context"
	"testing"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVersionStatResolversRequireProjectAccess(t *testing.T) {
	setupPermissions(t)
	t.Cleanup(func() {
		require.NoError(t, db.ClearCollections(user.Collection, task.Collection))
	})
	usr, err := setupUser(t)
	require.NoError(t, err)
	require.NoError(t, usr.AddRole(t.Context(), "view_project"))
	ctx := gimlet.AttachUser(t.Context(), usr)

	r := &versionResolver{&Resolver{}}
	resolvers := map[string]func(context.Context, *model.Version) error{
		"BuildVariants": func(ctx context.Context, v *model.Version) error {
			_, err := r.BuildVariants(ctx, v, BuildVariantOptions{})
			return err
		},
		"BuildVariantStats": func(ctx context.Context, v *model.Version) error {
			_, err := r.BuildVariantStats(ctx, v, BuildVariantOptions{})
			return err
		},
		"Status": func(ctx context.Context, v *model.Version) error {
			_, err := r.Status(ctx, v)
			return err
		},
		"TaskCount": func(ctx context.Context, v *model.Version) error {
			_, err := r.TaskCount(ctx, v, nil)
			return err
		},
		"TaskStatuses": func(ctx context.Context, v *model.Version) error {
			_, err := r.TaskStatuses(ctx, v)
			return err
		},
		"TaskStatusStats": func(ctx context.Context, v *model.Version) error {
			_, err := r.TaskStatusStats(ctx, v)
			return err
		},
	}

	permitted := &model.Version{Id: "permitted_version", Identifier: "project_id", Requester: evergreen.RepotrackerVersionRequester}
	forbidden := &model.Version{Id: "forbidden_version", Identifier: "project_id_2", Requester: evergreen.RepotrackerVersionRequester}

	// TaskStatuses returns an error for a version without any tasks.
	permittedTask := task.Task{Id: "permitted_task", Version: permitted.Id, DisplayStatusCache: evergreen.TaskSucceeded, DisplayTaskId: utility.ToStringPtr("")}
	require.NoError(t, permittedTask.Insert(t.Context()))

	for name, resolve := range resolvers {
		t.Run(name+"WithoutProjectAccessShouldBeForbidden", func(t *testing.T) {
			err := resolve(ctx, forbidden)
			require.Error(t, err)
			assertGqlErrorCode(t, err, Forbidden)
		})
		t.Run(name+"WithProjectAccessShouldSucceed", func(t *testing.T) {
			assert.NoError(t, resolve(ctx, permitted))
		})
	}
}
