package model

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/evergreen/model/host"
	"github.com/evergreen-ci/evergreen/model/task"
	"github.com/evergreen-ci/utility"
	"github.com/mongodb/grip"
	"github.com/mongodb/grip/message"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"gonum.org/v1/gonum/graph"
	"gonum.org/v1/gonum/graph/multi"
	"gonum.org/v1/gonum/graph/topo"
)

const (
	DAGDispatcher                 = "DAG-task-dispatcher"
	dispatcherSkipReasonAttribute = "evergreen.dispatcher.skip_reason"
)

type basicCachedDAGDispatcherImpl struct {
	mu sync.RWMutex
	*dagDispatchQueue
	distroID    string
	useAliases  bool
	ttl         time.Duration
	lastUpdated time.Time
	refreshing  *dispatchQueueRefresh
}

// A published queue keeps the same graph and node maps until it is replaced.
// Its dispatch flags and task group membership are protected by the dispatcher mutex.
type dagDispatchQueue struct {
	distroID    string
	graph       *multi.DirectedGraph
	sorted      []graph.Node
	itemNodeMap map[string]graph.Node
	nodeItemMap map[int64]*TaskQueueItem
	taskGroups  map[string]*schedulableUnit
	replaced    chan struct{}
}

type dispatchQueueRefresh struct {
	done          chan struct{}
	claims        map[string]struct{}
	blockedGroups map[string]struct{}
}

// schedulableUnit represents a unit of tasks that must be kept together in the queue because they
// are pinned to some number of hosts. That is, it represents tasks and task groups, but it does
// _not_ represent builds or DAGs of tasks and their dependencies.
type schedulableUnit struct {
	id           string
	runningHosts int // number of hosts unit is currently running on
	maxHosts     int // number of hosts unit can run on
	tasks        []*TaskQueueItem
	lookup       chan struct{}
}

// newDistroTaskDAGDispatchService creates a basicCachedDAGDispatcherImpl from a slice of TaskQueueItems.
func newDistroTaskDAGDispatchService(ctx context.Context, taskQueue TaskQueue, ttl time.Duration) (*basicCachedDAGDispatcherImpl, error) {
	d := &basicCachedDAGDispatcherImpl{
		dagDispatchQueue: &dagDispatchQueue{replaced: make(chan struct{})},
		distroID:         taskQueue.Distro,
		ttl:              ttl,
	}

	if taskQueue.Length() != 0 {
		if err := d.rebuild(ctx, taskQueue.Queue); err != nil {
			return nil, errors.Wrapf(err, "creating distro DAG task dispatch service for distro '%s'", taskQueue.Distro)
		}
	}

	return d, nil
}

func (d *basicCachedDAGDispatcherImpl) Type() string {
	return evergreen.DispatcherVersionRevisedWithDependencies
}

func (d *basicCachedDAGDispatcherImpl) Refresh(ctx context.Context) error {
	loadQueue := FindDistroTaskQueue
	if d.useAliases {
		loadQueue = FindDistroSecondaryTaskQueue
	}
	return d.refresh(ctx, loadQueue)
}

