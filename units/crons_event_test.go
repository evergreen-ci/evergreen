package units

import (
	"context"
	"crypto/hmac"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/notification"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/mongodb/amboy"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/suite"
)

type cronsEventSuite struct {
	suite.Suite
	cancel   func()
	n        []notification.Notification
	suiteCtx context.Context
	ctx      context.Context
	env      *mock.Environment
}

func TestEventCrons(t *testing.T) {
	s := &cronsEventSuite{}
	s.suiteCtx, s.cancel = context.WithCancel(context.Background())
	s.suiteCtx = testutil.TestSpan(s.suiteCtx, t)

	suite.Run(t, s)
}

func (s *cronsEventSuite) TearDownSuite() {
	s.cancel()
}

func (s *cronsEventSuite) SetupTest() {
	s.ctx = testutil.TestSpan(s.suiteCtx, s.T())
	s.Require().NoError(db.ClearCollections(event.EventCollection, evergreen.ConfigCollection, notification.Collection,
		event.SubscriptionsCollection, patch.Collection, model.ProjectRefCollection))

	s.env = &mock.Environment{}
	s.Require().NoError(s.env.Configure(s.ctx))

	events := []event.EventLogEntry{
		{
			ResourceType: event.ResourceTypeHost,
			Data:         &event.HostEventData{},
		},
		{
			ProcessedAt:  time.Now(),
			ResourceType: event.ResourceTypeHost,
			Data:         &event.HostEventData{},
		},
	}

	for i := range events {
		s.NoError(events[i].Log(s.ctx))
	}

	s.n = []notification.Notification{
		{
			ID: "1",
			Subscriber: event.Subscriber{
				Type: event.GithubPullRequestSubscriberType,
			},
		},
		{
			ID: "2",
			Subscriber: event.Subscriber{
				Type: event.JIRAIssueSubscriberType,
			},
		},
		{
			ID: "3",
			Subscriber: event.Subscriber{
				Type: event.JIRACommentSubscriberType,
			},
		},
		{
			ID: "4",
			Subscriber: event.Subscriber{
				Type: event.EvergreenWebhookSubscriberType,
			},
		},
		{
			ID: "5",
			Subscriber: event.Subscriber{
				Type: event.EmailSubscriberType,
			},
		},
		{
			ID: "6",
			Subscriber: event.Subscriber{
				Type: event.SlackSubscriberType,
			},
		},
	}
}

func (s *cronsEventSuite) TestDegradedMode() {
	// Reset to original flags after the test finishes.
	originalFlags, err := evergreen.GetServiceFlags(s.ctx)
	s.Require().NoError(err)
	defer func() {
		s.NoError(originalFlags.Set(s.ctx))
	}()

	flags := evergreen.ServiceFlags{
		EventProcessingDisabled: true,
	}
	s.NoError(flags.Set(s.ctx))

	e := event.EventLogEntry{
		ResourceType: event.ResourceTypePatch,
		EventType:    event.PatchStateChange,
		ResourceId:   "12345",
		Data: &event.PatchEventData{
			Status: evergreen.VersionFailed,
		},
	}

	// degraded mode shouldn't process events
	s.NoError(e.Log(s.ctx))
	jobs, err := eventNotifierJobs(s.ctx, s.env, time.Time{})
	s.NoError(err)
	s.Empty(jobs)
}

func (s *cronsEventSuite) TestSenderDegradedModeDoesntDispatchJobs() {
	flags := evergreen.ServiceFlags{
		JIRANotificationsDisabled:    true,
		SlackNotificationsDisabled:   true,
		EmailNotificationsDisabled:   true,
		WebhookNotificationsDisabled: true,
		GithubStatusAPIDisabled:      true,
		BackgroundStatsDisabled:      true,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s.NoError(notification.InsertMany(s.ctx, s.n...))

	jobs, err := notificationJobs(ctx, s.n, &flags, time.Time{})
	s.NoError(err)
	s.Empty(jobs)

	out := []notification.Notification{}
	s.NoError(db.FindAllQ(s.ctx, notification.Collection, db.Q{}, &out))
	s.Len(out, 6)
	for i := range out {
		s.Equal("notification is disabled", out[i].Error)
	}
}

func (s *cronsEventSuite) TestNotificationIsEnabled() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	flags := evergreen.ServiceFlags{}
	for i := range s.n {
		s.True(notificationIsEnabled(ctx, &flags, &s.n[i]))
	}

	// Reset to original flags after the test finishes.
	originalFlags, err := evergreen.GetServiceFlags(s.ctx)
	s.Require().NoError(err)
	defer func() {
		s.NoError(originalFlags.Set(ctx))
	}()

	flags = evergreen.ServiceFlags{
		JIRANotificationsDisabled:    true,
		SlackNotificationsDisabled:   true,
		EmailNotificationsDisabled:   true,
		WebhookNotificationsDisabled: true,
		GithubStatusAPIDisabled:      true,
		BackgroundStatsDisabled:      true,
	}
	s.Require().NoError(flags.Set(ctx))

	for i := range s.n {
		s.False(notificationIsEnabled(ctx, &flags, &s.n[i]))
	}
}

