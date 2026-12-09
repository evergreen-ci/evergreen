package model

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model/build"
	"github.com/evergreen-ci/evergreen/model/distro"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
	"go.mongodb.org/mongo-driver/mongo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"gopkg.in/yaml.v2"
)

// UserCanModifyPatch checks if a user has permission to modify a given patch.
func UserCanModifyPatch(ctx context.Context, u *user.DBUser, p patch.Patch) bool {
	if u == nil {
		return false
	}

	if p.Author == u.Username() {
		return true
	}

	if evergreen.PermissionsDisabledForTests() {
		return true
	}

	rm := evergreen.GetEnvironment().RoleManager()
	roles, err := rm.GetRoles(ctx, u.Roles())
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message": "could not get roles for patch ownership check",
			"user":    u.Username(),
		}))
		return false
	}

	checks := []gimlet.PermissionOpts{
		{Resource: evergreen.SuperUserPermissionsID, ResourceType: evergreen.SuperUserResourceType, Permission: evergreen.PermissionAdminSettings, RequiredLevel: evergreen.AdminSettingsEdit.Value},
		{Resource: p.Project, ResourceType: evergreen.ProjectResourceType, Permission: evergreen.PermissionProjectSettings, RequiredLevel: evergreen.ProjectSettingsEdit.Value},
		{Resource: p.Project, ResourceType: evergreen.ProjectResourceType, Permission: evergreen.PermissionPatches, RequiredLevel: evergreen.PatchSubmitAdmin.Value},
	}
	for _, opts := range checks {
		if gimlet.HasPermission(ctx, rm, opts, roles) {
			return true
		}
	}

	// API-only service users originally had patch edit access through PatchSubmit alone
	// (before this ownership check existed), so requiring higher permissions now would
	// break existing automation.
	return u.IsAPIOnly() && gimlet.HasPermission(ctx, rm, gimlet.PermissionOpts{
		Resource:      p.Project,
		ResourceType:  evergreen.ProjectResourceType,
		Permission:    evergreen.PermissionPatches,
		RequiredLevel: evergreen.PatchSubmit.Value,
	}, roles)
}

type TaskVariantPairs struct {
	ExecTasks    TVPairSet
	DisplayTasks TVPairSet
}

// VariantTasksToTVPairs takes a set of variants and tasks (from both the old and new
// request formats) and builds a universal set of pairs
// that can be used to expand the dependency tree.
func VariantTasksToTVPairs(in []patch.VariantTasks) TaskVariantPairs {
	out := TaskVariantPairs{}
	for _, vt := range in {
		for _, t := range vt.Tasks {
			out.ExecTasks = append(out.ExecTasks, TVPair{vt.Variant, t})
		}
		for _, dt := range vt.DisplayTasks {
			out.DisplayTasks = append(out.DisplayTasks, TVPair{vt.Variant, dt.Name})
			for _, et := range dt.ExecTasks {
				out.ExecTasks = append(out.ExecTasks, TVPair{vt.Variant, et})
			}
		}
	}
	return out
}

// TVPairsToVariantTasks takes a list of TVPairs (task/variant pairs), groups the tasks
// for the same variant together under a single list, and returns all the variant groups
// as a set of patch.VariantTasks.
func (tvp *TaskVariantPairs) TVPairsToVariantTasks() []patch.VariantTasks {
	vtMap := map[string]patch.VariantTasks{}
	for _, pair := range tvp.ExecTasks {
		vt := vtMap[pair.Variant]
		vt.Variant = pair.Variant
		vt.Tasks = append(vt.Tasks, pair.TaskName)
		vtMap[pair.Variant] = vt
	}
	for _, dt := range tvp.DisplayTasks {
		variant := vtMap[dt.Variant]
		variant.Variant = dt.Variant
		variant.DisplayTasks = append(variant.DisplayTasks, patch.DisplayTask{Name: dt.TaskName})
		vtMap[dt.Variant] = variant
	}
	vts := []patch.VariantTasks{}
	for _, vt := range vtMap {
		vts = append(vts, vt)
	}
	return vts
}

// ValidateTVPairs checks that all of a set of variant/task pairs exist in a given project.
func ValidateTVPairs(p *Project, in []TVPair) error {
	for _, pair := range in {
		v := p.FindTaskForVariant(pair.TaskName, pair.Variant)
		if v == nil {
			return errors.Errorf("task name '%s' in variant '%s' does not exist", pair.TaskName, pair.Variant)
		}
	}
	return nil
}

// Given a patch version and a list of variant/task pairs, creates the set of new builds that
// do not exist yet out of the set of pairs, and adds tasks for builds which already exist.
func addNewTasksAndBuildsForPatch(ctx context.Context, p *patch.Patch, creationInfo TaskCreationInfo, caller string) error {
	existingBuilds, err := build.Find(ctx, build.ByIds(creationInfo.Version.BuildIds).WithFields(build.IdKey, build.BuildVariantKey, build.CreateTimeKey, build.RequesterKey))
	if err != nil {
		return err
	}
	activatedTasks, activatedDeps, err := addNewBuilds(ctx, creationInfo, existingBuilds)
	if err != nil {
		return errors.Wrap(err, "adding new builds")
	}
	activatedTasksInExistingBuilds, activatedDepsInExistingBuilds, err := addNewTasksToExistingBuilds(ctx, creationInfo, existingBuilds, caller)
	if err != nil {
		return errors.Wrap(err, "adding new tasks")
	}
	err = activateExistingInactiveTasks(ctx, creationInfo, existingBuilds, caller)
	totalActivatedTasks := len(activatedTasks) + len(activatedTasksInExistingBuilds) + len(activatedDeps) + len(activatedDepsInExistingBuilds)
	if totalActivatedTasks > 0 {
		// It's necessary to check if new tasks were actually created because
		// it's valid for a user to reconfigure a patch without changing the
		// patch's tasks at all (e.g. if they just updated the patch
		// description). A patch is only considered reconfigured if new tasks
		// were added.
		if err := p.SetIsReconfigured(ctx, true); err != nil {
			return errors.Wrap(err, "marking patch as reconfigured")
		}
	}
	return errors.Wrap(err, "activating existing inactive tasks")
}

