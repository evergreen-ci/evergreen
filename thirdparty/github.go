package thirdparty

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model/cache"
	"github.com/evergreen-ci/evergreen/model/githubapp"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/utility"
	"github.com/evergreen-ci/utility/ttlcache"
	"github.com/gonzojive/httpcache"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/anser/bsonutil"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/level"
	"github.com/mongodb/grip/message"
	"github.com/mongodb/grip/sometimes"
	"github.com/pkg/errors"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	githubAccessURL  = "https://github.com/login/oauth/access_token"
	githubGraphQLURL = "https://api.github.com/graphql"

	Github502Error   = "502 Server Error"
	commitObjectType = "commit"
	tagObjectType    = "tag"

	GithubInvestigation        = "Github API Limit Investigation"
	PRDiffTooLargeErrorMessage = "the diff exceeded the maximum"
	GithubStatusDefaultContext = "evergreen"
	// GithubStatusDownstreamContextPrefix prefixes the status contexts of child
	// patches.
	GithubStatusDownstreamContextPrefix = GithubStatusDefaultContext + "/downstream/"
)

const (
	githubEndpointAttribute    = "evergreen.github.endpoint"
	githubAppIDAttribute       = "evergreen.github.app_id"
	githubOwnerAttribute       = "evergreen.github.owner"
	githubRepoAttribute        = "evergreen.github.repo"
	githubRefAttribute         = "evergreen.github.ref"
	githubPathAttribute        = "evergreen.github.path"
	githubRetriesAttribute     = "evergreen.github.retries"
	githubCachedAttribute      = "evergreen.github.cached"
	githubLocalCachedAttribute = "evergreen.github.local_cached"
	githubAuthMethodAttribute  = "evergreen.github.auth_method"

	githubRateLimitLimitAttribute     = "evergreen.github.rate_limit.limit"
	githubRateLimitRemainingAttribute = "evergreen.github.rate_limit.remaining"
	githubRateLimitUsedAttribute      = "evergreen.github.rate_limit.used"
	githubRateLimitResetAttribute     = "evergreen.github.rate_limit.reset"
	githubRateLimitResourceAttribute  = "evergreen.github.rate_limit.resource"
	githubRequestIDAttribute          = "evergreen.github.request_id"

	// GitHub user IDs of GitHub-owned bots that are trusted to trigger CI.
	GitHubDependabotUserID = 49699333
	GitHubActionsUserID    = 41898282
)

var githubWritePermissions = []string{
	GithubPermissionAdmin,
	GithubPermissionWrite,
}

// AllGithubPermissions is an ascending slice of GitHub
// permissions where the first element is the lowest
// permission and the last element is the highest.
var allGitHubPermissions = []string{
	GithubPermissionRead,
	GithubPermissionWrite,
	GithubPermissionAdmin,
}

const (
	githubCheckRunSuccess        = "success"
	githubCheckRunFailure        = "failure"
	githubCheckRunSkipped        = "skipped"
	githubCheckRunTimedOut       = "timed_out"
	githubCheckRunActionRequired = "action_required"
	githubCheckRunCompleted      = "completed"

	GithubPermissionRead  = "read"
	GithubPermissionWrite = "write"
	GithubPermissionAdmin = "admin"
)

var (
	githubTransport http.RoundTripper

	cacheTransportMutex sync.RWMutex
	cacheTransport      *httpcache.Transport
)

type cacheControlTransport struct {
	base http.RoundTripper
}

// RoundTrip sets the [max-age] Cache-Control directive before passing the request off
// to the base transport.
//
// [max-age]: https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/Cache-Control#max-age_2
func (t *cacheControlTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Header.Set("Cache-Control", "max-age=0")
	return t.base.RoundTrip(req)
}

func init() {
	// Base transport sends a request over the wire.
	baseTransport := utility.DefaultTransport()

	// Wrap in a transport that creates a new span for each request that goes over the wire.
	otelTransport := otelhttp.NewTransport(baseTransport)

	// Wrap in a transport that caches responses to reduce the number of calls that count against our rate limit.
	cacheTransport = &httpcache.Transport{
		MarkCachedResponses: true,
		Transport:           otelTransport,
	}

	// Wrap in a transport that overrides the cache-control header so we don't use Github's
	// max-age, which would have prevented us from asking if there's been a change if we requested recently.
	githubTransport = &cacheControlTransport{base: cacheTransport}
}

func initializeTransportCache() {
	cacheTransportMutex.RLock()
	if cacheTransport.ContextCache != nil || cacheTransport.Cache != nil {
		cacheTransportMutex.RUnlock()
		return
	}
	cacheTransportMutex.RUnlock()

	cacheTransportMutex.Lock()
	defer cacheTransportMutex.Unlock()

	// Make sure the cache wasn't initialized while we were waiting for the lock.
	if cacheTransport.ContextCache != nil || cacheTransport.Cache != nil {
		return
	}

	// If the Environment is not nil that means we're running in the application and we have a connection
	// to the database. Otherwise we're running in the agent and we should use an in-memory cache.
	// We could stop casing on this if we were to stop calling out to GitHub from the agent.
	if evergreen.GetEnvironment() != nil {
		cacheTransport.ContextCache = &cache.DBCache{}
	} else {
		cacheTransport.Cache = httpcache.NewMemoryCache()
	}
}

func respFromCache(resp *http.Response) bool {
	// github.com/gregjones/httpcache adds the [X-From-Cache] header when the request is
	// fulfilled from the cache.
	//
	// [X-From-Cache]: https://pkg.go.dev/github.com/gregjones/httpcache#pkg-constants
	return resp.Header.Get(httpcache.XFromCache) != ""
}

// GithubPatch stores patch data for patches create from GitHub pull requests
type GithubPatch struct {
	PRNumber      int    `bson:"pr_number"`
	BaseOwner     string `bson:"base_owner"`
	BaseRepo      string `bson:"base_repo"`
	BaseBranch    string `bson:"base_branch"`
	HeadOwner     string `bson:"head_owner"`
	HeadRepo      string `bson:"head_repo"`
	HeadBranch    string `bson:"head_branch"`
	HeadHash      string `bson:"head_hash"`
	BaseHash      string `bson:"base_hash"`
	Author        string `bson:"author"`
	AuthorUID     int    `bson:"author_uid"`
	CommitTitle   string `bson:"commit_title"`
	CommitMessage string `bson:"commit_message"`
	MergeBase     string `bson:"merge_base"`
	// the patchId to copy the definitions for for the next patch the pr creates
	RepeatPatchIdNextPatch string   `bson:"repeat_patch_id_next_patch"`
	Labels                 []string `bson:"labels,omitempty"`
	// RequiredStatusContexts are the Evergreen status contexts the base branch
	// requires, always including the default context. It's empty if they
	// weren't looked up, in which case every variant status is sent.
	RequiredStatusContexts []string `bson:"required_status_contexts,omitempty"`
	// TrunkMergeQueuePR is whether this is a Trunk merge queue PR in a project
	// that has Trunk turned on. It's set when the patch is created.
	TrunkMergeQueuePR bool `bson:"trunk_merge_queue_pr,omitempty"`
}

// IsPR returns whether this holds a GitHub PR's data. Use it, rather than the
// requester, to decide whether a patch checks out a PR head or sends statuses
// to a PR.
func (p GithubPatch) IsPR() bool {
	return p.HeadOwner != ""
}

// RequiredVariants returns the build variants whose statuses the base branch
// requires, and whether the required statuses were recorded at all.
func (p GithubPatch) RequiredVariants() ([]string, bool) {
	if len(p.RequiredStatusContexts) == 0 {
		return nil, false
	}
	var variants []string
	for _, statusContext := range p.RequiredStatusContexts {
		if strings.HasPrefix(statusContext, GithubStatusDownstreamContextPrefix) {
			continue
		}
		if variant, ok := strings.CutPrefix(statusContext, GithubStatusDefaultContext+"/"); ok {
			variants = append(variants, variant)
		}
	}
	return variants, true
}

// ShouldSendVariantStatus returns whether a status should be sent to the PR
// for the given build variant.
func (p GithubPatch) ShouldSendVariantStatus(variant string) bool {
	variants, recorded := p.RequiredVariants()
	return !recorded || slices.Contains(variants, variant)
}

const (
	// TrunkGitHubAppLogin is the GitHub login of the Trunk merge queue's
	// GitHub App.
	TrunkGitHubAppLogin = "trunk-io[bot]"
	// TrunkMergeQueueTestBranchPrefix is the head branch prefix of Trunk merge
	// queue PRs.
	TrunkMergeQueueTestBranchPrefix = "trunk-merge/"
)

// GithubMergeGroup stores patch data for patches created from GitHub merge groups
type GithubMergeGroup struct {
	Org        string `bson:"org"`
	Repo       string `bson:"repo"`
	BaseBranch string `bson:"base_branch"` // BaseBranch is what GitHub merges to
	HeadBranch string `bson:"head_branch"` // HeadBranch is the merge group's gh-readonly-queue branch

	// HeadSHA is the SHA of the commit at the head of the merge group. For each
	// PR in the merge group, GitHub merges the commits from that PR together,
	// so there are as many commits as there are PRs in the merge group. This is
	// only the SHA of the first commit in the merge group.
	HeadSHA string `bson:"head_sha"`
	// BaseSHA is the merge base commit SHA for the merge group (GitHub's base_sha).
	// It identifies which point on the base branch this merge group was built from,
	// which helps distinguish merge groups that contain different sets of PRs.
	BaseSHA string `bson:"base_sha,omitempty"`
	// HeadCommit is the title of the commit at the head of the merge group. For
	// each PR in the merge group, GitHub merges the commits from that PR
	// together, so there are as many commits as there are PRs in the merge
	// group. This is only the title of the first commit in the merge group.
	HeadCommit string `bson:"head_commit"`
	// HeadCommitDate is the timestamp of the head commit. GitHub creates the
	// merge group commit when adding a PR to the queue, so this approximates
	// when the PR entered the merge queue.
	HeadCommitDate time.Time `bson:"head_commit_date,omitempty"`

	// RemovedFromQueueAt is set when GitHub sends a "destroyed" MergeGroupEvent
	// or Evergreen finds the merge group missing from GitHub's merge queue,
	// indicating the patch is no longer in the merge queue. This is independent
	// of the patch's test status - a patch may still be running tests but has
	// already been removed from the queue.
	RemovedFromQueueAt time.Time `bson:"removed_from_queue_at,omitempty"`
	// RemovalReason indicates why the patch was removed from the queue.
	// Possible values: "merged" (successfully merged), "invalidated" (tests failed),
	// "dequeued" (manually removed by user), or "recovered" (Evergreen found the
	// merge group missing from GitHub's merge queue without a removal webhook).
	RemovalReason string `bson:"removal_reason,omitempty"`
	// MissingFromQueueAt is when Evergreen first found the merge group missing
	// from GitHub's merge queue. It's cleared if the merge group shows up again,
	// and the patch is only marked as removed once a later check still finds it missing.
	MissingFromQueueAt time.Time `bson:"missing_from_queue_at,omitempty"`

	// GitRefNotFound indicates that a git operation failed because the merge queue
	// ref was deleted. This can happen for any removal reason (invalidated, dequeued,
	// merged, or recovered) when GitHub deletes the ref before tasks complete.
	GitRefNotFound bool `bson:"git_ref_not_found,omitempty"`

	// InvalidatedByUpstream indicates this patch was removed from the queue because
	// an item ahead of it in the merge queue failed, not because its own tests failed.
	// This is set when GitHub's removal reason is "invalidated" AND one of the following
	// is true: no version was created yet, the version is still running, it was removed
	// before the finish time, the version succeeded or GitRefNotFound is set (to account
	// for races where the webhook arrives after we've tried to clone and failed because
	// the ref was already invalidated and deleted because the failure in this case is
	// not the task's fault).
	InvalidatedByUpstream bool `bson:"invalidated_by_upstream,omitempty"`
}

