package model

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/db"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/utility"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/mongo"
)

func TestFindActiveTasksForHistory(t *testing.T) {
	defer func() {
		assert.NoError(t, db.ClearCollections(task.Collection))
	}()

	projectId := "evergreen"
	taskName := "test-graphql"
	buildVariant := "ubuntu2204"

	for tName, tCase := range map[string]func(t *testing.T, ctx context.Context){
		"with lower bound only": func(t *testing.T, ctx context.Context) {
			tasks, err := findActiveTasksForHistory(t.Context(), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
				LowerBound:   utility.ToIntPtr(98),
				UpperBound:   nil,
			})
			require.NoError(t, err)
			require.Len(t, tasks, 2)
			assert.Equal(t, "t_4", tasks[0].Id)
			assert.Equal(t, 101, tasks[0].RevisionOrderNumber)
			assert.Equal(t, "t_2", tasks[1].Id)
			assert.Equal(t, 99, tasks[1].RevisionOrderNumber)
		},
		"with upper bound only": func(t *testing.T, ctx context.Context) {
			tasks, err := findActiveTasksForHistory(t.Context(), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
				LowerBound:   nil,
				UpperBound:   utility.ToIntPtr(101),
			})
			require.NoError(t, err)
			require.Len(t, tasks, 2)
			assert.Equal(t, "t_4", tasks[0].Id)
			assert.Equal(t, 101, tasks[0].RevisionOrderNumber)
			assert.Equal(t, "t_2", tasks[1].Id)
			assert.Equal(t, 99, tasks[1].RevisionOrderNumber)
		},
		"limit works with lower bound": func(t *testing.T, ctx context.Context) {
			tasks, err := findActiveTasksForHistory(t.Context(), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
				LowerBound:   utility.ToIntPtr(98),
				UpperBound:   nil,
				Limit:        utility.ToIntPtr(1),
			})
			require.NoError(t, err)
			require.Len(t, tasks, 1)
			// Since lower bound means paginating backwards, older task should be returned.
			assert.Equal(t, "t_2", tasks[0].Id)
			assert.Equal(t, 99, tasks[0].RevisionOrderNumber)
		},
		"limit works with upper bound": func(t *testing.T, ctx context.Context) {
			tasks, err := findActiveTasksForHistory(t.Context(), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
				LowerBound:   nil,
				UpperBound:   utility.ToIntPtr(101),
				Limit:        utility.ToIntPtr(1),
			})
			require.NoError(t, err)
			require.Len(t, tasks, 1)
			// Since upper bound means paginating forwards, newer task should be returned.
			assert.Equal(t, "t_4", tasks[0].Id)
			assert.Equal(t, 101, tasks[0].RevisionOrderNumber)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			assert.NoError(t, db.ClearCollections(task.Collection))

			t1 := task.Task{
				Id:                  "t_1",
				Requester:           evergreen.GithubPRRequester,
				RevisionOrderNumber: 98,
				Activated:           false,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t1.Insert(t.Context()))

			t2 := task.Task{
				Id:                  "t_2",
				Requester:           evergreen.TriggerRequester,
				RevisionOrderNumber: 99,
				Activated:           true,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t2.Insert(t.Context()))

			t3 := task.Task{
				Id:                  "t_3",
				Requester:           evergreen.RepotrackerVersionRequester,
				RevisionOrderNumber: 100,
				Activated:           false,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t3.Insert(t.Context()))

			t4 := task.Task{
				Id:                  "t_4",
				Requester:           evergreen.AdHocRequester,
				RevisionOrderNumber: 101,
				Activated:           true,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t4.Insert(t.Context()))

			tCase(t, t.Context())
		})
	}
}