// AddLabelTriggeredTasksForPatch resolves GitHub PR aliases that are now
// applicable due to the given labels, and injects the resulting tasks into the
// existing patch version. Tasks that already exist in the version are skipped.
func AddLabelTriggeredTasksForPatch(ctx context.Context, settings *evergreen.Settings, p *patch.Patch, v *Version, projectRef *ProjectRef, currentLabels []string) error {
	project, _, err := FindAndTranslateProjectForPatch(ctx, settings, p)
	if err != nil {
		return errors.Wrap(err, "translating project for patch")
	}

	aliasDefs, err := findAliasesForPatch(ctx, project.Identifier, evergreen.GithubPRAlias, p)
	if err != nil {
		return errors.Wrap(err, "finding GitHub PR aliases")
	}

	filteredAliases := filterAliasesByLabels(aliasDefs, currentLabels)
	if len(filteredAliases) == 0 {
		return nil
	}

	tvPairs, err := project.BuildProjectTVPairsWithAlias(filteredAliases, p.GetRequester(), "")
	if err != nil {
		return errors.Wrap(err, "building task/variant pairs from aliases")
	}
	if len(tvPairs.ExecTasks) == 0 && len(tvPairs.DisplayTasks) == 0 {
		return nil
	}

	changedFiles := p.FilesChanged()
	if len(changedFiles) > 0 {
		tvPairs = filterTVPairsByPaths(tvPairs, project, changedFiles)
		if len(tvPairs.ExecTasks) == 0 && len(tvPairs.DisplayTasks) == 0 {
			return nil
		}
	}

	tvPairs.ExecTasks, err = IncludeDependencies(project, tvPairs.ExecTasks, p.GetRequester(), "", nil)
	if err != nil {
		grip.Warning(ctx, message.WrapError(err, message.Fields{
			"message": "error including dependencies for label-triggered tasks",
			"patch":   p.Id.Hex(),
		}))
	}

	if err := p.SetGithubLabels(ctx, currentLabels); err != nil {
		return errors.Wrap(err, "updating patch labels")
	}

	creationInfo := TaskCreationInfo{
		Project:        project,
		ProjectRef:     projectRef,
		Version:        v,
		Pairs:          tvPairs,
		ActivationInfo: specificActivationInfo{},
	}
	if err := addNewTasksAndBuildsForPatch(ctx, p, creationInfo, patch.AutomatedCaller); err != nil {
		return errors.Wrap(err, "adding label-triggered tasks to version")
	}

	mergedVTs := tvPairs.TVPairsToVariantTasks()
	for _, existing := range p.VariantsTasks {
		found := false
		for i, vt := range mergedVTs {
			if vt.Variant == existing.Variant {
				taskSet := map[string]struct{}{}
				for _, t := range mergedVTs[i].Tasks {
					taskSet[t] = struct{}{}
				}
				for _, t := range existing.Tasks {
					if _, ok := taskSet[t]; !ok {
						mergedVTs[i].Tasks = append(mergedVTs[i].Tasks, t)
					}
				}
				found = true
				break
			}
		}
		if !found {
			mergedVTs = append(mergedVTs, existing)
		}
	}
	return errors.Wrap(p.SetVariantsTasks(ctx, mergedVTs), "updating patch variant tasks")
}

// filterTVPairsByPaths removes task/variant pairs whose build variant has
// path filters that don't match the changed files.
func filterTVPairsByPaths(pairs TaskVariantPairs, project *Project, changedFiles []string) TaskVariantPairs {
	filtered := TaskVariantPairs{}
	for _, pair := range pairs.ExecTasks {
		bv := project.FindBuildVariant(pair.Variant)
		if bv != nil && len(bv.Paths) > 0 && !bv.ChangedFilesMatchPaths(changedFiles) {
			continue
		}
		filtered.ExecTasks = append(filtered.ExecTasks, pair)
	}
	for _, pair := range pairs.DisplayTasks {
		bv := project.FindBuildVariant(pair.Variant)
		if bv != nil && len(bv.Paths) > 0 && !bv.ChangedFilesMatchPaths(changedFiles) {
			continue
		}
		filtered.DisplayTasks = append(filtered.DisplayTasks, pair)
	}
	return filtered
}

type PatchUpdate struct {
	Description         string               `json:"description"`
	Caller              string               `json:"caller"`
	Parameters          []patch.Parameter    `json:"parameters,omitempty"`
	PatchTriggerAliases []string             `json:"patch_trigger_aliases,omitempty"`
	VariantsTasks       []patch.VariantTasks `json:"variants_tasks,omitempty"`
}

// ConfigurePatch validates and creates the updated tasks/variants if given, and updates description if needed.
// It returns the translated project so callers (e.g. FinalizePatch) can reuse it, along with an http status
// code and an error. When translatedProject is nil the project is translated from storage.
func ConfigurePatch(ctx context.Context, settings *evergreen.Settings, p *patch.Patch, version *Version, proj *ProjectRef, patchUpdateReq PatchUpdate, translatedProject *Project) (*Project, int, error) {
	ctx, span := tracer.Start(ctx, "configure-patch", trace.WithAttributes(
		attribute.String(evergreen.PatchIDOtelAttribute, p.Id.Hex()),
		attribute.String(evergreen.ProjectIDOtelAttribute, p.Project),
	))
	defer span.End()

	var err error
	project := translatedProject
	if project == nil {
		project, _, err = FindAndTranslateProjectForPatch(ctx, settings, p)
		if err != nil {
			return nil, http.StatusInternalServerError, errors.Wrap(err, "unmarshalling project config")
		}
	}

	addDisplayTasksToPatchReq(&patchUpdateReq, *project)
	tasks := VariantTasksToTVPairs(patchUpdateReq.VariantsTasks)

	// We want to instrument IncludeDependencies, but it lacks context. To get around this, manually start and end span.
	_, includeDepsSpan := tracer.Start(ctx, "include-dependencies")
	tasks.ExecTasks, err = IncludeDependencies(project, tasks.ExecTasks, p.GetRequester(), "", nil)
	includeDepsSpan.End()

	grip.Warning(ctx, message.WrapError(err, message.Fields{
		"message": "error including dependencies for patch",
		"patch":   p.Id.Hex(),
	}))
	if err = ValidateTVPairs(project, tasks.ExecTasks); err != nil {
		return nil, http.StatusBadRequest, err
	}

	// only modify parameters if the patch hasn't been finalized
	if len(patchUpdateReq.Parameters) > 0 && p.Version == "" {
		if err = p.SetParameters(ctx, patchUpdateReq.Parameters); err != nil {
			return nil, http.StatusInternalServerError, errors.Wrap(err, "setting patch parameters")
		}
	}
	// update the description for both reconfigured and new patches
	if err = p.SetDescription(ctx, patchUpdateReq.Description); err != nil {
		return nil, http.StatusInternalServerError, errors.Wrap(err, "setting description")
	}

	patchVariantTasks := tasks.TVPairsToVariantTasks()
	if len(patchVariantTasks) > 0 {
		if err = p.SetVariantsTasks(ctx, patchVariantTasks); err != nil {
			return nil, http.StatusInternalServerError, errors.Wrap(err, "setting description")
		}
	}

	if p.Version != "" {
		// This patch has already been finalized, just add the new builds and tasks
		if version == nil {
			return nil, http.StatusInternalServerError, errors.Errorf("finding patch for version '%s'", p.Version)
		}

		if version.Message != patchUpdateReq.Description {
			if err = UpdateVersionMessage(ctx, p.Version, patchUpdateReq.Description); err != nil {
				return nil, http.StatusInternalServerError, errors.Wrap(err, "setting version message")
			}
		}

		if len(patchVariantTasks) > 0 {
			tsParams, err := newTestSelectionParams(p)
			if err != nil {
				return nil, http.StatusInternalServerError, errors.Wrap(err, "making test selection parameters for task creation")
			}
			// Add new tasks to existing builds, if necessary
			creationInfo := TaskCreationInfo{
				Project:             project,
				ProjectRef:          proj,
				Version:             version,
				Pairs:               tasks,
				ActivationInfo:      specificActivationInfo{},
				GeneratedBy:         "",
				TestSelectionParams: *tsParams,
			}
			err = addNewTasksAndBuildsForPatch(ctx, p, creationInfo, patchUpdateReq.Caller)
			if err != nil {
				return nil, http.StatusInternalServerError, errors.Wrapf(err, "creating new tasks/builds for version '%s'", version.Id)
			}
		}
	}

	if p.IsGithubPRPatch() {
		numCheckRuns := project.GetNumCheckRunsFromVariantTasks(p.VariantsTasks)
		if err := VerifyCheckRunLimit(numCheckRuns, settings.GitHubCheckRun.CheckRunLimit, proj.HasGitHubAppAuth(ctx)); err != nil {
			return nil, http.StatusInternalServerError, err
		}
	}

	return project, http.StatusOK, nil
}

