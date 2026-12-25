package syncengine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"vaultshare/go/settings"
)

// Coordinator state and messages for the work queue, path leases, worker jobs,
// the Drive change batch, Full Scan bookkeeping and deferred folder-trash checks.

// leaseID names one grant of the path lease. Zero is "no lease".
type leaseID uint64

// leaseTable is the per-path exclusion every mutation of a vault path goes
// through: a dispatched task holds the lease on its paths, and so does a manual
// resolution or the mass-deletion guard while it works on a path.
type leaseTable struct {
	next    leaseID
	holder  map[string]leaseID
	paths   map[leaseID][]string
	ofJob   map[leaseID]bool
	waiters []*leaseWaiter
}

// leaseWaiter is a lease request that couldn't be granted yet.
type leaseWaiter struct {
	id    leaseID
	paths []string
	grant chan struct{}
}

func newLeaseTable() leaseTable {
	return leaseTable{
		holder: make(map[string]leaseID),
		paths:  make(map[leaseID][]string),
		ofJob:  make(map[leaseID]bool),
	}
}

func (l *leaseTable) free(paths []string) bool {
	for _, p := range paths {
		if _, held := l.holder[p]; held {
			return false
		}
	}
	return true
}

func (l *leaseTable) grant(id leaseID, paths []string, job bool) {
	for _, p := range paths {
		l.holder[p] = id
	}
	l.paths[id] = paths
	if job {
		l.ofJob[id] = true
	}
}

// release drops a granted lease, or a request still waiting for one.
func (l *leaseTable) release(id leaseID) {
	for _, p := range l.paths[id] {
		if l.holder[p] == id {
			delete(l.holder, p)
		}
	}
	delete(l.paths, id)
	delete(l.ofJob, id)
	for i, w := range l.waiters {
		if w.id == id {
			l.waiters = append(l.waiters[:i], l.waiters[i+1:]...)
			break
		}
	}
}

// grantWaiters grants waiting requests in arrival order. A request whose paths
// overlap an earlier, still waiting one keeps waiting behind it.
func (l *leaseTable) grantWaiters() {
	reserved := make(map[string]bool)
	kept := l.waiters[:0]
	for _, w := range l.waiters {
		blocked := !l.free(w.paths)
		for _, p := range w.paths {
			blocked = blocked || reserved[p]
		}
		if blocked {
			for _, p := range w.paths {
				reserved[p] = true
			}
			kept = append(kept, w)
			continue
		}
		l.grant(w.id, w.paths, false)
		close(w.grant)
	}
	l.waiters = kept
}

// wanted reports whether a waiting request asks for path.
func (l *leaseTable) wanted(path string) bool {
	for _, w := range l.waiters {
		for _, p := range w.paths {
			if p == path {
				return true
			}
		}
	}
	return false
}

