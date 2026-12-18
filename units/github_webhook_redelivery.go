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
	// webhookRedeliveryBackoff is how long to wait after a failed delivery
	// before redelivering it. GitHub gives up on a webhook after 10 seconds,
	// but Evergreen keeps processing it for up to 5 minutes, so a delivery
	// that timed out may still create its patch. The wait doubles after each
	// redelivery so retries spread across an outage.
	webhookRedeliveryBackoff = 5 * time.Minute
	// webhookRedeliveryMaxAttempts is how many times a failed delivery is
	// redelivered before giving up.
	webhookRedeliveryMaxAttempts = 3
	// webhookRedeliveryMaxPages caps how many pages of deliveries are read per
	// run to stay within the GitHub app's rate limit.
	webhookRedeliveryMaxPages = 30
)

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

	// Deliveries are newest first, so only the newest one for each PR commit
	// is redelivered. Redelivering more than one would create a patch for
	// each.
	seen := map[string]bool{}
	for _, d := range failedPRDeliveries(deliveries, now) {
		if err := ctx.Err(); err != nil {
			j.AddError(errors.Wrap(err, "redelivering failed GitHub webhooks"))
			return
		}
		pr, err := getDeliveryPR(ctx, appAuth, d.GetID())
		if err != nil {
			j.logRedeliveryError(ctx, err, d.GetID(), d.GetGUID())
			continue
		}
		key := fmt.Sprintf("%s/%d/%s", pr.GetBase().GetRepo().GetFullName(), pr.GetNumber(), pr.GetHead().GetSHA())
		if seen[key] {
			continue
		}
		seen[key] = true
		if err := j.redeliverIfUntested(ctx, appAuth, d, pr); err != nil {
			j.logRedeliveryError(ctx, err, d.GetID(), d.GetGUID())
		}
	}
}

func (j *githubWebhookRedeliveryJob) logRedeliveryError(ctx context.Context, err error, deliveryID int64, guid string) {
	grip.Error(ctx, message.WrapError(err, message.Fields{
		"message":     "redelivering failed GitHub webhook",
		"delivery_id": deliveryID,
		"guid":        guid,
		"job_id":      j.ID(),
	}))
	j.AddError(err)
}

// failedPRDeliveries returns the newest attempt of each pull request delivery
// that would have created a patch, never succeeded, and is due to be
// redelivered again.
func failedPRDeliveries(deliveries []*github.HookDelivery, now time.Time) []*github.HookDelivery {
	var guids []string
	attempts := map[string][]*github.HookDelivery{}
	for _, d := range deliveries {
		if d.GetEvent() != "pull_request" || !slices.Contains(thirdparty.GithubPRPatchActions, d.GetAction()) {
			continue
		}
		if _, ok := attempts[d.GetGUID()]; !ok {
			guids = append(guids, d.GetGUID())
		}
		attempts[d.GetGUID()] = append(attempts[d.GetGUID()], d)
	}

	var due []*github.HookDelivery
	for _, guid := range guids {
		if isRedeliveryDue(attempts[guid], now) {
			due = append(due, attempts[guid][0])
		}
	}
	return due
}

// isRedeliveryDue returns whether all of a delivery's attempts, newest first,
// failed and enough time has passed since the newest one to redeliver it.
func isRedeliveryDue(attempts []*github.HookDelivery, now time.Time) bool {
	redeliveries := 0
	hasOriginal := false
	for _, d := range attempts {
		if isSuccessfulDelivery(d) {
			return false
		}
		if d.GetRedelivery() {
			redeliveries++
		} else {
			hasOriginal = true
		}
	}
	// The original delivery is the first attempt to fall out of the lookback.
	// Without it, earlier redeliveries may be missing from the count too, so
	// stop rather than retry past the max.
	if !hasOriginal || redeliveries >= webhookRedeliveryMaxAttempts {
		return false
	}
	backoff := webhookRedeliveryBackoff << redeliveries
	return now.Sub(attempts[0].GetDeliveredAt().Time) >= backoff
}

// isSuccessfulDelivery returns whether Evergreen accepted the delivery, using
// the same status code range GitHub classifies as a success.
func isSuccessfulDelivery(d *github.HookDelivery) bool {
	return d.GetStatusCode() >= 200 && d.GetStatusCode() < 400
}

