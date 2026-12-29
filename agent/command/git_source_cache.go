package command

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/agent/internal"
	"github.com/evergreen-ci/evergreen/agent/internal/client"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/pail"
	"github.com/evergreen-ci/utility"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// sourceCacheRegion is the region the source cache bucket lives in.
const sourceCacheRegion = evergreen.DefaultEC2Region

const (
	// sourceCacheSaveMinHeadroom is the least remaining exec time budget a task
	// needs before it attempts a cache save. A save only benefits future tasks,
	// so a task without this much left keeps its clone and skips the save.
	sourceCacheSaveMinHeadroom = 30 * time.Second
	// sourceCacheSavePostSaveAllowance reserves exec budget for the post-save
	// command, which must run to put the task's origin URL back.
	sourceCacheSavePostSaveAllowance = 10 * time.Second
	// sourceCacheSaveCap bounds the save when the task's exec deadline cannot
	// be derived, so an upload still cannot run unbounded.
	sourceCacheSaveCap = 5 * time.Minute
	// sourceCacheTagRefreshTimeout bounds the post-restore tag refresh, whose
	// scoped fetch of a few tags runs in seconds on any repo.
	sourceCacheTagRefreshTimeout = 2 * time.Minute
)

// errSourceCacheSaveTimeout means the cache save was aborted by its time cap.
// The task keeps its own clone, so this is a skipped seed rather than a task
// failure and is recorded as a distinct span outcome.
var errSourceCacheSaveTimeout = errors.New("source cache save timed out")

// errSourceCacheClaimDenied means another producer holds the save claim; the task keeps its own clone, so this is a skipped save, and the span outcome is set where the denial is detected.
var errSourceCacheClaimDenied = errors.New("another task is already saving the source cache artifact")

var (
	sourceCacheOutcomeAttribute           = sourceCacheAttribute("outcome")
	sourceCacheReasonAttribute            = sourceCacheAttribute("reason")
	sourceCacheOwnerAttribute             = sourceCacheAttribute("owner")
	sourceCacheRepoAttribute              = sourceCacheAttribute("repo")
	sourceCacheRevisionAttribute          = sourceCacheAttribute("revision")
	sourceCacheRestoredRevisionAttribute  = sourceCacheAttribute("restored_revision")
	sourceCacheCloneDepthAttribute        = sourceCacheAttribute("clone_depth")
	sourceCacheRecurseSubmodulesAttribute = sourceCacheAttribute("recurse_submodules")
	sourceCacheArtifactBytesAttribute     = sourceCacheAttribute("artifact_bytes")
	sourceCacheSkippedSymlinksAttribute   = sourceCacheAttribute("skipped_symlinks")

	sourceCacheCloneDurationAttribute    = sourceCacheAttribute("clone_duration_ms")
	sourceCacheDownloadDurationAttribute = sourceCacheAttribute("download_duration_ms")
	sourceCacheExtractDurationAttribute  = sourceCacheAttribute("extract_duration_ms")
	sourceCacheArchiveDurationAttribute  = sourceCacheAttribute("archive_duration_ms")
	sourceCacheUploadDurationAttribute   = sourceCacheAttribute("upload_duration_ms")
	sourceCacheClaimDurationAttribute    = sourceCacheAttribute("claim_duration_ms")
	sourceCacheClaimErrorAttribute       = sourceCacheAttribute("claim_error")

	// sourceCacheClaimDeniedReason distinguishes a denied claim from losing the S3 create-only race at upload time.
	sourceCacheClaimDeniedReason = "claim_denied_save_in_progress"

	sourceCacheTagFetchDurationAttribute   = sourceCacheAttribute("tag_fetch_duration_ms")
	sourceCacheTagRefreshFailedAttribute   = sourceCacheAttribute("tag_refresh_failed")
	sourceCacheTagRefreshTimedOutAttribute = sourceCacheAttribute("tag_refresh_timed_out")
	sourceCacheTagTriggeredAttribute       = sourceCacheAttribute("tag_triggered")
	sourceCacheTagRefreshAttemptsAttribute = sourceCacheAttribute("tag_refresh_attempts")

	sourceCacheIslandDisconnectedAttribute = sourceCacheAttribute("pr_fetch_island_disconnected")
)

