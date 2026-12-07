package route

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	dbModel "github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/build"
	"github.com/evergreen-ci/evergreen/model/manifest"
	"github.com/evergreen-ci/evergreen/model/task"
	restModel "github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/pkg/errors"
	"go.mongodb.org/mongo-driver/bson"
)

const versionManifestProofHistoryLimit = 20

////////////////////////////////////////////////////////////////////////
//
// GET /rest/v2/versions/{version_id}

type versionHandler struct {
	versionId string
}

func makeGetVersionByID() gimlet.RouteHandler {
	return &versionHandler{}
}

// Factory creates an instance of the handler.
//
//	@Summary		Fetch version by ID
//	@Description	Fetches a single version using its ID
//	@Tags			versions
//	@Router			/versions/{version_id} [get]
//	@Security		Api-User || Api-Key
//	@Param			version_id	path		string	true	"version ID"
//	@Success		200			{object}	model.APIVersion
func (vh *versionHandler) Factory() gimlet.RouteHandler {
	return &versionHandler{}
}

// ParseAndValidate fetches the versionId from the http request.
func (vh *versionHandler) Parse(ctx context.Context, r *http.Request) error {
	vh.versionId = gimlet.GetVars(r)["version_id"]

	if vh.versionId == "" {
		return errors.New("missing version ID")
	}

	return nil
}

// Execute calls the data model.VersionFindOneId function and returns the version
// from the provider.
func (vh *versionHandler) Run(ctx context.Context) gimlet.Responder {
	foundVersion, err := dbModel.VersionFindOneIdWithBuildVariants(ctx, vh.versionId)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding version '%s'", vh.versionId))
	}
	if foundVersion == nil {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("version '%s' not found", vh.versionId),
		})
	}

	versionModel := &restModel.APIVersion{}
	versionModel.BuildFromService(ctx, *foundVersion)
	return gimlet.NewJSONResponse(versionModel)
}

////////////////////////////////////////////////////////////////////////
//
// PATCH /rest/v2/versions/{version_id}

type versionPatchHandler struct {
	// Will activate the version if true and deactivate if false.
	Activated *bool `json:"activated" validate:"required"`

	versionId string
}

func makePatchVersion() gimlet.RouteHandler {
	return &versionPatchHandler{}
}

// Factory creates an instance of the handler.
//
//	@Summary		Activate or deactivate a version
//	@Description	Activate or deactivates a given version. Does not return the version.
//	@Tags			versions
//	@Router			/versions/{version_id} [patch]
//	@Security		Api-User || Api-Key
//	@Param			version_id	path	string				true	"the version ID"
//	@Param			{object}	body	versionPatchHandler	true	"parameters"
//	@Success		200
func (vh *versionPatchHandler) Factory() gimlet.RouteHandler {
	return &versionPatchHandler{}
}

// Parse fetches the versionId from the http request.
func (vh *versionPatchHandler) Parse(ctx context.Context, r *http.Request) error {
	if err := utility.ReadJSON(r.Body, vh); err != nil {
		return errors.Wrap(err, "reading body")
	}
	if vh.Activated == nil {
		return gimlet.ErrorResponse{
			Message:    "Must set 'activated'",
			StatusCode: http.StatusBadRequest,
		}
	}

	vh.versionId = gimlet.GetVars(r)["version_id"]
	if vh.versionId == "" {
		return errors.New("missing version id")
	}
	return nil
}

// Run calls the data model.SetVersionActivation function
func (vh *versionPatchHandler) Run(ctx context.Context) gimlet.Responder {
	u := MustHaveUser(ctx)
	if err := dbModel.SetVersionActivation(ctx, vh.versionId, utility.FromBoolPtr(vh.Activated), u.Id); err != nil {
		state := "inactive"
		if utility.FromBoolPtr(vh.Activated) {
			state = "active"
		}
		return gimlet.MakeJSONErrorResponder(
			errors.Wrapf(err, "marking version '%v' as '%v'", vh.versionId, state),
		)
	}
	return gimlet.NewJSONResponse(struct{}{})
}