func addDisplayTasksToPatchReq(req *PatchUpdate, p Project) {
	for i, vt := range req.VariantsTasks {
		bv := p.FindBuildVariant(vt.Variant)
		if bv == nil {
			continue
		}
		for i, task := range slices.Backward(vt.Tasks) {

			displayTask := bv.GetDisplayTask(task)
			if displayTask == nil {
				continue
			}
			vt.Tasks = append(vt.Tasks[:i], vt.Tasks[i+1:]...)
			vt.DisplayTasks = append(vt.DisplayTasks, *displayTask)
		}
		req.VariantsTasks[i] = vt
	}
}

func getPatchedProjectYAML(ctx context.Context, projectRef *ProjectRef, opts *GetProjectOpts, p *patch.Patch) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchProjectFilesTimeout)
	defer cancel()
	env := evergreen.GetEnvironment()

	// try to get the remote project file data at the requested revision
	var projectFileBytes []byte
	hash := p.Githash
	if p.IsGithubPRPatch() {
		hash = p.GithubPatchData.HeadHash
	}
	if p.IsMergeQueuePatch() {
		hash = p.GithubMergeData.HeadSHA
	}
	opts.Revision = hash

	path := projectRef.RemotePath
	if p.Path != "" && !p.IsGithubPRPatch() && !p.IsMergeQueuePatch() {
		path = p.Path
	}
	opts.RemotePath = path
	opts.PatchOpts.env = env
	projectFileBytes, err := getFileForPatchDiff(ctx, *opts)
	if err != nil {
		return nil, errors.Wrap(err, "fetching remote configuration file")
	}

	// apply remote configuration patch if needed
	if p.ShouldPatchFileWithDiff(path) {
		opts.ReadFileFrom = ReadFromPatchDiff
		projectFileBytes, err = MakePatchedConfig(ctx, *opts, string(projectFileBytes))
		if err != nil {
			return nil, errors.Wrap(err, "patching remote configuration file")
		}
	}

	return projectFileBytes, nil
}

// GetPatchedProject creates and validates a project by fetching latest commit
// information from GitHub and applying the patch to the latest remote
// configuration. Also returns the condensed yaml string for storage. The error
// returned can be a validation error.
func GetPatchedProject(ctx context.Context, settings *evergreen.Settings, p *patch.Patch) (*Project, *PatchConfig, error) {
	ctx, span := tracer.Start(ctx, "get-patched-project", trace.WithAttributes(
		attribute.String(evergreen.PatchIDOtelAttribute, p.Id.Hex()),
		attribute.String(evergreen.ProjectIDOtelAttribute, p.Project),
	))
	defer span.End()

	if p.Version != "" {
		return nil, nil, errors.Errorf("patch '%s' already finalized", p.Version)
	}

	if p.ProjectStorageMethod != "" {
		// If the patch has already been created but has not been finalized, it
		// has already stored the parser project document
		project, pp, err := FindAndTranslateProjectForPatch(ctx, settings, p)
		if err != nil {
			return nil, nil, errors.Wrap(err, "finding and translating project")
		}

		ppOut, err := yaml.Marshal(pp)
		if err != nil {
			return nil, nil, errors.Wrap(err, "marshalling parser project into YAML")
		}
		patchedParserProjectYAML := string(ppOut)

		patchConfig := &PatchConfig{
			PatchedParserProjectYAML: patchedParserProjectYAML,
			PatchedParserProject:     pp,
			PatchedProjectConfig:     p.PatchedProjectConfig,
		}
		return project, patchConfig, nil
	}

	projectRef, opts, err := getLoadProjectOptsForPatch(ctx, p)
	if err != nil {
		return nil, nil, errors.Wrap(err, "fetching project options for patch")
	}
	opts.cacheEnabled = projectTranslationCacheEnabled(settings)

	projectFileBytes, err := getPatchedProjectYAML(ctx, projectRef, opts, p)
	if err != nil {
		return nil, nil, errors.Wrap(err, "getting patched project file as YAML")
	}
	setAutoUpdateModuleRevisions(ctx, p, projectRef, opts, projectFileBytes)

	project := &Project{}
	pp, err := LoadProjectInto(ctx, projectFileBytes, opts, p.Project, project)
	if err != nil {
		return nil, nil, errors.WithStack(err)
	}

	// LoadProjectInto does not set the parser project's identifier, so set it
	// here.
	pp.Identifier = utility.ToStringPtr(p.Project)
	ppOut, err := yaml.Marshal(pp)
	if err != nil {
		return nil, nil, errors.Wrap(err, "marshalling parser project into YAML")
	}

	var pc string
	if projectRef.IsVersionControlEnabled() {
		if mergedConfig := pp.MergedProjectConfig(p.Project); mergedConfig != nil {
			pcOut, err := yaml.Marshal(mergedConfig)
			if err != nil {
				return nil, nil, errors.Wrap(err, "marshalling project config into YAML")
			}
			pc = string(pcOut)
		}
	}

	patchConfig := &PatchConfig{
		PatchedParserProjectYAML: string(ppOut),
		PatchedParserProject:     pp,
		PatchedProjectConfig:     pc,
	}
	return project, patchConfig, nil
}

