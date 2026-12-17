package syncengine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"vaultshare/go/gdrive"
	"vaultshare/go/merge"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

type scanFolderItem struct {
	folderID string
	relDir   string
}

// runFullScan is a discovery pass over the whole Drive sync root and the local
// vault, run on the system worker (so never concurrently with a poll). It
// refreshes FolderRecords and enqueues diverged or unknown paths at PriorityBulk.
//
// It is a round-robin cycle over every known Drive folder ID, sorted by ID: it
// starts at the folder the last session stopped before (SessionMeta.NextFolderID),
// records progress after each folder, wraps from the end of the list to the
// start, and stops once it is back where this session started. A short session
// therefore continues the cycle instead of starting over, and folders finished
// in an earlier session are visited again, since they may have changed since.
// Folders discovered during the cycle are added to it.
//
// Full Scan is strictly a discovery pass: it never emits unlocked per-file state
// discrepancy warnings; resolvePath (holding the exclusive per-path lock with
// fresh Vault, Drive, and Cache state) is the sole authority for file judgments.
func (e *Engine) runFullScan(ctx context.Context) error {
	if e.syncBlocked() {
		return nil
	}

	if !call(e, func(r chan bool) any { return msgFullScanBegin{reply: r} }) {
		return nil // already running
	}
	defer func() {
		call(e, func(r chan ack) any { return msgFullScanEnd{reply: r} })
		e.metrics.FinishFullScan(e.now())
		e.emitGlobalStatusIfChanged()
	}()

	// Re-check the sync-root folder with Drive on every scan (one call): a trashed or
	// missing root may not have produced a change entry of its own.
	e.setSyncRootVerified(false)
	rootID, err := e.ensureSyncRootID(ctx)
	if err != nil {
		e.handleIOError(err, "EnsureSyncRoot")
		return err
	}

	e.metrics.StartFullScan(e.now())
	meta := e.cache.Session()
	e.log(settings.LogInfo, "Full Scan started", meta.NextFolderID)
	e.emitGlobalStatusIfChanged()

	stats, err := e.vault.ListAllStats(ctx)
	if err != nil {
		e.log(settings.LogError, "Full Scan failed to list vault files", err.Error())
		return err
	}
	cfgDir := e.vault.ConfigDir()
	// Track only path presence so local-only files absent on Drive are discovered
	// without keeping a stale Go-side copy of LocalStat metadata.
	localPaths := make(map[string]bool, len(stats))
	localByDir := make(map[string][]string)
	for _, st := range stats {
		if st.IsFolder {
			continue
		}
		p := normalizeRelPath(st.Path)
		if p == "" || isExcludedPath(p, cfgDir) {
			continue
		}
		localPaths[p] = true
		dir, _ := splitParentAndName(p)
		localByDir[dir] = append(localByDir[dir], p)
	}

	totalEstimate := len(localPaths)
	scanned := 0
	e.metrics.UpdateFullScan(scanned, totalEstimate, e.now())

	order, queue := e.scanCycle(rootID, meta.NextFolderID, cfgDir)
	inOrder := make(map[string]bool, len(order))
	for _, id := range order {
		inOrder[id] = true
	}
	inQueue := maps.Clone(inOrder)

	seenDrivePaths := make(map[string]bool, len(localPaths))
	var initialDriveOnly []string
	collectDriveOnly := meta.State == syncstate.SessionStateRunning &&
		meta.Policy == syncstate.InitialPolicyPreferLocal &&
		meta.DeleteUnmatched && !meta.DeleteUnmatchedConfirmed
	// complete stays true only if every folder of the cycle was listed; the
	// local-only and orphan checks need that, since they compare against the
	// whole Drive tree.
	complete := true
	// Synced files found gone locally are held back until the cycle ends so the
	// mass-deletion guard can count them. If the cycle stops early, they're queued
	// anyway (individually; each resolves as a trusted trash or a missing file).
	var goneLocally []string
	goneLocallyQueued := false
	defer func() {
		if !goneLocallyQueued {
			for _, relPath := range goneLocally {
				e.enqueue(relPath, PriorityBulk, "fullscan", 0)
			}
		}
	}()

	for len(queue) > 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e.syncBlocked() {
			e.log(settings.LogInfo, "Full Scan paused before completion", "")
			return nil
		}
		cur := queue[0]
		queue = queue[1:]

		// The cached path may have changed since the cycle was planned (an earlier
		// listing this session, or the feed), and a folder moved out of the sync
		// root is no longer the vault's: take both from the cache now.
		if relDir, inScope := e.currentScanPath(cur.folderID, rootID, cfgDir, inOrder[cur.folderID]); !inScope {
			if f, ok := e.cache.GetFolder(cur.folderID); ok {
				e.forgetFolderSubtree(ctx, f)
			}
			e.advanceScanCursor(ctx, order, inOrder, cur.folderID)
			continue
		} else if relDir != "" || cur.folderID == rootID {
			cur.relDir = relDir
		}

		childFolders, childFiles, err := e.drive.ListChildren(ctx, cur.folderID)
		switch {
		case gdrive.IsNotFound(err):
			_ = e.cache.DeleteFolder(ctx, cur.folderID) // gone from Drive: forget it
		case err != nil && (ctx.Err() != nil || gdrive.IsAuthError(err) || errors.Is(err, gdrive.ErrOffline)):
			e.handleIOError(err, "FullScan ListChildren "+cur.relDir)
			return err // the cycle resumes at this folder next time
		case err != nil:
			// One folder that keeps failing (no access, a server error) must not
			// stop every scan: step past it, and count this cycle as incomplete.
			e.log(settings.LogWarning, "Full Scan skipped a folder it couldn't list", cur.relDir+": "+err.Error())
			complete = false
		default:
			found, err := e.processScanFolders(ctx, cur, childFolders, cfgDir)
			if err != nil {
				return err
			}
			for _, it := range found {
				if !inQueue[it.folderID] {
					inQueue[it.folderID] = true
					queue = append(queue, it)
				}
			}
			var driveOnlyHere []string
			e.processScanFiles(ctx, cur, childFiles, cfgDir, localPaths, seenDrivePaths, &goneLocally, collectDriveOnly, &driveOnlyHere, &scanned, &totalEstimate)
			initialDriveOnly = append(initialDriveOnly, driveOnlyHere...)
		}
		e.advanceScanCursor(ctx, order, inOrder, cur.folderID)
		e.metrics.UpdateFullScan(scanned, totalEstimate, e.now())
	}

	// Local files no Drive listing showed. Only a complete cycle saw every folder
	// (duplicates included), so only then is "not seen" meaningful.
	var localOnly []string
	if complete {
		for p := range localPaths {
			if !seenDrivePaths[p] {
				localOnly = append(localOnly, p)
			}
		}
		slices.Sort(localOnly)
	}

	// Synced files gone on either side go past the mass-deletion guard before any
	// is dispatched.
	gone := slices.Clone(goneLocally)
	for _, relPath := range localOnly {
		if rec, ok := e.cache.GetFile(relPath); ok && isGuardCandidate(rec) {
			gone = append(gone, relPath)
		}
	}
	enqueueNow := goneLocally
	if e.guardMassMissing(ctx, guardSourceFullScan, gone) {
		// The guard paused the engine, which stops the loop below early; queue every
		// candidate now so its conflict is refreshed after Resume sync.
		enqueueNow = gone
	}
	for _, relPath := range enqueueNow {
		e.enqueue(relPath, PriorityBulk, "fullscan", 0)
	}
	goneLocallyQueued = true

	sessNow := e.cache.Session()
	collectLocalOnly := complete && sessNow.State == syncstate.SessionStateRunning &&
		sessNow.Policy == syncstate.InitialPolicyPreferDrive &&
		sessNow.DeleteUnmatched && !sessNow.DeleteUnmatchedConfirmed

	var initialLocalOnly []string
	for _, relPath := range localOnly {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e.syncBlocked() {
			e.log(settings.LogInfo, "Full Scan paused before completion", "")
			return nil
		}
		scanned++
		if e.isPathBusy(relPath) {
			continue
		}
		st, liveFound, statErr := e.vault.Stat(ctx, relPath)
		if statErr != nil || !liveFound {
			continue
		}
		if collectLocalOnly {
			rec, hasRec := e.cache.GetFile(relPath)
			if (!hasRec || rec.LastSynced == nil) && !e.isPostStartLocal(relPath) && st.MTimeMs < sessNow.StartedAtMs {
				initialLocalOnly = append(initialLocalOnly, relPath)
				continue
			}
		}
		e.enqueue(relPath, PriorityBulk, "fullscan", 0)
		e.metrics.UpdateFullScan(scanned, max(totalEstimate, scanned), e.now())
	}

	if !complete {
		e.log(settings.LogInfo, "Full Scan finished an incomplete cycle; some folders couldn't be listed", fmt.Sprintf("scanned=%d", scanned))
		return nil
	}

	// Records found neither on Drive nor locally (the cycle saw every folder).
	for _, rec := range e.cache.ListFiles() {
		if !seenDrivePaths[rec.Path] && !localPaths[rec.Path] && !e.isPathBusy(rec.Path) {
			e.enqueue(rec.Path, PriorityBulk, "fullscan", 0)
		}
	}

	meta = e.cache.Session()
	if meta.State == syncstate.SessionStateRunning && meta.DeleteUnmatched && !meta.DeleteUnmatchedConfirmed {
		var candidates []string
		var side string
		if meta.Policy == syncstate.InitialPolicyPreferDrive {
			candidates = initialLocalOnly
			side = "local"
		} else if meta.Policy == syncstate.InitialPolicyPreferLocal {
			candidates = initialDriveOnly
			side = "drive"
		}
		slices.Sort(candidates)
		candidates = slices.Compact(candidates)
		if len(candidates) > massMissingThreshold {
			call(e, func(r chan ack) any {
				return msgSetPendingInitialDeletes{
					count:      len(candidates),
					side:       side,
					candidates: candidates,
					reply:      r,
				}
			})
			e.notice(fmt.Sprintf("VaultShare paused initial sync: %d %s-only files would be moved to trash. Review and confirm in Sync status.", len(candidates), side))
			e.log(settings.LogWarning, "Initial sync paused by mass-deletion guard", fmt.Sprintf("side=%s count=%d", side, len(candidates)))
			return nil
		}
		if len(candidates) > 0 {
			meta.DeleteUnmatchedConfirmed = true
			if err := e.cache.PutSession(ctx, meta); err != nil {
				return err
			}
			for _, relPath := range candidates {
				e.enqueue(relPath, PriorityBulk, "initial-delete", 0)
			}
		}
	}

	if meta.State == syncstate.SessionStateRunning {
		if call(e, func(r chan bool) any { return msgInitialScanCycleComplete{reply: r} }) {
			if err := e.completeInitialSession(ctx); err != nil {
				return err
			}
		}
	} else {
		meta.LastCompletedAtMs = e.now().UnixMilli()
		if err := e.cache.PutSession(ctx, meta); err != nil {
			return err
		}
	}
	e.log(settings.LogInfo, "Full Scan completed", fmt.Sprintf("scanned=%d", scanned))
	return nil
}

