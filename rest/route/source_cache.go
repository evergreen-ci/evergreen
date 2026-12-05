package route

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/cloud"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/manifest"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/gimlet"
	"github.com/mongodb/grip"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// sourceCacheNamespaceAttribute names the source cache namespace a task resolves to.
const sourceCacheNamespaceAttribute = "evergreen.command.git_get_project.source_cache.namespace"

// sourceCacheModuleAttribute names the module a module credentials request resolves to.
const sourceCacheModuleAttribute = "evergreen.route.source_cache.module"

// sourceCacheEnabledForTask reports whether the task may use the source cache:
// the admin opt-out list always wins, then all projects are enabled when the
// fleet-wide SourceCacheAllProjectsEnabled flag is set.
func sourceCacheEnabledForTask(ctx context.Context, settings *evergreen.Settings, t *task.Task) (bool, *evergreen.ServiceFlags) {
	if slices.Contains(settings.Buckets.SourceCacheOptOutProjects, t.Project) {
		return false, nil
	}
	flags, err := evergreen.GetServiceFlags(ctx)
	if err != nil {
		grip.Error(ctx, errors.Wrap(err, "getting service flags"))
		return false, nil
	}
	return flags.SourceCacheAllProjectsEnabled, flags
}

// sourceCacheClaimedAttribute records whether a save claim granted the task the right to produce the artifact.
const sourceCacheClaimedAttribute = "evergreen.command.git_get_project.source_cache.claimed"

// resolveSourceCacheScope returns the task and project ref behind a source cache route once the bucket is configured, or a non-nil responder carrying the error response.
func resolveSourceCacheScope(ctx context.Context, taskID string, settings *evergreen.Settings) (*task.Task, *model.ProjectRef, gimlet.Responder) {
	bucket := settings.Buckets.SourceCacheBucket
	t, err := task.FindOneId(ctx, taskID)
	if err != nil {
		return nil, nil, gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding task '%s'", taskID))
	}
	if t == nil {
		return nil, nil, gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("task '%s' not found", taskID),
		})
	}

	pRef, err := model.GetProjectRefForTask(ctx, taskID)
	if err != nil {
		return nil, nil, gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "getting project for task '%s'", taskID))
	}
	if pRef == nil {
		return nil, nil, gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("project '%s' not found for task '%s'", t.Project, taskID),
		})
	}
	if enabled, _ := sourceCacheEnabledForTask(ctx, settings, t); !enabled {
		return nil, nil, gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusConflict,
			Message:    fmt.Sprintf("source cache is disabled for project '%s'", t.Project),
		})
	}
	if bucket.Name == "" {
		return nil, nil, gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusConflict,
			Message:    fmt.Sprintf("no source cache bucket is configured for project '%s'", t.Project),
		})
	}
	return t, pRef, nil
}

// POST /rest/v2/task/{task_id}/source_cache/credentials
//
// Returns source cache credentials scoped server-side to the task's own repo
// prefix. The caller supplies no role ARN and no policy.
type sourceCacheCredentials struct {
	taskID string
	hostID string
	req    apimodels.SourceCacheCredentialsRequest

	settings   *evergreen.Settings
	stsManager cloud.STSManager
}

func makeSourceCacheCredentials(settings *evergreen.Settings, stsManager cloud.STSManager) gimlet.RouteHandler {
	return &sourceCacheCredentials{settings: settings, stsManager: stsManager}
}

func (h *sourceCacheCredentials) Factory() gimlet.RouteHandler {
	return &sourceCacheCredentials{settings: h.settings, stsManager: h.stsManager}
}

func (h *sourceCacheCredentials) Parse(ctx context.Context, r *http.Request) error {
	if h.taskID = gimlet.GetVars(r)["task_id"]; h.taskID == "" {
		return errors.New("missing task ID")
	}
	h.hostID = r.Header.Get(evergreen.HostHeader)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return errors.Wrap(err, "reading request body")
	}
	return errors.Wrap(json.Unmarshal(body, &h.req), "reading source cache credentials request")
}