func (s *cronsEventSuite) TestEndToEnd() {
	defer evergreen.SetEnvironment(evergreen.GetEnvironment())

	env := &mock.Environment{}
	s.Require().NoError(env.Configure(s.ctx))
	evergreen.SetEnvironment(env)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	s.Require().NoError(err)
	defer ln.Close()

	p := &patch.Patch{
		Id:      mgobson.NewObjectId(),
		Project: "test",
		Status:  evergreen.VersionFailed,
		Author:  "somebody",
	}
	s.NoError(p.Insert(s.ctx))

	pRef := model.ProjectRef{
		Id:         "test",
		Identifier: "testing",
	}
	s.NoError(pRef.Insert(s.ctx))
	e := event.EventLogEntry{
		ResourceType: event.ResourceTypePatch,
		EventType:    event.PatchStateChange,
		ResourceId:   p.Id.Hex(),
		Data: &event.PatchEventData{
			Status: evergreen.VersionFailed,
		},
	}

	s.NoError(e.Log(s.ctx))

	subs := []event.Subscription{
		{
			ID:           mgobson.NewObjectId().Hex(),
			ResourceType: e.ResourceType,
			Trigger:      "outcome",
			Selectors: []event.Selector{
				{
					Type: "owner",
					Data: "somebody",
				},
			},
			Subscriber: event.Subscriber{
				Type: event.EvergreenWebhookSubscriberType,
				Target: &event.WebhookSubscriber{
					URL:    "https://example.com",
					Secret: []byte("darkmagic"),
				},
			},
		},
		{
			ID:           mgobson.NewObjectId().Hex(),
			ResourceType: e.ResourceType,
			Trigger:      "outcome",
			Selectors: []event.Selector{
				{
					Type: "test",
					Data: "awesomeness",
				},
				{
					Type: "test2",
					Data: "dontpickme",
				},
			},
			Subscriber: event.Subscriber{
				Type: event.EvergreenWebhookSubscriberType,
				Target: &event.WebhookSubscriber{
					URL:    "https://example.com",
					Secret: []byte("darkermagic"),
				},
			},
		},
	}

	for i := range subs {
		s.NoError(subs[i].Upsert(s.ctx))
	}

	handler := &mockWebhookHandler{
		secret: []byte("darkmagic"),
	}

	go httpServer(s.ctx, ln, handler)

	q := s.env.RemoteQueue()
	jobs, err := eventNotifierJobs(s.ctx, s.env, time.Time{})
	s.NoError(err)
	s.NoError(q.PutMany(s.ctx, jobs))

	// Wait for event notifier to finish.
	s.Require().True(amboy.WaitInterval(s.ctx, q, 10*time.Millisecond))
	// Wait for event send to finish.
	s.Require().True(amboy.WaitInterval(s.ctx, q, 10*time.Millisecond))

	out := []notification.Notification{}
	s.NoError(db.FindAllQ(s.ctx, notification.Collection, db.Q{}, &out))
	s.Require().Len(out, 1)

	s.NotZero(out[0].SentAt, "%+v", out[0])
	s.Empty(out[0].Error)
}

