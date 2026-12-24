package task

import (
	"bytes"
	"context"
	"io"
	"regexp"
	"slices"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/model/testresult"
	"github.com/evergreen-ci/pail"
	"github.com/evergreen-ci/utility"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/parquet-go/parquet-go"
	"github.com/pkg/errors"
)

const (
	TestResultServiceCedar     = 0
	TestResultServiceEvergreen = 1
	TestResultServiceLocal     = 2
)

// TestResultOutput is the versioned entry point for coordinating persistent
// storage of a task run's test result data.
type TestResultOutput struct {
	Version      int                    `bson:"version" json:"version"`
	BucketConfig evergreen.BucketConfig `bson:"bucket_config" json:"bucket_config"`

	AWSCredentials aws.CredentialsProvider `bson:"-" json:"-"`
}

// AppendTestResultMetadata appends test result metadata for the given task run.
func AppendTestResultMetadata(ctx context.Context, t *Task, env evergreen.Environment, failedTestSample []string, failedCount int, totalResults int, record testresult.DbTaskTestResults) error {
	output, ok := t.GetTaskOutputSafe()
	if !ok {
		return nil
	}
	svc, err := getTestResultService(env, output.TestResults.Version)
	if err != nil {
		return errors.Wrap(err, "getting test result service")
	}

	return svc.AppendTestResultMetadata(ctx, failedTestSample, failedCount, totalResults, record)
}

// AppendTestSelectionResults records the outcome of a test selection request on
// the test results record for the given task run: the tests that test
// selection checked, and the tests it skipped because they were quarantined in
// TSS. A record is created if the task has not attached any test results yet.
// Tests already recorded are skipped. It returns the number of quarantined
// tests newly added to the snapshot.
func AppendTestSelectionResults(ctx context.Context, t *Task, env evergreen.Environment, checkedTests []string, quarantinedTests []testresult.QuarantinedTest) (int, error) {
	if len(checkedTests) == 0 && len(quarantinedTests) == 0 {
		return 0, nil
	}
	output, ok := getTestSelectionTaskOutput(env, t)
	if !ok {
		return 0, nil
	}
	svc, err := getTestResultService(env, output.TestResults.Version)
	if err != nil {
		return 0, errors.Wrap(err, "getting test result service")
	}
	info, err := MakeTestResultsInfo(ctx, t)
	if err != nil {
		return 0, errors.Wrap(err, "making test results info")
	}
	record := testresult.DbTaskTestResults{
		ID:   info.ID(),
		Info: info,
	}

	// Recording merges with what's already recorded, so a concurrent request
	// for the same task run makes it start over.
	for attempt := 1; ; attempt++ {
		numAppended, err := appendTestSelectionResults(ctx, svc, t, record, checkedTests, quarantinedTests)
		if !errors.Is(err, errTestSelectionResultsConflict) {
			return numAppended, err
		}
		if attempt == maxTestSelectionResultsAttempts {
			return 0, errors.Wrapf(err, "recording test selection results after %d attempts", attempt)
		}
		grip.Info(ctx, message.Fields{
			"message":   "retrying test selection results that were concurrently modified",
			"task_id":   t.Id,
			"execution": t.Execution,
			"attempt":   attempt,
		})
	}
}

const maxTestSelectionResultsAttempts = 3

func appendTestSelectionResults(ctx context.Context, svc TestResultsService, t *Task, record testresult.DbTaskTestResults, checkedTests []string, quarantinedTests []testresult.QuarantinedTest) (int, error) {
	allTaskResults, err := svc.Get(ctx, []Task{*t}, GetTaskTestResultsOptions{
		Fields: []string{testresult.QuarantinedTestsKey, testresult.TestSelectionCheckedTestsKey},
	})
	if err != nil {
		return 0, errors.Wrap(err, "getting existing test selection results")
	}
	var existing testresult.TaskTestResults
	if len(allTaskResults) > 0 {
		existing = allTaskResults[0]
	}

	newQuarantinedTests := filterRecordedQuarantinedTests(existing.QuarantinedTests, quarantinedTests)
	update := TestSelectionResultsUpdate{
		PrevCheckedTests: existing.TestSelectionCheckedTests,
		QuarantinedTests: newQuarantinedTests,
	}
	var newCheckedTests []string
	for _, name := range checkedTests {
		if !existing.TestSelectionCheckedTests.Contains(name) {
			newCheckedTests = append(newCheckedTests, name)
		}
	}
	if len(newCheckedTests) > 0 {
		// Each request's new tests get their own filter so that a filter
		// sized for an earlier request doesn't fill up.
		filter := testresult.NewTestNameFilter(ctx, len(newCheckedTests))
		filter.Add(newCheckedTests...)
		update.CheckedTests = append(slices.Clone(existing.TestSelectionCheckedTests), *filter)
	}
	if update.CheckedTests == nil && len(newQuarantinedTests) == 0 {
		return 0, nil
	}

	if err = svc.AppendTestSelectionResults(ctx, record, update); err != nil {
		return 0, err
	}
	return len(newQuarantinedTests), nil
}

