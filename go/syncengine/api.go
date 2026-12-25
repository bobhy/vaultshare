package syncengine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"time"
	"unicode/utf8"

	"vaultshare/go/gdrive"
	"vaultshare/go/merge"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// RPCs called from TypeScript through the plugin bridge. Each runs on the
// caller's goroutine and reaches scheduling state only through messages.

// UpdateSettings applies normalized settings dynamically and handles syncRootFolder
// changes with a clean epoch barrier so no old-scope worker can write stale state.
func (e *Engine) UpdateSettings(ctx context.Context, cfg settings.PluginSettings) error {
	cfg = settings.NormalizeSettings(cfg)

	vaultName := e.holds().vaultName
	prevCfg := call(e, func(r chan settings.PluginSettings) any { return msgSetConfig{cfg: cfg, reply: r} })
	prevRoot := settings.ResolveSyncRootFolder(vaultName, prevCfg.SyncRootFolder)
	nextRoot := settings.ResolveSyncRootFolder(vaultName, cfg.SyncRootFolder)

	if e.transport != nil {
		e.transport.SetMaxPending(settings.MaxHTTPRequests(cfg))
	}
	e.logs.Configure(cfg.LogMinSeverity, cfg.LogHorizon)

	if prevRoot != nextRoot && nextRoot != e.cache.SyncRoot().RootFolderName {
		e.log(settings.LogInfo, "Sync root folder updated; resetting sync baseline", fmt.Sprintf("%s -> %s", prevRoot, nextRoot))
		if err := e.resetSyncScopeLive(ctx); err != nil {
			return err
		}
		if e.IsPaused() {
			e.notice("Sync root folder updated and local sync baselines reset. Sync is paused; run Resume sync to continue.")
		}
	}

	e.emitGlobalStatusIfChanged()
	return nil
}

// SetRefreshToken stores an OAuth refresh token, clears NeedsLogin, initializes
// the Drive sync root and cursor if missing, and triggers catch-up sync.
func (e *Engine) SetRefreshToken(ctx context.Context, token string) error {
	// One account check at a time: the heartbeat's retry must not lift or reset
	// the hold while this login is being checked.
	return e.withAccountCheck(ctx, func() error { return e.setRefreshTokenLocked(ctx, token) })
}

func (e *Engine) setRefreshTokenLocked(ctx context.Context, token string) error {
	// A hold that existed before this login (an earlier check still outstanding)
	// is restored if the token can't even be saved.
	prevPending := e.cache.DriveAccount().CheckPending
	prevLoginPending := e.holds().loginPending
	// Record the outstanding account check before the token is saved, so an
	// interrupted login can't leave a token that a later Start trusts unconfirmed.
	if err := e.setAccountCheckPending(ctx, true); err != nil {
		return err
	}
	// Hold workers, the poll and Full Scan until the new token's account is
	// confirmed, so nothing syncs it against another account's baselines.
	e.setLoginPending(true)
	if err := e.auth.SetRefreshToken(ctx, token); err != nil {
		e.setLoginPending(prevLoginPending)
		_ = e.setAccountCheckPending(ctx, prevPending)
		return err
	}
	e.setNeedsLogin(false)
	e.setOffline(false)

	e.setSyncRootVerified(false)
	if err := e.syncDriveAccount(ctx, func() error { return e.resetSyncScopeLive(ctx) }); err != nil {
		e.handleIOError(err, "Drive account check")
		// Undo the login: syncing a possibly different account against the previous
		// account's baselines could pull its files over local ones. Use a context
		// the interruption can't cancel. If the undo fails, the pending check stays
		// recorded and keeps sync blocked until a check succeeds.
		undoCtx := context.WithoutCancel(ctx)
		if logoutErr := e.auth.Logout(undoCtx); logoutErr != nil {
			e.log(settings.LogError, "Failed to undo login after account check failure", logoutErr.Error())
		} else {
			_ = e.setAccountCheckPending(undoCtx, false)
			e.setLoginPending(false)
		}
		e.setNeedsLogin(true)
		e.emitGlobalStatusIfChanged()
		return fmt.Errorf("couldn't confirm which Google account signed in, so the login was undone; sign in again: %w", err)
	}
	e.setLoginPending(false)

	if e.cache.Session().State == syncstate.SessionStatePending {
		e.evaluatePendingInitialSync(ctx)
	} else {
		if _, err := e.ensureSyncRootID(ctx); err != nil && !errors.Is(err, errSyncRootMissing) {
			e.handleIOError(err, "EnsureSyncRoot")
			return err
		}
		if e.cache.ChangeToken().StartPageToken == "" {
			tok, err := e.drive.GetStartPageToken(ctx)
			if err != nil {
				e.handleIOError(err, "GetStartPageToken")
				return err
			}
			if err := e.cache.PutChangeToken(ctx, syncstate.ChangeTokenMeta{
				StartPageToken: tok,
				UpdatedAtMs:    e.now().UnixMilli(),
			}); err != nil {
				return err
			}
		}
		// Pull before push: drain the feed before anything else syncs.
		if !e.IsPaused() && (e.loopsActive() || e.drainGateInTests) {
			e.metrics.StartCatchUp(e.now())
		}
		call(e, func(r chan ack) any { return msgCloseGate{reply: r} })
		if e.cache.Session().State == syncstate.SessionStateRunning && e.loopsActive() {
			e.RequestFullScan()
		}
	}

	e.log(settings.LogInfo, "Google Drive authorization updated", "")
	e.emitGlobalStatusIfChanged()
	return nil
}

