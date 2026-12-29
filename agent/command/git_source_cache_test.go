package command

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/agent/globals"
	"github.com/evergreen-ci/evergreen/agent/internal"
	"github.com/evergreen-ci/evergreen/agent/internal/client"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/utility"
	"github.com/mongodb/grip"
	"github.com/mongodb/jasper"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func sourceCacheTestConfig() *internal.TaskConfig {
	return &internal.TaskConfig{
		Task:              task.Task{Id: "t1", Revision: "abc123"},
		SourceCacheBucket: evergreen.BucketConfig{Name: "source-cache"},
		WorkDir:           "/data/mci",
	}
}

func sourceCacheTestOpts() cloneOpts {
	return cloneOpts{owner: "some-org", repo: "some-repo", dir: "src", cloneDepth: 1000}
}

// sourceCacheTestComm returns a mock communicator serving a plan for the given
// namespace: a single save/restore key, or a PR plan with the base artifact as the
// second restore key. The PR-checkout flag stays unset, which is correct because
// every plan it serves restores and saves the same revision.
func sourceCacheTestComm(namespace ...string) *client.Mock {
	comm := client.NewMock("http://localhost.com")
	ns := evergreen.SourceCacheBaseNamespace
	if len(namespace) > 0 {
		ns = namespace[0]
	}
	restoreKeys := []apimodels.SourceCacheRestoreKey{{
		Revision: "abc123",
		Key:      evergreen.SourceCacheObjectKey("source_cache_project", "some-org", "some-repo", ns, "main", "abc123", 1000, false),
	}}
	if ns == evergreen.SourceCachePRNamespace {
		restoreKeys = append(restoreKeys, apimodels.SourceCacheRestoreKey{
			Revision: "abc123",
			Key:      evergreen.SourceCacheObjectKey("source_cache_project", "some-org", "some-repo", evergreen.SourceCacheBaseNamespace, "main", "abc123", 1000, false),
		})
	}
	comm.SourceCacheCredentialsResponse = &apimodels.SourceCacheCredentialsResponse{
		AWSCredentials: apimodels.AWSCredentials{Expiration: "2030-01-01T00:00:00Z"},
		RestoreKeys:    restoreKeys,
		SaveKey:        restoreKeys[0],
	}
	return comm
}

func TestNewSourceCacheSkipsWhenNotOptedInOrSparse(t *testing.T) {
	t.Run("NoBucketConfiguredSkips", func(t *testing.T) {
		conf := sourceCacheTestConfig()
		conf.SourceCacheBucket = evergreen.BucketConfig{}
		sc, reason := newSourceCache(t.Context(), sourceCacheTestComm(), conf, &gitFetchProject{Directory: "src"}, sourceCacheTestOpts(), "linux")
		assert.Nil(t, sc)
		assert.Contains(t, reason, "no source cache bucket")
	})
	t.Run("PartialCloneSkips", func(t *testing.T) {
		c := &gitFetchProject{Directory: "src", Filter: "blob:none", SparseCheckoutPaths: []string{"/etc"}}
		sc, reason := newSourceCache(t.Context(), sourceCacheTestComm(), sourceCacheTestConfig(), c, sourceCacheTestOpts(), "linux")
		assert.Nil(t, sc)
		assert.Contains(t, reason, "partial")
	})
	t.Run("SparseCheckoutPathsWithoutFilterIsNotSkipped", func(t *testing.T) {
		// An empty filter means getCloneCommand ignores sparse_checkout_paths, so
		// the clone is a normal full clone the source cache can serve.
		c := &gitFetchProject{Directory: "src", SparseCheckoutPaths: []string{"/etc"}}
		sc, reason := newSourceCache(t.Context(), sourceCacheTestComm(), sourceCacheTestConfig(), c, sourceCacheTestOpts(), "linux")
		require.NotNil(t, sc)
		assert.Empty(t, reason)
	})
	t.Run("NonLinuxAgentSkips", func(t *testing.T) {
		sc, reason := newSourceCache(t.Context(), sourceCacheTestComm(), sourceCacheTestConfig(), &gitFetchProject{Directory: "src"}, sourceCacheTestOpts(), "windows")
		assert.Nil(t, sc)
		assert.Contains(t, reason, "Linux")
	})
	t.Run("AppServerGrantsNoKeysSkips", func(t *testing.T) {
		comm := client.NewMock("http://localhost.com")
		comm.SourceCacheCredentialsResponse = &apimodels.SourceCacheCredentialsResponse{}
		sc, reason := newSourceCache(t.Context(), comm, sourceCacheTestConfig(), &gitFetchProject{Directory: "src"}, sourceCacheTestOpts(), "linux")
		assert.Nil(t, sc)
		assert.Contains(t, reason, "no source cache keys")
	})
	t.Run("OptedInProjectIsNotSkipped", func(t *testing.T) {
		sc, reason := newSourceCache(t.Context(), sourceCacheTestComm(), sourceCacheTestConfig(), &gitFetchProject{Directory: "src"}, sourceCacheTestOpts(), "linux")
		require.NotNil(t, sc)
		assert.Empty(t, reason)
	})
}

func TestSourceCacheCredentialsAreFetchedOnce(t *testing.T) {
	comm := sourceCacheTestComm()
	sc, reason := newSourceCache(t.Context(), comm, sourceCacheTestConfig(), &gitFetchProject{Directory: "src"}, sourceCacheTestOpts(), "linux")
	require.NotNil(t, sc, reason)
	assert.Equal(t, 1, comm.SourceCacheCredentialsCount)

	creds, err := sc.creds.Retrieve(t.Context())
	require.NoError(t, err)
	require.True(t, creds.CanExpire)
	assert.Equal(t, 1, comm.SourceCacheCredentialsCount, "the initial response must be reused instead of being requested again")
}

func TestBuildPostRestoreCommand(t *testing.T) {
	c := &gitFetchProject{Directory: "src"}
	const prHead = "55ca6286e3e4f4fba5d0448333fa99fc5a404a73"
	const authedOrigin = "git remote set-url origin https://x-access-token:" + projectGitHubToken + "@github.com/some-org/some-repo.git"

	prConf := func() *internal.TaskConfig {
		conf := sourceCacheTestConfig()
		conf.Task.Requester = evergreen.GithubPRRequester
		conf.GithubPatchData.PRNumber = 9001
		conf.GithubPatchData.HeadOwner = "some-org"
		conf.GithubPatchData.HeadHash = prHead
		return conf
	}

	for _, tc := range []struct {
		name           string
		conf           *internal.TaskConfig
		opts           cloneOpts
		revision       string
		runPRCheckout  bool
		wantContains   []string
		wantNotContain []string
	}{
		{
			// A restored tree keeps the producer's scrubbed origin, so the restore must put the task's own credential back.
			name:         "VerifiesHeadAndRestoresAuthenticatedOrigin",
			conf:         sourceCacheTestConfig(),
			opts:         cloneOpts{owner: "some-org", repo: "some-repo", token: projectGitHubToken},
			revision:     "abc123",
			wantContains: []string{`test "$(git rev-parse HEAD)" = "abc123"`, authedOrigin},
		},
		{
			name:           "SkipsPRCheckoutOnAPRNamespacedHit",
			conf:           prConf(),
			opts:           cloneOpts{owner: "some-org", repo: "some-repo"},
			revision:       prHead,
			wantContains:   []string{`test "$(git rev-parse HEAD)" = "` + prHead + `"`},
			wantNotContain: []string{"git fetch origin"},
		},
		{
			// The branch is part of the cache key, so a hit already came from the same branch and the restored branch is left alone.
			name:           "LeavesTheRestoredBranchAlone",
			conf:           sourceCacheTestConfig(),
			opts:           cloneOpts{owner: "some-org", repo: "some-repo", branch: "release-v1"},
			revision:       "abc123",
			wantNotContain: []string{"git checkout -B"},
		},
		{
			name:          "FetchesPRRefWithAuthenticatedOrigin",
			conf:          prConf(),
			opts:          cloneOpts{owner: "some-org", repo: "some-repo", token: projectGitHubToken},
			revision:      "abc123",
			runPRCheckout: true,
			wantContains:  []string{authedOrigin, `git fetch origin "` + prHead + `:refs/heads/evg-pr-test-`, `git checkout "evg-pr-test-`, "git reset --hard " + prHead},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			joined := strings.Join(c.buildPostRestoreCommand(tc.conf, c.Directory, tc.opts, tc.revision, tc.runPRCheckout), "\n")
			for _, want := range tc.wantContains {
				assert.Contains(t, joined, want)
			}
			for _, unwanted := range tc.wantNotContain {
				assert.NotContains(t, joined, unwanted)
			}
		})
	}
}

