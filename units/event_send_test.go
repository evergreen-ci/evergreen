package units

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/notification"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/mongodb/anser/bsonutil"
	"github.com/mongodb/grip/message"
	"github.com/mongodb/grip/send"
	"github.com/stretchr/testify/suite"
	"go.mongodb.org/mongo-driver/bson"
)

type eventNotificationSuite struct {
	suite.Suite

	suiteCtx context.Context
	ctx      context.Context
	cancel   context.CancelFunc

	env *mock.Environment

	notifications []notification.Notification
	webhook       *notification.Notification
	email         *notification.Notification
	slack         *notification.Notification
	jiraComment   *notification.Notification
	jiraIssue     *notification.Notification
}

type eventSendEnvironment struct {
	*mock.Environment
	githubSender send.Sender
	sender       send.Sender
}

func (e *eventSendEnvironment) GetGitHubSender(string, string, evergreen.CreateInstallationTokenFunc) (send.Sender, error) {
	return e.githubSender, nil
}

func (e *eventSendEnvironment) GetSender(key evergreen.SenderKey) (send.Sender, error) {
	if e.sender != nil {
		return e.sender, nil
	}
	return e.Environment.GetSender(key)
}

type eventSendErrorSender struct {
	send.Sender
	err   error
	sends int
}

// SendWithError returns the configured error without sending.
func (s *eventSendErrorSender) SendWithError(context.Context, message.Composer) error {
	s.sends++
	return s.err
}

type eventSendCaptureSender struct {
	send.Sender
	raw any
}

// SendWithError captures the message instead of sending it.
func (s *eventSendCaptureSender) SendWithError(_ context.Context, m message.Composer) error {
	s.raw = m.Raw()
	return nil
}

func TestEventNotificationJob(t *testing.T) {
	suite.Run(t, &eventNotificationSuite{})
}

func (s *eventNotificationSuite) SetupSuite() {
	s.suiteCtx, s.cancel = context.WithCancel(context.Background())
	s.suiteCtx = testutil.TestSpan(s.suiteCtx, s.T())
}

func (s *eventNotificationSuite) TearDownSuite() {
	s.cancel()
}

func (s *eventNotificationSuite) SetupTest() {
	s.ctx = testutil.TestSpan(s.suiteCtx, s.T())
	s.env = &mock.Environment{}
	s.NoError(s.env.Configure(s.ctx))

	s.NoError(db.ClearCollections(notification.Collection, notification.FailedWebhookCollection, event.SubscriptionsCollection, evergreen.ConfigCollection, patch.GitHubStatusResyncCollection))

	s.notifications = []notification.Notification{
		{
			ID:      "webhook",
			Project: "evergreen",
			Subscriber: event.Subscriber{
				Type: event.EvergreenWebhookSubscriberType,
				Target: event.WebhookSubscriber{
					URL:    "https://example.com",
					Secret: []byte("memes"),
				},
			},
			Payload: &util.EvergreenWebhook{
				Body: []byte("o hai"),
			},
		},
		{
			ID: "email",
			Subscriber: event.Subscriber{
				Type:   event.EmailSubscriberType,
				Target: "o@hai.hai",
			},
			Payload: message.Email{
				Subject: "o hai",
				Body:    "i'm a notification",
				Headers: map[string][]string{
					"such": {"much"},
				},
			},
		},
		{
			ID: "slack",
			Subscriber: event.Subscriber{
				Type:   event.SlackSubscriberType,
				Target: "#evg-test-channel",
			},
			Payload: notification.SlackPayload{
				Body: "Hi",
			},
		},

		{
			ID: "jira-comment",
			Subscriber: event.Subscriber{
				Type:   event.JIRACommentSubscriberType,
				Target: "EVG-2863",
			},
			Payload: "eventNotificationSuite jira comment message",
		},

		{
			ID: "jira-issue",
			Subscriber: event.Subscriber{
				Type: event.JIRAIssueSubscriberType,
				Target: event.JIRAIssueSubscriber{
					Project:   "SERVER",
					IssueType: "Build Failure",
				},
			},
			Payload: message.JiraIssue{
				Summary:     "Tell the evergreen team that they're awesome",
				Description: "The evergreen team is awesome. Inform them of it",
				Reporter:    "eliot.horowitz",
			},
		},
		{
			ID: "github-status",
			Subscriber: event.Subscriber{
				Type: event.GithubPullRequestSubscriberType,
				Target: event.GithubPullRequestSubscriber{
					Owner:    "evergreen-ci",
					Repo:     "evergreen",
					PRNumber: 1234,
					Ref:      "main",
				},
			},
			Payload: message.GithubStatus{
				Context: "evergreen",
				URL:     "https://example.com",
				State:   message.GithubStateFailure,
			},
			Metadata: notification.NotificationMetadata{PatchID: "patch-id"},
		},
	}
	s.webhook = &s.notifications[0]
	s.email = &s.notifications[1]
	s.slack = &s.notifications[2]
	s.jiraComment = &s.notifications[3]
	s.jiraIssue = &s.notifications[4]

	s.NoError(notification.InsertMany(s.ctx, s.notifications...))
}

