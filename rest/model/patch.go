package model

import (
	"context"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model"
	"github.com/evergreen-ci/evergreen/model/cost"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/utility"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
)

// APIPatch is the model to be returned by the API whenever patches are fetched.
type APIPatch struct {
	// Unique identifier of a specific patch
	Id *string `json:"patch_id" extensions:"!x-nullable"`
	// Description of the patch
	Description *string `json:"description" extensions:"!x-nullable"`
	// Immutable ID for the project
	ProjectId *string `json:"project_id" extensions:"!x-nullable"`
	// Deprecated -- this is equivalent to project_id, and shouldn't be used.
	LegacyProjectId *string `json:"branch" extensions:"!x-nullable"`
	// Identifier for the project
	ProjectIdentifier *string `json:"project_identifier" extensions:"x-nullable"`

	// The branch on which the patch was initiated.
	Branch *string `json:"branch_name" extensions:"!x-nullable"`
	// Hash of commit off which the patch was initiated
	Githash *string `json:"git_hash" extensions:"!x-nullable"`
	// Incrementing counter of user's patches
	PatchNumber int  `json:"patch_number"`
	Hidden      bool `json:"hidden"`
	// Author of the patch
	Author  *string `json:"author" extensions:"!x-nullable"`
	Version *string `json:"version" extensions:"!x-nullable"`
	// Aggregated actual cost of the patch's version (empty until the patch is finalized to a version with cost data).
	Cost *cost.Cost `json:"cost,omitempty"`
	// Aggregated predicted cost of the patch's version.
	PredictedCost *cost.Cost `json:"predicted_cost,omitempty"`
	// Status of patch (possible values are "created", "started", "success", or "failed")
	Status *string `json:"status" extensions:"!x-nullable"`
	// Time patch was created
	CreateTime *time.Time `json:"create_time" extensions:"!x-nullable"`
	// Time the patch document was first persisted in Evergreen
	IngestTime *time.Time `json:"ingest_time,omitempty"`
	// Time patch started to run
	StartTime *time.Time `json:"start_time" extensions:"x-nullable"`
	// Time at patch completion
	FinishTime *time.Time `json:"finish_time" extensions:"x-nullable"`
	// List of identifiers of builds to run for this patch
	Variants []*string `json:"builds" extensions:"!x-nullable"`
	// List of identifiers of tasks used in this patch
	Tasks           []*string         `json:"tasks" extensions:"!x-nullable"`
	DownstreamTasks []DownstreamTasks `json:"downstream_tasks" extensions:"x-nullable"`
	// List of documents of available tasks and associated build variant
	VariantsTasks []VariantTask `json:"variants_tasks" extensions:"!x-nullable"`
	// Whether the patch has been finalized and activated
	Activated bool `json:"activated"`
	// InvalidatedByUpstream is whether the patch was invalidated because an item ahead of it in the merge queue failed.
	// Repeated from GithubMergeData to preserve backwards compatibility.
	InvalidatedByUpstream bool                     `json:"invalidated_by_upstream"`
	Alias                 *string                  `json:"alias,omitempty"`
	Aliases               []string                 `json:"aliases,omitempty"`
	GithubPatchData       APIGithubPatch           `json:"github_patch_data"`
	GithubMergeData       APIGithubMergeGroup      `json:"github_merge_data"`
	ModuleCodeChanges     []patch.ModuleCodeChange `json:"module_code_changes" extensions:"x-nullable"`
	Parameters            []APIParameter           `json:"parameters" extensions:"x-nullable"`
	ProjectStorageMethod  *string                  `json:"project_storage_method,omitempty"`
	ChildPatches          []APIPatch               `json:"child_patches" extensions:"x-nullable"`
	ChildPatchAliases     []APIChildPatchAlias     `json:"child_patch_aliases,omitempty"`
	Requester             *string                  `json:"requester" extensions:"!x-nullable"`
	MergedFrom            *string                  `json:"merged_from" extensions:"!x-nullable"`
	// GitInfo contains metadata about the author's local git environment for CLI patches.
	GitInfo *APIGitMetadata `json:"git_info,omitempty"`

	LocalModuleIncludes []APILocalModuleInclude `json:"local_module_includes,omitempty"`
	S3Usage             *APIVersionS3Usage      `json:"s3_usage,omitempty"`
}

