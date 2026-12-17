package syncengine

import (
	"context"
	"strings"
	"time"

	"vaultshare/go/settings"
)

// Coordinator state and messages for local-event bookkeeping: echo suppression,
// in-session delete marks, debounce timers, rename correlation (pending deletes
// and creates) and deferred folder-trash checks. The Engine wrappers at the end
// are what workers and the vault-event goroutine call.

type echoEntry struct {
	expiresAt time.Time
	md5Hex    string
	mtimeMs   int64
}

type debounceEntry struct {
	timer     *time.Timer
	gen       uint64
	firstSeen time.Time
	source    string
}

type dirtyLocalEntry struct {
	firstDirtyAt time.Time
	lastDirtyAt  time.Time
	source       string
}

type pendingDeleteEntry struct {
	path      string
	size      int64
	md5Hex    string
	sha256Hex string
	gen       uint64
	timer     *time.Timer
}

type pendingCreateEntry struct {
	path      string
	size      int64
	createdAt time.Time
}

type changeBatch struct {
	id            uint64
	newStartToken string
	// pending counts, per path, the batch's tasks still to finish.
	pending map[string]int
	aborted bool
	// drained is set when the drain that feeds this batch has read its last page.
	drained bool
}

// localState is the coordinator-owned local bookkeeping.
type localState struct {
	inFlightLocalWrites map[string]int
	recentLocalWrites   map[string]echoEntry
	recentDriveWrites   map[string]echoEntry
	// recentLocalTrashes maps paths the engine itself trashed locally to the expiry
	// of their echo suppression, so the resulting delete event isn't taken for a
	// user deletion.
	recentLocalTrashes map[string]time.Time
	// inSessionDeletes maps paths the user deleted in Obsidian this session to when
	// it happened; an entry lasts until resolvePath processes the path.
	inSessionDeletes map[string]time.Time
	warnedNativeDocs map[string]bool
	// deferredFolderTrash holds vault folders whose empty-Drive-folder check found
	// work still running inside them; it is re-queued once that work is done.
	deferredFolderTrash map[string]bool

	debounces      map[string]*debounceEntry
	dirtyLocal     map[string]dirtyLocalEntry
	idleFlushTimer *time.Timer
	idleFlushGen   uint64
	postStartLocal map[string]bool
	pendingDeletes map[string]*pendingDeleteEntry
	pendingCreates map[string]*pendingCreateEntry
	timerGen       uint64
}

func newLocalState() localState {
	return localState{
		inFlightLocalWrites: make(map[string]int),
		recentLocalWrites:   make(map[string]echoEntry),
		recentDriveWrites:   make(map[string]echoEntry),
		recentLocalTrashes:  make(map[string]time.Time),
		inSessionDeletes:    make(map[string]time.Time),
		warnedNativeDocs:    make(map[string]bool),
		deferredFolderTrash: make(map[string]bool),
		debounces:           make(map[string]*debounceEntry),
		dirtyLocal:          make(map[string]dirtyLocalEntry),
		postStartLocal:      make(map[string]bool),
		pendingDeletes:      make(map[string]*pendingDeleteEntry),
		pendingCreates:      make(map[string]*pendingCreateEntry),
	}
}

// stopAllTimers stops every debounce, idle-flush, and delete-correlation timer
// and forgets their entries.
func (l *localState) stopAllTimers() {
	if l.idleFlushTimer != nil {
		l.idleFlushTimer.Stop()
		l.idleFlushTimer = nil
		l.idleFlushGen++
	}
	clear(l.dirtyLocal)
	for k, ent := range l.debounces {
		ent.timer.Stop()
		delete(l.debounces, k)
	}
	for k, del := range l.pendingDeletes {
		del.timer.Stop()
		delete(l.pendingDeletes, k)
	}
	clear(l.pendingCreates)
}

