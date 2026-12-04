package artifact

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen/db"
	_ "github.com/evergreen-ci/evergreen/testutil"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.mongodb.org/mongo-driver/bson"
)

type TestArtifactFileSuite struct {
	testEntries []Entry
	suite.Suite
}

func TestArtifactFile(t *testing.T) {
	s := &TestArtifactFileSuite{}
	suite.Run(t, s)
}

func (s *TestArtifactFileSuite) SetupTest() {
	s.NoError(db.Clear(Collection))
	s.testEntries = []Entry{
		{
			TaskId:          "task1",
			TaskDisplayName: "Task One",
			BuildId:         "build1",
			Files: []File{
				{
					Name:            "cat_pix",
					Link:            "http://placekitten.com/800/600",
					Visibility:      "signed",
					IgnoreForFetch:  false,
					AWSKey:          "key",
					AWSSecret:       "secret",
					Bucket:          "bucket",
					FileKey:         "filekey",
					PresignDuration: 2 * time.Hour,
				},
				{
					Name:           "fast_download",
					Link:           "https://fastdl.mongodb.org",
					IgnoreForFetch: false,
				},
			},
			Execution: 1,
		},
		{
			TaskId:          "task2",
			TaskDisplayName: "Task Two",
			BuildId:         "build2",
			Files: []File{
				{
					Name:           "other",
					Link:           "http://example.com/other",
					Visibility:     "",
					IgnoreForFetch: false,
					AWSKey:         "key",
					AWSSecret:      "secret",
				},
			},
			Execution: 5,
		},
	}

	// hack to insert an entry without execution number (representative of
	// existing data)
	s.NoError(db.Insert(s.T().Context(), Collection, struct {
		TaskId          string `json:"task" bson:"task"`
		TaskDisplayName string `json:"task_name" bson:"task_name"`
		BuildId         string `json:"build" bson:"build"`
		Files           []File `json:"files" bson:"files"`
	}{
		TaskId:          "task2",
		TaskDisplayName: "Task Two",
		BuildId:         "build2",
		Files: []File{
			{
				Name:           "other",
				Link:           "http://example.com/other",
				Visibility:     "",
				IgnoreForFetch: false,
				AWSKey:         "key",
				AWSSecret:      "secret",
			},
		},
	}))

	for _, entry := range s.testEntries {
		s.NoError(entry.Upsert(s.T().Context()))
	}

	count, err := db.Count(s.T().Context(), Collection, bson.M{})
	s.NoError(err)
	s.Equal(3, count)
}

func (s *TestArtifactFileSuite) TestArtifactFieldsArePresent() {
	entryFromDb, err := FindOne(s.T().Context(), ByTaskId("task1"))
	s.NoError(err)

	s.Equal("task1", entryFromDb.TaskId)
	s.Equal("Task One", entryFromDb.TaskDisplayName)
	s.Equal("build1", entryFromDb.BuildId)
	s.Len(entryFromDb.Files, 2)
	s.Equal("cat_pix", entryFromDb.Files[0].Name)
	s.Equal("http://placekitten.com/800/600", entryFromDb.Files[0].Link)
	s.Equal(2*time.Hour, entryFromDb.Files[0].PresignDuration)
	s.Equal("fast_download", entryFromDb.Files[1].Name)
	s.Equal("https://fastdl.mongodb.org", entryFromDb.Files[1].Link)
	s.Equal(1, entryFromDb.Execution)
}

