package model

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/githubapp"
	"github.com/evergreen-ci/evergreen/model/parsley"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/anser/bsonutil"
	adb "github.com/mongodb/anser/db"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/mongodb/grip/recovery"
	"github.com/mongodb/jasper"
	"github.com/pkg/errors"
	"github.com/robfig/cron"
	"go.mongodb.org/mongo-driver/bson"
)

// ProjectRef contains Evergreen project-related settings which can be set
// independently of version control.
// Booleans that can be defined from both the repo and branch must be pointers, so that branch configurations can specify when to default to the repo.
type ProjectRef struct {
	// Id is the unmodifiable unique ID for the configuration, used internally.
	Id string `bson:"_id" json:"id" yaml:"id"`
	// Identifier must be unique, but is modifiable. Used by users.
	Identifier string `bson:"identifier" json:"identifier" yaml:"identifier"`

	// RemotePath is the path to the Evergreen config file.
	RemotePath             string              `bson:"remote_path" json:"remote_path" yaml:"remote_path"`
	DisplayName            string              `bson:"display_name" json:"display_name,omitempty" yaml:"display_name"`
	Enabled                bool                `bson:"enabled,omitempty" json:"enabled,omitempty" yaml:"enabled"`
	Restricted             *bool               `bson:"restricted,omitempty" json:"restricted,omitempty" yaml:"restricted"`
	Owner                  string              `bson:"owner_name" json:"owner_name" yaml:"owner"`
	Repo                   string              `bson:"repo_name" json:"repo_name" yaml:"repo"`
	Branch                 string              `bson:"branch_name" json:"branch_name" yaml:"branch"`
	PatchingDisabled       *bool               `bson:"patching_disabled,omitempty" json:"patching_disabled,omitempty"`
	RepotrackerDisabled    *bool               `bson:"repotracker_disabled,omitempty" json:"repotracker_disabled,omitempty" yaml:"repotracker_disabled"`
	DispatchingDisabled    *bool               `bson:"dispatching_disabled,omitempty" json:"dispatching_disabled,omitempty" yaml:"dispatching_disabled"`
	WaterfallDisabled      *bool               `bson:"waterfall_disabled,omitempty" json:"waterfall_disabled,omitempty" yaml:"waterfall_disabled"`
	StepbackDisabled       *bool               `bson:"stepback_disabled,omitempty" json:"stepback_disabled,omitempty" yaml:"stepback_disabled"`
	StepbackBisect         *bool               `bson:"stepback_bisect,omitempty" json:"stepback_bisect,omitempty" yaml:"stepback_bisect"`
	StepbackPushTriggers   *bool               `bson:"stepback_push_triggers,omitempty" json:"stepback_push_triggers,omitempty" yaml:"stepback_push_triggers"`
	VersionControlEnabled  *bool               `bson:"version_control_enabled,omitempty" json:"version_control_enabled,omitempty" yaml:"version_control_enabled"`
	PRTestingEnabled       *bool               `bson:"pr_testing_enabled,omitempty" json:"pr_testing_enabled,omitempty" yaml:"pr_testing_enabled"`
	ManualPRTestingEnabled *bool               `bson:"manual_pr_testing_enabled,omitempty" json:"manual_pr_testing_enabled,omitempty" yaml:"manual_pr_testing_enabled"`
	GithubChecksEnabled    *bool               `bson:"github_checks_enabled,omitempty" json:"github_checks_enabled,omitempty" yaml:"github_checks_enabled"`
	BatchTime              int                 `bson:"batch_time" json:"batch_time" yaml:"batchtime"`
	DeactivatePrevious     *bool               `bson:"deactivate_previous,omitempty" json:"deactivate_previous,omitempty" yaml:"deactivate_previous"`
	NotifyOnBuildFailure   *bool               `bson:"notify_on_failure,omitempty" json:"notify_on_failure,omitempty"`
	Triggers               []TriggerDefinition `bson:"triggers" json:"triggers"`
	// PatchTriggerAliases contains all aliases defined for the project.
	PatchTriggerAliases []patch.PatchTriggerDefinition `bson:"patch_trigger_aliases" json:"patch_trigger_aliases"`
	// GithubPRTriggerAliases are aliases attached to GitHub PR patch intents.
	GithubPRTriggerAliases []string `bson:"github_trigger_aliases" json:"github_trigger_aliases"`
	// GitHubMQTriggerAliases are aliases attached to GitHub MQ patch intents.
	GithubMQTriggerAliases []string `bson:"github_mq_trigger_aliases" json:"github_mq_trigger_aliases"`
	// OldestAllowedMergeBase is the commit hash of the oldest merge base on the target branch
	// that PR patches can be created from.
	OldestAllowedMergeBase string                    `bson:"oldest_allowed_merge_base" json:"oldest_allowed_merge_base"`
	PeriodicBuilds         []PeriodicBuildDefinition `bson:"periodic_builds" json:"periodic_builds"`
	CommitQueue            CommitQueueParams         `bson:"commit_queue" json:"commit_queue" yaml:"commit_queue"`

	// Admins contain a list of users who are able to access the projects page.
	Admins []string `bson:"admins" json:"admins"`

	// SpawnHostScriptPath is a path to a script to optionally be run by users on hosts triggered from tasks.
	SpawnHostScriptPath string `bson:"spawn_host_script_path" json:"spawn_host_script_path" yaml:"spawn_host_script_path"`

	// DebugSpawnHostsDisabled indicates whether users can spawn debug hosts for tasks in this project.
	DebugSpawnHostsDisabled *bool `bson:"debug_spawn_hosts_disabled,omitempty" json:"debug_spawn_hosts_disabled,omitempty" yaml:"debug_spawn_hosts_disabled,omitempty"`

	// GitTagAuthorizedUsers contains a list of users who are able to create versions from git tags.
	GitTagAuthorizedUsers []string `bson:"git_tag_authorized_users" json:"git_tag_authorized_users"`
	GitTagAuthorizedTeams []string `bson:"git_tag_authorized_teams" json:"git_tag_authorized_teams"`
	GitTagVersionsEnabled *bool    `bson:"git_tag_versions_enabled,omitempty" json:"git_tag_versions_enabled,omitempty"`

	// RepoDetails contain the details of the status of the consistency
	// between what is in GitHub and what is in Evergreen
	RepotrackerError *RepositoryErrorDetails `bson:"repotracker_error" json:"repotracker_error"`

	// Disable task stats caching for this project.
	DisabledStatsCache *bool `bson:"disabled_stats_cache,omitempty" json:"disabled_stats_cache,omitempty"`

	// List of commands
	// Lacks omitempty so that SetupCommands can be identified as either [] or nil in a ProjectSettingsEvent
	WorkstationConfig WorkstationConfig `bson:"workstation_config" json:"workstation_config"`

	// TaskAnnotationSettings holds settings for the file ticket button in the Task Annotations to call custom webhooks when clicked
	TaskAnnotationSettings evergreen.AnnotationsSettings `bson:"task_annotation_settings,omitempty" json:"task_annotation_settings"`

	// Plugin settings
	BuildBaronSettings evergreen.BuildBaronSettings `bson:"build_baron_settings,omitempty" json:"build_baron_settings" yaml:"build_baron_settings,omitempty"`
	PerfEnabled        *bool                        `bson:"perf_enabled,omitempty" json:"perf_enabled,omitempty" yaml:"perf_enabled,omitempty"`

	// ArtifactCredentials names the source of the AWS credentials used to presign
	// this project's signed artifacts.
	ArtifactCredentials ArtifactCredentialSettings `bson:"artifact_credentials,omitempty" json:"artifact_credentials,omitempty" yaml:"artifact_credentials,omitempty"`

	// RepoRefId is the repo ref id that this project ref tracks, if any.
	RepoRefId string `bson:"repo_ref_id" json:"repo_ref_id" yaml:"repo_ref_id"`

	// The following fields are used by Evergreen and are not discoverable.
	// Hidden determines whether or not the project is discoverable/tracked in the UI
	Hidden *bool `bson:"hidden,omitempty" json:"hidden,omitempty"`

	ExternalLinks []ExternalLink `bson:"external_links,omitempty" json:"external_links,omitempty" yaml:"external_links,omitempty"`
	Banner        ProjectBanner  `bson:"banner,omitempty" json:"banner" yaml:"banner,omitempty"`

	// Filter/view settings
	ProjectHealthView ProjectHealthView `bson:"project_health_view" json:"project_health_view" yaml:"project_health_view"`
	ParsleyFilters    []parsley.Filter  `bson:"parsley_filters,omitempty" json:"parsley_filters,omitempty"`

	// GitHubDynamicTokenPermissionGroups is a list of permission groups for GitHub dynamic access tokens.
	GitHubDynamicTokenPermissionGroups []GitHubDynamicTokenPermissionGroup `bson:"github_dynamic_token_permission_groups,omitempty" json:"github_dynamic_token_permission_groups,omitempty" yaml:"github_dynamic_token_permission_groups,omitempty"`

	// GitHubPermissionGroupByRequester is a mapping of requester type to the user defined GitHub permission groups above.
	GitHubPermissionGroupByRequester map[string]string `bson:"github_token_permission_by_requester,omitempty" json:"github_token_permission_by_requester,omitempty" yaml:"github_token_permission_by_requester,omitempty"`

	// LastAutoRestartedTaskAt is the last timestamp that a task in this project was restarted automatically.
	LastAutoRestartedTaskAt time.Time `bson:"last_auto_restarted_task_at"`
	// NumAutoRestartedTasks is the number of tasks this project has restarted automatically in the past 24-hour period.
	NumAutoRestartedTasks int `bson:"num_auto_restarted_tasks"`

	// Test selection settings
	TestSelection TestSelectionSettings `bson:"test_selection,omitempty" json:"test_selection,omitzero" yaml:"test_selection,omitempty"`

	// TaskOwnership contains default team ownership settings for tasks. This is related to Foliage Web Services (FWS).
	TaskOwnership TaskOwnershipSettings `bson:"task_ownership,omitempty" json:"task_ownership,omitzero" yaml:"task_ownership,omitempty"`

	// RunEveryMainlineCommit indicates that the project should activate the versions for all mainline commits.
	// This goes against Evergreen's optimization of only activating the latest commit in a series of mainline commits.
	// This is used for projects that use tasks on mainline commits to trigger downstream processes, like deployments.
	RunEveryMainlineCommit *bool `bson:"run_every_mainline_commit,omitempty" json:"run_every_mainline_commit,omitempty" yaml:"run_every_mainline_commit,omitempty"`
}

// GitHubDynamicTokenPermissionGroup is a permission group for GitHub dynamic access tokens.
type GitHubDynamicTokenPermissionGroup struct {
	// Name is the name of the group.
	Name string `bson:"name,omitempty" json:"name,omitempty" yaml:"name,omitempty"`
	// Permissions are a key-value pair of GitHub token permissions to their permission level
	Permissions github.InstallationPermissions `bson:"permissions,omitempty" json:"permissions" yaml:"permissions,omitempty"`
	// AllPermissions is a flag that indicates that the group has all permissions.
	// If this is set to true, the Permissions field is ignored.
	// If this is set to false, the Permissions field is used (and may be
	// nil, representing no permissions).
	AllPermissions bool `bson:"all_permissions,omitempty" json:"all_permissions,omitempty" yaml:"all_permissions,omitempty"`
}

// defaultGitHubTokenPermissionGroup is an empty, all permissions, group.
var defaultGitHubTokenPermissionGroup = GitHubDynamicTokenPermissionGroup{
	AllPermissions: true,
}

// noPermissionsGitHubTokenPermissionGroup is an empty, no permissions, group.
var noPermissionsGitHubTokenPermissionGroup = GitHubDynamicTokenPermissionGroup{
	Name:           "No Permissions",
	AllPermissions: false,
}

// IsUntracked returns true if the project is untracked.
// This is determined by if the project is disabled, has a repo ref, and is hidden.
func (p *ProjectRef) IsUntracked() bool {
	return p != nil && !p.Enabled && p.RepoRefId != "" && utility.FromBoolPtr(p.Hidden)
}

// GetGitHubPermissionGroup returns the GitHubDynamicTokenPermissionGroup for the given requester.
// If the requester is not found, it returns the default permission group and a false boolean to
// indicate not found.
func (p *ProjectRef) GetGitHubPermissionGroup(requester string) (GitHubDynamicTokenPermissionGroup, bool) {
	if p.GitHubPermissionGroupByRequester == nil {
		return defaultGitHubTokenPermissionGroup, false
	}
	groupName, ok := p.GitHubPermissionGroupByRequester[requester]
	if !ok {
		return defaultGitHubTokenPermissionGroup, false
	}
	if groupName == noPermissionsGitHubTokenPermissionGroup.Name {
		return noPermissionsGitHubTokenPermissionGroup, true
	}
	for _, group := range p.GitHubDynamicTokenPermissionGroups {
		if group.Name == groupName {
			return group, true
		}
	}
	return defaultGitHubTokenPermissionGroup, false
}

// GetGitHubAppAuth returns the App auth for the given project.
// If the project defaults to the repo and the app is not defined on the project, it will return the app from the repo.
func (p *ProjectRef) GetGitHubAppAuth(ctx context.Context) (*githubapp.GithubAppAuth, error) {
	appAuth, err := githubapp.FindOneGitHubAppAuth(ctx, p.Id)
	if err != nil {
		return nil, errors.Wrap(err, "finding GitHub app auth")
	}
	if appAuth != nil {
		return appAuth, nil
	}
	if !p.UseRepoSettings() {
		return nil, nil
	}
	appAuth, err = githubapp.FindOneGitHubAppAuth(ctx, p.RepoRefId)
	if err != nil {
		return nil, errors.Wrap(err, "finding GitHub app auth")
	}

	return appAuth, nil
}

// HasGitHubAppAuth returns true if the project has a GitHub app auth (defined at the project or repo level).
// It queries only the database, since we don't need to retrieve the actual auth.
func (p *ProjectRef) HasGitHubAppAuth(ctx context.Context) bool {
	hasAuth, err := githubapp.HasGitHubAppAuth(ctx, p.Id)
	if err != nil {
		return false
	}
	if hasAuth {
		return true
	}
	if p.RepoRefId == "" {
		return false
	}
	hasAuth, err = githubapp.HasGitHubAppAuth(ctx, p.RepoRefId)
	if err != nil {
		return false
	}
	return hasAuth
}

// GetGitHubAppAuthForAPI gets this project's GitHub app auth for
// usage in the GitHub API, if available.
func (p *ProjectRef) GetGitHubAppAuthForAPI(ctx context.Context) (*githubapp.GithubAppAuth, error) {
	appAuth, err := p.GetGitHubAppAuth(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "getting GitHub app auth")
	}
	return appAuth, nil
}

// GetGitHubAppAuthForFallback returns this project's GitHub app auth for GitHub
// API calls that can fall back to Evergreen's app.
func (p *ProjectRef) GetGitHubAppAuthForFallback(ctx context.Context) *githubapp.GithubAppAuth {
	ghAppAuth, err := p.GetGitHubAppAuthForAPI(ctx)
	if err != nil {
		grip.Warning(ctx, message.WrapError(err, message.Fields{
			"message":            "error finding github app auth",
			"project_id":         p.Id,
			"project_identifier": p.Identifier,
		}))
		return nil
	}
	return ghAppAuth
}

// getGitHubAppAuthForProject retrieves the GitHub app auth for a project.
// Returns nil (not an error) if the project ref or app auth cannot be found,
// allowing callers to fall back to the internal app.
func getGitHubAppAuthForProject(ctx context.Context, projectID string) *githubapp.GithubAppAuth {
	pRef, _ := FindMergedProjectRef(ctx, projectID, "", false)
	if pRef == nil {
		return nil
	}
	return pRef.GetGitHubAppAuthForFallback(ctx)
}

// GetAndValidateCheckRunGitHubAppAuth returns the GitHub app auth for the task's project, if available. Returns an error
// if the project doesn't have a GitHub App configured and has more check runs configured than is allowed.
func GetAndValidateCheckRunGitHubAppAuth(ctx context.Context, t *task.Task) (*githubapp.GithubAppAuth, error) {
	ghAppAuth := getGitHubAppAuthForProject(ctx, t.Project)
	if ghAppAuth != nil {
		return ghAppAuth, nil
	}
	p, err := FindProjectFromVersionID(ctx, t.Version)
	if err != nil {
		return nil, errors.Wrap(err, "loading project config for check run operation")
	}
	checkRunCount := p.CountCheckRuns()
	// Returning no error and no auth is the signal to fall back to the internal app.
	if checkRunCount < CheckRunGitHubAppAuthThreshold {
		return nil, nil
	}
	return nil, errors.Errorf("project '%s' does not have a GitHub app configured and has more than %d check runs configured", t.Project, CheckRunGitHubAppAuthThreshold)
}

func (p *ProjectRef) ValidateGitHubPermissionGroupsByRequester() error {
	catcher := grip.NewBasicCatcher()
	for _, group := range p.GitHubDynamicTokenPermissionGroups {
		catcher.ErrorfWhen(group.Name == "", "group name cannot be empty")
	}
	for requester, groupName := range p.GitHubPermissionGroupByRequester {
		catcher.ErrorfWhen(
			!slices.Contains(evergreen.AllRequesterTypes, requester),
			"requester '%s' is not a valid requester", requester)

		_, found := p.GetGitHubPermissionGroup(requester)
		catcher.ErrorfWhen(
			!found,
			"group '%s' for requester '%s' not found", groupName, requester)
	}
	return errors.Wrap(catcher.Resolve(), "invalid GitHub dynamic token permission groups")
}

func (p *ProjectRef) ValidateGitHubPermissionGroups() error {
	catcher := grip.NewBasicCatcher()
	for _, group := range p.GitHubDynamicTokenPermissionGroups {
		catcher.ErrorfWhen(group.Name == "", "group name cannot be empty")
	}
	return nil
}

// Intersection returns the most restrictive intersection of the two permission groups.
// The name carries over from the calling group. If either permission is no permissions,
// it will return a group with no permissions.
func (p *GitHubDynamicTokenPermissionGroup) Intersection(other GitHubDynamicTokenPermissionGroup) (GitHubDynamicTokenPermissionGroup, error) {
	intersectionGroup := GitHubDynamicTokenPermissionGroup{Name: p.Name}
	if p.AllPermissions && other.AllPermissions {
		intersectionGroup.AllPermissions = true
		return intersectionGroup, nil
	}
	if p.AllPermissions {
		intersectionGroup.Permissions = other.Permissions
		return intersectionGroup, nil
	}
	if other.AllPermissions {
		intersectionGroup.Permissions = p.Permissions
		return intersectionGroup, nil
	}

	// To keep up to date with GitHub's different permissions,
	// we use reflection to iterate over the fields of the struct.

	// The two permissions to intersect.
	perms1 := reflect.ValueOf(&p.Permissions).Elem()
	perms2 := reflect.ValueOf(&other.Permissions).Elem()

	// The most restrictive intersection of the above permissions.
	intersection := reflect.ValueOf(&intersectionGroup.Permissions).Elem()

	// Iterate through all of their fields.
	for i := 0; i < perms1.NumField(); i++ {
		perm1Ptr, ok := perms1.Field(i).Interface().(*string)
		// This currently should not get triggered, but if GitHub
		// introduces a field that isn't a pointer to a string-
		// this will stop a wide spread panic.
		if !ok {
			continue
		}
		perm2Ptr, ok := perms2.Field(i).Interface().(*string)
		if !ok {
			continue
		}

		perm1 := utility.FromStringPtr(perm1Ptr)
		perm2 := utility.FromStringPtr(perm2Ptr)

		catcher := grip.NewBasicCatcher()
		catcher.Add(thirdparty.ValidateGitHubPermission(perm1))
		catcher.Add(thirdparty.ValidateGitHubPermission(perm2))
		if catcher.HasErrors() {
			return GitHubDynamicTokenPermissionGroup{}, catcher.Resolve()
		}

		mostRestrictivePermission := thirdparty.MostRestrictiveGitHubPermission(perm1, perm2)

		if mostRestrictivePermission == "" {
			continue
		}
		intersection.Field(i).Set(reflect.ValueOf(&mostRestrictivePermission))
	}

	return intersectionGroup, nil
}

// HasNoPermissions tests if the group has no permissions.
func (p *GitHubDynamicTokenPermissionGroup) HasNoPermissions() bool {
	if p.AllPermissions {
		return false
	}

	perms := reflect.ValueOf(&p.Permissions).Elem()
	for i := 0; i < perms.NumField(); i++ {
		permPtr, ok := perms.Field(i).Interface().(*string)
		if !ok {
			continue
		}
		perm := utility.FromStringPtr(permPtr)
		if perm != "" {
			return false
		}
	}

	return true
}

type ProjectHealthView string

