package task

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/model/cost"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.opentelemetry.io/otel/attribute"
)

type Tasks []*Task

const taskInsertBatchSize = 500

// taskInsertConcurrency is how many batches InsertUnorderedConcurrently sends
// to the database at once. It bounds both the extra load on the database and
// the number of batches held in memory at a time.
const taskInsertConcurrency = 4

type taskInserter interface {
	InsertMany(context.Context, []any, ...*options.InsertManyOptions) (*mongo.InsertManyResult, error)
}

func (t Tasks) Len() int           { return len(t) }
func (t Tasks) Swap(i, j int)      { t[i], t[j] = t[j], t[i] }
func (t Tasks) Less(i, j int) bool { return t[i].Id < t[j].Id }

func (t Tasks) getPayload() []any {
	payload := make([]any, len(t))
	for idx := range t {
		payload[idx] = any(t[idx])
	}

	return payload
}

func (t Tasks) Export() []Task {
	out := make([]Task, len(t))
	for idx := range t {
		out[idx] = *t[idx]
	}
	return out
}

func (t Tasks) Insert(ctx context.Context) error {
	return db.InsertMany(ctx, Collection, t.getPayload()...)
}

func (t Tasks) InsertUnordered(ctx context.Context) error {
	if t.Len() == 0 {
		return nil
	}
	return t.insertUnordered(ctx, evergreen.GetEnvironment().DB().Collection(Collection))
}

// InsertUnorderedConcurrently inserts the tasks like InsertUnordered, but sends
// several batches to the database at a time. Use it for large sets of tasks
// that are inserted outside a transaction. A session can only run one
// operation at a time, so if ctx carries one the batches are inserted
// sequentially, exactly as InsertUnordered does.
func (t Tasks) InsertUnorderedConcurrently(ctx context.Context) error {
	if t.Len() == 0 {
		return nil
	}
	return t.insertUnorderedConcurrently(ctx, evergreen.GetEnvironment().DB().Collection(Collection), taskInsertConcurrencyFor(ctx))
}

// taskInsertConcurrencyFor returns how many insert batches may be in flight at
// once for ctx: one if it carries a session, taskInsertConcurrency otherwise.
func taskInsertConcurrencyFor(ctx context.Context) int {
	if mongo.SessionFromContext(ctx) != nil {
		return 1
	}
	return taskInsertConcurrency
}

func (t Tasks) insertUnordered(ctx context.Context, collection taskInserter) error {
	// Unordered writes still attempt later batches after document-level errors.
	return t.insertUnorderedBatches(ctx, collection, Tasks.getPayload, true)
}

// insertBatch inserts one batch of tasks and returns the driver's error as is.
func (t Tasks) insertBatch(ctx context.Context, collection taskInserter, getPayload func(Tasks) []any) error {
	payload := getPayload(t)
	stamped := make([]any, len(payload))
	for i, item := range payload {
		stamped[i] = db.StampInsertedAt(Collection, item)
	}
	_, err := collection.InsertMany(ctx, stamped, options.InsertMany().SetOrdered(false))
	return err
}

// mergeBatchWriteErrors adds the write errors of the batch that began at index
// start to combinedErrors. It returns false if err is not a bulk write error,
// in which case combinedErrors is left unchanged.
func mergeBatchWriteErrors(combinedErrors *mongo.BulkWriteException, err error, start int) bool {
	var batchErrors mongo.BulkWriteException
	if !errors.As(err, &batchErrors) {
		return false
	}
	for _, writeError := range batchErrors.WriteErrors {
		writeError.Index += start
		combinedErrors.WriteErrors = append(combinedErrors.WriteErrors, writeError)
	}
	if batchErrors.WriteConcernError != nil {
		combinedErrors.WriteConcernError = batchErrors.WriteConcernError
	}
	for _, label := range batchErrors.Labels {
		if !slices.Contains(combinedErrors.Labels, label) {
			combinedErrors.Labels = append(combinedErrors.Labels, label)
		}
	}
	return true
}

