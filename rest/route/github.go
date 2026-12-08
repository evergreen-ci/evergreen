package route

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/githubapp"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/repotracker"
	"github.com/evergreen-ci/evergreen/rest/data"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/evergreen/units"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/amboy"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/level"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	githubActionCreated         = "created"
	githubActionChecksRequested = "checks_requested"
	githubActionRerequested     = "rerequested"
	githubActionDestroyed       = "destroyed"
	// githubActionAutoMergeEnabled is sent when "Merge when ready" is pressed before a PR can merge.
	githubActionAutoMergeEnabled = "auto_merge_enabled"

	// pull request comments
	retryComment            = "evergreen retry"
	refreshStatusComment    = "evergreen refresh"
	patchComment            = "evergreen patch"
	aliasArgument           = "--alias"
	evergreenHelpComment    = "evergreen help"
	keepDefinitionsComment  = "evergreen keep-definitions"
	resetDefinitionsComment = "evergreen reset-definitions"

	mergeQueueTestPRPatchComment       = "PR comments can't start patches on merge queue test PRs."
	mergeQueueTestPRDefinitionsComment = "PR comments can't change patch definitions on merge queue test PRs."

	refTags = "refs/tags/"

	// skipCIDescriptionCharLimit is the maximum number of characters that will
	// be scanned in the PR description for a skip CI label.
	skipCIDescriptionCharLimit = 100

	// githubWebhookTimeout is the maximum timeout for processing a GitHub webhook.
	githubWebhookTimeout = 5 * time.Minute

	// prPatchIntentGracePeriod is how long to wait for a PR patch intent to become a patch before treating it as failed.
	prPatchIntentGracePeriod = 10 * time.Minute

	// graphiteTimeout is the maximum timeout for communicating with Graphite.
	graphiteTimeout = 10 * time.Second

	// graphiteKind is what we have to pass into the Graphite CI API under current restrictions.
	graphiteKind = "GITHUB_ACTIONS"

	githubWebhookEventOtelAttribute = "evergreen.github.webhook_event"
	githubWebhookRepoOtelAttribute  = "evergreen.github.webhook_repo"
	githubWebhookLagMsOtelAttribute = "evergreen.github.webhook_lag_ms"

	// maxGitHubWebhookLag is the longest webhook lag that's recorded. Longer
	// lags are most likely manual redeliveries rather than GitHub delays.
	maxGitHubWebhookLag = time.Hour
)

var (
	githubWebhookTimeoutCause = errors.New("Reached GitHub webhook timeout limit")
)

// skipCILabels are a set of labels which will skip creating PR patch if part of
// the PR title or description.
var skipCILabels = []string{"[skip ci]", "[skip-ci]"}

type githubHookApi struct {
	queue  amboy.Queue
	secret []byte

	event      any
	eventType  string
	msgID      string
	receivedAt time.Time
	sc         data.Connector
	settings   *evergreen.Settings
	comments   githubComments

	// isGitHubUserAuthorized checks whether a GitHub user is authorized to
	// trigger CI. It can be overridden in tests.
	isGitHubUserAuthorized func(ctx context.Context, requiredOrg, owner, repo string, sender *github.User) (bool, error)
}

// defaultIsGitHubUserAuthorized applies the same bar as the PR author gate in
// the patch intent job, except that GitHub-owned bots are trusted regardless of
// whether the PR comes from a fork, since the sender only triggers a run of code
// that is gated on the PR author separately.
func defaultIsGitHubUserAuthorized(ctx context.Context, requiredOrg, owner, repo string, sender *github.User) (bool, error) {
	if sender.GetID() == thirdparty.GitHubDependabotUserID || sender.GetID() == thirdparty.GitHubActionsUserID {
		return true, nil
	}
	return units.IsGitHubUserAuthorizedForCI(ctx, requiredOrg, owner, repo, sender)
}

func makeGithubHooksRoute(sc data.Connector, queue amboy.Queue, secret []byte, settings *evergreen.Settings) gimlet.RouteHandler {
	return &githubHookApi{
		sc:                     sc,
		settings:               settings,
		queue:                  queue,
		secret:                 secret,
		comments:               newGithubComments(settings.Ui.UIv2Url),
		isGitHubUserAuthorized: defaultIsGitHubUserAuthorized,
	}
}

func (gh *githubHookApi) Factory() gimlet.RouteHandler {
	return &githubHookApi{
		queue:                  gh.queue,
		secret:                 gh.secret,
		sc:                     gh.sc,
		settings:               gh.settings,
		comments:               newGithubComments(gh.settings.Ui.UIv2Url),
		isGitHubUserAuthorized: defaultIsGitHubUserAuthorized,
	}
}

func (gh *githubHookApi) Parse(ctx context.Context, r *http.Request) error {
	gh.receivedAt = time.Now()
	payload := getGitHubPayload(r.Context())
	if payload == nil {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    "payload not in context",
		}
	}

	gh.eventType = r.Header.Get("X-Github-Event")
	gh.msgID = r.Header.Get("X-Github-Delivery")

	if len(gh.secret) == 0 || gh.queue == nil {
		return gimlet.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Message:    "webhooks are not configured and therefore disabled",
		}
	}

	var err error
	gh.event, err = github.ParseWebHook(gh.eventType, payload)
	if err != nil {
		return errors.Wrap(err, "parsing webhook")
	}

	return nil
}

// shouldSkipWebhook returns true if the event is from a GitHub app and the app
// is available for the owner/repo or, the event is from webhooks and the app is
// not available for the owner/repo. This deduplicates event processing for
// repos with both the GitHub app installed and a repo webhook installed.
func (gh *githubHookApi) shouldSkipWebhook(ctx context.Context, owner, repo string, fromApp bool) bool {
	if gh.settings.Ui.StagingEnvironment != "" {
		// For personal staging, only use repo webhooks and ignore GitHub app
		// webhooks because they're more convenient.
		//
		// For context, it's easier to maintain personal staging if they use
		// only repo webhooks because Evergreen devs have direct and visible
		// control over the repo webhook configurations (via repo settings). In
		// contrast, GitHub apps have restrictive permissions and are not
		// directly accessible by Evergreen devs, so making changes (e.g. adding
		// webhooks to a new repo, changing webhook configuration, debugging) is
		// slow and difficult.
		return fromApp
	}

	hasApp, err := githubapp.CreateGitHubAppAuth(gh.settings).IsGithubAppInstalledOnRepo(ctx, owner, repo)
	if err != nil {
		hasApp = false
	}
	return (fromApp && !hasApp) || (!fromApp && hasApp)
}

// recordWebhookLag sets the webhook's event type, repo and, if it can be
// measured, how late GitHub delivered it on the request span.
func (gh *githubHookApi) recordWebhookLag(ctx context.Context) {
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.String(githubWebhookEventOtelAttribute, gh.eventType),
		attribute.String(githubWebhookRepoOtelAttribute, webhookRepo(gh.event)),
	)
	if lag, ok := githubWebhookLag(gh.event, gh.receivedAt); ok {
		span.SetAttributes(attribute.Int64(githubWebhookLagMsOtelAttribute, lag.Milliseconds()))
	}
}

// webhookRepo returns the full name (owner/name) of the event's base repo, or
// an empty string if the event has no repo.
func webhookRepo(event any) string {
	if e, ok := event.(*github.PushEvent); ok {
		return e.GetRepo().GetFullName()
	} else if e, ok := event.(interface{ GetRepo() *github.Repository }); ok {
		return e.GetRepo().GetFullName()
	}
	return ""
}

// githubWebhookLag returns how long after the event happened the webhook was
// received. It returns false if GitHub doesn't set a timestamp for the event
// or the lag is implausible.
func githubWebhookLag(event any, receivedAt time.Time) (time.Duration, bool) {
	sentAt := webhookSentAt(event)
	if sentAt.IsZero() {
		return 0, false
	}
	lag := receivedAt.Sub(sentAt)
	return lag, lag >= 0 && lag <= maxGitHubWebhookLag
}

// webhookSentAt returns when GitHub says the event happened, or the zero time
// if the event has no reliable timestamp set by GitHub. Commit timestamps are
// never used because the commit author controls them. Branch and tag deletions
// are skipped because GitHub may not update the repo's pushed_at for them.
func webhookSentAt(event any) time.Time {
	if e, ok := event.(*github.PullRequestEvent); ok {
		prActions := []string{
			thirdparty.GithubPRActionOpened,
			thirdparty.GithubPRActionSynchronize,
			thirdparty.GithubPRActionReopened,
			thirdparty.GithubPRActionAutoBaseChange,
			thirdparty.GithubPRActionClosed,
			thirdparty.GithubPRActionLabeled,
			thirdparty.GithubPRActionUnlabeled,
		}
		if slices.Contains(prActions, e.GetAction()) {
			return e.GetPullRequest().GetUpdatedAt().Time
		}
	} else if e, ok := event.(*github.PushEvent); ok {
		if e.GetDeleted() {
			return time.Time{}
		}
		return e.GetRepo().GetPushedAt().Time
	} else if e, ok := event.(*github.IssueCommentEvent); ok {
		if e.GetAction() == githubActionCreated {
			return e.GetComment().GetCreatedAt().Time
		}
	}
	return time.Time{}
}