const (
	ProjectHealthViewAll    ProjectHealthView = "ALL"
	ProjectHealthViewFailed ProjectHealthView = "FAILED"
)

type ProjectBanner struct {
	Theme evergreen.BannerTheme `bson:"theme" json:"theme"`
	Text  string                `bson:"text" json:"text"`
}

type ExternalLink struct {
	DisplayName string   `bson:"display_name,omitempty" json:"display_name,omitempty" yaml:"display_name,omitempty"`
	Requesters  []string `bson:"requesters,omitempty" json:"requesters,omitempty" yaml:"requesters,omitempty"`
	URLTemplate string   `bson:"url_template,omitempty" json:"url_template,omitempty" yaml:"url_template,omitempty"`
}

// FormatURL returns the link's URL with the version ID and revision placeholders substituted.
func (l ExternalLink) FormatURL(versionID, revision string) string {
	formatted := strings.ReplaceAll(l.URLTemplate, "{version_id}", versionID)
	return strings.ReplaceAll(formatted, "{revision}", revision)
}

// ValidateExternalLinks returns an error if any of the project's external links has an overlong display name
// or a URL template that isn't a valid http(s) URL.
func (p *ProjectRef) ValidateExternalLinks() error {
	catcher := grip.NewBasicCatcher()
	for _, link := range p.ExternalLinks {
		if link.DisplayName == "" || link.URLTemplate == "" {
			continue
		}
		catcher.ErrorfWhen(len(link.DisplayName) > 40, "link display name, %s, must be 40 characters or less", link.DisplayName)
		catcher.Wrapf(util.CheckURL(link.FormatURL("version", "revision")), "validating URL for external link '%s'", link.DisplayName)
	}
	return errors.Wrap(catcher.Resolve(), "validating external links")
}

type CommitQueueParams struct {
	Enabled     *bool  `bson:"enabled" json:"enabled" yaml:"enabled"`
	MergeMethod string `bson:"merge_method" json:"merge_method" yaml:"merge_method"`
	Message     string `bson:"message,omitempty" json:"message,omitempty" yaml:"message"`
	// TrunkEnabled indicates that the project uses the Trunk merge queue, so
	// PRs that Trunk opens to test queued PRs run as merge queue tasks.
	TrunkEnabled *bool `bson:"trunk_enabled,omitempty" json:"trunk_enabled,omitempty" yaml:"trunk_enabled,omitempty"`
}

// RepositoryErrorDetails indicates whether or not there is an invalid revision and if there is one,
// what the guessed merge base revision is.
type RepositoryErrorDetails struct {
	Exists            bool   `bson:"exists" json:"exists"`
	InvalidRevision   string `bson:"invalid_revision" json:"invalid_revision"`
	MergeBaseRevision string `bson:"merge_base_revision" json:"merge_base_revision"`
}

type TriggerDefinition struct {
	// completion of specified task(s) in the project listed here will cause a build in the current project
	Project string `bson:"project" json:"project"`
	Level   string `bson:"level" json:"level"` //build or task
	//used to enforce that only 1 version gets created from a given upstream commit + trigger combo
	DefinitionID string `bson:"definition_id" json:"definition_id"`

	// filters for this trigger
	BuildVariantRegex string `bson:"variant_regex,omitempty" json:"variant_regex,omitempty"`
	TaskRegex         string `bson:"task_regex,omitempty" json:"task_regex,omitempty"`
	Status            string `bson:"status,omitempty" json:"status,omitempty"`
	DateCutoff        *int   `bson:"date_cutoff,omitempty" json:"date_cutoff,omitempty"`

	// definitions for tasks to run for this trigger
	ConfigFile                   string `bson:"config_file,omitempty" json:"config_file,omitempty"`
	Alias                        string `bson:"alias,omitempty" json:"alias,omitempty"`
	UnscheduleDownstreamVersions bool   `bson:"unschedule_downstream_versions,omitempty" json:"unschedule_downstream_versions,omitempty"`
}

type PeriodicBuildDefinition struct {
	ID            string    `bson:"id" json:"id"`
	ConfigFile    string    `bson:"config_file" json:"config_file"`
	IntervalHours int       `bson:"interval_hours" json:"interval_hours"`
	Cron          string    `bson:"cron" json:"cron"`
	Alias         string    `bson:"alias,omitempty" json:"alias,omitempty"`
	Message       string    `bson:"message,omitempty" json:"message,omitempty"`
	NextRunTime   time.Time `bson:"next_run_time,omitempty" json:"next_run_time,omitempty"`
}

type WorkstationConfig struct {
	SetupCommands []WorkstationSetupCommand `bson:"setup_commands" json:"setup_commands" yaml:"setup_commands"`
	GitClone      *bool                     `bson:"git_clone" json:"git_clone" yaml:"git_clone"`
}

type WorkstationSetupCommand struct {
	Command   string `bson:"command" json:"command" yaml:"command"`
	Directory string `bson:"directory" json:"directory" yaml:"directory"`
}

type GithubProjectConflicts struct {
	CommitQueueIdentifiers []string
	PRTestingIdentifiers   []string
	CommitCheckIdentifiers []string
}

type EmailAlertData struct {
	Recipients []string `bson:"recipients"`
}

type TestSelectionSettings struct {
	// Allowed determines if test selection features can be used in this project
	// at all.
	Allowed *bool `bson:"allowed,omitempty" json:"allowed,omitzero" yaml:"allowed,omitempty"`
	// DefaultEnabled indicates whether test selection is enabled or disabled by
	// default for patch tasks in this project.
	DefaultEnabled *bool `bson:"default_enabled,omitempty" json:"default_enabled,omitzero" yaml:"default_enabled,omitempty"`
	// MainlineDefaultEnabled indicates whether test selection is enabled for
	// mainline commit tasks that are otherwise eligible for test selection.
	MainlineDefaultEnabled *bool `bson:"mainline_default_enabled,omitempty" json:"mainline_default_enabled,omitzero" yaml:"mainline_default_enabled,omitempty"`
	// QuarantineJiraTicketsRequired indicates whether users must link at least
	// one Jira ticket when manually quarantining a test in this project.
	QuarantineJiraTicketsRequired *bool `bson:"quarantine_jira_tickets_required,omitempty" json:"quarantine_jira_tickets_required,omitzero" yaml:"quarantine_jira_tickets_required,omitempty"`
}

// TaskOwnershipSettings contains default team ownership settings for tasks in
// this project.
type TaskOwnershipSettings struct {
	// DefaultMothraTeam is the default Mothra team for tasks in this project.
	DefaultMothraTeam string `bson:"default_mothra_team,omitempty" json:"default_mothra_team,omitempty" yaml:"default_mothra_team,omitempty"`
	// DefaultMothraTeamForBreakingCommit is the default Mothra team for
	// breaking commit tasks in this project.
	DefaultMothraTeamForBreakingCommit string `bson:"default_mothra_team_for_breaking_commit,omitempty" json:"default_mothra_team_for_breaking_commit,omitempty" yaml:"default_mothra_team_for_breaking_commit,omitempty"`
	// GeneratedTaskValidationPrefix is the required prefix for generated task
	// tags. Only one of the task's tags needs to have this prefix.
	GeneratedTaskValidationPrefix string `bson:"generated_task_validation_prefix,omitempty" json:"generated_task_validation_prefix,omitempty" yaml:"generated_task_validation_prefix,omitempty"`
	// TrackGeneratedTaskTagValidation enables tracking generated tasks that
	// don't have the GeneratedTaskValidationPrefix.
	TrackGeneratedTaskTagValidation *bool `bson:"track_generated_task_tag_validation,omitempty" json:"track_generated_task_tag_validation,omitempty" yaml:"track_generated_task_tag_validation,omitempty"`
	// BlockTaskGenerationOnTagValidation enables failing generate.tasks if any
	// task it generates doesn't have GeneratedTaskValidationPrefix.
	BlockTaskGenerationOnTagValidation *bool `bson:"block_task_generation_on_tag_validation,omitempty" json:"block_task_generation_on_tag_validation,omitempty" yaml:"block_task_generation_on_tag_validation,omitempty"`
}

var (
	// bson fields for the ProjectRef struct
	ProjectRefIdKey                                 = bsonutil.MustHaveTag(ProjectRef{}, "Id")
	ProjectRefOwnerKey                              = bsonutil.MustHaveTag(ProjectRef{}, "Owner")
	ProjectRefRepoKey                               = bsonutil.MustHaveTag(ProjectRef{}, "Repo")
	ProjectRefBranchKey                             = bsonutil.MustHaveTag(ProjectRef{}, "Branch")
	ProjectRefEnabledKey                            = bsonutil.MustHaveTag(ProjectRef{}, "Enabled")
	ProjectRefRestrictedKey                         = bsonutil.MustHaveTag(ProjectRef{}, "Restricted")
	ProjectRefBatchTimeKey                          = bsonutil.MustHaveTag(ProjectRef{}, "BatchTime")
	ProjectRefIdentifierKey                         = bsonutil.MustHaveTag(ProjectRef{}, "Identifier")
	ProjectRefRepoRefIdKey                          = bsonutil.MustHaveTag(ProjectRef{}, "RepoRefId")
	ProjectRefDisplayNameKey                        = bsonutil.MustHaveTag(ProjectRef{}, "DisplayName")
	ProjectRefDeactivatePreviousKey                 = bsonutil.MustHaveTag(ProjectRef{}, "DeactivatePrevious")
	ProjectRefRemotePathKey                         = bsonutil.MustHaveTag(ProjectRef{}, "RemotePath")
	ProjectRefHiddenKey                             = bsonutil.MustHaveTag(ProjectRef{}, "Hidden")
	ProjectRefRepotrackerErrorKey                   = bsonutil.MustHaveTag(ProjectRef{}, "RepotrackerError")
	ProjectRefDisabledStatsCacheKey                 = bsonutil.MustHaveTag(ProjectRef{}, "DisabledStatsCache")
	ProjectRefAdminsKey                             = bsonutil.MustHaveTag(ProjectRef{}, "Admins")
	ProjectRefGitTagAuthorizedUsersKey              = bsonutil.MustHaveTag(ProjectRef{}, "GitTagAuthorizedUsers")
	ProjectRefGitTagAuthorizedTeamsKey              = bsonutil.MustHaveTag(ProjectRef{}, "GitTagAuthorizedTeams")
	projectRefPRTestingEnabledKey                   = bsonutil.MustHaveTag(ProjectRef{}, "PRTestingEnabled")
	projectRefManualPRTestingEnabledKey             = bsonutil.MustHaveTag(ProjectRef{}, "ManualPRTestingEnabled")
	projectRefGithubChecksEnabledKey                = bsonutil.MustHaveTag(ProjectRef{}, "GithubChecksEnabled")
	projectRefGitTagVersionsEnabledKey              = bsonutil.MustHaveTag(ProjectRef{}, "GitTagVersionsEnabled")
	projectRefRepotrackerDisabledKey                = bsonutil.MustHaveTag(ProjectRef{}, "RepotrackerDisabled")
	projectRefCommitQueueKey                        = bsonutil.MustHaveTag(ProjectRef{}, "CommitQueue")
	projectRefPatchingDisabledKey                   = bsonutil.MustHaveTag(ProjectRef{}, "PatchingDisabled")
	projectRefDispatchingDisabledKey                = bsonutil.MustHaveTag(ProjectRef{}, "DispatchingDisabled")
	projectRefWaterfallDisabledKey                  = bsonutil.MustHaveTag(ProjectRef{}, "WaterfallDisabled")
	projectRefStepbackDisabledKey                   = bsonutil.MustHaveTag(ProjectRef{}, "StepbackDisabled")
	projectRefStepbackBisectKey                     = bsonutil.MustHaveTag(ProjectRef{}, "StepbackBisect")
	projectRefStepbackPushTriggersKey               = bsonutil.MustHaveTag(ProjectRef{}, "StepbackPushTriggers")
	projectRefVersionControlEnabledKey              = bsonutil.MustHaveTag(ProjectRef{}, "VersionControlEnabled")
	projectRefNotifyOnFailureKey                    = bsonutil.MustHaveTag(ProjectRef{}, "NotifyOnBuildFailure")
	projectRefSpawnHostScriptPathKey                = bsonutil.MustHaveTag(ProjectRef{}, "SpawnHostScriptPath")
	projectRefDebugSpawnHostsDisabledKey            = bsonutil.MustHaveTag(ProjectRef{}, "DebugSpawnHostsDisabled")
	projectRefTriggersKey                           = bsonutil.MustHaveTag(ProjectRef{}, "Triggers")
	projectRefPatchTriggerAliasesKey                = bsonutil.MustHaveTag(ProjectRef{}, "PatchTriggerAliases")
	projectRefGithubPRTriggerAliasesKey             = bsonutil.MustHaveTag(ProjectRef{}, "GithubPRTriggerAliases")
	projectRefGithubMQTriggerAliasesKey             = bsonutil.MustHaveTag(ProjectRef{}, "GithubMQTriggerAliases")
	projectRefPeriodicBuildsKey                     = bsonutil.MustHaveTag(ProjectRef{}, "PeriodicBuilds")
	projectRefOldestAllowedMergeBaseKey             = bsonutil.MustHaveTag(ProjectRef{}, "OldestAllowedMergeBase")
	projectRefRunEveryMainlineCommitKey             = bsonutil.MustHaveTag(ProjectRef{}, "RunEveryMainlineCommit")
	projectRefWorkstationConfigKey                  = bsonutil.MustHaveTag(ProjectRef{}, "WorkstationConfig")
	projectRefTaskAnnotationSettingsKey             = bsonutil.MustHaveTag(ProjectRef{}, "TaskAnnotationSettings")
	projectRefBuildBaronSettingsKey                 = bsonutil.MustHaveTag(ProjectRef{}, "BuildBaronSettings")
	projectRefPerfEnabledKey                        = bsonutil.MustHaveTag(ProjectRef{}, "PerfEnabled")
	projectRefExternalLinksKey                      = bsonutil.MustHaveTag(ProjectRef{}, "ExternalLinks")
	projectRefBannerKey                             = bsonutil.MustHaveTag(ProjectRef{}, "Banner")
	projectRefParsleyFiltersKey                     = bsonutil.MustHaveTag(ProjectRef{}, "ParsleyFilters")
	projectRefProjectHealthViewKey                  = bsonutil.MustHaveTag(ProjectRef{}, "ProjectHealthView")
	projectRefGitHubDynamicTokenPermissionGroupsKey = bsonutil.MustHaveTag(ProjectRef{}, "GitHubDynamicTokenPermissionGroups")
	projectRefGithubPermissionGroupByRequesterKey   = bsonutil.MustHaveTag(ProjectRef{}, "GitHubPermissionGroupByRequester")
	projectRefLastAutoRestartedTaskAtKey            = bsonutil.MustHaveTag(ProjectRef{}, "LastAutoRestartedTaskAt")
	projectRefNumAutoRestartedTasksKey              = bsonutil.MustHaveTag(ProjectRef{}, "NumAutoRestartedTasks")
	projectRefTestSelectionKey                      = bsonutil.MustHaveTag(ProjectRef{}, "TestSelection")
	projectRefTaskOwnershipKey                      = bsonutil.MustHaveTag(ProjectRef{}, "TaskOwnership")

	commitQueueEnabledKey       = bsonutil.MustHaveTag(CommitQueueParams{}, "Enabled")
	triggerDefinitionProjectKey = bsonutil.MustHaveTag(TriggerDefinition{}, "Project")
)

func (p *ProjectRef) IsRestricted() bool {
	return utility.FromBoolPtr(p.Restricted)
}

func (p *ProjectRef) IsPatchingDisabled() bool {
	return utility.FromBoolPtr(p.PatchingDisabled)
}

func (p *ProjectRef) IsRepotrackerDisabled() bool {
	return utility.FromBoolPtr(p.RepotrackerDisabled)
}

func (p *ProjectRef) IsDispatchingDisabled() bool {
	return utility.FromBoolPtr(p.DispatchingDisabled)
}

func (p *ProjectRef) IsWaterfallEnabled() bool {
	return !utility.FromBoolPtr(p.WaterfallDisabled)
}

func (p *ProjectRef) IsPRTestingEnabled() bool {
	return p.IsAutoPRTestingEnabled() || p.IsManualPRTestingEnabled()
}

func (p *ProjectRef) IsStepbackDisabled() bool {
	return utility.FromBoolPtr(p.StepbackDisabled)
}

func (p *ProjectRef) IsStepbackBisect() bool {
	return utility.FromBoolPtr(p.StepbackBisect)
}

func (p *ProjectRef) IsAutoPRTestingEnabled() bool {
	return utility.FromBoolPtr(p.PRTestingEnabled)
}

func (p *ProjectRef) IsManualPRTestingEnabled() bool {
	return utility.FromBoolPtr(p.ManualPRTestingEnabled)
}

func (p *ProjectRef) IsPRTestingEnabledByCaller(caller string) bool {
	switch caller {
	case patch.ManualCaller:
		return p.IsManualPRTestingEnabled()
	case patch.AutomatedCaller:
		return p.IsAutoPRTestingEnabled()
	default:
		return p.IsPRTestingEnabled()
	}
}

func (p *ProjectRef) IsGithubChecksEnabled() bool {
	return utility.FromBoolPtr(p.GithubChecksEnabled)
}

func (p *ProjectRef) ShouldDeactivatePrevious() bool {
	return utility.FromBoolPtr(p.DeactivatePrevious)
}

// IsDeactivatePreviousDisabled returns true if this was purposefully disabled.
func (p *ProjectRef) IsDeactivatePreviousDisabled() bool {
	return !utility.FromBoolTPtr(p.DeactivatePrevious)
}

func (p *ProjectRef) ShouldNotifyOnBuildFailure() bool {
	return utility.FromBoolPtr(p.NotifyOnBuildFailure)
}

func (p *ProjectRef) IsGitTagVersionsEnabled() bool {
	return utility.FromBoolPtr(p.GitTagVersionsEnabled)
}

func (p *ProjectRef) IsStatsCacheDisabled() bool {
	return utility.FromBoolPtr(p.DisabledStatsCache)
}

func (p *ProjectRef) IsDebugSpawnHostsEnabled() bool {
	return !utility.FromBoolTPtr(p.DebugSpawnHostsDisabled)
}

func (p *ProjectRef) IsHidden() bool {
	return utility.FromBoolPtr(p.Hidden)
}

// IsTrunkMergeQueuePR returns whether the PR was opened by the Trunk merge
// queue and the project has Trunk turned on. Hidden projects, which test PRs
// on untracked branches, never do.
func (p *ProjectRef) IsTrunkMergeQueuePR(author, headBranch string) bool {
	return utility.FromBoolPtr(p.CommitQueue.TrunkEnabled) && !p.IsHidden() &&
		author == thirdparty.TrunkGitHubAppLogin && strings.HasPrefix(headBranch, thirdparty.TrunkMergeQueueTestBranchPrefix)
}

func (p *ProjectRef) UseRepoSettings() bool {
	return p.RepoRefId != ""
}

func (p *ProjectRef) IsVersionControlEnabled() bool {
	return utility.FromBoolPtr(p.VersionControlEnabled)
}

func (p *ProjectRef) IsPerfEnabled() bool {
	return utility.FromBoolPtr(p.PerfEnabled)
}

func (p *CommitQueueParams) IsEnabled() bool {
	return utility.FromBoolPtr(p.Enabled)
}

func (c *WorkstationConfig) ShouldGitClone() bool {
	return utility.FromBoolPtr(c.GitClone)
}

func (p *ProjectRef) AliasesNeeded() bool {
	return p.IsGithubChecksEnabled() || p.IsGitTagVersionsEnabled() || p.IsGithubChecksEnabled() || p.IsPRTestingEnabled()
}

func (p *ProjectRef) IsTestSelectionAllowed() bool {
	return utility.FromBoolPtr(p.TestSelection.Allowed)
}

func (p *ProjectRef) IsTestSelectionDefaultEnabled() bool {
	return utility.FromBoolPtr(p.TestSelection.DefaultEnabled)
}

func (p *ProjectRef) IsTestSelectionMainlineDefaultEnabled() bool {
	return utility.FromBoolPtr(p.TestSelection.MainlineDefaultEnabled)
}

func (p *ProjectRef) IsTestSelectionQuarantineJiraTicketsRequired() bool {
	return utility.FromBoolPtr(p.TestSelection.QuarantineJiraTicketsRequired)
}

// IsTestSelectionFilteringEnabled returns whether test selection may filter
// tests for a task. Patch requesters may use test selection whenever the task
// is enabled. Mainline commits additionally require the mainline project
// setting. Other non-patch requesters are not supported.
func (p *ProjectRef) IsTestSelectionFilteringEnabled(requester string, taskEnabled bool) bool {
	if !p.IsTestSelectionAllowed() || !taskEnabled {
		return false
	}
	if evergreen.IsPatchRequester(requester) {
		return true
	}
	return requester == evergreen.RepotrackerVersionRequester &&
		p.IsTestSelectionDefaultEnabled() &&
		p.IsTestSelectionMainlineDefaultEnabled()
}

