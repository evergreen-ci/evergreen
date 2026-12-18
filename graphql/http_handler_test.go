package graphql

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/evergreen-ci/gimlet"
	"github.com/stretchr/testify/assert"
)

func TestShouldLogGraphQLError(t *testing.T) {
	assert.False(t, shouldLogGraphQLError(nil))
	assert.False(t, shouldLogGraphQLError(context.Canceled))
	assert.False(t, shouldLogGraphQLError(Forbidden.Send(t.Context(), "permission denied", gimlet.ErrorResponse{
		StatusCode: http.StatusForbidden,
		Message:    "permission denied",
	})))
	assert.True(t, shouldLogGraphQLError(InternalServerError.Send(t.Context(), "database unavailable", gimlet.ErrorResponse{
		StatusCode: http.StatusInternalServerError,
		Message:    "database unavailable",
	})))
	// Other lookups can still return 404 for unexpected errors.
	assert.True(t, shouldLogGraphQLError(mapHTTPStatusToGqlError(t.Context(), http.StatusNotFound, errors.New("database unavailable"))))
	assert.True(t, shouldLogGraphQLError(InternalServerError.Send(t.Context(), "database unavailable")))
	assert.True(t, shouldLogGraphQLError(ServiceUnavailable.Send(t.Context(), "service unavailable")))
	assert.True(t, shouldLogGraphQLError(errors.New("unexpected error")))
}