// GetPatchedProjectConfig returns the project configuration by fetching the
// latest commit information from GitHub and applying the patch to the latest
// remote configuration. The error returned can be a validation error.
func GetPatchedProjectConfig(ctx context.Context, p *patch.Patch) (string, error) {
	ctx, span := tracer.Start(ctx, "get-patched-project-config", trace.WithAttributes(
		attribute.String(evergreen.PatchIDOtelAttribute, p.Id.Hex()),
		attribute.String(evergreen.ProjectIDOtelAttribute, p.Project),
	))
	defer span.End()

	if p.Version != "" {
		return "", errors.Errorf("patch '%s' already finalized", p.Version)
	}

	if p.ProjectStorageMethod != "" {
		// If the patch has been created but not finalized, it has either
		// already saved the project config as a string (if any) or stored
		// the parser project document (i.e. ProjectStorageMethod). Since
		// the project config is optional, the patch may be created and have
		// already evaluated the patched project config, but there simply
		// was none. Therefore, this is a valid way to check and get the
		// PatchedProjectConfig after the patch is already created.
		return p.PatchedProjectConfig, nil
	}

	// The patch has not been created yet, so do the first-time initialization
	// to get the parser project and project config.
	projectRef, opts, err := getLoadProjectOptsForPatch(ctx, p)
	if err != nil {
		return "", errors.Wrap(err, "fetching project options for patch")
	}

	if !projectRef.IsVersionControlEnabled() {
		return "", nil
	}

	projectFileBytes, err := getPatchedProjectYAML(ctx, projectRef, opts, p)
	if err != nil {
		return "", errors.Wrap(err, "getting patched project file as YAML")
	}
	setAutoUpdateModuleRevisions(ctx, p, projectRef, opts, projectFileBytes)

	// Parse the config directly instead of going through LoadProjectInto to
	// avoid paying for project translation, which isn't needed for the config.
	registry := &anchorRegistry{}
	intermediateProject, err := createIntermediateProject(projectFileBytes, opts.UnmarshalStrict, registry)
	if err != nil {
		return "", errors.Wrapf(err, LoadProjectError)
	}
	if len(intermediateProject.Include) > 0 {
		if err := mergeIncludes(ctx, p.Project, intermediateProject, registry, opts); err != nil {
			return "", errors.Wrap(err, "merging included files")
		}
	}
	pc := intermediateProject.MergedProjectConfig(p.Project)
	if pc == nil {
		return "", nil
	}
	yamlProjectConfig, err := yaml.Marshal(pc)
	if err != nil {
		return "", errors.Wrap(err, "marshalling project config into YAML")
	}
	return string(yamlProjectConfig), nil
}

// MakePatchedConfig takes in the project's remote file path containing the
// project YAML configuration and a stringified version of the project YAML
// configuration, and returns an unmarshalled version of the project with the
// patch applied.
func MakePatchedConfig(ctx context.Context, opts GetProjectOpts, projectConfig string) ([]byte, error) {
	p := opts.PatchOpts.patch
	remoteConfigPath := opts.RemotePath
	for _, patchPart := range p.Patches {
		// we only need to patch the main project and not any other modules
		if patchPart.ModuleName != "" {
			continue
		}

		var patchFilePath, localConfigPath, renamedFilePath, patchContents string
		var err error
		if patchPart.PatchSet.Patch == "" {
			patchContents, err = patch.FetchPatchContents(ctx, patchPart.PatchSet.PatchFileId)
			if err != nil {
				return nil, errors.Wrap(err, "fetching patch contents")
			}
			patchFilePath, err = util.WriteToTempFile(patchContents)
			if err != nil {
				return nil, errors.Wrap(err, "writing temporary patch file")
			}
		} else {
			patchContents = patchPart.PatchSet.Patch
			patchFilePath, err = util.WriteToTempFile(patchContents)
			if err != nil {
				return nil, errors.Wrap(err, "writing to temporary patch file")
			}
		}
		renamedFilePath = parseRenamedOrCopiedFile(patchContents, remoteConfigPath)

		defer os.Remove(patchFilePath) //nolint:evg-lint

		// clean the working directory
		workingDirectory := filepath.Join(filepath.Dir(patchFilePath), utility.RandomString())
		defer os.RemoveAll(workingDirectory)

		var renamedProjectConfig []byte
		// If this is a renamed include file, retrieve the bytes of the file before it
		// was renamed and use it as our local config.
		if renamedFilePath != "" {
			if err = validatePatchRelativePath(renamedFilePath); err != nil {
				return nil, errors.Wrapf(err, "invalid rename/copy source path '%s'", renamedFilePath)
			}
			opts.RemotePath = renamedFilePath
			if projectConfig == "" {
				renamedProjectConfig, err = getFileForPatchDiff(ctx, opts)
				if err != nil {
					return nil, errors.Wrapf(err, "retrieving renamed file '%s'", renamedFilePath)
				}
				projectConfig = string(renamedProjectConfig)
			}
			localConfigPath = filepath.Join(
				workingDirectory,
				renamedFilePath,
			)
		} else {
			localConfigPath = filepath.Join(
				workingDirectory,
				remoteConfigPath,
			)
		}
		if err = ensurePathWithinDir(workingDirectory, localConfigPath); err != nil {
			return nil, err
		}
		// write project configuration
		configFilePath, err := util.WriteToTempFile(projectConfig)
		if err != nil {
			return nil, errors.Wrap(err, "writing config file")
		}
		defer os.Remove(configFilePath) //nolint:evg-lint

		if err = os.MkdirAll(filepath.Dir(localConfigPath), 0755); err != nil {
			return nil, errors.WithStack(err)
		}
		// rename the temporary config file name to the remote config
		// file path if we are patching an existing remote config
		if renamedFilePath != "" || len(projectConfig) > 0 {
			if err = os.Rename(configFilePath, localConfigPath); err != nil {
				return nil, errors.Wrapf(err, "renaming file '%s' to '%s'", configFilePath, localConfigPath)
			}
			defer os.Remove(localConfigPath)
		}

		// selectively apply the patch to the config file
		patchBytes, err := os.ReadFile(patchFilePath)
		if err != nil {
			return nil, errors.Wrap(err, "reading patch file")
		}

		patchCmd := []string{"git", "apply", "--whitespace=fix", "--include=" + remoteConfigPath}
		output := util.NewMBCappedWriter()
		err = opts.PatchOpts.env.JasperManager().CreateCommand(ctx).
			Add(patchCmd).
			SetInputBytes(patchBytes).
			Directory(workingDirectory).
			SetCombinedWriter(output).
			Run(ctx)
		if err != nil {
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"message":       "error running patch command",
				"patch_id":      p.Id.Hex(),
				"output":        output.String(),
				"patch_command": patchCmd,
			}))
			return nil, errors.Wrap(err, "running patch command (possibly due to merge conflict on evergreen configuration file)")
		}

		// Read in the patched config file. If the patched config file has been renamed as
		// part of the git apply, read from the new renamed location.
		patchedConfigPath := localConfigPath
		if renamedFilePath != "" {
			patchedConfigPath = filepath.Join(
				workingDirectory,
				remoteConfigPath,
			)
			if err = ensurePathWithinDir(workingDirectory, patchedConfigPath); err != nil {
				return nil, err
			}
			defer os.Remove(patchedConfigPath)
		}
		data, err := os.ReadFile(patchedConfigPath)
		if err != nil {
			return nil, errors.Wrap(err, "reading patched config file")
		}
		if string(data) == "" {
			return nil, errors.New(EmptyConfigurationError)
		}
		return data, nil
	}
	return nil, errors.New("no patch on project")
}