type DownstreamTasks struct {
	Project      *string       `json:"project" extensions:"!x-nullable"`
	Tasks        []*string     `json:"tasks" extensions:"x-nullable"`
	VariantTasks []VariantTask `json:"variant_tasks" extensions:"!x-nullable"`
}

type ChildPatch struct {
	Project *string `json:"project"`
	PatchID *string `json:"patch_id"`
	Status  *string `json:"status"`
}

type VariantTask struct {
	// Name of build variant
	Name *string `json:"name" extensions:"!x-nullable"`
	// All tasks available to run on this build variant
	Tasks []*string `json:"tasks" extensions:"!x-nullable"`
}

type APIChildPatchAlias struct {
	Alias   *string `json:"alias" extensions:"!x-nullable"`
	PatchID *string `json:"patch_id" extensions:"!x-nullable"`
}

type APIParameter struct {
	Key   *string `json:"key" extensions:"!x-nullable"`
	Value *string `json:"value" extensions:"!x-nullable"`
}

// APIRawPatch contains a patch diff along with its module diffs.
type APIRawPatch struct {
	// The main patch
	Patch APIRawModule `json:"patch"`
	// The list of module diffs
	RawModules []APIRawModule `json:"raw_modules" extensions:"x-nullable"`
	// LocalModuleIncludes contains module config file overrides from the source patch.
	LocalModuleIncludes []APILocalModuleInclude `json:"local_module_includes,omitempty"`
}

// APIRawModule contains a module diff.
type APIRawModule struct {
	// The module name
	Name string `json:"name"`
	// The module diff
	Diff string `json:"diff"`
	// The githash for the module
	Githash string `json:"githash"`
}

type APILocalModuleInclude struct {
	Module      string `json:"module"`
	FileName    string `json:"filename"`
	FileContent []byte `json:"file_content,omitempty"`
}

// ToService converts a service layer parameter using the data from APIParameter
func (p *APIParameter) ToService() patch.Parameter {
	res := patch.Parameter{}
	res.Key = utility.FromStringPtr(p.Key)
	res.Value = utility.FromStringPtr(p.Value)
	return res
}

// BuildFromService converts from service level parameter to an APIPatch.
func (p *APIParameter) BuildFromService(param *patch.Parameter) {
	p.Key = utility.ToStringPtr(param.Key)
	p.Value = utility.ToStringPtr(param.Value)
}

type APIPatchArgs struct {
	IncludeProjectIdentifier bool
	IncludeChildPatches      bool
	// IncludeVersionCost loads Cost/PredictedCost from the version document (extra DB read).
	IncludeVersionCost bool
}

// BuildFromService converts from service level structs to an APIPatch.
// An APIPatch expects the VariantTasks to be populated with only non-execution tasks and display tasks.
// If args are set, includes identifier, branch, and/or child patches from the DB, if applicable.
func (apiPatch *APIPatch) BuildFromService(ctx context.Context, p patch.Patch, args *APIPatchArgs) error {
	apiPatch.buildBasePatch(p)

	projectIdentifier := p.Project
	if args != nil {
		if args.IncludeVersionCost {
			apiPatch.populateCostFromVersion(ctx, p.Version)
		}
		if args.IncludeProjectIdentifier && p.Project != "" {
			apiPatch.GetIdentifier(ctx)
			if apiPatch.ProjectIdentifier != nil {
				projectIdentifier = utility.FromStringPtr(apiPatch.ProjectIdentifier)
			}

		}
	}
	apiPatch.buildModuleChanges(p, projectIdentifier)

	if args != nil && args.IncludeChildPatches {
		childPatchDocs, err := apiPatch.buildChildPatches(ctx, p)
		if err != nil {
			return err
		}
		if p.IsParent() && len(childPatchDocs) > 0 {
			for _, childPatch := range childPatchDocs {
				if !childPatch.StartTime.IsZero() && childPatch.StartTime.Before(utility.FromTimePtr(apiPatch.StartTime)) {
					apiPatch.StartTime = ToTimePtr(childPatch.StartTime)
				}
				if !childPatch.FinishTime.IsZero() && childPatch.FinishTime.After(utility.FromTimePtr(apiPatch.FinishTime)) {
					apiPatch.FinishTime = ToTimePtr(childPatch.FinishTime)
				}
			}
		}
		return nil
	}
	return nil
}

