package graphql

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/99designs/gqlgen/graphql/errcode"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/level"
	"github.com/mongodb/grip/send"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

func TestPresentErrorLogSeverity(t *testing.T) {
	awsCancellation := &aws.RequestCanceledError{Err: context.Canceled}
	for _, test := range []struct {
		name     string
		code     string
		gqlErr   *gqlerror.Error
		cause    error
		cancel   bool
		priority level.Priority
	}{
		{name: "ValidationFailureShouldLogInfo", code: errcode.ValidationFailed, priority: level.Info},
		{name: "ResolverValidationFailureShouldLogInfo", gqlErr: InputValidationError.Send(t.Context(), "must specify cursor params"), priority: level.Info},
		{name: "RateLimitRejectionShouldSkipDuplicateLog", code: errComplexityRateLimit},
		{name: "ServiceFailureShouldLogError", priority: level.Error},
		{name: "CanceledRequestShouldSkipLog", cause: fmt.Errorf("querying database: %w", context.Canceled), cancel: true},
		{name: "CancellationWithFieldPathShouldSkipLog", gqlErr: gqlerror.ErrorPathf(ast.Path{ast.PathName("scheduleTasksByIds")}, "%s", context.Canceled), cancel: true},
		{name: "FlattenedAWSCancellationShouldSkipLog", gqlErr: InternalServerError.Send(t.Context(), awsCancellation.Error()), cancel: true},
		{name: "FlattenedVolumeCancellationShouldSkipLog", gqlErr: InternalServerError.Send(t.Context(), "getting volumes"+context.Canceled.Error()), cancel: true},
		{name: "FlattenedDependencyCancellationShouldLogError", gqlErr: InternalServerError.Send(t.Context(), awsCancellation.Error()), priority: level.Error},
		{name: "DependencyCancellationShouldLogError", cause: context.Canceled, priority: level.Error},
		{name: "CancellationWithOtherFailureShouldLogError", cause: errors.Join(errors.New("write failed"), context.Canceled), cancel: true, priority: level.Error},
		{name: "FlattenedCancellationWithOtherFailureShouldLogError", gqlErr: InternalServerError.Send(t.Context(), "write failed\ncontext canceled"), cancel: true, priority: level.Error},
	} {
		t.Run(test.name, func(t *testing.T) {
			originalSender := grip.GetSender()
			sender := send.MakeInternalLogger()
			require.NoError(t, grip.SetSender(sender))
			t.Cleanup(func() { assert.NoError(t, grip.SetSender(originalSender)) })

			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			if test.cancel {
				cancel()
			}
			gqlErr := test.gqlErr
			if gqlErr == nil {
				gqlErr = gqlerror.Errorf("request failed")
				gqlErr.Err = test.cause
			}
			if test.code != "" {
				errcode.Set(gqlErr, test.code)
			}
			assert.Same(t, gqlErr, presentError(ctx, gqlErr))
			if test.priority == level.Invalid {
				assert.False(t, sender.HasMessage())
				return
			}
			require.True(t, sender.HasMessage())
			assert.Equal(t, test.priority, sender.GetMessage().Priority)
		})
	}
}

func TestGraphQLRequestRejectionsLogAtInfo(t *testing.T) {
	originalSender := grip.GetSender()
	sender := send.MakeInternalLogger()
	require.NoError(t, grip.SetSender(sender))
	t.Cleanup(func() { assert.NoError(t, grip.SetSender(originalSender)) })

	srv := handler.New(NewExecutableSchema(NewConfig()))
	srv.AddTransport(transport.POST{})
	srv.SetErrorPresenter(presentError)
	srv.Use(extension.FixedComplexityLimit(1))

	for _, test := range []struct {
		name     string
		body     string
		response string
		status   int
	}{
		{"MalformedJSONShouldLogInfo", `{"private-value"`, "json request body could not be decoded", http.StatusBadRequest},
		{"OverComplexityLimitShouldLogInfo", `{"query":"{ task(taskId:\"example\") { id } }"}`, "COMPLEXITY_LIMIT_EXCEEDED", http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/graphql/query", strings.NewReader(test.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			assert.Equal(t, test.status, rec.Code)
			assert.Contains(t, rec.Body.String(), test.response)
			require.True(t, sender.HasMessage())
			logged := sender.GetMessage()
			assert.Equal(t, level.Info, logged.Priority)
			assert.NotContains(t, logged.Rendered, "private-value")
		})
	}
}