// Messages for local-event bookkeeping. Requests carry a reply channel; the two
// timer messages are one-way.
type (
	msgLocalWriteBegin struct {
		path  string
		reply chan ack
	}
	msgLocalWriteEnd struct {
		path    string
		ok      bool
		md5     string
		mtimeMs int64
		reply   chan ack
	}
	msgConsumeLocalEcho struct {
		path    string
		mtimeMs int64
		reply   chan bool
	}
	// msgLocalTrashEcho records (set) or forgets an engine-made local trash.
	msgLocalTrashEcho struct {
		path  string
		set   bool
		reply chan ack
	}
	msgConsumeLocalTrashEcho struct {
		path  string
		reply chan bool
	}
	msgRecordDriveEcho struct {
		fileID, md5 string
		reply       chan ack
	}
	msgConsumeDriveEcho struct {
		fileID, md5 string
		reply       chan bool
	}
	msgMarkDelete struct {
		path  string
		reply chan ack
	}
	msgClearDeleteMarkBefore struct {
		path  string
		t     time.Time
		reply chan ack
	}
	msgHasDeleteMark struct {
		path  string
		reply chan bool
	}
	msgConsumeDeleteMark struct {
		path  string
		reply chan bool
	}
	msgNativeDocSeen struct {
		fileID, name string
		reply        chan ack
	}
	msgScheduleDebounce struct {
		path, source string
		reply        chan ack
	}
	msgCancelDebounce struct {
		path  string
		reply chan ack
	}
	msgDebounceFired struct {
		path string
		gen  uint64
	}
	msgIdleFlushFired      struct{ gen uint64 }
	msgFlushLocal          struct{ reply chan int }
	msgFlushPendingDeletes struct{ reply chan int }
	msgMarkPostStartLocal  struct {
		path  string
		reply chan ack
	}
	msgIsPostStartLocal struct {
		path  string
		reply chan bool
	}
	msgClearPostStartLocal struct{ reply chan ack }
	msgRecordPendingCreate struct {
		path  string
		size  int64
		reply chan ack
	}
	msgHoldPendingDelete struct {
		entry pendingDeleteEntry
		reply chan ack
	}
	msgPendingDeleteExpired struct {
		path string
		gen  uint64
	}
	msgPendingDeleteCandidates struct {
		size  int64
		reply chan []pendingDeleteEntry
	}
	// msgClaimPendingDelete matches newPath's content against the candidates; on a
	// match it turns delete + create into one rename and replies true.
	msgClaimPendingDelete struct {
		newPath, sha, md5 string
		candidates        []pendingDeleteEntry
		reply             chan bool
	}
	msgPendingCreateCandidates struct {
		size  int64
		reply chan []pendingCreateEntry
	}
	// msgClaimPendingCreate turns a held create at candPath plus the delete of
	// oldPath into one rename, if the create is still held.
	msgClaimPendingCreate struct {
		oldPath, candPath string
		reply             chan bool
	}
	// msgRenameStarting cancels both paths' debounces and oldPath's delete mark.
	// It replies whether oldPath had local work pending (a hold-down or a queued
	// task): an edit the rename overtook, which the new path then needs.
	msgRenameStarting struct {
		oldPath, newPath string
		reply            chan bool
	}
	// msgResetLocal clears the transient local bookkeeping (epoch reset).
	msgResetLocal struct{ reply chan ack }
)

