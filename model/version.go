package model

import (
	"context"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model/build"
	"github.com/evergreen-ci/evergreen/model/cost"
	"github.com/evergreen-ci/evergreen/model/manifest"
	"github.com/evergreen-ci/evergreen/model/patch"
	"github.com/evergreen-ci/evergreen/model/s3usage"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/utility"
	"github.com/google/go-github/v70/github"
	"github.com/mongodb/anser/bsonutil"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
	"go.mongodb.org/mongo-driver/bson"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type Version struct {
	Id string `bson:"_id" json:"id,omitempty"`
	// CreateTime is the logical time associated with this version: typically the
	// revision/commit timestamp from git (or related metadata for patches and triggers).
	// It is not the wall-clock time Evergreen wrote the version document; use IngestTime for that.
	CreateTime time.Time `bson:"create_time" json:"create_time,omitempty"`
	// IngestTime is when Evergreen ingested the version or its triggering event.
	// Trigger versions inherit this time from their source version or push event.
	// Older documents may omit this field (zero in Go / null in APIs).
	IngestTime time.Time `bson:"ingest_time,omitempty" json:"ingest_time,omitempty"`
	StartTime  time.Time `bson:"start_time" json:"start_time,omitempty"`
	FinishTime time.Time `bson:"finish_time" json:"finish_time,omitempty"`
	Revision   string    `bson:"gitspec" json:"revision,omitempty"`
	// Author is a reference to the Evergreen user that authored
	// this commit, if they can be identified. This may refer to the user's
	// ID or their display name.
	Author string `bson:"author" json:"author,omitempty"`
	// AuthorID is an optional reference to the Evergreen user that authored
	// this commit, if they can be identified. This always refers to the user's
	// ID.
	AuthorID            string `bson:"author_id,omitempty" json:"author_id,omitempty"`
	AuthorEmail         string `bson:"author_email" json:"author_email,omitempty"`
	Message             string `bson:"message" json:"message,omitempty"`
	Status              string `bson:"status" json:"status,omitempty"`
	RevisionOrderNumber int    `bson:"order,omitempty" json:"order,omitempty"`
	Ignored             bool   `bson:"ignored" json:"ignored"`
	Owner               string `bson:"owner_name" json:"owner_name,omitempty"`
	Repo                string `bson:"repo_name" json:"repo_name,omitempty"`
	Branch              string `bson:"branch_name" json:"branch_name,omitempty"`
	// BuildVariants contains information about build variant activation. This
	// is not always loaded in version document queries because it can be large.
	// See (Version).GetBuildVariants to fetch this field.
	BuildVariants []VersionBuildStatus `bson:"build_variants_status,omitempty" json:"build_variants_status,omitempty"`
	// buildVariantsLoaded caches whether BuildVariants has already been loaded,
	// including batchtime tasks.
	buildVariantsLoaded bool   `bson:"-" json:"-"`
	PeriodicBuildID     string `bson:"periodic_build_id,omitempty" json:"periodic_build_id,omitempty"`
	Aborted             bool   `bson:"aborted,omitempty" json:"aborted,omitempty"`

	// This stores whether or not a version has tasks which were activated.
	// We use a bool ptr in order to distinguish the unset value from the default value
	Activated *bool `bson:"activated,omitempty" json:"activated,omitempty"`

	// GitTags stores tags that were pushed to this version, while TriggeredByGitTag is for versions created by tags
	GitTags           []GitTag `bson:"git_tags,omitempty" json:"git_tags,omitempty"`
	TriggeredByGitTag GitTag   `bson:"triggered_by_git_tag,omitempty" json:"triggered_by_git_tag"`

	// Parameters stores user-defined parameters
	Parameters []patch.Parameter `bson:"parameters,omitempty" json:"parameters,omitempty"`
	// This is technically redundant, but a lot of code relies on it, so I'm going to leave it
	BuildIds []string `bson:"builds" json:"builds,omitempty"`

	// Identifier is the project ID (despite the name, it's not the project
	// identifier).
	Identifier string `bson:"identifier" json:"identifier,omitempty"`
	Remote     bool   `bson:"remote" json:"remote,omitempty"`
	RemotePath string `bson:"remote_path" json:"remote_path,omitempty"`
	// version requester - this is used to help tell the
	// reason this version was created. e.g. it could be
	// because the repotracker requested it (via tracking the
	// repository) or it was triggered by a developer
	// patch request
	Requester string `bson:"r" json:"requester,omitempty"`

	// child patches will store the id of the parent patch
	ParentPatchID     string `bson:"parent_patch_id" json:"parent_patch_id,omitempty"`
	ParentPatchNumber int    `bson:"parent_patch_number" json:"parent_patch_number,omitempty"`

	// version errors - this is used to keep track of any errors that were
	// encountered in the process of creating a version. If there are no errors
	// this field is omitted in the database
	Errors   []string `bson:"errors,omitempty" json:"errors,omitempty"`
	Warnings []string `bson:"warnings,omitempty" json:"warnings,omitempty"`

	SatisfiedTriggers []string `bson:"satisfied_triggers,omitempty" json:"satisfied_triggers,omitempty"`

	// Fields set if triggered by an upstream build
	// TriggerID is the ID of the entity that triggered the downstream version.
	TriggerID string `bson:"trigger_id,omitempty" json:"trigger_id,omitempty"`
	// TriggerType is the type of entity that triggered the downstream version.
	TriggerType string `bson:"trigger_type,omitempty" json:"trigger_type,omitempty"`
	// TriggerEvent is the event ID that triggered the downstream version.
	TriggerEvent string `bson:"trigger_event,omitempty" json:"trigger_event,omitempty"`
	// TriggerSHA is the SHA of the untracked commit that triggered the downstream version,
	// this field is only populated for push level triggers.
	TriggerSHA string `bson:"trigger_sha,omitempty" json:"trigger_sha,omitempty"`
	// The below fields identify the module whose commit (TriggerSHA) triggered the
	// downstream version. These fields are only populated for push level triggers.
	TriggerModule string `bson:"trigger_module,omitempty" json:"trigger_module,omitempty"`
	TriggerOwner  string `bson:"trigger_owner,omitempty" json:"trigger_owner,omitempty"`
	TriggerRepo   string `bson:"trigger_repo,omitempty" json:"trigger_repo,omitempty"`
	TriggerBranch string `bson:"trigger_branch,omitempty" json:"trigger_branch,omitempty"`

	// this is only used for aggregations, and is not stored in the DB
	Builds []build.Build `bson:"build_variants,omitempty" json:"build_variants,omitempty"`

	// ProjectStorageMethod describes how the parser project for this version is
	// stored. If this is empty, the default storage method is StorageMethodDB.
	ProjectStorageMethod evergreen.ParserProjectStorageMethod `bson:"storage_method" json:"storage_method,omitempty"`
	// PreGenerationProjectStorageMethod describes how the cached parser project from before it was modified
	// by generate.tasks for this version is stored. If this is empty, the default storage method is StorageMethodDB.
	PreGenerationProjectStorageMethod evergreen.ParserProjectStorageMethod `bson:"pre_generation_storage_method" json:"pre_generation_storage_method,omitempty"`

	// Cost stores the aggregated actual cost (on-demand and adjusted components) of all execution tasks in the version.
	Cost cost.Cost `bson:"cost,omitempty" json:"cost,omitempty"`
	// PredictedCost stores the aggregated predicted cost derived from tasks' predicted_cost.
	PredictedCost cost.Cost `bson:"predicted_cost,omitempty" json:"predicted_cost,omitempty"`
	// S3Usage stores the aggregated S3 usage metrics from all execution tasks in the version.
	S3Usage s3usage.S3Usage `bson:"s3_usage,omitempty" json:"s3_usage,omitempty"`
}

func (v *Version) MarshalBSON() ([]byte, error)  { return mgobson.Marshal(v) }
func (v *Version) UnmarshalBSON(in []byte) error { return mgobson.Unmarshal(in, v) }

const (
	defaultVersionLimit               = 20
	DefaultMainlineCommitVersionLimit = 7
	MaxMainlineCommitVersionLimit     = 300
)

// IsFinished returns whether or not the version has finished based on its
// status.
func (v *Version) IsFinished() bool {
	return evergreen.IsFinishedVersionStatus(v.Status)
}

// LastSuccessful returns the last successful version before the current
// version.
func (v *Version) LastSuccessful(ctx context.Context) (*Version, error) {
	lastGreen, err := VersionFindOne(ctx, VersionBySuccessfulBeforeRevision(v.Identifier, v.RevisionOrderNumber).
		Project(bson.M{VersionBuildVariantsKey: 0}).
		Sort([]string{"-" + VersionRevisionOrderNumberKey}))
	if err != nil {
		return nil, errors.Wrap(err, "retrieving last successful version")
	}
	return lastGreen, nil
}

// ActivateAndSetBuildVariants activates the version and sets its build variants.
func (v *Version) ActivateAndSetBuildVariants(ctx context.Context) error {
	bvs, err := v.GetBuildVariants(ctx)
	if err != nil {
		return errors.Wrap(err, "getting build variant info for version")
	}
	taskBatchTimes := taskBatchTimesForBuildVariants(bvs)
	if len(taskBatchTimes) > 0 {
		bt := &VersionTaskBatchTimes{
			Id:            v.Id,
			Identifier:    v.Identifier,
			Requester:     v.Requester,
			Order:         v.RevisionOrderNumber,
			Ignored:       v.Ignored,
			BuildVariants: taskBatchTimes,
		}
		if err := bt.Upsert(ctx); err != nil {
			return errors.Wrap(err, "setting task batchtimes")
		}
	}
	return VersionUpdateOne(
		ctx,
		bson.M{VersionIdKey: v.Id},
		bson.M{
			"$set": bson.M{
				VersionActivatedKey:     true,
				VersionBuildVariantsKey: withoutTaskBatchTimes(bvs),
			},
		},
	)
}

// SetActivated sets version activated field to specified boolean.
func (v *Version) SetActivated(ctx context.Context, activated bool) error {
	if utility.FromBoolPtr(v.Activated) == activated {
		return nil
	}
	v.Activated = utility.ToBoolPtr(activated)
	return SetVersionActivated(ctx, v.Id, activated)
}

// SetVersionActivated sets version activated field to specified boolean given a version id.
func SetVersionActivated(ctx context.Context, versionId string, activated bool) error {
	return VersionUpdateOne(
		ctx,
		bson.M{VersionIdKey: versionId},
		bson.M{
			"$set": bson.M{
				VersionActivatedKey: activated,
			},
		},
	)
}

// SetAborted sets the version as aborted.
func (v *Version) SetAborted(ctx context.Context, aborted bool) error {
	v.Aborted = aborted
	return VersionUpdateOne(
		ctx,
		bson.M{VersionIdKey: v.Id},
		bson.M{
			"$set": bson.M{
				VersionAbortedKey: aborted,
			},
		},
	)
}

func (v *Version) Insert(ctx context.Context) error {
	// Production paths set IngestTime explicitly (e.g. from patch ingest or repotracker).
	// Stub and test callers that omit it get a wall-clock insert time here.
	if utility.IsZeroTime(v.IngestTime) {
		v.IngestTime = time.Now()
	}
	return db.Insert(ctx, VersionCollection, v)
}

func (v *Version) IsChild() bool {
	return v.ParentPatchID != ""
}

// FindBaseVersion finds the base version for the version.
// Set repotrackerOnly to true if you only want to get repotracker (gitter_request) versions. Otherwise,
// if the version is a patch, it will return the base version. If the version is a mainline commit,
// it will return the previously run mainline commit.
func (v *Version) FindBaseVersion(ctx context.Context, repotrackerOnly bool) (*Version, error) {
	if repotrackerOnly || evergreen.IsPatchRequester(v.Requester) {
		baseVersion, err := VersionFindOne(ctx, BaseVersionByProjectIdAndRevision(v.Identifier, v.Revision))
		if err != nil {
			return nil, errors.Wrapf(err, "finding base version with id: '%s'", v.Id)
		}
		return baseVersion, nil
	}
	previousVersion, err := VersionFindOne(ctx, VersionByProjectIdAndOrder(v.Identifier, v.RevisionOrderNumber-1))
	if err != nil {
		return nil, errors.Wrapf(err, "finding base version with id: '%s'", v.Id)
	}
	return previousVersion, nil
}

func (v *Version) AddSatisfiedTrigger(ctx context.Context, definitionID string) error {
	if v.SatisfiedTriggers == nil {
		v.SatisfiedTriggers = []string{}
	}
	v.SatisfiedTriggers = append(v.SatisfiedTriggers, definitionID)
	return errors.Wrap(AddSatisfiedTrigger(ctx, v.Id, definitionID), "adding satisfied trigger")
}

func (v *Version) UpdateStatus(ctx context.Context, newStatus string) (modified bool, err error) {
	if v.Status == newStatus {
		return false, nil
	}

	modified, err = setVersionStatus(ctx, v.Id, newStatus)
	if err != nil {
		return false, errors.Wrapf(err, "updating status for version '%s'", v.Id)
	}

	v.Status = newStatus
	if evergreen.IsFinishedVersionStatus(newStatus) {
		v.FinishTime = time.Now()
		if modified {
			if aggErr := v.UpdateAggregateTaskCosts(ctx); aggErr != nil {
				grip.Error(ctx, errors.Wrapf(aggErr, "aggregating task costs for finished version '%s'", v.Id))
			}
		}
	}

	return modified, nil
}

func setVersionStatus(ctx context.Context, versionId, newStatus string) (modified bool, err error) {
	setFields := bson.M{VersionStatusKey: newStatus}
	if evergreen.IsFinishedVersionStatus(newStatus) {
		setFields[VersionFinishTimeKey] = time.Now()
	}
	update := bson.M{
		"$set": setFields,
	}

	res, err := evergreen.GetEnvironment().DB().Collection(VersionCollection).UpdateOne(ctx, bson.M{
		VersionIdKey:     versionId,
		VersionStatusKey: bson.M{"$ne": newStatus},
	}, update)
	if err != nil {
		return false, err
	}

	return res.ModifiedCount > 0, nil
}

// GetTimeSpent returns the total time_taken and makespan of a version for
// each task that has finished running
func (v *Version) GetTimeSpent(ctx context.Context) (time.Duration, time.Duration, error) {
	tasks, err := v.getTasksForTimeSpent(ctx)
	if err != nil {
		return 0, 0, err
	}

	timeTaken, makespan := task.GetTimeSpent(tasks)
	return timeTaken, makespan, nil
}

// getTasksForTimeSpent loads the version's first-execution task records needed
// for timing calculations, including archived execution-0 records for tasks
// that have been restarted.
func (v *Version) getTasksForTimeSpent(ctx context.Context) ([]task.Task, error) {
	query := db.Query(task.ByVersion(v.Id)).WithFields(
		task.TimeTakenKey, task.StartTimeKey, task.FinishTimeKey,
		task.DisplayOnlyKey, task.ExecutionKey, task.TagsKey)
	tasks, err := task.FindAllFirstExecution(ctx, query)
	if err != nil {
		return nil, errors.Wrapf(err, "getting tasks for version '%s'", v.Id)
	}
	if tasks == nil {
		return nil, errors.Errorf("no tasks found for version '%s'", v.Id)
	}

	return tasks, nil
}

// UpdateProjectStorageMethod updates the version's parser project storage
// method.
func (v *Version) UpdateProjectStorageMethod(ctx context.Context, method evergreen.ParserProjectStorageMethod) error {
	if method == v.ProjectStorageMethod {
		return nil
	}

	if err := VersionUpdateOne(ctx, bson.M{VersionIdKey: v.Id}, bson.M{
		"$set": bson.M{VersionProjectStorageMethodKey: method},
	}); err != nil {
		return err
	}
	v.ProjectStorageMethod = method
	return nil
}

// UpdatePreGenerationProjectStorageMethod updates the version's pre-generation parser project storage
// method.
func (v *Version) UpdatePreGenerationProjectStorageMethod(ctx context.Context, method evergreen.ParserProjectStorageMethod) error {
	if method == v.PreGenerationProjectStorageMethod {
		return nil
	}
	if err := VersionUpdateOne(ctx, bson.M{VersionIdKey: v.Id}, bson.M{
		"$set": bson.M{VersionPreGenerationProjectStorageMethodKey: method},
	}); err != nil {
		return err
	}
	v.PreGenerationProjectStorageMethod = method
	return nil
}

// GetBuildVariants returns the build variants for the version, including their
// batchtime tasks.
// The version only loads build variants if it hasn't do so already. If the
// version does not exist in the DB yet, it'll return the version's in-memory
// BuildVariants, if any.
func (v *Version) GetBuildVariants(ctx context.Context) ([]VersionBuildStatus, error) {
	if v.buildVariantsLoaded {
		return v.BuildVariants, nil
	}

	if v.BuildVariants == nil {
		versionWithBuildVariants, err := VersionFindOneIdWithBuildVariants(ctx, v.Id)
		if err != nil {
			return nil, errors.Wrapf(err, "finding version '%s'", v.Id)
		}
		if versionWithBuildVariants != nil && versionWithBuildVariants.BuildVariants != nil {
			v.BuildVariants = versionWithBuildVariants.BuildVariants
		} else {
			v.BuildVariants = []VersionBuildStatus{}
		}
	}

	// In newer versions, the task batchtimes are stored in a separate
	// collection, so populate those if they're not already loaded.
	bt, err := VersionTaskBatchTimesFindOne(ctx, v.Id)
	if err != nil {
		return nil, errors.Wrapf(err, "finding batchtime tasks for version '%s'", v.Id)
	}
	if bt != nil {
		attachTaskBatchTimes(v.BuildVariants, bt.BuildVariants)
	}

	v.buildVariantsLoaded = true
	return v.BuildVariants, nil
}

// attachTaskBatchTimes sets each build variant's batchtime tasks.
func attachTaskBatchTimes(bvs []VersionBuildStatus, btt []BuildVariantTaskBatchTime) {
	taskBatchTimesForBV := make(map[string][]BatchTimeTaskStatus, len(btt))
	for _, v := range btt {
		taskBatchTimesForBV[v.BuildVariant] = v.BatchTimeTasks
	}
	for i := range bvs {
		if tasks, ok := taskBatchTimesForBV[bvs[i].BuildVariant]; ok {
			bvs[i].BatchTimeTasks = tasks
		}
	}
}

// SplitTaskBatchTimes returns a copy of the version with the task batchtimes
// split off into a separate doc. The task batchtimes doc is nil if the version
// has no tasks with batchtime.
func (v *Version) SplitTaskBatchTimes() (Version, *VersionTaskBatchTimes) {
	bvs := taskBatchTimesForBuildVariants(v.BuildVariants)
	if len(bvs) == 0 {
		return *v, nil
	}
	stripped := *v
	stripped.BuildVariants = withoutTaskBatchTimes(v.BuildVariants)
	return stripped, &VersionTaskBatchTimes{
		Id:            v.Id,
		Identifier:    v.Identifier,
		Requester:     v.Requester,
		Order:         v.RevisionOrderNumber,
		Ignored:       v.Ignored,
		BuildVariants: bvs,
	}
}

// UpdateAggregateTaskCosts aggregates the actual and predicted costs and the S3 usage from all
// execution tasks in the version and updates the version's Cost, PredictedCost, and S3Usage fields
// in the database.
func (v *Version) UpdateAggregateTaskCosts(ctx context.Context) error {
	env := evergreen.GetEnvironment()
	tasksColl := env.DB().Collection(task.Collection)

	match := bson.M{
		task.VersionKey: v.Id,
		task.DisplayOnlyKey: bson.M{
			"$ne": true,
		},
	}

	pipeline := []bson.M{
		{"$match": match},
		{"$unionWith": bson.M{
			"coll": task.OldCollection,
			"pipeline": []bson.M{
				{"$match": match},
			},
		}},
		{"$group": bson.M{
			"_id": nil,
			// Actual per-task costs.
			"total_on_demand":                          bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.OnDemandEC2CostKey},
			"total_adjusted":                           bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.AdjustedEC2CostKey},
			"total_on_demand_ebs_throughput":           bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.OnDemandEBSThroughputCostKey},
			"total_adjusted_ebs_throughput":            bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.AdjustedEBSThroughputCostKey},
			"total_on_demand_ebs_storage":              bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.OnDemandEBSStorageCostKey},
			"total_adjusted_ebs_storage":               bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.AdjustedEBSStorageCostKey},
			"total_adjusted_engflow":                   bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.AdjustedEngFlowCostKey},
			"total_on_demand_s3_artifact_put_cost":     bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.OnDemandS3ArtifactPutCostKey},
			"total_adjusted_s3_artifact_put_cost":      bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.AdjustedS3ArtifactPutCostKey},
			"total_on_demand_s3_log_put_cost":          bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.OnDemandS3LogPutCostKey},
			"total_adjusted_s3_log_put_cost":           bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.AdjustedS3LogPutCostKey},
			"total_on_demand_s3_artifact_storage_cost": bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.OnDemandS3ArtifactStorageCostKey},
			"total_adjusted_s3_artifact_storage_cost":  bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.AdjustedS3ArtifactStorageCostKey},
			"total_on_demand_s3_log_storage_cost":      bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.OnDemandS3LogStorageCostKey},
			"total_adjusted_s3_log_storage_cost":       bson.M{"$sum": "$" + task.TaskCostKey + "." + cost.AdjustedS3LogStorageCostKey},
			"total_s3_artifact_put_requests":           bson.M{"$sum": "$" + bsonutil.GetDottedKeyName(task.S3UsageKey, s3usage.ArtifactsKey, s3usage.PutRequestsKey)},
			"total_s3_artifact_upload_bytes":           bson.M{"$sum": "$" + bsonutil.GetDottedKeyName(task.S3UsageKey, s3usage.ArtifactsKey, s3usage.UploadBytesKey)},
			"total_s3_artifact_count":                  bson.M{"$sum": "$" + bsonutil.GetDottedKeyName(task.S3UsageKey, s3usage.ArtifactsKey, s3usage.ArtifactCountKey)},
			"total_s3_log_put_requests":                bson.M{"$sum": "$" + bsonutil.GetDottedKeyName(task.S3UsageKey, s3usage.LogsKey, s3usage.PutRequestsKey)},
			"total_s3_log_upload_bytes":                bson.M{"$sum": "$" + bsonutil.GetDottedKeyName(task.S3UsageKey, s3usage.LogsKey, s3usage.UploadBytesKey)},
			// Predicted per-task costs (all components including S3).
			"expected_on_demand":                          bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.OnDemandEC2CostKey},
			"expected_adjusted":                           bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.AdjustedEC2CostKey},
			"expected_on_demand_ebs_throughput":           bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.OnDemandEBSThroughputCostKey},
			"expected_adjusted_ebs_throughput":            bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.AdjustedEBSThroughputCostKey},
			"expected_on_demand_ebs_storage":              bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.OnDemandEBSStorageCostKey},
			"expected_adjusted_ebs_storage":               bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.AdjustedEBSStorageCostKey},
			"expected_on_demand_s3_artifact_put_cost":     bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.OnDemandS3ArtifactPutCostKey},
			"expected_adjusted_s3_artifact_put_cost":      bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.AdjustedS3ArtifactPutCostKey},
			"expected_on_demand_s3_log_put_cost":          bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.OnDemandS3LogPutCostKey},
			"expected_adjusted_s3_log_put_cost":           bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.AdjustedS3LogPutCostKey},
			"expected_on_demand_s3_artifact_storage_cost": bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.OnDemandS3ArtifactStorageCostKey},
			"expected_adjusted_s3_artifact_storage_cost":  bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.AdjustedS3ArtifactStorageCostKey},
			"expected_on_demand_s3_log_storage_cost":      bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.OnDemandS3LogStorageCostKey},
			"expected_adjusted_s3_log_storage_cost":       bson.M{"$sum": "$" + task.PredictedTaskCostKey + "." + cost.AdjustedS3LogStorageCostKey},
		}},
	}

	cursor, err := tasksColl.Aggregate(ctx, pipeline)
	if err != nil {
		return errors.Wrap(err, "aggregating task costs for version")
	}

	var results []struct {
		// Actual costs (summed from task cost).
		TotalOnDemand              float64 `bson:"total_on_demand"`
		TotalAdjusted              float64 `bson:"total_adjusted"`
		TotalOnDemandEBSThroughput float64 `bson:"total_on_demand_ebs_throughput"`
		TotalAdjustedEBSThroughput float64 `bson:"total_adjusted_ebs_throughput"`
		TotalOnDemandEBSStorage    float64 `bson:"total_on_demand_ebs_storage"`
		TotalAdjustedEBSStorage    float64 `bson:"total_adjusted_ebs_storage"`
		TotalAdjustedEngFlow       float64 `bson:"total_adjusted_engflow"`

		TotalOnDemandS3ArtifactPutCost     float64 `bson:"total_on_demand_s3_artifact_put_cost"`
		TotalAdjustedS3ArtifactPutCost     float64 `bson:"total_adjusted_s3_artifact_put_cost"`
		TotalOnDemandS3LogPutCost          float64 `bson:"total_on_demand_s3_log_put_cost"`
		TotalAdjustedS3LogPutCost          float64 `bson:"total_adjusted_s3_log_put_cost"`
		TotalOnDemandS3ArtifactStorageCost float64 `bson:"total_on_demand_s3_artifact_storage_cost"`
		TotalAdjustedS3ArtifactStorageCost float64 `bson:"total_adjusted_s3_artifact_storage_cost"`
		TotalOnDemandS3LogStorageCost      float64 `bson:"total_on_demand_s3_log_storage_cost"`
		TotalAdjustedS3LogStorageCost      float64 `bson:"total_adjusted_s3_log_storage_cost"`

		TotalS3ArtifactPutRequests int   `bson:"total_s3_artifact_put_requests"`
		TotalS3ArtifactUploadBytes int64 `bson:"total_s3_artifact_upload_bytes"`
		TotalS3ArtifactCount       int   `bson:"total_s3_artifact_count"`
		TotalS3LogPutRequests      int   `bson:"total_s3_log_put_requests"`
		TotalS3LogUploadBytes      int64 `bson:"total_s3_log_upload_bytes"`
		// Predicted costs (summed from task predicted_cost).
		PredictedOnDemand              float64 `bson:"expected_on_demand"`
		PredictedAdjusted              float64 `bson:"expected_adjusted"`
		PredictedOnDemandEBSThroughput float64 `bson:"expected_on_demand_ebs_throughput"`
		PredictedAdjustedEBSThroughput float64 `bson:"expected_adjusted_ebs_throughput"`
		PredictedOnDemandEBSStorage    float64 `bson:"expected_on_demand_ebs_storage"`
		PredictedAdjustedEBSStorage    float64 `bson:"expected_adjusted_ebs_storage"`

		PredictedOnDemandS3ArtifactPutCost     float64 `bson:"expected_on_demand_s3_artifact_put_cost"`
		PredictedAdjustedS3ArtifactPutCost     float64 `bson:"expected_adjusted_s3_artifact_put_cost"`
		PredictedOnDemandS3LogPutCost          float64 `bson:"expected_on_demand_s3_log_put_cost"`
		PredictedAdjustedS3LogPutCost          float64 `bson:"expected_adjusted_s3_log_put_cost"`
		PredictedOnDemandS3ArtifactStorageCost float64 `bson:"expected_on_demand_s3_artifact_storage_cost"`
		PredictedAdjustedS3ArtifactStorageCost float64 `bson:"expected_adjusted_s3_artifact_storage_cost"`
		PredictedOnDemandS3LogStorageCost      float64 `bson:"expected_on_demand_s3_log_storage_cost"`
		PredictedAdjustedS3LogStorageCost      float64 `bson:"expected_adjusted_s3_log_storage_cost"`
	}
	if err = cursor.All(ctx, &results); err != nil {
		return errors.Wrap(err, "reading aggregated task cost results")
	}

	var total, predicted cost.Cost
	var usage s3usage.S3Usage
	if len(results) > 0 {
		total.OnDemandEC2Cost = results[0].TotalOnDemand
		total.AdjustedEC2Cost = results[0].TotalAdjusted
		total.OnDemandEBSThroughputCost = results[0].TotalOnDemandEBSThroughput
		total.AdjustedEBSThroughputCost = results[0].TotalAdjustedEBSThroughput
		total.OnDemandEBSStorageCost = results[0].TotalOnDemandEBSStorage
		total.AdjustedEBSStorageCost = results[0].TotalAdjustedEBSStorage
		total.AdjustedEngFlowCost = results[0].TotalAdjustedEngFlow
		total.OnDemandS3ArtifactPutCost = results[0].TotalOnDemandS3ArtifactPutCost
		total.AdjustedS3ArtifactPutCost = results[0].TotalAdjustedS3ArtifactPutCost
		total.OnDemandS3LogPutCost = results[0].TotalOnDemandS3LogPutCost
		total.AdjustedS3LogPutCost = results[0].TotalAdjustedS3LogPutCost
		total.OnDemandS3ArtifactStorageCost = results[0].TotalOnDemandS3ArtifactStorageCost
		total.AdjustedS3ArtifactStorageCost = results[0].TotalAdjustedS3ArtifactStorageCost
		total.OnDemandS3LogStorageCost = results[0].TotalOnDemandS3LogStorageCost
		total.AdjustedS3LogStorageCost = results[0].TotalAdjustedS3LogStorageCost

		predicted.OnDemandEC2Cost = results[0].PredictedOnDemand
		predicted.AdjustedEC2Cost = results[0].PredictedAdjusted
		predicted.OnDemandEBSThroughputCost = results[0].PredictedOnDemandEBSThroughput
		predicted.AdjustedEBSThroughputCost = results[0].PredictedAdjustedEBSThroughput
		predicted.OnDemandEBSStorageCost = results[0].PredictedOnDemandEBSStorage
		predicted.AdjustedEBSStorageCost = results[0].PredictedAdjustedEBSStorage
		predicted.OnDemandS3ArtifactPutCost = results[0].PredictedOnDemandS3ArtifactPutCost
		predicted.AdjustedS3ArtifactPutCost = results[0].PredictedAdjustedS3ArtifactPutCost
		predicted.OnDemandS3LogPutCost = results[0].PredictedOnDemandS3LogPutCost
		predicted.AdjustedS3LogPutCost = results[0].PredictedAdjustedS3LogPutCost
		predicted.OnDemandS3ArtifactStorageCost = results[0].PredictedOnDemandS3ArtifactStorageCost
		predicted.AdjustedS3ArtifactStorageCost = results[0].PredictedAdjustedS3ArtifactStorageCost
		predicted.OnDemandS3LogStorageCost = results[0].PredictedOnDemandS3LogStorageCost
		predicted.AdjustedS3LogStorageCost = results[0].PredictedAdjustedS3LogStorageCost

		usage.Artifacts.PutRequests = results[0].TotalS3ArtifactPutRequests
		usage.Artifacts.UploadBytes = results[0].TotalS3ArtifactUploadBytes
		usage.Artifacts.Count = results[0].TotalS3ArtifactCount
		usage.Logs.PutRequests = results[0].TotalS3LogPutRequests
		usage.Logs.UploadBytes = results[0].TotalS3LogUploadBytes
	}

	if err := VersionUpdateOne(ctx, bson.M{VersionIdKey: v.Id}, bson.M{
		"$set": bson.M{
			bsonutil.GetDottedKeyName(VersionCostKey, cost.OnDemandEC2CostKey):          total.OnDemandEC2Cost,
			bsonutil.GetDottedKeyName(VersionCostKey, cost.AdjustedEC2CostKey):          total.AdjustedEC2Cost,
			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.OnDemandEC2CostKey): predicted.OnDemandEC2Cost,
			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.AdjustedEC2CostKey): predicted.AdjustedEC2Cost,

			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.OnDemandEBSThroughputCostKey): predicted.OnDemandEBSThroughputCost,
			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.AdjustedEBSThroughputCostKey): predicted.AdjustedEBSThroughputCost,
			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.OnDemandEBSStorageCostKey):    predicted.OnDemandEBSStorageCost,
			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.AdjustedEBSStorageCostKey):    predicted.AdjustedEBSStorageCost,

			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.OnDemandS3ArtifactPutCostKey):     predicted.OnDemandS3ArtifactPutCost,
			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.AdjustedS3ArtifactPutCostKey):     predicted.AdjustedS3ArtifactPutCost,
			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.OnDemandS3LogPutCostKey):          predicted.OnDemandS3LogPutCost,
			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.AdjustedS3LogPutCostKey):          predicted.AdjustedS3LogPutCost,
			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.OnDemandS3ArtifactStorageCostKey): predicted.OnDemandS3ArtifactStorageCost,
			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.AdjustedS3ArtifactStorageCostKey): predicted.AdjustedS3ArtifactStorageCost,
			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.OnDemandS3LogStorageCostKey):      predicted.OnDemandS3LogStorageCost,
			bsonutil.GetDottedKeyName(VersionPredictedCostKey, cost.AdjustedS3LogStorageCostKey):      predicted.AdjustedS3LogStorageCost,

			bsonutil.GetDottedKeyName(VersionCostKey, cost.OnDemandEBSThroughputCostKey): total.OnDemandEBSThroughputCost,
			bsonutil.GetDottedKeyName(VersionCostKey, cost.AdjustedEBSThroughputCostKey): total.AdjustedEBSThroughputCost,
			bsonutil.GetDottedKeyName(VersionCostKey, cost.OnDemandEBSStorageCostKey):    total.OnDemandEBSStorageCost,
			bsonutil.GetDottedKeyName(VersionCostKey, cost.AdjustedEBSStorageCostKey):    total.AdjustedEBSStorageCost,
			bsonutil.GetDottedKeyName(VersionCostKey, cost.AdjustedEngFlowCostKey):       total.AdjustedEngFlowCost,

			bsonutil.GetDottedKeyName(VersionCostKey, cost.OnDemandS3ArtifactPutCostKey):     total.OnDemandS3ArtifactPutCost,
			bsonutil.GetDottedKeyName(VersionCostKey, cost.AdjustedS3ArtifactPutCostKey):     total.AdjustedS3ArtifactPutCost,
			bsonutil.GetDottedKeyName(VersionCostKey, cost.OnDemandS3LogPutCostKey):          total.OnDemandS3LogPutCost,
			bsonutil.GetDottedKeyName(VersionCostKey, cost.AdjustedS3LogPutCostKey):          total.AdjustedS3LogPutCost,
			bsonutil.GetDottedKeyName(VersionCostKey, cost.OnDemandS3ArtifactStorageCostKey): total.OnDemandS3ArtifactStorageCost,
			bsonutil.GetDottedKeyName(VersionCostKey, cost.AdjustedS3ArtifactStorageCostKey): total.AdjustedS3ArtifactStorageCost,
			bsonutil.GetDottedKeyName(VersionCostKey, cost.OnDemandS3LogStorageCostKey):      total.OnDemandS3LogStorageCost,
			bsonutil.GetDottedKeyName(VersionCostKey, cost.AdjustedS3LogStorageCostKey):      total.AdjustedS3LogStorageCost,

			bsonutil.GetDottedKeyName(VersionS3UsageKey, s3usage.ArtifactsKey, s3usage.PutRequestsKey):   usage.Artifacts.PutRequests,
			bsonutil.GetDottedKeyName(VersionS3UsageKey, s3usage.ArtifactsKey, s3usage.UploadBytesKey):   usage.Artifacts.UploadBytes,
			bsonutil.GetDottedKeyName(VersionS3UsageKey, s3usage.ArtifactsKey, s3usage.ArtifactCountKey): usage.Artifacts.Count,
			bsonutil.GetDottedKeyName(VersionS3UsageKey, s3usage.LogsKey, s3usage.PutRequestsKey):        usage.Logs.PutRequests,
			bsonutil.GetDottedKeyName(VersionS3UsageKey, s3usage.LogsKey, s3usage.UploadBytesKey):        usage.Logs.UploadBytes,
		},
	}); err != nil {
		return errors.Wrap(err, "updating version aggregated task costs")
	}

	v.Cost = total
	v.PredictedCost = predicted
	v.S3Usage = usage
	return nil
}