// parseRenamedOrCopiedFile takes a patch contents and retrieves the old file name,
// if any, that the input filename was renamed or copied from.
func parseRenamedOrCopiedFile(patchContents, filename string) string {
	lines := strings.Split(patchContents, "\n")
	var renameFrom, renameTo, copyFrom, copyTo string
	isRenamed := false
	isCopied := false
	for _, line := range lines {
		if after, ok := strings.CutPrefix(line, "rename from "); ok {
			renameFrom = after
		} else if after, ok := strings.CutPrefix(line, "rename to "); ok {
			renameTo = after
			if renameTo == filename {
				isRenamed = true
				break
			}
		}

		if after, ok := strings.CutPrefix(line, "copy from "); ok {
			copyFrom = after
		} else if after, ok := strings.CutPrefix(line, "copy to "); ok {
			copyTo = after
			if copyTo == filename {
				isCopied = true
				break
			}
		}
	}
	if isRenamed {
		return renameFrom
	}
	if isCopied {
		return copyFrom
	}
	return ""
}

// validatePatchRelativePath rejects absolute paths and directory traversal so
// values from patch diffs cannot escape the temporary working directory.
func validatePatchRelativePath(path string) error {
	if filepath.IsAbs(path) {
		return errors.New("path must be relative")
	}
	if strings.Contains(path, "..") {
		return errors.New("path must not contain directory traversal")
	}
	return nil
}

// ensurePathWithinDir verifies that target resolves within baseDir.
func ensurePathWithinDir(baseDir, target string) error {
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return errors.Wrap(err, "resolving base directory")
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return errors.Wrap(err, "resolving target path")
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return errors.Wrap(err, "computing path relative to working directory")
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.Errorf("path '%s' escapes working directory '%s'", target, baseDir)
	}
	return nil
}