func (s *TestArtifactFileSuite) TestArtifactFieldsAfterUpdate() {
	s.testEntries[0].Files = []File{
		{
			Name:           "cat_pix",
			Link:           "http://placekitten.com/300/400",
			Visibility:     "",
			IgnoreForFetch: false,
			AWSKey:         "key",
			AWSSecret:      "secret",
		},
		{
			Name:           "the_value_of_four",
			Link:           "4",
			Visibility:     "",
			IgnoreForFetch: false,
			AWSKey:         "key",
			AWSSecret:      "secret",
		},
	}
	s.NoError(s.testEntries[0].Upsert(s.T().Context()))

	count, err := db.Count(s.T().Context(), Collection, bson.M{})
	s.NoError(err)
	s.Equal(3, count)

	entryFromDb, err := FindOne(s.T().Context(), ByTaskId("task1"))
	s.NoError(err)
	s.NotNil(entryFromDb)

	s.Equal("task1", entryFromDb.TaskId)
	s.Equal("Task One", entryFromDb.TaskDisplayName)
	s.Equal("build1", entryFromDb.BuildId)
	s.Len(entryFromDb.Files, 4)
	s.Equal("cat_pix", entryFromDb.Files[0].Name)
	s.Equal("http://placekitten.com/800/600", entryFromDb.Files[0].Link)
	s.Equal("fast_download", entryFromDb.Files[1].Name)
	s.Equal("https://fastdl.mongodb.org", entryFromDb.Files[1].Link)
	s.Equal("cat_pix", entryFromDb.Files[2].Name)
	s.Equal("http://placekitten.com/300/400", entryFromDb.Files[2].Link)
	s.Equal("the_value_of_four", entryFromDb.Files[3].Name)
	s.Equal("4", entryFromDb.Files[3].Link)
	s.Equal(1, entryFromDb.Execution)
}

func (s *TestArtifactFileSuite) TestFindByTaskIdAndExecution() {
	entries, err := FindAll(s.T().Context(), ByTaskIdAndExecution("task1", 1))
	s.Len(entries, 1)
	s.NoError(err)
	s.NotNil(entries[0])
	s.Equal(1, entries[0].Execution)
	s.Equal("task1", entries[0].TaskId)

	entries, err = FindAll(s.T().Context(), ByTaskIdAndExecution("task2", 0))
	s.Empty(entries)
	s.NoError(err)
	s.Empty(entries)

	entries, err = FindAll(s.T().Context(), ByTaskIdAndExecution("task2", 5))
	s.Len(entries, 1)
	s.NoError(err)
	s.NotNil(entries[0])
	s.Equal(5, entries[0].Execution)
	s.Equal("task2", entries[0].TaskId)
}

func (s *TestArtifactFileSuite) TestFindByIdsAndExecutions() {
	tasks := []TaskIDAndExecution{
		{TaskID: "task1", Execution: 1},
		{TaskID: "task2", Execution: 5},
	}
	entries, err := FindAll(s.T().Context(), ByTaskIdsAndExecutions(tasks))
	s.NoError(err)
	s.Len(entries, 2)
}

func (s *TestArtifactFileSuite) TestFindByIds() {
	entries, err := FindAll(s.T().Context(), ByTaskIds([]string{"task1", "task2"}))
	s.NoError(err)
	s.Len(entries, 3)
}

func (s *TestArtifactFileSuite) TestEscapeFiles() {
	files := []File{
		{
			Name: "cat_picture",
			Link: "https://bucket.s3.amazonaws.com/something/file#1.tar.gz",
		},
		{
			Name: "not_a_cat_picture",
			Link: "https://notacat#0.png",
		},
		{
			Name: "a_cat_picture_with_an_escaped_url",
			Link: "https://bucket.s3.amazonaws.com/something/file%21.tar.gz",
		},
		{
			Name: "a_cat_picture_with_percent_symbol",
			Link: "https://bucket.s3.amazonaws.com/something/file%.tar.gz",
		},
		{
			Name:            "file_with_do_not_encode_true",
			Link:            "https://example.com/file#special.txt",
			DoNotEncodeLink: true,
		},
		{
			Name:            "file_with_do_not_encode_false",
			Link:            "https://example.com/file#special2.txt",
			DoNotEncodeLink: false,
		},
		{
			Name: "file_with_associated_links",
			Link: "https://example.com/artifact#1.txt",
			AssociatedLinks: []AssociatedLink{
				{
					Name:            "link_should_escape",
					Link:            "https://example.com/docs#page1.html",
					DoNotEncodeLink: false,
				},
				{
					Name:            "link_should_not_escape",
					Link:            "https://example.com/coverage#report.html",
					DoNotEncodeLink: true,
				},
			},
		},
	}

	escapedFiles := EscapeFiles(files)

	s.Equal("https://bucket.s3.amazonaws.com/something/file%231.tar.gz", escapedFiles[0].Link)
	s.Equal("https://notacat%230.png", escapedFiles[1].Link)
	s.Equal("https://bucket.s3.amazonaws.com/something/file%21.tar.gz", escapedFiles[2].Link, "should not escape a URL whose file name has already been escaped")
	s.Equal("https://bucket.s3.amazonaws.com/something/file%25.tar.gz", escapedFiles[3].Link, "should escape a URL whose file name happens to contain a percent symbol but is not properly escaped yet")
	s.Equal("https://example.com/file#special.txt", escapedFiles[4].Link, "should not escape URL if DoNotEncodeLink is true")
	s.Equal("https://example.com/file%23special2.txt", escapedFiles[5].Link, "should escape URL if DoNotEncodeLink is false")
	s.Equal("https://example.com/artifact%231.txt", escapedFiles[6].Link, "should escape URL if DoNotEncodeLink is unset")

	s.Require().Len(escapedFiles[6].AssociatedLinks, 2)
	s.Equal("https://example.com/docs%23page1.html", escapedFiles[6].AssociatedLinks[0].Link, "should escape associated link if DoNotEncodeLink is false")
	s.Equal("https://example.com/coverage#report.html", escapedFiles[6].AssociatedLinks[1].Link, "should not escape associated link if DoNotEncodeLink is true")
}

