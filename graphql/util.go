package graphql

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/99designs/gqlgen/graphql"
	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/api"
	"github.com/evergreen-ci/evergreen/apimodels"
	"github.com/evergreen-ci/evergreen/cloud"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/graphql/loaders"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/artifact"
	"github.com/evergreen-ci/evergreen/model/distro"
	"github.com/evergreen-ci/evergreen/model/event"
	"github.com/evergreen-ci/evergreen/model/host"
	"github.com/evergreen-ci/evergreen/model/parsley"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/testresult"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/rest/data"
	restModel "github.com/evergreen-ci/evergreen/rest/model"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/evergreen/util"
	"github.com/evergreen-ci/gimlet"
	"github.com/evergreen-ci/utility"
	"github.com/evergreen-ci/utility/ttlcache"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sync/singleflight"
)

const defaultTaskQuarantinedTestsSampleLimit = 50

// This file should consist only of private utility functions that are specific to graphql resolver use cases.

const (
	gitHashLength = 40 // A git hash contains 40 characters.
)

func (r *Resolver) buildViewableAPIDistros(ctx context.Context, usr *user.DBUser, distros []distro.Distro) ([]*restModel.APIDistro, error) {
	viewableDistroIDs, err := usr.GetViewableDistroSettings(ctx, evergreen.GetEnvironment().RoleManager())
	if err != nil {
		return nil, errors.Wrapf(err, "getting viewable distros for user '%s'", usr.Username())
	}

	var viewableDistros map[string]struct{}
	if viewableDistroIDs != nil {
		viewableDistros = make(map[string]struct{}, len(viewableDistroIDs))
		for _, id := range viewableDistroIDs {
			viewableDistros[id] = struct{}{}
		}
	}

	userHasDistroCreatePermission := usr.HasDistroCreatePermission(ctx)
	apiDistros := make([]*restModel.APIDistro, 0, len(distros))
	for _, d := range distros {
		if viewableDistros != nil {
			if _, ok := viewableDistros[d.Id]; !ok {
				continue
			}
		}
		if d.AdminOnly && !userHasDistroCreatePermission {
			continue
		}

		apiDistro := &restModel.APIDistro{}
		apiDistro.BuildFromService(d)
		apiDistros = append(apiDistros, apiDistro)
	}
	return apiDistros, nil
}

// getGroupedFiles returns the files of a Task inside a GroupedFile struct
func getGroupedFiles(ctx context.Context, name string, taskID string, execution int) (*GroupedFiles, error) {
	taskFiles, err := artifact.GetAllArtifacts(ctx, []artifact.TaskIDAndExecution{{TaskID: taskID, Execution: execution}})
	if err != nil {
		return nil, ResourceNotFound.Send(ctx, err.Error())
	}
	hasUser := gimlet.GetUser(ctx) != nil
	env := evergreen.GetEnvironment()
	settings := env.Settings()
	baseURL := settings.Ui.Url
	artifactSignSecret := []byte(settings.ArtifactSignSecret)
	var strippedFiles []artifact.File
	if baseURL != "" && len(artifactSignSecret) > 0 {
		strippedFiles = artifact.StripHiddenFilesLazy(taskFiles, hasUser, baseURL, taskID, execution, artifactSignSecret)
	} else {
		var err error
		strippedFiles, err = artifact.StripHiddenFiles(ctx, taskFiles, hasUser, model.NewArtifactCredentialResolver(taskID))
		if err != nil {
			return nil, err
		}
	}

	apiFileList := []*restModel.APIFile{}
	for _, file := range strippedFiles {
		apiFile := restModel.APIFile{}
		apiFile.BuildFromService(file)
		apiFile.GetLogURL(env, taskID, execution)
		apiFileList = append(apiFileList, &apiFile)
	}
	return &GroupedFiles{TaskName: &name, Files: apiFileList, TaskID: taskID, Execution: execution}, nil
}

func findAllTasksByIds(ctx context.Context, taskIDs ...string) ([]task.Task, error) {
	tasks, err := task.FindAll(ctx, db.Query(task.ByIds(taskIDs)))
	if err != nil {
		return nil, InternalServerError.Send(ctx, err.Error())
	}
	if len(tasks) == 0 {
		return nil, ResourceNotFound.Send(ctx, "no tasks found")
	}
	if len(tasks) != len(taskIDs) {
		foundTaskIds := []string{}
		for _, ft := range tasks {
			foundTaskIds = append(foundTaskIds, ft.Id)
		}
		missingTaskIds, _ := utility.StringSliceSymmetricDifference(taskIDs, foundTaskIds)
		grip.Error(ctx, message.Fields{
			"message":       "could not find all tasks",
			"function":      "findAllTasksByIds",
			"missing_tasks": missingTaskIds,
		})
	}
	return tasks, nil
}

// TODO: Deprecate this function in favor of setTasksScheduled. Depends on DEVPROD-44506.
func setManyTasksScheduled(ctx context.Context, url string, isActive bool, taskIDs ...string) ([]*restModel.APITask, error) {
	tasks, err := findAllTasksByIds(ctx, taskIDs...)
	if err != nil {
		return nil, err
	}
	for _, t := range tasks {
		if evergreen.IsGithubMergeQueueRequester(t.Requester) {
			return nil, InputValidationError.Send(ctx, "Merge queue tasks cannot be manually scheduled.")
		}
	}
	return setTasksScheduled(ctx, url, isActive, tasks)
}

func setTasksScheduled(ctx context.Context, url string, isActive bool, tasks []task.Task) ([]*restModel.APITask, error) {
	usr := mustHaveUser(ctx)
	if err := model.SetActiveState(ctx, usr.Username(), isActive, tasks...); err != nil {
		return nil, InternalServerError.Send(ctx, err.Error())
	}

	// Get the modified tasks back out of the db
	taskIDs := make([]string, 0, len(tasks))
	for _, t := range tasks {
		taskIDs = append(taskIDs, t.Id)
	}
	return findAPITasksByIDs(ctx, url, taskIDs)
}

func abortTasksByIDs(ctx context.Context, taskIDs []string) error {
	abortInfo := task.AbortInfo{User: mustHaveUser(ctx).Username()}
	if err := task.AbortTasksByIDs(ctx, taskIDs, abortInfo); err != nil {
		return InternalServerError.Send(ctx, err.Error())
	}
	return nil
}

// findAPITasksByIDs returns the tasks with the given IDs as they currently are in the database.
func findAPITasksByIDs(ctx context.Context, logURL string, taskIDs []string) ([]*restModel.APITask, error) {
	tasks, err := findAllTasksByIds(ctx, taskIDs...)
	if err != nil {
		return nil, err
	}
	apiTasks := []*restModel.APITask{}
	for _, t := range tasks {
		apiTask := restModel.APITask{}
		err = apiTask.BuildFromService(ctx, &t, &restModel.APITaskArgs{
			LogURL: logURL,
		})
		if err != nil {
			return nil, InternalServerError.Send(ctx, err.Error())
		}

		apiTasks = append(apiTasks, &apiTask)
	}
	return apiTasks, nil
}

// GetDisplayStatus considers both child patch statuses and
// aborted status, and returns an overall status.
func getDisplayStatus(ctx context.Context, v *model.Version) (string, error) {
	status := v.Status
	if v.Aborted {
		status = evergreen.VersionAborted
	}
	if !evergreen.IsPatchRequester(v.Requester) || v.IsChild() {
		return status, nil
	}

	p, err := loaders.GetPatch(ctx, v.Id)
	if err != nil {
		return "", errors.Wrapf(err, "finding patch '%s'", v.Id)
	}
	if p == nil {
		return "", errors.Errorf("patch '%s' not found", v.Id)
	}
	allStatuses := []string{status}
	if len(p.Triggers.ChildPatches) > 0 {
		loaders.PreloadVersions(ctx, p.Triggers.ChildPatches)
	}
	for _, cp := range p.Triggers.ChildPatches {
		cpVersion, err := loaders.GetVersion(ctx, cp)
		if err != nil {
			return "", errors.Wrapf(err, "finding version for child patch '%s'", cp)
		}
		if cpVersion == nil {
			continue
		}
		if cpVersion.Aborted {
			allStatuses = append(allStatuses, evergreen.VersionAborted)
		} else {
			allStatuses = append(allStatuses, cpVersion.Status)
		}
	}
	return patch.GetCollectiveStatusFromPatchStatuses(ctx, allStatuses), nil
}

func userCanModifyPatch(ctx context.Context, u *user.DBUser, p patch.Patch) bool {
	return model.UserCanModifyPatch(ctx, u, p)
}

// buildFromGqlInput takes a PatchConfigure gql type and returns a PatchUpdate type
func buildFromGqlInput(r PatchConfigure) model.PatchUpdate {
	p := model.PatchUpdate{}
	p.Description = r.Description
	p.PatchTriggerAliases = r.PatchTriggerAliases
	for i := range r.Parameters {
		p.Parameters = append(p.Parameters, r.Parameters[i].ToService())
	}
	for _, vt := range r.VariantsTasks {
		variantTasks := patch.VariantTasks{
			Variant: vt.Variant,
			Tasks:   vt.Tasks,
		}
		for _, displayTask := range vt.DisplayTasks {
			// note that the UI does not pass ExecTasks, which tells the back-end model figure out the right execution tasks
			dt := patch.DisplayTask{Name: displayTask.Name}
			variantTasks.DisplayTasks = append(variantTasks.DisplayTasks, dt)
		}
		p.VariantsTasks = append(p.VariantsTasks, variantTasks)
	}
	return p
}

