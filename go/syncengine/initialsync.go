package syncengine

import (
	"context"
	"errors"
	"fmt"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

const maxProbeFolders = 50

// probeDriveStatus inspects Drive read-only (never creating folders) up to
// maxProbeFolders subfolders and returns "notCreated", "empty", or "populated".
func (e *Engine) probeDriveStatus(ctx context.Context, syncRootFolder string) (string, error) {
	ids, found, err := e.drive.FindSyncRoot(ctx, syncRootFolder)
	if err != nil {
		return "", err
	}
	if !found || ids.RootFolderID == "" {
		return "notCreated", nil
	}

	cfgDir := e.vault.ConfigDir()
	queue := []scanFolderItem{{folderID: ids.RootFolderID, relDir: ""}}
	visited := make(map[string]bool)
	listed := 0

	for len(queue) > 0 && listed < maxProbeFolders {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		cur := queue[0]
		queue = queue[1:]
		if visited[cur.folderID] {
			continue
		}
		visited[cur.folderID] = true
		listed++

		folders, files, err := e.drive.ListChildren(ctx, cur.folderID)
		if err != nil {
			if gdrive.IsNotFound(err) {
				continue
			}
			return "", err
		}
		for _, f := range files {
			if f.Trashed || gdrive.IsGoogleNativeDoc(f.MimeType) {
				continue
			}
			relPath := f.Name
			if cur.relDir != "" {
				relPath = cur.relDir + "/" + f.Name
			}
			if !isExcludedPath(relPath, cfgDir) {
				return "populated", nil
			}
		}
		for _, fld := range folders {
			if fld.Trashed {
				continue
			}
			relDir := fld.Name
			if cur.relDir != "" {
				relDir = cur.relDir + "/" + fld.Name
			}
			relDir = normalizeRelPath(relDir)
			if relDir != "" && !isExcludedPath(relDir, cfgDir) && !visited[fld.ID] {
				queue = append(queue, scanFolderItem{folderID: fld.ID, relDir: relDir})
			}
		}
	}
	return "empty", nil
}

func (e *Engine) localVaultPopulated(ctx context.Context) (bool, error) {
	stats, err := e.vault.ListAllStats(ctx)
	if err != nil {
		return false, err
	}
	cfgDir := e.vault.ConfigDir()
	for _, st := range stats {
		if st.IsFolder {
			continue
		}
		if p := normalizeRelPath(st.Path); p != "" && !isExcludedPath(p, cfgDir) {
			return true, nil
		}
	}
	return false, nil
}

func (e *Engine) setDriveProbeResult(rootName, status string) {
	e.probeMu.Lock()
	e.probeGen++
	e.probeRootName = rootName
	e.probeStatus = status
	e.probeRunning = false
	e.probeCancel = nil
	e.probeMu.Unlock()
}

func (e *Engine) cancelDriveProbe() {
	e.probeMu.Lock()
	e.probeGen++
	cancel := e.probeCancel
	e.probeCancel = nil
	e.probeRunning = false
	e.probeStatus = ""
	e.probeRootName = ""
	e.probeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *Engine) startDriveProbe(rootName string) {
	if e.NeedsLogin() {
		return
	}
	e.probeMu.Lock()
	if e.probeRootName == rootName && (e.probeRunning || (e.probeStatus != "" && e.probeStatus != "scanning")) {
		e.probeMu.Unlock()
		return
	}
	prevCancel := e.probeCancel
	ctx, cancel := context.WithCancel(context.Background())
	e.probeGen++
	myGen := e.probeGen
	e.probeRootName = rootName
	e.probeStatus = "scanning"
	e.probeRunning = true
	e.probeCancel = cancel
	e.probeMu.Unlock()

	if prevCancel != nil {
		prevCancel()
	}

	go func() {
		status, err := e.probeDriveStatus(ctx, rootName)
		e.probeMu.Lock()
		defer e.probeMu.Unlock()
		// Ignore stale results if another probe or cancel replaced this run.
		if e.probeGen != myGen || e.probeCancel == nil || e.probeRootName != rootName {
			return
		}
		e.probeCancel = nil
		e.probeRunning = false
		if err != nil {
			if ctx.Err() == nil {
				e.handleIOError(err, "FindSyncRoot probe")
				e.probeStatus = ""
			}
			return
		}
		e.probeStatus = status
	}()
}

// GetInitialSyncSummary returns the qualitative local status ("empty"|"populated")
// and current Drive probe status ("scanning"|"notCreated"|"empty"|"populated") for
// the Initial Sync modal, starting a bounded background Drive scan if needed.
func (e *Engine) GetInitialSyncSummary(ctx context.Context) (settings.InitialSyncSummary, error) {
	localPop, err := e.localVaultPopulated(ctx)
	if err != nil {
		return settings.InitialSyncSummary{}, err
	}
	localStatus := "empty"
	if localPop {
		localStatus = "populated"
	}

	h := e.holds()
	desiredRoot := settings.ResolveSyncRootFolder(h.vaultName, h.cfg.SyncRootFolder)

	e.probeMu.Lock()
	rootMatch := e.probeRootName == desiredRoot
	driveStatus := e.probeStatus
	running := e.probeRunning
	e.probeMu.Unlock()

	if !rootMatch || driveStatus == "" {
		driveStatus = "scanning"
		if !running && !e.NeedsLogin() {
			e.startDriveProbe(desiredRoot)
		}
	}

	return settings.InitialSyncSummary{
		LocalStatus: localStatus,
		DriveStatus: driveStatus,
	}, nil
}

func (e *Engine) ensureRootAndToken(ctx context.Context) error {
	if _, err := e.ensureSyncRootID(ctx); err != nil {
		e.handleIOError(err, "EnsureSyncRoot")
		return err
	}
	if e.cache.ChangeToken().StartPageToken == "" {
		tok, err := e.drive.GetStartPageToken(ctx)
		if err != nil {
			e.handleIOError(err, "GetStartPageToken")
			return err
		}
		if tok != "" {
			if err := e.cache.PutChangeToken(ctx, syncstate.ChangeTokenMeta{
				StartPageToken: tok,
				UpdatedAtMs:    e.now().UnixMilli(),
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// evaluatePendingInitialSync handles session.State == "pending" once logged in:
// auto-merges silently when !ForcePrompt and either side is empty (skipping Full
// Scan when both are empty), or sets awaitingInitialSync = true when ForcePrompt is
// set or both sides contain files.
func (e *Engine) evaluatePendingInitialSync(ctx context.Context) {
	session := e.cache.Session()
	if session.State != syncstate.SessionStatePending {
		return
	}
	h := e.holds()
	desiredRoot := settings.ResolveSyncRootFolder(h.vaultName, h.cfg.SyncRootFolder)

	if session.ForcePrompt {
		e.setInitialHolds(false, true)
		e.metrics.CancelCatchUp()
		if e.loopsActive() {
			e.startDriveProbe(desiredRoot)
		} else if st, err := e.probeDriveStatus(ctx, desiredRoot); err == nil {
			e.setDriveProbeResult(desiredRoot, st)
		}
		return
	}

	localPop, err := e.localVaultPopulated(ctx)
	if err != nil {
		e.log(settings.LogError, "Initial sync check failed to list local files", err.Error())
		return
	}
	driveStatus, err := e.probeDriveStatus(ctx, desiredRoot)
	if err != nil {
		e.handleIOError(err, "Initial sync Drive check")
		return
	}
	e.setDriveProbeResult(desiredRoot, driveStatus)

	driveEmpty := driveStatus == "notCreated" || driveStatus == "empty"
	if localPop && !driveEmpty {
		e.log(settings.LogInfo, "New sync session detected with both local and Drive files; awaiting user choice", desiredRoot)
		e.setInitialHolds(false, true)
		e.metrics.CancelCatchUp()
		return
	}

	// !ForcePrompt and at least one side is empty -> silently auto-confirm merge.
	if err := e.ensureRootAndToken(ctx); err != nil {
		return
	}

	nowMs := e.now().UnixMilli()
	if !localPop && driveEmpty {
		if err := e.cache.PutSession(ctx, syncstate.SessionMeta{
			State:             syncstate.SessionStateDone,
			Policy:            syncstate.InitialPolicyMerge,
			LastCompletedAtMs: nowMs,
		}); err != nil {
			e.log(settings.LogError, "Failed to persist initial session state", err.Error())
			return
		}
		e.setInitialHolds(false, false)
		call(e, func(r chan ack) any { return msgInitialSessionDone{reply: r} })
		if e.metrics.CatchUp().Running {
			e.metrics.FinishCatchUp(e.now())
		}
		e.log(settings.LogInfo, "New sync session initialized (both local and Drive empty)", desiredRoot)
		return
	}

	if err := e.cache.PutSession(ctx, syncstate.SessionMeta{
		State:       syncstate.SessionStateRunning,
		Policy:      syncstate.InitialPolicyMerge,
		StartedAtMs: nowMs,
	}); err != nil {
		e.log(settings.LogError, "Failed to persist initial session state", err.Error())
		return
	}
	e.setInitialHolds(false, false)
	if e.loopsActive() {
		if !e.metrics.CatchUp().Running {
			e.metrics.StartCatchUp(e.now())
		}
		call(e, func(r chan ack) any { return msgCloseGate{reply: r} })
		e.RequestFullScan()
	}
	e.log(settings.LogInfo, "New sync session auto-merged (one side empty)", desiredRoot)
}

// ConfirmInitialSync validates the user's policy selection, cancels any ongoing
// Drive inventory scan, ensures the sync root + change token, and either marks an
// empty-both-sides session done immediately or starts the initial Full Scan.
func (e *Engine) ConfirmInitialSync(ctx context.Context, req settings.ConfirmInitialSyncRequest) error {
	switch req.Policy {
	case syncstate.InitialPolicyMerge, syncstate.InitialPolicyPreferDrive, syncstate.InitialPolicyPreferLocal:
	default:
		return fmt.Errorf("unknown initial sync policy %q", req.Policy)
	}

	e.probeMu.Lock()
	cachedDrive := e.probeStatus
	cachedRoot := e.probeRootName
	e.probeMu.Unlock()
	e.cancelDriveProbe()

	if e.NeedsLogin() {
		return errors.New("Google Drive authorization is required before starting initial sync")
	}

	h := e.holds()
	desiredRoot := settings.ResolveSyncRootFolder(h.vaultName, h.cfg.SyncRootFolder)
	localPop, err := e.localVaultPopulated(ctx)
	if err != nil {
		return err
	}

	if req.Policy == syncstate.InitialPolicyMerge && !localPop {
		driveEmpty := false
		if cachedRoot == desiredRoot && (cachedDrive == "notCreated" || cachedDrive == "empty") {
			driveEmpty = true
		} else if cachedRoot != desiredRoot || cachedDrive == "" || cachedDrive == "scanning" {
			if st, probeErr := e.probeDriveStatus(ctx, desiredRoot); probeErr == nil {
				driveEmpty = st == "notCreated" || st == "empty"
			}
		}
		if driveEmpty {
			if err := e.ensureRootAndToken(ctx); err != nil {
				return err
			}
			if err := e.cache.PutSession(ctx, syncstate.SessionMeta{
				State:             syncstate.SessionStateDone,
				Policy:            syncstate.InitialPolicyMerge,
				LastCompletedAtMs: e.now().UnixMilli(),
			}); err != nil {
				return err
			}
			e.setInitialHolds(false, false)
			call(e, func(r chan ack) any { return msgInitialSessionDone{reply: r} })
			if e.loopsActive() {
				e.metrics.StartCatchUp(e.now())
				call(e, func(r chan ack) any { return msgCloseGate{reply: r} })
			}
			e.emitGlobalStatusIfChanged()
			return nil
		}
	}

	if err := e.ensureRootAndToken(ctx); err != nil {
		return err
	}

	deleteUnmatched := req.Policy != syncstate.InitialPolicyMerge && req.DeleteUnmatched
	if err := e.cache.PutSession(ctx, syncstate.SessionMeta{
		State:           syncstate.SessionStateRunning,
		Policy:          req.Policy,
		DeleteUnmatched: deleteUnmatched,
		StartedAtMs:     e.now().UnixMilli(),
	}); err != nil {
		return err
	}

	call(e, func(r chan ack) any { return msgClearInitialState{reply: r} })
	call(e, func(r chan ack) any { return msgClearPostStartLocal{reply: r} })
	e.setInitialHolds(false, false)
	if e.loopsActive() {
		e.metrics.StartCatchUp(e.now())
		call(e, func(r chan ack) any { return msgCloseGate{reply: r} })
		e.RequestFullScan()
	}
	e.log(settings.LogInfo, "Initial sync started", fmt.Sprintf("policy=%s deleteUnmatched=%v", req.Policy, deleteUnmatched))
	e.emitGlobalStatusIfChanged()
	return nil
}

// ResolveInitialDeleteGuard resumes an initial sync paused by the >20 unmatched
// file deletion guard: confirmDelete=true moves candidates to trash; false keeps
// and syncs them normally.
func (e *Engine) ResolveInitialDeleteGuard(ctx context.Context, confirmDelete bool) error {
	payload := call(e, func(r chan initialDeletePayload) any { return msgPeekInitialDeleteCandidates{reply: r} })
	if payload.side == "" && len(payload.candidates) == 0 {
		return nil
	}

	sess := e.cache.Session()
	if confirmDelete {
		sess.DeleteUnmatched = true
		sess.DeleteUnmatchedConfirmed = true
	} else {
		sess.DeleteUnmatched = false
		sess.DeleteUnmatchedConfirmed = false
	}
	if err := e.cache.PutSession(ctx, sess); err != nil {
		return err
	}

	source := "initial-keep"
	if confirmDelete {
		source = "initial-delete"
	}
	for _, p := range payload.candidates {
		e.enqueue(p, PriorityBulk, source, 0)
	}

	drained := call(e, func(r chan bool) any { return msgFinishInitialDeleteGuard{reply: r} })
	if drained {
		return e.completeInitialSession(ctx)
	}
	e.log(settings.LogInfo, "Initial sync deletion guard resolved", fmt.Sprintf("confirmDelete=%v count=%d", confirmDelete, len(payload.candidates)))
	e.emitGlobalStatusIfChanged()
	return nil
}

func (e *Engine) completeInitialSession(ctx context.Context) error {
	sess := e.cache.Session()
	if sess.State != syncstate.SessionStateRunning {
		return nil
	}
	sess.State = syncstate.SessionStateDone
	sess.LastCompletedAtMs = e.now().UnixMilli()
	if err := e.cache.PutSession(ctx, sess); err != nil {
		return err
	}
	call(e, func(r chan ack) any { return msgClearPostStartLocal{reply: r} })
	call(e, func(r chan ack) any { return msgInitialSessionDone{reply: r} })
	e.log(settings.LogInfo, "Initial sync completed", fmt.Sprintf("policy=%s", sess.Policy))
	e.emitGlobalStatusIfChanged()
	return nil
}

func (e *Engine) setInitialHolds(checking, awaiting bool) {
	call(e, func(r chan ack) any {
		return msgSetInitialHolds{checking: checking, awaiting: awaiting, reply: r}
	})
}

func (e *Engine) markPostStartLocal(relPath string) {
	if relPath == "" {
		return
	}
	call(e, func(r chan ack) any { return msgMarkPostStartLocal{path: relPath, reply: r} })
}

func (e *Engine) isPostStartLocal(relPath string) bool {
	if relPath == "" {
		return false
	}
	return call(e, func(r chan bool) any { return msgIsPostStartLocal{path: relPath, reply: r} })
}
