package patch

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	mgobson "github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model/user"
	"github.com/evergreen-ci/evergreen/thirdparty"
	"github.com/evergreen-ci/utility"
	"github.com/evergreen-ci/utility/ttlcache"
	"github.com/mongodb/anser/bsonutil"
	adb "github.com/mongodb/anser/db"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/sync/singleflight"
)

const (
	Collection   = "patches"
	GridFSPrefix = "patchfiles"

	MergeQueueMetricsEmitStatusSuccess = "success"
	MergeQueueMetricsEmitStatusFailed  = "failed"
)

// BSON fields for the patches
var (
	IdKey                          = bsonutil.MustHaveTag(Patch{}, "Id")
	DescriptionKey                 = bsonutil.MustHaveTag(Patch{}, "Description")
	ProjectKey                     = bsonutil.MustHaveTag(Patch{}, "Project")
	GithashKey                     = bsonutil.MustHaveTag(Patch{}, "Githash")
	AuthorKey                      = bsonutil.MustHaveTag(Patch{}, "Author")
	NumberKey                      = bsonutil.MustHaveTag(Patch{}, "PatchNumber")
	VersionKey                     = bsonutil.MustHaveTag(Patch{}, "Version")
	StatusKey                      = bsonutil.MustHaveTag(Patch{}, "Status")
	CreateTimeKey                  = bsonutil.MustHaveTag(Patch{}, "CreateTime")
	IngestTimeKey                  = bsonutil.MustHaveTag(Patch{}, "IngestTime")
	StartTimeKey                   = bsonutil.MustHaveTag(Patch{}, "StartTime")
	FinishTimeKey                  = bsonutil.MustHaveTag(Patch{}, "FinishTime")
	BuildVariantsKey               = bsonutil.MustHaveTag(Patch{}, "BuildVariants")
	TasksKey                       = bsonutil.MustHaveTag(Patch{}, "Tasks")
	VariantsTasksKey               = bsonutil.MustHaveTag(Patch{}, "VariantsTasks")
	PatchesKey                     = bsonutil.MustHaveTag(Patch{}, "Patches")
	ParametersKey                  = bsonutil.MustHaveTag(Patch{}, "Parameters")
	ActivatedKey                   = bsonutil.MustHaveTag(Patch{}, "Activated")
	IsReconfiguredKey              = bsonutil.MustHaveTag(Patch{}, "IsReconfigured")
	ProjectStorageMethodKey        = bsonutil.MustHaveTag(Patch{}, "ProjectStorageMethod")
	PatchedProjectConfigKey        = bsonutil.MustHaveTag(Patch{}, "PatchedProjectConfig")
	AliasKey                       = bsonutil.MustHaveTag(Patch{}, "Alias")
	AliasesKey                     = bsonutil.MustHaveTag(Patch{}, "Aliases")
	GithubMergeDataKey             = bsonutil.MustHaveTag(Patch{}, "GithubMergeData")
	githubPatchDataKey             = bsonutil.MustHaveTag(Patch{}, "GithubPatchData")
	MergePatchKey                  = bsonutil.MustHaveTag(Patch{}, "MergePatch")
	TriggersKey                    = bsonutil.MustHaveTag(Patch{}, "Triggers")
	HiddenKey                      = bsonutil.MustHaveTag(Patch{}, "Hidden")
	MergeQueueMetricsEmitStatusKey = bsonutil.MustHaveTag(Patch{}, "MergeQueueMetricsEmitStatus")

	// BSON fields for the module patch struct
	ModulePatchNameKey    = bsonutil.MustHaveTag(ModulePatch{}, "ModuleName")
	ModulePatchGithashKey = bsonutil.MustHaveTag(ModulePatch{}, "Githash")
	ModulePatchSetKey     = bsonutil.MustHaveTag(ModulePatch{}, "PatchSet")

	// BSON fields for the patch set struct
	PatchSetPatchKey   = bsonutil.MustHaveTag(PatchSet{}, "Patch")
	PatchSetSummaryKey = bsonutil.MustHaveTag(PatchSet{}, "Summary")

	// BSON fields for the patch trigger struct
	TriggerInfoAliasesKey               = bsonutil.MustHaveTag(TriggerInfo{}, "Aliases")
	TriggerInfoParentPatchKey           = bsonutil.MustHaveTag(TriggerInfo{}, "ParentPatch")
	TriggerInfoChildPatchesKey          = bsonutil.MustHaveTag(TriggerInfo{}, "ChildPatches")
	TriggerInfoDownstreamParametersKey  = bsonutil.MustHaveTag(TriggerInfo{}, "DownstreamParameters")
	TriggerInfoChildrenCompletedTimeKey = bsonutil.MustHaveTag(TriggerInfo{}, "ChildrenCompletedTime")

	// BSON fields for thirdparty.Github
	githubPatchHeadOwnerKey  = bsonutil.MustHaveTag(thirdparty.GithubPatch{}, "HeadOwner")
	githubPatchHeadBranchKey = bsonutil.MustHaveTag(thirdparty.GithubPatch{}, "HeadBranch")
	githubPatchAuthorKey     = bsonutil.MustHaveTag(thirdparty.GithubPatch{}, "Author")

	// BSON fields for thirdparty.GithubMergeGroup
	githubMergeGroupOrgKey                   = bsonutil.MustHaveTag(thirdparty.GithubMergeGroup{}, "Org")
	githubMergeGroupRepoKey                  = bsonutil.MustHaveTag(thirdparty.GithubMergeGroup{}, "Repo")
	githubMergeGroupHeadSHAKey               = bsonutil.MustHaveTag(thirdparty.GithubMergeGroup{}, "HeadSHA")
	githubMergeGroupRemovedFromQueueAtKey    = bsonutil.MustHaveTag(thirdparty.GithubMergeGroup{}, "RemovedFromQueueAt")
	githubMergeGroupRemovalReasonKey         = bsonutil.MustHaveTag(thirdparty.GithubMergeGroup{}, "RemovalReason")
	githubMergeGroupMissingFromQueueAtKey    = bsonutil.MustHaveTag(thirdparty.GithubMergeGroup{}, "MissingFromQueueAt")
	GithubMergeGroupGitRefNotFoundKey        = bsonutil.MustHaveTag(thirdparty.GithubMergeGroup{}, "GitRefNotFound")
	githubMergeGroupInvalidatedByUpstreamKey = bsonutil.MustHaveTag(thirdparty.GithubMergeGroup{}, "InvalidatedByUpstream")
)

