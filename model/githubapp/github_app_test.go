package githubapp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/mock"
	"github.com/evergreen-ci/evergreen/testutil"
	"github.com/google/go-github/v70/github"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.mongodb.org/mongo-driver/bson"
)

func init() {
	testutil.Setup()
}

type installationSuite struct {
	ctx    context.Context
	cancel context.CancelFunc

	suite.Suite
}

func TestGithubInstallationSuite(t *testing.T) {
	suite.Run(t, new(installationSuite))
}

func (s *installationSuite) SetupTest() {
	s.ctx, s.cancel = context.WithCancel(context.Background())
	_, err := evergreen.GetEnvironment().DB().Collection(GitHubAppCollection).DeleteMany(s.ctx, bson.M{})
	s.NoError(err)
}

func (s *installationSuite) TearDownTest() {
	s.cancel()
}

// evictCachedTokenAtCleanup drops a cache ID once the test ends.
// ghInstallationTokenCache is process-global, so entries otherwise leak into
// whichever test runs next.
func (s *installationSuite) evictCachedTokenAtCleanup(id string) {
	s.T().Cleanup(func() {
		ghInstallationTokenCache.Delete(s.ctx, id)
	})
}

func (s *installationSuite) TestUpsert() {
	installation := GitHubAppInstallation{
		Owner:          "evergreen-ci",
		Repo:           "evergreen",
		InstallationID: 0,
		AppID:          1234,
	}

	s.NoError(installation.Upsert(s.ctx))

	installation.Owner = ""
	err := installation.Upsert(s.ctx)
	s.Error(err)
	s.Equal("Owner must not be an empty string", err.Error())

	installation.Owner = "evergreen-ci"
	installation.AppID = 0
	err = installation.Upsert(s.ctx)
	s.Error(err)
	s.Equal("App ID must not be 0", err.Error())

	installationWithInstallationAndAppID := GitHubAppInstallation{
		Owner:          "evergreen-ci",
		Repo:           "evergreen",
		AppID:          1234,
		InstallationID: 5678,
	}
	s.NoError(installationWithInstallationAndAppID.Upsert(s.ctx))
}

func (s *installationSuite) TestGetInstallationID() {
	installation := GitHubAppInstallation{
		Owner:          "evergreen-ci",
		Repo:           "evergreen",
		AppID:          1234,
		InstallationID: 5678,
	}

	s.NoError(installation.Upsert(s.ctx))

	orgInstallation := GitHubAppInstallation{
		Owner:          "evergreen-ci",
		AppID:          1234,
		InstallationID: 9012,
	}
	s.NoError(orgInstallation.Upsert(s.ctx))

	authFields := &GithubAppAuth{
		AppID: 1234,
	}

	id, err := getInstallationID(s.ctx, authFields, "evergreen-ci", "evergreen")
	s.NoError(err)
	s.Equal(installation.InstallationID, id)

	id, err = getInstallationID(s.ctx, authFields, "evergreen-ci", "")
	s.NoError(err)
	s.Equal(orgInstallation.InstallationID, id)

	_, err = getInstallationID(s.ctx, authFields, "", "evergreen")
	s.Error(err)

	_, err = getInstallationID(s.ctx, authFields, "", "")
	s.Error(err)
}

func (s *installationSuite) TestCreateCachedInstallationToken() {
	installation := GitHubAppInstallation{
		Owner:          "evergreen-ci",
		Repo:           "evergreen",
		AppID:          1234,
		InstallationID: 5678,
	}
	s.NoError(installation.Upsert(s.ctx))

	const (
		unrestrictedToken = "unrestricted_token"
		restrictedToken   = "restricted_token"
		lifetime          = time.Minute
	)

	// Test without permissions
	id, err := createCacheID(installation.InstallationID, nil, nil)
	s.NoError(err)
	s.Equal("5678", id)
	s.evictCachedTokenAtCleanup(id)
	ghInstallationTokenCache.Put(s.ctx, id, unrestrictedToken, time.Now().Add(lifetime*2))

	authFields := GithubAppAuth{
		AppID: installation.AppID,
	}
	token, err := authFields.CreateCachedInstallationToken(s.ctx, installation.Owner, installation.Repo, lifetime, nil, false)
	s.Require().NoError(err)
	s.Equal(unrestrictedToken, token, "should return cached token since it is still valid for at least %s", lifetime)

	// Test with permissions
	p := &github.InstallationPermissions{
		Contents: github.String("read"),
		Issues:   github.String("write"),
	}
	opts := &github.InstallationTokenOptions{
		Permissions: p,
	}

	id, err = createCacheID(installation.InstallationID, p, nil)
	s.NoError(err)
	s.Equal("5678_contents:read_issues:write", id)
	ghInstallationTokenCache.Put(s.ctx, id, restrictedToken, time.Now().Add(lifetime*2))

	token, err = authFields.CreateCachedInstallationToken(s.ctx, installation.Owner, installation.Repo, lifetime, opts, false)
	s.Require().NoError(err)
	s.Equal(restrictedToken, token, "should return cached token since it is still valid for at least %s", lifetime)
}