// getAPITaskFromTask builds an APITask from the given task
func getAPITaskFromTask(ctx context.Context, url string, task task.Task) (*restModel.APITask, error) {
	apiTask := restModel.APITask{}
	err := apiTask.BuildFromService(ctx, &task, &restModel.APITaskArgs{
		LogURL: url,
	})
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("converting task '%s' to APITask: %s", task.Id, err.Error()))
	}
	return &apiTask, nil
}

// getTask returns the task with the given id and execution number
func getTask(ctx context.Context, taskID string, execution *int, apiURL string) (*restModel.APITask, error) {
	dbTask, err := task.FindByIdExecution(ctx, taskID, execution)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("finding task '%s': %s", taskID, err.Error()))
	}
	if dbTask == nil {
		return nil, ResourceNotFound.Send(ctx, fmt.Sprintf("task '%s' not found", taskID))
	}
	apiTask, err := getAPITaskFromTask(ctx, apiURL, *dbTask)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("converting task '%s' to APITask: %s", taskID, err.Error()))
	}
	return apiTask, err
}

// Takes a version id and some filter criteria and returns the matching associated tasks grouped together by their build variant.
func generateBuildVariants(ctx context.Context, v *model.Version, buildVariantOpts BuildVariantOptions, logURL string) ([]*GroupedBuildVariant, error) {
	versionId := v.Id
	var variantDisplayName = map[string]string{}
	var tasksByVariant = map[string][]*restModel.APITask{}
	defaultSort := []task.TasksSortOrder{
		{Key: task.DisplayNameKey, Order: 1},
	}
	baseVersionID := ""
	if buildVariantOpts.IncludeBaseTasks == nil {
		buildVariantOpts.IncludeBaseTasks = utility.ToBoolPtr(true)
	}
	if utility.FromBoolPtr(buildVariantOpts.IncludeBaseTasks) {
		baseVersion, err := v.FindBaseVersion(ctx, false)
		if err != nil {
			return nil, errors.Wrapf(err, "finding base version for version '%s'", versionId)
		}
		if baseVersion != nil {
			baseVersionID = baseVersion.Id
		}
	}
	includeNeverActivatedTasks := false
	if buildVariantOpts.IncludeNeverActivatedTasks != nil {
		includeNeverActivatedTasks = *buildVariantOpts.IncludeNeverActivatedTasks
	}
	opts := task.GetTasksByVersionOptions{
		Statuses:      getValidTaskStatusesFilter(buildVariantOpts.Statuses),
		Variants:      buildVariantOpts.Variants,
		TaskNames:     buildVariantOpts.Tasks,
		Sorts:         defaultSort,
		BaseVersionID: baseVersionID,
		// If the version is mainline, include never-activated tasks regardless of the user's preference.
		IncludeNeverActivatedTasks: includeNeverActivatedTasks || !evergreen.IsPatchRequester(v.Requester),
	}

	tasks, _, err := task.GetTasksByVersion(ctx, versionId, opts)
	if err != nil {
		return nil, errors.Wrapf(err, "getting tasks for version '%s'", versionId)
	}

	for _, t := range tasks {
		apiTask := restModel.APITask{}
		err := apiTask.BuildFromService(ctx, &t, &restModel.APITaskArgs{
			LogURL: logURL,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "converting task '%s' to APITask: %s", t.Id, err.Error())
		}
		variantDisplayName[t.BuildVariant] = t.BuildVariantDisplayName
		tasksByVariant[t.BuildVariant] = append(tasksByVariant[t.BuildVariant], &apiTask)

	}

	result := []*GroupedBuildVariant{}
	for variant, tasks := range tasksByVariant {
		pbv := GroupedBuildVariant{
			Variant:     variant,
			DisplayName: variantDisplayName[variant],
			Tasks:       tasks,
		}
		result = append(result, &pbv)
	}

	// sort variants by name
	sort.SliceStable(result, func(i, j int) bool {
		return result[i].DisplayName < result[j].DisplayName
	})

	return result, nil
}

// modifyVersionHandler handles the boilerplate code for performing a modify version action, i.e. schedule, unschedule, restart and set priority
func modifyVersionHandler(ctx context.Context, versionID string, modification model.VersionModification) error {
	v, err := model.VersionFindOneId(ctx, versionID)
	if err != nil {
		return ResourceNotFound.Send(ctx, fmt.Sprintf("finding version '%s': %s", versionID, err.Error()))
	}
	if v == nil {
		return ResourceNotFound.Send(ctx, fmt.Sprintf("version '%s' not found", versionID))
	}
	user := mustHaveUser(ctx)
	httpStatus, err := model.ModifyVersion(ctx, *v, *user, modification)
	if err != nil {
		return mapHTTPStatusToGqlError(ctx, httpStatus, err)
	}
	return nil
}

func mapHTTPStatusToGqlError(ctx context.Context, httpStatus int, err error) *gqlerror.Error {
	switch httpStatus {
	case http.StatusInternalServerError:
		return InternalServerError.Send(ctx, err.Error())
	case http.StatusNotFound:
		return ResourceNotFound.Send(ctx, err.Error())
	case http.StatusUnauthorized:
		return Forbidden.Send(ctx, err.Error())
	case http.StatusBadRequest:
		return InputValidationError.Send(ctx, err.Error())
	default:
		return InternalServerError.Send(ctx, err.Error())
	}
}

func canRestartTask(ctx context.Context, t *task.Task) bool {
	// Cannot restart execution tasks.
	if t.IsPartOfDisplay(ctx) {
		return false
	}
	// It is possible to restart blocked display tasks. Later tasks in a display task could be blocked on
	// earlier tasks in the display task, in which case restarting the entire display task may unblock them.
	return (t.GetDisplayStatus() == evergreen.TaskStatusBlocked && t.DisplayOnly) ||
		!slices.Contains(evergreen.TaskUncompletedStatuses, t.Status)
}

func canScheduleTask(ctx context.Context, t *task.Task) bool {
	// Cannot schedule execution tasks or aborted tasks.
	if t.IsPartOfDisplay(ctx) || t.Aborted {
		return false
	}
	if t.GetDisplayStatus() != evergreen.TaskUnscheduled {
		return false
	}
	return true
}

func removeGeneralSubscriptions(usr *user.DBUser, subscriptions []event.Subscription) []string {
	filteredSubscriptions := make([]string, 0, len(subscriptions))
	for _, subscription := range subscriptions {
		if !slices.Contains(usr.GeneralSubscriptionIDs(), subscription.ID) {
			filteredSubscriptions = append(filteredSubscriptions, subscription.ID)
		}
	}

	return filteredSubscriptions
}

func getResourceTypeAndIdFromSubscriptionSelectors(ctx context.Context, selectors []restModel.APISelector) (string, string, error) {
	var id string
	var idType string
	for _, s := range selectors {
		if s.Type == nil {
			return "", "", InputValidationError.Send(ctx, "Found nil for selector type. Selector type must be a string and not nil.")
		}
		// Don't exit the loop for object and id because together they
		// describe the resource id and resource type for the subscription
		switch *s.Type {
		case "object":
			idType = *s.Data
		case "id":
			id = *s.Data
		case "project":
			idType = "project"
			id = *s.Data
			return idType, id, nil
		case "in-version":
			idType = "version"
			id = *s.Data
			return idType, id, nil
		}
	}
	if idType == "" || id == "" {
		return "", "", InputValidationError.Send(ctx, "selectors do not include a target version, build, project, or task ID")
	}
	return idType, id, nil
}

func savePublicKey(ctx context.Context, publicKeyInput PublicKeyInput) error {
	if doesPublicKeyNameAlreadyExist(ctx, publicKeyInput.Name) {
		return InputValidationError.Send(ctx, fmt.Sprintf("provided key name '%s' already exists", publicKeyInput.Name))
	}
	err := verifyPublicKey(ctx, publicKeyInput)
	if err != nil {
		return err
	}
	err = mustHaveUser(ctx).AddPublicKey(ctx, publicKeyInput.Name, publicKeyInput.Key)
	if err != nil {
		return InternalServerError.Send(ctx, fmt.Sprintf("saving public key: %s", err.Error()))
	}
	return nil
}

func verifyPublicKey(ctx context.Context, publicKey PublicKeyInput) error {
	if publicKey.Name == "" {
		return InputValidationError.Send(ctx, "public key name cannot be empty")
	}
	if strings.Contains(publicKey.Key, "${") {
		return InputValidationError.Send(ctx, "public key must not contain expansion syntax (e.g. ${example})")
	}
	_, _, _, _, err := ssh.ParseAuthorizedKey([]byte(publicKey.Key))
	if err != nil {
		return InputValidationError.Send(ctx, fmt.Sprintf("provided public key is invalid: %s", err.Error()))
	}
	return nil
}

func doesPublicKeyNameAlreadyExist(ctx context.Context, publicKeyName string) bool {
	publicKeys := mustHaveUser(ctx).PublicKeys()
	for _, pubKey := range publicKeys {
		if pubKey.Name == publicKeyName {
			return true
		}
	}
	return false
}

func getMyPublicKeys(ctx context.Context) []*restModel.APIPubKey {
	usr := mustHaveUser(ctx)
	publicKeys := []*restModel.APIPubKey{}
	for _, item := range usr.PublicKeys() {
		currName := item.Name
		currKey := item.Key
		publicKeys = append(publicKeys, &restModel.APIPubKey{Name: &currName, Key: &currKey})
	}
	sort.SliceStable(publicKeys, func(i, j int) bool {
		return *publicKeys[i].Name < *publicKeys[j].Name
	})
	return publicKeys
}