// RefreshFinishedVersionCosts recalculates the version's costs if the version
// has already finished, so that a task cost reported after the version finished
// is included (e.g. S3 usage for teardown group, or EngFlow cost).
func RefreshFinishedVersionCosts(ctx context.Context, versionID string) error {
	v, err := VersionFindOne(ctx, VersionById(versionID).WithFields(VersionIdKey, VersionStatusKey))
	if err != nil {
		return errors.Wrapf(err, "finding version '%s'", versionID)
	}
	if v == nil || !evergreen.IsFinishedVersionStatus(v.Status) {
		return nil
	}
	return errors.Wrapf(v.UpdateAggregateTaskCosts(ctx), "aggregating task costs for finished version '%s'", versionID)
}

// TrackVersionS3CostForTask emits an OTel span for this task's S3 cost and
// usage. If the version has already finished, it also recalculates the
// version's costs to include this task's S3 cost and usage. source should be
// evergreen.TaskSucceeded when the agent ran teardown (full data) or
// evergreen.TaskSystemFailed when the agent was dead and data is from the last
// intermediate report.
func TrackVersionS3CostForTask(ctx context.Context, taskID, versionID, source string, taskCost cost.Cost, s3Usage s3usage.S3Usage) error {
	var avgFilePutCost, maxFilePutCost, minFilePutCost float64
	if s3Usage.Artifacts.Count > 0 && s3Usage.Artifacts.PutRequests > 0 {
		costPerPut := taskCost.AdjustedS3ArtifactPutCost / float64(s3Usage.Artifacts.PutRequests)
		avgFilePutCost = taskCost.AdjustedS3ArtifactPutCost / float64(s3Usage.Artifacts.Count)
		maxFilePutCost = costPerPut * float64(s3Usage.Artifacts.ArtifactWithMaxPutRequests)
		minFilePutCost = costPerPut * float64(s3Usage.Artifacts.ArtifactWithMinPutRequests)
	}

	_, span := tracer.Start(ctx, evergreen.S3CostTrackingOtelSpanName,
		trace.WithNewRoot(),
		trace.WithAttributes(
			attribute.String(evergreen.TaskIDOtelAttribute, taskID),
			attribute.String(evergreen.VersionIDOtelAttribute, versionID),
			attribute.String(evergreen.TaskS3CostTaskStatusOtelAttribute, source),
			attribute.Int(evergreen.TaskS3ArtifactPutRequestsOtelAttribute, s3Usage.Artifacts.PutRequests),
			attribute.Int64(evergreen.TaskS3ArtifactUploadBytesOtelAttribute, s3Usage.Artifacts.UploadBytes),
			attribute.Int(evergreen.TaskS3ArtifactCountOtelAttribute, s3Usage.Artifacts.Count),
			attribute.Float64(evergreen.TaskOnDemandS3ArtifactPutCostOtelAttribute, taskCost.OnDemandS3ArtifactPutCost),
			attribute.Float64(evergreen.TaskAdjustedS3ArtifactPutCostOtelAttribute, taskCost.AdjustedS3ArtifactPutCost),
			attribute.Float64(evergreen.TaskOnDemandS3ArtifactStorageCostOtelAttribute, taskCost.OnDemandS3ArtifactStorageCost),
			attribute.Float64(evergreen.TaskAdjustedS3ArtifactStorageCostOtelAttribute, taskCost.AdjustedS3ArtifactStorageCost),
			attribute.Int(evergreen.TaskS3LogPutRequestsOtelAttribute, s3Usage.Logs.PutRequests),
			attribute.Int64(evergreen.TaskS3LogUploadBytesOtelAttribute, s3Usage.Logs.UploadBytes),
			attribute.Float64(evergreen.TaskOnDemandS3LogPutCostOtelAttribute, taskCost.OnDemandS3LogPutCost),
			attribute.Float64(evergreen.TaskAdjustedS3LogPutCostOtelAttribute, taskCost.AdjustedS3LogPutCost),
			attribute.Float64(evergreen.TaskOnDemandS3LogStorageCostOtelAttribute, taskCost.OnDemandS3LogStorageCost),
			attribute.Float64(evergreen.TaskAdjustedS3LogStorageCostOtelAttribute, taskCost.AdjustedS3LogStorageCost),
			attribute.Float64(evergreen.TaskS3ArtifactAvgFilePutCostOtelAttribute, avgFilePutCost),
			attribute.Float64(evergreen.TaskS3ArtifactWithMaxPutRequestsCostOtelAttribute, maxFilePutCost),
			attribute.Float64(evergreen.TaskS3ArtifactWithMinPutRequestsCostOtelAttribute, minFilePutCost),
			attribute.Int(evergreen.TaskS3ArtifactMaxPutRequestsPerFileOtelAttribute, s3Usage.Artifacts.ArtifactWithMaxPutRequests),
			attribute.Int(evergreen.TaskS3ArtifactMinPutRequestsPerFileOtelAttribute, s3Usage.Artifacts.ArtifactWithMinPutRequests),
			attribute.Int64(evergreen.TaskS3LogTaskBytesOtelAttribute, s3Usage.Logs.Task.Bytes),
			attribute.Int(evergreen.TaskS3LogTaskPutRequestsOtelAttribute, s3Usage.Logs.Task.PutRequests),
			attribute.Int64(evergreen.TaskS3LogAgentBytesOtelAttribute, s3Usage.Logs.Agent.Bytes),
			attribute.Int(evergreen.TaskS3LogAgentPutRequestsOtelAttribute, s3Usage.Logs.Agent.PutRequests),
			attribute.Int64(evergreen.TaskS3LogSystemBytesOtelAttribute, s3Usage.Logs.System.Bytes),
			attribute.Int(evergreen.TaskS3LogSystemPutRequestsOtelAttribute, s3Usage.Logs.System.PutRequests),
			attribute.Int64(evergreen.TaskS3LogTestBytesOtelAttribute, s3Usage.Logs.Test.Bytes),
			attribute.Int(evergreen.TaskS3LogTestPutRequestsOtelAttribute, s3Usage.Logs.Test.PutRequests),
		))
	span.End()

	return RefreshFinishedVersionCosts(ctx, versionID)
}

