package syncengine

import (
	"slices"
	"strings"
	"time"
)

// Priority separates user-facing live events from bulk Full Scan work.
type Priority int

const (
	// PriorityHigh preempts PriorityBulk for live edits and Drive changes.
	PriorityHigh Priority = iota
	// PriorityBulk is used for Full Scan discovery and audits.
	PriorityBulk
	// PriorityInteractive preempts PriorityHigh: the file the user is looking at
	// (an open event, or an open file with a pending Drive change). The active
	// file is popped first.
	PriorityInteractive
)

// rank orders priorities for dispatch: lower runs first.
func (p Priority) rank() int {
	switch p {
	case PriorityInteractive:
		return 0
	case PriorityHigh:
		return 1
	default:
		return 2
	}
}

// TaskKind identifies the operation a worker executes for a queued SyncTask.
type TaskKind int

const (
	// TaskSync runs full 3-way reconciliation for SyncTask.Path.
	TaskSync TaskKind = iota
	// TaskLocalRename mirrors a local file rename (OldPath -> Path) to Drive and Cache.
	TaskLocalRename
	// TaskLocalFolderRename mirrors a local folder rename (OldPath -> Path) to Drive and Cache.
	TaskLocalFolderRename
	// TaskTrashEmptyFolder trashes an empty Drive folder whose local folder was deleted.
	TaskTrashEmptyFolder
)

// SyncTask represents a single queued sync or filesystem-mirroring operation.
type SyncTask struct {
	Kind       TaskKind
	Path       string
	OldPath    string
	Priority   Priority
	Source     string
	EnqueuedAt time.Time
	BatchIDs   []uint64
	// OpenedAt is when the user opened the file this task syncs (zero for any
	// other task). It lets the task run before the drain gate opens and bounds its
	// early open-file lock (dev-docs/sync-engine-design.md §7, Open file).
	OpenedAt time.Time
	// EditPending (TaskLocalRename) is set when OldPath had local work pending
	// as the rename arrived (a hold-down or a queued task); the rename cancels
	// it, so the new path is resolved afterwards to upload that edit.
	EditPending bool
	// gateBypass is set when the task was dispatched while the drain gate was
	// closed: it must first check that it is safe to run before the drain.
	gateBypass bool
	// lease is the path lease the coordinator granted when it dispatched the task.
	lease leaseID
}

// sourceOpen is the Source of a task queued because the user opened the file.
const sourceOpen = "open"

func (t *SyncTask) lockPaths() []string {
	if t.OldPath != "" && t.OldPath != t.Path {
		return []string{t.OldPath, t.Path}
	}
	if t.Path != "" {
		return []string{t.Path}
	}
	return nil
}

// workQueue implements a strict priority queue with FIFO ordered action tasks,
// queued-only path deduplication for TaskSync, and active in-flight guards. It is
// plain data owned by the coordinator goroutine, so it has no lock.
type workQueue struct {
	actionLane      []*SyncTask
	interactiveLane []string
	highLane        []string
	bulkLane        []string
	// active is the file in the active editor; the interactive lane pops it first.
	active   string
	queued   map[string]*SyncTask
	inFlight map[string]*SyncTask
	// busy, when set, reports paths that may not be dispatched although no task
	// of this queue runs them (held by another lease, or awaited by one).
	busy func(path string) bool
}

func newWorkQueue() *workQueue {
	return &workQueue{
		queued:   make(map[string]*SyncTask),
		inFlight: make(map[string]*SyncTask),
	}
}

// unavailable reports whether path can't be dispatched now.
func (q *workQueue) unavailable(path string) bool {
	if _, busy := q.inFlight[path]; busy {
		return true
	}
	return q.busy != nil && q.busy(path)
}

// Enqueue adds a TaskSync or merges into an already-queued TaskSync for the same path.
// In-flight paths are not in queued, so new events arriving mid-execution queue once.
func (q *workQueue) Enqueue(path string, pri Priority, source string, now time.Time, batchID uint64) {
	if existing, ok := q.queued[path]; ok {
		if pri.rank() < existing.Priority.rank() {
			*q.lane(existing.Priority) = removePath(*q.lane(existing.Priority), path)
			existing.Priority = pri
			existing.Source = source
			existing.EnqueuedAt = now
			*q.lane(pri) = append(*q.lane(pri), path)
		}
		if batchID != 0 && !slices.Contains(existing.BatchIDs, batchID) {
			existing.BatchIDs = append(existing.BatchIDs, batchID)
		}
		return
	}

	task := &SyncTask{
		Kind:       TaskSync,
		Path:       path,
		Priority:   pri,
		Source:     source,
		EnqueuedAt: now,
	}
	if batchID != 0 {
		task.BatchIDs = []uint64{batchID}
	}
	q.queued[path] = task
	*q.lane(pri) = append(*q.lane(pri), path)
}

