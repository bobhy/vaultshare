package syncengine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

const (
	statusHeartbeatPeriod = time.Minute
	pauseNoticeMessage    = "VaultShare conflict resolution is paused. Use Resume sync in Sync status or the command palette to continue."
	loginNoticeMessage    = "VaultShare Google Drive authorization expired or is missing. Sign in again in Settings."
	// accountChangedNoticeMessage is shown when a login reports a different Google
	// account than the one the sync state belongs to.
	accountChangedNoticeMessage = "VaultShare: signed in with a different Google account, so sync baselines were reset. Files are matched again by content; nothing is deleted."
	// syncRootTrashedNoticeFormat is shown when the Drive sync-root folder (named by
	// the argument) is found in the Drive trash.
	syncRootTrashedNoticeFormat = "VaultShare: the %q folder in Google Drive is in the Drive trash, so its notes are removed from this device too (into this device's trash). " +
		"Restore the folder in Google Drive within 30 days to bring them back; until then, new notes aren't uploaded."
	// syncRootMissingNoticeFormat is shown when the Drive sync-root folder (named by
	// the argument) can't be found and sync pauses.
	syncRootMissingNoticeFormat = "VaultShare paused sync: the %q folder in Google Drive can't be found (deleted permanently, or this account can't see it). " +
		"Run Resume sync to create a new folder and start fresh (nothing is deleted), or choose another sync folder in Settings."
	// accountPendingNoticeMessage is shown when a start can't confirm which Google
	// account a recent login belongs to, so sync stays on hold.
	accountPendingNoticeMessage = "VaultShare can't yet confirm which Google account signed in, so sync is on hold. It retries every minute; check your connection, or sign in again in Settings."
	// syncRootRecreatedNoticeFormat is shown after Resume re-created a missing
	// sync-root folder (named by the argument).
	syncRootRecreatedNoticeFormat = "VaultShare created a new %q folder in Google Drive and started fresh. Files are matched again by content or uploaded again; nothing was deleted."
)

// epochLeaseKey is the lease that serializes Start, Stop and epoch resets. It
// can't collide with a vault path, which never starts with NUL.
const epochLeaseKey = "\x00epoch"

// EngineDeps bundles external ports and clocks required to construct an Engine.
type EngineDeps struct {
	Vault     VaultPort
	Drive     DrivePort
	Auth      AuthPort
	Store     syncstate.Store
	Transport *gdrive.Transport
	Sink      EventSink
	// Now is the engine's clock (nil: time.Now). The engine also waits on real
	// timers (time.NewTimer) measured against it, so it must follow wall time:
	// time.Now, or the fake clock inside a testing/synctest bubble.
	Now         func() time.Time
	WorkerCount int
}

// Engine coordinates bidirectional local/Drive synchronization, three-way merging,
// prioritized background queues, Full Scan reconciliation, and conflict UI RPCs.
//
// Scheduling state belongs to the coordinator goroutine (coordinator.go); the
// Engine's own fields are its ports and, for the goroutine holding the epoch
// lease, the running loops.
type Engine struct {
	vault     VaultPort
	drive     DrivePort
	auth      AuthPort
	store     syncstate.Store
	cache     *syncstate.Cache
	transport *gdrive.Transport
	sink      EventSink
	logs      *logRing
	metrics   *metricsTracker
	now       func() time.Time

	workerCount      int
	fixedWorkerCount int

	co      *coordinator
	coState *coState

	// eventCh feeds the vault-event goroutine, which processes local events in
	// arrival order for the engine's whole life.
	eventCh     chan vaultEventReq
	eventCancel context.CancelFunc

	// drainGateInTests closes the drain gate at Start even without loops, so the
	// multi-device harness exercises it. Set before Start; tests only.
	drainGateInTests bool

	// Loop control, touched only by the goroutine holding the epoch lease.
	runLoops   bool
	stopped    bool
	loopCancel context.CancelFunc
	loopWG     sync.WaitGroup

	// Bounded progressive Drive probe state for Initial Sync UI.
	probeMu       sync.Mutex
	probeGen      uint64
	probeStatus   string
	probeRootName string
	probeRunning  bool
	probeCancel   context.CancelFunc
}