func (s *eventNotificationSuite) notificationHasError(ctx context.Context, id string, pattern string) time.Time {
	n, err := notification.Find(ctx, id)
	s.Require().NoError(err)
	s.Require().NotNil(n)

	if len(pattern) == 0 {
		s.Empty(n.Error)

	} else {
		match, err := regexp.MatchString(pattern, n.Error)
		s.NoError(err)
		s.True(match, n.Error)
	}

	return n.SentAt
}

func (s *eventNotificationSuite) TestDegradedMode() {
	flags := evergreen.ServiceFlags{
		JIRANotificationsDisabled:    true,
		SlackNotificationsDisabled:   true,
		EmailNotificationsDisabled:   true,
		WebhookNotificationsDisabled: true,
		GithubStatusAPIDisabled:      true,
		BackgroundStatsDisabled:      true,
	}
	s.NoError(flags.Set(s.ctx))

	for i := range s.notifications {
		job := NewEventSendJob(s.notifications[i].ID, "").(*eventSendJob)
		job.env = evergreen.GetEnvironment()

		job.Run(s.ctx)
		s.NoError(job.Error())
	}

	s.NotZero(s.notificationHasError(s.ctx, s.webhook.ID, "sender is disabled, not sending notification"))

	// A disabled sender is also a non-delivery, so the webhook failure is
	// recorded for recovery.
	failedWebhooks, err := notification.FindFailedWebhooks(s.ctx, []string{"evergreen"})
	s.NoError(err)
	s.Require().Len(failedWebhooks, 1)
	s.Equal(s.webhook.ID, failedWebhooks[0].NotificationID)
}

func (s *eventNotificationSuite) TestEvergreenWebhook() {
	job := NewEventSendJob(s.webhook.ID, "").(*eventSendJob)
	job.env = s.env

	job.Run(s.ctx)
	s.NoError(job.Error())

	s.NotZero(s.notificationHasError(s.ctx, s.webhook.ID, ""))
	s.NoError(job.Error())

	msg, recv := s.env.InternalSender.GetMessageSafe()
	s.True(recv)
	s.NotPanics(func() {
		_ = msg.Message.Raw().(*util.EvergreenWebhook)
	})
}

func (s *eventNotificationSuite) TestAlreadySentNotificationNoops() {
	for range 2 {
		job := NewEventSendJob(s.webhook.ID, "").(*eventSendJob)
		job.env = s.env

		job.Run(s.ctx)
		s.NoError(job.Error())
	}

	_, recv := s.env.InternalSender.GetMessageSafe()
	s.True(recv)
	_, recv = s.env.InternalSender.GetMessageSafe()
	s.False(recv, "notification should only be sent once")
}