// GetHighestTaskExecution returns the highest execution number of all tasks in the version.
func (v *Version) GetHighestTaskExecution(ctx context.Context) (int, error) {
	// FindAll, an aggregation, and a FindOne sort query were considered
	// but after testing, the FindOne sort query was found to be the most performant.
	t, err := task.FindOne(ctx, db.Query(task.ByVersion(v.Id)).WithFields(task.ExecutionKey).Sort([]string{"-" + task.ExecutionKey}).Limit(1))
	if err != nil {
		return 0, errors.Wrap(err, "getting highest execution task for version")
	}
	if t == nil {
		return 0, nil
	}
	return t.Execution, nil
}

// VersionBuildStatus stores metadata relating to each build
type VersionBuildStatus struct {
	BuildVariant     string                `bson:"build_variant" json:"id"`
	DisplayName      string                `bson:"display_name,omitempty" json:"display_name,omitempty"`
	Tags             []string              `bson:"tags,omitempty" json:"-"`
	BuildId          string                `bson:"build_id,omitempty" json:"build_id,omitempty"`
	BatchTimeTasks   []BatchTimeTaskStatus `bson:"batchtime_tasks,omitempty" json:"batchtime_tasks,omitempty"`
	ActivationStatus `bson:",inline"`
}

type BatchTimeTaskStatus struct {
	TaskName         string `bson:"task_name" json:"task_name"`
	TaskId           string `bson:"task_id,omitempty" json:"task_id,omitempty"`
	ActivationStatus `bson:",inline"`
}

