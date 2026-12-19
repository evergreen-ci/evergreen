package task

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type insertTasksFunc func(context.Context, []any, ...*options.InsertManyOptions) (*mongo.InsertManyResult, error)

func (f insertTasksFunc) InsertMany(ctx context.Context, tasks []any, opts ...*options.InsertManyOptions) (*mongo.InsertManyResult, error) {
	return f(ctx, tasks, opts...)
}

func makeInsertTestTasks(count int) Tasks {
	tasks := make(Tasks, count)
	for i := range tasks {
		tasks[i] = &Task{Id: fmt.Sprintf("task-%d", i), NumDependents: i, DependsOn: []Dependency{{TaskId: "prerequisite", Status: evergreen.TaskSucceeded}}}
	}
	return tasks
}

func TestInsertUnorderedShouldContinueAfterDuplicateKeysAcrossBatches(t *testing.T) {
	ctx := t.Context()
	collection := evergreen.GetEnvironment().DB().Collection(t.Name())
	t.Cleanup(func() { require.NoError(t, collection.Drop(context.WithoutCancel(t.Context()))) })
	tasks := makeInsertTestTasks(2*taskInsertBatchSize + 1)
	tasks[1].Id = tasks[0].Id
	tasks[taskInsertBatchSize+1].Id = tasks[taskInsertBatchSize].Id

	err := tasks.insertUnordered(ctx, collection)
	var writeErrors mongo.BulkWriteException
	require.ErrorAs(t, err, &writeErrors)
	require.Len(t, writeErrors.WriteErrors, 2)
	assert.Equal(t, 1, writeErrors.WriteErrors[0].Index)
	assert.Equal(t, taskInsertBatchSize+1, writeErrors.WriteErrors[1].Index)
	assert.True(t, mongo.IsDuplicateKeyError(err))
	count, err := collection.CountDocuments(ctx, bson.D{})
	require.NoError(t, err)
	assert.Equal(t, int64(len(tasks)-2), count)
	var last Task
	require.NoError(t, collection.FindOne(ctx, bson.M{"_id": tasks[len(tasks)-1].Id}).Decode(&last))
	assert.Equal(t, *tasks[len(tasks)-1], last)
}

func TestInsertUnorderedShouldBoundBatchesAndPreserveInput(t *testing.T) {
	tasks := makeInsertTestTasks(2*taskInsertBatchSize + 1)
	var sizes []int
	insert := insertTasksFunc(func(ctx context.Context, payload []any, opts ...*options.InsertManyOptions) (*mongo.InsertManyResult, error) {
		assert.Equal(t, t.Context(), ctx)
		require.Len(t, opts, 1)
		require.NotNil(t, opts[0].Ordered)
		assert.False(t, *opts[0].Ordered)
		start := 0
		for _, size := range sizes {
			start += size
		}
		for i, value := range payload {
			raw, ok := value.(bson.Raw)
			require.True(t, ok, "batch payload should contain stamped raw documents")
			id, err := raw.LookupErr("_id")
			require.NoError(t, err)
			assert.Equal(t, tasks[start+i].Id, id.StringValue())
		}
		sizes = append(sizes, len(payload))
		return &mongo.InsertManyResult{}, nil
	})
	require.NoError(t, tasks.insertUnordered(t.Context(), insert))
	assert.Equal(t, []int{taskInsertBatchSize, taskInsertBatchSize, 1}, sizes)
}

func TestInsertUnorderedShouldPreserveWriteConcernErrorsAndLabels(t *testing.T) {
	responses := []error{
		mongo.BulkWriteException{WriteConcernError: &mongo.WriteConcernError{Code: 64, Message: "write concern timeout"}, Labels: []string{"first-label"}},
		mongo.BulkWriteException{WriteErrors: []mongo.BulkWriteError{{WriteError: mongo.WriteError{Index: 0, Code: 11000}}}, Labels: []string{"second-label", "first-label"}},
		nil,
	}
	calls := 0
	insert := insertTasksFunc(func(context.Context, []any, ...*options.InsertManyOptions) (*mongo.InsertManyResult, error) {
		require.Less(t, calls, len(responses))
		err := responses[calls]
		calls++
		return nil, err
	})
	err := makeInsertTestTasks(2*taskInsertBatchSize+1).insertUnordered(t.Context(), insert)
	var writeErrors mongo.BulkWriteException
	require.ErrorAs(t, err, &writeErrors)
	require.NotNil(t, writeErrors.WriteConcernError)
	assert.Equal(t, 64, writeErrors.WriteConcernError.Code)
	require.Len(t, writeErrors.WriteErrors, 1)
	assert.Equal(t, taskInsertBatchSize, writeErrors.WriteErrors[0].Index)
	assert.ElementsMatch(t, []string{"first-label", "second-label"}, writeErrors.Labels)
	assert.Equal(t, 3, calls)
}

