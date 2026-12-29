package command

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"
	s3Types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/agent/internal"
	"github.com/evergreen-ci/evergreen/agent/internal/client"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/artifact"
	"github.com/evergreen-ci/evergreen/model/s3usage"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/pail"
	"github.com/evergreen-ci/utility"
	"github.com/pkg/errors"
	. "github.com/smartystreets/goconvey/convey"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestS3PutValidateParams(t *testing.T) {
	Convey("With an s3 put command", t, func() {
		var cmd *s3put

		Convey("when validating command params", func() {
			cmd = &s3put{}

			Convey("a missing aws key should cause an error", func() {
				params := map[string]any{
					"aws_secret":   "secret",
					"local_file":   "local",
					"remote_file":  "remote",
					"bucket":       "bck",
					"permissions":  "public-read",
					"content_type": "application/x-tar",
					"display_name": "test_file",
				}
				err := cmd.ParseParams(params)
				require.Error(t, err)
				So(err.Error(), ShouldContainSubstring, "AWS key cannot be blank")
			})
			Convey("a defined local file and inclusion filter should cause an error", func() {
				params := map[string]any{
					"aws_secret":                 "secret",
					"aws_key":                    "key",
					"local_file":                 "local",
					"local_files_include_filter": []string{"local"},
					"remote_file":                "remote",
					"bucket":                     "bck",
					"permissions":                "public-read",
					"content_type":               "application/x-tar",
					"display_name":               "test_file",
				}
				err := cmd.ParseParams(params)
				require.Error(t, err)
				So(err.Error(), ShouldContainSubstring, "local file and local files include filter cannot both be specified")
			})
			Convey("a defined inclusion filter with optional upload should cause an error", func() {
				params := map[string]any{
					"aws_secret":                 "secret",
					"aws_key":                    "key",
					"local_files_include_filter": []string{"local"},
					"optional":                   true,
					"remote_file":                "remote",
					"bucket":                     "bck",
					"permissions":                "public-read",
					"content_type":               "application/x-tar",
					"display_name":               "test_file",
				}
				// Before the optional parameter is expanded, we expect no errors.
				err := cmd.ParseParams(params)
				require.NoError(t, err)
				// Then we have to expand the parameters.
				abs, err := filepath.Abs("working_directory")
				require.NoError(t, err)
				conf := &internal.TaskConfig{
					Expansions: *util.NewExpansions(map[string]string{}),
					WorkDir:    abs,
				}
				err = cmd.expandParams(conf)
				require.NoError(t, err)
				// Now that optional is expanded to skip missing, we expect an error.
				err = cmd.ParseParams(params)
				require.Error(t, err)
				So(err.Error(), ShouldContainSubstring, "cannot use optional with local files include filter as by default it is optional")
			})

			Convey("a missing aws secret should cause an error", func() {
				params := map[string]any{
					"aws_key":      "key",
					"local_file":   "local",
					"remote_file":  "remote",
					"bucket":       "bck",
					"permissions":  "public-read",
					"content_type": "application/x-tar",
					"display_name": "test_file",
				}
				err := cmd.ParseParams(params)
				require.Error(t, err)
				So(err.Error(), ShouldContainSubstring, "AWS secret cannot be blank")
			})

			Convey("a missing local file should cause an error", func() {
				params := map[string]any{
					"aws_key":      "key",
					"aws_secret":   "secret",
					"remote_file":  "remote",
					"bucket":       "bck",
					"permissions":  "public-read",
					"content_type": "application/x-tar",
					"display_name": "test_file",
				}
				err := cmd.ParseParams(params)
				require.Error(t, err)
				So(err.Error(), ShouldContainSubstring, "local file and local files include filter cannot both be blank")
			})

			Convey("a missing remote file should cause an error", func() {
				params := map[string]any{
					"aws_key":      "key",
					"aws_secret":   "secret",
					"local_file":   "local",
					"bucket":       "bck",
					"permissions":  "public-read",
					"content_type": "application/x-tar",
					"display_name": "test_file",
				}
				err := cmd.ParseParams(params)
				require.Error(t, err)
				So(err.Error(), ShouldContainSubstring, "remote file cannot be blank")
			})

			Convey("a missing bucket should cause an error", func() {
				params := map[string]any{
					"aws_key":      "key",
					"aws_secret":   "secret",
					"local_file":   "local",
					"remote_file":  "remote",
					"permissions":  "public-read",
					"content_type": "application/x-tar",
					"display_name": "test_file",
				}
				err := cmd.ParseParams(params)
				require.Error(t, err)
				So(err.Error(), ShouldContainSubstring, "invalid bucket name")
			})

			Convey("a missing s3 permission should cause an error", func() {
				params := map[string]any{
					"aws_key":      "key",
					"aws_secret":   "secret",
					"local_file":   "local",
					"remote_file":  "remote",
					"bucket":       "bck",
					"content_type": "application/x-tar",
					"display_name": "test_file",
				}
				err := cmd.ParseParams(params)
				require.Error(t, err)
				So(err.Error(), ShouldContainSubstring, "invalid permissions")
			})

			Convey("an invalid s3 permission should cause an error", func() {
				params := map[string]any{
					"aws_key":      "key",
					"aws_secret":   "secret",
					"local_file":   "local",
					"remote_file":  "remote",
					"bucket":       "bck",
					"permissions":  "bleccchhhh",
					"content_type": "application/x-tar",
					"display_name": "test_file",
				}
				err := cmd.ParseParams(params)
				require.Error(t, err)
				So(err.Error(), ShouldContainSubstring, "invalid permissions")
			})

			Convey("an expansion s3 permission should pass", func() {
				params := map[string]any{
					"aws_key":      "key",
					"aws_secret":   "secret",
					"local_file":   "local",
					"remote_file":  "remote",
					"bucket":       "bck",
					"permissions":  "${test|private}",
					"content_type": "application/x-tar",
					"display_name": "test_file",
				}
				err := cmd.ParseParams(params)
				require.NoError(t, err)
			})

			Convey("an expansion s3 visibility should pass", func() {
				params := map[string]any{
					"aws_key":      "key",
					"aws_secret":   "secret",
					"local_file":   "local",
					"remote_file":  "remote",
					"bucket":       "bck",
					"permissions":  "private",
					"visibility":   "${visibility|signed}",
					"content_type": "application/x-tar",
					"display_name": "test_file",
				}
				err := cmd.ParseParams(params)
				require.NoError(t, err)
			})

			Convey("a missing content type should cause an error", func() {
				params := map[string]any{
					"aws_key":      "key",
					"aws_secret":   "secret",
					"local_file":   "local",
					"remote_file":  "remote",
					"bucket":       "bck",
					"permissions":  "private",
					"display_name": "test_file",
				}
				err := cmd.ParseParams(params)
				require.Error(t, err)
				So(err.Error(), ShouldContainSubstring, "content type cannot be blank")
			})

			Convey("an invalid visibility type should cause an error", func() {
				params := map[string]any{
					"aws_key":      "key",
					"aws_secret":   "secret",
					"local_file":   "local",
					"remote_file":  "remote",
					"bucket":       "bck",
					"content_type": "application/x-tar",
					"permissions":  "private",
					"display_name": "test_file",
					"visibility":   "ARGHGHGHGHGH",
				}
				err := cmd.ParseParams(params)
				require.Error(t, err)
				So(err.Error(), ShouldContainSubstring, "invalid visibility setting")
			})

			Convey("a valid set of params should not cause an error", func() {
				params := map[string]any{
					"aws_key":      "key",
					"aws_secret":   "secret",
					"local_file":   "local",
					"remote_file":  "remote",
					"bucket":       "bck",
					"permissions":  "public-read",
					"content_type": "application/x-tar",
					"display_name": "test_file",
				}
				So(cmd.ParseParams(params), ShouldBeNil)
				So(cmd.AwsKey, ShouldEqual, params["aws_key"])
				So(cmd.AwsSecret, ShouldEqual, params["aws_secret"])
				So(cmd.LocalFile, ShouldEqual, params["local_file"])
				So(cmd.RemoteFile, ShouldEqual, params["remote_file"])
				So(cmd.Bucket, ShouldEqual, params["bucket"])
				So(cmd.Permissions, ShouldEqual, params["permissions"])
				So(cmd.ResourceDisplayName, ShouldEqual, params["display_name"])
			})

			Convey("combining temporary credentials with signed visibility should not cause an error", func() {
				params := map[string]any{
					"aws_key":           "key",
					"aws_secret":        "secret",
					"aws_session_token": "temporary_token",
					"local_file":        "local",
					"remote_file":       "remote",
					"bucket":            "bck",
					"permissions":       "private",
					"content_type":      "application/x-tar",
					"display_name":      "test_file",
					"visibility":        "signed",
				}
				So(cmd.ParseParams(params), ShouldBeNil)
			})
		})
	})
}

