package evergreen

import (
	"context"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/evergreen-ci/utility"
	"github.com/mongodb/grip"
	"github.com/pkg/errors"
)

const (
	// User is the generic user representing the Evergreen application as a
	// whole entity. If there's a more specific user performing an operation,
	// prefer to use that instead.
	User              = "mci"
	GithubPatchUser   = "github_pull_request"
	GithubMergeUser   = "github_merge_queue"
	PeriodicBuildUser = "periodic_build_user"
	ParentPatchUser   = "parent_patch"

	HostRunning       = "running"
	HostTerminated    = "terminated"
	HostUninitialized = "initializing"
	// HostBuilding is an intermediate state indicating that the intent host is
	// attempting to create a real host from an intent host, but has not
	// successfully done so yet.
	HostBuilding = "building"
	// HostBuildingFailed is a failure state indicating that an intent host was
	// attempting to create a host but failed during creation. Hosts that fail
	// to build will terminate shortly.
	HostBuildingFailed = "building-failed"
	HostStarting       = "starting"
	HostProvisioning   = "provisioning"
	// HostProvisionFailed is a failure state indicating that a host was
	// successfully created (i.e. requested from the cloud provider) but failed
	// while it was starting up. Hosts that fail to provisoin will terminate
	// shortly.
	HostProvisionFailed = "provision failed"
	HostQuarantined     = "quarantined"
	HostDecommissioned  = "decommissioned"

	HostStopping = "stopping"
	HostStopped  = "stopped"

	HostExternalUserName = "external"

	// Task statuses stored in the database (i.e. (Task).Status):

	// TaskUndispatched indicates either:
	//  1. a task is not scheduled to run (when Task.Activated == false)
	//  2. a task is scheduled to run (when Task.Activated == true)
	TaskUndispatched = "undispatched"

	// TaskDispatched indicates that an agent has received the task, but
	// the agent has not yet told Evergreen that it's running the task
	TaskDispatched = "dispatched"

	// TaskStarted indicates a task is running on an agent.
	TaskStarted = "started"

	// The task statuses below indicate that a task has finished.
	// TaskSucceeded indicates that the task has finished and is successful.
	TaskSucceeded = "success"

	// TaskFailed indicates that the task has finished and failed. This
	// encompasses any task failure, regardless of the specific failure reason
	// which can be found in the task end details.
	TaskFailed = "failed"

	// Task statuses used for the UI or other special-case purposes:

	// TaskUnscheduled indicates that the task is undispatched and is not
	// scheduled to eventually run. This is a display status, so it's only used
	// in the UI.
	TaskUnscheduled = "unscheduled"
	// TaskInactive is a deprecated legacy status that used to mean that the
	// task was not scheduled to run. This is equivalent to the TaskUnscheduled
	// display status. These are not stored in the task status (although they
	// used to be for very old tasks) but may be still used in some outdated
	// pieces of code.
	TaskInactive = "inactive"

	// TaskWillRun indicates that the task is scheduled to eventually run,
	// unless one of its dependencies becomes unattainable. This is a display
	// status, so it's only used in the UI.
	TaskWillRun = "will-run"

	// All other task failure reasons other than TaskFailed are display
	// statuses, so they're only used in the UI. These are not stored in the
	// task status (although they used to be for very old tasks).
	TaskSystemFailed = "system-failed"
	TaskTestTimedOut = "test-timed-out"
	TaskSetupFailed  = "setup-failed"

	// TaskAborted indicates that the task was aborted while it was running.
	TaskAborted = "aborted"

	// TaskStatusBlocked indicates that the task cannot run because it is
	// blocked by an unattainable dependency. This is a display status, so it's
	// only used in the UI.
	TaskStatusBlocked = "blocked"

	// TaskKnownIssue indicates that the task has failed and is being tracked by
	// a linked issue in the task annotations. This is a display status, so it's
	// only used in the UI.
	TaskKnownIssue = "known-issue"

	// TaskAll is not a status, but rather a UI filter indicating that it should
	// select all tasks regardless of their status.
	TaskAll = "all"

	// Task Command Types
	CommandTypeTest   = "test"
	CommandTypeSystem = "system"
	CommandTypeSetup  = "setup"

	// Task descriptions
	//
	// TaskDescriptionHeartbeat indicates that a task failed because it did not
	// send a heartbeat while it was running. Tasks are expected to send
	// periodic heartbeats back to the app server indicating the task is still
	// actively running, or else they are considered stale.
	TaskDescriptionHeartbeat = "heartbeat"
	// TaskDescriptionStranded indicates that a task failed because its
	// underlying runtime environment (i.e. container or host) encountered an
	// issue. For example, if a host is terminated while the task is still
	// running, the task is considered stranded.
	TaskDescriptionStranded = "stranded"
	// TaskDescriptionNoResults indicates that a task failed because it did not
	// post any test results.
	TaskDescriptionNoResults = "expected test results, but none attached"
	// TaskDescriptionResultsFailed indicates that a task failed because the
	// test results contained a failure.
	TaskDescriptionResultsFailed = "test results contained failing test"
	// TaskDescriptionAborted indicates that the reason a task failed is specifically
	// because it was manually aborted.
	TaskDescriptionAborted = "aborted"

	// Task Statuses that are only used by the UI, event log  and tests
	// (these may be used in old tasks as actual task statuses rather than just
	// task display statuses).
	TaskSystemUnresponse = "system-unresponsive"
	TaskSystemTimedOut   = "system-timed-out"
	TaskTimedOut         = "task-timed-out"

	TestFailedStatus         = "fail"
	TestSilentlyFailedStatus = "silentfail"
	TestSkippedStatus        = "skip"
	TestSucceededStatus      = "pass"
	TestTimedOutStatus       = "timeout"

	BuildStarted   = "started"
	BuildCreated   = "created"
	BuildFailed    = "failed"
	BuildSucceeded = "success"

	VersionStarted   = "started"
	VersionCreated   = "created"
	VersionFailed    = "failed"
	VersionSucceeded = "success"
	// VersionAborted is a display status only and not stored in the DB
	VersionAborted = "aborted"

	PushLogPushing = "pushing"
	PushLogSuccess = "success"

	HostTypeStatic = "static"

	// MaxAutomaticRestarts is the maximum number of automatic restarts allowed for a task
	MaxAutomaticRestarts = 1

	// MaxTaskDispatchAttempts is the maximum number of times a task can be
	// dispatched before it is considered to be in a bad state.
	MaxTaskDispatchAttempts = 5

	// maximum task priority
	MaxTaskPriority = 100

	DisabledTaskPriority = int64(-1)

	// if a patch has NumTasksForLargePatch number of tasks or greater, we log to splunk for investigation
	NumTasksForLargePatch = 10000

	DefaultEvergreenConfig = ".evergreen.yml"

	// Env vars
	EvergreenHome           = "EVGHOME"
	MongodbURL              = "MONGO_URL"
	SharedMongoURL          = "SHARED_MONGO_URL"
	MongoAWSAuthEnabled     = "MONGO_AWS_AUTH"
	MongoOIDCAuthEnabled    = "MONGO_OIDC_AUTH"
	MongoOIDCTokenFile      = "MONGO_OIDC_TOKEN_FILE"
	EvergreenVersionID      = "EVG_VERSION_ID"
	EvergreenClientS3Bucket = "EVG_CLIENT_S3_BUCKET"
	TraceEndpoint           = "TRACE_ENDPOINT"
	SettingsOverride        = "SETTINGS_OVERRIDE"

	// localLoggingOverride is a special log path indicating that the app server
	// should attempt to log to systemd if available, and otherwise fall back to
	// logging to stdout.
	localLoggingOverride = "LOCAL"
	// standardOutputLoggingOverride is a special log path indicating that the
	// app server should log to stdout.
	standardOutputLoggingOverride = "STDOUT"
	// disableLocalLoggingEnvVar is an environment variable to disable all local application logging
	// besides for fallback logging to stderr.
	disableLocalLoggingEnvVar = "DISABLE_LOCAL_LOGGING"

	// APIServerTaskActivator represents Evergreen's internal API activator
	APIServerTaskActivator = "apiserver"
	// StepbackTaskActivator represents the activator for tasks activated
	// due to stepback.
	StepbackTaskActivator = "stepback"
	// CheckBlockedTasksActivator represents the activator for task deactivated
	// by the check blocked tasks job.
	CheckBlockedTasksActivator = "check-blocked-tasks-job-activator"
	// BuildActivator represents the activator for builds that have been
	// activated.
	BuildActivator = "build-activator"
	// ElapsedBuildActivator represents the activator for batch time builds
	// that have their batchtimes elapsed.
	ElapsedBuildActivator = "elapsed-build-activator"
	// ElapsedTaskActivator represents the activator for batch time tasks
	// that have their batchtimes elapsed.
	ElapsedTaskActivator = "elapsed-task-activator"
	// GenerateTasksActivator represents the activator for tasks that have been
	// generated by a task generator.
	GenerateTasksActivator = "generate-tasks-activator"
	// AutoRestartActivator represents the activator for tasks that have been
	// automatically restarted via the retry_on_failure command flag.
	AutoRestartActivator = "automatic_restart"

	// UnderwaterTaskUnscheduler is the caller associated with unscheduling
	// and disabling tasks older than the task.UnschedulableThreshold from
	// their distro queue.
	UnderwaterTaskUnscheduler = "underwater-task-unscheduler"

	// OversizedQueueUnscheduler is the caller associated with unscheduling
	// patch tasks in long task queues.
	OversizedQueueUnscheduler = "oversized-queue-unscheduler"

	RestRoutePrefix = "rest"
	APIRoutePrefix  = "api"

	APIRoutePrefixV2 = "/rest/v2"

	AgentMonitorTag = "agent-monitor"
	HostFetchTag    = "host-fetch"

	HostIDEnvVar      = "HOST_ID"
	SetupSecretEnvVar = "SETUP_SECRET"

	DegradedLoggingPercent = 10

	SetupScriptName               = "setup.sh"
	TempSetupScriptName           = "setup-temp.sh"
	PowerShellSetupScriptName     = "setup.ps1"
	PowerShellTempSetupScriptName = "setup-temp.ps1"

	PlannerVersionTunable = "tunable"

	DispatcherVersionRevisedWithDependencies = "revised-with-dependencies"

	// maximum turnaround we want to maintain for all hosts for a given distro
	MaxDurationPerDistroHost = 30 * time.Minute

	// Spawn hosts
	SpawnHostExpireDays              = 30
	HostExpireDays                   = 1
	ExpireOnFormat                   = "2006-01-02"
	DefaultMaxSpawnHostsPerUser      = 3
	DefaultSpawnHostExpiration       = 24 * time.Hour
	SpawnHostRespawns                = 2
	SpawnHostNoExpirationDuration    = 7 * 24 * time.Hour
	MaxVolumeExpirationDurationHours = 24 * time.Hour * 14
	UnattachedVolumeExpiration       = 24 * time.Hour * 30
	DefaultMaxVolumeSizePerUser      = 500
	DefaultUnexpirableHostsPerUser   = 1
	DefaultUnexpirableVolumesPerUser = 1
	DefaultSleepScheduleTimeZone     = "America/New_York"

	// host resource tag names
	TagName              = "name"
	TagDistro            = "distro"
	TagEvergreenService  = "evergreen-service"
	TagUsername          = "username"
	TagOwner             = "owner"
	TagMode              = "mode"
	TagStartTime         = "start-time"
	TagExpireOn          = "expire-on"
	TagAllowRemoteAccess = "AllowRemoteAccess"
	TagIsDebug           = "IsDebug"
	TagHostName          = "host-name"
	TagTaskID            = "task-id"
	TagTaskExecution     = "task-execution"
	TagBuildID           = "build-id"
	TagProject           = "project"
	TagMongoDBOwner      = "mongodb-owner"
	TagMongoDBEnv        = "mongodb-env"

	FinderVersionLegacy    = "legacy"
	FinderVersionParallel  = "parallel"
	FinderVersionPipeline  = "pipeline"
	FinderVersionAlternate = "alternate"

	HostAllocatorUtilization = "utilization"

	HostAllocatorRoundDown    = "round-down"
	HostAllocatorRoundUp      = "round-up"
	HostAllocatorRoundDefault = ""

	HostAllocatorWaitsOverThreshFeedback = "waits-over-thresh-feedback"
	HostAllocatorNoFeedback              = "no-feedback"
	HostAllocatorUseDefaultFeedback      = ""

	HostsOverallocatedTerminate  = "terminate-hosts-when-overallocated"
	HostsOverallocatedIgnore     = "no-terminations-when-overallocated"
	HostsOverallocatedUseDefault = ""

	// CommitQueueAlias and GithubPRAlias are special aliases to specify variants and tasks for the merge queue and GitHub PR patches
	CommitQueueAlias  = "__commit_queue"
	GithubPRAlias     = "__github"
	GithubChecksAlias = "__github_checks"
	GitTagAlias       = "__git_tag"

	DefaultJasperPort = 2385

	GithubAppPrivateKey = "github_app_key"
	GithubKnownHosts    = "github_known_hosts"
	GithubCheckRun      = "github_check_run"

	// GitHubRetryAttempts is the github client maximum number of attempts.
	GitHubRetryAttempts = 3
	// GitHubRetryMinDelay is the github client's minimum amount of delay before attempting another request.
	GithubRetryMinDelay = time.Second

	VSCodePort = 2021

	DefaultShutdownWaitSeconds = 10

	// HeartbeatTimeoutThreshold is the timeout for how long a task can run without sending
	// a heartbeat
	HeartbeatTimeoutThreshold = 7 * time.Minute

	// MaxTeardownGroupThreshold specifies the duration after which the host should no longer continue
	// to tear down a task group. This is set one minute longer than the agent's maxTeardownGroupTimeout.
	MaxTeardownGroupThreshold = 4 * time.Minute

	SaveGenerateTasksError          = "error saving config in `generate.tasks`"
	TasksAlreadyGeneratedError      = "generator already ran and generated tasks"
	KeyTooLargeToIndexError         = "key too large to index"
	InvalidDivideInputError         = "$divide only supports numeric types"
	FetchingTaskDataUnfinishedError = "fetching task data not finished"
	DistroNotFoundForTaskError      = "distro not found"

	// ContainerHealthDashboard is the name of the Splunk dashboard that displays
	// charts relating to the health of container tasks.
	ContainerHealthDashboard = "container task health dashboard"

	// PRTasksRunningDescription is the description for a GitHub PR status
	// indicating that there are still running tasks.
	PRTasksRunningDescription = "tasks are running"

	// ResmokeRenderingType is name used for the resmoke rendering type when rendering logs.
	ResmokeRenderingType = "resmoke"

	// RedactedValue is the value that is shown in the REST API and UI for redacted values.
	RedactedValue       = "{REDACTED}"
	RedactedAfterValue  = "{REDACTED_AFTER}"
	RedactedBeforeValue = "{REDACTED_BEFORE}"

	// PresignMinimumValidTime is the minimum amount of time that a presigned URL
	// should be valid for.
	PresignMinimumValidTime = 15 * time.Minute

	// PresignCredentialsLifetime is the minimum remaining validity for reusing assumed-role credentials when presigning instead of reassuming the role.
	PresignCredentialsLifetime = 5 * time.Minute

	// HighExecTimeoutThreshold is the exec timeout duration above which a task
	// has an unusually long timeout and warrants alerting.
	HighExecTimeoutThreshold = 72 * time.Hour

	// MaxVirtualTaskBatchSize is the maximum number of virtual tasks that can be
	// prepared or push-completed in a single request.
	MaxVirtualTaskBatchSize = 100
)