func (l *leaseTable) heldUnder(dir string) bool {
	prefix := dir + "/"
	for p := range l.holder {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// dropJobLeases releases every lease held by a dispatched task (epoch reset).
func (l *leaseTable) dropJobLeases() {
	for id := range l.ofJob {
		l.release(id)
	}
}

// leaseTicket answers msgAcquireLease: the request's ID and, unless granted at
// once, a channel closed when it is.
type leaseTicket struct {
	id      leaseID
	granted bool
	wait    chan struct{}
}

// Messages for the queue, leases, jobs, the change batch and Full Scan.
type (
	// msgEnqueue queues a path; remote marks a Drive change found for it (Full
	// Scan), which puts it in pendingRemote.
	msgEnqueue struct {
		path    string
		pri     Priority
		source  string
		at      time.Time
		batchID uint64
		remote  bool
		reply   chan ack
	}
	msgEnqueueAction struct {
		task  SyncTask
		reply chan ack
	}
	// msgTakeJob asks for the next task. With block, an idle worker waits until
	// one is runnable; without, the reply is nil when none is (tests).
	// ignoreHolds (tests only) takes a task even while sync is held.
	msgTakeJob struct {
		block       bool
		ignoreHolds bool
		reply       chan *SyncTask
	}
	// jobDoneResult is msgJobDone's reply: a change token to commit when the task
	// completed its batch, plus updated persisted retry paths when c.retries changed,
	// plus whether an initial-sync scan cycle's final queued task just drained.
	jobDoneResult struct {
		commitToken            string
		retryPaths             []string
		retryChanged           bool
		completeInitialSession bool
	}
	// msgJobDone reports a finished task.
	msgJobDone struct {
		task  *SyncTask
		err   error
		reply chan jobDoneResult
	}
	// msgSeedRetries restores failed retry paths persisted from a prior session.
	msgSeedRetries struct {
		paths []string
		reply chan ack
	}
	msgAcquireLease struct {
		paths []string
		reply chan leaseTicket
	}
	msgReleaseLease struct {
		id    leaseID
		reply chan ack
	}
	msgPathBusy struct {
		path  string
		reply chan bool
	}
	msgPathBusyUnder struct {
		dir   string
		reply chan bool
	}
	msgIsQueued struct {
		path  string
		reply chan bool
	}
	msgQueueCounts struct{ reply chan queueStatus }
	// msgGlobalStatus asks for the current GlobalStatusEvent.
	msgGlobalStatus struct {
		reply chan settings.GlobalStatusEvent
	}
	// msgPollAndWait asks for a poll and replies, with a
	// settings.FlushResult.DriveCheck value, once a poll cycle handed out after
	// it has finished; at once with DriveCheckDeferred while a Full Scan runs,
	// or "" when blocked or stopped (FlushPending with poll=true).
	msgPollAndWait struct{ reply chan string }
	// msgWaitHighDrained is answered once no High task is queued or running.
	msgWaitHighDrained struct{ reply chan bool }
	msgClearQueue      struct{ reply chan ack }
	msgHasActiveBatch  struct{ reply chan bool }
	// msgBatchAdd queues paths from a feed page in the current drain's batch,
	// starting the batch if needed, and records them in pendingRemote.
	msgBatchAdd struct {
		paths []string
		at    time.Time
		reply chan ack
	}
	// msgBatchDrained marks the drain complete; the reply is the token to commit
	// now (the batch is already settled), or "" (a worker commits it later, or the
	// batch was aborted).
	msgBatchDrained struct {
		newStartToken string
		reply         chan string
	}
	// msgBatchAbort ends a drain that failed part-way: its token is never committed.
	msgBatchAbort struct{ reply chan ack }
	// msgRetryAttemptsForTest reports a path's failed attempts (tests).
	msgRetryAttemptsForTest struct {
		path  string
		reply chan int
	}
	// msgFailingPaths returns retry entries at or above retryWarnAfter, sorted by path.
	msgFailingPaths struct {
		reply chan []settings.FailingPathEntry
	}
	// msgRetryDue is a failed path's backoff timer firing (one-way).
	msgRetryDue struct {
		path string
		gen  uint64
	}
	msgIsPendingRemote struct {
		path  string
		reply chan bool
	}
	// msgSetOpenPaths replaces the set of open files and the active one.
	msgSetOpenPaths struct {
		paths  []string
		active string
		reply  chan ack
	}
	// msgFullScanBegin replies false when a Full Scan is already running.
	msgFullScanBegin    struct{ reply chan bool }
	msgFullScanEnd      struct{ reply chan ack }
	msgDeferFolderTrash struct {
		dir   string
		reply chan ack
	}
)

func (c *coState) handleQueue(m any) bool {
	switch m := m.(type) {
	case msgEnqueue:
		if m.remote {
			c.queueRemote(m.path, m.pri, m.source, m.at, m.batchID)
		} else {
			c.queue.Enqueue(m.path, m.pri, m.source, m.at, m.batchID)
		}
		c.dispatch()
		m.reply <- ack{}
	case msgEnqueueAction:
		c.queue.EnqueueAction(m.task)
		c.dispatch()
		m.reply <- ack{}
	case msgTakeJob:
		if !m.block {
			m.reply <- c.popJob(m.ignoreHolds)
			break
		}
		if !c.h.loopsActive {
			m.reply <- nil // loops stopped: the worker exits
			break
		}
		c.fileTakers = append(c.fileTakers, m.reply)
		c.dispatch()
	case msgJobDone:
		m.reply <- c.jobDone(m.task, m.err)
	case msgSeedRetries:
		for _, p := range m.paths {
			if p == "" {
				continue
			}
			if _, ok := c.retries[p]; !ok {
				c.retries[p] = &retryEntry{}
			}
			c.queue.Enqueue(p, PriorityHigh, "startup-retry", c.now(), 0)
		}
		c.dispatch()
		m.reply <- ack{}
	case msgAcquireLease:
		c.lease.next++
		t := leaseTicket{id: c.lease.next}
		if c.lease.free(m.paths) && !c.anyWanted(m.paths) {
			c.lease.grant(t.id, m.paths, false)
			t.granted = true
		} else {
			w := &leaseWaiter{id: t.id, paths: m.paths, grant: make(chan struct{})}
			c.lease.waiters = append(c.lease.waiters, w)
			t.wait = w.grant
		}
		m.reply <- t
	case msgReleaseLease:
		c.lease.release(m.id)
		c.afterRelease()
		m.reply <- ack{}
	case msgPathBusy:
		_, held := c.lease.holder[m.path]
		m.reply <- held
	case msgPathBusyUnder:
		m.reply <- c.busyUnder(m.dir)
	case msgIsQueued:
		_, queued := c.queue.queued[m.path]
		m.reply <- queued
	case msgQueueCounts:
		high, bulk, inFlight := c.queue.Counts()
		m.reply <- queueStatus{high: high, bulk: bulk, inFlight: inFlight}
	case msgGlobalStatus:
		m.reply <- c.globalStatus()
	case msgPollAndWait:
		if c.h.blocked() || !c.h.loopsActive {
			m.reply <- ""
			break
		}
		if c.sys.running == sysFullScan {
			// A scan can take minutes and isn't interrupted: poll after it.
			c.requestPoll()
			m.reply <- settings.DriveCheckDeferred
			break
		}
		c.pollWaiters = append(c.pollWaiters, m.reply)
		c.requestPoll()
	case msgWaitHighDrained:
		if c.queue.highCount() == 0 {
			m.reply <- true
			break
		}
		c.drainWaiters = append(c.drainWaiters, m.reply)
	case msgClearQueue:
		c.queue.Clear()
		c.lease.dropJobLeases()
		c.batch = nil
		clear(c.pendingRemote)
		c.stopRetries()
		c.fileTakers = nil
		c.local.deferredFolderTrash = make(map[string]bool)
		c.initialScanCycleDone = false
		c.initialDeleteCandidates = nil
		c.initialDeleteSide = ""
		c.h.pendingInitDelCount = 0
		c.h.pendingInitDelSide = ""
		c.publish()
		c.afterRelease()
		m.reply <- ack{}
	case msgHasActiveBatch:
		m.reply <- c.batch != nil
	case msgBatchAdd:
		if c.batch == nil {
			c.nextBatchID++
			c.batch = &changeBatch{id: c.nextBatchID, pending: make(map[string]int)}
		}
		for _, p := range m.paths {
			// A path already queued in this batch merges into that task; one in
			// flight (or queued outside the batch) gets a task of its own to wait for.
			if t, queued := c.queue.queued[p]; !queued || !slices.Contains(t.BatchIDs, c.batch.id) {
				c.batch.pending[p]++
			}
			c.queueRemote(p, PriorityHigh, "drive-change", m.at, c.batch.id)
		}
		c.dispatch()
		m.reply <- ack{}
	case msgBatchDrained:
		m.reply <- c.drainBatch(m.newStartToken)
		c.openGate()
	case msgBatchAbort:
		if c.batch != nil {
			c.batch.aborted = true
			c.drainBatch("")
		}
		m.reply <- ack{}
	case msgIsPendingRemote:
		m.reply <- c.pendingRemote[m.path]
	case msgRetryAttemptsForTest:
		if r, ok := c.retries[m.path]; ok {
			m.reply <- r.attempts
		} else {
			m.reply <- 0
		}
	case msgFailingPaths:
		out := make([]settings.FailingPathEntry, 0)
		for p, r := range c.retries {
			if r.attempts < retryWarnAfter {
				continue
			}
			var nextMs int64
			if !r.nextRetryAt.IsZero() {
				nextMs = r.nextRetryAt.UnixMilli()
			}
			out = append(out, settings.FailingPathEntry{
				Path:          p,
				Attempts:      r.attempts,
				LastError:     r.lastErr,
				NextRetryAtMs: nextMs,
			})
		}
		slices.SortFunc(out, func(a, b settings.FailingPathEntry) int {
			return strings.Compare(a.Path, b.Path)
		})
		m.reply <- out
	case msgRetryDue:
		if r, ok := c.retries[m.path]; ok && r.gen == m.gen {
			r.timer = nil
			pri := PriorityHigh
			if c.openPaths[m.path] {
				pri = PriorityInteractive
			}
			c.queue.Enqueue(m.path, pri, "retry", c.now(), 0)
			c.dispatch()
		}
	case msgSetOpenPaths:
		clear(c.openPaths)
		ordered := make([]string, 0, len(m.paths)+1)
		seen := make(map[string]bool, len(m.paths)+1)
		if m.active != "" {
			c.openPaths[m.active] = true
			ordered = append(ordered, m.active)
			seen[m.active] = true
		}
		for _, p := range m.paths {
			c.openPaths[p] = true
			if !seen[p] {
				seen[p] = true
				ordered = append(ordered, p)
			}
		}
		c.presence.visiblePaths = ordered
		if m.active != "" && m.active != c.queue.active {
			c.requestPoll() // the user is about to edit another file
		}
		c.queue.active = m.active
		// An open file that already has a pending Drive change moves up.
		for p := range c.openPaths {
			if c.pendingRemote[p] {
				if _, queued := c.queue.queued[p]; queued {
					c.queue.Enqueue(p, PriorityInteractive, "open-pending", c.now(), 0)
				}
			}
		}
		c.onVisiblePathsChanged()
		c.dispatch()
		m.reply <- ack{}
	case msgFullScanBegin:
		if c.fullScanRunning {
			m.reply <- false
			break
		}
		c.fullScanRunning = true
		m.reply <- true
	case msgFullScanEnd:
		c.fullScanRunning = false
		m.reply <- ack{}
	case msgDeferFolderTrash:
		c.local.deferredFolderTrash[m.dir] = true
		m.reply <- ack{}
	default:
		return false
	}
	return true
}

// queueRemote queues path for a Drive change and records it in pendingRemote.
// A file open in a view goes to the interactive lane.
func (c *coState) queueRemote(path string, pri Priority, source string, at time.Time, batchID uint64) {
	c.pendingRemote[path] = true
	if c.openPaths[path] {
		pri = PriorityInteractive
	}
	c.queue.Enqueue(path, pri, source, at, batchID)
}

// pathUnavailable is the queue's busy check: a path is not dispatched while a
// lease holds it or a waiting lease request asks for it.
func (c *coState) pathUnavailable(path string) bool {
	if _, held := c.lease.holder[path]; held {
		return true
	}
	return c.lease.wanted(path)
}

func (c *coState) anyWanted(paths []string) bool {
	for _, p := range paths {
		if c.lease.wanted(p) {
			return true
		}
	}
	return false
}

func (c *coState) busyUnder(dir string) bool {
	return c.queue.HasPathUnder(dir) || c.lease.heldUnder(dir)
}

// popJob takes the next runnable task, if sync isn't held and the drain gate
// is open, and grants it the lease on its paths.
func (c *coState) popJob(ignoreHolds bool) *SyncTask {
	if (c.h.blocked() || c.gateClosed) && !ignoreHolds {
		return nil
	}
	task, ok := c.queue.PopNext(false)
	if !ok {
		return nil
	}
	if task.Kind == TaskSync && task.Priority == PriorityInteractive &&
		task.Path == c.queue.active && c.pendingRemote[task.Path] {
		task.EarlyLock = true
	}
	c.lease.next++
	task.lease = c.lease.next
	c.lease.grant(task.lease, task.lockPaths(), true)
	return task
}

// fileWorkerLimit returns the max concurrent file tasks allowed by the coordinator.
func (c *coState) fileWorkerLimit() int {
	if c.fixedWorkerCount > 0 {
		return c.fixedWorkerCount
	}
	if c.h.cfg.MaxConcurrentWorkers > 0 {
		return c.h.cfg.MaxConcurrentWorkers
	}
	return settings.DefaultSettings().MaxConcurrentWorkers
}

// dispatch hands runnable tasks to idle file workers up to fileWorkerLimit.
func (c *coState) dispatch() {
	limit := c.fileWorkerLimit()
	for len(c.fileTakers) > 0 && c.queue.inFlightCount() < limit {
		task := c.popJob(false)
		if task == nil {
			return
		}
		c.fileTakers[0] <- task
		c.fileTakers = c.fileTakers[1:]
	}
}

// jobDone releases a finished task's paths and lease, settles the change batch,
// and returns any change token to commit and updated retry paths to persist.
func (c *coState) jobDone(task *SyncTask, taskErr error) jobDoneResult {
	if task == nil {
		return jobDoneResult{}
	}
	c.queue.FinishTask(task)
	c.lease.release(task.lease)
	if taskErr == nil {
		visibleTouched := false
		for _, p := range task.lockPaths() {
			if c.openPaths[p] {
				visibleTouched = true
			}
			if _, again := c.queue.queued[p]; !again {
				delete(c.pendingRemote, p)
			}
		}
		if visibleTouched {
			c.onVisibleFileSynced()
		}
	}
	retryChanged := c.noteOutcome(task, taskErr)
	token := c.settleBatch(task, taskErr)
	c.afterRelease()
	c.emitStatus()
	res := jobDoneResult{commitToken: token, retryChanged: retryChanged}
	if retryChanged {
		res.retryPaths = slices.Sorted(maps.Keys(c.retries))
	}
	if c.initialScanCycleDone && c.h.pendingInitDelCount == 0 {
		high, bulk, inFlight := c.queue.Counts()
		if high == 0 && bulk == 0 && inFlight == 0 {
			c.initialScanCycleDone = false
			res.completeInitialSession = true
		}
	}
	return res
}

// settleBatch records task's outcome in the active change batch and returns the
// token to commit when that completed a drained batch. A failed task settles
// (its path is retried by the retry set); a handed-back or cancelled one aborts
// the batch, so its token is never committed and the feed replays it.
func (c *coState) settleBatch(task *SyncTask, taskErr error) string {
	b := c.batch
	if b == nil || len(task.BatchIDs) == 0 {
		return ""
	}
	matched := false
	for _, id := range task.BatchIDs {
		matched = matched || id == b.id
	}
	if !matched {
		return ""
	}
	// A failed path doesn't abort the batch: it goes to the retry set (see
	// noteOutcome), so one persistently failing path can't hold the cursor back.
	// A task that never ran (handed back) or was cancelled does abort it: its
	// change must be replayed from the feed.
	if errors.Is(taskErr, errJobReturned) || errors.Is(taskErr, context.Canceled) {
		b.aborted = true
	}
	if b.pending[task.Path]--; b.pending[task.Path] <= 0 {
		delete(b.pending, task.Path)
	}
	if !b.drained || len(b.pending) > 0 {
		return ""
	}
	c.batch = nil
	if b.aborted {
		return ""
	}
	return b.newStartToken
}

// retryEntry is a path whose task failed and is waiting to run again.
type retryEntry struct {
	attempts    int
	gen         uint64
	timer       *time.Timer
	lastErr     string
	nextRetryAt time.Time
}

const (
	retryBaseDelay = 30 * time.Second
	retryMaxDelay  = 30 * time.Minute
	// retryWarnAfter is the attempt count from which each failure is logged as
	// a warning, so a path that keeps failing shows up in the sync log.
	retryWarnAfter = 3
)

// noteOutcome updates the retry set for a finished task: success forgets the
// path; a failure (other than a stop) schedules another try with exponential
// backoff and, after retryWarnAfter attempts, logs it. It reports whether the
// set of paths in c.retries changed.
func (c *coState) noteOutcome(task *SyncTask, taskErr error) bool {
	if task.Kind != TaskSync {
		return false
	}
	path := task.Path
	if taskErr == nil {
		if r, ok := c.retries[path]; ok {
			if r.timer != nil {
				r.timer.Stop()
			}
			delete(c.retries, path)
			return true
		}
		return false
	}
	if errors.Is(taskErr, errSyncRootTrashed) {
		// An expected hold, not a failure: restoring the folder queues it again.
		c.rootTrashHeld[path] = true
		return false
	}
	if errors.Is(taskErr, context.Canceled) || errors.Is(taskErr, errJobReturned) {
		// Stopped, not failed. A retry whose timer already fired would otherwise
		// never run again: arm it once more at the same delay.
		if r := c.retries[path]; r != nil && r.timer == nil {
			c.armRetry(path, r)
		}
		return false
	}
	r := c.retries[path]
	added := r == nil
	if r == nil {
		r = &retryEntry{}
		c.retries[path] = r
	}
	r.attempts++
	r.lastErr = taskErr.Error()
	delay := c.armRetry(path, r)
	if r.attempts >= retryWarnAfter {
		c.log(settings.LogWarning, fmt.Sprintf("Sync keeps failing for %s (attempt %d); retrying in %s", path, r.attempts, delay), taskErr.Error())
	}
	return added
}

// armRetry (re)arms path's retry timer at the backoff for its attempts so far
// and returns the delay.
func (c *coState) armRetry(path string, r *retryEntry) time.Duration {
	if r.timer != nil {
		r.timer.Stop()
	}
	delay := min(retryBaseDelay<<min(max(r.attempts-1, 0), 10), retryMaxDelay)
	r.nextRetryAt = c.now().Add(delay)
	c.local.timerGen++
	r.gen = c.local.timerGen
	co, gen := c.co, r.gen
	r.timer = time.AfterFunc(delay, func() { sendTo(co, msgRetryDue{path: path, gen: gen}) })
	return delay
}

func (c *coState) stopRetries() {
	for p, r := range c.retries {
		if r.timer != nil {
			r.timer.Stop()
		}
		delete(c.retries, p)
	}
}

// drainBatch marks the current drain complete with its new token and returns the
// token to commit now: it is committed at once when no task of the batch is
// outstanding (or there is no batch at all), never for an aborted batch.
func (c *coState) drainBatch(newStartToken string) string {
	b := c.batch
	if b == nil {
		return newStartToken
	}
	b.drained = true
	b.newStartToken = newStartToken
	if len(b.pending) > 0 {
		return ""
	}
	c.batch = nil
	if b.aborted {
		return ""
	}
	return newStartToken
}

// afterRelease runs whenever paths may have become free: waiting lease requests
// first, then deferred folder-trash checks, then dispatch, then drain waiters.
func (c *coState) afterRelease() {
	c.lease.grantWaiters()
	c.retryDeferredFolderTrash()
	c.dispatch()
	if c.queue.highCount() == 0 && len(c.drainWaiters) > 0 {
		for _, w := range c.drainWaiters {
			w <- true
		}
		c.drainWaiters = nil
	}
}

// retryDeferredFolderTrash queues the empty-folder check for every deferred
// folder that no longer has work inside it.
func (c *coState) retryDeferredFolderTrash() {
	for dir := range c.local.deferredFolderTrash {
		if c.busyUnder(dir) {
			continue
		}
		delete(c.local.deferredFolderTrash, dir)
		c.queue.EnqueueAction(SyncTask{Kind: TaskTrashEmptyFolder, Path: dir, Source: "trash-empty-deferred", EnqueuedAt: c.now()})
	}
}

// queueStatus answers msgQueueCounts for the status snapshot.
type queueStatus struct {
	high, bulk, inFlight int
}