// lane returns the lane that holds tasks of priority pri.
func (q *workQueue) lane(pri Priority) *[]string {
	switch pri {
	case PriorityInteractive:
		return &q.interactiveLane
	case PriorityHigh:
		return &q.highLane
	default:
		return &q.bulkLane
	}
}

// EnqueueAction appends an ordered High-priority filesystem action (rename or
// empty-folder trash) that executes FIFO ahead of regular sync tasks.
//
// An empty-folder check for a folder that already has one waiting is dropped:
// one check covers every cleanup that asked for it (remediation B2.14).
func (q *workQueue) EnqueueAction(task SyncTask) {
	if task.Kind == TaskTrashEmptyFolder {
		for _, t := range q.actionLane {
			if t.Kind == TaskTrashEmptyFolder && t.Path == task.Path {
				return
			}
		}
	}
	task.Priority = PriorityHigh
	copied := task
	q.actionLane = append(q.actionLane, &copied)
}

// PopNext returns the highest-priority runnable task whose target path(s) are
// not currently inFlight.
func (q *workQueue) PopNext(blocked bool) (*SyncTask, bool) {
	if blocked {
		return nil, false
	}
	if task, ok := q.popActionLocked(); ok {
		return task, true
	}
	// Preserve strict FIFO ordering for pending actions affecting subsequent work.
	if len(q.actionLane) > 0 {
		return nil, false
	}
	if q.active != "" && slices.Contains(q.interactiveLane, q.active) && !q.unavailable(q.active) {
		q.interactiveLane = removePath(q.interactiveLane, q.active)
		task := q.queued[q.active]
		delete(q.queued, q.active)
		q.inFlight[q.active] = task
		return task, true
	}
	if task, ok := q.popFromLaneLocked(&q.interactiveLane); ok {
		return task, true
	}
	if task, ok := q.popFromLaneLocked(&q.highLane); ok {
		return task, true
	}
	// Strict lane separation: never pop Bulk while any higher task is waiting.
	if len(q.highLane) > 0 || len(q.interactiveLane) > 0 {
		return nil, false
	}
	return q.popFromLaneLocked(&q.bulkLane)
}

func (q *workQueue) popActionLocked() (*SyncTask, bool) {
	if len(q.actionLane) == 0 {
		return nil, false
	}
	// Actions execute strictly FIFO (e.g. rename A->B must complete before rename B->C).
	head := q.actionLane[0]
	for _, p := range head.lockPaths() {
		if q.unavailable(p) {
			return nil, false
		}
	}
	q.actionLane = q.actionLane[1:]
	for _, p := range head.lockPaths() {
		q.inFlight[p] = head
	}
	return head, true
}

func (q *workQueue) popFromLaneLocked(lane *[]string) (*SyncTask, bool) {
	for i, p := range *lane {
		if q.unavailable(p) {
			continue
		}
		task := q.queued[p]
		delete(q.queued, p)
		*lane = append((*lane)[:i], (*lane)[i+1:]...)
		q.inFlight[p] = task
		return task, true
	}
	return nil, false
}

// MarkOpened records that the user opened path at at, on its queued task.
func (q *workQueue) MarkOpened(path string, at time.Time) {
	if task, ok := q.queued[path]; ok && task.Kind == TaskSync {
		task.OpenedAt = at
	}
}

// PopOpenBypass returns the next opened task in the interactive lane that may
// run while the drain gate is closed: not skipped, not busy, and with no
// filesystem action (rename, folder check) queued or running, since one may
// move the file or its folder.
func (q *workQueue) PopOpenBypass(skip func(path string) bool) (*SyncTask, bool) {
	if len(q.actionLane) > 0 {
		return nil, false
	}
	for _, t := range q.inFlight {
		if t.Kind != TaskSync {
			return nil, false
		}
	}
	for i, p := range q.interactiveLane {
		task := q.queued[p]
		if task == nil || task.OpenedAt.IsZero() || q.unavailable(p) || skip(p) {
			continue
		}
		delete(q.queued, p)
		q.interactiveLane = append(q.interactiveLane[:i], q.interactiveLane[i+1:]...)
		q.inFlight[p] = task
		task.gateBypass = true
		return task, true
	}
	return nil, false
}

