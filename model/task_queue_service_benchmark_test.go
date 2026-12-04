package model

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/db/mgo/bson"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/require"
)

func BenchmarkDAGDispatcherBurst(b *testing.B) {
	const hosts = 64
	const tasksPerGroup = 4
	const distroID = "dispatcher-burst-benchmark"
	ctx := b.Context()
	queue := TaskQueue{Distro: distroID}
	dbTasks := make([]any, 0, hosts*tasksPerGroup)
	for group := range hosts {
		for index := range tasksPerGroup {
			item := TaskQueueItem{
				Id:              fmt.Sprintf("dispatcher-burst-%d-%d", group, index),
				Group:           fmt.Sprintf("group-%d", group),
				GroupIndex:      index,
				GroupMaxHosts:   1,
				BuildVariant:    "variant",
				Project:         "project",
				Version:         "version",
				DependenciesMet: true,
			}
			queue.Queue = append(queue.Queue, item)
			dbTask := &task.Task{
				Id: item.Id, DistroId: distroID, TaskGroup: item.Group, TaskGroupMaxHosts: item.GroupMaxHosts,
				BuildVariant: item.BuildVariant, Project: item.Project, Version: item.Version,
				StartTime: utility.ZeroTime, FinishTime: utility.ZeroTime,
			}
			if index < tasksPerGroup-1 {
				dbTask.StartTime = time.Now()
			}
			dbTasks = append(dbTasks, dbTask)
		}
	}
	require.NoError(b, db.InsertMany(ctx, task.Collection, dbTasks...))
	b.Cleanup(func() {
		cleanupCtx := context.WithoutCancel(ctx)
		require.NoError(b, db.RemoveAll(cleanupCtx, task.Collection, bson.M{task.DistroIdKey: distroID}))
		require.NoError(b, RemoveTaskQueues(cleanupCtx, distroID))
	})
	require.NoError(b, queue.Save(ctx))

	for _, scenario := range []struct {
		name    string
		expired bool
	}{
		{name: "WarmQueue"},
		{name: "ExpiredQueue", expired: true},
	} {
		b.Run(scenario.name, func(b *testing.B) {
			latencies := make([]time.Duration, 0, b.N*hosts)
			for b.Loop() {
				b.StopTimer()
				burstQueue := queue
				burstQueue.Queue = slices.Clone(queue.Queue)
				dispatcher, err := newDistroTaskDAGDispatchService(ctx, burstQueue, time.Minute)
				require.NoError(b, err)
				if scenario.expired {
					dispatcher.lastUpdated = time.Time{}
				}
				var wg sync.WaitGroup
				start := make(chan struct{})
				var items [hosts]*TaskQueueItem
				var errs [hosts]error
				var durations [hosts]time.Duration
				for i := range hosts {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						begin := time.Now()
						if errs[i] = dispatcher.Refresh(ctx); errs[i] == nil {
							items[i] = dispatcher.FindNextTask(ctx, TaskSpec{}, time.Time{})
						}
						durations[i] = time.Since(begin)
					}()
				}
				b.StartTimer()
				close(start)
				wg.Wait()
				b.StopTimer()
				seen := make(map[string]bool, hosts)
				for i, item := range items {
					require.NoError(b, errs[i])
					require.NotNil(b, item, "host %d did not receive a task", i)
					require.False(b, seen[item.Id], "task %s was selected twice", item.Id)
					seen[item.Id] = true
				}
				latencies = append(latencies, durations[:]...)
				b.StartTimer()
			}
			slices.Sort(latencies)
			b.ReportMetric(float64(latencies[(len(latencies)*95+99)/100-1])/float64(time.Millisecond), "p95-ms/host")
			b.ReportMetric(float64(latencies[(len(latencies)*99+99)/100-1])/float64(time.Millisecond), "p99-ms/host")
		})
	}
}