// IsMergeGroup returns whether this holds a GitHub merge group's data. Use it,
// rather than the requester, to decide whether a patch checks out a merge
// group.
func (g GithubMergeGroup) IsMergeGroup() bool {
	return g.HeadSHA != ""
}

const (
	// GitHub merge queue removal reasons
	MergeQueueReasonInvalidated = "invalidated" // Status checks failed
	MergeQueueReasonMerged      = "merged"      // Successfully merged
	// MergeQueueReasonRecovered marks a patch that Evergreen itself removed from the
	// merge queue because polling GitHub showed its merge group is no longer queued
	// and no removal webhook was ever received.
	MergeQueueReasonRecovered = "recovered"

	// Merge queue status values for metrics
	MergeQueueStatusSuccess = "success" // Successfully completed/merged
	MergeQueueStatusFailed  = "failed"  // Failed status checks
	MergeQueueStatusRemoved = "removed" // Other removal reasons
)

// GitHub pull request webhook actions.
const (
	GithubPRActionOpened         = "opened"
	GithubPRActionSynchronize    = "synchronize"
	GithubPRActionReopened       = "reopened"
	GithubPRActionAutoBaseChange = "automatic_base_change_succeeded"
	GithubPRActionClosed         = "closed"
	GithubPRActionLabeled        = "labeled"
	GithubPRActionUnlabeled      = "unlabeled"
)

// GithubPRPatchActions are the pull request webhook actions that create a PR
// patch.
var GithubPRPatchActions = []string{GithubPRActionOpened, GithubPRActionSynchronize, GithubPRActionReopened, GithubPRActionAutoBaseChange}

// GetMergeQueueStatusFromReason maps a GitHub merge queue removal reason to a status value for metrics.
func GetMergeQueueStatusFromReason(reason string) string {
	switch reason {
	case MergeQueueReasonInvalidated:
		return MergeQueueStatusFailed
	case MergeQueueReasonMerged:
		return MergeQueueStatusSuccess
	default:
		return MergeQueueStatusRemoved
	}
}

// extractPRNumberFromHeadRef extracts the PR number from a merge queue head ref.
func extractPRNumberFromHeadRef(headRef string) string {
	split := strings.Split(headRef, "/")
	if len(split) == 0 {
		return ""
	}
	lastElement := split[len(split)-1]

	if !strings.HasPrefix(lastElement, "pr-") {
		return ""
	}

	prPart := strings.TrimPrefix(lastElement, "pr-")
	parts := strings.Split(prPart, "-")
	if len(parts) == 0 {
		return ""
	}

	return parts[0]
}

// GetPullRequest fetches the GitHub PR associated with this merge group using
// the given GitHub app. If ghAppAuth is nil, it uses Evergreen's app.
func (g *GithubMergeGroup) GetPullRequest(ctx context.Context, ghAppAuth *githubapp.GithubAppAuth) (*github.PullRequest, error) {
	prNum, err := strconv.Atoi(extractPRNumberFromHeadRef(g.HeadBranch))
	if err != nil {
		return nil, errors.Wrapf(err, "parsing PR number from HeadBranch '%s'", g.HeadBranch)
	}
	return GetGithubPullRequest(ctx, g.Org, g.Repo, prNum, ghAppAuth)
}

// BuildGithubHeadPRURL constructs the GitHub PR URL for the HEAD PR from a merge queue head ref.
// For merge queue entries, this returns the HEAD PR URL, not all PRs in the merge group.
// Returns empty string if the PR number cannot be extracted from headRef.
func BuildGithubHeadPRURL(org, repo, headRef string) string {
	prNumber := extractPRNumberFromHeadRef(headRef)
	if prNumber == "" {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/%s/pull/%s", org, repo, prNumber)
}

// SendGithubStatusInput is the input to the SendPendingStatusToGithub function and contains
// all the information associated with a version necessary to send a status to GitHub.
type SendGithubStatusInput struct {
	VersionId string
	Owner     string
	Repo      string
	Ref       string
	Desc      string
	Caller    string
	Context   string
}

var (
	// BSON fields for GithubPatch
	GithubPatchPRNumberKey    = bsonutil.MustHaveTag(GithubPatch{}, "PRNumber")
	GithubPatchBaseOwnerKey   = bsonutil.MustHaveTag(GithubPatch{}, "BaseOwner")
	GithubPatchBaseRepoKey    = bsonutil.MustHaveTag(GithubPatch{}, "BaseRepo")
	RepeatPatchIdNextPatchKey = bsonutil.MustHaveTag(GithubPatch{}, "RepeatPatchIdNextPatch")
	GithubPatchLabelsKey      = bsonutil.MustHaveTag(GithubPatch{}, "Labels")
	GithubPatchHeadHashKey    = bsonutil.MustHaveTag(GithubPatch{}, "HeadHash")
)

type retryConfig struct {
	retry    bool
	retry404 bool
	// ignoreCodes are http status codes that the retry function should ignore
	// and not retry on.
	ignoreCodes []int
}

func (c *retryConfig) shouldIgnoreCode(statusCode int) bool {
	return slices.Contains(c.ignoreCodes, statusCode)
}

func githubShouldRetry(caller string, config retryConfig) utility.HTTPRetryFunction {
	return func(index int, req *http.Request, resp *http.Response, err error) bool {
		span := trace.SpanFromContext(req.Context())
		span.SetAttributes(attribute.Int(githubRetriesAttribute, index))
		if resp != nil {
			span.SetAttributes(githubResponseAttributes(resp.Header)...)
		}

		if !(config.retry || config.retry404) {
			return false
		}

		if index >= githubapp.GitHubMaxRetries {
			return false
		}

		url := req.URL.String()

		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				grip.Error(req.Context(), message.WrapError(err, message.Fields{
					"message":   "EOF error from github",
					"method":    req.Method,
					"url":       url,
					"retry_num": index,
				}))
				return true
			}
			temporary := utility.IsTemporaryError(err)
			grip.Error(req.Context(), message.WrapError(err, message.Fields{
				"message":   "failed trying to call github",
				"method":    req.Method,
				"url":       url,
				"temporary": temporary,
			}))
			grip.InfoWhen(req.Context(), temporary, message.Fields{
				"ticket":    GithubInvestigation,
				"message":   "error is temporary",
				"caller":    caller,
				"retry_num": index,
			})
			return temporary
		}

		if resp == nil {
			grip.Info(req.Context(), message.Fields{
				"ticket":    GithubInvestigation,
				"message":   "resp is nil in githubShouldRetry",
				"caller":    caller,
				"retry_num": index,
			})
			return true
		}

		if config.shouldIgnoreCode(resp.StatusCode) {
			return false
		}

		if resp.StatusCode >= http.StatusBadRequest {
			grip.Error(req.Context(), message.Fields{
				"message": "bad response code from github",
				"method":  req.Method,
				"url":     url,
				"outcome": resp.StatusCode,
			})
		}

		limit := parseGithubRateLimit(resp.Header)
		if limit.Remaining == 0 {
			return false
		}

		if resp.StatusCode == http.StatusBadGateway {
			grip.Info(req.Context(), message.Fields{
				"ticket":    GithubInvestigation,
				"message":   fmt.Sprintf("hit %d in githubShouldRetry", http.StatusBadGateway),
				"caller":    caller,
				"retry_num": index,
			})
			return true
		}

		if config.retry404 && resp.StatusCode == http.StatusNotFound {
			grip.Info(req.Context(), message.Fields{
				"ticket":    GithubInvestigation,
				"message":   fmt.Sprintf("hit %d in githubShouldRetry", http.StatusNotFound),
				"caller":    caller,
				"retry_num": index,
			})
			return true
		}

		return false
	}
}

// getGithubClient returns a client that provides the given token, retries requests,
// caches responses, and creates a span for each request.
// Couple this with a deferred call with Close() to clean up the client.
func getGithubClient(ctx context.Context, token, caller string, config retryConfig) *githubapp.GitHubClient {
	grip.Info(ctx, message.Fields{
		"ticket":  GithubInvestigation,
		"message": "called getGithubClient",
		"caller":  caller,
	})

	initializeTransportCache()

	httpClient := utility.GetHTTPClient()
	httpClient.Transport = githubTransport

	client := utility.SetupOauth2CustomHTTPRetryableClient(
		token,
		githubShouldRetry(caller, config),
		utility.RetryHTTPDelay(utility.RetryOptions{
			MaxAttempts: githubapp.GitHubMaxRetries,
			MinDelay:    githubapp.GitHubRetryMinDelay,
		}),
		httpClient,
	)

	githubClient := githubapp.GitHubClient{Client: github.NewClient(client)}
	return &githubClient
}

// defaultGitHubAPIRequestLifetime is the default amount of time that an
// installation token is valid for a single GitHub API request.
const defaultGitHubAPIRequestLifetime = 15 * time.Minute

// getInstallationToken creates an installation token using Github app auth.
// If creating a token fails it will return the legacyToken.
func getInstallationToken(ctx context.Context, owner, repo string, opts *github.InstallationTokenOptions) (string, error) {
	settings, err := evergreen.GetConfig(ctx)
	if err != nil {
		return "", errors.Wrap(err, "getting config")
	}

	return githubapp.CreateGitHubAppAuth(settings).CreateCachedInstallationToken(ctx, owner, repo, defaultGitHubAPIRequestLifetime, opts, false)
}

// getInstallationTokenForApp creates an installation token for the given
// GitHub app. If ghAppAuth is nil, it uses Evergreen's app.
func getInstallationTokenForApp(ctx context.Context, owner, repo string, ghAppAuth *githubapp.GithubAppAuth) (string, error) {
	if ghAppAuth == nil {
		return getInstallationToken(ctx, owner, repo, nil)
	}
	return ghAppAuth.CreateCachedInstallationToken(ctx, owner, repo, defaultGitHubAPIRequestLifetime, nil, false)
}

// RevokeInstallationToken revokes an installation token. Take care to make sure
// that the token being revoked is not cached - Evergreen sometimes caches
// tokens for reuse (e.g. for making GitHub API calls), and revoking a cached
// token could cause running GitHub operations to fail.
func RevokeInstallationToken(ctx context.Context, token string) error {
	caller := "RevokeInstallationToken"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
	))
	defer span.End()

	// Ignore unauthorized and not found responses since the token may have already been revoked or expired.
	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true, ignoreCodes: []int{http.StatusUnauthorized, http.StatusNotFound}})
	defer githubClient.Close()
	resp, err := githubClient.Apps.RevokeInstallationToken(ctx)
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Int("status", resp.StatusCode))
	}
	if err != nil {
		span.SetAttributes(attribute.String("err", err.Error()))
	}

	return err
}

func getInstallationTokenWithDefaultOwnerRepo(ctx context.Context, opts *github.InstallationTokenOptions) (string, error) {
	settings, err := evergreen.GetConfig(ctx)
	if err != nil {
		return "", errors.Wrap(err, "getting evergreen settings")
	}

	if settings.AuthConfig.Github == nil {
		settings = evergreen.GetEnvironment().Settings()
		grip.Info(ctx, "no Github settings in auth config, using cached settings")
	}

	return githubapp.CreateCachedInstallationTokenWithDefaultOwnerRepo(ctx, settings, defaultGitHubAPIRequestLifetime, opts)
}