func mustHaveUser(ctx context.Context) *user.DBUser {
	u := gimlet.GetUser(ctx)
	if u == nil {
		grip.Error(ctx, message.Fields{
			"message": "no user attached to request expecting user",
		})
		return &user.DBUser{}
	}
	usr, valid := u.(*user.DBUser)
	if !valid {
		grip.Error(ctx, message.Fields{
			"message": "invalid user attached to request expecting user",
		})
		return &user.DBUser{}
	}

	return usr
}

func validateVolumeExpirationInput(ctx context.Context, expirationTime *time.Time, noExpiration *bool) error {
	if expirationTime != nil && noExpiration != nil && *noExpiration {
		return InputValidationError.Send(ctx, "cannot apply an expiration time AND set volume as non-expirable")
	}
	return nil
}

func validateVolumeName(ctx context.Context, name *string) error {
	if name == nil {
		return nil
	}
	if *name == "" {
		return InputValidationError.Send(ctx, "name cannot be empty")
	}
	usr := mustHaveUser(ctx)
	myVolumes, err := host.FindSortedVolumesByUser(ctx, usr.Id)
	if err != nil {
		return err
	}
	for _, vol := range myVolumes {
		if *name == vol.ID || *name == vol.DisplayName {
			return InputValidationError.Send(ctx, "provided volume name is already in use")
		}
	}
	return nil
}

func applyVolumeOptions(ctx context.Context, volume host.Volume, volumeOptions restModel.VolumeModifyOptions) error {
	// modify volume if volume options is not empty
	if volumeOptions != (restModel.VolumeModifyOptions{}) {
		mgr, err := cloud.GetEC2ManagerForVolume(ctx, &volume)
		if err != nil {
			return err
		}
		err = mgr.ModifyVolume(ctx, &volume, &volumeOptions)
		if err != nil {
			return InternalServerError.Send(ctx, fmt.Sprintf("applying expiration options to volume '%s': %s", volume.ID, err.Error()))
		}
	}
	return nil
}

func isPopulated(buildVariantOptions *BuildVariantOptions) bool {
	if buildVariantOptions == nil {
		return false
	}
	return len(buildVariantOptions.Tasks) > 0 || len(buildVariantOptions.Variants) > 0 || len(buildVariantOptions.Statuses) > 0
}

// getAuthorizedSettingsID returns the project/repo ID gated by @requireProjectAccess
// (settings.Id, mapped from the projectId/repoId GraphQL argument). If the caller also
// supplied projectRef.id and it differs from the authorized ID, returns an
// InputValidationError — projectRef.id is not authorized and must not be used as the
// write key. labelName is used in the error message ("projectId" or "repoId").
func getAuthorizedSettingsID(ctx context.Context, settings *restModel.APIProjectSettings, labelName string) (string, error) {
	authorizedID := utility.FromStringPtr(settings.Id)
	if settings.ProjectRef.Id != nil {
		if innerID := utility.FromStringPtr(settings.ProjectRef.Id); innerID != authorizedID {
			return "", InputValidationError.Send(ctx, fmt.Sprintf("%s '%s' does not match projectRef.id '%s'", labelName, authorizedID, innerID))
		}
	}
	return authorizedID, nil
}

func getRedactedAPIVarsForProject(ctx context.Context, projectId string) (*restModel.APIProjectVars, error) {
	vars, err := model.FindOneProjectVars(ctx, projectId)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("finding vars for project '%s': %s", projectId, err.Error()))
	}
	if vars == nil {
		return nil, ResourceNotFound.Send(ctx, fmt.Sprintf("vars for project '%s' not found", projectId))
	}
	vars = vars.RedactPrivateVars()
	res := &restModel.APIProjectVars{}
	res.BuildFromService(*vars)
	return res, nil
}

func getAPIAliasesForProject(ctx context.Context, projectId string) ([]*restModel.APIProjectAlias, error) {
	aliases, err := model.FindAliasesForProjectFromDb(ctx, projectId)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("finding aliases for project '%s': %s", projectId, err.Error()))
	}
	res := []*restModel.APIProjectAlias{}
	for _, alias := range aliases {
		apiAlias := restModel.APIProjectAlias{}
		apiAlias.BuildFromService(alias)
		res = append(res, &apiAlias)
	}
	return res, nil
}

func getAPISubscriptionsForOwner(ctx context.Context, ownerId string, ownerType event.OwnerType) ([]*restModel.APISubscription, error) {
	subscriptions, err := event.FindSubscriptionsByOwner(ctx, ownerId, ownerType)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("finding subscription for owner '%s' and type '%s': %s", ownerId, ownerType, err.Error()))
	}

	res := []*restModel.APISubscription{}
	for _, sub := range subscriptions {
		apiSubscription := restModel.APISubscription{}
		if err = apiSubscription.BuildFromService(sub); err != nil {
			return nil, InternalServerError.Send(ctx, fmt.Sprintf("converting subscription '%s' to APISubscription: %s",
				sub.ID, err.Error()))
		}
		res = append(res, &apiSubscription)
	}
	return res, nil
}

func getPointerEventList(events []restModel.APIProjectEvent) []*restModel.APIProjectEvent {
	res := make([]*restModel.APIProjectEvent, len(events))
	for i := range events {
		res[i] = &events[i]
	}
	return res
}

// groupProjects takes a list of projects and groups them by their repo. If onlyDefaultedToRepo is true,
// it groups projects that defaulted to the repo under that repo and groups the rest under "".
func groupProjects(ctx context.Context, projects []model.ProjectRef, onlyDefaultedToRepo bool) ([]*GroupedProjects, error) {
	groupsMap := make(map[string][]*restModel.APIProjectRef)

	for _, p := range projects {
		// Do not include hidden projects in the final list of grouped projects, as they are considered
		// "deleted" projects.
		if p.IsHidden() {
			continue
		}

		groupName := fmt.Sprintf("%s/%s", p.Owner, p.Repo)
		if onlyDefaultedToRepo && !p.UseRepoSettings() {
			groupName = ""
		}

		apiProjectRef := restModel.APIProjectRef{}
		if err := apiProjectRef.BuildFromService(ctx, p); err != nil {
			return nil, errors.Wrap(err, fmt.Sprintf("converting project '%s' to APIProjectRef", p.Id))
		}

		if projs, ok := groupsMap[groupName]; ok {
			groupsMap[groupName] = append(projs, &apiProjectRef)
		} else {
			groupsMap[groupName] = []*restModel.APIProjectRef{&apiProjectRef}
		}
	}

	groupsArr := []*GroupedProjects{}

	for groupName, groupedProjects := range groupsMap {
		gp := GroupedProjects{
			GroupDisplayName: groupName,
			Projects:         groupedProjects,
		}
		project := groupedProjects[0]
		if utility.FromBoolPtr(project.UseRepoSettings) {
			repoRefId := utility.FromStringPtr(project.RepoRefId)
			repoRef, err := model.FindOneRepoRef(ctx, repoRefId)
			if err != nil {
				return nil, err
			}

			if repoRef == nil {
				grip.Error(ctx, message.Fields{
					"message":     "repoRef not found",
					"repo_ref_id": repoRefId,
					"project":     project,
				})
			} else {
				apiRepoRef := restModel.APIProjectRef{}
				if err := apiRepoRef.BuildFromService(ctx, repoRef.ProjectRef); err != nil {
					return nil, errors.Wrap(err, fmt.Sprintf("converting repo '%s' to APIProjectRef", repoRef.ProjectRef.Id))
				}
				gp.Repo = &apiRepoRef
				if repoRef.ProjectRef.DisplayName != "" {
					gp.GroupDisplayName = repoRef.ProjectRef.DisplayName
				}
			}
		}

		groupsArr = append(groupsArr, &gp)
	}

	sort.SliceStable(groupsArr, func(i, j int) bool {
		return groupsArr[i].GroupDisplayName < groupsArr[j].GroupDisplayName
	})
	return groupsArr, nil
}

// getValidTaskStatusesFilter returns a slice of task statuses that are valid and are searchable.
// It returns an empty array if all is included as one of the entries
func getValidTaskStatusesFilter(statuses []string) []string {
	filteredStatuses := []string{}
	if slices.Contains(statuses, evergreen.TaskAll) {
		return filteredStatuses
	}
	filteredStatuses = utility.StringSliceIntersection(evergreen.TaskStatuses, statuses)
	return filteredStatuses
}

func bbGetCreatedTicketsPointers(ctx context.Context, taskId string) ([]*thirdparty.JiraTicket, error) {
	events, err := event.Find(ctx, event.TaskEventsForId(taskId))
	if err != nil {
		return nil, err
	}

	var results []*thirdparty.JiraTicket
	var searchTickets []string
	for _, evt := range events {
		data := evt.Data.(*event.TaskEventData)
		if evt.EventType == event.TaskJiraAlertCreated {
			searchTickets = append(searchTickets, data.JiraIssue)
		}
	}
	settings := evergreen.GetEnvironment().Settings()
	jiraHandler, err := thirdparty.NewJiraHandler(*settings.Jira.Export())
	if err != nil {
		return nil, err
	}
	for _, ticket := range searchTickets {
		jiraIssue, err := jiraHandler.GetIssue(ctx, ticket)
		if err != nil {
			return nil, err
		}
		if jiraIssue == nil {
			continue
		}
		results = append(results, jiraIssue)
	}

	return results, nil
}