type ActivationStatus struct {
	Activated  bool      `bson:"activated" json:"activated"`
	ActivateAt time.Time `bson:"activate_at,omitempty" json:"activate_at,omitempty"`
}

func (s *ActivationStatus) ShouldActivate(now time.Time) bool {
	return !s.Activated && now.After(s.ActivateAt) && !utility.IsZeroTime(s.ActivateAt)
}

// VersionMetadata is used to pass information about version creation
type VersionMetadata struct {
	Revision            Revision
	TriggerID           string
	TriggerType         string
	EventID             string
	TriggerDefinitionID string
	SourceVersion       *Version
	SourceCommit        string
	IsAdHoc             bool
	Activate            bool
	User                *user.DBUser
	Message             string
	Alias               string
	PeriodicBuildID     string
	RemotePath          string
	GitTag              GitTag
	ChangedFiles        []string
	IngestTime          time.Time
	// ModuleResolver, if set, is used to create the version's manifest along
	// with the version.
	ModuleResolver *ModuleResolver
	// SourceModule is only set for push level triggers.
	SourceModule *SourceModule
}

// SourceModule identifies the module whose commit triggered a downstream version.
type SourceModule struct {
	Name   string
	Owner  string
	Repo   string
	Branch string
}

var (
	VersionBuildStatusIdKey             = bsonutil.MustHaveTag(VersionBuildStatus{}, "BuildId")
	VersionBuildStatusDisplayNameKey    = bsonutil.MustHaveTag(VersionBuildStatus{}, "DisplayName")
	VersionBuildStatusTagsKey           = bsonutil.MustHaveTag(VersionBuildStatus{}, "Tags")
	VersionBuildStatusVariantKey        = bsonutil.MustHaveTag(VersionBuildStatus{}, "BuildVariant")
	VersionBuildStatusActivatedKey      = bsonutil.MustHaveTag(VersionBuildStatus{}, "Activated")
	VersionBuildStatusBatchTimeTasksKey = bsonutil.MustHaveTag(VersionBuildStatus{}, "BatchTimeTasks")

	BatchTimeTaskStatusTaskNameKey  = bsonutil.MustHaveTag(BatchTimeTaskStatus{}, "TaskName")
	BatchTimeTaskStatusActivatedKey = bsonutil.MustHaveTag(BatchTimeTaskStatus{}, "Activated")
)

