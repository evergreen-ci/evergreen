package operations

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/rest/client"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/kanopy-platform/kanopy-oidc-lib/pkg/dex"
	"github.com/kardianos/osext"
	"github.com/mongodb/grip"
	"github.com/pkg/errors"
	"golang.org/x/oauth2"
	"gopkg.in/yaml.v3"
)

const localConfigPath = ".evergreen.local.yml"
const stagingCorpHost = "https://evergreen.staging.corp.mongodb.com/api"
const stagingNonCorpHost = "https://evergreen-staging.corp.mongodb.com/api"
const prodCorpHost = "https://evergreen.corp.mongodb.com/api"
const prodNonCorpHost = "https://evergreen.mongodb.com/api"

// restCommunicatorOption is a functional option for configuring the REST communicator setup.
type restCommunicatorOption func(*restCommunicatorOptions)

type restCommunicatorOptions struct {
	skipCheckingMinimumCLIVersion bool
}

// skipCheckingMinimumCLIVersion makes the communicator skip checking the minimum CLI version.
func skipCheckingMinimumCLIVersion() restCommunicatorOption {
	return func(opts *restCommunicatorOptions) {
		opts.skipCheckingMinimumCLIVersion = true
	}
}

type ClientProjectConf struct {
	Name           string               `json:"name" yaml:"name,omitempty"`
	Default        bool                 `json:"default" yaml:"default,omitempty"`
	Alias          string               `json:"alias" yaml:"alias,omitempty"`
	Variants       []string             `json:"variants" yaml:"variants,omitempty"`
	Tasks          []string             `json:"tasks" yaml:"tasks,omitempty"`
	Parameters     map[string]string    `json:"parameters" yaml:"parameters,omitempty"`
	ModulePaths    map[string]string    `json:"module_paths" yaml:"module_paths,omitempty"`
	TriggerAliases []string             `json:"trigger_aliases" yaml:"trigger_aliases"`
	LocalAliases   []model.ProjectAlias `json:"local_aliases,omitempty" yaml:"local_aliases,omitempty"`
}

func findConfigFilePath(ctx context.Context, fn string) (string, error) {
	currentBinPath, _ := osext.Executable()

	userHome, _ := util.GetUserHome()

	if fn != "" {
		if isValidPath(fn) {
			return fn, nil
		}
		absfn, _ := filepath.Abs(fn)
		if isValidPath(absfn) {
			return absfn, nil
		}
	}
	defaultFiles := []string{
		filepath.Join(userHome, evergreen.DefaultEvergreenConfig),
		filepath.Join(filepath.Dir(currentBinPath), evergreen.DefaultEvergreenConfig),
	}
	for _, path := range defaultFiles {
		if isValidPath(path) {
			grip.WarningWhen(ctx, fn != "", "Couldn't find configuration file, falling back on default.")
			return path, nil
		}
	}

	return "", errors.New("could not find client configuration file on the local system")
}

func isValidPath(path string) bool {
	stat, err := os.Stat(path)
	if os.IsNotExist(err) || stat.IsDir() {
		return false
	}
	return true
}

// OAuth contains the configuration and tokens for OAuth authentication
// with the Evergreen API.
type OAuth struct {
	// These are static fields needed to configure the OAuth client.
	Issuer      string `json:"issuer" yaml:"issuer,omitempty"`
	ClientID    string `json:"client_id" yaml:"client_id,omitempty"`
	ConnectorID string `json:"connector_id" yaml:"connector_id,omitempty"`

	// These are dynamic fields that are populated when a user logs in.
	// These are not written to the yaml but instead managed by the OAuth flow.
	// AccessToken is the token used to authenticate with the Evergreen API.
	AccessToken string `json:"-" yaml:"-"`
	// RefreshToken is used to get a new access token when the current one expires.
	RefreshToken string `json:"-" yaml:"-"`
	// Expiry is the time when the access token expires.
	Expiry time.Time `json:"-" yaml:"-"`

	// TokenFilePath is the location that holds the OAuth token.
	// This is set for user convenience, but is not used by the OAuth flow.
	TokenFilePath string `json:"token_file_path" yaml:"token_file_path,omitempty"`

	// These are helpers that users can set.
	// DoNotUseBrowser indicates that the OAuth flow should not attempt to open a browser.
	// This setting is the final authority on the flow.
	DoNotUseBrowser bool `json:"do_not_use_browser" yaml:"do_not_use_browser"`
	// CallbackPort is the local port used by the OAuth authorization-code flow.
	CallbackPort string `json:"callback_port,omitempty" yaml:"callback_port,omitempty"`

	// SpawnHostAccessToken is an access token for a spawn host. This is used to
	// initially authenticate a spawn host before the user has SSH'd into it.
	SpawnHostAccessToken *oauth2.Token `json:"spawn_host_access_token,omitempty" yaml:"spawn_host_access_token,omitempty"`
}