var TestFailureStatuses = []string{
	TestFailedStatus,
	TestSilentlyFailedStatus,
}

var TaskStatuses = []string{
	TaskStarted,
	TaskSucceeded,
	TaskFailed,
	TaskSystemFailed,
	TaskTestTimedOut,
	TaskSetupFailed,
	TaskAborted,
	TaskStatusBlocked,
	TaskKnownIssue,
	TaskSystemUnresponse,
	TaskSystemTimedOut,
	TaskTimedOut,
	TaskWillRun,
	TaskUnscheduled,
	TaskUndispatched,
	TaskDispatched,
}

// TaskSystemFailureStatuses contains only system failure statuses used by the UI and event logs.
var TaskSystemFailureStatuses = []string{
	TaskSystemFailed,
	TaskSystemUnresponse,
	TaskSystemTimedOut,
}

var InternalAliases = []string{
	CommitQueueAlias,
	GithubPRAlias,
	GithubChecksAlias,
	GitTagAlias,
}

// TaskNonGenericFailureStatuses represents some kind of specific abnormal
// failure mode. These are display statuses used in the UI.
var TaskNonGenericFailureStatuses = []string{
	TaskTimedOut,
	TaskSystemFailed,
	TaskTestTimedOut,
	TaskSetupFailed,
	TaskSystemUnresponse,
	TaskSystemTimedOut,
}

