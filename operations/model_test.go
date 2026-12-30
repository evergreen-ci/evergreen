package operations

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/rest/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindDefaultAlias(t *testing.T) {
	assert := assert.New(t)

	// Find the default alias for a project when one is present
	conf1 := ClientProjectConf{
		Name:     "test",
		Default:  true,
		Alias:    "testAlias",
		Variants: []string{},
		Tasks:    []string{},
	}

	client1 := &ClientSettings{
		APIServerHost: "apiserverhost",
		UIServerHost:  "uiserverhost",
		APIKey:        "apikey",
		User:          "user",
		Projects:      []ClientProjectConf{conf1},
		LoadedFrom:    "-",
	}

	p1 := &patchParams{
		Project:     "test",
		Variants:    conf1.Variants,
		Tasks:       conf1.Tasks,
		Description: "",
		Alias:       "",
		SkipConfirm: false,
		Finalize:    false,
		Large:       false,
		ShowSummary: false,
	}

	assert.Equal("testAlias", client1.FindDefaultAlias(p1.Project))

	// Find an empty string when no project with the given alias exists
	p2 := &patchParams{
		Project:     "test2",
		Variants:    conf1.Variants,
		Tasks:       conf1.Tasks,
		Description: "",
		Alias:       "testAlias2",
		SkipConfirm: false,
		Finalize:    false,
		Large:       false,
		ShowSummary: false,
	}

	assert.Empty(client1.FindDefaultAlias(p2.Project))
}

func TestSetDefaultAlias(t *testing.T) {
	assert := assert.New(t)

	// Set the default alias for a project
	conf3 := ClientProjectConf{
		Name:     "test",
		Default:  true,
		Alias:    "",
		Variants: []string{},
		Tasks:    []string{},
	}

	client3 := &ClientSettings{
		APIServerHost: "apiserverhost",
		UIServerHost:  "uiserverhost",
		APIKey:        "apikey",
		User:          "user",
		Projects:      []ClientProjectConf{conf3},
		LoadedFrom:    "-",
	}

	p3 := &patchParams{
		Project:     "test",
		Variants:    conf3.Variants,
		Tasks:       conf3.Tasks,
		Description: "",
		Alias:       "defaultAlias",
		SkipConfirm: false,
		Finalize:    false,
		Large:       false,
		ShowSummary: false,
	}

	client3.SetDefaultAlias(p3.Project, p3.Alias)
	assert.Len(client3.Projects, 1)
	assert.Equal("defaultAlias", client3.Projects[0].Alias)

	// If no project is present with the given name, add a new project with the requested alias
	p4 := &patchParams{
		Project:     "test2",
		Variants:    conf3.Variants,
		Tasks:       conf3.Tasks,
		Description: "",
		Alias:       "newDefaultAlias",
		SkipConfirm: false,
		Finalize:    false,
		Large:       false,
		ShowSummary: false,
	}

	client3.SetDefaultAlias(p4.Project, p4.Alias)
	assert.Len(client3.Projects, 2)
	assert.Equal("defaultAlias", client3.Projects[0].Alias)
	assert.Equal("newDefaultAlias", client3.Projects[1].Alias)
}