func (c *coState) handleLocal(m any) bool {
	l := &c.local
	switch m := m.(type) {
	case msgLocalWriteBegin:
		l.inFlightLocalWrites[m.path]++
		m.reply <- ack{}
	case msgLocalWriteEnd:
		if cur := l.inFlightLocalWrites[m.path] - 1; cur <= 0 {
			delete(l.inFlightLocalWrites, m.path)
		} else {
			l.inFlightLocalWrites[m.path] = cur
		}
		if m.ok {
			l.recentLocalWrites[m.path] = echoEntry{expiresAt: c.now().Add(echoTTL), md5Hex: m.md5, mtimeMs: m.mtimeMs}
		}
		m.reply <- ack{}
	case msgConsumeLocalEcho:
		m.reply <- c.consumeLocalEcho(m.path, m.mtimeMs)
	case msgLocalTrashEcho:
		if m.set {
			l.recentLocalTrashes[m.path] = c.now().Add(echoTTL)
		} else {
			delete(l.recentLocalTrashes, m.path)
		}
		m.reply <- ack{}
	case msgConsumeLocalTrashEcho:
		exp, ok := l.recentLocalTrashes[m.path]
		delete(l.recentLocalTrashes, m.path)
		m.reply <- ok && !c.now().After(exp)
	case msgRecordDriveEcho:
		l.recentDriveWrites[m.fileID] = echoEntry{expiresAt: c.now().Add(echoTTL), md5Hex: m.md5}
		m.reply <- ack{}
	case msgConsumeDriveEcho:
		m.reply <- c.consumeDriveEcho(m.fileID, m.md5)
	case msgMarkDelete:
		l.inSessionDeletes[m.path] = c.now()
		m.reply <- ack{}
	case msgClearDeleteMarkBefore:
		if at, ok := l.inSessionDeletes[m.path]; ok && at.Before(m.t) {
			delete(l.inSessionDeletes, m.path)
		}
		m.reply <- ack{}
	case msgHasDeleteMark:
		_, ok := l.inSessionDeletes[m.path]
		m.reply <- ok
	case msgConsumeDeleteMark:
		_, ok := l.inSessionDeletes[m.path]
		delete(l.inSessionDeletes, m.path)
		m.reply <- ok
	case msgNativeDocSeen:
		if !l.warnedNativeDocs[m.fileID] {
			l.warnedNativeDocs[m.fileID] = true
			c.log(settings.LogWarning, "Skipped unsupported Google Docs native item", m.name)
		}
		m.reply <- ack{}
	case msgScheduleDebounce:
		c.scheduleDebounce(m.path, m.source)
		m.reply <- ack{}
	case msgCancelDebounce:
		c.cancelDebounce(m.path)
		m.reply <- ack{}
	case msgDebounceFired:
		if ent, ok := l.debounces[m.path]; ok && ent.gen == m.gen {
			delete(l.debounces, m.path)
			c.queue.Enqueue(m.path, PriorityHigh, ent.source, c.now(), 0)
			c.dispatch()
		}
	case msgIdleFlushFired:
		if m.gen == l.idleFlushGen && len(l.dirtyLocal) > 0 {
			l.idleFlushTimer = nil
			c.flushLocalChanges()
		}
	case msgFlushLocal:
		m.reply <- c.flushLocalChanges()
	case msgFlushPendingDeletes:
		n := 0
		for p, del := range l.pendingDeletes {
			del.timer.Stop()
			delete(l.pendingDeletes, p)
			c.queue.Enqueue(p, PriorityHigh, "flush-delete", c.now(), 0)
			n++
		}
		c.dispatch()
		m.reply <- n
	case msgRecordPendingCreate:
		now := c.now()
		l.pendingCreates[m.path] = &pendingCreateEntry{path: m.path, size: m.size, createdAt: now}
		cutoff := now.Add(-10 * time.Second)
		for k, v := range l.pendingCreates {
			if v.createdAt.Before(cutoff) {
				delete(l.pendingCreates, k)
			}
		}
		m.reply <- ack{}
	case msgHoldPendingDelete:
		c.holdPendingDelete(m.entry)
		m.reply <- ack{}
	case msgPendingDeleteExpired:
		if cur, ok := l.pendingDeletes[m.path]; ok && cur.gen == m.gen {
			delete(l.pendingDeletes, m.path)
			c.queue.Enqueue(m.path, PriorityHigh, "delete", c.now(), 0)
			c.dispatch()
		}
	case msgPendingDeleteCandidates:
		var out []pendingDeleteEntry
		for _, d := range l.pendingDeletes {
			if d.size == m.size || m.size == 0 {
				out = append(out, *d)
			}
		}
		m.reply <- out
	case msgClaimPendingDelete:
		m.reply <- c.claimPendingDelete(m)
	case msgPendingCreateCandidates:
		var out []pendingCreateEntry
		for _, p := range l.pendingCreates {
			if p.size == m.size || p.size == 0 {
				out = append(out, *p)
			}
		}
		m.reply <- out
	case msgClaimPendingCreate:
		if _, ok := l.pendingCreates[m.candPath]; !ok {
			m.reply <- false
			break
		}
		delete(l.pendingCreates, m.candPath)
		c.cancelDebounce(m.candPath)
		delete(l.inSessionDeletes, m.oldPath)
		c.enqueueRename(m.oldPath, m.candPath, "correlated-rename")
		m.reply <- true
	case msgRenameStarting:
		_, held := l.debounces[m.oldPath]
		_, dirty := l.dirtyLocal[m.oldPath]
		_, queued := c.queue.queued[m.oldPath]
		c.cancelDebounce(m.oldPath)
		c.cancelDebounce(m.newPath)
		delete(l.inSessionDeletes, m.oldPath)
		m.reply <- held || dirty || queued
	case msgMarkPostStartLocal:
		l.postStartLocal[m.path] = true
		m.reply <- ack{}
	case msgIsPostStartLocal:
		m.reply <- l.postStartLocal[m.path]
	case msgClearPostStartLocal:
		clear(l.postStartLocal)
		m.reply <- ack{}
	case msgResetLocal:
		l.stopAllTimers()
		deferred := l.deferredFolderTrash
		*l = newLocalState()
		l.deferredFolderTrash = deferred
		m.reply <- ack{}
	default:
		return false
	}
	return true
}

