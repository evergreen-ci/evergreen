package thirdparty

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/go-github/v70/github"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
)

func TestIsGitHubUnavailableError(t *testing.T) {
	for tName, tCase := range map[string]struct {
		err      error
		expected bool
	}{
		"NilErrorShouldReturnFalse": {
			err:      nil,
			expected: false,
		},
		"APIResponseErrorShouldReturnTrue": {
			err:      APIResponseError{msg: "nil response"},
			expected: true,
		},
		"ResponseReadErrorShouldReturnTrue": {
			err:      ResponseReadError{msg: "unexpected EOF"},
			expected: true,
		},
		"TooManyRequestsStatusShouldReturnTrue": {
			err:      APIRequestError{StatusCode: http.StatusTooManyRequests},
			expected: true,
		},
		"ForbiddenRateLimitShouldReturnTrue": {
			err:      APIRequestError{StatusCode: http.StatusForbidden, Message: "API rate limit exceeded for installation"},
			expected: true,
		},
		"ForbiddenWithoutRateLimitShouldReturnFalse": {
			err:      APIRequestError{StatusCode: http.StatusForbidden, Message: "Resource not accessible by integration"},
			expected: false,
		},
		"WrappedServerErrorShouldReturnTrue": {
			err:      errors.Wrap(errors.Wrap(APIRequestError{StatusCode: http.StatusServiceUnavailable}, "retrieving file for include 'foo.yml'"), "getting includes"),
			expected: true,
		},
		"InstallationTokenServerErrorShouldReturnTrue": {
			err: errors.Wrap(&github.ErrorResponse{
				Response: &http.Response{StatusCode: http.StatusServiceUnavailable},
				Message:  "Service Unavailable",
			}, "creating installation token"),
			expected: true,
		},
		"DeadlineExceededShouldReturnTrue": {
			err:      errors.Wrap(context.DeadlineExceeded, "getting installation token"),
			expected: true,
		},
		"GitHub502MessageShouldReturnTrue": {
			err:      errors.Errorf("git fetch failed: %s", Github502Error),
			expected: true,
		},
		"FileNotFoundErrorShouldReturnFalse": {
			err:      FileNotFoundError{filepath: "foo.yml"},
			expected: false,
		},
		"YAMLFormatErrorShouldReturnFalse": {
			err:      YAMLFormatError{Message: "bad yaml"},
			expected: false,
		},
	} {
		t.Run(tName, func(t *testing.T) {
			assert.Equal(t, tCase.expected, IsGitHubUnavailableError(tCase.err))
		})
	}
}