func (h *sourceCacheCredentials) Run(ctx context.Context) gimlet.Responder {
	ctx, span := tracer.Start(ctx, "source-cache-credentials")
	defer span.End()

	bucket := h.settings.Buckets.SourceCacheBucket
	t, pRef, errResp := resolveSourceCacheScope(ctx, h.taskID, h.settings)
	if errResp != nil {
		return errResp
	}
	if bucket.RoleARN == "" {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusConflict,
			Message:    "no role is configured for the source cache bucket",
		})
	}
	plan, err := buildSourceCachePlanForRequest(ctx, t, pRef, h.req)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(err)
	}

	policy, err := sourceCacheSessionPolicy(bucket.Name, plan.restoreKeys, plan.saveKey)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrap(err, "building the source cache session policy"))
	}

	creds, err := h.stsManager.AssumeRole(ctx, h.taskID, h.hostID, cloud.AssumeRoleOptions{
		RoleARN:       bucket.RoleARN,
		Policy:        &policy,
		IsSourceCache: true,
	})
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "assuming the source cache role for task '%s'", h.taskID))
	}

	return gimlet.NewJSONResponse(apimodels.SourceCacheCredentialsResponse{
		AWSCredentials: apimodels.AWSCredentials{
			AccessKeyID:     creds.AccessKeyID,
			SecretAccessKey: creds.SecretAccessKey,
			SessionToken:    creds.SessionToken,
			Expiration:      creds.Expiration.Format(time.RFC3339),
			ExternalID:      creds.ExternalID,
		},
		RestoreKeys: plan.restoreKeys,
		SaveKey:     plan.saveKey,
	})
}

// POST /rest/v2/task/{task_id}/source_cache/claim
//
// Atomically claims the right to save the task's source cache artifact; a claim the producer does not renew expires so a dead producer cannot block a key.
type sourceCacheClaim struct {
	taskID string
	req    apimodels.SourceCacheCredentialsRequest

	settings *evergreen.Settings
}

func makeSourceCacheClaim(settings *evergreen.Settings) gimlet.RouteHandler {
	return &sourceCacheClaim{settings: settings}
}

func (h *sourceCacheClaim) Factory() gimlet.RouteHandler {
	return &sourceCacheClaim{settings: h.settings}
}

func (h *sourceCacheClaim) Parse(ctx context.Context, r *http.Request) error {
	if h.taskID = gimlet.GetVars(r)["task_id"]; h.taskID == "" {
		return errors.New("missing task ID")
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return errors.Wrap(err, "reading request body")
	}
	return errors.Wrap(json.Unmarshal(body, &h.req), "reading source cache claim request")
}

func (h *sourceCacheClaim) Run(ctx context.Context) gimlet.Responder {
	ctx, span := tracer.Start(ctx, "source-cache-claim")
	defer span.End()

	bucket := h.settings.Buckets.SourceCacheBucket
	t, pRef, errResp := resolveSourceCacheScope(ctx, h.taskID, h.settings)
	if errResp != nil {
		return errResp
	}

	plan, err := buildSourceCachePlanForRequest(ctx, t, pRef, h.req)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(err)
	}

	claimID := evergreen.SourceCacheClaimID(bucket.Name, plan.saveKey.Key)
	claimed, err := model.ClaimSourceCacheSave(ctx, claimID, h.taskID, evergreen.SourceCacheClaimTTL)
	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool(sourceCacheClaimedAttribute, claimed))
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(err)
	}

	return gimlet.NewJSONResponse(apimodels.SourceCacheClaimResponse{Claimed: claimed})
}

// sourceCacheRepoComponentRegexp matches the characters safe to interpolate into an IAM resource ARN.
var sourceCacheRepoComponentRegexp = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// validateSourceCacheRepoComponents rejects an owner or repo that could widen or escape the IAM resource pattern.
func validateSourceCacheRepoComponents(owner, repo string) error {
	for _, component := range []struct{ name, value string }{
		{name: "owner", value: owner},
		{name: "repo", value: repo},
	} {
		if component.value == "." || component.value == ".." {
			return errors.Errorf("%s '%s' is not a valid GitHub path component", component.name, component.value)
		}
		if !sourceCacheRepoComponentRegexp.MatchString(component.value) {
			return errors.Errorf("%s '%s' must match %s", component.name, component.value, sourceCacheRepoComponentRegexp.String())
		}
	}
	return nil
}