// AccessTokenIfNotExpired returns the access token if it is not expired, otherwise it returns an empty string.
func (oa *OAuth) AccessTokenIfNotExpired() string {
	if oa == nil || oa.Expiry.Before(time.Now()) {
		return ""
	}
	return oa.AccessToken
}

// Client represents the data stored in the user's config file, by default
// located at ~/.evergreen.yml
// If you change the JSON tags, you must also change an anonymous struct in hostinit/setup.go
type ClientSettings struct {
	// APIServerHost is the legacy API server host. This should only be used by service
	// users who need to use the legacy way of authenticating (static keys).
	APIServerHost string `json:"api_server_host" yaml:"api_server_host,omitempty"`
	// CorpAPIServerHost is the modern API server host used for OAuth authentication.
	CorpAPIServerHost          string                      `json:"corp_api_server_host" yaml:"corp_api_server_host,omitempty"`
	UIServerHost               string                      `json:"ui_server_host" yaml:"ui_server_host,omitempty"`
	APIKey                     string                      `json:"api_key" yaml:"api_key,omitempty"`
	User                       string                      `json:"user" yaml:"user,omitempty"`
	SpawnHostID                string                      `json:"spawn_host_id" yaml:"spawn_host_id,omitempty"`
	TaskID                     string                      `json:"task_id" yaml:"task_id,omitempty"`
	ProjectID                  string                      `json:"project_id" yaml:"project_id,omitempty"`
	UncommittedChanges         bool                        `json:"patch_uncommitted_changes" yaml:"patch_uncommitted_changes,omitempty"`
	AutoUpgradeCLI             bool                        `json:"auto_upgrade_cli" yaml:"auto_upgrade_cli,omitempty"`
	DoNotUseOAuth              bool                        `json:"do_not_run_kanopy_oidc" yaml:"do_not_run_kanopy_oidc,omitempty"`
	PreserveCommits            bool                        `json:"preserve_commits" yaml:"preserve_commits,omitempty"`
	Projects                   []ClientProjectConf         `json:"projects" yaml:"projects,omitempty"`
	LoadedFrom                 string                      `json:"-" yaml:"-"`
	DisableAutoDefaulting      bool                        `json:"disable_auto_defaulting" yaml:"disable_auto_defaulting"`
	ProjectsForDirectory       map[string]string           `json:"projects_for_directory,omitempty" yaml:"projects_for_directory,omitempty"`
	LastRevisionCriteriaGroups []lastRevisionCriteriaGroup `json:"last_revision_criteria_groups,omitempty" yaml:"last_revision_criteria_groups,omitempty"`

	OAuth OAuth `json:"oauth,omitempty" yaml:"oauth,omitempty"`

	// UseMeshIdentity indicates that the CLI relies on the Kanopy mesh to
	// authenticate its requests, so it does not send any credentials itself.
	UseMeshIdentity bool `json:"use_mesh_identity" yaml:"use_mesh_identity,omitempty"`

	// StagingEnvironment configures which staging environment to point to.
	StagingEnvironment string `json:"staging_environment,omitempty" yaml:"staging_environment,omitempty"`
}

// localClientSettings contains the settings that may safely be overridden by
// a configuration file in the current working directory.
type localClientSettings struct {
	UncommittedChanges         *bool                       `yaml:"patch_uncommitted_changes,omitempty"`
	PreserveCommits            *bool                       `yaml:"preserve_commits,omitempty"`
	Projects                   []ClientProjectConf         `yaml:"projects,omitempty"`
	DisableAutoDefaulting      *bool                       `yaml:"disable_auto_defaulting"`
	ProjectsForDirectory       map[string]string           `yaml:"projects_for_directory,omitempty"`
	LastRevisionCriteriaGroups []lastRevisionCriteriaGroup `yaml:"last_revision_criteria_groups,omitempty"`
}

