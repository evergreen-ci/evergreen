package auth

import (
	"testing"

	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKanopyDisplayName(t *testing.T) {
	assert.Equal(t, "Sam Smith", KanopyDisplayName("sam.smith"))
	assert.Equal(t, "Samsmith", KanopyDisplayName("samsmith"))
}

func TestNewKanopyUsernameFromEmail(t *testing.T) {
	usernameFromEmail := NewKanopyUsernameFromEmail([]string{"mongodb.com", "10gen.com"})

	for _, tCase := range []struct {
		name     string
		email    string
		expected string
	}{
		{name: "ExpectedDomainShouldReturnUsername", email: "sam.smith@mongodb.com", expected: "sam.smith"},
		{name: "ExpectedDomainShouldBeCaseInsensitive", email: "sam.smith@MongoDB.com", expected: "sam.smith"},
		{name: "OtherExpectedDomainShouldReturnUsername", email: "sam.smith@10gen.com", expected: "sam.smith"},
		{name: "UnexpectedDomainShouldReturnEmpty", email: "sam.smith@example.com"},
		{name: "SubdomainOfExpectedDomainShouldReturnEmpty", email: "sam.smith@evil.mongodb.com"},
		{name: "MissingLocalPartShouldReturnEmpty", email: "@mongodb.com"},
		{name: "NotAnEmailShouldReturnEmpty", email: "sam.smith"},
		{name: "EmptyEmailShouldReturnEmpty"},
	} {
		t.Run(tCase.name, func(t *testing.T) {
			assert.Equal(t, tCase.expected, usernameFromEmail(tCase.email))
		})
	}

	t.Run("NoExpectedDomainsShouldReturnEmpty", func(t *testing.T) {
		assert.Empty(t, NewKanopyUsernameFromEmail(nil)("sam.smith@mongodb.com"))
	})
}

func TestUserFromSPIFFEID(t *testing.T) {
	const spiffeID = "spiffe://cluster.local/ns/backstage/sa/backstage-sa"

	t.Run("LinkedSPIFFEIDShouldReturnServiceUser", func(t *testing.T) {
		require.NoError(t, db.Clear(user.Collection))
		require.NoError(t, (&user.DBUser{Id: "backstage", OnlyAPI: true, MeshIDs: []string{spiffeID}}).Insert(t.Context()))
		require.NoError(t, (&user.DBUser{Id: spiffeID}).Insert(t.Context()))

		u, err := UserFromSPIFFEID(t.Context(), spiffeID)
		require.NoError(t, err)
		require.NotNil(t, u)
		assert.Equal(t, "backstage", u.Username())
	})

	t.Run("UserNamedAfterSPIFFEIDShouldBeReturnedUntilLinked", func(t *testing.T) {
		require.NoError(t, db.Clear(user.Collection))
		require.NoError(t, (&user.DBUser{Id: spiffeID}).Insert(t.Context()))

		u, err := UserFromSPIFFEID(t.Context(), spiffeID)
		require.NoError(t, err)
		require.NotNil(t, u)
		assert.Equal(t, spiffeID, u.Username())
	})

	t.Run("UnlinkedSPIFFEIDShouldReturnUntypedNil", func(t *testing.T) {
		require.NoError(t, db.Clear(user.Collection))

		u, err := UserFromSPIFFEID(t.Context(), spiffeID)
		require.NoError(t, err)
		assert.True(t, u == nil, "should return an untyped nil, not a nil *user.DBUser")
	})
}