// ProjectCreateTimeIndex is a partial index used to speed up finding GitHub Merge Queue patches
var (
	ProjectCreateTimeIndex = bson.D{
		{Key: ProjectKey, Value: 1},
		{Key: CreateTimeKey, Value: -1},
	}
)

// Query Validation

// IsValidId returns whether the supplied Id is a valid patch doc id (BSON ObjectId).
func IsValidId(id string) bool {
	return mgobson.IsObjectIdHex(id)
}

// NewId constructs a valid patch Id from the given hex string.
func NewId(id string) mgobson.ObjectId { return mgobson.ObjectIdHex(id) }

// Queries

// ById produces a query to return the patch with the given _id.
func ById(id mgobson.ObjectId) db.Q {
	return db.Query(bson.M{IdKey: id})
}

func ByStringId(id string) db.Q {
	return db.Query(bson.M{IdKey: NewId(id)})
}

func ByStringIds(ctx context.Context, ids []string) db.Q {
	objectIds := []mgobson.ObjectId{}
	for _, id := range ids {
		if IsValidId(id) {
			objectIds = append(objectIds, NewId(id))
		} else {
			grip.Debug(ctx, message.Fields{
				"message": "patch id is not valid",
				"id":      id,
			})
		}
	}
	return db.Query(bson.M{IdKey: bson.M{"$in": objectIds}})
}

var commitQueueFilter = bson.M{"$ne": evergreen.CommitQueueAlias}

// ByUser produces a query that returns patches by the given user.
func ByUserAndCommitQueue(user string, filterCommitQueue bool) db.Q {
	q := bson.M{AuthorKey: user}
	if filterCommitQueue {
		q[AliasKey] = commitQueueFilter
	}

	return db.Query(q)
}

func ByGithash(githash, owner, repo string) db.Q {
	return db.Query(bson.M{
		bsonutil.GetDottedKeyName(githubPatchDataKey, headHashKey):                        githash,
		bsonutil.GetDottedKeyName(githubPatchDataKey, thirdparty.GithubPatchBaseOwnerKey): owner,
		bsonutil.GetDottedKeyName(githubPatchDataKey, thirdparty.GithubPatchBaseRepoKey):  repo,
	})
}

type ProjectOrUserPatchesOptions struct {
	Author         *string
	CountLimit     int
	IncludeHidden  *bool
	Limit          int
	OnlyMergeQueue *bool
	Page           int
	PatchName      string
	Project        *string
	Requesters     []string
	Statuses       []string
	// PermittedProjects, when non-nil, restricts results to patches in these
	// project IDs. Nil means no filter (unrestricted callers); empty matches
	// nothing, so callers with no project access see no patches.
	PermittedProjects []string
}

// Based off of the implementation for Patch.GetRequester.
var requesterExpression = bson.M{
	"$switch": bson.M{
		"branches": []bson.M{
			// Should match implementation of IsGithubPRPatch() and
			// GithubPatch.IsMergeQueueTestPR().
			{
				"case": bson.M{
					"$and": []bson.M{
						{"$ifNull": []any{"$" + githubPatchDataKey, false}},
						{"$ne": []string{"$" + bsonutil.GetDottedKeyName(githubPatchDataKey, githubPatchHeadOwnerKey), ""}},
						{"$eq": []string{"$" + bsonutil.GetDottedKeyName(githubPatchDataKey, githubPatchAuthorKey), thirdparty.TrunkGitHubAppLogin}},
						{"$eq": []any{
							bson.M{"$indexOfCP": []any{
								bson.M{"$ifNull": []any{"$" + bsonutil.GetDottedKeyName(githubPatchDataKey, githubPatchHeadBranchKey), ""}},
								thirdparty.TrunkMergeQueueTestBranchPrefix,
							}},
							0,
						}},
					},
				},
				"then": evergreen.GithubMergeRequester,
			},
			// Should match implementation of IsGithubPRPatch().
			{
				"case": bson.M{
					"$and": []bson.M{
						{"$ifNull": []any{"$" + githubPatchDataKey, false}},
						{"$ne": []string{"$" + bsonutil.GetDottedKeyName(githubPatchDataKey, githubPatchHeadOwnerKey), ""}},
					},
				},
				"then": evergreen.GithubPRRequester,
			},
			// Should match implementation of IsMergeQueuePatch().
			{
				"case": bson.M{
					"$or": []bson.M{
						{"$and": []bson.M{
							{"$ifNull": []any{"$" + GithubMergeDataKey, false}},
							{"$ne": []string{"$" + bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupHeadSHAKey), ""}},
						}},
						{"$eq": []string{"$" + AliasKey, evergreen.CommitQueueAlias}},
					},
				},
				"then": evergreen.GithubMergeRequester,
			},
		},
		"default": evergreen.PatchVersionRequester,
	},
}