// Logout clears locally stored OAuth credentials and enters NeedsLogin without
// altering the persisted user Pause state.
func (e *Engine) Logout(ctx context.Context) error {
	if err := e.auth.Logout(ctx); err != nil {
		return err
	}
	e.setNeedsLogin(true)
	e.log(settings.LogInfo, "Logged out from Google Drive", "")
	e.emitGlobalStatusIfChanged()
	return nil
}

// Pause halts all conflict resolution (High and Bulk workers plus Drive polling)
// while keeping debounce event capture running, and persists paused state.
func (e *Engine) Pause(ctx context.Context) error {
	e.setPaused(true)
	if err := e.cache.PutEngineState(ctx, syncstate.EngineStateMeta{Paused: true}); err != nil {
		return err
	}
	e.log(settings.LogInfo, "Conflict resolution paused", "")
	e.emitGlobalStatusIfChanged()
	return nil
}

// Resume clears persisted pause state and wakes sync workers and Drive polling.
func (e *Engine) Resume(ctx context.Context) error {
	// A missing sync folder is re-created first; if that fails, stay paused.
	if err := e.recreateSyncRootIfMissing(ctx); err != nil {
		return err
	}
	e.setPaused(false)
	if err := e.cache.PutEngineState(ctx, syncstate.EngineStateMeta{Paused: false}); err != nil {
		return err
	}
	e.log(settings.LogInfo, "Conflict resolution resumed", "")
	// Pull before push: changes made elsewhere while paused are applied first.
	call(e, func(r chan ack) any { return msgCloseGate{reply: r} })
	e.emitGlobalStatusIfChanged()
	return nil
}

// SetOpenPaths tells the engine which files are open in a view and which one is
// in the active editor (TypeScript sends it at start and on every layout change).
// The active file's task is dispatched first, and an open file with a pending
// Drive change is promoted to the interactive lane.
func (e *Engine) SetOpenPaths(paths []string, active string) {
	norm := make([]string, 0, len(paths))
	for _, p := range paths {
		if np := normalizeRelPath(p); np != "" {
			norm = append(norm, np)
		}
	}
	active = normalizeRelPath(active)
	call(e, func(r chan ack) any { return msgSetOpenPaths{paths: norm, active: active, reply: r} })
}

// TriggerFullScan initiates a Full Scan synchronously (when background loops are
// off, e.g. in tests) or asks the system worker for one when running live.
func (e *Engine) TriggerFullScan(ctx context.Context) error {
	if e.loopsActive() {
		e.RequestFullScan()
		return nil
	}
	return e.runFullScan(ctx)
}