func TestBuildPreSaveCommandScrubsHooksAndToken(t *testing.T) {
	c := &gitFetchProject{Directory: "src"}
	joined := strings.Join(c.buildPreSaveCommand(c.Directory, cloneOpts{owner: "some-org", repo: "some-repo", token: projectGitHubToken}), "\n")
	assert.Contains(t, joined, "rm -rf .git/hooks")
	assert.Contains(t, joined, "git remote set-url origin https://github.com/some-org/some-repo.git")
	assert.NotContains(t, joined, projectGitHubToken)
}

// newRepoWithLocalOrigin builds a repo whose fake GitHub origin is rewritten to a
// local bare remote via insteadOf, keeping the post-restore scripts that fetch
// from origin hermetic.
func newRepoWithLocalOrigin(t *testing.T) (workDir, originPath string) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	workDir = t.TempDir()
	originPath = filepath.Join(workDir, "origin.git")
	repoDir := filepath.Join(workDir, "src")
	for _, args := range [][]string{
		{"init", "--bare", originPath},
		{"init", "--initial-branch=main", repoDir},
		{"-C", repoDir, "commit", "--allow-empty", "-m", "initial", "--author=t <t@t>"},
		// A restored tree always came from a clone, so it always has an origin
		// for the post-restore script to point back at the task's own URL.
		{"-C", repoDir, "remote", "add", "origin", "https://github.com/some-org/some-repo.git"},
		{"-C", repoDir, "push", originPath, "main"},
		{"-C", repoDir, "config", "url.file://" + originPath + ".insteadOf", "https://github.com/some-org/some-repo.git"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		require.NoError(t, cmd.Run())
	}
	return workDir, originPath
}

// TestPostRestoreCommandFailsOnWrongRevision verifies a restored tree at the wrong revision is rejected.
func TestPostRestoreCommandFailsOnWrongRevision(t *testing.T) {
	ctx := t.Context()

	workDir, _ := newRepoWithLocalOrigin(t)
	repoDir := filepath.Join(workDir, "src")

	jpm, err := jasper.NewSynchronizedManager(false)
	require.NoError(t, err)
	c := &gitFetchProject{Directory: "src"}
	c.SetJasperManager(jpm)
	comm := client.NewMock("http://localhost.com")
	conf := sourceCacheTestConfig()
	conf.WorkDir = workDir
	logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	opts := cloneOpts{owner: "some-org", repo: "some-repo"}

	// The revision the task asked for isn't the one in the restored tree.
	assert.Error(t, c.runCommands(ctx, logger, conf, c.buildPostRestoreCommand(conf, c.Directory, opts, conf.Task.Revision, false)))

	headBytes, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	conf.Task.Revision = strings.TrimSpace(string(headBytes))
	assert.NoError(t, c.runCommands(ctx, logger, conf, c.buildPostRestoreCommand(conf, c.Directory, opts, conf.Task.Revision, false)))

	// The branch is part of the cache key, so a restored tree keeps the branch
	// the producer left in it.
	branchOpts := cloneOpts{owner: "some-org", repo: "some-repo", branch: "release-v1"}
	require.NoError(t, c.runCommands(ctx, logger, conf, c.buildPostRestoreCommand(conf, c.Directory, branchOpts, conf.Task.Revision, false)))
	branchBytes, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--abbrev-ref", "HEAD").Output()
	require.NoError(t, err)
	assert.Equal(t, "main", strings.TrimSpace(string(branchBytes)))
	headAfter, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	assert.Equal(t, conf.Task.Revision, strings.TrimSpace(string(headAfter)))
}

// A tag pushed after the archive was saved must still reach the restored tree, since git describe --tags is the consumer.
func TestPostRestoreCommandFetchesTagsSavedAfterTheArchive(t *testing.T) {
	ctx := t.Context()
	logger := grip.NewJournaler("test")

	workDir, originPath := newRepoWithLocalOrigin(t)
	repoDir := filepath.Join(workDir, "src")
	revisionBytes, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	revision := strings.TrimSpace(string(revisionBytes))

	// The producer archives its tree before the tag exists, the way a pre-tag
	// mainline build populates the cache for the release commit.
	archive := filepath.Join(t.TempDir(), "source"+cacheArchiveSuffix)
	require.NoError(t, makeCacheArchive(ctx, repoDir, []string{repoDir}, archive, logger, true))
	for _, args := range [][]string{
		{"-C", repoDir, "tag", "-a", "v1.0.0", "-m", "release", revision},
		{"-C", repoDir, "push", originPath, "v1.0.0"},
	} {
		// The tag needs an authoring identity, which CI hosts have no gitconfig for.
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		require.NoError(t, cmd.Run())
	}

	consumerWorkDir := t.TempDir()
	consumerDir := filepath.Join(consumerWorkDir, "src")
	require.NoError(t, os.MkdirAll(consumerDir, 0755))
	f, err := os.Open(archive)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, f.Close()) })
	_, err = extractTarball(ctx, f, consumerDir, []string{}, true)
	require.NoError(t, err)
	// The extracted config keeps the producer's insteadOf rewrite, so origin
	// resolves to the local bare remote.

	jpm, err := jasper.NewSynchronizedManager(false)
	require.NoError(t, err)
	c := &gitFetchProject{Directory: "src"}
	c.SetJasperManager(jpm)
	comm := client.NewMock("http://localhost.com")
	conf := sourceCacheTestConfig()
	conf.WorkDir = consumerWorkDir
	taskLogger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	require.NoError(t, c.runCommands(ctx, taskLogger, conf, c.buildPostRestoreCommand(conf, c.Directory, cloneOpts{owner: "some-org", repo: "some-repo"}, revision, false)))
	require.NoError(t, c.runCommands(ctx, taskLogger, conf, c.buildRefreshTagsCommand(revision, false)))

	describe, err := exec.CommandContext(ctx, "git", "-C", consumerDir, "describe", "--tags").Output()
	require.NoError(t, err)
	assert.Equal(t, "v1.0.0", strings.TrimSpace(string(describe)))
}

