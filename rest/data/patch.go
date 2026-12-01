package data

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/user"
	restModel "github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/evergreen/units"
	"github.com/evergreen-ci/gimlet"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/anser/bsonutil"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
)

func ValidatePatchID(patchId string) error {
	if !mgobson.IsObjectIdHex(patchId) {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    fmt.Sprintf("patch ID '%s' is invalid because it is not an ObjectId", patchId),
		}
	}

	return nil
}

// FindPatchesByProject uses the service layer's patches type to query the backing database for
// the patches.
func FindPatchesByProject(ctx context.Context, projectId string, ts time.Time, limit int) ([]restModel.APIPatch, error) {
	apiPatches := []restModel.APIPatch{}
	id, err := model.GetIdForProject(ctx, projectId)
	if err != nil {
		return nil, errors.Wrapf(err, "fetching project '%s'", projectId)
	}
	patches, err := patch.Find(ctx, patch.PatchesByProject(id, ts, limit))
	if err != nil {
		return nil, errors.Wrapf(err, "fetching patches for project '%s'", id)
	}
	for _, p := range patches {
		apiPatch := restModel.APIPatch{}
		err = apiPatch.BuildFromService(ctx, p, &restModel.APIPatchArgs{
			IncludeProjectIdentifier: true,
			IncludeChildPatches:      true,
			IncludeVersionCost:       true,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "converting patch '%s' to API model", p.Id.Hex())
		}
		apiPatches = append(apiPatches, apiPatch)
	}

	return apiPatches, nil
}

// FindPatchById queries the backing database for the patch matching patchId.
func FindPatchById(ctx context.Context, patchId string) (*restModel.APIPatch, error) {
	if err := ValidatePatchID(patchId); err != nil {
		return nil, errors.WithStack(err)
	}

	p, err := patch.FindOneId(ctx, patchId)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("patch '%s' not found", patchId),
		}
	}

	apiPatch := restModel.APIPatch{}
	err = apiPatch.BuildFromService(ctx, *p, &restModel.APIPatchArgs{
		IncludeChildPatches:      true,
		IncludeProjectIdentifier: true,
		IncludeVersionCost:       true,
	})
	if err != nil {
		return nil, errors.Wrapf(err, "converting patch '%s' to API model", p.Id.Hex())
	}

	return &apiPatch, nil
}

// SetPatchActivated attempts to activate the patch and create a new version (if activated is set to true)
func SetPatchActivated(ctx context.Context, patchId string, user string, activated bool) error {
	p, err := patch.FindOne(ctx, patch.ById(mgobson.ObjectIdHex(patchId)))
	if err != nil {
		return err
	}
	if p == nil {
		return errors.Errorf("could not find patch '%s'", patchId)
	}
	err = p.SetActivation(ctx, activated)
	if err != nil {
		return err
	}
	if activated && p.Version == "" {
		requester := p.GetRequester()
		if _, err = model.FinalizePatch(ctx, p, requester, nil); err != nil {
			return errors.Wrapf(err, "finalizing patch '%s'", p.Id.Hex())
		}
		if requester == evergreen.PatchVersionRequester {
			grip.Info(ctx, message.Fields{
				"operation":     "patch creation",
				"message":       "finalized patch",
				"from":          "rest route",
				"patch_id":      p.Id,
				"variants":      p.BuildVariants,
				"tasks":         p.Tasks,
				"variant_tasks": p.VariantsTasks,
				"alias":         p.Alias,
			})
		}
		if p.IsGithubPRPatch() {
			job := units.NewGithubStatusUpdateJobForNewPatch(p.Id.Hex())
			q := evergreen.GetEnvironment().LocalQueue()
			if err := q.Put(ctx, job); err != nil {
				return errors.Wrap(err, "adding GitHub status update job to queue")
			}
		}
	}

	return model.SetVersionActivation(ctx, patchId, activated, user)
}

// UpdatePatchModule stores a module diff in GridFS and attaches it to the
// patch, replacing any existing diff for the module.
func UpdatePatchModule(ctx context.Context, patchId, moduleName, githash, patchContent string) error {
	p, err := patch.FindOneId(ctx, patchId)
	if err != nil {
		return err
	}
	if p == nil {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("patch '%s' not found", patchId),
		}
	}

	summaries, err := thirdparty.GetPatchSummaries(ctx, patchContent)
	if err != nil {
		return err
	}

	// write the patch content into a GridFS file under a new ObjectId.
	patchFileId := mgobson.NewObjectId().Hex()
	if err = db.WriteGridFile(ctx, patch.GridFSPrefix, patchFileId, strings.NewReader(patchContent)); err != nil {
		return errors.Wrap(err, "writing patch file to db")
	}

	return p.UpdateModulePatch(ctx, patch.ModulePatch{
		ModuleName: moduleName,
		Githash:    githash,
		PatchSet: patch.PatchSet{
			PatchFileId: patchFileId,
			Summary:     summaries,
		},
	})
}

// SetMergeQueueGitRefNotFound marks a merge queue patch's GitRefNotFound field.
func SetMergeQueueGitRefNotFound(ctx context.Context, versionId string) error {
	p, err := patch.FindOne(ctx, patch.ByVersion(versionId))
	if err != nil {
		return errors.Wrap(err, "finding patch by version")
	}
	if p == nil {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("patch for version '%s' not found", versionId),
		}
	}

	if !p.IsMergeQueuePatch() {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    "patch is not a merge queue patch",
		}
	}

	update := mgobson.M{
		"$set": mgobson.M{
			bsonutil.GetDottedKeyName(patch.GithubMergeDataKey, patch.GithubMergeGroupGitRefNotFoundKey): true,
		},
	}

	return patch.UpdateOne(ctx, mgobson.M{patch.IdKey: p.Id}, update)
}

