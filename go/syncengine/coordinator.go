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
	cfg                 settings.PluginSettings
	vaultName           string
	paused              bool
	needsLogin          bool
	loginPending        bool
	offline             bool
	initialSyncChecking bool
	awaitingInitialSync bool
	pendingInitDelCount int
	pendingInitDelSide  string
	syncRootVerified    bool
	syncRootTrashed     bool
	syncRootMissing     bool
	// loopsActive is true while workers run (Start with runLoops, until Stop).
	loopsActive bool
}

// blocked reports whether workers, the poll and Full Scan must hold off.
func (h *holdState) blocked() bool {
	return h.paused || h.needsLogin || h.loginPending || h.initialSyncChecking || h.awaitingInitialSync || h.pendingInitDelCount > 0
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
	co                *coordinator
	now               func() time.Time
	serverClockOffset func() time.Duration
	cache             *syncstate.Cache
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
	// fixedWorkerCount pins dispatch concurrency when EngineDeps.WorkerCount > 0 (tests).
	fixedWorkerCount int
	// fileTakers are idle file workers waiting for a job.
	fileTakers []chan *SyncTask
	// drainWaiters are FlushPending calls waiting for the High lane to drain.
	drainWaiters []chan bool
	// pollWaiters wait for a poll cycle not handed out yet; cycleWaiters for the
	// one running (FlushPending with poll). Both get true when it ends, false when
	// the loops stop.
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
	// before push): until a full changes.list drain has been applied, nothing runs.
	gateClosed bool
	scanTimer  *time.Timer
	heartbeat  *time.Ticker

	// gateEnabled turns the drain gate on (Start with loops, or a test that opts
	// in). While off, closing it does nothing: step-driven tests poll themselves.
	gateEnabled bool

	// retries holds paths whose task failed, waiting to run again with backoff;
	// a failure no longer holds back the change cursor (remediation B2.10).
	retries map[string]*retryEntry
	// rootTrashHeld holds paths whose task stopped because the Drive sync folder
	// is in the Drive trash; they are queued again when it is restored.
	rootTrashHeld map[string]bool

	// Initial sync guard & clean completion tracking.
	initialScanCycleDone    bool
	initialDeleteCandidates []string
	initialDeleteSide       string

	// Poll cadence inputs (dev-docs/sync-engine-design.md §2).
	hidden             bool      // window hidden: starts true until SetVisible reports visibility
	visibilityReported bool      // true after the first SetVisible call
	lastPollAt         time.Time // when the last poll was handed out
	pollTimerDue    time.Time // when the armed poll timer fires
	pollIsTriggered bool      // true when pollTimer holds an explicit triggered poll

	fullScanRunning bool

	sys systemSchedule

	local localState

	presence presenceState
}