// TriggerEventSync drains eventCh, flushes all dirtyLocal / debounced edits
// and held deletes onto PriorityHigh, and requests a coalesced changes.list poll.
// When reason is "open" during an active initial sync session, an untouched file
// is immediately enqueued at PriorityInteractive (with EarlyLock for "merge" and
// "preferDrive", never for "preferLocal").
func (e *Engine) TriggerEventSync(ctx context.Context, reason, rawPath string) {
	e.drainVaultEvents(ctx)
	e.FlushLocalChanges()
	e.FlushPendingDeletes()
	e.send(msgRequestPoll{})

	if reason != "open" {
		return
	}
	p := normalizeRelPath(rawPath)
	if p == "" || isExcludedPath(p, e.vault.ConfigDir()) {
		return
	}
	sess := e.cache.Session()
	if sess.State != syncstate.SessionStateRunning {
		return
	}
	if rec, ok := e.cache.GetFile(p); ok && rec.LastSynced != nil {
		return
	}
	if e.isPostStartLocal(p) {
		return
	}
	if sess.Policy == syncstate.InitialPolicyPreferLocal {
		e.enqueue(p, PriorityInteractive, "initial-open", 0)
		return
	}
	e.enqueueRemote(p, PriorityInteractive, "initial-open")
}

// FlushPending drains eventCh, flushes all dirtyLocal / debounced edits and
// held deletes onto PriorityHigh, and waits up to ctx for High-priority work to
// drain. When poll is true it first runs (or waits for) a changes.list poll.
func (e *Engine) FlushPending(ctx context.Context, poll bool) settings.FlushResult {
	e.drainVaultEvents(ctx)
	e.FlushLocalChanges()
	e.FlushPendingDeletes()
	if e.syncBlocked() {
		return settings.FlushResult{}
	}
	e.waitPresenceClear(ctx)
	if !poll {
		return settings.FlushResult{
			Drained: e.await(ctx, func(r chan bool) any { return msgWaitHighDrained{reply: r} }),
		}
	}
	check := awaitReply(e, ctx, func(r chan string) any { return msgPollAndWait{reply: r} })
	if check == "" {
		return settings.FlushResult{}
	}
	return settings.FlushResult{
		Drained:    e.await(ctx, func(r chan bool) any { return msgWaitHighDrained{reply: r} }),
		DriveCheck: check,
	}
}

// await is awaitReply for a bool reply.
func (e *Engine) await(ctx context.Context, mk func(reply chan bool) any) bool {
	return awaitReply(e, ctx, mk)
}

// awaitReply sends the message mk builds around a reply channel and waits for
// the reply, ctx or the coordinator stopping (the zero value for both).
func awaitReply[T any](e *Engine, ctx context.Context, mk func(reply chan T) any) T {
	var zero T
	reply := make(chan T, 1)
	if !e.send(mk(reply)) {
		return zero
	}
	select {
	case v := <-reply:
		return v
	case <-ctx.Done():
		return zero
	case <-e.co.done:
		return zero
	}
}

// GlobalStatus returns the current global status, as pushed to TypeScript
// (returned by the RPCs that change it, such as pause and resume).
func (e *Engine) GlobalStatus() settings.GlobalStatusEvent {
	return call(e, func(r chan settings.GlobalStatusEvent) any { return msgGlobalStatus{reply: r} })
}

// GetStatusSnapshot returns complete telemetry for SyncStatusView.
func (e *Engine) GetStatusSnapshot() settings.SyncStatusSnapshot {
	fs, lat, res := e.metrics.Snapshot()
	qs := call(e, func(r chan queueStatus) any { return msgQueueCounts{reply: r} })
	presence := call(e, func(r chan settings.PresenceStatus) any { return msgPresenceSnapshot{reply: r} })
	failingPaths := call(e, func(r chan []settings.FailingPathEntry) any { return msgFailingPaths{reply: r} })
	if failingPaths == nil {
		failingPaths = []settings.FailingPathEntry{}
	}
	h := e.holds()
	var pendingDel *settings.InitialDeleteGuard
	if h.pendingInitDelCount > 0 {
		pendingDel = &settings.InitialDeleteGuard{
			Count: h.pendingInitDelCount,
			Side:  h.pendingInitDelSide,
		}
	}
	return settings.SyncStatusSnapshot{
		Paused:                h.paused,
		NeedsLogin:            h.needsLogin,
		AwaitingInitialSync:   h.awaitingInitialSync,
		PendingInitialDeletes: pendingDel,
		AccountCheckPending:   h.loginPending,
		FullScan:              fs,
		Queued: settings.QueueCounts{
			High: qs.high,
			Bulk: qs.bulk,
		},
		InFlight:           qs.inFlight,
		HighPriLatencyMs:   lat,
		StartupCatchUp:     e.metrics.CatchUp(),
		SessionResolutions: res,
		Conflicts:          e.cache.ConflictCounts(),
		Presence:           presence,
		FailingPaths:       failingPaths,
	}
}