func TestLooksAlreadyEscaped(t *testing.T) {
	assert.True(t, looksAlreadyEscaped("file%231.tar.gz"))
	assert.True(t, looksAlreadyEscaped("file%25231.tar.gz"))
	assert.False(t, looksAlreadyEscaped("file%hello.tar.gz"))
	assert.False(t, looksAlreadyEscaped("file%1zhello.tar.gz"))
	assert.False(t, looksAlreadyEscaped("file.tar.gz"))
	assert.False(t, looksAlreadyEscaped("file+hello.tar.gz"))
	assert.True(t, looksAlreadyEscaped("baz%2Bqux.txt"))
}

func TestLazySignURL(t *testing.T) {
	secret := []byte("test-secret")
	t.Run("ContainsTokenAndExpiry", func(t *testing.T) {
		result := lazySignURL("https://evergreen.example.com", "task123", 0, File{Name: "coverage.html"}, secret)
		assert.Contains(t, result, "https://evergreen.example.com/rest/v2/tasks/task123/artifact/sign?execution=0&name=coverage.html&token=")
		assert.Contains(t, result, "&exp=")
	})
	t.Run("SpecialCharsInFileName", func(t *testing.T) {
		result := lazySignURL("https://evergreen.example.com", "task123", 2, File{Name: "file with spaces & symbols.tar.gz"}, secret)
		assert.Contains(t, result, "name=file+with+spaces+%26+symbols.tar.gz")
		assert.Contains(t, result, "&token=")
		assert.Contains(t, result, "&exp=")
	})
	t.Run("SpecialCharsInTaskID", func(t *testing.T) {
		result := lazySignURL("https://evergreen.example.com", "task/with/slashes", 1, File{Name: "report.html"}, secret)
		assert.Contains(t, result, "tasks/task%2Fwith%2Fslashes/artifact/sign")
		assert.Contains(t, result, "&token=")
		assert.Contains(t, result, "&exp=")
	})
}

func TestSignURLLifetime(t *testing.T) {
	t.Run("DefaultsToEagerPresignLifetime", func(t *testing.T) {
		assert.Equal(t, 24*time.Hour, signURLLifetime(File{Name: "file"}))
	})
	t.Run("UsesFilePresignDuration", func(t *testing.T) {
		assert.Equal(t, 72*time.Hour, signURLLifetime(File{Name: "file", PresignDuration: 72 * time.Hour}))
	})
}

func TestLazySignURLExpiry(t *testing.T) {
	before := time.Now()
	link := lazySignURL("https://evergreen.example.com", "task123", 0, File{Name: "file", PresignDuration: 48 * time.Hour}, []byte("test-secret"))
	parsed, err := url.Parse(link)
	require.NoError(t, err)
	exp, err := strconv.ParseInt(parsed.Query().Get("exp"), 10, 64)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, exp, before.Add(48*time.Hour).Unix())
	assert.LessOrEqual(t, exp, time.Now().Add(48*time.Hour).Unix())
}