type vaultEventReq struct {
	ctx  context.Context
	ev   settings.VaultEventPayload
	done chan error
}

// NewEngine creates an Engine ready for Start. Its coordinator and vault-event
// goroutines run until Close.
func NewEngine(deps EngineDeps) *Engine {
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	workers := deps.WorkerCount
	fixedWorkers := 0
	if workers > 0 {
		fixedWorkers = workers
	} else {
		workers = settings.MaxConcurrentWorkersLimit
	}
	defCfg := settings.DefaultSettings()
	e := &Engine{
		vault:            deps.Vault,
		drive:            deps.Drive,
		auth:             deps.Auth,
		store:            deps.Store,
		cache:            syncstate.NewCache(deps.Store),
		transport:        deps.Transport,
		sink:             deps.Sink,
		logs:             newLogRing(defCfg.LogMinSeverity, defCfg.LogHorizon, deps.Sink),
		metrics:          &metricsTracker{},
		now:              nowFn,
		workerCount:      workers,
		fixedWorkerCount: fixedWorkers,
		co:               &coordinator{},
		eventCh:          make(chan vaultEventReq, 256),
	}
	e.coState = newCoordinatorState(e)
	e.startCoordinator()
	eventCtx, cancel := context.WithCancel(context.Background())
	e.eventCancel = cancel
	go e.eventRouterLoop(eventCtx)
	return e
}

// Start loads persisted state and OAuth secrets, handles a syncRootFolder change,
// queues the startup local diff and, with runLoops, starts the workers and
// returns. Its Drive work (account check, sync root, first change token) runs
// after it returns, as the startup system job; without runLoops it runs inline.
func (e *Engine) Start(ctx context.Context, cfg settings.PluginSettings, vaultName string, runLoops bool) error {
	cfg = settings.NormalizeSettings(cfg)
	if e.transport != nil {
		e.transport.SetMaxPending(settings.MaxHTTPRequests(cfg))
	}
	e.logs.Configure(cfg.LogMinSeverity, cfg.LogHorizon)

	// The startup catch-up (local diff, then the first drain) is timed for the
	// Sync status view; the coordinator stops the clock when the gate opens. Only
	// a session that will open the gate is timed, and a failed Start isn't.
	if runLoops || e.drainGateInTests {
		e.metrics.StartCatchUp(e.now())
	}
	startOK := false
	defer func() {
		if !startOK {
			e.metrics.CancelCatchUp()
		}
	}()
	if err := e.cache.LoadAll(ctx); err != nil {
		return err
	}
	if err := e.ensureClientID(ctx); err != nil {
		return err
	}

	hasToken, err := e.auth.LoadFromSecrets(ctx)
	if err != nil {
		return err
	}

	resolvedRoot := settings.ResolveSyncRootFolder(vaultName, cfg.SyncRootFolder)
	prevRoot := e.cache.SyncRoot().RootFolderName
	if prevRoot != "" && prevRoot != resolvedRoot {
		e.log(settings.LogInfo, "Sync root folder changed; resetting sync baseline", fmt.Sprintf("%s -> %s", prevRoot, resolvedRoot))
		if err := e.cache.ResetSyncScope(ctx); err != nil {
			return err
		}
	}

	session := e.cache.Session()
	persistedPaused := e.cache.EngineState().Paused
	initChecking := session.State == syncstate.SessionStatePending && !session.ForcePrompt
	initAwaiting := session.State == syncstate.SessionStatePending && session.ForcePrompt
	call(e, func(r chan ack) any {
		return msgSetStartState{
			cfg:        cfg,
			vaultName:  vaultName,
			paused:     persistedPaused,
			needsLogin: !hasToken,
			checking:   initChecking,
			awaiting:   initAwaiting,
			reply:      r,
		}
	})

	if !hasToken || persistedPaused || initAwaiting {
		e.metrics.CancelCatchUp()
	}

	if persistedPaused {
		e.notice(pauseNoticeMessage)
	}

	// A login whose account check never finished keeps sync blocked until a check
	// succeeds (in the startup job, or later on the heartbeat).
	pending := e.cache.DriveAccount().CheckPending
	e.setLoginPending(pending && hasToken)
	if pending && !hasToken {
		_ = e.setAccountCheckPending(ctx, false) // no token left to confirm
	}

	if session.State == syncstate.SessionStateDone {
		if err := e.StartupLocalDiff(ctx); err != nil {
			return err
		}
	}
	if retries := e.cache.RetryPaths(); len(retries) > 0 {
		call(e, func(r chan ack) any { return msgSeedRetries{paths: retries, reply: r} })
	}
	e.emitGlobalStatusIfChanged()

	// Pull before push: nothing runs until the first drain has been applied.
	if (runLoops || e.drainGateInTests) && session.State != syncstate.SessionStatePending {
		call(e, func(r chan ack) any { return msgCloseGate{enable: true, reply: r} })
	} else if runLoops || e.drainGateInTests {
		// Enable the gate without triggering a drain poll while initial sync is pending.
		call(e, func(r chan ack) any { return msgCloseGate{enable: true, reply: r} })
	}
	if !runLoops {
		// Tests drive the engine step by step: do the Drive work now.
		e.startupSync(ctx)
	}

	release, err := e.acquireLease(context.WithoutCancel(ctx), []string{epochLeaseKey})
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	e.runLoops = runLoops
	e.stopped = false
	if runLoops {
		// Start returns now; the startup job does the Drive work on the system
		// worker, followed by a drain and, spacing allowing, a Full Scan.
		e.startLoopsLocked()
	}
	startOK = true
	return nil
}