func (gh *githubHookApi) Run(ctx context.Context) gimlet.Responder {
	// GitHub occasionally aborts requests early before we are able to complete the full operation
	// (for example enqueueing a PR to the commit queue). We therefore want to use a custom timeout without cancel.
	ctx, cancel := context.WithTimeoutCause(context.WithoutCancel(ctx), githubWebhookTimeout, githubWebhookTimeoutCause)
	defer cancel()

	switch event := gh.event.(type) {
	case *github.PingEvent:
		fromApp := event.GetInstallation() != nil
		if gh.shouldSkipWebhook(ctx, event.Repo.Owner.GetLogin(), event.Repo.GetName(), fromApp) {
			break
		}
		if event.HookID == nil {
			return gimlet.NewJSONErrorResponse(gimlet.ErrorResponse{
				StatusCode: http.StatusBadRequest,
				Message:    "malformed ping event",
			})
		}
		grip.Info(ctx, message.Fields{
			"source":  "GitHub hook",
			"msg_id":  gh.msgID,
			"event":   gh.eventType,
			"hook_id": event.HookID,
		})

	case *github.PullRequestEvent:
		fromApp := event.GetInstallation() != nil
		if gh.shouldSkipWebhook(ctx, event.Repo.Owner.GetLogin(), event.Repo.GetName(), fromApp) {
			break
		}
		gh.recordWebhookLag(ctx)
		if event.Action == nil {
			err := gimlet.ErrorResponse{
				StatusCode: http.StatusBadRequest,
				Message:    "pull request has no action",
			}
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"source": "GitHub hook",
				"msg_id": gh.msgID,
				"event":  gh.eventType,
			}))

			return gimlet.NewJSONErrorResponse(err)
		}

		action := utility.FromStringPtr(event.Action)
		needsPatch := slices.Contains(thirdparty.GithubPRPatchActions, action)
		if action == githubActionAutoMergeEnabled {
			// A PR cannot merge until its latest commit is tested, so recover one whose patch webhook was lost.
			var err error
			needsPatch, err = prHeadNeedsPatch(ctx, event.GetPullRequest())
			if err != nil {
				grip.Error(ctx, message.WrapError(err, message.Fields{
					"source":    "GitHub hook",
					"msg_id":    gh.msgID,
					"event":     gh.eventType,
					"action":    action,
					"repo":      event.GetPullRequest().GetBase().GetRepo().GetFullName(),
					"pr_number": event.GetPullRequest().GetNumber(),
					"hash":      event.GetPullRequest().GetHead().GetSHA(),
					"message":   "can't check if PR head needs a patch",
				}))
				return gimlet.NewJSONInternalErrorResponse(errors.Wrap(err, "checking if PR head needs a patch"))
			}
		}
		if needsPatch {
			grip.Info(ctx, message.Fields{
				"source":    "GitHub hook",
				"msg_id":    gh.msgID,
				"event":     gh.eventType,
				"action":    action,
				"repo":      event.GetPullRequest().GetBase().GetRepo().GetFullName(),
				"ref":       event.GetPullRequest().GetBase().GetRef(),
				"pr_number": event.GetPullRequest().GetNumber(),
				"hash":      event.GetPullRequest().GetHead().GetSHA(),
				"user":      event.GetSender().GetLogin(),
				"user_id":   event.GetSender().GetID(),
				"message":   "PR accepted, attempting to queue",
			})

			skip, err := shouldSkipCIForGraphite(ctx,
				event.Repo.Owner.GetLogin(),
				event.Repo.GetName(),
				event.PullRequest.GetNumber(),
				event.PullRequest.GetHead().GetSHA(),
				event.PullRequest.GetBase().GetRef(),
				event.PullRequest.GetHead().GetRef(),
			)
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"source":    "GitHub hook",
				"msg_id":    gh.msgID,
				"event":     gh.eventType,
				"message":   "error checking Graphite CI optimizer",
				"owner":     event.Repo.Owner.GetLogin(),
				"repo":      event.Repo.GetName(),
				"pr_number": event.PullRequest.GetNumber(),
				"head_sha":  event.PullRequest.GetHead().GetSHA(),
				"base_ref":  event.PullRequest.GetBase().GetRef(),
				"head_ref":  event.PullRequest.GetHead().GetRef(),
			}))
			// Continue on error - don't block PR patch creation.
			if skip {
				grip.Debug(ctx, message.Fields{
					"source":    "GitHub hook",
					"msg_id":    gh.msgID,
					"event":     gh.eventType,
					"message":   "Graphite CI optimizer determined this PR does not need to be tested",
					"owner":     event.Repo.Owner.GetLogin(),
					"repo":      event.Repo.GetName(),
					"pr_number": event.PullRequest.GetNumber(),
					"head_sha":  event.PullRequest.GetHead().GetSHA(),
					"base_ref":  event.PullRequest.GetBase().GetRef(),
					"head_ref":  event.PullRequest.GetHead().GetRef(),
				})
				break
			}

			// Reopening is an action by the sender, not a push by the PR author, so the sender
			// must be authorized to trigger CI like a comment author. Opened and synchronize
			// events are gated downstream on the PR author instead.
			var sender *github.User
			if action == thirdparty.GithubPRActionReopened {
				sender = event.GetSender()
				if sender == nil {
					return gimlet.NewJSONErrorResponse(gimlet.ErrorResponse{
						StatusCode: http.StatusBadRequest,
						Message:    "reopened pull request event has no sender",
					})
				}
			}
			if err := gh.AddIntentForPR(ctx, event.PullRequest, event.PullRequest.GetUser().GetLogin(), patch.AutomatedCaller, "", sender, false); err != nil {
				grip.Error(ctx, message.WrapError(err, message.Fields{
					"source":    "GitHub hook",
					"msg_id":    gh.msgID,
					"event":     gh.eventType,
					"repo":      event.GetPullRequest().GetBase().GetRepo().GetFullName(),
					"ref":       event.GetPullRequest().GetBase().GetRef(),
					"pr_number": event.GetPullRequest().GetNumber(),
					"user":      event.GetSender().GetLogin(),
					"message":   "can't add intent",
				}))
				return gimlet.NewJSONInternalErrorResponse(errors.Wrap(err, "adding patch intent"))
			}
		} else if action == thirdparty.GithubPRActionClosed {
			grip.Info(ctx, message.Fields{
				"source":    "GitHub hook",
				"msg_id":    gh.msgID,
				"event":     gh.eventType,
				"repo":      event.GetPullRequest().GetBase().GetRepo().GetFullName(),
				"pr_number": event.GetPullRequest().GetNumber(),
				"user":      event.GetSender().GetLogin(),
				"action":    action,
				"message":   "pull request closed; aborting patch",
			})

			if err := data.AbortPatchesFromPullRequest(ctx, event); err != nil {
				grip.Error(ctx, message.WrapError(err, message.Fields{
					"source":  "GitHub hook",
					"msg_id":  gh.msgID,
					"event":   gh.eventType,
					"action":  event.GetAction(),
					"message": "failed to abort patches",
				}))
				return gimlet.MakeJSONInternalErrorResponder(errors.Wrap(err, "aborting patches"))
			}

			return gimlet.NewJSONResponse(struct{}{})
		} else if action == thirdparty.GithubPRActionLabeled {
			grip.Info(ctx, message.Fields{
				"source":    "GitHub hook",
				"msg_id":    gh.msgID,
				"event":     gh.eventType,
				"action":    action,
				"repo":      event.GetPullRequest().GetBase().GetRepo().GetFullName(),
				"pr_number": event.GetPullRequest().GetNumber(),
				"label":     event.GetLabel().GetName(),
				"hash":      event.GetPullRequest().GetHead().GetSHA(),
				"user":      event.GetSender().GetLogin(),
				"user_id":   event.GetSender().GetID(),
				"message":   "PR labeled, checking for newly applicable aliases",
			})
			if err := gh.handlePRLabeled(ctx, event); err != nil {
				grip.Error(ctx, message.WrapError(err, message.Fields{
					"source":    "GitHub hook",
					"msg_id":    gh.msgID,
					"event":     gh.eventType,
					"repo":      event.GetPullRequest().GetBase().GetRepo().GetFullName(),
					"pr_number": event.GetPullRequest().GetNumber(),
					"label":     event.GetLabel().GetName(),
					"message":   "handling labeled event",
				}))
				return gimlet.NewJSONInternalErrorResponse(errors.Wrap(err, "handling labeled PR event"))
			}
		} else if action == thirdparty.GithubPRActionUnlabeled {
			grip.Debug(ctx, message.Fields{
				"source":    "GitHub hook",
				"msg_id":    gh.msgID,
				"event":     gh.eventType,
				"action":    action,
				"repo":      event.GetPullRequest().GetBase().GetRepo().GetFullName(),
				"pr_number": event.GetPullRequest().GetNumber(),
				"label":     event.GetLabel().GetName(),
				"message":   "PR unlabeled, no-op",
			})
		}
	case *github.PushEvent:
		fromApp := event.GetInstallation() != nil
		if gh.shouldSkipWebhook(ctx, event.Repo.Owner.GetLogin(), event.Repo.GetName(), fromApp) {
			break
		}
		gh.recordWebhookLag(ctx)
		grip.Debug(ctx, message.Fields{
			"source": "GitHub hook",
			"msg_id": gh.msgID,
			"event":  gh.eventType,
			"ref":    event.GetRef(),
			"is_tag": isTag(event.GetRef()),
			"repo":   event.Repo.GetName(),
			"owner":  event.Repo.Owner.GetLogin(),
			"action": event.GetAction(),
		})
		// Regardless of whether a tag or commit is being pushed, we want to trigger the repotracker
		// to ensure we're up-to-date on the commit the tag is being pushed to.
		if err := data.TriggerRepotracker(ctx, gh.queue, gh.msgID, event); err != nil {
			return gimlet.MakeJSONInternalErrorResponder(errors.Wrap(err, "triggering repotracker"))
		}
		if isTag(event.GetRef()) {
			if err := gh.handleGitTag(ctx, event); err != nil {
				return gimlet.MakeJSONInternalErrorResponder(errors.Wrap(err, "handling git tag"))
			}
			return gimlet.NewJSONResponse(struct{}{})
		}

	case *github.IssueCommentEvent:
		fromApp := event.GetInstallation() != nil
		if gh.shouldSkipWebhook(ctx, event.Repo.Owner.GetLogin(), event.Repo.GetName(), fromApp) {
			break
		}
		gh.recordWebhookLag(ctx)
		if err := gh.handleComment(ctx, event); err != nil {
			return gimlet.MakeJSONInternalErrorResponder(err)
		}

	case *github.MergeGroupEvent:
		fromApp := event.GetInstallation() != nil
		if gh.shouldSkipWebhook(ctx, event.Repo.Owner.GetLogin(), event.Repo.GetName(), fromApp) {
			break
		}
		if event.GetAction() == githubActionChecksRequested {
			return gh.handleMergeGroupChecksRequested(ctx, event)
		}
		if event.GetAction() == githubActionDestroyed {
			return gh.handleMergeGroupDestroyed(ctx, event)
		}

	case *github.CheckRunEvent:
		if event.GetAction() == githubActionRerequested {
			return gh.handleCheckRunRerequested(ctx, event)
		}

	case *github.CheckSuiteEvent:
		if event.GetAction() == githubActionRerequested {
			return gh.handleCheckSuiteRerequested(ctx, event)
		}
	}

	return gimlet.NewJSONResponse(struct{}{})
}