func (c *coState) consumeLocalEcho(path string, mtimeMs int64) bool {
	l := &c.local
	if l.inFlightLocalWrites[path] > 0 {
		return true
	}
	ent, ok := l.recentLocalWrites[path]
	if !ok {
		return false
	}
	if c.now().After(ent.expiresAt) {
		delete(l.recentLocalWrites, path)
		return false
	}
	if ent.mtimeMs == 0 || mtimeMs == 0 || ent.mtimeMs == mtimeMs {
		delete(l.recentLocalWrites, path)
		return true
	}
	return false
}

func (c *coState) consumeDriveEcho(fileID, md5Hex string) bool {
	l := &c.local
	ent, ok := l.recentDriveWrites[fileID]
	if !ok {
		return false
	}
	if c.now().After(ent.expiresAt) {
		delete(l.recentDriveWrites, fileID)
		return false
	}
	if ent.md5Hex == "" || md5Hex == "" || strings.EqualFold(ent.md5Hex, md5Hex) {
		delete(l.recentDriveWrites, fileID)
		return true
	}
	return false
}

const multiModeMinMaxWait = 5 * time.Minute

// scheduleDebounce records path in dirtyLocal with a trailing idle-flush timer
// (IdleSyncDelaySec) in Single active client mode, or starts/resets a per-path
// hold-down debounce timer (LocalEditLatencySec) with an internal continuous-typing
// cap in Multiple active clients mode.
func (c *coState) scheduleDebounce(path, source string) {
	l := &c.local
	now := c.now()

	if c.h.cfg.CollaborationMode != settings.CollaborationMulti {
		if ent, ok := l.debounces[path]; ok {
			ent.timer.Stop()
			delete(l.debounces, path)
		}
		d := l.dirtyLocal[path]
		if d.firstDirtyAt.IsZero() {
			d.firstDirtyAt = now
		}
		d.lastDirtyAt = now
		d.source = source
		l.dirtyLocal[path] = d
		idleDelay := time.Duration(c.h.cfg.IdleSyncDelaySec) * time.Second
		c.armIdleFlushTimer(idleDelay)
		return
	}

	delete(l.dirtyLocal, path)
	debounce := time.Duration(c.h.cfg.LocalEditLatencySec) * time.Second
	multiMaxWait := max(multiModeMinMaxWait, 2*debounce)
	wait := debounce
	ent, exists := l.debounces[path]
	if exists {
		ent.timer.Stop()
		wait = min(debounce, max(0, multiMaxWait-now.Sub(ent.firstSeen)))
	} else {
		ent = &debounceEntry{firstSeen: now}
		l.debounces[path] = ent
	}
	l.timerGen++
	ent.gen, ent.source = l.timerGen, source
	co, gen := c.co, ent.gen
	ent.timer = time.AfterFunc(wait, func() { sendTo(co, msgDebounceFired{path: path, gen: gen}) })
}