// buildPatchFilterPipeline constructs the common filtering pipeline for patch queries.
// Returns the pipeline stages and a boolean indicating if we're filtering for merge queue only.
// If includeSort is false, the sort stage is omitted (useful for count queries where order doesn't matter).
func buildPatchFilterPipeline(opts ProjectOrUserPatchesOptions, includeSort bool) ([]bson.M, bool) {
	pipeline := []bson.M{}
	match := bson.M{}

	if !utility.FromBoolTPtr(opts.IncludeHidden) {
		match[HiddenKey] = bson.M{"$ne": true}
	}

	if opts.PatchName != "" {
		match[DescriptionKey] = bson.M{"$regex": opts.PatchName, "$options": "i"}
	}

	if len(opts.Statuses) > 0 {
		match[StatusKey] = bson.M{"$in": opts.Statuses}
	}
	if opts.Author != nil {
		match[AuthorKey] = utility.FromStringPtr(opts.Author)
	}
	if opts.Project != nil {
		match[ProjectKey] = utility.FromStringPtr(opts.Project)
	}
	// PermittedProjects is an access filter, so it must narrow (AND) rather
	// than override any exact project filter.
	if opts.PermittedProjects != nil {
		projectFilter := bson.M{"$in": opts.PermittedProjects}
		if opts.Project != nil {
			projectFilter["$eq"] = utility.FromStringPtr(opts.Project)
		}
		match[ProjectKey] = projectFilter
	}

	// Validate requesters and check if we're only filtering for merge queue patches.
	patchRequesters := []string{}
	for _, requester := range opts.Requesters {
		if evergreen.IsPatchRequester(requester) {
			patchRequesters = append(patchRequesters, requester)
		}
	}
	onlyMergeQueue := len(patchRequesters) == 1 && patchRequesters[0] == evergreen.GithubMergeRequester

	// This filter matches the logic in IsMergeQueuePatch() and GithubPatch.IsMergeQueueTestPR(), and results in
	// significantly fewer documents being retrieved from the db.
	if onlyMergeQueue {
		match["$or"] = []bson.M{
			{
				bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupHeadSHAKey): bson.M{
					"$exists": true,
					"$ne":     "",
				},
			},
			{AliasKey: evergreen.CommitQueueAlias},
			{
				bsonutil.GetDottedKeyName(githubPatchDataKey, githubPatchHeadOwnerKey): bson.M{
					"$exists": true,
					"$ne":     "",
				},
				bsonutil.GetDottedKeyName(githubPatchDataKey, githubPatchAuthorKey): thirdparty.TrunkGitHubAppLogin,
				bsonutil.GetDottedKeyName(githubPatchDataKey, githubPatchHeadBranchKey): bson.M{
					"$regex": "^" + regexp.QuoteMeta(thirdparty.TrunkMergeQueueTestBranchPrefix),
				},
			},
		}
	}

	pipeline = append(pipeline, bson.M{"$match": match})

	if includeSort {
		sortStage := bson.M{
			"$sort": bson.M{
				CreateTimeKey: -1,
			},
		}
		pipeline = append(pipeline, sortStage)
	}

	// Apply requester filtering using the computed requester expression.
	// Skip this step if we're only filtering for merge queue patches since we already applied the optimization above.
	if len(patchRequesters) > 0 && !onlyMergeQueue {
		pipeline = append(pipeline, bson.M{"$addFields": bson.M{"requester": requesterExpression}})
		pipeline = append(pipeline, bson.M{"$match": bson.M{"requester": bson.M{"$in": patchRequesters}}})
	}

	return pipeline, onlyMergeQueue
}

// ProjectOrUserPatchesPage returns a page of patches matching the filter criteria.
func ProjectOrUserPatchesPage(ctx context.Context, opts ProjectOrUserPatchesOptions) ([]Patch, error) {
	ctx = utility.ContextWithAppendedAttributes(ctx, []attribute.KeyValue{attribute.String(evergreen.AggregationNameOtelAttribute, "ProjectOrUserPatchesPage")})

	if opts.Project != nil && opts.Author != nil {
		return nil, errors.New("can't set both project and author")
	}

	pipeline, onlyMergeQueue := buildPatchFilterPipeline(opts, true)

	// Exclude large patch diff data to avoid exceeding MongoDB's 16MB document limit.
	pipeline = append(pipeline, bson.M{"$project": ExcludePatchDiff})

	if opts.Page > 0 {
		pipeline = append(pipeline, bson.M{"$skip": opts.Page * opts.Limit})
	}
	if opts.Limit > 0 {
		pipeline = append(pipeline, bson.M{"$limit": opts.Limit})
	}

	env := evergreen.GetEnvironment()

	var aggregateOpts *options.AggregateOptions
	if onlyMergeQueue {
		aggregateOpts = options.Aggregate().SetHint(ProjectCreateTimeIndex)
	}

	cursor, err := env.DB().Collection(Collection).Aggregate(ctx, pipeline, aggregateOpts)
	if err != nil {
		return nil, err
	}

	results := []Patch{}
	if err = cursor.All(ctx, &results); err != nil {
		return nil, err
	}

	return results, nil
}

// ProjectOrUserPatchesCount returns the count of patches matching the filter criteria.
// An upper threshold is set since the precise document count doesn't really matter.
func ProjectOrUserPatchesCount(ctx context.Context, opts ProjectOrUserPatchesOptions) (int, error) {
	ctx = utility.ContextWithAppendedAttributes(ctx, []attribute.KeyValue{attribute.String(evergreen.AggregationNameOtelAttribute, "ProjectOrUserPatchesCount")})

	if opts.Project != nil && opts.Author != nil {
		return 0, errors.New("can't set both project and author")
	}

	if opts.CountLimit <= 0 || opts.CountLimit > 10000 {
		opts.CountLimit = 10000
	}

	pipeline, onlyMergeQueue := buildPatchFilterPipeline(opts, false)

	// For performance, use $limit instead of $count to avoid scanning all matching documents.
	pipeline = append(pipeline, bson.M{"$limit": opts.CountLimit})
	pipeline = append(pipeline, bson.M{"$count": "count"})

	env := evergreen.GetEnvironment()

	var aggregateOpts *options.AggregateOptions
	if onlyMergeQueue {
		aggregateOpts = options.Aggregate().SetHint(ProjectCreateTimeIndex)
	}

	cursor, err := env.DB().Collection(Collection).Aggregate(ctx, pipeline, aggregateOpts)
	if err != nil {
		return 0, err
	}

	type countResult struct {
		Count int `bson:"count"`
	}
	countResults := []countResult{}
	if err = cursor.All(ctx, &countResults); err != nil {
		return 0, err
	}

	if len(countResults) == 0 {
		return 0, nil
	}

	if countResults[0].Count == opts.CountLimit {
		// Indicate that we've maxed out at our count limit
		return math.MaxInt32, nil
	}

	return countResults[0].Count, nil
}