type DuplicateVersionsID struct {
	Hash      string `bson:"hash"`
	ProjectID string `bson:"project_id"`
}

type DuplicateVersions struct {
	ID       DuplicateVersionsID `bson:"_id"`
	Versions []Version           `bson:"versions"`
}

// GetPreviousPageCommitOrderNumber returns the first mainline commit that is LIMIT activated versions more recent than the specified commit
func GetPreviousPageCommitOrderNumber(ctx context.Context, projectId string, order int, limit int, requesters []string) (*int, error) {
	invalidRequesters, _ := utility.StringSliceSymmetricDifference(requesters, evergreen.SystemVersionRequesterTypes)
	if len(invalidRequesters) > 0 {
		return nil, errors.Errorf("invalid requesters %s", invalidRequesters)
	}
	// First check if we are already looking at the most recent commit.
	mostRecentCommit, err := VersionFindOneSecondary(ctx, VersionByMostRecentSystemRequester(projectId).WithFields(VersionRevisionOrderNumberKey))
	if err != nil {
		return nil, errors.WithStack(err)
	}
	if mostRecentCommit == nil {
		return nil, nil
	}
	// Check that the ORDER number we want to check is less the the ORDER number of the most recent commit.
	// So we don't need to check for newer commits than the most recent commit.
	if mostRecentCommit.RevisionOrderNumber <= order {
		return nil, nil
	}
	match := bson.M{
		VersionIdentifierKey: projectId,
		VersionRequesterKey: bson.M{
			"$in": requesters,
		},
		VersionActivatedKey:           true,
		VersionRevisionOrderNumberKey: bson.M{"$gt": order},
	}

	// We want to get the commits that are newer than the specified ORDER number, then take only the LIMIT newer activated versions then that ORDER number.
	pipeline := []bson.M{{"$match": match}, {"$sort": bson.M{VersionRevisionOrderNumberKey: 1}}, {"$limit": limit}, {"$project": bson.M{"_id": 0, VersionRevisionOrderNumberKey: 1}}}

	res := []Version{}

	env := evergreen.GetEnvironment()
	cursor, err := env.SecondaryReadClient().Database(env.DB().Name()).Collection(VersionCollection).Aggregate(ctx, pipeline)
	if err != nil {
		return nil, errors.Wrap(err, "aggregating versions")
	}
	err = cursor.All(ctx, &res)
	if err != nil {
		return nil, err
	}

	// If there are no newer mainline commits, return nil to indicate that we are already on the first page.
	if len(res) == 0 {
		return nil, nil
	}
	// If the previous page does not contain enough active commits to populate the project health view we return 0 to indicate that the previous page has the latest commits.
	// GetMainlineCommitVersionsWithOptions returns the latest commits when 0 is passed in as the order number.
	if len(res) < limit {
		return utility.ToIntPtr(0), nil
	}

	// Return the
	return &res[len(res)-1].RevisionOrderNumber, nil
}