func (c *coState) rearmIdleFlushForDirty() {
	if len(c.local.dirtyLocal) == 0 {
		return
	}
	var latest time.Time
	for _, ent := range c.local.dirtyLocal {
		if ent.lastDirtyAt.After(latest) {
			latest = ent.lastDirtyAt
		}
	}
	idleDelay := time.Duration(c.h.cfg.IdleSyncDelaySec) * time.Second
	elapsed := c.now().Sub(latest)
	if elapsed >= idleDelay {
		c.flushLocalChanges()
		return
	}
	c.armIdleFlushTimer(idleDelay - elapsed)
}

func (c *coState) armIdleFlushTimer(d time.Duration) {
	l := &c.local
	if l.idleFlushTimer != nil {
		l.idleFlushTimer.Stop()
		l.idleFlushTimer = nil
	}
	if len(l.dirtyLocal) == 0 {
		return
	}
	if d < 0 {
		d = 0
	}
	l.idleFlushGen++
	gen := l.idleFlushGen
	co := c.co
	l.idleFlushTimer = time.AfterFunc(d, func() { sendTo(co, msgIdleFlushFired{gen: gen}) })
}

func (c *coState) flushLocalChanges() int {
	l := &c.local
	n := 0
	if l.idleFlushTimer != nil {
		l.idleFlushTimer.Stop()
		l.idleFlushTimer = nil
		l.idleFlushGen++
	}
	for p, ent := range l.dirtyLocal {
		delete(l.dirtyLocal, p)
		c.queue.Enqueue(p, PriorityHigh, ent.source, c.now(), 0)
		n++
	}
	for p, ent := range l.debounces {
		ent.timer.Stop()
		delete(l.debounces, p)
		c.queue.Enqueue(p, PriorityHigh, "flush", c.now(), 0)
		n++
	}
	c.dispatch()
	return n
}

func (c *coState) cancelDebounce(path string) {
	if ent, ok := c.local.debounces[path]; ok {
		ent.timer.Stop()
		delete(c.local.debounces, path)
	}
	if _, ok := c.local.dirtyLocal[path]; ok {
		delete(c.local.dirtyLocal, path)
		if len(c.local.dirtyLocal) == 0 && c.local.idleFlushTimer != nil {
			c.local.idleFlushTimer.Stop()
			c.local.idleFlushTimer = nil
			c.local.idleFlushGen++
		}
	}
}

// holdPendingDelete holds a user delete for renameCorrelateDelay, so a matching
// create can turn the pair into a rename; the delete is queued when it expires.
func (c *coState) holdPendingDelete(entry pendingDeleteEntry) {
	l := &c.local
	if old, ok := l.pendingDeletes[entry.path]; ok {
		old.timer.Stop()
	}
	l.timerGen++
	ent := entry
	ent.gen = l.timerGen
	co, path, gen := c.co, ent.path, ent.gen
	ent.timer = time.AfterFunc(renameCorrelateDelay, func() { sendTo(co, msgPendingDeleteExpired{path: path, gen: gen}) })
	l.pendingDeletes[ent.path] = &ent
}

func (c *coState) claimPendingDelete(m msgClaimPendingDelete) bool {
	l := &c.local
	for _, cand := range m.candidates {
		cur, ok := l.pendingDeletes[cand.path]
		if !ok || cur.gen != cand.gen || !hashesMatch(cur.sha256Hex, cur.md5Hex, m.sha, m.md5) {
			continue
		}
		delete(l.pendingDeletes, cand.path)
		cur.timer.Stop()
		c.cancelDebounce(m.newPath)
		delete(l.inSessionDeletes, cand.path)
		c.enqueueRename(cand.path, m.newPath, "correlated-rename")
		return true
	}
	return false
}

func (c *coState) enqueueRename(oldPath, newPath, source string) {
	c.queue.EnqueueAction(SyncTask{Kind: TaskLocalRename, OldPath: oldPath, Path: newPath, Source: source, EnqueuedAt: c.now()})
	c.dispatch()
}

// Engine wrappers. They are called from workers, RPCs and the vault-event
// goroutine, never from the coordinator.