// startupSync is Start's Drive work: it confirms the Google account (resetting
// the sync scope if it changed), evaluates a pending initial sync session, or
// ensures the sync-root folder and change token for running/done sessions.
func (e *Engine) startupSync(ctx context.Context) {
	if e.NeedsLogin() {
		return
	}
	pending := e.holds().loginPending
	e.setSyncRootVerified(false)
	err := e.withAccountCheck(ctx, func() error {
		return e.syncDriveAccount(ctx, func() error {
			call(e, func(r chan ack) any { return msgClearQueue{reply: r} })
			call(e, func(r chan ack) any { return msgResetLocal{reply: r} })
			return e.cache.ResetSyncScope(ctx)
		})
	})
	if ctx.Err() != nil {
		return // loops stopping: the next session runs the startup job again
	}
	if err != nil {
		e.handleIOError(err, "Drive account check")
		switch {
		case e.NeedsLogin():
			return // the token was rejected; the login Notice says what to do
		case errors.Is(err, errAccountResetFailed):
			e.log(settings.LogError, "Different Google account detected but its sync state couldn't be reset; sign in again", err.Error())
			e.setNeedsLogin(true)
			return
		case pending:
			e.log(settings.LogWarning, "Waiting to confirm which Google account signed in; sync stays on hold until then", err.Error())
			e.notice(accountPendingNoticeMessage)
			return
		}
	} else {
		e.setLoginPending(false)
	}

	session := e.cache.Session()
	if session.State == syncstate.SessionStatePending {
		e.evaluatePendingInitialSync(ctx)
		e.emitGlobalStatusIfChanged()
		return
	}

	if _, err := e.ensureSyncRootID(ctx); err != nil {
		e.handleIOError(err, "EnsureSyncRoot")
		return
	}
	if e.cache.ChangeToken().StartPageToken == "" {
		tok, err := e.drive.GetStartPageToken(ctx)
		if err != nil {
			e.handleIOError(err, "GetStartPageToken")
		} else if tok != "" {
			_ = e.cache.PutChangeToken(ctx, syncstate.ChangeTokenMeta{StartPageToken: tok, UpdatedAtMs: e.now().UnixMilli()})
		}
	}
	if session.State == syncstate.SessionStateRunning && e.loopsActive() {
		e.RequestFullScan()
	}
	e.emitGlobalStatusIfChanged()
}

// accountLeaseKey serializes Google account checks (login, start, heartbeat
// retry), so one can't lift or reset what another is checking.
const accountLeaseKey = "\x00account"