func (s *installationSuite) TestRefreshCachedInstallationToken() {
	installation := GitHubAppInstallation{
		Owner:          "evergreen-ci",
		Repo:           "evergreen",
		AppID:          1234,
		InstallationID: 5678,
	}
	s.NoError(installation.Upsert(s.ctx))

	const (
		cachedToken = "cached_token"
		lifetime    = time.Minute
	)

	id, err := createCacheID(installation.InstallationID, nil, nil)
	s.Require().NoError(err)
	s.evictCachedTokenAtCleanup(id)
	ghInstallationTokenCache.Put(s.ctx, id, cachedToken, time.Now().Add(lifetime*2))

	// Refreshing skips the cache and mints a new token, which fails here because
	// the app has no private key configured.
	authFields := GithubAppAuth{AppID: installation.AppID}
	_, err = authFields.CreateCachedInstallationToken(s.ctx, installation.Owner, installation.Repo, lifetime, nil, true)
	s.Error(err, "refreshing should not return the still-valid cached token")

	cached, found := ghInstallationTokenCache.Get(s.ctx, id, lifetime)
	s.True(found, "a failed refresh should leave the cached token alone")
	s.Equal(cachedToken, cached)
}

func TestCreateGitHubAppAuth(t *testing.T) {
	ctx := t.Context()

	env := &mock.Environment{}
	require.NoError(t, env.Configure(ctx))

	settings := env.Settings()
	settings.AuthConfig.Github = &evergreen.GithubAuthConfig{}
	delete(settings.Expansions, evergreen.GithubAppPrivateKey)

	authFields := CreateGitHubAppAuth(settings)
	assert.Equal(t, "", authFields.Id)

	settings.AuthConfig.Github = &evergreen.GithubAuthConfig{
		AppId: 1234,
	}
	authFields = CreateGitHubAppAuth(settings)
	assert.Nil(t, authFields)

	settings.Expansions[evergreen.GithubAppPrivateKey] = "key"
	authFields = CreateGitHubAppAuth(settings)
	assert.NotNil(t, authFields)
	assert.Equal(t, int64(1234), authFields.AppID)
	assert.Equal(t, []byte("key"), authFields.PrivateKey)
}

func TestCreateGitHubRecoveryAppAuth(t *testing.T) {
	t.Run("ConfiguredAppShouldReturnAuth", func(t *testing.T) {
		settings := &evergreen.Settings{GitHubRecoveryApp: evergreen.GitHubRecoveryAppConfig{AppID: 1234, PrivateKey: "key"}}
		authFields := CreateGitHubRecoveryAppAuth(settings)
		require.NotNil(t, authFields)
		assert.Equal(t, int64(1234), authFields.AppID)
		assert.Equal(t, []byte("key"), authFields.PrivateKey)
	})
	t.Run("MissingAppIDShouldReturnNil", func(t *testing.T) {
		settings := &evergreen.Settings{GitHubRecoveryApp: evergreen.GitHubRecoveryAppConfig{PrivateKey: "key"}}
		assert.Nil(t, CreateGitHubRecoveryAppAuth(settings))
	})
	t.Run("MissingPrivateKeyShouldReturnNil", func(t *testing.T) {
		settings := &evergreen.Settings{GitHubRecoveryApp: evergreen.GitHubRecoveryAppConfig{AppID: 1234}}
		assert.Nil(t, CreateGitHubRecoveryAppAuth(settings))
	})
}