func TestStripHiddenFilesLazy(t *testing.T) {
	baseURL := "https://evergreen.example.com"
	taskID := "task1"
	execution := 1
	secret := []byte("test-secret")

	t.Run("SignedFilesGetLazyURL", func(t *testing.T) {
		files := []File{
			{Name: "signed_file", Link: "https://s3.amazonaws.com/bucket/key", Visibility: Signed},
			{Name: "public_file", Link: "https://example.com/public", Visibility: Public},
		}
		result := StripHiddenFilesLazy(files, true, baseURL, taskID, execution, secret)
		assert.Len(t, result, 2)
		assert.Contains(t, result[0].Link, "https://evergreen.example.com/rest/v2/tasks/task1/artifact/sign?execution=1&name=signed_file&token=")
		assert.Equal(t, "https://example.com/public", result[1].Link)
	})
	t.Run("HiddenFilesFiltered", func(t *testing.T) {
		files := []File{
			{Name: "none_file", Link: "https://example.com/none", Visibility: None},
			{Name: "private_no_user", Link: "https://example.com/private", Visibility: Private},
			{Name: "signed_no_user", Link: "https://s3.amazonaws.com/bucket/key", Visibility: Signed},
		}
		result := StripHiddenFilesLazy(files, false, baseURL, taskID, execution, secret)
		assert.Empty(t, result)
	})
	t.Run("PrivateFilesVisibleWithUser", func(t *testing.T) {
		files := []File{
			{Name: "private_file", Link: "https://example.com/private", Visibility: Private},
		}
		result := StripHiddenFilesLazy(files, true, baseURL, taskID, execution, secret)
		assert.Len(t, result, 1)
		assert.Equal(t, "https://example.com/private", result[0].Link)
	})
}

func TestCredentialsForPresign(t *testing.T) {
	storedFile := File{
		Name:       "Binaries",
		Bucket:     "bucket",
		FileKey:    "key",
		Visibility: Signed,
		AWSKey:     "AKIAFAKESTOREDKEY",
		AWSSecret:  "fake-stored-secret",
	}

	for name, testCase := range map[string]struct {
		file           File
		resolver       CredentialResolver
		expected       Credentials
		expectedSource string
	}{
		"ResolvedKeyAndSecretWinOverStored": {
			file: storedFile,
			resolver: func(context.Context, File) (*Credentials, error) {
				return &Credentials{AWSKey: "AKIAFAKELIVEKEY", AWSSecret: "fake-live-secret"}, nil
			},
			expected:       Credentials{AWSKey: "AKIAFAKELIVEKEY", AWSSecret: "fake-live-secret"},
			expectedSource: credsSourceResolver,
		},
		"NoResolutionFallsBackToStored": {
			file: storedFile,
			resolver: func(context.Context, File) (*Credentials, error) {
				return nil, nil
			},
			expected:       Credentials{AWSKey: "AKIAFAKESTOREDKEY", AWSSecret: "fake-stored-secret"},
			expectedSource: credsSourceArtifact,
		},
		"ResolutionErrorFallsBackToStoredInsteadOfFailing": {
			file: storedFile,
			resolver: func(context.Context, File) (*Credentials, error) {
				return nil, errors.New("parameter store is down")
			},
			expected:       Credentials{AWSKey: "AKIAFAKESTOREDKEY", AWSSecret: "fake-stored-secret"},
			expectedSource: credsSourceArtifact,
		},
		// A role ARN on the artifact must suppress the key pair, including a
		// resolved one, so that presigning goes through STS.
		"StoredRoleARNSuppressesEveryKeyPair": {
			file: File{
				Bucket:     "bucket",
				FileKey:    "key",
				AWSKey:     "AKIAFAKESTOREDKEY",
				AWSSecret:  "fake-stored-secret",
				AWSRoleARN: "arn:aws:iam::000000000000:role/fake-stored-role",
			},
			resolver: func(context.Context, File) (*Credentials, error) {
				return &Credentials{AWSKey: "AKIAFAKELIVEKEY", AWSSecret: "fake-live-secret"}, nil
			},
			expected:       Credentials{},
			expectedSource: credsSourceNone,
		},
	} {
		t.Run(name, func(t *testing.T) {
			creds, source := credentialsForPresign(t.Context(), testCase.file, testCase.resolver)
			assert.Equal(t, testCase.expected, creds)
			assert.Equal(t, testCase.expectedSource, source)
		})
	}
}

