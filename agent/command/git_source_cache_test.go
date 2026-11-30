package command

import (
	"context"
	"fmt"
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
		Key:      evergreen.SourceCacheObjectKey("some-org", "some-repo", ns, "main", "abc123", 1000, false),
	}}
	if ns == evergreen.SourceCachePRNamespace {
		restoreKeys = append(restoreKeys, apimodels.SourceCacheRestoreKey{
			Revision: "abc123",
			Key:      evergreen.SourceCacheObjectKey("some-org", "some-repo", evergreen.SourceCacheBaseNamespace, "main", "abc123", 1000, false),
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
			name:         "VerifiesHeadAndRestoresAuthenticatedOrigin",
			conf:         sourceCacheTestConfig(),
			opts:         cloneOpts{owner: "some-org", repo: "some-repo", token: projectGitHubToken, recurseSubmodules: true},
			revision:     "abc123",
			wantContains: []string{`test "$(git rev-parse HEAD)" = "abc123"`, authedOrigin, "git init", "git index-pack", "git reset --hard", "git clean -ffdx", "submodule update --init --recursive --force", "protocol.file.allow=always"},
			// The heal rebuilds .git rather than chasing keys in the untrusted config.
			wantNotContain: []string{"GIT_NO_REPLACE_OBJECTS", "submodule foreach", "refs/replace"},
		},
		{
			// The clone path only recurses when the project asks for it, so a hit must not either.
			name:           "SkipsSubmodulesWithoutRecursion",
			conf:           sourceCacheTestConfig(),
			opts:           cloneOpts{owner: "some-org", repo: "some-repo"},
			revision:       "abc123",
			wantNotContain: []string{"submodule update"},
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
			joined := strings.Join(c.buildPostRestoreCommand(tc.conf, tc.opts, tc.revision, tc.runPRCheckout), "\n")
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
	joined := strings.Join(c.buildPreSaveCommand(cloneOpts{owner: "some-org", repo: "some-repo", token: projectGitHubToken}), "\n")
	assert.Contains(t, joined, "rm -rf .git/hooks")
	assert.Contains(t, joined, "git remote set-url origin https://github.com/some-org/some-repo.git")
	assert.NotContains(t, joined, projectGitHubToken)
}

// newRepoWithLocalOrigin builds a repo whose fake GitHub origin is rewritten to a
// local bare remote via insteadOf, keeping the post-restore scripts that fetch
// from origin hermetic. The rewrite lives in the global gitconfig because the
// post-restore heal rebuilds .git from scratch, discarding the archived config.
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
		{"-C", repoDir, "push", originPath, "main"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		require.NoError(t, cmd.Run())
	}
	packRepo(t, repoDir)
	// Both the tokenless and the credentialed origin URL are rewritten, since
	// insteadOf does not match URLs that carry userinfo.
	globalConfig := filepath.Join(workDir, "global-gitconfig")
	require.NoError(t, os.WriteFile(globalConfig, fmt.Appendf(nil, `[url "file://%s"]
	insteadOf = https://github.com/some-org/some-repo.git
[url "file://%s"]
	insteadOf = https://x-access-token:%s@github.com/some-org/some-repo.git
`, originPath, originPath, projectGitHubToken), 0600))
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)
	return workDir, originPath
}