func NewClientSettings(fn string) (*ClientSettings, error) {
	path, err := findConfigFilePath(context.Background(), fn)
	if err != nil {
		return nil, errors.Wrapf(err, "finding config file '%s'", fn)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.Wrapf(err, "reading configuration from file '%s'", path)
	}

	conf := &ClientSettings{}
	if err = yaml.Unmarshal(data, conf); err != nil {
		return nil, errors.Wrapf(err, "reading YAML data from configuration file '%s'", path)
	}
	conf.LoadedFrom = path

	localData, err := os.ReadFile(localConfigPath)
	if os.IsNotExist(err) {
		return conf, nil
	} else if err != nil {
		return nil, errors.Wrapf(err, "reading local configuration from file '%s'", localConfigPath)
	}

	// Only merge settings that describe the local project and working tree.
	// Connection, authentication, and update settings must come from the
	// explicitly selected configuration file rather than the current directory.
	localConf := &localClientSettings{}
	if err = yaml.Unmarshal(localData, localConf); err != nil {
		return nil, errors.Wrapf(err, "unmarshalling YAML data from local configuration file '%s'", localConfigPath)
	}
	if localConf.UncommittedChanges != nil {
		conf.UncommittedChanges = *localConf.UncommittedChanges
	}
	if localConf.PreserveCommits != nil {
		conf.PreserveCommits = *localConf.PreserveCommits
	}
	if localConf.Projects != nil {
		conf.Projects = localConf.Projects
	}
	if localConf.DisableAutoDefaulting != nil {
		conf.DisableAutoDefaulting = *localConf.DisableAutoDefaulting
	}
	if localConf.ProjectsForDirectory != nil {
		conf.ProjectsForDirectory = localConf.ProjectsForDirectory
	}
	if localConf.LastRevisionCriteriaGroups != nil {
		conf.LastRevisionCriteriaGroups = localConf.LastRevisionCriteriaGroups
	}

	return conf, nil
}

func (s *ClientSettings) Write(fn string) error {
	if fn == "" {
		if s.LoadedFrom != "" {
			fn = s.LoadedFrom
		}
	}
	if fn == "" {
		return errors.New("no output location specified")
	}

	yamlData, err := yaml.Marshal(s)
	if err != nil {
		return errors.Wrap(err, "marshalling data to write")
	}

	return errors.Wrapf(os.WriteFile(fn, yamlData, 0644), "writing file '%s'", fn)
}

// setupRestCommunicator returns the rest communicator and prints any available info messages if set.
// Callers are responsible for calling (Communicator).Close() when finished with the client.
// We want to avoid printing messages if output is requested in a specific format or silenced.
func (s *ClientSettings) setupRestCommunicator(ctx context.Context, printMessages bool, opts ...restCommunicatorOption) (client.Communicator, error) {
	// The version of urfave/cli does not pass a context.Context through to commands.
	// This makes embedding the mock client difficult, so we use a package-level variable.
	if testing.Testing() && mockClient != nil {
		return mockClient, nil
	}

	options := restCommunicatorOptions{}
	for _, opt := range opts {
		opt(&options)
	}

	c, err := client.NewCommunicator(s.APIServerHost)
	if err != nil {
		return nil, errors.Wrap(err, "getting REST communicator")
	}

	c.SetAPIUser(s.User)
	if !s.UseMeshIdentity {
		c.SetAPIKey(s.APIKey)
	}

	useOAuth, reason := s.shouldUseOAuth(ctx, c)
	if useOAuth {
		// If there is no saved token file path,
		// print the opt-out message as the OAuth flow starts.
		if s.OAuth.TokenFilePath == "" && printMessages {
			grip.Info(ctx, optOut)
		}
		if err := s.SetOAuthToken(ctx); err != nil {
			return c, errors.Wrap(err, "setting config OAuth token")
		}
		c.SetOAuth(s.OAuth.AccessToken)
		c.SetAPIKey("")
		// To use OAuth tokens, we need to use the corp URL.
		c.SetAPIServerHost(s.getApiServerHost(true))
	} else if reason != "" && printMessages {
		grip.Info(ctx, reason)
	}

	// Check CLI version AFTER authentication is set up
	if !options.skipCheckingMinimumCLIVersion {
		if err = s.checkCLIVersion(ctx, c); err != nil {
			return nil, err
		}
	}
	if printMessages {
		s.printUserMessages(ctx, c)
	}

	return c, nil
}

