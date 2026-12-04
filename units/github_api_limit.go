package units

import (
	"context"
	"fmt"
	"time"

	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/githubapp"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/amboy"
	"github.com/mongodb/amboy/job"
	"github.com/mongodb/amboy/registry"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const githubAPILimitJobName = "github-api-limit"

func init() {
	registry.AddJobType(githubAPILimitJobName, func() amboy.Job {
		return makeGitHubAPILimitJob()
	})
}

type githubAPILimitJob struct {
	job.Base `bson:"base" json:"base" yaml:"base"`
}

func makeGitHubAPILimitJob() *githubAPILimitJob {
	j := &githubAPILimitJob{
		Base: job.Base{
			JobType: amboy.JobType{
				Name:    githubAPILimitJobName,
				Version: 0,
			},
		},
	}
	return j
}

// NewGitHubAPILimitJob creates a job to log GitHub API rate limit information.
func NewGitHubAPILimitJob(ts string) amboy.Job {
	j := makeGitHubAPILimitJob()
	j.SetID(fmt.Sprintf("%s.%s", githubAPILimitJobName, ts))
	j.SetScopes([]string{githubAPILimitJobName})
	j.SetEnqueueAllScopes(true)
	return j
}

func (j *githubAPILimitJob) Run(ctx context.Context) {
	defer j.MarkComplete()

	j.logInternalAppRateLimit(ctx)
	j.logProjectAppRateLimit(ctx)
	j.logRecoveryAppRateLimit(ctx)
}

// logInternalAppRateLimit logs the GitHub rate limit info for the Evergreen
// internal app.
func (j *githubAPILimitJob) logInternalAppRateLimit(ctx context.Context) {
	limit, err := thirdparty.CheckGithubAPILimit(ctx, "", "", nil)
	if err != nil {
		j.AddError(errors.Wrap(err, "checking Evergreen internal app GitHub API rate limit"))
		return
	}

	rateLimitInfo := getRateLimitInfo(limit)
	grip.Info(ctx, message.Fields{
		"message":           "GitHub API rate limit",
		"remaining":         rateLimitInfo.remaining,
		"limit":             rateLimitInfo.limit,
		"reset":             rateLimitInfo.resetAt,
		"minutes_remaining": rateLimitInfo.minsRemainingToReset,
		"percentage":        rateLimitInfo.remainingPercentage,
	})

}

func (j *githubAPILimitJob) logProjectAppRateLimit(ctx context.Context) {
	// Keep track of GitHub apps and the project(s) that use them. A single app
	// could be reused by multiple projects.
	type projectAndAppAuth struct {
		appAuth     *githubapp.GithubAppAuth
		projectRefs []model.ProjectRef
		projectIDs  []string
	}
	ghAppsByAppID := map[int64]projectAndAppAuth{}

	pRefs, err := model.FindAllMergedEnabledTrackedProjectRefsSecondary(ctx)
	if err != nil {
		j.AddError(errors.Wrap(err, "finding project refs using GitHub app for API"))
		return
	}

	for _, pRef := range pRefs {
		ghAppAuth, err := pRef.GetGitHubAppAuth(ctx)
		if err != nil {
			j.AddError(errors.Wrapf(err, "getting GitHub app auth for project '%s'", pRef.Id))
			continue
		}
		if ghAppAuth == nil {
			continue
		}

		projectAppAuth, ok := ghAppsByAppID[ghAppAuth.AppID]
		if ok {
			projectAppAuth.projectRefs = append(projectAppAuth.projectRefs, pRef)
			projectAppAuth.projectIDs = append(projectAppAuth.projectIDs, pRef.Id)
		} else {
			projectAppAuth = projectAndAppAuth{
				appAuth:     ghAppAuth,
				projectRefs: []model.ProjectRef{pRef},
				projectIDs:  []string{pRef.Id},
			}
		}
		ghAppsByAppID[ghAppAuth.AppID] = projectAppAuth
	}

	for _, projectAppAuth := range ghAppsByAppID {
		// To check the rate limit for the app, this has to provide an
		// owner/repo that the app is installed on. Arbitrarily use the first
		// project ref's owner/repo under the assumption that every Evergreen
		// project that configures the app also has it installed on the
		// project's repo.
		pRef := projectAppAuth.projectRefs[0]
		limit, err := thirdparty.CheckGithubAPILimit(ctx, pRef.Owner, pRef.Repo, projectAppAuth.appAuth)
		if err != nil {
			j.AddError(errors.Wrapf(err, "checking GitHub API rate limit for app ID %d",
				projectAppAuth.appAuth.AppID))
			continue
		}

		rateLimitInfo := getRateLimitInfo(limit)
		grip.Info(ctx, message.Fields{
			"message":           "project GitHub app API rate limit",
			"app_id":            projectAppAuth.appAuth.AppID,
			"project_ids":       projectAppAuth.projectIDs,
			"remaining":         rateLimitInfo.remaining,
			"limit":             rateLimitInfo.limit,
			"reset":             rateLimitInfo.resetAt,
			"minutes_remaining": rateLimitInfo.minsRemainingToReset,
			"percentage":        rateLimitInfo.remainingPercentage,
		})

		sendGitHubAppRateLimitSpan(ctx, projectAppAuth.appAuth.AppID, rateLimitInfo,
			attribute.StringSlice(githubAPILimitAttributePrefix+".project_ids", projectAppAuth.projectIDs))
	}
}

// logRecoveryAppRateLimit logs the GitHub rate limit info for the GitHub
// recovery app. The rate limit is per installation, which is per org, so this
// checks one merge queue repo for each org.
func (j *githubAPILimitJob) logRecoveryAppRateLimit(ctx context.Context) {
	recoveryAppAuth, err := getGitHubRecoveryAppAuth(ctx)
	if err != nil {
		j.AddError(err)
		return
	}
	if recoveryAppAuth == nil {
		return
	}

	pRefs, err := model.FindProjectRefsWithMergeQueueEnabled(ctx)
	if err != nil {
		j.AddError(errors.Wrap(err, "finding projects with merge queue enabled"))
		return
	}

	checkedOwners := map[string]bool{}
	for _, pRef := range pRefs {
		if checkedOwners[pRef.Owner] || isRecoveryAppKnownNotInstalled(ctx, recoveryAppAuth, pRef.Owner, pRef.Repo) {
			continue
		}
		limit, err := thirdparty.CheckGithubAPILimit(ctx, pRef.Owner, pRef.Repo, recoveryAppAuth)
		if handleRecoveryAppNotInstalled(ctx, recoveryAppAuth, pRef.Owner, pRef.Repo, err) {
			continue
		}
		if err != nil {
			j.AddError(errors.Wrapf(err, "checking GitHub recovery app API rate limit for owner '%s'", pRef.Owner))
			continue
		}
		checkedOwners[pRef.Owner] = true

		rateLimitInfo := getRateLimitInfo(limit)
		msg := message.Fields{
			"message":           "GitHub recovery app API rate limit",
			"app_id":            recoveryAppAuth.AppID,
			"owner":             pRef.Owner,
			"remaining":         rateLimitInfo.remaining,
			"limit":             rateLimitInfo.limit,
			"reset":             rateLimitInfo.resetAt,
			"minutes_remaining": rateLimitInfo.minsRemainingToReset,
			"percentage":        rateLimitInfo.remainingPercentage,
		}
		// The merge queue recovery job reads the queue through the GraphQL
		// API, which has its own rate limit.
		if limit.GraphQL != nil {
			msg["graphql_remaining"] = limit.GraphQL.Remaining
			msg["graphql_limit"] = limit.GraphQL.Limit
		}
		grip.Info(ctx, msg)

		sendGitHubAppRateLimitSpan(ctx, recoveryAppAuth.AppID, rateLimitInfo,
			attribute.String(githubAPILimitAttributePrefix+".owner", pRef.Owner))
	}
}

const githubAPILimitAttributePrefix = "evergreen.github_api_limit"

// sendGitHubAppRateLimitSpan sends OTel information about a GitHub app's rate
// limit. It creates a new root span so that it ignores sampling.
func sendGitHubAppRateLimitSpan(ctx context.Context, appID int64, rateLimitInfo ghRateLimitInfo, extraAttrs ...attribute.KeyValue) {
	attrs := append([]attribute.KeyValue{
		attribute.String(githubAPILimitAttributePrefix+".app_id", fmt.Sprintf("%d", appID)),
		attribute.Int(githubAPILimitAttributePrefix+".remaining", rateLimitInfo.remaining),
		attribute.Int(githubAPILimitAttributePrefix+".limit", rateLimitInfo.limit),
		attribute.String(githubAPILimitAttributePrefix+".reset", rateLimitInfo.resetAt.String()),
		attribute.Float64(githubAPILimitAttributePrefix+".minutes_remaining", rateLimitInfo.minsRemainingToReset),
		attribute.Float64(githubAPILimitAttributePrefix+".remaining_percentage", rateLimitInfo.remainingPercentage),
	}, extraAttrs...)
	_, span := tracer.Start(ctx, "github-app-api-limit", trace.WithNewRoot(), trace.WithAttributes(attrs...))
	span.End()
}

// ghRateLimitInfo contains GitHub API rate limit information.
type ghRateLimitInfo struct {
	// remaining is the total number of remaining requests.
	remaining int
	// limit is the total number of requests allowed.
	limit int
	// remainingPercentage is the percentage of remaining requests out of the
	// limit.
	remainingPercentage float64
	// resetAt is the time when the rate limit resets.
	resetAt time.Time
	// minsRemainingToReset is the number of minutes until the rate limit
	// resets.
	minsRemainingToReset float64
}

// getRateLimitInfo extracts relevant rate limit information from the GitHub API
// rate limit.
func getRateLimitInfo(limit *github.RateLimits) ghRateLimitInfo {
	remaining := limit.Core.Remaining
	maxLimit := limit.Core.Limit
	resetTime := limit.Core.Reset.Time
	return ghRateLimitInfo{
		remaining:            remaining,
		limit:                maxLimit,
		remainingPercentage:  float64(remaining) / float64(maxLimit),
		resetAt:              resetTime,
		minsRemainingToReset: time.Until(resetTime).Minutes(),
	}
}