func (gh *githubHookApi) rerunCheckRun(ctx context.Context, owner, repo string, uid int, checkRun *github.CheckRun) error {
	taskIDFromCheckrun := checkRun.GetExternalID()
	if taskIDFromCheckrun == "" {
		grip.Error(ctx, message.Fields{
			"source":  "GitHub hook",
			"msg_id":  gh.msgID,
			"event":   gh.eventType,
			"owner":   owner,
			"repo":    repo,
			"message": "check run GitHub event doesn't carry task",
		})
		return errors.New("check run GitHub event doesn't carry task")
	}
	taskToRestart, taskErr := data.FindTask(ctx, taskIDFromCheckrun)
	if taskErr != nil {
		grip.Error(ctx, message.Fields{
			"source":  "GitHub hook",
			"msg_id":  gh.msgID,
			"event":   gh.eventType,
			"owner":   owner,
			"repo":    repo,
			"task":    taskIDFromCheckrun,
			"message": "finding task",
		})
		return errors.Wrapf(taskErr, "finding task '%s' for check run", taskIDFromCheckrun)
	}
	if !slices.Contains(evergreen.TaskCompletedStatuses, taskToRestart.Status) {
		return errors.Errorf("task '%s' is not in a completed state", taskIDFromCheckrun)
	}
	githubUser, err := user.FindByGithubUID(ctx, uid)
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"source":  "GitHub hook",
			"msg_id":  gh.msgID,
			"event":   gh.eventType,
			"owner":   owner,
			"repo":    repo,
			"user":    uid,
			"message": "finding user by GitHub ID",
		}))
		return errors.Wrapf(err, "finding user by GitHub ID '%d'", uid)
	}
	if githubUser == nil {
		return errors.Errorf("user with GitHub ID '%d' not found", uid)
	}
	if err := model.ResetTaskOrDisplayTask(ctx, gh.settings, taskToRestart, model.ResetTaskOptions{
		User:   githubUser.Id,
		Origin: evergreen.GithubCheckRun,
	}); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"source":  "GitHub hook",
			"msg_id":  gh.msgID,
			"event":   gh.eventType,
			"owner":   owner,
			"repo":    repo,
			"task":    taskIDFromCheckrun,
			"message": "restarting task",
		}))
		return errors.Wrap(err, "resetting task")
	}

	output := &github.CheckRunOutput{
		Title:   utility.ToStringPtr("Task restarted"),
		Summary: utility.ToStringPtr("Please wait for task to complete"),
	}

	// Get the task again to ensure we have the latest execution for link to task.
	// Should still update check run even if task isn't refreshed.
	latestExecutionForTask, taskErr := data.FindTask(ctx, taskIDFromCheckrun)
	if taskErr != nil {
		grip.Error(ctx, message.Fields{
			"source":  "GitHub hook",
			"msg_id":  gh.msgID,
			"event":   gh.eventType,
			"owner":   owner,
			"repo":    repo,
			"task":    taskIDFromCheckrun,
			"message": "finding refreshed task",
		})
		latestExecutionForTask = taskToRestart
	}

	// Get the project's GitHub app auth for check run operations.
	ghAppAuth, err := model.GetAndValidateCheckRunGitHubAppAuth(ctx, taskToRestart)
	if err != nil {
		grip.Debug(ctx, message.WrapError(err, message.Fields{
			"source":    "GitHub hook",
			"operation": "check run",
			"msg_id":    gh.msgID,
			"event":     gh.eventType,
			"owner":     owner,
			"repo":      repo,
			"task":      taskToRestart.Id,
			"message":   "checkRun not updated for task",
		}))
		// Don't want to retry on this case, so log but return no error.
		return nil
	}
	// Check run status should stay the same while task is being re-run.
	latestExecutionForTask.Status = taskToRestart.Status
	_, err = thirdparty.UpdateCheckRun(ctx, owner, repo, gh.settings.Api.URL, checkRun.GetID(), latestExecutionForTask, output, ghAppAuth)
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"source":    "GitHub hook",
			"operation": "check run",
			"msg_id":    gh.msgID,
			"event":     gh.eventType,
			"owner":     owner,
			"repo":      repo,
			"check_run": checkRun.GetName(),
			"message":   "updating check run",
		}))
		return errors.Wrap(err, "updating check run")
	}
	return nil
}

// handleCheckRunRerequested restarts the task associated with the check run that was rerequested to be re-run and
// updates the check run to indicate that the task has been restarted.
func (gh *githubHookApi) handleCheckRunRerequested(ctx context.Context, event *github.CheckRunEvent) gimlet.Responder {
	owner := event.Repo.Owner.GetLogin()
	repo := event.Repo.GetName()

	checkRun := event.GetCheckRun()
	if checkRun == nil {
		grip.Error(ctx, message.Fields{
			"source":  "GitHub hook",
			"msg_id":  gh.msgID,
			"event":   gh.eventType,
			"owner":   owner,
			"repo":    repo,
			"message": "unable to find check run in event",
		})
		return gimlet.NewJSONInternalErrorResponse(errors.New("check run not sent from GitHub event"))
	}

	err := gh.rerunCheckRun(ctx, owner, repo, int(event.GetSender().GetID()), checkRun)
	if err != nil {
		return gimlet.NewJSONInternalErrorResponse(errors.Wrapf(err, "rerunning check run '%s'", checkRun.GetName()))
	}
	return nil
}

// handleCheckSuiteRerequested restarts the task associated with the check suite that was rerequested to be re-run and
// updates the check suite to indicate that the task has been restarted.
func (gh *githubHookApi) handleCheckSuiteRerequested(ctx context.Context, event *github.CheckSuiteEvent) gimlet.Responder {
	owner := event.Repo.Owner.GetLogin()
	repo := event.Repo.GetName()
	checkRunIDs, err := thirdparty.ListCheckRunCheckSuite(ctx, owner, repo, event.CheckSuite.GetID())
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"source":      "GitHub hook",
			"msg_id":      gh.msgID,
			"event":       gh.eventType,
			"owner":       owner,
			"repo":        repo,
			"check_suite": event.CheckSuite.GetID(),
			"message":     "unable to list check runs for check suite",
		}))
		return gimlet.NewJSONInternalErrorResponse(errors.Wrap(err, "listing check runs for check suite"))
	}
	catcher := grip.NewBasicCatcher()
	for _, checkRunID := range checkRunIDs {
		checkRun, err := thirdparty.GetCheckRun(ctx, owner, repo, checkRunID)
		if err != nil {
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"source":    "GitHub hook",
				"msg_id":    gh.msgID,
				"event":     gh.eventType,
				"owner":     owner,
				"repo":      repo,
				"check_run": checkRunID,
				"message":   "unable to find check run in event",
			}))
			catcher.Add(errors.Wrapf(err, "getting check run '%d'", checkRunID))
		}
		if err := gh.rerunCheckRun(ctx, owner, repo, int(event.GetSender().GetID()), checkRun); err != nil {
			catcher.Add(errors.Wrapf(err, "rerunning check run '%d'", checkRunID))
		}
	}
	if catcher.HasErrors() {
		return gimlet.NewJSONInternalErrorResponse(catcher.Resolve())
	}
	return nil
}

func (gh *githubHookApi) handleMergeGroupChecksRequested(ctx context.Context, event *github.MergeGroupEvent) gimlet.Responder {
	org := event.GetOrg().GetLogin()
	repo := event.GetRepo().GetName()
	branch := strings.TrimPrefix(event.MergeGroup.GetBaseRef(), "refs/heads/")
	grip.Info(ctx, message.Fields{
		"source":   "GitHub hook",
		"msg_id":   gh.msgID,
		"event":    gh.eventType,
		"org":      org,
		"repo":     repo,
		"branch":   branch,
		"sender":   event.GetSender().GetLogin(),
		"base_sha": event.GetMergeGroup().GetBaseSHA(),
		"head_sha": event.GetMergeGroup().GetHeadSHA(),
		"message":  "merge group received",
	})
	// Ensure that a project has merge queue enabled before creating an intent.
	// Otherwise, intent processing emits an unactionable failing status to GitHub.
	projectRef, err := model.FindOneProjectRefWithCommitQueueByOwnerRepoAndBranch(ctx, org, repo, branch)
	if err != nil {
		return gimlet.NewJSONInternalErrorResponse(errors.Wrap(err, "finding project ref"))
	}
	if projectRef == nil {
		grip.Info(ctx, message.Fields{
			"source":   "GitHub hook",
			"msg_id":   gh.msgID,
			"event":    gh.eventType,
			"org":      org,
			"repo":     repo,
			"branch":   branch,
			"base_sha": event.GetMergeGroup().GetBaseSHA(),
			"head_sha": event.GetMergeGroup().GetHeadSHA(),
			"message":  "GitHub merge group ignored because Evergreen merge queue is not enabled",
		})
		return nil
	}
	if err := gh.AddIntentForGithubMerge(ctx, event, projectRef.Id); err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"source":   "GitHub hook",
			"msg_id":   gh.msgID,
			"event":    gh.eventType,
			"org":      org,
			"repo":     repo,
			"branch":   branch,
			"base_sha": event.GetMergeGroup().GetBaseSHA(),
			"head_sha": event.GetMergeGroup().GetHeadSHA(),
			"message":  "adding project intent",
		}))
		return gimlet.NewJSONInternalErrorResponse(errors.Wrap(err, "adding patch intent"))
	}
	return nil
}