type MainlineCommitVersionOptions struct {
	Limit           int
	SkipOrderNumber int
	Requesters      []string
}

func GetMainlineCommitVersionsWithOptions(ctx context.Context, projectId string, opts MainlineCommitVersionOptions) ([]Version, error) {
	invalidRequesters, _ := utility.StringSliceSymmetricDifference(opts.Requesters, evergreen.SystemVersionRequesterTypes)
	if len(invalidRequesters) > 0 {
		return nil, errors.Errorf("invalid requesters %s", invalidRequesters)
	}
	match := bson.M{
		VersionIdentifierKey: projectId,
		VersionRequesterKey: bson.M{
			"$in": opts.Requesters,
		},
	}
	if opts.SkipOrderNumber != 0 {
		match[VersionRevisionOrderNumberKey] = bson.M{"$lt": opts.SkipOrderNumber}
	}
	pipeline := []bson.M{{"$match": match}}
	pipeline = append(pipeline, bson.M{"$sort": bson.M{VersionRevisionOrderNumberKey: -1}})
	limit := defaultVersionLimit
	if opts.Limit != 0 {
		limit = opts.Limit
	}

	pipeline = append(pipeline, bson.M{"$limit": limit})

	res := []Version{}
	env := evergreen.GetEnvironment()
	cursor, err := env.SecondaryReadClient().Database(env.DB().Name()).Collection(VersionCollection).Aggregate(ctx, pipeline)
	if err != nil {
		return nil, errors.Wrap(err, "aggregating versions")
	}
	err = cursor.All(ctx, &res)
	if err != nil {
		return nil, err
	}

	return res, nil
}