// withAccountCheck runs fn holding the account-check lease. Workers pass their
// loop context, so stopping the loops never waits on a check queued here.
func (e *Engine) withAccountCheck(ctx context.Context, fn func() error) error {
	release, err := e.acquireLease(ctx, []string{accountLeaseKey})
	if err != nil {
		return err
	}
	defer release()
	return fn()
}

// Stop cancels all background loops and waits for the workers to exit. The
// coordinator keeps running; Close ends it.
func (e *Engine) Stop() {
	release, err := e.acquireLease(context.Background(), []string{epochLeaseKey})
	if err != nil {
		return // coordinator already closed
	}
	defer release()
	e.stopped = true
	e.stopLoopsLocked()
}

// startLoopsLocked starts the file workers and the system worker. Each start is
// a session start: the startup job, then a drain behind the closed gate. The
// caller holds the epoch lease.
func (e *Engine) startLoopsLocked() {
	if e.loopCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.loopCancel = cancel
	call(e, func(r chan ack) any { return msgSetLoops{active: true, reply: r} })
	for range e.workerCount {
		e.loopWG.Go(func() { e.fileWorker(ctx) })
	}
	e.loopWG.Go(func() { e.systemWorker(ctx) })
	e.loopWG.Go(func() { e.presenceWorker(ctx) })
}

// stopLoopsLocked stops the workers: the coordinator first stops handing out
// work, then the workers are cancelled and awaited. The caller holds the epoch
// lease.
func (e *Engine) stopLoopsLocked() {
	e.cancelDriveProbe()
	cancel := e.loopCancel
	e.loopCancel = nil
	if cancel == nil {
		return
	}
	call(e, func(r chan ack) any { return msgSetLoops{active: false, reply: r} })
	cancel()
	e.loopWG.Wait()
}

// resetEpoch stops the workers, clears queues, timers and transient state, runs
// fn with no worker writing to the DB, and restarts the workers (a new session)
// when loops are on.
func (e *Engine) resetEpoch(fn func() error) error {
	release, err := e.acquireLease(context.Background(), []string{epochLeaseKey})
	if err != nil {
		return err
	}
	defer release()

	e.stopLoopsLocked()
	call(e, func(r chan ack) any { return msgClearQueue{reply: r} })
	call(e, func(r chan ack) any { return msgResetLocal{reply: r} })

	err = fn()
	if err == nil && e.runLoops && !e.stopped && !e.holds().blocked() {
		e.metrics.StartCatchUp(e.now()) // the restart is a session start
	} else {
		e.metrics.CancelCatchUp()
	}
	if e.runLoops && !e.stopped {
		e.startLoopsLocked()
	}
	return err
}

// fileWorker runs dispatched sync tasks until its loop is cancelled.
func (e *Engine) fileWorker(ctx context.Context) {
	for {
		reply := make(chan *SyncTask, 1)
		if !e.send(msgTakeJob{block: true, reply: reply}) {
			return
		}
		var task *SyncTask
		select {
		case task = <-reply:
		case <-ctx.Done():
			// A task may have been handed over just before the cancel; give it back.
			select {
			case task = <-reply:
				e.returnJob(task)
			default:
			}
			return
		case <-e.co.done:
			return
		}
		if task == nil {
			return // loops stopped
		}
		err := e.executeTask(ctx, task)
		e.finishJob(ctx, task, err)
		if err != nil {
			// A trashed sync folder holds uploads by design; its Notice says so once.
			if !errors.Is(err, context.Canceled) && !errors.Is(err, errSyncRootTrashed) {
				e.log(settings.LogError, "Sync task failed: "+task.Path, err.Error())
			}
		} else if task.Priority != PriorityBulk && !task.EnqueuedAt.IsZero() {
			e.metrics.RecordHighPriLatency(e.now().Sub(task.EnqueuedAt))
		}
	}
}