func TestInsertUnorderedShouldStopAfterNonWriteErrors(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "CommandError", err: mongo.CommandError{Code: 13, Message: "unauthorized"}},
		{name: "NetworkError", err: mongo.CommandError{Message: "connection closed", Labels: []string{"NetworkError"}}},
		{name: "ContextCanceled", err: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			insert := insertTasksFunc(func(context.Context, []any, ...*options.InsertManyOptions) (*mongo.InsertManyResult, error) {
				calls++
				if calls == 2 {
					return nil, test.err
				}
				return nil, nil
			})
			err := makeInsertTestTasks(2*taskInsertBatchSize+1).insertUnordered(t.Context(), insert)
			assert.Equal(t, test.err, err)
			assert.Equal(t, 2, calls)
		})
	}
}

func TestInsertUnorderedConcurrentlyShouldInsertEveryTaskWithBoundedConcurrency(t *testing.T) {
	const concurrency = 3
	tasks := makeInsertTestTasks(7*taskInsertBatchSize + 1)
	var inFlight, maxInFlight atomic.Int32
	var mu sync.Mutex
	inserted := map[string]int{}
	var sizes []int
	insert := insertTasksFunc(func(ctx context.Context, payload []any, opts ...*options.InsertManyOptions) (*mongo.InsertManyResult, error) {
		current := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			observed := maxInFlight.Load()
			if current <= observed || maxInFlight.CompareAndSwap(observed, current) {
				break
			}
		}
		require.Len(t, opts, 1)
		require.NotNil(t, opts[0].Ordered)
		assert.False(t, *opts[0].Ordered)
		// Hold the batch open long enough for the others to overlap with it.
		time.Sleep(10 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		sizes = append(sizes, len(payload))
		for _, value := range payload {
			raw, ok := value.(bson.Raw)
			require.True(t, ok, "batch payload should contain stamped raw documents")
			id, err := raw.LookupErr("_id")
			require.NoError(t, err)
			inserted[id.StringValue()]++
		}
		return &mongo.InsertManyResult{}, nil
	})

	require.NoError(t, tasks.insertUnorderedConcurrently(t.Context(), insert, concurrency))

	assert.Len(t, sizes, 8)
	assert.ElementsMatch(t, []int{
		taskInsertBatchSize, taskInsertBatchSize, taskInsertBatchSize, taskInsertBatchSize,
		taskInsertBatchSize, taskInsertBatchSize, taskInsertBatchSize, 1,
	}, sizes)
	require.Len(t, inserted, len(tasks))
	for _, tsk := range tasks {
		assert.Equal(t, 1, inserted[tsk.Id], "task '%s' should be inserted exactly once", tsk.Id)
	}
	assert.LessOrEqual(t, maxInFlight.Load(), int32(concurrency))
	assert.Greater(t, maxInFlight.Load(), int32(1), "batches should overlap")
}

func TestInsertUnorderedConcurrentlyShouldContinueAfterDuplicateKeysAcrossBatches(t *testing.T) {
	ctx := t.Context()
	collection := evergreen.GetEnvironment().DB().Collection(t.Name())
	t.Cleanup(func() { require.NoError(t, collection.Drop(context.WithoutCancel(t.Context()))) })
	tasks := makeInsertTestTasks(5*taskInsertBatchSize + 1)
	tasks[1].Id = tasks[0].Id
	tasks[3*taskInsertBatchSize+1].Id = tasks[3*taskInsertBatchSize].Id

	err := tasks.insertUnorderedConcurrently(ctx, collection, taskInsertConcurrency)
	var writeErrors mongo.BulkWriteException
	require.ErrorAs(t, err, &writeErrors)
	require.Len(t, writeErrors.WriteErrors, 2)
	assert.Equal(t, 1, writeErrors.WriteErrors[0].Index)
	assert.Equal(t, 3*taskInsertBatchSize+1, writeErrors.WriteErrors[1].Index)
	assert.True(t, mongo.IsDuplicateKeyError(err))
	count, err := collection.CountDocuments(ctx, bson.D{})
	require.NoError(t, err)
	assert.Equal(t, int64(len(tasks)-2), count)
	var last Task
	require.NoError(t, collection.FindOne(ctx, bson.M{"_id": tasks[len(tasks)-1].Id}).Decode(&last))
	assert.Equal(t, *tasks[len(tasks)-1], last)
}

