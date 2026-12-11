package model

import (
	"context"
	"sync"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model/distro"
	"github.com/pkg/errors"
)

type TaskQueueItemDispatcher interface {
	RefreshFindNextTask(context.Context, string, TaskSpec, time.Time) (*TaskQueueItem, error)
}

type CachedDispatcher interface {
	Refresh(ctx context.Context, waitForFresh bool) error
	FindNextTask(context.Context, TaskSpec, time.Time) *TaskQueueItem
	Type() string
}

type dispatchSkipsKey struct{}

// NewDispatchSkipsContext returns a context that counts the number of tasks
// skipped in a next_task attempt.
func NewDispatchSkipsContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, dispatchSkipsKey{}, new(int))
}

// RecordDispatchSkip increments the context's dispatch skip counter.
func RecordDispatchSkip(ctx context.Context) {
	if count, ok := ctx.Value(dispatchSkipsKey{}).(*int); ok {
		*count++
	}
}

// DispatchSkipsFromContext returns the number of dispatch skips recorded in
// the context.
func DispatchSkipsFromContext(ctx context.Context) int {
	if count, ok := ctx.Value(dispatchSkipsKey{}).(*int); ok {
		return *count
	}
	return 0
}

type taskDispatchService struct {
	cachedDispatchers map[string]CachedDispatcher
	mu                sync.RWMutex
	ttl               time.Duration
	useAliases        bool
}

func NewTaskDispatchService(ttl time.Duration) TaskQueueItemDispatcher {
	return &taskDispatchService{
		ttl:               ttl,
		cachedDispatchers: map[string]CachedDispatcher{},
	}
}

func NewTaskDispatchAliasService(ttl time.Duration) TaskQueueItemDispatcher {
	return &taskDispatchService{
		ttl:               ttl,
		useAliases:        true,
		cachedDispatchers: map[string]CachedDispatcher{},
	}
}

func (s *taskDispatchService) RefreshFindNextTask(ctx context.Context, distroID string, spec TaskSpec, amiUpdatedTime time.Time) (*TaskQueueItem, error) {
	distroDispatchService, err := s.ensureQueue(ctx, distroID)
	if err != nil {
		return nil, errors.WithStack(err)
	}

	if err := distroDispatchService.Refresh(ctx, spec.Group != ""); err != nil {
		return nil, errors.WithStack(err)
	}
	return distroDispatchService.FindNextTask(ctx, spec, amiUpdatedTime), nil
}

func (s *taskDispatchService) ensureQueue(ctx context.Context, distroID string) (CachedDispatcher, error) {
	d := distro.Distro{}
	foundDistro, err := distro.FindOneId(ctx, distroID)
	if err != nil {
		return nil, errors.Wrapf(err, "finding distro '%s'", distroID)
	}
	if foundDistro != nil {
		d = *foundDistro
	}

	// If there is a "distro": *basicCachedDispatcherImpl in the cachedDispatchers map, return that.
	// Otherwise, get the "distro"'s taskQueue from the database; seed its cachedDispatcher; put that in the map and return it.
	s.mu.Lock()
	defer s.mu.Unlock()

	distroDispatchService, ok := s.cachedDispatchers[distroID]
	if ok && distroDispatchService.Type() == d.DispatcherSettings.Version {
		return distroDispatchService, nil
	}

	var taskQueue TaskQueue
	if s.useAliases {
		taskQueue, err = FindDistroSecondaryTaskQueue(ctx, distroID)
	} else {
		taskQueue, err = FindDistroTaskQueue(ctx, distroID)
	}

	if err != nil {
		return nil, errors.WithStack(errors.Wrap(err, "finding task queue"))
	}

	switch d.DispatcherSettings.Version {
	case evergreen.DispatcherVersionRevisedWithDependencies:
		queue, err := newDistroTaskDAGDispatchService(ctx, taskQueue, s.ttl)
		if err != nil {
			return nil, err
		}
		queue.useAliases = s.useAliases
		distroDispatchService = queue
	default:
		return nil, errors.Errorf("invalid dispatcher version '%s'", d.DispatcherSettings.Version)
	}

	s.cachedDispatchers[distroID] = distroDispatchService
	return distroDispatchService, nil
}