// getTestSelectionTaskOutput returns the task output to record test selection
// results with. A virtual task is still undispatched while its runner checks
// its tests with test selection, so it uses the task output it will have once
// it's push-completed.
func getTestSelectionTaskOutput(env evergreen.Environment, t *Task) (*TaskOutput, bool) {
	if t.IsVirtual && t.Status == evergreen.TaskUndispatched {
		return InitializeTaskOutput(env, t.Project), true
	}
	return t.GetTaskOutputSafe()
}

// filterRecordedQuarantinedTests returns the quarantined tests that are not
// already in the task run's quarantined-tests snapshot.
func filterRecordedQuarantinedTests(recordedTests, quarantinedTests []testresult.QuarantinedTest) []testresult.QuarantinedTest {
	recorded := map[string]bool{}
	for _, quarantinedTest := range recordedTests {
		recorded[quarantinedTest.TestName] = true
	}
	var newTests []testresult.QuarantinedTest
	for _, quarantinedTest := range quarantinedTests {
		if !recorded[quarantinedTest.TestName] {
			newTests = append(newTests, quarantinedTest)
			recorded[quarantinedTest.TestName] = true
		}
	}
	return newTests
}

// AppendVirtualTestResultMetadata records test result metadata pushed on
// behalf of a virtual task.
func AppendVirtualTestResultMetadata(ctx context.Context, t *Task, env evergreen.Environment, failedSample []string, failedCount, totalCount int, createdAt time.Time) error {
	if t.TaskOutputInfo == nil {
		return errors.New("task output info is not set")
	}
	info, err := MakeTestResultsInfo(ctx, t)
	if err != nil {
		return errors.Wrap(err, "making test results info")
	}
	record := testresult.DbTaskTestResults{
		ID:        info.ID(),
		Info:      info,
		CreatedAt: createdAt,
	}
	if _, err = env.CedarDB().Collection(testresult.Collection).InsertOne(ctx, record); err != nil {
		if !db.IsDuplicateKey(err) {
			return errors.Wrap(err, "inserting test result record")
		}
		if err = env.CedarDB().Collection(testresult.Collection).FindOne(ctx, ByTaskIDAndExecution(t.Id, t.Execution)).Decode(&record); err != nil {
			return errors.Wrap(err, "finding existing test result record")
		}
		if record.CreatedAt.IsZero() || t.PartialResults {
			// The created timestamp determines where the uploaded test results
			// are stored, so results that replace partial ones need their own.
			record.CreatedAt = createdAt
		}
	}
	svc, err := getTestResultService(env, t.TaskOutputInfo.TestResults.Version)
	if err != nil {
		return errors.Wrap(err, "getting test result service")
	}
	return svc.AppendTestResultMetadata(ctx, failedSample, failedCount, totalCount, record)
}

// MakeTestResultsInfo mirrors how the agent constructs test results info when
// attaching test results so that both compute the same record ID for a task
// run. The returned info determines the S3 partition key of the test results,
// so callers uploading results on a task's behalf (e.g. for a virtual task)
// must use the same info.
func MakeTestResultsInfo(ctx context.Context, t *Task) (testresult.TestResultsInfo, error) {
	dt, err := t.GetDisplayTask(ctx)
	if err != nil {
		return testresult.TestResultsInfo{}, errors.Wrap(err, "finding display task")
	}
	info := testresult.TestResultsInfo{
		Project:   t.Project,
		Version:   t.Version,
		Variant:   t.BuildVariant,
		TaskID:    t.Id,
		TaskName:  t.DisplayName,
		Execution: t.Execution,
		Requester: t.Requester,
		Mainline:  !t.IsPatchRequest(),
	}
	if dt != nil {
		info.DisplayTaskID = dt.Id
		info.DisplayTaskName = dt.DisplayName
	}
	return info, nil
}