const (
	ProjectRefCollection     = "project_ref"
	ProjectTriggerLevelTask  = "task"
	ProjectTriggerLevelBuild = "build"
	intervalPrefix           = "@every"
	maxBatchTime             = 153722867 // math.MaxInt64 / 60 / 1_000_000_000
)

type ProjectPageSection string

// These values must remain consistent with the GraphQL enum ProjectSettingsSection.
const (
	ProjectPageGeneralSection                 = "GENERAL"
	ProjectPageAccessSection                  = "ACCESS"
	ProjectPageVariablesSection               = "VARIABLES"
	ProjectPageNotificationsSection           = "NOTIFICATIONS"
	ProjectPagePatchAliasSection              = "PATCH_ALIASES"
	ProjectPageWorkstationsSection            = "WORKSTATION"
	ProjectPageTriggersSection                = "TRIGGERS"
	ProjectPagePeriodicBuildsSection          = "PERIODIC_BUILDS"
	ProjectPagePluginSection                  = "PLUGINS"
	ProjectPageViewsAndFiltersSection         = "VIEWS_AND_FILTERS"
	ProjectPageTestSelectionSection           = "TEST_SELECTION"
	ProjectPageTaskOwnershipAndFoliageSection = "TASK_OWNERSHIP_AND_FOLIAGE"
	ProjectPageGithubAppSettingsSection       = "GITHUB_APP_SETTINGS"
	ProjectPageGithubPermissionsSection       = "GITHUB_PERMISSIONS"
	ProjectPagePullRequestsSection            = "PULL_REQUESTS"
	ProjectPageGitTagsSection                 = "GIT_TAGS"
	ProjectPageMergeQueueSection              = "MERGE_QUEUE"
	ProjectPageCommitChecksSection            = "COMMIT_CHECKS"
)

const (
	tasksByProjectQueryMaxTime = 90 * time.Second
)

var adminPermissions = gimlet.Permissions{
	evergreen.PermissionProjectSettings: evergreen.ProjectSettingsEdit.Value,
	evergreen.PermissionTasks:           evergreen.TasksAdmin.Value,
	evergreen.PermissionPatches:         evergreen.PatchSubmit.Value,
	evergreen.PermissionLogs:            evergreen.LogsView.Value,
}

func (projectRef *ProjectRef) Insert(ctx context.Context) error {
	return db.Insert(ctx, ProjectRefCollection, projectRef)
}

func (p *ProjectRef) Add(ctx context.Context, creator *user.DBUser) error {
	if p.Id == "" {
		p.Id = mgobson.NewObjectId().Hex()
	}
	// Default to adding the creator as the admin; the permissions themselves will be handled in the add function.
	if creator != nil {
		p.Admins = utility.UniqueStrings(append(p.Admins, creator.Id))
	}
	// Ensure that any new project is originally explicitly disabled and set to private.
	p.Enabled = false

	// Authorize the repo attachment before writing anything
	var repoRef *RepoRef
	if p.UseRepoSettings() {
		var err error
		if repoRef, err = p.FindRepoRefForAttachment(ctx, creator); err != nil {
			return err
		}
	}

	// if a hidden project exists for this configuration, use that ID
	if p.Owner != "" && p.Repo != "" && p.Branch != "" {
		hidden, err := FindHiddenProjectRefByOwnerRepoAndBranch(ctx, p.Owner, p.Repo, p.Branch)
		if err != nil {
			return errors.Wrap(err, "finding hidden project")
		}
		if hidden != nil {
			p.Id = hidden.Id
			err := p.Replace(ctx)
			if err != nil {
				return errors.Wrapf(err, "upserting project ref '%s'", hidden.Id)
			}
			if err := hidden.RemoveFromRepoScope(ctx); err != nil {
				return errors.Wrap(err, "removing hidden project from repo scopes")
			}
			if p.UseRepoSettings() {
				if err := p.addToRepoScope(ctx, repoRef, creator); err != nil {
					return errors.Wrap(err, "adding replacement project to repo scopes")
				}
			}
			restricted, err := p.resolveRestricted(ctx)
			if err != nil {
				return errors.Wrap(err, "resolving replacement project access restrictions")
			}
			if restricted {
				err = p.MakeRestricted(ctx)
			} else {
				err = p.MakeUnrestricted(ctx)
			}
			if err != nil {
				return errors.Wrap(err, "updating replacement project access scopes")
			}
			_, err = p.UpdateAdminRoles(ctx, p.Admins, nil)
			return err
		}
	}

	err := db.Insert(ctx, ProjectRefCollection, p)
	if err != nil {
		return errors.Wrap(err, "inserting project ref")
	}

	newProjectVars := ProjectVars{
		Id: p.Id,
	}
	if err = newProjectVars.Insert(ctx); err != nil {
		return errors.Wrapf(err, "adding project variables for project '%s'", p.Id)
	}
	return p.addPermissions(ctx, creator)
}

func (p *ProjectRef) GetPatchTriggerAlias(aliasName string) (patch.PatchTriggerDefinition, bool) {
	for _, alias := range p.PatchTriggerAliases {
		if alias.Alias == aliasName {
			return alias, true
		}
	}

	return patch.PatchTriggerDefinition{}, false
}

// GithubPRTriggerAliasesForLabels returns the GitHub PR trigger aliases that
// apply to a PR with the given labels. Undefined aliases are kept so that
// callers report them as errors.
func (p *ProjectRef) GithubPRTriggerAliasesForLabels(prLabels []string) []string {
	var aliases []string
	for _, aliasName := range p.GithubPRTriggerAliases {
		def, found := p.GetPatchTriggerAlias(aliasName)
		if found && !requiredLabelsSatisfied(def.RequiredLabels, prLabels) {
			continue
		}
		aliases = append(aliases, aliasName)
	}
	return aliases
}

// LabelGatedGithubPRTriggerAliases returns the GitHub PR trigger aliases that
// have required labels and match the given PR labels.
func (p *ProjectRef) LabelGatedGithubPRTriggerAliases(prLabels []string) []patch.PatchTriggerDefinition {
	var defs []patch.PatchTriggerDefinition
	for _, aliasName := range p.GithubPRTriggerAliases {
		def, found := p.GetPatchTriggerAlias(aliasName)
		if !found || len(def.RequiredLabels) == 0 || !requiredLabelsSatisfied(def.RequiredLabels, prLabels) {
			continue
		}
		defs = append(defs, def)
	}
	return defs
}

// MergeWithProjectConfig looks up the project config with the given project ref id and modifies
// the project ref scanning for any properties that can be set on both project ref and project parser.
// Any values that are set at the project config level will be set on the project ref IF they are not set on
// the project ref. If the version isn't specified, we get the latest config.
func (p *ProjectRef) MergeWithProjectConfig(ctx context.Context, version string) (err error) {
	projectConfig, err := FindProjectConfigForProjectOrVersion(ctx, p.Id, version)
	if err != nil {
		return err
	}
	if projectConfig != nil {
		defer func() {
			err = recovery.HandlePanicWithError(recover(), err, "project ref and project config structures do not match")
		}()
		pRefToMerge := ProjectRef{
			GithubPRTriggerAliases: projectConfig.GithubPRTriggerAliases,
			GithubMQTriggerAliases: projectConfig.GithubMQTriggerAliases,
		}
		reflectedRef := reflect.ValueOf(p).Elem()
		reflectedConfig := reflect.ValueOf(pRefToMerge)
		util.RecursivelySetUndefinedFields(ctx, reflectedRef, reflectedConfig)
	}
	return err
}

// MergeWithVersionControlledConfig merges the project config into the project ref if version control is
// enabled for the project.
func (p *ProjectRef) MergeWithVersionControlledConfig(ctx context.Context, version string) error {
	if !p.IsVersionControlEnabled() {
		return nil
	}
	return errors.Wrapf(p.MergeWithProjectConfig(ctx, version), "merging project config with project ref '%s'", p.Identifier)
}

// SetGitHubAppCredentials updates or creates an entry in
// GithubAppAuth for the project ref. If the provided values
// are empty, the entry is deleted.
func (p *ProjectRef) SetGithubAppCredentials(ctx context.Context, appID int64, privateKey []byte) error {
	if appID == 0 && len(privateKey) == 0 {
		ghApp, err := githubapp.FindOneGitHubAppAuth(ctx, p.Id)
		if err != nil {
			return errors.Wrap(err, "finding GitHub app auth")
		}
		if ghApp != nil {
			return githubapp.RemoveGitHubAppAuth(ctx, ghApp)
		}
		// If there's no github app to delete, we don't need to do anything.
		return nil
	}

	if appID == 0 || len(privateKey) == 0 {
		return errors.New("both app ID and private key must be provided")
	}
	auth := githubapp.GithubAppAuth{
		Id:         p.Id,
		AppID:      appID,
		PrivateKey: privateKey,
	}
	return githubapp.UpsertGitHubAppAuth(ctx, &auth)
}

// DefaultGithubAppCredentialsToRepo defaults the app credentials to the repo by
// removing the GithubAppAuth entry for the project.
func DefaultGithubAppCredentialsToRepo(ctx context.Context, projectId string) error {
	p, err := FindBranchProjectRef(ctx, projectId)
	if err != nil {
		return errors.Wrap(err, "finding project ref")
	}

	ghApp, err := githubapp.FindOneGitHubAppAuth(ctx, p.Id)
	if err != nil {
		return errors.Wrap(err, "finding GitHub app auth")
	}
	if ghApp != nil {
		return githubapp.RemoveGitHubAppAuth(ctx, ghApp)
	}
	return nil
}

// AddToRepoScope validates that the branch can be attached to the matching repo,
// adds the branch to the unrestricted branches under repo scope, and
// adds repo view permission for branch admins, and adds branch edit access for repo admins.
func (p *ProjectRef) AddToRepoScope(ctx context.Context, u *user.DBUser) error {
	repoRef, err := p.FindRepoRefForAttachment(ctx, u)
	if err != nil {
		return err
	}
	return p.addToRepoScope(ctx, repoRef, u)
}

// FindRepoRefForAttachment returns the repo ref for the project's current
// Owner and Repo after verifying the user is authorized to attach to it. A
// nil repo ref with no error means no repo ref exists yet and the user is
// authorized to create one. Callers that detach the project from its current
// repo before reattaching must run this first so a rejected attach leaves
// scope membership untouched.
func (p *ProjectRef) FindRepoRefForAttachment(ctx context.Context, u *user.DBUser) (*RepoRef, error) {
	repoRef, err := FindRepoRefByOwnerAndRepo(ctx, p.Owner, p.Repo)
	if err != nil {
		return nil, errors.Wrapf(err, "finding repo ref '%s'", p.RepoRefId)
	}
	if u != nil {
		if repoRef == nil {
			if err := p.checkCanCreateNewRepoRef(ctx, u); err != nil {
				return nil, err
			}
		} else if err := p.checkRepoRefAdmin(ctx, u, repoRef); err != nil {
			return nil, err
		}
	}
	return repoRef, nil
}

// addToRepoScope updates repo scopes. New attachments must be authorized by the caller.
func (p *ProjectRef) addToRepoScope(ctx context.Context, repoRef *RepoRef, u *user.DBUser) error {
	rm := evergreen.GetEnvironment().RoleManager()
	if repoRef == nil {
		var err error
		repoRef, err = p.createNewRepoRef(ctx, u)
		if err != nil {
			return errors.Wrapf(err, "creating new repo ref")
		}
	} else {
		// Ensure project vars exist for the existing repo ref, since
		// older repo refs may have been created without them.
		vars, err := FindOneProjectVars(ctx, repoRef.Id)
		if err != nil {
			return errors.Wrapf(err, "finding project vars for repo '%s'", repoRef.Id)
		}
		if vars == nil {
			allEnabledProjects, err := FindMergedEnabledProjectRefsByOwnerAndRepo(ctx, p.Owner, p.Repo)
			if err != nil {
				return errors.Wrap(err, "finding all enabled projects")
			}
			if err = createProjectVarsFromProjects(ctx, repoRef.Id, allEnabledProjects); err != nil {
				return errors.Wrapf(err, "creating project vars for repo '%s'", repoRef.Id)
			}
		}
	}
	if p.RepoRefId == "" {
		p.RepoRefId = repoRef.Id
	}

	// Add the project to the repo admin scope.
	if err := rm.AddResourceToScope(ctx, GetRepoAdminScope(p.RepoRefId), p.Id); err != nil {
		return errors.Wrapf(err, "adding resource to repo '%s' admin scope", p.RepoRefId)
	}
	// If the branch is unrestricted, add it to this scope so users who requested all-repo permissions have access.
	if !p.isRestrictedWithRepo(repoRef) {
		if err := rm.AddResourceToScope(ctx, GetUnrestrictedBranchProjectsScope(p.RepoRefId), p.Id); err != nil {
			return errors.Wrap(err, "adding resource to unrestricted branches scope")
		}
	}
	return nil
}

// DetachFromRepo removes the branch from the relevant repo scopes, and updates the project to not point to the repo.
// Any values that previously defaulted to repo will have the repo value explicitly set.
func (p *ProjectRef) DetachFromRepo(ctx context.Context, u *user.DBUser) error {
	before, err := GetProjectSettingsById(ctx, p.Id, false)
	if err != nil {
		return errors.Wrap(err, "getting before project settings event")
	}

	// remove from relevant repo scopes
	if err = p.RemoveFromRepoScope(ctx); err != nil {
		return err
	}

	mergedProject, err := FindMergedProjectRef(ctx, p.Id, "", false)
	if err != nil {
		return errors.Wrap(err, "finding merged project ref")
	}
	if mergedProject == nil {
		return errors.Errorf("project ref '%s' doesn't exist", p.Id)
	}

	// Save repo variables that don't exist in the repo as the project variables.
	// Wait to save merged project until we've gotten the variables.
	mergedVars, err := FindMergedProjectVars(ctx, before.ProjectRef.Id)
	if err != nil {
		return errors.Wrap(err, "finding merged project vars")
	}

	mergedProject.RepoRefId = ""
	if err := mergedProject.Replace(ctx); err != nil {
		return errors.Wrap(err, "detaching project from repo")
	}

	// catch any resulting errors so that we log before returning
	catcher := grip.NewBasicCatcher()
	if mergedVars != nil {
		_, err = mergedVars.Upsert(ctx)
		catcher.Wrap(err, "saving merged vars")
	}

	if len(before.Subscriptions) == 0 {
		// Save repo subscriptions as project subscriptions if none exist
		subs, err := event.FindSubscriptionsByOwner(ctx, before.ProjectRef.RepoRefId, event.OwnerTypeProject)
		catcher.Wrap(err, "finding repo subscriptions")

		for _, s := range subs {
			s.ID = ""
			s.Owner = p.Id
			catcher.Add(s.Upsert(ctx))
		}
	}

	// Handle each category of aliases as its own case
	repoAliases, err := FindAliasesForRepo(ctx, before.ProjectRef.RepoRefId)
	catcher.Wrap(err, "finding repo aliases")

	hasInternalAliases := map[string]bool{}
	hasPatchAlias := false
	for _, a := range before.Aliases {
		if slices.Contains(evergreen.InternalAliases, a.Alias) {
			hasInternalAliases[a.Alias] = true
		} else { // if it's not an internal alias, it's a patch alias. Only add repo patch aliases if no patch aliases exist for the project.
			hasPatchAlias = true
		}
	}
	repoAliasesToCopy := []ProjectAlias{}
	for _, internalAlias := range evergreen.InternalAliases {
		// if the branch doesn't have the internal alias set, add any that exist for the repo
		if !hasInternalAliases[internalAlias] {
			for _, repoAlias := range repoAliases {
				if repoAlias.Alias == internalAlias {
					repoAliasesToCopy = append(repoAliasesToCopy, repoAlias)
				}
			}
		}
	}
	if !hasPatchAlias {
		// if the branch doesn't have patch aliases set, add any non-internal aliases that exist for the repo
		for _, repoAlias := range repoAliases {
			if !slices.Contains(evergreen.InternalAliases, repoAlias.Alias) {
				repoAliasesToCopy = append(repoAliasesToCopy, repoAlias)
			}
		}
	}
	catcher.Add(UpsertAliasesForProject(ctx, repoAliasesToCopy, p.Id))

	catcher.Add(GetAndLogProjectRepoAttachment(ctx, p.Id, u.Id, event.EventTypeProjectDetachedFromRepo, false, before))
	return catcher.Resolve()
}

// ErrRepoRefUnauthorized indicates that the user is not an admin of the repo ref they're
// trying to attach a project to.
var ErrRepoRefUnauthorized = errors.New("user is not an admin of the repo")

// checkRepoRefAdmin verifies that the user is allowed to attach the project to the given repo ref.
func (p *ProjectRef) checkRepoRefAdmin(ctx context.Context, u *user.DBUser, repoRef *RepoRef) error {
	if repoRef == nil {
		return nil
	}
	isRepoAdmin := u.HasPermission(ctx, gimlet.PermissionOpts{
		Resource:      repoRef.Id,
		ResourceType:  evergreen.ProjectResourceType,
		Permission:    evergreen.PermissionProjectSettings,
		RequiredLevel: evergreen.ProjectSettingsEdit.Value,
	})
	if !isRepoAdmin {
		return errors.Wrapf(ErrRepoRefUnauthorized, "user '%s' cannot attach project '%s' to repo '%s' ('%s/%s')", u.Id, p.Id, repoRef.Id, p.Owner, p.Repo)
	}
	return nil
}

// checkCanCreateNewRepoRef verifies that the user is allowed to create a new repo
// ref for the project's owner/repo.
func (p *ProjectRef) checkCanCreateNewRepoRef(ctx context.Context, u *user.DBUser) error {
	allowedOrgs := evergreen.GetEnvironment().Settings().GithubOrgs
	if err := p.ValidateOwnerAndRepo(allowedOrgs); err != nil {
		return errors.Wrap(err, "validating owner and repo")
	}
	allEnabledProjects, err := FindMergedEnabledProjectRefsByOwnerAndRepo(ctx, p.Owner, p.Repo)
	if err != nil {
		return errors.Wrap(err, "finding all enabled projects")
	}
	if len(allEnabledProjects) == 0 {
		return nil
	}
	for _, project := range allEnabledProjects {
		if u.HasPermission(ctx, gimlet.PermissionOpts{
			Resource:      project.Id,
			ResourceType:  evergreen.ProjectResourceType,
			Permission:    evergreen.PermissionProjectSettings,
			RequiredLevel: evergreen.ProjectSettingsEdit.Value,
		}) {
			return nil
		}
	}
	return errors.Wrapf(ErrRepoRefUnauthorized, "user '%s' cannot create a repo ref for '%s/%s' because they do not have project settings edit permission on any of its existing enabled projects", u.Id, p.Owner, p.Repo)
}

// AttachToRepo adds the branch to the relevant repo scopes, and updates the project to point to the repo.
// Any values that previously were unset will now use the repo value, unless this would introduce
// a GitHub project conflict. If no repo ref currently exists, the user attaching it will be added as the repo ref admin.
func (p *ProjectRef) AttachToRepo(ctx context.Context, u *user.DBUser) error {
	// AddToRepoScope below authorizes the attach and creates the repo ref if needed.
	// Before allowing a project to attach to a repo, verify that this is a valid GitHub organization.
	config, err := evergreen.GetConfig(ctx)
	if err != nil {
		return errors.Wrap(err, "getting config")
	}
	if err := p.ValidateOwnerAndRepo(config.GithubOrgs); err != nil {
		return errors.Wrap(err, "validating new owner/repo")
	}
	before, err := GetProjectSettingsById(ctx, p.Id, false)
	if err != nil {
		return errors.Wrap(err, "getting before project settings event")
	}
	if err := p.AddToRepoScope(ctx, u); err != nil {
		return err
	}
	update := bson.M{
		ProjectRefRepoRefIdKey: p.RepoRefId, // This is set locally in AddToRepoScope
	}
	update = p.addGithubConflictsToUpdate(ctx, update)
	err = db.UpdateId(ctx, ProjectRefCollection, p.Id, bson.M{
		"$set": update,
	})
	if err != nil {
		return errors.Wrap(err, "attaching repo to scope")
	}

	return GetAndLogProjectRepoAttachment(ctx, p.Id, u.Id, event.EventTypeProjectAttachedToRepo, false, before)
}