func (s *eventNotificationSuite) TestFailedWebhookSendIsRecorded() {
	sender := &eventSendErrorSender{
		Sender: s.env.InternalSender,
		err:    errors.New("webhook response was 404 (Not Found)"),
	}
	job := NewEventSendJob(s.webhook.ID, "").(*eventSendJob)
	job.env = &eventSendEnvironment{Environment: s.env, sender: sender}
	job.Run(s.ctx)

	s.Error(job.Error())
	s.NotZero(s.notificationHasError(s.ctx, s.webhook.ID, "webhook response was 404"))

	failedWebhooks, err := notification.FindFailedWebhooks(s.ctx, []string{"evergreen"})
	s.NoError(err)
	s.Require().Len(failedWebhooks, 1)
	s.Equal(s.webhook.ID, failedWebhooks[0].NotificationID)
	s.Equal("webhook response was 404 (Not Found)", failedWebhooks[0].Error)
}

func (s *eventNotificationSuite) TestRetryFailedWebhookWithoutSubscriptionRemovesRecordWithoutSending() {
	s.Require().NoError(s.webhook.MarkError(s.ctx, errors.New("webhook response was 404 (Not Found)")))
	failedWebhooks, err := notification.FindFailedWebhooks(s.ctx, []string{"evergreen"})
	s.Require().NoError(err)
	s.Require().Len(failedWebhooks, 1)

	job := NewRetryEventSendJob(s.webhook.ID, "").(*eventSendJob)
	job.env = s.env
	job.Run(s.ctx)
	s.NoError(job.Error())

	_, recv := s.env.InternalSender.GetMessageSafe()
	s.False(recv)

	count, err := db.Count(s.ctx, notification.FailedWebhookCollection, bson.M{})
	s.NoError(err)
	s.Zero(count)
}

func (s *eventNotificationSuite) TestRetryFailedWebhookWithoutNotificationRemovesRecord() {
	s.Require().NoError(db.ClearCollections(notification.Collection, notification.FailedWebhookCollection))
	s.Require().NoError(db.Insert(s.ctx, notification.FailedWebhookCollection, &notification.FailedWebhook{
		NotificationID: "missing",
		Project:        "evergreen",
		Error:          "notification is gone",
		FailedAt:       time.Now(),
	}))

	job := NewRetryEventSendJob("missing", "").(*eventSendJob)
	job.env = s.env
	job.Run(s.ctx)
	s.Error(job.Error())

	count, err := db.Count(s.ctx, notification.FailedWebhookCollection, bson.M{})
	s.Require().NoError(err)
	s.Zero(count)
}

func (s *eventNotificationSuite) TestRetryFailedWebhookUsesCurrentSubscription() {
	sub := event.Subscription{
		ID:           "retry-sub",
		ResourceType: event.ResourceTypeTask,
		Trigger:      event.TriggerFailure,
		Owner:        "evergreen",
		OwnerType:    event.OwnerTypeProject,
		Subscriber: event.Subscriber{
			Type:   event.EvergreenWebhookSubscriberType,
			Target: &event.WebhookSubscriber{URL: "https://example.com/new", Secret: []byte("new-secret")},
		},
	}
	s.Require().NoError(db.Insert(s.ctx, event.SubscriptionsCollection, &sub))

	n, err := notification.Find(s.ctx, s.webhook.ID)
	s.Require().NoError(err)
	s.Require().NotNil(n)
	s.Require().NoError(db.UpdateId(s.ctx, notification.Collection, n.ID, bson.M{"$set": bson.M{bsonutil.MustHaveTag(notification.Notification{}, "SubscriptionID"): sub.ID}}))
	s.Require().NoError(n.MarkError(s.ctx, errors.New("webhook response was 404 (Not Found)")))

	capture := &eventSendCaptureSender{Sender: s.env.InternalSender}
	job := NewRetryEventSendJob(s.webhook.ID, "").(*eventSendJob)
	job.env = &eventSendEnvironment{Environment: s.env, sender: capture}
	job.Run(s.ctx)
	s.Require().NoError(job.Error())

	webhook, ok := capture.raw.(*util.EvergreenWebhook)
	s.Require().True(ok)
	s.Equal("https://example.com/new", webhook.URL)
	s.Equal([]byte("new-secret"), webhook.Secret)

	// A successful retry removes the record.
	count, err := db.Count(s.ctx, notification.FailedWebhookCollection, bson.M{})
	s.NoError(err)
	s.Zero(count)
}