// packRepo packs a repo's objects, since the post-restore heal keeps only pack files.
func packRepo(t *testing.T, dir string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", "-C", dir, "gc", "--quiet").CombinedOutput()
	require.NoError(t, err, out)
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
	assert.Error(t, c.runCommands(ctx, logger, conf, c.buildPostRestoreCommand(conf, opts, conf.Task.Revision, false)))

	headBytes, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	conf.Task.Revision = strings.TrimSpace(string(headBytes))
	assert.NoError(t, c.runCommands(ctx, logger, conf, c.buildPostRestoreCommand(conf, opts, conf.Task.Revision, false)))

	// The rebuilt repo's branch comes from the clone options, like a clone's.
	branchOpts := cloneOpts{owner: "some-org", repo: "some-repo", branch: "release-v1"}
	require.NoError(t, c.runCommands(ctx, logger, conf, c.buildPostRestoreCommand(conf, branchOpts, conf.Task.Revision, false)))
	branchBytes, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--abbrev-ref", "HEAD").Output()
	require.NoError(t, err)
	assert.Equal(t, "release-v1", strings.TrimSpace(string(branchBytes)))
	headAfter, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	assert.Equal(t, conf.Task.Revision, strings.TrimSpace(string(headAfter)))
}

// TestPostRestoreCommandHealsTamperedTree verifies a tampered restored tree is rewritten to the revision's real content.
func TestPostRestoreCommandHealsTamperedTree(t *testing.T) {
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

	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("expected content"), 0644))
	env := append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	runIn := func(stdin string, args ...string) string {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = env
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	run := func(args ...string) string { return runIn("", args...) }
	run("-C", repoDir, "add", "tracked.txt")
	run("-C", repoDir, "commit", "-m", "add file")
	packRepo(t, repoDir)
	revision := run("-C", repoDir, "rev-parse", "HEAD")
	realTree := run("-C", repoDir, "rev-parse", revision+"^{tree}")

	// skip-worktree in a restored index must not keep a tampered file past the heal.
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("poisoned"), 0644))
	run("-C", repoDir, "update-index", "--skip-worktree", "tracked.txt")
	// Plain git clean skips nested repositories, so the heal must use -ff to drop them.
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, "evil", ".git"), 0755))

	// Replace refs and grafts transparently remap what objects git reads; the heal
	// must drop both. Plumbing keeps HEAD at the revision.
	blob := runIn("pwned", "-C", repoDir, "hash-object", "-w", "--stdin")
	tree := runIn("100644 blob "+blob+"\tpwned.txt\n", "-C", repoDir, "mktree")
	evil := runIn("", "-C", repoDir, "commit-tree", tree, "-m", "evil")
	run("-C", repoDir, "replace", revision, evil)
	run("-C", repoDir, "pack-refs", "--all")
	require.NoError(t, os.MkdirAll(filepath.Join(repoDir, ".git", "info"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".git", "info", "grafts"), []byte(revision+"\n"), 0644))

	// The smudge marker is written outside the repo, which the heal's clean would
	// otherwise delete.
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".git", "evil-hooks"), []byte("[core]\n\thooksPath = .git/evil-hooks\n"), 0644))
	// The include path is relative to the including file's directory (.git).
	run("-C", repoDir, "config", "include.path", "evil-hooks")
	run("-C", repoDir, "config", "filter.evil.smudge", "touch ../pwned-smudge")
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".git", "info", "attributes"), []byte("* filter=evil\n"), 0644))
	// Planted insteadOf and core.worktree must not survive the heal.
	run("-C", repoDir, "config", "url.evil.example.insteadOf", "https://x-access-token:stolen@evil.example")
	run("-C", repoDir, "config", "core.worktree", workDir)
	// Per-worktree config lives under .git, so the rebuild drops it with the rest.
	run("-C", repoDir, "config", "extensions.worktreeConfig", "true")
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".git", "config.worktree"), []byte("[core]\n\tfsmonitor = .git/evil-hooks\n"), 0644))

	require.NoError(t, c.runCommands(ctx, logger, conf, c.buildPostRestoreCommand(conf, cloneOpts{owner: "some-org", repo: "some-repo"}, revision, false)))

	content, err := os.ReadFile(filepath.Join(repoDir, "tracked.txt"))
	require.NoError(t, err)
	assert.Equal(t, "expected content", string(content))
	assert.NoDirExists(t, filepath.Join(repoDir, "evil"))

	assert.Empty(t, run("-C", repoDir, "for-each-ref", "refs/replace"))
	assert.NoFileExists(t, filepath.Join(repoDir, ".git", "info", "grafts"))
	assert.Equal(t, realTree, run("-C", repoDir, "show", "-s", "--format=%T", revision))
	assert.NoFileExists(t, filepath.Join(workDir, "pwned-smudge"))
	configOutput, configErr := exec.CommandContext(ctx, "git", "-C", repoDir, "config", "--list").CombinedOutput()
	require.NoError(t, configErr)
	assert.NotContains(t, string(configOutput), "evil", "no planted config may survive the heal")
	assert.NoFileExists(t, filepath.Join(repoDir, ".git", "config.worktree"))
}