// git describe --tags from the PR head finds the refreshed base tag exactly when the bounded fetch stays connected to the base history.
func TestPRCheckoutBoundedFetchGitDescribe(t *testing.T) {
	ctx := t.Context()
	logger := grip.NewJournaler("test")
	jpm, err := jasper.NewSynchronizedManager(false)
	require.NoError(t, err)
	c := &gitFetchProject{Directory: "src"}
	c.SetJasperManager(jpm)

	env := append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	run := func(args ...string) string {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}

	for _, tc := range []struct {
		name             string
		branchCommits    int
		fetchDepth       int
		describeSucceeds bool
		wantIsland       bool
	}{
		{name: "WithinTheBoundDescribesTheRefreshedTag", branchCommits: 3, fetchDepth: prFetchMinDepth, describeSucceeds: true, wantIsland: false},
		{name: "BeyondTheBoundTruncatesTheBaseHistoryAndDescribeFails", branchCommits: 150, fetchDepth: prFetchMinDepth, describeSucceeds: false, wantIsland: true},
		{name: "UnboundedFetchKeepsTheBaseHistoryReachable", branchCommits: 150, fetchDepth: 0, describeSucceeds: true, wantIsland: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, originPath := newRepoWithLocalOrigin(t)
			devDir := filepath.Join(workDir, "src")
			// Twelve base commits put a depth-5 restored window's far edge well past any branch point below it.
			for range 11 {
				run("-C", devDir, "commit", "--allow-empty", "-m", "base")
			}
			run("-C", devDir, "push", originPath, "main")
			baseRevision := run("-C", devDir, "rev-parse", "HEAD")

			// The branch is explicit because the bare origin's HEAD defaults to master on hosts without an init.defaultBranch gitconfig.
			producerDir := filepath.Join(workDir, "producer")
			run("clone", "--depth", "5", "--branch", "main", originPath, producerDir)
			run("-C", producerDir, "config", "url.file://"+originPath+".insteadOf", "https://github.com/some-org/some-repo.git")

			run("-C", devDir, "checkout", "-b", "pr")
			for range tc.branchCommits {
				run("-C", devDir, "commit", "--allow-empty", "-m", "pr")
			}
			run("-C", devDir, "push", originPath, "pr")
			prHead := run("-C", devDir, "rev-parse", "HEAD")

			// The producer archives before the tag exists, the way a pre-tag build populates the cache.
			archive := filepath.Join(t.TempDir(), "source"+cacheArchiveSuffix)
			require.NoError(t, makeCacheArchive(ctx, producerDir, []string{producerDir}, archive, logger, true))
			run("-C", devDir, "tag", "-a", "v1.0.0", "-m", "release", baseRevision)
			run("-C", devDir, "push", originPath, "v1.0.0")

			consumerWorkDir := t.TempDir()
			consumerDir := filepath.Join(consumerWorkDir, "src")
			require.NoError(t, os.MkdirAll(consumerDir, 0755))
			f, err := os.Open(archive)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, f.Close()) })
			_, err = extractTarball(ctx, f, consumerDir, []string{}, true)
			require.NoError(t, err)

			comm := client.NewMock("http://localhost.com")
			conf := sourceCacheTestConfig()
			conf.WorkDir = consumerWorkDir
			conf.Task.Requester = evergreen.GithubPRRequester
			conf.GithubPatchData.PRNumber = 9001
			conf.GithubPatchData.HeadOwner = "some-org"
			conf.GithubPatchData.HeadHash = prHead
			taskLogger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
			require.NoError(t, err)

			opts := cloneOpts{owner: "some-org", repo: "some-repo", token: projectGitHubToken, cloneDepth: tc.fetchDepth}
			require.NoError(t, c.runCommands(ctx, taskLogger, conf, c.buildPostRestoreCommand(conf, c.Directory, opts, baseRevision, true)))
			require.NoError(t, c.refreshTagsOnRestoredSource(ctx, taskLogger, conf, apimodels.SourceCacheRestoreKey{Revision: baseRevision}))

			recorder := tracetest.NewSpanRecorder()
			probeCtx, span := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)).Tracer("test").Start(ctx, "git.get_project")
			c.recordPRFetchIsland(probeCtx, taskLogger, conf, baseRevision)
			span.End()

			ended := recorder.Ended()
			require.Len(t, ended, 1)
			var islandAttr *attribute.KeyValue
			for _, attr := range ended[0].Attributes() {
				if string(attr.Key) == sourceCacheIslandDisconnectedAttribute {
					islandAttr = &attr
				}
			}
			require.NotNil(t, islandAttr, "SHA fetches report island state")
			assert.Equal(t, tc.wantIsland, islandAttr.Value.AsBool())

			describe, describeErr := exec.CommandContext(ctx, "git", "-C", consumerDir, "describe", "--tags").Output()
			if tc.describeSucceeds {
				require.NoError(t, describeErr)
				assert.True(t, strings.HasPrefix(strings.TrimSpace(string(describe)), "v1.0.0-"), "describe: %s", describe)
			} else {
				assert.Error(t, describeErr, "describe must not reach the base tag through a truncated fetch")
			}
		})
	}
}

func TestPRFetchModeSpanAttribute(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))

	conf := sourceCacheTestConfig()
	conf.Task.Requester = evergreen.GithubPRRequester
	conf.GithubPatchData.PRNumber = 9001
	conf.GithubPatchData.HeadOwner = "some-org"
	conf.GithubPatchData.HeadHash = strings.Repeat("a", 40)
	ctx, span := provider.Tracer("test").Start(t.Context(), "git.get_project")
	setPRFetchModeSpanAttr(ctx, conf, prFetchMinDepth)
	span.End()

	ended := recorder.Ended()
	require.Len(t, ended, 1)
	var mode string
	var found bool
	var depth *int64
	for _, attr := range ended[0].Attributes() {
		switch string(attr.Key) {
		case clonePRFetchModeAttribute:
			mode, found = attr.Value.AsString(), true
		case clonePRFetchDepthAttribute:
			d := attr.Value.AsInt64()
			depth = &d
		}
	}
	require.True(t, found, "PR tasks record the fetch mode on the command span")
	assert.Equal(t, prFetchModeSHA, mode)
	require.NotNil(t, depth, "PR fetches record their effective depth on the command span")
	assert.Equal(t, int64(prFetchMinDepth), *depth)

	ctx, span = provider.Tracer("test").Start(t.Context(), "git.get_project")
	setPRFetchModeSpanAttr(ctx, sourceCacheTestConfig(), 0)
	span.End()

	ended = recorder.Ended()
	require.Len(t, ended, 2)
	for _, attr := range ended[1].Attributes() {
		assert.NotEqual(t, clonePRFetchModeAttribute, string(attr.Key), "non-PR tasks record no fetch mode")
		assert.NotEqual(t, clonePRFetchDepthAttribute, string(attr.Key), "non-PR tasks record no fetch depth")
	}
}

func TestBuildRefreshTagsCommand(t *testing.T) {
	c := &gitFetchProject{Directory: "src"}
	joined := strings.Join(c.buildRefreshTagsCommand("abc123", false), "\n")
	assert.Contains(t, joined, `git ls-remote origin 'refs/tags/*'`)
	assert.Contains(t, joined, `-v rev='abc123'`)
	assert.Contains(t, joined, `git fetch origin --force --no-recurse-submodules $matching`)
	assert.Contains(t, joined, `[ -n "$matching" ] || exit 0`)
	assert.Contains(t, strings.Join(c.buildRefreshTagsCommand("abc123", true), "\n"), `[ -n "$matching" ] || exit 1`)
}