// getMergedTaskTestResults returns test results belonging to the specified task run.
func getMergedTaskTestResults(ctx context.Context, env evergreen.Environment, tasks []Task, getOpts *FilterOptions) (testresult.TaskTestResults, error) {
	if len(tasks) == 0 {
		return testresult.TaskTestResults{}, nil
	}
	output, ok := tasks[0].GetTaskOutputSafe()
	if !ok {
		return testresult.TaskTestResults{}, nil
	}
	svc, err := getTestResultService(env, output.TestResults.Version)
	if err != nil {
		return testresult.TaskTestResults{}, errors.Wrap(err, "getting test results service")
	}

	svcOpts := GetTaskTestResultsOptions{}
	if getOpts != nil {
		svcOpts.IncludeQuarantinedTests = getOpts.IncludeQuarantinedTests
	}
	allTestResults, err := svc.Get(ctx, tasks, svcOpts)
	if err != nil {
		return testresult.TaskTestResults{}, errors.Wrap(err, "getting test results")
	}

	var mergedTaskResults testresult.TaskTestResults
	for _, taskResults := range allTestResults {
		mergedTaskResults.Stats.TotalCount += taskResults.Stats.TotalCount
		mergedTaskResults.Stats.FailedCount += taskResults.Stats.FailedCount
		mergedTaskResults.Results = append(mergedTaskResults.Results, taskResults.Results...)
		mergedTaskResults.QuarantinedTestsCount += taskResults.QuarantinedTestsCount
		mergedTaskResults.QuarantinedTests = append(mergedTaskResults.QuarantinedTests, taskResults.QuarantinedTests...)
	}

	filteredResults, filteredCount, err := filterAndSortTestResults(ctx, env, mergedTaskResults.Results, getOpts)
	if err != nil {
		return testresult.TaskTestResults{}, err
	}
	mergedTaskResults.Results = filteredResults
	mergedTaskResults.Stats.FilteredCount = &filteredCount

	return mergedTaskResults, nil
}

// getTaskTestResultsStats returns test results belonging to the specified task run.
func getTaskTestResultsStats(ctx context.Context, env evergreen.Environment, tasks []Task) (testresult.TaskTestResultsStats, error) {
	if len(tasks) == 0 {
		return testresult.TaskTestResultsStats{}, nil
	}
	output, ok := tasks[0].GetTaskOutputSafe()
	if !ok {
		return testresult.TaskTestResultsStats{}, nil
	}
	svc, err := getTestResultService(env, output.TestResults.Version)
	if err != nil {
		return testresult.TaskTestResultsStats{}, errors.Wrap(err, "getting test results service")
	}

	return svc.GetTaskTestResultsStats(ctx, tasks)
}

// GetFailedTestSamples returns failed test samples filtered as specified by
// the optional regex filters for each task specified.
func GetFailedTestSamples(ctx context.Context, env evergreen.Environment, tasks []Task, regexFilters []string) ([]testresult.TaskTestResultsFailedSample, error) {
	if len(tasks) == 0 {
		return nil, errors.New("must specify task options")
	}
	output, ok := tasks[0].GetTaskOutputSafe()
	if !ok {
		return []testresult.TaskTestResultsFailedSample{}, nil
	}
	svc, err := getTestResultService(env, output.TestResults.Version)
	if err != nil {
		return nil, errors.Wrap(err, "getting test results service")
	}
	allTaskResults, err := svc.Get(ctx, tasks, GetTaskTestResultsOptions{})
	if err != nil {
		return nil, errors.Wrap(err, "getting test results")
	}
	samples, err := getFailedTestSamples(allTaskResults, regexFilters)
	if err != nil {
		return nil, errors.Wrap(err, "getting failed test result samples")
	}
	return samples, nil
}