func TestS3PutOptionsStorageClass(t *testing.T) {
	cmd := &s3put{
		Region:      "us-east-1",
		Bucket:      "test-bucket",
		Permissions: string(s3Types.BucketCannedACLPrivate),
		ContentType: "application/x-tar",
	}

	opts := cmd.s3PutOptions()
	assert.Equal(t, s3Types.StorageClassIntelligentTiering, opts.StorageClass)
	assert.Equal(t, "us-east-1", opts.Region)
	assert.Equal(t, "test-bucket", opts.Name)
	assert.Equal(t, pail.S3Permissions("private"), opts.Permissions)
	assert.Equal(t, "application/x-tar", opts.ContentType)
}

func TestExpandS3PutParams(t *testing.T) {
	Convey("With an s3 put command and a task config", t, func() {
		abs, err := filepath.Abs("working_directory")
		So(err, ShouldBeNil)

		cmd := &s3put{}
		conf := &internal.TaskConfig{
			Expansions: *util.NewExpansions(map[string]string{}),
			WorkDir:    abs,
		}

		Convey("when expanding the command's params all appropriate values should be expanded, if they"+
			" contain expansions", func() {
			cmd.AwsKey = "${aws_key}"
			cmd.AwsSecret = "${aws_secret}"
			cmd.RemoteFile = "${remote_file}"
			cmd.Bucket = "${bucket}"
			cmd.ContentType = "${content_type}"
			cmd.ResourceDisplayName = "${display_name}"
			cmd.Visibility = "${visibility}"
			cmd.Optional = "${optional}"
			cmd.Permissions = "${permissions}"
			cmd.LocalFile = abs

			conf.Expansions.Update(
				map[string]string{
					"aws_key":      "key",
					"aws_secret":   "secret",
					"remote_file":  "remote",
					"bucket":       "bck",
					"content_type": "ct",
					"display_name": "file",
					"optional":     "true",
					"visibility":   artifact.Private,
					"workdir":      "/working_directory",
					"permissions":  "private",
				},
			)

			So(cmd.expandParams(conf), ShouldBeNil)
			So(cmd.AwsKey, ShouldEqual, "key")
			So(cmd.AwsSecret, ShouldEqual, "secret")
			So(cmd.RemoteFile, ShouldEqual, "remote")
			So(cmd.Bucket, ShouldEqual, "bck")
			So(cmd.ContentType, ShouldEqual, "ct")
			So(cmd.ResourceDisplayName, ShouldEqual, "file")
			So(cmd.Visibility, ShouldEqual, "private")
			So(cmd.Optional, ShouldEqual, "true")
			So(cmd.Permissions, ShouldEqual, "private")

			// EVG-7226 Since LocalFile is an absolute path, workDir should be empty
			So(cmd.workDir, ShouldEqual, "")
		})

		Convey("the expandParams function should error for invalid optional values", func() {
			cmd = &s3put{}

			for _, v := range []string{"", "false", "False", "0", "F", "f", "${foo|false}", "${foo|}", "${foo}"} {
				cmd.SkipExisting = "true"
				cmd.Optional = v
				So(cmd.expandParams(conf), ShouldBeNil)
				So(cmd.skipMissing, ShouldBeFalse)
			}

			for _, v := range []string{"true", "True", "1", "T", "t", "${foo|true}"} {
				cmd.skipMissing = false
				cmd.Optional = v
				So(cmd.expandParams(conf), ShouldBeNil)
				So(cmd.skipMissing, ShouldBeTrue)
			}

			for _, v := range []string{"NOPE", "NONE", "EMPTY", "01", "100", "${foo|wat}"} {
				cmd.Optional = v
				So(cmd.expandParams(conf), ShouldNotBeNil)
				So(cmd.skipMissing, ShouldBeFalse)
			}
		})
	})
}