// FinalizePatch finalizes a patch:
// Patches a remote project's configuration file if needed.
// Creates a version for this patch and links it.
// Creates builds based on the Version
// Creates a manifest based on the Version
func FinalizePatch(ctx context.Context, p *patch.Patch, requester string, translatedProject *Project) (*Version, error) {
	ctx, span := tracer.Start(ctx, "finalize-patch", trace.WithAttributes(
		attribute.String(evergreen.PatchIDOtelAttribute, p.Id.Hex()),
		attribute.String(evergreen.ProjectIDOtelAttribute, p.Project),
		attribute.String(evergreen.VersionRequesterOtelAttribute, requester),
	))
	defer span.End()

	projectRef, err := FindMergedProjectRef(ctx, p.Project, p.Version, true)
	if err != nil {
		return nil, errors.Wrapf(err, "finding project '%s'", p.Project)
	}
	if projectRef == nil {
		return nil, errors.Errorf("project '%s' not found", p.Project)
	}

	project := translatedProject
	if project == nil {
		settings, err := evergreen.GetConfig(ctx)
		if err != nil {
			return nil, errors.Wrap(err, "getting evergreen config")
		}
		project, _, err = FindAndTranslateProjectForPatch(ctx, settings, p)
		if err != nil {
			return nil, errors.Wrapf(err, "finding and translating project for patch '%s'", p.Id.Hex())
		}
	}
	var config *ProjectConfig
	if projectRef.IsVersionControlEnabled() {
		config, err = CreateProjectConfig([]byte(p.PatchedProjectConfig), p.Project)
		if err != nil {
			return nil, errors.Wrapf(err,
				"marshalling patched project config from repository revision '%s'",
				p.Githash)
		}
	}
	if config != nil {
		config.Project = p.Project
		config.Id = p.Id.Hex()
		// Use the patch's own requester, not the argument, which for a downstream trigger is the upstream version's.
		config.Requester = p.GetRequester()
	}

	distroAliases, err := distro.NewDistroAliasesLookupTable(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "resolving distro alias table for patch")
	}

	var parentPatchNumber int
	if p.IsChild() {
		parentPatch, err := p.SetParametersFromParent(ctx)
		if err != nil {
			return nil, errors.Wrap(err, "getting parameters from parent patch")
		}
		parentPatchNumber = parentPatch.PatchNumber
	}

	params, err := getFullPatchParams(ctx, p)
	if err != nil {
		return nil, errors.Wrap(err, "fetching patch parameters")
	}

	authorEmail := ""
	if p.GitInfo != nil {
		authorEmail = p.GitInfo.Email
	}
	if p.Author != "" {
		u, err := user.FindOneById(ctx, p.Author)
		if err != nil {
			return nil, errors.Wrap(err, "getting user")
		}
		if u != nil {
			authorEmail = u.Email()
		}
	}
	patchVersion := &Version{
		Id:                   p.Id.Hex(),
		CreateTime:           time.Now(),
		IngestTime:           p.IngestTime,
		Identifier:           p.Project,
		Revision:             p.Githash,
		Author:               p.Author,
		Message:              p.Description,
		BuildIds:             []string{},
		BuildVariants:        []VersionBuildStatus{},
		Status:               evergreen.VersionCreated,
		Requester:            requester,
		ParentPatchID:        p.Triggers.ParentPatch,
		ParentPatchNumber:    parentPatchNumber,
		ProjectStorageMethod: p.ProjectStorageMethod,
		Branch:               projectRef.Branch,
		RevisionOrderNumber:  p.PatchNumber,
		AuthorID:             p.Author,
		Parameters:           params,
		Activated:            utility.TruePtr(),
		AuthorEmail:          authorEmail,
	}

	if err := ValidatePatchModuleRepos(ctx, p, projectRef, project.Modules); err != nil {
		if IsUntrustedModuleReposError(err) {
			return nil, gimlet.ErrorResponse{StatusCode: http.StatusBadRequest, Message: err.Error()}
		}
		return nil, err
	}

	manifestCtx, manifestSpan := tracer.Start(ctx, "construct-manifest")
	mfst, err := constructManifest(manifestCtx, patchVersion, projectRef, project.Modules)
	manifestSpan.End()
	if err != nil {
		return nil, errors.Wrap(err, "constructing manifest")
	}

	tasks := TaskVariantPairs{}
	if len(p.VariantsTasks) > 0 {
		tasks = VariantTasksToTVPairs(p.VariantsTasks)
	} else {
		// handle case where the patch is being finalized but only has the old schema tasks/variants
		// instead of the new one.
		for _, v := range p.BuildVariants {
			for _, t := range p.Tasks {
				if project.FindTaskForVariant(t, v) != nil {
					tasks.ExecTasks = append(tasks.ExecTasks, TVPair{v, t})
				}
			}
		}
		p.VariantsTasks = (&TaskVariantPairs{
			ExecTasks:    tasks.ExecTasks,
			DisplayTasks: tasks.DisplayTasks,
		}).TVPairsToVariantTasks()
	}

	// if variant tasks is still empty, then the patch is empty and we shouldn't finalize
	if len(p.VariantsTasks) == 0 {
		if p.IsMergeQueuePatch() {
			return nil, errors.Errorf("no builds or tasks for merge queue version in projects '%s', githash '%s'", p.Project, p.Githash)
		}
		return nil, errors.New("cannot finalize patch with no tasks")
	}
	taskIds, err := NewTaskIdConfig(project, patchVersion, tasks, projectRef.Identifier)
	if err != nil {
		return nil, errors.Wrap(err, "creating patch's task ID table")
	}
	variantsProcessed := map[string]bool{}

	tsParams, err := newTestSelectionParams(p)
	if err != nil {
		return nil, errors.Wrap(err, "making test selection parameters for task creation")
	}

	creationInfo := TaskCreationInfo{
		Version:             patchVersion,
		Project:             project,
		ProjectRef:          projectRef,
		TestSelectionParams: *tsParams,
	}
	createTime, err := getTaskCreateTime(ctx, creationInfo)
	if err != nil {
		return nil, errors.Wrapf(err, "getting create time for tasks in '%s', githash '%s'", p.Project, p.Githash)
	}

	buildCreationCtx, buildCreationSpan := tracer.Start(ctx, "create-builds-from-version")
	buildsToInsert := build.Builds{}
	tasksToInsert := task.Tasks{}
	for _, vt := range p.VariantsTasks {
		if _, ok := variantsProcessed[vt.Variant]; ok {
			continue
		}
		variantsProcessed[vt.Variant] = true

		var displayNames []string
		for _, dt := range vt.DisplayTasks {
			displayNames = append(displayNames, dt.Name)
		}
		taskNames := tasks.ExecTasks.TaskNames(vt.Variant)

		tsParams := creationInfo.TestSelectionParams
		tsParams.CanBuildVariantEnableTestSelection = canBuildVariantEnableTestSelection(vt.Variant, creationInfo)
		buildCreationArgs := TaskCreationInfo{
			Project:          creationInfo.Project,
			ProjectRef:       creationInfo.ProjectRef,
			Version:          creationInfo.Version,
			TaskIDs:          taskIds,
			BuildVariantName: vt.Variant,
			ActivateBuild:    true,
			TaskNames:        taskNames,
			DisplayNames:     displayNames,
			DistroAliases:    distroAliases,
			TaskCreateTime:   createTime,
			// When a GitHub PR patch is finalized with the PR alias, all of the
			// tasks selected by the alias must finish in order for the
			// build/version to be finished.
			ActivatedTasksAreEssentialToSucceed: requester == evergreen.GithubPRRequester,
			TestSelectionParams:                 tsParams,
		}
		var build *build.Build
		var tasks task.Tasks
		build, tasks, err = CreateBuildFromVersionNoInsert(buildCreationCtx, buildCreationArgs)
		if err != nil {
			buildCreationSpan.End()
			return nil, errors.WithStack(err)
		}
		if len(tasks) == 0 {
			grip.Info(ctx, message.Fields{
				"op":      "skipping empty build for patch version",
				"variant": vt.Variant,
				"version": patchVersion.Id,
			})
			continue
		}

		buildsToInsert = append(buildsToInsert, build)
		tasksToInsert = append(tasksToInsert, tasks...)

		patchVersion.BuildIds = append(patchVersion.BuildIds, build.Id)
		patchVersion.BuildVariants = append(patchVersion.BuildVariants,
			VersionBuildStatus{
				BuildVariant:     vt.Variant,
				BuildId:          build.Id,
				DisplayName:      build.DisplayName,
				Tags:             build.Tags,
				ActivationStatus: ActivationStatus{Activated: true},
			},
		)
	}
	buildCreationSpan.End()
	span.SetAttributes(
		attribute.Int(evergreen.PatchNumBuildsOtelAttribute, len(buildsToInsert)),
		attribute.Int(evergreen.PatchNumTasksOtelAttribute, len(tasksToInsert)),
	)
	// We must set the NumDependents field for tasks prior to inserting them in the DB.
	SetNumDependents(tasksToInsert)
	numActivatedTasks := 0
	for _, t := range tasksToInsert {
		if t.Activated {
			numActivatedTasks++
			numActivatedTasks += utility.FromIntPtr(t.EstimatedNumActivatedGeneratedTasks)
		}
	}
	if err = task.UpdateSchedulingLimit(ctx, creationInfo.Version.AuthorID, creationInfo.Version.Requester, creationInfo.Version.Identifier, creationInfo.repoRefID(), numActivatedTasks, true); err != nil {
		return nil, errors.Wrapf(err, "fetching user '%s' and updating their scheduling limit", creationInfo.Version.Author)
	}

	predictions, err := task.ComputePredictedCostsForTasks(ctx, tasksToInsert)
	if err != nil {
		return nil, errors.Wrapf(err, "computing predicted costs for tasks in version '%s'", patchVersion.Id)
	}

	env := evergreen.GetEnvironment()
	mongoClient := env.Client()
	session, err := mongoClient.StartSession()
	if err != nil {
		return nil, errors.Wrap(err, "starting DB session")
	}
	defer session.EndSession(ctx)

	txFunc := func(ctx mongo.SessionContext) (any, error) {
		db := env.DB()
		_, err = db.Collection(VersionCollection).InsertOne(ctx, patchVersion)
		if err != nil {
			return nil, errors.Wrapf(err, "inserting version '%s'", patchVersion.Id)
		}
		if config != nil {
			_, err = db.Collection(ProjectConfigCollection).InsertOne(ctx, config)
			if err != nil {
				return nil, errors.Wrapf(err, "inserting project config for version '%s'", patchVersion.Id)
			}
		}
		if mfst != nil {
			if err = mfst.Insert(ctx); err != nil {
				return nil, errors.Wrapf(err, "inserting manifest for version '%s'", patchVersion.Id)
			}
		}
		if err = buildsToInsert.InsertMany(ctx, false); err != nil {
			return nil, errors.Wrapf(err, "inserting builds for version '%s'", patchVersion.Id)
		}

		if err = tasksToInsert.InsertUnorderedWithPredictions(ctx, predictions); err != nil {
			return nil, errors.Wrapf(err, "inserting tasks for version '%s'", patchVersion.Id)
		}
		if err = p.SetFinalized(ctx, patchVersion.Id); err != nil {
			return nil, errors.Wrapf(err, "activating patch '%s'", patchVersion.Id)
		}
		return nil, err
	}

	txCtx, txSpan := tracer.Start(ctx, "finalize-patch-transaction")
	_, err = session.WithTransaction(txCtx, txFunc)
	txSpan.End()
	if err != nil {
		return nil, errors.Wrap(err, "finalizing patch")
	}
	grip.Info(ctx, message.Fields{
		"message":   "successfully created version",
		"version":   patchVersion.Id,
		"project":   patchVersion.Identifier,
		"requester": requester,
		"num_tasks": len(tasksToInsert),
	})

	// Update aggregate costs after transaction commits. We use a goroutine with
	// retry logic to handle MongoDB transaction propagation delays.
	go func(versionID string) {
		bgCtx := context.Background()
		const maxRetries = 5
		const baseBackoffMilliseconds = 100

		for attempt := range maxRetries {
			if attempt > 0 {
				backoffMilliseconds := baseBackoffMilliseconds << uint(attempt-1)
				backoff := time.Duration(backoffMilliseconds) * time.Millisecond
				time.Sleep(backoff)
			}

			v, err := VersionFindOneId(bgCtx, versionID)
			if err != nil || v == nil {
				break
			}

			if err := v.UpdateAggregateTaskCosts(bgCtx); err != nil {
				break
			}

			// Check if costs were actually updated (not zero)
			if !v.PredictedCost.IsZero() || !v.Cost.IsZero() {
				break
			}
		}
	}(patchVersion.Id)

	if p.IsParent() {
		// finalize child patches or subscribe on parent outcome based on parentStatus
		for _, childPatchId := range p.Triggers.ChildPatches {
			err = FinalizeOrSubscribeChildPatch(ctx, childPatchId, p, requester)
			if err != nil {
				return nil, errors.Wrap(err, "finalizing child patch")
			}
		}
	}
	if len(tasksToInsert) > evergreen.NumTasksForLargePatch {
		numTasksActivated := 0
		for _, t := range tasksToInsert {
			if t.Activated {
				numTasksActivated++
			}
		}
		grip.Info(ctx, message.Fields{
			"message":             "version has large number of activated tasks",
			"op":                  "finalize patch",
			"num_tasks_activated": numTasksActivated,
			"total_tasks":         len(tasksToInsert),
			"version":             patchVersion.Id,
		})
	}

	return patchVersion, nil
}