////////////////////////////////////////////////////////////////////////
//
// GET /rest/v2/versions/{version_id}/builds

// buildsForVersionHandler is a RequestHandler for fetching all builds for a version
type buildsForVersionHandler struct {
	versionId       string
	variant         string
	includeTaskInfo bool
	env             evergreen.Environment
}

func makeGetVersionBuilds(env evergreen.Environment) gimlet.RouteHandler {
	return &buildsForVersionHandler{env: env}
}

// Factory creates an instance of the handler.
//
//	@Summary		Get builds from a version
//	@Description	Fetches a list of builds associated with a version
//	@Tags			builds
//	@Router			/versions/{version_id}/builds [get]
//	@Security		Api-User || Api-Key
//	@Param			version_id			path	string	true	"the version ID"
//	@Param			variant				query	string	false	"Only return the build with this variant (using Distro identifier)."
//	@Param			include_task_info	query	string	false	"if set, include additional information about tasks in each build (this is expensive)"
//	@Success		200					{array}	model.APIBuild
func (h *buildsForVersionHandler) Factory() gimlet.RouteHandler {
	return &buildsForVersionHandler{env: h.env}
}

// ParseAndValidate fetches the versionId from the http request.
func (h *buildsForVersionHandler) Parse(ctx context.Context, r *http.Request) error {
	h.versionId = gimlet.GetVars(r)["version_id"]

	if h.versionId == "" {
		return errors.New("missing version ID")
	}
	vars := r.URL.Query()
	h.variant = vars.Get("variant")
	includeTaskInfoStr := vars.Get("include_task_info")
	if includeTaskInfoStr != "" {
		includeTaskInfo, err := strconv.ParseBool(includeTaskInfoStr)
		if err != nil {
			return errors.Wrap(err, "invalid include_task_info parameter")
		}
		h.includeTaskInfo = includeTaskInfo
	}
	return nil
}

// Run returns the variants for a version, filtered by variant if specified.
func (h *buildsForVersionHandler) Run(ctx context.Context) gimlet.Responder {
	var builds []build.Build
	var err error

	if h.variant == "" {
		builds, err = build.Find(ctx, build.ByVersion(h.versionId))
	} else {
		builds, err = build.Find(ctx, build.ByVersionAndVariant(h.versionId, h.variant))
	}
	if err != nil {
		return gimlet.NewJSONInternalErrorResponse(errors.Wrap(err, "getting builds"))
	}

	v, err := dbModel.VersionFindOneId(ctx, h.versionId)
	if err != nil {
		return gimlet.NewJSONInternalErrorResponse(errors.Wrapf(err, "getting version '%s'", h.versionId))
	}
	var pp *dbModel.ParserProject
	if v != nil {
		pp, err = dbModel.ParserProjectFindOneByID(ctx, h.env.Settings(), v.ProjectStorageMethod, v.Id)
		if err != nil {
			return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "getting project info"))
		}
	}

	buildModels := []restModel.APIBuild{}
	for _, b := range builds {
		buildModel := restModel.APIBuild{}
		buildModel.BuildFromService(ctx, b, pp)
		if h.includeTaskInfo {
			if err := setBuildTaskCache(ctx, &b, &buildModel); err != nil {
				return gimlet.NewJSONInternalErrorResponse(errors.Wrapf(err, "setting task cache for build '%s'", b.Id))
			}
		}
		buildModels = append(buildModels, buildModel)
	}
	return gimlet.NewJSONResponse(buildModels)
}

// versionAbortHandler is a RequestHandler for aborting all tasks of a version.
type versionAbortHandler struct {
	versionId string
	userId    string
}

func makeAbortVersion() gimlet.RouteHandler {
	return &versionAbortHandler{}
}

// Factory creates an instance of the handler.
//
//	@Summary		Abort a version
//	@Description	Aborts a single version using its ID then returns the version
//	@Tags			versions
//	@Router			/versions/{version_id}/abort [post]
//	@Security		Api-User || Api-Key
//	@Param			version_id	path		string	true	"version ID"
//	@Success		200			{object}	model.APIVersion
func (h *versionAbortHandler) Factory() gimlet.RouteHandler {
	return &versionAbortHandler{}
}