// AttachToNewRepo modifies the project's owner/repo, updates the old and new repo scopes (if relevant), and
// updates the project to point to the new repo. Any Github project conflicts are disabled.
// If no repo ref currently exists for the new repo, the user attaching it will be added as the repo ref admin.
func (p *ProjectRef) AttachToNewRepo(ctx context.Context, u *user.DBUser) error {
	// Moving to a repo that already has a repo ref requires the same authorization as
	// AttachToRepo. This must run before detaching from the old repo scope below.
	if p.UseRepoSettings() {
		repoRef, err := FindRepoRefByOwnerAndRepo(ctx, p.Owner, p.Repo)
		if err != nil {
			return errors.Wrapf(err, "finding repo ref for '%s/%s'", p.Owner, p.Repo)
		}
		if err := p.checkRepoRefAdmin(ctx, u, repoRef); err != nil {
			return err
		}
	}

	before, err := GetProjectSettingsById(ctx, p.Id, false)
	if err != nil {
		return errors.Wrap(err, "getting before project settings event")
	}

	allowedOrgs := evergreen.GetEnvironment().Settings().GithubOrgs
	if err := p.ValidateOwnerAndRepo(allowedOrgs); err != nil {
		return errors.Wrap(err, "validating new owner/repo")
	}

	if p.UseRepoSettings() {
		if err := p.RemoveFromRepoScope(ctx); err != nil {
			return errors.Wrap(err, "removing project from old repo scope")
		}
		if err := p.AddToRepoScope(ctx, u); err != nil {
			return errors.Wrap(err, "adding project to new repo scope")
		}
	}

	update := bson.M{
		ProjectRefOwnerKey:     p.Owner,
		ProjectRefRepoKey:      p.Repo,
		ProjectRefRepoRefIdKey: p.RepoRefId,
	}
	update = p.addGithubConflictsToUpdate(ctx, update)

	err = db.UpdateId(ctx, ProjectRefCollection, p.Id, bson.M{
		"$set": update,
	})
	if err != nil {
		return errors.Wrap(err, "updating owner/repo in the DB")
	}

	return GetAndLogProjectRepoAttachment(ctx, p.Id, u.Id, event.EventTypeProjectAttachedToRepo, false, before)
}

// addGithubConflictsToUpdate turns off any settings that may introduce conflicts by
// adding fields to the given update and returning them.
func (p *ProjectRef) addGithubConflictsToUpdate(ctx context.Context, update bson.M) bson.M {
	// If the project ref doesn't default to repo, will just return the original project.
	mergedProject, err := GetProjectRefMergedWithRepo(ctx, *p)
	if err != nil {
		grip.Debug(ctx, message.WrapError(err, message.Fields{
			"message":            "unable to merge project with attached repo",
			"project_id":         p.Id,
			"project_identifier": p.Identifier,
			"repo_id":            p.RepoRefId,
		}))
		return update
	}
	if mergedProject.Enabled {
		conflicts, err := mergedProject.GetGithubProjectConflicts(ctx)
		if err != nil {
			grip.Debug(ctx, message.WrapError(err, message.Fields{
				"message":            "unable to get github project conflicts",
				"project_id":         p.Id,
				"project_identifier": p.Identifier,
				"repo_id":            mergedProject.RepoRefId,
			}))
			return update
		}
		if len(conflicts.CommitQueueIdentifiers) > 0 {
			update[bsonutil.GetDottedKeyName(projectRefCommitQueueKey, commitQueueEnabledKey)] = false
		}
		if len(conflicts.CommitCheckIdentifiers) > 0 {
			update[projectRefGithubChecksEnabledKey] = false
		}
		if len(conflicts.PRTestingIdentifiers) > 0 {
			update[projectRefPRTestingEnabledKey] = false
		}
	}
	return update
}

// RemoveFromRepoScope removes the branch from the unrestricted branches under repo scope and removes branch edit access for repo admins.
func (p *ProjectRef) RemoveFromRepoScope(ctx context.Context) error {
	if p.RepoRefId == "" {
		return nil
	}
	rm := evergreen.GetEnvironment().RoleManager()
	if err := rm.RemoveResourceFromScope(ctx, GetUnrestrictedBranchProjectsScope(p.RepoRefId), p.Id); err != nil {
		return errors.Wrap(err, "removing resource from unrestricted branches scope")
	}
	if err := rm.RemoveResourceFromScope(ctx, GetRepoAdminScope(p.RepoRefId), p.Id); err != nil {
		return errors.Wrapf(err, "removing admin scope from repo '%s'", p.Repo)
	}
	p.RepoRefId = ""
	return nil
}

// addPermissions adds the project ref to the general scope (and repo scope if applicable) and
// gives the inputted creator admin permissions.
func (p *ProjectRef) addPermissions(ctx context.Context, creator *user.DBUser) error {
	rm := evergreen.GetEnvironment().RoleManager()
	restricted, err := p.resolveRestricted(ctx)
	if err != nil {
		return err
	}
	parentScope := evergreen.UnrestrictedProjectsScope
	if restricted {
		parentScope = evergreen.RestrictedProjectsScope
	}
	if err := rm.AddResourceToScope(ctx, parentScope, p.Id); err != nil {
		return errors.Wrapf(err, "adding project '%s' to the scope '%s'", p.Id, parentScope)
	}

	// add scope for the branch-level project configurations
	newScope := gimlet.Scope{
		ID:        fmt.Sprintf("project_%s", p.Id),
		Resources: []string{p.Id},
		Name:      p.Id,
		Type:      evergreen.ProjectResourceType,
	}
	if err := rm.AddScope(ctx, newScope); err != nil {
		return errors.Wrapf(err, "adding scope for project '%s'", p.Id)
	}
	newRole := gimlet.Role{
		ID:          GetProjectAdminRole(p.Id),
		Scope:       newScope.ID,
		Permissions: adminPermissions,
	}
	if creator != nil {
		newRole.Owners = []string{creator.Id}
	}
	if err := rm.UpdateRole(ctx, newRole); err != nil {
		return errors.Wrapf(err, "adding admin role for project '%s'", p.Id)
	}
	if creator != nil {
		if err := creator.AddRole(ctx, newRole.ID); err != nil {
			return errors.Wrapf(err, "adding role '%s' to user '%s'", newRole.ID, creator.Id)
		}
	}
	if p.UseRepoSettings() {
		if err := p.AddToRepoScope(ctx, creator); err != nil {
			return errors.Wrapf(err, "adding project to repo '%s'", p.RepoRefId)
		}
	}
	return nil
}

func findOneProjectRefQ(ctx context.Context, query db.Q) (*ProjectRef, error) {
	return findOneProjectRefQWith(ctx, query, db.FindOneQ)
}

// findOneProjectRefQSecondary is the SecondaryPreferred sibling of findOneProjectRefQ.
// Don't use right after a write; reads can lag the primary.
func findOneProjectRefQSecondary(ctx context.Context, query db.Q) (*ProjectRef, error) {
	return findOneProjectRefQWith(ctx, query, db.FindOneQSecondary)
}

// findOneProjectRefQWith finds one project ref using the given db finder (primary or secondary).
func findOneProjectRefQWith(ctx context.Context, query db.Q, findOne func(context.Context, string, db.Q, any) error) (*ProjectRef, error) {
	projectRef := &ProjectRef{}
	err := findOne(ctx, ProjectRefCollection, query, projectRef)
	if adb.ResultsNotFound(err) {
		return nil, nil
	}
	return projectRef, err
}

// FindBranchProjectRef gets a project ref given the project identifier.
// This returns only branch-level settings; to include repo settings, use FindMergedProjectRef.
func FindBranchProjectRef(ctx context.Context, identifier string) (*ProjectRef, error) {
	return findOneProjectRefQ(ctx, byId(identifier))
}

// FindBranchProjectRefSecondary is the SecondaryPreferred sibling of FindBranchProjectRef.
// Don't use right after a write; reads can lag the primary.
func FindBranchProjectRefSecondary(ctx context.Context, identifier string) (*ProjectRef, error) {
	return findOneProjectRefQSecondary(ctx, byId(identifier))
}

// FindMergedProjectRef also finds the repo ref settings and merges relevant fields.
// Relevant fields will also be merged from the parser project with a specified version.
// If no version is specified, the most recent valid parser project version will be used for merge.
func FindMergedProjectRef(ctx context.Context, identifier string, version string, includeProjectConfig bool) (*ProjectRef, error) {
	pRef, err := FindBranchProjectRef(ctx, identifier)
	if err != nil {
		return nil, errors.Wrapf(err, "finding project ref '%s'", identifier)
	}
	return mergeProjectRefAfterFetch(ctx, pRef, identifier, version, includeProjectConfig)
}

// FindMergedProjectRefSecondary is the SecondaryPreferred sibling of FindMergedProjectRef.
// Don't use right after a write; reads can lag the primary.
func FindMergedProjectRefSecondary(ctx context.Context, identifier string, version string, includeProjectConfig bool) (*ProjectRef, error) {
	pRef, err := FindBranchProjectRefSecondary(ctx, identifier)
	if err != nil {
		return nil, errors.Wrapf(err, "finding project ref '%s'", identifier)
	}
	return mergeProjectRefAfterFetch(ctx, pRef, identifier, version, includeProjectConfig)
}

// mergeProjectRefAfterFetch applies repo-ref and parser-project merges to a fetched project ref.
func mergeProjectRefAfterFetch(ctx context.Context, pRef *ProjectRef, identifier string, version string, includeProjectConfig bool) (*ProjectRef, error) {
	if pRef == nil {
		return nil, nil
	}
	if pRef.UseRepoSettings() {
		repoRef, err := FindOneRepoRef(ctx, pRef.RepoRefId)
		if err != nil {
			return nil, errors.Wrapf(err, "finding repo ref '%s' for project '%s'", pRef.RepoRefId, pRef.Identifier)
		}
		if repoRef == nil {
			return nil, errors.Errorf("repo ref '%s' does not exist for project '%s'", pRef.RepoRefId, pRef.Identifier)
		}
		mergedRef, mergeErr := mergeBranchAndRepoSettings(ctx, pRef, repoRef)
		if mergeErr != nil {
			return nil, errors.Wrapf(mergeErr, "merging repo ref '%s' for project '%s'", repoRef.RepoRefId, identifier)
		}
		pRef = mergedRef
	}
	if includeProjectConfig {
		if err := pRef.MergeWithVersionControlledConfig(ctx, version); err != nil {
			return nil, err
		}
	}
	return pRef, nil
}

// GetNumberOfEnabledProjectsForOwnerRepo returns the number of enabled projects for a given owner/repo.
func GetNumberOfEnabledProjectsForOwnerRepo(ctx context.Context, owner, repo string) (int, error) {
	if owner == "" || repo == "" {
		return 0, errors.New("owner and repo must be specified")
	}
	pipeline := []bson.M{
		{"$match": bson.M{ProjectRefEnabledKey: true}},
		{"$match": byOwnerAndRepo(owner, repo)},
		{"$count": "count"},
	}
	type Count struct {
		Count int `bson:"count"`
	}
	count := []Count{}
	err := db.Aggregate(ctx, ProjectRefCollection, pipeline, &count)
	if err != nil {
		return 0, err
	}
	if len(count) == 0 {
		return 0, nil
	}
	return count[0].Count, nil
}

// GetProjectRefMergedWithRepo merges the project with the repo, if one exists.
// Otherwise, it will return the project as given.
func GetProjectRefMergedWithRepo(ctx context.Context, pRef ProjectRef) (*ProjectRef, error) {
	if !pRef.UseRepoSettings() {
		return &pRef, nil
	}
	repoRef, err := FindOneRepoRef(ctx, pRef.RepoRefId)
	if err != nil {
		return nil, errors.Wrapf(err, "finding repo ref '%s'", pRef.RepoRefId)
	}
	if repoRef == nil {
		return nil, errors.Errorf("repo ref '%s' does not exist", pRef.RepoRefId)
	}
	return mergeBranchAndRepoSettings(ctx, &pRef, repoRef)
}

// If the setting is not defined in the project, default to the repo settings.
func mergeBranchAndRepoSettings(ctx context.Context, pRef *ProjectRef, repoRef *RepoRef) (*ProjectRef, error) {
	var err error
	defer func() {
		err = recovery.HandlePanicWithError(recover(), err, "project and repo structures do not match")
	}()
	reflectedBranch := reflect.ValueOf(pRef).Elem()
	reflectedRepo := reflect.ValueOf(repoRef).Elem().Field(0) // specifically references the ProjectRef part of RepoRef

	// Include Parsley filters defined at repo level alongside project filters.
	mergeParsleyFilters(pRef, repoRef)

	util.RecursivelySetUndefinedFields(ctx, reflectedBranch, reflectedRepo)

	return pRef, err
}

func mergeParsleyFilters(pRef *ProjectRef, repoRef *RepoRef) {
	if len(repoRef.ParsleyFilters) == 0 {
		return
	}

	if pRef.ParsleyFilters == nil {
		pRef.ParsleyFilters = []parsley.Filter{}
	}

	pRef.ParsleyFilters = append(pRef.ParsleyFilters, repoRef.ParsleyFilters...)
}

func setRepoFieldsFromProjects(repoRef *RepoRef, projectRefs []ProjectRef) {
	if len(projectRefs) == 0 {
		return
	}
	reflectedRepo := reflect.ValueOf(repoRef).Elem().Field(0) // specifically references the ProjectRef part of RepoRef
	for i := 0; i < reflectedRepo.NumField(); i++ {
		// for each field in the repo, look at each field in the project ref
		var firstVal reflect.Value
		allEqual := true
		for j, pRef := range projectRefs {
			reflectedBranchField := reflect.ValueOf(pRef).Field(i)
			if j == 0 {
				firstVal = reflectedBranchField
			} else if !reflect.DeepEqual(firstVal.Interface(), reflectedBranchField.Interface()) {
				allEqual = false
				break
			}
		}
		// if we got to the end of the loop, then all values are the same, so we can assign it to reflectedRepo
		if allEqual {
			reflectedRepo.Field(i).Set(firstVal)
		}
	}
}

func (p *ProjectRef) createNewRepoRef(ctx context.Context, u *user.DBUser) (repoRef *RepoRef, err error) {
	allEnabledProjects, err := FindMergedEnabledProjectRefsByOwnerAndRepo(ctx, p.Owner, p.Repo)
	if err != nil {
		return nil, errors.Wrap(err, "finding all enabled projects")
	}
	// For every setting in the project ref, if all enabled projects have the same setting, then use that.
	defer func() {
		err = recovery.HandlePanicWithError(recover(), err, "project and repo structures do not match")
	}()
	repoRef = &RepoRef{ProjectRef{}}
	setRepoFieldsFromProjects(repoRef, allEnabledProjects)
	// Initially, the only repo admin will be the user who created it.
	repoRef.Admins = []string{u.Username()}

	// Some fields shouldn't be set from projects.
	repoRef.Id = mgobson.NewObjectId().Hex()
	repoRef.RepoRefId = ""
	repoRef.Identifier = ""

	// Set explicitly in case no project is enabled.
	repoRef.Owner = p.Owner
	repoRef.Repo = p.Repo
	// Creates scope and give user admin access to repo.
	if err = repoRef.Add(ctx, u); err != nil {
		return nil, errors.Wrapf(err, "adding new repo repo ref for '%s/%s'", p.Owner, p.Repo)
	}
	err = LogProjectAdded(ctx, repoRef.Id, u.DisplayName())
	grip.Error(ctx, message.WrapError(err, message.Fields{
		"message":            "problem logging repo added",
		"project_id":         repoRef.Id,
		"project_identifier": repoRef.Identifier,
		"user":               u.DisplayName(),
	}))

	if err = createProjectVarsFromProjects(ctx, repoRef.Id, allEnabledProjects); err != nil {
		return nil, errors.Wrapf(err, "creating project vars for repo '%s'", repoRef.Id)
	}

	enabledProjectIds := []string{}
	for _, p := range allEnabledProjects {
		enabledProjectIds = append(enabledProjectIds, p.Id)
	}
	commonAliases, err := getCommonAliases(ctx, enabledProjectIds)
	if err != nil {
		return nil, errors.Wrap(err, "getting common project aliases")
	}
	for _, a := range commonAliases {
		a.ProjectID = repoRef.Id
		if err = a.Upsert(ctx); err != nil {
			return nil, errors.Wrap(err, "upserting alias for repo")
		}
	}
	return repoRef, nil
}

func getCommonAliases(ctx context.Context, projectIds []string) (ProjectAliases, error) {
	commonAliases := []ProjectAlias{}
	for i, id := range projectIds {
		aliases, err := FindAliasesForProjectFromDb(ctx, id)
		if err != nil {
			return nil, errors.Wrap(err, "finding aliases for project")
		}
		if i == 0 {
			commonAliases = aliases
			continue
		}
		for j, commonAlias := range slices.Backward(commonAliases) {
			// look to see if this alias exists in the each project and if not remove it
			if !aliasSliceContains(aliases, commonAlias) {
				commonAliases = append(commonAliases[:j], commonAliases[j+1:]...)
			}
		}
		if len(commonAliases) == 0 {
			return nil, nil
		}
	}

	return commonAliases, nil
}

func aliasSliceContains(slice []ProjectAlias, item ProjectAlias) bool {
	for _, each := range slice {
		if each.RemotePath != item.RemotePath || each.Alias != item.Alias || each.GitTag != item.GitTag ||
			each.Variant != item.Variant || each.Task != item.Task {
			continue
		}

		if len(each.VariantTags) != len(item.VariantTags) || len(each.TaskTags) != len(item.TaskTags) {
			continue
		}
		if len(each.VariantTags) != len(utility.StringSliceIntersection(each.VariantTags, item.VariantTags)) {
			continue
		}
		if len(each.TaskTags) != len(utility.StringSliceIntersection(each.TaskTags, item.TaskTags)) {
			continue
		}
		return true
	}
	return false
}

// createProjectVarsFromProjects finds the common project variables across the
// given enabled projects and inserts them as the project vars for the repo.
func createProjectVarsFromProjects(ctx context.Context, repoRefId string, allEnabledProjects []ProjectRef) error {
	enabledProjectIds := []string{}
	for _, p := range allEnabledProjects {
		enabledProjectIds = append(enabledProjectIds, p.Id)
	}
	commonProjectVars, err := getCommonProjectVariables(ctx, enabledProjectIds)
	if err != nil {
		return errors.Wrap(err, "getting common project variables")
	}
	commonProjectVars.Id = repoRefId
	if err = commonProjectVars.Insert(ctx); err != nil {
		return errors.Wrapf(err, "inserting project variables for repo '%s'", repoRefId)
	}
	return nil
}

func getCommonProjectVariables(ctx context.Context, projectIds []string) (*ProjectVars, error) {
	// add in project variables and aliases here
	commonProjectVariables := map[string]string{}
	commonPrivate := map[string]bool{}
	commonAdminOnly := map[string]bool{}
	for i, id := range projectIds {
		vars, err := FindOneProjectVars(ctx, id)
		if err != nil {
			return nil, errors.Wrapf(err, "finding variables for project '%s'", id)
		}
		if vars == nil {
			continue
		}
		if i == 0 {
			if vars.Vars != nil {
				commonProjectVariables = vars.Vars
			}
			if vars.PrivateVars != nil {
				commonPrivate = vars.PrivateVars
			}
			if vars.AdminOnlyVars != nil {
				commonAdminOnly = vars.AdminOnlyVars
			}
			continue
		}
		for key, val := range commonProjectVariables {
			// If the key is private/admin only in any of the projects, make it private/admin only in the repo.
			if vars.Vars[key] == val {
				if vars.PrivateVars[key] {
					commonPrivate[key] = true
				}
				if vars.AdminOnlyVars[key] {
					commonAdminOnly[key] = true
				}
			} else {
				// remove any variables from the common set that aren't in all the project refs
				delete(commonProjectVariables, key)
			}
		}
	}
	return &ProjectVars{
		Vars:          commonProjectVariables,
		PrivateVars:   commonPrivate,
		AdminOnlyVars: commonAdminOnly,
	}, nil
}

func GetIdForProject(ctx context.Context, identifier string) (string, error) {
	pRef, err := findOneProjectRefQ(ctx, byId(identifier).WithFields(ProjectRefIdKey))
	if err != nil {
		return "", err
	}
	if pRef == nil {
		return "", errors.Errorf("project '%s' does not exist", identifier)
	}
	return pRef.Id, nil
}

func GetIdentifierForProject(ctx context.Context, id string) (string, error) {
	pRef, err := findOneProjectRefQ(ctx, byId(id).WithFields(ProjectRefIdentifierKey))
	if err != nil {
		return "", err
	}
	if pRef == nil {
		return "", errors.Errorf("project '%s' does not exist", id)
	}
	return pRef.Identifier, nil
}