// sourceCacheNamespaceForTask returns the namespace the task's own artifact lives in.
func sourceCacheNamespaceForTask(t *task.Task) string {
	if t.Requester == evergreen.GithubPRRequester || t.Requester == evergreen.GithubMergeRequester {
		return evergreen.SourceCachePRNamespace
	}
	if !evergreen.IsPatchRequester(t.Requester) {
		return evergreen.SourceCacheBaseNamespace
	}
	// A CLI patch can run at a commit mainline has not built yet, so it must not
	// write to the base namespace a mainline build will write to.
	return evergreen.SourceCacheCLINamespace
}

// sourceCachePlan holds the exact origin keys a session may touch.
type sourceCachePlan struct {
	restoreKeys []apimodels.SourceCacheRestoreKey
	saveKey     apimodels.SourceCacheRestoreKey
}

// sourceCacheCandidate is one artifact the task may restore from.
type sourceCacheCandidate struct {
	revision  string
	namespace string
}

// buildSourceCachePlanForRequest keys a module request on the version's manifest and the task's own source on the project ref.
func buildSourceCachePlanForRequest(ctx context.Context, t *task.Task, pRef *model.ProjectRef, req apimodels.SourceCacheCredentialsRequest) (*sourceCachePlan, error) {
	if req.Module == "" {
		if pRef.Owner == "" || pRef.Repo == "" {
			return nil, sourceCacheConflictf("project '%s' has no owner and repo to scope source cache artifacts to", t.Project)
		}
		if err := validateSourceCacheRepoComponents(pRef.Owner, pRef.Repo); err != nil {
			return nil, sourceCacheConflictf("project '%s' has an owner or repo that cannot appear in a source cache artifact: %s", t.Project, err)
		}
		plan, err := buildSourceCachePlan(ctx, t, pRef, req)
		return plan, errors.Wrap(err, "computing the source cache plan")
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.String(sourceCacheModuleAttribute, req.Module))
	// The module's owner and repo come from the manifest, but the tenant is still
	// the task's own project: an unattached project cannot reach another project's
	// module cache by declaring that project's module repo.
	tenant, err := sourceCacheTenant(pRef, t.Project)
	if err != nil {
		return nil, err
	}
	plan, err := buildModuleSourceCachePlan(ctx, t, req, tenant)
	return plan, errors.Wrap(err, "computing the module source cache plan")
}

// sourceCacheTenant returns the project's unique, immutable id as the tenant; the settable repo ref id would make the tenant claimable.
func sourceCacheTenant(pRef *model.ProjectRef, projectName string) (string, error) {
	tenant := pRef.Id
	if tenant == "." || tenant == ".." || !sourceCacheRepoComponentRegexp.MatchString(tenant) {
		return "", &gimlet.ErrorResponse{
			StatusCode: http.StatusConflict,
			Message:    fmt.Sprintf("project '%s' has an id that cannot appear in a source cache artifact", projectName),
		}
	}
	return tenant, nil
}