// ParseAndValidate fetches the versionId from the http request.
func (h *versionAbortHandler) Parse(ctx context.Context, r *http.Request) error {
	h.versionId = gimlet.GetVars(r)["version_id"]

	if h.versionId == "" {
		return errors.New("missing version ID")
	}

	if u := gimlet.GetUser(ctx); u != nil {
		h.userId = u.Username()
	}

	return nil
}

// Execute calls the data AbortVersionTasks function to abort all tasks of a version.
func (h *versionAbortHandler) Run(ctx context.Context) gimlet.Responder {
	if err := task.AbortVersionTasks(ctx, h.versionId, task.AbortInfo{User: h.userId}); err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "aborting version '%s'", h.versionId))
	}

	foundVersion, err := dbModel.VersionFindOneIdWithBuildVariants(ctx, h.versionId)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding version '%s'", h.versionId))
	}
	if foundVersion == nil {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("version '%s' not found", h.versionId),
		})
	}

	versionModel := &restModel.APIVersion{}
	versionModel.BuildFromService(ctx, *foundVersion)
	return gimlet.NewJSONResponse(versionModel)
}

// versionRestartHandler is a RequestHandler for restarting all completed tasks
// of a version.
type versionRestartHandler struct {
	versionId string
}

func makeRestartVersion() gimlet.RouteHandler {
	return &versionRestartHandler{}
}

// Factory creates an instance of the handler.
//
//	@Summary		Restart a version
//	@Description	Restarts a single version using its ID then returns the version
//	@Tags			versions
//	@Router			/versions/{version_id}/restart [post]
//	@Security		Api-User || Api-Key
//	@Param			version_id	path		string	true	"version ID"
//	@Success		200			{object}	model.APIVersion
func (h *versionRestartHandler) Factory() gimlet.RouteHandler {
	return &versionRestartHandler{}
}

// ParseAndValidate fetches the versionId from the http request.
func (h *versionRestartHandler) Parse(ctx context.Context, r *http.Request) error {
	h.versionId = gimlet.GetVars(r)["version_id"]

	if h.versionId == "" {
		return errors.New("missing version ID")
	}

	return nil
}

// Execute calls the data RestartVersion function to restart completed tasks of a version.
func (h *versionRestartHandler) Run(ctx context.Context) gimlet.Responder {
	if resp := rejectMergeQueueVersionRestart(ctx, h.versionId); resp != nil {
		return resp
	}
	// RestartAction the version
	err := dbModel.RestartVersion(ctx, h.versionId, nil, true, MustHaveUser(ctx).Id)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "restarting tasks in version '%s'", h.versionId))
	}

	// Find the version to return updated status.
	foundVersion, err := dbModel.VersionFindOneId(ctx, h.versionId)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding version '%s'", h.versionId))
	}
	if foundVersion == nil {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("version '%s' not found", h.versionId),
		})
	}

	versionModel := &restModel.APIVersion{}
	versionModel.BuildFromService(ctx, *foundVersion)
	return gimlet.NewJSONResponse(versionModel)
}

// rejectMergeQueueVersionRestart returns an error responder if the version is a
// merge queue run, whose tasks can't be manually restarted.
func rejectMergeQueueVersionRestart(ctx context.Context, versionID string) gimlet.Responder {
	requester, err := dbModel.GetVersionRequester(ctx, versionID)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "getting requester for version '%s'", versionID))
	}
	if evergreen.IsGithubMergeQueueRequester(requester) {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    fmt.Sprintf("merge queue patch '%s' cannot be manually restarted", versionID),
		})
	}
	return nil
}

////////////////////////////////////////////////////////////////////////
//
// POST /rest/v2/versions/{version_id}/activate_tasks

type versionActivateTasksHandler struct {
	Variants []versionVariant `json:"variants" validate:"required"`

	versionId string
}