// GetLogs returns buffered log entries filtered by minSeverity.
func (e *Engine) GetLogs(minSeverity string) []settings.LogEntry {
	return e.logs.Snapshot(minSeverity)
}

// ReplayLogs appends prior-session log entries (such as the tail captured during
// the previous Obsidian quit hook) into the log buffer before startup begins.
func (e *Engine) ReplayLogs(entries []settings.LogEntry) {
	e.logs.AppendEntries(entries)
}

// LogWelcome records the opening banner entry for a new VaultShare session.
func (e *Engine) LogWelcome(version string) {
	msg := "Welcome to VaultShare"
	if version != "" {
		msg = "Welcome to VaultShare v" + version
	}
	e.log(settings.LogInfo, msg, "")
}

// SetLogStream enables or disables live EmitLog push updates for LogView.
func (e *Engine) SetLogStream(enabled bool) {
	e.logs.SetStream(enabled)
}

// conflictMergeable reports whether the "merge" choice can work for a conflict,
// judged from its recorded candidates: a text file that isn't a markers
// conflict (those are resolved in the editor), with a live Drive copy (manualMerge
// needs one) and at least two live versions to combine. The merge re-reads
// fresh state, so this only decides whether to offer the choice.
func conflictMergeable(rec syncstate.FileRecord, candidates []settings.ConflictCandidate) bool {
	if rec.Conflict.Kind == syncstate.ConflictMarkers || !merge.IsTextMergePath(rec.Path) {
		return false
	}
	live, liveDrive := 0, 0
	for _, c := range candidates {
		if c.Trashed {
			continue
		}
		live++
		if c.Source == "drive" {
			liveDrive++
		}
	}
	return liveDrive > 0 && live >= 2
}

// ListConflicts returns all active conflict items formatted for ReconcileView.
func (e *Engine) ListConflicts() []settings.ConflictItem {
	recs := e.cache.ListConflicts()
	items := make([]settings.ConflictItem, 0, len(recs))
	for _, rec := range recs {
		if rec.Conflict == nil {
			continue
		}
		candidates := make([]settings.ConflictCandidate, 0, 1+len(rec.DriveVersions))
		if rec.Local != nil && rec.Local.DeletedAtMs == 0 {
			candidates = append(candidates, settings.ConflictCandidate{
				Source:       "local",
				Name:         path.Base(rec.Path),
				MimeType:     firstNonEmpty(rec.MimeType, gdrive.ContentMimeType(rec.Path)),
				ModifiedTime: time.UnixMilli(rec.Local.MtimeMs).UTC().Format(time.RFC3339),
				Size:         rec.Local.Size,
				MD5:          rec.Local.MD5,
			})
		}
		for _, dv := range rec.DriveVersions {
			candidates = append(candidates, settings.ConflictCandidate{
				Source:       "drive",
				FileID:       dv.FileID,
				Name:         firstNonEmpty(dv.Name, path.Base(rec.Path)),
				MimeType:     firstNonEmpty(dv.MimeType, rec.MimeType),
				ModifiedTime: dv.ModifiedTime,
				Size:         dv.Size,
				Trashed:      dv.Trashed,
				MD5:          dv.MD5,
			})
		}
		items = append(items, settings.ConflictItem{
			Path:         rec.Path,
			Kind:         rec.Conflict.Kind,
			Summary:      rec.Conflict.Summary,
			DetectedAtMs: rec.Conflict.DetectedAtMs,
			Candidates:   candidates,
			Mergeable:    conflictMergeable(rec, candidates),
		})
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].Path < items[j].Path
	})
	return items
}