func (s *ClientSettings) shouldUseOAuth(ctx context.Context, c client.Communicator) (should bool, reason string) {
	if s.DoNotUseOAuth || s.UseMeshIdentity {
		return false, ""
	}

	if s.APIKey == "" {
		return true, "No API key found in local Evergreen YAML, defaulting to an OAuth token."
	}

	// Always use the non-corp URL when checking if the user is a service user
	// because the corp URL needs an OAuth token which we have not generated yet.
	originalAPIServerHost := s.APIServerHost
	c.SetAPIServerHost(s.getApiServerHost(false))
	defer c.SetAPIServerHost(originalAPIServerHost)

	isServiceUser, err := c.IsServiceUser(ctx, s.User)
	if err != nil {
		errorMsg := "Failed to check if user is a service user"
		isUnauthorizedErr := strings.Contains(err.Error(), "401")
		if isUnauthorizedErr {
			// If we get a 401, the API key is likely invalid, so we should try to generate a token
			// because otherwise subsequent api requests will likely fail too.
			return true, fmt.Sprintf("%s, will try to generate a token: %s", errorMsg, err)
		}
		return false, fmt.Sprintf("%s: %s", errorMsg, err)
	}
	if isServiceUser {
		return false, ""
	}

	return true, ""
}

// getApiServerHost returns the API server host based on the APIServerHost and the useCorp parameter.
func (s *ClientSettings) getApiServerHost(useCorp bool) string {
	if useCorp {
		if s.APIServerHost == stagingNonCorpHost {
			return stagingCorpHost
		}
		if s.APIServerHost == prodNonCorpHost {
			return prodCorpHost
		}
	} else {
		if s.APIServerHost == stagingCorpHost {
			return stagingNonCorpHost
		}
		if s.APIServerHost == prodCorpHost {
			return prodNonCorpHost
		}
	}

	return s.APIServerHost
}

// isCorpOrPublicEvergreenHost returns whether the URL points to one of
// Evergreen's corp or public hosts.
func isCorpOrPublicEvergreenHost(apiServerHost string) bool {
	parsed, err := url.Parse(apiServerHost)
	if err != nil {
		return false
	}
	for _, corpOrPublicHost := range []string{stagingCorpHost, stagingNonCorpHost, prodCorpHost, prodNonCorpHost} {
		parsedCorpOrPublicHost, err := url.Parse(corpOrPublicHost)
		if err == nil && strings.EqualFold(parsed.Hostname(), parsedCorpOrPublicHost.Hostname()) {
			return true
		}
	}
	return false
}

// checkCLIVersion checks if the CLI version is too old and errors if it is.
// It also temporarily sets the OAuth fields in the client settings and saves it.
// This is to support migrating to OAuth authentication for DEVPROD-4160.
func (s *ClientSettings) checkCLIVersion(ctx context.Context, c client.Communicator) error {
	clients, err := c.GetClientConfig(ctx)
	if err != nil {
		grip.Debug(ctx, errors.Wrap(err, "getting client config info"))
	}
	if clients == nil {
		return nil
	}
	if clients.OldestAllowedCLIVersion != "" {
		isCLIVersionTooOld, err := isFirstDateBefore(evergreen.ClientVersion, clients.OldestAllowedCLIVersion)
		if err != nil {
			grip.Warning(ctx, errors.Wrap(err, "checking if client is older than the latest version"))
		}
		if isCLIVersionTooOld {
			return errors.Errorf("CLI version '%s' is older than the oldest allowed CLI version '%s'. "+
				"Run '%s get-update --install' to update.\n", evergreen.ClientVersion, clients.OldestAllowedCLIVersion, os.Args[0])
		}
	}
	return nil
}