// versionVariant is named for the route it serves rather than just "variant"
// because it appears in the generated OpenAPI spec alongside patchVariant.
// Names that differ only by case collide when clients are generated from the
// spec, silently dropping endpoints. See DEVPROD-42404.
type versionVariant struct {
	Name  string   `json:"name"`
	Tasks []string `json:"tasks"`
}

func makeActivateVersionTasks() gimlet.RouteHandler {
	return &versionActivateTasksHandler{}
}

// @Summary		Activate specific tasks for a version
// @Description	Activates specified tasks for the given build variants in a version
// @Tags			versions
// @Router			/versions/{version_id}/activate_tasks [post]
// @Security		Api-User || Api-Key
// @Param			version_id	path		string						true	"the version ID"
// @Param			{object}	body		versionActivateTasksHandler	true	"variant and task combinations to activate"
// @Success		200			{object}	model.APIVersion
func (h *versionActivateTasksHandler) Factory() gimlet.RouteHandler {
	return &versionActivateTasksHandler{}
}

// Parse fetches the versionId from the http request and parses the request body.
func (h *versionActivateTasksHandler) Parse(ctx context.Context, r *http.Request) error {
	if err := utility.ReadJSON(r.Body, h); err != nil {
		return errors.Wrap(err, "reading request body")
	}

	if len(h.Variants) == 0 {
		return gimlet.ErrorResponse{
			Message:    "Must provide at least one variant task combination",
			StatusCode: http.StatusBadRequest,
		}
	}

	h.versionId = gimlet.GetVars(r)["version_id"]
	if h.versionId == "" {
		return errors.New("missing version ID")
	}

	return nil
}

// Run activates the specified tasks for the given version.
func (h *versionActivateTasksHandler) Run(ctx context.Context) gimlet.Responder {
	version, err := dbModel.VersionFindOneId(ctx, h.versionId)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding version '%s'", h.versionId))
	}
	if version == nil {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("version '%s' not found", h.versionId),
		})
	}

	user := MustHaveUser(ctx)
	caller := user.Username()

	var tasksToActivate []task.Task
	for _, vt := range h.Variants {
		query := task.ByVersion(h.versionId)
		query[task.BuildVariantKey] = vt.Name
		query[task.DisplayNameKey] = bson.M{"$in": vt.Tasks}
		query[task.ActivatedKey] = false

		tasks, err := task.FindAll(ctx, db.Query(query))
		if err != nil {
			return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding tasks for variant '%s'", vt.Name))
		}

		tasksToActivate = append(tasksToActivate, tasks...)
	}

	if len(tasksToActivate) == 0 {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    "No inactive tasks found matching the specified variant/task combinations",
		})
	}

	if err := dbModel.SetActiveState(ctx, caller, true, tasksToActivate...); err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrap(err, "activating tasks"))
	}

	version, err = dbModel.VersionFindOneIdWithBuildVariants(ctx, h.versionId)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding updated version '%s'", h.versionId))
	}

	if version == nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "version '%s' not found", h.versionId))
	}

	versionModel := &restModel.APIVersion{}
	versionModel.BuildFromService(ctx, *version)
	return gimlet.NewJSONResponse(versionModel)
}

// GET /rest/v2/versions/{version_id}/manifest

type versionManifestGetHandler struct {
	versionId string
}

func makeGetVersionManifest() gimlet.RouteHandler {
	return &versionManifestGetHandler{}
}

// Factory creates an instance of the handler.
//
//	@Summary		Fetch manifest by version ID
//	@Description	Fetches the manifest by its version ID
//	@Tags			manifests
//	@Router			/versions/{version_id}/manifest [get]
//	@Security		Api-User || Api-Key
//	@Param			version_id	path		string	true	"version ID"
//	@Success		200			{object}	model.APIManifest
func (h *versionManifestGetHandler) Factory() gimlet.RouteHandler {
	return &versionManifestGetHandler{}
}

// ParseAndValidate fetches the versionId from the http request.
func (h *versionManifestGetHandler) Parse(ctx context.Context, r *http.Request) error {
	h.versionId = gimlet.GetVars(r)["version_id"]
	if h.versionId == "" {
		return errors.New("missing version ID")
	}
	return nil
}