func TestPresignFileDoesNotWriteToDB(t *testing.T) {
	require.NoError(t, db.ClearCollections(Collection))

	entry := Entry{
		TaskId: "task", BuildId: "build",
		Files: []File{{
			Name: "Binaries", Bucket: "bucket", FileKey: "key", Visibility: Signed,
			AWSKey: "AKIAFAKESTOREDKEY", AWSSecret: "fake-stored-secret",
		}},
	}
	require.NoError(t, entry.Upsert(t.Context()))

	resolver := func(context.Context, File) (*Credentials, error) {
		return &Credentials{AWSKey: "AKIAFAKELIVEKEY", AWSSecret: "fake-live-secret"}, nil
	}
	url, err := PresignFile(t.Context(), entry.Files[0], resolver)
	require.NoError(t, err)
	// Presigning must not persist the resolved credential.
	assert.Contains(t, url, "AKIAFAKELIVEKEY")
	assert.NotContains(t, url, "AKIAFAKESTOREDKEY")

	after, err := FindAll(t.Context(), ByTaskIdAndExecution("task", 0))
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, "AKIAFAKESTOREDKEY", after[0].Files[0].AWSKey)
}

func TestPresignFileDuration(t *testing.T) {
	resolver := func(context.Context, File) (*Credentials, error) {
		return &Credentials{AWSKey: "AKIAFAKEKEY", AWSSecret: "fake-secret"}, nil
	}

	for name, testCase := range map[string]struct {
		duration        time.Duration
		expectedSeconds string
	}{
		"UnsetUsesDefault": {
			expectedSeconds: "900",
		},
		"ConfiguredDurationIsUsed": {
			duration:        2 * time.Hour,
			expectedSeconds: "7200",
		},
	} {
		t.Run(name, func(t *testing.T) {
			presignedURL, err := PresignFile(t.Context(), File{
				Name:            "Binaries",
				Bucket:          "bucket",
				FileKey:         "key",
				Visibility:      Signed,
				PresignDuration: testCase.duration,
			}, resolver)
			require.NoError(t, err)

			parsed, err := url.Parse(presignedURL)
			require.NoError(t, err)
			assert.Equal(t, testCase.expectedSeconds, parsed.Query().Get("X-Amz-Expires"))
		})
	}
}

func TestPresignFileRegion(t *testing.T) {
	resolver := func(context.Context, File) (*Credentials, error) {
		return &Credentials{AWSKey: "AKIAFAKEKEY", AWSSecret: "fake-secret"}, nil
	}

	for name, testCase := range map[string]struct {
		region         string
		expectedRegion string
	}{
		"UnsetUsesUSEast1": {
			expectedRegion: "us-east-1",
		},
		"ConfiguredRegionIsUsed": {
			region:         "us-east-2",
			expectedRegion: "us-east-2",
		},
	} {
		t.Run(name, func(t *testing.T) {
			presignedURL, err := PresignFile(t.Context(), File{
				Name:       "Binaries",
				Bucket:     "bucket",
				Region:     testCase.region,
				FileKey:    "key",
				Visibility: Signed,
			}, resolver)
			require.NoError(t, err)

			parsed, err := url.Parse(presignedURL)
			require.NoError(t, err)
			assert.Contains(t, parsed.Query().Get("X-Amz-Credential"), "/"+testCase.expectedRegion+"/s3/")
			assert.Equal(t, "bucket.s3."+testCase.expectedRegion+".amazonaws.com", parsed.Host)
		})
	}
}