// GetGithubCommits returns a page of commits from the given repo and the number
// of the next page. If ghAppAuth is given, it tries that app first and falls
// back to Evergreen's app if that app is unusable.
func GetGithubCommits(ctx context.Context, owner, repo string, opts *github.CommitsListOptions, ghAppAuth *githubapp.GithubAppAuth) ([]*github.RepositoryCommit, int, error) {
	caller := "GetGithubCommits"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
		attribute.String(githubRefAttribute, opts.SHA),
	))
	defer span.End()

	var commits []*github.RepositoryCommit
	var nextPage int
	err := runGitHubOp(ctx, owner, repo, caller, ghAppAuth, true, retryConfig{retry: true}, func(ctx context.Context, githubClient *githubapp.GitHubClient) error {
		var resp *github.Response
		var err error
		commits, resp, err = githubClient.Repositories.ListCommits(ctx, owner, repo, opts)
		if resp == nil {
			errMsg := fmt.Sprintf("nil response from query for commits in '%s/%s' ref %s : %v", owner, repo, opts.SHA, err)
			grip.Error(ctx, errMsg)
			return APIResponseError{errMsg}
		}
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
		if err != nil {
			return parseGithubErrorResponse(resp)
		}
		nextPage = resp.NextPage
		return nil
	})
	if err != nil {
		return nil, 0, err
	}

	return commits, nextPage, nil
}

func parseGithubErrorResponse(resp *github.Response) error {
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return ResponseReadError{err.Error()}
	}
	requestError := APIRequestError{StatusCode: resp.StatusCode}
	if err = json.Unmarshal(respBody, &requestError); err != nil {
		return APIRequestError{StatusCode: resp.StatusCode, Message: string(respBody)}
	}
	return requestError
}

// GetGitHubFileContent returns the contents of a file within a GitHub
// repository. If useGit is specified, it will attempt to retrieve the file
// using git first. If that fails, it will fall back to retrieving it from the
// GitHub API.
//
// Caller should prefer to call this instead of GetGithubFile because if the
// file can be retrieved with git, it reduces the amount of GitHub API calls.
func GetGitHubFileContent(ctx context.Context, owner, repo, ref, path, worktree string, ghAppAuth *githubapp.GithubAppAuth, useGit bool) ([]byte, error) {
	if useGit {
		// Fetching files with git can be slow/network dependent. Bound how long
		// it can run so it can fall back faster to the GitHub API when needed.
		gitCtx, cancel := context.WithTimeout(ctx, GitOperationTimeout)
		defer cancel()

		gitFile, err := GetGitHubFileFromGit(gitCtx, owner, repo, ref, path, worktree)
		if err == nil {
			return gitFile, nil
		}
		if IsFileNotFound(err) {
			// If the file doesn't exist, don't fall back to the GitHub API
			// since it'll have the same issue.
			return nil, err
		}

		grip.Warning(ctx, message.WrapError(err, message.Fields{
			"message":           "could not retrieve GitHub file using git, falling back to using GitHub API to retrieve it",
			"owner":             owner,
			"repo":              repo,
			"ref":               ref,
			"is_using_worktree": worktree != "",
			"path":              path,
		}))
	}

	ghFile, err := GetGithubFile(ctx, owner, repo, path, ref, ghAppAuth)
	if err != nil {
		return nil, err
	}
	ghFileContent, err := base64.StdEncoding.DecodeString(*ghFile.Content)
	if err != nil {
		return nil, errors.Wrap(err, "decoding GitHub file content")
	}

	return ghFileContent, nil
}

// GetGithubFile returns a struct that contains the contents of files within
// a repository as Base64 encoded content. Ref should be the commit hash or branch (defaults to master).
//
// Callers should generally prefer GetGitHubFileContent when possible because it
// reduces the number of GitHub API calls made.
func GetGithubFile(ctx context.Context, owner, repo, path, ref string, ghAppAuth *githubapp.GithubAppAuth) (*github.RepositoryContent, error) {
	if path == "" {
		return nil, errors.New("remote repository path cannot be empty")
	}
	caller := "GetGithubFile"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
		attribute.String(githubRefAttribute, ref),
		attribute.String(githubPathAttribute, path),
	))
	defer span.End()

	var outputFile *github.RepositoryContent
	if err := runGitHubOp(ctx, owner, repo, caller, ghAppAuth, true, retryConfig{retry: true}, func(ctx context.Context, githubClient *githubapp.GitHubClient) error {
		var opt *github.RepositoryContentGetOptions
		if len(ref) != 0 {
			opt = &github.RepositoryContentGetOptions{
				Ref: ref,
			}
		}

		file, _, resp, err := githubClient.Repositories.GetContents(ctx, owner, repo, path, opt)
		if resp != nil {
			defer resp.Body.Close()
			span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
			if resp.StatusCode == http.StatusNotFound {
				// GitHub also returns a 404 when the ref doesn't exist, which
				// is distinguishable only by the error message.
				var errResp *github.ErrorResponse
				if errors.As(err, &errResp) && strings.HasPrefix(errResp.Message, "No commit found for the ref") {
					return RevisionNotFoundError{owner: owner, repo: repo, revision: ref}
				}
				return FileNotFoundError{filepath: path}
			}
			if err != nil {
				return parseGithubErrorResponse(resp)
			}
		} else {
			errMsg := fmt.Sprintf("nil response from github for '%s/%s' for '%s': %v", owner, repo, path, err)
			grip.Error(ctx, errMsg)
			return APIResponseError{errMsg}
		}

		if file == nil || file.Content == nil {
			return APIRequestError{Message: "file is nil"}
		}

		outputFile = file

		return nil
	}); err != nil {
		return nil, err
	}

	return outputFile, nil
}

const externalAppUnusableTTL = time.Hour

// resourceNotAccessibleMessage is GitHub's documented error message when a
// GitHub App's installation lacks a permission that the endpoint needs.
// https://docs.github.com/en/rest/using-the-rest-api/troubleshooting-the-rest-api.
const resourceNotAccessibleMessage = "Resource not accessible by integration"

// externalAppMissingPermissionCache holds the operations on repos that a
// project's GitHub app was recently found to lack a permission for, so
// operations that can fall back skip the app instead of failing on it every
// call.
var externalAppMissingPermissionCache ttlcache.Cache[bool] = ttlcache.NewInMemory[bool]()

func externalAppMissingPermissionKey(ghAppAuth *githubapp.GithubAppAuth, owner, repo, caller string) string {
	return fmt.Sprintf("%d/%s/%s/%s", ghAppAuth.AppID, owner, repo, caller)
}

func isExternalAppUnusable(ctx context.Context, ghAppAuth *githubapp.GithubAppAuth, owner, repo, caller string) bool {
	if ghAppAuth.IsKnownNotInstalled(ctx, owner, repo) {
		return true
	}
	_, ok := externalAppMissingPermissionCache.Get(ctx, externalAppMissingPermissionKey(ghAppAuth, owner, repo, caller), 0)
	return ok
}

// rememberIfExternalAppUnusable caches the project's GitHub app as unusable if
// err shows the app isn't installed for the repo or lacks a permission for the
// operation. It returns the reason, or an empty string for any other error.
func rememberIfExternalAppUnusable(ctx context.Context, ghAppAuth *githubapp.GithubAppAuth, owner, repo, caller string, err error) string {
	if ghAppAuth.RememberIfNotInstalled(ctx, owner, repo, err) {
		return "not_installed"
	}
	if !isMissingPermissionError(err) {
		return ""
	}
	externalAppMissingPermissionCache.Put(ctx, externalAppMissingPermissionKey(ghAppAuth, owner, repo, caller), true, time.Now().Add(externalAppUnusableTTL))
	return "missing_permission"
}

// isMissingPermissionError returns whether err is GitHub rejecting a request
// because the app lacks a permission.
func isMissingPermissionError(err error) bool {
	var ghErr *github.ErrorResponse
	if errors.As(err, &ghErr) {
		return strings.Contains(ghErr.Message, resourceNotAccessibleMessage)
	}
	var apiErr APIRequestError
	if errors.As(err, &apiErr) {
		return strings.Contains(apiErr.Message, resourceNotAccessibleMessage)
	}
	return false
}

type externalAppTokenError struct {
	error
}

func (e externalAppTokenError) Unwrap() error {
	return e.error
}

// isExternalAppError returns whether err from a project's GitHub app may be a
// problem with the app itself, such as a missing installation or permission or
// a used up rate limit, so Evergreen's app may succeed. This includes 404s,
// since GitHub returns 404 for repos the app can't see, such as one removed
// from the app's selected repos.
func isExternalAppError(err error) bool {
	var tokenErr externalAppTokenError
	var rateLimitErr *github.RateLimitError
	var abuseRateLimitErr *github.AbuseRateLimitError
	if errors.As(err, &tokenErr) || errors.As(err, &rateLimitErr) || errors.As(err, &abuseRateLimitErr) {
		return true
	}

	var statusCode int
	var ghErr *github.ErrorResponse
	var apiErr APIRequestError
	if errors.As(err, &ghErr) && ghErr.Response != nil {
		statusCode = ghErr.Response.StatusCode
	} else if errors.As(err, &apiErr) {
		statusCode = apiErr.StatusCode
	}
	return statusCode == http.StatusUnauthorized ||
		statusCode == http.StatusForbidden ||
		statusCode == http.StatusNotFound ||
		statusCode == http.StatusTooManyRequests ||
		statusCode >= http.StatusInternalServerError
}

// runGitHubOp attempts to run the given GitHub operation using the external
// GitHub app if provided. If the external app fails, it falls back to the
// internal app when shouldFallback is true and the error is a problem with the
// external app, such as a missing installation or permission or a used up rate
// limit. Read-only operations made on a project's behalf should fall back.
// If shouldFallback is false, errors from the external app are returned
// directly without fallback.
func runGitHubOp(ctx context.Context, owner, repo, caller string, ghAppAuth *githubapp.GithubAppAuth, shouldFallback bool, config retryConfig, op func(ctx context.Context, ghClient *githubapp.GitHubClient) error) error {
	if ghAppAuth != nil && shouldFallback && isExternalAppUnusable(ctx, ghAppAuth, owner, repo, caller) {
		ghAppAuth = nil
	}
	if ghAppAuth != nil {
		err := runGitHubOpWithExternalGitHubApp(ctx, owner, repo, caller, ghAppAuth, config, op)
		if err == nil {
			return nil
		}
		if !shouldFallback {
			return errors.Wrap(err, "running GitHub operation with external GitHub app")
		}
		if !isExternalAppError(err) {
			return err
		}
		unusableReason := rememberIfExternalAppUnusable(ctx, ghAppAuth, owner, repo, caller, err)
		grip.Info(ctx, message.WrapError(err, message.Fields{
			"message":         "GitHub operation with project's GitHub app failed, falling back to Evergreen's app",
			"caller":          caller,
			"owner":           owner,
			"repo":            repo,
			"project_id":      ghAppAuth.Id,
			"app_id":          ghAppAuth.AppID,
			"unusable_reason": unusableReason,
		}))
	}

	// Fall back to using the internal app if no auth is given or if fallback is configured. This is
	// needed because the project's GitHub app may have insufficient permissions
	// to perform the operation, whereas the internal app has broad permissions.
	ctx, span := tracer.Start(ctx, "github-op-with-internal-app", trace.WithAttributes(
		attribute.String(githubAuthMethodAttribute, "internal_app"),
	))
	defer span.End()

	internalToken, err := getInstallationToken(ctx, owner, repo, nil)
	if err != nil {
		span.RecordError(err)
		return errors.Wrap(err, "getting installation token")
	}
	internalGHClient := getGithubClient(ctx, internalToken, caller, config)
	defer internalGHClient.Close()

	err = op(ctx, internalGHClient)
	return err
}