// TaskFailureStatuses represent all the ways that a completed task can fail,
// inclusive of display statuses such as system failures.
var TaskFailureStatuses = append([]string{TaskFailed}, TaskNonGenericFailureStatuses...)

var TaskUnstartedStatuses = []string{
	TaskInactive,
	TaskUndispatched,
}

func IsUnstartedTaskStatus(status string) bool {
	return slices.Contains(TaskUnstartedStatuses, status)
}

func IsFinishedTaskStatus(status string) bool {
	if status == TaskSucceeded ||
		IsFailedTaskStatus(status) {
		return true
	}

	return false
}

func IsFailedTaskStatus(status string) bool {
	return slices.Contains(TaskFailureStatuses, status)
}

func IsValidTaskEndStatus(status string) bool {
	return status == TaskSucceeded || status == TaskFailed
}

func IsFinishedBuildStatus(status string) bool {
	return status == BuildFailed || status == BuildSucceeded
}

// IsFinishedVersionStatus returns true if the version or patch is true.
func IsFinishedVersionStatus(status string) bool {
	return status == VersionFailed || status == VersionSucceeded
}

type ModificationAction string

// ModifySpawnHostSource determines the originating source of a spawn host
// modification.
type ModifySpawnHostSource string

const (
	// ModifySpawnHostManual means the spawn host is being modified manually
	// because a user requested it.
	ModifySpawnHostManual ModifySpawnHostSource = "manual"
	// ModifySpawnHostManual means the spawn host is being modified by the
	// automatic sleep schedule.
	ModifySpawnHostSleepSchedule ModifySpawnHostSource = "sleep_schedule"
	// ModifySpawnHostProjectSettings means the spawn host is being terminated
	// because the project settings changed to disable debug hosts.
	ModifySpawnHostProjectSettings ModifySpawnHostSource = "project_settings"
)