// TestRefreshTagsOnRestoredSourceFallsBackToCloneOnlyForTagTriggered runs the
// refresh against an unreachable origin, since only a tag-triggered build is
// allowed to fall back to a clone when the refresh fails.
func TestRefreshTagsOnRestoredSourceFallsBackToCloneOnlyForTagTriggered(t *testing.T) {
	ctx := t.Context()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	workDir := t.TempDir()
	repoDir := filepath.Join(workDir, "src")
	for _, args := range [][]string{
		{"init", "--initial-branch=main", repoDir},
		{"-C", repoDir, "commit", "--allow-empty", "-m", "initial", "--author=t <t@t>"},
		{"-C", repoDir, "remote", "add", "origin", filepath.Join(workDir, "no-such-origin.git")},
	} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		require.NoError(t, cmd.Run())
	}

	jpm, err := jasper.NewSynchronizedManager(false)
	require.NoError(t, err)
	c := &gitFetchProject{Directory: "src"}
	c.SetJasperManager(jpm)
	comm := client.NewMock("http://localhost.com")
	conf := sourceCacheTestConfig()
	conf.WorkDir = workDir
	taskLogger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	restoreKey := apimodels.SourceCacheRestoreKey{Revision: "0123456789abcdef0123456789abcdef01234567"}
	assert.NoError(t, c.refreshTagsOnRestoredSource(ctx, taskLogger, conf, restoreKey), "any other build keeps the restored tree on a failed refresh")
	restoreKey.TagTriggered = true
	assert.Error(t, c.refreshTagsOnRestoredSource(ctx, taskLogger, conf, restoreKey), "a tag-triggered build falls back to a clone")

	// A revision that is not a git SHA never reaches the shell script, so it takes the failure path too.
	restoreKey = apimodels.SourceCacheRestoreKey{Revision: "abc'123"}
	assert.NoError(t, c.refreshTagsOnRestoredSource(ctx, taskLogger, conf, restoreKey), "a non-SHA revision keeps a non-tag-triggered build's tree")
	restoreKey.TagTriggered = true
	assert.Error(t, c.refreshTagsOnRestoredSource(ctx, taskLogger, conf, restoreKey), "a non-SHA revision falls back to a clone")
}

// TestRefreshTagsOnRestoredSourceFailsWhenNoTagPeelsToTheRevision verifies a
// tag-triggered build does not mistake an empty tag match for a refreshed tree;
// any other build exits cleanly and keeps the restored tree.
func TestRefreshTagsOnRestoredSourceFailsWhenNoTagPeelsToTheRevision(t *testing.T) {
	ctx := t.Context()

	// The local origin serves no tag, so ls-remote succeeds but matches nothing.
	workDir, _ := newRepoWithLocalOrigin(t)

	jpm, err := jasper.NewSynchronizedManager(false)
	require.NoError(t, err)
	c := &gitFetchProject{Directory: "src"}
	c.SetJasperManager(jpm)
	comm := client.NewMock("http://localhost.com")
	conf := sourceCacheTestConfig()
	conf.WorkDir = workDir
	taskLogger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	restoreKey := apimodels.SourceCacheRestoreKey{Revision: "0123456789abcdef0123456789abcdef01234567"}
	assert.NoError(t, c.refreshTagsOnRestoredSource(ctx, taskLogger, conf, restoreKey), "any other build treats an empty match as a clean no-op")
	restoreKey.TagTriggered = true
	assert.Error(t, c.refreshTagsOnRestoredSource(ctx, taskLogger, conf, restoreKey), "a tag-triggered build falls back to a clone on an empty match")
}

func TestSourceCacheSpanDurationsAreNumericMilliseconds(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	ctx, span := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)).Tracer("test").Start(t.Context(), "git.get_project")
	setSourceCacheSpanDuration(ctx, sourceCacheCloneDurationAttribute, 1500*time.Millisecond)
	setSourceCacheSpanDuration(ctx, sourceCacheDownloadDurationAttribute, 250*time.Microsecond)
	span.End()

	want := map[string]float64{
		"evergreen.command.git_get_project.source_cache.clone_duration_ms":    1500,
		"evergreen.command.git_get_project.source_cache.download_duration_ms": 0.25,
	}
	ended := recorder.Ended()
	require.Len(t, ended, 1)
	for _, attr := range ended[0].Attributes() {
		expected, ok := want[string(attr.Key)]
		require.True(t, ok, "unexpected attribute '%s'", attr.Key)
		assert.Equal(t, attribute.FLOAT64, attr.Value.Type())
		assert.InDelta(t, expected, attr.Value.AsFloat64(), 0.001)
		delete(want, string(attr.Key))
	}
	assert.Empty(t, want)
}

func TestSourceCacheArchiveRestoresIntoADifferentDirectory(t *testing.T) {
	ctx := t.Context()
	logger := grip.NewJournaler("test")

	producerWorkDir := t.TempDir()
	producer := &sourceCache{workDir: producerWorkDir, dir: "src"}
	require.NoError(t, os.MkdirAll(filepath.Join(producer.projectDir(), "subdir"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(producer.projectDir(), "top.txt"), []byte("top"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(producer.projectDir(), "subdir", "nested.txt"), []byte("nested"), 0644))

	archive := filepath.Join(t.TempDir(), "source"+cacheArchiveSuffix)
	require.NoError(t, makeCacheArchive(ctx, producer.projectDir(), []string{producer.projectDir()}, archive, logger, true))

	consumerWorkDir := t.TempDir()
	consumer := &sourceCache{workDir: consumerWorkDir, dir: "other"}
	require.NoError(t, os.MkdirAll(consumer.projectDir(), 0755))
	f, err := os.Open(archive)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, f.Close()) })
	_, err = extractTarball(ctx, f, consumer.projectDir(), []string{}, true)
	require.NoError(t, err)

	top, err := os.ReadFile(filepath.Join(consumer.projectDir(), "top.txt"))
	require.NoError(t, err)
	assert.Equal(t, "top", string(top))
	nested, err := os.ReadFile(filepath.Join(consumer.projectDir(), "subdir", "nested.txt"))
	require.NoError(t, err)
	assert.Equal(t, "nested", string(nested))

	// The producer's directory name must not survive anywhere in the restored tree.
	_, err = os.Stat(filepath.Join(consumer.projectDir(), "src"))
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(consumerWorkDir, "src"))
	assert.True(t, os.IsNotExist(err))
}

// newRepoWithSubmoduleCredentials builds a repo whose origin, parent config and
// submodule config all carry the producer's token, and returns the work
// directory plus the two config paths. Git resolves a relative submodule URL
// with the parent's credential and records it in both configs.
func newRepoWithSubmoduleCredentials(t *testing.T) (workDir, parentConfig, moduleConfig string) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	workDir = t.TempDir()
	repoDir := filepath.Join(workDir, "src")
	for _, args := range [][]string{
		{"init", "--initial-branch=main", repoDir},
		{"-C", repoDir, "remote", "add", "origin", "https://x-access-token:" + projectGitHubToken + "@github.com/some-org/some-repo.git"},
	} {
		require.NoError(t, exec.CommandContext(t.Context(), "git", args...).Run())
	}
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, ".git", "modules", "sub"), 0755))

	parentConfig = filepath.Join(repoDir, ".git", "config")
	existing, err := os.ReadFile(parentConfig)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(parentConfig,
		append(existing, []byte("[submodule \"sub\"]\n\turl = "+submoduleTokenURL+"\n")...), 0644))

	moduleConfig = filepath.Join(repoDir, ".git", "modules", "sub", "config")
	require.NoError(t, os.WriteFile(moduleConfig,
		[]byte("[remote \"origin\"]\n\turl = "+submoduleTokenURL+"\n"), 0644))
	return workDir, parentConfig, moduleConfig
}