// GetIdentifierForProjectSecondary is the SecondaryPreferred sibling of
// GetIdentifierForProject. It reads from a secondary node, so results may be
// replication-lagged; use it only for display or serialization where a momentarily
// stale identifier is acceptable, never in a read-after-write or ID-generation path.
func GetIdentifierForProjectSecondary(ctx context.Context, id string) (string, error) {
	pRef, err := findOneProjectRefQSecondary(ctx, byId(id).WithFields(ProjectRefIdentifierKey))
	if err != nil {
		return "", err
	}
	if pRef == nil {
		return "", errors.Errorf("project '%s' does not exist", id)
	}
	return pRef.Identifier, nil
}

// GetRepoRefIDForProject returns the ID of the repo that the given branch project tracks. It
// returns an empty string if the project tracks no repo or does not exist.
func GetRepoRefIDForProject(ctx context.Context, projectID string) (string, error) {
	pRef, err := findOneProjectRefQ(ctx, byId(projectID).WithFields(ProjectRefRepoRefIdKey))
	if err != nil {
		return "", err
	}
	if pRef == nil {
		return "", nil
	}
	return pRef.RepoRefId, nil
}

func CountProjectRefsWithIdentifier(ctx context.Context, identifier string) (int, error) {
	return db.CountQ(ctx, ProjectRefCollection, byId(identifier))
}

type GetProjectTasksOpts struct {
	Limit        int      `json:"num_versions"`
	BuildVariant string   `json:"build_variant"`
	StartAt      int      `json:"start_at"`
	Requesters   []string `json:"requesters"`
	// Direction is the direction the window extends from StartAt: ProjectTasksDirectionBefore (the default)
	// for older tasks, or ProjectTasksDirectionAfter for newer tasks.
	Direction string `json:"direction"`
}

const (
	ProjectTasksDirectionBefore = "before"
	ProjectTasksDirectionAfter  = "after"
)

// GetTasksWithOptions will find the matching tasks run in the last number of versions(denoted by Limit) that exist for a given project.
// This function may also filter on tasks running on a specific build variant, or tasks that come after a specific revision order number.
// It also returns the start_at value for the next page in the requested direction, or 0 if there is no further matching task.
func GetTasksWithOptions(ctx context.Context, projectName string, taskName string, opts GetProjectTasksOpts) ([]task.Task, int, error) {
	projectId, err := GetIdForProject(ctx, projectName)
	if err != nil {
		return nil, 0, err
	}
	if opts.Limit <= 0 {
		opts.Limit = defaultVersionLimit
	}
	finishedStatuses := append(evergreen.TaskFailureStatuses, evergreen.TaskSucceeded)
	match := bson.M{
		task.ProjectKey:     projectId,
		task.DisplayNameKey: taskName,
		task.StatusKey:      bson.M{"$in": finishedStatuses},
	}
	if len(opts.Requesters) > 0 {
		match[task.RequesterKey] = bson.M{"$in": opts.Requesters}
	} else {
		match[task.RequesterKey] = bson.M{"$in": evergreen.SystemVersionRequesterTypes}
	}
	if opts.BuildVariant != "" {
		match[task.BuildVariantKey] = opts.BuildVariant
	}
	startingRevision := opts.StartAt
	if startingRevision == 0 {
		repo, err := FindRepository(ctx, projectId)
		if err != nil {
			return nil, 0, err
		}
		if repo == nil {
			return nil, 0, errors.Errorf("finding repository '%s'", projectId)
		}
		startingRevision = repo.RevisionOrderNumber
	}
	lowerBound := startingRevision - opts.Limit + 1
	upperBound := startingRevision
	if opts.Direction == ProjectTasksDirectionAfter {
		lowerBound = startingRevision
		upperBound = startingRevision + opts.Limit - 1
	}
	// The next page starts at the revision just beyond this window.
	furtherMatch := bson.M{}
	for k, v := range match {
		furtherMatch[k] = v
	}
	nextStartAtIfFound := lowerBound - 1
	furtherMatch[task.RevisionOrderNumberKey] = bson.M{"$lt": lowerBound}
	if opts.Direction == ProjectTasksDirectionAfter {
		nextStartAtIfFound = upperBound + 1
		furtherMatch[task.RevisionOrderNumberKey] = bson.M{"$gt": upperBound}
	}
	match["$and"] = []bson.M{
		{task.RevisionOrderNumberKey: bson.M{"$lte": upperBound}},
		{task.RevisionOrderNumberKey: bson.M{"$gte": lowerBound}},
	}
	pipeline := []bson.M{{"$match": match}}
	pipeline = append(pipeline, bson.M{"$sort": bson.M{task.RevisionOrderNumberKey: -1}})

	aggregateCtx, cancel := context.WithTimeout(ctx, tasksByProjectQueryMaxTime)
	defer cancel()
	res := []task.Task{}
	if err = db.Aggregate(aggregateCtx, task.Collection, pipeline, &res); err != nil {
		return nil, 0, errors.Wrapf(err, "aggregating tasks")
	}

	nextStartAt := 0
	further, err := task.FindOne(aggregateCtx, db.Query(furtherMatch).WithFields(task.IdKey))
	if err != nil {
		return nil, 0, errors.Wrap(err, "checking for more tasks")
	}
	if further != nil {
		nextStartAt = nextStartAtIfFound
	}
	return res, nextStartAt, nil
}

// FindAnyRestrictedProjectRef returns an unrestricted project to use as a default for contexts.
// TODO: Investigate removing this in DEVPROD-10469.
func FindAnyRestrictedProjectRef(ctx context.Context) (*ProjectRef, error) {
	projectRefs, err := FindAllMergedEnabledTrackedProjectRefs(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "finding all project refs")
	}

	for _, pRef := range projectRefs {
		if pRef.IsRestricted() {
			continue
		}
		return &pRef, nil
	}
	return nil, errors.New("no projects available")
}

// FindAllMergedTrackedProjectRefs returns all project refs in the db
// that are currently being tracked (i.e. their project files
// still exist and the project is not hidden).
// Can't hide a repo without hiding the branches, so don't need to aggregate here.
func FindAllMergedTrackedProjectRefs(ctx context.Context) ([]ProjectRef, error) {
	return findProjectRefsQ(ctx, byTracked(), true)
}

// FindAllMergedTrackedProjectRefsSecondary is the SecondaryPreferred sibling of FindAllMergedTrackedProjectRefs.
// Don't use right after a write; reads can lag the primary.
func FindAllMergedTrackedProjectRefsSecondary(ctx context.Context) ([]ProjectRef, error) {
	return findProjectRefsQSecondary(ctx, byTracked(), true)
}

// FindAllMergedEnabledTrackedProjectRefs returns all enabled project refs in the db
// that are currently being tracked (i.e. their project files
// still exist and the project is not hidden).
func FindAllMergedEnabledTrackedProjectRefs(ctx context.Context) ([]ProjectRef, error) {
	return findProjectRefsQ(ctx, byEnabledTracked(), true)
}

// FindAllMergedEnabledTrackedProjectRefsSecondary is the SecondaryPreferred sibling of FindAllMergedEnabledTrackedProjectRefs.
// Don't use right after a write; reads can lag the primary.
func FindAllMergedEnabledTrackedProjectRefsSecondary(ctx context.Context) ([]ProjectRef, error) {
	return findProjectRefsQSecondary(ctx, byEnabledTracked(), true)
}

func addLoggerAndRepoSettingsToProjects(ctx context.Context, pRefs []ProjectRef) ([]ProjectRef, error) {
	repoRefIDs := make([]string, 0)
	seen := make(map[string]bool)
	for _, pRef := range pRefs {
		if pRef.UseRepoSettings() && !seen[pRef.RepoRefId] {
			seen[pRef.RepoRefId] = true
			repoRefIDs = append(repoRefIDs, pRef.RepoRefId)
		}
	}

	repoRefs := map[string]*RepoRef{}
	if len(repoRefIDs) > 0 {
		var fetched []RepoRef
		q := db.Query(bson.M{RepoRefIdKey: bson.M{"$in": repoRefIDs}})
		if err := db.FindAllQ(ctx, RepoRefCollection, q, &fetched); err != nil {
			return nil, errors.Wrap(err, "finding repo refs")
		}
		for _, r := range fetched {
			repoRefs[r.Id] = &r
		}
	}

	for i, pRef := range pRefs {
		if pRefs[i].UseRepoSettings() {
			repoRef := repoRefs[pRef.RepoRefId]
			if repoRef == nil {
				return nil, errors.Errorf("repo ref '%s' does not exist for project '%s'", pRef.RepoRefId, pRef.Identifier)
			}
			mergedProject, err := mergeBranchAndRepoSettings(ctx, &pRefs[i], repoRef)
			if err != nil {
				return nil, errors.Wrap(err, "merging settings")
			}
			pRefs[i] = *mergedProject
		}
	}
	return pRefs, nil
}

// FindAllMergedProjectRefs returns all project refs in the db, with repo ref information merged
func FindAllMergedProjectRefs(ctx context.Context) ([]ProjectRef, error) {
	return findProjectRefsQ(ctx, bson.M{}, true)
}

// FindMergedEnabledProjectRefsByIds returns all project refs for the provided ids
// that are currently enabled.
func FindMergedEnabledProjectRefsByIds(ctx context.Context, ids ...string) ([]ProjectRef, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return findProjectRefsQ(
		ctx,
		bson.M{
			ProjectRefIdKey: bson.M{
				"$in": ids,
			},
			ProjectRefEnabledKey: true,
		}, true)
}

func FindProjectRefsByIds(ctx context.Context, ids ...string) ([]ProjectRef, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return findProjectRefsQ(ctx, byIds(ids...), false)
}

// FindProjectRefsByIdsSecondary is the SecondaryPreferred sibling of FindProjectRefsByIds.
// Don't use right after a write; reads can lag the primary.
func FindProjectRefsByIdsSecondary(ctx context.Context, ids ...string) ([]ProjectRef, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return findProjectRefsQSecondary(ctx, byIds(ids...), false)
}

// FindMergedProjectRefsByIdsOrIdentifiersSecondary returns merged project refs matching any of
// the provided values against either the project ref's id or its identifier. It is the batched
// equivalent of FindMergedProjectRefSecondary.
func FindMergedProjectRefsByIdsOrIdentifiersSecondary(ctx context.Context, idsOrIdentifiers ...string) ([]ProjectRef, error) {
	if len(idsOrIdentifiers) == 0 {
		return nil, nil
	}
	return findProjectRefsQSecondary(ctx, byIdsOrIdentifiers(idsOrIdentifiers...), true)
}

func findProjectRefsQ(ctx context.Context, filter bson.M, merged bool) ([]ProjectRef, error) {
	return findProjectRefsQWith(ctx, filter, merged, db.FindAllQ)
}

// findProjectRefsQSecondary is the SecondaryPreferred sibling of findProjectRefsQ.
// Don't use right after a write; reads can lag the primary.
func findProjectRefsQSecondary(ctx context.Context, filter bson.M, merged bool) ([]ProjectRef, error) {
	return findProjectRefsQWith(ctx, filter, merged, db.FindAllQSecondary)
}

// findProjectRefsQWith finds project refs using the given db finder (primary or secondary).
func findProjectRefsQWith(ctx context.Context, filter bson.M, merged bool, findAll func(context.Context, string, db.Q, any) error) ([]ProjectRef, error) {
	projectRefs := []ProjectRef{}
	q := db.Query(filter)
	err := findAll(ctx, ProjectRefCollection, q, &projectRefs)
	if err != nil {
		return nil, err
	}

	if merged {
		return addLoggerAndRepoSettingsToProjects(ctx, projectRefs)
	}
	return projectRefs, nil
}

func byOwnerAndRepo(owner, repoName string) bson.M {
	return bson.M{
		ProjectRefOwnerKey: owner,
		ProjectRefRepoKey:  repoName,
	}
}

// byIds matches project refs with any of the given ids.
func byIds(ids ...string) bson.M {
	return bson.M{ProjectRefIdKey: bson.M{"$in": ids}}
}

// byIdsOrIdentifiers matches project refs whose id or identifier is any of the given values.
func byIdsOrIdentifiers(idsOrIdentifiers ...string) bson.M {
	return bson.M{
		"$or": []bson.M{
			{ProjectRefIdKey: bson.M{"$in": idsOrIdentifiers}},
			{ProjectRefIdentifierKey: bson.M{"$in": idsOrIdentifiers}},
		},
	}
}

// byTracked matches tracked (non-hidden) project refs.
func byTracked() bson.M {
	return bson.M{ProjectRefHiddenKey: bson.M{"$ne": true}}
}

// byEnabledTracked matches enabled, tracked project refs.
func byEnabledTracked() bson.M {
	return bson.M{
		ProjectRefHiddenKey:  bson.M{"$ne": true},
		ProjectRefEnabledKey: true,
	}
}

// byOwnerRepoAndBranch excepts an owner, repoName, and branch.
// If includeUndefinedBranches is set, also returns projects with an empty branch, so this can
// be populated by the repo elsewhere.
func byOwnerRepoAndBranch(owner, repoName, branch string, includeUndefinedBranches bool) bson.M {
	q := bson.M{
		ProjectRefOwnerKey: owner,
		ProjectRefRepoKey:  repoName,
	}
	if includeUndefinedBranches {
		q["$or"] = []bson.M{
			{ProjectRefBranchKey: ""},
			{ProjectRefBranchKey: branch},
		}
	} else {
		q[ProjectRefBranchKey] = branch
	}
	return q
}

func byId(identifier string) db.Q {
	return db.Query(bson.M{
		"$or": []bson.M{
			{ProjectRefIdKey: identifier},
			{ProjectRefIdentifierKey: identifier},
		},
	})
}

// FindMergedEnabledProjectRefsByRepoAndBranch finds ProjectRefs with matching repo/branch
// that are enabled, and merges repo information.
func FindMergedEnabledProjectRefsByRepoAndBranch(ctx context.Context, owner, repoName, branch string) ([]ProjectRef, error) {
	projectRefs := []ProjectRef{}

	match := byOwnerRepoAndBranch(owner, repoName, branch, true)
	match[ProjectRefEnabledKey] = true
	pipeline := []bson.M{{"$match": match}}
	pipeline = append(pipeline, lookupRepoStep)
	err := db.Aggregate(ctx, ProjectRefCollection, pipeline, &projectRefs)
	if err != nil {
		return nil, err
	}
	mergedProjects, err := addLoggerAndRepoSettingsToProjects(ctx, projectRefs)
	if err != nil {
		return nil, err
	}
	return filterProjectsByBranch(mergedProjects, branch), nil
}

// FindMergedProjectRefsThatUseRepoSettingsByRepoAndBranch finds ProjectRef with matching repo/branch that
// rely on the repo configuration, and merges that info.
func FindMergedProjectRefsThatUseRepoSettingsByRepoAndBranch(ctx context.Context, owner, repoName, branch string) ([]ProjectRef, error) {
	projectRefs := []ProjectRef{}

	q := byOwnerRepoAndBranch(owner, repoName, branch, true)
	q[ProjectRefRepoRefIdKey] = bson.M{"$exists": true, "$ne": ""}
	pipeline := []bson.M{{"$match": q}}
	err := db.Aggregate(ctx, ProjectRefCollection, pipeline, &projectRefs)
	if err != nil {
		return nil, err
	}
	mergedProjects, err := addLoggerAndRepoSettingsToProjects(ctx, projectRefs)
	if err != nil {
		return nil, err
	}
	return filterProjectsByBranch(mergedProjects, branch), nil
}

func filterProjectsByBranch(pRefs []ProjectRef, branch string) []ProjectRef {
	res := []ProjectRef{}
	for _, p := range pRefs {
		if p.Branch == branch {
			res = append(res, p)
		}
	}
	return res
}

// UserHasRepoViewPermission returns true if the user can view the repo settings or any attached project's settings.
func UserHasRepoViewPermission(ctx context.Context, u *user.DBUser, repoRefId string) (bool, error) {
	if u.HasPermission(ctx, gimlet.PermissionOpts{
		Resource:      repoRefId,
		ResourceType:  evergreen.ProjectResourceType,
		Permission:    evergreen.PermissionProjectSettings,
		RequiredLevel: evergreen.ProjectSettingsView.Value,
	}) {
		return true, nil
	}
	projectRefs := []ProjectRef{}
	err := db.FindAllQ(ctx,
		ProjectRefCollection,
		db.Query(bson.M{
			ProjectRefRepoRefIdKey: repoRefId,
		}).WithFields(ProjectRefIdKey),
		&projectRefs,
	)
	if err != nil {
		return false, errors.Wrap(err, "finding branch project IDs")
	}
	if len(projectRefs) == 0 {
		return false, nil
	}
	if evergreen.PermissionsDisabledForTests() {
		return true, nil
	}

	roleManager := evergreen.GetEnvironment().RoleManager()
	roles, err := roleManager.GetRoles(ctx, u.Roles())
	if err != nil {
		return false, errors.Wrap(err, "getting user roles")
	}

	// Collect scopes from roles that grant the required project settings view permission level.
	requiredLevel := evergreen.ProjectSettingsView.Value
	scopeIDs := make([]string, 0, len(roles))
	for _, r := range roles {
		if level, ok := r.Permissions[evergreen.PermissionProjectSettings]; ok && level >= requiredLevel {
			scopeIDs = append(scopeIDs, r.Scope)
		}
	}
	if len(scopeIDs) == 0 {
		return false, nil
	}

	scopes, err := roleManager.FilterScopesByResourceType(ctx, scopeIDs, evergreen.ProjectResourceType)
	if err != nil {
		return false, errors.Wrap(err, "filtering scopes by resource type")
	}

	allowed := make(map[string]struct{})
	for _, s := range scopes {
		for _, resource := range s.Resources {
			allowed[resource] = struct{}{}
		}
	}
	for _, pRef := range projectRefs {
		if _, ok := allowed[pRef.Id]; ok {
			return true, nil
		}
	}
	return false, nil
}

// FindDownstreamProjects finds projects that have that trigger enabled or
// inherits it from the repo project.
func FindDownstreamProjects(ctx context.Context, project string) ([]ProjectRef, error) {
	projectRefs := []ProjectRef{}

	err := db.Aggregate(ctx, ProjectRefCollection, projectRefPipelineForMatchingTrigger(project), &projectRefs)
	if err != nil {
		return nil, err
	}

	return projectRefs, err
}

// FindOneProjectRefByRepoAndBranchWithPRTesting finds a single ProjectRef with matching
// repo/branch that is enabled and setup for PR testing.
func FindOneProjectRefByRepoAndBranchWithPRTesting(ctx context.Context, owner, repo, branch, calledBy string) (*ProjectRef, error) {
	projectRefs, err := FindMergedEnabledProjectRefsByRepoAndBranch(ctx, owner, repo, branch)
	if err != nil {
		return nil, errors.Wrapf(err, "fetching project ref for repo '%s/%s' with branch '%s'",
			owner, repo, branch)
	}
	for _, p := range projectRefs {
		if p.IsPRTestingEnabledByCaller(calledBy) {
			return &p, nil
		}
	}
	if len(projectRefs) > 0 {
		grip.Debug(ctx, message.Fields{
			"source":  "find project ref for PR testing",
			"message": "project ref enabled but pr testing not enabled",
			"owner":   owner,
			"repo":    repo,
			"branch":  branch,
		})
		return nil, nil
	}

	// if no projects are enabled, check if the repo has PR testing enabled, in which case we can use a disabled/hidden project.
	repoRef, err := FindRepoRefByOwnerAndRepo(ctx, owner, repo)
	if err != nil {
		return nil, errors.Wrapf(err, "finding merged repo refs for repo '%s/%s'", owner, repo)
	}
	if repoRef == nil || !repoRef.IsPRTestingEnabledByCaller(calledBy) {
		grip.Debug(ctx, message.Fields{
			"source":  "find project ref for PR testing",
			"message": "repo ref not configured for PR testing untracked branches",
			"owner":   owner,
			"repo":    repo,
			"branch":  branch,
		})
		return nil, nil
	}
	if repoRef.RemotePath == "" {
		grip.Error(ctx, message.Fields{
			"source":  "find project ref for PR testing",
			"message": "repo ref has no remote path, cannot use for PR testing",
			"owner":   owner,
			"repo":    repo,
			"branch":  branch,
		})
		return nil, errors.Errorf("repo ref '%s' has no remote path, cannot use for PR testing", repoRef.Id)
	}

	projectRefs, err = FindMergedProjectRefsThatUseRepoSettingsByRepoAndBranch(ctx, owner, repo, branch)
	if err != nil {
		return nil, errors.Wrapf(err, "finding merged all project refs for repo '%s/%s' with branch '%s'",
			owner, repo, branch)
	}

	// if a disabled project exists, then return early
	var hiddenProject *ProjectRef
	for i, p := range projectRefs {
		if !p.Enabled && !p.IsHidden() {
			grip.Debug(ctx, message.Fields{
				"source":  "find project ref for PR testing",
				"message": "project ref is disabled, not PR testing",
				"owner":   owner,
				"repo":    repo,
				"branch":  branch,
			})
			return nil, nil
		}
		if p.IsHidden() {
			hiddenProject = &projectRefs[i]
		}
	}
	if hiddenProject == nil {
		grip.Debug(ctx, message.Fields{
			"source":  "find project ref for PR testing",
			"message": "creating hidden project because none exists",
			"owner":   owner,
			"repo":    repo,
			"branch":  branch,
		})
		// if no project exists, create and return skeleton project
		hiddenProject = &ProjectRef{
			Id:        mgobson.NewObjectId().Hex(),
			Owner:     owner,
			Repo:      repo,
			Branch:    branch,
			RepoRefId: repoRef.Id,
			Enabled:   false,
			Hidden:    utility.TruePtr(),
		}
		if err = hiddenProject.Add(ctx, nil); err != nil {
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"source":  "find project ref for PR testing",
				"message": "hidden project could not be added",
				"owner":   owner,
				"repo":    repo,
				"branch":  branch,
			}))
			return nil, nil
		}
	}

	return hiddenProject, nil
}