func TestExpandS3PutPresignDuration(t *testing.T) {
	conf := &internal.TaskConfig{
		Expansions: *util.NewExpansions(map[string]string{"duration": "2h"}),
	}

	for name, testCase := range map[string]struct {
		duration         string
		visibility       string
		roleARN          string
		expectedDuration time.Duration
		expectsError     bool
	}{
		"UnsetUsesDefault": {
			visibility: artifact.Signed,
		},
		"DurationIsParsed": {
			duration:         "2h",
			visibility:       artifact.Signed,
			expectedDuration: 2 * time.Hour,
		},
		"DurationIsExpanded": {
			duration:         "${duration}",
			visibility:       artifact.Signed,
			expectedDuration: 2 * time.Hour,
		},
		"InvalidDurationErrors": {
			duration:     "two hours",
			visibility:   artifact.Signed,
			expectsError: true,
		},
		"DurationBelowMinimumErrors": {
			duration:     "500ms",
			visibility:   artifact.Signed,
			expectsError: true,
		},
		"DurationAboveMaximumErrors": {
			duration:     "169h",
			visibility:   artifact.Signed,
			expectsError: true,
		},
		"RoleDurationErrors": {
			duration:     "1h",
			visibility:   artifact.Signed,
			roleARN:      "arn:aws:iam::000000000000:role/test",
			expectsError: true,
		},
		"UnsignedVisibilityErrors": {
			duration:     "1h",
			visibility:   artifact.Public,
			expectsError: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := &s3put{PresignDuration: testCase.duration, Visibility: testCase.visibility, RoleARN: testCase.roleARN}
			err := cmd.expandParams(conf)
			if testCase.expectsError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, testCase.expectedDuration, cmd.presignDuration)
		})
	}
}

func TestValidateS3PutPresignDurationWithAssumedRoleErrors(t *testing.T) {
	cmd := &s3put{
		PresignDuration: "1h",
		presignDuration: time.Hour,
		assumedRoleARN:  "arn:aws:iam::000000000000:role/test",
	}
	require.Error(t, cmd.validatePresignDuration())
}

func TestSignedUrlVisibility(t *testing.T) {
	ctx := t.Context()

	tempDir := t.TempDir()
	file1 := filepath.Join(tempDir, "file1")
	file2 := filepath.Join(tempDir, "file2")
	require.NoError(t, os.WriteFile(file1, []byte("content1"), 0o644))
	require.NoError(t, os.WriteFile(file2, []byte("content2"), 0o644))

	for _, vis := range []string{"signed", "private"} {
		s := s3put{
			AwsKey:        "key",
			AwsSecret:     "secret",
			Bucket:        "bucket",
			BuildVariants: []string{},
			ContentType:   "content-type",
			Permissions:   string(s3Types.BucketCannedACLPublicRead),
			RemoteFile:    "remote",
			Visibility:    vis,
		}

		comm := client.NewMock("http://localhost.com")

		remoteFile := "remote file"

		file1Info, err := os.Stat(file1)
		require.NoError(t, err)
		file2Info, err := os.Stat(file2)
		require.NoError(t, err)

		uploadedFiles := []s3usage.FileMetrics{
			{
				LocalPath:     file1,
				RemotePath:    remoteFile,
				FileSizeBytes: file1Info.Size(),
				PutRequests:   1,
			},
			{
				LocalPath:     file2,
				RemotePath:    remoteFile,
				FileSizeBytes: file2Info.Size(),
				PutRequests:   1,
			},
		}

		require.NoError(t, s.attachFiles(ctx, comm, uploadedFiles))

		attachedFiles := comm.AttachedFiles
		if v, found := attachedFiles[""]; found {
			for _, file := range v {
				assert.NotEqual(t, " ", string(file.Name[0]))
				if file.Visibility == artifact.Signed {
					assert.Equal(t, file.AWSKey, s.AwsKey)
					assert.Equal(t, file.AWSSecret, s.AwsSecret)

				} else {
					assert.Equal(t, "", file.AWSKey)
					assert.Equal(t, "", file.AWSSecret)
				}
			}
		}
	}
}

