package syncengine

import (
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// This file is the coordinator: one goroutine that owns all scheduling state
// (dev-docs/sync-engine-design.md §3, Coordinator and Workers). Everything else
// reaches that state only by sending it a typed message; a message that needs an
// answer carries a reply channel. The coordinator never waits on a worker or on
// network, Vault or Drive I/O. It may write log messages and push notices and
// status to TypeScript. Any other I/O on the coordinator is to be proposed to the
// user first.
//
// Handlers are methods on *coState, which has no reference to the Engine, so a
// handler cannot call one of the Engine's message-sending wrappers and wait on
// itself.

// coordinatorInboxSize bounds the inbox. Senders block when it is full, which is
// harmless: the coordinator never sends to its own inbox.
const coordinatorInboxSize = 1024

// holdState is the part of the coordinator's state other goroutines read often:
// settings and holds. The coordinator publishes an immutable copy after every
// change, so reads cost no message.
type holdState struct {
	cfg              settings.PluginSettings
	vaultName        string
	paused           bool
	needsLogin       bool
	loginPending     bool
	offline          bool
	syncRootVerified bool
	syncRootTrashed  bool
	syncRootMissing  bool
	// loopsActive is true while workers run (Start with runLoops, until Stop).
	loopsActive bool
}

// blocked reports whether workers, the poll and Full Scan must hold off.
func (h *holdState) blocked() bool {
	return h.paused || h.needsLogin || h.loginPending
}

// coordinator is the engine's handle on the coordinator goroutine.
type coordinator struct {
	inbox chan any
	// quit asks the loop to exit; done is closed once it has.
	quit chan struct{}
	done chan struct{}
	// holds is the published holdState; written only by the coordinator.
	holds atomic.Pointer[holdState]
}

// coState is the coordinator-owned state. Only the coordinator goroutine reads or
// writes it.
type coState struct {
	co      *coordinator
	now     func() time.Time
	cache   *syncstate.Cache
	sink    EventSink
	logs    *logRing
	metrics *metricsTracker

	h holdState
	// loginNotified dedupes the persistent login Notice.
	loginNotified bool
	lastEmitted   settings.GlobalStatusEvent
	hasEmitted    bool
	lastCountAt   time.Time    // when the pending-work count was last computed
	countRuns     atomic.Int64 // pending-work computations; atomic so tests can read it
	statusTimer   *time.Timer  // a rate-limited push still to send

	queue *workQueue
	lease leaseTable
	// fileTakers are idle file workers waiting for a job.
	fileTakers []chan *SyncTask
	// drainWaiters are FlushHighPriority calls waiting for the High lane to drain.
	drainWaiters []chan bool
	// pollWaiters wait for a poll cycle not handed out yet; cycleWaiters for the
	// one running (FlushAndPoll). Both get true when it ends, false when the
	// loops stop.
	pollWaiters, cycleWaiters []chan string

	batch       *changeBatch
	nextBatchID uint64
	// pendingRemote holds paths with a Drive change seen but not yet resolved
	// (from the feed or a Full Scan); a path leaves when its task finishes.
	pendingRemote map[string]bool
	// openPaths are the files open in a view (SetOpenPaths); the queue's active
	// path is the one in the active editor.
	openPaths map[string]bool
	// gateClosed is the drain gate (dev-docs/sync-engine-design.md §7, Pull
	// before push): until a full changes.list drain has been applied, only an
	// interactive task on a file whose Drive ID is known may run.
	gateClosed bool
	// scanAfterDrain asks for the session's first Full Scan once the first drain
	// has opened the gate; scanTimer delays an automatic scan until
	// minAutoScanSpacing has passed since the last one started.
	scanAfterDrain bool
	scanTimer      *time.Timer

	// gateEnabled turns the drain gate on (Start with loops, or a test that opts
	// in). While off, closing it does nothing: step-driven tests poll themselves.
	gateEnabled bool

	// retries holds paths whose task failed, waiting to run again with backoff;
	// a failure no longer holds back the change cursor (remediation B2.10).
	retries map[string]*retryEntry
	// rootTrashHeld holds paths whose task stopped because the Drive sync folder
	// is in the Drive trash; they are queued again when it is restored.
	rootTrashHeld map[string]bool
	// gateDeferred holds opened paths whose task found it unsafe to run before the
	// drain (§7, Open file); they wait for the gate like any other task.
	gateDeferred map[string]bool
	// startupPending is true from a session start until its startup job (account
	// check, sync root) ends; no opened file bypasses the gate before that.
	startupPending bool

	// Poll cadence inputs (dev-docs/sync-engine-design.md §2, Cadence).
	hidden      bool      // window hidden: no timer polls
	lastLocalAt time.Time // last local edit or open
	// pollFound records that the poll cycle in progress found work (another
	// client's or an outside change in the sync root); pollStep is the adaptive
	// timer interval it leads to (0: none yet, use the cadence cap).
	pollFound    bool
	pollStep     time.Duration
	lastPollAt   time.Time // when the last poll was handed out
	pollTimerDue time.Time // when the armed poll timer fires

	fullScanRunning bool

	sys systemSchedule

	local localState
}

// newCoordinatorState builds the coordinator's initial state.
func newCoordinatorState(e *Engine) *coState {
	c := &coState{
		co:      e.co,
		now:     e.now,
		cache:   e.cache,
		sink:    e.sink,
		logs:    e.logs,
		metrics: e.metrics,
		h:       holdState{cfg: settings.DefaultSettings()},
		queue:   newWorkQueue(),
		lease:   newLeaseTable(),

		pendingRemote: make(map[string]bool),
		openPaths:     make(map[string]bool),
		retries:       make(map[string]*retryEntry),
		rootTrashHeld: make(map[string]bool),
		gateDeferred:  make(map[string]bool),
		local:         newLocalState(),
	}
	c.queue.busy = c.pathUnavailable
	c.publish()
	return c
}

// startCoordinator starts the coordinator goroutine. It runs for the engine's
// whole life: Stop ends the workers, Close ends the coordinator.
func (e *Engine) startCoordinator() {
	e.co.inbox = make(chan any, coordinatorInboxSize)
	e.co.quit = make(chan struct{})
	e.co.done = make(chan struct{})
	go e.coState.run()
}

// Close stops the engine (as Stop) and then the coordinator. Every later call
// that needs the coordinator returns a zero result. Call it once, at shutdown.
func (e *Engine) Close() {
	e.Stop()
	e.eventCancel()
	select {
	case <-e.co.done:
	default:
		close(e.co.quit)
		<-e.co.done
	}
}

// send delivers a one-way message. It returns false if the coordinator has
// stopped, in which case the message is dropped.
func (e *Engine) send(m any) bool {
	return sendTo(e.co, m)
}

func sendTo(co *coordinator, m any) bool {
	select {
	case co.inbox <- m:
		return true
	case <-co.done:
		return false
	}
}

// call sends the message mk builds around a reply channel and waits for the
// reply. If the coordinator has stopped it returns T's zero value.
func call[T any](e *Engine, mk func(reply chan T) any) T {
	reply := make(chan T, 1)
	var zero T
	if !e.send(mk(reply)) {
		return zero
	}
	select {
	case v := <-reply:
		return v
	case <-e.co.done:
		return zero
	}
}

// ack is the reply of a request whose only answer is "done".
type ack struct{}

// holds returns the published holdState.
func (e *Engine) holds() *holdState {
	return e.co.holds.Load()
}

// publish makes the current holds visible to other goroutines.
func (c *coState) publish() {
	h := c.h
	c.co.holds.Store(&h)
}

// run is the coordinator loop.
func (c *coState) run() {
	defer close(c.co.done)
	heartbeat := time.NewTicker(statusHeartbeatPeriod)
	defer heartbeat.Stop()
	for {
		var pollC, scanC, statusC <-chan time.Time
		if c.sys.pollTimer != nil {
			pollC = c.sys.pollTimer.C
		}
		if c.statusTimer != nil {
			statusC = c.statusTimer.C
		}
		if c.scanTimer != nil {
			scanC = c.scanTimer.C
		}
		select {
		case <-c.co.quit:
			if c.statusTimer != nil {
				c.statusTimer.Stop()
			}
			c.stopScanTimer()
			c.sys.stopTimer()
			c.local.stopAllTimers()
			c.stopRetries()
			return
		case m := <-c.co.inbox:
			c.handle(m)
			c.emitStatus()
		case <-pollC:
			c.sys.pollTimer = nil
			c.sys.pollDue = true
			c.dispatchSystem()
		case <-scanC:
			c.scanTimer = nil
			c.requestAutoScan()
		case <-statusC:
			c.statusTimer = nil
			c.emitStatus()
		case <-heartbeat.C:
			if c.h.loopsActive {
				c.sys.accountCheckDue = true
				c.dispatchSystem()
			}
			c.emitStatus()
		}
	}
}

// handle applies one message. Messages are grouped by the file that defines them.
func (c *coState) handle(m any) {
	switch m := m.(type) {
	// Holds, settings and status (this file).
	case msgSetStartState:
		c.h.cfg, c.h.vaultName, c.h.paused, c.h.needsLogin = m.cfg, m.vaultName, m.paused, m.needsLogin
		c.loginNotified = false
		c.publish()
		m.reply <- ack{}
	case msgSetConfig:
		prev := c.h.cfg
		c.h.cfg = m.cfg
		c.publish()
		m.reply <- prev
	case msgSetPaused:
		resumed := c.h.paused && !m.v
		c.h.paused = m.v
		c.publish()
		if resumed {
			// Pull before push: no queued upload runs before the drain. The hold is
			// cleared first, so the drain poll this asks for isn't skipped as held.
			c.closeGate()
		}
		c.afterHoldsChanged()
		m.reply <- ack{}
	case msgSetNeedsLogin:
		c.setNeedsLogin(m.v)
		m.reply <- ack{}
	case msgSetOffline:
		wasOffline := c.h.offline
		c.h.offline = m.v
		c.publish()
		if m.v && !wasOffline {
			c.closeGate() // a drain is needed again once back online; no poll now
		}
		m.reply <- ack{}
	case msgCloseGate:
		if m.enable {
			c.gateEnabled = true
		}
		c.closeGate()
		m.reply <- ack{}
	case msgOpenGate:
		c.openGate()
		m.reply <- ack{}
	case msgGateClosedForTest:
		m.reply <- c.gateClosed
	case msgSetLoginPending:
		confirmed := c.h.loginPending && !m.v
		c.h.loginPending = m.v
		if confirmed {
			c.closeGate() // after clearing the hold, so the drain poll runs
		}
		c.publish()
		c.afterHoldsChanged()
		m.reply <- ack{}
	case msgSetSyncRootVerified:
		c.h.syncRootVerified = m.v
		c.publish()
		m.reply <- ack{}
	case msgSetSyncRootTrashed:
		c.setSyncRootTrashed(m.v)
		m.reply <- ack{}
	case msgSetSyncRootMissing:
		was := c.h.syncRootMissing
		c.h.syncRootMissing = m.v
		c.publish()
		if m.v && !was && m.notify {
			name := c.cache.SyncRoot().RootFolderName
			c.log(settings.LogWarning, "Drive sync root folder can't be found; pausing sync", name)
			c.notice(fmt.Sprintf(syncRootMissingNoticeFormat, name))
		}
		m.reply <- was
	case msgEmitStatus:
		c.emitStatus()
		m.reply <- ack{}
	case msgNotice:
		c.notice(m.text)
		m.reply <- ack{}

	// System jobs: poll, Full Scan, account check (this file).
	case msgSetLoops:
		c.setLoops(m.active)
		m.reply <- ack{}
	case msgWakePoll:
		c.sys.pollDue = true
		c.dispatchSystem()
	case msgRequestPoll:
		c.requestPoll()
	case msgSetVisible:
		c.hidden = !m.visible
		c.armPollTimer()
		if m.visible {
			c.requestPoll()
		}
		m.reply <- ack{}
	case msgActivity:
		wasActive := c.cadenceActive()
		switch m.kind {
		case activityLocal:
			c.lastLocalAt = c.now()
		case activityFeedWork:
			c.pollFound = true
		case activityUpload:
			// Before the first upload after an idle stretch, look at the feed.
			if c.now().Sub(c.lastPollAt) > time.Duration(c.h.cfg.DrivePollActiveMs)*time.Millisecond {
				c.requestPoll()
			}
		}
		if !wasActive && c.cadenceActive() {
			// Switch to the active cadence now, unless a poll is already due sooner.
			if d := c.pollInterval(); c.sys.pollTimer == nil || c.now().Add(d).Before(c.pollTimerDue) {
				c.armPollTimer()
			}
		}
	case msgRequestFullScan:
		c.sys.scanDue = true
		c.dispatchSystem()
	case msgTakeSystemJob:
		if !c.h.loopsActive {
			m.reply <- sysNone // loops stopped: the worker exits
			break
		}
		c.sys.taker = m.reply
		c.dispatchSystem()
	case msgSystemJobDone:
		c.systemJobDone(m.kind, m.ok)
		m.reply <- ack{}

	default:
		if !c.handleQueue(m) && !c.handleLocal(m) {
			panic(fmt.Sprintf("syncengine: coordinator got unknown message %T", m))
		}
	}
}

// Messages for holds, settings and status.
type (
	msgSetStartState struct {
		cfg                settings.PluginSettings
		vaultName          string
		paused, needsLogin bool
		reply              chan ack
	}
	// msgSetConfig replaces the settings; the reply is the previous ones.
	msgSetConfig struct {
		cfg   settings.PluginSettings
		reply chan settings.PluginSettings
	}
	msgSetPaused struct {
		v     bool
		reply chan ack
	}
	msgSetNeedsLogin struct {
		v     bool
		reply chan ack
	}
	msgSetOffline struct {
		v     bool
		reply chan ack
	}
	msgSetLoginPending struct {
		v     bool
		reply chan ack
	}
	msgSetSyncRootVerified struct {
		v     bool
		reply chan ack
	}
	msgSetSyncRootTrashed struct {
		v     bool
		reply chan ack
	}
	// msgSetSyncRootMissing sets the flag; the reply is its previous value. With
	// notify, a newly missing root is logged and announced once.
	msgSetSyncRootMissing struct {
		v, notify bool
		reply     chan bool
	}
	msgEmitStatus struct{ reply chan ack }
	// msgCloseGate closes the drain gate and asks for a poll to reopen it; enable
	// first turns the gate on (Start).
	msgCloseGate struct {
		enable bool
		reply  chan ack
	}
	msgOpenGate struct{ reply chan ack }
	// msgGateClosedForTest reports whether the drain gate is closed (tests).
	msgGateClosedForTest struct{ reply chan bool }
	msgNotice            struct {
		text  string
		reply chan ack
	}
)

func (c *coState) log(sev, msg, detail string) {
	c.logs.Log(sev, msg, detail, c.now())
}

func (c *coState) notice(text string) {
	if c.sink != nil {
		c.sink.EmitNotice(text)
	}
}

// closeGate closes the drain gate and asks for a poll, whose completed drain
// opens it again.
//
// The gate is absolute: nothing is dispatched while it is closed. Closing it
// abandons the current change batch, whose token is then never committed: the
// next drain reads again from the saved token, and its paths merge with those
// already queued. While offline no poll is asked for; the next successful one
// opens the gate.
func (c *coState) closeGate() {
	if !c.gateEnabled {
		return
	}
	c.gateClosed = true
	clear(c.gateDeferred)
	c.batch = nil
	if !c.h.offline {
		c.sys.pollDue = true
		c.dispatchSystem()
	}
}

// openGate opens the drain gate after a completed drain. The first opening of a
// session ends the startup catch-up and asks for the session's Full Scan.
func (c *coState) openGate() {
	if !c.gateClosed {
		return
	}
	c.gateClosed = false
	clear(c.gateDeferred)
	c.metrics.FinishCatchUp(c.now())
	if c.scanAfterDrain {
		c.scanAfterDrain = false
		c.requestAutoScan()
	}
	c.dispatch()
	c.dispatchSystem()
}

// requestAutoScan asks for an automatic Full Scan, now if the last one started
// at least FullScanMinSpacingMin ago (across sessions too), otherwise when that
// time comes. A scan the user asks for (msgRequestFullScan) doesn't wait.
func (c *coState) requestAutoScan() {
	spacing := time.Duration(c.h.cfg.FullScanMinSpacingMin) * time.Minute
	last := c.cache.FullScan().LastStartedAtMs
	wait := time.Duration(0)
	if last > 0 {
		wait = spacing - c.now().Sub(time.UnixMilli(last))
	}
	if wait <= 0 {
		c.stopScanTimer()
		c.sys.scanDue = true
		c.dispatchSystem()
		return
	}
	if c.scanTimer == nil {
		c.scanTimer = time.NewTimer(wait)
	}
}

func (c *coState) stopScanTimer() {
	if c.scanTimer != nil {
		c.scanTimer.Stop()
		c.scanTimer = nil
	}
}

// afterHoldsChanged lets queued work and waiting system jobs run once a hold lifts.
func (c *coState) afterHoldsChanged() {
	c.dispatch()
	c.dispatchSystem()
	c.emitStatus()
}

func (c *coState) setNeedsLogin(v bool) {
	was := c.h.needsLogin
	c.h.needsLogin = v
	if was && !v {
		c.closeGate() // a new login drains before anything else syncs
	}
	notify := v && !c.loginNotified
	if notify {
		c.loginNotified = true
	} else if !v {
		c.loginNotified = false
	}
	c.publish()
	if notify && !was {
		c.notice(loginNoticeMessage)
	}
	c.afterHoldsChanged()
}

// setSyncRootTrashed records whether the Drive sync-root folder is in the Drive
// trash, logging each transition and showing a persistent Notice when it becomes
// trashed.
func (c *coState) setSyncRootTrashed(trashed bool) {
	if c.h.syncRootTrashed == trashed {
		return
	}
	c.h.syncRootTrashed = trashed
	c.publish()
	name := c.cache.SyncRoot().RootFolderName
	if !trashed {
		c.log(settings.LogInfo, "Drive sync root folder restored from the Drive trash", name)
		for _, p := range slices.Sorted(maps.Keys(c.rootTrashHeld)) {
			pri := PriorityHigh
			if c.openPaths[p] {
				pri = PriorityInteractive
			}
			c.queue.Enqueue(p, pri, "sync-root-restored", c.now(), 0)
		}
		if len(c.rootTrashHeld) > 0 {
			clear(c.rootTrashHeld)
			c.dispatch()
		}
		return
	}
	c.log(settings.LogWarning, "Drive sync root folder is in the Drive trash; mirroring its trash and holding uploads", name)
	c.notice(fmt.Sprintf(syncRootTrashedNoticeFormat, name))
}

// statusMinSpacing limits how often the pending-work count is recomputed (it
// walks every queued path, and moves with every task during a burst); other
// status changes, the catch-up flag included, go out at once.
const statusMinSpacing = 250 * time.Millisecond

// emitStatus pushes the global status to TypeScript when it changed. The
// coordinator calls it after every message. The cheap fields are checked every
// time; the count is recomputed with them when they changed, and otherwise at
// most once per statusMinSpacing (statusTimer catches up after a burst).
func (c *coState) emitStatus() {
	if c.sink == nil {
		return
	}
	ev := c.statusFields()
	ev.PendingWork = c.lastEmitted.PendingWork
	if c.hasEmitted && ev == c.lastEmitted {
		if wait := statusMinSpacing - c.now().Sub(c.lastCountAt); wait > 0 {
			if c.statusTimer == nil {
				c.statusTimer = time.NewTimer(wait)
			}
			return
		}
	}
	if c.statusTimer != nil {
		c.statusTimer.Stop()
		c.statusTimer = nil
	}
	ev.PendingWork, c.lastCountAt = c.pendingWork(), c.now()
	if c.hasEmitted && ev == c.lastEmitted {
		return
	}
	c.lastEmitted, c.hasEmitted = ev, true
	c.sink.EmitGlobalStatus(ev)
}

// globalStatus is the current GlobalStatusEvent: the one source for the push
// (emitStatus) and for RPC replies (Engine.GlobalStatus).
func (c *coState) globalStatus() settings.GlobalStatusEvent {
	ev := c.statusFields()
	ev.PendingWork = c.pendingWork()
	return ev
}

// statusFields is the GlobalStatusEvent without PendingWork, the one field
// expensive to compute.
func (c *coState) statusFields() settings.GlobalStatusEvent {
	return settings.GlobalStatusEvent{
		Paused:         c.h.paused,
		NeedsLogin:     c.h.needsLogin,
		ConflictsTotal: c.cache.ConflictCounts().Total,
		CatchingUp:     c.h.loopsActive && c.gateClosed && !c.h.blocked() && !c.h.offline,
	}
}

// pendingWork counts the distinct files with event-driven work pending (see
// settings.GlobalStatusEvent.PendingWork).
func (c *coState) pendingWork() int {
	c.countRuns.Add(1)
	paths := make(map[string]struct{})
	add := func(p string) { paths[p] = struct{}{} }
	for p := range c.local.debounces {
		add(p)
	}
	for p := range c.local.pendingDeletes {
		add(p)
	}
	// Not pendingCreates: it only remembers recent creates for rename matching;
	// the create's own upload is in the hold-down or the queue.
	c.queue.eventPaths(add)
	return len(paths)
}

// System jobs run on the system worker, one at a time: a poll cycle (poll, then
// a Full Scan when its interval is due), a requested Full Scan, or the retry of
// an outstanding account check.
type systemJobKind int

const (
	sysNone systemJobKind = iota
	sysPollCycle
	sysFullScan
	sysAccountCheck
	// sysStartup does Start's Drive work (account check, sync root, first
	// token) after Start has returned, then asks for a drain and a Full Scan.
	sysStartup
)

// systemSchedule is the coordinator's bookkeeping for system jobs.
type systemSchedule struct {
	startupDue, pollDue, scanDue, accountCheckDue bool
	// taker is the idle system worker waiting for a job, if any.
	taker chan systemJobKind
	// running is the job the system worker is executing.
	running   systemJobKind
	pollTimer *time.Timer
}

func (s *systemSchedule) stopTimer() {
	if s.pollTimer != nil {
		s.pollTimer.Stop()
		s.pollTimer = nil
	}
}

// Messages for system jobs.
type (
	// msgSetLoops records that workers started or stopped. A start is a session
	// start (see setLoops).
	msgSetLoops struct {
		active bool
		reply  chan ack
	}
	msgWakePoll struct{}
	// msgRequestPoll asks for a poll soon (a trigger: focus, visible, online).
	// Bursts coalesce, and polls are at least minPollSpacing apart.
	msgRequestPoll struct{}
	msgSetVisible  struct {
		visible bool
		reply   chan ack
	}
	// msgActivity feeds the cadence: local editing, another client's write seen
	// in the feed, or an upload about to start.
	msgActivity        struct{ kind activityKind }
	msgRequestFullScan struct{}
	msgTakeSystemJob   struct{ reply chan systemJobKind }
	msgSystemJobDone   struct {
		kind  systemJobKind
		ok    bool // a poll cycle reached Drive
		reply chan ack
	}
)

// setLoops records that workers started or stopped. Starting arms the poll timer
// and, if asked, an initial Full Scan; stopping drops any waiting system worker.
func (c *coState) setLoops(active bool) {
	c.h.loopsActive = active
	c.publish()
	if c.sys.taker != nil {
		c.sys.taker <- sysNone
		c.sys.taker = nil
	}
	// running is left as it is: only the matching msgSystemJobDone clears it, so a
	// job still finishing from before can't overlap one dispatched after a restart.
	c.sys.stopTimer()
	c.stopScanTimer()
	if !active {
		for _, t := range c.fileTakers {
			t <- nil
		}
		c.fileTakers = nil
		releaseWaiters(&c.pollWaiters, "")
		releaseWaiters(&c.cycleWaiters, "")
		return
	}
	// Every loop start is a session start: the startup job, then a drain behind
	// the closed gate, then (spacing allowing) a Full Scan.
	c.gateEnabled = true
	c.sys.startupDue = true
	c.startupPending = true
	c.scanAfterDrain = true
	c.closeGate()
	c.armPollTimer()
}

// releaseWaiters answers and forgets every waiter in *ws with a
// settings.FlushResult.DriveCheck value ("" when the loops stopped).
func releaseWaiters(ws *[]chan string, outcome string) {
	for _, w := range *ws {
		w <- outcome
	}
	*ws = nil
}

// activityKind classifies msgActivity.
type activityKind int

const (
	activityLocal activityKind = iota
	// activityFeedWork: a changes.list page held work for this client (another
	// client's write, or a change made outside the plugin).
	activityFeedWork
	activityUpload
)

const (
	// activityWindow is how long local editing keeps the poll at the active
	// cadence (or faster).
	activityWindow = 5 * time.Minute
	// fastPollInterval is the timer interval after a poll that found work;
	// each poll that finds nothing doubles it, up to the cadence cap. It is
	// above minPollSpacing.
	fastPollInterval = 5 * time.Second
	// minPollSpacing is the shortest gap between two triggered polls, so a burst
	// of triggers costs one changes.list call.
	minPollSpacing = 2 * time.Second
)

// cadenceActive reports whether the user edited within activityWindow.
func (c *coState) cadenceActive() bool {
	return c.now().Sub(c.lastLocalAt) < activityWindow
}

// pollCap is the longest timer interval: the active cadence while the user is
// editing, the idle cadence otherwise and while offline or held.
func (c *coState) pollCap() time.Duration {
	if !c.h.offline && !c.h.blocked() && c.cadenceActive() {
		return time.Duration(c.h.cfg.DrivePollActiveMs) * time.Millisecond
	}
	return time.Duration(c.h.cfg.DrivePollIdleMs) * time.Millisecond
}

// pollInterval is the timer interval: the adaptive step while another client
// or an outside change keeps the feed busy, capped by pollCap; offline or held
// always uses the cap.
func (c *coState) pollInterval() time.Duration {
	limit := c.pollCap()
	if c.pollStep > 0 && c.pollStep < limit && !c.h.offline && !c.h.blocked() {
		return c.pollStep
	}
	return limit
}

// adaptPollStep ends a poll cycle: back to fastPollInterval when it found work,
// otherwise twice the last step (dropped once it reaches the idle cadence).
func (c *coState) adaptPollStep() {
	switch {
	case c.pollFound:
		c.pollStep = fastPollInterval
	case c.pollStep > 0:
		c.pollStep *= 2
		if c.pollStep >= time.Duration(c.h.cfg.DrivePollIdleMs)*time.Millisecond {
			c.pollStep = 0
		}
	}
	c.pollFound = false
}

// armPollTimer schedules the next timer poll; none while the window is hidden.
func (c *coState) armPollTimer() {
	c.sys.stopTimer()
	if c.hidden {
		return
	}
	c.armPollTimerIn(c.pollInterval())
}

// armPollTimerIn arms the poll timer to fire after d. Unlike the cadence, a
// triggered poll is armed even while the window is hidden.
func (c *coState) armPollTimerIn(d time.Duration) {
	c.sys.stopTimer()
	if !c.h.loopsActive {
		return
	}
	c.pollTimerDue = c.now().Add(d)
	c.sys.pollTimer = time.NewTimer(d)
}

// requestPoll asks for a poll as soon as minPollSpacing allows. Requests while
// sync is held are ignored: the hold's own release asks for one.
func (c *coState) requestPoll() {
	if c.h.blocked() {
		return
	}
	wait := minPollSpacing - c.now().Sub(c.lastPollAt)
	if wait <= 0 {
		c.sys.pollDue = true
		c.dispatchSystem()
		return
	}
	if c.sys.pollTimer == nil || c.now().Add(wait).Before(c.pollTimerDue) {
		c.armPollTimerIn(wait)
	}
}

// dispatchSystem hands the idle system worker its next job: a requested Full
// Scan first, then a due poll, then an account check. A poll a flush waits for
// goes ahead of the scan.
func (c *coState) dispatchSystem() {
	if c.sys.taker == nil || c.sys.running != sysNone {
		return
	}
	flushWaits := c.sys.pollDue && len(c.pollWaiters) > 0
	var kind systemJobKind
	switch {
	case c.sys.startupDue:
		kind, c.sys.startupDue = sysStartup, false
	case c.sys.scanDue && !c.h.blocked() && !c.gateClosed && !flushWaits:
		kind, c.sys.scanDue = sysFullScan, false
	case c.sys.pollDue:
		kind, c.sys.pollDue = sysPollCycle, false
		c.lastPollAt = c.now()
		c.cycleWaiters = append(c.cycleWaiters, c.pollWaiters...)
		c.pollWaiters = nil
	case c.sys.accountCheckDue:
		kind, c.sys.accountCheckDue = sysAccountCheck, false
	default:
		return
	}
	c.sys.running = kind
	c.sys.taker <- kind
	c.sys.taker = nil
}

// systemJobDone records that the system worker finished a job; ok is whether
// a poll cycle reached Drive.
func (c *coState) systemJobDone(kind systemJobKind, ok bool) {
	if c.sys.running == kind {
		c.sys.running = sysNone
	}
	switch kind {
	case sysPollCycle:
		outcome := settings.DriveCheckDone
		if !ok {
			outcome = settings.DriveCheckFailed
		}
		releaseWaiters(&c.cycleWaiters, outcome)
		c.adaptPollStep()
		c.armPollTimer()
		// The periodic scan: due when no cycle has completed yet, or the last one
		// completed FullScanIntervalMin ago. Never before the session's first drain.
		meta := c.cache.FullScan()
		interval := time.Duration(c.h.cfg.FullScanIntervalMin) * time.Minute
		if !c.gateClosed && (!meta.Initialized || c.now().Sub(time.UnixMilli(meta.LastCompletedAtMs)) >= interval) {
			c.requestAutoScan()
		}
	case sysStartup:
		c.sys.pollDue = true // pull before push
		// A startup job left over from a previous session can end after a new
		// session started; that session's own startup job is then still due.
		if !c.sys.startupDue {
			c.startupPending = false
			c.dispatch() // an opened file may now bypass the gate
		}
	}
	c.emitStatus()
	c.dispatchSystem()
}