// buildSourceCachePlan resolves the ordered restore keys and the save key from the
// task, the patch, and the clone shape the agent resolved.
func buildSourceCachePlan(ctx context.Context, t *task.Task, pRef *model.ProjectRef, req apimodels.SourceCacheCredentialsRequest) (*sourceCachePlan, error) {
	if t.Revision == "" {
		return nil, &gimlet.ErrorResponse{
			StatusCode: http.StatusConflict,
			Message:    "task has no revision to key the source cache object on",
		}
	}
	tenant, err := sourceCacheTenant(pRef, t.Project)
	if err != nil {
		return nil, err
	}
	namespace := sourceCacheNamespaceForTask(t)
	trace.SpanFromContext(ctx).SetAttributes(attribute.String(sourceCacheNamespaceAttribute, namespace))
	prRevision, err := sourceCachePRRevision(ctx, t)
	if err != nil {
		return nil, errors.Wrap(err, "resolving the PR head")
	}
	// A git-tag build's own git describe --tags only works on a tree that has
	// the trigger tag, so the agent must know a refresh failure cost it the tag.
	tagTriggered := evergreen.IsGitTagRequester(t.Requester)
	candidates := []sourceCacheCandidate{{revision: t.Revision, namespace: namespace}}
	if prRevision != "" && prRevision != t.Revision {
		candidates = []sourceCacheCandidate{
			{revision: prRevision, namespace: namespace},
			{revision: t.Revision, namespace: evergreen.SourceCacheBaseNamespace},
		}
	} else if namespace != evergreen.SourceCacheBaseNamespace {
		candidates = append(candidates, sourceCacheCandidate{revision: t.Revision, namespace: evergreen.SourceCacheBaseNamespace})
	}

	saveRevision := candidates[0].revision
	plan := &sourceCachePlan{}
	for i, candidate := range candidates {
		key := evergreen.SourceCacheObjectKey(tenant, pRef.Owner, pRef.Repo, candidate.namespace, req.Branch, candidate.revision, req.CloneDepth, req.RecurseSubmodules)
		// A restore key whose tree is not the tested revision needs the PR checked
		// out over it, so the agent never re-derives that from the key pair.
		restoreKey := apimodels.SourceCacheRestoreKey{Revision: candidate.revision, Key: key, PRCheckout: candidate.revision != saveRevision, TagTriggered: tagTriggered}
		plan.restoreKeys = append(plan.restoreKeys, restoreKey)
		if i == 0 {
			plan.saveKey = restoreKey
		}
	}
	return plan, nil
}

// sourceCacheModuleSHARegexp matches the full lowercase 40-char hex SHA git emits, which HEAD verification requires.
var sourceCacheModuleSHARegexp = regexp.MustCompile(`^[0-9a-f]{40}$`)

// sourceCacheConflictf returns the 409 a source cache plan rejects a request with.
func sourceCacheConflictf(format string, args ...any) error {
	return &gimlet.ErrorResponse{StatusCode: http.StatusConflict, Message: fmt.Sprintf(format, args...)}
}

// buildModuleSourceCachePlan keys a module on the manifest's owner, repo, and revision, scoped to the task's own tenant.
func buildModuleSourceCachePlan(ctx context.Context, t *task.Task, req apimodels.SourceCacheCredentialsRequest, tenant string) (*sourceCachePlan, error) {
	if !sourceCacheModuleSHARegexp.MatchString(req.Revision) {
		return nil, sourceCacheConflictf("module '%s' has no full SHA revision to key the source cache object on", req.Module)
	}
	m, err := manifest.FindFromVersion(ctx, t.Version, t.Project, t.Revision, t.Requester)
	if err != nil {
		return nil, errors.Wrapf(err, "finding the manifest for version '%s'", t.Version)
	}
	if m == nil {
		return nil, sourceCacheConflictf("no manifest exists for version '%s'", t.Version)
	}
	entry, ok := m.Modules[req.Module]
	if !ok || entry == nil {
		return nil, sourceCacheConflictf("module '%s' is not in the manifest for version '%s'", req.Module, t.Version)
	}
	// Wiki modules clone at remote HEAD with no revision, so the HEAD-verification invariant cannot be satisfied.
	if model.IsWikiRepo(entry.Repo) {
		return nil, sourceCacheConflictf("module '%s' clones the wiki repo '%s', which the source cache does not serve", req.Module, entry.Repo)
	}
	if !sourceCacheModuleSHARegexp.MatchString(entry.Revision) {
		return nil, sourceCacheConflictf("module '%s' has no full SHA revision in the manifest to verify a restored tree against", req.Module)
	}
	if err := validateSourceCacheRepoComponents(entry.Owner, entry.Repo); err != nil {
		return nil, sourceCacheConflictf("module '%s' has an owner or repo that cannot appear in a source cache policy: %s", req.Module, err)
	}

	// The requester decides the namespace, so patch, PR, and merge queue tasks never write the base cache a mainline build restores.
	namespace := sourceCacheNamespaceForTask(t)
	trace.SpanFromContext(ctx).SetAttributes(attribute.String(sourceCacheNamespaceAttribute, namespace))

	// Base holds the tree mainline produced; a patch may restore it, never overwrite it.
	candidates := []sourceCacheCandidate{{revision: req.Revision, namespace: namespace}}
	if namespace != evergreen.SourceCacheBaseNamespace && req.Revision == entry.Revision {
		candidates = append(candidates, sourceCacheCandidate{revision: entry.Revision, namespace: evergreen.SourceCacheBaseNamespace})
	}

	// The branch is pinned empty because module clones carry no branch, so a request cannot mint the key shape another project's primary source uses.
	plan := &sourceCachePlan{}
	for i, candidate := range candidates {
		key := evergreen.SourceCacheObjectKey(tenant, entry.Owner, entry.Repo, candidate.namespace, "", candidate.revision, req.CloneDepth, req.RecurseSubmodules)
		restoreKey := apimodels.SourceCacheRestoreKey{Revision: candidate.revision, Key: key}
		plan.restoreKeys = append(plan.restoreKeys, restoreKey)
		if i == 0 {
			plan.saveKey = restoreKey
		}
	}
	return plan, nil
}