func TestFindInactiveTasksForHistory(t *testing.T) {
	defer func() {
		assert.NoError(t, db.ClearCollections(task.Collection))
	}()

	projectId := "evergreen"
	taskName := "test-graphql"
	buildVariant := "ubuntu2204"

	for tName, tCase := range map[string]func(t *testing.T, ctx context.Context){
		"with lower bound only": func(t *testing.T, ctx context.Context) {
			tasks, err := findInactiveTasksForHistory(t.Context(), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
				LowerBound:   utility.ToIntPtr(98),
				UpperBound:   nil,
			})
			require.NoError(t, err)
			require.Len(t, tasks, 2)
			assert.Equal(t, "t_5", tasks[0].Id)
			assert.Equal(t, 102, tasks[0].RevisionOrderNumber)
			assert.Equal(t, "t_3", tasks[1].Id)
			assert.Equal(t, 100, tasks[1].RevisionOrderNumber)
		},
		"with upper bound only": func(t *testing.T, ctx context.Context) {
			tasks, err := findInactiveTasksForHistory(t.Context(), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
				LowerBound:   nil,
				UpperBound:   utility.ToIntPtr(102),
			})
			require.NoError(t, err)
			require.Len(t, tasks, 2)
			assert.Equal(t, "t_5", tasks[0].Id)
			assert.Equal(t, 102, tasks[0].RevisionOrderNumber)
			assert.Equal(t, "t_3", tasks[1].Id)
			assert.Equal(t, 100, tasks[1].RevisionOrderNumber)
		},
		"with both lower and upper bounds": func(t *testing.T, ctx context.Context) {
			tasks, err := findInactiveTasksForHistory(t.Context(), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
				LowerBound:   utility.ToIntPtr(98),
				UpperBound:   utility.ToIntPtr(99),
			})
			require.NoError(t, err)
			require.Len(t, tasks, 0)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			assert.NoError(t, db.ClearCollections(task.Collection))
			t1 := task.Task{
				Id:                  "t_1",
				Requester:           evergreen.GithubPRRequester,
				RevisionOrderNumber: 98,
				Activated:           false,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t1.Insert(t.Context()))

			t2 := task.Task{
				Id:                  "t_2",
				Requester:           evergreen.TriggerRequester,
				RevisionOrderNumber: 99,
				Activated:           true,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t2.Insert(t.Context()))

			t3 := task.Task{
				Id:                  "t_3",
				Requester:           evergreen.RepotrackerVersionRequester,
				RevisionOrderNumber: 100,
				Activated:           false,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t3.Insert(t.Context()))

			t4 := task.Task{
				Id:                  "t_4",
				Requester:           evergreen.AdHocRequester,
				RevisionOrderNumber: 101,
				Activated:           true,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t4.Insert(t.Context()))

			t5 := task.Task{
				Id:                  "t_5",
				Requester:           evergreen.AdHocRequester,
				RevisionOrderNumber: 102,
				Activated:           false,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t5.Insert(t.Context()))

			tCase(t, t.Context())
		})
	}
}

