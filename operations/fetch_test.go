package operations

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/evergreen-ci/evergreen"
	restModel "github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClone(t *testing.T) {
	type testCase struct {
		opts      cloneOptions
		isPassing bool
	}

	testCases := map[string]testCase{
		"SimpleHTTPS": {isPassing: true, opts: cloneOptions{
			owner:      "evergreen-ci",
			repository: "sample",
			revision:   "cf46076567e4949f9fc68e0634139d4ac495c89b",
			branch:     "main",
		}},
		"InvalidRepo": {isPassing: false, opts: cloneOptions{
			owner:      "evergreen-ci",
			repository: "foo",
			revision:   "cf46076567e4949f9fc68e0634139d4ac495c89b",
			branch:     "main",
		}},
		"InvalidRevision": {isPassing: false, opts: cloneOptions{
			owner:      "evergreen-ci",
			repository: "sample",
			revision:   "9999999999999999999999999999999999999999",
			branch:     "main",
		}},
		"InvalidToken": {isPassing: false, opts: cloneOptions{
			owner:      "10gen",
			repository: "kernel-tools",
			revision:   "cabca3defc4b251c8a0be268969606717e01f906",
			branch:     "main",
			token:      "foo",
		}},
	}

	opts := cloneOptions{
		branch: "main",
	}
	for name, test := range testCases {
		opts.owner = test.opts.owner
		opts.repository = test.opts.repository
		opts.revision = test.opts.revision

		if test.opts.token != "" {
			opts.token = test.opts.token
		}
		t.Run(name, func(t *testing.T) {
			runCloneTest(t, opts, test.isPassing)
		})
	}
}

func runCloneTest(t *testing.T, opts cloneOptions, pass bool) {
	opts.rootDir = t.TempDir()
	if !pass {
		assert.Error(t, clone(t.Context(), opts))
		return
	}
	assert.NoError(t, clone(t.Context(), opts))
}

func TestTruncateName(t *testing.T) {
	// Test with .tar in filename
	fileName := strings.Repeat("a", 300) + ".tar.gz"
	newName := truncateFilename(fileName)
	assert.NotEqual(t, newName, fileName)
	assert.Len(t, newName, 250)
	assert.Equal(t, strings.Repeat("a", 243)+".tar.gz", newName)

	// Test with 3 dots in filename
	fileName = strings.Repeat("a", 243) + "_v4.4.4.txt"
	newName = truncateFilename(fileName)
	assert.NotEqual(t, newName, fileName)
	assert.Len(t, newName, 250)
	assert.Equal(t, strings.Repeat("a", 243)+"_v4.txt", newName)

	// Test filename at max length
	fileName = strings.Repeat("a", 247) + ".js"
	newName = truncateFilename(fileName)
	assert.Equal(t, fileName, newName)

	// Test "extension" significantly longer than name
	fileName = "a." + strings.Repeat("b", 300)
	newName = truncateFilename(fileName)
	assert.Equal(t, fileName, newName)

	// Test no extension
	fileName = strings.Repeat("a", 300)
	newName = truncateFilename(fileName)
	assert.Len(t, newName, 250)
	assert.Equal(t, strings.Repeat("a", 250), newName)
}

func TestFileNameWithIndex(t *testing.T) {
	t.Run("JustFilename", func(t *testing.T) {
		assert.Equal(t, "file_(4).txt", fileNameWithIndex("file.txt", 5))
	})
	t.Run("DirectoryAndFilename", func(t *testing.T) {
		assert.Equal(t, filepath.Join("path", "to", "file_(4).txt"), fileNameWithIndex(filepath.Join("path", "to", "file.txt"), 5))
	})
	t.Run("FilenameWithoutExtensions", func(t *testing.T) {
		assert.Equal(t, "file_(4)", fileNameWithIndex("file", 5))
	})
	t.Run("DirectoryAndFilenameWithoutExtensions", func(t *testing.T) {
		assert.Equal(t, filepath.Join("path", "to", "file_(4)"), fileNameWithIndex(filepath.Join("path", "to", "file"), 5))
	})
	t.Run("DirectoryAndFilenameWithMultipleExtensions", func(t *testing.T) {
		assert.Equal(t, filepath.Join("path", "to", "file_(4).tar.gz"), fileNameWithIndex(filepath.Join("path", "to", "file.tar.gz"), 5))
	})
	t.Run("DirectoryWithPeriodsAndFilenameWithExtension", func(t *testing.T) {
		assert.Equal(t, filepath.Join("path.with.dots", "to", "file_(4).tar.gz"), fileNameWithIndex(filepath.Join("path.with.dots", "to", "file.tar.gz"), 5))
	})
}

func TestResetGitRemoteToSSH(t *testing.T) {
	opts := cloneOptions{
		owner:      "evergreen-ci",
		repository: "sample",
		revision:   "cf46076567e4949f9fc68e0634139d4ac495c89b",
		branch:     "main",
		rootDir:    t.TempDir(),
		token:      "abcdefg1234",
		isAppToken: true,
	}

	require.NoError(t, clone(t.Context(), opts))

	// Check the remote's raw configured value rather than `git remote -v`,
	// whose output applies url.insteadOf rewrites. Some hosts configure
	// global rewrites, which would make the assertion host-dependent.
	cmd := exec.Command("git", "-C", opts.rootDir, "config", "--get", "remote.origin.url")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err)
	assert.Equal(t, "git@github.com:evergreen-ci/sample.git\n", string(output))
}