func sourceCacheAttribute(name string) string {
	return fmt.Sprintf("%s.source_cache.%s", gitGetProjectAttribute, name)
}

// Source cache outcomes reported on the command's span.
const (
	sourceCacheHit          = "hit"
	sourceCacheMissProduced = "miss_produced"
	sourceCacheMissLostRace = "miss_lost_race"
	sourceCacheSkipped      = "skipped"
	sourceCacheFallback     = "fallback"
	sourceCacheSaveTimedOut = "save_timeout"
	sourceCacheSaveSkipped  = "save_skipped"
)

// sourceCache round-trips a task's cloned project directory through S3 on behalf
// of git.get_project. It keys on (owner, repo, revision, clone shape) so every
// version built on a commit shares one artifact.
type sourceCache struct {
	cfg      evergreen.BucketConfig
	taskData client.TaskData
	workDir  string
	dir      string
	// dirRoot is the directory dir resolves against: empty for the task's own source, the project directory for modules.
	dirRoot           string
	owner, repo       string
	branch            string
	cloneDepth        int
	recurseSubmodules bool

	// creds is assumed once per task and shared by the restore and save buckets.
	creds aws.CredentialsProvider

	// restoreKeys are the artifacts the cache may be restored from, most specific
	// first, exactly as the app server granted them.
	restoreKeys []apimodels.SourceCacheRestoreKey

	// saveKey is the artifact this task uploads its own tree to.
	saveKey apimodels.SourceCacheRestoreKey

	// claimRequest is the clone shape the credentials were granted for.
	claimRequest apimodels.SourceCacheCredentialsRequest

	// corruptRemoteKey is set when restore extracts a corrupt artifact; save heals it.
	corruptRemoteKey string
}

// newSourceCache returns the source cache for this run, or a nil cache and the
// reason it is off, given the agent's GOOS. It never returns an error the
// command should fail on.
func newSourceCache(ctx context.Context, comm client.Communicator, conf *internal.TaskConfig, c *gitFetchProject, opts cloneOpts, goos string) (*sourceCache, string) {
	if goos != "linux" {
		// Producers and consumers must share a platform because the key holds
		// no platform component and working-tree materialization differs.
		return nil, "the source cache is only enabled on Linux agents"
	}
	if conf.SourceCacheBucket.Name == "" {
		return nil, "no source cache bucket is configured for this project"
	}
	if c.Filter != "" {
		// A restored partial clone keeps a promisor remote whose lazy fetches
		// would run later with an expired token. An empty filter makes a sparse
		// checkout a no-op (getCloneCommand blanks the paths), so the clone is a
		// full one the cache can serve.
		return nil, "the source cache is skipped for partial clones"
	}
	if conf.Task.Revision == "" {
		return nil, "the task has no revision to key the source cache on"
	}

	sc := &sourceCache{
		cfg:               conf.SourceCacheBucket,
		taskData:          conf.TaskData(),
		workDir:           conf.WorkDir,
		dir:               c.Directory,
		owner:             opts.owner,
		repo:              opts.repo,
		branch:            opts.branch,
		cloneDepth:        opts.cloneDepth,
		recurseSubmodules: opts.recurseSubmodules,
	}

	// The app server alone resolves the restore and save keys, so a drift here
	// cannot happen. The clone shape is the only input the server cannot derive.
	request := apimodels.SourceCacheCredentialsRequest{
		Branch:            opts.branch,
		CloneDepth:        opts.cloneDepth,
		RecurseSubmodules: opts.recurseSubmodules,
	}
	return sc.withCredentials(ctx, comm, request, "getting source cache credentials")
}

// withCredentials fetches the cache keys for request and returns the cache or
// why it is off; credErrPrefix keeps module skip reasons worded like the project's.
func (sc *sourceCache) withCredentials(ctx context.Context, comm client.Communicator, request apimodels.SourceCacheCredentialsRequest, credErrPrefix string) (*sourceCache, string) {
	creds, err := comm.SourceCacheCredentials(ctx, sc.taskData, request)
	if err != nil {
		return nil, fmt.Sprintf("%s: %s", credErrPrefix, err)
	}
	if creds == nil || len(creds.RestoreKeys) == 0 || creds.SaveKey.Key == "" {
		return nil, "the app server granted no source cache keys"
	}
	sc.restoreKeys = creds.RestoreKeys
	sc.saveKey = creds.SaveKey
	sc.claimRequest = request

	provider, err := newCachedSourceCacheCredentials(comm, sc.taskData, request, creds)
	if err != nil {
		return nil, fmt.Sprintf("parsing source cache credentials: %s", err)
	}
	sc.creds = provider
	return sc, ""
}