// GetConflictContent loads local or Drive candidate content for previewing in ReconcileView.
func (e *Engine) GetConflictContent(ctx context.Context, req settings.GetConflictContentRequest) (settings.GetConflictContentResult, error) {
	relPath := normalizeRelPath(req.Path)
	rec, _ := e.cache.GetFile(relPath)

	var (
		data     []byte
		mimeType string
	)
	switch req.Source {
	case "local":
		b, _, err := e.vault.ReadBytes(ctx, relPath)
		if err != nil {
			return settings.GetConflictContentResult{}, err
		}
		data = b
		mimeType = firstNonEmpty(rec.MimeType, gdrive.ContentMimeType(relPath))
	case "drive":
		fileID := req.FileID
		if fileID == "" && len(rec.DriveVersions) > 0 {
			fileID = rec.DriveVersions[0].FileID
		}
		if fileID == "" {
			return settings.GetConflictContentResult{}, errors.New("missing Drive fileId for conflict preview")
		}
		b, err := e.drive.DownloadFile(ctx, fileID)
		if err != nil {
			e.handleIOError(err, "DownloadFile "+fileID)
			return settings.GetConflictContentResult{}, err
		}
		data = b
		mimeType = firstNonEmpty(rec.MimeType, gdrive.ContentMimeType(relPath))
		for _, dv := range rec.DriveVersions {
			if dv.FileID == fileID && dv.MimeType != "" {
				mimeType = dv.MimeType
				break
			}
		}
	default:
		return settings.GetConflictContentResult{}, fmt.Errorf("unknown conflict source %q", req.Source)
	}

	isText := utf8.Valid(data) && !bytes.Contains(data, []byte{0})
	if !isText {
		return settings.GetConflictContentResult{
			IsBinary: true,
			MimeType: mimeType,
			Size:     int64(len(data)),
		}, nil
	}
	return settings.GetConflictContentResult{
		Text:     string(data),
		IsBinary: false,
		MimeType: mimeType,
		Size:     int64(len(data)),
	}, nil
}

// ClearMarkerConflict verifies conflict markers have been removed from the local
// note, clears its ConflictMarkers flag, and enqueues the note at PriorityHigh.
func (e *Engine) ClearMarkerConflict(ctx context.Context, rawPath string) error {
	relPath := normalizeRelPath(rawPath)
	if relPath == "" {
		return errors.New("path is required")
	}
	return e.withPathLock(ctx, relPath, func() error {
		data, _, err := e.vault.ReadBytes(ctx, relPath)
		if err != nil {
			return err
		}
		if merge.HasConflictMarkersWith(string(data), merge.StyleForPath(relPath)) {
			return errors.New("conflict markers are still present in " + relPath)
		}
		rec, ok := e.cache.GetFile(relPath)
		if !ok {
			return errors.New("no sync record for " + relPath)
		}
		rec.Conflict = nil
		rec.UpdatedAtMs = e.now().UnixMilli()
		if err := e.cache.PutFile(ctx, rec); err != nil {
			return err
		}
		e.enqueue(relPath, PriorityHigh, "manual-clear", 0)
		e.log(settings.LogInfo, "Cleared marker conflict", relPath)
		e.emitGlobalStatusIfChanged()
		return nil
	})
}

// ClearAllState halts active background work, clears queues/timers and the Sync
// State DB under an epoch barrier, and restarts cleanly while keeping auth intact.
// The recorded Google account is kept too (the store's ClearAll keeps it in the
// same write): the token survives the clear, and forgetting its account would let
// a later login with another account go undetected.
func (e *Engine) ClearAllState(ctx context.Context) error {
	err := e.resetEpoch(func() error {
		if err := e.cache.ClearAll(ctx); err != nil {
			return err
		}
		// ClearAll drops every baseline, so a new identity is safe here.
		if err := e.ensureClientID(ctx); err != nil {
			return err
		}
		e.cancelDriveProbe()
		call(e, func(r chan ack) any { return msgClearInitialState{reply: r} })
		call(e, func(r chan ack) any { return msgClearPostStartLocal{reply: r} })
		e.setPaused(false)
		e.setInitialHolds(false, true)
		return nil
	})
	if err != nil {
		return err
	}

	e.log(settings.LogInfo, "Cleared all local sync state", "")
	e.emitGlobalStatusIfChanged()
	return nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