func (h *versionManifestGetHandler) Run(ctx context.Context) gimlet.Responder {
	v, err := dbModel.VersionFindOneId(ctx, h.versionId)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding version '%s'", h.versionId))
	}
	if v == nil {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("version '%s' not found", h.versionId),
		})
	}

	mfst, err := manifest.FindFromVersion(ctx, v.Id, v.Identifier, v.Revision, v.Requester)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding manifest for version '%s'", h.versionId))
	}
	if mfst == nil {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("manifest for version '%s' not found", h.versionId),
		})
	}

	apiMfst := &restModel.APIManifest{}
	apiMfst.BuildFromService(mfst)
	return gimlet.NewJSONResponse(apiMfst)
}

// GET /rest/v2/versions/{version_id}/manifest/proof

type versionManifestProofGetHandler struct {
	versionId string
}

type versionManifestProofResponse struct {
	BeforePrevious *versionManifestProofVersion  `json:"before_previous" extensions:"x-nullable"`
	Previous       *versionManifestProofSnapshot `json:"previous" extensions:"x-nullable"`
	Current        *versionManifestProofSnapshot `json:"current" extensions:"!x-nullable"`
	Next           *versionManifestProofSnapshot `json:"next" extensions:"x-nullable"`
}

type versionManifestProofSnapshot struct {
	VersionID              string                       `json:"version_id"`
	Project                string                       `json:"project"`
	Requester              string                       `json:"requester"`
	Order                  int                          `json:"order"`
	CreateTime             time.Time                    `json:"create_time"`
	IngestTime             time.Time                    `json:"ingest_time"`
	ProjectRevision        string                       `json:"project_revision"`
	ProjectRevisionChanged bool                         `json:"project_revision_changed"`
	HasComparison          bool                         `json:"has_comparison"`
	ManifestFound          bool                         `json:"manifest_found"`
	Modules                []versionManifestProofModule `json:"modules" extensions:"!x-nullable"`
}

type versionManifestProofVersion struct {
	VersionID       string    `json:"version_id"`
	Project         string    `json:"project"`
	Requester       string    `json:"requester"`
	Order           int       `json:"order"`
	CreateTime      time.Time `json:"create_time"`
	IngestTime      time.Time `json:"ingest_time"`
	ProjectRevision string    `json:"project_revision"`
}

type versionManifestProofModule struct {
	Name     *string `json:"name" extensions:"!x-nullable"`
	Owner    *string `json:"owner" extensions:"!x-nullable"`
	Repo     *string `json:"repo" extensions:"!x-nullable"`
	Branch   *string `json:"branch" extensions:"!x-nullable"`
	Revision *string `json:"revision" extensions:"!x-nullable"`
	URL      *string `json:"url" extensions:"!x-nullable"`
	Changed  bool    `json:"changed"`
}

func makeGetVersionManifestProof() gimlet.RouteHandler {
	return &versionManifestProofGetHandler{}
}

// Factory creates an instance of the handler.
//
//	@Summary		Fetch version manifest proof by version ID
//	@Description	Fetches previous/current/next version revisions and module pins for comparing manifest movement.
//	@Tags			manifests
//	@Router			/versions/{version_id}/manifest/proof [get]
//	@Security		Api-User || Api-Key
//	@Param			version_id	path		string	true	"version ID"
//	@Success		200			{object}	versionManifestProofResponse
func (h *versionManifestProofGetHandler) Factory() gimlet.RouteHandler {
	return &versionManifestProofGetHandler{}
}

func (h *versionManifestProofGetHandler) Parse(ctx context.Context, r *http.Request) error {
	h.versionId = gimlet.GetVars(r)["version_id"]
	if h.versionId == "" {
		return errors.New("missing version ID")
	}
	return nil
}

