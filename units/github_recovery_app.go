package units

import (
	"context"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model/githubapp"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
)

// getGitHubRecoveryAppAuth returns the GitHub recovery app from the latest
// admin settings, or nil if it isn't configured.
func getGitHubRecoveryAppAuth(ctx context.Context) (*githubapp.GithubAppAuth, error) {
	settings, err := evergreen.GetConfig(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "getting admin settings")
	}
	return githubapp.CreateGitHubRecoveryAppAuth(settings), nil
}

// handleRecoveryAppNotInstalled returns whether err means the recovery app
// isn't installed for the repo. If so, it warns and remembers it for a while,
// so jobs that run every few minutes don't ask GitHub about the repo on every
// run.
func handleRecoveryAppNotInstalled(ctx context.Context, ghAppAuth *githubapp.GithubAppAuth, owner, repo string, err error) bool {
	if !ghAppAuth.RememberIfNotInstalled(ctx, owner, repo, err) {
		return false
	}
	grip.Warning(ctx, message.Fields{
		"message": "GitHub recovery app is not installed for repo, skipping it",
		"app_id":  ghAppAuth.AppID,
		"owner":   owner,
		"repo":    repo,
	})
	return true
}