func TestValidateRegion(t *testing.T) {
	for name, region := range map[string]string{
		"USEast1IsValid":      "us-east-1",
		"APSoutheast2IsValid": "ap-southeast-2",
		"GovCloudIsValid":     "us-gov-west-1",
		"SovereignIsValid":    "eusc-de-east-1",
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, validateRegion(region))
		})
	}
	for name, region := range map[string]string{
		"EmptyErrors":       "",
		"HostErrors":        "s3.example.com",
		"PathErrors":        "us-east-2/../evil",
		"UppercaseErrors":   "US-EAST-2",
		"MissingNumErrors":  "us-east",
		"TrailingDotErrors": "us-east-2.",
		"TooLongErrors":     "us-" + strings.Repeat("a", 40) + "-1",
	} {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, validateRegion(region))
		})
	}
}

func TestValidatePresignDuration(t *testing.T) {
	for name, testCase := range map[string]struct {
		duration     time.Duration
		expectsError bool
	}{
		"ZeroErrors": {
			expectsError: true,
		},
		"MinimumIsValid": {
			duration: time.Second,
		},
		"StaticCredentialMaximumIsValid": {
			duration: 7 * 24 * time.Hour,
		},
		"BelowMinimumErrors": {
			duration:     time.Millisecond,
			expectsError: true,
		},
		"AboveS3MaximumErrors": {
			duration:     7*24*time.Hour + time.Second,
			expectsError: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidatePresignDuration(testCase.duration)
			if testCase.expectsError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestPresignFileRoleDurationErrors(t *testing.T) {
	_, err := PresignFile(t.Context(), File{
		Name:            "Binaries",
		Bucket:          "bucket",
		FileKey:         "key",
		Visibility:      Signed,
		AWSRoleARN:      "arn:aws:iam::000000000000:role/test",
		PresignDuration: time.Hour,
	}, nil)
	require.Error(t, err)
}

func TestCanonicalizeStreamingContentType(t *testing.T) {
	for name, testCase := range map[string]struct {
		contentType string
		allowlist   []string
		expected    string
		allowed     bool
	}{
		"ExactMatchIsAllowed": {
			contentType: "text/plain",
			allowlist:   []string{"application/json", "text/plain", "text/csv"},
			expected:    "text/plain",
			allowed:     true,
		},
		"MatchIsCaseInsensitive": {
			contentType: "TEXT/PLAIN",
			allowlist:   []string{"application/json", "text/plain", "text/csv"},
			expected:    "text/plain",
			allowed:     true,
		},
		"ParametersArePreserved": {
			contentType: "text/plain; charset=utf-8",
			allowlist:   []string{"application/json", "text/plain", "text/csv"},
			expected:    "text/plain; charset=utf-8",
			allowed:     true,
		},
		"MultiValuedContentTypeIsRejected": {
			contentType: "text/plain,text/html",
			allowlist:   []string{"application/json", "text/plain", "text/csv"},
		},
		"TypeOutsideAllowlistIsRejected": {
			contentType: "text/html",
			allowlist:   []string{"application/json", "text/plain", "text/csv"},
		},
		"UnparseableContentTypeIsRejected": {
			contentType: "text/",
			allowlist:   []string{"application/json", "text/plain", "text/csv"},
		},
		"EmptyContentTypeIsRejected": {
			allowlist: []string{"application/json", "text/plain", "text/csv"},
		},
		"EntryParamsSatisfiedIsAllowed": {
			contentType: "text/plain; charset=utf-8",
			allowlist:   []string{"text/plain; charset=utf-8"},
			expected:    "text/plain; charset=utf-8",
			allowed:     true,
		},
		"EntryParamsUnsatisfiedIsRejected": {
			contentType: "text/plain; charset=utf-16",
			allowlist:   []string{"text/plain; charset=utf-8"},
		},
		"EntryParamsMissingIsRejected": {
			contentType: "text/plain",
			allowlist:   []string{"text/plain; charset=utf-8"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			canonical, ok := CanonicalizeStreamingContentType(testCase.contentType, testCase.allowlist)
			require.Equal(t, testCase.allowed, ok)
			require.Equal(t, testCase.expected, canonical)
		})
	}
}