func (h *versionManifestProofGetHandler) Run(ctx context.Context) gimlet.Responder {
	current, err := dbModel.VersionFindOneId(ctx, h.versionId)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding version '%s'", h.versionId))
	}
	if current == nil {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("version '%s' not found", h.versionId),
		})
	}

	previous, err := findPreviousSystemVersion(ctx, current.Identifier, current.RevisionOrderNumber)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding previous version for version '%s'", h.versionId))
	}
	var previousPrevious *dbModel.Version
	if previous != nil {
		previousPrevious, err = findPreviousSystemVersion(ctx, previous.Identifier, previous.RevisionOrderNumber)
		if err != nil {
			return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding version before previous version '%s'", previous.Id))
		}
	}
	next, err := findNextSystemVersion(ctx, current.Identifier, current.RevisionOrderNumber)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding next version for version '%s'", h.versionId))
	}

	currentManifest, err := findManifestForProof(ctx, current)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding manifest for version '%s'", current.Id))
	}
	var previousManifest *manifest.Manifest
	if previous != nil {
		previousManifest, err = findManifestForProof(ctx, previous)
		if err != nil {
			return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding manifest for previous version '%s'", previous.Id))
		}
	}
	var previousPreviousManifest *manifest.Manifest
	if previousPrevious != nil {
		previousPreviousManifest, err = findManifestForProof(ctx, previousPrevious)
		if err != nil {
			return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding manifest for version before previous version '%s'", previousPrevious.Id))
		}
	}
	var nextManifest *manifest.Manifest
	if next != nil {
		nextManifest, err = findManifestForProof(ctx, next)
		if err != nil {
			return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding manifest for next version '%s'", next.Id))
		}
	}

	response := &versionManifestProofResponse{
		BeforePrevious: buildManifestProofVersion(previousPrevious),
		Current:        buildManifestProofSnapshot(current, currentManifest, previous, previousManifest),
	}
	if previous != nil {
		response.Previous = buildManifestProofSnapshot(previous, previousManifest, previousPrevious, previousPreviousManifest)
	}
	if next != nil {
		response.Next = buildManifestProofSnapshot(next, nextManifest, current, currentManifest)
	}

	return gimlet.NewJSONResponse(response)
}

// GET /rest/v2/versions/{version_id}/manifest/proof/history

type versionManifestProofHistoryGetHandler struct {
	versionId string
}

type versionManifestProofHistoryResponse struct {
	Versions []versionManifestProofHistoryItem `json:"versions" extensions:"!x-nullable"`
}

type versionManifestProofHistoryItem struct {
	Version                *versionManifestProofSnapshot `json:"version" extensions:"!x-nullable"`
	OnlyOneRevisionChanged bool                          `json:"only_one_revision_changed"`
	ChangedRevisionCount   int                           `json:"changed_revision_count"`
	// ModulesChanged is true when a module was added or removed between this
	// version and the previous one. Membership changes are reported separately
	// and do not count toward ChangedRevisionCount. Omitted when false.
	ModulesChanged bool `json:"modules_changed,omitzero"`
}

func makeGetVersionManifestProofHistory() gimlet.RouteHandler {
	return &versionManifestProofHistoryGetHandler{}
}

// Factory creates an instance of the handler.
//
//	@Summary		Fetch version manifest proof history by version ID
//	@Description	Checks whether each recent system version changed exactly one project or module commit revision. Module add/remove is reported separately via modules_changed (omitted when false) and does not count as a revision change. This is for projects that use modules with project triggers on all modules.
//	@Tags			manifests
//	@Router			/versions/{version_id}/manifest/proof/history [get]
//	@Security		Api-User || Api-Key
//	@Param			version_id	path		string	true	"version ID"
//	@Success		200			{object}	versionManifestProofHistoryResponse
func (h *versionManifestProofHistoryGetHandler) Factory() gimlet.RouteHandler {
	return &versionManifestProofHistoryGetHandler{}
}

func (h *versionManifestProofHistoryGetHandler) Parse(ctx context.Context, r *http.Request) error {
	h.versionId = gimlet.GetVars(r)["version_id"]
	if h.versionId == "" {
		return errors.New("missing version ID")
	}
	return nil
}