// newModuleSourceCache returns the source cache for one module, or a nil cache and the reason it is off.
func newModuleSourceCache(ctx context.Context, comm client.Communicator, conf *internal.TaskConfig, c *gitFetchProject, module *model.Module, modulePatch *patch.ModulePatch, opts cloneOpts, revision, goos string) (*sourceCache, string) {
	if goos != "linux" {
		// Producers and consumers must share a platform; the key holds no platform component.
		return nil, "the source cache is only enabled on Linux agents"
	}
	if conf.SourceCacheBucket.Name == "" {
		return nil, "no source cache bucket is configured for this project"
	}
	if moduleUsesGitHubParentPRCheckout(conf, modulePatch) {
		return nil, "the module checks out a PR head"
	}
	// Only a full lowercase SHA guarantees HEAD verification against the manifest revision.
	if !gitRevisionRegexp.MatchString(revision) {
		return nil, "the module resolved to a branch or HEAD rather than a commit SHA"
	}

	sc := &sourceCache{
		cfg:               conf.SourceCacheBucket,
		taskData:          conf.TaskData(),
		workDir:           conf.WorkDir,
		dirRoot:           filepath.ToSlash(GetWorkingDirectory(conf, c.Directory)),
		dir:               opts.dir,
		owner:             opts.owner,
		repo:              opts.repo,
		branch:            opts.branch,
		cloneDepth:        opts.cloneDepth,
		recurseSubmodules: opts.recurseSubmodules,
	}

	request := apimodels.SourceCacheCredentialsRequest{
		Module:            module.Name,
		Revision:          revision,
		CloneDepth:        opts.cloneDepth,
		RecurseSubmodules: opts.recurseSubmodules,
	}
	return sc.withCredentials(ctx, comm, request, "getting module source cache credentials")
}

// projectDir resolves dir against its anchor the way the clone's shell does; an absolute dir must win, not be joined under the anchor.
func (sc *sourceCache) projectDir() string {
	if sc.dirRoot != "" {
		return resolveWorkingDirectory(sc.dirRoot, sc.dir)
	}
	return resolveWorkingDirectory(sc.workDir, sc.dir)
}

func (sc *sourceCache) createBucket(ctx context.Context, comm client.Communicator, httpClient *http.Client, ifNotExists bool) (pail.Bucket, error) {
	opts := pail.S3Options{
		Region:      sourceCacheRegion,
		Name:        sc.cfg.Name,
		IfNotExists: ifNotExists,
	}
	if sc.creds == nil {
		var err error
		sc.creds, err = newCachedSourceCacheCredentials(comm, sc.taskData, apimodels.SourceCacheCredentialsRequest{}, nil)
		if err != nil {
			return nil, errors.Wrap(err, "creating source cache credentials")
		}
	}
	opts.Credentials = sc.creds
	bucket, err := pail.NewS3MultiPartBucketWithHTTPClient(ctx, httpClient, opts)
	if err != nil {
		return nil, errors.Wrap(err, "connecting to S3")
	}
	return bucket, errors.Wrap(bucket.Check(ctx), "checking bucket")
}