func (d *basicCachedDAGDispatcherImpl) refresh(ctx context.Context, loadQueue func(context.Context, string) (TaskQueue, error)) error {
	d.mu.RLock()
	fresh := !shouldRefreshCached(d.ttl, d.lastUpdated)
	d.mu.RUnlock()
	if fresh {
		return nil
	}

	var refresh *dispatchQueueRefresh
	for {
		d.mu.Lock()
		if !shouldRefreshCached(d.ttl, d.lastUpdated) {
			d.mu.Unlock()
			return nil
		}
		if d.refreshing == nil {
			refresh = &dispatchQueueRefresh{
				done:          make(chan struct{}),
				claims:        make(map[string]struct{}),
				blockedGroups: make(map[string]struct{}),
			}
			d.refreshing = refresh
			d.mu.Unlock()
			break
		}
		done := d.refreshing.done
		hasQueue := len(d.sorted) != 0
		d.mu.Unlock()
		if hasQueue {
			return nil
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	ctx, span := tracer.Start(ctx, "RefreshTaskDispatchQueue", trace.WithAttributes(attribute.String(evergreen.DistroIDOtelAttribute, d.distroID)))
	defer span.End()
	var timing *dispatchLockTiming
	if span.IsRecording() {
		timing = &dispatchLockTiming{}
		defer timing.setAttributes(span)
	}

	taskQueue, err := loadQueue(ctx, d.distroID)
	var replacement dagDispatchQueue
	if err == nil {
		err = errors.Wrapf(replacement.build(ctx, d.distroID, taskQueue.Queue), "building the directed graph for distro '%s'", d.distroID)
	}

	defer timing.lock(&d.mu)()
	defer func() {
		close(refresh.done)
		d.refreshing = nil
	}()
	if err != nil {
		return errors.WithStack(err)
	}
	// The database snapshot can predate claims made while it was being loaded.
	for id := range refresh.claims {
		if node := replacement.getNodeByItemID(id); node != nil {
			replacement.getItemByNodeID(node.ID()).IsDispatched = true
		}
	}
	for id := range refresh.blockedGroups {
		delete(replacement.taskGroups, id)
	}
	d.installQueue(&replacement)
	return nil
}

func (d *dagDispatchQueue) addItem(item *TaskQueueItem) {
	node := d.graph.NewNode()
	d.graph.AddNode(node)
	d.nodeItemMap[node.ID()] = item
	d.itemNodeMap[item.Id] = node
}

func (d *dagDispatchQueue) getItemByNodeID(id int64) *TaskQueueItem {
	if item, ok := d.nodeItemMap[id]; ok {
		return item
	}

	return nil
}

func (d *dagDispatchQueue) getNodeByItemID(id string) graph.Node {
	if node, ok := d.itemNodeMap[id]; ok {
		return node
	}

	return nil
}

// Each node is a task and each edge definition represents a dependency: an edge (A, B) means that B depends on A.
// There is a dependency <from> A <to> B.
func (d *dagDispatchQueue) addEdge(ctx context.Context, fromID, toID string) error {
	fromNode := d.getNodeByItemID(fromID)
	toNode := d.getNodeByItemID(toID)

	// The "depend_on" <from> task is not in the DAG so we don't need an edge.
	if fromNode == nil {
		return nil
	}

	// A Node for the "dependent" <to> task is not present in the DAG.
	if toNode == nil {
		grip.Warning(ctx, message.Fields{
			"dispatcher":         DAGDispatcher,
			"function":           "addEdge",
			"message":            "a Node for a dependent taskQueueItem is not present in the DAG",
			"depends_on_task_id": fromID,
			"dependent_task_id":  toID,
			"distro_id":          d.distroID,
		})

		return errors.Errorf("a node for the dependent task queue item '%s' is not present in the DAG for distro '%s'", toID, d.distroID)
	}

	line := multi.Line{
		F: multi.Node(fromNode.ID()),
		T: multi.Node(toNode.ID()),
	}
	d.graph.SetLine(line)

	return nil
}

func (d *basicCachedDAGDispatcherImpl) rebuild(ctx context.Context, items []TaskQueueItem) error {
	var queue dagDispatchQueue
	if err := queue.build(ctx, d.distroID, items); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.installQueue(&queue)
	return nil
}

func (d *basicCachedDAGDispatcherImpl) installQueue(queue *dagDispatchQueue) {
	close(d.replaced)
	d.dagDispatchQueue = queue
	d.lastUpdated = time.Now()
}

func (d *dagDispatchQueue) build(ctx context.Context, distroID string, items []TaskQueueItem) error {
	d.distroID = distroID
	d.replaced = make(chan struct{})
	d.graph = multi.NewDirectedGraph()
	d.itemNodeMap = make(map[string]graph.Node, len(items))
	d.nodeItemMap = make(map[int64]*TaskQueueItem, len(items))
	d.taskGroups = make(map[string]*schedulableUnit)

	for i := range items {
		items[i].queueIndex = i
		d.addItem(&items[i])
	}

	// Use the same queue items for the graph and task groups so a claim updates both.
	for i := range items {
		item := &items[i]
		if item.Group != "" {
			// If it's the first time encountering the task group create an entry for it in the taskGroups map.
			// Otherwise, append to the taskQueueItem array in the map.
			id := compositeGroupID(item.Group, item.BuildVariant, item.Project, item.Version)
			unit := d.taskGroups[id]
			if unit == nil {
				unit = &schedulableUnit{
					id:       id,
					maxHosts: item.GroupMaxHosts,
					lookup:   make(chan struct{}, 1),
				}
				d.taskGroups[id] = unit
			}
			unit.tasks = append(unit.tasks, item)
		}
	}

	// Reorder the schedulableUnit.tasks by taskQueueItem.GroupIndex.
	// For a single host task group (MaxHosts: 1) this ensures that its tasks are dispatched in the desired order.
	for _, su := range d.taskGroups {
		sort.SliceStable(su.tasks, func(i, j int) bool { return su.tasks[i].GroupIndex < su.tasks[j].GroupIndex })
	}

	for _, item := range items {
		for _, dependency := range item.Dependencies {
			// addEdge(A, B) means that B depends on A.
			if err := d.addEdge(ctx, dependency, item.Id); err != nil {
				return errors.Wrap(err, "adding edge")
			}
		}
	}

	// Order nodes at the same topological level by their position in the scheduler-sorted queue
	// so that root tasks maintain the scheduler's composite ranking (TotalValue).
	order := func(nodes []graph.Node) {
		sort.Slice(nodes, func(i, j int) bool {
			itemI := d.nodeItemMap[nodes[i].ID()]
			itemJ := d.nodeItemMap[nodes[j].ID()]
			if itemI == nil || itemJ == nil {
				return nodes[i].ID() < nodes[j].ID()
			}
			return itemI.queueIndex < itemJ.queueIndex
		})
	}
	sorted, err := topo.SortStabilized(d.graph, order)
	if err != nil {
		unorderableNodes, ok := err.(topo.Unorderable)
		if !ok {
			grip.Alert(ctx, message.WrapError(err, message.Fields{
				"dispatcher":                 DAGDispatcher,
				"function":                   "rebuild",
				"message":                    "problem ordering the tasks and associated dependencies within the DirectedGraph",
				"distro_id":                  distroID,
				"initial_num_taskqueueitems": len(items),
				"num_task_groups":            len(d.taskGroups),
			}))

			return errors.Wrap(err, "topologically sorting the dependency graph")
		}

		cycles := make([][]string, 0, len(unorderableNodes))
		for _, cycle := range unorderableNodes {
			cycleIDs := make([]string, 0, len(cycle))
			for _, node := range cycle {
				cycleIDs = append(cycleIDs, d.nodeItemMap[node.ID()].Id)
			}
			cycles = append(cycles, cycleIDs)
		}
		grip.Error(ctx, message.Fields{
			"dispatcher": DAGDispatcher,
			"function":   "rebuild",
			"message":    "tasks in the queue form dependency cycle(s)",
			"cycles":     cycles,
			"distro_id":  distroID,
		})
	}
	d.sorted = sorted

	return nil
}

// FindNextTask returns the next dispatchable task in the queue.
func (d *basicCachedDAGDispatcherImpl) FindNextTask(ctx context.Context, spec TaskSpec, amiUpdatedTime time.Time) *TaskQueueItem {
	ctx, span := tracer.Start(ctx, "FindNextTask", trace.WithAttributes(
		attribute.String(evergreen.DistroIDOtelAttribute, d.distroID),
		attribute.String(evergreen.ProjectIDOtelAttribute, spec.Project),
		attribute.String(evergreen.VersionIDOtelAttribute, spec.Version),
		attribute.String(evergreen.BuildNameOtelAttribute, spec.BuildVariant),
	))
	defer span.End()
	var timing *dispatchLockTiming
	if span.IsRecording() {
		timing = &dispatchLockTiming{}
		defer timing.setAttributes(span)
	}

	if spec.Group != "" {
		span.SetAttributes(
			attribute.String(evergreen.TaskGroupOtelAttribute, spec.Group),
			attribute.Int(evergreen.TaskGroupMaxHostsOtelAttribute, spec.GroupMaxHosts),
		)
	}
	for ctx.Err() == nil {
		queue := d.currentQueue(timing)
		if next := d.findNextTask(ctx, queue, spec, amiUpdatedTime, timing); next != nil {
			return next
		}
		if !d.waitForReplacement(ctx, queue, timing) {
			break
		}
	}
	return nil
}

func (d *basicCachedDAGDispatcherImpl) currentQueue(timing *dispatchLockTiming) *dagDispatchQueue {
	defer timing.lock(d.mu.RLocker())()
	return d.dagDispatchQueue
}

func (d *basicCachedDAGDispatcherImpl) waitForReplacement(ctx context.Context, queue *dagDispatchQueue, timing *dispatchLockTiming) bool {
	unlock := timing.lock(d.mu.RLocker())
	refreshing := d.refreshing
	unlock()
	select {
	case <-queue.replaced:
		return true
	default:
	}
	if refreshing == nil {
		return false
	}
	// A stale queue can run out of work while a replacement is being built.
	select {
	case <-refreshing.done:
		return queue != d.currentQueue(timing)
	case <-ctx.Done():
		return false
	}
}

func (d *basicCachedDAGDispatcherImpl) findNextTask(ctx context.Context, queue *dagDispatchQueue, spec TaskSpec, amiUpdatedTime time.Time, timing *dispatchLockTiming) *TaskQueueItem {
	if spec.Group != "" {
		groupID := compositeGroupID(spec.Group, spec.BuildVariant, spec.Project, spec.Version)
		next, _, _ := d.findTaskGroupTask(ctx, queue, groupID, taskGroupDispatchOptions{wait: true}, timing)
		if next != nil {
			return next
		}
		// Returning work from a different group can trigger teardown on this host.
		if d.waitForReplacement(ctx, queue, timing) || ctx.Err() != nil {
			return nil
		}
	}
	span := trace.SpanFromContext(ctx)
	settings := evergreen.GetEnvironment().Settings()
	// Continue even if we can't count large parser projects; this may just mean we schedule a slightly higher number of expensive tasks.
	numLargeParserProjectTasks, err := task.CountLargeParserProjectTasks(ctx)
	if err != nil {
		grip.Warning(ctx, message.WrapError(err, message.Fields{
			"dispatcher": DAGDispatcher,
			"function":   "FindNextTask",
			"message":    "problem getting num large parser project tasks",
		}))
	}

	dependencyCaches := make(map[string]task.Task)
	visitedGroups := map[string]struct{}{}
	var busyGroups []string
	groupOptions := taskGroupDispatchOptions{settings: settings, numLargeParserProjectTasks: numLargeParserProjectTasks}
	for _, node := range queue.sorted {
		if ctx.Err() != nil {
			return nil
		}
		select {
		case <-queue.replaced:
			return nil
		default:
		}
		// topo.SortStabilized represents nodes in a dependency cycle with a nil Node.
		if node == nil {
			continue
		}

		item := queue.getItemByNodeID(node.ID())
		if item == nil {
			continue
		}

		// TODO Consider checking if the state of any task has changed, which could unblock later tasks in the queue.
		// Currently, we just wait for the dispatcher's in-memory queue to refresh.

		// If maxHosts is not set, this is not a task group.
		if item.GroupMaxHosts == 0 {
			if !item.DependenciesMet {
				RecordDispatchSkip(ctx)
				continue
			}
			if !d.tryReserveStandaloneTask(ctx, queue, item, timing) {
				RecordDispatchSkip(ctx)
				continue
			}
			nextTaskFromDB, err := task.FindOneId(ctx, item.Id)
			if err != nil {
				grip.WarningWhen(ctx, !errors.Is(err, context.Canceled), message.WrapError(err, message.Fields{
					"dispatcher": DAGDispatcher,
					"function":   "FindNextTask",
					"message":    "problem finding task in db",
					"task_id":    item.Id,
					"distro_id":  d.distroID,
				}))
				return nil
			}
			if nextTaskFromDB == nil {
				grip.Warning(ctx, message.Fields{
					"dispatcher": DAGDispatcher,
					"function":   "FindNextTask",
					"message":    "task from db not found",
					"task_id":    item.Id,
					"distro_id":  d.distroID,
				})
				return nil
			}

			if !utility.IsZeroTime(nextTaskFromDB.StartTime) {
				RecordDispatchSkip(ctx)
				continue
			}

			// Skip the task if it's estimated to create more tasks than the generate task limit.
			generateTasksLimit := settings.TaskLimits.MaxPendingGeneratedTasks
			tasksToGenerate := utility.FromIntPtr(nextTaskFromDB.EstimatedNumGeneratedTasks)
			if generateTasksLimit > 0 && tasksToGenerate > 0 {
				pendingGenerateTasks, err := task.GetPendingGenerateTasks(ctx)
				if err != nil {
					grip.Warning(ctx, message.WrapError(err, message.Fields{
						"dispatcher": DAGDispatcher,
						"function":   "FindNextTask",
						"message":    "problem getting pending generate tasks",
						"task_id":    item.Id,
						"distro_id":  d.distroID,
					}))
					continue
				}
				if pendingGenerateTasks+tasksToGenerate >= generateTasksLimit {
					RecordDispatchSkip(ctx)
					span.SetAttributes(
						attribute.String(dispatcherSkipReasonAttribute, "exceeds generate task limit"),
						attribute.String(evergreen.TaskIDOtelAttribute, item.Id),
						attribute.Int("evergreen.dispatcher.generate_task_limit", generateTasksLimit),
						attribute.Int("evergreen.dispatcher.num_pending_generate_tasks", pendingGenerateTasks),
						attribute.Int("evergreen.dispatcher.num_tasks_to_generate", tasksToGenerate),
					)
					continue
				}
			}

			shouldContinue, shouldReturn := checkMaxConcurrentLargeParserProjectTasks(ctx, settings, nextTaskFromDB, numLargeParserProjectTasks)
			if shouldReturn {
				return nil
			}
			if shouldContinue {
				continue
			}

			dependenciesMet, err := nextTaskFromDB.DependenciesMet(ctx, dependencyCaches)
			if err != nil {
				grip.Warning(ctx, message.WrapError(err, message.Fields{
					"dispatcher": DAGDispatcher,
					"function":   "FindNextTask",
					"message":    "error checking dependencies for task",
					"outcome":    "skip and continue",
					"task":       item.Id,
					"distro_id":  d.distroID,
				}))
				continue
			}

			if !dependenciesMet {
				RecordDispatchSkip(ctx)
				continue
			}

			// AMI Updated time is only provided if the host is running with an outdated AMI.
			// If the task was created after the time that the AMI was updated, then we should wait for an updated host.
			if !utility.IsZeroTime(amiUpdatedTime) && nextTaskFromDB.IngestTime.After(amiUpdatedTime) {
				RecordDispatchSkip(ctx)
				span.SetAttributes(
					attribute.String(dispatcherSkipReasonAttribute, "AMI is outdated"),
					attribute.String(evergreen.TaskIDOtelAttribute, nextTaskFromDB.Id),
					attribute.String(evergreen.TaskIngestTimeOtelAttribute, nextTaskFromDB.IngestTime.Format(time.RFC3339)),
					attribute.String("evergreen.dispatcher.ami_updated_time", amiUpdatedTime.Format(time.RFC3339)),
				)
				continue
			}
			return d.tryClaimTask(ctx, queue, item, nil, false, timing)
		}

		groupID := compositeGroupID(item.Group, item.BuildVariant, item.Project, item.Version)
		if _, visited := visitedGroups[groupID]; visited {
			RecordDispatchSkip(ctx)
			continue
		}
		visitedGroups[groupID] = struct{}{}
		next, busy, err := d.findTaskGroupTask(ctx, queue, groupID, groupOptions, timing)
		if next != nil || err != nil {
			return next
		}
		if busy {
			busyGroups = append(busyGroups, groupID)
		}
	}

	// Wait for busy groups only after checking the rest of the queue for work.
	groupOptions.wait = true
	for _, groupID := range busyGroups {
		next, _, err := d.findTaskGroupTask(ctx, queue, groupID, groupOptions, timing)
		if next != nil || err != nil {
			return next
		}
	}
	return nil
}

// tryReserveStandaloneTask keeps other requests on this snapshot from repeating the eligibility checks.
func (d *basicCachedDAGDispatcherImpl) tryReserveStandaloneTask(ctx context.Context, queue *dagDispatchQueue, item *TaskQueueItem, timing *dispatchLockTiming) bool {
	defer timing.lock(&d.mu)()
	if ctx.Err() != nil || queue != d.dagDispatchQueue || item.IsDispatched {
		return false
	}
	item.IsDispatched = true
	return true
}

// tryClaimTask records a task that passed eligibility checks. Standalone tasks must already be reserved.
func (d *basicCachedDAGDispatcherImpl) tryClaimTask(ctx context.Context, queue *dagDispatchQueue, item *TaskQueueItem, unit *schedulableUnit, lastInGroup bool, timing *dispatchLockTiming) *TaskQueueItem {
	defer timing.lock(&d.mu)()
	if ctx.Err() != nil || queue != d.dagDispatchQueue {
		return nil
	}
	if unit == nil && !item.IsDispatched {
		return nil
	}
	if unit != nil && (item.IsDispatched || queue.taskGroups[unit.id] != unit) {
		return nil
	}

	item.IsDispatched = true
	claimed := *item
	if d.refreshing != nil {
		d.refreshing.claims[item.Id] = struct{}{}
	}
	if lastInGroup {
		delete(queue.taskGroups, unit.id)
	}
	return &claimed
}

type dispatchLockTiming struct {
	wait time.Duration
	hold time.Duration
}

func (t *dispatchLockTiming) lock(mu sync.Locker) func() {
	if t == nil {
		mu.Lock()
		return mu.Unlock
	}
	start := time.Now()
	mu.Lock()
	acquired := time.Now()
	t.wait += acquired.Sub(start)
	return func() {
		hold := time.Since(acquired)
		mu.Unlock()
		t.hold += hold
	}
}

func (t *dispatchLockTiming) setAttributes(span trace.Span) {
	span.SetAttributes(
		attribute.Float64("evergreen.dispatcher.lock_wait_ms", float64(t.wait)/float64(time.Millisecond)),
		attribute.Float64("evergreen.dispatcher.lock_hold_ms", float64(t.hold)/float64(time.Millisecond)),
	)
}

// checkMaxConcurrentLargeParserProjectTasks checks whether the task is allowed to be dispatched according to the current limitations
// on how many concurrent large parser project tasks can be running. The first returned parameter indicates whether FindNextTask should skip
// this task and continue its loop, and the second indicates whether FindNextTask should return on an error.
func checkMaxConcurrentLargeParserProjectTasks(ctx context.Context, settings *evergreen.Settings, nextTaskFromDB *task.Task, numLargeParserProjectTasks int) (shouldContinue bool, shouldReturn bool) {
	maxConcurrentLargeParserProjTasks := GetMaxConcurrentLargeParserProjTasks(settings)
	if maxConcurrentLargeParserProjTasks <= 0 {
		return false, false
	}

	if nextTaskFromDB.CachedProjectStorageMethod == evergreen.ProjectStorageMethodS3 {
		if numLargeParserProjectTasks >= maxConcurrentLargeParserProjTasks {
			RecordDispatchSkip(ctx)
			span := trace.SpanFromContext(ctx)
			span.SetAttributes(
				attribute.String(dispatcherSkipReasonAttribute, "exceeds the concurrent large parser project task limit"),
				attribute.String(evergreen.TaskIDOtelAttribute, nextTaskFromDB.Id),
				attribute.Bool("evergreen.dispatcher.is_degraded_mode", !settings.ServiceFlags.CPUDegradedModeDisabled),
				attribute.Int("evergreen.dispatcher.max_concurrent_large_parser_project_tasks", maxConcurrentLargeParserProjTasks),
				attribute.Int("evergreen.dispatcher.num_large_parser_project_tasks", numLargeParserProjectTasks),
			)
			return true, false
		}
	}
	return false, false
}

// GetMaxConcurrentLargeParserProjTasks returns the configured limit for
// concurrent large parser project tasks, accounting for degraded mode.
func GetMaxConcurrentLargeParserProjTasks(settings *evergreen.Settings) int {
	isDegradedMode := !settings.ServiceFlags.CPUDegradedModeDisabled
	maxConcurrentLargeParserProjTasks := settings.TaskLimits.MaxConcurrentLargeParserProjectTasks
	if isDegradedMode {
		maxConcurrentLargeParserProjTasks = settings.TaskLimits.MaxDegradedModeConcurrentLargeParserProjectTasks
	}
	return maxConcurrentLargeParserProjTasks
}

type taskGroupDispatchOptions struct {
	wait                       bool
	settings                   *evergreen.Settings
	numLargeParserProjectTasks int
}

func (d *basicCachedDAGDispatcherImpl) findTaskGroupTask(ctx context.Context, queue *dagDispatchQueue, groupID string, opts taskGroupDispatchOptions, timing *dispatchLockTiming) (*TaskQueueItem, bool, error) {
	unlock := timing.lock(d.mu.RLocker())
	unit := queue.taskGroups[groupID]
	current := queue == d.dagDispatchQueue
	unlock()
	if unit == nil || !current {
		RecordDispatchSkip(ctx)
		return nil, false, nil
	}

	// Serialize lookups within a group to avoid having a burst of hosts all query
	// the same tasks. Other groups and standalone tasks can still be selected.
	select {
	case unit.lookup <- struct{}{}:
	default:
		if !opts.wait {
			RecordDispatchSkip(ctx)
			return nil, true, nil
		}
		select {
		case unit.lookup <- struct{}{}:
		case <-queue.replaced:
			return nil, false, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	defer func() { <-unit.lookup }()

	newHost := opts.settings != nil
	candidates := d.taskGroupCandidates(queue, unit, newHost, timing)
	if len(candidates) == 0 {
		RecordDispatchSkip(ctx)
		return nil, false, nil
	}
	if newHost {
		first := candidates[0]
		numHosts, err := host.NumHostsByTaskSpec(ctx, first.Group, first.BuildVariant, first.Project, first.Version)
		if err != nil {
			grip.WarningWhen(ctx, !errors.Is(err, context.Canceled), message.WrapError(err, message.Fields{
				"dispatcher": DAGDispatcher,
				"function":   "FindNextTask",
				"message":    "problem running NumHostsByTaskSpec query - returning nil",
				"group":      first.Group,
				"variant":    first.BuildVariant,
				"project":    first.Project,
				"version":    first.Version,
				"distro_id":  d.distroID,
			}))
			return nil, false, err
		}
		// This count is advisory. The route enforces the host limit after assignment.
		if numHosts >= unit.maxHosts {
			unlock := timing.lock(&d.mu)
			if queue == d.dagDispatchQueue {
				unit.runningHosts = numHosts
			}
			unlock()
			RecordDispatchSkip(ctx)
			return nil, false, nil
		}
	}
	return d.nextTaskGroupTask(ctx, queue, unit, candidates, opts, timing), false, nil
}

func (d *basicCachedDAGDispatcherImpl) taskGroupCandidates(queue *dagDispatchQueue, unit *schedulableUnit, newHost bool, timing *dispatchLockTiming) []*TaskQueueItem {
	defer timing.lock(d.mu.RLocker())()
	if queue != d.dagDispatchQueue || queue.taskGroups[unit.id] != unit || (newHost && unit.runningHosts >= unit.maxHosts) {
		return nil
	}
	var candidates []*TaskQueueItem
	dependenciesMet := !newHost
	for _, item := range unit.tasks {
		if !item.IsDispatched {
			candidates = append(candidates, item)
			dependenciesMet = dependenciesMet || item.DependenciesMet
		}
	}
	if !dependenciesMet {
		return nil
	}
	return candidates
}

func (d *basicCachedDAGDispatcherImpl) nextTaskGroupTask(ctx context.Context, queue *dagDispatchQueue, unit *schedulableUnit, candidates []*TaskQueueItem, opts taskGroupDispatchOptions, timing *dispatchLockTiming) *TaskQueueItem {
	for _, item := range candidates {
		if ctx.Err() != nil {
			return nil
		}
		nextTaskFromDB, err := task.FindOneId(ctx, item.Id)
		if err != nil {
			grip.WarningWhen(ctx, !errors.Is(err, context.Canceled), message.WrapError(err, message.Fields{
				"dispatcher": DAGDispatcher,
				"function":   "nextTaskGroupTask",
				"message":    "problem finding task in db",
				"task_id":    item.Id,
				"distro_id":  d.distroID,
			}))
			return nil
		}
		if nextTaskFromDB == nil {
			grip.Warning(ctx, message.Fields{
				"dispatcher": DAGDispatcher,
				"function":   "nextTaskGroupTask",
				"message":    "task from db not found",
				"task_id":    item.Id,
				"distro_id":  d.distroID,
			})
			return nil
		}

		if isBlockedSingleHostTaskGroup(unit, nextTaskFromDB) {
			RecordDispatchSkip(ctx)
			d.blockTaskGroup(queue, unit, timing)
			return nil
		}

		if !utility.IsZeroTime(nextTaskFromDB.StartTime) {
			RecordDispatchSkip(ctx)
			continue
		}

		dependenciesMet, err := nextTaskFromDB.DependenciesMet(ctx, make(map[string]task.Task))
		if err != nil {
			grip.Warning(ctx, message.WrapError(err, message.Fields{
				"dispatcher": DAGDispatcher,
				"function":   "nextTaskGroupTask",
				"message":    "error checking dependencies for task",
				"outcome":    "skip and continue",
				"task_id":    item.Id,
				"distro_id":  d.distroID,
			}))
			continue
		}

		if !dependenciesMet {
			RecordDispatchSkip(ctx)
			continue
		}

		if opts.settings != nil {
			shouldContinue, shouldReturn := checkMaxConcurrentLargeParserProjectTasks(ctx, opts.settings, nextTaskFromDB, opts.numLargeParserProjectTasks)
			if shouldReturn {
				return nil
			}
			if shouldContinue {
				continue
			}
		}
		return d.tryClaimTask(ctx, queue, item, unit, item == unit.tasks[len(unit.tasks)-1], timing)
	}
	return nil
}

func (d *basicCachedDAGDispatcherImpl) blockTaskGroup(queue *dagDispatchQueue, unit *schedulableUnit, timing *dispatchLockTiming) {
	defer timing.lock(&d.mu)()
	if queue != d.dagDispatchQueue || queue.taskGroups[unit.id] != unit {
		return
	}
	delete(queue.taskGroups, unit.id)
	if d.refreshing != nil {
		d.refreshing.blockedGroups[unit.id] = struct{}{}
	}
}

// isBlockedSingleHostTaskGroup checks if the task is running in a 1-host task group, has finished,
// and did not succeed. But rely on EndTask to block later tasks.
func isBlockedSingleHostTaskGroup(unit *schedulableUnit, dbTask *task.Task) bool {
	return unit.maxHosts == 1 && !utility.IsZeroTime(dbTask.FinishTime) && dbTask.Status != evergreen.TaskSucceeded
}

func compositeGroupID(group, variant, project, version string) string {
	return fmt.Sprintf("%s_%s_%s_%s", group, variant, project, version)
}

func shouldRefreshCached(ttl time.Duration, lastUpdated time.Time) bool {
	return lastUpdated.IsZero() || time.Since(lastUpdated) > ttl
}