// Common Otel constants and attribute keys
const (
	PackageName = "github.com/evergreen-ci/evergreen"

	OtelAttributeMaxLength = 10000
	// task otel span name and attributes
	TaskIDOtelAttribute                         = "evergreen.task.id"
	TaskNameOtelAttribute                       = "evergreen.task.name"
	TaskExecutionOtelAttribute                  = "evergreen.task.execution"
	TaskStatusOtelAttribute                     = "evergreen.task.status"
	TaskDisplayStatusOtelAttribute              = "evergreen.task.display_status"
	TaskFailureTypeOtelAttribute                = "evergreen.task.failure_type"
	TaskFailingCommandOtelAttribute             = "evergreen.task.failing_command"
	TaskDescriptionOtelAttribute                = "evergreen.task.description"
	TaskTagsOtelAttribute                       = "evergreen.task.tags"
	TaskActivatedTimeOtelAttribute              = "evergreen.task.activated_time"
	TaskDependenciesMetTimeOtelAttribute        = "evergreen.task.dependencies_met_time"
	TaskIngestTimeOtelAttribute                 = "evergreen.task.ingest_time"
	TaskOnDemandCostOtelAttribute               = "evergreen.task.on_demand_cost"
	TaskAdjustedCostOtelAttribute               = "evergreen.task.adjusted_cost"
	TaskCompletedOtelSpanName                   = "task.completed"
	TaskGroupOtelAttribute                      = "evergreen.task.task_group"
	TaskGroupMaxHostsOtelAttribute              = "evergreen.task.task_group_max_hosts"
	TaskVariantOtelAttribute                    = "evergreen.task.variant"
	TaskTimeWaitingForSchedulingMsOtelAttribute = "evergreen.task.time_waiting_for_scheduling_ms"
	TaskTimeWaitingForDepsMsOtelAttribute       = "evergreen.task.time_waiting_for_dependencies_ms"
	TaskTimeWaitingInQueueMsOtelAttribute       = "evergreen.task.time_waiting_in_queue_ms"
	TaskDurationMsOtelAttribute                 = "evergreen.task.duration_ms"

	// EBS cost otel attributes — task-level (throughput)
	TaskEBSOnDemandThroughputCostOtelAttribute = "evergreen.task.cost.ebs.on_demand_throughput_cost"
	TaskEBSAdjustedThroughputCostOtelAttribute = "evergreen.task.cost.ebs.adjusted_throughput_cost"
	// EBS cost otel attributes — task-level (storage)
	TaskEBSOnDemandStorageCostOtelAttribute = "evergreen.task.cost.ebs.on_demand_storage_cost"
	TaskEBSAdjustedStorageCostOtelAttribute = "evergreen.task.cost.ebs.adjusted_storage_cost"

	// S3 cost tracking otel span name and span-level identity attributes
	S3CostTrackingOtelSpanName        = "s3-cost-tracking"
	TaskS3CostTaskStatusOtelAttribute = "evergreen.task.s3_cost.task_status"

	// S3 cost tracking otel attributes — task-level artifact aggregates
	TaskS3ArtifactPutRequestsOtelAttribute         = "evergreen.task.s3_cost.artifact_put_requests"
	TaskS3ArtifactUploadBytesOtelAttribute         = "evergreen.task.s3_cost.artifact_upload_bytes"
	TaskS3ArtifactCountOtelAttribute               = "evergreen.task.s3_cost.artifact_count"
	TaskOnDemandS3ArtifactPutCostOtelAttribute     = "evergreen.task.s3_cost.on_demand_artifact_put_cost"
	TaskAdjustedS3ArtifactPutCostOtelAttribute     = "evergreen.task.s3_cost.adjusted_artifact_put_cost"
	TaskOnDemandS3ArtifactStorageCostOtelAttribute = "evergreen.task.s3_cost.on_demand_artifact_storage_cost"
	TaskAdjustedS3ArtifactStorageCostOtelAttribute = "evergreen.task.s3_cost.adjusted_artifact_storage_cost"

	// S3 cost tracking otel attributes — task-level artifact per-file statistics
	TaskS3ArtifactAvgFilePutCostOtelAttribute         = "evergreen.task.s3_cost.artifact_avg_file_put_cost"
	TaskS3ArtifactWithMaxPutRequestsCostOtelAttribute = "evergreen.task.s3_cost.artifact_with_max_put_requests_cost"
	TaskS3ArtifactWithMinPutRequestsCostOtelAttribute = "evergreen.task.s3_cost.artifact_with_min_put_requests_cost"
	TaskS3ArtifactMaxPutRequestsPerFileOtelAttribute  = "evergreen.task.s3_cost.artifact_max_put_requests_per_file"
	TaskS3ArtifactMinPutRequestsPerFileOtelAttribute  = "evergreen.task.s3_cost.artifact_min_put_requests_per_file"

	// S3 cost tracking otel attributes — task-level log aggregates
	TaskS3LogPutRequestsOtelAttribute         = "evergreen.task.s3_cost.log_put_requests"
	TaskS3LogUploadBytesOtelAttribute         = "evergreen.task.s3_cost.log_upload_bytes"
	TaskOnDemandS3LogPutCostOtelAttribute     = "evergreen.task.s3_cost.on_demand_log_put_cost"
	TaskAdjustedS3LogPutCostOtelAttribute     = "evergreen.task.s3_cost.adjusted_log_put_cost"
	TaskOnDemandS3LogStorageCostOtelAttribute = "evergreen.task.s3_cost.on_demand_log_storage_cost"
	TaskAdjustedS3LogStorageCostOtelAttribute = "evergreen.task.s3_cost.adjusted_log_storage_cost"

	// S3 cost tracking otel attributes — task-level per-log-type breakdowns
	TaskS3LogTaskBytesOtelAttribute         = "evergreen.task.s3_cost.log_task_bytes"
	TaskS3LogTaskPutRequestsOtelAttribute   = "evergreen.task.s3_cost.log_task_put_requests"
	TaskS3LogAgentBytesOtelAttribute        = "evergreen.task.s3_cost.log_agent_bytes"
	TaskS3LogAgentPutRequestsOtelAttribute  = "evergreen.task.s3_cost.log_agent_put_requests"
	TaskS3LogSystemBytesOtelAttribute       = "evergreen.task.s3_cost.log_system_bytes"
	TaskS3LogSystemPutRequestsOtelAttribute = "evergreen.task.s3_cost.log_system_put_requests"
	TaskS3LogTestBytesOtelAttribute         = "evergreen.task.s3_cost.log_test_bytes"
	TaskS3LogTestPutRequestsOtelAttribute   = "evergreen.task.s3_cost.log_test_put_requests"

	// display task otel attributes
	DisplayTaskIDOtelAttribute   = "evergreen.display_task.id"
	DisplayTaskNameOtelAttribute = "evergreen.display_task.name"

	// MonitoredWorkloadTag marks tasks whose version makespan is published to
	// Honeycomb on version completion.
	MonitoredWorkloadTag = "monitored_workload"

	// version otel attributes
	VersionIDOtelAttribute                               = "evergreen.version.id"
	VersionRequesterOtelAttribute                        = "evergreen.version.requester"
	VersionStatusOtelAttribute                           = "evergreen.version.status"
	VersionCreateTimeOtelAttribute                       = "evergreen.version.create_time"
	VersionStartTimeOtelAttribute                        = "evergreen.version.start_time"
	VersionFinishTimeOtelAttribute                       = "evergreen.version.finish_time"
	VersionAuthorOtelAttribute                           = "evergreen.version.author"
	VersionBranchOtelAttribute                           = "evergreen.version.branch"
	VersionHighestExecutionTaskOtelAttribute             = "evergreen.version.highest_execution_task"
	VersionMakespanSecondsOtelAttribute                  = "evergreen.version.makespan_seconds"
	VersionMonitoredWorkloadMakespanSecondsOtelAttribute = "evergreen.version.monitored_workload_makespan_seconds"
	VersionTimeTakenSecondsOtelAttribute                 = "evergreen.version.time_taken_seconds"
	VersionPRNumOtelAttribute                            = "evergreen.version.pr_num"
	VersionDescriptionOtelAttribute                      = "evergreen.version.description"
	VersionOnDemandCostOtelAttribute                     = "evergreen.version.on_demand_cost"
	VersionAdjustedCostOtelAttribute                     = "evergreen.version.adjusted_cost"
	VersionPredictedOnDemandCostOtelAttribute            = "evergreen.version.predicted_on_demand_cost"
	VersionPredictedAdjustedCostOtelAttribute            = "evergreen.version.predicted_adjusted_cost"
	// VersionTotalAdjustedCostOtelAttribute and VersionPredictedTotalAdjustedCostOtelAttribute are pre-summed
	// totals of all adjusted cost components, matching the total the UI displays for the version.
	VersionTotalAdjustedCostOtelAttribute          = "evergreen.version.total_adjusted_cost"
	VersionPredictedTotalAdjustedCostOtelAttribute = "evergreen.version.predicted_total_adjusted_cost"
	// VersionChildPatchesAdjustedCostOtelAttribute is the summed adjusted cost of the version's child patches,
	// kept separate from the version's own total.
	VersionChildPatchesAdjustedCostOtelAttribute = "evergreen.version.child_patches_adjusted_cost"
	VersionParentPatchIDOtelAttribute            = "evergreen.version.parent_patch_id"

	// EBS cost otel attributes — version-level (throughput)
	VersionEBSOnDemandThroughputCostOtelAttribute = "evergreen.version.cost.ebs.on_demand_throughput_cost"
	VersionEBSAdjustedThroughputCostOtelAttribute = "evergreen.version.cost.ebs.adjusted_throughput_cost"
	// EBS cost otel attributes — version-level (storage)
	VersionEBSOnDemandStorageCostOtelAttribute = "evergreen.version.cost.ebs.on_demand_storage_cost"
	VersionEBSAdjustedStorageCostOtelAttribute = "evergreen.version.cost.ebs.adjusted_storage_cost"

	// S3 cost tracking otel attributes — version-level artifact aggregates
	VersionS3ArtifactPutRequestsOtelAttribute         = "evergreen.version.s3_cost.artifact_put_requests"
	VersionS3ArtifactUploadBytesOtelAttribute         = "evergreen.version.s3_cost.artifact_upload_bytes"
	VersionS3ArtifactCountOtelAttribute               = "evergreen.version.s3_cost.artifact_count"
	VersionOnDemandS3ArtifactPutCostOtelAttribute     = "evergreen.version.s3_cost.on_demand_artifact_put_cost"
	VersionAdjustedS3ArtifactPutCostOtelAttribute     = "evergreen.version.s3_cost.adjusted_artifact_put_cost"
	VersionOnDemandS3ArtifactStorageCostOtelAttribute = "evergreen.version.s3_cost.on_demand_artifact_storage_cost"
	VersionAdjustedS3ArtifactStorageCostOtelAttribute = "evergreen.version.s3_cost.adjusted_artifact_storage_cost"

	// S3 cost tracking otel attributes — version-level artifact per-file statistics
	VersionS3ArtifactAvgFilePutCostOtelAttribute = "evergreen.version.s3_cost.artifact_avg_file_put_cost"

	// S3 cost tracking otel attributes — version-level log aggregates
	VersionS3LogPutRequestsOtelAttribute         = "evergreen.version.s3_cost.log_put_requests"
	VersionS3LogUploadBytesOtelAttribute         = "evergreen.version.s3_cost.log_upload_bytes"
	VersionOnDemandS3LogPutCostOtelAttribute     = "evergreen.version.s3_cost.on_demand_log_put_cost"
	VersionAdjustedS3LogPutCostOtelAttribute     = "evergreen.version.s3_cost.adjusted_log_put_cost"
	VersionOnDemandS3LogStorageCostOtelAttribute = "evergreen.version.s3_cost.on_demand_log_storage_cost"
	VersionAdjustedS3LogStorageCostOtelAttribute = "evergreen.version.s3_cost.adjusted_log_storage_cost"
	VersionAdjustedEngFlowCostOtelAttribute      = "evergreen.version.engflow_cost.adjusted_cost"

	// patch otel attributes
	PatchIsReconfiguredOtelAttribute = "evergreen.patch.is_reconfigured"
	PatchIDOtelAttribute             = "evergreen.patch.id"
	PatchIsFinalizeOtelAttribute     = "evergreen.patch.is_finalize"
	PatchIsGithubPROtelAttribute     = "evergreen.patch.is_github_pr"
	PatchNumBuildsOtelAttribute      = "evergreen.patch.num_builds"
	PatchNumTasksOtelAttribute       = "evergreen.patch.num_tasks"

	// build otel attributes
	BuildIDOtelAttribute   = "evergreen.build.id"
	BuildNameOtelAttribute = "evergreen.build.name"

	ProjectIdentifierOtelAttribute = "evergreen.project.identifier"
	ProjectOrgOtelAttribute        = "evergreen.project.org"
	ProjectRepoOtelAttribute       = "evergreen.project.repo"
	ProjectIDOtelAttribute         = "evergreen.project.id"
	RepoRefIDOtelAttribute         = "evergreen.project.repo_ref_id"
	DistroIDOtelAttribute          = "evergreen.distro.id"
	DistroProviderOtelAttribute    = "evergreen.distro.provider"
	HostIDOtelAttribute            = "evergreen.host.id"
	HostnameOtelAttribute          = "evergreen.host.hostname"
	HostStartedByOtelAttribute     = "evergreen.host.started_by"
	HostNoExpirationOtelAttribute  = "evergreen.host.no_expiration"
	HostInstanceTypeOtelAttribute  = "evergreen.host.instance_type"
	GraphQLAIAgentOtelAttribute    = "evergreen.graphql.ai_agent"
	AggregationNameOtelAttribute   = "db.aggregationName"

	GraphQLDeprecatedFieldsOtelAttribute = "evergreen.graphql.deprecated_fields"

	// HTTP request otel attributes.
	HTTPClientAuthOtelAttribute  = "evergreen.http.client_auth"
	HTTPCLIVersionOtelAttribute  = "evergreen.http.cli_version"
	HTTPUserOnlyAPIOtelAttribute = "evergreen.http.user.only_api"

	// artifact presigning otel span names and attributes
	ArtifactPresignOtelSpanName                 = "artifact.presign"
	ArtifactSignOtelSpanName                    = "artifact.sign"
	ArtifactCredentialsLoadOtelSpanName         = "artifact.credentials.load"
	ArtifactPresignBucketOtelAttribute          = "evergreen.artifact.presign.bucket"
	ArtifactPresignRegionOtelAttribute          = "evergreen.artifact.presign.region"
	ArtifactPresignDurationSecondsOtelAttribute = "evergreen.artifact.presign.duration_seconds"
	ArtifactPresignCredsSourceOtelAttribute     = "evergreen.artifact.presign.creds_source"
	ArtifactSignStatusCodeOtelAttribute         = "evergreen.artifact.sign.status_code"
	ArtifactPresignRequestedModeOtelAttribute   = "evergreen.artifact.presign.requested_mode"
	ArtifactPresignModeOtelAttribute            = "evergreen.artifact.presign.mode"
	ArtifactPresignFallbackReasonOtelAttribute  = "evergreen.artifact.presign.fallback_reason"
)