const submoduleTokenURL = "https://x-access-token:" + projectGitHubToken + "@github.com/some-org/some-sub.git"

// runScriptInWorkDir runs a built command script the way the agent would.
func runScriptInWorkDir(t *testing.T, workDir string, cmds []string) {
	cmd := exec.CommandContext(t.Context(), "bash", "-c", strings.Join(cmds, "\n"))
	cmd.Dir = workDir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

// TestPreSaveCommandScrubsSubmoduleTokens runs the pre-save script over a real
// repo, since the submodule scrub is a shell pipeline whose behavior a string
// assertion would not catch.
func TestPreSaveCommandScrubsSubmoduleTokens(t *testing.T) {
	workDir, parentConfig, moduleConfig := newRepoWithSubmoduleCredentials(t)

	c := &gitFetchProject{Directory: "src"}
	runScriptInWorkDir(t, workDir, c.buildPreSaveCommand(c.Directory, cloneOpts{owner: "some-org", repo: "some-repo", token: projectGitHubToken}))

	for _, config := range []string{parentConfig, moduleConfig} {
		contents, err := os.ReadFile(config)
		require.NoError(t, err)
		assert.NotContains(t, string(contents), projectGitHubToken, "token left in '%s'", config)
		assert.Contains(t, string(contents), "https://github.com/some-org/some-sub.git")
	}
}

// TestPostSaveCommandRestoresSubmoduleTokens runs the scrub and then the
// restore over a real repo, since together they have to leave the submodule
// remotes usable again for the rest of the producer's task.
func TestPostSaveCommandRestoresSubmoduleTokens(t *testing.T) {
	workDir, parentConfig, moduleConfig := newRepoWithSubmoduleCredentials(t)

	c := &gitFetchProject{Directory: "src"}
	opts := cloneOpts{owner: "some-org", repo: "some-repo", token: projectGitHubToken}
	runScriptInWorkDir(t, workDir, c.buildPreSaveCommand(c.Directory, opts))
	runScriptInWorkDir(t, workDir, c.buildPostSaveCommand(c.Directory, opts))

	for _, config := range []string{parentConfig, moduleConfig} {
		contents, err := os.ReadFile(config)
		require.NoError(t, err)
		assert.Contains(t, string(contents), submoduleTokenURL, "submodule credential not restored in '%s'", config)
	}
	// The origin is set explicitly rather than by the rewrite, so it must not
	// have picked up a second credential.
	origin, err := os.ReadFile(parentConfig)
	require.NoError(t, err)
	assert.NotContains(t, string(origin), "x-access-token:"+projectGitHubToken+"@x-access-token:")
}

// mergeQueueTestConfig returns a merge queue task config keyed on its cached queue head.
func mergeQueueTestConfig() *internal.TaskConfig {
	conf := sourceCacheTestConfig()
	conf.Task.Requester = evergreen.GithubMergeRequester
	conf.GithubMergeData.HeadSHA = "55ca6286e3e4f4fba5d0448333fa99fc5a404a73"
	conf.GithubMergeData.HeadBranch = "gh-readonly-queue/main/pr-9001"
	return conf
}

// stubMergeQueueRefExists swaps the GitHub lookup for the duration of a test.
func stubMergeQueueRefExists(t *testing.T, exists bool, err error) *int {
	calls := 0
	original := mergeQueueRefExists
	mergeQueueRefExists = func(ctx context.Context, owner, repo, ref, token string) (bool, error) {
		calls++
		return exists, err
	}
	t.Cleanup(func() { mergeQueueRefExists = original })
	return &calls
}

func TestMergeQueueRefDeletedOnlyChecksMergeQueueTasks(t *testing.T) {
	opts := sourceCacheTestOpts()
	opts.token = "a-token"

	for _, tc := range []struct {
		name   string
		mutate func(*internal.TaskConfig, *cloneOpts)
	}{
		{
			name:   "MainlineTaskIsNotChecked",
			mutate: func(conf *internal.TaskConfig, _ *cloneOpts) { *conf = *sourceCacheTestConfig() },
		},
		{
			name: "PullRequestTaskIsNotChecked",
			mutate: func(conf *internal.TaskConfig, _ *cloneOpts) {
				*conf = *sourceCacheTestConfig()
				conf.Task.Requester = evergreen.GithubPRRequester
			},
		},
		{
			name:   "MergeQueueTaskWithoutAHeadBranchIsNotChecked",
			mutate: func(conf *internal.TaskConfig, _ *cloneOpts) { conf.GithubMergeData.HeadBranch = "" },
		},
		{
			name:   "MergeQueueTaskWithoutATokenIsNotChecked",
			mutate: func(_ *internal.TaskConfig, opts *cloneOpts) { opts.token = "" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := stubMergeQueueRefExists(t, false, nil)
			conf, tcOpts := mergeQueueTestConfig(), opts
			tc.mutate(conf, &tcOpts)

			deleted, err := mergeQueueRefDeleted(t.Context(), client.NewMock("http://localhost.com"), conf, "", tcOpts)
			assert.NoError(t, err)
			// A task that is never checked has no definite answer, so it must not fail fast.
			assert.False(t, deleted)
			assert.Zero(t, *calls)
		})
	}
}

func TestMergeQueueRefDeletedReportsGitHubsAnswer(t *testing.T) {
	opts := sourceCacheTestOpts()
	opts.token = "a-token"
	comm := client.NewMock("http://localhost.com")

	t.Run("DeletedRefIsReported", func(t *testing.T) {
		calls := stubMergeQueueRefExists(t, false, nil)
		deleted, err := mergeQueueRefDeleted(t.Context(), comm, mergeQueueTestConfig(), "", opts)
		assert.NoError(t, err)
		assert.True(t, deleted)
		assert.Equal(t, 1, *calls)
	})

	t.Run("ExistingRefIsNotReported", func(t *testing.T) {
		stubMergeQueueRefExists(t, true, nil)
		deleted, err := mergeQueueRefDeleted(t.Context(), comm, mergeQueueTestConfig(), "", opts)
		assert.NoError(t, err)
		assert.False(t, deleted)
	})

	t.Run("LookupErrorIsReturnedWithoutADeletedVerdict", func(t *testing.T) {
		stubMergeQueueRefExists(t, false, errors.New("GitHub is down"))
		deleted, err := mergeQueueRefDeleted(t.Context(), comm, mergeQueueTestConfig(), "", opts)
		assert.ErrorContains(t, err, "GitHub is down")
		assert.False(t, deleted)
	})
}

func TestFetchOrRestoreSourceFailsFastWhenTheMergeQueueRefIsDeleted(t *testing.T) {
	if runtime.GOOS != "linux" {
		// The check lives behind the source cache, which only runs on Linux.
		t.Skip("the source cache is only enabled on Linux agents")
	}
	ctx := t.Context()
	opts := sourceCacheTestOpts()
	opts.token = "a-token"

	calls := stubMergeQueueRefExists(t, false, nil)
	comm := sourceCacheTestComm(evergreen.SourceCachePRNamespace)
	conf := mergeQueueTestConfig()
	logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)
	c := &gitFetchProject{Directory: "src"}

	// No Jasper manager is set, so reaching a restore or a clone panics rather than quietly passing.
	err = c.fetchOrRestoreSource(ctx, comm, logger, conf, opts)

	require.ErrorContains(t, err, mergeQueueRefGoneMessage)
	assert.Equal(t, 1, *calls)
	assert.True(t, c.refNotFound)
	assert.True(t, comm.MarkedMergeQueueGitRefNotFound)
}