// GetQuarantinedTestSamples returns tests skipped because they were
// quarantined in TSS for each task specified.
func GetQuarantinedTestSamples(ctx context.Context, env evergreen.Environment, tasks []Task, limit int) ([]testresult.TaskTestResultsQuarantinedSample, error) {
	if len(tasks) == 0 {
		return nil, errors.New("must specify task options")
	}
	output, ok := tasks[0].GetTaskOutputSafe()
	if !ok {
		return []testresult.TaskTestResultsQuarantinedSample{}, nil
	}
	svc, err := getTestResultService(env, output.TestResults.Version)
	if err != nil {
		return nil, errors.Wrap(err, "getting test results service")
	}
	allTaskResults, err := svc.Get(ctx, tasks, GetTaskTestResultsOptions{
		Fields: []string{
			testresult.TestResultsInfoKey,
			testresult.QuarantinedTestsCountKey,
			testresult.QuarantinedTestsKey,
		},
		QuarantinedTestsLimit: &limit,
	})
	if err != nil {
		return nil, errors.Wrap(err, "getting test results")
	}

	samples := make([]testresult.TaskTestResultsQuarantinedSample, 0, len(allTaskResults))
	for _, taskResults := range allTaskResults {
		if taskResults.Info.TaskID == "" {
			if taskResults.QuarantinedTestsCount == 0 && len(taskResults.QuarantinedTests) == 0 {
				continue
			}
			return nil, errors.New("test result metadata is missing task info")
		}

		samples = append(samples, testresult.TaskTestResultsQuarantinedSample{
			TaskID:                       taskResults.Info.TaskID,
			Execution:                    taskResults.Info.Execution,
			QuarantinedTestsSkippedCount: taskResults.QuarantinedTestsCount,
			QuarantinedTests:             taskResults.QuarantinedTests,
		})
	}

	return samples, nil
}

// GetTestSelectionCheckedTests returns the test results info and the tests
// that test selection checked for each task run specified. A task run with no
// recorded checked tests has nil TestSelectionCheckedTests.
func GetTestSelectionCheckedTests(ctx context.Context, env evergreen.Environment, tasks []Task) ([]testresult.TaskTestResults, error) {
	if len(tasks) == 0 {
		return nil, nil
	}
	output, ok := tasks[0].GetTaskOutputSafe()
	if !ok {
		return nil, nil
	}
	svc, err := getTestResultService(env, output.TestResults.Version)
	if err != nil {
		return nil, errors.Wrap(err, "getting test results service")
	}
	allTaskResults, err := svc.Get(ctx, tasks, GetTaskTestResultsOptions{
		Fields: []string{
			testresult.TestResultsInfoKey,
			testresult.TestSelectionCheckedTestsKey,
		},
	})
	return allTaskResults, errors.Wrap(err, "getting test results")
}

func getFailedTestSamples(allTaskResults []testresult.TaskTestResults, regexFilters []string) ([]testresult.TaskTestResultsFailedSample, error) {
	regexes := make([]*regexp.Regexp, len(regexFilters))
	for i, filter := range regexFilters {
		testNameRegex, err := regexp.Compile(filter)
		if err != nil {
			return nil, errors.Wrap(err, "compiling regex")
		}
		regexes[i] = testNameRegex
	}

	samples := make([]testresult.TaskTestResultsFailedSample, len(allTaskResults))
	for i, taskResults := range allTaskResults {
		samples[i].TaskID = taskResults.Results[0].TaskID
		samples[i].Execution = taskResults.Results[0].Execution

		if taskResults.Stats.FailedCount == 0 {
			continue
		}

		samples[i].TotalFailedNames = taskResults.Stats.FailedCount
		for _, result := range taskResults.Results {
			if result.Status == evergreen.TestFailedStatus {
				match := true
				for _, regex := range regexes {
					if match = regex.MatchString(result.GetDisplayTestName()); match {
						break
					}
				}
				if match {
					samples[i].MatchingFailedTestNames = append(samples[i].MatchingFailedTestNames, result.GetDisplayTestName())
				}
			}
		}
	}

	return samples, nil
}

func getTestResultService(env evergreen.Environment, version int) (TestResultsService, error) {
	if version == TestResultServiceCedar || version == TestResultServiceEvergreen {
		return NewTestResultService(env), nil
	} else {
		return NewLocalService(env), nil
	}
}

// filterAndSortTestResults takes a slice of test results and returns a
// filtered, sorted, and paginated version of that slice.
func filterAndSortTestResults(ctx context.Context, env evergreen.Environment, results []testresult.TestResult, opts *FilterOptions) ([]testresult.TestResult, int, error) {
	if opts == nil {
		return results, len(results), nil
	}
	if err := validateFilterOptions(opts); err != nil {
		return nil, 0, errors.Wrap(err, "invalid filter options")
	}

	baseStatusMap := map[string]string{}
	if len(opts.BaseTasks) > 0 {
		baseResults, err := getMergedTaskTestResults(ctx, env, opts.BaseTasks, nil)
		if err != nil {
			return nil, 0, errors.Wrap(err, "getting base test results")
		}
		for _, result := range baseResults.Results {
			baseStatusMap[result.GetDisplayTestName()] = result.Status
		}
	}

	var err error
	results, err = filterTestResults(results, opts)
	if err != nil {
		return nil, 0, errors.Wrap(err, "filtering test results")
	}
	sortTestResults(results, opts, baseStatusMap)

	totalCount := len(results)
	if opts.Limit > 0 {
		offset := opts.Limit * opts.Page
		end := offset + opts.Limit
		if offset > totalCount {
			offset = totalCount
		}
		if end > totalCount {
			end = totalCount
		}
		results = results[offset:end]
	}

	for i := range results {
		results[i].BaseStatus = baseStatusMap[results[i].GetDisplayTestName()]
	}

	return results, totalCount, nil
}