func TestFindTasksForHistory(t *testing.T) {
	defer func() {
		assert.NoError(t, db.ClearCollections(task.Collection))
	}()

	projectId := "evergreen"
	taskName := "test-graphql"
	buildVariant := "ubuntu2204"

	for tName, tCase := range map[string]func(t *testing.T, ctx context.Context){
		"errors when both bounds are defined": func(t *testing.T, ctx context.Context) {
			tasks, err := FindTasksForHistory(t.Context(), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
				LowerBound:   utility.ToIntPtr(98),
				UpperBound:   utility.ToIntPtr(102),
			})
			assert.Error(t, err)
			assert.Nil(t, tasks)
		},
		"errors when no bounds are defined": func(t *testing.T, ctx context.Context) {
			tasks, err := FindTasksForHistory(t.Context(), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
				LowerBound:   nil,
				UpperBound:   nil,
			})
			assert.Error(t, err)
			assert.Nil(t, tasks)
		},
		"with lower bound": func(t *testing.T, ctx context.Context) {
			tasks, err := FindTasksForHistory(t.Context(), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
				LowerBound:   utility.ToIntPtr(98),
				UpperBound:   nil,
			})
			require.NoError(t, err)
			require.Len(t, tasks, 4)
			assert.Equal(t, "t_5", tasks[0].Id)
			assert.Equal(t, 102, tasks[0].RevisionOrderNumber)
			assert.Equal(t, "t_4", tasks[1].Id)
			assert.Equal(t, 101, tasks[1].RevisionOrderNumber)
			assert.Equal(t, "t_3", tasks[2].Id)
			assert.Equal(t, 100, tasks[2].RevisionOrderNumber)
			assert.Equal(t, "t_2", tasks[3].Id)
			assert.Equal(t, 99, tasks[3].RevisionOrderNumber)
		},
		"with upper bound": func(t *testing.T, ctx context.Context) {
			tasks, err := FindTasksForHistory(t.Context(), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
				LowerBound:   nil,
				UpperBound:   utility.ToIntPtr(102),
			})
			require.NoError(t, err)
			require.Len(t, tasks, 4)
			assert.Equal(t, "t_5", tasks[0].Id)
			assert.Equal(t, 102, tasks[0].RevisionOrderNumber)
			assert.Equal(t, "t_4", tasks[1].Id)
			assert.Equal(t, 101, tasks[1].RevisionOrderNumber)
			assert.Equal(t, "t_3", tasks[2].Id)
			assert.Equal(t, 100, tasks[2].RevisionOrderNumber)
			assert.Equal(t, "t_2", tasks[3].Id)
			assert.Equal(t, 99, tasks[3].RevisionOrderNumber)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			assert.NoError(t, db.ClearCollections(task.Collection))
			t1 := task.Task{
				Id:                  "t_1",
				Requester:           evergreen.GithubPRRequester,
				RevisionOrderNumber: 98,
				Activated:           true,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t1.Insert(t.Context()))

			t2 := task.Task{
				Id:                  "t_2",
				Requester:           evergreen.TriggerRequester,
				RevisionOrderNumber: 99,
				Activated:           true,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t2.Insert(t.Context()))

			t3 := task.Task{
				Id:                  "t_3",
				Requester:           evergreen.RepotrackerVersionRequester,
				RevisionOrderNumber: 100,
				Activated:           false,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t3.Insert(t.Context()))

			t4 := task.Task{
				Id:                  "t_4",
				Requester:           evergreen.AdHocRequester,
				RevisionOrderNumber: 101,
				Activated:           false,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t4.Insert(t.Context()))

			t5 := task.Task{
				Id:                  "t_5",
				Requester:           evergreen.AdHocRequester,
				RevisionOrderNumber: 102,
				Activated:           true,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
			}
			assert.NoError(t, t5.Insert(t.Context()))

			tCase(t, t.Context())
		})
	}
}

func TestFindTasksForHistoryActiveBoundaries(t *testing.T) {
	for name, tc := range map[string]struct {
		activeOrders []int
		orderOffset  int
		bound        int
		lowerBound   bool
		limit        int
		orders       []int
	}{
		"NoActiveTasksShouldReturnInactiveHistory": {
			bound: 1, lowerBound: true, orders: []int{7, 6, 5, 4, 3, 2, 1},
		},
		"OnlyOlderInactiveTasksShouldReturnInactiveHistory": {
			activeOrders: []int{3, 5}, bound: 2, orders: []int{2, 1},
		},
		"OnlyNewerInactiveTasksShouldReturnInactiveHistory": {
			activeOrders: []int{3, 5}, bound: 6, lowerBound: true, orders: []int{7, 6},
		},
		"NoOlderActiveTaskShouldIncludeTrailingInactiveTasksForShortHistory": {
			activeOrders: []int{3, 5}, bound: 5, orders: []int{5, 4, 3, 2, 1},
		},
		"LongHistoryShouldExcludeTrailingInactiveTasks": {
			activeOrders: []int{maxUnboundedInactiveHistoryOrder + 3, maxUnboundedInactiveHistoryOrder + 5},
			orderOffset:  maxUnboundedInactiveHistoryOrder,
			bound:        maxUnboundedInactiveHistoryOrder + 5,
			orders: []int{
				maxUnboundedInactiveHistoryOrder + 5,
				maxUnboundedInactiveHistoryOrder + 4,
				maxUnboundedInactiveHistoryOrder + 3,
			},
		},
		"NoNewerActiveTaskShouldIncludeLeadingInactiveTasks": {
			activeOrders: []int{3, 5}, bound: 3, lowerBound: true, orders: []int{7, 6, 5, 4, 3},
		},
		"OlderActiveNeighborShouldKeepInactiveGap": {
			activeOrders: []int{1, 3, 7}, bound: 6, limit: 1, orders: []int{6, 5, 4, 3, 2},
		},
		"NewerActiveNeighborShouldKeepInactiveGap": {
			activeOrders: []int{1, 3, 7}, bound: 2, lowerBound: true, limit: 1, orders: []int{6, 5, 4, 3, 2},
		},
		"SingleActiveTaskShouldIncludeTrailingInactiveTasksForShortHistory": {
			activeOrders: []int{4}, bound: 4, orders: []int{4, 3, 2, 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, db.ClearCollections(task.Collection))
			t.Cleanup(func() { assert.NoError(t, db.ClearCollections(task.Collection)) })
			for order := 1; order <= 7; order++ {
				revisionOrder := tc.orderOffset + order
				task := task.Task{
					Id:                  fmt.Sprintf("task_%d", revisionOrder),
					Project:             "project",
					BuildVariant:        "variant",
					DisplayName:         "task",
					Requester:           evergreen.RepotrackerVersionRequester,
					RevisionOrderNumber: revisionOrder,
					Activated:           slices.Contains(tc.activeOrders, revisionOrder),
				}
				require.NoError(t, task.Insert(t.Context()))
			}
			opts := FindTaskHistoryOptions{
				ProjectId:    "project",
				BuildVariant: "variant",
				TaskName:     "task",
				Limit:        utility.ToIntPtr(tc.limit),
			}
			if tc.lowerBound {
				opts.LowerBound = utility.ToIntPtr(tc.bound)
			} else {
				opts.UpperBound = utility.ToIntPtr(tc.bound)
			}
			tasks, err := FindTasksForHistory(t.Context(), opts)
			require.NoError(t, err)
			require.Len(t, tasks, len(tc.orders))
			for i, order := range tc.orders {
				assert.Equal(t, order, tasks[i].RevisionOrderNumber)
			}
		})
	}
}