// AddIntentForGithubMerge creates and inserts an intent document in response to a GitHub merge group event.
func (gh *githubHookApi) AddIntentForGithubMerge(ctx context.Context, mg *github.MergeGroupEvent, projectID string) error {
	intent, err := patch.NewGithubMergeIntent(ctx, gh.msgID, patch.AutomatedCaller, mg)
	if err != nil {
		return errors.Wrap(err, "creating GitHub merge intent")
	}
	if err := data.AddGitHubIntent(ctx, intent, projectID, gh.queue); err != nil {
		return errors.Wrap(err, "saving GitHub merge intent")
	}
	return nil
}

// handleMergeGroupDestroyed processes a "destroyed" MergeGroupEvent. It marks
// merge queue patches as removed from the queue and cancels their tasks.
func (gh *githubHookApi) handleMergeGroupDestroyed(ctx context.Context, event *github.MergeGroupEvent) gimlet.Responder {
	org := event.GetOrg().GetLogin()
	repo := event.GetRepo().GetName()
	headSHA := event.GetMergeGroup().GetHeadSHA()
	reason := event.GetReason()

	grip.Info(ctx, message.Fields{
		"source":   "GitHub hook",
		"msg_id":   gh.msgID,
		"event":    gh.eventType,
		"org":      org,
		"repo":     repo,
		"head_sha": headSHA,
		"reason":   reason,
		"message":  "merge group destroyed",
	})

	updatedPatches, err := model.RemoveMergeGroupFromQueue(ctx, model.MergeGroupRemovalOptions{
		Org:           org,
		Repo:          repo,
		HeadSHA:       headSHA,
		HeadRef:       event.GetMergeGroup().GetHeadRef(),
		Reason:        reason,
		EndTimeSource: patch.MergeQueueEndTimeSourceGitHubWebhookDestroyed,
	})
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"source":   "GitHub hook",
			"msg_id":   gh.msgID,
			"event":    gh.eventType,
			"org":      org,
			"repo":     repo,
			"head_sha": headSHA,
			"reason":   reason,
			"message":  "error removing merge group's patches from the merge queue",
		}))
		return gimlet.NewJSONInternalErrorResponse(errors.Wrap(err, "removing merge group's patches from the merge queue"))
	}

	// Start a new job to collect metrics about the item if it wasn't merged.
	if rootPatchIdx := slices.IndexFunc(updatedPatches, func(p patch.Patch) bool { return !p.IsChild() }); rootPatchIdx >= 0 && reason != thirdparty.MergeQueueReasonMerged {
		removalDetailJob := units.NewMergeQueueRemovalDetailJob(updatedPatches[rootPatchIdx].Project, org, repo, event.GetMergeGroup().GetHeadRef(), headSHA, reason, gh.receivedAt)
		grip.Warning(ctx, message.WrapError(amboy.EnqueueUniqueJob(ctx, gh.queue, removalDetailJob), message.Fields{
			"source":   "GitHub hook",
			"msg_id":   gh.msgID,
			"org":      org,
			"repo":     repo,
			"head_sha": headSHA,
			"message":  "could not enqueue merge queue removal detail job",
		}))
	}

	logFields := message.Fields{
		"source":   "GitHub hook",
		"msg_id":   gh.msgID,
		"event":    gh.eventType,
		"org":      org,
		"repo":     repo,
		"head_sha": headSHA,
		"reason":   reason,
	}

	if len(updatedPatches) > 0 {
		logFields["patches_updated"] = len(updatedPatches)
		logFields["message"] = "successfully processed merge group destroyed event"
	} else {
		logFields["message"] = "no patches updated when marking merge group as removed"
	}

	grip.Info(ctx, logFields)

	return gimlet.NewJSONResponse(struct{}{})
}

// handleComment parses a given comment and takes the relevant action, if it's an Evergreen-tracked comment.
func (gh *githubHookApi) handleComment(ctx context.Context, event *github.IssueCommentEvent) error {
	if !event.Issue.IsPullRequest() {
		return nil
	}

	commentBody := event.Comment.GetBody()
	commentAction := event.GetAction()
	if commentAction == "deleted" {
		return nil
	}

	if triggerPatch := triggersPatch(commentBody); triggerPatch {
		callerType := parsePRCommentForCaller(commentBody)
		var alias string
		if isPatchComment(commentBody) {
			alias = parsePRCommentForAlias(commentBody)
		}
		grip.Info(ctx, gh.getCommentLogWithMessage(event, fmt.Sprintf("'%s' triggered", commentBody)))

		err := gh.createPRPatch(ctx, event.Repo.Owner.GetLogin(), event.Repo.GetName(), callerType, alias, event.GetSender(), event.Issue.GetNumber())
		grip.Error(ctx, message.WrapError(err, gh.getCommentLogWithMessage(event,
			fmt.Sprintf("can't create PR for '%s'", commentBody))))
		return errors.Wrap(err, "creating patch")
	}

	if triggersStatusRefresh(commentBody) {
		grip.Info(ctx, gh.getCommentLogWithMessage(event, fmt.Sprintf("'%s' triggered", commentBody)))

		err := gh.refreshPatchStatus(ctx, event.Repo.Owner.GetLogin(), event.Repo.GetName(), event.Issue.GetNumber())
		grip.Error(ctx, message.WrapError(err, gh.getCommentLogWithMessage(event,
			"problem triggering status refresh")))
		return errors.Wrap(err, "triggering status refresh")
	}

	if triggersHelpText(commentBody) {
		grip.Info(ctx, gh.getCommentLogWithMessage(event, fmt.Sprintf("'%s' triggered", commentBody)))
		err := gh.displayHelpText(ctx, event.Repo.Owner.GetLogin(), event.Repo.GetName(), event.Issue.GetNumber())
		grip.Error(ctx, message.WrapError(err, gh.getCommentLogWithMessage(event,
			"problem sending help comment")))
		return errors.Wrap(err, "sending help comment")
	}

	if isKeepDefinitionsComment(commentBody) {
		grip.Info(ctx, gh.getCommentLogWithMessage(event, fmt.Sprintf("'%s' triggered", commentBody)))

		authorized, err := gh.authorizeGitHubUser(ctx, event.Repo.Owner.GetLogin(), event.Repo.GetName(), event.Issue.GetNumber(), event.GetSender())
		if !authorized {
			return errors.Wrap(err, "commenting on PR about unauthorized sender")
		}

		err = gh.keepPRPatchDefinition(ctx, event.Repo.Owner.GetLogin(), event.Repo.GetName(), event.Issue.GetNumber())

		grip.Error(ctx, message.WrapError(err, gh.getCommentLogWithMessage(event,
			"problem keeping pr patch definitions")))

		return errors.Wrap(err, "keeping pr patch definition")

	}

	if isResetDefinitionsComment(commentBody) {
		grip.Info(ctx, gh.getCommentLogWithMessage(event, fmt.Sprintf("'%s' triggered", commentBody)))

		authorized, err := gh.authorizeGitHubUser(ctx, event.Repo.Owner.GetLogin(), event.Repo.GetName(), event.Issue.GetNumber(), event.GetSender())
		if !authorized {
			return errors.Wrap(err, "commenting on PR about unauthorized sender")
		}

		err = gh.resetPRPatchDefinition(ctx, event.Repo.Owner.GetLogin(), event.Repo.GetName(), event.Issue.GetNumber())

		grip.Error(ctx, message.WrapError(err, gh.getCommentLogWithMessage(event,
			"problem resetting pr patch definitions")))

		return errors.Wrap(err, "resetting pr patch definition")

	}

	return nil
}

func (gh *githubHookApi) getCommentLogWithMessage(event *github.IssueCommentEvent, msg string) message.Fields {
	return message.Fields{
		"source":    "GitHub hook",
		"msg_id":    gh.msgID,
		"event":     gh.eventType,
		"repo":      event.GetRepo().GetFullName(),
		"pr_number": event.GetIssue().GetNumber(),
		"user":      event.GetSender().GetLogin(),
		"message":   msg,
	}
}

func (gh *githubHookApi) displayHelpText(ctx context.Context, owner, repo string, prNum int) error {
	pr, err := gh.sc.GetGitHubPR(ctx, owner, repo, prNum)
	if err != nil {
		return errors.Wrap(err, "getting PR from GitHub API")
	}

	if pr == nil || pr.Base == nil || pr.Base.Ref == nil {
		return errors.New("PR contains no base branch label")
	}
	branch := pr.Base.GetRef()
	repoRef, err := model.FindRepoRefByOwnerAndRepo(ctx, owner, repo)
	if err != nil {
		return errors.Wrapf(err, "fetching repo ref for '%s'%s'", owner, repo)
	}
	projectRefs, err := model.FindMergedEnabledProjectRefsByRepoAndBranch(ctx, owner, repo, branch)
	if err != nil {
		return errors.Wrapf(err, "fetching merged project refs for repo '%s/%s' with branch '%s'",
			owner, repo, branch)
	}

	helpMarkdown := getHelpTextFromProjects(repoRef, projectRefs)
	return gh.sc.AddCommentToPR(ctx, owner, repo, prNum, helpMarkdown)
}