// renameStarting cancels both paths' hold-downs and oldPath's delete mark for a
// rename, and reports whether oldPath had local work pending (msgRenameStarting).
func (e *Engine) renameStarting(oldPath, newPath string) bool {
	return call(e, func(r chan bool) any { return msgRenameStarting{oldPath: oldPath, newPath: newPath, reply: r} })
}

// beginLocalWrite registers an active Vault write/rename BEFORE invoking Obsidian's
// Vault API so watcher echoes are suppressed. Call the returned finisher after the
// write completes.
func (e *Engine) beginLocalWrite(relPath string) func(ok bool, md5Hex string, mtimeMs int64) {
	call(e, func(r chan ack) any { return msgLocalWriteBegin{path: relPath, reply: r} })
	finished := false
	return func(ok bool, md5Hex string, mtimeMs int64) {
		if finished {
			return
		}
		finished = true
		call(e, func(r chan ack) any {
			return msgLocalWriteEnd{path: relPath, ok: ok, md5: md5Hex, mtimeMs: mtimeMs, reply: r}
		})
	}
}

func (e *Engine) consumeLocalEcho(relPath string, mtimeMs int64) bool {
	return call(e, func(r chan bool) any { return msgConsumeLocalEcho{path: relPath, mtimeMs: mtimeMs, reply: r} })
}

// trashLocal moves relPath to the trash on the engine's behalf and suppresses
// the delete event this causes, so it isn't recorded as a user deletion.
func (e *Engine) trashLocal(ctx context.Context, relPath string) error {
	// Trash is a no-op for a missing file and no delete event follows, so an echo
	// entry would linger and swallow a real delete at this path.
	if _, found, err := e.vault.Stat(ctx, relPath); err != nil || !found {
		return err
	}
	call(e, func(r chan ack) any { return msgLocalTrashEcho{path: relPath, set: true, reply: r} })
	if err := e.vault.Trash(ctx, relPath); err != nil {
		call(e, func(r chan ack) any { return msgLocalTrashEcho{path: relPath, reply: r} })
		return err
	}
	return nil
}

func (e *Engine) consumeLocalTrashEcho(relPath string) bool {
	return call(e, func(r chan bool) any { return msgConsumeLocalTrashEcho{path: relPath, reply: r} })
}

func (e *Engine) recordDriveEcho(fileID, md5Hex string) {
	if fileID == "" {
		return
	}
	call(e, func(r chan ack) any { return msgRecordDriveEcho{fileID: fileID, md5: md5Hex, reply: r} })
}

func (e *Engine) consumeDriveEcho(fileID, md5Hex string) bool {
	return call(e, func(r chan bool) any { return msgConsumeDriveEcho{fileID: fileID, md5: md5Hex, reply: r} })
}

// markInSessionDelete records that the user deleted relPath in Obsidian, which
// later confirms the deletion for resolvePath. The mark has no time limit: it
// lasts until resolvePath processes the path (consuming it) or finds the file
// present again, so deletions made while paused, logged out, or offline are still
// confirmed when sync resumes.
func (e *Engine) markInSessionDelete(relPath string) {
	call(e, func(r chan ack) any { return msgMarkDelete{path: relPath, reply: r} })
}

// clearInSessionDeleteBefore drops relPath's in-session delete mark if it was
// made before t. resolvePath calls it with the time it began checking the file,
// after finding the file present: an older mark is moot because the file came
// back, while a newer one may be a delete landing mid-check and must be kept.
func (e *Engine) clearInSessionDeleteBefore(relPath string, t time.Time) {
	call(e, func(r chan ack) any { return msgClearDeleteMarkBefore{path: relPath, t: t, reply: r} })
}

// hasInSessionDelete reports whether relPath has an in-session delete mark,
// leaving it in place.
func (e *Engine) hasInSessionDelete(relPath string) bool {
	return call(e, func(r chan bool) any { return msgHasDeleteMark{path: relPath, reply: r} })
}

// consumeInSessionDelete reports whether relPath has an in-session delete mark,
// and removes it.
func (e *Engine) consumeInSessionDelete(relPath string) bool {
	return call(e, func(r chan bool) any { return msgConsumeDeleteMark{path: relPath, reply: r} })
}