// Requeue puts back a dispatched task that didn't run (sent back to wait for the
// drain gate), keeping its batch membership. If the path was queued again
// meanwhile, the two merge.
func (q *workQueue) Requeue(task *SyncTask) {
	task.gateBypass, task.lease = false, 0
	if existing, ok := q.queued[task.Path]; ok {
		if task.Priority.rank() < existing.Priority.rank() {
			*q.lane(existing.Priority) = removePath(*q.lane(existing.Priority), task.Path)
			existing.Priority, existing.Source = task.Priority, task.Source
			*q.lane(task.Priority) = append(*q.lane(task.Priority), task.Path)
		}
		for _, id := range task.BatchIDs {
			if !slices.Contains(existing.BatchIDs, id) {
				existing.BatchIDs = append(existing.BatchIDs, id)
			}
		}
		if existing.OpenedAt.IsZero() {
			existing.OpenedAt = task.OpenedAt
		}
		return
	}
	q.queued[task.Path] = task
	*q.lane(task.Priority) = append(*q.lane(task.Priority), task.Path)
}

// Finish marks path as no longer inFlight.
func (q *workQueue) Finish(path string) {
	delete(q.inFlight, path)
}

// FinishTask releases all paths held inFlight by task.
func (q *workQueue) FinishTask(task *SyncTask) {
	if task == nil {
		return
	}
	for _, p := range task.lockPaths() {
		if cur, ok := q.inFlight[p]; ok && cur == task {
			delete(q.inFlight, p)
		}
	}
}

// Clear drops all pending queued tasks (used after stopping an epoch on reset).
func (q *workQueue) Clear() {
	q.actionLane = nil
	q.interactiveLane = nil
	q.highLane = nil
	q.bulkLane = nil
	clear(q.queued)
	clear(q.inFlight)
}

// Counts returns (highQueued, bulkQueued, inFlight).
func (q *workQueue) Counts() (high, bulk, inFlight int) {
	high = len(q.interactiveLane) + len(q.highLane) + len(q.actionLane)
	bulk = len(q.bulkLane)
	seen := make(map[*SyncTask]bool, len(q.inFlight))
	for _, t := range q.inFlight {
		seen[t] = true
	}
	return high, bulk, len(seen)
}

// HasPathUnder reports whether any queued or in-flight task touches a path inside
// dir (a vault-relative folder path).
func (q *workQueue) HasPathUnder(dir string) bool {
	prefix := dir + "/"
	for p := range q.queued {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	for p := range q.inFlight {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	for _, t := range q.actionLane {
		if strings.HasPrefix(t.Path, prefix) || strings.HasPrefix(t.OldPath, prefix) {
			return true
		}
	}
	return false
}

// eventPaths calls add for every path with queued or running work other than
// Full Scan (bulk) work; a path may be reported more than once.
func (q *workQueue) eventPaths(add func(path string)) {
	for _, lane := range [][]string{q.interactiveLane, q.highLane} {
		for _, p := range lane {
			add(p)
		}
	}
	for _, t := range q.actionLane {
		add(t.Path)
	}
	// A running task holds every path it locks (both names of a rename, each
	// file of a folder rename) but is still one file's work, as when queued.
	for _, t := range q.inFlight {
		if t.Priority != PriorityBulk {
			add(t.Path)
		}
	}
}

// highCount is the number of High or Interactive tasks queued or running.
func (q *workQueue) highCount() int {
	n := len(q.interactiveLane) + len(q.highLane) + len(q.actionLane)
	seen := make(map[*SyncTask]bool, len(q.inFlight))
	for _, t := range q.inFlight {
		if t.Priority != PriorityBulk && !seen[t] {
			seen[t] = true
			n++
		}
	}
	return n
}

func removePath(slice []string, target string) []string {
	for i, s := range slice {
		if s == target {
			return append(slice[:i], slice[i+1:]...)
		}
	}
	return slice
}