const (
	RestartAction     ModificationAction = "restart"
	SetActiveAction   ModificationAction = "set_active"
	SetPriorityAction ModificationAction = "set_priority"
)

// Constants for Evergreen package names (including legacy ones).
const (
	UIPackage      = "EVERGREEN_UI"
	RESTV2Package  = "EVERGREEN_REST_V2"
	MonitorPackage = "EVERGREEN_MONITOR"
)

var UserTriggeredOrigins = []string{
	UIPackage,
	RESTV2Package,
	GithubCheckRun,
}

const (
	AuthTokenCookie      = "mci-token"
	LoginCookieTTL       = 365 * 24 * time.Hour
	TaskHeader           = "Task-Id"
	TaskSecretHeader     = "Task-Secret"
	HostHeader           = "Host-Id"
	HostSecretHeader     = "Host-Secret"
	SetupSecretHeader    = "Setup-Secret"
	ContentTypeHeader    = "Content-Type"
	ContentTypeValue     = "application/json"
	ContentLengthHeader  = "Content-Length"
	APIUserHeader        = "Api-User"
	APIKeyHeader         = "Api-Key"
	SageUserHeader       = "x-authenticated-sage-user"
	AuthorizationHeader  = "Authorization"
	EnvironmentHeader    = "X-Evergreen-Environment"
	CLIVersionHeader     = "X-Evergreen-CLI-Version"
	GraphQLAIAgentHeader = "X-Graphql-Ai-Agent"

	// RefreshGitHubTokenHeader is set to "true" by callers whose installation
	// token GitHub rejected, to mint a new one in place of whatever Evergreen has
	// cached.
	RefreshGitHubTokenHeader = "X-Evergreen-Refresh-GitHub-Token"

	// Rate limiting response headers
	RateLimitLimitHeader            = "X-RateLimit-Limit"             // Hourly request limit for the user.
	RateLimitBurstHeader            = "X-RateLimit-Burst"             // Maximum number of requests that can be made in a short burst.
	RateLimitRemainingHeader        = "X-RateLimit-Remaining"         // Remaining requests in the current window before hitting the limit.
	RateLimitResetHeader            = "X-RateLimit-Reset"             // Absolute Unix timestamp (seconds) at which the window resets.
	RateLimitExceededHeader         = "X-RateLimit-Exceeded"          // Set in warn-only mode (request still served) and on a 429.
	RetryAfterHeader                = "Retry-After"                   // Standard HTTP header (RFC 9110), a delta in seconds, set alongside a 429.
	GraphQLComplexityHeader         = "X-GraphQL-Complexity"          // Computed complexity score of the query.
	GraphQLComplexityExceededHeader = "X-GraphQL-Complexity-Exceeded" // Set in warn-only mode and on rejection.
)

const (
	// CredentialsCollection is the collection containing TLS credentials to
	// connect to a Jasper service running on a host.
	CredentialsCollection = "credentials"
	// CAName is the name of the root CA for the TLS credentials.
	CAName = "evergreen"
)

// Constants related to cloud providers and provider-specific settings.
const (
	ProviderNameEc2Fleet   = "ec2-fleet"
	ProviderNameDocker     = "docker"
	ProviderNameDockerMock = "docker-mock"
	ProviderNameStatic     = "static"
	ProviderNameMock       = "mock"

	// DefaultEC2Region is the default region where hosts should be spawned and
	// general Evergreen operations occur in AWS if no particular region is
	// specified.
	DefaultEC2Region = "us-east-1"
	// VolumeTypeGp3 is the AWS EBS gp3 volume type.
	VolumeTypeGp3 = "gp3"
	// DefaultEBSType is Amazon's default EBS type.
	DefaultEBSType = VolumeTypeGp3
	// DefaultEBSAvailabilityZone is the default availability zone for EBS
	// volumes. This may be a temporary default.
	DefaultEBSAvailabilityZone = "us-east-1a"
)

// IsEc2Provider returns true if the provider is ec2.
func IsEc2Provider(provider string) bool {
	return provider == ProviderNameEc2Fleet
}

// IsDockerProvider returns true if the provider is docker.
func IsDockerProvider(provider string) bool {
	return provider == ProviderNameDocker ||
		provider == ProviderNameDockerMock
}

// EC2Tenancy represents the physical hardware tenancy for EC2 hosts.
type EC2Tenancy string

const (
	EC2TenancyDefault   EC2Tenancy = "default"
	EC2TenancyDedicated EC2Tenancy = "dedicated"
)

// ValidEC2Tenancies represents valid EC2 tenancy values.
var ValidEC2Tenancies = []EC2Tenancy{EC2TenancyDefault, EC2TenancyDedicated}

// IsValidEC2Tenancy returns if the given EC2 tenancy is valid.
func IsValidEC2Tenancy(tenancy EC2Tenancy) bool {
	return len(utility.FilterSlice(ValidEC2Tenancies, func(t EC2Tenancy) bool { return t == tenancy })) > 0
}

var (
	// ProviderSpawnable includes all cloud provider types where hosts can be
	// dynamically created and terminated according to need. This has no
	// relation to spawn hosts.
	ProviderSpawnable = []string{
		ProviderNameEc2Fleet,
		ProviderNameMock,
		ProviderNameDocker,
	}

	// ProviderUserSpawnable includes all cloud provider types where a user can
	// request a dynamically created host for purposes such as host.create and
	// spawn hosts.
	ProviderUserSpawnable = []string{
		ProviderNameEc2Fleet,
	}

	ProviderContainer = []string{
		ProviderNameDocker,
	}
)

const (
	DefaultDatabaseURL       = "mongodb://localhost:27017"
	DefaultDatabaseName      = "mci"
	DefaultDatabaseWriteMode = "majority"
	DefaultDatabaseReadMode  = "majority"

	DefaultAmboyDatabaseURL = "mongodb://localhost:27017"
	DefaultCedarDatabaseURL = "mongodb://localhost:27017"

	// version requester types
	PatchVersionRequester       = "patch_request"
	GithubPRRequester           = "github_pull_request"
	GitTagRequester             = "git_tag_request"
	RepotrackerVersionRequester = "gitter_request"
	TriggerRequester            = "trigger_request"
	AdHocRequester              = "ad_hoc"               // periodic build
	GithubMergeRequester        = "github_merge_request" // GitHub merge queue
	DebugRequester              = "debug_request"        // for debug spawn hosts
)

// ProjectTriggerLevelPush is the trigger type of versions created by push level
// project triggers.
const ProjectTriggerLevelPush = "push"

// Constants related to requester types.

var (
	// SystemVersionRequesterTypes contain non-patch requesters that are created by the Evergreen system, i.e. configs and patch files are unchanged by author.
	SystemVersionRequesterTypes = []string{
		RepotrackerVersionRequester,
		TriggerRequester,
		GitTagRequester,
		AdHocRequester,
	}
	AllRequesterTypes = []string{
		PatchVersionRequester,
		GithubPRRequester,
		GitTagRequester,
		RepotrackerVersionRequester,
		TriggerRequester,
		AdHocRequester,
		GithubMergeRequester,
		DebugRequester,
	}
)

// UserRequester represents the allowed user-facing requester types.
type UserRequester string