// getHostRequestOptions validates and transforms user-specified spawn host input
func getHostRequestOptions(ctx context.Context, usr *user.DBUser, spawnHostInput *SpawnHostInput) (*restModel.HostRequestOptions, error) {
	var t *task.Task
	taskID := utility.FromStringPtr(spawnHostInput.TaskID)
	if taskID != "" {
		var err error
		t, err = task.FindOneId(ctx, taskID)
		if err != nil {
			return nil, InternalServerError.Send(ctx, fmt.Sprintf("finding task '%s': %s", taskID, err.Error()), err)
		}
		if t == nil {
			return nil, ResourceNotFound.Send(ctx, fmt.Sprintf("task '%s' not found", taskID))
		}
		if err = checkProjectAccess(ctx, t.Project, ProjectPermissionTasks, AccessLevelView); err != nil {
			return nil, err
		}
	}

	if spawnHostInput.SavePublicKey {
		if err := savePublicKey(ctx, *spawnHostInput.PublicKey); err != nil {
			return nil, err
		}
	}
	dist, err := distro.FindOneId(ctx, spawnHostInput.DistroID)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("finding distro '%s': %s", spawnHostInput.DistroID, err.Error()))
	}
	if dist == nil {
		return nil, ResourceNotFound.Send(ctx, fmt.Sprintf("distro '%s' not found", spawnHostInput.DistroID))
	}

	options := &restModel.HostRequestOptions{
		DistroID:             spawnHostInput.DistroID,
		TaskID:               taskID,
		Region:               spawnHostInput.Region,
		KeyName:              spawnHostInput.PublicKey.Key,
		IsVirtualWorkstation: spawnHostInput.IsVirtualWorkStation,
		NoExpiration:         spawnHostInput.NoExpiration,
		SetupScript:          utility.FromStringPtr(spawnHostInput.SetUpScript),
		UserData:             utility.FromStringPtr(spawnHostInput.UserDataScript),
		HomeVolumeSize:       utility.FromIntPtr(spawnHostInput.HomeVolumeSize),
		HomeVolumeID:         utility.FromStringPtr(spawnHostInput.VolumeID),
		Expiration:           spawnHostInput.Expiration,
	}
	if spawnHostInput.SleepSchedule != nil {
		options.SleepScheduleOptions = host.SleepScheduleOptions{
			WholeWeekdaysOff: spawnHostInput.SleepSchedule.WholeWeekdaysOff,
			DailyStartTime:   spawnHostInput.SleepSchedule.DailyStartTime,
			DailyStopTime:    spawnHostInput.SleepSchedule.DailyStopTime,
			TimeZone:         spawnHostInput.SleepSchedule.TimeZone,
		}
	}

	if utility.FromBoolPtr(spawnHostInput.UseProjectSetupScript) {
		if t == nil {
			return nil, InputValidationError.Send(ctx, "A valid task ID must be supplied when useProjectSetupScript is set to true.")
		}
		options.UseProjectSetupScript = *spawnHostInput.UseProjectSetupScript
	}

	if utility.FromBoolPtr(spawnHostInput.SpawnHostsStartedByTask) {
		if t == nil {
			return nil, InputValidationError.Send(ctx, "A valid task ID must be supplied when SpawnHostsStartedByTask is set to true.")
		}
		if err = data.CreateHostsFromTask(ctx, evergreen.GetEnvironment(), t, *usr, spawnHostInput.PublicKey.Key); err != nil {
			return nil, InternalServerError.Send(ctx, fmt.Sprintf("spawning hosts from task '%s': %s", *spawnHostInput.TaskID, err.Error()))
		}
	}

	// Only allow debug spawn host if the host is being spawned by a task.
	if utility.FromBoolPtr(spawnHostInput.IsDebug) && t == nil {
		return nil, InputValidationError.Send(ctx, "Debug spawn hosts can only be spawned by a task.")
	}
	options.IsDebug = utility.FromBoolPtr(spawnHostInput.IsDebug)

	if utility.FromStringPtr(spawnHostInput.SetupStepNumber) != "" {
		if !options.IsDebug {
			return nil, InputValidationError.Send(ctx, "setupStepNumber can only be set when isDebug is true.")
		}
		options.SetupStepNumber = *spawnHostInput.SetupStepNumber
	}

	return options, nil
}

func getAPIProjectRef(ctx context.Context, projectId *string) (*restModel.APIProjectRef, error) {
	// If project ID is the only field requested we can return it without a database call.
	if !requiresDBRead(ctx, []string{"id"}) {
		return &restModel.APIProjectRef{
			Id: projectId,
		}, nil
	}

	projectRef, err := loaders.GetProject(ctx, utility.FromStringPtr(projectId))
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("finding merged project ref for project '%s': %s", utility.FromStringPtr(projectId), err.Error()), err)
	}
	if projectRef == nil {
		return nil, nil
	}
	apiProjectRef := restModel.APIProjectRef{}
	if err = apiProjectRef.BuildFromService(ctx, *projectRef); err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("converting project '%s' to APIProjectRef: %s", projectRef.Id, err.Error()))
	}
	return &apiProjectRef, nil
}

//////////////////////////////////
// Helper functions for task logs.
//////////////////////////////////

func getTaskLogs(ctx context.Context, obj *TaskLogs, logType task.TaskLogType) ([]*apimodels.LogMessage, error) {
	dbTask, err := task.FindOneIdAndExecution(ctx, obj.TaskID, obj.Execution)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("finding task '%s': %s", obj.TaskID, err.Error()))
	}
	if evergreen.IsUnstartedTaskStatus(dbTask.Status) {
		return []*apimodels.LogMessage{}, nil
	}

	it, err := dbTask.GetTaskLogs(ctx, task.TaskLogGetOptions{
		LogType: logType,
		TailN:   100,
	})
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("getting logs for task '%s': %s", dbTask.Id, err.Error()))
	}

	lines, err := apimodels.ReadLogToSlice(it)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("reading logs for task '%s': %s", dbTask.Id, err.Error()))
	}

	return lines, nil
}

//////////////////////////////////////////
// Helper functions for task test results.
//////////////////////////////////////////

func convertTestFilterOptions(ctx context.Context, dbTask *task.Task, opts *TestFilterOptions) (*task.FilterOptions, error) {
	if opts == nil {
		return nil, nil
	}

	sort, baseTaskOpts, err := convertTestSortOptions(ctx, dbTask, opts.Sort)
	if err != nil {
		return nil, err
	}

	return &task.FilterOptions{
		TestName:            utility.FromStringPtr(opts.TestName),
		ExcludeDisplayNames: utility.FromBoolPtr(opts.ExcludeDisplayNames),
		Statuses:            opts.Statuses,
		GroupID:             utility.FromStringPtr(opts.GroupID),
		Sort:                sort,
		Limit:               utility.FromIntPtr(opts.Limit),
		Page:                utility.FromIntPtr(opts.Page),
		BaseTasks:           baseTaskOpts,
	}, nil
}

func convertTestSortOptions(ctx context.Context, dbTask *task.Task, opts []*TestSortOptions) ([]testresult.SortBy, []task.Task, error) {
	baseTaskOpts, err := getBaseTaskTestResultsOptions(ctx, dbTask)
	if err != nil {
		return nil, nil, err
	}

	var sort []testresult.SortBy
	for _, o := range opts {
		var key string
		switch o.SortBy {
		case TestSortCategoryStatus:
			key = testresult.SortByStatusKey
		case TestSortCategoryDuration:
			key = testresult.SortByDurationKey
		case TestSortCategoryTestName:
			key = testresult.SortByTestNameKey
		case TestSortCategoryStartTime:
			key = testresult.SortByStartKey
		case TestSortCategoryBaseStatus:
			if len(baseTaskOpts) == 0 {
				// Only sort by base status if we know there
				// are base task options we can send to the
				// results service.
				continue
			}
			key = testresult.SortByBaseStatusKey
		}

		sort = append(sort, testresult.SortBy{Key: key, OrderDSC: o.Direction == SortDirectionDesc})
	}

	return sort, baseTaskOpts, nil
}

func getBaseTaskTestResultsOptions(ctx context.Context, dbTask *task.Task) ([]task.Task, error) {
	if dbTask == nil {
		return nil, nil
	}

	var (
		baseTask *task.Task
		tasks    []task.Task
		err      error
	)

	if dbTask.Requester == evergreen.RepotrackerVersionRequester {
		baseTask, err = dbTask.FindTaskOnPreviousCommit(ctx)
	} else {
		baseTask, err = dbTask.FindTaskOnBaseCommit(ctx)
	}
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("finding base task for task '%s': %s", dbTask.Id, err.Error()))
	}

	if baseTask != nil {
		tasks, err = baseTask.GetTestResultsTasks(ctx)
		if err != nil {
			return nil, InternalServerError.Send(ctx, fmt.Sprintf("creating test results task options for base task '%s': %s", baseTask.Id, err.Error()))
		}
	}

	return tasks, nil
}