// TestSourceCacheHealsOnlyTheKeyItWrites covers the decision to overwrite an
// existing artifact. Overwriting is normally forbidden so concurrent producers
// don't re-upload the same tree, so a task may only replace an object it proved
// corrupt, and only when that object is the one it saves under anyway.
func TestSourceCacheHealsOnlyTheKeyItWrites(t *testing.T) {
	const prHead = "55ca6286e3e4f4fba5d0448333fa99fc5a404a73"
	c := &gitFetchProject{Directory: "src"}

	prConfig := func() *internal.TaskConfig {
		conf := sourceCacheTestConfig()
		conf.Task.Requester = evergreen.GithubPRRequester
		conf.GithubPatchData.PRNumber = 9001
		conf.GithubPatchData.HeadOwner = "some-org"
		conf.GithubPatchData.HeadHash = prHead
		return conf
	}

	t.Run("NoCorruptionDoesNotHeal", func(t *testing.T) {
		sc, reason := newSourceCache(t.Context(), sourceCacheTestComm(), sourceCacheTestConfig(), c, sourceCacheTestOpts(), "linux")
		require.NotNil(t, sc, reason)
		assert.False(t, sc.healsCorruptArtifact())
	})

	t.Run("MainlineTaskHealsItsOwnRevision", func(t *testing.T) {
		sc, reason := newSourceCache(t.Context(), sourceCacheTestComm(), sourceCacheTestConfig(), c, sourceCacheTestOpts(), "linux")
		require.NotNil(t, sc, reason)
		sc.corruptRemoteKey = sc.saveKey.Key
		assert.True(t, sc.healsCorruptArtifact())
	})

	t.Run("PRTaskHealsItsOwnPRArtifact", func(t *testing.T) {
		sc, reason := newSourceCache(t.Context(), sourceCacheTestComm(evergreen.SourceCachePRNamespace), prConfig(), c, sourceCacheTestOpts(), "linux")
		require.NotNil(t, sc, reason)
		sc.corruptRemoteKey = sc.saveKey.Key
		assert.True(t, sc.healsCorruptArtifact())
	})

	// A PR task's tree has the PR applied on top of the base revision, so it
	// must never overwrite the shared mainline artifact, even after proving that
	// artifact is corrupt.
	t.Run("PRTaskDoesNotHealTheSharedBaseArtifact", func(t *testing.T) {
		sc, reason := newSourceCache(t.Context(), sourceCacheTestComm(evergreen.SourceCachePRNamespace), prConfig(), c, sourceCacheTestOpts(), "linux")
		require.NotNil(t, sc, reason)
		require.Len(t, sc.restoreKeys, 2)
		baseKey := sc.restoreKeys[1].Key
		require.NotEqual(t, sc.saveKey.Key, baseKey)

		sc.corruptRemoteKey = baseKey
		assert.False(t, sc.healsCorruptArtifact())
	})
}

// newGitWorkDir returns a work directory with the bare repo and origin remote a clone leaves behind, so the pre-save script has a .git tree to scrub.
func newGitWorkDir(t *testing.T) string {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	workDir := t.TempDir()
	repoDir := filepath.Join(workDir, "src")
	for _, args := range [][]string{
		{"init", "--initial-branch=main", repoDir},
		{"-C", repoDir, "commit", "--allow-empty", "-m", "initial", "--author=t <t@t>"},
		{"-C", repoDir, "remote", "add", "origin", "https://github.com/some-org/some-repo.git"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		require.NoError(t, cmd.Run())
	}
	return workDir
}

func TestSaveSourceCacheClaimsTheSaveBeforeArchiving(t *testing.T) {
	ctx := t.Context()
	opts := sourceCacheTestOpts()

	// newSaveCache isolates each subtest's comm, config, cache, and logger so no subtest depends on another's claim state.
	newSaveCache := func(t *testing.T) (*client.Mock, *internal.TaskConfig, *gitFetchProject, *sourceCache, client.LoggerProducer) {
		comm := sourceCacheTestComm()
		conf := sourceCacheTestConfig()
		conf.WorkDir = newGitWorkDir(t)

		jpm, err := jasper.NewSynchronizedManager(false)
		require.NoError(t, err)
		c := &gitFetchProject{Directory: "src"}
		c.SetJasperManager(jpm)

		sc, reason := newSourceCache(ctx, comm, conf, c, opts, "linux")
		require.NotNil(t, sc, reason)
		logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
		require.NoError(t, err)
		return comm, conf, c, sc, logger
	}

	t.Run("ClaimDeniedSkipsTheSave", func(t *testing.T) {
		comm, conf, c, sc, logger := newSaveCache(t)
		comm.SourceCacheClaimResponse = &apimodels.SourceCacheClaimResponse{Claimed: false}

		produced, err := saveSourceCache(ctx, comm, logger, conf, sc, c.buildPreSaveCommand(c.Directory, opts), c.buildPostSaveCommand(c.Directory, opts), c.runCommands)
		require.ErrorIs(t, err, errSourceCacheClaimDenied)
		assert.False(t, produced)
		assert.Equal(t, 1, comm.SourceCacheClaimCount)
		assert.Equal(t, apimodels.SourceCacheCredentialsRequest{
			Branch:            opts.branch,
			CloneDepth:        opts.cloneDepth,
			RecurseSubmodules: opts.recurseSubmodules,
		}, comm.SourceCacheClaimRequest, "the claim must reuse the clone shape that keys the object")

		_, statErr := os.Stat(filepath.Join(sc.projectDir(), ".git", "hooks"))
		assert.NoError(t, statErr, "denied claim must not scrub the cloned tree")
	})

	t.Run("ClaimFailureStillSaves", func(t *testing.T) {
		comm, conf, c, sc, logger := newSaveCache(t)
		comm.SourceCacheClaimErr = errors.New("claim service unavailable")

		produced, err := saveSourceCache(ctx, comm, logger, conf, sc, c.buildPreSaveCommand(c.Directory, opts), c.buildPostSaveCommand(c.Directory, opts), c.runCommands)
		// The save fails without real AWS, but the claim error must not have become a skip or surfaced itself.
		require.Error(t, err)
		assert.False(t, produced)
		assert.NotContains(t, err.Error(), "claim service unavailable")
	})
}

func TestSourceCacheExtractMarksAnUndecodableArtifactCorrupt(t *testing.T) {
	ctx := t.Context()
	logger := grip.NewJournaler("test")
	const remoteKey = "source_cache/v2/10gen/mongo/abc123/key.tgz"

	newCache := func(t *testing.T) *sourceCache {
		sc := &sourceCache{workDir: t.TempDir(), dir: "src", saveKey: apimodels.SourceCacheRestoreKey{Key: remoteKey}}
		require.NoError(t, os.MkdirAll(sc.projectDir(), 0755))
		return sc
	}

	t.Run("UndecodableArchiveIsMarkedAndHealed", func(t *testing.T) {
		sc := newCache(t)
		_, err := sc.extractArchive(ctx, strings.NewReader("this is not a gzip stream"), remoteKey)
		require.Error(t, err)
		assert.Equal(t, remoteKey, sc.corruptRemoteKey)
		assert.True(t, sc.healsCorruptArtifact())
	})

	t.Run("ValidArchiveIsNotMarked", func(t *testing.T) {
		producer := &sourceCache{workDir: t.TempDir(), dir: "src"}
		require.NoError(t, os.MkdirAll(producer.projectDir(), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(producer.projectDir(), "top.txt"), []byte("top"), 0644))
		archive := filepath.Join(t.TempDir(), "source"+cacheArchiveSuffix)
		require.NoError(t, makeCacheArchive(ctx, producer.projectDir(), []string{producer.projectDir()}, archive, logger, true))
		f, err := os.Open(archive)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, f.Close()) })

		sc := newCache(t)
		_, err = sc.extractArchive(ctx, f, remoteKey)
		require.NoError(t, err)
		assert.Empty(t, sc.corruptRemoteKey)
		assert.False(t, sc.healsCorruptArtifact())
	})
}