// FindOneProjectRefWithCommitQueueByOwnerRepoAndBranch finds the project ref for this owner/repo/branch
// that has the commit queue enabled. There should only ever be one project for the query because we only enable commit
// queue if no other project ref with the same specification has it enabled.
func FindOneProjectRefWithCommitQueueByOwnerRepoAndBranch(ctx context.Context, owner, repo, branch string) (*ProjectRef, error) {
	projectRefs, err := FindMergedEnabledProjectRefsByRepoAndBranch(ctx, owner, repo, branch)
	if err != nil {
		return nil, errors.Wrapf(err, "fetching project ref for repo '%s/%s' with branch '%s'",
			owner, repo, branch)
	}
	for _, p := range projectRefs {
		if p.CommitQueue.IsEnabled() {
			return &p, nil
		}
	}

	grip.Debug(ctx, message.Fields{
		"message": "no matching project ref with commit queue enabled",
		"owner":   owner,
		"repo":    repo,
		"branch":  branch,
	})
	return nil, nil
}

func UpdateAdminRoles(ctx context.Context, project *ProjectRef, toAdd, toDelete []string) error {
	if project == nil {
		return errors.New("no project found")
	}
	_, err := project.UpdateAdminRoles(ctx, toAdd, toDelete)
	return err
}

// FindNonHiddenProjects returns limit visible project refs starting at project identifier key in the sortDir direction.
// Optionally filters by ownerName, repoName, and activeOnly (enabled projects only) if provided.
func FindNonHiddenProjects(ctx context.Context, key string, limit int, sortDir int, ownerName, repoName string, activeOnly bool) ([]ProjectRef, error) {
	projectRefs := []ProjectRef{}

	paginationOp := "$gte"
	sortSpec := ProjectRefIdentifierKey
	if sortDir < 0 {
		paginationOp = "$lt"
		sortSpec = "-" + sortSpec
	}

	conditions := []bson.M{
		{ProjectRefHiddenKey: bson.M{"$ne": true}},
		{ProjectRefIdentifierKey: bson.M{"$ne": ""}},
	}

	if key != "" {
		conditions = append(conditions, bson.M{ProjectRefIdentifierKey: bson.M{paginationOp: key}})
	}

	if ownerName != "" {
		conditions = append(conditions, bson.M{ProjectRefOwnerKey: ownerName})
	}
	if repoName != "" {
		conditions = append(conditions, bson.M{ProjectRefRepoKey: repoName})
	}
	if activeOnly {
		conditions = append(conditions, bson.M{ProjectRefEnabledKey: true})
	}

	filter := bson.M{"$and": conditions}

	q := db.Query(filter).Sort([]string{sortSpec}).Limit(limit)
	err := db.FindAllQ(ctx, ProjectRefCollection, q, &projectRefs)

	return projectRefs, errors.Wrapf(err, "fetching projects starting at project '%s'", key)
}

func FindHiddenProjectRefByOwnerRepoAndBranch(ctx context.Context, owner, repo, branch string) (*ProjectRef, error) {
	// don't need to include undefined branches here since hidden projects explicitly define them
	q := byOwnerRepoAndBranch(owner, repo, branch, false)
	q[ProjectRefHiddenKey] = true

	return findOneProjectRefQ(ctx, db.Query(q))
}

func FindMergedEnabledProjectRefsByOwnerAndRepo(ctx context.Context, owner, repo string) ([]ProjectRef, error) {
	projectRefs := []ProjectRef{}

	match := byOwnerAndRepo(owner, repo)
	match[ProjectRefEnabledKey] = true
	pipeline := []bson.M{{"$match": match}}
	pipeline = append(pipeline, lookupRepoStep)
	err := db.Aggregate(ctx, ProjectRefCollection, pipeline, &projectRefs)
	if err != nil {
		return nil, err
	}

	return addLoggerAndRepoSettingsToProjects(ctx, projectRefs)
}

// FindMergedProjectRefsForRepo considers either owner/repo and repo ref ID, in case the owner/repo of the repo ref is going to change.
// So we get all the branch projects in the new repo, and all the branch projects that might change owner/repo.
func FindMergedProjectRefsForRepo(ctx context.Context, repoRef *RepoRef) ([]ProjectRef, error) {
	projectRefs := []ProjectRef{}

	q := db.Query(bson.M{
		"$or": []bson.M{
			{
				ProjectRefOwnerKey: repoRef.Owner,
				ProjectRefRepoKey:  repoRef.Repo,
			},
			{ProjectRefRepoRefIdKey: repoRef.Id},
		},
	})
	err := db.FindAllQ(ctx, ProjectRefCollection, q, &projectRefs)
	if err != nil {
		return nil, err
	}

	for i := range projectRefs {
		if projectRefs[i].UseRepoSettings() {
			mergedProject, err := mergeBranchAndRepoSettings(ctx, &projectRefs[i], repoRef)
			if err != nil {
				return nil, errors.Wrap(err, "merging settings")
			}
			projectRefs[i] = *mergedProject
		}
	}
	return projectRefs, nil
}

func GetProjectSettingsById(ctx context.Context, projectId string, isRepo bool) (*ProjectSettings, error) {
	var pRef *ProjectRef
	var err error
	if isRepo {
		repoRef, err := FindOneRepoRef(ctx, projectId)
		if err != nil {
			return nil, errors.Wrap(err, "finding repo ref")
		}
		if repoRef == nil {
			return nil, errors.Errorf("repo ref '%s' not found", projectId)
		}
		return GetProjectSettings(ctx, &repoRef.ProjectRef)
	}

	pRef, err = FindBranchProjectRef(ctx, projectId)
	if err != nil {
		return nil, errors.Wrap(err, "finding project ref")
	}
	if pRef == nil {
		return nil, errors.Errorf("project ref '%s' not found", projectId)
	}

	return GetProjectSettings(ctx, pRef)
}

// GetProjectSettings returns the ProjectSettings of the given identifier and ProjectRef
func GetProjectSettings(ctx context.Context, p *ProjectRef) (*ProjectSettings, error) {
	// Don't error even if there is problem with verifying the GitHub app installation
	// because a GitHub outage could cause project settings page to not load.
	hasEvergreenAppInstalled, _ := githubapp.CreateGitHubAppAuth(evergreen.GetEnvironment().Settings()).IsGithubAppInstalledOnRepo(ctx, p.Owner, p.Repo)

	projectVars, err := FindOneProjectVars(ctx, p.Id)
	if err != nil {
		return nil, errors.Wrapf(err, "finding variables for project '%s'", p.Id)
	}
	if projectVars == nil {
		projectVars = &ProjectVars{}
	}
	projectAliases, err := FindAliasesForProjectFromDb(ctx, p.Id)
	if err != nil {
		return nil, errors.Wrapf(err, "finding aliases for project '%s'", p.Id)
	}
	subscriptions, err := event.FindSubscriptionsByOwner(ctx, p.Id, event.OwnerTypeProject)
	if err != nil {
		return nil, errors.Wrapf(err, "finding subscription for project '%s'", p.Id)
	}

	githubApp, err := githubapp.FindOneGitHubAppAuth(ctx, p.Id)
	if err != nil {
		return nil, errors.Wrapf(err, "finding GitHub app for project '%s'", p.Id)
	}
	if githubApp == nil {
		githubApp = &githubapp.GithubAppAuth{}
	}

	projectSettingsEvent := ProjectSettings{
		ProjectRef:         *p,
		GitHubAppAuth:      *githubApp,
		GithubHooksEnabled: hasEvergreenAppInstalled,
		Vars:               *projectVars,
		Aliases:            projectAliases,
		Subscriptions:      subscriptions,
	}

	return &projectSettingsEvent, nil
}

func IsPerfEnabledForProject(ctx context.Context, projectId string) bool {
	projectRef, err := FindMergedProjectRef(ctx, projectId, "", true)
	if err != nil || projectRef == nil {
		return false
	}
	return projectRef.IsPerfEnabled()
}

// FindPeriodicProjects returns a list of merged projects that have periodic builds defined.
func FindPeriodicProjects(ctx context.Context) ([]ProjectRef, error) {
	res := []ProjectRef{}

	projectRefs, err := FindAllMergedTrackedProjectRefs(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range projectRefs {
		if p.Enabled && len(p.PeriodicBuilds) > 0 {
			res = append(res, p)
		}
	}

	return res, nil
}

// ValidateEnabledRepotracker checks if the repotracker is being enabled,
// and if it is, checks to make sure it can be enabled.
func (p *ProjectRef) ValidateEnabledRepotracker() error {
	if !p.IsRepotrackerDisabled() && p.Enabled && p.RemotePath == "" {
		return errors.Errorf("remote path can't be empty for enabled repotracker project '%s'", p.Identifier)
	}
	return nil
}

func (p *ProjectRef) CanEnableCommitQueue(ctx context.Context) (bool, error) {
	conflicts, err := p.GetGithubProjectConflicts(ctx)
	if err != nil {
		return false, errors.Wrap(err, "finding GitHub conflicts")
	}
	if len(conflicts.CommitQueueIdentifiers) > 0 {
		return false, nil
	}
	return true, nil
}

// Replace updates the project ref in the db if an entry already exists,
// overwriting the existing ref. If no project ref exists, a new one is created.
func (p *ProjectRef) Replace(ctx context.Context) error {
	_, err := db.Replace(ctx, ProjectRefCollection, bson.M{ProjectRefIdKey: p.Id}, p)
	return err
}

// SetRepotrackerError updates the repotracker error for the project ref.
func (p *ProjectRef) SetRepotrackerError(ctx context.Context, d *RepositoryErrorDetails) error {
	if err := db.UpdateId(ctx, ProjectRefCollection, p.Id, bson.M{
		"$set": bson.M{
			ProjectRefRepotrackerErrorKey: d,
		},
	}); err != nil {
		return err
	}
	p.RepotrackerError = d
	return nil
}

// SaveProjectPageForSection updates the project or repo ref variables for the section (if no project is given, we unset to default to repo).
func SaveProjectPageForSection(ctx context.Context, projectId string, p *ProjectRef, section ProjectPageSection, isRepo bool) (bool, error) {
	coll := ProjectRefCollection
	if isRepo {
		coll = RepoRefCollection
		if p == nil {
			return false, errors.New("can't default project ref for a repo")
		}
	}
	defaultToRepo := false
	if p == nil {
		defaultToRepo = true
		p = &ProjectRef{} // use a blank project ref to default the section to repo
	}

	var err error
	switch section {
	case ProjectPageGeneralSection:
		setUpdate := bson.M{
			ProjectRefBranchKey:                  p.Branch,
			ProjectRefBatchTimeKey:               p.BatchTime,
			ProjectRefRemotePathKey:              p.RemotePath,
			projectRefSpawnHostScriptPathKey:     p.SpawnHostScriptPath,
			projectRefDispatchingDisabledKey:     p.DispatchingDisabled,
			projectRefWaterfallDisabledKey:       p.WaterfallDisabled,
			projectRefStepbackDisabledKey:        p.StepbackDisabled,
			projectRefStepbackBisectKey:          p.StepbackBisect,
			projectRefStepbackPushTriggersKey:    p.StepbackPushTriggers,
			projectRefVersionControlEnabledKey:   p.VersionControlEnabled,
			ProjectRefDeactivatePreviousKey:      p.DeactivatePrevious,
			projectRefRepotrackerDisabledKey:     p.RepotrackerDisabled,
			projectRefPatchingDisabledKey:        p.PatchingDisabled,
			ProjectRefDisabledStatsCacheKey:      p.DisabledStatsCache,
			projectRefDebugSpawnHostsDisabledKey: p.DebugSpawnHostsDisabled,
			projectRefRunEveryMainlineCommitKey:  p.RunEveryMainlineCommit,
		}
		// Allow a user to modify owner and repo only if they are editing an unattached project
		if !isRepo && !p.UseRepoSettings() && !defaultToRepo {
			setUpdate[ProjectRefOwnerKey] = p.Owner
			setUpdate[ProjectRefRepoKey] = p.Repo

		}
		// some fields shouldn't be set to nil when defaulting to the repo
		if !defaultToRepo {
			setUpdate[ProjectRefBranchKey] = p.Branch
			setUpdate[ProjectRefEnabledKey] = p.Enabled
			setUpdate[ProjectRefDisplayNameKey] = p.DisplayName
			setUpdate[ProjectRefIdentifierKey] = p.Identifier
		}
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": setUpdate,
			})
	case ProjectPagePluginSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					projectRefTaskAnnotationSettingsKey: p.TaskAnnotationSettings,
					projectRefBuildBaronSettingsKey:     p.BuildBaronSettings,
					projectRefPerfEnabledKey:            p.PerfEnabled,
					projectRefExternalLinksKey:          p.ExternalLinks,
				},
			})
	case ProjectPageAccessSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					ProjectRefRestrictedKey: p.Restricted,
					ProjectRefAdminsKey:     p.Admins,
				},
			})
	case ProjectPageNotificationsSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{projectRefNotifyOnFailureKey: p.NotifyOnBuildFailure,
					projectRefBannerKey: p.Banner},
			})
	case ProjectPageWorkstationsSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{projectRefWorkstationConfigKey: p.WorkstationConfig},
			})
	case ProjectPageTriggersSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					projectRefTriggersKey: p.Triggers,
				},
			})
	case ProjectPagePatchAliasSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					projectRefPatchTriggerAliasesKey:    p.PatchTriggerAliases,
					projectRefGithubPRTriggerAliasesKey: p.GithubPRTriggerAliases,
					projectRefGithubMQTriggerAliasesKey: p.GithubMQTriggerAliases,
				},
			})
	case ProjectPagePeriodicBuildsSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{projectRefPeriodicBuildsKey: p.PeriodicBuilds},
			})
	case ProjectPageViewsAndFiltersSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					projectRefParsleyFiltersKey:    p.ParsleyFilters,
					projectRefProjectHealthViewKey: p.ProjectHealthView,
				},
			})
	case ProjectPageTestSelectionSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					projectRefTestSelectionKey: p.TestSelection,
				},
			})
	case ProjectPageTaskOwnershipAndFoliageSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					projectRefTaskOwnershipKey: p.TaskOwnership,
				},
			})
	case ProjectPageGithubAppSettingsSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					projectRefGithubPermissionGroupByRequesterKey: p.GitHubPermissionGroupByRequester,
				},
			})
	case ProjectPageGithubPermissionsSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					projectRefGitHubDynamicTokenPermissionGroupsKey: p.GitHubDynamicTokenPermissionGroups,
				},
			})
	case ProjectPagePullRequestsSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					projectRefPRTestingEnabledKey:       p.PRTestingEnabled,
					projectRefManualPRTestingEnabledKey: p.ManualPRTestingEnabled,
					projectRefOldestAllowedMergeBaseKey: p.OldestAllowedMergeBase,
				},
			})
	case ProjectPageGitTagsSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					projectRefGitTagVersionsEnabledKey: p.GitTagVersionsEnabled,
					ProjectRefGitTagAuthorizedUsersKey: p.GitTagAuthorizedUsers,
					ProjectRefGitTagAuthorizedTeamsKey: p.GitTagAuthorizedTeams,
				},
			})
	case ProjectPageMergeQueueSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					projectRefCommitQueueKey: p.CommitQueue,
				},
			})
	case ProjectPageCommitChecksSection:
		err = db.Update(ctx, coll,
			bson.M{ProjectRefIdKey: projectId},
			bson.M{
				"$set": bson.M{
					projectRefGithubChecksEnabledKey: p.GithubChecksEnabled,
				},
			})
	case ProjectPageVariablesSection:
		// this section doesn't modify the project/repo ref
		return false, nil
	default:
		return false, errors.Errorf("invalid section")
	}

	if err != nil {
		return false, errors.Wrap(err, "saving section")
	}
	return true, nil
}

// DefaultSectionToRepo modifies a subset of the project ref to use the repo values instead.
// This subset is based on the pages used in Spruce.
// If project settings aren't given, we should assume we're defaulting to repo and we need
// to create our own project settings event  after completing the update.
func DefaultSectionToRepo(ctx context.Context, projectId string, section ProjectPageSection, userId string) error {
	before, err := GetProjectSettingsById(ctx, projectId, false)
	if err != nil {
		return errors.Wrap(err, "getting before project settings event")
	}

	modified, err := SaveProjectPageForSection(ctx, projectId, nil, section, false)
	if err != nil {
		return errors.Wrapf(err, "defaulting project ref to repo for section '%s'", section)
	}

	// Handle sections that modify collections outside of the project ref.
	// Handle errors at the end so that we can still log the project as modified, if applicable.
	catcher := grip.NewBasicCatcher()
	switch section {
	case ProjectPageVariablesSection:
		vars, err := FindOneProjectVars(ctx, projectId)
		if err != nil {
			return errors.Wrapf(err, "finding project vars for project '%s'", projectId)
		}
		if vars == nil {
			return errors.Errorf("project vars for project '%s' not found", projectId)
		}

		err = vars.Clear(ctx)
		if err == nil {
			modified = true
		}
		catcher.Wrapf(err, "defaulting to repo for section '%s'", section)
	case ProjectPagePullRequestsSection, ProjectPageGitTagsSection, ProjectPageMergeQueueSection, ProjectPageCommitChecksSection:
		for _, a := range before.Aliases {
			// remove only internal aliases; any alias without these labels is a patch alias
			if slices.Contains(evergreen.InternalAliases, a.Alias) {
				err = RemoveProjectAlias(ctx, projectId, a.ID.Hex())
				if err == nil {
					modified = true // track if any aliases here were correctly modified so we can log the changes
				}
				catcher.Add(err)
			}
		}
	case ProjectPageNotificationsSection:
		// handle subscriptions
		for _, sub := range before.Subscriptions {
			err = event.RemoveSubscription(ctx, sub.ID)
			if err == nil {
				modified = true // track if any subscriptions were correctly modified so we can log the changes
			}
			catcher.Add(err)
		}
	case ProjectPagePatchAliasSection:
		catcher := grip.NewBasicCatcher()
		// remove only patch aliases, i.e. aliases without an Evergreen-internal label
		for _, a := range before.Aliases {
			if !slices.Contains(evergreen.InternalAliases, a.Alias) {
				err = RemoveProjectAlias(ctx, projectId, a.ID.Hex())
				if err == nil {
					modified = true // track if any aliases were correctly modified so we can log the changes
				}
				catcher.Add(err)
			}
		}
	case ProjectPageGithubAppSettingsSection:
		err = DefaultGithubAppCredentialsToRepo(ctx, projectId)
		if err == nil {
			modified = true
		}
		catcher.Wrapf(err, "defaulting to repo for section '%s'", section)
		// also default the permission groups when defaulting to the repo
		_, err = SaveProjectPageForSection(ctx, projectId, nil, ProjectPageGithubPermissionsSection, false)
		catcher.Wrapf(err, "defaulting the github permissions as part of defaulting section '%s'", section)
	}
	if modified {
		catcher.Add(GetAndLogProjectModified(ctx, projectId, userId, false, before))
	}

	return errors.Wrapf(catcher.Resolve(), "defaulting to repo for section '%s'", section)
}

// getBatchTimeForVariant returns the Batch Time to be used for this variant
func (p *ProjectRef) getBatchTimeForVariant(variant *BuildVariant) int {
	val := p.BatchTime
	if variant.BatchTime != nil {
		val = *variant.BatchTime
	}
	return handleBatchTimeOverflow(val)
}

func (p *ProjectRef) getBatchTimeForTask(t *BuildVariantTaskUnit) int {
	val := p.BatchTime
	if t.BatchTime != nil {
		val = *t.BatchTime
	}
	return handleBatchTimeOverflow(val)
}

