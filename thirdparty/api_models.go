package thirdparty

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-github/v70/github"
	"github.com/pkg/errors"
)

// Infrastructure/communication-related errors

type ResponseReadError struct {
	msg string
}

func (re ResponseReadError) Error() string {
	return fmt.Sprintf("API response read error: %v", re.msg)
}

type APIUnmarshalError struct {
	body, msg string
}

func (ue APIUnmarshalError) Error() string {
	return fmt.Sprintf("API response unmarshal error on %v: %v",
		ue.body, ue.msg)
}

type APIResponseError struct {
	msg string
}

func (are APIResponseError) Error() string {
	return fmt.Sprintf("API response error: %v", are.msg)
}

// Configuration-related errors

// This error should be returned when the requested remote configuration file
// can not be found.
type FileNotFoundError struct {
	filepath string
}

func (nfe FileNotFoundError) Error() string {
	return fmt.Sprintf("Requested file at %v not found", nfe.filepath)
}

func IsFileNotFound(err error) bool {
	_, ok := err.(FileNotFoundError)
	var fnf FileNotFoundError
	return ok || errors.As(err, &fnf)
}

// RevisionNotFoundError is returned when the requested revision does not exist
// in the repo.
type RevisionNotFoundError struct {
	owner    string
	repo     string
	revision string
}

func (e RevisionNotFoundError) Error() string {
	return fmt.Sprintf("revision '%s' does not exist in repo '%s/%s'", e.revision, e.owner, e.repo)
}

func IsRevisionNotFound(err error) bool {
	var rnf RevisionNotFoundError
	return errors.As(err, &rnf)
}

type YAMLFormatError struct {
	Message string
}

func (y YAMLFormatError) Error() string {
	return fmt.Sprintf("invalid configuration file: %v", y.Message)
}

// When attempting to access the some API using authentication, requests may
// return 404 Not Found, instead of 403 Forbidden, under certain circumstances.
// For example, see https://developer.github.com/v3/#authentication.
// This struct should be used for errors in fetching a requested remote config.
type APIRequestError struct {
	StatusCode       int
	Message          string `json:"message"`
	DocumentationUrl string `json:"documentation_url"`
}

func (are APIRequestError) Error() string {
	return fmt.Sprintf("API request error: %v", are.Message)
}

// IsGitHubUnavailableError returns whether the error indicates that GitHub
// failed to serve a request (e.g. it timed out, returned a server error, or
// rate limited the request), as opposed to a problem with the requested
// content itself. These failures are typically transient.
func IsGitHubUnavailableError(err error) bool {
	if err == nil {
		return false
	}

	var respErr APIResponseError
	var readErr ResponseReadError
	if errors.As(err, &respErr) || errors.As(err, &readErr) {
		return true
	}

	var reqErr APIRequestError
	if errors.As(err, &reqErr) {
		if reqErr.StatusCode >= http.StatusInternalServerError || reqErr.StatusCode == http.StatusTooManyRequests {
			return true
		}
		if reqErr.StatusCode == http.StatusForbidden && strings.Contains(strings.ToLower(reqErr.Message), "rate limit") {
			return true
		}
	}

	var githubErr *github.ErrorResponse
	if errors.As(err, &githubErr) && githubErr.Response != nil &&
		githubErr.Response.StatusCode >= http.StatusInternalServerError {
		return true
	}

	return errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), Github502Error)
}