func TestGetLatestMainlineTask(t *testing.T) {
	assert.NoError(t, db.ClearCollections(task.Collection))
	assert.NoError(t, db.EnsureIndex(task.Collection, mongo.IndexModel{Keys: TaskHistoryIndex}))

	projectId := "evergreen"
	taskName := "test-graphql"
	buildVariant := "ubuntu2204"

	t1 := task.Task{
		Id:                  "t_1",
		Requester:           evergreen.GithubPRRequester,
		RevisionOrderNumber: 102,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t1.Insert(t.Context()))

	t2 := task.Task{
		Id:                  "t_2",
		Requester:           evergreen.PatchVersionRequester,
		RevisionOrderNumber: 101,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t2.Insert(t.Context()))

	t3 := task.Task{
		Id:                  "t_3",
		Requester:           evergreen.TriggerRequester,
		RevisionOrderNumber: 100,
		Activated:           false,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t3.Insert(t.Context()))

	t4 := task.Task{
		Id:                  "t_4",
		Requester:           evergreen.GitTagRequester,
		RevisionOrderNumber: 99,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t4.Insert(t.Context()))

	latestMainlineTask, err := GetLatestMainlineTask(t.Context(), FindTaskHistoryOptions{
		TaskName:     taskName,
		BuildVariant: buildVariant,
		ProjectId:    projectId,
	})
	require.NoError(t, err)
	require.NotNil(t, latestMainlineTask)
	assert.Equal(t, "t_3", latestMainlineTask.Id)
	assert.Equal(t, 100, latestMainlineTask.RevisionOrderNumber)
}