// printUserMessages prints any available info messages.
func (s *ClientSettings) printUserMessages(ctx context.Context, c client.Communicator) {
	banner, err := c.GetBannerMessage(ctx)
	if err != nil {
		grip.Debug(ctx, errors.Wrap(err, "getting banner messages"))
	} else if len(banner) > 0 {
		grip.Noticef(ctx, "Banner: %s", banner)
	}

	if s.UseMeshIdentity && isCorpOrPublicEvergreenHost(s.APIServerHost) {
		fmt.Fprintf(os.Stderr, "Warning: use_mesh_identity is enabled but api_server_host '%s' is a corp or public Evergreen URL. Mesh identity authentication requires api_server_host to be a mesh-internal Evergreen URL.\n", s.APIServerHost)
	}

	if !s.AutoUpgradeCLI {
		update, err := checkUpdate(ctx, c, true, false)
		if err != nil {
			grip.Debug(ctx, err)
		}
		if update.needsUpdate {
			if runtime.GOOS == "windows" {
				fmt.Fprintf(os.Stderr, "A new version is available. Run '%s get-update' to fetch it.\n", os.Args[0])
			} else {
				fmt.Fprintf(os.Stderr, "A new version is available. Run '%s get-update --install' to download and install it.\n", os.Args[0])
			}
		}
	}
}

func isFirstDateBefore(dateString1, dateString2 string) (bool, error) {
	t1, err := ParseDateVersionString(dateString1)
	if err != nil {
		return false, fmt.Errorf("error parsing first date '%s': %w", dateString1, err)
	}
	t2, err := ParseDateVersionString(dateString2)
	if err != nil {
		return false, fmt.Errorf("error parsing second date '%s': %w", dateString2, err)
	}
	return t1.Before(t2), nil
}

// ParseDateVersionString parses a date string into a time.Time object.
// The date string is expected to be in the format YYYY-MM-DD, this is
// how we format our ClientVersion and AgentVersion.
func ParseDateVersionString(dateString string) (time.Time, error) {
	layout := "2006-01-02"
	// Extract just the date portion if the string is long enough.
	// This allows values such as "2024-08-10a" to be parsed as "2024-08-10"
	if len(dateString) >= 10 {
		dateString = dateString[:10]
	}
	return time.Parse(layout, dateString)
}

func (s *ClientSettings) getLegacyClients() (*legacyClient, *legacyClient, error) {
	// We set up the rest communicator to check the CLI version and set the OAuth token if needed.
	// The logic/route for the OAuth token is imbedded in the rest communicator
	// so it's simpler to just create a whole rest communicator here.
	restComm, err := s.setupRestCommunicator(context.Background(), false)
	if err != nil {
		return nil, nil, errors.Wrap(err, "setting up REST communicator")
	}
	restComm.Close()

	apiKey := s.APIKey
	oauthToken := s.OAuth.AccessTokenIfNotExpired()
	if s.UseMeshIdentity {
		apiKey = ""
		oauthToken = ""
	}

	// create client for the REST APIs
	root := s.getApiServerHost(oauthToken != "")
	apiURL, err := url.Parse(root)
	if err != nil {
		return nil, nil, errors.Wrap(err, "parsing API server URL from settings file")
	}

	ac := &legacyClient{
		APIRoot:            root,
		APIRootV2:          root + "/rest/v2",
		User:               s.User,
		APIKey:             apiKey,
		OAuthAccessToken:   oauthToken,
		stagingEnvironment: s.StagingEnvironment,
	}

	rc := &legacyClient{
		APIRoot:            apiURL.Scheme + "://" + apiURL.Host + "/rest/v1",
		APIRootV2:          apiURL.Scheme + "://" + apiURL.Host + "/rest/v2",
		User:               s.User,
		APIKey:             apiKey,
		OAuthAccessToken:   oauthToken,
		stagingEnvironment: s.StagingEnvironment,
	}

	return ac, rc, nil
}