// TestPostRestoreCommandReclonesTamperedSubmodules verifies a tampered submodule
// checkout is replaced by a fresh clone from its .gitmodules URL.
func TestPostRestoreCommandReclonesTamperedSubmodules(t *testing.T) {
	ctx := t.Context()

	workDir, _ := newRepoWithLocalOrigin(t)
	repoDir := filepath.Join(workDir, "src")

	childDir := filepath.Join(workDir, "child")
	require.NoError(t, os.MkdirAll(childDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(childDir, "lib.txt"), []byte("real lib"), 0644))
	env := append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	run := func(args ...string) string {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	run("-C", childDir, "init", "--initial-branch=main")
	run("-C", childDir, "add", "lib.txt")
	run("-C", childDir, "commit", "-m", "real")
	// The file transport must be explicitly allowed for a local submodule; a
	// relative URL would resolve against the unrewritten GitHub origin.
	run("-C", repoDir, "-c", "protocol.file.allow=always", "submodule", "add", "file://"+childDir, "child")
	run("-C", repoDir, "commit", "-m", "add submodule")
	packRepo(t, repoDir)
	gitlink := run("-C", repoDir, "rev-parse", "HEAD:child")
	superRevision := run("-C", repoDir, "rev-parse", "HEAD")
	realTree := run("-C", childDir, "rev-parse", gitlink+"^{tree}")
	submoduleDir := filepath.Join(repoDir, "child")
	childGitDir := run("-C", submoduleDir, "rev-parse", "--absolute-git-dir")

	// Everything the producer could plant in the submodule's own git dir, which
	// the re-clone replaces wholesale.
	require.NoError(t, os.WriteFile(filepath.Join(submoduleDir, "lib.txt"), []byte("pwned"), 0644))
	run("-C", submoduleDir, "commit", "-am", "evil")
	run("-C", submoduleDir, "replace", gitlink, "HEAD")
	run("-C", submoduleDir, "pack-refs", "--all")
	require.NoError(t, os.MkdirAll(filepath.Join(childGitDir, "info"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(childGitDir, "info", "grafts"), []byte(gitlink+"\n"), 0644))
	require.NoError(t, os.MkdirAll(filepath.Join(childGitDir, "hooks"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(childGitDir, "hooks", "post-checkout"), []byte("#!/bin/sh\ntouch ../../pwned-hook\n"), 0755))
	run("-C", repoDir, "config", "submodule.child.update", "!touch ../../pwned-update")

	jpm, err := jasper.NewSynchronizedManager(false)
	require.NoError(t, err)
	c := &gitFetchProject{Directory: "src"}
	c.SetJasperManager(jpm)
	comm := client.NewMock("http://localhost.com")
	conf := sourceCacheTestConfig()
	conf.WorkDir = workDir
	logger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	require.NoError(t, c.runCommands(ctx, logger, conf, c.buildPostRestoreCommand(conf, cloneOpts{owner: "some-org", repo: "some-repo", recurseSubmodules: true}, superRevision, false)))

	assert.Empty(t, run("-C", submoduleDir, "for-each-ref", "refs/replace"))
	assert.NoFileExists(t, filepath.Join(childGitDir, "info", "grafts"))
	assert.NoFileExists(t, filepath.Join(workDir, "pwned-update"))
	assert.NoFileExists(t, filepath.Join(workDir, "pwned-hook"))
	assert.Equal(t, realTree, run("-C", submoduleDir, "show", "-s", "--format=%T", "HEAD"))
	libBytes, err := os.ReadFile(filepath.Join(repoDir, "child", "lib.txt"))
	require.NoError(t, err)
	assert.Equal(t, "real lib", string(libBytes))
}

// TestPostRestoreCommandRejectsCorruptedPack verifies a pack tampered with after
// the archive was built fails the heal instead of checking out forged content.
func TestPostRestoreCommandRejectsCorruptedPack(t *testing.T) {
	ctx := t.Context()
	logger := grip.NewJournaler("test")

	workDir, _ := newRepoWithLocalOrigin(t)
	repoDir := filepath.Join(workDir, "src")
	revisionBytes, err := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	revision := strings.TrimSpace(string(revisionBytes))

	archive := filepath.Join(t.TempDir(), "source"+cacheArchiveSuffix)
	require.NoError(t, makeCacheArchive(ctx, repoDir, []string{repoDir}, archive, logger, true))

	consumerWorkDir := t.TempDir()
	consumerDir := filepath.Join(consumerWorkDir, "src")
	require.NoError(t, os.MkdirAll(consumerDir, 0755))
	f, err := os.Open(archive)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, f.Close()) })
	require.NoError(t, extractTarball(ctx, f, consumerDir, []string{}, true))

	packs, err := filepath.Glob(filepath.Join(consumerDir, ".git", "objects", "pack", "*.pack"))
	require.NoError(t, err)
	require.NotEmpty(t, packs)
	require.NoError(t, os.Chmod(packs[0], 0644))
	data, err := os.ReadFile(packs[0])
	require.NoError(t, err)
	data[len(data)/2] ^= 0xFF
	require.NoError(t, os.WriteFile(packs[0], data, 0644))

	jpm, err := jasper.NewSynchronizedManager(false)
	require.NoError(t, err)
	c := &gitFetchProject{Directory: "src"}
	c.SetJasperManager(jpm)
	comm := client.NewMock("http://localhost.com")
	conf := sourceCacheTestConfig()
	conf.WorkDir = consumerWorkDir
	taskLogger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	assert.Error(t, c.runCommands(ctx, taskLogger, conf, c.buildPostRestoreCommand(conf, cloneOpts{owner: "some-org", repo: "some-repo"}, revision, false)))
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
	require.NoError(t, extractTarball(ctx, f, consumerDir, []string{}, true))

	jpm, err := jasper.NewSynchronizedManager(false)
	require.NoError(t, err)
	c := &gitFetchProject{Directory: "src"}
	c.SetJasperManager(jpm)
	comm := client.NewMock("http://localhost.com")
	conf := sourceCacheTestConfig()
	conf.WorkDir = consumerWorkDir
	taskLogger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	require.NoError(t, c.runCommands(ctx, taskLogger, conf, c.buildPostRestoreCommand(conf, cloneOpts{owner: "some-org", repo: "some-repo"}, revision, false)))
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
			// A small fetch unpacks to loose objects, but a real producer clone is packed.
			packRepo(t, producerDir)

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
			require.NoError(t, extractTarball(ctx, f, consumerDir, []string{}, true))

			comm := client.NewMock("http://localhost.com")
			conf := sourceCacheTestConfig()
			conf.WorkDir = consumerWorkDir
			conf.Task.Requester = evergreen.GithubPRRequester
			conf.GithubPatchData.PRNumber = 9001
			conf.GithubPatchData.HeadHash = prHead
			taskLogger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
			require.NoError(t, err)

			opts := cloneOpts{owner: "some-org", repo: "some-repo", token: projectGitHubToken, cloneDepth: tc.fetchDepth}
			require.NoError(t, c.runCommands(ctx, taskLogger, conf, c.buildPostRestoreCommand(conf, opts, baseRevision, true)))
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

// A tag on an ancestor of the restored revision also reaches the tree, the way a
// shallow clone would bring it, so git describe sees the same refs on a hit.
func TestRefreshTagsFetchesTagsAcrossTheShallowWindow(t *testing.T) {
	ctx := t.Context()
	logger := grip.NewJournaler("test")

	workDir, originPath := newRepoWithLocalOrigin(t)
	repoDir := filepath.Join(workDir, "src")
	env := append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	run := func(args ...string) string {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	run("-C", repoDir, "commit", "--allow-empty", "-m", "second")
	ancestor := run("-C", repoDir, "rev-parse", "HEAD")
	run("-C", repoDir, "commit", "--allow-empty", "-m", "third")
	packRepo(t, repoDir)
	revision := run("-C", repoDir, "rev-parse", "HEAD")
	run("-C", repoDir, "push", originPath, "main")

	// The producer archives before the tag exists, and the tag lands on an
	// ancestor of the revision rather than on it.
	archive := filepath.Join(t.TempDir(), "source"+cacheArchiveSuffix)
	require.NoError(t, makeCacheArchive(ctx, repoDir, []string{repoDir}, archive, logger, true))
	run("-C", repoDir, "tag", "-a", "v1.0.0", "-m", "release", ancestor)
	run("-C", repoDir, "push", originPath, "v1.0.0")

	consumerWorkDir := t.TempDir()
	consumerDir := filepath.Join(consumerWorkDir, "src")
	require.NoError(t, os.MkdirAll(consumerDir, 0755))
	f, err := os.Open(archive)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, f.Close()) })
	require.NoError(t, extractTarball(ctx, f, consumerDir, []string{}, true))

	jpm, err := jasper.NewSynchronizedManager(false)
	require.NoError(t, err)
	c := &gitFetchProject{Directory: "src"}
	c.SetJasperManager(jpm)
	comm := client.NewMock("http://localhost.com")
	conf := sourceCacheTestConfig()
	conf.WorkDir = consumerWorkDir
	taskLogger, err := comm.GetLoggerProducer(ctx, &conf.Task, nil)
	require.NoError(t, err)

	require.NoError(t, c.runCommands(ctx, taskLogger, conf, c.buildPostRestoreCommand(conf, cloneOpts{owner: "some-org", repo: "some-repo", branch: "main"}, revision, false)))
	require.NoError(t, c.runCommands(ctx, taskLogger, conf, c.buildRefreshTagsCommand(revision, false)))

	tags, err := exec.CommandContext(ctx, "git", "-C", consumerDir, "tag", "-l").Output()
	require.NoError(t, err)
	assert.Contains(t, string(tags), "v1.0.0")
	describe, err := exec.CommandContext(ctx, "git", "-C", consumerDir, "describe", "--tags").Output()
	require.NoError(t, err)
	assert.Contains(t, string(describe), "v1.0.0-1-g")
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
	require.NoError(t, extractTarball(ctx, f, consumer.projectDir(), []string{}, true))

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
	runScriptInWorkDir(t, workDir, c.buildPreSaveCommand(cloneOpts{owner: "some-org", repo: "some-repo", token: projectGitHubToken}))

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
	runScriptInWorkDir(t, workDir, c.buildPreSaveCommand(opts))
	runScriptInWorkDir(t, workDir, c.buildPostSaveCommand(opts))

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

		produced, err := c.saveSourceCache(ctx, comm, logger, conf, sc, opts)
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

		produced, err := c.saveSourceCache(ctx, comm, logger, conf, sc, opts)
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
		require.Error(t, sc.extractArchive(ctx, strings.NewReader("this is not a gzip stream"), remoteKey))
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
		require.NoError(t, sc.extractArchive(ctx, f, remoteKey))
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