// scanCycle returns every known in-scope Drive folder (the sync root and its
// cached FolderRecords) sorted by ID, and the same list rotated to start at the
// first folder whose ID is not less than next: the folder this session resumes
// at (a folder gone since is simply passed over).
func (e *Engine) scanCycle(rootID, next, cfgDir string) (order []string, queue []scanFolderItem) {
	items := []scanFolderItem{{folderID: rootID, relDir: ""}}
	for _, f := range e.cache.ListFolders() {
		if f.Trashed || f.DriveFolderID == rootID || f.Path == "" || isExcludedPath(f.Path, cfgDir) {
			continue
		}
		items = append(items, scanFolderItem{folderID: f.DriveFolderID, relDir: f.Path})
	}
	slices.SortFunc(items, func(a, b scanFolderItem) int { return strings.Compare(a.folderID, b.folderID) })
	items = slices.CompactFunc(items, func(a, b scanFolderItem) bool { return a.folderID == b.folderID })
	start := 0
	if next != "" {
		start, _ = slices.BinarySearchFunc(items, next, func(it scanFolderItem, id string) int { return strings.Compare(it.folderID, id) })
		if start == len(items) {
			start = 0
		}
	}
	order = make([]string, len(items))
	for i, it := range items {
		order[i] = it.folderID
	}
	return order, append(slices.Clone(items[start:]), items[:start]...)
}