// runGitHubOpWithExternalGitHubApp runs the given operation using the external
// GitHub app. It never retries 401 auth errors, since a 401 indicates the app
// lacks the necessary credentials and retrying would be futile.
func runGitHubOpWithExternalGitHubApp(ctx context.Context, owner, repo, caller string, ghAppAuth *githubapp.GithubAppAuth, config retryConfig, op func(ctx context.Context, ghClient *githubapp.GitHubClient) error) error {
	token, err := ghAppAuth.CreateCachedInstallationToken(ctx, owner, repo, defaultGitHubAPIRequestLifetime, nil, false)
	if err != nil {
		return externalAppTokenError{errors.Wrapf(err, "getting installation token with external GitHub app '%d'", ghAppAuth.AppID)}
	}
	ctx, span := tracer.Start(ctx, "github-op-with-external-app", trace.WithAttributes(
		attribute.String(githubAuthMethodAttribute, "external_app"),
		attribute.String(githubAppIDAttribute, fmt.Sprint(ghAppAuth.AppID)),
	))
	defer span.End()

	config.ignoreCodes = append(slices.Clone(config.ignoreCodes), http.StatusUnauthorized)
	ghClient := getGithubClient(ctx, token, caller, config)
	defer ghClient.Close()

	return op(ctx, ghClient)
}

// SendPendingStatusToGithub sends a pending status to a Github PR patch
// associated with a given version.
func SendPendingStatusToGithub(ctx context.Context, input SendGithubStatusInput, urlBase string) error {
	ctx, span := tracer.Start(ctx, "send-pending-status-to-github")
	defer span.End()

	flags, err := evergreen.GetServiceFlags(ctx)
	if err != nil {
		return errors.Wrap(err, "retrieving admin settings")
	}
	if flags.GithubStatusAPIDisabled {
		grip.InfoWhen(ctx, sometimes.Percent(evergreen.DegradedLoggingPercent), message.Fields{
			"job":     input.Caller,
			"message": "GitHub status updates are disabled, not updating status",
		})
		return nil
	}
	env := evergreen.GetEnvironment()
	if urlBase == "" {
		uiConfig := evergreen.UIConfig{}
		if err = uiConfig.Get(ctx); err != nil {
			return errors.Wrap(err, "retrieving UI config")
		}
		urlBase := uiConfig.Url
		if urlBase == "" {
			return errors.New("url base doesn't exist")
		}
	}
	status := &message.GithubStatus{
		Owner:       input.Owner,
		Repo:        input.Repo,
		Ref:         input.Ref,
		URL:         fmt.Sprintf("%s/version/%s", urlBase, input.VersionId),
		Context:     input.Context,
		State:       message.GithubStatePending,
		Description: input.Desc,
	}

	sender, err := env.GetGitHubSender(input.Owner, input.Repo, githubapp.CreateGitHubAppAuth(env.Settings()).CreateGitHubSenderInstallationToken)
	if err != nil {
		return errors.Wrap(err, "getting github status sender")
	}

	c := message.MakeGithubStatusMessageWithRepo(*status)
	if !c.Loggable() {
		return errors.Errorf("status message is invalid: %+v", status)
	}

	if err = c.SetPriority(level.Notice); err != nil {
		return errors.Wrap(err, "setting priority")
	}

	sender.Send(ctx, c)
	grip.Info(ctx, message.Fields{
		"ticket":  GithubInvestigation,
		"message": "called github status send",
		"caller":  "github check subscriptions",
		"version": input.VersionId,
	})
	return nil
}

// GetGithubMergeBaseRevision compares baseRevision and currentCommitHash in a
// GitHub repo and returns the merge base commit's SHA. If ghAppAuth is given,
// it tries that app first and falls back to Evergreen's app if that app is
// unusable.
func GetGithubMergeBaseRevision(ctx context.Context, owner, repo, baseRevision, currentCommitHash string, ghAppAuth *githubapp.GithubAppAuth) (string, error) {
	caller := "GetGithubMergeBaseRevision"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()
	compare, err := getCommitComparison(ctx, owner, repo, baseRevision, currentCommitHash, caller, nil, ghAppAuth)
	if err != nil {
		return "", errors.Wrapf(err, "retrieving comparison between commit hashes '%s' and '%s'", baseRevision, currentCommitHash)
	}
	return *compare.MergeBaseCommit.SHA, nil
}

// GetCommitComparisonStatus returns how headRevision compares to baseRevision
// in a GitHub repo, which is one of "ahead", "behind", "identical", or
// "diverged". If ghAppAuth is given, it tries that app first and falls back to
// Evergreen's app if that app is unusable.
func GetCommitComparisonStatus(ctx context.Context, owner, repo, baseRevision, headRevision string, ghAppAuth *githubapp.GithubAppAuth) (string, error) {
	caller := "GetCommitComparisonStatus"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()
	// Only the status is needed. Every page includes it, even pages past the
	// last commit, but only the first page includes the changed files, so
	// request a later page to skip them.
	opts := &github.ListOptions{Page: 2, PerPage: 1}
	compare, err := getCommitComparison(ctx, owner, repo, baseRevision, headRevision, caller, opts, ghAppAuth)
	if err != nil {
		return "", errors.Wrapf(err, "comparing commits '%s' and '%s'", baseRevision, headRevision)
	}
	if compare.GetStatus() == "" {
		return "", errors.Errorf("GitHub compare response for commits '%s' and '%s' is missing status", baseRevision, headRevision)
	}
	return compare.GetStatus(), nil
}

// IsMergeBaseAllowed will return true if the input merge base is newer than the oldest allowed merge base
// configured in the project settings. If ghAppAuth is given, it tries that app first and falls back to
// Evergreen's app if that app is unusable.
func IsMergeBaseAllowed(ctx context.Context, owner, repo, oldestAllowedMergeBase, mergeBase string, ghAppAuth *githubapp.GithubAppAuth) (bool, error) {
	caller := "IsMergeBaseAllowed"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()
	compare, err := getCommitComparison(ctx, owner, repo, mergeBase, oldestAllowedMergeBase, caller, nil, ghAppAuth)
	if err != nil {
		return false, errors.Wrapf(err, "retrieving comparison between commit hashes '%s' and '%s'", oldestAllowedMergeBase, mergeBase)
	}
	status := compare.GetStatus()

	// Per the API docs: https://docs.github.com/en/rest/commits/commits?apiVersion=2022-11-28#compare-two-commits
	// Valid statuses are within the enum of "diverged", "ahead", "behind", "identical"
	// The input merge base is allowed if the oldest allowed merge base is at or behind it
	return status == "behind" || status == "identical", nil
}

func getCommitComparison(ctx context.Context, owner, repo, baseRevision, currentCommitHash, caller string, opts *github.ListOptions, ghAppAuth *githubapp.GithubAppAuth) (*github.CommitsComparison, error) {
	span := trace.SpanFromContext(ctx)

	var compare *github.CommitsComparison
	err := runGitHubOp(ctx, owner, repo, caller, ghAppAuth, true, retryConfig{retry: true}, func(ctx context.Context, githubClient *githubapp.GitHubClient) error {
		var resp *github.Response
		var err error
		compare, resp, err = githubClient.Repositories.CompareCommits(ctx,
			owner, repo, baseRevision, currentCommitHash, opts)
		if resp == nil {
			apiErr := errors.Errorf("nil response from merge base commit response for '%s/%s'@%s..%s: %v", owner, repo, baseRevision, currentCommitHash, err)
			grip.Error(ctx, message.WrapError(apiErr, message.Fields{
				"message":             "failed to compare commits to determine order of commits",
				"op":                  "getCommitComparison",
				"github_error":        fmt.Sprint(err),
				"repo":                repo,
				"base_revision":       baseRevision,
				"current_commit_hash": currentCommitHash,
			}))
			return APIResponseError{apiErr.Error()}
		}
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
		if err != nil {
			return parseGithubErrorResponse(resp)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if compare == nil || compare.MergeBaseCommit == nil || compare.MergeBaseCommit.SHA == nil {
		return nil, APIRequestError{Message: "missing data from GitHub compare response"}
	}
	return compare, nil
}

// ghCommitCache is a weak cache for GitHub commits. We can use a cache because
// the commit data doesn't change.
var ghCommitCache = ttlcache.WithOtel(ttlcache.NewWeakInMemory[github.RepositoryCommit](), "github-get-commit-event")

// GetCommitEvent fetches a commit from GitHub. If ghAppAuth is given, it tries
// that app first and falls back to Evergreen's app if that app is unusable.
func GetCommitEvent(ctx context.Context, owner, repo, githash string, ghAppAuth *githubapp.GithubAppAuth) (*github.RepositoryCommit, error) {
	return getCommitEvent(ctx, owner, repo, githash, ghAppAuth, true)
}

// GetCommitEventWithApp fetches a commit from GitHub using only the given
// GitHub app, for callers that must not use Evergreen's app.
func GetCommitEventWithApp(ctx context.Context, owner, repo, githash string, ghAppAuth *githubapp.GithubAppAuth) (*github.RepositoryCommit, error) {
	return getCommitEvent(ctx, owner, repo, githash, ghAppAuth, false)
}

func getCommitEvent(ctx context.Context, owner, repo, githash string, ghAppAuth *githubapp.GithubAppAuth, shouldFallback bool) (*github.RepositoryCommit, error) {
	caller := "GetCommitEvent"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
		attribute.String(githubRefAttribute, githash),
	))
	defer span.End()

	ghCommitKey := fmt.Sprintf("%s/%s/%s", owner, repo, githash)
	commit, found := ghCommitCache.Get(ctx, ghCommitKey, 0)
	span.SetAttributes(attribute.Bool(githubLocalCachedAttribute, found))
	if found && commit != nil {
		return commit, nil
	}

	grip.Info(ctx, message.Fields{
		"message": "requesting commit from github",
		"commit":  githash,
		"repo":    owner + "/" + repo,
	})

	err := runGitHubOp(ctx, owner, repo, caller, ghAppAuth, shouldFallback, retryConfig{retry: true}, func(ctx context.Context, githubClient *githubapp.GitHubClient) error {
		var resp *github.Response
		var err error
		commit, resp, err = githubClient.Repositories.GetCommit(ctx, owner, repo, githash, nil)
		if resp == nil {
			err = errors.Wrapf(err, "nil response from repo '%s/%s' for '%s'", owner, repo, githash)
			grip.Error(ctx, message.WrapError(errors.Cause(err), message.Fields{
				"commit":  githash,
				"repo":    owner + "/" + repo,
				"message": "problem querying repo",
			}))
			return APIResponseError{err.Error()}
		}
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
		if err != nil {
			return parseGithubErrorResponse(resp)
		}

		msg := message.Fields{
			"operation": "github api query",
			"size":      resp.ContentLength,
			"status":    resp.Status,
			"query":     githash,
			"repo":      owner + "/" + repo,
		}
		if commit != nil && commit.SHA != nil {
			msg["commit"] = *commit.SHA
		}
		grip.Debug(ctx, msg)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if commit == nil {
		return nil, errors.New("commit not found in github")
	}

	// We use 24 hours as the expiration time for the item in the cache
	// because the cache only holds weak pointers to the items in it.
	// This means that the items in the cache can be garbage collected
	// if there are no strong references to them.
	ghCommitCache.Put(ctx, ghCommitKey, commit, time.Now().Add(time.Hour*24))
	return commit, nil
}

// githubRequest performs the specified http request. If the oauth token field is empty it will not use oauth
func githubRequest(ctx context.Context, method string, url string, oauthToken string, data any) (*http.Response, error) {
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)

	// if there is data, add it to the body of the request
	if data != nil {
		jsonBytes, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(jsonBytes))
	}

	// check if there is an oauth token, if there is make sure it is a valid oauthtoken
	if len(oauthToken) > 0 {
		if !strings.HasPrefix(oauthToken, "token ") {
			return nil, errors.New("Invalid oauth token given")
		}
		req.Header.Add("Authorization", oauthToken)
	}

	req.Header.Add("Content-Type", "application/json")
	req.Header.Add("Accept", "application/json")
	client := utility.WithOTelTracing(utility.GetHTTPClient())
	defer utility.PutHTTPClient(client)

	return client.Do(req)
}

// tryGithubPost posts the data to the Github api endpoint with the url given
func tryGithubPost(ctx context.Context, url string, oauthToken string, data any) (resp *http.Response, err error) {
	err = utility.Retry(ctx, func() (bool, error) {
		grip.Info(ctx, message.Fields{
			"message": "Attempting GitHub API POST",
			"ticket":  GithubInvestigation,
			"url":     url,
		})
		resp, err = githubRequest(ctx, http.MethodPost, url, oauthToken, data)
		if err != nil {
			grip.Errorf(ctx, "failed trying to call github POST on %s: %+v", url, err)
			return true, err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			err = errors.Errorf("Calling github POST on %v failed: got 'unauthorized' response", url)
			defer resp.Body.Close()
			grip.Error(ctx, err)
			return false, err
		}
		if resp.StatusCode != http.StatusOK {
			defer resp.Body.Close()
			err = errors.Errorf("Calling github POST on %v got a bad response code: %v", url, resp.StatusCode)
		}

		return false, nil
	}, utility.RetryOptions{
		MaxAttempts: githubapp.GitHubMaxRetries,
		MinDelay:    githubapp.GitHubRetryMinDelay,
	})

	if err != nil {
		return nil, errors.WithStack(err)
	}

	return
}

func parseGithubRateLimit(h http.Header) github.Rate {
	var rate github.Rate
	if limit := h.Get("X-Ratelimit-Limit"); limit != "" {
		rate.Limit, _ = strconv.Atoi(limit)
	}
	if remaining := h.Get("X-Ratelimit-Remaining"); remaining != "" {
		rate.Remaining, _ = strconv.Atoi(remaining)
	}
	if reset := h.Get("X-RateLimit-Reset"); reset != "" {
		if v, _ := strconv.ParseInt(reset, 10, 64); v != 0 {
			rate.Reset = github.Timestamp{Time: time.Unix(v, 0)}
		}
	}

	return rate
}

func githubResponseAttributes(h http.Header) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if requestID := h.Get("X-GitHub-Request-Id"); requestID != "" {
		attrs = append(attrs, attribute.String(githubRequestIDAttribute, requestID))
	}
	if h.Get("X-Ratelimit-Limit") == "" {
		return attrs
	}

	rate := parseGithubRateLimit(h)
	attrs = append(attrs,
		attribute.Int(githubRateLimitLimitAttribute, rate.Limit),
		attribute.Int(githubRateLimitRemainingAttribute, rate.Remaining),
		attribute.String(githubRateLimitResourceAttribute, h.Get("X-Ratelimit-Resource")),
	)
	if used, err := strconv.Atoi(h.Get("X-Ratelimit-Used")); err == nil {
		attrs = append(attrs, attribute.Int(githubRateLimitUsedAttribute, used))
	}
	if !rate.Reset.IsZero() {
		attrs = append(attrs, attribute.String(githubRateLimitResetAttribute, rate.Reset.UTC().Format(time.RFC3339)))
	}
	return attrs
}