func (apiPatch *APIPatch) GetIdentifier(ctx context.Context) {
	if utility.FromStringPtr(apiPatch.ProjectIdentifier) != "" {
		return
	}
	if utility.FromStringPtr(apiPatch.ProjectId) != "" {
		identifier, err := model.GetIdentifierForProjectSecondary(ctx, utility.FromStringPtr(apiPatch.ProjectId))

		grip.ErrorWhen(ctx, !errors.Is(err, context.Canceled), message.WrapError(err, message.Fields{
			"message":  "could not get identifier for project",
			"project":  apiPatch.ProjectId,
			"patch_id": utility.FromStringPtr(apiPatch.Id),
		}))

		if err == nil && identifier != "" {
			apiPatch.ProjectIdentifier = utility.ToStringPtr(identifier)
		}
	}
}

func (apiPatch *APIPatch) buildBasePatch(p patch.Patch) {
	apiPatch.Id = utility.ToStringPtr(p.Id.Hex())
	apiPatch.Description = utility.ToStringPtr(p.Description)
	apiPatch.ProjectId = utility.ToStringPtr(p.Project)
	apiPatch.LegacyProjectId = utility.ToStringPtr(p.Project)
	apiPatch.Branch = utility.ToStringPtr(p.Branch)
	apiPatch.Githash = utility.ToStringPtr(p.Githash)
	apiPatch.PatchNumber = p.PatchNumber
	apiPatch.Author = utility.ToStringPtr(p.Author)
	apiPatch.Version = utility.ToStringPtr(p.Version)
	apiPatch.Hidden = p.Hidden
	apiPatch.CreateTime = ToTimePtr(p.CreateTime)
	apiPatch.IngestTime = ToTimePtr(p.IngestTime)
	apiPatch.StartTime = ToTimePtr(p.StartTime)
	apiPatch.FinishTime = ToTimePtr(p.FinishTime)
	apiPatch.MergedFrom = utility.ToStringPtr(p.MergedFrom)
	apiPatch.Status = utility.ToStringPtr(p.Status)
	builds := make([]*string, 0)
	for _, b := range p.BuildVariants {
		builds = append(builds, utility.ToStringPtr(b))
	}
	apiPatch.Variants = builds
	tasks := make([]*string, 0)
	for _, t := range p.Tasks {
		tasks = append(tasks, utility.ToStringPtr(t))
	}
	apiPatch.Tasks = tasks
	variantTasks := []VariantTask{}

	localModuleIncludes := []APILocalModuleInclude{}
	for _, lmi := range p.LocalModuleIncludes {
		localModuleIncludes = append(localModuleIncludes, APILocalModuleInclude{
			Module:   lmi.Module,
			FileName: lmi.FileName,
		})
	}
	apiPatch.LocalModuleIncludes = localModuleIncludes

	// We remove the execution tasks from selected display tasks to avoid duplication.
	execTasksToRemove := []string{}
	for _, vt := range p.VariantsTasks {
		vtasks := make([]*string, 0)
		for _, task := range vt.Tasks {
			vtasks = append(vtasks, utility.ToStringPtr(task))
		}
		for _, task := range vt.DisplayTasks {
			vtasks = append(vtasks, utility.ToStringPtr(task.Name))
			execTasksToRemove = append(execTasksToRemove, task.ExecTasks...)
		}
		variantTasks = append(variantTasks, VariantTask{
			Name:  utility.ToStringPtr(vt.Variant),
			Tasks: vtasks,
		})
	}
	for i, vt := range variantTasks {
		tasks := []*string{}
		for j, t := range vt.Tasks {
			keepTask := true
			for _, task := range execTasksToRemove {
				if utility.FromStringPtr(t) == task {
					keepTask = false
					break
				}
			}
			if keepTask {
				tasks = append(tasks, vt.Tasks[j])
			}
		}
		variantTasks[i].Tasks = tasks
	}
	apiPatch.VariantsTasks = variantTasks
	apiPatch.Activated = p.Activated
	apiPatch.Alias = utility.ToStringPtr(p.Alias)
	apiPatch.Aliases = p.Aliases
	apiPatch.Requester = utility.ToStringPtr(p.GetRequester())

	if p.Parameters != nil {
		apiPatch.Parameters = []APIParameter{}
		for _, param := range p.Parameters {
			APIParam := APIParameter{}
			APIParam.BuildFromService(&param)
			apiPatch.Parameters = append(apiPatch.Parameters, APIParam)
		}
	}

	apiPatch.ProjectStorageMethod = utility.ToStringPtr(string(p.ProjectStorageMethod))

	apiPatch.GithubPatchData = APIGithubPatch{}
	apiPatch.GithubPatchData.BuildFromService(p.GithubPatchData)
	apiPatch.GithubMergeData = APIGithubMergeGroup{}
	apiPatch.GithubMergeData.BuildFromService(p.GithubMergeData)
	apiPatch.InvalidatedByUpstream = p.GithubMergeData.InvalidatedByUpstream

	if p.GitInfo != nil {
		apiPatch.GitInfo = &APIGitMetadata{}
		apiPatch.GitInfo.BuildFromService(p.GitInfo)
	}
}