// GetVersionsOptions is a struct that holds the options for retrieving a list of versions
type GetVersionsOptions struct {
	// Start is the version revision order number to start at; returns versions older than it (for pagination).
	Start int `json:"start"`
	// RevisionEnd returns versions with revision order numbers greater than or equal to it.
	RevisionEnd int `json:"revision_end"`
	// Requesters returns versions for these requesters only.
	Requesters []string `json:"requesters"`
	// Limit is the number of versions to return per page; defaults to 5 and cannot exceed 100.
	Limit int `json:"limit"`
	// Skip is the number of versions to skip before the page begins; applied on every request, so do not combine
	// with Start when following the Link header. Cannot exceed 1000 when include_builds is set.
	Skip int `json:"skip"`
	// IncludeBuilds returns some information for each build in the version.
	IncludeBuilds bool `json:"include_builds"`
	// IncludeTasks returns some information for each task in the included builds; requires IncludeBuilds.
	IncludeTasks bool `json:"include_tasks"`
	// ByBuildVariant only includes information for this build, and only returns versions with this build activated;
	// requires IncludeBuilds.
	ByBuildVariant string `json:"by_build_variant"`
	// ByTask only includes information for this task, and only returns versions with this task activated; requires
	// IncludeTasks.
	ByTask string `json:"by_task"`
	// CreatedAfter returns versions created at or after this time.
	CreatedAfter time.Time `json:"created_after"`
	// CreatedBefore returns versions created at or before this time.
	CreatedBefore time.Time `json:"created_before"`
}

// MaxVersionsScannedWithBuilds bounds how many versions past the skip one GetVersionsWithOptions call joins
// against builds and tasks. It also bounds the skip itself, which callers must validate.
const MaxVersionsScannedWithBuilds = 1000

// ErrVersionScanLimitExceeded is returned when a request including builds searches the maximum number of
// versions without filling the page and older versions still remain.
var ErrVersionScanLimitExceeded = errors.Errorf("searched %d versions without finding enough matches", MaxVersionsScannedWithBuilds)

// GetVersionsWithOptions returns versions for a project, that satisfy a set of query parameters defined by
// the input GetVersionsOptions.
func GetVersionsWithOptions(ctx context.Context, projectName string, opts GetVersionsOptions) ([]Version, error) {
	projectId, err := GetIdForProject(ctx, projectName)
	if err != nil {
		return nil, err
	}
	if opts.Limit <= 0 {
		opts.Limit = defaultVersionLimit
	}

	match := bson.M{
		VersionIdentifierKey: projectId,
	}
	if len(opts.Requesters) > 0 {
		match[VersionRequesterKey] = bson.M{"$in": opts.Requesters}
	}
	if opts.ByBuildVariant != "" {
		match[bsonutil.GetDottedKeyName(VersionBuildVariantsKey, VersionBuildStatusVariantKey)] = opts.ByBuildVariant
	}

	revisionFilter := bson.M{}
	if opts.Start > 0 {
		revisionFilter["$lt"] = opts.Start
		match[VersionRevisionOrderNumberKey] = revisionFilter
	}

	if opts.RevisionEnd > 0 {
		revisionFilter["$gte"] = opts.RevisionEnd
		match[VersionRevisionOrderNumberKey] = revisionFilter
	}

	if !utility.IsZeroTime(opts.CreatedAfter) && !utility.IsZeroTime(opts.CreatedBefore) {
		match[VersionCreateTimeKey] = bson.M{"$gte": opts.CreatedAfter, "$lte": opts.CreatedBefore}
	} else if !utility.IsZeroTime(opts.CreatedAfter) {
		match[VersionCreateTimeKey] = bson.M{"$gte": opts.CreatedAfter}
	} else if !utility.IsZeroTime(opts.CreatedBefore) {
		match[VersionCreateTimeKey] = bson.M{"$lte": opts.CreatedBefore}
	}

	pipeline := []bson.M{{"$match": match}}
	pipeline = append(pipeline, bson.M{"$sort": bson.M{VersionRevisionOrderNumberKey: -1}})
	if opts.IncludeBuilds {
		pipeline = append(pipeline, bson.M{"$limit": MaxVersionsScannedWithBuilds + opts.Skip})
	}

	// initial projection of version items
	project := bson.M{
		VersionIdentifierKey:          1,
		VersionOwnerNameKey:           1,
		VersionRepoKey:                1,
		VersionBranchKey:              1,
		VersionActivatedKey:           1,
		VersionCreateTimeKey:          1,
		VersionStartTimeKey:           1,
		VersionFinishTimeKey:          1,
		VersionRevisionKey:            1,
		VersionAuthorKey:              1,
		VersionAuthorEmailKey:         1,
		VersionMessageKey:             1,
		VersionStatusKey:              1,
		VersionBuildVariantsKey:       1,
		VersionErrorsKey:              1,
		VersionRevisionOrderNumberKey: 1,
		VersionRequesterKey:           1,
	}

	pipeline = append(pipeline, bson.M{"$project": project})
	if opts.IncludeBuilds {
		// filter builds by version and variant (if applicable)
		matchVersion := bson.M{"$expr": bson.M{"$eq": []string{"$version", "$$temp_version_id"}}}
		if opts.ByBuildVariant != "" {
			matchVersion[build.BuildVariantKey] = opts.ByBuildVariant
			matchVersion[build.ActivatedKey] = true
		}

		innerPipeline := []bson.M{{"$match": matchVersion}}

		// project out the task cache so we can rewrite it with updated data
		innerProject := bson.M{
			build.TasksKey: 0,
		}
		innerPipeline = append(innerPipeline, bson.M{"$project": innerProject})
		// include tasks and filter by task name (if applicable)
		if opts.IncludeTasks {
			taskMatch := []bson.M{
				{"$eq": []string{"$build_id", "$$temp_build_id"}},
				{"$eq": []any{"$activated", true}},
			}
			if opts.ByTask != "" {
				taskMatch = append(taskMatch, bson.M{"$eq": []string{"$display_name", opts.ByTask}})
			}
			taskLookup := bson.M{
				"from": task.Collection,
				"let":  bson.M{"temp_build_id": "$_id"},
				"as":   "tasks",
				"pipeline": []bson.M{
					{"$match": bson.M{"$expr": bson.M{"$and": taskMatch}}},
					{"$project": bson.M{"id": "$_id"}},
				},
			}
			innerPipeline = append(innerPipeline, bson.M{"$lookup": taskLookup})

			// filter out builds that don't have any tasks included
			matchTasksExist := bson.M{
				"tasks": bson.M{"$exists": true, "$ne": []any{}},
			}
			innerPipeline = append(innerPipeline, bson.M{"$match": matchTasksExist})
		}
		lookupBuilds := bson.M{
			"from":     build.Collection,
			"let":      bson.M{"temp_version_id": "$_id"},
			"as":       "build_variants",
			"pipeline": innerPipeline,
		}
		pipeline = append(pipeline, bson.M{"$lookup": lookupBuilds})
		//
		// filter out versions that don't have any activated builds
		matchBuildsExist := bson.M{
			"build_variants": bson.M{"$exists": true, "$ne": []any{}},
		}
		pipeline = append(pipeline, bson.M{"$match": matchBuildsExist})
	}

	if opts.Skip != 0 {
		pipeline = append(pipeline, bson.M{"$skip": opts.Skip})
	}
	pipeline = append(pipeline, bson.M{"$limit": opts.Limit})

	res := []Version{}

	if err := db.AggregateSecondary(ctx, VersionCollection, pipeline, &res); err != nil {
		return nil, errors.Wrap(err, "aggregating versions and builds")
	}
	if !opts.IncludeBuilds || len(res) >= opts.Limit {
		return res, nil
	}

	// A short page is only complete if the search reached the end of history.
	pastLimit := []Version{}
	q := db.Query(match).
		Sort([]string{"-" + VersionRevisionOrderNumberKey}).
		Skip(MaxVersionsScannedWithBuilds + opts.Skip).
		Limit(1).
		WithFields(VersionIdKey)
	if err := db.FindAllQSecondary(ctx, VersionCollection, q, &pastLimit); err != nil {
		return nil, errors.Wrap(err, "checking for versions past the scan limit")
	}
	if len(pastLimit) > 0 {
		return nil, ErrVersionScanLimitExceeded
	}
	return res, nil
}

// ModifyVersionsOptions is a struct containing options necessary to modify versions.
type ModifyVersionsOptions struct {
	Priority      *int64 `json:"priority"`
	StartTimeStr  string `json:"start_time_str"`
	EndTimeStr    string `json:"end_time_str"`
	RevisionStart int    `json:"revision_start"`
	RevisionEnd   int    `json:"revision_end"`
	Requester     string `json:"requester"`
}

// GetVersionsToModify returns a slice of versions intended to be modified that satisfy the given ModifyVersionsOptions.
func GetVersionsToModify(ctx context.Context, projectName string, opts ModifyVersionsOptions, startTime, endTime time.Time) ([]Version, error) {
	projectId, err := GetIdForProject(ctx, projectName)
	if err != nil {
		return nil, err
	}
	match := bson.M{
		VersionIdentifierKey: projectId,
		VersionRequesterKey:  opts.Requester,
	}

	// setting revision numbers will take precedence over setting start and end times
	if opts.RevisionStart > 0 {
		match[VersionRevisionOrderNumberKey] = bson.M{"$lte": opts.RevisionStart, "$gte": opts.RevisionEnd}
	} else {
		match[VersionCreateTimeKey] = bson.M{"$gte": startTime, "$lte": endTime}
	}
	versions, err := VersionFind(ctx, db.Query(match))
	if err != nil {
		return nil, errors.Wrap(err, "finding versions")
	}
	return versions, nil
}