// ByUserPaginated produces a query that returns patches by the given user
// before/after the input time, sorted by creation time and limited.
// If projectIDs is non-nil, only patches belonging to those projects are
// returned; an empty non-nil slice matches nothing, so callers with no
// project access see no patches. A nil slice applies no project filter.
func ByUserPaginated(user string, ts time.Time, limit int, projectIDs []string) db.Q {
	filter := bson.M{
		AuthorKey:     user,
		CreateTimeKey: bson.M{"$lte": ts},
	}
	if projectIDs != nil {
		filter[ProjectKey] = bson.M{"$in": projectIDs}
	}
	return db.Query(filter).Sort([]string{"-" + CreateTimeKey}).Limit(limit)
}

func byUser(user string) bson.M {
	return bson.M{AuthorKey: user}
}

// MostRecentPatchByUserAndProject returns the latest patch made by the user for the project.
func MostRecentPatchByUserAndProject(user, project string) db.Q {
	return db.Query(bson.M{
		AuthorKey:    user,
		ProjectKey:   project,
		ActivatedKey: true,
		AliasKey:     bson.M{"$nin": []string{evergreen.GithubPRAlias, evergreen.CommitQueueAlias}},
	}).Sort([]string{"-" + CreateTimeKey}).Limit(1)
}

// ByVersion produces a query that returns the patch for a given version.
func ByVersion(version string) db.Q {
	return db.Query(bson.M{VersionKey: version})
}

// ExcludePatchDiff is a projection that excludes diff data, helping load times.
var ExcludePatchDiff = bson.M{
	bsonutil.GetDottedKeyName(PatchesKey, ModulePatchSetKey, PatchSetPatchKey): 0,
}

// Query Functions

// FindOne runs a patch query, returning one patch.
func FindOne(ctx context.Context, query db.Q) (*Patch, error) {
	patch := &Patch{}
	err := db.FindOneQ(ctx, Collection, query, patch)
	if adb.ResultsNotFound(err) {
		return nil, nil
	}
	return patch, err
}

func FindOneId(ctx context.Context, id string) (*Patch, error) {
	if !IsValidId(id) {
		return nil, errors.Errorf("'%s' is not a valid ObjectId", id)
	}
	return FindOne(ctx, ByStringId(id))
}

// Find runs a patch query, returning all patches that satisfy the query.
func Find(ctx context.Context, query db.Q) ([]Patch, error) {
	patches := []Patch{}
	err := db.FindAllQ(ctx, Collection, query, &patches)
	return patches, err
}

// Remove removes all patch documents that satisfy the query.
func Remove(ctx context.Context, query db.Q) error {
	return db.RemoveAllQ(ctx, Collection, query)
}

// UpdateAll runs an update on all patch documents.
func UpdateAll(ctx context.Context, query any, update any) (info *adb.ChangeInfo, err error) {
	return db.UpdateAll(ctx, Collection, query, update)
}

// UpdateOne runs an update on a single patch document.
func UpdateOne(ctx context.Context, query any, update any) error {
	return db.Update(ctx, Collection, query, update)
}

// PatchesByProject builds a query for patches that match the given
// project's id.
func PatchesByProject(projectId string, ts time.Time, limit int) db.Q {
	return db.Query(bson.M{
		CreateTimeKey: bson.M{"$lte": ts},
		ProjectKey:    projectId,
	}).Sort([]string{"-" + CreateTimeKey}).Limit(limit)
}

// ByGithubPRAndCreatedBefore finds all patches that were created for a GitHub
// PR before the given timestamp.
func ByGithubPRAndCreatedBefore(t time.Time, owner, repo string, prNumber int) db.Q {
	return db.Query(bson.M{
		CreateTimeKey: bson.M{
			"$lt": t,
		},
		bsonutil.GetDottedKeyName(githubPatchDataKey, thirdparty.GithubPatchBaseOwnerKey): owner,
		bsonutil.GetDottedKeyName(githubPatchDataKey, thirdparty.GithubPatchBaseRepoKey):  repo,
		bsonutil.GetDottedKeyName(githubPatchDataKey, thirdparty.GithubPatchPRNumberKey):  prNumber,
	})
}

// ConsolidatePatchesForUser updates all patches authored by oldAuthor to be authored by newAuthor,
// and if any patches have been authored by the new author already, update the patch numbers to come after the new author.
func ConsolidatePatchesForUser(ctx context.Context, oldAuthor string, newUsr *user.DBUser) error {

	// It's not likely that the user would've already created patches for the new user, but if there are any, make
	// sure that they don't have overlapping patch numbers.
	patchesForNewAuthor, err := Find(ctx, db.Query(byUser(newUsr.Id)))
	if err != nil {
		return errors.Wrapf(err, "finding existing patches for '%s'", newUsr.Id)
	}
	if len(patchesForNewAuthor) > 0 {
		for _, p := range patchesForNewAuthor {
			patchNum, err := newUsr.IncPatchNumber(ctx)
			if err != nil {
				return errors.Wrap(err, "incrementing patch number to resolve existing patches")
			}
			update := bson.M{"$set": bson.M{NumberKey: patchNum}}
			if err := UpdateOne(ctx, bson.M{IdKey: p.Id}, update); err != nil {
				return errors.Wrap(err, "updating patch number")
			}
		}
	}

	// Move all patches from the old author over to the new one.
	update := bson.M{
		"$set": bson.M{AuthorKey: newUsr.Id},
	}
	_, err = UpdateAll(ctx, byUser(oldAuthor), update)
	return err
}