// populateCostFromVersion loads aggregated cost fields from the version document referenced by the patch.
func (apiPatch *APIPatch) populateCostFromVersion(ctx context.Context, versionID string) {
	if versionID == "" {
		return
	}
	v, err := model.VersionFindOneId(ctx, versionID)
	if err != nil {
		grip.ErrorWhen(ctx, !errors.Is(err, context.Canceled), message.WrapError(err, message.Fields{
			"message":  "could not load version for patch cost",
			"version":  versionID,
			"patch_id": utility.FromStringPtr(apiPatch.Id),
		}))
		return
	}
	if v == nil {
		return
	}
	if !ShouldHideCostForProject(v.Identifier) {
		if !v.Cost.IsZero() {
			versionCost := v.Cost
			versionCost.Total = versionCost.AdjustedTotal()
			apiPatch.Cost = &versionCost
		}
		if !v.PredictedCost.IsZero() {
			predictedCost := v.PredictedCost
			predictedCost.Total = predictedCost.AdjustedTotal()
			apiPatch.PredictedCost = &predictedCost
		}
	}
	if !v.S3Usage.IsZero() {
		apiPatch.S3Usage = &APIVersionS3Usage{
			Artifacts: v.S3Usage.Artifacts,
			Logs: APIVersionS3LogUsage{
				PutRequests: v.S3Usage.Logs.PutRequests,
				UploadBytes: v.S3Usage.Logs.UploadBytes,
			},
		}
	}
}