func handleDistroOnSaveOperation(ctx context.Context, distroID string, onSave DistroOnSaveOperation, userID string) (int, error) {
	noHostsUpdated := 0
	if onSave == DistroOnSaveOperationNone {
		return noHostsUpdated, nil
	}

	hosts, err := host.Find(ctx, host.ByDistroIDs(distroID))
	if err != nil {
		return noHostsUpdated, errors.Wrap(err, fmt.Sprintf("finding hosts for distro '%s'", distroID))
	}

	switch onSave {
	case DistroOnSaveOperationDecommission:
		const decommissionReason = "hosts in the distro were decommissioned from the distro page"
		if err = host.DecommissionHostsWithDistroId(ctx, distroID, decommissionReason); err != nil {
			return noHostsUpdated, errors.Wrap(err, fmt.Sprintf("decommissioning hosts for distro '%s'", distroID))
		}
		for _, h := range hosts {
			event.LogHostStatusChanged(ctx, h.Id, h.Status, evergreen.HostDecommissioned, userID, decommissionReason)
		}
	case DistroOnSaveOperationReprovision:
		failed := []string{}
		for _, h := range hosts {
			if _, err = api.GetReprovisionToNewCallback(ctx, evergreen.GetEnvironment(), userID)(&h); err != nil {
				failed = append(failed, h.Id)
			}
		}
		if len(failed) > 0 {
			return len(hosts) - len(failed), errors.New(fmt.Sprintf("marking the following hosts for reprovision: %s", strings.Join(failed, ", ")))
		}
	case DistroOnSaveOperationRestartJasper:
		failed := []string{}
		for _, h := range hosts {
			if _, err = api.GetRestartJasperCallback(ctx, evergreen.GetEnvironment(), userID)(&h); err != nil {
				failed = append(failed, h.Id)
			}
		}
		if len(failed) > 0 {
			return len(hosts) - len(failed), errors.New(fmt.Sprintf("marking the following hosts for Jasper service restart: %s", strings.Join(failed, ", ")))
		}
	}

	return len(hosts), nil
}

func userHasDistroPermission(ctx context.Context, u *user.DBUser, distroId string, requiredLevel int) bool {
	opts := gimlet.PermissionOpts{
		Resource:      distroId,
		ResourceType:  evergreen.DistroResourceType,
		Permission:    evergreen.PermissionDistroSettings,
		RequiredLevel: requiredLevel,
	}
	return u.HasPermission(ctx, opts)
}

func userHasHostPermission(ctx context.Context, u *user.DBUser, distroId string, requiredLevel int, startedBy string) bool {
	opts := gimlet.PermissionOpts{
		Resource:      distroId,
		ResourceType:  evergreen.DistroResourceType,
		Permission:    evergreen.PermissionHosts,
		RequiredLevel: requiredLevel,
	}
	return u.Username() == startedBy || u.HasPermission(ctx, opts)
}

func userHasVolumePermission(ctx context.Context, u *user.DBUser, volumeId string, createdBy string) bool {
	opts := gimlet.PermissionOpts{
		Resource:      evergreen.SuperUserPermissionsID,
		ResourceType:  evergreen.SuperUserResourceType,
		Permission:    evergreen.PermissionAdminSettings,
		RequiredLevel: evergreen.AdminSettingsEdit.Value,
	}
	return u.Username() == createdBy || u.HasPermission(ctx, opts)
}

// canViewUserSubscriptions returns whether the requesting user is allowed to
// view the personal subscriptions belonging to ownerUserID. A user may view
// their own subscriptions, and superusers may view anyone's.
func canViewUserSubscriptions(ctx context.Context, ownerUserID string) bool {
	u := mustHaveUser(ctx)
	if u.Username() == ownerUserID {
		return true
	}
	return u.HasPermission(ctx, gimlet.PermissionOpts{
		Resource:      evergreen.SuperUserPermissionsID,
		ResourceType:  evergreen.SuperUserResourceType,
		Permission:    evergreen.PermissionAdminSettings,
		RequiredLevel: evergreen.AdminSettingsEdit.Value,
	})
}

func userHasProjectSettingsPermission(ctx context.Context, u *user.DBUser, projectId string, requiredLevel int) bool {
	opts := gimlet.PermissionOpts{
		Resource:      projectId,
		ResourceType:  evergreen.ProjectResourceType,
		Permission:    evergreen.PermissionProjectSettings,
		RequiredLevel: requiredLevel,
	}
	return u.HasPermission(ctx, opts)
}

func makeDistroEvent(ctx context.Context, entry event.EventLogEntry) (*DistroEvent, error) {
	data, ok := entry.Data.(*event.DistroEventData)
	if !ok {
		return nil, errors.New("casting distro event data")
	}

	after, err := interfaceToMap(ctx, data.After)
	if err != nil {
		return nil, errors.Wrapf(err, "converting 'after' field to map")
	}

	before, err := interfaceToMap(ctx, data.Before)
	if err != nil {
		return nil, errors.Wrapf(err, "converting 'before' field to map")
	}

	legacyData, err := interfaceToMap(ctx, data.Data)
	if err != nil {
		return nil, errors.Wrapf(err, "converting legacy 'data' field to map")
	}

	user := data.User
	if user == "" {
		// Use legacy UserId field if User is undefined
		user = data.UserId
	}

	return &DistroEvent{
		After:     after,
		Before:    before,
		Data:      legacyData,
		Timestamp: entry.Timestamp,
		User:      user,
	}, nil
}

func makeAdminEvent(ctx context.Context, entry event.EventLogEntry) (*AdminEvent, error) {
	data, ok := entry.Data.(*event.AdminEventData)
	if !ok {
		return nil, errors.New("casting admin event data")
	}

	after, err := interfaceToMap(ctx, data.Changes.After)
	if err != nil {
		return nil, errors.Wrapf(err, "converting 'after' field to map")
	}

	before, err := interfaceToMap(ctx, data.Changes.Before)
	if err != nil {
		return nil, errors.Wrapf(err, "converting 'before' field to map")
	}

	return &AdminEvent{
		After:     after,
		Before:    before,
		Section:   utility.ToStringPtr(data.Section),
		Timestamp: entry.Timestamp,
		User:      data.User,
	}, nil
}

func interfaceToMap(ctx context.Context, data any) (map[string]any, error) {
	if data == nil {
		return nil, nil
	}

	mapField := map[string]any{}
	marshalledData, err := bson.Marshal(data)
	if err != nil {
		return nil, errors.Wrapf(err, "marshalling data")
	}

	if err = bson.Unmarshal(marshalledData, &mapField); err != nil {
		return nil, errors.Wrapf(err, "unmarshalling data")
	}

	return mapField, nil
}

func concurrentlyBuildVersionsMatchingTasksMap(ctx context.Context, versions []model.Version, opts task.HasMatchingTasksOptions) (map[string]bool, error) {
	wg := sync.WaitGroup{}
	input := make(chan model.Version, len(versions))
	output := make(chan string, len(versions))
	catcher := grip.NewBasicCatcher()
	hasMatchingTasksMap := map[string]bool{}

	// Populate the input channel that the goroutines will read from.
	for _, v := range versions {
		input <- v
	}
	close(input)

	// Limit number of parallel requests to the DB.
	const maxParallel = 20
	workers := util.Min(maxParallel, len(versions))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range input {
				hasMatchingTasks, err := task.HasMatchingTasks(ctx, i.Id, opts)
				if err != nil {
					catcher.Add(err)
					continue
				}
				if hasMatchingTasks {
					output <- i.Id
				}
			}
		}()
	}
	wg.Wait()
	close(output)

	if catcher.HasErrors() {
		return nil, errors.Wrap(catcher.Resolve(), "finding matching tasks")
	}

	for versionId := range output {
		hasMatchingTasksMap[versionId] = true
	}

	return hasMatchingTasksMap, nil
}

func collapseCommit(ctx context.Context, mainlineCommits MainlineCommits, mainlineCommitVersion *MainlineCommitVersion, version model.Version) {
	if len(mainlineCommits.Versions) > 0 {
		lastMainlineCommit := mainlineCommits.Versions[len(mainlineCommits.Versions)-1]
		if lastMainlineCommit.RolledUpVersions != nil {
			lastMainlineCommit.RolledUpVersions = append(lastMainlineCommit.RolledUpVersions, &version)
		} else {
			mainlineCommitVersion.RolledUpVersions = []*model.Version{&version}
		}
	} else {
		mainlineCommitVersion.RolledUpVersions = []*model.Version{&version}
	}
}

func checkProjectAccess(ctx context.Context, projectID string, permission ProjectPermission, access AccessLevel) error {
	requiredPermission, permissionInfo, err := getProjectPermissionLevel(permission, access)
	if err != nil {
		return InputValidationError.Send(ctx, fmt.Sprintf("invalid permission and access level configuration: %s", err.Error()))
	}
	return checkProjectPermission(ctx, projectID, requiredPermission, permissionInfo)
}

// checkChildPatchTasksAccess checks that the user has the given access on the project of every task that belongs
// to a child patch of the version rather than to the version itself.
func checkChildPatchTasksAccess(ctx context.Context, versionID string, tasks []task.Task, permission ProjectPermission, access AccessLevel) error {
	checkedProjects := map[string]bool{}
	for _, t := range tasks {
		if t.Version == versionID || checkedProjects[t.Project] {
			continue
		}
		if err := checkProjectAccess(ctx, t.Project, permission, access); err != nil {
			projectName := t.Project
			if identifier, identifierErr := model.GetIdentifierForProject(ctx, t.Project); identifierErr == nil && identifier != "" {
				projectName = identifier
			}
			_, permissionInfo, _ := getProjectPermissionLevel(permission, access)
			return Forbidden.Send(ctx, fmt.Sprintf("task '%s' belongs to a child patch in project '%s', which requires '%s' permission on that project", t.Id, projectName, strings.ToLower(permissionInfo.Description)))
		}
		checkedProjects[t.Project] = true
	}
	return nil
}

func checkProjectPermission(ctx context.Context, projectID string, requiredPermission string, permissionInfo evergreen.PermissionLevel) error {
	usr := mustHaveUser(ctx)
	if usr.HasPermission(ctx, gimlet.PermissionOpts{
		Resource:      projectID,
		ResourceType:  evergreen.ProjectResourceType,
		Permission:    requiredPermission,
		RequiredLevel: permissionInfo.Value,
	}) {
		return nil
	}

	if requiredPermission == evergreen.PermissionProjectSettings && permissionInfo.Value == evergreen.ProjectSettingsView.Value {
		// If we're trying to view a repo project, check if the user has view permission for any branch project instead.
		hasPermission, err := model.UserHasRepoViewPermission(ctx, usr, projectID)
		if err != nil {
			return InternalServerError.Send(ctx, fmt.Sprintf("problem checking repo view permission: %s", err.Error()))
		}
		if hasPermission {
			return nil
		}
	}

	return Forbidden.Send(ctx, fmt.Sprintf("user '%s' does not have permission to '%s' for the project '%s'", usr.Username(), strings.ToLower(permissionInfo.Description), projectID))
}