// getDeliveryPR returns the pull request from a pull request delivery's
// payload.
func getDeliveryPR(ctx context.Context, appAuth *githubapp.GithubAppAuth, deliveryID int64) (*github.PullRequest, error) {
	delivery, err := appAuth.GetHookDelivery(ctx, deliveryID)
	if err != nil {
		return nil, err
	}
	if delivery.Request == nil {
		return nil, errors.New("delivery has no request payload")
	}
	payload, err := delivery.ParseRequestPayload()
	if err != nil {
		return nil, errors.Wrap(err, "parsing delivery payload")
	}
	event, ok := payload.(*github.PullRequestEvent)
	if !ok {
		return nil, errors.Errorf("expected a pull request event but got %T", payload)
	}
	return event.GetPullRequest(), nil
}

// isPRUnchanged returns whether the PR is still open with the same commit and
// base branch as in the delivery. Redelivering a delivery for an older commit
// or base branch would test code or a project that's no longer on the PR.
func isPRUnchanged(deliveryPR, currentPR *github.PullRequest) bool {
	return currentPR.GetState() == "open" &&
		currentPR.GetHead().GetSHA() == deliveryPR.GetHead().GetSHA() &&
		currentPR.GetBase().GetRef() == deliveryPR.GetBase().GetRef()
}

// isPatchForDelivery returns whether the PR patch tests the delivery's commit
// and was created after the delivery's event, such as by an earlier attempt
// that timed out. Patches created before the event are ignored because
// reopening a closed PR on the same commit needs a new patch.
func isPatchForDelivery(p *patch.Patch, deliveryPR *github.PullRequest) bool {
	return p != nil &&
		p.GithubPatchData.HeadHash == deliveryPR.GetHead().GetSHA() &&
		!p.CreateTime.Before(deliveryPR.GetUpdatedAt().Time)
}

// redeliverIfUntested redelivers a failed pull request delivery if the PR
// still needs a patch for it.
func (j *githubWebhookRedeliveryJob) redeliverIfUntested(ctx context.Context, appAuth *githubapp.GithubAppAuth, d *github.HookDelivery, pr *github.PullRequest) error {
	owner := pr.GetBase().GetRepo().GetOwner().GetLogin()
	repo := pr.GetBase().GetRepo().GetName()

	latest, err := patch.FindLatestGithubPRPatch(ctx, owner, repo, pr.GetNumber())
	if err != nil {
		return errors.Wrap(err, "finding latest PR patch")
	}
	if isPatchForDelivery(latest, pr) {
		return nil
	}
	// A redelivery reuses the delivery's GUID as its intent ID, so it can't
	// save a new intent while one from an earlier attempt still exists.
	intent, err := patch.FindGithubIntent(ctx, d.GetGUID())
	if err != nil {
		return errors.Wrap(err, "finding intent from earlier delivery attempt")
	}
	if intent != nil && (intent.Processed || isIntentInFlight(ctx, j.env.RemoteQueue(), patch.GithubIntentType, intent.ID(), intent.CreatedAt, time.Now())) {
		return nil
	}
	current, err := thirdparty.GetGithubPullRequest(ctx, owner, repo, pr.GetNumber(), appAuth)
	if err != nil {
		return errors.Wrap(err, "getting PR")
	}
	if !isPRUnchanged(pr, current) {
		return nil
	}
	if intent != nil {
		if err := patch.RemoveIntent(ctx, intent.ID()); err != nil {
			return errors.Wrap(err, "removing stale intent from earlier delivery attempt")
		}
	}

	if err := appAuth.RedeliverHookDelivery(ctx, d.GetID()); err != nil {
		return err
	}
	grip.Info(ctx, message.Fields{
		"message":     "redelivered failed GitHub PR webhook",
		"delivery_id": d.GetID(),
		"guid":        d.GetGUID(),
		"action":      d.GetAction(),
		"owner":       owner,
		"repo":        repo,
		"pr_number":   pr.GetNumber(),
		"head_sha":    pr.GetHead().GetSHA(),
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