// nextInCycle is the folder after id in the sorted cycle order, wrapping to the
// first; a folder discovered this session (not in order) resumes at the next
// known ID after it.
func nextInCycle(order []string, id string) string {
	if len(order) == 0 {
		return ""
	}
	i, found := slices.BinarySearch(order, id)
	if found {
		i++
	}
	if i >= len(order) {
		i = 0
	}
	return order[i]
}

// currentScanPath returns folderID's vault path as the cache knows it now, and
// whether the folder is still inside the sync root. A folder found during this
// cycle (not planned) may be missing from the cache and keeps the path it was
// queued with: relDir is "". A planned folder missing from the cache has been
// forgotten since (its parent left the sync root, or it is gone): out of scope.
func (e *Engine) currentScanPath(folderID, rootID, cfgDir string, planned bool) (relDir string, inScope bool) {
	if folderID == rootID {
		return "", true
	}
	f, ok := e.cache.GetFolder(folderID)
	if !ok {
		return "", !planned
	}
	parentRel, inScope := e.cache.ResolveFolderPath(f.ParentID)
	if !inScope {
		return "", false
	}
	relDir = f.Name
	if parentRel != "" {
		relDir = parentRel + "/" + f.Name
	}
	return relDir, !isExcludedPath(relDir, cfgDir)
}