// GithubAuthenticate does a POST to github with the code that it received, the ClientId, ClientSecret
// And returns the response which contains the accessToken associated with the user.
func GithubAuthenticate(ctx context.Context, code, clientId, clientSecret string) (githubResponse *GithubAuthResponse, err error) {
	// Functionality not supported by go-github
	authParameters := GithubAuthParameters{
		ClientId:     clientId,
		ClientSecret: clientSecret,
		Code:         code,
	}
	resp, err := tryGithubPost(ctx, githubAccessURL, "", authParameters)
	if resp != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		return nil, errors.Wrap(err, "could not authenticate for token")
	}
	if resp == nil {
		return nil, errors.New("invalid github response")
	}
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, ResponseReadError{err.Error()}
	}

	if err = json.Unmarshal(respBody, &githubResponse); err != nil {
		return nil, APIUnmarshalError{string(respBody), err.Error()}
	}
	return
}

// GetTaggedCommitFromGithub gets the commit SHA for the given tag name.
func GetTaggedCommitFromGithub(ctx context.Context, owner, repo, tag string) (string, error) {
	caller := "GetTaggedCommitFromGithub"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
		attribute.String(githubRefAttribute, tag),
	))
	defer span.End()

	var err error
	token, err := getInstallationToken(ctx, owner, repo, nil)
	if err != nil {
		return "", errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()
	ref, resp, err := githubClient.Git.GetRef(ctx, owner, repo, tag)
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
		if err != nil {
			return "", parseGithubErrorResponse(resp)
		}
	}
	if err != nil {
		return "", errors.Wrapf(err, "getting tag for ref '%s'", ref)
	}

	var sha string
	tagSha := ref.GetObject().GetSHA()
	switch ref.GetObject().GetType() {
	case commitObjectType:
		// lightweight tags are pointers to the commit itself
		sha = tagSha
	case tagObjectType:
		annotatedTag, err := getObjectTag(ctx, owner, repo, tagSha)
		if err != nil {
			return "", errors.Wrapf(err, "getting tag '%s' with SHA '%s'", tag, tagSha)
		}
		sha = annotatedTag.GetObject().GetSHA()
	default:
		return "", errors.Errorf("unrecognized object type '%s'", ref.GetObject().GetType())
	}

	if tagSha == "" {
		return "", errors.New("empty SHA from GitHub")
	}

	return sha, nil
}

// MergeQueueRefExists checks if a GitHub ref exists. The ref should be "heads/branch-name"
// (e.g. "heads/gh-readonly-queue/main/pr-515-abc123").
// If token is non-empty, it will be used for authentication. Otherwise, an installation
// token is created from Evergreen config (requires server environment).
func MergeQueueRefExists(ctx context.Context, owner, repo, ref string, token string) (bool, error) {
	caller := "MergeQueueRefExists"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
		attribute.String(githubRefAttribute, ref),
	))
	defer span.End()

	var authToken string
	if token != "" {
		authToken = token
	} else {
		var err error
		authToken, err = getInstallationToken(ctx, owner, repo, nil)
		if err != nil {
			return false, errors.Wrap(err, "getting installation token")
		}
	}

	githubClient := getGithubClient(ctx, authToken, caller, retryConfig{retry: true})
	defer githubClient.Close()

	_, resp, err := githubClient.Git.GetRef(ctx, owner, repo, ref)
	if resp != nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return false, nil
		}
		if err != nil {
			return false, parseGithubErrorResponse(resp)
		}
	}
	if err != nil {
		return false, errors.Wrapf(err, "checking if ref '%s' exists", ref)
	}
	return true, nil
}

func getObjectTag(ctx context.Context, owner, repo, sha string) (*github.Tag, error) {
	caller := "getObjectTag"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
		attribute.String(githubRefAttribute, sha),
	))
	defer span.End()

	var err error
	token, err := getInstallationToken(ctx, owner, repo, nil)
	if err != nil {
		return nil, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()

	tag, resp, err := githubClient.Git.GetTag(ctx, owner, repo, sha)
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
		if err != nil {
			return nil, parseGithubErrorResponse(resp)
		}
	}
	if err != nil {
		return nil, errors.Wrapf(err, "getting tag with SHA '%s'", sha)
	}

	return tag, nil
}
func IsUserInGithubTeam(ctx context.Context, teams []string, org, user, owner, repo string) bool {
	inTeam, _ := userInTeam(ctx, teams, org, user, owner, repo)
	return inTeam
}

func userInTeam(ctx context.Context, teams []string, org, user, owner, repo string) (bool, error) {
	caller := "IsUserInGithubTeam"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
	))
	defer span.End()

	var err error
	token, err := getInstallationToken(ctx, owner, repo, nil)
	if err != nil {
		return false, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()

	grip.Info(ctx, message.Fields{
		"ticket":  GithubInvestigation,
		"message": "number of teams in IsUserInGithubTeam",
		"teams":   len(teams),
	})
	for _, team := range teams {
		membership, resp, err := githubClient.Teams.GetTeamMembershipBySlug(ctx, org, team, user)
		if resp != nil {
			defer resp.Body.Close()
			span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
			if err != nil {
				return false, parseGithubErrorResponse(resp)
			}
		}
		if err != nil {
			return false, errors.Wrapf(err, "getting membership for user '%s' in team '%s'", user, team)
		}
		if membership != nil && membership.GetState() == "active" {
			return true, nil
		}
	}
	return false, nil
}

// GetGithubTokenUser fetches a github user associated with an oauth token, and
// if requiredOrg is specified, checks that it belongs to that org.
// Returns user object, if it was a member of the specified org (or false if not specified),
// and error
func GetGithubTokenUser(ctx context.Context, token string, requiredOrg string) (*GithubLoginUser, bool, error) {
	caller := "GetGithubTokenUser"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
	))
	defer span.End()

	githubClient := getGithubClient(ctx, fmt.Sprintf("token %s", token), caller, retryConfig{retry: true})
	defer githubClient.Close()

	user, resp, err := githubClient.Users.Get(ctx, "")
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
		if err != nil {
			var respBody []byte
			respBody, err = io.ReadAll(resp.Body)
			if err != nil {
				return nil, false, ResponseReadError{err.Error()}
			}
			return nil, false, APIResponseError{string(respBody)}
		}
	} else {
		return nil, false, errors.WithStack(err)

	}

	var isMember bool
	if len(requiredOrg) > 0 {
		isMember, _, err = githubClient.Organizations.IsMember(ctx, requiredOrg, *user.Login)
		if err != nil {
			return nil, false, errors.Wrapf(err, "Could check if user was org member")
		}
	}

	if user.Login == nil || user.ID == nil || user.Company == nil ||
		user.Email == nil || user.OrganizationsURL == nil {
		return nil, false, errors.New("GitHub user is missing required data")
	}

	return &GithubLoginUser{
		Login:            *user.Login,
		Id:               int(*user.ID),
		Company:          *user.Company,
		EmailAddress:     *user.Email,
		OrganizationsURL: *user.OrganizationsURL,
	}, isMember, err
}

// CheckGithubAPILimit queries Github for all the API rate limits for the given
// app. If no app/owner/repo is specified, it queries the Evergreen internal
// app's rate limit.
func CheckGithubAPILimit(ctx context.Context, owner, repo string, ghAppAuth *githubapp.GithubAppAuth) (*github.RateLimits, error) {
	caller := "CheckGithubAPILimit"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
	))
	defer span.End()

	if ghAppAuth != nil && (owner == "" || repo == "") {
		return nil, errors.New("owner and repo must be specified when querying API limit with external GitHub app")
	}

	var token string
	var err error
	if ghAppAuth != nil {
		span.SetAttributes(
			attribute.String(githubAppIDAttribute, fmt.Sprint(ghAppAuth.AppID)),
			attribute.String(githubOwnerAttribute, owner),
			attribute.String(githubRepoAttribute, repo),
		)
		token, err = ghAppAuth.CreateCachedInstallationToken(ctx, owner, repo, defaultGitHubAPIRequestLifetime, nil, false)
		if err != nil {
			return nil, errors.Wrapf(err, "getting installation token with external GitHub app ID %d for owner/repo '%s/%s'", ghAppAuth.AppID, owner, repo)
		}
	} else {
		token, err = getInstallationTokenWithDefaultOwnerRepo(ctx, nil)
		if err != nil {
			return nil, errors.Wrap(err, "getting installation token")
		}
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()

	limits, resp, err := githubClient.RateLimit.Get(ctx)
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
	}
	if err != nil {
		return nil, err
	}
	if limits.Core == nil {
		return nil, errors.New("nil github limits")
	}

	return limits, nil
}