func getChildPatchesData(ctx context.Context, p patch.Patch) ([]DownstreamTasks, []APIPatch, []patch.Patch, error) {
	if len(p.Triggers.ChildPatches) <= 0 {
		return nil, nil, nil, nil
	}
	childPatches, err := patch.Find(ctx, patch.ByStringIds(ctx, p.Triggers.ChildPatches))
	if err != nil {
		return nil, nil, nil, errors.Wrap(err, "getting child patches")
	}
	downstreamTasks := []DownstreamTasks{}
	apiChildPatches := []APIPatch{}
	for _, childPatch := range childPatches {
		tasks := utility.ToStringPtrSlice(childPatch.Tasks)
		variantTasks := []VariantTask{}
		for _, vt := range childPatch.VariantsTasks {
			vtasks := make([]*string, 0)
			for _, task := range vt.Tasks {
				vtasks = append(vtasks, utility.ToStringPtr(task))
			}
			variantTasks = append(variantTasks, VariantTask{
				Name:  utility.ToStringPtr(vt.Variant),
				Tasks: vtasks,
			})
		}

		dt := DownstreamTasks{
			Project:      utility.ToStringPtr(childPatch.Project),
			Tasks:        tasks,
			VariantTasks: variantTasks,
		}
		apiPatch := APIPatch{}
		err = apiPatch.BuildFromService(ctx, childPatch, &APIPatchArgs{
			IncludeProjectIdentifier: true,
			IncludeVersionCost:       true,
		})
		if err != nil {
			return nil, nil, nil, errors.Wrap(err, "converting child patch to API model")
		}
		downstreamTasks = append(downstreamTasks, dt)
		apiChildPatches = append(apiChildPatches, apiPatch)
	}
	return downstreamTasks, apiChildPatches, childPatches, nil
}

func addChildPatchesCostToParent(apiPatch *APIPatch, childPatches []APIPatch) {
	actualSum, predictedSum := cost.SumPerChildVersionAdjustedTotals(len(childPatches), func(i int) (actual, predicted *cost.Cost) {
		return childPatches[i].Cost, childPatches[i].PredictedCost
	})
	merge := func(dest **cost.Cost, sum float64) {
		if sum == 0 {
			return
		}
		if *dest == nil {
			*dest = &cost.Cost{}
		}
		(*dest).ChildPatchesTotalCost = sum
		(*dest).Total = (*dest).AdjustedTotal() + (*dest).ChildPatchesTotalCost
	}
	merge(&apiPatch.Cost, actualSum)
	merge(&apiPatch.PredictedCost, predictedSum)
}

func (apiPatch *APIPatch) buildChildPatches(ctx context.Context, p patch.Patch) ([]patch.Patch, error) {
	downstreamTasks, childPatches, childPatchDocs, err := getChildPatchesData(ctx, p)
	if err != nil {
		return nil, errors.Wrap(err, "getting downstream tasks")
	}
	apiPatch.DownstreamTasks = downstreamTasks
	apiPatch.ChildPatches = childPatches
	if !ShouldHideCostForProject(p.Project) {
		addChildPatchesCostToParent(apiPatch, childPatches)
	}
	if len(childPatches) == 0 {
		return childPatchDocs, nil
	}
	// set the patch status to the collective status between the parent and child patches
	// Also correlate each child patch ID with the alias that invoked it
	allStatuses := []string{*apiPatch.Status}
	childPatchAliases := []APIChildPatchAlias{}
	for i, cp := range childPatches {
		allStatuses = append(allStatuses, *cp.Status)

		if i < len(p.Triggers.Aliases) {
			childPatchAlias := APIChildPatchAlias{
				Alias:   utility.ToStringPtr(p.Triggers.Aliases[i]),
				PatchID: utility.ToStringPtr(*cp.Id),
			}
			childPatchAliases = append(childPatchAliases, childPatchAlias)
		}
	}
	apiPatch.Status = utility.ToStringPtr(patch.GetCollectiveStatusFromPatchStatuses(ctx, allStatuses))
	apiPatch.ChildPatchAliases = childPatchAliases

	return childPatchDocs, nil
}

func (apiPatch *APIPatch) buildModuleChanges(p patch.Patch, identifier string) {
	env := evergreen.GetEnvironment()
	if env == nil {
		return
	}
	apiPatch.ModuleCodeChanges = patch.BuildModuleCodeChanges(p, identifier, env.Settings().Api.URL)
}