func TestGetOldestMainlineTask(t *testing.T) {
	assert.NoError(t, db.ClearCollections(task.Collection))
	assert.NoError(t, db.EnsureIndex(task.Collection, mongo.IndexModel{Keys: TaskHistoryIndex}))

	projectId := "evergreen"
	taskName := "test-graphql"
	buildVariant := "ubuntu2204"

	t1 := task.Task{
		Id:                  "t_1",
		Requester:           evergreen.GithubPRRequester,
		RevisionOrderNumber: 98,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t1.Insert(t.Context()))

	t2 := task.Task{
		Id:                  "t_2",
		Requester:           evergreen.PatchVersionRequester,
		RevisionOrderNumber: 99,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t2.Insert(t.Context()))

	t3 := task.Task{
		Id:                  "t_3",
		Requester:           evergreen.TriggerRequester,
		RevisionOrderNumber: 100,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t3.Insert(t.Context()))

	t4 := task.Task{
		Id:                  "t_4",
		Requester:           evergreen.GitTagRequester,
		RevisionOrderNumber: 101,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t4.Insert(t.Context()))

	oldestMainlineTask, err := GetOldestMainlineTask(t.Context(), FindTaskHistoryOptions{
		TaskName:     taskName,
		BuildVariant: buildVariant,
		ProjectId:    projectId,
	})
	require.NoError(t, err)
	require.NotNil(t, oldestMainlineTask)
	assert.Equal(t, "t_3", oldestMainlineTask.Id)
	assert.Equal(t, 100, oldestMainlineTask.RevisionOrderNumber)
}

func TestGetNewerActiveMainlineTask(t *testing.T) {
	assert.NoError(t, db.ClearCollections(task.Collection))

	projectId := "evergreen"
	taskName := "test-graphql"
	buildVariant := "ubuntu2204"

	t1 := task.Task{
		Id:                  "t_1",
		Requester:           evergreen.TriggerRequester,
		RevisionOrderNumber: 98,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t1.Insert(t.Context()))

	t2 := task.Task{
		Id:                  "t_2",
		Requester:           evergreen.PatchVersionRequester,
		RevisionOrderNumber: 99,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t2.Insert(t.Context()))

	t3 := task.Task{
		Id:                  "t_3",
		Requester:           evergreen.TriggerRequester,
		RevisionOrderNumber: 100,
		Activated:           false,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t3.Insert(t.Context()))

	t4 := task.Task{
		Id:                  "t_4",
		Requester:           evergreen.GitTagRequester,
		RevisionOrderNumber: 101,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t4.Insert(t.Context()))

	t5 := task.Task{
		Id:                  "t_5",
		Requester:           evergreen.GitTagRequester,
		RevisionOrderNumber: 102,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t5.Insert(t.Context()))

	newerActiveTask, err := getNewerActiveMainlineTask(t.Context(), t1)
	require.NoError(t, err)
	require.NotNil(t, newerActiveTask)
	assert.Equal(t, "t_4", newerActiveTask.Id)
	assert.Equal(t, 101, newerActiveTask.RevisionOrderNumber)
}

func TestGetOlderActiveMainlineTask(t *testing.T) {
	assert.NoError(t, db.ClearCollections(task.Collection))

	projectId := "evergreen"
	taskName := "test-graphql"
	buildVariant := "ubuntu2204"

	t1 := task.Task{
		Id:                  "t_1",
		Requester:           evergreen.TriggerRequester,
		RevisionOrderNumber: 98,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t1.Insert(t.Context()))

	t2 := task.Task{
		Id:                  "t_2",
		Requester:           evergreen.RepotrackerVersionRequester,
		RevisionOrderNumber: 99,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t2.Insert(t.Context()))

	t3 := task.Task{
		Id:                  "t_3",
		Requester:           evergreen.PatchVersionRequester,
		RevisionOrderNumber: 100,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t3.Insert(t.Context()))

	t4 := task.Task{
		Id:                  "t_4",
		Requester:           evergreen.GitTagRequester,
		RevisionOrderNumber: 101,
		Activated:           false,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t4.Insert(t.Context()))

	t5 := task.Task{
		Id:                  "t_5",
		Requester:           evergreen.GitTagRequester,
		RevisionOrderNumber: 102,
		Activated:           true,
		Project:             projectId,
		DisplayName:         taskName,
		BuildVariant:        buildVariant,
	}
	assert.NoError(t, t5.Insert(t.Context()))

	olderActiveTask, err := getOlderActiveMainlineTask(t.Context(), t5)
	require.NoError(t, err)
	require.NotNil(t, olderActiveTask)
	assert.Equal(t, "t_2", olderActiveTask.Id)
	assert.Equal(t, 99, olderActiveTask.RevisionOrderNumber)
}