// CheckGithubResource queries Github for the number of API requests remaining
func CheckGithubResource(ctx context.Context) (int64, error) {
	limits, err := CheckGithubAPILimit(ctx, "", "", nil)
	if err != nil {
		return int64(0), errors.Wrap(err, "getting github rate limit")
	}
	if limits.Core.Remaining < 0 {
		return int64(0), nil
	}

	return int64(limits.Core.Remaining), nil
}

// GetGithubUser fetches the github user with the given login name
func GetGithubUser(ctx context.Context, loginName string) (*github.User, error) {
	caller := "GetGithubUser"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
	))
	defer span.End()

	token, err := getInstallationTokenWithDefaultOwnerRepo(ctx, nil)
	if err != nil {
		return nil, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()

	user, resp, err := githubClient.Users.Get(ctx, loginName)
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
	}
	if err != nil {
		return nil, err
	}

	if user == nil || user.ID == nil || user.Login == nil {
		return nil, errors.New("empty data received from github")
	}

	return user, nil
}

// GetGitHubUserByID fetches the GitHub user with the given immutable account ID.
func GetGitHubUserByID(ctx context.Context, userID int) (*github.User, error) {
	caller := "GetGitHubUserByID"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
	))
	defer span.End()

	if userID == 0 {
		return nil, errors.New("GitHub user ID cannot be zero")
	}

	token, err := getInstallationTokenWithDefaultOwnerRepo(ctx, nil)
	if err != nil {
		return nil, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()

	user, resp, err := githubClient.Users.GetByID(ctx, int64(userID))
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
	}
	if err != nil {
		return nil, err
	}
	if user == nil || user.ID == nil || user.Login == nil {
		return nil, errors.New("empty data received from GitHub")
	}
	if user.GetID() != int64(userID) {
		return nil, errors.Errorf("GitHub returned user ID '%d' for requested user ID '%d'", user.GetID(), userID)
	}

	return user, nil
}

// GithubUserInOrganization returns true if the given github user is in the
// given organization. The user with the attached token must have
// visibility into organization membership, including private members
func GithubUserInOrganization(ctx context.Context, requiredOrganization, username string) (bool, error) {
	caller := "GithubUserInOrganization"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
	))
	defer span.End()

	token, err := getInstallationTokenWithDefaultOwnerRepo(ctx, nil)
	if err != nil {
		return false, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()

	isMember, resp, err := githubClient.Organizations.IsMember(context.Background(), requiredOrganization, username)
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
	}
	return isMember, err
}

// AppAuthorizedForOrg returns true if the given GitHub account ID belongs to an app in the org's installation list
// with permission to write to pull requests. Returns an error if the app is installed but lacks permission.
func AppAuthorizedForOrg(ctx context.Context, requiredOrganization string, userID int) (bool, error) {
	caller := "AppAuthorizedForOrg"
	const botSuffix = "[bot]"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
	))
	defer span.End()

	if userID == 0 {
		return false, errors.New("GitHub user ID cannot be zero")
	}

	token, err := getInstallationTokenWithDefaultOwnerRepo(ctx, nil)
	if err != nil {
		return false, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()

	appUser, resp, err := githubClient.Users.GetByID(ctx, int64(userID))
	if resp != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		return false, errors.Wrapf(err, "resolving GitHub account ID '%d'", userID)
	}
	appSlug, err := githubAppSlugForUser(appUser, userID, botSuffix)
	if err != nil {
		return false, err
	}
	if appSlug == "" {
		return false, nil
	}
	// GitHub does not expose an endpoint that maps a bot account ID directly to its App ID.
	// The GitHub-owned bot login is only used to retrieve the App record; authorization
	// compares the immutable IDs returned by GitHub.
	app, resp, err := githubClient.Apps.Get(ctx, appSlug)
	if resp != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		return false, errors.Wrapf(err, "resolving GitHub app for account ID '%d'", userID)
	}
	if app == nil || app.ID == nil {
		return false, errors.Errorf("GitHub returned no app ID for account ID '%d'", userID)
	}
	appID := app.GetID()

	opts := &github.ListOptions{PerPage: 100}
	for {
		installations, resp, err := githubClient.Organizations.ListInstallations(ctx, requiredOrganization, opts)
		if err != nil {
			return false, err
		}
		if resp != nil {
			defer resp.Body.Close()
		}

		for _, installation := range installations.Installations {
			if installation.GetAppID() != appID {
				continue
			}

			prPermission := installation.GetPermissions().GetPullRequests()
			if slices.Contains(githubWritePermissions, prPermission) {
				return true, nil
			}
			return false, errors.Errorf("app ID '%d' is installed but has pull request permission '%s'", installation.GetAppID(), prPermission)
		}

		if resp != nil && resp.NextPage > 0 {
			opts.Page = resp.NextPage
		} else {
			break
		}
	}

	return false, nil
}

func githubAppSlugForUser(appUser *github.User, userID int, botSuffix string) (string, error) {
	if appUser == nil || appUser.ID == nil || appUser.Login == nil {
		return "", errors.Errorf("GitHub returned empty data for account ID '%d'", userID)
	}
	if appUser.GetID() != int64(userID) {
		return "", errors.Errorf("GitHub returned account ID '%d' for requested account ID '%d'", appUser.GetID(), userID)
	}
	if appUser.GetType() != "Bot" || !strings.HasSuffix(appUser.GetLogin(), botSuffix) {
		return "", nil
	}
	return strings.TrimSuffix(appUser.GetLogin(), botSuffix), nil
}

// GitHubUserHasWritePermission returns true if the given user has write permission for the repo.
// Returns an error if the user isn't found or the token isn't authed for this repo.
func GitHubUserHasWritePermission(ctx context.Context, owner, repo, username string) (bool, error) {
	return gitHubUserHasPermission(ctx, "userHasWritePermission", owner, repo, username, githubWritePermissions)
}

// GitHubUserHasReadPermission returns true if the given user can read the repo.
// Returns an error if the user isn't found or the token isn't authed for this repo.
func GitHubUserHasReadPermission(ctx context.Context, owner, repo, username string) (bool, error) {
	return gitHubUserHasPermission(ctx, "userHasReadPermission", owner, repo, username, allGitHubPermissions)
}

func gitHubUserHasPermission(ctx context.Context, caller, owner, repo, username string, permissions []string) (bool, error) {
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()

	token, err := getInstallationToken(ctx, owner, repo, nil)
	if err != nil {
		return false, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry404: true})
	defer githubClient.Close()

	permissionLevel, resp, err := githubClient.Repositories.GetPermissionLevel(ctx, owner, repo, username)
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
	}
	if err != nil {
		return false, errors.Wrap(err, "can't get permissions from GitHub")
	}

	if permissionLevel == nil || permissionLevel.Permission == nil {
		return false, errors.Errorf("GitHub returned an invalid response to request for user permissions for '%s'", username)
	}

	return slices.Contains(permissions, permissionLevel.GetPermission()), nil
}

// IsGitHubRepoPublic returns true if the repo is visible to anyone on GitHub.
func IsGitHubRepoPublic(ctx context.Context, owner, repo string) (bool, error) {
	caller := "IsGitHubRepoPublic"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()

	token, err := getInstallationTokenWithDefaultOwnerRepo(ctx, nil)
	if err != nil {
		return false, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()

	ghRepo, resp, err := githubClient.Repositories.Get(ctx, owner, repo)
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
		if resp.StatusCode == http.StatusNotFound {
			return false, nil
		}
		if err != nil {
			return false, parseGithubErrorResponse(resp)
		}
	}
	if err != nil {
		return false, errors.Wrapf(err, "getting repo '%s/%s'", owner, repo)
	}

	return !ghRepo.GetPrivate(), nil
}

// ValidateGitHubPermission checks if the given permission is a valid GitHub permission.
func ValidateGitHubPermission(permission string) error {
	if !slices.Contains(allGitHubPermissions, permission) && permission != "" {
		return errors.Errorf("invalid GitHub permission '%s'", permission)
	}
	return nil
}

// MostRestrictiveGitHubPermission returns the permission from the two given permissions that is the most restrictive.
// This function assumes that the given permissions are valid GitHub permissions or empty strings (which is no
// permissions).
func MostRestrictiveGitHubPermission(perm1, perm2 string) string {
	// Most restrictive permission is no permissions.
	if perm1 == "" || perm2 == "" {
		return ""
	}
	// AllGitHubPermissions is ordered from most to least restrictive.
	for _, perm := range allGitHubPermissions {
		if perm1 == perm || perm2 == perm {
			return perm
		}
	}
	return ""
}

// GetPullRequestMergeBase returns the merge base hash for the given PR. If
// ghAppAuth is given, it tries that app first and falls back to Evergreen's app
// if that app is unusable.
func GetPullRequestMergeBase(ctx context.Context, pr *github.PullRequest, ghAppAuth *githubapp.GithubAppAuth) (string, error) {
	owner := pr.GetBase().GetRepo().GetOwner().GetLogin()
	repo := pr.GetBase().GetRepo().GetName()
	baseSHA := pr.GetBase().GetSHA()
	headSHA := pr.GetHead().GetSHA()

	return GetGithubMergeBaseRevision(ctx, owner, repo, baseSHA, headSHA, ghAppAuth)
}

// GetGithubPullRequest fetches a PR from GitHub using the given GitHub app. If
// ghAppAuth is nil, it uses Evergreen's app.
func GetGithubPullRequest(ctx context.Context, baseOwner, baseRepo string, prNumber int, ghAppAuth *githubapp.GithubAppAuth) (*github.PullRequest, error) {
	caller := "GetGithubPullRequest"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, baseOwner),
		attribute.String(githubRepoAttribute, baseRepo),
	))
	defer span.End()

	token, err := getInstallationTokenForApp(ctx, baseOwner, baseRepo, ghAppAuth)
	if err != nil {
		return nil, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry404: true})
	defer githubClient.Close()

	pr, resp, err := githubClient.PullRequests.Get(ctx, baseOwner, baseRepo, prNumber)
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
	}
	if err != nil {
		return nil, err
	}

	return pr, nil
}

// GetGithubPullRequestDiff downloads a raw diff from a Github Pull Request.
// This can fail if the PR is too large (e.g. greater than 300 files). See
// GetGitHubPullRequestFiles. If ghAppAuth is given, it tries that app first and
// falls back to Evergreen's app if that app is unusable.
func GetGithubPullRequestDiff(ctx context.Context, gh GithubPatch, ghAppAuth *githubapp.GithubAppAuth) (string, []Summary, error) {
	caller := "GetGithubPullRequestDiff"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, gh.BaseOwner),
		attribute.String(githubRepoAttribute, gh.BaseRepo),
	))
	defer span.End()

	var diff string
	err := runGitHubOp(ctx, gh.BaseOwner, gh.BaseRepo, caller, ghAppAuth, true, retryConfig{retry404: true}, func(ctx context.Context, githubClient *githubapp.GitHubClient) error {
		var resp *github.Response
		var err error
		diff, resp, err = githubClient.PullRequests.GetRaw(ctx, gh.BaseOwner, gh.BaseRepo, gh.PRNumber, github.RawOptions{Type: github.Diff})
		if resp != nil {
			defer resp.Body.Close()
			span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
		}
		return err
	})
	if err != nil {
		return "", nil, err
	}
	summaries, err := GetPatchSummaries(ctx, diff)
	if err != nil {
		return "", nil, errors.Wrap(err, "getting patch summary")
	}

	return diff, summaries, nil
}

// MaxGitHubPRFilesListLength is the maximum number of files that can be
// returned by the GitHub API for a pull request. This is a hard limit imposed
// by the GitHub API. If the PR changes more than 3000 files, Evergreen will
// only see at most 3000 of them.
const MaxGitHubPRFilesListLength = 3000