func (s *eventNotificationSuite) TestSlack() {
	job := NewEventSendJob(s.slack.ID, "").(*eventSendJob)
	job.env = s.env
	job.Run(s.ctx)

	s.NoError(job.Error())
	s.NotZero(s.notificationHasError(s.ctx, s.slack.ID, ""))

	msg, recv := s.env.InternalSender.GetMessageSafe()
	s.True(recv)
	s.NotPanics(func() {
		slack := msg.Message.Raw().(*message.Slack)
		s.Equal("Hi", slack.Msg)
		s.Equal("#evg-test-channel", slack.Target)
		s.Empty(slack.Attachments)
	})
}

func (s *eventNotificationSuite) TestJIRAComment() {
	job := NewEventSendJob(s.jiraComment.ID, "").(*eventSendJob)
	job.env = s.env
	job.Run(s.ctx)

	s.NoError(job.Error())
	s.NotZero(s.notificationHasError(s.ctx, s.jiraComment.ID, ""))

	msg, recv := s.env.InternalSender.GetMessageSafe()
	s.True(recv)
	s.NotPanics(func() {
		jira := msg.Message.Raw().(*message.JIRAComment)
		s.Equal("eventNotificationSuite jira comment message", jira.Body)
		s.Equal("EVG-2863", jira.IssueID)
	})
}

func (s *eventNotificationSuite) TestJIRAIssue() {
	job := NewEventSendJob(s.jiraIssue.ID, "").(*eventSendJob)
	job.env = s.env
	job.Run(s.ctx)

	s.NoError(job.Error())
	s.NotZero(s.notificationHasError(s.ctx, s.jiraIssue.ID, ""))

	msg, recv := s.env.InternalSender.GetMessageSafe()
	s.True(recv)
	s.NotPanics(func() {
		jira := msg.Message.Raw().(*message.JiraIssue)
		s.Equal("SERVER", jira.Project)
		s.Equal("Tell the evergreen team that they're awesome", jira.Summary)
		s.Equal("The evergreen team is awesome. Inform them of it", jira.Description)
		s.Equal("eliot.horowitz", jira.Reporter)
	})
}

func (s *eventNotificationSuite) TestSendFailureResultsInNoMessages() {
	s.Require().NoError(db.ClearCollections(notification.Collection))
	n := s.notifications[:len(s.notifications)-1]
	for i := range n {
		// make the payload malformed
		n[i].Payload = nil
		s.NoError(notification.InsertMany(s.ctx, n[i]))

		job := NewEventSendJob(n[i].ID, "").(*eventSendJob)
		job.env = s.env
		job.Run(s.ctx)
		s.Error(job.Error())

		_, recv := s.env.InternalSender.GetMessageSafe()
		s.False(recv)
	}

	s.NotZero(s.notificationHasError(s.ctx, s.webhook.ID, "^composer is not loggable$"))
}

func (s *eventNotificationSuite) TestRetryableGitHubFailureCompletesNotification() {
	sender := &eventSendErrorSender{
		Sender: s.env.InternalSender,
		err: &send.GitHubSendError{
			StatusCode: http.StatusInternalServerError,
			Attempts:   evergreen.GitHubRetryAttempts,
			Retryable:  true,
			Err:        errors.New("GitHub unavailable"),
		},
	}
	job := NewEventSendJob("github-status", "").(*eventSendJob)
	job.env = &eventSendEnvironment{Environment: s.env, githubSender: sender}
	job.Run(s.ctx)

	s.Error(job.Error())
	n, err := notification.Find(s.ctx, "github-status")
	s.NoError(err)
	s.Require().NotNil(n)
	s.NotZero(n.SentAt)
	s.Equal("GitHub unavailable (HTTP status 500) after 3 attempt(s)", n.Error)
}

