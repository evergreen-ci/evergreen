package graphql

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/parsley"
	"github.com/evergreen-ci/evergreen/model/patch"
	restModel "github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/utility"
)

// Commits is the resolver for the commits field.
func (r *projectResolver) Commits(ctx context.Context, obj *restModel.APIProjectRef, options ProjectCommitsOptions) (*ProjectCommits, error) {
	projectID := utility.FromStringPtr(obj.Id)
	if err := checkProjectAccess(ctx, projectID, ProjectPermissionTasks, AccessLevelView); err != nil {
		return nil, err
	}

	limit := utility.FromIntPtr(options.Limit)
	if limit > model.MaxWaterfallVersionLimit {
		return nil, InputValidationError.Send(ctx, fmt.Sprintf("limit exceeds max limit of %d", model.MaxWaterfallVersionLimit))
	}

	maxOrderOpt := utility.FromIntPtr(options.MaxOrder)
	if maxOrderOpt < 0 {
		return nil, InputValidationError.Send(ctx, "max order must be non-negative")
	}
	if maxOrderOpt == 0 {
		mostRecentVersion, err := model.VersionFindOneSecondary(ctx, model.VersionByMostRecentSystemRequester(projectID).WithFields(model.VersionRevisionOrderNumberKey))
		if err != nil {
			return nil, InternalServerError.Send(ctx, fmt.Sprintf("fetching most recent commit version: %s", err.Error()))
		}
		if mostRecentVersion == nil {
			return &ProjectCommits{
				Versions: []*model.Version{},
				Pagination: &ProjectCommitsPagination{
					HasNextPage: false,
				},
			}, nil
		}
		maxOrderOpt = mostRecentVersion.RevisionOrderNumber + 1
	}

	opts := model.WaterfallOptions{
		Limit:      limit + 1,
		MinOrder:   max(0, maxOrderOpt-model.MaxWaterfallVersionLimit-1),
		MaxOrder:   maxOrderOpt,
		Requesters: []string{evergreen.RepotrackerVersionRequester},
	}

	activeVersions, err := model.GetActiveWaterfallVersions(ctx, projectID, opts, false)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("getting active waterfall versions: %s", err.Error()))
	}

	hasNextPage := len(activeVersions) > limit
	if hasNextPage {
		activeVersions = activeVersions[:limit]
	}

	versionPtrs := make([]*model.Version, 0, len(activeVersions))
	for i := range activeVersions {
		versionPtrs = append(versionPtrs, &activeVersions[i])
	}

	if len(activeVersions) == 0 {
		return &ProjectCommits{
			Versions: versionPtrs,
			Pagination: &ProjectCommitsPagination{
				HasNextPage: false,
			},
		}, nil
	}

	nextPageOrder := activeVersions[len(activeVersions)-1].RevisionOrderNumber
	return &ProjectCommits{
		Versions: versionPtrs,
		Pagination: &ProjectCommitsPagination{
			NextPageOrder: nextPageOrder,
			HasNextPage:   hasNextPage,
		},
	}, nil
}

// IsFavorite is the resolver for the isFavorite field.
func (r *projectResolver) IsFavorite(ctx context.Context, obj *restModel.APIProjectRef) (bool, error) {
	usr := mustHaveUser(ctx)
	if slices.Contains(usr.FavoriteProjects, utility.FromStringPtr(obj.Identifier)) {
		return true, nil
	}
	return false, nil
}

// MergeQueueDailyStats is the resolver for the mergeQueueDailyStats field.
func (r *projectResolver) MergeQueueDailyStats(ctx context.Context, obj *restModel.APIProjectRef, days int, timeZone string) ([]*MergeQueueDayStats, error) {
	maxDays := int(patch.MaxMergeQueueStatsWindow / (24 * time.Hour))
	if days < 1 || days > maxDays {
		return nil, InputValidationError.Send(ctx, fmt.Sprintf("days must be between 1 and %d", maxDays))
	}
	loc, err := time.LoadLocation(timeZone)
	if err != nil || timeZone == "" || timeZone == "Local" {
		return nil, InputValidationError.Send(ctx, fmt.Sprintf("invalid time zone '%s'", timeZone))
	}
	projectID := utility.FromStringPtr(obj.Id)
	now := time.Now().In(loc)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1-days)
	dailyStats, err := patch.GetMergeQueueDailyStats(ctx, projectID, start, now, loc)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("getting daily merge queue stats for project '%s': %s", projectID, err.Error()))
	}
	res := make([]*MergeQueueDayStats, 0, len(dailyStats))
	for _, day := range dailyStats {
		res = append(res, &MergeQueueDayStats{
			Day:                   day.Day,
			Succeeded:             day.Succeeded,
			Failed:                day.Failed,
			InvalidatedByUpstream: day.InvalidatedByUpstream,
		})
	}
	return res, nil
}

// MergeQueueStats is the resolver for the mergeQueueStats field.
func (r *projectResolver) MergeQueueStats(ctx context.Context, obj *restModel.APIProjectRef, startTime *time.Time, endTime *time.Time) (*MergeQueueStats, error) {
	start, end, err := patch.ResolveMergeQueueStatsWindow(startTime, endTime)
	if err != nil {
		return nil, InputValidationError.Send(ctx, err.Error())
	}
	projectID := utility.FromStringPtr(obj.Id)
	stats, err := getMergeQueueStats(ctx, projectID, start, end, startTime == nil && endTime == nil)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("getting merge queue stats for project '%s': %s", projectID, err.Error()))
	}
	return &stats, nil
}

// ParsleyFilters is the resolver for the parsleyFilters field.
func (r *projectResolver) ParsleyFilters(ctx context.Context, obj *restModel.APIProjectRef) ([]*parsley.Filter, error) {
	return apiParsleyFiltersToService(obj.ParsleyFilters), nil
}

// Patches is the resolver for the patches field.
func (r *projectResolver) Patches(ctx context.Context, obj *restModel.APIProjectRef, patchesInput PatchesInput) (*Patches, error) {
	// Return empty Patches - field resolvers will access patchesInput via Parent.Args
	return &Patches{}, nil
}

// IsFavorite is the resolver for the isFavorite field.
func (r *projectLiteResolver) IsFavorite(ctx context.Context, obj *model.ProjectRef) (bool, error) {
	usr := mustHaveUser(ctx)
	if slices.Contains(usr.FavoriteProjects, obj.Identifier) {
		return true, nil
	}
	return false, nil
}

// Project returns ProjectResolver implementation.
func (r *Resolver) Project() ProjectResolver { return &projectResolver{r} }

// ProjectLite returns ProjectLiteResolver implementation.
func (r *Resolver) ProjectLite() ProjectLiteResolver { return &projectLiteResolver{r} }

type projectResolver struct{ *Resolver }
type projectLiteResolver struct{ *Resolver }