// Validate checks that the user-facing requester type is valid.
func (r UserRequester) Validate() error {
	if !slices.Contains(AllRequesterTypes, UserRequesterToInternalRequester(r)) {
		return errors.Errorf("invalid user requester '%s'", r)
	}
	return nil
}

const (
	// User-facing requester types. These are equivalent in meaning to the above
	// requesters, but are more user-friendly. These should only be used for
	// user-facing functionality such as YAML configuration and expansions and
	// should be translated into the true internal requester types so they're
	// actually usable.
	PatchVersionUserRequester       UserRequester = "patch"
	GithubPRUserRequester           UserRequester = "github_pr"
	GitTagUserRequester             UserRequester = "github_tag"
	RepotrackerVersionUserRequester UserRequester = "commit"
	TriggerUserRequester            UserRequester = "trigger"
	AdHocUserRequester              UserRequester = "ad_hoc"
	GithubMergeUserRequester        UserRequester = "github_merge_queue"
)

var AllUserRequesterTypes = []UserRequester{
	PatchVersionUserRequester,
	GithubPRUserRequester,
	GitTagUserRequester,
	RepotrackerVersionUserRequester,
	TriggerUserRequester,
	AdHocUserRequester,
	GithubMergeUserRequester,
}

// InternalRequesterToUserRequester translates an internal requester type to a
// user-facing requester type.
func InternalRequesterToUserRequester(requester string) UserRequester {
	switch requester {
	case PatchVersionRequester:
		return PatchVersionUserRequester
	case GithubPRRequester:
		return GithubPRUserRequester
	case GitTagRequester:
		return GitTagUserRequester
	case RepotrackerVersionRequester:
		return RepotrackerVersionUserRequester
	case TriggerRequester:
		return TriggerUserRequester
	case AdHocRequester:
		return AdHocUserRequester
	case GithubMergeRequester:
		return GithubMergeUserRequester
	default:
		return ""
	}
}

// UserRequesterToInternalRequester translates a user-facing requester type to
// its equivalent internal requester type.
func UserRequesterToInternalRequester(requester UserRequester) string {
	switch requester {
	case PatchVersionUserRequester:
		return PatchVersionRequester
	case GithubPRUserRequester:
		return GithubPRRequester
	case GitTagUserRequester:
		return GitTagRequester
	case RepotrackerVersionUserRequester:
		return RepotrackerVersionRequester
	case TriggerUserRequester:
		return TriggerRequester
	case AdHocUserRequester:
		return AdHocRequester
	case GithubMergeUserRequester:
		return GithubMergeRequester
	default:
		return ""
	}
}

// Constants for project command names.
const (
	GenerateTasksCommandName      = "generate.tasks"
	HostCreateCommandName         = "host.create"
	ShellExecCommandName          = "shell.exec"
	AttachResultsCommandName      = "attach.results"
	AttachArtifactsCommandName    = "attach.artifacts"
	AttachXUnitResultsCommandName = "attach.xunit_results"
	CacheRestoreCommandName       = "cache.restore"
	CacheSaveCommandName          = "cache.save"
)

var AttachCommands = []string{
	AttachResultsCommandName,
	AttachArtifactsCommandName,
	AttachXUnitResultsCommandName,
}

type SenderKey int

const (
	// SenderGithubStatus sends messages to GitHub like PR status updates. This
	// sender key logically represents all GitHub senders collectively, of which
	// there is one per GitHub org.
	SenderGithubStatus = SenderKey(iota)
	SenderEvergreenWebhook
	SenderSlack
	SenderJIRAIssue
	SenderJIRAComment
	SenderEmail
	SenderGeneric
)

func (k SenderKey) Validate() error {
	switch k {
	case SenderGithubStatus, SenderEvergreenWebhook, SenderSlack, SenderJIRAComment, SenderJIRAIssue,
		SenderEmail, SenderGeneric:
		return nil
	default:
		return errors.New("invalid sender defined")
	}
}

func (k SenderKey) String() string {
	switch k {
	case SenderGithubStatus:
		return "github-status"
	case SenderEmail:
		return "email"
	case SenderEvergreenWebhook:
		return "webhook"
	case SenderSlack:
		return "slack"
	case SenderJIRAComment:
		return "jira-comment"
	case SenderJIRAIssue:
		return "jira-issue"
	case SenderGeneric:
		return "generic"
	default:
		return "<error:unknown>"
	}
}

const (
	PriorityLevelEmergency = "emergency"
	PriorityLevelAlert     = "alert"
	PriorityLevelCritical  = "critical"
	PriorityLevelError     = "error"
	PriorityLevelWarning   = "warning"
	PriorityLevelNotice    = "notice"
	PriorityLevelInfo      = "info"
	PriorityLevelDebug     = "debug"
	PriorityLevelTrace     = "trace"
)

// Recognized Evergreen agent CPU architectures, which should be in the form
// ${GOOS}_${GOARCH}.
const (
	ArchDarwinAmd64  = "darwin_amd64"
	ArchDarwinArm64  = "darwin_arm64"
	ArchLinuxPpc64le = "linux_ppc64le"
	ArchLinuxS390x   = "linux_s390x"
	ArchLinuxArm64   = "linux_arm64"
	ArchLinuxAmd64   = "linux_amd64"
	ArchWindowsAmd64 = "windows_amd64"
)

// NameTimeFormat is the format in which to log times like instance start time.
const NameTimeFormat = "20060102150405"