// advanceScanCursor records that the cycle finished folderID: the next session
// resumes at the following ID. Folders found during this cycle aren't in the
// cycle's order and leave the cursor where it is.
func (e *Engine) advanceScanCursor(ctx context.Context, order []string, inOrder map[string]bool, folderID string) {
	if !inOrder[folderID] {
		return
	}
	meta := e.cache.Session()
	meta.NextFolderID = nextInCycle(order, folderID)
	if err := e.cache.PutSession(ctx, meta); err != nil && ctx.Err() == nil {
		e.log(settings.LogWarning, "Full Scan couldn't save its progress", err.Error())
	}
}

// processScanFolders records the subfolders of cur (the canonical one of each
// same-named group in the cache) and returns every one of them to visit.
func (e *Engine) processScanFolders(
	ctx context.Context,
	cur scanFolderItem,
	childFolders []gdrive.DriveFile,
	cfgDir string,
) ([]scanFolderItem, error) {
	byName := make(map[string][]gdrive.DriveFile, len(childFolders))
	for _, fld := range childFolders {
		if fld.Trashed {
			continue
		}
		relChild := fld.Name
		if cur.relDir != "" {
			relChild = cur.relDir + "/" + fld.Name
		}
		relChild = normalizeRelPath(relChild)
		if relChild == "" || isExcludedPath(relChild, cfgDir) {
			continue
		}
		byName[relChild] = append(byName[relChild], fld)
	}

	folderRecs := make([]syncstate.FolderRecord, 0, len(byName))
	next := make([]scanFolderItem, 0, len(childFolders))
	for relChild, group := range byName {
		if len(group) > 1 {
			sort.Slice(group, func(i, j int) bool {
				return group[i].ID < group[j].ID
			})
			e.log(settings.LogWarning, "Duplicate Drive folder detected", relChild)
		}
		primary := group[0]
		folderRecs = append(folderRecs, syncstate.FolderRecord{
			DriveFolderID: primary.ID,
			ParentID:      cur.folderID,
			Name:          primary.Name,
			Path:          relChild,
			ModifiedTime:  primary.ModifiedTime,
		})
		next = append(next, scanFolderItem{folderID: primary.ID, relDir: relChild})
		for _, dup := range group[1:] {
			// Consolidate (C5): move the duplicate's contents into the canonical
			// folder, then trash it. A duplicate that can't be emptied now is still
			// scanned, and a later scan tries again.
			if !e.consolidateFolder(ctx, dup, primary, relChild) {
				next = append(next, scanFolderItem{folderID: dup.ID, relDir: relChild})
			}
		}
	}
	if len(folderRecs) > 0 {
		if err := e.cache.PutFolders(ctx, folderRecs); err != nil {
			return nil, err
		}
	}
	return next, nil
}