func TestContentTypeSaved(t *testing.T) {
	ctx := t.Context()

	tempDir := t.TempDir()
	file1 := filepath.Join(tempDir, "file1")
	file2 := filepath.Join(tempDir, "file2")
	require.NoError(t, os.WriteFile(file1, []byte("content1"), 0o644))
	require.NoError(t, os.WriteFile(file2, []byte("content2"), 0o644))

	s := s3put{
		AwsKey:        "key",
		AwsSecret:     "secret",
		Bucket:        "bucket",
		BuildVariants: []string{},
		ContentType:   "content-type",
		Permissions:   string(s3Types.BucketCannedACLPublicRead),
		RemoteFile:    "remote",
		Visibility:    "",
	}

	comm := client.NewMock("http://localhost.com")
	conf := &internal.TaskConfig{
		Expansions:   util.Expansions{},
		Task:         task.Task{Id: "mock_id", Secret: "mock_secret"},
		Project:      model.Project{},
		BuildVariant: model.BuildVariant{},
	}
	s.taskData = client.TaskData{ID: conf.Task.Id, Secret: conf.Task.Secret}

	remoteFile := "remote file"

	file1Info, err := os.Stat(file1)
	require.NoError(t, err)
	file2Info, err := os.Stat(file2)
	require.NoError(t, err)

	uploadedFiles := []s3usage.FileMetrics{
		{
			LocalPath:     file1,
			RemotePath:    remoteFile,
			FileSizeBytes: file1Info.Size(),
			PutRequests:   1,
		},
		{
			LocalPath:     file2,
			RemotePath:    remoteFile,
			FileSizeBytes: file2Info.Size(),
			PutRequests:   1,
		},
	}

	require.NoError(t, s.attachFiles(ctx, comm, uploadedFiles))

	attachedFiles := comm.AttachedFiles
	files, ok := attachedFiles[conf.Task.Id]
	// Must be able to find an attached file
	require.True(t, ok)
	assert.Len(t, files, 2)
	for _, file := range files {
		assert.Equal(t, file.ContentType, s.ContentType)
	}
}

func TestS3LocalFilesIncludeFilterPrefix(t *testing.T) {
	for _, prefix := range []string{"emptyPrefix", "subDir"} {
		t.Run(prefix, func(t *testing.T) {
			ctx := t.Context()
			var err error

			dir := t.TempDir()
			f, err := os.Create(filepath.Join(dir, "foo"))
			require.NoError(t, err)
			require.NoError(t, f.Close())
			require.NoError(t, os.Mkdir(filepath.Join(dir, "subDir"), 0o755))
			f, err = os.Create(filepath.Join(dir, "subDir", "bar"))
			require.NoError(t, err)
			require.NoError(t, f.Close())

			var localFilesIncludeFilterPrefix string
			if prefix == "emptyPrefix" {
				localFilesIncludeFilterPrefix = ""
			} else {
				localFilesIncludeFilterPrefix = prefix
			}
			s := s3put{
				AwsKey:                        "key",
				AwsSecret:                     "secret",
				Bucket:                        "bucket",
				BuildVariants:                 []string{},
				ContentType:                   "content-type",
				LocalFilesIncludeFilter:       []string{"*"},
				LocalFilesIncludeFilterPrefix: localFilesIncludeFilterPrefix,
				Permissions:                   string(s3Types.BucketCannedACLPublicRead),
				RemoteFile:                    "remote",
			}
			require.NoError(t, os.Mkdir(filepath.Join(dir, "destination"), 0o755))
			opts := pail.LocalOptions{
				Path: filepath.Join(dir, "destination"),
			}
			s.bucket, err = pail.NewLocalBucket(opts)
			require.NoError(t, err)
			comm := client.NewMock("http://localhost.com")
			conf := &internal.TaskConfig{
				Expansions:   util.Expansions{},
				Task:         task.Task{Id: "mock_id", Secret: "mock_secret"},
				Project:      model.Project{},
				WorkDir:      dir,
				BuildVariant: model.BuildVariant{},
				S3Usage:      &s3usage.S3Usage{},
			}
			logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
			require.NoError(t, err)

			require.NoError(t, s.Execute(ctx, comm, logger, conf))
			it, err := s.bucket.List(ctx, "")
			require.NoError(t, err)
			expected := map[string]bool{
				"remotefoo": false,
				"remotebar": false,
			}
			for it.Next(ctx) {
				expected[it.Item().Name()] = true
			}
			require.Len(t, expected, 2)
			if localFilesIncludeFilterPrefix == "" {
				for item, exists := range expected {
					require.True(t, exists, item)
				}
			} else {
				require.True(t, expected["remotebar"])
				require.False(t, expected["remotefoo"])
			}
		})
	}
}