func getHelpTextFromProjects(repoRef *model.RepoRef, projectRefs []model.ProjectRef) string {
	var manualPRProjectEnabled, autoPRProjectEnabled bool

	canInheritRepoPRSettings := true
	for _, p := range projectRefs {
		if p.Enabled && p.IsManualPRTestingEnabled() {
			manualPRProjectEnabled = true
		}
		if p.Enabled && p.IsAutoPRTestingEnabled() {
			autoPRProjectEnabled = true
		}
		// If the project is explicitly disabled, then we shouldn't consider if the repo allows for PR testing.
		if !p.Enabled {
			canInheritRepoPRSettings = false
		}
	}

	// If the branch isn't explicitly disabled, also consider the repo settings.
	if canInheritRepoPRSettings && repoRef != nil {
		if repoRef.IsManualPRTestingEnabled() {
			manualPRProjectEnabled = true
		}
		if repoRef.IsAutoPRTestingEnabled() {
			autoPRProjectEnabled = true
		}
	}

	formatStr := "- `%s`    - %s\n"
	res := fmt.Sprintf("### %s\n", "Available Evergreen Comment Commands")
	if autoPRProjectEnabled {
		res += fmt.Sprintf(formatStr, retryComment, "attempts to create a new PR patch; "+
			"this is useful when something went wrong with automatically creating PR patches")
	}
	if manualPRProjectEnabled {
		res += fmt.Sprintf(formatStr, patchComment, "attempts to create a new PR patch; "+
			"this is required to create a PR patch when only manual PR testing is enabled (use `--alias` to specify a patch alias)")
	}
	if autoPRProjectEnabled || manualPRProjectEnabled {
		res += fmt.Sprintf(formatStr, keepDefinitionsComment, "reuse the tasks from the previous patch in subsequent patches")
		res += fmt.Sprintf(formatStr, resetDefinitionsComment, "reset the patch tasks to the original definition")
		res += fmt.Sprintf(formatStr, refreshStatusComment, "resyncs PR GitHub checks")
	}
	if !autoPRProjectEnabled && !manualPRProjectEnabled {
		res = "No commands available for this branch."
	}
	return res
}

// shouldSkipCIForGraphite calls the Graphite CI optimizer endpoint to determine
// whether to skip creating a patch intent for the PR.
func shouldSkipCIForGraphite(ctx context.Context, owner, repo string, prNumber int, sha, ref, headRef string) (bool, error) {
	settings, err := evergreen.GetConfig(ctx)
	if err != nil {
		return false, errors.Wrap(err, "getting evergreen settings")
	}
	if settings.Graphite.ServerURL == "" || settings.Graphite.CIOptimizationToken == "" {
		return false, nil
	}

	optimizerEndpoint := fmt.Sprintf("%s/api/v1/ci/optimizer", settings.Graphite.ServerURL)

	// TODO DEVPROD-26489: Currently the 'kind' is hardcoded to GITHUB_ACTIONS because that is one of the only
	// CI system that Graphite supports. Once Graphite supports more CI systems, we should
	// make this dynamic based on the CI system Evergreen is running in, as well as delete the 'run' section.
	requestBody := map[string]any{
		"token": settings.Graphite.CIOptimizationToken,
		"caller": map[string]any{
			"name":    "evergreen",
			"version": evergreen.BuildRevision,
		},
		"context": map[string]any{
			"kind": graphiteKind,
			"repository": map[string]any{
				"owner": owner,
				"name":  repo,
			},
			"pr":       prNumber,
			"sha":      sha,
			"ref":      ref,
			"head_ref": headRef,
			"run": map[string]any{
				"workflow": "required",
				"job":      "required",
				"run":      0,
			},
		},
	}

	requestBodyBytes, err := json.Marshal(requestBody)
	if err != nil {
		return false, errors.Wrap(err, "marshaling request body")
	}

	ctx, cancel := context.WithTimeout(ctx, graphiteTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, optimizerEndpoint, bytes.NewReader(requestBodyBytes))
	if err != nil {
		return false, errors.Wrap(err, "creating request")
	}
	req.Header.Set("Content-Type", "application/json")

	client := utility.WithOTelTracing(utility.GetHTTPClient())
	defer utility.PutHTTPClient(client)

	resp, err := client.Do(req)
	if err != nil {
		return false, errors.Wrap(err, "making request")
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		grip.Warning(ctx, message.Fields{
			"message":  "Invalid authentication. Skipping Graphite checks.",
			"owner":    owner,
			"repo":     repo,
			"pr":       prNumber,
			"sha":      sha,
			"ref":      ref,
			"head_ref": headRef,
		})
		return false, nil
	}

	if resp.StatusCode == http.StatusPaymentRequired {
		grip.Warning(ctx, message.Fields{
			"message":  "Your Graphite plan does not support the CI Optimizer. Please upgrade your plan to use this feature.",
			"owner":    owner,
			"repo":     repo,
			"pr":       prNumber,
			"sha":      sha,
			"ref":      ref,
			"head_ref": headRef,
		})
		return false, errors.New("Graphite plan does not support CI optimizer")
	}

	if resp.StatusCode != http.StatusOK {
		grip.Warning(ctx, message.Fields{
			"message":      "Response returned a non-200 status. Skipping Graphite checks.",
			"owner":        owner,
			"repo":         repo,
			"pr":           prNumber,
			"sha":          sha,
			"ref":          ref,
			"head_ref":     headRef,
			"status":       resp.StatusCode,
			"request_body": string(requestBodyBytes),
		})
		return false, errors.Errorf("non-200 response from Graphite CI optimizer: %d", resp.StatusCode)
	}

	// Parse the response body
	var responseBody struct {
		Skip bool `json:"skip"`
	}

	if err = utility.ReadJSON(resp.Body, &responseBody); err != nil {
		return false, errors.Wrap(err, "reading response body")
	}

	return responseBody.Skip, nil
}

func (gh *githubHookApi) createPRPatch(ctx context.Context, owner, repo, calledBy, alias string, sender *github.User, prNumber int) error {
	pr, err := thirdparty.GetGithubPullRequest(ctx, owner, repo, prNumber, nil)
	if err != nil {
		return errors.Wrapf(err, "getting PR for repo '%s:%s', PR #%d", owner, repo, prNumber)
	}

	baseBranch := pr.Base.GetRef()
	if isGraphiteBaseBranch(baseBranch) {
		// Graphite recommends skipping CI when the PR has a graphite-base
		// branch. This is because the branch is only temporary; Graphite is
		// still rebasing the PR or there's a merge conflict that blocks it from
		// completing the rebase. The graphite-base branch will also be deleted
		// eventually, which can cause CI failures.
		// Docs: https://graphite.dev/docs/setup-recommended-ci-settings#ignore-graphite%E2%80%99s-temporary-branches-in-your-ci

		// Because Evergreen is not going to run tests, comment back to the user
		// that they cannot manually trigger Evergreen with a PR comment until
		// Graphite finishes rebasing the PR.
		graphiteRebaseComment := fmt.Sprintf("Graphite is still rebasing this PR (current base branch: \"%s\"), so the PR is not in a good state to run CI tests. CI tests will start after Graphite finishes rebasing. Please view this PR in the Graphite UI to see its current status and diagnose any issues that would block rebases such as merge conflicts.", baseBranch)
		return gh.sc.AddCommentToPR(ctx, owner, repo, prNumber, graphiteRebaseComment)
	}

	return gh.AddIntentForPR(ctx, pr, pr.User.GetLogin(), calledBy, alias, sender, true)
}

// authorizeGitHubUser returns whether the sender is allowed to trigger CI
// actions on the repo. Unauthorized senders are told so in a PR comment.
func (gh *githubHookApi) authorizeGitHubUser(ctx context.Context, owner, repo string, prNum int, sender *github.User) (bool, error) {
	authorized, err := gh.isGitHubUserAuthorized(ctx, gh.settings.GithubPRCreatorOrg, owner, repo, sender)
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message": "checking GitHub user authorization",
			"sender":  sender.GetLogin(),
			"owner":   owner,
			"repo":    repo,
			"pr_num":  prNum,
		}))
	}
	if authorized {
		return true, nil
	}
	grip.Debug(ctx, message.Fields{
		"message": "GitHub user is not authorized to trigger CI",
		"sender":  sender.GetLogin(),
		"owner":   owner,
		"repo":    repo,
		"pr_num":  prNum,
	})
	unauthorizedComment := fmt.Sprintf("GitHub user %s is not authorized to trigger Evergreen CI.", sender.GetLogin())
	return false, gh.sc.AddCommentToPR(ctx, owner, repo, prNum, unauthorizedComment)
}

// keepPRPatchDefinition looks for the most recent patch created for the pr number and updates the
// RepeatPatchIdNextPatch field in the githubPatchData to the patch id of the latest patch.
// When the next github patch intent is created for that PR, it will look at this field on the last pr patch
// to determine if the task definitions should be reused from the specified ID or the default definition
func (gh *githubHookApi) keepPRPatchDefinition(ctx context.Context, owner, repo string, prNumber int) error {
	p, err := patch.FindLatestGithubPRPatch(ctx, owner, repo, prNumber)
	if err != nil || p == nil {
		return errors.Wrap(err, "getting most recent patch for pr")
	}
	if p.GithubPatchData.MergeQueueTestPR {
		return gh.sc.AddCommentToPR(ctx, owner, repo, prNumber, mergeQueueTestPRDefinitionsComment)
	}
	return p.UpdateRepeatPatchId(ctx, p.Id.Hex())
}

func (gh *githubHookApi) resetPRPatchDefinition(ctx context.Context, owner, repo string, prNumber int) error {
	p, err := patch.FindLatestGithubPRPatch(ctx, owner, repo, prNumber)
	if err != nil {
		return errors.Wrap(err, "getting most recent patch for pr")
	}
	if p == nil {
		return errors.Errorf("couldn't find patch for PR '%s/%s:%d'", owner, repo, prNumber)
	}
	if p.GithubPatchData.MergeQueueTestPR {
		return gh.sc.AddCommentToPR(ctx, owner, repo, prNumber, mergeQueueTestPRDefinitionsComment)
	}
	return p.UpdateRepeatPatchId(ctx, "")
}