var (
	PatchRequesters = []string{
		PatchVersionRequester,
		GithubPRRequester,
		GithubMergeRequester,
	}

	SystemActivators = []string{
		APIServerTaskActivator,
		BuildActivator,
		CheckBlockedTasksActivator,
		ElapsedBuildActivator,
		ElapsedTaskActivator,
		GenerateTasksActivator,
	}

	// UpHostStatus is a list of all host statuses that are considered up.
	UpHostStatus = []string{
		HostRunning,
		HostUninitialized,
		HostBuilding,
		HostStarting,
		HostProvisioning,
		HostProvisionFailed,
		HostStopping,
		HostStopped,
	}

	// StoppableHostStatuses represent all host statuses when it is possible to
	// stop a running host.
	StoppableHostStatuses = []string{
		// If the host is already stopped, stopping it again is a no-op but not
		// an error. It will remain stopped.
		HostStopped,
		// If the host is stopping but somehow gets stuck stopping (e.g. a
		// timeout waiting for it to stop), this is an intermediate state, so it
		// is valid to try stopping it again.
		HostStopping,
		// If the host is running, it can be stopped.
		HostRunning,
	}

	// StoppableHostStatuses represent all host statuses when it is possible to
	// start a stopped host.
	StartableHostStatuses = []string{
		// If the host is stopped, it can be started back up.
		HostStopped,
		// If the host is stopping but somehow gets stuck stopping (e.g. a
		// timeout waiting for it to stop), this is an intermediate state, so it
		// is valid to start it back up.
		HostStopping,
		// If the host is already running, starting it again is a no-op but not
		// an error. It will remain running.
		HostRunning,
	}

	StartedHostStatus = []string{
		HostBuilding,
		HostStarting,
	}

	// ProvisioningHostStatus describes hosts that have started,
	// but have not yet completed the provisioning process.
	ProvisioningHostStatus = []string{
		HostStarting,
		HostProvisioning,
		HostProvisionFailed,
		HostBuilding,
	}

	// DownHostStatus is a list of all host statuses that are considered down.
	DownHostStatus = []string{
		HostTerminated,
		HostQuarantined,
		HostDecommissioned,
	}

	// IsRunningOrWillRunStatuses includes all statuses for active hosts (see
	// ActiveStatus) where the host is either currently running or is making
	// progress towards running.
	IsRunningOrWillRunStatuses = []string{
		HostBuilding,
		HostStarting,
		HostProvisioning,
		HostRunning,
	}

	// ActiveStatuses includes all where the host is alive in the cloud provider
	// or could be alive (e.g. for building hosts, the host is in the process of
	// starting up). Intent hosts have not requested a real host from the cloud
	// provider, so they are omitted.
	ActiveStatuses = []string{
		HostBuilding,
		HostBuildingFailed,
		HostStarting,
		HostProvisioning,
		HostProvisionFailed,
		HostRunning,
		HostStopping,
		HostStopped,
		HostDecommissioned,
		HostQuarantined,
	}

	// SleepScheduleStatuses are all host statuses for which the sleep schedule
	// can take effect. If it's not in one of these states, the sleep schedule
	// does not apply.
	SleepScheduleStatuses = []string{
		HostRunning,
		HostStopped,
		HostStopping,
	}

	// Set of host status values that can be user set via the API
	ValidUserSetHostStatus = []string{
		HostRunning,
		HostTerminated,
		HostQuarantined,
		HostDecommissioned,
	}

	// Set of valid PlannerSettings.Version strings that can be user set via the API
	ValidTaskPlannerVersions = []string{
		PlannerVersionTunable,
	}

	// Set of valid DispatchSettings.Version strings that can be user set via the API
	ValidTaskDispatcherVersions = []string{
		DispatcherVersionRevisedWithDependencies,
	}

	// Set of valid FinderSettings.Version strings that can be user set via the API
	ValidTaskFinderVersions = []string{
		FinderVersionLegacy,
		FinderVersionParallel,
		FinderVersionPipeline,
		FinderVersionAlternate,
	}

	// Set of valid Host Allocators types
	ValidHostAllocators = []string{
		HostAllocatorUtilization,
	}

	ValidHostAllocatorRoundingRules = []string{
		HostAllocatorRoundDown,
		HostAllocatorRoundUp,
		HostAllocatorRoundDefault,
	}

	ValidDefaultHostAllocatorRoundingRules = []string{
		HostAllocatorRoundDown,
		HostAllocatorRoundUp,
	}
	ValidHostAllocatorFeedbackRules = []string{
		HostAllocatorWaitsOverThreshFeedback,
		HostAllocatorNoFeedback,
		HostAllocatorUseDefaultFeedback,
	}

	ValidDefaultHostAllocatorFeedbackRules = []string{
		HostAllocatorWaitsOverThreshFeedback,
		HostAllocatorNoFeedback,
	}

	ValidHostsOverallocatedRules = []string{
		HostsOverallocatedUseDefault,
		HostsOverallocatedIgnore,
		HostsOverallocatedTerminate,
	}

	ValidDefaultHostsOverallocatedRules = []string{
		HostsOverallocatedIgnore,
		HostsOverallocatedTerminate,
	}

	// TaskInProgressStatuses have been picked up by an agent but have not
	// finished running.
	TaskInProgressStatuses = []string{TaskStarted, TaskDispatched}
	// TaskCompletedStatuses are statuses for tasks that have finished running.
	// This does not include task display statuses.
	TaskCompletedStatuses = []string{TaskSucceeded, TaskFailed}
	// TaskUncompletedStatuses are all statuses that do not represent a finished state.
	TaskUncompletedStatuses = []string{
		TaskStarted,
		TaskUndispatched,
		TaskDispatched,
		TaskInactive,
	}

	ValidCommandTypes = []string{CommandTypeSetup, CommandTypeSystem, CommandTypeTest}

	// Map from valid OS/architecture combinations to display names
	ValidArchDisplayNames = map[string]string{
		ArchWindowsAmd64: "Windows 64-bit",
		ArchLinuxPpc64le: "Linux PowerPC 64-bit",
		ArchLinuxS390x:   "Linux zSeries",
		ArchLinuxArm64:   "Linux ARM 64-bit",
		ArchDarwinAmd64:  "OSX 64-bit",
		ArchDarwinArm64:  "OSX ARM 64-bit",
		ArchLinuxAmd64:   "Linux 64-bit",
	}
)

// FindEvergreenHome finds the directory of the EVGHOME environment variable.
func FindEvergreenHome() string {
	// check if env var is set
	root := os.Getenv(EvergreenHome)
	if len(root) > 0 {
		return root
	}

	grip.Errorf(context.Background(), "%s is unset", EvergreenHome)
	return ""
}

// IsSystemActivator returns true when the task activator is Evergreen.
func IsSystemActivator(caller string) bool {
	return slices.Contains(SystemActivators, caller)
}

// AutomatedMechanismPrefix prefixes activation mechanism values for activations
// not initiated by an authenticated user. Usernames that would collide with a
// reserved token are double-prefixed, so no human value equals an automated one.
const AutomatedMechanismPrefix = "evergreen_"

// UnknownActivationMechanism is the activation mechanism for tasks activated
// before mechanisms were tracked.
const UnknownActivationMechanism = AutomatedMechanismPrefix + "unknown"

// automatedMechanismCallers lists callers that act on tasks automatically but
// are not system activators. Callers missing from this list are recorded as if
// they were usernames.
var automatedMechanismCallers = []string{
	StepbackTaskActivator,
	AutoRestartActivator,
	GitTagRequester,
	GithubPatchUser,
	GithubMergeUser,
	PeriodicBuildUser,
	ParentPatchUser,
	OversizedQueueUnscheduler,
}

// ActivationMechanism returns the activation mechanism for a task activated by
// the given caller: the username verbatim for authenticated users, or a
// reserved "evergreen_"-prefixed token for automated callers.
func ActivationMechanism(caller string) string {
	if IsSystemActivator(caller) || slices.Contains(automatedMechanismCallers, caller) {
		return AutomatedMechanismPrefix + strings.ReplaceAll(caller, "-", "_")
	}
	if strings.HasPrefix(caller, AutomatedMechanismPrefix) {
		return AutomatedMechanismPrefix + caller
	}
	return caller
}

// IsTimeBasedActivator returns true when the task activator is an automatic
// background time-based activation (cron/batchtime).
func IsTimeBasedActivator(caller string) bool {
	return caller == ElapsedBuildActivator || caller == ElapsedTaskActivator
}

func IsPatchRequester(requester string) bool {
	return requester == PatchVersionRequester || IsGitHubPatchRequester(requester)
}

func IsGitHubPatchRequester(requester string) bool {
	return requester == GithubPRRequester || requester == GithubMergeRequester
}

func IsGithubPRRequester(requester string) bool {
	return requester == GithubPRRequester
}

func IsGitTagRequester(requester string) bool {
	return requester == GitTagRequester
}

func IsGithubMergeQueueRequester(requester string) bool {
	return requester == GithubMergeRequester
}

// ShouldConsiderBatchtime checks if the requester is for a mainline commit,
// as this is the only requester checked for project activation.
func ShouldConsiderBatchtime(requester string) bool {
	return requester == RepotrackerVersionRequester
}

func PermissionsDisabledForTests() bool {
	return PermissionSystemDisabled
}

// Constants for permission scopes and resource types.
const (
	SuperUserResourceType = "super_user"
	ProjectResourceType   = "project"
	DistroResourceType    = "distro"

	AllProjectsScope          = "all_projects"
	UnrestrictedProjectsScope = "unrestricted_projects"
	RestrictedProjectsScope   = "restricted_projects"
	AllDistrosScope           = "all_distros"
)

type PermissionLevel struct {
	Description string `json:"description"`
	Value       int    `json:"value"`
}

var (
	ValidResourceTypes = []string{SuperUserResourceType, ProjectResourceType, DistroResourceType}
	// SuperUserPermissions resource ID.
	SuperUserPermissionsID = "super_user"

	// Admin permissions.
	PermissionAdminSettings     = "admin_settings"
	PermissionProjectCreate     = "project_create"
	PermissionDistroCreate      = "distro_create"
	PermissionNotificationsSend = "notifications_send"
	PermissionRoleModify        = "modify_roles"
	// Project permissions.
	PermissionProjectSettings = "project_settings"

	PermissionGitTagVersions = "project_git_tags"
	PermissionTasks          = "project_tasks"
	PermissionAnnotations    = "project_task_annotations"
	PermissionPatches        = "project_patches"
	PermissionLogs           = "project_logs"
	// Distro permissions.
	PermissionDistroSettings = "distro_settings"
	PermissionHosts          = "distro_hosts"
)