func TestGetArtifactFolderName(t *testing.T) {
	testCases := map[string]struct {
		task     restModel.APITask
		expected string
	}{
		"ShortBuildVariant": {
			task: restModel.APITask{
				BuildVariant: utility.ToStringPtr("variant"),
				Requester:    utility.ToStringPtr(evergreen.PatchVersionRequester),
				Order:        123,
				DisplayName:  utility.ToStringPtr("display"),
			},
			expected: "artifacts-patch-123_variant_display",
		},
		"LongBuildVariant": {
			task: restModel.APITask{
				BuildVariant: utility.ToStringPtr(strings.Repeat("a", 200)),
				Requester:    utility.ToStringPtr(evergreen.PatchVersionRequester),
				Order:        123,
				DisplayName:  utility.ToStringPtr("display"),
			},
			expected: fmt.Sprintf("artifacts-patch-123_%s_display", strings.Repeat("a", 100)),
		},
		"ShortRevision": {
			task: restModel.APITask{
				BuildVariant: utility.ToStringPtr("variant"),
				Requester:    utility.ToStringPtr(evergreen.RepotrackerVersionRequester),
				Revision:     utility.ToStringPtr("abcde"),
				DisplayName:  utility.ToStringPtr("display"),
			},
			expected: "artifacts-variant_display",
		},
		"LongRevision": {
			task: restModel.APITask{
				BuildVariant: utility.ToStringPtr("variant"),
				Requester:    utility.ToStringPtr(evergreen.RepotrackerVersionRequester),
				Revision:     utility.ToStringPtr("abcde1234567"),
				DisplayName:  utility.ToStringPtr("display"),
			},
			expected: "artifacts-abcde1-variant_display",
		},
		"PathTraversalInNamesShouldBeSanitized": {
			task: restModel.APITask{
				BuildVariant: utility.ToStringPtr("../variant"),
				Requester:    utility.ToStringPtr(evergreen.PatchVersionRequester),
				Order:        123,
				DisplayName:  utility.ToStringPtr("../../display"),
			},
			expected: "artifacts-patch-123_.._variant_.._.._display",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			result := getArtifactFolderName(&tc.task)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestDownloadUrls(t *testing.T) {
	t.Run("LongDirName", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("artifact content"))
		}))
		t.Cleanup(server.Close)

		longDir := strings.Repeat("d", 200)
		testDir := filepath.Join(t.TempDir(), longDir)
		require.NoError(t, os.MkdirAll(testDir, 0777))

		artifactSubfolder := "artifacts-patch-123_variant_mytask"
		urls := make(chan artifactDownload, 1)
		urls <- artifactDownload{
			url:  server.URL + "/my-artifact.tar.gz",
			path: artifactSubfolder,
		}
		close(urls)

		require.NoError(t, downloadUrls(testDir, urls, 1))

		expectedDir := filepath.Join(testDir, artifactSubfolder)
		entries, err := os.ReadDir(expectedDir)
		require.NoError(t, err, "artifact subfolder should exist under root")
		require.Len(t, entries, 1)
		assert.Equal(t, "my-artifact.tar.gz", entries[0].Name())
	})
}

func TestResolveModuleDir(t *testing.T) {
	cloneDir := filepath.Join(os.TempDir(), "source-project")
	absolutePrefix := "/etc"
	if runtime.GOOS == "windows" {
		absolutePrefix = `C:\etc`
	}

	for testName, testCase := range map[string]struct {
		modulePrefix string
		expected     string
		expectError  bool
	}{
		"EmptyPrefixClonesIntoRoot": {
			modulePrefix: "",
			expected:     filepath.Join(cloneDir, "module"),
		},
		"NestedPrefixStaysInsideRoot": {
			modulePrefix: filepath.Join("modules", "subdir"),
			expected:     filepath.Join(cloneDir, "modules", "subdir", "module"),
		},
		"InternalDotDotThatStaysInsideRoot": {
			modulePrefix: filepath.Join("modules", "..", "subdir"),
			expected:     filepath.Join(cloneDir, "subdir", "module"),
		},
		"ParentTraversalPrefixIsRejected": {
			modulePrefix: "..",
			expectError:  true,
		},
		"DeepTraversalPrefixIsRejected": {
			modulePrefix: filepath.Join("..", "..", "..", "escape"),
			expectError:  true,
		},
		"AbsolutePrefixIsRejected": {
			modulePrefix: absolutePrefix,
			expectError:  true,
		},
	} {
		t.Run(testName, func(t *testing.T) {
			dir, err := resolveModuleDir(cloneDir, testCase.modulePrefix, "module")
			if testCase.expectError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, testCase.expected, dir)
		})
	}
}