// GetGitHubPullRequestFiles gets the summary list of the changed files for the
// given pull request. Due to GitHub limitations, this can get at most 3000
// changed files. If it hits the 3000 file retrieval limit, it'll return the
// first 3000 files and no error; callers are expected to handle that limit
// appropriately. If ghAppAuth is given, it tries that app first and falls back
// to Evergreen's app if that app is unusable.
func GetGitHubPullRequestFiles(ctx context.Context, gh GithubPatch, ghAppAuth *githubapp.GithubAppAuth) ([]Summary, error) {
	owner := gh.BaseOwner
	repo := gh.BaseRepo
	caller := "GetGitHubPullRequestFiles"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()

	// Return the most files possible per request (100) to reduce API calls.
	const maxFilesPerPage = 100
	const maxNumRequestsUntilNoFiles = MaxGitHubPRFilesListLength / maxFilesPerPage

	var allSummaries []Summary
	err := runGitHubOp(ctx, owner, repo, caller, ghAppAuth, true, retryConfig{retry: true}, func(ctx context.Context, githubClient *githubapp.GitHubClient) error {
		allSummaries = nil
		page := 1
		for range maxNumRequestsUntilNoFiles {
			opts := &github.ListOptions{
				PerPage: maxFilesPerPage,
				Page:    page,
			}

			summaries, err := getPullRequestFileSummaries(ctx, githubClient, gh, opts)
			if err != nil {
				return err
			}
			if len(summaries) == 0 {
				// No more files or this is the last page of files.
				break
			}

			allSummaries = append(allSummaries, summaries...)
			page++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return allSummaries, nil
}

func getPullRequestFileSummaries(ctx context.Context, ghClient *githubapp.GitHubClient, gh GithubPatch, opts *github.ListOptions) ([]Summary, error) {
	files, resp, err := ghClient.PullRequests.ListFiles(ctx, gh.BaseOwner, gh.BaseRepo, gh.PRNumber, opts)
	if resp != nil {
		defer resp.Body.Close()
		trace.SpanFromContext(ctx).SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
	}
	if err != nil {
		return nil, errors.Wrapf(err, "getting page %d of pull request files", opts.Page)
	}

	return getPatchSummariesFromCommitFiles(files), nil
}

// GetChangedFilesBetweenCommits gets the summary list of the changed files between the given commits. If
// ghAppAuth is given, it tries that app first and falls back to Evergreen's app if that app is unusable.
func GetChangedFilesBetweenCommits(ctx context.Context, owner, repo, base, head string, ghAppAuth *githubapp.GithubAppAuth) ([]Summary, error) {
	caller := "GetChangedFilesBetweenCommits"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()
	commits, err := getCommitComparison(ctx, owner, repo, base, head, caller, nil, ghAppAuth)
	if err != nil {
		return nil, errors.Wrapf(err, "retrieving comparison between commit hashes '%s' and '%s'", base, head)
	}

	return getPatchSummariesFromCommitFiles(commits.Files), nil
}

func getPatchSummariesFromCommitFiles(files []*github.CommitFile) []Summary {
	summaries := make([]Summary, 0, len(files))
	for _, file := range files {
		summary := Summary{
			Name:      file.GetFilename(),
			Additions: file.GetAdditions(),
			Deletions: file.GetDeletions(),
		}
		summaries = append(summaries, summary)
	}
	return summaries
}

// PostCommentToPullRequest posts the given comment to the associated PR.
func PostCommentToPullRequest(ctx context.Context, owner, repo string, prNum int, comment string) error {
	caller := "PostCommentToPullRequest"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()

	token, err := getInstallationToken(ctx, owner, repo, nil)
	if err != nil {
		return errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{})
	defer githubClient.Close()

	githubComment := &github.IssueComment{
		Body: &comment,
	}
	respComment, resp, err := githubClient.Issues.CreateComment(ctx, owner, repo, prNum, githubComment)
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
	}
	if err != nil {
		return errors.Wrap(err, "can't access GitHub merge API")
	}
	if resp != nil && resp.StatusCode != http.StatusCreated || respComment == nil || respComment.ID == nil {
		return errors.New("unexpected data from GitHub")
	}
	grip.Info(ctx, message.Fields{
		"message": "posted PR comment",
		"owner":   owner,
		"repo":    repo,
		"pr_num":  prNum,
	})
	return nil
}

// GetEvergreenBranchProtectionRules gets all Evergreen branch protection checks as a list of strings. If
// ghAppAuth is given, it tries that app first and falls back to Evergreen's app if that app is unusable.
func GetEvergreenBranchProtectionRules(ctx context.Context, owner, repo, branch string, ghAppAuth *githubapp.GithubAppAuth) ([]string, error) {
	branchProtectionRules, err := GetBranchProtectionRules(ctx, owner, repo, branch, ghAppAuth)
	if err != nil {
		return nil, err
	}
	return getRulesWithEvergreenPrefix(branchProtectionRules), nil
}

func getRulesWithEvergreenPrefix(rules []string) []string {
	rulesWithEvergreenPrefix := []string{}
	for _, rule := range rules {
		if strings.HasPrefix(rule, GithubStatusDefaultContext) {
			rulesWithEvergreenPrefix = append(rulesWithEvergreenPrefix, rule)
		}
	}
	return rulesWithEvergreenPrefix
}

// GetBranchProtectionRules gets all branch protection checks as a list of
// strings. If ghAppAuth is given, it tries that app first and falls back to
// Evergreen's app if that app is unusable.
func GetBranchProtectionRules(ctx context.Context, owner, repo, branch string, ghAppAuth *githubapp.GithubAppAuth) ([]string, error) {
	caller := "GetBranchProtection"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
		attribute.String(githubRefAttribute, branch),
	))
	defer span.End()

	var protection *github.Protection
	err := runGitHubOp(ctx, owner, repo, caller, ghAppAuth, true, retryConfig{}, func(ctx context.Context, githubClient *githubapp.GitHubClient) error {
		var resp *github.Response
		var err error
		protection, resp, err = githubClient.Repositories.GetBranchProtection(ctx, owner, repo, branch)
		if resp != nil {
			defer resp.Body.Close()
			span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
		}
		return err
	})
	if errors.Is(err, github.ErrBranchNotProtected) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Wrap(err, "can't get branch protection rules")
	}
	checks := []string{}
	if requiredStatusChecks := protection.GetRequiredStatusChecks(); requiredStatusChecks != nil {
		if requiredStatusChecks.Checks != nil {
			for _, check := range *requiredStatusChecks.Checks {
				checks = append(checks, check.Context)
			}
		}
		return checks, nil
	}
	return nil, nil
}

// GetEvergreenRulesetRules gets all Evergreen rules from rulesets as a list of
// strings. This may return duplicate rules. If ghAppAuth is given, it tries
// that app first and falls back to Evergreen's app if that app is unusable.
func GetEvergreenRulesetRules(ctx context.Context, owner, repo, branch string, ghAppAuth *githubapp.GithubAppAuth) ([]string, error) {
	rules, err := GetRulesetRules(ctx, owner, repo, branch, ghAppAuth)
	return getRulesWithEvergreenPrefix(rules), err
}

// GetRulesetRules returns all active rules from rulesets that apply to a branch
// as a list of strings. This may return duplicate rules. If ghAppAuth is given,
// it tries that app first and falls back to Evergreen's app if that app is
// unusable.
func GetRulesetRules(ctx context.Context, owner, repo, branch string, ghAppAuth *githubapp.GithubAppAuth) ([]string, error) {
	caller := "GetRulesForBranch"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
		attribute.String(githubRefAttribute, branch),
	))
	defer span.End()

	var rules *github.BranchRules
	var hasNextPage bool
	err := runGitHubOp(ctx, owner, repo, caller, ghAppAuth, true, retryConfig{}, func(ctx context.Context, githubClient *githubapp.GitHubClient) error {
		var resp *github.Response
		var err error
		rules, resp, err = githubClient.Repositories.GetRulesForBranch(ctx, owner, repo, branch)
		if resp != nil {
			defer resp.Body.Close()
			span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
			hasNextPage = resp.NextPage != 0
		}
		return err
	})
	if err != nil {
		return nil, errors.Wrap(err, "getting rules for branch")
	}

	checks := []string{}
	for _, statusCheck := range rules.RequiredStatusChecks {
		if statusCheck == nil {
			continue
		}
		for _, check := range statusCheck.Parameters.RequiredStatusChecks {
			if check == nil {
				continue
			}
			checks = append(checks, check.Context)
		}
	}
	// The endpoint is paginated, so rules past the first page are missing.
	// The partial checks are still returned for callers that can use them.
	if hasNextPage {
		return checks, errors.New("rules for branch span more than one page")
	}
	return checks, nil
}

func getCheckRunConclusion(status string) string {
	switch status {
	case evergreen.TaskSucceeded:
		return githubCheckRunSuccess
	case evergreen.TaskAborted:
		return githubCheckRunSkipped
	case evergreen.TaskFailed:
		return githubCheckRunActionRequired
	case evergreen.TaskTimedOut:
		return githubCheckRunTimedOut
	default:
		return githubCheckRunFailure
	}
}

func makeCheckRunName(task *task.Task) string {
	return fmt.Sprintf("%s/%s", task.BuildVariantDisplayName, task.DisplayName)
}