// FindLatestGithubPRPatch returns the latest PR patch for the given PR, if there is one.
func FindLatestGithubPRPatch(ctx context.Context, owner, repo string, prNumber int) (*Patch, error) {
	patches, err := Find(ctx, db.Query(bson.M{
		AliasKey: bson.M{"$ne": evergreen.CommitQueueAlias},
		bsonutil.GetDottedKeyName(githubPatchDataKey, thirdparty.GithubPatchBaseOwnerKey): owner,
		bsonutil.GetDottedKeyName(githubPatchDataKey, thirdparty.GithubPatchBaseRepoKey):  repo,
		bsonutil.GetDottedKeyName(githubPatchDataKey, thirdparty.GithubPatchPRNumberKey):  prNumber,
	}).Sort([]string{"-" + CreateTimeKey}).Limit(1))
	if err != nil {
		return nil, err
	}
	if len(patches) == 0 {
		return nil, nil
	}
	return &patches[0], nil
}

// FindFinalizedGithubPRPatchForHeadSHA returns a finalized patch for the given
// PR and head SHA, if one exists.
func FindFinalizedGithubPRPatchForHeadSHA(ctx context.Context, owner, repo string, prNumber int, headSHA string) (*Patch, error) {
	patches, err := Find(ctx, db.Query(bson.M{
		AliasKey:   bson.M{"$ne": evergreen.CommitQueueAlias},
		VersionKey: bson.M{"$ne": ""},
		bsonutil.GetDottedKeyName(githubPatchDataKey, thirdparty.GithubPatchBaseOwnerKey): owner,
		bsonutil.GetDottedKeyName(githubPatchDataKey, thirdparty.GithubPatchBaseRepoKey):  repo,
		bsonutil.GetDottedKeyName(githubPatchDataKey, thirdparty.GithubPatchPRNumberKey):  prNumber,
		bsonutil.GetDottedKeyName(githubPatchDataKey, thirdparty.GithubPatchHeadHashKey):  headSHA,
	}).Sort([]string{"-" + CreateTimeKey}).Limit(1))
	if err != nil {
		return nil, err
	}
	if len(patches) == 0 {
		return nil, nil
	}
	return &patches[0], nil
}

func FindProjectForPatch(ctx context.Context, patchID mgobson.ObjectId) (string, error) {
	p, err := FindOne(ctx, ById(patchID).Project(bson.M{ProjectKey: 1}))
	if err != nil {
		return "", err
	}
	if p == nil {
		return "", errors.New("patch not found")
	}
	return p.Project, nil
}

// GetFinalizedChildPatchIdsForPatch returns patchIds for any finalized children of the given patch.
func GetFinalizedChildPatchIdsForPatch(ctx context.Context, patchID string) ([]string, error) {
	withKey := bsonutil.GetDottedKeyName(TriggersKey, TriggerInfoChildPatchesKey)
	//do the same for child patches
	p, err := FindOne(ctx, ByStringId(patchID).WithFields(withKey))
	if err != nil {
		return nil, errors.Wrapf(err, "finding patch '%s'", patchID)
	}
	if p == nil {
		return nil, errors.Wrapf(err, "patch '%s' not found", patchID)
	}
	if !p.IsParent() {
		return nil, nil
	}

	childPatches, err := Find(ctx, ByStringIds(ctx, p.Triggers.ChildPatches).WithFields(VersionKey))
	if err != nil {
		return nil, errors.Wrap(err, "getting child patches")
	}
	res := []string{}
	for _, child := range childPatches {
		if child.Version != "" {
			res = append(res, child.Id.Hex())
		}
	}
	return res, nil
}

// FindMergeQueuePatchesByProject returns all active merge queue patches for a project
func FindMergeQueuePatchesByProject(ctx context.Context, projectID string) ([]Patch, error) {
	timeThreshold := time.Now().Add(-24 * time.Hour)

	query := bson.M{
		ProjectKey: projectID,
		AliasKey:   evergreen.CommitQueueAlias,
		StatusKey: bson.M{
			"$nin": []string{evergreen.VersionFailed, evergreen.VersionSucceeded},
		},
		CreateTimeKey: bson.M{
			"$gte": timeThreshold,
		},
		bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupRemovedFromQueueAtKey): bson.M{
			"$exists": false,
		},
	}

	return Find(ctx, db.Query(query))
}

// FindDuplicateMergeQueuePatchID returns the ID of a merge queue patch created in the last 24 hours
// for this project, org, repo, and head SHA, ignoring the patch with excludeID if it's set. It only
// considers patches that are finalized or were created within gracePeriod, which is how long an
// unfinalized patch counts as still being created. It returns an empty ID if there is no such patch.
func FindDuplicateMergeQueuePatchID(ctx context.Context, projectID, org, repo, headSHA string, excludeID mgobson.ObjectId, gracePeriod time.Duration) (string, error) {
	now := time.Now()
	query := bson.M{
		AliasKey:   evergreen.CommitQueueAlias,
		ProjectKey: projectID,
		bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupOrgKey):     org,
		bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupRepoKey):    repo,
		bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupHeadSHAKey): headSHA,
		CreateTimeKey: bson.M{
			"$gte": now.Add(-24 * time.Hour),
		},
		"$or": []bson.M{
			{VersionKey: bson.M{"$nin": []any{"", nil}}},
			{CreateTimeKey: bson.M{"$gte": now.Add(-gracePeriod)}},
		},
	}
	if excludeID.Valid() {
		query[IdKey] = bson.M{"$ne": excludeID}
	}

	patches, err := Find(ctx, db.Query(query).WithFields(IdKey).Limit(1))
	if err != nil {
		return "", errors.Wrap(err, "finding merge queue patches by head SHA")
	}
	if len(patches) == 0 {
		return "", nil
	}
	return patches[0].Id.Hex(), nil
}

