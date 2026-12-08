package units

import (
	"context"
	"net/http"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/gimlet"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// SchedulePatch schedules a patch. It returns an error and an HTTP status code.
func SchedulePatch(ctx context.Context, env evergreen.Environment, patchId string, version *model.Version, patchUpdateReq model.PatchUpdate, translatedProject *model.Project) (int, error) {
	ctx, span := tracer.Start(ctx, "schedule-patch", trace.WithAttributes(
		attribute.String(evergreen.PatchIDOtelAttribute, patchId),
	))
	defer span.End()

	var err error
	p, err := patch.FindOneId(ctx, patchId)
	if err != nil {
		return http.StatusInternalServerError, errors.Wrapf(err, "loading patch '%s'", patchId)
	}
	if p == nil {
		return http.StatusBadRequest, errors.Errorf("patch '%s' not found", patchId)
	}
	span.SetAttributes(
		attribute.String(evergreen.ProjectIDOtelAttribute, p.Project),
		attribute.String(evergreen.VersionRequesterOtelAttribute, p.GetRequester()),
		attribute.Bool(evergreen.PatchIsFinalizeOtelAttribute, p.Version == ""),
		attribute.Bool(evergreen.PatchIsGithubPROtelAttribute, p.IsGithubPRPatch()),
	)

	if p.GetRequester() == evergreen.GithubMergeRequester {
		return http.StatusBadRequest, errors.New("can't schedule merge queue patch")
	}
	projectRef, err := model.FindMergedProjectRef(ctx, p.Project, p.Version, true)
	if err != nil {
		return http.StatusInternalServerError, errors.Wrapf(err, "finding project ref '%s' for version '%s'", p.Project, p.Version)
	}
	if projectRef == nil {
		return http.StatusInternalServerError, errors.Errorf("project '%s' for version '%s' not found", p.Project, p.Version)
	}

	project, statusCode, err := model.ConfigurePatch(ctx, env.Settings(), p, version, projectRef, patchUpdateReq, translatedProject)
	if err != nil {
		return statusCode, err
	}
	if p.Version != "" { // if the version already exists, no more to do
		return http.StatusOK, nil
	}

	// Prevent the caller from interrupting the db operations here.
	newCxt := context.WithoutCancel(ctx)
	// Process additional patch trigger aliases added via UI.
	// Child patches created with the CLI --trigger-alias flag go through a separate flow, so ensure that new child patches are also created before the parent is finalized.
	if err := processTriggerAliases(ctx, p, projectRef, env, patchUpdateReq.PatchTriggerAliases, ""); err != nil {
		return http.StatusInternalServerError, errors.Wrap(err, "processing patch trigger aliases")
	}
	if len(patchUpdateReq.PatchTriggerAliases) > 0 {
		p.Triggers.Aliases = patchUpdateReq.PatchTriggerAliases
		if err = p.SetTriggerAliases(ctx); err != nil {
			return http.StatusInternalServerError, errors.Wrapf(err, "attaching trigger aliases '%s'", p.Id.Hex())
		}
	}
	_, err = model.FinalizePatch(newCxt, p, p.GetRequester(), project)
	if err != nil {
		statusCode := http.StatusInternalServerError
		if errResp, ok := errors.Cause(err).(gimlet.ErrorResponse); ok {
			statusCode = errResp.StatusCode
		}
		return statusCode, errors.Wrap(err, "finalizing patch")
	}

	if p.IsGithubPRPatch() {
		job := NewGithubStatusUpdateJobForNewPatch(p.Id.Hex())
		if err := evergreen.GetEnvironment().LocalQueue().Put(newCxt, job); err != nil {
			return http.StatusInternalServerError, errors.Wrap(err, "adding GitHub status update job to queue")
		}
	}
	return http.StatusOK, nil
}