func validateFilterOptions(opts *FilterOptions) error {
	catcher := grip.NewBasicCatcher()

	seenSortByKeys := map[string]bool{}
	for _, sortBy := range opts.Sort {
		switch sortBy.Key {
		case testresult.SortByStartKey, testresult.SortByDurationKey, testresult.SortByTestNameKey, testresult.SortByStatusKey, testresult.SortByBaseStatusKey, "":
		default:
			catcher.Errorf("unrecognized sort by key '%s'", sortBy.Key)
			continue
		}

		if seenSortByKeys[sortBy.Key] {
			catcher.Errorf("duplicate sort by key '%s'", sortBy.Key)
		} else {
			catcher.NewWhen(sortBy.Key == testresult.SortByBaseStatusKey && len(opts.BaseTasks) == 0, "must specify base task ID when sorting by base status")
		}

		seenSortByKeys[sortBy.Key] = true
	}

	catcher.NewWhen(opts.Limit < 0, "limit cannot be negative")
	catcher.NewWhen(opts.Page < 0, "page cannot be negative")
	catcher.NewWhen(opts.Limit == 0 && opts.Page > 0, "cannot specify a page without a limit")

	return catcher.Resolve()
}

func filterTestResults(results []testresult.TestResult, opts *FilterOptions) ([]testresult.TestResult, error) {
	if opts.TestName == "" && len(opts.Statuses) == 0 && opts.GroupID == "" {
		return results, nil
	}

	var testNameRegex *regexp.Regexp
	if opts.TestName != "" {
		var err error
		testNameRegex, err = regexp.Compile(opts.TestName)
		if err != nil {
			return nil, errors.Wrap(err, "compiling test name filter regex")
		}
	}

	var filteredResults []testresult.TestResult
	for _, result := range results {
		if testNameRegex != nil {
			if opts.ExcludeDisplayNames {
				if !testNameRegex.MatchString(result.TestName) {
					continue
				}
			} else if !testNameRegex.MatchString(result.GetDisplayTestName()) {
				continue
			}
		}
		if len(opts.Statuses) > 0 && !slices.Contains(opts.Statuses, result.Status) {
			continue
		}
		if opts.GroupID != "" && opts.GroupID != result.GroupID {
			continue
		}

		filteredResults = append(filteredResults, result)
	}

	return filteredResults, nil
}

// testStatusSortRank returns a numeric rank for a test status to enable
// semantic sorting. Failure statuses (including timeouts) are ranked
// lowest so they sort first in ascending order.
func testStatusSortRank(status string) int {
	switch status {
	case evergreen.TestFailedStatus:
		return 1
	case evergreen.TestSilentlyFailedStatus:
		return 2
	case evergreen.TestTimedOutStatus:
		return 3
	case evergreen.TestSkippedStatus:
		return 4
	case evergreen.TestSucceededStatus:
		return 5
	default:
		// Unknown statuses are treated as failures and sorted near the top.
		return 3
	}
}

func sortTestResults(results []testresult.TestResult, opts *FilterOptions, baseStatusMap map[string]string) {
	sort.SliceStable(results, func(i, j int) bool {
		for _, sortBy := range opts.Sort {
			switch sortBy.Key {
			case testresult.SortByStartKey:
				if results[i].TestStartTime == results[j].TestStartTime {
					continue
				}
				if sortBy.OrderDSC {
					return results[i].TestStartTime.After(results[j].TestStartTime)
				}
				return results[i].TestStartTime.Before(results[j].TestStartTime)
			case testresult.SortByDurationKey:
				if results[i].Duration() == results[j].Duration() {
					continue
				}
				if sortBy.OrderDSC {
					return results[i].Duration() > results[j].Duration()
				}
				return results[i].Duration() < results[j].Duration()
			case testresult.SortByTestNameKey:
				if results[i].GetDisplayTestName() == results[j].GetDisplayTestName() {
					continue
				}
				if sortBy.OrderDSC {
					return results[i].GetDisplayTestName() > results[j].GetDisplayTestName()
				}
				return results[i].GetDisplayTestName() < results[j].GetDisplayTestName()
			case testresult.SortByStatusKey:
				rankI := testStatusSortRank(results[i].Status)
				rankJ := testStatusSortRank(results[j].Status)
				if rankI == rankJ {
					continue
				}
				if sortBy.OrderDSC {
					return rankI > rankJ
				}
				return rankI < rankJ
			case testresult.SortByBaseStatusKey:
				rankI := testStatusSortRank(baseStatusMap[results[i].GetDisplayTestName()])
				rankJ := testStatusSortRank(baseStatusMap[results[j].GetDisplayTestName()])
				if rankI == rankJ {
					continue
				}
				if sortBy.OrderDSC {
					return rankI > rankJ
				}
				return rankI < rankJ
			}
		}

		return false
	})
}