// FindFinalizedMergeQueuePatchesMissingCompletionMetrics returns finalized merge queue patches that did not receive
// a GitHub removal webhook and have not yet had completion metrics emitted.
func FindFinalizedMergeQueuePatchesMissingCompletionMetrics(ctx context.Context, projectID string) ([]Patch, error) {
	timeThreshold := time.Now().Add(-30 * time.Minute)

	query := bson.D{
		{Key: ProjectKey, Value: projectID},
		{Key: AliasKey, Value: evergreen.CommitQueueAlias},
		{Key: StatusKey, Value: bson.D{{Key: "$in", Value: []string{evergreen.VersionSucceeded, evergreen.VersionFailed}}}},
		{Key: FinishTimeKey, Value: bson.D{{Key: "$gte", Value: timeThreshold}}},
		{Key: bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupRemovedFromQueueAtKey), Value: bson.D{{Key: "$exists", Value: false}}},
		{Key: MergeQueueMetricsEmitStatusKey, Value: bson.D{{Key: "$nin", Value: []string{MergeQueueMetricsEmitStatusSuccess}}}},
	}

	return Find(ctx, db.Query(query))
}

// MergeQueueStats counts a project's merge queue patches by outcome.
type MergeQueueStats struct {
	// Succeeded counts patches GitHub merged, whatever their status. Succeeded
	// and Failed don't count patches that were invalidated because an item
	// ahead of them in the queue failed. Those are counted in
	// InvalidatedByUpstream whether or not they finished.
	Succeeded             int `bson:"succeeded"`
	Failed                int `bson:"failed"`
	InvalidatedByUpstream int `bson:"invalidated_by_upstream"`
}

// MaxMergeQueueStatsWindow caps the time range for merge queue stats so a
// single request can't scan months of a project's patches.
const MaxMergeQueueStatsWindow = 7 * 24 * time.Hour

// ResolveMergeQueueStatsWindow returns the time range to get merge queue stats
// for. If end is nil, it defaults to now, and if start is nil, it defaults to
// 24 hours before end. It returns an error if start isn't before end or the
// range is longer than MaxMergeQueueStatsWindow.
func ResolveMergeQueueStatsWindow(start, end *time.Time) (time.Time, time.Time, error) {
	resolvedEnd := time.Now()
	if end != nil {
		resolvedEnd = *end
	}
	resolvedStart := resolvedEnd.Add(-24 * time.Hour)
	if start != nil {
		resolvedStart = *start
	}

	if !resolvedStart.Before(resolvedEnd) {
		return time.Time{}, time.Time{}, errors.New("start time must be before end time")
	}
	if resolvedEnd.Sub(resolvedStart) > MaxMergeQueueStatsWindow {
		return time.Time{}, time.Time{}, errors.New("time range can't be longer than 7 days")
	}
	return resolvedStart, resolvedEnd, nil
}

// MergeQueueStatsPeriod counts a project's merge queue patches by outcome for
// the patches created in [StartTime, EndTime).
type MergeQueueStatsPeriod struct {
	StartTime       time.Time `bson:"_id"`
	EndTime         time.Time `bson:"-"`
	MergeQueueStats `bson:",inline"`
}

// GetMergeQueueStats returns stats for the project's merge queue patches that
// were created in [start, end) and either finished, were merged, or were
// invalidated by upstream. The range is split into the given number of equal
// periods, returned oldest first, including periods with no patches.
func GetMergeQueueStats(ctx context.Context, projectID string, start, end time.Time, periods int) ([]MergeQueueStatsPeriod, error) {
	ctx = utility.ContextWithAppendedAttributes(ctx, []attribute.KeyValue{attribute.String(evergreen.AggregationNameOtelAttribute, "GetMergeQueueStats")})

	// Dates are stored with millisecond precision, so truncate the period
	// boundaries to match what's returned from the aggregation.
	start = start.Truncate(time.Millisecond)
	end = end.Truncate(time.Millisecond)
	if periods < 1 || end.Sub(start) < time.Duration(periods)*time.Millisecond {
		return nil, errors.Errorf("can't split the time range into %d periods", periods)
	}
	periodLength := end.Sub(start) / time.Duration(periods)
	stats := make([]MergeQueueStatsPeriod, periods)
	boundaries := make([]time.Time, 0, periods+1)
	for i := range stats {
		stats[i].StartTime = start.Add(time.Duration(i) * periodLength).Truncate(time.Millisecond)
		boundaries = append(boundaries, stats[i].StartTime)
		if i > 0 {
			stats[i-1].EndTime = stats[i].StartTime
		}
	}
	stats[periods-1].EndTime = end
	boundaries = append(boundaries, end)

	invalidatedByUpstreamKey := bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupInvalidatedByUpstreamKey)
	removalReasonKey := bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupRemovalReasonKey)
	invalidatedByUpstream := bson.M{"$eq": []any{"$" + invalidatedByUpstreamKey, true}}
	notInvalidated := bson.M{"$not": []any{invalidatedByUpstream}}
	// Evergreen aborts a merged patch's remaining tasks, so a merged patch can
	// finish as failed or never finish.
	merged := bson.M{"$eq": []any{"$" + removalReasonKey, thirdparty.MergeQueueReasonMerged}}
	notMerged := bson.M{"$not": []any{merged}}
	hasStatus := func(status string) bson.M {
		return bson.M{"$eq": []any{"$" + StatusKey, status}}
	}
	countIf := func(cond any) bson.M {
		return bson.M{"$sum": bson.M{"$cond": []any{cond, 1, 0}}}
	}
	pipeline := []bson.M{
		{"$match": bson.M{
			ProjectKey:    projectID,
			CreateTimeKey: bson.M{"$gte": start, "$lt": end},
			AliasKey:      evergreen.CommitQueueAlias,
			"$or": []bson.M{
				{StatusKey: bson.M{"$in": []string{evergreen.VersionSucceeded, evergreen.VersionFailed}}},
				{invalidatedByUpstreamKey: true},
				{removalReasonKey: thirdparty.MergeQueueReasonMerged},
			},
		}},
		{"$bucket": bson.M{
			"groupBy":    "$" + CreateTimeKey,
			"boundaries": boundaries,
			"output": bson.M{
				"succeeded":               countIf(bson.M{"$or": []any{merged, bson.M{"$and": []any{hasStatus(evergreen.VersionSucceeded), notInvalidated}}}}),
				"failed":                  countIf(bson.M{"$and": []any{hasStatus(evergreen.VersionFailed), notInvalidated, notMerged}}),
				"invalidated_by_upstream": countIf(bson.M{"$and": []any{invalidatedByUpstream, notMerged}}),
			},
		}},
	}

	var res []MergeQueueStatsPeriod
	if err := db.Aggregate(ctx, Collection, pipeline, &res); err != nil {
		return nil, errors.Wrap(err, "aggregating merge queue patch stats")
	}
	for _, r := range res {
		for i := range stats {
			if stats[i].StartTime.Equal(r.StartTime) {
				stats[i].MergeQueueStats = r.MergeQueueStats
				break
			}
		}
	}
	return stats, nil
}