func TestFileUploadNaming(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "subDir"), 0o755))
	f, err := os.Create(filepath.Join(dir, "subDir", "bar"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	s := s3put{
		AwsKey:                        "key",
		AwsSecret:                     "secret",
		Bucket:                        "bucket",
		BuildVariants:                 []string{},
		ContentType:                   "content-type",
		LocalFilesIncludeFilter:       []string{"*"},
		Permissions:                   string(s3Types.BucketCannedACLPublicRead),
		LocalFilesIncludeFilterPrefix: "",
		RemoteFile:                    "remote",
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "destination"), 0o755))
	opts := pail.LocalOptions{
		Path: filepath.Join(dir, "destination"),
	}
	s.bucket, err = pail.NewLocalBucket(opts)
	require.NoError(t, err)
	comm := client.NewMock("http://localhost.com")
	conf := &internal.TaskConfig{
		Expansions:   util.Expansions{},
		Task:         task.Task{Id: "mock_id", Secret: "mock_secret"},
		Project:      model.Project{},
		WorkDir:      dir,
		BuildVariant: model.BuildVariant{},
		S3Usage:      &s3usage.S3Usage{},
	}
	logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	require.NoError(t, s.Execute(ctx, comm, logger, conf))
	attachedFiles := comm.AttachedFiles
	expected := map[string]bool{
		"remotebar":       false,
		"remoteremotebar": false,
	}

	for _, files := range attachedFiles {
		for _, f := range files {
			link := f.Link

			expected[filepath.Base(link)] = true
		}
	}

	require.True(t, expected["remotebar"])
	require.False(t, expected["remoteremotebar"])
}

