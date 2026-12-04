package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDAGDispatcherRefreshServesCurrentQueueAndPreservesClaims(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	initial := TaskQueue{Distro: "refresh-test", Queue: []TaskQueueItem{
		{Id: "old-only", DependenciesMet: true},
		{Id: "shared", DependenciesMet: true, Group: "group", GroupMaxHosts: 1},
	}}
	dispatcher, err := newDistroTaskDAGDispatchService(ctx, initial, time.Minute)
	require.NoError(t, err)
	oldQueue := dispatcher.dagDispatchQueue
	dispatcher.lastUpdated = time.Time{}
	started, release := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- dispatcher.refresh(ctx, func(context.Context, string) (TaskQueue, error) {
			close(started)
			select {
			case <-release:
				return TaskQueue{Queue: []TaskQueueItem{
					{Id: "shared", DependenciesMet: true, Group: "group", GroupMaxHosts: 1},
					{Id: "new-only", DependenciesMet: true},
				}}, nil
			case <-ctx.Done():
				return TaskQueue{}, ctx.Err()
			}
		})
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("refresh did not start")
	}

	require.NoError(t, dispatcher.refresh(ctx, func(context.Context, string) (TaskQueue, error) {
		return TaskQueue{}, errors.New("started a concurrent load")
	}))
	require.Same(t, oldQueue, dispatcher.currentQueue(nil))
	groupID := compositeGroupID("group", "", "", "")
	unit := oldQueue.taskGroups[groupID]
	require.NotNil(t, unit)
	require.NotNil(t, dispatcher.tryClaimTask(ctx, oldQueue, unit.tasks[0], unit, true, nil))
	close(release)
	require.NoError(t, <-finished)

	replacement := dispatcher.currentQueue(nil)
	require.NotSame(t, oldQueue, replacement)
	assert.Nil(t, replacement.getNodeByItemID("old-only"))
	assert.NotNil(t, replacement.getNodeByItemID("new-only"))
	currentGroup := replacement.taskGroups[groupID]
	require.NotNil(t, currentGroup)
	require.NotEmpty(t, currentGroup.tasks)
	assert.True(t, currentGroup.tasks[0].IsDispatched)
	oldNode := oldQueue.getNodeByItemID("old-only")
	require.NotNil(t, oldNode)
	assert.Nil(t, dispatcher.tryClaimTask(ctx, oldQueue, oldQueue.getItemByNodeID(oldNode.ID()), nil, false, nil))
}

func TestDAGDispatcherFailedRefreshKeepsQueueAndAllowsRetry(t *testing.T) {
	ctx := t.Context()
	dispatcher, err := newDistroTaskDAGDispatchService(ctx, TaskQueue{Queue: []TaskQueueItem{{Id: "old"}}}, time.Minute)
	require.NoError(t, err)
	oldQueue := dispatcher.dagDispatchQueue
	dispatcher.lastUpdated = time.Time{}
	loadErr := errors.New("load failed")
	require.ErrorIs(t, dispatcher.refresh(ctx, func(context.Context, string) (TaskQueue, error) {
		return TaskQueue{}, loadErr
	}), loadErr)
	assert.Same(t, oldQueue, dispatcher.currentQueue(nil))
	require.NoError(t, dispatcher.refresh(ctx, func(context.Context, string) (TaskQueue, error) {
		return TaskQueue{Queue: []TaskQueueItem{{Id: "new"}}}, nil
	}))
	assert.NotNil(t, dispatcher.getNodeByItemID("new"))
}

func TestDAGDispatcherRefreshKeepsAliasQueue(t *testing.T) {
	const distroID = "alias-refresh-test"
	ctx := t.Context()
	primary := TaskQueue{Distro: distroID, Queue: []TaskQueueItem{{Id: "primary"}}}
	alias := TaskQueue{Distro: distroID, Queue: []TaskQueueItem{{Id: "alias-before-refresh"}}, DistroQueueInfo: DistroQueueInfo{SecondaryQueue: true}}
	require.NoError(t, primary.Save(ctx))
	t.Cleanup(func() { require.NoError(t, RemoveTaskQueues(context.WithoutCancel(ctx), distroID)) })
	dispatcher, err := newDistroTaskDAGDispatchService(ctx, alias, time.Minute)
	require.NoError(t, err)
	dispatcher.useAliases = true
	dispatcher.lastUpdated = time.Time{}
	alias.Queue = []TaskQueueItem{{Id: "alias-after-refresh"}}
	require.NoError(t, alias.Save(ctx))
	require.NoError(t, dispatcher.Refresh(ctx))
	assert.NotNil(t, dispatcher.getNodeByItemID("alias-after-refresh"))
	assert.Nil(t, dispatcher.getNodeByItemID("primary"))
}

func TestDAGDispatcherBusyGroupAllowsStandaloneDispatch(t *testing.T) {
	const distroID = "busy-group-test"
	ctx := t.Context()
	grouped := TaskQueueItem{
		Id: "busy-group-task", Group: "group", GroupMaxHosts: 1, DependenciesMet: true,
		BuildVariant: "variant", Project: "project", Version: "version",
	}
	standalone := TaskQueueItem{Id: "busy-group-standalone", DependenciesMet: true}
	require.NoError(t, db.InsertMany(ctx, task.Collection,
		&task.Task{Id: grouped.Id, TaskGroup: grouped.Group, TaskGroupMaxHosts: 1, BuildVariant: grouped.BuildVariant,
			Project: grouped.Project, Version: grouped.Version, DistroId: distroID},
		&task.Task{Id: standalone.Id, DistroId: distroID},
	))
	t.Cleanup(func() {
		require.NoError(t, db.RemoveAll(context.WithoutCancel(ctx), task.Collection, bson.M{task.DistroIdKey: distroID}))
	})
	dispatcher, err := newDistroTaskDAGDispatchService(ctx, TaskQueue{Distro: distroID, Queue: []TaskQueueItem{grouped, standalone}}, time.Minute)
	require.NoError(t, err)
	unit := dispatcher.taskGroups[compositeGroupID(grouped.Group, grouped.BuildVariant, grouped.Project, grouped.Version)]
	require.NotNil(t, unit)
	unit.lookup <- struct{}{}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	t.Cleanup(cancel)
	next := dispatcher.FindNextTask(lookupCtx, TaskSpec{}, time.Time{})
	require.NotNil(t, next)
	assert.Equal(t, standalone.Id, next.Id)
	<-unit.lookup
	next = dispatcher.FindNextTask(lookupCtx, TaskSpec{}, time.Time{})
	require.NotNil(t, next)
	assert.Equal(t, grouped.Id, next.Id)
	assert.Nil(t, dispatcher.FindNextTask(lookupCtx, TaskSpec{}, time.Time{}))
}