const (
	mergeQueueStatsCacheTTL = time.Minute
	mergeQueueStatsTimeout  = 30 * time.Second
)

var (
	mergeQueueStatsCache = ttlcache.WithOtel(ttlcache.NewInMemory[[]*MergeQueueStatsPeriod](), "merge-queue-stats")
	mergeQueueStatsGroup singleflight.Group
)

// GetCachedDailyMergeQueueStats returns the project's merge queue stats for
// each of the last days 24 hour periods, oldest first. The result is the same
// for every viewer, so it's cached briefly to avoid rerunning the aggregation
// on every page load.
func GetCachedDailyMergeQueueStats(ctx context.Context, projectID string, days int) ([]*MergeQueueStatsPeriod, error) {
	key := fmt.Sprintf("%s-%d", projectID, days)
	if stats, ok := mergeQueueStatsCache.Get(ctx, key, 0); ok {
		return stats, nil
	}
	res, err, _ := mergeQueueStatsGroup.Do(key, func() (any, error) {
		// Concurrent callers share this result, so one caller canceling
		// shouldn't fail the rest.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mergeQueueStatsTimeout)
		defer cancel()
		end := time.Now()
		periods, err := GetMergeQueueStats(ctx, projectID, end.Add(-time.Duration(days)*24*time.Hour), end, days)
		if err != nil {
			return nil, err
		}
		stats := make([]*MergeQueueStatsPeriod, 0, len(periods))
		for i := range periods {
			stats = append(stats, &periods[i])
		}
		mergeQueueStatsCache.Put(ctx, key, stats, end.Add(mergeQueueStatsCacheTTL))
		return stats, nil
	})
	if err != nil {
		return nil, err
	}
	return res.([]*MergeQueueStatsPeriod), nil
}

// determineInvalidatedByUpstream determines if a merge queue patch was invalidated due to
// upstream failure rather than its own failure.
func determineInvalidatedByUpstream(ctx context.Context, p *Patch, reason string, removalTime time.Time) bool {
	// Only determine upstream failure for the "invalidated" reason.
	// "dequeued" represents manual removal (not upstream failure).
	// "merged" represents successful merge.
	if reason != thirdparty.MergeQueueReasonInvalidated {
		return false
	}

	// Check if GitRefNotFound was already set by the agent. This handles a potential race condition where
	// GitHub invalidates the merge queue entry and deletes the ref. The agent then tries to clone but fails
	// because the ref is already gone (setting GitRefNotFound), after which the webhook arrives. The combination of
	// GitRefNotFound being set and the removal reason being "invalidated" tells us this was an upstream
	// failure.
	if p.GithubMergeData.GitRefNotFound {
		return true
	}

	if p.Version == "" {
		// No version was created yet, indicating an upstream failure.
		return true
	}

	isFinished := p.IsFinished()
	status := p.Status

	// If the patch is still running or succeeded, this indicates that the patch wasn't
	// removed due to its own task's failures and instead indicates an upstream failure.
	if !isFinished || status == evergreen.VersionSucceeded {
		return true
	}

	// Check if the patch was removed from the queue before it finished.
	// If RemovedFromQueueAt is before FinishTime, the patch was invalidated while running,
	// indicating an upstream failure rather than its own failure.
	if !p.FinishTime.IsZero() && removalTime.Before(p.FinishTime) {
		return true
	}

	return false
}