func TestPreservePath(t *testing.T) {
	ctx := t.Context()

	dir := t.TempDir()

	// Create the directories
	require.NoError(t, os.Mkdir(filepath.Join(dir, "myWebsite"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "myWebsite", "assets"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "myWebsite", "assets", "images"), 0o755))

	// Create the files in in the assets directory
	f, err := os.Create(filepath.Join(dir, "foo"))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	f, err = os.Create(filepath.Join(dir, "myWebsite", "assets", "asset1"))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	f, err = os.Create(filepath.Join(dir, "myWebsite", "assets", "asset2"))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	f, err = os.Create(filepath.Join(dir, "myWebsite", "assets", "asset3"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// Create the files in the assets/images directory
	f, err = os.Create(filepath.Join(dir, "myWebsite", "assets", "images", "image1"))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	f, err = os.Create(filepath.Join(dir, "myWebsite", "assets", "images", "image2"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	s := s3put{
		AwsKey:                  "key",
		AwsSecret:               "secret",
		Bucket:                  "bucket",
		BuildVariants:           []string{},
		ContentType:             "content-type",
		LocalFilesIncludeFilter: []string{"*"},
		Permissions:             string(s3Types.BucketCannedACLPublicRead),
		RemoteFile:              "remote",
		PreservePath:            "true",
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "destination"), 0o755))
	opts := pail.LocalOptions{
		Path: filepath.Join(dir, "destination"),
	}
	s.bucket, err = pail.NewLocalBucket(opts)
	require.NoError(t, err)
	comm := client.NewMock("http://localhost.com")
	conf := &internal.TaskConfig{
		Expansions:   util.Expansions{},
		Task:         task.Task{Id: "mock_id", Secret: "mock_secret"},
		Project:      model.Project{},
		WorkDir:      dir,
		BuildVariant: model.BuildVariant{},
		S3Usage:      &s3usage.S3Usage{},
	}
	logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	require.NoError(t, s.Execute(ctx, comm, logger, conf))
	it, err := s.bucket.List(ctx, "")
	require.NoError(t, err)

	expected := map[string]bool{
		filepath.Join("remote", "foo"):                                     false,
		filepath.Join("remote", "myWebsite", "assets", "asset1"):           false,
		filepath.Join("remote", "myWebsite", "assets", "asset2"):           false,
		filepath.Join("remote", "myWebsite", "assets", "asset3"):           false,
		filepath.Join("remote", "myWebsite", "assets", "images", "image1"): false,
		filepath.Join("remote", "myWebsite", "assets", "images", "image2"): false,
	}

	for it.Next(ctx) {
		expected[it.Item().Name()] = true
	}

	for item, exists := range expected {
		require.True(t, exists, item)
	}

	require.NotNil(t, conf.S3Usage)
	// Local bucket does not implement PutCounter so PUT count is always 0.
	assert.Equal(t, 0, conf.S3Usage.Artifacts.PutRequests)
	assert.Equal(t, 6, conf.S3Usage.Artifacts.Count)
	assert.Equal(t, int64(0), conf.S3Usage.Artifacts.UploadBytes)
}

func TestS3PutSkipExisting(t *testing.T) {
	if skip, _ := strconv.ParseBool(os.Getenv("SKIP_INTEGRATION_TESTS")); skip {
		t.Skip("SKIP_INTEGRATION_TESTS is set, skipping integration test")
	}

	temproot := t.TempDir()

	settings := testutil.GetIntegrationFile(t)

	firstFilePath := filepath.Join(temproot, "first-file.txt")
	secondFilePath := filepath.Join(temproot, "second-file.txt")

	payload := []byte("hello world")
	require.NoError(t, os.WriteFile(firstFilePath, payload, 0o755))
	require.NoError(t, os.WriteFile(secondFilePath, []byte("second file"), 0o755))

	accessKeyID := settings.Expansions["aws_key"]
	secretAccessKey := settings.Expansions["aws_secret"]
	token := settings.Expansions["aws_token"]
	bucketName := settings.Expansions["bucket"]
	region := "us-east-1"

	id := utility.RandomString()

	testPrefix := fmt.Sprintf("tests/%s/%s", t.Name(), id)

	remoteFile := fmt.Sprintf("%s/file", testPrefix)

	cmd := s3PutFactory()
	params := map[string]any{
		"aws_key":           accessKeyID,
		"aws_secret":        secretAccessKey,
		"aws_session_token": token,
		"local_file":        firstFilePath,
		"remote_file":       remoteFile,
		"bucket":            bucketName,
		"region":            region,
		"skip_existing":     "true",
		"content_type":      "text/plain",
		"permissions":       "private",
	}

	creds := credentials.NewStaticCredentialsProvider(accessKeyID, secretAccessKey, token)

	require.NoError(t, cmd.ParseParams(params))

	tconf := &internal.TaskConfig{
		Task: task.Task{
			Project: testPrefix,
			Id:      "task-abc123",
			TaskOutputInfo: &task.TaskOutput{
				TaskLogs: task.TaskLogOutput{
					Version: 1,
					BucketConfig: evergreen.BucketConfig{
						Name: bucketName,
						Type: evergreen.BucketTypeS3,
					},
					AWSCredentials: creds,
				},
				TestLogs: task.TestLogOutput{},
			},
		},
		WorkDir: temproot,
		S3Usage: &s3usage.S3Usage{},
	}

	ctx := t.Context()

	comm := client.NewMock("")
	baseComm := client.NewHostCommunicator("", "", "")

	logger, err := baseComm.GetLoggerProducer(ctx, &tconf.Task, nil)
	require.NoError(t, err)

	require.NoError(t, cmd.Execute(ctx, comm, logger, tconf))

	params["local_file"] = secondFilePath
	require.NoError(t, cmd.ParseParams(params))

	require.NoError(t, cmd.Execute(ctx, comm, logger, tconf))

	require.NoError(t, logger.Flush(ctx))

	opts := pail.S3Options{
		Region:      region,
		Name:        bucketName,
		Credentials: creds,
	}

	bucket, err := pail.NewS3Bucket(ctx, opts)
	require.NoError(t, err)

	got, err := bucket.Get(ctx, remoteFile)
	require.NoError(t, err)

	content, err := io.ReadAll(got)
	require.NoError(t, err)

	// verify that file content wasn't overwritten by the second file
	assert.Equal(t, payload, content)

	logopts := task.TaskLogGetOptions{
		LogType: task.TaskLogTypeAll,
	}

	it, err := tconf.Task.GetTaskLogs(ctx, logopts)
	require.NoError(t, err)

	_, err = apimodels.ReadLogToSlice(it)
	require.NoError(t, err)
}

func TestReadAssociatedLinksFile(t *testing.T) {
	t.Run("ValidJSONFile", func(t *testing.T) {
		tempDir := t.TempDir()
		linksFile := filepath.Join(tempDir, "links.json")

		links := []artifact.AssociatedLink{
			{Name: "Documentation", Link: "https://example.com/docs"},
			{Name: "Coverage Report", Link: "https://example.com/coverage"},
		}
		data, err := json.Marshal(links)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(linksFile, data, 0o644))

		conf := &internal.TaskConfig{
			WorkDir:    tempDir,
			Expansions: *util.NewExpansions(map[string]string{}),
		}

		result, err := readAssociatedLinksFile(linksFile, conf)
		require.NoError(t, err)
		assert.Len(t, result, 2)
		assert.Equal(t, "Documentation", result[0].Name)
		assert.Equal(t, "https://example.com/docs", result[0].Link)
		assert.Equal(t, "Coverage Report", result[1].Name)
		assert.Equal(t, "https://example.com/coverage", result[1].Link)
	})

	t.Run("FileDoesNotExist", func(t *testing.T) {
		tempDir := t.TempDir()
		linksFile := filepath.Join(tempDir, "nonexistent.json")

		conf := &internal.TaskConfig{
			WorkDir:    tempDir,
			Expansions: *util.NewExpansions(map[string]string{}),
		}

		_, err := readAssociatedLinksFile(linksFile, conf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "getting information for file")
	})

	t.Run("InvalidJSON", func(t *testing.T) {
		tempDir := t.TempDir()
		linksFile := filepath.Join(tempDir, "invalid.json")

		require.NoError(t, os.WriteFile(linksFile, []byte("not valid json"), 0o644))

		conf := &internal.TaskConfig{
			WorkDir:    tempDir,
			Expansions: *util.NewExpansions(map[string]string{}),
		}

		_, err := readAssociatedLinksFile(linksFile, conf)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unmarshalling JSON")
	})

	t.Run("WithExpansions", func(t *testing.T) {
		tempDir := t.TempDir()
		linksFile := filepath.Join(tempDir, "links.json")

		links := []artifact.AssociatedLink{
			{Name: "Build ${build_id}", Link: "https://example.com/${task_id}/report"},
		}
		data, err := json.Marshal(links)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(linksFile, data, 0o644))

		conf := &internal.TaskConfig{
			WorkDir: tempDir,
			Expansions: *util.NewExpansions(map[string]string{
				"build_id": "build123",
				"task_id":  "task456",
			}),
		}

		result, err := readAssociatedLinksFile(linksFile, conf)
		require.NoError(t, err)
		assert.Len(t, result, 1)
		assert.Equal(t, "Build build123", result[0].Name)
		assert.Equal(t, "https://example.com/task456/report", result[0].Link)
	})
}