// restore downloads and extracts the cached source tree at remoteKey.
func (sc *sourceCache) restore(ctx context.Context, comm client.Communicator, logger client.LoggerProducer, remoteKey string) (bool, error) {
	httpClient := utility.GetHTTPClient()
	httpClient.Timeout = s3HTTPClientTimeout
	defer utility.PutHTTPClient(httpClient)

	bucket, err := sc.createBucket(ctx, comm, httpClient, false)
	if err != nil {
		return false, err
	}

	localPath, err := createTempCacheArchive(sc.workDir)
	if err != nil {
		return false, errors.Wrap(err, "creating local cache file")
	}
	defer func() {
		logger.Task().Error(ctx, errors.Wrapf(os.Remove(localPath), "removing local cache archive '%s'", localPath))
	}()

	start := time.Now()
	miss := false
	downloadDesc := fmt.Sprintf("download cache object '%s'", remoteKey)
	err = retryS3Op(ctx, logger.Task(), downloadDesc, func() (bool, error) {
		downloadErr := bucket.Download(ctx, remoteKey, localPath)
		if downloadErr == nil {
			return false, nil
		}
		switch classifyCacheDownloadErr(downloadErr) {
		case cacheDownloadMaybeMiss:
			logger.Task().Infof(ctx, "git source cache: no cached source is available for this lookup yet, so the source is being fetched from GitHub.")
			miss = true
			return false, nil
		case cacheDownloadMiss:
			miss = true
			return false, nil
		case cacheDownloadFatal:
			return false, downloadErr
		default:
			return true, downloadErr
		}
	})
	if err != nil {
		return false, errors.Wrapf(err, "downloading cache object '%s'", remoteKey)
	}
	if miss {
		return false, nil
	}
	setSourceCacheSpanDuration(ctx, sourceCacheDownloadDurationAttribute, time.Since(start))

	info, err := os.Stat(localPath)
	if err != nil {
		return false, errors.Wrapf(err, "stating downloaded source cache file '%s'", localPath)
	}
	if info.Size() == 0 {
		// A zero-byte object already occupies the key, so a create-only save
		// could never replace it. Mark it corrupt so save overwrites it instead.
		sc.corruptRemoteKey = remoteKey
		return false, nil
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int64(sourceCacheArtifactBytesAttribute, info.Size()))

	f, err := os.Open(localPath)
	if err != nil {
		return false, errors.Wrapf(err, "opening source cache archive '%s'", localPath)
	}
	defer f.Close()

	// The clone path starts by removing the project directory, so the restore
	// path does too rather than extracting over whatever is there.
	if err := os.RemoveAll(sc.projectDir()); err != nil {
		return false, errors.Wrapf(err, "removing project directory '%s'", sc.projectDir())
	}
	// The archive holds no entry for the project directory itself, so recreate
	// it with the mode the clone path leaves behind.
	if err := os.MkdirAll(sc.projectDir(), 0755); err != nil {
		return false, errors.Wrapf(err, "creating project directory '%s'", sc.projectDir())
	}

	start = time.Now()
	skipped, err := sc.extractArchive(ctx, f, remoteKey)
	if err != nil {
		return false, err
	}
	setSourceCacheSpanDuration(ctx, sourceCacheExtractDurationAttribute, time.Since(start))
	if err := checkSkippedSymlinks(ctx, logger, sc.projectDir(), skipped); err != nil {
		return false, err
	}
	return true, nil
}

// checkSkippedSymlinks fails when a skipped symlink is tracked, since only a
// fresh clone materializes it.
func checkSkippedSymlinks(ctx context.Context, logger client.LoggerProducer, dir string, skipped []string) error {
	if len(skipped) == 0 {
		return nil
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int(sourceCacheSkippedSymlinksAttribute, len(skipped)))
	logger.Task().Warningf(ctx, "The restored source skips symlink(s) whose targets cannot resolve in this tree: %s.", strings.Join(skipped, ", "))
	tracked, err := firstTrackedFile(ctx, dir, skipped)
	if err != nil {
		return errors.Wrap(err, "checking whether skipped symlinks are tracked")
	}
	if tracked != "" {
		return errors.Errorf("the cache archive skips tracked symlink '%s' because its target cannot be restored", tracked)
	}
	return nil
}

// extractArchive unpacks a downloaded artifact into the project directory,
// returning the archive-relative paths of symlinks skipped during extraction.
func (sc *sourceCache) extractArchive(ctx context.Context, r io.Reader, remoteKey string) ([]string, error) {
	skipped, err := extractTarball(ctx, r, sc.projectDir(), []string{}, true)
	if err != nil {
		sc.corruptRemoteKey = remoteKey
		return nil, errors.Wrap(err, "extracting source cache archive")
	}
	return skipped, nil
}

// firstTrackedFile returns the first of paths (relative to dir) that the git
// repository at dir tracks, or "" when none are tracked.
func firstTrackedFile(ctx context.Context, dir string, paths []string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "ls-files", "--"}, paths...)...).Output()
	if err != nil {
		return "", err
	}
	return strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0], nil
}