// BatchTime is in minutes, but it is stored/used internally as
// nanoseconds. We need to cap this value to prevent an
// overflow/wrap around to negative values of time.Duration
func handleBatchTimeOverflow(in int) int {
	if in > maxBatchTime {
		return maxBatchTime
	}
	return in
}

// GetNextCronTime returns the next valid batch time
func GetNextCronTime(baseTime time.Time, cronBatchTime string) (time.Time, error) {
	sched, err := getCronParserSchedule(cronBatchTime)
	if err != nil {
		return time.Time{}, err
	}
	return sched.Next(baseTime), nil
}

func getCronParserSchedule(cronStr string) (cron.Schedule, error) {
	if strings.HasPrefix(cronStr, intervalPrefix) {
		return nil, errors.Errorf("cannot use interval '%s' in cron '%s'", intervalPrefix, cronStr)
	}
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.DowOptional | cron.Descriptor)
	sched, err := parser.Parse(cronStr)
	if err != nil {
		return nil, errors.Wrapf(err, "parsing cron '%s'", cronStr)
	}
	return sched, nil
}

// GetActivationTimeForVariant returns the time at which this variant should
// next be activated. The variant is not activated if cron/batchtime/activation isn't set for the version
// and the paths are filtered. The version create time is used to determine the next
// activation time, except in situations where using the version create time
// would produce conflicts such as duplicate cron runs.
func (p *ProjectRef) GetActivationTimeForVariant(ctx context.Context, variant *BuildVariant, variantPathsFiltered bool, versionCreateTime time.Time, now time.Time) (time.Time, error) {
	// if we don't want to activate the build, set batchtime to the zero time
	if !utility.FromBoolTPtr(variant.Activate) {
		return utility.ZeroTime, nil
	}
	if variant.CronBatchTime != "" {
		// Prefer to schedule the cron activation time based on version create
		// time.
		proposedCron, err := GetNextCronTime(versionCreateTime, variant.CronBatchTime)
		if err != nil {
			return time.Time{}, errors.Wrap(err, "getting next cron time")
		}
		isValidCron, err := p.isValidBVCron(ctx, variant, proposedCron, now)
		if err != nil {
			return time.Time{}, errors.Wrapf(err, "checking if proposed cron %s for variant '%s' is valid", proposedCron.String(), variant.Name)
		}
		if isValidCron {
			return proposedCron, nil
		}

		// If the cron is scheduled too far in the past or will conflict with
		// another cron activation, skip it and run the cron in the future
		// instead.
		return GetNextCronTime(now, variant.CronBatchTime)
	}

	// If the variant doesn't have batchtime, consider higher priority activation statuses before evaluating based on project batchtime.
	if variant.BatchTime == nil {
		// If activated explicitly set to true, then we want to just activate now.
		if utility.FromBoolPtr(variant.Activate) {
			return now, nil
		}
		// If the variant should be ignored due to path filtering, don't activate.
		if variantPathsFiltered {
			return utility.ZeroTime, nil
		}
	}

	lastActivated, err := VersionFindOne(ctx, VersionByLastVariantActivation(p.Id, variant.Name).WithFields(VersionBuildVariantsKey))
	if err != nil {
		return time.Time{}, errors.Wrap(err, "finding version")
	}

	if lastActivated == nil {
		return versionCreateTime, nil
	}

	if _, err := lastActivated.GetBuildVariants(ctx); err != nil {
		return time.Time{}, errors.Wrap(err, "getting build variant info for version")
	}
	// find matching activated build variant
	for _, buildStatus := range lastActivated.BuildVariants {
		if buildStatus.BuildVariant != variant.Name || !buildStatus.Activated {
			continue
		}
		if !buildStatus.ActivateAt.IsZero() {
			return buildStatus.ActivateAt.Add(time.Minute * time.Duration(p.getBatchTimeForVariant(variant))), nil
		}
	}

	return versionCreateTime, nil
}

// CheckAndUpdateAutoRestartLimit checks if auto restarting a task for a project is allowed given
// the global per-project daily auto restarting limit, and updates relevant timestamp and counter used
// to track the project's usage.
func (p *ProjectRef) CheckAndUpdateAutoRestartLimit(ctx context.Context, maxDailyAutoRestarts int) error {
	if maxDailyAutoRestarts == 0 {
		return nil
	}
	var update bson.M
	// If the last time the project auto restarted a task was within the day, increment the number
	// of auto restarted tasks counter, erroring if the global limit is breached.
	if util.TimeIsWithinLastDay(p.LastAutoRestartedTaskAt) {
		update = bson.M{
			"$set": bson.M{projectRefLastAutoRestartedTaskAtKey: p.NumAutoRestartedTasks + 1},
		}
		if 1+p.NumAutoRestartedTasks >= maxDailyAutoRestarts {
			now := time.Now()
			hoursRemaining := 24 - int(now.Sub(p.LastAutoRestartedTaskAt).Hours())
			return errors.Errorf("project '%s' has auto-restarted %d out of %d allowed tasks in the past day, limit refreshes in %d hour(s)", p.Id, p.NumAutoRestartedTasks, maxDailyAutoRestarts, hoursRemaining)
		}
	} else {
		// Otherwise, if the project has not automatically restarted any tasks within the past day, reset the timestamp to now,
		// and reset the number of auto restarted tasks to 1.
		update = bson.M{
			"$set": bson.M{
				projectRefNumAutoRestartedTasksKey:   1,
				projectRefLastAutoRestartedTaskAtKey: time.Now(),
			},
		}
	}
	return errors.Wrap(db.Update(ctx, ProjectRefCollection, bson.M{ProjectRefIdKey: p.Id}, update), "updating project's auto-restart limit")
}

const CronActiveRange = 5 * time.Minute

// isActiveCronTimeRange checks that the proposed cron should activate now or
// has already activated very recently.
func (p *ProjectRef) isActiveCronTimeRange(proposedCron time.Time, now time.Time) bool {
	return !proposedCron.Before(now.Add(-CronActiveRange))
}

// isValidBVCron checks is a build variant cron is valid.
func (p *ProjectRef) isValidBVCron(ctx context.Context, bv *BuildVariant, proposedCron time.Time, now time.Time) (bool, error) {
	return p.isValidCron(ctx, proposedCron, now, func(mostRecentCommit *Version) bool {
		for _, bvStatus := range mostRecentCommit.BuildVariants {
			if bvStatus.BuildVariant != bv.Name {
				continue
			}

			return p.isActiveCronTimeRange(bvStatus.ActivateAt, now)
		}
		return false
	})
}

// isValidBVCron checks if a proposed time to activate a cron. A cron scheduled
// to activate in the future is always valid, but if the cron is scheduled to
// run in the past, that mean it will run immediately. Crons scheduled for the
// past are only valid if they've recently passed the proposed cron time and
// there's no conflicting cron that will activate or has already activated.
func (p *ProjectRef) isValidCron(ctx context.Context, proposedCron time.Time, now time.Time, isDuplicateCron func(mostRecentCommit *Version) bool) (bool, error) {
	if !p.isActiveCronTimeRange(proposedCron, now) {
		return false, nil
	}

	// Cron is scheduled in the past (i.e. it will activate immediately), but
	// it's within the allowed delay. Check that no other conflicting cron was
	// already scheduled to activate in that delay period - if there is a cron
	// that is activated/will activate soon, then this cron conflicts and is
	// therefore invalid.
	mostRecentCommit, err := VersionFindOne(ctx, VersionByMostRecentNonIgnored(p.Id, now))
	if err != nil {
		return false, errors.Wrap(err, "getting most recent commit version")
	}
	if mostRecentCommit == nil {
		return true, nil
	}
	if _, err := mostRecentCommit.GetBuildVariants(ctx); err != nil {
		return false, errors.Wrap(err, "getting build variant info for version")
	}

	return !isDuplicateCron(mostRecentCommit), nil
}

// GetActivationTimeForTask returns the time at which this task should next be
// activated. The version create time is used to determine the next activation
// time, except in situations where using the version create time would produce
// conflicts such as duplicate cron runs.
func (p *ProjectRef) GetActivationTimeForTask(ctx context.Context, t *BuildVariantTaskUnit, versionCreateTime time.Time, now time.Time) (time.Time, error) {
	// if we don't want to activate the task, set batchtime to the zero time
	if !utility.FromBoolTPtr(t.Activate) || t.IsDisabled() {
		return utility.ZeroTime, nil
	}
	if t.CronBatchTime != "" {
		// Prefer to schedule the cron activation time based on the version
		// create time.
		proposedCron, err := GetNextCronTime(versionCreateTime, t.CronBatchTime)
		if err != nil {
			return time.Time{}, errors.Wrap(err, "getting next cron time")
		}
		isValidCron, err := p.isValidTaskCron(ctx, t, proposedCron, now)
		if err != nil {
			return time.Time{}, errors.Wrapf(err, "checking if proposed cron %s for task '%s' in build variant '%s' is valid", proposedCron.String(), t.Name, t.Variant)
		}
		if isValidCron {
			return proposedCron, nil
		}

		// If the cron is scheduled too far in the past or will conflict with
		// another cron activation, skip it and run the cron in the future
		// instead.
		return GetNextCronTime(now, t.CronBatchTime)
	}
	// If activated explicitly set to true and we don't have batchtime, then we want to just activate now
	if utility.FromBoolPtr(t.Activate) && t.BatchTime == nil {
		return time.Now(), nil
	}

	lastActivated, err := findLastActivatedTaskBatchTime(ctx, p.Id, t.Variant, t.Name)
	if err != nil {
		return versionCreateTime, errors.Wrapf(err, "finding last activated batchtime task '%s' in build variant '%s'", t.Name, t.Variant)
	}
	if lastActivated == nil {
		return versionCreateTime, nil
	}
	return lastActivated.ActivateAt.Add(time.Minute * time.Duration(p.getBatchTimeForTask(t))), nil
}

// findLastActivatedTaskBatchTime returns the batchtime task status for the
// given build variant and task from the most recent version in which that task
// was activated, or nil if there is no such version.
func findLastActivatedTaskBatchTime(ctx context.Context, projectID, bvName, taskName string) (*BatchTimeTaskStatus, error) {
	// In newer versions, task batchtime info is stored in a separate
	// collection.
	bt, err := VersionTaskBatchTimesFindByLastTaskActivation(ctx, projectID, bvName, taskName)
	if err != nil {
		return nil, errors.Wrap(err, "finding batchtime task activation")
	}
	// In the legacy case, versions may still have task batchtime stored
	// directly in the version doc, so check for that as well.
	var minOrder int
	if bt != nil {
		minOrder = bt.Order
	}
	v, err := findVersionByLastTaskActivation(ctx, projectID, bvName, taskName, minOrder)
	if err != nil {
		return nil, errors.Wrap(err, "finding batchtime task activation")
	}

	if v != nil && (bt == nil || v.RevisionOrderNumber >= bt.Order) {
		// The last activated task is in a version that has the legacy batchtime
		// task status stored in the version doc, so return that.
		return batchTimeTaskStatusFor(v.BuildVariants, bvName, taskName), nil
	}

	if bt == nil {
		return nil, nil
	}

	return batchTimeTaskStatusFor(versionBuildVariantsFromTaskBatchTimes(bt.BuildVariants), bvName, taskName), nil
}

func versionBuildVariantsFromTaskBatchTimes(bt []BuildVariantTaskBatchTime) []VersionBuildStatus {
	buildStatuses := make([]VersionBuildStatus, len(bt))
	for i, v := range bt {
		buildStatuses[i] = VersionBuildStatus{
			BuildVariant:   v.BuildVariant,
			BatchTimeTasks: v.BatchTimeTasks,
		}
	}
	return buildStatuses
}

func batchTimeTaskStatusFor(buildStatuses []VersionBuildStatus, bvName, taskName string) *BatchTimeTaskStatus {
	for _, bs := range buildStatuses {
		if bs.BuildVariant != bvName {
			continue
		}
		for _, ts := range bs.BatchTimeTasks {
			if ts.TaskName == taskName {
				return &ts
			}
		}
	}
	return nil
}

// isValidBVCron checks is a build variant cron is valid.
func (p *ProjectRef) isValidTaskCron(ctx context.Context, bvtu *BuildVariantTaskUnit, proposedCron time.Time, now time.Time) (bool, error) {
	return p.isValidCron(ctx, proposedCron, now, func(mostRecentCommit *Version) bool {
		for _, bvStatus := range mostRecentCommit.BuildVariants {
			if bvStatus.BuildVariant != bvtu.Variant {
				continue
			}

			for _, taskStatus := range bvStatus.BatchTimeTasks {
				if taskStatus.TaskName != bvtu.Name {
					continue
				}

				return p.isActiveCronTimeRange(taskStatus.ActivateAt, now)
			}
		}
		return false
	})
}

// GetGithubProjectConflicts returns any potential conflicts; i.e. regardless of whether or not
// p has something enabled, returns the project identifiers that it _would_ conflict with if it did.
func (p *ProjectRef) GetGithubProjectConflicts(ctx context.Context) (GithubProjectConflicts, error) {
	res := GithubProjectConflicts{}
	// return early for projects that don't need to consider conflicts
	if p.Owner == "" || p.Repo == "" || p.Branch == "" {
		return res, nil
	}

	matchingProjects, err := FindMergedEnabledProjectRefsByRepoAndBranch(ctx, p.Owner, p.Repo, p.Branch)
	if err != nil {
		return res, errors.Wrap(err, "getting conflicting projects")
	}

	for _, conflictingRef := range matchingProjects {
		// If this is the same project ref or the potentially conflicting ref is going to inherit
		// from this ref it is not comflicting.
		if conflictingRef.Id == p.Id || conflictingRef.RepoRefId == p.Id {
			continue
		}
		if conflictingRef.IsPRTestingEnabled() {
			res.PRTestingIdentifiers = append(res.PRTestingIdentifiers, conflictingRef.Identifier)
		}
		if conflictingRef.CommitQueue.IsEnabled() {
			res.CommitQueueIdentifiers = append(res.CommitQueueIdentifiers, conflictingRef.Identifier)
		}
		if conflictingRef.IsGithubChecksEnabled() {
			res.CommitCheckIdentifiers = append(res.CommitCheckIdentifiers, conflictingRef.Identifier)
		}
	}
	return res, nil
}

// shouldValidateOwnerRepoLimit checks new projects, previously disabled projects, and projects whose owner or repo
// changed, unless the new owner/repo is exempt from the per-repo limit.
func shouldValidateOwnerRepoLimit(isNewProject bool, config *evergreen.Settings, originalMergedRef, mergedRefToValidate *ProjectRef) bool {
	return (isNewProject || !originalMergedRef.Enabled ||
		originalMergedRef.Owner != mergedRefToValidate.Owner || originalMergedRef.Repo != mergedRefToValidate.Repo) &&
		!config.ProjectCreation.IsExceptionToRepoLimit(mergedRefToValidate.Owner, mergedRefToValidate.Repo)
}

// ValidateEnabledProjectsLimit takes the original and new merged project refs and validates the per-repo
// project limit, assuming the given project is going to be enabled.
// Returns a status code and error if the project's owner/repo is already at its limit of enabled projects.
func ValidateEnabledProjectsLimit(ctx context.Context, config *evergreen.Settings, originalMergedRef, mergedRefToValidate *ProjectRef) (int, error) {
	if config.ProjectCreation.RepoProjectLimit == 0 {
		return http.StatusOK, nil
	}

	isNewProject := originalMergedRef == nil
	if !shouldValidateOwnerRepoLimit(isNewProject, config, originalMergedRef, mergedRefToValidate) {
		return http.StatusOK, nil
	}

	enabledOwnerRepoProjects, err := GetNumberOfEnabledProjectsForOwnerRepo(ctx, mergedRefToValidate.Owner, mergedRefToValidate.Repo)
	if err != nil {
		return http.StatusInternalServerError, errors.Wrapf(err, "getting number of projects for '%s/%s'", mergedRefToValidate.Owner, mergedRefToValidate.Repo)
	}
	if enabledOwnerRepoProjects >= config.ProjectCreation.RepoProjectLimit {
		return http.StatusBadRequest, errors.Errorf("enabled project limit of %d reached for '%s/%s'", config.ProjectCreation.RepoProjectLimit, mergedRefToValidate.Owner, mergedRefToValidate.Repo)
	}
	return http.StatusOK, nil
}

// ValidateProjectRefAndSetDefaults validates the project ref and sets default values.
// Should only be called on enabled project refs or repo refs.
func (p *ProjectRef) ValidateOwnerAndRepo(validOrgs []string) error {
	// verify input and webhooks
	if p.Owner == "" || p.Repo == "" {
		return errors.New("no owner/repo specified")
	}

	return validateOwner(p.Owner, validOrgs)
}

func validateOwner(owner string, validOrgs []string) error {
	if len(validOrgs) > 0 && !slices.Contains(validOrgs, owner) {
		return errors.New("owner not authorized")
	}
	return nil
}

const (
	// DebugExternalIDPrefix is the prefix Evergreen puts on the AssumeRole
	// external ID for user-initiated role assumptions.
	DebugExternalIDPrefix = "debug-"
	// UntrackedExternalIDPrefix is the prefix Evergreen puts on the
	// AssumeRole external ID for untracked (repo-based) branches.
	UntrackedExternalIDPrefix = "untracked-"
)

// reservedProjectIDPrefixes are the prefixes Evergreen puts on AssumeRole
// external IDs before the project ID. Project IDs must not start with one of
// them; identifiers never appear in external IDs.
var reservedProjectIDPrefixes = []string{DebugExternalIDPrefix, UntrackedExternalIDPrefix}

// ValidateReservedProjectIDPrefix returns an error if the given project ID
// starts with a reserved prefix. The check is case-insensitive.
func ValidateReservedProjectIDPrefix(id string) error {
	lowerID := strings.ToLower(id)
	for _, prefix := range reservedProjectIDPrefixes {
		if strings.HasPrefix(lowerID, prefix) {
			return fmt.Errorf("project ID '%s' cannot start with reserved prefix '%s'", id, prefix)
		}
	}
	return nil
}

// projectIDRegexp matches the characters allowed in a project ID/identifier:
// RFC-3986 unreserved characters (https://www.rfc-editor.org/rfc/rfc3986#section-2.3),
// plus parentheses and spaces for backward compatibility.
var projectIDRegexp = regexp.MustCompile(`^[0-9a-zA-Z-._~\(\) ]+$`)

// ValidProjectIdentifier reports whether the identifier is safe to use in file
// paths and URLs: only allowed characters, and never empty or a dot-only name.
func ValidProjectIdentifier(identifier string) bool {
	return identifier != "." && identifier != ".." && projectIDRegexp.MatchString(identifier)
}

func (p *ProjectRef) ValidateIdentifier(ctx context.Context) error {
	// The identifier names files in tooling like "admin all-configs", so it must not contain path separators.
	if !ValidProjectIdentifier(p.Identifier) {
		return errors.Errorf("identifier '%s' contains invalid characters", p.Identifier)
	}
	if p.Id == p.Identifier { // we already know the id is unique
		return nil
	}
	count, err := CountProjectRefsWithIdentifier(ctx, p.Identifier)
	if err != nil {
		return errors.Wrap(err, "counting other project refs")
	}
	if count > 0 {
		return errors.New("identifier cannot match another project's identifier")
	}
	return nil
}

// RemoveAdminFromProjects removes a user from all Admin slices of every project and repo
func RemoveAdminFromProjects(ctx context.Context, toDelete string) error {
	projectUpdate := bson.M{
		"$pull": bson.M{
			ProjectRefAdminsKey: toDelete,
		},
	}
	repoUpdate := bson.M{
		"$pull": bson.M{
			RepoRefAdminsKey: toDelete,
		},
	}

	catcher := grip.NewBasicCatcher()
	_, err := db.UpdateAll(ctx, ProjectRefCollection, bson.M{ProjectRefAdminsKey: bson.M{"$ne": nil}}, projectUpdate)
	catcher.Wrap(err, "updating projects")
	_, err = db.UpdateAll(ctx, RepoRefCollection, bson.M{RepoRefAdminsKey: bson.M{"$ne": nil}}, repoUpdate)
	catcher.Wrap(err, "updating repos")
	return catcher.Resolve()
}

func (p *ProjectRef) MakeRestricted(ctx context.Context) error {
	rm := evergreen.GetEnvironment().RoleManager()
	// remove from the unrestricted branch project scope (if it exists)
	if p.UseRepoSettings() {
		scopeId := GetUnrestrictedBranchProjectsScope(p.RepoRefId)
		if err := rm.RemoveResourceFromScope(ctx, scopeId, p.Id); err != nil {
			return errors.Wrap(err, "removing resource from unrestricted branches scope")
		}
	}

	if err := rm.RemoveResourceFromScope(ctx, evergreen.UnrestrictedProjectsScope, p.Id); err != nil {
		return errors.Wrapf(err, "removing project '%s' from list of unrestricted projects", p.Id)
	}
	if err := rm.AddResourceToScope(ctx, evergreen.RestrictedProjectsScope, p.Id); err != nil {
		return errors.Wrapf(err, "adding project '%s' to list of restricted projects", p.Id)
	}

	return nil
}