// constructManifest will construct a manifest from the given project and version.
func constructManifest(ctx context.Context, v *Version, projectRef *ProjectRef, moduleList ModuleList) (*manifest.Manifest, error) {
	ingestTime := v.IngestTime
	if utility.IsZeroTime(ingestTime) {
		ingestTime = v.CreateTime
	}
	opts := ModuleResolverOpts{
		VersionID:           v.Id,
		Revision:            v.Revision,
		Requester:           v.Requester,
		RevisionOrderNumber: v.RevisionOrderNumber,
		IngestTime:          ingestTime,
	}
	if v.TriggerModule != "" {
		opts.TriggeringModuleCommit = &manifest.Module{
			Owner:    v.TriggerOwner,
			Repo:     v.TriggerRepo,
			Branch:   v.TriggerBranch,
			Revision: v.TriggerSHA,
		}
	}
	return NewModuleResolver(projectRef, opts).Manifest(ctx, v, moduleList)
}

// setChangedModules records which modules changed compared to the version's
// base version for patches.
func setChangedModules(ctx context.Context, v *Version, newManifest, baseManifest *manifest.Manifest) {
	prevVersionID := ""
	prevManifest := baseManifest
	if baseManifest != nil {
		prevVersionID = baseManifest.Id
	}
	// Periodic builds inherit from their base version but are on the
	// waterfall, so they're compared to the version before them.
	if !evergreen.IsPatchRequester(v.Requester) {
		prev, prevMfst, err := findPreviousSystemVersionManifest(ctx, v)
		if err != nil {
			grip.Error(ctx, message.WrapError(err, message.Fields{
				"message":    "finding previous version's manifest to determine changed modules",
				"source":     "manifest-creation",
				"version_id": v.Id,
				"project_id": v.Identifier,
			}))
			return
		}
		prevManifest = prevMfst
		if prev != nil {
			prevVersionID = prev.Id
		}
	}
	// FindFromVersion returns the version's own manifest if it's being recreated.
	if prevManifest == nil || prevManifest.Id == v.Id {
		return
	}
	newManifest.PreviousVersionID = prevVersionID
	newManifest.ChangedModules = newManifest.GetChangedModules(prevManifest)
}

// findPreviousSystemVersionManifest returns the prior version on the
// waterfall and its manifest. If that version doesn't have its own manifest
// (e.g. git tag versions), this falls back to the manifest of the mainline
// version at the same revision.
func findPreviousSystemVersionManifest(ctx context.Context, v *Version) (*Version, *manifest.Manifest, error) {
	if v.RevisionOrderNumber <= 0 {
		return nil, nil, nil
	}
	prev, err := VersionFindOne(ctx, VersionBySystemRequesterOrdered(v.Identifier, v.RevisionOrderNumber).
		WithFields(VersionIdKey, VersionIdentifierKey, VersionRevisionKey, VersionRequesterKey))
	if err != nil {
		return nil, nil, errors.Wrap(err, "finding previous version")
	}
	if prev == nil {
		return nil, nil, nil
	}
	prevManifest, err := manifest.FindFromVersion(ctx, prev.Id, prev.Identifier, prev.Revision, prev.Requester)
	if err != nil {
		return nil, nil, errors.Wrapf(err, "finding manifest for previous version '%s'", prev.Id)
	}
	return prev, prevManifest, nil
}

func getManifestModule(ctx context.Context, projectRef *ProjectRef, module Module, requester string, ingestTime time.Time) (*manifest.Module, error) {
	owner, repo, err := module.GetOwnerAndRepo()
	if err != nil {
		return nil, errors.Wrapf(err, "getting owner and repo for '%s'", module.Name)
	}

	if IsWikiRepo(repo) {
		// No GitHub Commits API for wikis; clone uses HEAD only. Keep Branch
		// in sync with project YAML for manifest identity checks.
		return &manifest.Module{
			Branch:   module.Branch,
			Revision: "",
			Repo:     repo,
			Owner:    owner,
			URL:      "",
		}, nil
	}

	revision, rule, err := resolveModuleRevision(ctx, projectRef, owner, repo, module, requester, ingestTime)
	if err != nil {
		return nil, err
	}
	return &manifest.Module{
		Branch:        module.Branch,
		Revision:      revision,
		Repo:          repo,
		Owner:         owner,
		URL:           thirdparty.GitHubCommitURL(owner, repo, revision),
		SelectionRule: rule,
	}, nil
}

// resolveModuleRevision returns the module commit to use for a version and how
// it was chosen.
func resolveModuleRevision(ctx context.Context, projectRef *ProjectRef, owner, repo string, module Module, requester string, ingestTime time.Time) (string, manifest.ModuleSelectionRule, error) {
	if module.Ref != "" {
		return module.Ref, manifest.ModuleSelectionPinnedRef, nil
	}

	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	var until time.Time
	if evergreen.IsPatchRequester(requester) || requester == evergreen.AdHocRequester {
		// Patches use the current branch head, resolved with git so it doesn't
		// depend on the GitHub API being available.
		if sha, err := thirdparty.GitLsRemote(ctx, owner, repo, moduleBranchRef(module.Branch)); err == nil {
			return sha, manifest.ModuleSelectionGitHubFallback, nil
		}
	} else {
		// Versions aligned by ingest time use the latest module commit
		// Evergreen had ingested by then.
		repoRevision, err := FindLatestRepositoryRevisionByIngestTime(ctx, owner, repo, module.Branch, ingestTime)
		if err != nil {
			return "", "", errors.Wrapf(err, "finding latest repository revision by ingest time for module '%s' in '%s/%s'", module.Name, owner, repo)
		}
		if repoRevision != nil {
			return repoRevision.Revision, manifest.ModuleSelectionLatestIngested, nil
		}
		until = ingestTime
	}

	githubCommits, _, err := thirdparty.GetGithubCommits(ctx, owner, repo, &github.CommitsListOptions{
		SHA:         module.Branch,
		Until:       until,
		ListOptions: github.ListOptions{PerPage: 1},
	}, projectRef.GetGitHubAppAuthForFallback(ctx))
	if err != nil {
		return "", "", errors.Wrapf(err, "retrieving git commit for module '%s' on branch '%s'", module.Name, module.Branch)
	}
	if len(githubCommits) == 0 {
		return "", "", errors.Errorf("no commits found for module '%s' on branch '%s'", module.Name, module.Branch)
	}
	return githubCommits[0].GetSHA(), manifest.ModuleSelectionGitHubFallback, nil
}

// moduleBranchRef returns the git ref for a module branch. Modules without a
// branch use the repo's default branch.
func moduleBranchRef(branch string) string {
	if branch == "" {
		return "HEAD"
	}
	return "refs/heads/" + branch
}

// CreateManifest inserts a newly constructed manifest into the DB.
func CreateManifest(ctx context.Context, v *Version, modules ModuleList, projectRef *ProjectRef) (*manifest.Manifest, error) {
	newManifest, err := constructManifest(ctx, v, projectRef, modules)
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message":     "constructing manifest",
			"source":      "manifest-creation",
			"version_id":  v.Id,
			"project_id":  projectRef.Id,
			"num_modules": len(modules),
		}))
		return nil, errors.Wrap(err, "constructing manifest")
	}
	if newManifest == nil {
		return nil, nil
	}
	_, err = newManifest.TryInsert(ctx)
	if err != nil {
		grip.Error(ctx, message.WrapError(err, message.Fields{
			"message":     "inserting manifest",
			"source":      "manifest-creation",
			"version_id":  v.Id,
			"project_id":  projectRef.Id,
			"num_modules": len(newManifest.Modules),
		}))
		return newManifest, errors.Wrap(err, "inserting manifest")
	}
	grip.Info(ctx, message.Fields{
		"message":     "successfully created manifest",
		"source":      "manifest-creation",
		"version_id":  v.Id,
		"project_id":  projectRef.Id,
		"num_modules": len(newManifest.Modules),
	})
	return newManifest, nil
}

type VersionsByCreateTime []Version

func (v VersionsByCreateTime) Len() int {
	return len(v)
}

func (v VersionsByCreateTime) Less(i, j int) bool {
	return v[i].CreateTime.Before(v[j].CreateTime)
}

func (v VersionsByCreateTime) Swap(i, j int) {
	v[i], v[j] = v[j], v[i]
}
