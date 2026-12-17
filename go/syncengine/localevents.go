package syncengine

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strings"
	"time"

	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

const (
	echoTTL              = 15 * time.Second
	renameCorrelateDelay = 1500 * time.Millisecond
)

// Local vault events: the vault-event goroutine, local renames mirrored to Drive,
// and the startup diff. They run off the coordinator and reach scheduling state
// through messages.

func normalizeRelPath(p string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(p), `\`, `/`)
	cleaned = path.Clean(cleaned)
	if cleaned == "." || cleaned == "/" {
		return ""
	}
	return strings.Trim(cleaned, "/")
}

func isExcludedPath(relPath, configDir string) bool {
	p := normalizeRelPath(relPath)
	if p == "" {
		return true
	}
	if p == ".trash" || strings.HasPrefix(p, ".trash/") {
		return true
	}
	cfg := normalizeRelPath(configDir)
	if cfg != "" && (p == cfg || strings.HasPrefix(p, cfg+"/")) {
		return true
	}
	return false
}

func splitParentAndName(relPath string) (parentDir, name string) {
	p := normalizeRelPath(relPath)
	idx := strings.LastIndexByte(p, '/')
	if idx < 0 {
		return "", p
	}
	return p[:idx], p[idx+1:]
}

func computeHashes(data []byte) (sha256Hex, md5Hex string) {
	s := sha256.Sum256(data)
	m := md5.Sum(data)
	return hex.EncodeToString(s[:]), hex.EncodeToString(m[:])
}

// OnVaultEvent ingests a local Obsidian Vault or Workspace event in strict FIFO
// order without executing Drive network I/O on the event RPC goroutine.
//
// Events are handled one at a time, in arrival order, on the engine's
// vault-event goroutine. It does the file reads rename correlation needs, so
// the coordinator doesn't, and reaches scheduling state through messages.
func (e *Engine) OnVaultEvent(ctx context.Context, ev settings.VaultEventPayload) error {
	done := make(chan error, 1)
	req := vaultEventReq{ctx: ctx, ev: ev, done: done}
	select {
	case e.eventCh <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-e.co.done:
		return errEngineClosed
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-e.co.done:
		return errEngineClosed
	}
}

// eventRouterLoop is the vault-event goroutine. It runs until Close.
func (e *Engine) eventRouterLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-e.eventCh:
			var err error
			if req.ev.Kind != "" {
				err = e.processVaultEventOrdered(req.ctx, req.ev)
			}
			if req.done != nil {
				req.done <- err
			}
		}
	}
}

// drainVaultEvents waits until all vault events already queued on eventCh have
// been processed so any debounce timers they scheduled are visible to a flush.
func (e *Engine) drainVaultEvents(ctx context.Context) {
	done := make(chan error, 1)
	req := vaultEventReq{ctx: ctx, done: done}
	select {
	case e.eventCh <- req:
	case <-ctx.Done():
		return
	case <-e.co.done:
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	case <-e.co.done:
	}
}

func (e *Engine) processVaultEventOrdered(ctx context.Context, ev settings.VaultEventPayload) error {
	relPath := normalizeRelPath(ev.Path)
	if isExcludedPath(relPath, e.vault.ConfigDir()) {
		return nil
	}

	switch ev.Kind {
	case "rename":
		oldPath := normalizeRelPath(ev.OldPath)
		if oldPath == "" || oldPath == relPath || isExcludedPath(oldPath, e.vault.ConfigDir()) {
			return nil
		}
		if e.consumeLocalEcho(relPath, ev.MTimeMs) {
			return nil
		}
		if !ev.IsFolder && e.cache.Session().State == syncstate.SessionStateRunning {
			e.markPostStartLocal(relPath)
		}
		if ev.IsFolder {
			e.enqueueAction(SyncTask{
				Kind:       TaskLocalFolderRename,
				OldPath:    oldPath,
				Path:       relPath,
				Source:     "folder-rename",
				EnqueuedAt: e.now(),
			})
			return nil
		}
		e.enqueueAction(SyncTask{
			Kind:        TaskLocalRename,
			OldPath:     oldPath,
			Path:        relPath,
			Source:      "rename",
			EnqueuedAt:  e.now(),
			EditPending: e.renameStarting(oldPath, relPath),
		})
		return nil

	case "create":
		if ev.IsFolder {
			return nil
		}
		if e.consumeLocalEcho(relPath, ev.MTimeMs) {
			return nil
		}
		if e.cache.Session().State == syncstate.SessionStateRunning {
			e.markPostStartLocal(relPath)
		}
		if e.tryMatchCreateWithPendingDelete(ctx, relPath, ev.Size) {
			return nil
		}
		e.recordPendingCreate(relPath, ev.Size)
		e.scheduleDebouncedEnqueue(relPath, "create")
		return nil

	case "modify":
		if ev.IsFolder {
			return nil
		}
		if e.consumeLocalEcho(relPath, ev.MTimeMs) {
			return nil
		}
		if e.cache.Session().State == syncstate.SessionStateRunning {
			e.markPostStartLocal(relPath)
		}
		e.scheduleDebouncedEnqueue(relPath, "modify")
		return nil

	case "delete":
		if ev.IsFolder {
			descendants := e.cache.ListDescendantFiles(relPath)
			for _, rec := range descendants {
				e.markInSessionDelete(rec.Path)
				e.enqueue(rec.Path, PriorityHigh, "folder-delete", 0)
			}
			if len(descendants) == 0 {
				e.enqueueFolderTrashCheck(relPath, "folder-delete")
			}
			return nil
		}
		e.cancelDebounce(relPath)
		if e.consumeLocalTrashEcho(relPath) {
			return nil
		}
		e.markInSessionDelete(relPath)
		if e.tryMatchDeleteWithPendingCreate(ctx, relPath) {
			return nil
		}
		e.holdPendingDelete(relPath)
		return nil
	}
	return nil
}

func (e *Engine) trashDriveFolderIfEmpty(ctx context.Context, relDir string) {
	if e.syncBlocked() {
		return
	}
	relDir = normalizeRelPath(relDir)
	if relDir == "" || isExcludedPath(relDir, e.vault.ConfigDir()) {
		return
	}
	if _, exists, err := e.vault.Stat(ctx, relDir); err != nil || exists {
		return
	}
	if e.isPathBusyUnder(relDir) {
		// Work inside may still delete the remaining records or add files; check
		// again when it finishes.
		e.deferFolderTrash(relDir)
		return
	}
	if len(e.cache.ListDescendantFiles(relDir)) > 0 {
		return
	}
	for _, fld := range e.cache.GetFoldersByPath(relDir) {
		subFolders, subFiles, err := e.drive.ListChildren(ctx, fld.DriveFolderID)
		if err != nil || len(subFolders) > 0 || len(subFiles) > 0 {
			continue
		}
		// Re-check just before trashing: an upload into this folder may have
		// started while its children were listed.
		if e.isPathBusyUnder(relDir) {
			e.deferFolderTrash(relDir)
			return
		}
		e.recordDriveEcho(fld.DriveFolderID, "")
		if err := e.drive.TrashFile(ctx, fld.DriveFolderID, e.stamp("")); err == nil {
			_ = e.cache.DeleteFolder(ctx, fld.DriveFolderID)
		}
	}
}

// enqueueFolderTrashCheck queues a TaskTrashEmptyFolder action for vault folder
// dir (no-op for the vault root). It runs as its own task, after the caller's
// path lock is released, so its busy check never sees the caller.
func (e *Engine) enqueueFolderTrashCheck(dir, source string) {
	if dir == "" {
		return
	}
	e.enqueueAction(SyncTask{
		Kind:       TaskTrashEmptyFolder,
		Path:       dir,
		Source:     source,
		EnqueuedAt: e.now(),
	})
}

// handleLocalFileRename mirrors a local rename; editPending says the rename
// overtook an edit at oldPath (SyncTask.EditPending).
func (e *Engine) handleLocalFileRename(ctx context.Context, oldPath, newPath string, editPending bool) error {
	editPending = e.renameStarting(oldPath, newPath) || editPending

	return e.withPathLocks(ctx, []string{oldPath, newPath}, func() error {
		return e.handleLocalFileRenameLocked(ctx, oldPath, newPath, editPending)
	})
}

// handleLocalFileRenameLocked mirrors a local rename to Drive. editPending
// (oldPath had a hold-down or queued task the rename cancelled or orphaned)
// queues the new path afterwards, so the edit is uploaded now rather than at
// the next Full Scan.
func (e *Engine) handleLocalFileRenameLocked(ctx context.Context, oldPath, newPath string, editPending bool) error {
	rec, ok := e.cache.GetFile(oldPath)
	if !ok || rec.LastSynced == nil || rec.LastSynced.DriveFileID == "" || e.syncBlocked() {
		e.enqueue(oldPath, PriorityHigh, "rename-old", 0)
		e.enqueue(newPath, PriorityHigh, "rename-new", 0)
		return nil
	}

	rootID := e.cache.SyncRoot().RootFolderID
	if rootID == "" {
		e.enqueue(oldPath, PriorityHigh, "rename-old", 0)
		e.enqueue(newPath, PriorityHigh, "rename-new", 0)
		return nil
	}

	newDir, newName := splitParentAndName(newPath)
	newParentID, createdFolders, err := e.drive.EnsureFolderPath(ctx, rootID, newDir)
	if err != nil {
		e.handleIOError(err, "EnsureFolderPath on local rename")
		e.enqueue(oldPath, PriorityHigh, "rename-fallback", 0)
		e.enqueue(newPath, PriorityHigh, "rename-fallback", 0)
		return err
	}
	if len(createdFolders) > 0 {
		_ = e.cache.PutFolders(ctx, createdFolders)
	}

	oldParentID := ""
	if len(rec.DriveVersions) > 0 {
		oldParentID = rec.DriveVersions[0].ParentID
		// TODO(C8): rename versus rename (dev-docs/sync-engine-design.md §8). If
		// another device renamed or moved this file since this device last saw it,
		// the two renames disagree. Interim: log it; this rename wins (the last
		// files.update does), as before.
		if meta, found, err := e.drive.GetFileMeta(ctx, rec.LastSynced.DriveFileID); err == nil && found &&
			(meta.Name != rec.DriveVersions[0].Name || meta.FirstParent() != oldParentID) {
			e.log(settings.LogWarning, "File was also renamed on another device; this device's rename wins", oldPath+" -> "+newPath)
			oldParentID = meta.FirstParent()
		}
	}
	e.recordDriveEcho(rec.LastSynced.DriveFileID, rec.LastSynced.MD5)
	moved, err := e.drive.MoveRenameFile(ctx, rec.LastSynced.DriveFileID, newParentID, oldParentID, newName)
	if err != nil {
		e.handleIOError(err, "MoveRenameFile on local rename")
		e.enqueue(oldPath, PriorityHigh, "rename-fallback", 0)
		e.enqueue(newPath, PriorityHigh, "rename-fallback", 0)
		return err
	}

	rec.DriveVersions = []syncstate.DriveVersionState{driveFileToState(moved)}
	rec.UpdatedAtMs = e.now().UnixMilli()
	if err := e.cache.MigrateFilePath(ctx, oldPath, newPath, rec); err != nil {
		// Drive has the new name but the DB doesn't: resolve both paths, as the
		// other fallbacks do (this also uploads an edit the rename overtook).
		e.enqueue(oldPath, PriorityHigh, "rename-fallback", 0)
		e.enqueue(newPath, PriorityHigh, "rename-fallback", 0)
		return err
	}
	e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.Renamed++ })
	e.log(settings.LogInfo, "Mirrored local rename to Drive", oldPath+" -> "+newPath)
	if editPending {
		e.enqueue(newPath, PriorityHigh, "rename-content", 0)
	}
	return nil
}

func (e *Engine) handleLocalFolderRename(ctx context.Context, oldDir, newDir string) error {
	descendants := e.cache.ListDescendantFiles(oldDir)
	for _, rec := range descendants {
		suffix := strings.TrimPrefix(rec.Path, oldDir)
		newPath := normalizeRelPath(newDir + suffix)
		if err := e.handleLocalFileRename(ctx, rec.Path, newPath, false); err != nil {
			e.log(settings.LogWarning, "Folder rename child fallback queued", rec.Path)
		}
	}
	return nil
}

// StartupLocalDiff compares Obsidian's in-memory vault.getFiles() stats against
// Cache on startup, matching offline renames and queuing changed paths at High priority.
func (e *Engine) StartupLocalDiff(ctx context.Context) error {
	stats, err := e.vault.ListAllStats(ctx)
	if err != nil {
		return err
	}
	cfgDir := e.vault.ConfigDir()
	present := make(map[string]LocalStat, len(stats))
	for _, st := range stats {
		if st.IsFolder {
			continue
		}
		p := normalizeRelPath(st.Path)
		if isExcludedPath(p, cfgDir) {
			continue
		}
		st.Path = p
		present[p] = st
	}

	cached := e.cache.ListFiles()
	cachedMap := make(map[string]syncstate.FileRecord, len(cached))
	var vanished []syncstate.FileRecord
	for _, rec := range cached {
		cachedMap[rec.Path] = rec
		if _, ok := present[rec.Path]; !ok && rec.Local != nil {
			vanished = append(vanished, rec)
		}
	}

	var newFiles []LocalStat
	for p, st := range present {
		rec, ok := cachedMap[p]
		if !ok || rec.Local == nil {
			newFiles = append(newFiles, st)
			continue
		}
		if rec.Local.Size != st.Size || rec.Local.MtimeMs != st.MTimeMs {
			e.enqueue(p, PriorityHigh, "startup-diff", 0)
		}
	}

	// Offline rename correlation between vanished cached files and newly seen files.
	matchedVanished := make(map[string]bool)
	matchedNew := make(map[string]bool)
	if len(vanished) > 0 && len(newFiles) > 0 {
		for _, nf := range newFiles {
			var sizeMatches []syncstate.FileRecord
			for _, v := range vanished {
				if !matchedVanished[v.Path] && v.Local != nil && v.Local.Size == nf.Size {
					sizeMatches = append(sizeMatches, v)
				}
			}
			if len(sizeMatches) == 0 {
				continue
			}
			data, _, readErr := e.vault.ReadBytes(ctx, nf.Path)
			if readErr != nil {
				continue
			}
			shaHex, md5Hex := computeHashes(data)
			for _, v := range sizeMatches {
				if hashesMatch(v.Local.SHA256, v.Local.MD5, shaHex, md5Hex) {
					matchedVanished[v.Path] = true
					matchedNew[nf.Path] = true
					// Queued, not run here: Start must not wait on Drive.
					e.enqueueAction(SyncTask{Kind: TaskLocalRename, OldPath: v.Path, Path: nf.Path, Source: "startup-rename", EnqueuedAt: e.now()})
					break
				}
			}
		}
	}

	for _, nf := range newFiles {
		if !matchedNew[nf.Path] {
			e.enqueue(nf.Path, PriorityHigh, "startup-new", 0)
		}
	}
	var gone []string
	for _, v := range vanished {
		if !matchedVanished[v.Path] && isGuardCandidate(v) {
			gone = append(gone, v.Path)
		}
	}
	e.guardMassMissing(ctx, guardSourceStartup, gone)
	for _, v := range vanished {
		if !matchedVanished[v.Path] {
			e.enqueue(v.Path, PriorityHigh, "startup-missing", 0)
		}
	}
	return nil
}