func (h *versionManifestProofHistoryGetHandler) Run(ctx context.Context) gimlet.Responder {
	current, err := dbModel.VersionFindOneId(ctx, h.versionId)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding version '%s'", h.versionId))
	}
	if current == nil {
		return gimlet.MakeJSONErrorResponder(gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("version '%s' not found", h.versionId),
		})
	}

	previousVersions, err := findSystemVersionHistory(ctx, current.Identifier, current.RevisionOrderNumber, versionManifestProofHistoryLimit)
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding proof history versions for version '%s'", h.versionId))
	}

	versions := make([]dbModel.Version, 0, len(previousVersions)+1)
	versions = append(versions, *current)
	versions = append(versions, previousVersions...)

	manifestIDs := make([]string, 0, len(versions))
	for i := range versions {
		manifestIDs = append(manifestIDs, versions[i].Id)
	}
	foundManifests, err := manifest.Find(ctx, manifest.ByIds(manifestIDs))
	if err != nil {
		return gimlet.MakeJSONInternalErrorResponder(errors.Wrapf(err, "finding manifests for proof history version '%s'", h.versionId))
	}
	manifests := make(map[string]*manifest.Manifest, len(foundManifests))
	for i := range foundManifests {
		manifests[foundManifests[i].Id] = &foundManifests[i]
	}

	numVersionsToReturn := min(len(versions), versionManifestProofHistoryLimit)

	response := &versionManifestProofHistoryResponse{
		Versions: []versionManifestProofHistoryItem{},
	}
	for i := range numVersionsToReturn {
		var comparisonVersion *dbModel.Version
		var comparisonManifest *manifest.Manifest
		if i+1 < len(versions) {
			comparisonVersion = &versions[i+1]
			comparisonManifest = manifests[comparisonVersion.Id]
		}

		diff := compareProofRevisions(&versions[i], manifests[versions[i].Id], comparisonVersion, comparisonManifest)
		response.Versions = append(response.Versions, versionManifestProofHistoryItem{
			Version:                buildManifestProofSnapshot(&versions[i], manifests[versions[i].Id], comparisonVersion, comparisonManifest),
			OnlyOneRevisionChanged: diff.changedRevisionCount == 1,
			ChangedRevisionCount:   diff.changedRevisionCount,
			ModulesChanged:         diff.modulesChanged,
		})
	}

	return gimlet.NewJSONResponse(response)
}

func findPreviousSystemVersion(ctx context.Context, project string, order int) (*dbModel.Version, error) {
	return findAdjacentSystemVersion(ctx, project, order, "$lt", "-"+dbModel.VersionRevisionOrderNumberKey)
}

func findNextSystemVersion(ctx context.Context, project string, order int) (*dbModel.Version, error) {
	return findAdjacentSystemVersion(ctx, project, order, "$gt", dbModel.VersionRevisionOrderNumberKey)
}

func findAdjacentSystemVersion(ctx context.Context, project string, order int, comparisonOperator, sortKey string) (*dbModel.Version, error) {
	return dbModel.VersionFindOne(ctx, db.Query(bson.M{
		dbModel.VersionIdentifierKey: project,
		dbModel.VersionRevisionOrderNumberKey: bson.M{
			comparisonOperator: order,
		},
		dbModel.VersionRequesterKey: bson.M{
			"$in": evergreen.SystemVersionRequesterTypes,
		},
	}).Sort([]string{sortKey}).WithoutFields(dbModel.VersionBuildVariantsKey))
}

func findSystemVersionHistory(ctx context.Context, project string, order, limit int) ([]dbModel.Version, error) {
	return dbModel.VersionFind(ctx, db.Query(bson.M{
		dbModel.VersionIdentifierKey: project,
		dbModel.VersionRevisionOrderNumberKey: bson.M{
			"$lt": order,
		},
		dbModel.VersionRequesterKey: bson.M{
			"$in": evergreen.SystemVersionRequesterTypes,
		},
	}).Sort([]string{"-" + dbModel.VersionRevisionOrderNumberKey}).Limit(limit).WithoutFields(dbModel.VersionBuildVariantsKey))
}