func TestCreateCacheID(t *testing.T) {
	testCases := map[string]struct {
		installationID int64
		permissions    *github.InstallationPermissions
		repositories   []string
		expected       string
	}{
		"NoPermissionsOrRepos": {
			installationID: 1234,
			expected:       "1234",
		},
		"EmptyPermissions": {
			installationID: 1234,
			permissions:    &github.InstallationPermissions{},
			expected:       "1234",
		},
		"SinglePermission": {
			installationID: 1234,
			permissions: &github.InstallationPermissions{
				Contents: github.String("read"),
			},
			expected: "1234_contents:read",
		},
		"MultiplePermissions": {
			installationID: 1234,
			permissions: &github.InstallationPermissions{
				Contents: github.String("read"),
				Issues:   github.String("write"),
			},
			expected: "1234_contents:read_issues:write",
		},
		"MultipleRepositoriesAreSorted": {
			installationID: 1234,
			repositories:   []string{"bravo", "alpha"},
			expected:       "1234_repos:alpha,bravo",
		},
		"RepositoriesWithPermissions": {
			installationID: 1234,
			repositories:   []string{"myrepo"},
			permissions: &github.InstallationPermissions{
				Contents: github.String("read"),
			},
			expected: "1234_repos:myrepo_contents:read",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			result, err := createCacheID(tc.installationID, tc.permissions, tc.repositories)
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestGithubClientShouldRetry(t *testing.T) {
	makeRequest := func() *http.Request {
		return httptest.NewRequest(http.MethodPost, "https://api.github.com/app/installations/1/access_tokens", nil)
	}

	t.Run("UnprocessableEntityWithOptInRetries", func(t *testing.T) {
		retryFn := githubClientShouldRetry(retryConfig{retry422: true})
		resp := &http.Response{StatusCode: http.StatusUnprocessableEntity, Body: http.NoBody}
		assert.True(t, retryFn(0, makeRequest(), resp, nil))
	})

	t.Run("UnprocessableEntityWithOptInStopsAfterMaxRetries", func(t *testing.T) {
		retryFn := githubClientShouldRetry(retryConfig{retry422: true})
		resp := &http.Response{StatusCode: http.StatusUnprocessableEntity, Body: http.NoBody}
		assert.False(t, retryFn(GitHubMaxRetries, makeRequest(), resp, nil))
	})

	t.Run("UnprocessableEntityWithoutOptInDoesNotRetry", func(t *testing.T) {
		retryFn := githubClientShouldRetry(retryConfig{})
		resp := &http.Response{StatusCode: http.StatusUnprocessableEntity, Body: http.NoBody}
		assert.False(t, retryFn(0, makeRequest(), resp, nil))
	})

	t.Run("NotFoundDoesNotRetry", func(t *testing.T) {
		retryFn := githubClientShouldRetry(retryConfig{retry422: true})
		resp := &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}
		assert.False(t, retryFn(0, makeRequest(), resp, nil))
	})
}

func TestDeleteInstallationIDFromCache(t *testing.T) {
	for tName, tCase := range map[string]func(t *testing.T){
		"ExistingInstallationShouldOnlyDeleteMatchingAppOwnerRepo": func(t *testing.T) {
			for _, installation := range []GitHubAppInstallation{
				{AppID: 1234, Owner: "owner", Repo: "repo", InstallationID: 1},
				{AppID: 1234, Owner: "owner", Repo: "other-repo", InstallationID: 2},
				{AppID: 5678, Owner: "owner", Repo: "repo", InstallationID: 3},
			} {
				require.NoError(t, installation.Upsert(t.Context()))
			}

			require.NoError(t, deleteInstallationIDFromCache(t.Context(), 1234, "owner", "repo"))

			id, err := getInstallationIDFromCache(t.Context(), 1234, "owner", "repo")
			require.NoError(t, err)
			assert.Zero(t, id)
			id, err = getInstallationIDFromCache(t.Context(), 1234, "owner", "other-repo")
			require.NoError(t, err)
			assert.EqualValues(t, 2, id)
			id, err = getInstallationIDFromCache(t.Context(), 5678, "owner", "repo")
			require.NoError(t, err)
			assert.EqualValues(t, 3, id)
		},
		"MissingInstallationShouldNoop": func(t *testing.T) {
			assert.NoError(t, deleteInstallationIDFromCache(t.Context(), 1234, "owner", "repo"))
		},
		"EmptyOwnerShouldError": func(t *testing.T) {
			assert.Error(t, deleteInstallationIDFromCache(t.Context(), 1234, "", "repo"))
		},
	} {
		t.Run(tName, func(t *testing.T) {
			_, err := evergreen.GetEnvironment().DB().Collection(GitHubAppCollection).DeleteMany(t.Context(), bson.M{})
			require.NoError(t, err)

			tCase(t)
		})
	}
}

func TestForgetInstallationIDIfNotInstalled(t *testing.T) {
	for tName, tCase := range map[string]struct {
		err             error
		expectForgotten bool
	}{
		"NotInstalledErrorShouldDeleteCachedID": {
			err:             errors.Wrap(ErrGitHubAppNotInstalled, "creating installation token"),
			expectForgotten: true,
		},
		"OtherErrorShouldKeepCachedID": {
			err: errors.New("rate limited"),
		},
	} {
		t.Run(tName, func(t *testing.T) {
			_, err := evergreen.GetEnvironment().DB().Collection(GitHubAppCollection).DeleteMany(t.Context(), bson.M{})
			require.NoError(t, err)
			installation := GitHubAppInstallation{AppID: 1234, Owner: "owner", Repo: "repo", InstallationID: 5678}
			require.NoError(t, installation.Upsert(t.Context()))

			forgetInstallationIDIfNotInstalled(t.Context(), installation.AppID, installation.Owner, installation.Repo, tCase.err)

			id, err := getInstallationIDFromCache(t.Context(), installation.AppID, installation.Owner, installation.Repo)
			require.NoError(t, err)
			if tCase.expectForgotten {
				assert.Zero(t, id)
			} else {
				assert.Equal(t, installation.InstallationID, id)
			}
		})
	}
}