func (s *cronsEventSuite) TestSubscriptionsSharingSubscriberEnqueueOneSendJob() {
	p := &patch.Patch{
		Id:      mgobson.NewObjectId(),
		Project: "test",
		Status:  evergreen.VersionFailed,
		Author:  "somebody",
	}
	s.Require().NoError(p.Insert(s.ctx))
	pRef := model.ProjectRef{
		Id:         "test",
		Identifier: "testing",
	}
	s.Require().NoError(pRef.Insert(s.ctx))

	e := event.EventLogEntry{
		ID:           mgobson.NewObjectId().Hex(),
		ResourceType: event.ResourceTypePatch,
		EventType:    event.PatchStateChange,
		ResourceId:   p.Id.Hex(),
		Data: &event.PatchEventData{
			Status: evergreen.VersionFailed,
		},
	}
	s.Require().NoError(e.Log(s.ctx))

	// Both subscriptions match the event and share a webhook, so they produce the same notification.
	for _, selector := range []event.Selector{
		{Type: event.SelectorOwner, Data: "somebody"},
		{Type: event.SelectorProject, Data: "test"},
	} {
		sub := event.Subscription{
			ID:           mgobson.NewObjectId().Hex(),
			ResourceType: e.ResourceType,
			Trigger:      "outcome",
			Selectors:    []event.Selector{selector},
			Subscriber: event.Subscriber{
				Type: event.EvergreenWebhookSubscriberType,
				Target: &event.WebhookSubscriber{
					URL:    "https://example.com",
					Secret: []byte("darkmagic"),
				},
			},
		}
		s.Require().NoError(sub.Upsert(s.ctx))
	}

	defer evergreen.SetEnvironment(evergreen.GetEnvironment())
	evergreen.SetEnvironment(s.env)

	q := s.env.RemoteQueue()
	j := NewEventNotifierJob(s.env, e.ID, "").(*eventNotifierJob)
	j.q = q
	j.flags = &evergreen.ServiceFlags{}
	s.NoError(j.processEvent(s.ctx, &e))
	s.Require().True(amboy.WaitInterval(s.ctx, q, 10*time.Millisecond))

	notifications, err := notification.FindByEventID(s.ctx, e.ID)
	s.Require().NoError(err)
	s.Require().Len(notifications, 1)
	s.NotZero(notifications[0].SentAt)
	s.Equal(1, q.Stats(s.ctx).Total)
}

func (s *cronsEventSuite) TestSendNotificationJobs() {
	s.NoError(notification.InsertMany(s.ctx, s.n...))

	jobs, err := sendNotificationJobs(s.ctx, s.env, time.Time{})
	s.NoError(err)
	s.Len(jobs, 6)
}

func httpServer(ctx context.Context, ln net.Listener, handler *mockWebhookHandler) {
	err := http.Serve(ln, handler)
	grip.Error(ctx, err)
	if err != nil && !strings.HasSuffix(err.Error(), "use of closed network connection") {
		panic(err)
	}
}

type mockWebhookHandler struct {
	secret []byte

	body []byte
	err  error
}

func (m *mockWebhookHandler) error(ctx context.Context, outErr error, w http.ResponseWriter) {
	if outErr == nil {
		return
	}
	w.WriteHeader(http.StatusBadRequest)

	_, err := w.Write([]byte(outErr.Error()))
	grip.Error(ctx, err)
	m.err = outErr
}

func (m *mockWebhookHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	const (
		evergreenNotificationIDHeader = "X-Evergreen-Notification-ID"
		evergreenHMACHeader           = "X-Evergreen-Signature"
	)
	defer req.Body.Close()

	if req.Method != http.MethodPost {
		m.error(req.Context(), errors.Errorf("expected method POST, got %s", req.Method), w)
		return
	}

	mid := req.Header.Get(evergreenNotificationIDHeader)
	if len(mid) == 0 {
		m.error(req.Context(), errors.New("no message id"), w)
		return
	}
	sig := []byte(req.Header.Get(evergreenHMACHeader))
	if len(sig) == 0 {
		m.error(req.Context(), errors.New("no signature"), w)
		return
	}

	body, err := io.ReadAll(req.Body)
	if err != nil {
		m.error(req.Context(), err, w)
		return
	}
	hash, err := util.CalculateHMACHash(m.secret, body)
	if err != nil {
		m.error(req.Context(), err, w)
		return
	}

	if !hmac.Equal([]byte(hash), sig) {
		m.error(req.Context(), errors.Errorf("expected signature: %s, got %s", sig, hash), w)
		return
	}
	m.body = body

	w.WriteHeader(http.StatusNoContent)
	grip.Info(req.Context(), message.Fields{
		"message":   fmt.Sprintf("received %s", mid),
		"signature": string(sig),
		"body":      string(body),
	})
}