func findManifestForProof(ctx context.Context, v *dbModel.Version) (*manifest.Manifest, error) {
	if v == nil {
		return nil, nil
	}
	return manifest.FindFromVersion(ctx, v.Id, v.Identifier, v.Revision, v.Requester)
}

func buildManifestProofVersion(v *dbModel.Version) *versionManifestProofVersion {
	if v == nil {
		return nil
	}
	return &versionManifestProofVersion{
		VersionID:       v.Id,
		Project:         v.Identifier,
		Requester:       v.Requester,
		Order:           v.RevisionOrderNumber,
		CreateTime:      v.CreateTime,
		IngestTime:      v.IngestTime,
		ProjectRevision: v.Revision,
	}
}

func buildManifestProofSnapshot(v *dbModel.Version, mfst *manifest.Manifest, comparisonVersion *dbModel.Version, comparisonManifest *manifest.Manifest) *versionManifestProofSnapshot {
	snapshot := &versionManifestProofSnapshot{
		VersionID:       v.Id,
		Project:         v.Identifier,
		Requester:       v.Requester,
		Order:           v.RevisionOrderNumber,
		CreateTime:      v.CreateTime,
		IngestTime:      v.IngestTime,
		ProjectRevision: v.Revision,
		HasComparison:   comparisonVersion != nil,
		ManifestFound:   mfst != nil,
		Modules:         []versionManifestProofModule{},
	}
	if comparisonVersion != nil {
		snapshot.ProjectRevisionChanged = v.Revision != comparisonVersion.Revision
	}
	if mfst == nil {
		return snapshot
	}

	moduleNames := make([]string, 0, len(mfst.Modules))
	for moduleName := range mfst.Modules {
		moduleNames = append(moduleNames, moduleName)
	}
	sort.Strings(moduleNames)

	for _, moduleName := range moduleNames {
		mfstModule := mfst.Modules[moduleName]
		if mfstModule == nil {
			continue
		}
		proofModule := versionManifestProofModule{
			Name:     utility.ToStringPtr(moduleName),
			Branch:   utility.ToStringPtr(mfstModule.Branch),
			Repo:     utility.ToStringPtr(mfstModule.Repo),
			Revision: utility.ToStringPtr(mfstModule.Revision),
			Owner:    utility.ToStringPtr(mfstModule.Owner),
			URL:      utility.ToStringPtr(mfstModule.URL),
		}
		if comparisonManifest != nil {
			comparisonModule, ok := comparisonManifest.Modules[moduleName]
			proofModule.Changed = !ok || comparisonModule == nil || comparisonModule.Revision != mfstModule.Revision
		}
		snapshot.Modules = append(snapshot.Modules, proofModule)
	}

	return snapshot
}

type proofRevisionDiff struct {
	changedRevisionCount int
	modulesChanged       bool
}

// compareProofRevisions counts project/module commit revision changes between
// two versions. A module appearing or disappearing sets modulesChanged but does
// not increment changedRevisionCount; only shared modules with differing
// revisions count as a commit change.
func compareProofRevisions(v *dbModel.Version, mfst *manifest.Manifest, comparisonVersion *dbModel.Version, comparisonManifest *manifest.Manifest) proofRevisionDiff {
	if v == nil || comparisonVersion == nil {
		return proofRevisionDiff{}
	}

	diff := proofRevisionDiff{}
	if v.Revision != comparisonVersion.Revision {
		diff.changedRevisionCount++
	}
	if mfst == nil || comparisonManifest == nil {
		return diff
	}

	moduleNames := map[string]struct{}{}
	for moduleName, module := range mfst.Modules {
		if module != nil {
			moduleNames[moduleName] = struct{}{}
		}
	}
	for moduleName, module := range comparisonManifest.Modules {
		if module != nil {
			moduleNames[moduleName] = struct{}{}
		}
	}

	for moduleName := range moduleNames {
		module := mfst.Modules[moduleName]
		comparisonModule := comparisonManifest.Modules[moduleName]
		if module == nil || comparisonModule == nil {
			diff.modulesChanged = true
			continue
		}
		if module.Revision != comparisonModule.Revision {
			diff.changedRevisionCount++
		}
	}

	return diff
}