// CreateCheckRun creates a checkRun and returns a Github CheckRun object.
// If ghAppAuth is provided, it will use the project's GitHub app credentials.
// If the external app fails, the error is returned without falling back to the
// internal app.
func CreateCheckRun(ctx context.Context, owner, repo, headSHA, uiBase string, task *task.Task, output *github.CheckRunOutput, ghAppAuth *githubapp.GithubAppAuth) (*github.CheckRun, error) {
	caller := "createCheckrun"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()

	opts := github.CreateCheckRunOptions{
		Name:        makeCheckRunName(task),
		HeadSHA:     headSHA,
		Output:      output,
		ExternalID:  utility.ToStringPtr(task.Id),
		StartedAt:   &github.Timestamp{Time: task.StartTime},
		CompletedAt: &github.Timestamp{Time: task.FinishTime},
		Status:      utility.ToStringPtr(githubCheckRunCompleted),
		Conclusion:  utility.ToStringPtr(getCheckRunConclusion(task.Status)),
		DetailsURL:  utility.ToStringPtr(util.TaskURL(uiBase, task.Id, task.Execution)),
	}

	var checkRun *github.CheckRun
	err := runGitHubOp(ctx, owner, repo, caller, ghAppAuth, false, retryConfig{retry: true}, func(ctx context.Context, ghClient *githubapp.GitHubClient) error {
		var resp *github.Response
		var opErr error
		checkRun, resp, opErr = ghClient.Checks.CreateCheckRun(ctx, owner, repo, opts)
		if resp != nil {
			defer resp.Body.Close()
			span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
		}
		if opErr != nil {
			return errors.Wrap(opErr, "creating checkRun")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return checkRun, nil
}

// UpdateCheckRun updates a checkRun and returns a Github CheckRun object.
// UpdateCheckRunOptions must specify a name for the check run.
// If ghAppAuth is provided, it will use the project's GitHub app credentials.
// If the external app fails, the error is returned without falling back to the
// internal app.
func UpdateCheckRun(ctx context.Context, owner, repo, uiBase string, checkRunID int64, task *task.Task, output *github.CheckRunOutput, ghAppAuth *githubapp.GithubAppAuth) (*github.CheckRun, error) {
	caller := "updateCheckrun"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()

	if output == nil {
		output = &github.CheckRunOutput{
			Title:   utility.ToStringPtr("Task restarted with no output"),
			Summary: utility.ToStringPtr(fmt.Sprintf("Task '%s' at execution %d was completed", task.DisplayName, task.Execution+1)),
		}
	}

	updateOpts := github.UpdateCheckRunOptions{
		Name:       makeCheckRunName(task),
		Status:     utility.ToStringPtr(githubCheckRunCompleted),
		Conclusion: utility.ToStringPtr(getCheckRunConclusion(task.Status)),
		DetailsURL: utility.ToStringPtr(util.TaskURL(uiBase, task.Id, task.Execution)),
		Output:     output,
	}

	var checkRun *github.CheckRun
	err := runGitHubOp(ctx, owner, repo, caller, ghAppAuth, false, retryConfig{retry: true}, func(ctx context.Context, ghClient *githubapp.GitHubClient) error {
		var resp *github.Response
		var opErr error
		checkRun, resp, opErr = ghClient.Checks.UpdateCheckRun(ctx, owner, repo, checkRunID, updateOpts)
		if resp != nil {
			defer resp.Body.Close()
			span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
		}
		if opErr != nil {
			return opErr
		}
		return nil
	})
	if err != nil {
		return nil, errors.Wrap(err, "updating checkRun")
	}

	return checkRun, nil
}

func ValidateCheckRunOutput(output *github.CheckRunOutput) error {
	if output == nil {
		return nil
	}

	catcher := grip.NewBasicCatcher()

	catcher.NewWhen(output.Title == nil, "checkRun output has no title")
	summaryErrMsg := fmt.Sprintf("the checkRun output '%s' has no summary", utility.FromStringPtr(output.Title))
	catcher.NewWhen(output.Summary == nil, summaryErrMsg)

	for _, an := range output.Annotations {
		annotationErrorMessage := fmt.Sprintf("checkRun output '%s' specifies an annotation '%s' with no", utility.FromStringPtr(output.Title), utility.FromStringPtr(an.Title))

		catcher.NewWhen(an.Path == nil, fmt.Sprintf("%s path", annotationErrorMessage))
		invalidStart := an.StartLine == nil || utility.FromIntPtr(an.StartLine) < 1
		catcher.NewWhen(invalidStart, fmt.Sprintf("%s start line or a start line < 1", annotationErrorMessage))

		invalidEnd := an.EndLine == nil || utility.FromIntPtr(an.EndLine) < 1
		catcher.NewWhen(invalidEnd, fmt.Sprintf("%s end line or an end line < 1", annotationErrorMessage))

		catcher.NewWhen(an.AnnotationLevel == nil, fmt.Sprintf("%s annotation level", annotationErrorMessage))

		catcher.NewWhen(an.Message == nil, fmt.Sprintf("%s message", annotationErrorMessage))

		if an.EndColumn != nil || an.StartColumn != nil {
			if utility.FromIntPtr(an.StartLine) != utility.FromIntPtr(an.EndLine) {
				errMessage := fmt.Sprintf("The annotation '%s' in checkRun '%s' should not include a start or end column when start_line and end_line have different values", utility.FromStringPtr(an.Title), utility.FromStringPtr(output.Title))
				catcher.New(errMessage)
			}
		}
	}

	return catcher.Resolve()
}

// ListCheckRunCheckSuite returns a list of check run IDs for a given check suite
func ListCheckRunCheckSuite(ctx context.Context, owner, repo string, checkSuiteID int64) ([]int64, error) {
	caller := "ListCheckRunCheckSuite"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()

	token, err := getInstallationToken(ctx, owner, repo, nil)
	if err != nil {
		return nil, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()
	listCheckRunsResult, resp, err := githubClient.Checks.ListCheckRunsCheckSuite(ctx, owner, repo, checkSuiteID, nil)
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
	}
	if err != nil {
		return nil, errors.Wrap(err, "listing check suite")
	}
	checkRunIDs := []int64{}
	for _, checkRun := range listCheckRunsResult.CheckRuns {
		checkRunIDs = append(checkRunIDs, checkRun.GetID())
	}
	return checkRunIDs, nil
}

// GetCheckRun gets a check run by ID
func GetCheckRun(ctx context.Context, owner, repo string, checkRunID int64) (*github.CheckRun, error) {
	caller := "GetCheckRun"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()

	token, err := getInstallationToken(ctx, owner, repo, nil)
	if err != nil {
		return nil, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()
	checkRun, resp, err := githubClient.Checks.GetCheckRun(ctx, owner, repo, checkRunID)
	if resp != nil {
		defer resp.Body.Close()
		span.SetAttributes(attribute.Bool(githubCachedAttribute, respFromCache(resp.Response)))
	}
	if err != nil {
		return nil, errors.Wrapf(err, "getting check run %d", checkRunID)
	}
	return checkRun, nil
}

// mergeQueueEntriesPageSize is how many merge queue entries to fetch per GraphQL page.
const mergeQueueEntriesPageSize = 100

// mergeQueueEntriesResponse is one page of merge queue entries from the GraphQL API.
type mergeQueueEntriesResponse struct {
	Repository struct {
		// MergeQueue is null when the branch has no merge queue.
		MergeQueue *struct {
			Entries struct {
				Nodes []struct {
					BaseCommit struct {
						Oid string `json:"oid"`
					} `json:"baseCommit"`
					HeadCommit struct {
						Oid string `json:"oid"`
					} `json:"headCommit"`
					PullRequest struct {
						Number int `json:"number"`
					} `json:"pullRequest"`
				} `json:"nodes"`
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
			} `json:"entries"`
		} `json:"mergeQueue"`
	} `json:"repository"`
}

// MergeQueueEntry is one merge group in a GitHub merge queue.
type MergeQueueEntry struct {
	HeadRef string
	HeadSHA string
}

// GetMergeQueueEntries returns the merge groups currently in the GitHub merge queue for the given
// branch, in position order, so the first entry is the front of the queue. It returns ok=false if
// the branch has no merge queue. There is no REST API with a notion of queue position, so this
// queries the GraphQL API's mergeQueue.entries field instead, which is position-ordered. If
// ghAppAuth is nil, it uses Evergreen's app.
func GetMergeQueueEntries(ctx context.Context, owner, repo, baseBranch string, ghAppAuth *githubapp.GithubAppAuth) (entries []MergeQueueEntry, ok bool, err error) {
	caller := "GetMergeQueueEntries"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()

	token, err := getInstallationTokenForApp(ctx, owner, repo, ghAppAuth)
	if err != nil {
		return nil, false, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()

	query := `query($owner: String!, $repo: String!, $branch: String!, $first: Int!, $after: String) {
		repository(owner: $owner, name: $repo) {
			mergeQueue(branch: $branch) {
				entries(first: $first, after: $after) {
					nodes { baseCommit { oid } headCommit { oid } pullRequest { number } }
					pageInfo { hasNextPage endCursor }
				}
			}
		}
	}`

	var after any
	for {
		variables := map[string]any{
			"owner":  owner,
			"repo":   repo,
			"branch": baseBranch,
			"first":  mergeQueueEntriesPageSize,
			"after":  after,
		}
		var parsed mergeQueueEntriesResponse
		if err := postGitHubGraphQL(ctx, githubClient.Client.Client(), query, variables, &parsed); err != nil {
			return nil, false, err
		}
		if parsed.Repository.MergeQueue == nil {
			return nil, false, nil
		}
		page := parsed.Repository.MergeQueue.Entries
		for _, node := range page.Nodes {
			if node.HeadCommit.Oid == "" {
				continue
			}
			entries = append(entries, MergeQueueEntry{
				// Merge group refs naming scheme.
				HeadRef: fmt.Sprintf("refs/heads/gh-readonly-queue/%s/pr-%d-%s", baseBranch, node.PullRequest.Number, node.BaseCommit.Oid),
				HeadSHA: node.HeadCommit.Oid,
			})
		}
		if !page.PageInfo.HasNextPage || page.PageInfo.EndCursor == "" {
			return entries, true, nil
		}
		after = page.PageInfo.EndCursor
	}
}

// postGitHubGraphQL sends a query to GitHub's GraphQL API and decodes returned data.
func postGitHubGraphQL(ctx context.Context, client *http.Client, query string, variables map[string]any, data any) error {
	reqBody, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return errors.Wrap(err, "marshalling GraphQL request body")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, githubGraphQLURL, bytes.NewReader(reqBody))
	if err != nil {
		return errors.Wrap(err, "creating GraphQL request")
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return errors.Wrap(err, "sending GraphQL request")
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return errors.Wrap(err, "reading GraphQL response body")
	}
	if resp.StatusCode != http.StatusOK {
		return errors.Errorf("GraphQL request failed with status %d: %s", resp.StatusCode, body)
	}

	var parsed struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return errors.Wrap(err, "decoding GraphQL response")
	}
	if len(parsed.Errors) > 0 {
		return errors.Errorf("GraphQL error: %s", parsed.Errors[0].Message)
	}
	return errors.Wrap(json.Unmarshal(parsed.Data, data), "decoding GraphQL response data")
}

// MergeQueueRemovalEvent is a GitHub RemovedFromMergeQueueEvent, which records the specific reason
// a PR left the merge queue and who removed it.
type MergeQueueRemovalEvent struct {
	Reason    string
	Actor     string
	CreatedAt time.Time
}

type mergeQueueRemovalEventResponse struct {
	Repository struct {
		PullRequest struct {
			TimelineItems struct {
				Nodes []struct {
					Reason string `json:"reason"`
					Actor  struct {
						Login string `json:"login"`
					} `json:"actor"`
					CreatedAt time.Time `json:"createdAt"`
				} `json:"nodes"`
			} `json:"timelineItems"`
		} `json:"pullRequest"`
	} `json:"repository"`
}

// GetLatestMergeQueueRemovalEvent returns the most recent RemovedFromMergeQueueEvent for the PR
// that the merge queue head ref belongs to.
func GetLatestMergeQueueRemovalEvent(ctx context.Context, owner, repo, headRef string) (*MergeQueueRemovalEvent, error) {
	caller := "GetLatestMergeQueueRemovalEvent"
	ctx, span := tracer.Start(ctx, caller, trace.WithAttributes(
		attribute.String(githubEndpointAttribute, caller),
		attribute.String(githubOwnerAttribute, owner),
		attribute.String(githubRepoAttribute, repo),
	))
	defer span.End()

	prNum, err := strconv.Atoi(extractPRNumberFromHeadRef(headRef))
	if err != nil {
		return nil, errors.Wrapf(err, "parsing PR number from head ref '%s'", headRef)
	}

	token, err := getInstallationToken(ctx, owner, repo, nil)
	if err != nil {
		return nil, errors.Wrap(err, "getting installation token")
	}

	githubClient := getGithubClient(ctx, token, caller, retryConfig{retry: true})
	defer githubClient.Close()

	query := `query($owner: String!, $repo: String!, $number: Int!) {
		repository(owner: $owner, name: $repo) {
			pullRequest(number: $number) {
				timelineItems(itemTypes: [REMOVED_FROM_MERGE_QUEUE_EVENT], last: 1) {
					nodes {
						... on RemovedFromMergeQueueEvent { reason actor { login } createdAt }
					}
				}
			}
		}
	}`
	var parsed mergeQueueRemovalEventResponse
	if err := postGitHubGraphQL(ctx, githubClient.Client.Client(), query, map[string]any{"owner": owner, "repo": repo, "number": prNum}, &parsed); err != nil {
		return nil, err
	}

	nodes := parsed.Repository.PullRequest.TimelineItems.Nodes
	if len(nodes) == 0 {
		return nil, nil
	}
	return &MergeQueueRemovalEvent{
		Reason:    nodes[0].Reason,
		Actor:     nodes[0].Actor.Login,
		CreatedAt: nodes[0].CreatedAt,
	}, nil
}