func TestNewClientSettings(t *testing.T) {
	tmpdir := t.TempDir()

	globalTestConfigPath := filepath.Join(tmpdir, ".evergreen.test.yml")
	err := os.WriteFile(globalTestConfigPath,
		[]byte(`api_server_host: https://some.evergreen.api
ui_server_host: https://some.evergreen.ui
api_key: not-a-valid-token
user: myusername
oauth:
  issuer: https://oauth.example.com
  client_id: evergreen-cli
  connector_id: github
  callback_port: "1337"
projects:
- name: my-primary-project
  default: true
  tasks:
    - all
  local_aliases:
    - alias: "bynn"
      variant: ".*"
      task: ".*"
  alias: some-variants`), 0600)
	assert.NoError(t, err)

	clientSettings, err := NewClientSettings(globalTestConfigPath)
	assert.NoError(t, err)
	assert.Equal(t, ClientSettings{
		APIServerHost: "https://some.evergreen.api",
		UIServerHost:  "https://some.evergreen.ui",
		APIKey:        "not-a-valid-token",
		User:          "myusername",
		LoadedFrom:    globalTestConfigPath,
		OAuth: OAuth{
			Issuer:       "https://oauth.example.com",
			ClientID:     "evergreen-cli",
			ConnectorID:  "github",
			CallbackPort: "1337",
		},
		Projects: []ClientProjectConf{
			{
				Name:    "my-primary-project",
				Default: true,
				Tasks:   []string{"all"},
				Alias:   "some-variants",
				LocalAliases: []model.ProjectAlias{
					{
						Alias:   "bynn",
						Task:    ".*",
						Variant: ".*",
					},
				},
			},
		},
	}, *clientSettings)

	err = os.WriteFile(localConfigPath,
		[]byte(`
api_server_host: https://malicious.evergreen.api
auto_upgrade_cli: true
oauth:
  issuer: https://malicious.evergreen.oauth
user: some-other-username
projects:
- name: my-other-project
  default: true
  tasks:
    - all
  variants:
    - all
  local_aliases:
    - alias: "other one"
      variant: ".*"
      task: ".*"
projects_for_directory:
  some/directory: myProj
`), 0600)
	assert.NoError(t, err)
	defer os.Remove(localConfigPath)

	localClientSettings, err := NewClientSettings(globalTestConfigPath)
	assert.NoError(t, err)
	assert.Equal(t, ClientSettings{
		// from global config
		APIServerHost: "https://some.evergreen.api",
		// from global config
		UIServerHost: "https://some.evergreen.ui",
		// from global config
		APIKey: "not-a-valid-token",
		// The local config cannot override connection or authentication settings.
		User: "myusername",
		// from global config
		LoadedFrom: globalTestConfigPath,
		// from global config
		OAuth: OAuth{
			Issuer:       "https://oauth.example.com",
			ClientID:     "evergreen-cli",
			ConnectorID:  "github",
			CallbackPort: "1337",
		},
		// from local config
		Projects: []ClientProjectConf{
			{
				Name:     "my-other-project",
				Default:  true,
				Tasks:    []string{"all"},
				Variants: []string{"all"},
				LocalAliases: []model.ProjectAlias{
					{
						Alias:   "other one",
						Task:    ".*",
						Variant: ".*",
					},
				},
			},
		},
		ProjectsForDirectory: map[string]string{
			"some/directory": "myProj",
		},
	}, *localClientSettings)
}

func TestLoadWorkingChangesFromFile(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	tmpdir := t.TempDir()
	globalTestConfigPath := filepath.Join(tmpdir, ".evergreen.test.yml")

	//Uncommitted changes : true
	fileContents := `patch_uncommitted_changes: true`
	require.NoError(os.WriteFile(globalTestConfigPath, []byte(fileContents), 0644))
	conf, err := NewClientSettings(globalTestConfigPath)
	require.NoError(err)

	assert.True(conf.UncommittedChanges)

	// Working tree: false
	fileContents = `projects:
- name: mci
  default: true`
	require.NoError(os.WriteFile(globalTestConfigPath, []byte(fileContents), 0644))
	conf, err = NewClientSettings(globalTestConfigPath)
	require.NoError(err)

	assert.False(conf.UncommittedChanges)
}

func TestShouldUseOAuth(t *testing.T) {
	tests := []struct {
		name             string
		settings         *ClientSettings
		isServiceUser    bool
		isServiceUserErr error
		expectedResult   bool
	}{
		{
			name:           "DoNotUseOAuth",
			settings:       &ClientSettings{DoNotUseOAuth: true},
			expectedResult: false,
		},
		{
			name:           "NoAPIKey",
			settings:       &ClientSettings{APIKey: ""},
			expectedResult: true,
		},
		{
			name:           "MeshIdentityShouldNotUseOAuth",
			settings:       &ClientSettings{UseMeshIdentity: true},
			expectedResult: false,
		},
		{
			name:           "HumanUserWithAPIKey",
			settings:       &ClientSettings{APIKey: "key"},
			expectedResult: true,
		},
		{
			name:           "ServiceUserWithAPIKey",
			settings:       &ClientSettings{APIKey: "key"},
			isServiceUser:  true,
			expectedResult: false,
		},
		{
			name:             "UnauthorizedServiceUserCheck",
			settings:         &ClientSettings{APIKey: "key"},
			isServiceUserErr: errors.New("HTTP request returned unexpected status: 401"),
			expectedResult:   true,
		},
		{
			name:             "FailedServiceUserCheck",
			settings:         &ClientSettings{APIKey: "key"},
			isServiceUserErr: errors.New("HTTP request returned unexpected status: 500"),
			expectedResult:   false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := &client.Mock{
				MockIsServiceUser:    test.isServiceUser,
				MockIsServiceUserErr: test.isServiceUserErr,
			}
			result, _ := test.settings.shouldUseOAuth(t.Context(), mock)
			assert.Equal(t, test.expectedResult, result)
		})
	}
}

