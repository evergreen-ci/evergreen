package auth

import (
	"context"
	"strings"

	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/gimlet"
	"github.com/pkg/errors"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// KanopyDisplayName converts a first.last username into a "First Last" display name.
func KanopyDisplayName(username string) string {
	return cases.Title(language.English).String(strings.Join(strings.Split(username, "."), " "))
}

// NewKanopyUsernameFromEmail returns a function that returns the username in an email address,
// which is only trusted if the email address belongs to one of the expected domains. It returns
// an empty string for any other email address.
func NewKanopyUsernameFromEmail(expectedEmailDomains []string) func(string) string {
	return func(email string) string {
		domainStart := strings.LastIndex(email, "@")
		if domainStart <= 0 || !domainInAllowList(expectedEmailDomains, email[domainStart+1:]) {
			return ""
		}
		return email[:domainStart]
	}
}

// UserFromSPIFFEID returns the service user linked to a Kanopy mesh identity
// (SPIFFE ID).
func UserFromSPIFFEID(ctx context.Context, spiffeID string) (gimlet.User, error) {
	u, err := user.FindOneServiceUserByMeshID(ctx, spiffeID)
	if err != nil {
		return nil, err
	}
	if u != nil {
		return u, nil
	}

	// Users used to be created automatically with the SPIFFE ID as their ID,
	// so keep them working until they're linked to service users.
	u, err = user.FindOneById(ctx, spiffeID)
	if err != nil {
		return nil, errors.Wrapf(err, "finding user '%s'", spiffeID)
	}
	if u == nil {
		return nil, nil
	}
	return u, nil
}