// healsCorruptArtifact reports whether save should overwrite a corrupt artifact.
func (sc *sourceCache) healsCorruptArtifact() bool {
	return sc.corruptRemoteKey != "" && sc.corruptRemoteKey == sc.saveKey.Key
}

// save archives and uploads the project directory.
func (sc *sourceCache) save(ctx context.Context, comm client.Communicator, logger client.LoggerProducer) (bool, error) {
	localPath, err := createTempCacheArchive(sc.workDir)
	if err != nil {
		return false, errors.Wrap(err, "creating local cache file")
	}
	defer func() {
		logger.Task().Error(ctx, errors.Wrapf(os.Remove(localPath), "removing local cache archive '%s'", localPath))
	}()

	start := time.Now()
	if err := makeCacheArchive(ctx, sc.projectDir(), []string{sc.projectDir()}, localPath, logger.Task(), true); err != nil {
		return false, errors.Wrap(err, "creating source cache archive")
	}
	setSourceCacheSpanDuration(ctx, sourceCacheArchiveDurationAttribute, time.Since(start))
	if info, err := os.Stat(localPath); err == nil {
		trace.SpanFromContext(ctx).SetAttributes(attribute.Int64(sourceCacheArtifactBytesAttribute, info.Size()))
	}

	httpClient := utility.GetHTTPClient()
	httpClient.Timeout = s3HTTPClientTimeout
	defer utility.PutHTTPClient(httpClient)

	heal := sc.healsCorruptArtifact()
	if heal {
		logger.Task().Warningf(ctx, "Overwriting the corrupt source cache artifact at '%s'.", sc.saveKey.Key)
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool(sourceCacheAttribute("healed_corrupt_artifact"), heal))

	bucket, err := sc.createBucket(ctx, comm, httpClient, !heal)
	if err != nil {
		return false, err
	}

	start = time.Now()
	alreadyExists := false
	uploadDesc := fmt.Sprintf("upload cache object '%s'", sc.saveKey.Key)
	err = retryS3Op(ctx, logger.Task(), uploadDesc, func() (bool, error) {
		uploadErr := bucket.Upload(ctx, sc.saveKey.Key, localPath)
		if uploadErr == nil {
			return false, nil
		}
		var apiErr smithy.APIError
		if errors.As(uploadErr, &apiErr) && apiErr.ErrorCode() == "PreconditionFailed" {
			alreadyExists = true
			return false, nil
		}
		if isS3ClientError(uploadErr) {
			return false, uploadErr
		}
		return true, uploadErr
	})
	if err != nil {
		return false, errors.Wrapf(err, "uploading cache object '%s'", sc.saveKey.Key)
	}
	setSourceCacheSpanDuration(ctx, sourceCacheUploadDurationAttribute, time.Since(start))
	return !alreadyExists, nil
}

func setSourceCacheSpanDuration(ctx context.Context, attr string, d time.Duration) {
	ms := float64(d) / float64(time.Millisecond)
	trace.SpanFromContext(ctx).SetAttributes(attribute.Float64(attr, ms))
}

// setSpanOutcome records the outcome of the source cache path, with the reason
// for the outcomes that have one.
func (sc *sourceCache) setSpanOutcome(ctx context.Context, outcome, reason string) {
	attrs := []attribute.KeyValue{
		attribute.String(sourceCacheOutcomeAttribute, outcome),
		attribute.String(sourceCacheOwnerAttribute, sc.owner),
		attribute.String(sourceCacheRepoAttribute, sc.repo),
		attribute.String(sourceCacheRevisionAttribute, sc.saveKey.Revision),
		attribute.Int(sourceCacheCloneDepthAttribute, sc.cloneDepth),
		attribute.Bool(sourceCacheRecurseSubmodulesAttribute, sc.recurseSubmodules),
	}
	if reason != "" {
		attrs = append(attrs, attribute.String(sourceCacheReasonAttribute, reason))
	}
	trace.SpanFromContext(ctx).SetAttributes(attrs...)
}

// setSpanSkipped records a skip and its reason for a run that never built a
// source cache, so disabled runs stay queryable alongside the rest.
func setSourceCacheSpanSkipped(ctx context.Context, reason string) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String(sourceCacheOutcomeAttribute, sourceCacheSkipped),
		attribute.String(sourceCacheReasonAttribute, reason),
	)
}