func TestGetTaskOrderByDate(t *testing.T) {
	defer func() {
		assert.NoError(t, db.ClearCollections(task.Collection))
	}()

	projectId := "evergreen"
	taskName := "test-graphql"
	buildVariant := "ubuntu2204"

	for tName, tCase := range map[string]func(t *testing.T, ctx context.Context){
		"returns correct task order on or before given date": func(t *testing.T, ctx context.Context) {
			order, err := GetTaskOrderByDate(t.Context(), time.Date(2024, time.August, 13, 0, 0, 0, 0, time.UTC), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
			})
			require.NoError(t, err)
			assert.Equal(t, 100, order)
		},
		"errors when no task is found on or before given date": func(t *testing.T, ctx context.Context) {
			order, err := GetTaskOrderByDate(t.Context(), time.Date(2020, time.August, 0, 0, 0, 0, 0, time.UTC), FindTaskHistoryOptions{
				TaskName:     taskName,
				BuildVariant: buildVariant,
				ProjectId:    projectId,
			})
			assert.Error(t, err)
			assert.Equal(t, 0, order)
		},
	} {
		t.Run(tName, func(t *testing.T) {
			assert.NoError(t, db.ClearCollections(task.Collection))
			t1 := task.Task{
				Id:                  "t_1",
				Requester:           evergreen.TriggerRequester,
				RevisionOrderNumber: 98,
				Activated:           true,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
				CreateTime:          time.Date(2024, time.June, 12, 12, 0, 0, 0, time.UTC),
			}
			assert.NoError(t, t1.Insert(t.Context()))

			t2 := task.Task{
				Id:                  "t_2",
				Requester:           evergreen.RepotrackerVersionRequester,
				RevisionOrderNumber: 99,
				Activated:           true,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
				CreateTime:          time.Date(2024, time.July, 12, 12, 0, 0, 0, time.UTC),
			}
			assert.NoError(t, t2.Insert(t.Context()))

			t3 := task.Task{
				Id:                  "t_3",
				Requester:           evergreen.AdHocRequester,
				RevisionOrderNumber: 100,
				Activated:           true,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
				CreateTime:          time.Date(2024, time.August, 12, 12, 0, 0, 0, time.UTC),
			}
			assert.NoError(t, t3.Insert(t.Context()))

			t4 := task.Task{
				Id:                  "t_4",
				Requester:           evergreen.GitTagRequester,
				RevisionOrderNumber: 101,
				Activated:           false,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
				CreateTime:          time.Date(2024, time.September, 12, 12, 0, 0, 0, time.UTC),
			}
			assert.NoError(t, t4.Insert(t.Context()))

			t5 := task.Task{
				Id:                  "t_5",
				Requester:           evergreen.GitTagRequester,
				RevisionOrderNumber: 102,
				Activated:           true,
				Project:             projectId,
				DisplayName:         taskName,
				BuildVariant:        buildVariant,
				CreateTime:          time.Date(2024, time.October, 12, 12, 0, 0, 0, time.UTC),
			}
			assert.NoError(t, t5.Insert(t.Context()))

			tCase(t, t.Context())
		})
	}
}

func TestGetTaskHistoryQueryLimit(t *testing.T) {
	for tName, tCase := range map[string]struct {
		limit    *int
		expected int
	}{
		"NilLimitShouldUseDefault":         {limit: nil, expected: defaultTaskHistoryLimit},
		"ZeroLimitShouldUseDefault":        {limit: utility.ToIntPtr(0), expected: defaultTaskHistoryLimit},
		"NegativeLimitShouldUseDefault":    {limit: utility.ToIntPtr(-5), expected: defaultTaskHistoryLimit},
		"LimitWithinMaxShouldBeUnchanged":  {limit: utility.ToIntPtr(100), expected: 100},
		"LimitAtMaxShouldBeUnchanged":      {limit: utility.ToIntPtr(maxTaskHistoryLimit), expected: maxTaskHistoryLimit},
		"LimitAboveMaxShouldBeCappedAtMax": {limit: utility.ToIntPtr(maxTaskHistoryLimit + 1), expected: maxTaskHistoryLimit},
	} {
		t.Run(tName, func(t *testing.T) {
			assert.Equal(t, tCase.expected, getTaskHistoryQueryLimit(tCase.limit))
		})
	}
}
