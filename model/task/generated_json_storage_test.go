package task

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"testing"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/pail"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeneratedJSONS3Storage(t *testing.T) {
	ctx := t.Context()

	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))

	testutil.ConfigureIntegrationTest(t, env.Settings())

	c := utility.GetHTTPClient()
	defer utility.PutHTTPClient(c)

	ppConf := env.Settings().Providers.AWS.ParserProject
	bucket, err := pail.NewS3BucketWithHTTPClient(ctx, c, pail.S3Options{
		Name:   ppConf.Bucket,
		Region: evergreen.DefaultEC2Region,
	})
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, bucket.RemovePrefix(ctx, ppConf.Prefix))
	}()

	defer func() {
		assert.NoError(t, db.ClearCollections(Collection))
	}()

	for testName, testCase := range map[string]func(ctx context.Context, t *testing.T, env *mock.Environment, tsk *Task){
		"FindReturnsNilErrorAndResultForTaskWithNoGeneratedJSON": func(ctx context.Context, t *testing.T, env *mock.Environment, tsk *Task) {
			fileStorage, err := newGeneratedJSONS3Storage(ctx, env.Settings().Providers.AWS.ParserProject)
			require.NoError(t, err)

			files, err := fileStorage.Find(ctx, tsk)
			assert.NoError(t, err)
			assert.Empty(t, files)
		},
		"InsertStoresGeneratedJSONFiles": func(ctx context.Context, t *testing.T, env *mock.Environment, tsk *Task) {
			fileStorage, err := newGeneratedJSONS3Storage(ctx, env.Settings().Providers.AWS.ParserProject)
			require.NoError(t, err)

			files := GeneratedJSONFiles{`{"key0": "value0"}`, `{"key1": "value1"}`}
			assert.NoError(t, fileStorage.Insert(ctx, tsk, files))

			storedFiles, err := fileStorage.Find(ctx, tsk)
			assert.NoError(t, err)
			require.NotNil(t, storedFiles)
			assert.Equal(t, files, storedFiles)
		},
		"FindExcludesFilesForTaskWithMatchingIDPrefix": func(ctx context.Context, t *testing.T, env *mock.Environment, tsk *Task) {
			fileStorage, err := newGeneratedJSONS3Storage(ctx, env.Settings().Providers.AWS.ParserProject)
			require.NoError(t, err)

			// Pre-stage files for a task whose ID has this task's ID as a prefix.
			attackerStorage, err := newGeneratedJSONS3Storage(ctx, env.Settings().Providers.AWS.ParserProject)
			require.NoError(t, err)
			attackerTaskID := tsk.Id + "_prefix_collision"
			attackerFile := `{"injected": true}`
			require.NoError(t, attackerStorage.bucket.Put(ctx, attackerStorage.bucket.Join(attackerTaskID, "0"), bytes.NewBufferString(attackerFile)))

			files := GeneratedJSONFiles{`{"key": "value"}`}
			assert.NoError(t, fileStorage.Insert(ctx, tsk, files))

			storedFiles, err := fileStorage.Find(ctx, tsk)
			assert.NoError(t, err)
			assert.Equal(t, files, storedFiles, "find should not return files from a task whose ID has this task's ID as a prefix")
		},
		"InsertNoopsForExistingGeneratedJSONFiles": func(ctx context.Context, t *testing.T, env *mock.Environment, tsk *Task) {
			fileStorage, err := newGeneratedJSONS3Storage(ctx, env.Settings().Providers.AWS.ParserProject)
			require.NoError(t, err)

			files := GeneratedJSONFiles{`{"key": "value"}`}
			assert.NoError(t, fileStorage.Insert(ctx, tsk, files))

			storedFiles, err := fileStorage.Find(ctx, tsk)
			assert.NoError(t, err)
			require.NotNil(t, files)
			assert.Equal(t, files, storedFiles)

			newFiles := GeneratedJSONFiles{`{"new_key": "new_value"}`}
			assert.NoError(t, fileStorage.Insert(ctx, tsk, newFiles))

			storedFiles, err = fileStorage.Find(ctx, tsk)
			assert.NoError(t, err)
			require.NotNil(t, storedFiles)
			assert.Equal(t, files, storedFiles, "inserting new files should not overwrite existing files")
		},
	} {
		t.Run(testName, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(Collection))
			require.NoError(t, bucket.RemovePrefix(ctx, ppConf.Prefix))

			tsk := &Task{
				Id: fmt.Sprintf("%s-%s", path.Base(t.Name()), utility.RandomString()),
			}
			require.NoError(t, tsk.Insert(t.Context()))

			testCase(ctx, t, env, tsk)
		})
	}
}

// TestGeneratedJSONFind covers retrieval of a task's generated JSON from S3.
func TestGeneratedJSONFind(t *testing.T) {
	ctx := t.Context()

	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))

	testutil.ConfigureIntegrationTest(t, env.Settings())

	c := utility.GetHTTPClient()
	defer utility.PutHTTPClient(c)

	ppConf := env.Settings().Providers.AWS.ParserProject
	bucket, err := pail.NewS3BucketWithHTTPClient(ctx, c, pail.S3Options{
		Name:   ppConf.Bucket,
		Region: evergreen.DefaultEC2Region,
	})
	require.NoError(t, err)
	defer func() {
		assert.NoError(t, bucket.RemovePrefix(ctx, ppConf.GeneratedJSONPrefix))
	}()

	require.NoError(t, db.ClearCollections(Collection))
	t.Cleanup(func() {
		assert.NoError(t, db.ClearCollections(Collection))
	})

	tsk := &Task{
		Id: fmt.Sprintf("%s-%s", path.Base(t.Name()), utility.RandomString()),
	}
	require.NoError(t, tsk.Insert(ctx))

	files := GeneratedJSONFiles{`{"key0": "value0"}`, `{"key1": "value1"}`}
	require.NoError(t, GeneratedJSONInsert(ctx, env.Settings(), tsk, files))

	storedFiles, err := GeneratedJSONFind(ctx, env.Settings(), tsk)
	require.NoError(t, err)
	assert.Equal(t, files, storedFiles)
}