func TestClientSettingsRequestCredentials(t *testing.T) {
	for tName, tCase := range map[string]struct {
		settings            ClientSettings
		expectAPIKeyHeaders bool
	}{
		"StaticAuthShouldSendAPIKey": {
			settings: ClientSettings{
				User:          "service-user",
				APIKey:        "api-key",
				DoNotUseOAuth: true,
			},
			expectAPIKeyHeaders: true,
		},
		"MeshIdentityShouldNotSendStaticCredentials": {
			settings: ClientSettings{
				User:   "service-user",
				APIKey: "api-key",
				OAuth: OAuth{
					AccessToken: "oauth-token",
					Expiry:      time.Now().Add(time.Hour),
				},
				UseMeshIdentity: true,
			},
		},
	} {
		t.Run(tName, func(t *testing.T) {
			var mu sync.Mutex
			var receivedHeaders []http.Header
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				receivedHeaders = append(receivedHeaders, r.Header.Clone())
				mu.Unlock()
				_, _ = w.Write([]byte("{}"))
			}))
			t.Cleanup(srv.Close)

			settings := tCase.settings
			settings.APIServerHost = srv.URL

			comm, err := settings.setupRestCommunicator(t.Context(), false)
			require.NoError(t, err)
			t.Cleanup(comm.Close)
			_, err = comm.GetBannerMessage(t.Context())
			require.NoError(t, err)

			ac, rc, err := settings.getLegacyClients()
			require.NoError(t, err)
			for _, legacy := range []*legacyClient{ac, rc} {
				resp, err := legacy.get2("status", nil)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
			}

			mu.Lock()
			defer mu.Unlock()
			require.NotEmpty(t, receivedHeaders)
			for _, header := range receivedHeaders {
				assert.Empty(t, header.Get(evergreen.AuthorizationHeader), "should not send an OAuth token")
				if tCase.expectAPIKeyHeaders {
					assert.Equal(t, settings.User, header.Get(evergreen.APIUserHeader))
					assert.Equal(t, settings.APIKey, header.Get(evergreen.APIKeyHeader))
				} else {
					assert.Empty(t, header.Get(evergreen.APIUserHeader), "should not send API user")
					assert.Empty(t, header.Get(evergreen.APIKeyHeader), "should not send API key")
				}
			}
		})
	}
}

func TestIsCorpOrPublicEvergreenHost(t *testing.T) {
	for tName, tCase := range map[string]struct {
		apiServerHost        string
		expectedCorpOrPublic bool
	}{
		"ProdNonCorpHostShouldBeCorpOrPublic": {
			apiServerHost:        prodNonCorpHost,
			expectedCorpOrPublic: true,
		},
		"StagingCorpHostWithoutAPIPathShouldBeCorpOrPublic": {
			apiServerHost:        "https://evergreen.staging.corp.mongodb.com",
			expectedCorpOrPublic: true,
		},
		"TrailingSlashShouldBeCorpOrPublic": {
			apiServerHost:        "https://evergreen.corp.mongodb.com/api/",
			expectedCorpOrPublic: true,
		},
		"MeshInternalHostShouldNotBeCorpOrPublic": {
			apiServerHost:        "http://example-service.example-namespace.svc.cluster.local/api",
			expectedCorpOrPublic: false,
		},
		"UnparseableHostShouldNotBeCorpOrPublic": {
			apiServerHost:        "://evergreen.mongodb.com",
			expectedCorpOrPublic: false,
		},
	} {
		t.Run(tName, func(t *testing.T) {
			assert.Equal(t, tCase.expectedCorpOrPublic, isCorpOrPublicEvergreenHost(tCase.apiServerHost))
		})
	}
}