func (s *eventNotificationSuite) TestPermanentGitHubFailureCompletesNotification() {
	sender := &eventSendErrorSender{
		Sender: s.env.InternalSender,
		err: &send.GitHubSendError{
			StatusCode: http.StatusUnprocessableEntity,
			Attempts:   1,
			Retryable:  false,
			Err:        errors.New("invalid status"),
		},
	}
	job := NewEventSendJob("github-status", "").(*eventSendJob)
	job.env = &eventSendEnvironment{Environment: s.env, githubSender: sender}
	job.Run(s.ctx)

	s.Error(job.Error())
	n, err := notification.Find(s.ctx, "github-status")
	s.NoError(err)
	s.Require().NotNil(n)
	s.NotZero(n.SentAt)
	s.Equal("invalid status (HTTP status 422) after 1 attempt(s)", n.Error)
}

func (s *eventNotificationSuite) TestGitHubStatusSendMarksPatchForResync() {
	githubErr := func(statusCode int) error {
		return &send.GitHubSendError{StatusCode: statusCode, Attempts: 1, Err: errors.New("GitHub error")}
	}
	for tName, tCase := range map[string]struct {
		sendErr      error
		degraded     bool
		mergeQueue   bool
		emptyPatchID bool
		shouldMark   bool
	}{
		"ServerErrorMarksPatch":               {sendErr: githubErr(http.StatusServiceUnavailable), shouldMark: true},
		"ForbiddenMarksPatch":                 {sendErr: githubErr(http.StatusForbidden), shouldMark: true},
		"TooManyRequestsMarksPatch":           {sendErr: githubErr(http.StatusTooManyRequests), shouldMark: true},
		"NetworkErrorMarksPatch":              {sendErr: errors.New("connection reset"), shouldMark: true},
		"DegradedModeMarksPatch":              {degraded: true, shouldMark: true},
		"MergeQueueSubscriberMarksMergeQueue": {sendErr: githubErr(http.StatusBadGateway), mergeQueue: true, shouldMark: true},
		"UnprocessableEntityDoesNotMarkPatch": {sendErr: githubErr(http.StatusUnprocessableEntity)},
		"SuccessDoesNotMarkPatch":             {},
		"EmptyPatchIDDoesNotMarkPatch":        {sendErr: githubErr(http.StatusServiceUnavailable), emptyPatchID: true},
	} {
		s.Run(tName, func() {
			s.Require().NoError(db.ClearCollections(notification.Collection, patch.GitHubStatusResyncCollection))
			n := s.notifications[len(s.notifications)-1]
			if tCase.mergeQueue {
				n.Subscriber = event.Subscriber{
					Type:   event.GithubMergeSubscriberType,
					Target: event.GithubMergeSubscriber{Owner: "evergreen-ci", Repo: "evergreen", Ref: "main"},
				}
			}
			if tCase.emptyPatchID {
				n.Metadata.PatchID = ""
			}
			s.Require().NoError(notification.InsertMany(s.ctx, n))

			job := NewEventSendJob(n.ID, "").(*eventSendJob)
			job.env = &eventSendEnvironment{
				Environment:  s.env,
				githubSender: &eventSendErrorSender{Sender: s.env.InternalSender, err: tCase.sendErr},
			}
			job.flags = &evergreen.ServiceFlags{GithubStatusAPIDisabled: tCase.degraded}
			job.Run(s.ctx)

			resync, err := patch.FindGitHubStatusResync(s.ctx, "patch-id")
			s.Require().NoError(err)
			if !tCase.shouldMark {
				s.Nil(resync)
				return
			}
			s.Require().NotNil(resync)
			s.Equal(tCase.mergeQueue, resync.IsMergeQueue)
			s.Equal([]string{"evergreen"}, resync.Contexts)
		})
	}
}
