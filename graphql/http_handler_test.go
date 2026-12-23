package graphql

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/99designs/gqlgen/graphql/errcode"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/level"
	"github.com/mongodb/grip/send"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

func TestPresentErrorLogSeverity(t *testing.T) {
	for _, test := range []struct {
		name     string
		code     string
		cause    error
		cancel   bool
		priority level.Priority
	}{
		{name: "ValidationFailureShouldLogInfo", code: errcode.ValidationFailed, priority: level.Info},
		{name: "RateLimitRejectionShouldSkipDuplicateLog", code: errComplexityRateLimit},
		{name: "ServiceFailureShouldLogError", priority: level.Error},
		{name: "CanceledRequestShouldSkipLog", cause: fmt.Errorf("querying database: %w", context.Canceled), cancel: true},
		{name: "DependencyCancellationShouldLogError", cause: context.Canceled, priority: level.Error},
		{name: "CancellationWithOtherFailureShouldLogError", cause: errors.Join(errors.New("write failed"), context.Canceled), cancel: true, priority: level.Error},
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
			gqlErr := gqlerror.Errorf("request failed")
			gqlErr.Err = test.cause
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