// ToService converts a service layer patch using the data from APIPatch
func (apiPatch *APIPatch) ToService() (patch.Patch, error) {
	var err error
	res := patch.Patch{}
	catcher := grip.NewBasicCatcher()
	res.Id = bson.ObjectIdHex(utility.FromStringPtr(apiPatch.Id))
	res.Description = utility.FromStringPtr(apiPatch.Description)
	res.Project = utility.FromStringPtr(apiPatch.ProjectId)
	res.Branch = utility.FromStringPtr(apiPatch.Branch)
	res.Githash = utility.FromStringPtr(apiPatch.Githash)
	res.PatchNumber = apiPatch.PatchNumber
	res.Hidden = apiPatch.Hidden
	res.Author = utility.FromStringPtr(apiPatch.Author)
	res.Version = utility.FromStringPtr(apiPatch.Version)
	res.Status = utility.FromStringPtr(apiPatch.Status)
	res.Alias = utility.FromStringPtr(apiPatch.Alias)
	res.Aliases = apiPatch.Aliases
	res.Activated = apiPatch.Activated
	res.CreateTime, err = FromTimePtr(apiPatch.CreateTime)
	catcher.Add(err)
	res.StartTime, err = FromTimePtr(apiPatch.StartTime)
	catcher.Add(err)
	res.FinishTime, err = FromTimePtr(apiPatch.FinishTime)
	catcher.Add(err)

	builds := make([]string, len(apiPatch.Variants))
	for _, b := range apiPatch.Variants {
		builds = append(builds, utility.FromStringPtr(b))
	}

	res.BuildVariants = builds
	tasks := make([]string, len(apiPatch.Tasks))
	for i, t := range apiPatch.Tasks {
		tasks[i] = utility.FromStringPtr(t)
	}
	res.Tasks = tasks
	if apiPatch.Parameters != nil {
		res.Parameters = []patch.Parameter{}
		for _, param := range apiPatch.Parameters {
			res.Parameters = append(res.Parameters, patch.Parameter{
				Key:   utility.FromStringPtr(param.Key),
				Value: utility.FromStringPtr(param.Value),
			})
		}
	}
	variantTasks := []patch.VariantTasks{}
	for _, vt := range apiPatch.VariantsTasks {
		vtasks := make([]string, 0)
		for _, task := range vt.Tasks {
			vtasks = append(vtasks, utility.FromStringPtr(task))
		}
		variantTasks = append(variantTasks, patch.VariantTasks{
			Variant: utility.FromStringPtr(vt.Name),
			Tasks:   vtasks,
		})
	}
	res.VariantsTasks = variantTasks

	res.LocalModuleIncludes = []patch.LocalModuleInclude{}
	for _, lmi := range apiPatch.LocalModuleIncludes {
		res.LocalModuleIncludes = append(res.LocalModuleIncludes, patch.LocalModuleInclude{
			Module:   lmi.Module,
			FileName: lmi.FileName,
		})
	}

	res.GithubPatchData = apiPatch.GithubPatchData.ToService()
	res.GithubMergeData = apiPatch.GithubMergeData.ToService()
	// Preserve the top-level InvalidatedByUpstream for clients that set it without
	// populating the full GithubMergeData struct.
	if apiPatch.InvalidatedByUpstream {
		res.GithubMergeData.InvalidatedByUpstream = true
	}
	if apiPatch.GitInfo != nil {
		gitInfo := apiPatch.GitInfo.ToService()
		res.GitInfo = &gitInfo
	}
	res.ProjectStorageMethod = evergreen.ParserProjectStorageMethod(utility.FromStringPtr(apiPatch.ProjectStorageMethod))
	return res, catcher.Resolve()
}