// consolidateFolder moves every item of the duplicate folder dup into the
// canonical folder (the smallest ID of the same-named group), then trashes the
// emptied duplicate, and reports whether it got that far. Two clients may do it
// at once: an item already moved isn't listed any more, and trashing an already
// trashed folder is harmless. Items moved into canonical that share a name with
// one already there become duplicates at one path, resolved like C4.
func (e *Engine) consolidateFolder(ctx context.Context, dup, canonical gdrive.DriveFile, relDir string) bool {
	if e.syncBlocked() {
		return false
	}
	folders, files, err := e.drive.ListChildren(ctx, dup.ID)
	if err != nil {
		e.handleIOError(err, "consolidate duplicate folder "+relDir)
		return false
	}
	var movedFolders []syncstate.FolderRecord
	for _, item := range append(folders, files...) {
		e.recordDriveEcho(item.ID, item.MD5Checksum)
		moved, err := e.drive.MoveRenameFile(ctx, item.ID, canonical.ID, dup.ID, item.Name)
		if err != nil {
			e.handleIOError(err, "move "+item.Name+" out of duplicate folder "+relDir)
			return false
		}
		if moved.MimeType == gdrive.FolderMimeType {
			movedFolders = append(movedFolders, syncstate.FolderRecord{
				DriveFolderID: moved.ID, ParentID: canonical.ID, Name: moved.Name,
				Path: relDir + "/" + moved.Name, ModifiedTime: moved.ModifiedTime,
			})
		} else if rec, ok := e.cache.GetFileByDriveID(moved.ID); ok {
			// Keep the record's Drive parent current, so a later local rename
			// doesn't mistake this move for another device's rename (C8).
			for i := range rec.DriveVersions {
				if rec.DriveVersions[i].FileID == moved.ID {
					rec.DriveVersions[i].ParentID = canonical.ID
				}
			}
			_ = e.cache.PutFile(ctx, rec)
		}
	}
	if len(movedFolders) > 0 {
		_ = e.cache.PutFolders(ctx, movedFolders)
	}
	e.recordDriveEcho(dup.ID, "")
	if err := e.drive.TrashFile(ctx, dup.ID, e.stamp("")); err != nil && !gdrive.IsNotFound(err) {
		e.handleIOError(err, "trash emptied duplicate folder "+relDir)
		return false
	}
	_ = e.cache.DeleteFolder(ctx, dup.ID)
	e.log(settings.LogInfo, "Merged a duplicate Drive folder into the canonical one", relDir)
	return true
}