// systemWorker runs poll cycles, Full Scans and account-check retries, one at a
// time, as the coordinator schedules them.
func (e *Engine) systemWorker(ctx context.Context) {
	for {
		reply := make(chan systemJobKind, 1)
		if !e.send(msgTakeSystemJob{reply: reply}) {
			return
		}
		var kind systemJobKind
		select {
		case kind = <-reply:
		case <-ctx.Done():
			select {
			case kind = <-reply:
				call(e, func(r chan ack) any { return msgSystemJobDone{kind: kind, reply: r} })
			default:
			}
			return
		case <-e.co.done:
			return
		}
		ok := true
		switch kind {
		case sysPollCycle:
			ok = e.runPollCycle(ctx)
		case sysFullScan:
			if e.IsPaused() || e.NeedsLogin() || e.runFullScan(ctx) != nil {
				ok = false
			}
		case sysAccountCheck:
			e.retryAccountCheck(ctx)
		case sysStartup:
			e.startupSync(ctx)
		default:
			return // loops stopped
		}
		call(e, func(r chan ack) any { return msgSystemJobDone{kind: kind, ok: ok, reply: r} })
	}
}

// runPollCycle is one poll, reporting whether it reached Drive; the
// coordinator decides afterwards whether a periodic Full Scan is due.
func (e *Engine) runPollCycle(ctx context.Context) bool {
	if e.syncBlocked() {
		return false
	}
	if err := e.pollDriveChangesOnce(ctx); err != nil {
		return false
	}
	e.setOffline(false)
	return true
}

func (e *Engine) executeTask(ctx context.Context, task *SyncTask) error {
	ctx = withHeldPaths(ctx, task.lockPaths())
	switch task.Kind {
	case TaskLocalRename:
		return e.handleLocalFileRename(ctx, task.OldPath, task.Path, task.EditPending)
	case TaskLocalFolderRename:
		return e.handleLocalFolderRename(ctx, task.OldPath, task.Path)
	case TaskTrashEmptyFolder:
		e.trashDriveFolderIfEmpty(ctx, task.Path)
		return nil
	default:
		if task.EarlyLock {
			if limit := time.Duration(e.getSettings().OpenLockTimeoutSec) * time.Second; limit > 0 {
				return e.resolveUnderEarlyLock(ctx, task.Path, e.now().Add(limit))
			}
		}
		return e.resolvePath(ctx, task.Path)
	}
}

// tryTakeJob takes the next runnable task without waiting, or nil (tests, and
// anything else that runs tasks without workers).
func (e *Engine) tryTakeJob() *SyncTask {
	return call(e, func(r chan *SyncTask) any { return msgTakeJob{reply: r} })
}

// finishJob reports a finished task to the coordinator, persists retry paths if
// they changed (before advancing the change token), commits any batch token, and
// finalizes initial sync once all initial-scan tasks drain.
func (e *Engine) finishJob(ctx context.Context, task *SyncTask, taskErr error) {
	res := call(e, func(r chan jobDoneResult) any { return msgJobDone{task: task, err: taskErr, reply: r} })
	if res.retryChanged {
		_ = e.cache.PutRetryPaths(ctx, res.retryPaths)
	}
	if res.commitToken != "" {
		if err := e.cache.PutChangeToken(ctx, syncstate.ChangeTokenMeta{
			StartPageToken: res.commitToken,
			UpdatedAtMs:    e.now().UnixMilli(),
		}); err != nil && !errors.Is(err, context.Canceled) {
			e.log(settings.LogWarning, "Failed to commit Drive change token", err.Error())
		}
	}
	if res.completeInitialSession {
		_ = e.completeInitialSession(ctx)
	}
}

// returnJob gives back a task a stopping worker received but never ran: its
// paths and lease are released and it is queued again.
func (e *Engine) returnJob(task *SyncTask) {
	if task == nil {
		return
	}
	call(e, func(r chan jobDoneResult) any { return msgJobDone{task: task, err: errJobReturned, reply: r} })
	if task.Kind == TaskSync {
		e.enqueue(task.Path, task.Priority, task.Source, 0)
	} else {
		e.enqueueAction(*task)
	}
}

// errJobReturned marks a task that was handed back unrun; it aborts the task's
// change batch so the token isn't committed past it (see settleBatch).
var errJobReturned = errors.New("syncengine: task returned unrun")