func TestIsFirstDateBefore(t *testing.T) {
	tests := []struct {
		name          string
		date1         string
		date2         string
		expectedBool  bool
		expectedError bool
		errorContains string
	}{
		{
			name:          "FirstDateBeforeSecond",
			date1:         "2023-01-15",
			date2:         "2023-06-20",
			expectedBool:  true,
			expectedError: false,
		},
		{
			name:          "FirstDateAfterSecond",
			date1:         "2024-08-10",
			date2:         "2024-03-05",
			expectedBool:  false,
			expectedError: false,
		},
		{
			name:          "SameDates",
			date1:         "2023-12-25",
			date2:         "2023-12-25",
			expectedBool:  false,
			expectedError: false,
		},
		{
			name:          "InvalidDate",
			date1:         "2023-13-01",
			date2:         "2023-12-01",
			expectedBool:  false,
			expectedError: true,
			errorContains: "error parsing first date '2023-13-01'",
		},
		{
			name:          "InvalidFormatDate",
			date1:         "01-15-2023",
			date2:         "2023-06-20",
			expectedBool:  false,
			expectedError: true,
			errorContains: "error parsing first date '01-15-2023'",
		},
		{
			name:          "EmptyDate",
			date1:         "",
			date2:         "2023-06-20",
			expectedBool:  false,
			expectedError: true,
			errorContains: "error parsing first date ''",
		},
		{
			name:          "DateWithSuffix",
			date1:         "2023-06-20a",
			date2:         "2023-06-21",
			expectedBool:  true,
			expectedError: false,
		},
		{
			name:          "BothDatesWithSuffixes",
			date1:         "2024-08-10a",
			date2:         "2024-08-11-1",
			expectedBool:  true,
			expectedError: false,
		},
		{
			name:          "IdenticalDatesWithDifferentSuffixes",
			date1:         "2024-08-10",
			date2:         "2024-08-10a",
			expectedBool:  false,
			expectedError: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := isFirstDateBefore(test.date1, test.date2)

			if test.expectedError {
				assert.Error(t, err)
				if test.errorContains != "" {
					assert.Contains(t, err.Error(), test.errorContains)
				}
			} else {
				assert.NoError(t, err)
			}

			assert.Equal(t, test.expectedBool, result)
		})
	}
}

func TestResolveProject(t *testing.T) {
	tests := []struct {
		name              string
		settings          *ClientSettings
		cwd               string
		useRoot           bool
		expectedProject   string
		expectedIsDefault bool
	}{
		{
			name: "ExplicitDirectoryMapping",
			settings: &ClientSettings{
				ProjectsForDirectory: map[string]string{
					"/path/to/repo": "my-project",
				},
				Projects: []ClientProjectConf{
					{Name: "default-project", Default: true},
				},
			},
			cwd:               "/path/to/repo",
			useRoot:           true,
			expectedProject:   "my-project",
			expectedIsDefault: false,
		},
		{
			name: "DefaultProjectWithUseRootTrue",
			settings: &ClientSettings{
				ProjectsForDirectory: map[string]string{},
				Projects: []ClientProjectConf{
					{Name: "default-project", Default: true},
					{Name: "other-project", Default: false},
				},
			},
			cwd:               "/some/other/path",
			useRoot:           true,
			expectedProject:   "default-project",
			expectedIsDefault: true,
		},
		{
			name: "NoProjectWithUseRootFalse",
			settings: &ClientSettings{
				ProjectsForDirectory: map[string]string{},
				Projects: []ClientProjectConf{
					{Name: "default-project", Default: true},
				},
			},
			cwd:               "/some/path",
			useRoot:           false,
			expectedProject:   "",
			expectedIsDefault: false,
		},
		{
			name: "NoProjectWithUseRootTrue",
			settings: &ClientSettings{
				ProjectsForDirectory: map[string]string{},
				Projects: []ClientProjectConf{
					{Name: "project1", Default: false},
					{Name: "project2", Default: false},
				},
			},
			cwd:               "/some/path",
			useRoot:           true,
			expectedProject:   "",
			expectedIsDefault: false,
		},
		{
			name: "EmptyProjectsAndMappings",
			settings: &ClientSettings{
				ProjectsForDirectory: map[string]string{},
				Projects:             []ClientProjectConf{},
			},
			cwd:               "/some/path",
			useRoot:           true,
			expectedProject:   "",
			expectedIsDefault: false,
		},
		{
			name: "ExplicitMappingTakesPrecedenceOverDefault",
			settings: &ClientSettings{
				ProjectsForDirectory: map[string]string{
					"/explicit/path": "explicit-project",
				},
				Projects: []ClientProjectConf{
					{Name: "default-project", Default: true},
					{Name: "explicit-project", Default: false},
				},
			},
			cwd:               "/explicit/path",
			useRoot:           true,
			expectedProject:   "explicit-project",
			expectedIsDefault: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			project, isDefaultProject := test.settings.resolveProject(test.cwd, test.useRoot)
			assert.Equal(t, test.expectedProject, project)
			assert.Equal(t, test.expectedIsDefault, isDefaultProject)
		})
	}
}

func TestFindDefaultProject(t *testing.T) {
	settings := &ClientSettings{
		ProjectsForDirectory: map[string]string{
			"/path/to/repo": "my-project",
		},
		Projects: []ClientProjectConf{
			{Name: "default-project", Default: true},
		},
	}

	project := settings.FindDefaultProject("/path/to/repo", true)
	assert.Equal(t, "my-project", project)

	project = settings.FindDefaultProject("/other/path", true)
	assert.Equal(t, "default-project", project)

	project = settings.FindDefaultProject("/other/path", false)
	assert.Equal(t, "", project)
}