func (gh *githubHookApi) refreshPatchStatus(ctx context.Context, owner, repo string, prNumber int) error {
	p, err := patch.FindLatestGithubPRPatch(ctx, owner, repo, prNumber)
	if err != nil {
		return errors.Wrap(err, "finding patch")
	}
	if p == nil {
		return errors.Errorf("couldn't find patch for PR '%s/%s:%d'", owner, repo, prNumber)
	}
	if p.Version == "" {
		return errors.Errorf("patch '%s' not finalized", p.Version)
	}

	job := units.NewGithubStatusRefreshJob(p)
	job.Run(ctx)
	return errors.Wrapf(job.Error(), "refreshing GitHub statuses for patch '%s'", p.Id.Hex())
}

// AddIntentForPR processes a PR and decides whether to create a patch for it or not. It does this by checking a
// few things:
// - If the PR has any skip CI labels in the title or description, it will skip creating a patch.
// - If overrideExisting is false, it will only create a patch if no other patch exists with the same head sha.
// - If overrideExisting is true, it will abort any other patches with the same head sha and create a new patch.
// GitHub checks only allow one check per head sha, so we need to abort any other patches with the same head sha
// before creating a new one. For example, if multiple patches with the same head sha exist, the PR(s) will get
// both updates from patches and be in a race condition for which one GitHub checks shows last- so we want
// to avoid this state when possible.
func (gh *githubHookApi) AddIntentForPR(ctx context.Context, pr *github.PullRequest, owner, calledBy, alias string, sender *github.User, overrideExisting bool) error {
	// Verify that the owner/repo uses PR testing before inserting the intent.
	baseRepoName := pr.Base.Repo.GetFullName()
	baseOwnerRepo := strings.Split(baseRepoName, "/")
	if len(baseOwnerRepo) != 2 {
		return errors.New("PR base repo name is invalid (expected [owner]/[repo])")
	}
	baseBranch := pr.Base.GetRef()
	projectRef, err := model.FindOneProjectRefByRepoAndBranchWithPRTesting(ctx, baseOwnerRepo[0],
		baseOwnerRepo[1], baseBranch, calledBy)
	if err != nil {
		return errors.Wrap(err, "finding project ref for patch")
	}
	if projectRef == nil {
		grip.Info(ctx, message.Fields{
			"message": "skipping CI on PR due to no project ref with PR testing found",
			"owner":   pr.Base.User.GetLogin(),
			"repo":    pr.Base.Repo.GetName(),
			"ref":     pr.Head.GetRef(),
			"pr_num":  pr.GetNumber(),
		})
		return nil
	}

	// Only PR comments override existing patches. A comment would start a new
	// merge queue run, possibly with fewer tasks.
	if overrideExisting && projectRef.CommitQueue.IsMergeQueueTestPR(pr.GetUser().GetLogin(), pr.Head.GetRef()) {
		return gh.sc.AddCommentToPR(ctx, baseOwnerRepo[0], baseOwnerRepo[1], pr.GetNumber(), mergeQueueTestPRPatchComment)
	}
	if sender != nil {
		authorized, err := gh.authorizeGitHubUser(ctx, baseOwnerRepo[0], baseOwnerRepo[1], pr.GetNumber(), sender)
		if !authorized {
			return err
		}
	}

	if isGraphiteBaseBranch(baseBranch) {
		// Graphite recommends skipping CI when the PR has a base branch of
		// graphite-base/* This is because the branch is only temporarily used
		// for rebasing; Graphite is still rebasing the PR or there's a merge
		// conflict that blocks it from completing the rebase. The
		// graphite-base/* branch wil be deleted eventually, which can cause CI
		// failures, so the recommendation is not to run tests on it at all.
		// Docs: https://graphite.dev/docs/setup-recommended-ci-settings#ignore-graphite%E2%80%99s-temporary-branches-in-your-ci
		grip.Info(ctx, message.Fields{
			"message":     "skipping CI on PR because the base branch is a Graphite temporary branch, so Graphite is still rebasing the PR or encountered a merge conflict",
			"owner":       pr.Base.User.GetLogin(),
			"repo":        pr.Base.Repo.GetName(),
			"pr_num":      pr.GetNumber(),
			"base_branch": baseBranch,
			"head_ref":    pr.Head.GetRef(),
		})

		// Send a failure status back just to inform the user that CI is
		// intentionally being skipped.
		update := units.NewGithubStatusUpdateJobForProcessingError(
			thirdparty.GithubStatusDefaultContext,
			baseOwnerRepo[0],
			baseOwnerRepo[1],
			pr.Head.GetSHA(),
			"Graphite is still rebasing this PR, skipping CI. See Graphite UI for more info.",
			"",
		)
		update.Run(ctx)
		if err := update.Error(); err != nil {
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"message":     "could not send back error for GitHub PR status due to Graphite temporary branch",
				"owner":       pr.Base.User.GetLogin(),
				"repo":        pr.Base.Repo.GetName(),
				"pr_num":      pr.GetNumber(),
				"base_branch": pr.Base.GetRef(),
				"head_ref":    pr.Head.GetRef(),
			}))
			return errors.Wrap(err, "sending failed GitHub status for Graphite temporary PR")
		}
		return nil
	}

	mergeBase, err := thirdparty.GetPullRequestMergeBase(ctx, pr)
	if err != nil {
		return errors.Wrapf(err, "getting merge base between branches '%s' and '%s'", pr.Base.GetLabel(), pr.Head.GetLabel())
	}

	ghi, err := patch.NewGithubIntent(ctx, gh.msgID, owner, calledBy, alias, mergeBase, pr)
	if err != nil {
		return errors.Wrap(err, "creating GitHub patch intent")
	}
	// If there are no errors with the PR, verify that we aren't skipping CI before adding the intent.
	for _, label := range skipCILabels {
		title := strings.ToLower(pr.GetTitle())
		limitedDesc := strings.ToLower(pr.GetBody())
		if len(limitedDesc) >= skipCIDescriptionCharLimit {
			limitedDesc = limitedDesc[:skipCIDescriptionCharLimit]
		}
		if strings.Contains(title, label) || strings.Contains(limitedDesc, label) {
			grip.Info(ctx, message.Fields{
				"message": "skipping CI on PR due to skip label in title/description",
				"owner":   pr.Base.User.GetLogin(),
				"repo":    pr.Base.Repo.GetName(),
				"ref":     pr.Head.GetRef(),
				"pr_num":  pr.GetNumber(),
				"label":   label,
			})
			return nil
		}
	}

	conflictingPatches, err := getOtherPatchesWithHash(ctx, pr.Head.GetSHA(), baseOwnerRepo[0], baseOwnerRepo[1], pr.GetNumber())
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message":           "error getting same hash patches",
			"owner":             pr.Base.User.GetLogin(),
			"repo":              pr.Base.Repo.GetName(),
			"ref":               pr.Head.GetRef(),
			"pr_num":            pr.GetNumber(),
			"hash":              pr.Head.GetSHA(),
			"override_existing": overrideExisting,
		}))
		return errors.Wrapf(err, "getting same hash patches")
	}

	// If no conflicting patches exist, we can create the patch
	if len(conflictingPatches) == 0 {
		return errors.Wrap(data.AddGitHubIntent(ctx, ghi, projectRef.Id, gh.queue), "saving GitHub patch intent")
	}

	// If we don't want to override any existing patches, comment to inform the user and no-op.
	if !overrideExisting {
		// We want to comment on explaining why a new patch will not be ran.
		grip.Info(ctx, message.Fields{
			"message":         "skipping CI on PR due to patch already existing",
			"owner":           pr.Base.User.GetLogin(),
			"repo":            pr.Base.Repo.GetName(),
			"ref":             pr.Head.GetRef(),
			"pr_num":          pr.GetNumber(),
			"head_sha":        pr.Head.GetSHA(),
			"conflicting_prs": gh.comments.getLinksForPRPatches(conflictingPatches),
		})
		return gh.sc.AddCommentToPR(ctx, pr.Base.User.GetLogin(), pr.Base.Repo.GetName(), pr.GetNumber(), gh.comments.existingPatches(conflictingPatches))
	}

	// If we do want to override any existing patches, we override them and then create a new patch.
	if err = gh.overrideOtherPRs(ctx, pr, conflictingPatches); err != nil {
		return errors.Wrap(err, "overriding other PRs")
	}

	return errors.Wrap(data.AddGitHubIntent(ctx, ghi, projectRef.Id, gh.queue), "saving GitHub patch intent")
}

// prHeadNeedsPatch returns whether the PR's head commit has no patch and none on the way.
// A patch is on the way while an intent for the head commit is recent enough to still be processing.
func prHeadNeedsPatch(ctx context.Context, pr *github.PullRequest) (bool, error) {
	if pr == nil || pr.Base == nil || pr.Base.Repo == nil || pr.Head == nil {
		return false, errors.New("incomplete pull request event")
	}
	baseRepo := pr.Base.Repo
	headSHA := pr.Head.GetSHA()

	hasIntent, err := patch.HasGithubIntentForHead(ctx, baseRepo.GetFullName(), pr.GetNumber(), headSHA, time.Now().Add(-prPatchIntentGracePeriod))
	if err != nil {
		return false, errors.Wrap(err, "checking for a recent patch intent")
	}
	if hasIntent {
		return false, nil
	}

	latestPatch, err := patch.FindLatestGithubPRPatch(ctx, baseRepo.GetOwner().GetLogin(), baseRepo.GetName(), pr.GetNumber())
	if err != nil {
		return false, errors.Wrap(err, "finding latest PR patch")
	}
	return latestPatch == nil || latestPatch.GithubPatchData.HeadHash != headSHA, nil
}