func (p *ProjectRef) MakeUnrestricted(ctx context.Context) error {
	rm := evergreen.GetEnvironment().RoleManager()
	// remove from the unrestricted branch project scope (if it exists)
	if p.UseRepoSettings() {
		scopeId := GetUnrestrictedBranchProjectsScope(p.RepoRefId)
		if err := rm.AddResourceToScope(ctx, scopeId, p.Id); err != nil {
			return errors.Wrap(err, "adding resource to unrestricted branches scope")
		}
	}

	if err := rm.RemoveResourceFromScope(ctx, evergreen.RestrictedProjectsScope, p.Id); err != nil {
		return errors.Wrapf(err, "removing project '%s' from list of restricted projects", p.Id)
	}
	if err := rm.AddResourceToScope(ctx, evergreen.UnrestrictedProjectsScope, p.Id); err != nil {
		return errors.Wrapf(err, "adding project '%s' to list of unrestricted projects", p.Id)
	}
	return nil
}

// UpdateAdminRoles returns true if any admins have been modified/removed, regardless of errors.
func (p *ProjectRef) UpdateAdminRoles(ctx context.Context, toAdd, toRemove []string) (bool, error) {
	if len(toAdd) == 0 && len(toRemove) == 0 {
		return false, nil
	}
	rm := evergreen.GetEnvironment().RoleManager()
	role, err := rm.FindRoleWithPermissions(ctx, evergreen.ProjectResourceType, []string{p.Id}, adminPermissions)
	if err != nil {
		return false, errors.Wrap(err, "finding role with admin permissions")
	}
	if role == nil {
		return false, errors.Errorf("no admin role for project '%s' found", p.Id)
	}

	catcher := grip.NewBasicCatcher()
	for _, addedUser := range toAdd {
		adminUser, err := user.FindOneById(ctx, addedUser)
		if err != nil {
			catcher.Wrapf(err, "finding user '%s'", addedUser)
			p.removeFromAdminsList(addedUser)
			continue
		}
		if adminUser == nil {
			catcher.Errorf("no user '%s' found", addedUser)
			p.removeFromAdminsList(addedUser)
			continue
		}
		if err = adminUser.AddRole(ctx, role.ID); err != nil {
			catcher.Wrapf(err, "adding role '%s' to user '%s'", role.ID, addedUser)
			p.removeFromAdminsList(addedUser)
			continue
		}
	}
	for _, removedUser := range toRemove {
		adminUser, err := user.FindOneById(ctx, removedUser)
		if err != nil {
			catcher.Wrapf(err, "finding user '%s'", removedUser)
			continue
		}
		if adminUser == nil {
			continue
		}

		if err = adminUser.RemoveRole(ctx, role.ID); err != nil {
			catcher.Wrapf(err, "removing role '%s' from user '%s'", role.ID, removedUser)
			p.Admins = append(p.Admins, removedUser)
			continue
		}
	}
	return true, errors.Wrap(catcher.Resolve(), "updating some admin roles")
}

func (p *ProjectRef) removeFromAdminsList(user string) {
	for i, name := range p.Admins {
		if name == user {
			p.Admins = append(p.Admins[:i], p.Admins[i+1:]...)
		}
	}
}

func (p *ProjectRef) AuthorizedForGitTag(ctx context.Context, githubUser, owner, repo string) bool {
	if slices.Contains(p.GitTagAuthorizedUsers, githubUser) {
		return true
	}
	// check if user has permissions with mana before asking github about the teams
	u, err := user.FindByGithubName(ctx, githubUser)
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message": "error checking if user is authorized for git tag",
			"source":  "github hook",
		}))
	}
	if u != nil {
		hasPermission := u.HasPermission(ctx, gimlet.PermissionOpts{
			Resource:      p.Id,
			ResourceType:  evergreen.ProjectResourceType,
			Permission:    evergreen.PermissionGitTagVersions,
			RequiredLevel: evergreen.GitTagVersionsCreate.Value,
		})
		if hasPermission {
			return true
		}
	}

	return thirdparty.IsUserInGithubTeam(ctx, p.GitTagAuthorizedTeams, p.Owner, githubUser, owner, repo)
}

// GetProjectSetupCommands returns jasper commands for the project's configuration commands
// Stderr/Stdin are passed through to the commands as well as Stdout, when opts.Quiet is false
// The commands' working directories may not exist and need to be created before running the commands
func (p *ProjectRef) GetProjectSetupCommands(ctx context.Context, opts apimodels.WorkstationSetupCommandOptions) ([]*jasper.Command, error) {
	if len(p.WorkstationConfig.SetupCommands) == 0 && !p.WorkstationConfig.ShouldGitClone() {
		return nil, errors.Errorf("no setup commands configured for project '%s'", p.Id)
	}

	baseDir := filepath.Join(opts.Directory, p.Id)
	cmds := []*jasper.Command{}

	if p.WorkstationConfig.ShouldGitClone() {
		args := []string{"git", "clone", "-b", p.Branch, fmt.Sprintf("https://github.com/%s/%s.git", p.Owner, p.Repo), opts.Directory}
		cmd := jasper.NewCommand().Add(args).
			SetErrorWriter(utility.NopWriteCloser(os.Stderr)).
			Prerequisite(func() bool {
				grip.Info(ctx, message.Fields{
					"directory": opts.Directory,
					"command":   strings.Join(args, " "),
					"op":        "repo clone",
					"project":   p.Id,
				})

				return !opts.DryRun
			})

		if !opts.Quiet {
			cmd = cmd.SetOutputWriter(utility.NopWriteCloser(os.Stdout))
		}

		cmds = append(cmds, cmd)

	}

	for idx, obj := range p.WorkstationConfig.SetupCommands {
		dir := baseDir
		if obj.Directory != "" {
			dir = filepath.Join(dir, obj.Directory)
		}

		// avoid logging the final value of obj
		commandNumber := idx + 1
		cmdString := obj.Command

		cmd := jasper.NewCommand().Directory(dir).SetErrorWriter(utility.NopWriteCloser(os.Stderr)).SetInput(os.Stdin).
			Append(obj.Command).
			Prerequisite(func() bool {
				grip.Info(ctx, message.Fields{
					"directory":      dir,
					"command":        cmdString,
					"command_number": commandNumber,
					"op":             "setup command",
					"project":        p.Id,
				})

				return !opts.DryRun
			})
		if !opts.Quiet {
			cmd = cmd.SetOutputWriter(utility.NopWriteCloser(os.Stdout))
		}
		cmds = append(cmds, cmd)
	}

	return cmds, nil
}

func getNextRunTime(baseTime time.Time, definition *PeriodicBuildDefinition) (time.Time, error) {
	var nextRunTime time.Time
	var err error
	if definition.IntervalHours > 0 {
		nextRunTime = baseTime.Add(time.Duration(definition.IntervalHours) * time.Hour)
	} else {
		nextRunTime, err = GetNextCronTime(baseTime, definition.Cron)
		if err != nil {
			return time.Time{}, errors.Wrap(err, "getting next run time with cron")
		}
	}
	return nextRunTime, nil
}

// UpdateNextPeriodicBuild updates the periodic build run time for either the project
// or repo ref depending on where it's defined.
func UpdateNextPeriodicBuild(ctx context.Context, projectId string, definition *PeriodicBuildDefinition) error {
	baseTime := definition.NextRunTime
	if utility.IsZeroTime(baseTime) {
		baseTime = time.Now()
	}
	nextRunTime, err := getNextRunTime(baseTime, definition)
	if err != nil {
		return errors.Wrap(err, "updating next run time")
	}
	now := time.Now()
	// If the nextRunTime is still in the past, bring its base time up to present and re-calculate it.
	// This could happen if the periodic build's pre-existing next run time is in the past.
	if now.After(nextRunTime) {
		grip.Warning(ctx, message.Fields{
			"message":    "next run time is in the past, resetting to current time",
			"project":    projectId,
			"definition": definition.ID,
		})
		nextRunTime, err = getNextRunTime(now, definition)
		if err != nil {
			return errors.Wrap(err, "updating next run time")
		}
	}
	// Get the branch project on its own so we can determine where to update the run time.
	projectRef, err := FindBranchProjectRef(ctx, projectId)
	if err != nil {
		return errors.Wrap(err, "finding branch project")
	}
	if projectRef == nil {
		return errors.Errorf("project '%s' not found", projectId)
	}

	collection := ProjectRefCollection
	buildsKey := projectRefPeriodicBuildsKey
	documentIdKey := ProjectRefIdKey
	idToUpdate := projectRef.Id

	// If periodic builds aren't defined for the project, see if it's part of the repo and update there instead.
	if projectRef.PeriodicBuilds == nil && projectRef.UseRepoSettings() {
		repoRef, err := FindOneRepoRef(ctx, projectRef.RepoRefId)
		if err != nil {
			return err
		}
		if repoRef == nil {
			return errors.Errorf("repo '%s' not found", projectRef.RepoRefId)
		}
		for _, d := range repoRef.PeriodicBuilds {
			if d.ID == definition.ID {
				collection = RepoRefCollection
				buildsKey = RepoRefPeriodicBuildsKey
				documentIdKey = RepoRefIdKey
				idToUpdate = projectRef.RepoRefId
			}
		}
	}

	filter := bson.M{
		documentIdKey: idToUpdate,
		buildsKey: bson.M{
			"$elemMatch": bson.M{
				"id": definition.ID,
			},
		},
	}
	update := bson.M{
		"$set": bson.M{
			bsonutil.GetDottedKeyName(buildsKey, "$", "next_run_time"): nextRunTime,
		},
	}

	res, err := evergreen.GetEnvironment().DB().Collection(collection).UpdateOne(ctx,
		filter,
		update,
	)
	if err != nil {
		return errors.Wrapf(err, "updating task")
	}
	if res.MatchedCount == 0 {
		return errors.Errorf("periodic build definition '%s' on project '%s' not found", definition.ID, idToUpdate)
	}
	if res.UpsertedCount+res.ModifiedCount == 0 {
		return errors.Errorf("periodic build definition '%s' on project '%s' was not updated", definition.ID, idToUpdate)
	}
	return nil
}

func (p *ProjectRef) CommitQueueIsOn() error {
	catcher := grip.NewBasicCatcher()
	if !p.Enabled {
		catcher.Add(errors.Errorf("project '%s' is disabled", p.Id))
	}
	if p.IsPatchingDisabled() {
		catcher.Add(errors.Errorf("patching is disabled for project '%s'", p.Id))
	}
	if !p.CommitQueue.IsEnabled() {
		catcher.Add(errors.Errorf("commit queue is disabled for project '%s'", p.Id))
	}

	return catcher.Resolve()
}

// RedactSecrets clears out sensitive fields.
func (p *ProjectRef) RedactSecrets() {
	p.TaskAnnotationSettings = evergreen.AnnotationsSettings{}
	p.WorkstationConfig = WorkstationConfig{}
}

func GetProjectRefForTask(ctx context.Context, taskId string) (*ProjectRef, error) {
	t, err := task.FindOneId(ctx, taskId)
	if err != nil {
		return nil, errors.Wrapf(err, "finding task '%s'", taskId)
	}
	if t == nil {
		return nil, errors.Errorf("task '%s' not found", taskId)
	}
	pRef, err := FindMergedProjectRef(ctx, t.Project, t.Version, true)
	if err != nil {
		return nil, errors.Wrapf(err, "getting project '%s'", t.Project)
	}
	if pRef == nil {
		return nil, errors.Errorf("project ref '%s' doesn't exist", t.Project)
	}
	return pRef, nil
}

func GetSetupScriptForTask(ctx context.Context, taskId string) (string, error) {
	pRef, err := GetProjectRefForTask(ctx, taskId)
	if err != nil {
		return "", errors.Wrap(err, "getting project")
	}

	if pRef.SpawnHostScriptPath == "" {
		return "", nil
	}
	ghAppAuth, err := pRef.GetGitHubAppAuthForAPI(ctx)
	grip.Warning(ctx, message.WrapError(err, message.Fields{
		"message":    "errored while attempting to get GitHub app for API, will fall back to using Evergreen-internal app",
		"project_id": pRef.Id,
	}))
	fileContents, err := thirdparty.GetGitHubFileContent(ctx, pRef.Owner, pRef.Repo, pRef.Branch, pRef.SpawnHostScriptPath, "", ghAppAuth, true)
	if err != nil {
		return "", errors.Wrapf(err, "fetching spawn host script for project '%s' at path '%s'", pRef.Identifier, pRef.SpawnHostScriptPath)
	}

	return string(fileContents), nil
}

func (t *TriggerDefinition) Validate(ctx context.Context, downstreamProject string) error {
	upstreamProject, err := FindBranchProjectRef(ctx, t.Project)
	if err != nil {
		return errors.Wrapf(err, "finding upstream project '%s'", t.Project)
	}
	if upstreamProject == nil {
		return errors.Errorf("project '%s' not found", t.Project)
	}
	if upstreamProject.Id == downstreamProject {
		return errors.New("a project cannot trigger itself")
	}

	// should be saved using its ID, in case the user used the project's identifier
	t.Project = upstreamProject.Id
	if t.Level != ProjectTriggerLevelBuild && t.Level != ProjectTriggerLevelTask && t.Level != evergreen.ProjectTriggerLevelPush {
		return errors.Errorf("invalid level: %s", t.Level)
	}
	if t.Status != "" && t.Status != evergreen.TaskFailed && t.Status != evergreen.TaskSucceeded {
		return errors.Errorf("invalid status: %s", t.Status)
	}
	_, regexErr := regexp.Compile(t.BuildVariantRegex)
	if regexErr != nil {
		return errors.Wrapf(regexErr, "invalid variant regex '%s'", t.BuildVariantRegex)
	}
	_, regexErr = regexp.Compile(t.TaskRegex)
	if regexErr != nil {
		return errors.Wrapf(regexErr, "invalid task regex '%s'", t.TaskRegex)
	}
	if t.ConfigFile == "" {
		return errors.New("must provide a config file")
	}
	if t.DefinitionID == "" {
		t.DefinitionID = utility.RandomString()
	}
	return nil
}

var validTriggerStatuses = []string{"", AllStatuses, evergreen.VersionSucceeded, evergreen.VersionFailed}

func ValidateTriggerDefinition(ctx context.Context, definition patch.PatchTriggerDefinition, parentProject string) (patch.PatchTriggerDefinition, error) {
	if definition.ChildProject == parentProject {
		return definition, errors.New("a project cannot trigger itself")
	}

	childProjectId, err := GetIdForProject(ctx, definition.ChildProject)
	if err != nil {
		return definition, errors.Wrapf(err, "finding child project '%s'", definition.ChildProject)
	}

	if !slices.Contains(validTriggerStatuses, definition.Status) {
		return definition, errors.Errorf("invalid status: %s", definition.Status)
	}

	var requiredLabels []string
	for _, label := range definition.RequiredLabels {
		label = strings.TrimSpace(label)
		if label == "" {
			return definition, errors.New("required labels cannot be blank")
		}
		requiredLabels = append(requiredLabels, label)
	}
	definition.RequiredLabels = requiredLabels

	// ChildProject should be saved using its ID, in case the user used the project's Identifier
	definition.ChildProject = childProjectId

	for _, specifier := range definition.TaskSpecifiers {
		if (specifier.VariantRegex != "" || specifier.TaskRegex != "") && specifier.PatchAlias != "" {
			return definition, errors.New("can't specify both a regex set and a patch alias")
		}

		if specifier.PatchAlias == "" && (specifier.TaskRegex == "" || specifier.VariantRegex == "") {
			return definition, errors.New("must specify either a patch alias or a complete regex set")
		}

		if specifier.VariantRegex != "" {
			_, regexErr := regexp.Compile(specifier.VariantRegex)
			if regexErr != nil {
				return definition, errors.Wrapf(regexErr, "invalid variant regex '%s'", specifier.VariantRegex)
			}
		}

		if specifier.TaskRegex != "" {
			_, regexErr := regexp.Compile(specifier.TaskRegex)
			if regexErr != nil {
				return definition, errors.Wrapf(regexErr, "invalid task regex '%s'", specifier.TaskRegex)
			}
		}

		if specifier.PatchAlias != "" {
			var aliases []ProjectAlias
			aliases, err = FindAliasInProjectRepoOrConfig(ctx, definition.ChildProject, specifier.PatchAlias)
			if err != nil {
				return definition, errors.Wrap(err, "fetching aliases for project")
			}
			if len(aliases) == 0 {
				return definition, errors.Errorf("patch alias '%s' is not defined for project '%s'", specifier.PatchAlias, definition.ChildProject)
			}
		}
	}

	return definition, nil
}

func (d *PeriodicBuildDefinition) Validate() error {
	catcher := grip.NewBasicCatcher()
	catcher.NewWhen(d.IntervalHours <= 0 && d.Cron == "", "interval must be a positive integer or cron must be defined")
	catcher.NewWhen(d.IntervalHours > 0 && d.Cron != "", "can't define both cron and interval")
	catcher.NewWhen(d.ConfigFile == "", "a config file must be specified")
	if d.Cron != "" {
		_, err := getCronParserSchedule(d.Cron)
		catcher.Wrap(err, "parsing cron")
	}

	if d.ID == "" {
		d.ID = utility.RandomString()
	}
	return catcher.Resolve()
}

// IsWebhookConfigured retrieves webhook configuration from the project settings.
func IsWebhookConfigured(ctx context.Context, project string, version string) (evergreen.WebHook, bool, error) {
	projectRef, err := FindMergedProjectRef(ctx, project, version, true)
	if err != nil || projectRef == nil {
		return evergreen.WebHook{}, false, errors.Errorf("finding merged project ref for project '%s'", project)
	}
	webHook := projectRef.TaskAnnotationSettings.FileTicketWebhook
	if webHook.Endpoint != "" {
		return webHook, true, nil
	} else {
		return evergreen.WebHook{}, false, nil
	}
}

// projectRefPipelineForMatchingTrigger is an aggregation pipeline to find projects that are
// 1) explicitly enabled, or that default to the repo which is enabled, and
// 2) they have triggers defined for this project, or they default to the repo, which has a trigger for this project defined.
func projectRefPipelineForMatchingTrigger(project string) []bson.M {
	return []bson.M{
		lookupRepoStep,
		{"$match": bson.M{
			"$and": []bson.M{
				{"$or": []bson.M{
					{ProjectRefEnabledKey: true},
				}},
				{"$or": []bson.M{
					{
						bsonutil.GetDottedKeyName(projectRefTriggersKey, triggerDefinitionProjectKey): project,
					},
					{
						projectRefTriggersKey: nil,
						bsonutil.GetDottedKeyName("repo_ref", RepoRefTriggersKey, triggerDefinitionProjectKey): project,
					},
				}},
			}},
		},
	}
}

var lookupRepoStep = bson.M{"$lookup": bson.M{
	"from":         RepoRefCollection,
	"localField":   ProjectRefRepoRefIdKey,
	"foreignField": RepoRefIdKey,
	"as":           "repo_ref",
}}

// ProjectCanDispatchTask returns a boolean indicating if the task can be
// dispatched based on the project ref's settings and optionally includes a
// particular reason that the task can or cannot be dispatched.
func ProjectCanDispatchTask(pRef *ProjectRef, t *task.Task) (canDispatch bool, reason string) {
	// GitHub PR tasks are still allowed to run for disabled hidden projects.
	if !pRef.Enabled {
		// GitHub PR tasks are still allowed to run for disabled hidden
		// projects.
		if t.Requester == evergreen.GithubPRRequester && pRef.IsHidden() {
			reason = "GitHub PRs are allowed to run tasks for disabled hidden projects"
		} else {
			return false, "project is disabled"
		}
	}

	if pRef.IsDispatchingDisabled() {
		return false, "task dispatching is disabled for its project"
	}

	if t.IsPatchRequest() && pRef.IsPatchingDisabled() {
		return false, "patch testing is disabled for its project"
	}

	return true, reason
}

// GetProjectAdminRole returns the project admin role ID for the given project.
func GetProjectAdminRole(projectId string) string {
	return fmt.Sprintf("admin_project_%s", projectId)
}

// FindProjectRefsWithMergeQueueEnabled returns all enabled project refs with merge queue enabled.
func FindProjectRefsWithMergeQueueEnabled(ctx context.Context) ([]ProjectRef, error) {
	return findProjectRefsQ(
		ctx,
		bson.M{
			ProjectRefEnabledKey: true,
			bsonutil.GetDottedKeyName(projectRefCommitQueueKey, commitQueueEnabledKey): true,
		}, true)
}