// getProjectPermissionLevel takes in ProjectPermission and AccessLevel (GraphQL-specific variables) and returns
// the equivalent Evergreen permission constants defined in globals.go.
func getProjectPermissionLevel(projectPermission ProjectPermission, access AccessLevel) (requiredPermission string, permissionInfo evergreen.PermissionLevel, err error) {
	var permission string
	var permissionLevel evergreen.PermissionLevel

	switch projectPermission {
	case ProjectPermissionSettings:
		permission = evergreen.PermissionProjectSettings
		if access == AccessLevelEdit {
			permissionLevel = evergreen.ProjectSettingsEdit
		} else if access == AccessLevelView {
			permissionLevel = evergreen.ProjectSettingsView
		} else {
			return "", permissionLevel, errors.Errorf("invalid access level for %s", evergreen.PermissionProjectSettings)
		}
	case ProjectPermissionPatches:
		permission = evergreen.PermissionPatches
		if access == AccessLevelAdmin {
			permissionLevel = evergreen.PatchSubmitAdmin
		} else if access == AccessLevelEdit {
			permissionLevel = evergreen.PatchSubmit
		} else {
			return "", permissionLevel, errors.Errorf("invalid access level for %s", evergreen.PermissionPatches)
		}
	case ProjectPermissionTasks:
		permission = evergreen.PermissionTasks
		if access == AccessLevelAdmin {
			permissionLevel = evergreen.TasksAdmin
		} else if access == AccessLevelEdit {
			permissionLevel = evergreen.TasksBasic
		} else if access == AccessLevelView {
			permissionLevel = evergreen.TasksView
		} else {
			return "", permissionLevel, errors.Errorf("invalid access level for %s", evergreen.PermissionTasks)
		}
	case ProjectPermissionAnnotations:
		permission = evergreen.PermissionAnnotations
		if access == AccessLevelEdit {
			permissionLevel = evergreen.AnnotationsModify
		} else if access == AccessLevelView {
			permissionLevel = evergreen.AnnotationsView
		} else {
			return "", permissionLevel, errors.Errorf("invalid access level for %s", evergreen.PermissionAnnotations)
		}
	case ProjectPermissionLogs:
		permission = evergreen.PermissionLogs
		if access == AccessLevelView {
			permissionLevel = evergreen.LogsView
		} else {
			return "", permissionLevel, errors.Errorf("invalid access level for %s", evergreen.PermissionLogs)
		}
	default:
		return "", permissionLevel, errors.New("invalid project permission")
	}

	return permission, permissionLevel, nil
}

func isPatchAuthorForTask(ctx context.Context, obj *restModel.APITask) (bool, error) {
	authUser := gimlet.GetUser(ctx)
	patchID := utility.FromStringPtr(obj.Version)
	if slices.Contains(evergreen.PatchRequesters, utility.FromStringPtr(obj.Requester)) {
		p, err := loaders.GetPatch(ctx, patchID)
		if err != nil {
			return false, InternalServerError.Send(ctx, fmt.Sprintf("finding patch '%s': %s", patchID, err.Error()), err)
		}
		if p == nil {
			return false, ResourceNotFound.Send(ctx, fmt.Sprintf("patch '%s' not found", patchID))
		}
		if p.Author == authUser.Username() {
			return true, nil
		}
	}
	return false, nil
}

func hasLogViewPermission(ctx context.Context, obj *restModel.APITask) bool {
	authUser := gimlet.GetUser(ctx)
	permissions := gimlet.PermissionOpts{
		Resource:      *obj.ProjectId,
		ResourceType:  evergreen.ProjectResourceType,
		Permission:    evergreen.PermissionLogs,
		RequiredLevel: evergreen.LogsView.Value,
	}
	return authUser.HasPermission(ctx, permissions)
}

func hasAnnotationPermission(ctx context.Context, obj *restModel.APITask, requiredLevel int) (bool, error) {
	authUser := gimlet.GetUser(ctx)
	permissions := gimlet.PermissionOpts{
		Resource:      *obj.ProjectId,
		ResourceType:  evergreen.ProjectResourceType,
		Permission:    evergreen.PermissionAnnotations,
		RequiredLevel: requiredLevel,
	}
	if authUser.HasPermission(ctx, permissions) {
		return true, nil
	}
	return isPatchAuthorForTask(ctx, obj)
}

func annotationPermissionHelper(ctx context.Context, taskID string, execution *int) error {
	t, err := getTask(ctx, taskID, execution, "")
	if err != nil {
		return err
	}
	canModify, err := hasAnnotationPermission(ctx, t, evergreen.AnnotationsModify.Value)
	if err != nil {
		return err
	}
	if !canModify {
		return Forbidden.Send(ctx, fmt.Sprintf("not authorized to modify annotation for task '%s'", taskID))
	}
	return nil
}

// flattenOtelVariables "flattens" one level of a string map. Any maps that are found as a value within the map are moved to the top level of the map, with "topkey.nestedkey" as their new key, in line with Honeycomb best practices.
func flattenOtelVariables(vars map[string]any) map[string]any {
	flattenedVars := map[string]any{}
	for k, v := range vars {
		if valueMap, isMap := v.(map[string]any); isMap {
			for nestedKey, nestedValue := range valueMap {
				flattenedVars[k+"."+nestedKey] = nestedValue
			}
		} else {
			flattenedVars[k] = v
		}
	}
	return flattenedVars
}

func setSingleTaskPriority(ctx context.Context, url string, taskID string, priority int) (*restModel.APITask, error) {
	t, err := task.FindOneId(ctx, taskID)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("fetching task '%s': %s", taskID, err.Error()))
	}
	if t == nil {
		return nil, ResourceNotFound.Send(ctx, fmt.Sprintf("task '%s' not found", taskID))
	}
	authUser := mustHaveUser(ctx)
	if priority > evergreen.MaxTaskPriority {
		requiredPermission := gimlet.PermissionOpts{
			Resource:      t.Project,
			ResourceType:  evergreen.ProjectResourceType,
			Permission:    evergreen.PermissionTasks,
			RequiredLevel: evergreen.TasksAdmin.Value,
		}
		isTaskAdmin := authUser.HasPermission(ctx, requiredPermission)
		if !isTaskAdmin {
			return nil, Forbidden.Send(ctx, fmt.Sprintf("not authorized to set priority %v, can only set priority less than or equal to %v", priority, evergreen.MaxTaskPriority))
		}
	}
	if err = model.SetTaskPriority(ctx, *t, int64(priority), authUser.Username()); err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("setting task priority for '%s': %s", taskID, err.Error()))
	}

	t, err = task.FindOneId(ctx, taskID)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("fetching task '%s': %s", taskID, err.Error()))
	}
	if t == nil {
		return nil, ResourceNotFound.Send(ctx, fmt.Sprintf("task '%s' not found", taskID))
	}
	apiTask, err := getAPITaskFromTask(ctx, url, *t)
	return apiTask, err
}

// buildOptionsFromParentArgs builds patch query options from the parent resolver's args
func buildOptionsFromParentArgs(ctx context.Context, fc *graphql.FieldContext) (patch.ProjectOrUserPatchesOptions, error) {
	patchesInput, ok := fc.Parent.Args["patchesInput"].(PatchesInput)
	if !ok {
		return patch.ProjectOrUserPatchesOptions{}, InternalServerError.Send(ctx, "failed to get patchesInput from parent args")
	}

	opts := patch.ProjectOrUserPatchesOptions{
		PatchName:     patchesInput.PatchName,
		Statuses:      patchesInput.Statuses,
		Page:          patchesInput.Page,
		Limit:         patchesInput.Limit,
		IncludeHidden: patchesInput.IncludeHidden,
		Requesters:    patchesInput.Requesters,
		CountLimit:    utility.FromIntPtr(patchesInput.CountLimit),
	}

	// Handle merge queue filter
	if utility.FromBoolPtr(patchesInput.OnlyMergeQueue) {
		opts.Requesters = []string{evergreen.GithubMergeRequester}
	}

	// Get the parent object to determine if this is a project or user query.
	// The parent.Parent should be a Project or User resolver.
	if fc.Parent.Parent == nil {
		// Fail closed: proceeding without either parent would return
		// unfiltered patches.
		return patch.ProjectOrUserPatchesOptions{}, InternalServerError.Send(ctx, "patches field queried without a project or user parent")
	}
	switch grandparent := fc.Parent.Parent.Result.(type) {
	case *restModel.APIProjectRef:
		opts.Project = grandparent.Id
	case *user.DBUser:
		opts.Author = utility.ToStringPtr(grandparent.Id)
		// User patches are not gated by @requireProjectAccess like project
		// queries, so restrict them to the caller's permitted projects.
		permittedProjects, err := data.PermittedProjectsForUserPatches(ctx, mustHaveUser(ctx), grandparent.Id)
		if err != nil {
			return patch.ProjectOrUserPatchesOptions{}, InternalServerError.Send(ctx, fmt.Sprintf("resolving caller's permitted projects: %s", err.Error()))
		}
		opts.PermittedProjects = permittedProjects
	default:
		// Fail closed: only project and user parents are supported, and
		// proceeding without either would return unfiltered patches.
		return patch.ProjectOrUserPatchesOptions{}, InternalServerError.Send(ctx, "patches field queried without a project or user parent")
	}

	return opts, nil
}