// handlePRLabeled enqueues a job to add the tasks and child patches that the
// PR's labels apply to the PR's existing patch. The sender must be authorized to
// trigger CI, since labeling is an action by the sender rather than the PR author.
func (gh *githubHookApi) handlePRLabeled(ctx context.Context, event *github.PullRequestEvent) error {
	pr := event.GetPullRequest()
	if pr == nil || pr.Base == nil || pr.Base.Repo == nil || pr.Head == nil {
		return errors.New("incomplete pull request event")
	}

	owner := pr.Base.Repo.Owner.GetLogin()
	repo := pr.Base.Repo.GetName()

	// Only check the sender, which calls GitHub, if the repo and branch have PR testing.
	projectRef, err := model.FindOneProjectRefByRepoAndBranchWithPRTesting(ctx, owner, repo, pr.Base.GetRef(), patch.AutomatedCaller)
	if err != nil {
		return errors.Wrap(err, "finding project ref")
	}
	if projectRef == nil {
		return nil
	}
	// Unlike a comment or reopen, a label may have nothing to do with Evergreen,
	// so an unauthorized sender is ignored without a PR comment.
	authorized, err := gh.isGitHubUserAuthorized(ctx, gh.settings.GithubPRCreatorOrg, owner, repo, event.GetSender())
	if err != nil {
		return errors.Wrap(err, "checking sender authorization")
	}
	if !authorized {
		grip.Debug(ctx, message.Fields{
			"source":    "GitHub hook",
			"msg_id":    gh.msgID,
			"message":   "GitHub user is not authorized to trigger CI, ignoring labeled event",
			"sender":    event.GetSender().GetLogin(),
			"owner":     owner,
			"repo":      repo,
			"pr_number": pr.GetNumber(),
		})
		return nil
	}

	labels := make([]string, 0, len(pr.Labels))
	for _, l := range pr.Labels {
		if l.GetName() != "" {
			labels = append(labels, l.GetName())
		}
	}
	job := units.NewGithubPRLabeledJob(gh.msgID, pr.Base.Repo.Owner.GetLogin(), pr.Base.Repo.GetName(), pr.Base.GetRef(), pr.GetNumber(), pr.Head.GetSHA(), labels)
	return errors.Wrap(amboy.EnqueueUniqueJob(ctx, gh.queue, job), "enqueueing GitHub PR labeled job")
}

// overrideOtherPRs aborts the given patches and comments on each patch's PR to inform the user that their patch
// was aborted in favor of the new one. If any errors from commenting occur, we still abort the patches, log them,
// and ignore them. If any errors from aborting patches occur, we comment again to inform the user that there was
// an error and to retry- and we fail the entire operation.
func (gh *githubHookApi) overrideOtherPRs(ctx context.Context, pr *github.PullRequest, patches []patch.Patch) error {
	grip.Info(ctx, message.Fields{
		"message":         "aborting existing CI on same SHA patches",
		"owner":           pr.Base.User.GetLogin(),
		"repo":            pr.Base.Repo.GetName(),
		"ref":             pr.Head.GetRef(),
		"pr_num":          pr.GetNumber(),
		"conflicting_prs": gh.comments.getLinksForPRPatches(patches),
	})

	commentsCatcher := grip.NewBasicCatcher()
	cancelCatcher := grip.NewBasicCatcher()
	for _, p := range patches {
		commentsCatcher.Wrap(gh.sc.AddCommentToPR(ctx, p.GithubPatchData.BaseOwner, p.GithubPatchData.BaseRepo, p.GithubPatchData.PRNumber, gh.comments.overriddenPR(pr)), "adding comment to overridden PR")
		err := model.CancelPatch(ctx, &p, task.AbortInfo{User: evergreen.GithubPatchUser, NewVersion: "", PRClosed: false})
		if err == nil {
			continue
		}
		cancelCatcher.Wrap(err, "canceling patch")
		commentsCatcher.Wrap(gh.sc.AddCommentToPR(ctx, pr.Base.User.GetLogin(), pr.Base.Repo.GetName(), pr.GetNumber(), "There was an issue aborting the other patches, please try 'evergreen retry' again."), "adding comment to overriding PR when error")
	}

	grip.Warning(ctx, message.WrapError(commentsCatcher.Resolve(), message.Fields{
		"message": "commenting on patches with same hash to cancel",
		"owner":   pr.Base.User.GetLogin(),
		"repo":    pr.Base.Repo.GetName(),
		"ref":     pr.Head.GetRef(),
		"pr_num":  pr.GetNumber(),
	}))
	grip.Error(ctx, message.WrapError(cancelCatcher.Resolve(), message.Fields{
		"message": "cancelling patches with same hash",
		"owner":   pr.Base.User.GetLogin(),
		"repo":    pr.Base.Repo.GetName(),
		"ref":     pr.Head.GetRef(),
		"pr_num":  pr.GetNumber(),
	}))

	if !cancelCatcher.HasErrors() {
		return errors.Wrap(gh.sc.AddCommentToPR(ctx, pr.Base.User.GetLogin(), pr.Base.Repo.GetName(), pr.GetNumber(), gh.comments.overridingPR(patches)), "adding comment to overriding PR")
	}

	cancelCatcher.Add(errors.Wrap(commentsCatcher.Resolve(), "commenting on patches with same hash to cancel"))
	return errors.Wrap(cancelCatcher.Resolve(), "aborting overridden patches")
}

// handleGitTag adds the tag to the version it was pushed to, and triggers a new version if applicable
func (gh *githubHookApi) handleGitTag(ctx context.Context, event *github.PushEvent) error {
	ctx, span := tracer.Start(ctx, "handle-git-tag")
	defer span.End()

	if err := validatePushTagEvent(event); err != nil {
		grip.Debug(ctx, message.WrapError(err, message.Fields{
			"source":  "GitHub hook",
			"message": "error validating event",
			"ref":     event.GetRef(),
			"event":   gh.eventType,
		}))
		return errors.Wrap(err, "validating event")
	}
	pusher := event.GetPusher().GetName()
	tag := model.GitTag{
		Tag:    strings.TrimPrefix(event.GetRef(), refTags),
		Pusher: pusher,
	}
	ownerAndRepo := strings.Split(event.Repo.GetFullName(), "/")
	owner, repo := ownerAndRepo[0], ownerAndRepo[1]

	if event.GetCreated() {
		return gh.handleCreatedGitTag(ctx, event, tag, owner, repo)
	} else if event.GetDeleted() {
		return gh.handleDeletedGitTag(ctx, event, tag, owner, repo)
	}

	grip.Debug(ctx, message.Fields{
		"source":  "GitHub hook",
		"msg_id":  gh.msgID,
		"event":   gh.eventType,
		"ref":     event.GetRef(),
		"owner":   owner,
		"repo":    repo,
		"tag":     tag,
		"message": "received unsupported git tag event",
	})

	return nil
}

func (gh *githubHookApi) handleCreatedGitTag(ctx context.Context, event *github.PushEvent, tag model.GitTag, owner, repo string) error {
	hash, err := thirdparty.GetTaggedCommitFromGithub(ctx, owner, repo, event.GetRef())
	if err != nil {
		grip.Debug(ctx, message.WrapError(err, message.Fields{
			"source":  "GitHub hook",
			"message": "getting tagged commit from GitHub",
			"ref":     event.GetRef(),
			"event":   gh.eventType,
			"owner":   owner,
			"repo":    repo,
			"tag":     tag,
		}))
		return errors.Wrapf(err, "getting commit for tag '%s'", tag.Tag)
	}
	projectRefs, err := model.FindMergedEnabledProjectRefsByOwnerAndRepo(ctx, owner, repo)
	if err != nil {
		grip.Debug(ctx, message.WrapError(err, message.Fields{
			"source":  "GitHub hook",
			"message": "error finding projects",
			"ref":     event.GetRef(),
			"event":   gh.eventType,
			"owner":   owner,
			"repo":    repo,
			"tag":     tag,
		}))
		return errors.Wrapf(err, "finding projects for repo '%s/%s'", owner, repo)
	}
	if len(projectRefs) == 0 {
		grip.Debug(ctx, message.Fields{
			"source":  "GitHub hook",
			"message": "no projects found",
			"ref":     event.GetRef(),
			"event":   gh.eventType,
			"owner":   owner,
			"repo":    repo,
			"tag":     tag,
		})
		return errors.Wrapf(err, "no projects found for repo '%s/%s'", owner, repo)
	}

	foundVersion := map[string]bool{}

	const (
		checkVersionAttempts      = 5
		checkVersionRetryMinDelay = 3500 * time.Millisecond
		checkVersionRetryMaxDelay = 15 * time.Second
	)

	catcher := grip.NewBasicCatcher()

	// iterate through all projects before retrying. Only retry on errors related to finding the version.
	err = utility.Retry(
		ctx,
		func() (bool, error) {
			retryCatcher := grip.NewBasicCatcher()
			for _, pRef := range projectRefs {
				if foundVersion[pRef.Id] {
					continue
				}
				var existingVersion *model.Version
				// If a version for this revision exists for this project, add tag
				// Retry in case a commit and a tag are pushed at around the same time, and the version isn't ready yet
				existingVersion, err = model.VersionFindOne(ctx, model.BaseVersionByProjectIdAndRevision(pRef.Id, hash))
				if err != nil {
					retryCatcher.Wrapf(err, "finding version for project '%s' with revision '%s'", pRef.Id, hash)
					continue
				}
				if existingVersion == nil {
					retryCatcher.Errorf("no version for project '%s' with revision '%s' to add tag to", pRef.Id, hash)
					continue
				}
				foundVersion[pRef.Id] = true
				grip.Debug(ctx, message.Fields{
					"source":  "GitHub hook",
					"message": "adding tag to version",
					"version": existingVersion.Id,
					"ref":     event.GetRef(),
					"event":   gh.eventType,
					"branch":  pRef.Branch,
					"owner":   pRef.Owner,
					"repo":    pRef.Repo,
					"hash":    hash,
					"tag":     tag,
				})

				if err = model.AddGitTag(ctx, existingVersion.Id, tag); err != nil {
					catcher.Wrapf(err, "adding tag '%s' to version '%s''", tag.Tag, existingVersion.Id)
					continue
				}

				revision := model.Revision{
					Author:          existingVersion.Author,
					AuthorID:        existingVersion.AuthorID,
					AuthorEmail:     existingVersion.AuthorEmail,
					Revision:        existingVersion.Revision,
					RevisionMessage: existingVersion.Message,
				}
				var v *model.Version
				v, err = gh.createVersionForTag(ctx, pRef, existingVersion, revision, tag)
				if err != nil {
					catcher.Wrapf(err, "adding new version for tag '%s'", tag.Tag)
					continue
				}
				if v != nil {
					grip.Info(ctx, message.Fields{
						"source":  "GitHub hook",
						"msg_id":  gh.msgID,
						"event":   gh.eventType,
						"ref":     event.GetRef(),
						"owner":   owner,
						"repo":    repo,
						"tag":     tag,
						"version": v.Id,
						"message": "triggered version from git tag",
					})
				}
			}
			return retryCatcher.HasErrors(), retryCatcher.Resolve()
		}, utility.RetryOptions{
			MaxAttempts: checkVersionAttempts,
			MinDelay:    checkVersionRetryMinDelay,
			MaxDelay:    checkVersionRetryMaxDelay,
		})
	catcher.Add(err)
	resolvedError := catcher.Resolve()
	grip.Error(ctx, message.WrapError(resolvedError, message.Fields{
		"source":  "GitHub hook",
		"msg_id":  gh.msgID,
		"event":   gh.eventType,
		"ref":     event.GetRef(),
		"owner":   owner,
		"repo":    repo,
		"tag":     tag,
		"message": "errors updating/creating versions for git tag",
	}))
	return errors.Wrap(resolvedError, "updating/creating versions for git tag")
}

