package syncengine

import (
	"fmt"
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

	queue *workQueue
	lease leaseTable
	// fileTakers are idle file workers waiting for a job.
	fileTakers []chan *SyncTask
	// drainWaiters are FlushHighPriority calls waiting for the High lane to drain.
	drainWaiters []chan bool

	batch       *changeBatch
	nextBatchID uint64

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
		local:   newLocalState(),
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
		var pollC <-chan time.Time
		if c.sys.pollTimer != nil {
			pollC = c.sys.pollTimer.C
		}
		select {
		case <-c.co.quit:
			c.sys.stopTimer()
			c.local.stopAllTimers()
			return
		case m := <-c.co.inbox:
			c.handle(m)
		case <-pollC:
			c.sys.pollTimer = nil
			c.sys.pollDue = true
			c.dispatchSystem()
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
		c.h.paused = m.v
		c.publish()
		c.afterHoldsChanged()
		m.reply <- ack{}
	case msgSetNeedsLogin:
		c.setNeedsLogin(m.v)
		m.reply <- ack{}
	case msgSetOffline:
		c.h.offline = m.v
		c.publish()
		m.reply <- ack{}
	case msgSetLoginPending:
		c.h.loginPending = m.v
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
		c.setLoops(m.active, m.initialScan)
		m.reply <- ack{}
	case msgWakePoll:
		c.sys.pollDue = true
		c.dispatchSystem()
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
		c.systemJobDone(m.kind)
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
	msgNotice     struct {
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

// afterHoldsChanged lets queued work and waiting system jobs run once a hold lifts.
func (c *coState) afterHoldsChanged() {
	c.dispatch()
	c.dispatchSystem()
	c.emitStatus()
}

func (c *coState) setNeedsLogin(v bool) {
	was := c.h.needsLogin
	c.h.needsLogin = v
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
		return
	}
	c.log(settings.LogWarning, "Drive sync root folder is in the Drive trash; mirroring its trash and holding uploads", name)
	c.notice(fmt.Sprintf(syncRootTrashedNoticeFormat, name))
}

// emitStatus pushes the global status to TypeScript when it changed.
func (c *coState) emitStatus() {
	if c.sink == nil {
		return
	}
	ev := settings.GlobalStatusEvent{
		Paused:         c.h.paused,
		NeedsLogin:     c.h.needsLogin,
		ConflictsTotal: c.cache.ConflictCounts().Total,
	}
	if c.hasEmitted && c.lastEmitted == ev {
		return
	}
	c.lastEmitted, c.hasEmitted = ev, true
	c.sink.EmitGlobalStatus(ev)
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
)

// systemSchedule is the coordinator's bookkeeping for system jobs.
type systemSchedule struct {
	pollDue, scanDue, accountCheckDue bool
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
	msgSetLoops struct {
		active, initialScan bool
		reply               chan ack
	}
	msgWakePoll        struct{}
	msgRequestFullScan struct{}
	msgTakeSystemJob   struct{ reply chan systemJobKind }
	msgSystemJobDone   struct {
		kind  systemJobKind
		reply chan ack
	}
)

// setLoops records that workers started or stopped. Starting arms the poll timer
// and, if asked, an initial Full Scan; stopping drops any waiting system worker.
func (c *coState) setLoops(active, initialScan bool) {
	c.h.loopsActive = active
	c.publish()
	if c.sys.taker != nil {
		c.sys.taker <- sysNone
		c.sys.taker = nil
	}
	// running is left as it is: only the matching msgSystemJobDone clears it, so a
	// job still finishing from before can't overlap one dispatched after a restart.
	c.sys.stopTimer()
	if !active {
		for _, t := range c.fileTakers {
			t <- nil
		}
		c.fileTakers = nil
		return
	}
	c.sys.scanDue = initialScan && !c.h.paused && !c.h.needsLogin
	c.armPollTimer()
}

// armPollTimer schedules the next poll at the active or idle cadence.
func (c *coState) armPollTimer() {
	c.sys.stopTimer()
	if !c.h.loopsActive {
		return
	}
	interval := time.Duration(c.h.cfg.DrivePollActiveMs) * time.Millisecond
	if c.h.offline || c.h.blocked() {
		interval = time.Duration(c.h.cfg.DrivePollIdleMs) * time.Millisecond
	}
	c.sys.pollTimer = time.NewTimer(interval)
}

// dispatchSystem hands the idle system worker its next job: a requested Full
// Scan first, then a due poll, then an account check.
func (c *coState) dispatchSystem() {
	if c.sys.taker == nil || c.sys.running != sysNone {
		return
	}
	var kind systemJobKind
	switch {
	case c.sys.scanDue && !c.h.paused && !c.h.needsLogin:
		kind, c.sys.scanDue = sysFullScan, false
	case c.sys.pollDue:
		kind, c.sys.pollDue = sysPollCycle, false
	case c.sys.accountCheckDue:
		kind, c.sys.accountCheckDue = sysAccountCheck, false
	default:
		return
	}
	c.sys.running = kind
	c.sys.taker <- kind
	c.sys.taker = nil
}

func (c *coState) systemJobDone(kind systemJobKind) {
	if c.sys.running == kind {
		c.sys.running = sysNone
	}
	if kind == sysPollCycle {
		c.armPollTimer()
	}
	c.emitStatus()
	c.dispatchSystem()
}