func TestSourceCacheSaveBudgetFollowsTheExecTimeoutPrecedence(t *testing.T) {
	// The task started an hour ago, so every budget below is that deadline minus
	// an hour already spent, minus the post-save allowance.
	start := time.Now().Add(-time.Hour)
	expectedBudget := func(deadline time.Duration) time.Duration {
		return deadline - time.Hour - sourceCacheSavePostSaveAllowance
	}

	t.Run("DynamicTimeoutWins", func(t *testing.T) {
		conf := sourceCacheTestConfig()
		conf.Task.StartTime = start
		conf.SetExecTimeout(7200)
		budget, known := sourceCacheSaveBudget(conf)
		require.True(t, known)
		assert.InDelta(t, expectedBudget(2*time.Hour), budget, float64(5*time.Second))
	})

	t.Run("DynamicTimeoutIsCappedByMaxExecTimeout", func(t *testing.T) {
		conf := sourceCacheTestConfig()
		conf.Task.StartTime = start
		conf.SetExecTimeout(7200)
		conf.MaxExecTimeoutSecs = 3600
		budget, known := sourceCacheSaveBudget(conf)
		require.True(t, known)
		assert.InDelta(t, expectedBudget(time.Hour), budget, float64(5*time.Second))
	})

	t.Run("BuildVariantTaskTimeoutIsUsedWithoutADynamicTimeout", func(t *testing.T) {
		conf := sourceCacheTestConfig()
		conf.Task.StartTime = start
		conf.Task.DisplayName = "compile"
		conf.Task.BuildVariant = "linux"
		conf.Project = model.Project{
			// FindTaskForVariant only returns a task the project also declares.
			Tasks: []model.ProjectTask{{Name: "compile"}},
			BuildVariants: []model.BuildVariant{{
				Name: "linux",
				Tasks: []model.BuildVariantTaskUnit{{
					Name:            "compile",
					ExecTimeoutSecs: 1800,
				}},
			}},
		}
		budget, known := sourceCacheSaveBudget(conf)
		require.True(t, known)
		assert.InDelta(t, expectedBudget(30*time.Minute), budget, float64(5*time.Second))
	})

	t.Run("ProjectTimeoutIsUsedWithoutAVariantTimeout", func(t *testing.T) {
		conf := sourceCacheTestConfig()
		conf.Task.StartTime = start
		conf.Project = model.Project{ExecTimeoutSecs: 600}
		budget, known := sourceCacheSaveBudget(conf)
		require.True(t, known)
		assert.InDelta(t, expectedBudget(10*time.Minute), budget, float64(5*time.Second))
	})

	t.Run("DefaultTimeoutWithoutAnyConfiguredTimeout", func(t *testing.T) {
		conf := sourceCacheTestConfig()
		conf.Task.StartTime = start
		budget, known := sourceCacheSaveBudget(conf)
		require.True(t, known)
		assert.InDelta(t, expectedBudget(globals.DefaultExecTimeout), budget, float64(5*time.Second))
	})

	t.Run("UnknownWithoutAStartTime", func(t *testing.T) {
		conf := sourceCacheTestConfig()
		_, known := sourceCacheSaveBudget(conf)
		assert.False(t, known)
	})

	t.Run("UnknownWithEpochSentinelStartTime", func(t *testing.T) {
		// The agent fetches the task document before the task starts, so its
		// start time is the epoch sentinel rather than Go's zero time.
		conf := sourceCacheTestConfig()
		conf.Task.StartTime = utility.ZeroTime
		_, known := sourceCacheSaveBudget(conf)
		assert.False(t, known)
	})
}

func TestSourceCacheSaveBudgetIsOutOfBudgetPastTheDeadline(t *testing.T) {
	conf := sourceCacheTestConfig()
	// The task started 40 minutes ago with a 10 minute timeout, so the save
	// budget is long gone.
	conf.Task.StartTime = time.Now().Add(-40 * time.Minute)
	conf.Project = model.Project{ExecTimeoutSecs: 600}
	budget, known := sourceCacheSaveBudget(conf)
	require.True(t, known)
	assert.LessOrEqual(t, budget, sourceCacheSaveMinHeadroom)
}

func TestNewModuleSourceCacheSkips(t *testing.T) {
	const moduleSHA = "0123456789abcdef0123456789abcdef01234567"
	module := &model.Module{Name: "module1"}
	conf := sourceCacheTestConfig()
	c := &gitFetchProject{Directory: "src"}
	opts := cloneOpts{owner: "module-org", repo: "module-repo", dir: "module1", cloneDepth: 50}

	t.Run("NonLinuxAgentSkips", func(t *testing.T) {
		sc, reason := newModuleSourceCache(t.Context(), sourceCacheTestComm(), conf, c, module, nil, opts, moduleSHA, "windows")
		assert.Nil(t, sc)
		assert.Contains(t, reason, "Linux")
	})
	t.Run("NoBucketConfiguredSkips", func(t *testing.T) {
		noBucket := sourceCacheTestConfig()
		noBucket.SourceCacheBucket = evergreen.BucketConfig{}
		sc, reason := newModuleSourceCache(t.Context(), sourceCacheTestComm(), noBucket, c, module, nil, opts, moduleSHA, "linux")
		assert.Nil(t, sc)
		assert.Contains(t, reason, "no source cache bucket")
	})
	t.Run("PRCheckoutModuleSkips", func(t *testing.T) {
		prConf := sourceCacheTestConfig()
		prConf.GitHubParentPRCheckout = &patch.GitHubParentPRCheckout{
			PRNumber:  9001,
			HeadHash:  moduleSHA,
			ForModule: "module1",
		}
		sc, reason := newModuleSourceCache(t.Context(), sourceCacheTestComm(), prConf, c, module, &patch.ModulePatch{ModuleName: "module1"}, opts, moduleSHA, "linux")
		assert.Nil(t, sc)
		assert.Contains(t, reason, "PR head")
	})
	t.Run("BranchResolvedRevisionSkips", func(t *testing.T) {
		sc, reason := newModuleSourceCache(t.Context(), sourceCacheTestComm(), conf, c, module, nil, opts, "main", "linux")
		assert.Nil(t, sc)
		assert.Contains(t, reason, "commit SHA")
	})
}