// getFullPatchParams retrieves the parameters defined on the patch's alias(es)
// merged with the user-specified parameters, with the latter taking precedence.
// A version has a single global set of parameters, so when multiple aliases are
// specified their fully-resolved parameter sets must be identical, otherwise the
// patch cannot be finalized.
func getFullPatchParams(ctx context.Context, p *patch.Patch) ([]patch.Parameter, error) {
	aliasNames := p.AliasesToResolve()
	// Internal aliases (commit queue, GitHub, etc.) don't carry user parameters.
	if len(aliasNames) == 0 || (len(aliasNames) == 1 && !IsPatchAlias(aliasNames[0])) {
		return p.Parameters, nil
	}

	var commonParams map[string]string
	for i, aliasName := range aliasNames {
		aliases, err := findAliasesForPatch(ctx, p.Project, aliasName, p) // Get all records for the alias.
		if err != nil {
			return nil, errors.Wrapf(err, "retrieving alias '%s' for patch '%s'", aliasName, p.Id.Hex())
		}

		// Overwrite configured parameters with user-specified ones, which take precedence.
		paramsMap := map[string]string{}
		for _, alias := range aliases {
			for _, aliasParam := range alias.Parameters {
				paramsMap[aliasParam.Key] = aliasParam.Value
			}
		}
		for _, param := range p.Parameters {
			paramsMap[param.Key] = param.Value
		}
		// Set the parameters from the first alias as the common set to compare against.
		if i == 0 {
			commonParams = paramsMap
			continue
		}
		if !reflect.DeepEqual(paramsMap, commonParams) {
			return nil, errors.Errorf("aliases %v resolve to conflicting parameter sets; a patch version has a single set of parameters, so specify a single alias or aliases whose parameters match", aliasNames)
		}
	}

	var fullParams []patch.Parameter
	for k, v := range commonParams {
		fullParams = append(fullParams, patch.Parameter{
			Key:   k,
			Value: v,
		})
	}
	return fullParams, nil
}

func getLoadProjectOptsForPatch(ctx context.Context, p *patch.Patch) (*ProjectRef, *GetProjectOpts, error) {
	projectRef, err := FindMergedProjectRef(ctx, p.Project, p.Version, true)
	if err != nil {
		return nil, nil, errors.WithStack(err)
	}
	if projectRef == nil {
		return nil, nil, errors.Errorf("project '%s' doesn't exist", p.Project)
	}
	hash := p.Githash
	if p.IsGithubPRPatch() {
		hash = p.GithubPatchData.HeadHash
	}
	if p.IsMergeQueuePatch() {
		hash = p.GithubMergeData.HeadSHA
	}

	var manifestID string
	if p.ReferenceManifestID != "" {
		manifestID = p.ReferenceManifestID
	} else {
		baseVersion, err := VersionFindOne(ctx, BaseVersionByProjectIdAndRevision(p.Project, p.Githash))
		if err != nil {
			return nil, nil, errors.Wrapf(err, "finding base version for project '%s' and revision '%s'", p.Project, p.Githash)
		}
		if baseVersion != nil {
			manifestID = baseVersion.Id
		}
	}

	opts := GetProjectOpts{
		Ref:                 projectRef,
		ReadFileFrom:        ReadFromPatch,
		Revision:            hash,
		LocalModuleIncludes: p.LocalModuleIncludes,
		ReferencePatchID:    p.ReferenceManifestID,
		ReferenceManifestID: manifestID,
		PatchOpts: &PatchOpts{
			patch: p,
		},
		moduleRepoChecker: newPatchModuleRepoChecker(projectRef, p),
	}

	return projectRef, &opts, nil
}

// setAutoUpdateModuleRevisions sets the latest revisions for modules with
// auto_update set in the project YAML. It must be called before loading the
// project's included files.
func setAutoUpdateModuleRevisions(ctx context.Context, p *patch.Patch, projectRef *ProjectRef, opts *GetProjectOpts, projectFileBytes []byte) {
	autoUpdateRevisions, err := getAutoUpdateModuleRevisions(ctx, p, projectRef, opts, projectFileBytes)
	if err != nil {
		grip.Warning(ctx, message.WrapError(err, message.Fields{
			"message":  "failed to get auto-update module revisions",
			"patch_id": p.Id.Hex(),
			"project":  p.Project,
		}))
		return
	}
	if len(autoUpdateRevisions) > 0 {
		opts.AutoUpdateModuleRevisions = autoUpdateRevisions
	}
}