// newCoordinatorState builds the coordinator's initial state.
func newCoordinatorState(e *Engine) *coState {
	var offsetFn func() time.Duration
	if e.drive != nil {
		offsetFn = e.drive.ServerClockOffset
	}
	c := &coState{
		co:                e.co,
		now:               e.now,
		serverClockOffset: offsetFn,
		cache:             e.cache,
		sink:              e.sink,
		logs:              e.logs,
		metrics:           e.metrics,
		h:                 holdState{cfg: settings.DefaultSettings()},
		queue:             newWorkQueue(),
		lease:             newLeaseTable(),
		fixedWorkerCount:  e.fixedWorkerCount,

		pendingRemote: make(map[string]bool),
		openPaths:     make(map[string]bool),
		retries:       make(map[string]*retryEntry),
		rootTrashHeld: make(map[string]bool),
		hidden:        true,
		local:         newLocalState(),
		presence:      newPresenceState(),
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
	e.cancelDriveProbe()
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
	c.syncHeartbeat()
	defer c.stopHeartbeat()
	for {
		var pollC, scanC, statusC, heartbeatC <-chan time.Time
		if c.sys.pollTimer != nil {
			pollC = c.sys.pollTimer.C
		}
		if c.statusTimer != nil {
			statusC = c.statusTimer.C
		}
		if c.scanTimer != nil {
			scanC = c.scanTimer.C
		}
		if c.heartbeat != nil {
			heartbeatC = c.heartbeat.C
		}
		select {
		case <-c.co.quit:
			if c.statusTimer != nil {
				c.statusTimer.Stop()
			}
			c.stopHeartbeat()
			c.stopScanTimer()
			c.sys.stopTimer()
			c.local.stopAllTimers()
			c.presence.stopAllTimers()
			c.presence.releaseIdleWaiters()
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
			if c.h.loopsActive && !c.hidden && !c.h.blocked() && !c.gateClosed && c.cache.Session().State == syncstate.SessionStateDone {
				c.sys.scanDue = true
				c.dispatchSystem()
			}
		case <-statusC:
			c.statusTimer = nil
			c.emitStatus()
		case <-heartbeatC:
			c.local.sweepEchoes(c.now())
			if c.h.loopsActive {
				c.sys.accountCheckDue = true
				c.dispatchSystem()
			}
			c.emitStatus()
		}
	}
}

// syncHeartbeat ensures the 1-minute status/account-check heartbeat runs only
// while the window is visible, so hidden sessions wake nothing in background.
func (c *coState) syncHeartbeat() {
	if c.hidden {
		c.stopHeartbeat()
		return
	}
	if c.heartbeat == nil {
		c.heartbeat = time.NewTicker(statusHeartbeatPeriod)
	}
}

func (c *coState) stopHeartbeat() {
	if c.heartbeat != nil {
		c.heartbeat.Stop()
		c.heartbeat = nil
	}
}

// handle applies one message. Messages are grouped by the file that defines them.
func (c *coState) handle(m any) {
	switch m := m.(type) {
	// Holds, settings and status (this file).
	case msgSetStartState:
		c.h.cfg, c.h.vaultName, c.h.paused, c.h.needsLogin = m.cfg, m.vaultName, m.paused, m.needsLogin
		c.h.initialSyncChecking, c.h.awaitingInitialSync = m.checking, m.awaiting
		c.h.pendingInitDelCount, c.h.pendingInitDelSide = 0, ""
		c.initialScanCycleDone = false
		c.initialDeleteCandidates = nil
		c.initialDeleteSide = ""
		c.loginNotified = false
		c.publish()
		m.reply <- ack{}
	case msgSetInitialHolds:
		wasBlocked := c.h.blocked()
		c.h.initialSyncChecking = m.checking
		c.h.awaitingInitialSync = m.awaiting
		c.publish()
		if wasBlocked && !c.h.blocked() {
			c.afterHoldsChanged()
			c.onPresenceBecameEligible()
			c.armScanTimer(true)
		} else {
			if !wasBlocked && c.h.blocked() {
				c.onPresenceHoldEntered()
				c.stopPeriodicPollTimer()
			}
			c.emitStatus()
		}
		m.reply <- ack{}
	case msgSetPendingInitialDeletes:
		c.h.pendingInitDelCount = m.count
		c.h.pendingInitDelSide = m.side
		c.initialDeleteCandidates = slices.Clone(m.candidates)
		c.initialDeleteSide = m.side
		c.publish()
		c.emitStatus()
		m.reply <- ack{}
	case msgPeekInitialDeleteCandidates:
		m.reply <- initialDeletePayload{
			candidates: slices.Clone(c.initialDeleteCandidates),
			side:       c.initialDeleteSide,
		}
	case msgFinishInitialDeleteGuard:
		c.initialDeleteCandidates = nil
		c.initialDeleteSide = ""
		wasBlocked := c.h.blocked()
		c.h.pendingInitDelCount = 0
		c.h.pendingInitDelSide = ""
		c.publish()
		high, bulk, inFlight := c.queue.Counts()
		if high == 0 && bulk == 0 && inFlight == 0 {
			c.initialScanCycleDone = false
			m.reply <- true
		} else {
			c.initialScanCycleDone = true
			m.reply <- false
		}
		if wasBlocked && !c.h.blocked() {
			c.afterHoldsChanged()
		}
	case msgInitialScanCycleComplete:
		high, bulk, inFlight := c.queue.Counts()
		if c.h.pendingInitDelCount == 0 && high == 0 && bulk == 0 && inFlight == 0 {
			c.initialScanCycleDone = false
			m.reply <- true
		} else {
			c.initialScanCycleDone = true
			m.reply <- false
		}
	case msgInitialSessionDone:
		c.initialScanCycleDone = false
		c.armScanTimer(true)
		m.reply <- ack{}
	case msgClearInitialState:
		c.initialScanCycleDone = false
		c.initialDeleteCandidates = nil
		c.initialDeleteSide = ""
		c.h.pendingInitDelCount = 0
		c.h.pendingInitDelSide = ""
		c.presence.resetDriveState()
		c.publish()
		m.reply <- ack{}
	case msgSetConfig:
		prev := c.h.cfg
		c.h.cfg = m.cfg
		c.publish()
		if prev.FullScanIntervalMin != m.cfg.FullScanIntervalMin {
			c.armScanTimer(true)
		}
		if prev.MinPollIntervalSec != m.cfg.MinPollIntervalSec ||
			prev.MaxPollIntervalSec != m.cfg.MaxPollIntervalSec {
			c.adjustPollTimer()
		}
		if prev.MaxConcurrentWorkers != m.cfg.MaxConcurrentWorkers {
			c.dispatch()
		}
		m.reply <- prev
	case msgSetPaused:
		resumed := c.h.paused && !m.v
		c.h.paused = m.v
		c.publish()
		if m.v {
			c.onPresenceHoldEntered()
			c.stopPeriodicPollTimer()
		} else if resumed {
			// Pull before push: no queued upload runs before the drain. The hold is
			// cleared first, so the drain poll this asks for isn't skipped as held.
			c.closeGate()
			c.onPresenceBecameEligible()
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
			c.onPresenceHoldEntered()
			c.closeGate() // a drain is needed again once back online; no poll now
		} else if wasOffline && !m.v {
			c.onPresenceBecameEligible()
			c.requestPoll()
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
		if m.v {
			c.onPresenceHoldEntered()
			c.stopPeriodicPollTimer()
		} else if confirmed {
			c.closeGate() // after clearing the hold, so the drain poll runs
		}
		c.publish()
		if confirmed {
			c.onPresenceBecameEligible()
		}
		c.afterHoldsChanged()
		m.reply <- ack{}
	case msgSetSyncRootVerified:
		c.h.syncRootVerified = m.v
		c.publish()
		if m.v {
			c.onPresenceBecameEligible()
		}
		m.reply <- ack{}
	case msgSetSyncRootTrashed:
		c.setSyncRootTrashed(m.v)
		m.reply <- ack{}
	case msgSetSyncRootMissing:
		was := c.h.syncRootMissing
		c.h.syncRootMissing = m.v
		c.publish()
		if m.v {
			c.onPresenceHoldEntered()
		} else if was {
			c.onPresenceBecameEligible()
		}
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
		firstReport := !c.visibilityReported
		c.visibilityReported = true
		wasActive := c.localActive()
		c.hidden = !m.visible
		if m.visible {
			c.presence.userActive = true
		}
		nowActive := c.localActive()
		c.syncHeartbeat()
		if m.visible {
			c.rearmDirtyLocalTimer()
			for p, r := range c.retries {
				if r.timer != nil {
					r.timer.Stop()
					r.timer = nil
					pri := PriorityHigh
					if c.openPaths[p] {
						pri = PriorityInteractive
					}
					c.queue.Enqueue(p, pri, "wake-retry", c.now(), 0)
				}
			}
			c.dispatch()
			if c.h.loopsActive {
				c.sys.accountCheckDue = true
			}
			if c.h.initialSyncChecking && c.h.loopsActive && !c.h.needsLogin && !c.h.paused && c.sys.running != sysStartup {
				c.sys.startupDue = true
			}
			c.armScanTimer(true)
			if !firstReport {
				c.requestPoll()
			}
			if !wasActive && nowActive {
				c.onBecameLocalActive()
			}
			c.adjustPollTimer()
			c.dispatchSystem()
		} else {
			c.stopScanTimer()
			if wasActive && !nowActive {
				c.onBecameLocalInactive()
			} else {
				c.stopPeriodicPollTimer()
			}
		}
		m.reply <- ack{}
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
		if !c.handleQueue(m) && !c.handleLocal(m) && !c.handlePresence(m) {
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
		checking, awaiting bool
		reply              chan ack
	}
	msgSetInitialHolds struct {
		checking, awaiting bool
		reply              chan ack
	}
	msgSetPendingInitialDeletes struct {
		count      int
		side       string
		candidates []string
		reply      chan ack
	}
	initialDeletePayload struct {
		candidates []string
		side       string
	}
	msgPeekInitialDeleteCandidates   struct{ reply chan initialDeletePayload }
	msgFinishInitialDeleteGuard      struct{ reply chan bool }
	msgInitialScanCycleComplete      struct{ reply chan bool }
	msgInitialSessionDone          struct{ reply chan ack }
	msgClearInitialState           struct{ reply chan ack }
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
	c.batch = nil
	if !c.h.offline && !c.h.blocked() {
		c.sys.pollDue = true
		c.dispatchSystem()
	}
}

// openGate opens the drain gate after a completed drain. The first opening of a
// session ends the startup catch-up.
func (c *coState) openGate() {
	if !c.gateClosed {
		return
	}
	c.gateClosed = false
	c.metrics.FinishCatchUp(c.now())
	c.armScanTimer(true)
	c.dispatch()
	c.dispatchSystem()
}

// armScanTimer schedules the periodic audit Full Scan timer when session.State
// is "done" and the window is visible, firing FullScanIntervalMin after
// LastCompletedAtMs (or immediately if already overdue when allowImmediate is true).
func (c *coState) armScanTimer(allowImmediate bool) {
	c.stopScanTimer()
	if !c.h.loopsActive || c.hidden || c.h.blocked() || c.gateClosed {
		return
	}
	sess := c.cache.Session()
	if sess.State != syncstate.SessionStateDone {
		return
	}
	interval := time.Duration(c.h.cfg.FullScanIntervalMin) * time.Minute
	wait := interval
	if sess.LastCompletedAtMs > 0 {
		wait = interval - c.now().Sub(time.UnixMilli(sess.LastCompletedAtMs))
	}
	if wait <= 0 {
		if allowImmediate {
			c.sys.scanDue = true
			c.dispatchSystem()
			return
		}
		wait = interval
	}
	c.scanTimer = time.NewTimer(wait)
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
	if v {
		c.onPresenceHoldEntered()
		c.stopPeriodicPollTimer()
	} else if was && !v {
		c.closeGate() // a new login drains before anything else syncs
	}
	notify := v && !c.loginNotified
	if notify {
		c.loginNotified = true
	} else if !v {
		c.loginNotified = false
	}
	c.publish()
	if was && !v {
		c.onPresenceBecameEligible()
	}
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
		c.onPresenceBecameEligible()
		return
	}
	c.onPresenceHoldEntered()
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
	if c.hasEmitted && globalStatusEqual(ev, c.lastEmitted) {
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
	if c.hasEmitted && globalStatusEqual(ev, c.lastEmitted) {
		return
	}
	c.lastEmitted, c.hasEmitted = ev, true
	c.sink.EmitGlobalStatus(ev)
}

func globalStatusEqual(a, b settings.GlobalStatusEvent) bool {
	if a.Paused != b.Paused ||
		a.NeedsLogin != b.NeedsLogin ||
		a.AwaitingInitialSync != b.AwaitingInitialSync ||
		a.ConflictsTotal != b.ConflictsTotal ||
		a.PendingWork != b.PendingWork ||
		a.CatchingUp != b.CatchingUp ||
		a.FullScanActive != b.FullScanActive {
		return false
	}
	if a.PendingInitialDeletes == nil && b.PendingInitialDeletes == nil {
		return true
	}
	if a.PendingInitialDeletes == nil || b.PendingInitialDeletes == nil {
		return false
	}
	return *a.PendingInitialDeletes == *b.PendingInitialDeletes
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
	var pendingDel *settings.InitialDeleteGuard
	if c.h.pendingInitDelCount > 0 {
		pendingDel = &settings.InitialDeleteGuard{
			Count: c.h.pendingInitDelCount,
			Side:  c.h.pendingInitDelSide,
		}
	}
	return settings.GlobalStatusEvent{
		Paused:                c.h.paused,
		NeedsLogin:            c.h.needsLogin,
		AwaitingInitialSync:   c.h.awaitingInitialSync,
		PendingInitialDeletes: pendingDel,
		ConflictsTotal:        c.cache.ConflictCounts().Total,
		CatchingUp:            c.h.loopsActive && c.gateClosed && !c.h.blocked() && !c.h.offline,
		FullScanActive:        c.fullScanRunning,
	}
}

// pendingWork counts the distinct files with event-driven work pending (see
// settings.GlobalStatusEvent.PendingWork).
func (c *coState) pendingWork() int {
	c.countRuns.Add(1)
	paths := make(map[string]struct{})
	add := func(p string) { paths[p] = struct{}{} }
	for p := range c.local.dirtyLocal {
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
	msgRequestPoll     struct{}
	msgSetVisible      struct {
		visible bool
		reply   chan ack
	}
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
		if c.presence.taker != nil {
			c.presence.taker <- nil
			c.presence.taker = nil
		}
		c.presence.stopAllTimers()
		c.presence.releaseIdleWaiters()
		releaseWaiters(&c.pollWaiters, "")
		releaseWaiters(&c.cycleWaiters, "")
		return
	}
	// Every loop start is a session start: the startup job, then a drain behind
	// the closed gate. Periodic Full Scan scheduling happens when polls complete.
	c.gateEnabled = true
	c.sys.startupDue = true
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

// minPollSpacing is the shortest gap between two triggered polls, so a burst
// of triggers costs one changes.list call.
const minPollSpacing = 5 * time.Second

// armPollTimer schedules the adaptive periodic poll timer according to the
// current presence tier; while inactive (hidden or user idle) or blocked it is disabled.
func (c *coState) armPollTimer() {
	c.sys.stopTimer()
	c.pollIsTriggered = false
	d := c.pollInterval()
	if d <= 0 {
		return
	}
	c.armPollTimerIn(d, false)
}

// stopPeriodicPollTimer stops the poll timer only when it holds a periodic
// cadence tick, leaving an explicit triggered poll intact.
func (c *coState) stopPeriodicPollTimer() {
	if !c.pollIsTriggered {
		c.sys.stopTimer()
	}
}

// adjustPollTimer re-evaluates the periodic poll deadline against lastPollAt
// when peer tier or local dirty state changes, never delaying a triggered poll.
func (c *coState) adjustPollTimer() {
	if c.pollIsTriggered {
		return
	}
	d := c.pollInterval()
	if d <= 0 {
		c.sys.stopTimer()
		return
	}
	now := c.now()
	desired := now.Add(d)
	if !c.lastPollAt.IsZero() {
		desired = c.lastPollAt.Add(d)
	}
	if !desired.After(now) {
		c.sys.stopTimer()
		if c.sys.running != sysPollCycle {
			c.sys.pollDue = true
			c.dispatchSystem()
		}
		return
	}
	if c.sys.pollTimer != nil && c.pollTimerDue.Equal(desired) {
		return
	}
	c.armPollTimerIn(desired.Sub(now), false)
}

// armPollTimerIn arms the poll timer to fire after d. Unlike the cadence, a
// triggered poll is armed even while inactive/hidden.
func (c *coState) armPollTimerIn(d time.Duration, triggered bool) {
	c.sys.stopTimer()
	if !c.h.loopsActive {
		return
	}
	c.pollIsTriggered = triggered
	c.pollTimerDue = c.now().Add(d)
	c.sys.pollTimer = time.NewTimer(d)
}

// requestPoll asks for a poll as soon as minPollSpacing allows. Requests while
// sync is held are ignored: the hold's own release asks for one.
func (c *coState) requestPoll() {
	if c.h.initialSyncChecking && c.h.loopsActive && !c.h.needsLogin && !c.h.paused && c.sys.running != sysStartup {
		c.sys.startupDue = true
		c.dispatchSystem()
		return
	}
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
		c.armPollTimerIn(wait, true)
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
	case c.sys.pollDue && !c.h.blocked():
		kind, c.sys.pollDue = sysPollCycle, false
		c.pollIsTriggered = false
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
		c.armPollTimer()
	case sysFullScan:
		c.armScanTimer(false)
	case sysStartup:
		if !c.h.blocked() {
			if c.gateClosed {
				c.sys.pollDue = true // pull before push
			}
			c.onPresenceBecameEligible()
		}
	}
	c.emitStatus()
	c.dispatchSystem()
}