// DownloadParquet downloads test results in parquet format from s3.
func (o TestResultOutput) DownloadParquet(ctx context.Context, credentials evergreen.S3Credentials, t *testresult.DbTaskTestResults) ([]testresult.TestResult, error) {
	bucket, err := o.GetBucket(ctx, credentials)
	if err != nil {
		return nil, err
	}

	r, err := bucket.Get(ctx, testresult.PartitionKey(t.CreatedAt, t.Info.Project, t.ID))
	if err != nil {
		return nil, errors.Wrap(err, "getting Parquet test results")
	}
	defer func() {
		err = r.Close()
		grip.Warning(ctx, message.WrapError(err, message.Fields{
			"message":        "closing test results bucket reader",
			"test_result_id": t.ID,
			"task_id":        t.Info.TaskID,
			"execution":      t.Info.Execution,
			"project":        t.Info.Project,
		}))
	}()
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, errors.Wrap(err, "reading Parquet test results")
	}

	parquetResults, err := parquet.Read[testresult.ParquetTestResults](bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, errors.Wrap(err, "reading Parquet test results")
	}

	var results []testresult.TestResult
	for _, result := range parquetResults {
		results = append(results, result.ConvertToTestResultSlice()...)
	}
	return results, nil
}

// GetBucket constructs an s3 bucket to retrieve test results from.
func (o TestResultOutput) GetBucket(ctx context.Context, credentials evergreen.S3Credentials) (pail.Bucket, error) {
	bucket, err := o.createBucket(ctx, credentials, o.BucketConfig.TestResultsPrefix, false)
	if err != nil {
		return nil, errors.Wrap(err, "creating bucket")
	}

	return bucket, nil
}

// createBucket returns a Pail Bucket backed by PailType
func (o TestResultOutput) createBucket(ctx context.Context, credentials evergreen.S3Credentials, prefix string, compress bool) (pail.Bucket, error) {
	var b pail.Bucket
	var stsConfig aws.Config
	var err error

	switch o.BucketConfig.Type {
	case evergreen.BucketTypeS3:
		stsConfig, err = config.LoadDefaultConfig(ctx,
			config.WithRegion(evergreen.DefaultS3Region),
		)
		if err != nil {
			return nil, errors.Wrap(err, "loading config")
		}
		stsConfig.Credentials = pail.CreateAWSStaticCredentials(credentials.Key, credentials.Secret, "")
		stsClient := sts.NewFromConfig(stsConfig)
		opts := pail.S3Options{
			Name:        o.BucketConfig.Name,
			Prefix:      prefix,
			Region:      evergreen.DefaultS3Region,
			Permissions: pail.S3PermissionsPrivate,
			Credentials: stscreds.NewAssumeRoleProvider(stsClient, o.BucketConfig.RoleARN),
			MaxRetries:  utility.ToIntPtr(evergreen.DefaultS3MaxRetries),
			Compress:    compress,
		}
		b, err = pail.NewS3Bucket(ctx, opts)
		if err != nil {
			return nil, errors.WithStack(err)
		}
	case evergreen.BucketTypeLocal:
		opts := pail.LocalOptions{
			Path:   o.BucketConfig.Name,
			Prefix: prefix,
		}
		b, err = pail.NewLocalBucket(opts)
		if err != nil {
			return nil, errors.WithStack(err)
		}
	default:
		return nil, errors.Errorf("unsupported bucket type: %s", o.BucketConfig.Type)
	}

	if err = b.Check(ctx); err != nil {
		return nil, errors.WithStack(err)
	}
	return b, nil
}
