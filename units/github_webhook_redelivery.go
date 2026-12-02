package units

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model/githubapp"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/utility"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/amboy"
	"github.com/mongodb/amboy/job"
	"github.com/mongodb/amboy/registry"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
)

const (
	githubWebhookRedeliveryJobName = "github-webhook-redelivery"

	// webhookRedeliveryLookback bounds how far back failed deliveries are
	// redelivered.
	webhookRedeliveryLookback = time.Hour
	// webhookRedeliveryMinAge is how long to wait before redelivering a failed
	// delivery. GitHub gives up on a webhook after 10 seconds, but Evergreen
	// keeps processing it for up to 5 minutes, so a delivery that timed out
	// may still create its patch.
	webhookRedeliveryMinAge = 5 * time.Minute
	// webhookRedeliveryMaxPages caps how many pages of deliveries are read per
	// run to stay within the GitHub app's rate limit.
	webhookRedeliveryMaxPages = 30
)

// prPatchActions are the pull request webhook actions that create a PR patch.
var prPatchActions = []string{"opened", "synchronize", "reopened", "automatic_base_change_succeeded"}

func init() {
	registry.AddJobType(githubWebhookRedeliveryJobName, NewGitHubWebhookRedeliveryJob)
}

type githubWebhookRedeliveryJob struct {
	job.Base `bson:"job_base" json:"job_base" yaml:"job_base"`
	env      evergreen.Environment
}

// NewGitHubWebhookRedeliveryJob returns a job that redelivers pull request
// webhooks that GitHub failed to deliver to Evergreen, so the PR still gets a
// patch.
func NewGitHubWebhookRedeliveryJob() amboy.Job {
	j := &githubWebhookRedeliveryJob{
		Base: job.Base{
			JobType: amboy.JobType{
				Name:    githubWebhookRedeliveryJobName,
				Version: 0,
			},
		},
	}
	j.SetID(fmt.Sprintf("%s.%s", githubWebhookRedeliveryJobName, utility.RoundPartOfHour(5).Format(TSFormat)))
	j.SetScopes([]string{githubWebhookRedeliveryJobName})
	j.SetEnqueueAllScopes(true)
	j.SetTimeInfo(amboy.JobTimeInfo{MaxTime: 2 * time.Minute})
	return j
}

func (j *githubWebhookRedeliveryJob) Run(ctx context.Context) {
	defer j.MarkComplete()
	if j.env == nil {
		j.env = evergreen.GetEnvironment()
	}

	appAuth := githubapp.CreateGitHubAppAuth(j.env.Settings())
	if appAuth == nil {
		return
	}

	now := time.Now()
	deliveries, err := appAuth.ListHookDeliveries(ctx, now.Add(-webhookRedeliveryLookback), webhookRedeliveryMaxPages)
	if err != nil {
		j.AddError(errors.Wrap(err, "listing GitHub webhook deliveries"))
		return
	}

	for _, d := range failedPRDeliveries(deliveries, now.Add(-webhookRedeliveryMinAge)) {
		if err := j.redeliverIfUntested(ctx, appAuth, d.GetID()); err != nil {
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"message":     "redelivering failed GitHub webhook",
				"delivery_id": d.GetID(),
				"guid":        d.GetGUID(),
				"job_id":      j.ID(),
			}))
			j.AddError(err)
		}
	}
}

// failedPRDeliveries returns the pull request deliveries that would have
// created a patch but never succeeded, delivered before the given time.
// Deliveries that were already redelivered are skipped so each one is only
// redelivered once.
func failedPRDeliveries(deliveries []*github.HookDelivery, deliveredBefore time.Time) []*github.HookDelivery {
	handled := map[string]bool{}
	for _, d := range deliveries {
		if d.GetRedelivery() || isSuccessfulDelivery(d) {
			handled[d.GetGUID()] = true
		}
	}

	var failed []*github.HookDelivery
	for _, d := range deliveries {
		if handled[d.GetGUID()] ||
			d.GetEvent() != "pull_request" ||
			!slices.Contains(prPatchActions, d.GetAction()) ||
			d.GetDeliveredAt().After(deliveredBefore) {
			continue
		}
		failed = append(failed, d)
	}
	return failed
}

// isSuccessfulDelivery returns whether Evergreen accepted the delivery, using
// the same status code range GitHub classifies as a success.
func isSuccessfulDelivery(d *github.HookDelivery) bool {
	return d.GetStatusCode() >= 200 && d.GetStatusCode() < 400
}

// redeliverIfUntested redelivers a failed pull request delivery if the PR is
// still open at the same commit and Evergreen has no patch for it.
func (j *githubWebhookRedeliveryJob) redeliverIfUntested(ctx context.Context, appAuth *githubapp.GithubAppAuth, deliveryID int64) error {
	delivery, err := appAuth.GetHookDelivery(ctx, deliveryID)
	if err != nil {
		return err
	}
	if delivery.Request == nil {
		return errors.New("delivery has no request payload")
	}
	payload, err := delivery.ParseRequestPayload()
	if err != nil {
		return errors.Wrap(err, "parsing delivery payload")
	}
	event, ok := payload.(*github.PullRequestEvent)
	if !ok {
		return errors.Errorf("expected a pull request event but got %T", payload)
	}

	pr := event.GetPullRequest()
	owner := pr.GetBase().GetRepo().GetOwner().GetLogin()
	repo := pr.GetBase().GetRepo().GetName()
	headSHA := pr.GetHead().GetSHA()

	latest, err := patch.FindLatestGithubPRPatch(ctx, owner, repo, pr.GetNumber())
	if err != nil {
		return errors.Wrap(err, "finding latest PR patch")
	}
	if latest != nil && latest.GithubPatchData.HeadHash == headSHA {
		return nil
	}

	// Redelivering a delivery for an older commit would test code that's no
	// longer on the PR.
	current, err := thirdparty.GetGithubPullRequest(ctx, owner, repo, pr.GetNumber())
	if err != nil {
		return errors.Wrap(err, "getting PR")
	}
	if current.GetState() != "open" || current.GetHead().GetSHA() != headSHA {
		return nil
	}

	if err := appAuth.RedeliverHookDelivery(ctx, deliveryID); err != nil {
		return err
	}
	grip.Info(ctx, message.Fields{
		"message":     "redelivered failed GitHub PR webhook",
		"delivery_id": deliveryID,
		"guid":        delivery.GetGUID(),
		"action":      delivery.GetAction(),
		"owner":       owner,
		"repo":        repo,
		"pr_number":   pr.GetNumber(),
		"head_sha":    headSHA,
		"job_id":      j.ID(),
	})
	return nil
}

// PopulateGitHubWebhookRedeliveryJobs enqueues the GitHub webhook redelivery
// job.
func PopulateGitHubWebhookRedeliveryJobs() amboy.QueueOperation {
	return func(ctx context.Context, queue amboy.Queue) error {
		flags, err := evergreen.GetServiceFlags(ctx)
		if err != nil {
			return errors.Wrap(err, "getting service flags")
		}
		if !flags.GitHubWebhookRedeliveryEnabled || flags.GithubPRTestingDisabled {
			return nil
		}
		return amboy.EnqueueUniqueJob(ctx, queue, NewGitHubWebhookRedeliveryJob())
	}
}