// APIGitMetadata is the REST API model for patch.GitMetadata.
type APIGitMetadata struct {
	Username      *string `json:"username" extensions:"!x-nullable"`
	Email         *string `json:"email" extensions:"!x-nullable"`
	GitVersion    *string `json:"git_version,omitempty"`
	LocalBranch   *string `json:"local_branch,omitempty"`
	LocalHeadHash *string `json:"local_head_hash,omitempty"`
}

// BuildFromService converts from service-level GitMetadata to an APIGitMetadata.
func (g *APIGitMetadata) BuildFromService(m *patch.GitMetadata) {
	if m == nil {
		return
	}
	g.Username = utility.ToStringPtr(m.Username)
	g.Email = utility.ToStringPtr(m.Email)
	g.GitVersion = utility.ToStringPtr(m.GitVersion)
	g.LocalBranch = utility.ToStringPtr(m.LocalBranch)
	g.LocalHeadHash = utility.ToStringPtr(m.LocalHeadHash)
}

// ToService converts an APIGitMetadata to a service-layer GitMetadata.
func (g *APIGitMetadata) ToService() patch.GitMetadata {
	return patch.GitMetadata{
		Username:      utility.FromStringPtr(g.Username),
		Email:         utility.FromStringPtr(g.Email),
		GitVersion:    utility.FromStringPtr(g.GitVersion),
		LocalBranch:   utility.FromStringPtr(g.LocalBranch),
		LocalHeadHash: utility.FromStringPtr(g.LocalHeadHash),
	}
}

type APIGithubPatch struct {
	PRNumber   int     `json:"pr_number"`
	BaseOwner  *string `json:"base_owner" extensions:"!x-nullable"`
	BaseRepo   *string `json:"base_repo" extensions:"!x-nullable"`
	HeadOwner  *string `json:"head_owner" extensions:"!x-nullable"`
	HeadRepo   *string `json:"head_repo" extensions:"!x-nullable"`
	HeadBranch *string `json:"head_branch" extensions:"!x-nullable"`
	HeadHash   *string `json:"head_hash" extensions:"!x-nullable"`
	Author     *string `json:"author" extensions:"!x-nullable"`
}

// BuildFromService converts from service level structs to an APIPatch
func (g *APIGithubPatch) BuildFromService(p thirdparty.GithubPatch) {
	g.PRNumber = p.PRNumber
	g.BaseOwner = utility.ToStringPtr(p.BaseOwner)
	g.BaseRepo = utility.ToStringPtr(p.BaseRepo)
	g.HeadOwner = utility.ToStringPtr(p.HeadOwner)
	g.HeadRepo = utility.ToStringPtr(p.HeadRepo)
	g.HeadBranch = utility.ToStringPtr(p.HeadBranch)
	g.HeadHash = utility.ToStringPtr(p.HeadHash)
	g.Author = utility.ToStringPtr(p.Author)
}

// ToService converts an APIGithubPatch to a service-layer GithubPatch.
func (g *APIGithubPatch) ToService() thirdparty.GithubPatch {
	res := thirdparty.GithubPatch{}
	res.PRNumber = g.PRNumber
	res.BaseOwner = utility.FromStringPtr(g.BaseOwner)
	res.BaseRepo = utility.FromStringPtr(g.BaseRepo)
	res.HeadOwner = utility.FromStringPtr(g.HeadOwner)
	res.HeadRepo = utility.FromStringPtr(g.HeadRepo)
	res.HeadBranch = utility.FromStringPtr(g.HeadBranch)
	res.HeadHash = utility.FromStringPtr(g.HeadHash)
	res.Author = utility.FromStringPtr(g.Author)
	return res
}