// Queue and lease wrappers.

func (e *Engine) enqueue(path string, pri Priority, source string, batchID uint64) {
	at := e.now()
	call(e, func(r chan ack) any {
		return msgEnqueue{path: path, pri: pri, source: source, at: at, batchID: batchID, reply: r}
	})
}

// enqueueRemote queues path for a Drive change found outside the feed (Full
// Scan), recording it in pendingRemote.
func (e *Engine) enqueueRemote(path string, pri Priority, source string) {
	at := e.now()
	call(e, func(r chan ack) any {
		return msgEnqueue{path: path, pri: pri, source: source, at: at, remote: true, reply: r}
	})
}

// isPendingRemote reports whether path has a Drive change seen but not resolved.
func (e *Engine) isPendingRemote(path string) bool {
	return call(e, func(r chan bool) any { return msgIsPendingRemote{path: path, reply: r} })
}

func (e *Engine) enqueueAction(task SyncTask) {
	call(e, func(r chan ack) any { return msgEnqueueAction{task: task, reply: r} })
}

func (e *Engine) isPathBusy(path string) bool {
	return call(e, func(r chan bool) any { return msgPathBusy{path: path, reply: r} })
}

// isPathBusyUnder reports whether any queued, in-flight, or leased work touches a
// path inside the vault folder dir.
func (e *Engine) isPathBusyUnder(dir string) bool {
	return call(e, func(r chan bool) any { return msgPathBusyUnder{dir: dir, reply: r} })
}

// deferFolderTrash remembers relDir for another empty-folder check once the work
// inside it finishes.
func (e *Engine) deferFolderTrash(relDir string) {
	call(e, func(r chan ack) any { return msgDeferFolderTrash{dir: relDir, reply: r} })
}

// heldPathsKey marks, in a task's context, the paths its lease already covers.
type heldPathsKey struct{}

func withHeldPaths(ctx context.Context, paths []string) context.Context {
	held := make(map[string]bool, len(paths))
	for _, p := range heldPaths(ctx) {
		held[p] = true
	}
	for _, p := range paths {
		held[p] = true
	}
	return context.WithValue(ctx, heldPathsKey{}, held)
}

func heldPaths(ctx context.Context) []string {
	held, _ := ctx.Value(heldPathsKey{}).(map[string]bool)
	out := make([]string, 0, len(held))
	for p := range held {
		out = append(out, p)
	}
	return out
}

// acquireLease waits for the lease on paths. Release it with the returned func.
func (e *Engine) acquireLease(ctx context.Context, paths []string) (func(), error) {
	t := call(e, func(r chan leaseTicket) any { return msgAcquireLease{paths: paths, reply: r} })
	if t.id == 0 {
		return nil, errEngineClosed
	}
	release := func() { call(e, func(r chan ack) any { return msgReleaseLease{id: t.id, reply: r} }) }
	if t.granted {
		return release, nil
	}
	select {
	case <-t.wait:
		return release, nil
	case <-ctx.Done():
		release() // withdraws the request, or releases a grant that raced the cancel
		return nil, ctx.Err()
	case <-e.co.done:
		return nil, errEngineClosed
	}
}

var errEngineClosed = errors.New("syncengine: engine closed")

func (e *Engine) withPathLock(ctx context.Context, path string, fn func() error) error {
	return e.withPathLocks(ctx, []string{path}, fn)
}

// withPathLocks runs fn holding the lease on paths. Paths the calling task's
// lease already covers are not acquired again.
func (e *Engine) withPathLocks(ctx context.Context, paths []string, fn func() error) error {
	held, _ := ctx.Value(heldPathsKey{}).(map[string]bool)
	var need []string
	for _, p := range paths {
		if p != "" && !held[p] && !slices.Contains(need, p) {
			need = append(need, p)
		}
	}
	if len(need) == 0 {
		return fn()
	}
	sort.Strings(need)
	release, err := e.acquireLease(ctx, need)
	if err != nil {
		return err
	}
	defer release()
	return fn()
}
