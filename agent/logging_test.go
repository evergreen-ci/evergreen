package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/evergreen-ci/evergreen/agent/globals"
	"github.com/evergreen-ci/evergreen/agent/internal/client"
	"github.com/evergreen-ci/evergreen/apimodels"
	_ "github.com/evergreen-ci/evergreen/testutil"
	"github.com/mongodb/grip/level"
	"github.com/mongodb/grip/message"
	"github.com/mongodb/jasper/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
)

func TestGetSenderLocal(t *testing.T) {
	assert := assert.New(t)
	ctx := t.Context()
	_, err := (&Agent{}).GetSender(ctx, globals.LogOutputStdout, "agent", "task_id", 2)
	assert.NoError(err)
}

func TestGetSenderSplunk(t *testing.T) {
	sendAlert := func(t *testing.T, newServer func(http.Handler) *httptest.Server) int32 {
		var requests atomic.Int32
		srv := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			_, _ = w.Write([]byte(`{"text":"Success","code":0}`))
		}))
		t.Cleanup(srv.Close)

		agt := &Agent{opts: Options{SetupData: apimodels.AgentSetupData{
			SplunkServerURL:   srv.URL,
			SplunkClientToken: "token",
		}}}
		sender, err := agt.GetSender(t.Context(), globals.LogOutputStdout, "agent", "task_id", 0)
		require.NoError(t, err)

		sender.Send(t.Context(), message.NewDefaultMessage(level.Alert, "hello"))
		return requests.Load()
	}

	t.Run("SendsAlertToServer", func(t *testing.T) {
		assert.EqualValues(t, 1, sendAlert(t, httptest.NewServer))
	})
	t.Run("UntrustedCertificateShouldNotReceiveAlert", func(t *testing.T) {
		assert.Zero(t, sendAlert(t, httptest.NewTLSServer))
	})
}

func TestStartLogging(t *testing.T) {
	tmpDirName := t.TempDir()
	agt := &Agent{
		opts: Options{
			HostID:           "host",
			HostSecret:       "secret",
			StatusPort:       2286,
			LogOutput:        globals.LogOutputStdout,
			LogPrefix:        "agent",
			WorkingDirectory: tmpDirName,
			HomeDirectory:    tmpDirName,
		},
		comm:   client.NewMock("url"),
		tracer: otel.GetTracerProvider().Tracer("noop_tracer"),
	}
	tc := &taskContext{
		task: client.TaskData{
			ID:     "logging",
			Secret: "task_secret",
		},
		oomTracker: &mock.OOMTracker{},
	}

	ctx := context.Background()
	config, err := agt.makeTaskConfig(ctx, tc)
	require.NoError(t, err)
	tc.taskConfig = config

	require.NoError(t, agt.startLogging(ctx, tc))
	tc.logger.Execution().Info(ctx, "foo")
	assert.NoError(t, tc.logger.Close())
	lines := agt.comm.(*client.Mock).GetTaskLogs(tc.taskConfig.Task.Id)
	require.Len(t, lines, 1)
	assert.Equal(t, "foo", lines[0].Data)
}
