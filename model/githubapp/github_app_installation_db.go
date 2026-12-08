package githubapp

import (
	"context"

	"github.com/evergreen-ci/evergreen"
	"github.com/mongodb/anser/bsonutil"
	"github.com/pkg/errors"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

// GitHubAppCollection contains information about Evergreen's GitHub app
// installations for internal use. This does not contain project-owned GitHub
// app credentials.
const GitHubAppCollection = "github_hooks"

var (
	ownerKey = bsonutil.MustHaveTag(GitHubAppInstallation{}, "Owner")
	repoKey  = bsonutil.MustHaveTag(GitHubAppInstallation{}, "Repo")
	appIDKey = bsonutil.MustHaveTag(GitHubAppInstallation{}, "AppID")
)

func byAppOwnerRepo(appId int64, owner, repo string) bson.M {
	q := bson.M{
		ownerKey: owner,
		repoKey:  repo,
		appIDKey: appId,
	}
	return q
}

func validateOwner(appID int64, owner string) error {
	if appID == 0 {
		return errors.New("App ID must not be 0")
	}

	if len(owner) == 0 {
		return errors.New("Owner must not be an empty string")
	}
	return nil
}

// deleteInstallationIDFromCache deletes the cached installation ID for the
// GitHub app and owner/repo from the database.
func deleteInstallationIDFromCache(ctx context.Context, appID int64, owner, repo string) error {
	if err := validateOwner(appID, owner); err != nil {
		return err
	}

	_, err := evergreen.GetEnvironment().DB().Collection(GitHubAppCollection).DeleteOne(ctx, byAppOwnerRepo(appID, owner, repo))
	return errors.Wrapf(err, "deleting cached installation ID for '%s/%s'", owner, repo)
}

// getInstallationID returns the cached installation ID for GitHub app from the database.
func getInstallationIDFromCache(ctx context.Context, app int64, owner, repo string) (int64, error) {
	if err := validateOwner(app, owner); err != nil {
		return 0, err
	}

	installation := &GitHubAppInstallation{}
	res := evergreen.GetEnvironment().DB().Collection(GitHubAppCollection).FindOne(ctx, byAppOwnerRepo(app, owner, repo))
	if err := res.Err(); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return 0, nil
		}
		return 0, errors.Wrapf(err, "finding cached installation ID for '%s/%s", owner, repo)
	}
	if err := res.Decode(&installation); err != nil {
		return 0, errors.Wrapf(err, "decoding installation ID for '%s/%s", owner, repo)
	}

	return installation.InstallationID, nil
}