func (e *Engine) processScanFiles(
	ctx context.Context,
	cur scanFolderItem,
	childFiles []gdrive.DriveFile,
	cfgDir string,
	localPaths map[string]bool,
	seenDrivePaths map[string]bool,
	goneLocally *[]string,
	collectDriveOnly bool,
	initialDriveOnly *[]string,
	scanned *int,
	totalEstimate *int,
) {
	byPath := make(map[string][]gdrive.DriveFile, len(childFiles))
	paths := make([]string, 0, len(childFiles))
	for _, f := range childFiles {
		if f.Trashed {
			continue
		}
		relPath := f.Name
		if cur.relDir != "" {
			relPath = cur.relDir + "/" + f.Name
		}
		relPath = normalizeRelPath(relPath)
		if relPath == "" || isExcludedPath(relPath, cfgDir) {
			continue
		}
		if _, exists := byPath[relPath]; !exists {
			paths = append(paths, relPath)
		}
		byPath[relPath] = append(byPath[relPath], f)
	}

	for _, relPath := range paths {
		group := byPath[relPath]
		seenDrivePaths[relPath] = true
		if !localPaths[relPath] {
			*totalEstimate++
		}
		*scanned++

		if e.isPathBusy(relPath) {
			continue
		}

		// Quick filter only: if Sync State DB, live Vault stat, and Drive entry
		// match LastSynced cleanly, skip; otherwise enqueue for locked resolvePath.
		rec, hasRec := e.cache.GetFile(relPath)
		localStat, localFound, statErr := e.vault.Stat(ctx, relPath)
		if statErr != nil {
			continue
		}
		if !localFound && hasRec && isGuardCandidate(rec) {
			*goneLocally = append(*goneLocally, relPath)
			continue
		}

		if len(group) == 1 && hasRec && rec.LastSynced != nil && rec.Conflict == nil && localFound {
			df := group[0]
			if df.ID == rec.LastSynced.DriveFileID &&
				df.HeadRevisionID == rec.LastSynced.LastSyncedRevisionID &&
				df.ModifiedTime == rec.LastSynced.DriveModifiedTime &&
				localStat.Size == rec.LastSynced.Size &&
				localStat.MTimeMs == rec.LastSynced.LocalMtimeMs {
				if merge.IsTextMergePath(relPath) {
					e.auditUnflaggedConflictMarkers(ctx, relPath)
				}
				continue
			}
		}

		if collectDriveOnly && !localFound && (!hasRec || rec.LastSynced == nil) && !e.isPostStartLocal(relPath) {
			*initialDriveOnly = append(*initialDriveOnly, relPath)
			continue
		}

		if driveDiffersFromBaseline(group, rec, hasRec) {
			e.enqueueRemote(relPath, PriorityBulk, "fullscan")
		} else {
			e.enqueue(relPath, PriorityBulk, "fullscan", 0)
		}
	}
}

// driveDiffersFromBaseline reports whether the Drive side of a path (group, its
// live Drive files) differs from the synced baseline: a file with no baseline, a
// duplicate, or a different file or head revision. Such a path goes into
// pendingRemote.
func driveDiffersFromBaseline(group []gdrive.DriveFile, rec syncstate.FileRecord, hasRec bool) bool {
	if !hasRec || rec.LastSynced == nil || len(group) != 1 {
		return true
	}
	df := group[0]
	return df.ID != rec.LastSynced.DriveFileID || df.HeadRevisionID != rec.LastSynced.LastSyncedRevisionID
}

// auditUnflaggedConflictMarkers checks an otherwise clean text file during Full
// Scan for unresolved conflict markers and flags ConflictMarkers under pathLock.
func (e *Engine) auditUnflaggedConflictMarkers(ctx context.Context, relPath string) {
	data, _, err := e.vault.ReadBytes(ctx, relPath)
	if err != nil || !merge.HasConflictMarkersWith(string(data), merge.StyleForPath(relPath)) {
		return
	}
	_ = e.withPathLock(ctx, relPath, func() error {
		rec, ok := e.cache.GetFile(relPath)
		if !ok || rec.Conflict != nil {
			return nil
		}
		freshData, _, readErr := e.vault.ReadBytes(ctx, relPath)
		if readErr != nil {
			return nil
		}
		mc := e.detectMarkerConflict(relPath, freshData)
		if mc == nil {
			return nil
		}
		rec.Conflict = mc
		rec.UpdatedAtMs = e.now().UnixMilli()
		if err := e.cache.PutFile(ctx, rec); err != nil {
			return err
		}
		e.emitGlobalStatusIfChanged()
		return nil
	})
}
