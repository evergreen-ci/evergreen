package units

import (
	"testing"

	"github.com/evergreen-ci/evergreen/model/githubapp"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
)

func TestHandleRecoveryAppNotInstalled(t *testing.T) {
	t.Run("NotInstalledErrorShouldSkipAndRememberRepo", func(t *testing.T) {
		ghAppAuth := &githubapp.GithubAppAuth{AppID: 9001, PrivateKey: []byte("key")}
		err := errors.Wrap(githubapp.ErrGitHubAppNotInstalled, "getting installation token")
		assert.True(t, handleRecoveryAppNotInstalled(t.Context(), ghAppAuth, "owner", "repo", err))
		assert.True(t, ghAppAuth.IsKnownNotInstalled(t.Context(), "owner", "repo"))
		assert.False(t, ghAppAuth.IsKnownNotInstalled(t.Context(), "owner", "other-repo"))
	})
	t.Run("OtherErrorShouldNotSkipOrRememberRepo", func(t *testing.T) {
		ghAppAuth := &githubapp.GithubAppAuth{AppID: 9002, PrivateKey: []byte("key")}
		assert.False(t, handleRecoveryAppNotInstalled(t.Context(), ghAppAuth, "owner", "repo", errors.New("rate limited")))
		assert.False(t, ghAppAuth.IsKnownNotInstalled(t.Context(), "owner", "repo"))
	})
}
