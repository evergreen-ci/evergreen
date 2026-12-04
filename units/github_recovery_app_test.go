package units

import (
	"testing"

	"github.com/evergreen-ci/evergreen/model/githubapp"
	"github.com/evergreen-ci/utility/ttlcache"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
)

func TestHandleRecoveryAppNotInstalled(t *testing.T) {
	ghAppAuth := &githubapp.GithubAppAuth{AppID: 1234, PrivateKey: []byte("key")}

	for tName, tCase := range map[string]func(t *testing.T){
		"NotInstalledErrorShouldSkipAndRememberRepo": func(t *testing.T) {
			err := errors.Wrap(githubapp.ErrGitHubAppNotInstalled, "getting installation token")
			assert.True(t, handleRecoveryAppNotInstalled(t.Context(), ghAppAuth, "owner", "repo", err))
			assert.True(t, isRecoveryAppKnownNotInstalled(t.Context(), ghAppAuth, "owner", "repo"))
			assert.False(t, isRecoveryAppKnownNotInstalled(t.Context(), ghAppAuth, "owner", "other-repo"))
		},
		"OtherErrorShouldNotSkipOrRememberRepo": func(t *testing.T) {
			assert.False(t, handleRecoveryAppNotInstalled(t.Context(), ghAppAuth, "owner", "repo", errors.New("rate limited")))
			assert.False(t, isRecoveryAppKnownNotInstalled(t.Context(), ghAppAuth, "owner", "repo"))
		},
	} {
		t.Run(tName, func(t *testing.T) {
			original := recoveryAppNotInstalledCache
			recoveryAppNotInstalledCache = ttlcache.NewInMemory[bool]()
			t.Cleanup(func() { recoveryAppNotInstalledCache = original })

			tCase(t)
		})
	}
}