// PermittedProjectsForUserPatches returns the project IDs the caller may see
// when listing patches authored by authorID. Callers may always list their own
// patches, and superusers may list anyone's; both return nil, meaning no
// project filter is applied. Otherwise the result is the caller's viewable
// project IDs, which is empty when the caller has no project access so that
// the listing fails closed.
func PermittedProjectsForUserPatches(ctx context.Context, usr *user.DBUser, authorID string) ([]string, error) {
	if usr.Username() == authorID {
		return nil, nil
	}
	if usr.HasPermission(ctx, gimlet.PermissionOpts{
		Resource:      evergreen.SuperUserPermissionsID,
		ResourceType:  evergreen.SuperUserResourceType,
		Permission:    evergreen.PermissionProjectCreate,
		RequiredLevel: evergreen.ProjectCreate.Value,
	}) {
		return nil, nil
	}

	projectIDs, err := usr.GetViewableProjects(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "getting viewable projects")
	}
	if projectIDs == nil {
		projectIDs = []string{}
	}
	return projectIDs, nil
}

// FindPatchesByUser finds patches for the input user as ordered by creation time.
// If projectIDs is non-nil, only patches belonging to those projects are returned;
// an empty non-nil slice matches nothing.
func FindPatchesByUser(ctx context.Context, user string, ts time.Time, limit int, projectIDs []string) ([]restModel.APIPatch, error) {
	patches, err := patch.Find(ctx, patch.ByUserPaginated(user, ts, limit, projectIDs))
	if err != nil {
		return nil, errors.Wrapf(err, "fetching patches for user '%s'", user)
	}
	apiPatches := []restModel.APIPatch{}
	for _, p := range patches {
		apiPatch := restModel.APIPatch{}
		err = apiPatch.BuildFromService(ctx, p, &restModel.APIPatchArgs{
			IncludeProjectIdentifier: true,
			IncludeChildPatches:      true,
			IncludeVersionCost:       true,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "converting patch '%s' to API model", p.Id.Hex())
		}
		apiPatches = append(apiPatches, apiPatch)
	}

	return apiPatches, nil
}

// AbortPatchesFromPullRequest aborts patches with the same PR Number,
// in the same repository, at the pull request's close time. This returns
// whether or not one of the GitHub patches is a commit queue item and is
// currently merging the PR.
func AbortPatchesFromPullRequest(ctx context.Context, event *github.PullRequestEvent) error {
	owner, repo, err := verifyPullRequestEventForAbort(event)
	if err != nil {
		return errors.Wrap(err, "verifying pull request event for abort")
	}

	if err = model.AbortPatchesWithGithubPatchData(ctx, event.PullRequest.GetClosedAt().Time, true, "", owner, repo, *event.Number); err != nil {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    errors.Wrap(err, "aborting patches").Error(),
		}
	}

	return nil
}

// GetRawPatches fetches the raw patches for a patch.
func GetRawPatches(ctx context.Context, patchID string) (*restModel.APIRawPatch, error) {
	patchDoc, err := patch.FindOneId(ctx, patchID)
	if err != nil {
		return nil, gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    errors.Wrapf(err, "finding patch '%s'", patchID).Error(),
		}
	}
	if patchDoc == nil {
		return nil, gimlet.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Message:    fmt.Sprintf("patch '%s' not found", patchID),
		}
	}

	if err = patchDoc.FetchPatchFiles(ctx); err != nil {
		return nil, gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    errors.Wrap(err, "getting patch contents").Error(),
		}
	}
	var rawPatch restModel.APIRawPatch
	for _, raw := range patchDoc.Patches {
		module := restModel.APIRawModule{
			Name:    raw.ModuleName,
			Diff:    raw.PatchSet.Patch,
			Githash: raw.Githash,
		}
		if raw.ModuleName == "" {
			rawPatch.Patch = module
		} else {
			rawPatch.RawModules = append(rawPatch.RawModules, module)
		}
	}
	if rawPatch.Patch.Githash == "" {
		// If there aren't any changes for the base project, we should still add this to the list,
		// using the patch githash.
		rawPatch.Patch.Githash = patchDoc.Githash
	}

	for _, lmi := range patchDoc.LocalModuleIncludes {
		rawPatch.LocalModuleIncludes = append(rawPatch.LocalModuleIncludes, restModel.APILocalModuleInclude{
			Module:      lmi.Module,
			FileName:    lmi.FileName,
			FileContent: lmi.FileContent,
		})
	}

	return &rawPatch, nil
}

func verifyPullRequestEventForAbort(event *github.PullRequestEvent) (string, string, error) {
	if event.Number == nil || event.Repo == nil ||
		event.Repo.FullName == nil || event.PullRequest == nil ||
		event.PullRequest.ClosedAt == nil {
		return "", "", gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    "pull request data is malformed",
		}
	}

	baseRepo := strings.Split(*event.Repo.FullName, "/")
	if len(baseRepo) != 2 {
		return "", "", gimlet.ErrorResponse{
			StatusCode: http.StatusBadRequest,
			Message:    "repository name is invalid",
		}
	}

	return baseRepo[0], baseRepo[1], nil
}