func TestInsertUnorderedConcurrentlyShouldCombineWriteErrorsInBatchOrder(t *testing.T) {
	// Respond by batch rather than by call order, since batches run concurrently.
	responses := map[string]error{
		"task-0": mongo.BulkWriteException{WriteConcernError: &mongo.WriteConcernError{Code: 64, Message: "write concern timeout"}, Labels: []string{"first-label"}},
		fmt.Sprintf("task-%d", taskInsertBatchSize):   mongo.BulkWriteException{WriteErrors: []mongo.BulkWriteError{{WriteError: mongo.WriteError{Index: 2, Code: 11000}}}, Labels: []string{"second-label", "first-label"}},
		fmt.Sprintf("task-%d", 3*taskInsertBatchSize): mongo.BulkWriteException{WriteErrors: []mongo.BulkWriteError{{WriteError: mongo.WriteError{Index: 0, Code: 11000}}}},
	}
	var calls atomic.Int32
	insert := insertTasksFunc(func(_ context.Context, payload []any, _ ...*options.InsertManyOptions) (*mongo.InsertManyResult, error) {
		calls.Add(1)
		id, err := payload[0].(bson.Raw).LookupErr("_id")
		require.NoError(t, err)
		return nil, responses[id.StringValue()]
	})

	err := makeInsertTestTasks(4*taskInsertBatchSize+1).insertUnorderedConcurrently(t.Context(), insert, 3)

	var writeErrors mongo.BulkWriteException
	require.ErrorAs(t, err, &writeErrors)
	require.NotNil(t, writeErrors.WriteConcernError)
	assert.Equal(t, 64, writeErrors.WriteConcernError.Code)
	require.Len(t, writeErrors.WriteErrors, 2)
	assert.Equal(t, taskInsertBatchSize+2, writeErrors.WriteErrors[0].Index)
	assert.Equal(t, 3*taskInsertBatchSize, writeErrors.WriteErrors[1].Index)
	assert.ElementsMatch(t, []string{"first-label", "second-label"}, writeErrors.Labels)
	assert.EqualValues(t, 5, calls.Load(), "write errors should not stop later batches")
}

func TestInsertUnorderedConcurrentlyShouldStopStartingBatchesAfterNonWriteErrors(t *testing.T) {
	const numBatches = 20
	fatalErr := mongo.CommandError{Code: 13, Message: "unauthorized"}
	var calls atomic.Int32
	insert := insertTasksFunc(func(_ context.Context, payload []any, _ ...*options.InsertManyOptions) (*mongo.InsertManyResult, error) {
		calls.Add(1)
		id, err := payload[0].(bson.Raw).LookupErr("_id")
		require.NoError(t, err)
		if id.StringValue() == "task-0" {
			return nil, fatalErr
		}
		// Outlast the failing batch, so the failure is seen before a slot frees up.
		time.Sleep(50 * time.Millisecond)
		return nil, nil
	})

	err := makeInsertTestTasks(numBatches*taskInsertBatchSize).insertUnorderedConcurrently(t.Context(), insert, 2)

	assert.Equal(t, fatalErr, err)
	assert.Less(t, calls.Load(), int32(numBatches))
}

func TestInsertUnorderedConcurrentlyShouldRunSequentiallyWithOneBatchOrNoConcurrency(t *testing.T) {
	for name, test := range map[string]struct {
		numTasks    int
		concurrency int
	}{
		"OneBatch":      {numTasks: taskInsertBatchSize, concurrency: taskInsertConcurrency},
		"NoConcurrency": {numTasks: 3 * taskInsertBatchSize, concurrency: 1},
	} {
		t.Run(name, func(t *testing.T) {
			var inFlight, maxInFlight atomic.Int32
			insert := insertTasksFunc(func(context.Context, []any, ...*options.InsertManyOptions) (*mongo.InsertManyResult, error) {
				maxInFlight.Store(max(maxInFlight.Load(), inFlight.Add(1)))
				defer inFlight.Add(-1)
				time.Sleep(5 * time.Millisecond)
				return nil, nil
			})
			require.NoError(t, makeInsertTestTasks(test.numTasks).insertUnorderedConcurrently(t.Context(), insert, test.concurrency))
			assert.EqualValues(t, 1, maxInFlight.Load())
		})
	}
}

func TestTaskInsertConcurrencyForShouldBeSequentialInsideASession(t *testing.T) {
	assert.Equal(t, taskInsertConcurrency, taskInsertConcurrencyFor(t.Context()))

	session, err := evergreen.GetEnvironment().Client().StartSession()
	require.NoError(t, err)
	defer session.EndSession(t.Context())
	assert.Equal(t, 1, taskInsertConcurrencyFor(mongo.NewSessionContext(t.Context(), session)))
}