func TestS3PutWithAssociatedLinks(t *testing.T) {
	ctx := t.Context()

	tempDir := t.TempDir()
	s3PutFile := filepath.Join(tempDir, "file1")
	require.NoError(t, os.WriteFile(s3PutFile, []byte("content1"), 0o644))

	associatedLinks := []artifact.AssociatedLink{
		{Name: "Documentation", Link: "https://example.com/docs"},
		{Name: "Coverage", Link: "https://example.com/coverage"},
	}

	s := s3put{
		AwsKey:          "key",
		AwsSecret:       "secret",
		Bucket:          "bucket",
		BuildVariants:   []string{},
		ContentType:     "content-type",
		Permissions:     string(s3Types.BucketCannedACLPublicRead),
		RemoteFile:      "remote",
		Visibility:      "",
		associatedLinks: associatedLinks,
	}

	comm := client.NewMock("http://localhost.com")
	conf := &internal.TaskConfig{
		Expansions:   util.Expansions{},
		Task:         task.Task{Id: "mock_id", Secret: "mock_secret", Execution: 0},
		Project:      model.Project{},
		BuildVariant: model.BuildVariant{},
	}
	s.taskData = client.TaskData{ID: conf.Task.Id, Secret: conf.Task.Secret}

	remoteFile := "remote file"
	s3PutFileInfo, err := os.Stat(s3PutFile)
	require.NoError(t, err)

	uploadedFiles := []s3usage.FileMetrics{
		{
			LocalPath:     s3PutFile,
			RemotePath:    remoteFile,
			FileSizeBytes: s3PutFileInfo.Size(),
			PutRequests:   1,
		},
	}

	require.NoError(t, s.attachFiles(ctx, comm, uploadedFiles))

	attachedFiles := comm.AttachedFiles
	files, ok := attachedFiles[conf.Task.Id]
	require.True(t, ok)
	assert.Len(t, files, 1)
	assert.Len(t, files[0].AssociatedLinks, 2)
	assert.Equal(t, "Documentation", files[0].AssociatedLinks[0].Name)
	assert.Equal(t, "https://example.com/docs", files[0].AssociatedLinks[0].Link)
	assert.Equal(t, "Coverage", files[0].AssociatedLinks[1].Name)
	assert.Equal(t, "https://example.com/coverage", files[0].AssociatedLinks[1].Link)
}

// putCounterBucket is a minimal mock that implements pail.PutCounter so tests can
// control the per-call PUT count and trigger retries without hitting real S3.
type putCounterBucket struct {
	pail.Bucket

	// putsPerCall is the count returned by each UploadWithCount call.
	putsPerCall int
	// failUntilCall causes the first N calls to return an error.
	failUntilCall int
	calls         int
}

func (m *putCounterBucket) Check(_ context.Context) error { return nil }

func (m *putCounterBucket) Upload(ctx context.Context, key, path string) error {
	_, err := m.UploadWithCount(ctx, key, path)
	return err
}

func (m *putCounterBucket) UploadWithCount(_ context.Context, _, _ string) (int, error) {
	m.calls++
	if m.calls <= m.failUntilCall {
		return m.putsPerCall, errors.New("transient upload error")
	}
	return m.putsPerCall, nil
}

func TestPutWithRetryAccumulatesPutsFromBucket(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	localFile := filepath.Join(dir, "upload.txt")
	require.NoError(t, os.WriteFile(localFile, []byte("data"), 0600))

	mock := &putCounterBucket{putsPerCall: 3}
	s := &s3put{
		AwsKey:      "key",
		AwsSecret:   "secret",
		Bucket:      "bucket",
		LocalFile:   localFile,
		RemoteFile:  "remote/upload.txt",
		ContentType: "application/octet-stream",
		Permissions: string(s3Types.ObjectCannedACLPublicRead),
		bucket:      mock,
	}
	s.workDir = dir

	comm := client.NewMock("http://localhost.com")
	conf := &internal.TaskConfig{
		Expansions:   util.Expansions{},
		Task:         task.Task{Id: "mock_id", Secret: "mock_secret"},
		Project:      model.Project{},
		WorkDir:      dir,
		BuildVariant: model.BuildVariant{},
		S3Usage:      &s3usage.S3Usage{},
	}
	logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	require.NoError(t, s.Execute(ctx, comm, logger, conf))
	assert.Equal(t, 3, conf.S3Usage.Artifacts.PutRequests)
	assert.Equal(t, 1, conf.S3Usage.Artifacts.Count)
	assert.Equal(t, 3, conf.S3Usage.Artifacts.ArtifactWithMaxPutRequests)
	assert.Equal(t, 3, conf.S3Usage.Artifacts.ArtifactWithMinPutRequests)
}

func TestPutWithRetryAccumulatesPutsAcrossRetries(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	localFile := filepath.Join(dir, "upload.txt")
	require.NoError(t, os.WriteFile(localFile, []byte("data"), 0600))

	// Fails the first 2 attempts, succeeds on the 3rd. Each call returns 3 puts.
	mock := &putCounterBucket{putsPerCall: 3, failUntilCall: 2}
	s := &s3put{
		AwsKey:      "key",
		AwsSecret:   "secret",
		Bucket:      "bucket",
		LocalFile:   localFile,
		RemoteFile:  "remote/upload.txt",
		ContentType: "application/octet-stream",
		Permissions: string(s3Types.ObjectCannedACLPublicRead),
		bucket:      mock,
	}
	s.workDir = dir

	comm := client.NewMock("http://localhost.com")
	conf := &internal.TaskConfig{
		Expansions:   util.Expansions{},
		Task:         task.Task{Id: "mock_id", Secret: "mock_secret"},
		Project:      model.Project{},
		WorkDir:      dir,
		BuildVariant: model.BuildVariant{},
		S3Usage:      &s3usage.S3Usage{},
	}
	logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	require.NoError(t, s.Execute(ctx, comm, logger, conf))
	// 3 attempts × 3 puts each = 9 total; all attributed to the single file.
	assert.Equal(t, 9, conf.S3Usage.Artifacts.PutRequests)
	assert.Equal(t, 1, conf.S3Usage.Artifacts.Count)
	assert.Equal(t, 9, conf.S3Usage.Artifacts.ArtifactWithMaxPutRequests)
	assert.Equal(t, 9, conf.S3Usage.Artifacts.ArtifactWithMinPutRequests)
}

