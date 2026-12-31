package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/evergreen-ci/negroni"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/level"
	"github.com/mongodb/grip/message"
	"github.com/mongodb/grip/send"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSampledRequestLoggerResponseSeverity(t *testing.T) {
	originalSender := grip.GetSender()
	sender := send.MakeInternalLogger()
	require.NoError(t, grip.SetSender(sender))
	t.Cleanup(func() { assert.NoError(t, grip.SetSender(originalSender)) })

	for _, test := range []struct {
		name     string
		path     string
		status   int
		priority level.Priority
	}{
		{"HeartbeatConflictShouldLogInfo", "/rest/v2/task/task-id/heartbeat", http.StatusConflict, level.Info},
		{"NextTaskUnauthorizedShouldLogInfo", "/rest/v2/hosts/host-id/agent/next_task", http.StatusUnauthorized, level.Info},
		{"NextTaskUnavailableShouldLogError", "/rest/v2/hosts/host-id/agent/next_task", http.StatusServiceUnavailable, level.Error},
	} {
		t.Run(test.name, func(t *testing.T) {
			logger := &sampledRequestLogger{windows: map[string]*routeWindow{}}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, test.path, nil)
			rw := httptest.NewRecorder()
			logger.ServeHTTP(negroni.NewResponseWriter(rw), req, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
			})

			assert.Equal(t, test.status, rw.Code)
			require.True(t, sender.HasMessage())
			logged := sender.GetMessage()
			assert.Equal(t, test.priority, logged.Priority)
			fields, ok := logged.Message.Raw().(message.Fields)
			require.True(t, ok)
			assert.Equal(t, test.status, fields["status"])
		})
	}
}