// sourceCachePRRevision returns the commit a PR or merge queue checkout leaves HEAD
// at, mirroring the agent's prCheckoutCommit from the patch.
func sourceCachePRRevision(ctx context.Context, t *task.Task) (string, error) {
	// Only patch requesters have a PR head, and their versions always carry the patch's ObjectId.
	if t.Requester != evergreen.GithubPRRequester && t.Requester != evergreen.GithubMergeRequester {
		return "", nil
	}
	p, err := patch.FindOneId(ctx, t.Version)
	if err != nil {
		return "", errors.Wrapf(err, "finding patch '%s'", t.Version)
	}
	if p == nil {
		return "", nil
	}
	// A parent PR checkout leaves the working tree at unreviewed PR code.
	if p.GitHubParentPRCheckout != nil && p.GitHubParentPRCheckout.ForSource {
		return p.GitHubParentPRCheckout.HeadHash, nil
	}
	switch t.Requester {
	case evergreen.GithubPRRequester:
		return p.GithubPatchData.HeadHash, nil
	case evergreen.GithubMergeRequester:
		if p.GithubPatchData.IsMergeQueueTestPR() {
			return p.GithubPatchData.HeadHash, nil
		}
		return p.GithubMergeData.HeadSHA, nil
	}
	return "", nil
}

// sourceCacheSessionPolicy admits reads of the exact restore keys and writes of the
// exact save key, so a session cannot touch any other artifact. PutObject covers the
// single-part put and the multipart init, upload, and complete calls pail makes;
// the client sends If-None-Match on create-only puts, so corruption repair still works.
func sourceCacheSessionPolicy(bucketName string, restoreKeys []apimodels.SourceCacheRestoreKey, saveKey apimodels.SourceCacheRestoreKey) (string, error) {
	type statement struct {
		Sid      string
		Effect   string
		Action   []string
		Resource []string
	}
	bucketARN := fmt.Sprintf("arn:aws:s3:::%s", bucketName)
	readResources := make([]string, 0, len(restoreKeys))
	for _, key := range restoreKeys {
		readResources = append(readResources, fmt.Sprintf("%s/%s", bucketARN, key.Key))
	}
	policy, err := json.Marshal(struct {
		Version   string
		Statement []statement
	}{
		Version: "2012-10-17",
		Statement: []statement{
			{
				Sid:      "SourceCacheRead",
				Effect:   "Allow",
				Action:   []string{"s3:GetObject"},
				Resource: readResources,
			},
			{
				Sid:      "SourceCacheWrite",
				Effect:   "Allow",
				Action:   []string{"s3:PutObject", "s3:AbortMultipartUpload"},
				Resource: []string{fmt.Sprintf("%s/%s", bucketARN, saveKey.Key)},
			},
		},
	})
	return string(policy), errors.Wrap(err, "marshalling the policy")
}