// apiParsleyFiltersToService converts a list of APIParsleyFilters into the
// service-layer parsley.Filter type used by the GraphQL ParsleyFilter type.
func apiParsleyFiltersToService(filters []restModel.APIParsleyFilter) []*parsley.Filter {
	res := make([]*parsley.Filter, 0, len(filters))
	for _, f := range filters {
		serviceFilter := f.ToService()
		res = append(res, &serviceFilter)
	}
	return res
}

// getPrevTask finds a mainline task's previous run that matches the given statuses.
// Note that PreviousCompletedTask defaults to completed statuses if the array is empty.
func getPrevTask(ctx context.Context, obj *restModel.APITask, statuses []string) (*restModel.APITask, error) {
	tsk, err := obj.ToService()
	if err != nil {
		return nil, err
	}

	if tsk.IsPatchRequest() {
		return nil, InputValidationError.Send(ctx, "cannot get previous task for patch")
	}

	prevTask, err := tsk.PreviousCompletedTask(ctx, utility.FromStringPtr(obj.ProjectId), statuses)
	if err != nil {
		return nil, err
	}
	if prevTask == nil {
		return nil, nil
	}

	apiTask := &restModel.APITask{}
	err = apiTask.BuildFromService(ctx, prevTask, nil)
	if err != nil {
		return nil, err
	}

	return apiTask, nil
}

// getNextTask finds a mainline task's next run that matches the given statuses.
func getNextTask(ctx context.Context, obj *restModel.APITask, statuses []string) (*restModel.APITask, error) {
	tsk, err := obj.ToService()
	if err != nil {
		return nil, err
	}

	if tsk.IsPatchRequest() {
		return nil, InputValidationError.Send(ctx, "cannot get next task for patch")
	}

	nextTask, err := tsk.NextCompletedTask(ctx, utility.FromStringPtr(obj.ProjectId), statuses)
	if err != nil {
		return nil, err
	}
	if nextTask == nil {
		return nil, nil
	}

	apiTask := &restModel.APITask{}
	err = apiTask.BuildFromService(ctx, nextTask, nil)
	if err != nil {
		return nil, err
	}

	return apiTask, nil
}

// Traverse an operation's parents to see if a Waterfall field exists.
// Return it if so, otherwise return nil without error
func getWaterfallFromContext(ctx context.Context) (*Waterfall, bool) {
	for fc := graphql.GetFieldContext(ctx); fc != nil; fc = fc.Parent {
		if w, ok := fc.Result.(*Waterfall); ok {
			return w, true
		}
	}
	return nil, false
}

// Grab options provided to parent waterfall resolver for use in nested resolvers
func getWaterfallFilterOptionsFromContext(ctx context.Context) model.WaterfallOptions {
	for fc := graphql.GetFieldContext(ctx); fc != nil; fc = fc.Parent {
		if options, ok := fc.Args["options"].(WaterfallOptions); ok && fc.Object == "Query" && fc.Field.Name == "waterfall" {
			// Ignore options if this flag is specified
			if utility.FromBoolTPtr(options.IncludeAllBuildsAndTasks) {
				return model.WaterfallOptions{}
			}
			return model.WaterfallOptions{
				OmitInactiveBuilds:   utility.FromBoolPtr(options.OmitInactiveBuilds),
				Statuses:             utility.FilterSlice(options.Statuses, func(s string) bool { return s != "" }),
				Tasks:                utility.FilterSlice(options.Tasks, func(s string) bool { return s != "" }),
				TaskTags:             utility.FilterSlice(options.TaskTags, func(s string) bool { return s != "" }),
				TaskCaseSensitive:    utility.FromBoolTPtr(options.TaskCaseSensitive),
				Variants:             utility.FilterSlice(options.Variants, func(s string) bool { return s != "" }),
				VariantTags:          utility.FilterSlice(options.VariantTags, func(s string) bool { return s != "" }),
				VariantCaseSensitive: utility.FromBoolTPtr(options.TaskCaseSensitive),
			}
		}
	}
	return model.WaterfallOptions{}
}

// testQuarantineChange describes a requested change to a test's manual
// quarantine state. existingJiraTicketsToLink and justification are optional.
type testQuarantineChange struct {
	taskID                    string
	testName                  string
	isManuallyQuarantined     bool
	existingJiraTicketsToLink []string
	justification             string
}

// setTestQuarantineState updates the quarantine state for the test on the
// given task.
func setTestQuarantineState(ctx context.Context, change testQuarantineChange) (*restModel.APITest, error) {
	t, err := task.FindOneId(ctx, change.taskID)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("fetching task '%s': %s", change.taskID, err.Error()))
	}
	if t == nil {
		return nil, ResourceNotFound.Send(ctx, fmt.Sprintf("task '%s' not found", change.taskID))
	}
	if t.DisplayOnly {
		return nil, InputValidationError.Send(ctx, "cannot modify test quarantine state on display tasks, select an execution task instead")
	}
	if change.isManuallyQuarantined {
		if err = validateQuarantineJiraTickets(ctx, t.Project, change.existingJiraTicketsToLink); err != nil {
			return nil, err
		}
	}
	displayTaskName, err := t.GetDisplayTaskName(ctx)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("fetching display task name for task '%s': %s", change.taskID, err.Error()))
	}
	metadata := newTaskQuarantineMetadata(ctx, t)
	metadata.ExistingJiraTicketsToLink = thirdparty.NormalizeJiraTicketKeys(change.existingJiraTicketsToLink)
	metadata.Justification = strings.TrimSpace(change.justification)
	if err = data.SetTestQuarantined(ctx, t.Project, t.BuildVariant, t.DisplayName, displayTaskName, change.testName, change.isManuallyQuarantined, metadata); err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("setting quarantine state to '%t' for test '%s' on task '%s' on build variant '%s' on project '%s': %s", change.isManuallyQuarantined, change.testName, change.taskID, t.BuildVariant, t.Project, err.Error()))
	}
	return buildQuarantineMutationResponse(ctx, t, change.testName, change.isManuallyQuarantined)
}

// validateQuarantineJiraTickets checks that each ticket is a well-formed Jira
// key and that at least one ticket is given if the project requires it. This
// only validates the form, not that it actually exists in Jira.
func validateQuarantineJiraTickets(ctx context.Context, projectID string, existingJiraTicketsToLink []string) error {
	for _, ticket := range existingJiraTicketsToLink {
		if !thirdparty.IsValidJiraTicketKey(thirdparty.NormalizeJiraTicketKey(ticket)) {
			return InputValidationError.Send(ctx, fmt.Sprintf("'%s' is not a valid Jira ticket key, expected a key like 'BF-123'", ticket))
		}
	}
	if len(existingJiraTicketsToLink) > 0 {
		return nil
	}
	pRef, err := model.FindMergedProjectRef(ctx, projectID, "", false)
	if err != nil {
		return InternalServerError.Send(ctx, fmt.Sprintf("fetching project '%s': %s", projectID, err.Error()))
	}
	if pRef == nil {
		return ResourceNotFound.Send(ctx, fmt.Sprintf("project '%s' not found", projectID))
	}
	if pRef.IsTestSelectionQuarantineJiraTicketsRequired() {
		return InputValidationError.Send(ctx, fmt.Sprintf("project '%s' requires at least one Jira ticket to quarantine a test", pRef.Identifier))
	}
	return nil
}

// newTaskQuarantineMetadata returns the quarantine metadata for a change the
// current user initiated from task t.
func newTaskQuarantineMetadata(ctx context.Context, t *task.Task) data.QuarantineMetadata {
	uiBaseURL := evergreen.GetEnvironment().Settings().Ui.UIv2Url
	return data.NewTaskQuarantineMetadata(t, mustHaveUser(ctx).Username(), uiBaseURL)
}

// setTaskQuarantineState quarantines (or unquarantines) every known test of
// the given task in the test selection service. Display tasks are rejected.
func setTaskQuarantineState(ctx context.Context, taskID string, isManuallyQuarantined bool) (*restModel.APITask, error) {
	t, err := task.FindOneId(ctx, taskID)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("fetching task '%s': %s", taskID, err.Error()))
	}
	if t == nil {
		return nil, ResourceNotFound.Send(ctx, fmt.Sprintf("task '%s' not found", taskID))
	}
	if t.DisplayOnly {
		return nil, InputValidationError.Send(ctx, fmt.Sprintf("cannot modify quarantine state on display task '%s', select an execution task instead", taskID))
	}
	displayTaskName, err := t.GetDisplayTaskName(ctx)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("fetching display task name for task '%s': %s", taskID, err.Error()))
	}
	if err = data.SetTaskQuarantined(ctx, t.Project, t.BuildVariant, t.DisplayName, displayTaskName, isManuallyQuarantined, newTaskQuarantineMetadata(ctx, t)); err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("setting quarantine state to '%t' for task '%s' on build variant '%s' on project '%s': %s", isManuallyQuarantined, taskID, t.BuildVariant, t.Project, err.Error()))
	}
	usr := mustHaveUser(ctx)
	grip.Info(ctx, message.Fields{
		"message":                 "task quarantine state changed",
		"user":                    usr.Username(),
		"task_id":                 taskID,
		"project":                 t.Project,
		"build_variant":           t.BuildVariant,
		"task_name":               t.DisplayName,
		"is_manually_quarantined": isManuallyQuarantined,
	})
	apiTask := &restModel.APITask{}
	if err = apiTask.BuildFromService(ctx, t, &restModel.APITaskArgs{}); err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("converting task '%s' to API model: %s", taskID, err.Error()))
	}
	return apiTask, nil
}