func (t Tasks) insertUnorderedBatches(ctx context.Context, collection taskInserter, getPayload func(Tasks) []any, continueOnWriteError bool) error {
	var combinedErrors mongo.BulkWriteException
	for start := 0; start < len(t); start += taskInsertBatchSize {
		end := min(start+taskInsertBatchSize, len(t))
		// Insert smaller batches to reduce memory spikes when preparing MongoDB writes and Honeycomb traces.
		err := t[start:end].insertBatch(ctx, collection, getPayload)
		if err == nil {
			continue
		}
		if !mergeBatchWriteErrors(&combinedErrors, err, start) {
			return err
		}
		if !continueOnWriteError {
			return combinedErrors
		}
	}
	if len(combinedErrors.WriteErrors) > 0 || combinedErrors.WriteConcernError != nil {
		return combinedErrors
	}
	return nil
}

// insertUnorderedConcurrently inserts the tasks in batches, with up to
// concurrency batches in flight at a time. It reports errors the way
// insertUnordered does: document-level write errors do not stop later batches
// and are combined in batch order, while any other error stops new batches
// from starting and is returned on its own.
func (t Tasks) insertUnorderedConcurrently(ctx context.Context, collection taskInserter, concurrency int) error {
	numBatches := (len(t) + taskInsertBatchSize - 1) / taskInsertBatchSize
	if concurrency <= 1 || numBatches <= 1 {
		return t.insertUnordered(ctx, collection)
	}

	batchErrs := make([]error, numBatches)
	var stop atomic.Bool
	var wg sync.WaitGroup
	slots := make(chan struct{}, concurrency)
	for batch := 0; batch < numBatches; batch++ {
		slots <- struct{}{}
		if stop.Load() {
			<-slots
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			start := batch * taskInsertBatchSize
			end := min(start+taskInsertBatchSize, len(t))
			err := t[start:end].insertBatch(ctx, collection, Tasks.getPayload)
			batchErrs[batch] = err
			var writeErrors mongo.BulkWriteException
			if err != nil && !errors.As(err, &writeErrors) {
				stop.Store(true)
			}
		}()
	}
	wg.Wait()

	var combinedErrors mongo.BulkWriteException
	for batch, err := range batchErrs {
		if err == nil {
			continue
		}
		if !mergeBatchWriteErrors(&combinedErrors, err, batch*taskInsertBatchSize) {
			return err
		}
	}
	if len(combinedErrors.WriteErrors) > 0 || combinedErrors.WriteConcernError != nil {
		return combinedErrors
	}
	return nil
}

// InsertUnorderedWithPredictions inserts tasks with predicted costs applied without modifying the input tasks.
func (t Tasks) InsertUnorderedWithPredictions(ctx context.Context, predictions map[string]cost.Cost) error {
	if t.Len() == 0 {
		return nil
	}

	ctx, span := tracer.Start(ctx, "insert-tasks-with-predictions")
	defer span.End()
	span.SetAttributes(attribute.Int(evergreen.PatchNumTasksOtelAttribute, len(t)))

	getPayload := func(batch Tasks) []any {
		_, payloadSpan := tracer.Start(ctx, "build-task-payload")
		defer payloadSpan.End()
		payload := make([]any, len(batch))
		for idx := range batch {
			taskCopy := *batch[idx]
			if predictedCost, ok := predictions[taskCopy.Id]; ok && !predictedCost.IsZero() {
				taskCopy.PredictedTaskCost = predictedCost
			}
			payload[idx] = &taskCopy
		}
		return payload
	}

	// Patch creation runs in a transaction; later writes could mask the error that aborted it.
	return t.insertUnorderedBatches(ctx, evergreen.GetEnvironment().DB().Collection(Collection), getPayload, false)
}

// ByPriority sorts execution tasks within a parent display task according to
// their display statuses (and has nothing to do with its scheduling priority).
type ByPriority []Task

func (p ByPriority) Len() int      { return len(p) }
func (p ByPriority) Swap(i, j int) { p[i], p[j] = p[j], p[i] }
func (p ByPriority) Less(i, j int) bool {
	return p[i].displayTaskPriority() < p[j].displayTaskPriority()
}