// Constants related to permission levels.
var (
	AdminSettingsEdit = PermissionLevel{
		Description: "Edit admin settings",
		Value:       10,
	}
	ProjectCreate = PermissionLevel{
		Description: "Create new projects",
		Value:       10,
	}
	DistroCreate = PermissionLevel{
		Description: "Create new distros",
		Value:       10,
	}
	NotificationsSend = PermissionLevel{
		Description: "Send notifications as Evergreen",
		Value:       10,
	}
	RoleModify = PermissionLevel{
		Description: "Modify system roles and permissions",
		Value:       10,
	}
	ProjectSettingsEdit = PermissionLevel{
		Description: "Edit project settings",
		Value:       20,
	}
	ProjectSettingsView = PermissionLevel{
		Description: "View project settings",
		Value:       10,
	}
	ProjectSettingsNone = PermissionLevel{
		Description: "No project settings permissions",
		Value:       0,
	}
	GitTagVersionsCreate = PermissionLevel{
		Description: "Create versions with git tags",
		Value:       10,
	}
	GitTagVersionsNone = PermissionLevel{
		Description: "Not able to create versions with git tags",
		Value:       0,
	}
	AnnotationsModify = PermissionLevel{
		Description: "Modify annotations",
		Value:       20,
	}
	AnnotationsView = PermissionLevel{
		Description: "View annotations",
		Value:       10,
	}
	AnnotationsNone = PermissionLevel{
		Description: "No annotations permissions",
		Value:       0,
	}
	TasksAdmin = PermissionLevel{
		Description: "Edit tasks and override dependencies",
		Value:       30,
	}
	TasksBasic = PermissionLevel{
		Description: "Edit tasks",
		Value:       20,
	}
	TasksView = PermissionLevel{
		Description: "View tasks",
		Value:       10,
	}
	TasksNone = PermissionLevel{
		Description: "Not able to view or edit tasks",
		Value:       0,
	}
	PatchSubmitAdmin = PermissionLevel{
		Description: "Submit/edit patches, and submit patches on behalf of users",
		Value:       20,
	}
	PatchSubmit = PermissionLevel{
		Description: "Submit and edit patches",
		Value:       10,
	}
	PatchNone = PermissionLevel{
		Description: "Not able to submit patches",
		Value:       0,
	}
	LogsView = PermissionLevel{
		Description: "View logs",
		Value:       10,
	}
	LogsNone = PermissionLevel{
		Description: "Not able to view logs",
		Value:       0,
	}
	DistroSettingsAdmin = PermissionLevel{
		Description: "Remove distro and edit distro settings",
		Value:       30,
	}
	DistroSettingsEdit = PermissionLevel{
		Description: "Edit distro settings",
		Value:       20,
	}
	DistroSettingsView = PermissionLevel{
		Description: "View distro settings",
		Value:       10,
	}
	DistroSettingsNone = PermissionLevel{
		Description: "No distro settings permissions",
		Value:       0,
	}
	HostsEdit = PermissionLevel{
		Description: "Edit hosts",
		Value:       20,
	}
	HostsView = PermissionLevel{
		Description: "View hosts",
		Value:       10,
	}
	HostsNone = PermissionLevel{
		Description: "No hosts permissions",
		Value:       0,
	}
)

// GetDisplayNameForPermissionKey gets the display name associated with a permission key
func GetDisplayNameForPermissionKey(permissionKey string) string {
	switch permissionKey {
	case PermissionProjectSettings:
		return "Project Settings"
	case PermissionTasks:
		return "Tasks"
	case PermissionAnnotations:
		return "Task Annotations"
	case PermissionPatches:
		return "Patches"
	case PermissionGitTagVersions:
		return "Git Tag Versions"
	case PermissionLogs:
		return "Logs"
	case PermissionDistroSettings:
		return "Distro Settings"
	case PermissionHosts:
		return "Distro Hosts"
	default:
		return ""
	}
}

// GetPermissionLevelsForPermissionKey gets all permissions associated with a permission key
func GetPermissionLevelsForPermissionKey(permissionKey string) []PermissionLevel {
	switch permissionKey {
	case PermissionProjectSettings:
		return []PermissionLevel{
			ProjectSettingsEdit,
			ProjectSettingsView,
			ProjectSettingsNone,
		}
	case PermissionTasks:
		return []PermissionLevel{
			TasksAdmin,
			TasksBasic,
			TasksView,
			TasksNone,
		}
	case PermissionAnnotations:
		return []PermissionLevel{
			AnnotationsModify,
			AnnotationsView,
			AnnotationsNone,
		}
	case PermissionPatches:
		return []PermissionLevel{
			PatchSubmit,
			PatchNone,
		}
	case PermissionGitTagVersions:
		return []PermissionLevel{
			GitTagVersionsCreate,
			GitTagVersionsNone,
		}
	case PermissionLogs:
		return []PermissionLevel{
			LogsView,
			LogsNone,
		}
	case PermissionDistroSettings:
		return []PermissionLevel{
			DistroSettingsAdmin,
			DistroSettingsEdit,
			DistroSettingsView,
			DistroSettingsNone,
		}
	case PermissionHosts:
		return []PermissionLevel{
			HostsEdit,
			HostsView,
			HostsNone,
		}
	default:
		return []PermissionLevel{}
	}
}

// If adding a new type of permissions, i.e. a new array of permission keys, then you must:
// 1. Add a new field in the APIPermissions model for those permissions.
// 2. Populate the value of that APIPermissions field with the getPermissions function in rest/route/permissions.go

var ProjectPermissions = []string{
	PermissionProjectSettings,
	PermissionTasks,
	PermissionAnnotations,
	PermissionPatches,
	PermissionGitTagVersions,
	PermissionLogs,
}

var DistroPermissions = []string{
	PermissionDistroSettings,
	PermissionHosts,
}

var SuperuserPermissions = []string{
	PermissionAdminSettings,
	PermissionProjectCreate,
	PermissionDistroCreate,
	PermissionRoleModify,
	PermissionNotificationsSend,
}

const (
	BasicProjectAccessRole     = "basic_project_access"
	BasicDistroAccessRole      = "basic_distro_access"
	SuperUserRole              = "superuser"
	SuperUserProjectAccessRole = "admin_project_access"
	SuperUserDistroAccessRole  = "superuser_distro_access"
)

// Contains both general and superuser access.
var GeneralAccessRoles = []string{
	BasicProjectAccessRole,
	BasicDistroAccessRole,
	SuperUserRole,
	SuperUserProjectAccessRole,
	SuperUserDistroAccessRole,
}

// LogViewer represents recognized viewers for rendering logs.
type LogViewer string

const (
	LogViewerRaw     LogViewer = "raw"
	LogViewerHTML    LogViewer = "html"
	LogViewerParsley LogViewer = "parsley"
)

// ParserProjectStorageMethod represents a means to store the parser project.
type ParserProjectStorageMethod string

const (
	// ProjectStorageMethodDB indicates that the parser project is stored as a
	// single document in a DB collection.
	ProjectStorageMethodDB ParserProjectStorageMethod = "db"
	// ProjectStorageMethodS3 indicates that the parser project is stored as a
	// single object in S3.
	ProjectStorageMethodS3 ParserProjectStorageMethod = "s3"
)

const (
	// Valid public key types.
	publicKeyRSA     = "ssh-rsa"
	publicKeyDSS     = "ssh-dss"
	publicKeyED25519 = "ssh-ed25519"
	publicKeyECDSA   = "ecdsa-sha2-nistp256"
)

var validKeyTypes = []string{
	publicKeyRSA,
	publicKeyDSS,
	publicKeyED25519,
	publicKeyECDSA,
}

var sensitiveCollections = []string{"events"}

// ValidateSSHKey errors if the given key does not start with one of the allowed
// prefixes or if it contains expansion syntax.
func ValidateSSHKey(key string) error {
	if strings.Contains(key, "${") {
		return errors.New("public key must not contain expansion syntax (e.g. ${example})")
	}
	for _, prefix := range validKeyTypes {
		if strings.HasPrefix(key, prefix) {
			return nil
		}
	}
	return errors.Errorf("either an invalid Evergreen-managed key name has been provided, "+
		"or the key value is not one of the valid types: %s", validKeyTypes)
}

// RateLimitSurface represents the surface to which rate limiting is applied.
type RateLimitSurface string

const (
	RateLimitSurfaceREST       RateLimitSurface = "rest"
	RateLimitSurfaceGraphQL    RateLimitSurface = "graphql"
	RateLimitSurfaceComplexity RateLimitSurface = "complexity"
)

var ValidRateLimitSurfaces = []RateLimitSurface{
	RateLimitSurfaceREST,
	RateLimitSurfaceGraphQL,
	RateLimitSurfaceComplexity,
}