// groupPatchesAndBuildUpdates groups patches by whether they were invalidated due to
// upstream failures or their own failures, and builds the corresponding update documents.
func groupPatchesAndBuildUpdates(ctx context.Context, patches []Patch, reason string, removalTime time.Time) (
	patchesInvalidatedByUpstream []mgobson.ObjectId, updateForUpstream bson.M,
	patchesOwnFailure []mgobson.ObjectId, updateForOwnFailure bson.M) {

	for _, p := range patches {
		if determineInvalidatedByUpstream(ctx, &p, reason, removalTime) {
			patchesInvalidatedByUpstream = append(patchesInvalidatedByUpstream, p.Id)
		} else {
			patchesOwnFailure = append(patchesOwnFailure, p.Id)
		}
	}

	updateForUpstream = bson.M{
		"$set": bson.M{
			bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupRemovedFromQueueAtKey):    removalTime,
			bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupRemovalReasonKey):         reason,
			bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupInvalidatedByUpstreamKey): true,
		},
	}

	updateForOwnFailure = bson.M{
		"$set": bson.M{
			bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupRemovedFromQueueAtKey):    removalTime,
			bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupRemovalReasonKey):         reason,
			bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupInvalidatedByUpstreamKey): false,
		},
	}

	return patchesInvalidatedByUpstream, updateForUpstream, patchesOwnFailure, updateForOwnFailure
}

// FindMergeQueuePatchesInQueueByHeadSHA returns the merge group's patches that have not been
// marked as removed from the GitHub merge queue.
func FindMergeQueuePatchesInQueueByHeadSHA(ctx context.Context, org, repo, headSHA string) ([]Patch, error) {
	query := bson.M{
		bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupOrgKey):     org,
		bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupRepoKey):    repo,
		bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupHeadSHAKey): headSHA,
		bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupRemovedFromQueueAtKey): bson.M{
			"$exists": false,
		},
	}
	return Find(ctx, db.Query(query))
}

// SetMergeQueuePatchesMissingFromQueueAt records when the patches' merge groups were first found
// missing from GitHub's merge queue. A zero missingAt clears it.
func SetMergeQueuePatchesMissingFromQueueAt(ctx context.Context, patchIDs []mgobson.ObjectId, missingAt time.Time) error {
	if len(patchIDs) == 0 {
		return nil
	}
	missingAtKey := bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupMissingFromQueueAtKey)
	update := bson.M{"$set": bson.M{missingAtKey: missingAt}}
	if utility.IsZeroTime(missingAt) {
		update = bson.M{"$unset": bson.M{missingAtKey: 1}}
	}
	_, err := UpdateAll(ctx, bson.M{IdKey: bson.M{"$in": patchIDs}}, update)
	return err
}

// MarkMergeQueuePatchesRemovedFromQueue updates patches matching the given HeadSHA to mark them
// as removed from the GitHub merge queue. Returns the patches that were updated.
func MarkMergeQueuePatchesRemovedFromQueue(ctx context.Context, org, repo, headSHA, reason string) ([]Patch, error) {
	if headSHA == "" {
		return nil, errors.New("headSHA cannot be empty")
	}
	if reason == "" {
		return nil, errors.New("reason cannot be empty")
	}

	patches, err := FindMergeQueuePatchesInQueueByHeadSHA(ctx, org, repo, headSHA)
	if err != nil {
		return nil, errors.Wrap(err, "finding patches")
	}

	if len(patches) == 0 {
		return nil, nil
	}

	removalTime := time.Now().UTC().Round(time.Millisecond)

	patchesInvalidatedByUpstream, updateForUpstream, patchesOwnFailure, updateForOwnFailure :=
		groupPatchesAndBuildUpdates(ctx, patches, reason, removalTime)

	updates := []struct {
		patches []mgobson.ObjectId
		update  bson.M
		errMsg  string
	}{
		{patchesInvalidatedByUpstream, updateForUpstream, "updating patches invalidated by upstream"},
		{patchesOwnFailure, updateForOwnFailure, "updating patches with own failures"},
	}

	for _, u := range updates {
		if len(u.patches) > 0 {
			_, err := UpdateAll(ctx, bson.M{IdKey: bson.M{"$in": u.patches}}, u.update)
			if err != nil {
				return patches, errors.Wrap(err, u.errMsg)
			}
		}
	}

	return patches, nil
}

// ClaimMergeQueueMetricsEmit atomically claims the right to emit the patch_completed span for a merge queue
// patch, returning true if claimed and false if another process claimed it first. If emission fails after
// a successful claim, callers must correct the status via SetMergeQueueMetricsEmitStatus.
func ClaimMergeQueueMetricsEmit(ctx context.Context, patchID mgobson.ObjectId) (bool, error) {
	info, err := UpdateAll(ctx,
		bson.D{
			{Key: IdKey, Value: patchID},
			{Key: MergeQueueMetricsEmitStatusKey, Value: bson.D{{Key: "$nin", Value: []string{
				MergeQueueMetricsEmitStatusSuccess,
				MergeQueueMetricsEmitStatusFailed,
			}}}},
		},
		bson.D{{Key: "$set", Value: bson.D{{Key: MergeQueueMetricsEmitStatusKey, Value: MergeQueueMetricsEmitStatusSuccess}}}},
	)
	if err != nil {
		return false, err
	}
	return info.Updated > 0, nil
}

// SetMergeQueueMetricsEmitStatus records the emit status of the patch_completed span for a merge queue patch.
func SetMergeQueueMetricsEmitStatus(ctx context.Context, patchID mgobson.ObjectId, status string) error {
	return UpdateOne(ctx,
		bson.D{{Key: IdKey, Value: patchID}},
		bson.D{{Key: "$set", Value: bson.D{{Key: MergeQueueMetricsEmitStatusKey, Value: status}}}},
	)
}

// SetRemovedFromQueueAt records the time the patch was removed from the merge queue. This is called
// by the cron fallback path to store the GitHub-derived merge time when the destroyed webhook was missed.
func SetRemovedFromQueueAt(ctx context.Context, patchID mgobson.ObjectId, t time.Time) error {
	return UpdateOne(ctx,
		bson.D{{Key: IdKey, Value: patchID}},
		bson.D{{Key: "$set", Value: bson.D{{Key: bsonutil.GetDottedKeyName(GithubMergeDataKey, githubMergeGroupRemovedFromQueueAtKey), Value: t}}}},
	)
}