// setVariantQuarantineState quarantines (or unquarantines) every known test of every known task in a build variant.
func setVariantQuarantineState(ctx context.Context, projectIdentifier, buildVariant string, isManuallyQuarantined bool) (*restModel.APIVariantQuarantineStatus, error) {
	projectID, err := model.GetIdForProject(ctx, projectIdentifier)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("fetching project '%s': %s", projectIdentifier, err.Error()))
	}
	usr := mustHaveUser(ctx)
	metadata := data.QuarantineMetadata{InitiatedBy: usr.Username()}
	if err = data.SetVariantQuarantined(ctx, projectID, buildVariant, isManuallyQuarantined, metadata); err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("setting quarantine state to '%t' for build variant '%s' on project '%s': %s", isManuallyQuarantined, buildVariant, projectIdentifier, err.Error()))
	}
	grip.Info(ctx, message.Fields{
		"message":                 "build variant quarantine state changed",
		"user":                    usr.Username(),
		"project":                 projectID,
		"project_identifier":      projectIdentifier,
		"build_variant":           buildVariant,
		"is_manually_quarantined": isManuallyQuarantined,
	})
	return buildVariantQuarantineStatusResponse(ctx, projectID, projectIdentifier, buildVariant)
}

func getVariantQuarantineStatusResponse(ctx context.Context, projectIdentifier, buildVariant string) (*restModel.APIVariantQuarantineStatus, error) {
	projectID, err := model.GetIdForProject(ctx, projectIdentifier)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("fetching project '%s': %s", projectIdentifier, err.Error()))
	}
	return buildVariantQuarantineStatusResponse(ctx, projectID, projectIdentifier, buildVariant)
}

func buildVariantQuarantineStatusResponse(ctx context.Context, projectID, projectIdentifier, buildVariant string) (*restModel.APIVariantQuarantineStatus, error) {
	tasks, err := data.GetVariantQuarantineStatus(ctx, projectID, buildVariant)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("getting variant quarantine status for build variant '%s' on project '%s': %s", buildVariant, projectIdentifier, err.Error()))
	}
	apiStatus := &restModel.APIVariantQuarantineStatus{}
	apiStatus.BuildFromService(restModel.VariantQuarantineStatusBuildArgs{
		ProjectIdentifier: projectIdentifier,
		BuildVariant:      buildVariant,
		Tasks:             tasks,
	})
	return apiStatus, nil
}

// buildQuarantineMutationResponse returns the corresponding APITest for the
// task with the quarantine state set to isManuallyQuarantined.
func buildQuarantineMutationResponse(ctx context.Context, t *task.Task, testName string, isManuallyQuarantined bool) (*restModel.APITest, error) {
	// The TestName filter field is interpreted as a regex; anchor and escape testName for an exact match.
	taskResults, err := t.GetTestResults(ctx, evergreen.GetEnvironment(), &task.FilterOptions{TestName: "^" + regexp.QuoteMeta(testName) + "$"})
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("getting test results for task '%s': %s", t.Id, err.Error()))
	}
	if len(taskResults.Results) == 0 {
		return nil, ResourceNotFound.Send(ctx, fmt.Sprintf("test '%s' not found on task '%s'", testName, t.Id))
	}
	tr := taskResults.Results[0]
	tr.IsManuallyQuarantined = isManuallyQuarantined
	tr.CanQuarantine = true
	apiTest := &restModel.APITest{}
	settings := evergreen.GetEnvironment().Settings()
	apiTestArgs := &restModel.APITestArgs{
		EvergreenBaseURL: settings.Ui.LogUrl,
		ParsleyLogURL:    settings.Ui.ParsleyUrl,
	}
	if err = apiTest.BuildFromService(tr.TaskID, nil); err != nil {
		return nil, InternalServerError.Send(ctx, err.Error())
	}
	if err = apiTest.BuildFromService(&tr, apiTestArgs); err != nil {
		return nil, InternalServerError.Send(ctx, err.Error())
	}
	return apiTest, nil
}

func redactParameters(ctx context.Context, projectId string, parameters []patch.Parameter) ([]*restModel.APIParameter, error) {
	res := make([]*restModel.APIParameter, 0, len(parameters))
	if len(parameters) == 0 {
		return res, nil
	}

	config, err := evergreen.GetConfig(ctx)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("getting Evergreen configuration: %s", err.Error()))
	}

	projVars, err := model.FindMergedProjectVars(ctx, projectId)
	if err != nil {
		return nil, InternalServerError.Send(ctx, fmt.Sprintf("getting project vars for project '%s': %s", projectId, err.Error()))
	}

	redactKeys := config.LoggerConfig.RedactKeys
	for _, param := range parameters {
		redactedParam := &restModel.APIParameter{
			Key:   utility.ToStringPtr(param.Key),
			Value: utility.ToStringPtr(param.Value),
		}
		for _, pattern := range redactKeys {
			if strings.Contains(strings.ToLower(param.Key), pattern) {
				redactedParam.Value = utility.ToStringPtr(evergreen.RedactedValue)
				break
			}
		}
		if projVars != nil {
			for varKey, varValue := range projVars.Vars {
				if strings.Contains(param.Value, varValue) && projVars.PrivateVars[varKey] {
					redactedParam.Value = utility.ToStringPtr(evergreen.RedactedValue)
					break
				}
			}
		}
		res = append(res, redactedParam)
	}
	return res, nil
}

// Given a slice of fields that are accessible via parent object, determine if a query requests any fields besides these or GraphQL util __typename.
func requiresDBRead(ctx context.Context, availableFields []string) bool {
	availableFields = append(availableFields, "__typename")

	if graphql.HasOperationContext(ctx) {
		requestedFields := graphql.CollectAllFields(ctx)

		for _, field := range requestedFields {
			if !slices.Contains(availableFields, field) {
				return true
			}
		}
	}
	return false
}

// getTasksByVersionOptions converts task filter options into the query options for fetching a version's tasks.
func getTasksByVersionOptions(ctx context.Context, v *model.Version, f TaskFilterOptions) (task.GetTasksByVersionOptions, error) {
	opts := task.GetTasksByVersionOptions{
		Statuses:       getValidTaskStatusesFilter(f.Statuses),
		BaseStatuses:   getValidTaskStatusesFilter(f.BaseStatuses),
		Variants:       []string{utility.FromStringPtr(f.Variant)},
		TaskNames:      []string{utility.FromStringPtr(f.TaskName)},
		TaskTags:       f.TaskTags,
		VariantTags:    f.VariantTags,
		ExcludeTaskIDs: f.ExcludeTaskIds,
		// If the version is mainline, include never-activated tasks regardless of the user's preference.
		IncludeNeverActivatedTasks: utility.FromBoolPtr(f.IncludeNeverActivatedTasks) || !evergreen.IsPatchRequester(v.Requester),
	}
	baseVersion, err := v.FindBaseVersion(ctx, false)
	if err != nil {
		return task.GetTasksByVersionOptions{}, InternalServerError.Send(ctx, fmt.Sprintf("finding base version for version '%s': %s", v.Id, err.Error()))
	}
	if baseVersion != nil {
		opts.BaseVersionID = baseVersion.Id
	}
	return opts, nil
}

const mergeQueueStatsCacheTTL = time.Minute

var (
	mergeQueueStatsCache = ttlcache.WithOtel(ttlcache.NewInMemory[MergeQueueStats](), "merge-queue-stats")
	mergeQueueStatsGroup singleflight.Group
)

// getMergeQueueStats returns the project's merge queue stats and when they
// were computed. The default window is the same for every viewer, so it's
// cached briefly to avoid rerunning the aggregation on every page load. Each
// app server has its own cache, so callers polling across servers should use
// ComputedAt to ignore results older than ones they already have.
func getMergeQueueStats(ctx context.Context, projectID string, startTime, endTime *time.Time) (MergeQueueStats, error) {
	if startTime != nil || endTime != nil {
		return computeMergeQueueStats(ctx, projectID, startTime, endTime)
	}
	if stats, ok := mergeQueueStatsCache.Get(ctx, projectID, 0); ok {
		return stats, nil
	}
	res, err, _ := mergeQueueStatsGroup.Do(projectID, func() (any, error) {
		// Concurrent callers share this result, so one caller canceling
		// shouldn't fail the rest.
		ctx := context.WithoutCancel(ctx)
		stats, err := computeMergeQueueStats(ctx, projectID, nil, nil)
		if err != nil {
			return nil, err
		}
		mergeQueueStatsCache.Put(ctx, projectID, stats, stats.ComputedAt.Add(mergeQueueStatsCacheTTL))
		return stats, nil
	})
	if err != nil {
		return MergeQueueStats{}, err
	}
	return res.(MergeQueueStats), nil
}

func computeMergeQueueStats(ctx context.Context, projectID string, startTime, endTime *time.Time) (MergeQueueStats, error) {
	start, end, err := patch.ResolveMergeQueueStatsWindow(startTime, endTime)
	if err != nil {
		return MergeQueueStats{}, err
	}
	computedAt := time.Now()
	stats, err := patch.GetMergeQueueStats(ctx, projectID, start, end)
	if err != nil {
		return MergeQueueStats{}, err
	}
	return MergeQueueStats{
		ComputedAt:            computedAt,
		Succeeded:             stats.Succeeded,
		Failed:                stats.Failed,
		InvalidatedByUpstream: stats.InvalidatedByUpstream,
	}, nil
}