func (e *Engine) logOnceNativeDoc(fileID, name string) {
	call(e, func(r chan ack) any { return msgNativeDocSeen{fileID: fileID, name: name, reply: r} })
}

func (e *Engine) scheduleDebouncedEnqueue(relPath, source string) {
	call(e, func(r chan ack) any { return msgScheduleDebounce{path: relPath, source: source, reply: r} })
}

func (e *Engine) cancelDebounce(relPath string) {
	call(e, func(r chan ack) any { return msgCancelDebounce{path: relPath, reply: r} })
}

// FlushLocalChanges cancels all pending local hold-downs / dirtyLocal entries
// and enqueues them onto PriorityHigh immediately.
func (e *Engine) FlushLocalChanges() int {
	return call(e, func(r chan int) any { return msgFlushLocal{reply: r} })
}

// FlushPendingDeletes releases any held rename-correlation deletes onto the
// High-priority queue immediately (used before app suspend/sleep).
func (e *Engine) FlushPendingDeletes() int {
	return call(e, func(r chan int) any { return msgFlushPendingDeletes{reply: r} })
}

func (e *Engine) recordPendingCreate(relPath string, size int64) {
	call(e, func(r chan ack) any { return msgRecordPendingCreate{path: relPath, size: size, reply: r} })
}

func (e *Engine) holdPendingDelete(relPath string) {
	rec, ok := e.cache.GetFile(relPath)
	if !ok || rec.Local == nil {
		e.enqueue(relPath, PriorityHigh, "delete", 0)
		return
	}
	entry := pendingDeleteEntry{path: relPath, size: rec.Local.Size, md5Hex: rec.Local.MD5, sha256Hex: rec.Local.SHA256}
	call(e, func(r chan ack) any { return msgHoldPendingDelete{entry: entry, reply: r} })
}

// tryMatchCreateWithPendingDelete turns a create whose content matches a held
// delete into a rename. Hashing reads the file, so it happens here, outside the
// coordinator; the coordinator only checks the delete is still held.
func (e *Engine) tryMatchCreateWithPendingDelete(ctx context.Context, newPath string, size int64) bool {
	candidates := call(e, func(r chan []pendingDeleteEntry) any { return msgPendingDeleteCandidates{size: size, reply: r} })
	if len(candidates) == 0 {
		return false
	}
	data, _, err := e.vault.ReadBytes(ctx, newPath)
	if err != nil {
		return false
	}
	shaHex, md5Hex := computeHashes(data)
	return call(e, func(r chan bool) any {
		return msgClaimPendingDelete{newPath: newPath, sha: shaHex, md5: md5Hex, candidates: candidates, reply: r}
	})
}

// tryMatchDeleteWithPendingCreate turns the delete of oldPath into a rename when
// a held create has the same content (external renames send create first).
func (e *Engine) tryMatchDeleteWithPendingCreate(ctx context.Context, oldPath string) bool {
	rec, ok := e.cache.GetFile(oldPath)
	if !ok || rec.Local == nil {
		return false
	}
	candidates := call(e, func(r chan []pendingCreateEntry) any {
		return msgPendingCreateCandidates{size: rec.Local.Size, reply: r}
	})
	for _, cand := range candidates {
		data, _, err := e.vault.ReadBytes(ctx, cand.path)
		if err != nil {
			continue
		}
		shaHex, md5Hex := computeHashes(data)
		if !hashesMatch(rec.Local.SHA256, rec.Local.MD5, shaHex, md5Hex) {
			continue
		}
		if call(e, func(r chan bool) any { return msgClaimPendingCreate{oldPath: oldPath, candPath: cand.path, reply: r} }) {
			return true
		}
	}
	return false
}

func hashesMatch(shaA, md5A, shaB, md5B string) bool {
	if shaA != "" && shaB != "" {
		return strings.EqualFold(shaA, shaB)
	}
	if md5A != "" && md5B != "" {
		return strings.EqualFold(md5A, md5B)
	}
	return false
}