func TestNewModuleSourceCacheRequestsTheModulePlan(t *testing.T) {
	const moduleSHA = "0123456789abcdef0123456789abcdef01234567"
	comm := sourceCacheTestComm()
	module := &model.Module{Name: "module1"}
	conf := sourceCacheTestConfig()
	c := &gitFetchProject{Directory: "src"}
	opts := cloneOpts{owner: "module-org", repo: "module-repo", dir: "module1", cloneDepth: 50}

	sc, reason := newModuleSourceCache(t.Context(), comm, conf, c, module, nil, opts, moduleSHA, "linux")
	require.NotNil(t, sc, reason)
	assert.Equal(t, 1, comm.SourceCacheCredentialsCount)
	assert.Equal(t, "module1", comm.SourceCacheCredentialsRequest.Module)
	assert.Equal(t, moduleSHA, comm.SourceCacheCredentialsRequest.Revision)
	assert.Equal(t, 50, comm.SourceCacheCredentialsRequest.CloneDepth)
	assert.Empty(t, comm.SourceCacheCredentialsRequest.Branch, "module clones carry no branch")

	// The per-module provider must reuse the initial response instead of requesting again.
	_, err := sc.creds.Retrieve(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, comm.SourceCacheCredentialsCount)

	// A module's paths are relative to the project directory, not the task working directory.
	assert.Equal(t, filepath.Join(conf.WorkDir, "src", "module1"), sc.projectDir())
}

// TestNewModuleSourceCacheProjectDirMatchesTheCloneDirectory asserts the save/restore directory is where the clone actually put the module.
func TestNewModuleSourceCacheProjectDirMatchesTheCloneDirectory(t *testing.T) {
	const moduleSHA = "0123456789abcdef0123456789abcdef01234567"
	module := &model.Module{Name: "module1"}
	c := &gitFetchProject{Directory: "src"}

	t.Run("AbsoluteModulePathEmbeddingTheWorkDir", func(t *testing.T) {
		conf := sourceCacheTestConfig()
		// The fixture's "/data/mci" workdir is not an absolute path on Windows (no
		// volume letter), so embed one that is absolute on the platform running the test.
		conf.WorkDir = t.TempDir()
		// The module prefix expands ${workdir}, so the expanded path embeds the task working directory.
		conf.ModulePaths = map[string]string{"module1": filepath.Join(conf.WorkDir, "src")}
		opts := cloneOpts{owner: "module-org", repo: "module-repo", dir: filepath.ToSlash(filepath.Join(conf.ModulePaths[module.Name], module.Name))}

		sc, reason := newModuleSourceCache(t.Context(), sourceCacheTestComm(), conf, c, module, nil, opts, moduleSHA, "linux")
		require.NotNil(t, sc, reason)

		// The clone's shell resolves its target against the Jasper working directory, where an absolute target wins.
		require.True(t, filepath.IsAbs(opts.dir))
		assert.Equal(t, opts.dir, sc.projectDir())
	})
	t.Run("RelativeModulePathJoinsTheProjectDirectory", func(t *testing.T) {
		conf := sourceCacheTestConfig()
		conf.ModulePaths = map[string]string{"module1": "hello"}
		opts := cloneOpts{owner: "module-org", repo: "module-repo", dir: filepath.ToSlash(filepath.Join(conf.ModulePaths[module.Name], module.Name))}

		sc, reason := newModuleSourceCache(t.Context(), sourceCacheTestComm(), conf, c, module, nil, opts, moduleSHA, "linux")
		require.NotNil(t, sc, reason)
		assert.Equal(t, filepath.Join(conf.WorkDir, "src", "hello", "module1"), sc.projectDir())
	})
}

func TestBuildModulePostRestoreCommand(t *testing.T) {
	c := &gitFetchProject{Directory: "src"}
	opts := cloneOpts{owner: "module-org", repo: "module-repo", dir: "module1", token: projectGitHubToken}
	joined := strings.Join(c.buildPostRestoreCommand(nil, "module1", opts, "abc123", false), "\n")
	assert.Contains(t, joined, "cd 'module1'")
	assert.Contains(t, joined, `test "$(git rev-parse HEAD)" = "abc123"`)
	assert.Contains(t, joined, "git remote set-url origin https://x-access-token:"+projectGitHubToken+"@github.com/module-org/module-repo.git")
}

func TestBuildModulePreSaveCommandScrubsHooksAndToken(t *testing.T) {
	c := &gitFetchProject{Directory: "src"}
	opts := cloneOpts{owner: "module-org", repo: "module-repo", dir: "module1", token: projectGitHubToken}
	joined := strings.Join(c.buildPreSaveCommand("module1", opts), "\n")
	assert.Contains(t, joined, "cd 'module1'")
	assert.Contains(t, joined, "rm -rf .git/hooks")
	assert.Contains(t, joined, "git remote set-url origin https://github.com/module-org/module-repo.git")
	assert.NotContains(t, joined, projectGitHubToken)
}

// TestModulePostRestoreCommandFailsOnWrongRevision runs the module scripts in the directory a real task runs them in.
func TestModulePostRestoreCommandFailsOnWrongRevision(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := t.Context()

	workDir := t.TempDir()
	projectDir := filepath.Join(workDir, "src")
	repoDir := filepath.Join(projectDir, "module1")
	require.NoError(t, os.MkdirAll(projectDir, 0755))
	for _, args := range [][]string{
		{"init", "--initial-branch=main", repoDir},
		{"-C", repoDir, "commit", "--allow-empty", "-m", "initial", "--author=t <t@t>"},
		{"-C", repoDir, "remote", "add", "origin", "https://github.com/module-org/module-repo.git"},
	} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		require.NoError(t, cmd.Run())
	}

	jpm, err := jasper.NewSynchronizedManager(false)
	require.NoError(t, err)
	c := &gitFetchProject{Directory: "src"}
	c.SetJasperManager(jpm)
	comm := client.NewMock("http://localhost.com")
	conf := sourceCacheTestConfig()
	conf.WorkDir = workDir
	logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	opts := cloneOpts{owner: "module-org", repo: "module-repo", dir: "module1"}
	moduleDir := filepath.Join(workDir, "src", "module1")

	assert.Error(t, c.runCommands(ctx, logger, conf, c.buildPostRestoreCommand(nil, moduleDir, opts, "0123456789abcdef0123456789abcdef01234567", false)))

	headBytes, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	assert.NoError(t, c.runCommands(ctx, logger, conf, c.buildPostRestoreCommand(nil, moduleDir, opts, strings.TrimSpace(string(headBytes)), false)))
}

func TestSourceCacheSkippedSymlinkTracking(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink preservation is not supported on Windows")
	}
	ctx := t.Context()

	comm := client.NewMock("http://localhost.com")
	conf := sourceCacheTestConfig()
	logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	workDir, _ := newRepoWithLocalOrigin(t)
	repoDir := filepath.Join(workDir, "src")

	// A tracked symlink pointing outside the repo exists in every clone (as a
	// dangling link), while an untracked one never does.
	require.NoError(t, os.Symlink("/usr/bin/python3", filepath.Join(repoDir, "untracked-link")))
	runGit := func(args ...string) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		require.NoError(t, cmd.Run())
	}
	require.NoError(t, os.Symlink("/usr/bin/python3", filepath.Join(repoDir, "tracked-link")))
	runGit("add", "tracked-link")
	runGit("commit", "--allow-empty", "-m", "add tracked symlink")

	t.Run("UntrackedSkipMatchesClone", func(t *testing.T) {
		require.NoError(t, checkSkippedSymlinks(ctx, logger, repoDir, []string{"untracked-link", "does-not-exist"}))
	})

	t.Run("TrackedSkipFallsBackToClone", func(t *testing.T) {
		err := checkSkippedSymlinks(ctx, logger, repoDir, []string{"untracked-link", "tracked-link"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "tracked-link")
	})

	t.Run("NoSkipsIsNoOp", func(t *testing.T) {
		require.NoError(t, checkSkippedSymlinks(ctx, logger, repoDir, nil))
	})
}