func (gh *githubHookApi) handleDeletedGitTag(ctx context.Context, event *github.PushEvent, tag model.GitTag, owner, repo string) error {
	err := model.RemoveGitTagFromVersions(ctx, owner, repo, tag)
	if err != nil {
		grip.ErrorWhen(ctx, !errors.Is(err, context.Canceled), message.WrapError(err, message.Fields{
			"source":  "GitHub hook",
			"message": "removing tag from versions",
			"ref":     event.GetRef(),
			"event":   gh.eventType,
			"owner":   owner,
			"repo":    repo,
			"tag":     tag,
		}))
		return errors.Wrapf(err, "removing tag '%s' from versions", tag.Tag)
	}
	grip.Info(ctx, message.Fields{
		"source":  "GitHub hook",
		"msg_id":  gh.msgID,
		"event":   gh.eventType,
		"ref":     event.GetRef(),
		"owner":   owner,
		"repo":    repo,
		"tag":     tag,
		"message": "removed tag from versions",
	})
	return nil
}

func (gh *githubHookApi) createVersionForTag(ctx context.Context, pRef model.ProjectRef, existingVersion *model.Version,
	revision model.Revision, tag model.GitTag) (*model.Version, error) {
	if !pRef.IsGitTagVersionsEnabled() {
		return nil, nil
	}

	if !pRef.AuthorizedForGitTag(ctx, tag.Pusher, pRef.Owner, pRef.Repo) {
		grip.Debug(ctx, message.Fields{
			"source":             "GitHub hook",
			"msg_id":             gh.msgID,
			"event":              gh.eventType,
			"project":            pRef.Id,
			"project_identifier": pRef.Identifier,
			"tag":                tag,
			"message":            "user not authorized for git tag version",
		})
		metadata := model.VersionMetadata{
			Revision: revision,
			GitTag:   tag,
		}
		stubVersion, dbErr := repotracker.ShellVersionFromRevision(ctx, &pRef, metadata)
		if dbErr != nil {
			grip.Error(ctx, message.WrapError(dbErr, message.Fields{
				"message":            "error creating shell version",
				"project":            pRef.Id,
				"project_identifier": pRef.Identifier,
				"revision":           revision,
			}))
		}
		stubVersion.Errors = []string{errors.Errorf("user '%s' not authorized for git tag version", tag.Pusher).Error()}
		err := stubVersion.Insert(ctx)
		if err != nil {
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"message":            "error inserting stub version for failed git tag version",
				"project":            pRef.Id,
				"project_identifier": pRef.Identifier,
				"revision":           revision,
			}))
		}
		event.LogVersionStateChangeEvent(ctx, stubVersion.Id, evergreen.VersionFailed)
		userDoc, err := user.FindByGithubName(ctx, tag.Pusher)
		if err != nil {
			return nil, errors.Wrapf(err, "finding user '%s'", tag.Pusher)
		}
		if userDoc != nil {
			sender, err := evergreen.GetEnvironment().GetSender(evergreen.SenderEmail)
			if err != nil {
				return nil, errors.Wrap(err, "getting email sender")
			}

			subject, body := unauthorizedGitTagEmail(tag.Tag, tag.Pusher, fmt.Sprintf("https://spruce.corp.mongodb.com/project/%s/settings/github-commitqueue", pRef.Identifier))
			email := message.Email{
				Recipients:        []string{userDoc.EmailAddress},
				PlainTextContents: false,
				Subject:           subject,
				Body:              body,
			}
			composer := message.NewEmailMessage(level.Notice, email)
			sender.Send(ctx, composer)
		}
		return nil, nil
	}
	hasAliases, remotePath, err := model.HasMatchingGitTagAliasAndRemotePath(ctx, pRef.Id, tag.Tag)
	if err != nil {
		return nil, err
	}
	if !hasAliases {
		return nil, nil
	}
	metadata := model.VersionMetadata{
		Revision:   revision,
		GitTag:     tag,
		RemotePath: remotePath,
		Activate:   pRef.IsWaterfallEnabled(),
	}
	var projectInfo model.ProjectInfo
	if remotePath != "" {
		// run everything in the yaml that's provided
		if gh.settings == nil {
			gh.settings, err = evergreen.GetConfig(ctx)
			if err != nil {
				return nil, fmt.Errorf("getting admin settings: %w", err)
			}
		}
		projectInfo, err = gh.sc.GetProjectFromFile(ctx, pRef, remotePath, gh.settings)
		if err != nil {
			return nil, errors.Wrap(err, "loading project info from file")
		}
	} else {
		// use the standard project config with the git tag alias
		projectInfo, err = model.LoadProjectInfoForVersion(ctx, gh.settings, existingVersion, pRef.Id)
		if err != nil {
			return nil, errors.Wrapf(err, "getting project '%s'", pRef.Identifier)
		}
		metadata.Alias = evergreen.GitTagAlias
	}
	projectInfo.Ref = &pRef
	return gh.sc.CreateVersionFromConfig(ctx, &projectInfo, metadata)
}

func getOtherPatchesWithHash(ctx context.Context, githash, owner, repo string, prNum int) ([]patch.Patch, error) {
	patches, err := patch.Find(ctx, patch.ByGithash(githash, owner, repo))
	if err != nil {
		return nil, errors.Wrapf(err, "getting same hash patches")
	}
	// Remove a patch associated with this PR if applicable.
	filtered := []patch.Patch{}
	for _, p := range patches {
		if p.GithubPatchData.PRNumber != prNum {
			filtered = append(filtered, p)
		}
	}
	return filtered, nil
}

func unauthorizedGitTagEmail(tag, user, gitTagSettingsUrl string) (string, string) {
	subject := fmt.Sprintf("Creating Evergreen version for tag '%s' has failed!", tag)
	body := fmt.Sprintf(`<html>
	<head>
	</head>
	<body>
	<p>Version creation for git tag '%s' has failed.</p>
	<p>User '%s' is not authorized to create an Evergreen git tag version</p>
	<p>Manage your git tag authorization <a href="%s">here</a> in the project settings.</p>

	</body>
	</html>
	`, tag, user, gitTagSettingsUrl)
	return subject, body
}

func validatePushTagEvent(event *github.PushEvent) error {
	if len(strings.Split(event.Repo.GetFullName(), "/")) != 2 {
		return errors.New("repo name is invalid (expected [owner]/[repo])")
	}

	// check if tag is valid for project
	if event.GetRef() == "" {
		return errors.New("base ref is empty")
	}

	if event.GetSender().GetLogin() == "" || event.GetSender().GetID() == 0 {
		return errors.New("GitHub sender missing login name or UID")
	}

	if event.GetPusher().GetName() == "" {
		return errors.New("GitHub pusher missing login name")
	}
	return nil
}

func trimComment(comment string) string {
	// strings.Join(strings.Fields()) is to handle multiple spaces between words
	return strings.Join(strings.Fields(strings.ToLower(comment)), " ")
}

func isRetryComment(comment string) bool {
	return trimComment(comment) == retryComment
}

func isPatchComment(comment string) bool {
	return strings.HasPrefix(trimComment(comment), patchComment)
}

func isKeepDefinitionsComment(comment string) bool {
	return trimComment(comment) == keepDefinitionsComment
}

func isResetDefinitionsComment(comment string) bool {
	return trimComment(comment) == resetDefinitionsComment
}

// Return whether the patch should be created or not.
func triggersPatch(comment string) bool {
	return isPatchComment(comment) || isRetryComment(comment)
}

// Return the caller for the command.
func parsePRCommentForCaller(comment string) string {
	if isPatchComment(comment) {
		return patch.ManualCaller
	}
	if isRetryComment(comment) {
		return patch.AllCallers
	}
	return ""
}

// Return the alias from a comment like `evergreen patch --alias <alias>`
func parsePRCommentForAlias(comment string) string {
	comment = strings.TrimSpace(comment)
	expectedPrefix := strings.Join([]string{patchComment, aliasArgument}, " ")
	if !strings.HasPrefix(comment, expectedPrefix) {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(comment, expectedPrefix))
}

func triggersStatusRefresh(comment string) bool {
	return trimComment(comment) == refreshStatusComment
}

func triggersHelpText(comment string) bool {
	return trimComment(comment) == evergreenHelpComment
}

func isTag(ref string) bool {
	return strings.Contains(ref, refTags)
}

// isGraphiteBaseBranch returns true if the branch is a special temporary branch
// used by Graphite while it's rebasing the PR.
func isGraphiteBaseBranch(branch string) bool {
	return strings.HasPrefix(branch, "graphite-base/")
}