// getAutoUpdateModuleRevisions gets the latest revisions for modules with
// auto_update set in the project YAML.
func getAutoUpdateModuleRevisions(ctx context.Context, p *patch.Patch, projectRef *ProjectRef, opts *GetProjectOpts, projectFileBytes []byte) (map[string]string, error) {
	type modules struct {
		Modules []Module `yaml:"modules"`
	}
	var projectModulesOnly modules
	if err := yaml.Unmarshal(projectFileBytes, &projectModulesOnly); err != nil {
		return nil, errors.Wrap(err, "parsing modules from project YAML")
	}

	if len(projectModulesOnly.Modules) == 0 {
		return nil, nil
	}

	autoUpdateRevisions := make(map[string]string)
	for _, module := range projectModulesOnly.Modules {
		if module.AutoUpdate {
			owner, repo, err := module.GetOwnerAndRepo()
			if err != nil {
				continue
			}
			// Patch creation reports modules that use untrusted repos.
			if err := opts.moduleRepoChecker.check(ctx, module.Name, owner, repo); err != nil {
				continue
			}
			mfstModule, err := getManifestModule(ctx, projectRef, module, evergreen.PatchVersionRequester, p.IngestTime)
			if err != nil {
				grip.Warning(ctx, message.WrapError(err, message.Fields{
					"message":     "failed to get revision for module",
					"module_name": module.Name,
					"patch_id":    p.Id.Hex(),
				}))
				continue
			}
			if mfstModule != nil {
				autoUpdateRevisions[module.Name] = mfstModule.Revision
			}
		}
	}

	return autoUpdateRevisions, nil
}

// FinalizeOrSubscribeChildPatch finalizes the child patch, or subscribes it to
// the parent's outcome if it waits on a parent status.
func FinalizeOrSubscribeChildPatch(ctx context.Context, childPatchId string, parentPatch *patch.Patch, requester string) error {
	intent, err := patch.FindIntent(ctx, childPatchId, patch.TriggerIntentType)
	if err != nil {
		return errors.Wrap(err, "fetching child patch intent")
	}
	if intent == nil {
		return errors.New("child patch intent not found")
	}
	triggerIntent, ok := intent.(*patch.TriggerIntent)
	if !ok {
		return errors.Errorf("intent '%s' didn't not have expected type '%T'", intent.ID(), intent)
	}
	// if the parentStatus is "", finalize without waiting for the parent patch to finish running
	if triggerIntent.ParentStatus == "" {
		childPatchDoc, err := patch.FindOneId(ctx, childPatchId)
		if err != nil {
			return errors.Wrap(err, "fetching child patch")
		}
		if childPatchDoc == nil {
			return errors.Errorf("could not find child patch '%s'", childPatchId)
		}
		if _, err := FinalizePatch(ctx, childPatchDoc, childPatchDoc.GetRequester(), nil); err != nil {
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"message":       "Failed to finalize child patch document",
				"source":        requester,
				"patch_id":      childPatchId,
				"variants":      childPatchDoc.BuildVariants,
				"tasks":         childPatchDoc.Tasks,
				"variant_tasks": childPatchDoc.VariantsTasks,
				"alias":         childPatchDoc.Alias,
				"parentPatch":   childPatchDoc.Triggers.ParentPatch,
			}))
			return err
		}
	} else {
		//subscribe on parent outcome
		if err = SubscribeOnParentOutcome(ctx, triggerIntent.ParentStatus, childPatchId, parentPatch, requester); err != nil {
			return errors.Wrap(err, "getting parameters from parent patch")
		}
	}
	return nil
}

// ParentPatchStatusMatches returns whether a finished parent patch's status
// matches the status that a child patch waits on.
func ParentPatchStatusMatches(waitOnStatus, parentStatus string) bool {
	return evergreen.IsFinishedVersionStatus(parentStatus) && (waitOnStatus == AllStatuses || waitOnStatus == parentStatus)
}

func SubscribeOnParentOutcome(ctx context.Context, parentStatus string, childPatchId string, parentPatch *patch.Patch, requester string) error {
	subscriber := event.NewRunChildPatchSubscriber(event.ChildPatchSubscriber{
		ParentStatus: parentStatus,
		ChildPatchId: childPatchId,
		Requester:    requester,
	})
	patchSub := event.NewParentPatchSubscription(parentPatch.Id.Hex(), subscriber)
	if err := patchSub.Upsert(ctx); err != nil {
		return errors.Wrapf(err, "inserting child patch subscription '%s'", childPatchId)
	}
	return nil
}

// CancelPatch aborts all of a patch's in-progress tasks and deactivates its undispatched tasks.
func CancelPatch(ctx context.Context, p *patch.Patch, reason task.AbortInfo) error {
	if p.Version != "" {
		if err := SetVersionActivation(ctx, p.Version, false, reason.User); err != nil {
			return errors.WithStack(err)
		}
		return errors.WithStack(task.AbortVersionTasks(ctx, p.Version, reason))
	}

	return errors.WithStack(patch.Remove(ctx, patch.ById(p.Id)))
}

// AbortPatchesWithGithubPatchData aborts patches created
// before the given time, with the same PR number, and base repository. Tasks
// which are abortable will be aborted, while completed tasks will not be
// affected.
func AbortPatchesWithGithubPatchData(ctx context.Context, createdBefore time.Time, closed bool, newPatch, owner, repo string, prNumber int) error {
	patches, err := patch.Find(ctx, patch.ByGithubPRAndCreatedBefore(createdBefore, owner, repo, prNumber))
	if err != nil {
		return errors.Wrap(err, "fetching initial patch")
	}
	grip.Info(ctx, message.Fields{
		"source":         "github hook",
		"created_before": createdBefore.String(),
		"owner":          owner,
		"repo":           repo,
		"message":        "fetched patches to abort",
		"num_patches":    len(patches),
	})

	catcher := grip.NewSimpleCatcher()
	for _, p := range patches {
		if p.Version == "" { // Skip anything unfinalized
			continue
		}

		err = CancelPatch(ctx, &p, task.AbortInfo{User: evergreen.GithubPatchUser, NewVersion: newPatch, PRClosed: closed})
		msg := message.Fields{
			"source":         "github hook",
			"created_before": createdBefore.String(),
			"owner":          owner,
			"repo":           repo,
			"message":        "aborting patch's version",
			"patch_id":       p.Id.Hex(),
			"pr":             p.GithubPatchData.PRNumber,
			"project":        p.Project,
			"version":        p.Version,
		}
		grip.Error(ctx, message.WrapError(err, msg))
		catcher.Add(err)
	}

	return errors.Wrap(catcher.Resolve(), "aborting patches")
}