func (s *ClientSettings) getModule(patchId, moduleName string) (*model.Module, error) {
	_, rc, err := s.getLegacyClients()
	if err != nil {
		return nil, errors.Wrap(err, "setting up legacy Evergreen client")
	}
	proj, err := rc.GetPatchedConfig(patchId)
	if err != nil {
		return nil, err
	}

	const helpText = "Note: In order to set a module, you need to be in the directory for the module project, not the directory for the project that the module is being applied onto."

	if len(proj.Modules) == 0 {
		return nil, errors.Errorf("Project has no configured modules. Specify different project or "+
			"see the evergreen configuration file for module configuration.\n %s", helpText)
	}
	module, err := model.GetModuleByName(proj.Modules, moduleName)
	if err != nil {
		moduleNames := []string{}
		for _, m := range proj.Modules {
			moduleNames = append(moduleNames, m.Name)
		}
		return nil, errors.Errorf("Could not find module named '%s' for project; specify different project or select correct module from:\n\t%s\n%s",
			moduleName, strings.Join(moduleNames, "\n\t"), helpText)
	}
	return module, nil
}

// resolveProject finds the project for the given directory. Returns the project name
// and a boolean indicating if it was resolved to the default project (true) or from
// an explicit directory mapping (false).
func (s *ClientSettings) resolveProject(cwd string, useRoot bool) (project string, isDefaultProject bool) {
	if p, exists := s.ProjectsForDirectory[cwd]; exists {
		return p, false
	}

	if useRoot {
		for _, p := range s.Projects {
			if p.Default {
				return p.Name, true
			}
		}
	}
	return "", false
}

// FindDefaultProject returns the project to use for the given directory.
func (s *ClientSettings) FindDefaultProject(cwd string, useRoot bool) string {
	project, _ := s.resolveProject(cwd, useRoot)
	return project
}

// getModulePathsForProject returns the map of modules to local paths for the given project.
func (s *ClientSettings) getModulePathsForProject(project string) map[string]string {
	for _, p := range s.Projects {
		if p.Name == project && p.ModulePaths != nil {
			return p.ModulePaths
		}
	}
	return map[string]string{}
}

// setModulePath updates the given client settings to match the given module patch cache.
func (s *ClientSettings) setModulePath(project string, modulePathCache map[string]string) {
	for i, p := range s.Projects {
		if p.Name == project {
			s.Projects[i].ModulePaths = modulePathCache
			return
		}
	}
	s.Projects = append(s.Projects, ClientProjectConf{
		Name:        project,
		ModulePaths: modulePathCache,
	})
}

func (s *ClientSettings) FindDefaultVariants(project string) []string {
	for _, p := range s.Projects {
		if p.Name == project {
			return p.Variants
		}
	}
	return nil
}

func (s *ClientSettings) SetDefaultVariants(project string, variants ...string) {
	for i, p := range s.Projects {
		if p.Name == project {
			s.Projects[i].Variants = variants
			return
		}
	}
	s.Projects = append(s.Projects, ClientProjectConf{
		Name:     project,
		Default:  true,
		Alias:    "",
		Variants: variants,
		Tasks:    nil,
	})
}

func (s *ClientSettings) FindDefaultTriggerAliases(project string) []string {
	for _, p := range s.Projects {
		if p.Name == project {
			return p.TriggerAliases
		}
	}
	return nil
}

func (s *ClientSettings) SetDefaultTriggerAliases(project string, triggerAliases []string) {
	for i, p := range s.Projects {
		if p.Name == project {
			s.Projects[i].TriggerAliases = triggerAliases
			return
		}
	}

	s.Projects = append(s.Projects, ClientProjectConf{
		Name:           project,
		Default:        true,
		TriggerAliases: triggerAliases,
	})
}

func (s *ClientSettings) FindDefaultParameters(project string) []patch.Parameter {
	for _, p := range s.Projects {
		if p.Name == project {
			return parametersFromMap(p.Parameters)
		}
	}
	return nil
}

func parametersFromMap(params map[string]string) []patch.Parameter {
	res := []patch.Parameter{}
	for key, val := range params {
		res = append(res, patch.Parameter{Key: key, Value: val})
	}
	return res
}

func (s *ClientSettings) FindDefaultTasks(project string) []string {
	for _, p := range s.Projects {
		if p.Name == project {
			return p.Tasks
		}
	}
	return nil
}