// APIGithubMergeGroup is the REST API model for thirdparty.GithubMergeGroup.
type APIGithubMergeGroup struct {
	Org                   *string    `json:"org" extensions:"!x-nullable"`
	Repo                  *string    `json:"repo" extensions:"!x-nullable"`
	BaseBranch            *string    `json:"base_branch" extensions:"!x-nullable"`
	HeadBranch            *string    `json:"head_branch" extensions:"!x-nullable"`
	HeadSHA               *string    `json:"head_sha" extensions:"!x-nullable"`
	BaseSHA               *string    `json:"base_sha" extensions:"!x-nullable"`
	HeadCommit            *string    `json:"head_commit" extensions:"!x-nullable"`
	HeadCommitDate        *time.Time `json:"head_commit_date" extensions:"x-nullable"`
	RemovedFromQueueAt    *time.Time `json:"removed_from_queue_at" extensions:"x-nullable"`
	RemovalReason         *string    `json:"removal_reason" extensions:"!x-nullable"`
	GitRefNotFound        bool       `json:"git_ref_not_found"`
	InvalidatedByUpstream bool       `json:"invalidated_by_upstream"`
}

// BuildFromService converts a service-layer GithubMergeGroup to an APIGithubMergeGroup.
func (g *APIGithubMergeGroup) BuildFromService(mg thirdparty.GithubMergeGroup) {
	g.Org = utility.ToStringPtr(mg.Org)
	g.Repo = utility.ToStringPtr(mg.Repo)
	g.BaseBranch = utility.ToStringPtr(mg.BaseBranch)
	g.HeadBranch = utility.ToStringPtr(mg.HeadBranch)
	g.HeadSHA = utility.ToStringPtr(mg.HeadSHA)
	g.BaseSHA = utility.ToStringPtr(mg.BaseSHA)
	g.HeadCommit = utility.ToStringPtr(mg.HeadCommit)
	g.HeadCommitDate = ToTimePtr(mg.HeadCommitDate)
	g.RemovedFromQueueAt = ToTimePtr(mg.RemovedFromQueueAt)
	g.RemovalReason = utility.ToStringPtr(mg.RemovalReason)
	g.GitRefNotFound = mg.GitRefNotFound
	g.InvalidatedByUpstream = mg.InvalidatedByUpstream
}

// ToService converts an APIGithubMergeGroup to a service-layer GithubMergeGroup.
func (g *APIGithubMergeGroup) ToService() thirdparty.GithubMergeGroup {
	res := thirdparty.GithubMergeGroup{}
	res.Org = utility.FromStringPtr(g.Org)
	res.Repo = utility.FromStringPtr(g.Repo)
	res.BaseBranch = utility.FromStringPtr(g.BaseBranch)
	res.HeadBranch = utility.FromStringPtr(g.HeadBranch)
	res.HeadSHA = utility.FromStringPtr(g.HeadSHA)
	res.BaseSHA = utility.FromStringPtr(g.BaseSHA)
	res.HeadCommit = utility.FromStringPtr(g.HeadCommit)
	res.HeadCommitDate = utility.FromTimePtr(g.HeadCommitDate)
	res.RemovedFromQueueAt = utility.FromTimePtr(g.RemovedFromQueueAt)
	res.RemovalReason = utility.FromStringPtr(g.RemovalReason)
	res.GitRefNotFound = g.GitRefNotFound
	res.InvalidatedByUpstream = g.InvalidatedByUpstream
	return res
}

// APIMergeQueueStats counts a project's finished merge queue patches by outcome.
type APIMergeQueueStats struct {
	// Number of merge queue patches that succeeded.
	Succeeded int `json:"succeeded"`
	// Number of merge queue patches that failed on their own.
	Failed int `json:"failed"`
	// Number of merge queue patches that failed because an item ahead of them in the queue failed.
	InvalidatedByUpstream int `json:"invalidated_by_upstream"`
}

// BuildFromService converts service-layer merge queue stats to an APIMergeQueueStats.
func (s *APIMergeQueueStats) BuildFromService(stats patch.MergeQueueStats) {
	s.Succeeded = stats.Succeeded
	s.Failed = stats.Failed
	s.InvalidatedByUpstream = stats.InvalidatedByUpstream
}