func TestAttachFilesRecordsCredentialVarNames(t *testing.T) {
	const keyVar = "artifact_aws_key"
	const secretVar = "artifact_aws_secret"

	newCmd := func() *s3put {
		return &s3put{
			AwsKey:      fmt.Sprintf("${%s}", keyVar),
			AwsSecret:   fmt.Sprintf("${%s}", secretVar),
			Bucket:      "bucket",
			RemoteFile:  "remote/file",
			LocalFile:   "local_file",
			Visibility:  artifact.Signed,
			ContentType: "application/octet-stream",
			Permissions: "private",
		}
	}
	conf := &internal.TaskConfig{
		Expansions: *util.NewExpansions(map[string]string{
			keyVar:    "resolved-key",
			secretVar: "resolved-secret",
		}),
		WorkDir: "/tmp",
	}

	attach := func(t *testing.T, cmd *s3put) *artifact.File {
		require.NoError(t, cmd.expandParams(conf))
		comm := client.NewMock("http://localhost.com")
		cmd.taskData = client.TaskData{ID: "task", Secret: "secret"}
		require.NoError(t, cmd.attachFiles(t.Context(), comm, []s3usage.FileMetrics{{
			LocalPath:  "local_file",
			RemotePath: "remote/file",
		}}))
		attached := comm.AttachedFiles[cmd.taskData.ID]
		require.Len(t, attached, 1)
		return attached[0]
	}

	t.Run("SignedFileStoresVarNamesAlongsideResolvedValues", func(t *testing.T) {
		file := attach(t, newCmd())
		assert.Equal(t, keyVar, file.AWSKeyVarName)
		assert.Equal(t, secretVar, file.AWSSecretVarName)
		// The resolved values stay as the fallback for presigning.
		assert.Equal(t, "resolved-key", file.AWSKey)
		assert.Equal(t, "resolved-secret", file.AWSSecret)
	})

	t.Run("RoleARNKeepsKeyAndSecretEmptyPerValidate", func(t *testing.T) {
		cmd := newCmd()
		cmd.AwsKey = ""
		cmd.AwsSecret = ""
		cmd.RoleARN = "arn:aws:iam::000000000000:role/fake-role"
		require.NoError(t, cmd.validate())
		file := attach(t, cmd)
		assert.Empty(t, file.AWSKeyVarName)
		assert.Empty(t, file.AWSSecretVarName)
		assert.Equal(t, "arn:aws:iam::000000000000:role/fake-role", file.AWSRoleARN)
	})

	t.Run("PresignDurationIsAttached", func(t *testing.T) {
		cmd := newCmd()
		cmd.PresignDuration = "2h"
		file := attach(t, cmd)
		assert.Equal(t, 2*time.Hour, file.PresignDuration)
	})

	t.Run("RegionIsAttached", func(t *testing.T) {
		cmd := newCmd()
		cmd.Region = "us-east-2"
		file := attach(t, cmd)
		assert.Equal(t, "us-east-2", file.Region)
	})
}

func TestS3PutSetsWorkdirBoundaryViolationAttribute(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, tp.Shutdown(ctx))
	})

	ctx, span := tp.Tracer("test").Start(t.Context(), "s3.put")

	dir := t.TempDir()
	workdir := filepath.Join(dir, "workdir")
	outsideFile := filepath.Join(dir, "outside-file.txt")
	require.NoError(t, os.MkdirAll(workdir, 0755))
	require.NoError(t, os.WriteFile(outsideFile, []byte("test data"), 0600))

	comm := client.NewMock("http://localhost.com")
	conf := &internal.TaskConfig{
		Expansions:   util.Expansions{},
		Task:         task.Task{Id: "mock_id", Secret: "mock_secret"},
		Project:      model.Project{},
		WorkDir:      workdir,
		BuildVariant: model.BuildVariant{},
		S3Usage:      &s3usage.S3Usage{},
	}
	logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	mock := &putCounterBucket{putsPerCall: 1}
	s := &s3put{
		AwsKey:      "key",
		AwsSecret:   "secret",
		Bucket:      "test-bucket",
		LocalFile:   outsideFile,
		RemoteFile:  "remote/upload.txt",
		ContentType: "application/octet-stream",
		Permissions: string(s3Types.ObjectCannedACLPublicRead),
		bucket:      mock,
	}

	require.NoError(t, s.Execute(ctx, comm, logger, conf))
	span.End()

	ended := spanRecorder.Ended()
	require.Len(t, ended, 1)

	found := false
	for _, attr := range ended[0].Attributes() {
		if string(attr.Key) == workdirBoundaryViolationAttribute {
			assert.True(t, attr.Value.AsBool())
			found = true
		}
	}
	assert.True(t, found, "workdir boundary violation attribute was not set on the span")
}
