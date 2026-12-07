package units

import (
	"context"
	"fmt"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model/githubapp"
	"github.com/evergreen-ci/utility/ttlcache"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
)

const recoveryAppNotInstalledTTL = time.Hour

// recoveryAppNotInstalledCache holds repos the recovery app was recently found
// not to be installed for, so jobs that run every few minutes don't ask GitHub
// about them on every run.
var recoveryAppNotInstalledCache ttlcache.Cache[bool] = ttlcache.NewInMemory[bool]()

// getGitHubRecoveryAppAuth returns the GitHub recovery app from the latest
// admin settings, or nil if it isn't configured.
func getGitHubRecoveryAppAuth(ctx context.Context) (*githubapp.GithubAppAuth, error) {
	settings, err := evergreen.GetConfig(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "getting admin settings")
	}
	return githubapp.CreateGitHubRecoveryAppAuth(settings), nil
}

func recoveryAppNotInstalledKey(ghAppAuth *githubapp.GithubAppAuth, owner, repo string) string {
	return fmt.Sprintf("%d/%s/%s", ghAppAuth.AppID, owner, repo)
}

// isRecoveryAppKnownNotInstalled returns whether the recovery app was recently
// found not to be installed for the repo.
func isRecoveryAppKnownNotInstalled(ctx context.Context, ghAppAuth *githubapp.GithubAppAuth, owner, repo string) bool {
	_, ok := recoveryAppNotInstalledCache.Get(ctx, recoveryAppNotInstalledKey(ghAppAuth, owner, repo), 0)
	return ok
}

// handleRecoveryAppNotInstalled returns whether err means the recovery app
// isn't installed for the repo. If so, it warns and remembers it for a while.
func handleRecoveryAppNotInstalled(ctx context.Context, ghAppAuth *githubapp.GithubAppAuth, owner, repo string, err error) bool {
	if !errors.Is(err, githubapp.ErrGitHubAppNotInstalled) {
		return false
	}
	recoveryAppNotInstalledCache.Put(ctx, recoveryAppNotInstalledKey(ghAppAuth, owner, repo), true, time.Now().Add(recoveryAppNotInstalledTTL))
	grip.Warning(ctx, message.Fields{
		"message": "GitHub recovery app is not installed for repo, skipping it",
		"app_id":  ghAppAuth.AppID,
		"owner":   owner,
		"repo":    repo,
	})
	return true
}