func (s *ClientSettings) SetDefaultTasks(project string, tasks ...string) {
	for i, p := range s.Projects {
		if p.Name == project {
			s.Projects[i].Tasks = tasks
			return
		}
	}
	s.Projects = append(s.Projects, ClientProjectConf{
		Name:     project,
		Default:  true,
		Alias:    "",
		Variants: nil,
		Tasks:    tasks,
	})
}

func (s *ClientSettings) FindDefaultAlias(project string) string {
	for _, p := range s.Projects {
		if p.Name == project {
			return p.Alias
		}
	}
	return ""
}

func (s *ClientSettings) SetDefaultAlias(project string, alias string) {
	for i, p := range s.Projects {
		if p.Name == project {
			s.Projects[i].Alias = alias
			return
		}
	}
	s.Projects = append(s.Projects, ClientProjectConf{
		Name:     project,
		Default:  true,
		Alias:    alias,
		Variants: nil,
		Tasks:    nil,
	})
}

func (s *ClientSettings) SetDefaultProject(ctx context.Context, cwd, project string) {
	if s.DisableAutoDefaulting {
		return
	}

	_, found := s.ProjectsForDirectory[cwd]
	if found {
		return
	}
	if s.ProjectsForDirectory == nil {
		s.ProjectsForDirectory = map[string]string{}
	}
	s.ProjectsForDirectory[cwd] = project
	grip.Infof(ctx, "Project '%s' will be set as the one to use for directory '%s'. To disable automatic defaulting, set 'disable_auto_defaulting' to true.", project, cwd)
}

func (s *ClientSettings) SetAutoUpgradeCLI(ctx context.Context) {
	s.AutoUpgradeCLI = true
	grip.Info(ctx, "Evergreen CLI will be automatically updated and installed before each command if a more recent version is detected.")
}

func (s *ClientSettings) getOAuthToken(ctx context.Context) (*oauth2.Token, string, error) {
	if s.OAuth.ClientID == "" || s.OAuth.Issuer == "" || s.OAuth.ConnectorID == "" {
		return nil, "", fmt.Errorf("OAuth configuration is incomplete: copy the `oauth` section from Spruce at '%s' in to your configuration file at '%s'", s.UIServerHost+"/preferences/cli", s.LoadedFrom)
	}
	if s.OAuth.SpawnHostAccessToken != nil {
		if s.OAuth.SpawnHostAccessToken.Expiry.After(time.Now()) {
			return s.OAuth.SpawnHostAccessToken, "", nil
		}
		// Clear the access token if it is expired.
		s.OAuth.SpawnHostAccessToken = nil
	}
	return client.GetOAuthToken(ctx,
		s.OAuth.DoNotUseBrowser,
		s.OAuth.CallbackPort,
		dex.WithIssuer(s.OAuth.Issuer),
		dex.WithClientID(s.OAuth.ClientID),
		dex.WithConnectorID(s.OAuth.ConnectorID),
	)
}

// SetOAuthToken sets the OAuth token for authentication.
func (s *ClientSettings) SetOAuthToken(ctx context.Context) error {
	token, path, err := s.getOAuthToken(ctx)
	if err != nil {
		// `getOAuthToken` has many fallbacks and retries internally
		// so reaching this point typically means:
		// 1. The user's device cannot use the browser and needs to use the device code flow.
		// 2. The token lock file is stuck in a bad state and needs to be deleted.
		return errors.Wrap(err, "getting OAuth token; if your device cannot use the browser, try running 'evergreen login --no-browser'. If you've run this command before, delete the oauth.token_file_path from your configuration file and its corresponding lockfile (same path but with an appended .lock extension) and try again.")
	}

	s.OAuth.AccessToken = token.AccessToken
	s.OAuth.RefreshToken = token.RefreshToken
	s.OAuth.Expiry = token.Expiry
	if path != "" && s.OAuth.TokenFilePath != path {
		s.OAuth.TokenFilePath = path
		if err := s.Write(""); err != nil {
			// This shouldn't prevent the current operation from succeeding
			// so just log a warning.
			grip.Warning(ctx, errors.Wrap(err, "saving configuration file"))
		}
	}

	return nil
}
