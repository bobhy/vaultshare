package syncengine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/merge"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

var errLocalChangedDuringPull = errors.New("syncengine: local file changed during Drive download")

// errSyncRootTrashed blocks uploads while the Drive sync folder is in the Drive trash.
var errSyncRootTrashed = errors.New("the VaultShare folder in Google Drive is in the Drive trash; restore it in Google Drive to resume uploads")

// localSnapshot is the local file as the resolver last saw it: absent, or present
// with these hashes. A pull overwrites the local file only while it still matches.
type localSnapshot struct {
	present bool
	sha     string
	md5     string
}

// pullOptions configures pullDriveFile.
type pullOptions struct {
	// isNew marks the first download of a file the vault doesn't have yet (logging).
	isNew bool
	// local is what the local file must still be, after the editor flushes, for the
	// download to be written. Every pull checks it, including resolutions that
	// deliberately replace local content, so keystrokes typed while the Drive
	// version downloads are never overwritten.
	local localSnapshot
}

// hasMissingConflict reports whether rec is flagged ConflictMissing. Such a path
// waits for the user: the resolver never trashes it automatically on either side,
// even if a later resolve would otherwise confirm the deletion.
func hasMissingConflict(rec syncstate.FileRecord) bool {
	return rec.Conflict != nil && rec.Conflict.Kind == syncstate.ConflictMissing
}

// retryIfLocalChanged turns errLocalChangedDuringPull into a high-priority retry
// of relPath, so the next resolve sees the fresh local edit, and passes any other
// error through.
func (e *Engine) retryIfLocalChanged(relPath, source string, err error) error {
	if !errors.Is(err, errLocalChangedDuringPull) {
		return err
	}
	e.log(settings.LogInfo, "Local file changed during sync; retrying", relPath)
	e.enqueue(relPath, PriorityHigh, source, 0)
	return nil
}

func (e *Engine) resolvePath(ctx context.Context, relPath string) error {
	relPath = normalizeRelPath(relPath)
	if isExcludedPath(relPath, e.vault.ConfigDir()) {
		return nil
	}
	return e.withPathLock(ctx, relPath, func() error {
		return e.resolvePathLocked(ctx, relPath)
	})
}

func (e *Engine) resolvePathLocked(ctx context.Context, relPath string) error {

	rootID := e.cache.SyncRoot().RootFolderID
	if rootID == "" {
		return errors.New("sync root folder not initialized")
	}

	// Phase 1: Parallel metadata gather (zero open-file lock).
	checkStarted := e.now()
	var (
		localStat  LocalStat
		localFound bool
		localErr   error
		driveFiles []gdrive.DriveFile
		driveErr   error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		localStat, localFound, localErr = e.vault.Stat(ctx, relPath)
	}()
	go func() {
		defer wg.Done()
		driveFiles, driveErr = e.liveDriveFilesAtPath(ctx, rootID, relPath)
	}()
	wg.Wait()

	if localErr != nil {
		return localErr
	}
	if driveErr != nil {
		return driveErr
	}

	rec, hasRec := e.cache.GetFile(relPath)
	if !hasRec {
		rec = syncstate.FileRecord{Path: relPath}
	}
	if localFound {
		e.clearInSessionDeleteBefore(relPath, checkStarted)
	}

	// Fast-path exit when both sides match LastSynced (including unchanged
	// ConflictMarkers files, whose markers remain flagged until edited).
	if rec.LastSynced != nil && localFound && len(driveFiles) == 1 {
		df := driveFiles[0]
		if !df.Trashed &&
			localStat.Size == rec.LastSynced.Size &&
			localStat.MTimeMs == rec.LastSynced.LocalMtimeMs &&
			df.ID == rec.LastSynced.DriveFileID &&
			df.HeadRevisionID == rec.LastSynced.LastSyncedRevisionID &&
			df.ModifiedTime == rec.LastSynced.DriveModifiedTime &&
			(rec.Conflict == nil || rec.Conflict.Kind == syncstate.ConflictMarkers) {
			return nil
		}
	}

	// Sole authority for state-discrepancy logging (evaluated exclusively under pathLock
	// with freshly fetched Vault, Drive, and Sync State DB metadata).
	if len(driveFiles) > 1 {
		// C4, and C9 (a rename or move onto a path another client occupies), both
		// end here as duplicates at one path; §8 handles them alike.
		e.log(settings.LogWarning, "Duplicate Drive files at path", relPath)
	}
	if localFound && rec.LastSynced != nil && localStat.MTimeMs < rec.LastSynced.LocalMtimeMs {
		e.log(settings.LogWarning, "Local file older than last synced state",
			fmt.Sprintf("%s (disk=%d db=%d)", relPath, localStat.MTimeMs, rec.LastSynced.LocalMtimeMs))
	}

	var localData []byte
	var localSHA, localMD5 string
	if localFound {
		var err error
		localData, localStat, err = e.vault.ReadBytes(ctx, relPath)
		if err != nil {
			return err
		}
		localSHA, localMD5 = computeHashes(localData)
	}

	// Phase 2: Presence & change classification.
	driveStates := make([]syncstate.DriveVersionState, 0, len(driveFiles))
	for _, df := range driveFiles {
		driveStates = append(driveStates, driveFileToState(df))
	}

	// Case 1: Absent on both sides -> clean up stale record.
	if !localFound && len(driveFiles) == 0 {
		e.consumeInSessionDelete(relPath)
		if !hasRec {
			return nil
		}
		if err := e.cache.DeleteFile(ctx, relPath); err != nil {
			return err
		}
		// This may have been the last record in a deleted folder.
		dir, _ := splitParentAndName(relPath)
		e.enqueueFolderTrashCheck(dir, "stale-record-parent")
		return nil
	}

	// Case 2: Only local exists.
	if localFound && len(driveFiles) == 0 {
		if rec.LastSynced == nil {
			policy, delUnmatched, delConfirmed := e.activeInitialPolicy(relPath, rec, true, localStat)
			if policy == syncstate.InitialPolicyPreferDrive && delUnmatched {
				if !delConfirmed {
					return nil
				}
				if err := e.trashLocal(ctx, relPath); err != nil {
					return err
				}
				_ = e.cache.DeleteFile(ctx, relPath)
				e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.Trashed++ })
				e.log(settings.LogInfo, "Moved local-only initial sync file to trash", relPath)
				return nil
			}
			return e.pushNewLocalFile(ctx, rootID, relPath, localStat, localData, localSHA, localMD5)
		}
		// The previously synced Drive file is no longer at this path. A trash (the
		// file's own trashed flag, which includes a trashed parent, even the sync
		// folder itself) is trusted and mirrored; a Drive 404 never is.
		localChanged := !localMatchesBaseline(localStat, localSHA, localMD5, rec.LastSynced)
		fate, lastMeta, fateErr := e.driveFileFate(ctx, rec.LastSynced.DriveFileID)
		if fateErr != nil {
			e.handleIOError(fateErr, "check Drive trash "+relPath)
			return fateErr
		}
		held := hasMissingConflict(rec)
		// A trash made by a client that hadn't seen the latest content is stale
		// (C6): hold it for review instead of mirroring it.
		staleTrash := fate == driveFateTrashed && isStaleTrash(lastMeta)
		if fate == driveFateTrashed && !localChanged && !held && !staleTrash {
			if err := e.trashLocal(ctx, relPath); err != nil {
				return err
			}
			_ = e.cache.DeleteFile(ctx, relPath)
			e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.Trashed++ })
			e.log(settings.LogInfo, "Mirrored Drive trash locally", relPath)
			return nil
		}
		var candidates []syncstate.DriveVersionState
		var summary string
		switch fate {
		case driveFateTrashed:
			// Offer the trashed Drive version so the user can restore it.
			trashed := driveFileToState(lastMeta)
			trashed.Trashed = true
			candidates = []syncstate.DriveVersionState{trashed}
			switch {
			case localChanged:
				summary = "Drive copy was trashed after a local edit"
			case staleTrash:
				summary = "Drive copy was trashed on a device that hadn't seen its latest version; deletion held for review"
			default:
				summary = "Drive copy was trashed; deletion held for review"
			}
		case driveFateMissing:
			summary = "Drive file not found: it was permanently deleted, access was lost, or a different Google account is signed in"
		default:
			summary = "Drive file is no longer at this path"
		}
		return e.flagMissingConflict(ctx, &rec, &localStat, localSHA, localMD5, candidates, summary)
	}

	// Case 3: Only Drive exists (1 or N versions).
	if !localFound && len(driveFiles) > 0 {
		if rec.LastSynced == nil {
			policy, delUnmatched, delConfirmed := e.activeInitialPolicy(relPath, rec, false, LocalStat{})
			if policy == syncstate.InitialPolicyPreferLocal && delUnmatched {
				if !delConfirmed {
					return nil
				}
				ids := make([]string, len(driveFiles))
				for i, df := range driveFiles {
					ids[i] = df.ID
				}
				if err := e.trashDriveIDs(ctx, ids); err != nil {
					e.handleIOError(err, "TrashFile initial unmatched "+relPath)
					return err
				}
				_ = e.cache.DeleteFile(ctx, relPath)
				e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.Trashed++ })
				e.log(settings.LogInfo, "Moved Drive-only initial sync file to trash", relPath)
				parentDir, _ := splitParentAndName(relPath)
				e.enqueueFolderTrashCheck(parentDir, "trash-empty-parent")
				return nil
			}
			if len(driveFiles) == 1 {
				return e.pullNewDriveFile(ctx, relPath, driveFiles[0])
			}
			// Duplicate Drive files exist with no local copy: run N-version resolution.
			return e.resolveConflictVersions(ctx, rootID, relPath, &rec, false, LocalStat{}, nil, "", "", driveFiles, mergeBase{})
		}
		driveChanged := len(driveFiles) > 1 || !driveMatchesBaseline(driveFiles[0], rec.LastSynced)
		// Peeks at the delete mark rather than consuming it: if the Drive trash
		// below fails, the retry still needs this confirmation.
		localConfirmedTrash := e.localDeleteConfirmed(ctx, relPath, rec.LastSynced.Size)
		if localConfirmedTrash && !driveChanged && !hasMissingConflict(rec) {
			e.recordDriveEcho(driveFiles[0].ID, "")
			if err := e.drive.TrashFile(ctx, driveFiles[0].ID, e.stamp(driveFiles[0].HeadRevisionID)); err != nil {
				e.handleIOError(err, "TrashFile "+relPath)
				return err
			}
			e.consumeInSessionDelete(relPath)
			_ = e.cache.DeleteFile(ctx, relPath)
			e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.Trashed++ })
			e.log(settings.LogInfo, "Mirrored local trash to Drive", relPath)
			parentDir, _ := splitParentAndName(relPath)
			e.enqueueFolderTrashCheck(parentDir, "trash-empty-parent")
			return nil
		}
		summary := "Local file missing or modify-vs-delete conflict"
		if localConfirmedTrash && !driveChanged {
			summary = "Local file was deleted; deletion held for review"
		}
		e.consumeInSessionDelete(relPath)
		return e.flagMissingConflict(ctx, &rec, nil, "", "", driveStates, summary)
	}

	// Case 4: Both sides exist. Check if all versions are identical.
	if len(driveFiles) == 1 && versionsIdentical(localStat, localSHA, localMD5, driveFiles[0]) {
		return e.saveSyncedRecord(ctx, relPath, localStat, localData, localSHA, localMD5, driveFiles[0])
	}

	// Active initial sync policy ("preferDrive" / "preferLocal") for untouched pre-start files.
	if policy, _, _ := e.activeInitialPolicy(relPath, rec, true, localStat); policy != "" && policy != syncstate.InitialPolicyMerge {
		switch policy {
		case syncstate.InitialPolicyPreferDrive:
			if len(driveFiles) == 1 {
				local := localSnapshot{present: true, sha: localSHA, md5: localMD5}
				if err := e.pullExistingDriveFile(ctx, relPath, driveFiles[0], local); err != nil {
					return e.retryIfLocalChanged(relPath, "pull-retry", err)
				}
				e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.KeptDrive++ })
				return nil
			}
		case syncstate.InitialPolicyPreferLocal:
			return e.resolveKeepLocal(ctx, rootID, relPath, localStat, localData, localSHA, localMD5, driveFiles)
		}
	}

	// Lost-write check (§7, C3): this client wrote the baseline, and the Drive
	// head is based on another revision. If the write was lost, it is resolved
	// like a concurrent edit (C1), merging against the revision the write started
	// from so its edits count as edits.
	if len(driveFiles) == 1 && e.lostWriteSuspect(rec, driveFiles[0]) {
		lost, err := e.writeWasLost(ctx, relPath, rec, driveFiles[0])
		if err != nil {
			return err
		}
		if lost {
			e.log(settings.LogInfo, "Another device's upload replaced this device's edit; resolving it like a concurrent edit", relPath)
			return e.resolveConflictVersions(ctx, rootID, relPath, &rec, true, localStat, localData, localSHA, localMD5, driveFiles, mergeBase{rev: rec.LastSynced.Write.Base, set: true})
		}
	}

	// Single-sided change fast paths when LastSynced exists and there are no Drive duplicates.
	if rec.LastSynced != nil && len(driveFiles) == 1 {
		localChanged := !localMatchesBaseline(localStat, localSHA, localMD5, rec.LastSynced)
		driveChanged := !driveMatchesBaseline(driveFiles[0], rec.LastSynced)
		switch {
		case localChanged && !driveChanged:
			_, err := e.pushExistingLocalFile(ctx, relPath, driveFiles[0].ID, driveFiles[0].HeadRevisionID, "", localStat, localData, localSHA, localMD5)
			return err
		case !localChanged && driveChanged:
			err := e.pullDriveFile(ctx, relPath, driveFiles[0], pullOptions{
				local: localSnapshot{present: true, sha: localSHA, md5: localMD5},
			})
			return e.retryIfLocalChanged(relPath, "pull-retry", err)
		}
	}

	return e.resolveConflictVersions(ctx, rootID, relPath, &rec, true, localStat, localData, localSHA, localMD5, driveFiles, mergeBase{})
}

// mergeBase overrides the base revision of a three-way merge. The zero value
// means the baseline revision; a lost write (C3) sets the revision the write
// started from.
type mergeBase struct {
	rev string
	set bool
}

// parentIDsForDir returns the Drive folder IDs a file in vault folder dir can live
// in: the sync root for the vault root, else every cached non-trashed folder at dir.
func (e *Engine) parentIDsForDir(rootID, dir string) []string {
	if dir == "" {
		return []string{rootID}
	}
	var parentIDs []string
	for _, f := range e.cache.GetFoldersByPath(dir) {
		if !f.Trashed {
			parentIDs = append(parentIDs, f.DriveFolderID)
		}
	}
	return parentIDs
}

func (e *Engine) findDriveFilesAtPath(ctx context.Context, rootID, relPath string) ([]gdrive.DriveFile, error) {
	dir, name := splitParentAndName(relPath)
	parentIDs := e.parentIDsForDir(rootID, dir)
	if len(parentIDs) == 0 {
		segments := strings.Split(dir, "/")
		startIdx := 0
		curPath := ""
		parentIDs = []string{rootID}
		for i := len(segments) - 1; i >= 1; i-- {
			prefix := strings.Join(segments[:i], "/")
			if pids := e.parentIDsForDir(rootID, prefix); len(pids) > 0 {
				parentIDs = pids
				startIdx = i
				curPath = prefix
				break
			}
		}
		var discovered []syncstate.FolderRecord
		for _, seg := range segments[startIdx:] {
			if curPath == "" {
				curPath = seg
			} else {
				curPath = curPath + "/" + seg
			}
			var nextParentIDs []string
			seen := make(map[string]bool)
			for _, pid := range parentIDs {
				childFolders, _, err := e.drive.ListChildren(ctx, pid)
				if gdrive.IsNotFound(err) {
					continue
				}
				if err != nil {
					return nil, err
				}
				for _, fld := range childFolders {
					if fld.Trashed || fld.Name != seg {
						continue
					}
					discovered = append(discovered, syncstate.FolderRecord{
						DriveFolderID: fld.ID,
						ParentID:      pid,
						Name:          fld.Name,
						Path:          curPath,
						ModifiedTime:  fld.ModifiedTime,
					})
					if !seen[fld.ID] {
						seen[fld.ID] = true
						nextParentIDs = append(nextParentIDs, fld.ID)
					}
				}
			}
			if len(nextParentIDs) == 0 {
				if len(discovered) > 0 {
					_ = e.cache.PutFolders(ctx, discovered)
				}
				return nil, nil
			}
			parentIDs = nextParentIDs
		}
		if len(discovered) > 0 {
			_ = e.cache.PutFolders(ctx, discovered)
		}
	}
	return e.drive.FindInParents(ctx, parentIDs, name)
}

// liveDriveFilesAtPath is findDriveFilesAtPath that also reports a lookup error
// through handleIOError.
func (e *Engine) liveDriveFilesAtPath(ctx context.Context, rootID, relPath string) ([]gdrive.DriveFile, error) {
	files, err := e.findDriveFilesAtPath(ctx, rootID, relPath)
	if err != nil {
		e.handleIOError(err, "FindByPath "+relPath)
	}
	return files, err
}

// isLiveAtPath reports, from meta alone, whether a Drive file is a live (not
// trashed) copy of relPath: right name, inside one of the path's folders. Use it
// instead of a search right after changing a file, since search results can lag.
func (e *Engine) isLiveAtPath(meta gdrive.DriveFile, rootID, relPath string) bool {
	dir, name := splitParentAndName(relPath)
	return !meta.Trashed && meta.Name == name && slices.Contains(e.parentIDsForDir(rootID, dir), meta.FirstParent())
}

// driveFate classifies what happened to a previously synced Drive file that is no
// longer at its path.
type driveFate int

const (
	// driveFateLive means the file exists and isn't trashed (it may have moved).
	driveFateLive driveFate = iota
	// driveFateTrashed means Drive reports the file trashed (its flag includes
	// trash inherited from a parent folder), which confirms a deletion.
	driveFateTrashed
	// driveFateMissing means Drive can't see the file or an ancestor folder: it was
	// purged, access was lost, or a different account is signed in. This is never
	// treated as a confirmed deletion.
	driveFateMissing
)

// driveFileFate looks up driveFileID; meta is its metadata whenever Drive can see
// it. Only the file's own trashed flag confirms a trash: Drive sets it for trash
// inherited from any parent, so an ancestor marked trashed in the cache while the
// file isn't can only be stale. The ancestor walk only detects an ancestor Drive
// can no longer see.
func (e *Engine) driveFileFate(ctx context.Context, driveFileID string) (fate driveFate, meta gdrive.DriveFile, err error) {
	if driveFileID == "" {
		return driveFateMissing, gdrive.DriveFile{}, nil
	}
	meta, found, err := e.drive.GetFileMeta(ctx, driveFileID)
	if err != nil {
		return driveFateLive, gdrive.DriveFile{}, err
	}
	if !found {
		return driveFateMissing, gdrive.DriveFile{}, nil
	}
	if meta.Trashed {
		return driveFateTrashed, meta, nil
	}
	rootID := e.cache.SyncRoot().RootFolderID
	parentID := meta.FirstParent()
	for hops := 0; hops < 64 && parentID != "" && parentID != rootID; hops++ {
		if fld, ok := e.cache.GetFolder(parentID); ok && fld.ParentID != "" {
			parentID = fld.ParentID
			continue
		}
		pm, pFound, pErr := e.drive.GetFileMeta(ctx, parentID)
		if pErr != nil {
			return driveFateLive, meta, pErr
		}
		if !pFound {
			return driveFateMissing, meta, nil
		}
		parentID = pm.FirstParent()
	}
	return driveFateLive, meta, nil
}

// localDeleteConfirmed reports whether a trash signal confirms that the local
// copy of relPath was deleted: an in-session delete mark (peeked, not consumed) or
// a copy in Obsidian's trash of the synced size. The resolver and the
// mass-deletion guard share it, so they agree on what counts as a trash.
func (e *Engine) localDeleteConfirmed(ctx context.Context, relPath string, size int64) bool {
	if e.hasInSessionDelete(relPath) {
		return true
	}
	inTrash, err := e.vault.ExistsInTrash(ctx, relPath, size)
	return err == nil && inTrash
}

func (e *Engine) activeInitialPolicy(relPath string, rec syncstate.FileRecord, localFound bool, localStat LocalStat) (policy string, deleteUnmatched, deleteConfirmed bool) {
	sess := e.cache.Session()
	if sess.State != syncstate.SessionStateRunning || rec.LastSynced != nil || e.isPostStartLocal(relPath) {
		return "", false, false
	}
	if localFound && sess.Policy == syncstate.InitialPolicyPreferDrive && sess.StartedAtMs > 0 && localStat.MTimeMs >= sess.StartedAtMs {
		return "", false, false
	}
	return sess.Policy, sess.DeleteUnmatched, sess.DeleteUnmatchedConfirmed
}

const (
	// binaryCreateStabilityWindow is how recent a newly created non-text file's
	// mtime must be before we probe it for ongoing writes. Older files (for
	// example during an initial sync of an existing vault) upload immediately.
	binaryCreateStabilityWindow = 2 * time.Second
	// binaryCreateStabilityDelay is how long we wait between the initial stat
	// and re-stat to confirm a freshly created non-text file stopped changing.
	binaryCreateStabilityDelay = 500 * time.Millisecond
)

// waitForStableBinaryCreate probes a freshly created non-text file's size and
// mtime across binaryCreateStabilityDelay before uploading, so partial copies
// or exports are not uploaded mid-write. It returns stable=false (without error)
// when the file vanished or was re-enqueued because it is still changing.
func (e *Engine) waitForStableBinaryCreate(ctx context.Context, relPath string, st LocalStat) (bool, error) {
	ageMs := e.now().UnixMilli() - st.MTimeMs
	if ageMs < 0 || ageMs >= binaryCreateStabilityWindow.Milliseconds() {
		return true, nil
	}
	timer := time.NewTimer(binaryCreateStabilityDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-timer.C:
	}
	after, found, err := e.vault.Stat(ctx, relPath)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	if after.Size != st.Size || after.MTimeMs != st.MTimeMs {
		e.log(settings.LogInfo, "New non-text file still changing; deferring upload", relPath)
		e.enqueue(relPath, PriorityHigh, "binary-stability-retry", 0)
		return false, nil
	}
	return true, nil
}

func (e *Engine) pushNewLocalFile(
	ctx context.Context,
	rootID, relPath string,
	st LocalStat,
	data []byte,
	shaHex, md5Hex string,
) error {
	if !merge.IsTextMergePath(relPath) {
		stable, err := e.waitForStableBinaryCreate(ctx, relPath, st)
		if err != nil {
			return err
		}
		if !stable {
			return nil
		}
	}
	// Ask Drive each time rather than trust a cached flag: a file created inside a
	// trashed sync folder is itself trashed, and the next resolve would then
	// delete the local copy. A missing folder pauses sync instead.
	switch state, err := e.checkSyncRoot(ctx); {
	case err != nil:
		return err
	case state == syncRootIsTrashed:
		return errSyncRootTrashed
	}
	dir, name := splitParentAndName(relPath)
	parentID := rootID
	if dir != "" {
		var created []syncstate.FolderRecord
		var err error
		parentID, created, err = e.drive.EnsureFolderPath(ctx, rootID, dir)
		if err != nil {
			e.handleIOError(err, "EnsureFolderPath "+dir)
			return err
		}
		if len(created) > 0 {
			_ = e.cache.PutFolders(ctx, created)
		}
	}

	mimeType := gdrive.ContentMimeType(name)
	created, err := e.drive.CreateFile(ctx, parentID, name, mimeType, st.MTimeMs, data, e.stamp(""))
	if err != nil {
		if errors.Is(err, gdrive.ErrAlreadyExists) {
			e.log(settings.LogInfo, "Drive file already exists; retrying sync", relPath)
			e.enqueue(relPath, PriorityHigh, "create-exists-retry", 0)
			return nil
		}
		e.handleIOError(err, "CreateFile "+relPath)
		return err
	}
	if created.Trashed {
		// TODO(C10): a write into a folder another client trashed or moved out of
		// the root (dev-docs/sync-engine-design.md §8). Interim: log it; the next
		// resolve sees the file trashed and handles it as today.
		e.log(settings.LogWarning, "Uploaded into a Drive folder that another device trashed", relPath)
	}
	e.recordDriveEcho(created.ID, md5Hex)
	e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.Pushed++ })
	e.log(settings.LogInfo, "Uploaded new file to Drive", relPath)
	return e.saveSyncedRecord(ctx, relPath, st, data, shaHex, md5Hex, created)
}

// pushExistingLocalFile uploads local content into driveFileID. When
// expectedHeadRev is set and the Drive file has moved on, vanished, or been
// trashed, it re-enqueues the path instead and reports pushed=false, so callers
// skip follow-up steps such as trashing duplicates. When stampBase is non-empty,
// it stamps the upload as overriding that Drive head revision (used by conflict
// resolution); otherwise it uses the path's synced baseline revision.
func (e *Engine) pushExistingLocalFile(
	ctx context.Context,
	relPath, driveFileID, expectedHeadRev, stampBase string,
	st LocalStat,
	data []byte,
	shaHex, md5Hex string,
) (pushed bool, err error) {
	if expectedHeadRev != "" {
		meta, found, metaErr := e.drive.GetFileMeta(ctx, driveFileID)
		if metaErr != nil {
			e.handleIOError(metaErr, "GetFileMeta pre-upload "+relPath)
			return false, metaErr
		}
		if !found || meta.Trashed || (meta.HeadRevisionID != "" && meta.HeadRevisionID != expectedHeadRev) {
			e.log(settings.LogInfo, "Drive file changed before upload; retrying sync", relPath)
			e.enqueue(relPath, PriorityHigh, "push-retry", 0)
			return false, nil
		}
		// Never upload content Drive already has: re-baseline instead, so two
		// clients reaching the same content don't keep uploading it (§7).
		if strings.EqualFold(meta.MD5Checksum, md5Hex) {
			return true, e.saveSyncedRecord(ctx, relPath, st, data, shaHex, md5Hex, meta)
		}
	}

	mimeType := gdrive.ContentMimeType(relPath)
	stamp := e.baselineStamp(relPath)
	if stampBase != "" {
		stamp = e.stamp(stampBase)
	}
	e.recordDriveEcho(driveFileID, md5Hex)
	updated, err := e.drive.UpdateFile(ctx, driveFileID, mimeType, st.MTimeMs, data, stamp)
	if err != nil {
		e.handleIOError(err, "UpdateFile "+relPath)
		return false, err
	}
	e.recordDriveEcho(updated.ID, md5Hex)
	e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.Pushed++ })
	e.log(settings.LogInfo, "Pushed local edit to Drive", relPath)
	return true, e.saveSyncedRecord(ctx, relPath, st, data, shaHex, md5Hex, updated)
}

func (e *Engine) pullNewDriveFile(ctx context.Context, relPath string, df gdrive.DriveFile) error {
	err := e.pullDriveFile(ctx, relPath, df, pullOptions{isNew: true})
	return e.retryIfLocalChanged(relPath, "pull-retry", err)
}

// pullExistingDriveFile replaces the local file with df's content, provided the
// local file still matches local (what the resolver classified).
func (e *Engine) pullExistingDriveFile(ctx context.Context, relPath string, df gdrive.DriveFile, local localSnapshot) error {
	return e.pullDriveFile(ctx, relPath, df, pullOptions{local: local})
}

func (e *Engine) pullDriveFile(ctx context.Context, relPath string, df gdrive.DriveFile, opts pullOptions) error {
	// Download Drive bytes BEFORE acquiring open-file lock.
	data, err := e.drive.DownloadFile(ctx, df.ID)
	if err != nil {
		e.handleIOError(err, "DownloadFile "+relPath)
		return err
	}
	shaHex, md5Hex := computeHashes(data)

	var newStat LocalStat
	err = e.vault.WithOpenFileLock(ctx, relPath, func(lockCtx context.Context) error {
		// Re-verify local file state AFTER flushing the open editor buffer so
		// keystrokes typed during DownloadFile are never silently overwritten,
		// and a file deleted meanwhile isn't recreated.
		curBytes, _, readErr := e.vault.ReadBytes(lockCtx, relPath)
		switch {
		case !opts.local.present:
			if readErr == nil {
				return errLocalChangedDuringPull
			}
		case readErr != nil:
			return errLocalChangedDuringPull
		default:
			curSHA, curMD5 := computeHashes(curBytes)
			if !hashesMatch(curSHA, curMD5, opts.local.sha, opts.local.md5) {
				return errLocalChangedDuringPull
			}
		}

		endEcho := e.beginLocalWrite(relPath)
		var writeErr error
		newStat, writeErr = e.writeLocalContent(lockCtx, relPath, data)
		if writeErr != nil {
			endEcho(false, "", 0)
			return writeErr
		}
		endEcho(true, md5Hex, newStat.MTimeMs)
		return nil
	})
	if err != nil {
		return err
	}
	e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.Pulled++ })
	if opts.isNew {
		e.log(settings.LogInfo, "Pulled new file from Drive", relPath)
	} else {
		e.log(settings.LogInfo, "Pulled remote update from Drive", relPath)
	}
	return e.saveSyncedRecord(ctx, relPath, newStat, data, shaHex, md5Hex, df)
}

func (e *Engine) writeLocalContent(ctx context.Context, relPath string, data []byte) (LocalStat, error) {
	if merge.IsTextMergePath(relPath) {
		return e.vault.WriteText(ctx, relPath, string(data))
	}
	return e.vault.WriteBytes(ctx, relPath, data)
}

func (e *Engine) resolveConflictVersions(
	ctx context.Context,
	rootID, relPath string,
	rec *syncstate.FileRecord,
	hasLocal bool,
	localStat LocalStat,
	localData []byte,
	localSHA, localMD5 string,
	driveFiles []gdrive.DriveFile,
	base mergeBase,
) error {
	cfg := e.getSettings()
	rules := settings.NormalizeSyncResolution(cfg.SyncResolution)

	for _, rule := range rules {
		switch rule {
		case settings.ResolutionMerge:
			if !merge.IsTextMergePath(relPath) {
				continue
			}
			handled, err := e.tryMergeConflict(ctx, rootID, relPath, rec, hasLocal, driveFiles, base)
			if err != nil {
				return err
			}
			if handled {
				return nil
			}

		case settings.ResolutionKeepNewest, settings.ResolutionKeepOldest:
			keepNewest := rule == settings.ResolutionKeepNewest
			return e.resolveByTimestamp(ctx, relPath, hasLocal, localStat, localData, localSHA, localMD5, driveFiles, keepNewest)

		case settings.ResolutionKeepLocal:
			if !hasLocal {
				continue
			}
			return e.resolveKeepLocal(ctx, rootID, relPath, localStat, localData, localSHA, localMD5, driveFiles)

		case settings.ResolutionKeepDrive:
			// Keep Drive fails/falls through when multiple Drive versions exist.
			if len(driveFiles) != 1 {
				continue
			}
			local := localSnapshot{present: hasLocal, sha: localSHA, md5: localMD5}
			if err := e.pullExistingDriveFile(ctx, relPath, driveFiles[0], local); err != nil {
				return e.retryIfLocalChanged(relPath, "pull-retry", err)
			}
			e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.KeptDrive++ })
			return nil

		case settings.ResolutionManual:
			return e.flagVersionsConflict(ctx, rec, hasLocal, localStat, localSHA, localMD5, driveFiles)
		}
	}
	return e.flagVersionsConflict(ctx, rec, hasLocal, localStat, localSHA, localMD5, driveFiles)
}

// tryMergeConflict runs the Merge rule. The local side is read fresh inside the
// open-file lock rather than taken from classification, so hasLocal only says
// whether a local file is expected to exist.
func (e *Engine) tryMergeConflict(
	ctx context.Context,
	rootID, relPath string,
	rec *syncstate.FileRecord,
	hasLocal bool,
	driveFiles []gdrive.DriveFile,
	base mergeBase,
) (bool, error) {
	style := merge.StyleForPath(relPath)

	// Pre-fetch all Drive contents + optional base revision BEFORE locking the open file.
	driveContents := make([]string, len(driveFiles))
	for i, df := range driveFiles {
		b, err := e.drive.DownloadFile(ctx, df.ID)
		if err != nil {
			e.handleIOError(err, "DownloadFile for merge "+relPath)
			return false, err
		}
		driveContents[i] = string(b)
	}

	// With several Drive files at the path (C4, C9), each device's baseline names
	// a different one of them, so a base would make devices disagree on which side
	// changed. A two-way merge depends only on the versions: every device gets the
	// same bytes (§7, Convergence).
	var baseText string
	var hasBase bool
	baseRev := base.rev
	if !base.set && rec.LastSynced != nil {
		baseRev = rec.LastSynced.LastSyncedRevisionID
	}
	if baseRev != "" && len(driveFiles) == 1 {
		baseBytes, ok, err := e.drive.DownloadRevision(ctx, rec.LastSynced.DriveFileID, baseRev)
		if err != nil {
			e.handleIOError(err, "DownloadRevision for merge "+relPath)
			return false, err
		}
		if ok {
			baseText = string(baseBytes)
			hasBase = true
		}
	}

	var mergedRes merge.ReconcileResult
	var mergedBytes []byte
	var mergedSHA, mergedMD5 string
	var postWriteStat LocalStat

	err := e.vault.WithOpenFileLock(ctx, relPath, func(lockCtx context.Context) error {
		// Re-read after the editor flush so the merge includes the latest keystrokes,
		// and re-resolve if the file vanished or appeared during the downloads.
		curLocal := ""
		freshBytes, freshStat, readErr := e.vault.ReadBytes(lockCtx, relPath)
		switch {
		case hasLocal && readErr != nil, !hasLocal && readErr == nil:
			return errLocalChangedDuringPull
		case hasLocal:
			curLocal = string(freshBytes)
			postWriteStat = freshStat
		}

		// Order doesn't matter: ReconcileVersions sorts versions by content, so
		// every client merging the same copies gets the same bytes.
		versions := make([]string, 0, len(driveContents)+1)
		if hasLocal {
			versions = append(versions, curLocal)
		}
		versions = append(versions, driveContents...)

		mergedRes = merge.ReconcileVersions(baseText, hasBase, versions, style)
		if mergedRes.Kind == "keepBoth" {
			return nil
		}
		mergedBytes = []byte(mergedRes.Content)
		mergedSHA, mergedMD5 = computeHashes(mergedBytes)
		if !hasLocal || curLocal != mergedRes.Content {
			endEcho := e.beginLocalWrite(relPath)
			var writeErr error
			postWriteStat, writeErr = e.vault.WriteText(lockCtx, relPath, mergedRes.Content)
			if writeErr != nil {
				endEcho(false, "", 0)
				return writeErr
			}
			endEcho(true, mergedMD5, postWriteStat.MTimeMs)
			return nil
		}
		return nil
	})
	if errors.Is(err, errLocalChangedDuringPull) {
		return true, e.retryIfLocalChanged(relPath, "merge-retry", err)
	}
	if err != nil {
		return false, err
	}
	if mergedRes.Kind == "keepBoth" {
		return false, nil
	}

	// Re-check the primary Drive file right before UpdateFile: if it moved on,
	// vanished, or was trashed while merging, re-resolve against fresh Drive state
	// instead of overwriting it or uploading into the trash.
	primary := pickPrimaryDriveFile(driveFiles)
	latestMeta, found, metaErr := e.drive.GetFileMeta(ctx, primary.ID)
	if metaErr != nil {
		e.handleIOError(metaErr, "GetFileMeta pre-upload "+relPath)
		return false, metaErr
	}
	if !found || latestMeta.Trashed || latestMeta.HeadRevisionID != primary.HeadRevisionID {
		e.enqueue(relPath, PriorityHigh, "merge-retry", 0)
		return true, nil
	}

	updatedDrive := latestMeta
	if !strings.EqualFold(latestMeta.MD5Checksum, mergedMD5) {
		e.recordDriveEcho(primary.ID, mergedMD5)
		// A merged upload starts from the Drive head it merged in.
		updatedDrive, err = e.drive.UpdateFile(ctx, primary.ID, gdrive.ContentMimeType(relPath), postWriteStat.MTimeMs, mergedBytes, e.stamp(primary.HeadRevisionID))
		if err != nil {
			e.handleIOError(err, "UpdateFile post-merge "+relPath)
			return false, err
		}
		e.recordDriveEcho(updatedDrive.ID, mergedMD5)
	}
	// else: the head already holds the merged content (another client merged the
	// same versions); re-baseline without uploading.

	// Trash any extra Drive duplicates folded into the merged result.
	e.trashDuplicateDriveFiles(ctx, relPath, driveFiles, primary.ID)

	var conflict *syncstate.ConflictState
	if merge.HasConflictMarkersWith(mergedRes.Content, style) {
		conflict = &syncstate.ConflictState{
			Kind:         syncstate.ConflictMarkers,
			DetectedAtMs: e.now().UnixMilli(),
			Summary:      "Merged text contains unresolved conflict markers",
		}
		e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.ManualFlagged++ })
	}
	e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.Merged++ })
	e.log(settings.LogInfo, "Merged conflicting text versions", relPath)

	_ = rootID
	return true, e.saveRecordWithConflict(ctx, relPath, postWriteStat, mergedSHA, mergedMD5, updatedDrive, conflict)
}

func (e *Engine) resolveByTimestamp(
	ctx context.Context,
	relPath string,
	hasLocal bool,
	localStat LocalStat,
	localData []byte,
	localSHA, localMD5 string,
	driveFiles []gdrive.DriveFile,
	keepNewest bool,
) error {
	bestDrive := driveFiles[0]
	bestDriveMs := parseDriveTimeMs(bestDrive.ModifiedTime)
	for _, df := range driveFiles[1:] {
		ms := parseDriveTimeMs(df.ModifiedTime)
		if (keepNewest && ms > bestDriveMs) || (!keepNewest && ms < bestDriveMs) {
			bestDrive = df
			bestDriveMs = ms
		}
	}

	localWins := false
	if hasLocal {
		if (keepNewest && localStat.MTimeMs >= bestDriveMs) || (!keepNewest && localStat.MTimeMs <= bestDriveMs) {
			localWins = true
		}
	}

	if localWins {
		primary := pickPrimaryDriveFile(driveFiles)
		pushed, err := e.pushExistingLocalFile(ctx, relPath, primary.ID, primary.HeadRevisionID, primary.HeadRevisionID, localStat, localData, localSHA, localMD5)
		if err != nil || !pushed {
			return err
		}
		e.trashDuplicateDriveFiles(ctx, relPath, driveFiles, primary.ID)
	} else {
		local := localSnapshot{present: hasLocal, sha: localSHA, md5: localMD5}
		if err := e.pullExistingDriveFile(ctx, relPath, bestDrive, local); err != nil {
			return e.retryIfLocalChanged(relPath, "pull-retry", err)
		}
		e.trashDuplicateDriveFiles(ctx, relPath, driveFiles, bestDrive.ID)
	}

	e.metrics.IncResolution(func(c *settings.ResolutionCounters) {
		if keepNewest {
			c.KeptNewer++
		} else {
			c.KeptOlder++
		}
	})
	return nil
}

func (e *Engine) resolveKeepLocal(
	ctx context.Context,
	rootID, relPath string,
	localStat LocalStat,
	localData []byte,
	localSHA, localMD5 string,
	driveFiles []gdrive.DriveFile,
) error {
	if len(driveFiles) == 0 {
		if err := e.pushNewLocalFile(ctx, rootID, relPath, localStat, localData, localSHA, localMD5); err != nil {
			return err
		}
	} else {
		primary := pickPrimaryDriveFile(driveFiles)
		pushed, err := e.pushExistingLocalFile(ctx, relPath, primary.ID, primary.HeadRevisionID, primary.HeadRevisionID, localStat, localData, localSHA, localMD5)
		if err != nil || !pushed {
			return err
		}
		e.trashDuplicateDriveFiles(ctx, relPath, driveFiles, primary.ID)
	}
	e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.KeptLocal++ })
	return nil
}

func (e *Engine) flagMissingConflict(
	ctx context.Context,
	rec *syncstate.FileRecord,
	localStat *LocalStat,
	localSHA, localMD5 string,
	driveStates []syncstate.DriveVersionState,
	summary string,
) error {
	if localStat != nil {
		rec.Local = &syncstate.LocalFileState{
			Size:    localStat.Size,
			MtimeMs: localStat.MTimeMs,
			MD5:     localMD5,
			SHA256:  localSHA,
		}
	} else {
		rec.Local = nil
	}
	rec.DriveVersions = driveStates
	// Refreshing an existing missing conflict keeps when it was first detected and
	// isn't counted as a new manual flag.
	alreadyFlagged := hasMissingConflict(*rec)
	detectedAt := e.now().UnixMilli()
	if alreadyFlagged {
		detectedAt = rec.Conflict.DetectedAtMs
	}
	rec.Conflict = &syncstate.ConflictState{
		Kind:         syncstate.ConflictMissing,
		DetectedAtMs: detectedAt,
		Summary:      summary,
	}
	rec.UpdatedAtMs = e.now().UnixMilli()
	if err := e.cache.PutFile(ctx, *rec); err != nil {
		return err
	}
	if !alreadyFlagged {
		e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.ManualFlagged++ })
	}
	e.emitGlobalStatusIfChanged()
	return nil
}

// isStaleTrash reports whether a trashed Drive file was trashed by a client
// whose last seen revision (the trash stamp's Base) isn't the file's head: that
// client trashed content it had not seen (C6).
func isStaleTrash(meta gdrive.DriveFile) bool {
	return meta.Trash != nil && meta.Trash.Base != "" && meta.Trash.Base != meta.HeadRevisionID
}

// lostWriteSuspect reports whether this client wrote the baseline revision and
// the Drive head is stamped as based on some other revision. That is the case
// for a lost write (C3), and also for ordinary sequential edits by other devices
// after this write; writeWasLost tells them apart. A head with no write stamp
// was changed outside the plugin (C14) and is synced as an ordinary change.
func (e *Engine) lostWriteSuspect(rec syncstate.FileRecord, head gdrive.DriveFile) bool {
	b := rec.LastSynced
	if b == nil || !b.AuthoredBy(e.cache.ClientID().ID) || head.HeadRevisionID == b.LastSyncedRevisionID || head.ID != b.DriveFileID {
		return false
	}
	return head.Write != nil && head.Write.Base != b.LastSyncedRevisionID
}

// writeWasLost reports whether this client's write (the baseline revision) is
// missing from head, for a lostWriteSuspect head (§7, Lost-Write Detection):
//   - Same base: head was written from the same revision this write started
//     from, so it can't contain the write. Lost, for any file type.
//   - Otherwise, text only: a three-way merge of the written revision and head,
//     with the write's own base as base, reproduces head exactly when the write
//     was included. This fetches revisions buried under later ones, so it is
//     logged as a warning.
//   - Anything that can't be decided (binary with another base, a revision Drive
//     has pruned, a write that created the file) counts as not lost: the normal
//     paths then apply.
func (e *Engine) writeWasLost(ctx context.Context, relPath string, rec syncstate.FileRecord, head gdrive.DriveFile) (bool, error) {
	b := rec.LastSynced
	if b.Write == nil || b.Write.Base == "" {
		return false, nil
	}
	if head.Write.Base == b.Write.Base {
		return true, nil
	}
	if !merge.IsTextMergePath(relPath) {
		return false, nil
	}
	e.log(settings.LogWarning, "Fetching earlier Drive revisions to check whether this device's edit survived", relPath)
	base, ok, err := e.drive.DownloadRevision(ctx, head.ID, b.Write.Base)
	if err != nil || !ok {
		e.handleRevisionErr(err, relPath)
		return false, err
	}
	written, ok, err := e.drive.DownloadRevision(ctx, head.ID, b.LastSyncedRevisionID)
	if err != nil || !ok {
		e.handleRevisionErr(err, relPath)
		return false, err
	}
	headBytes, err := e.drive.DownloadFile(ctx, head.ID)
	if err != nil {
		e.handleIOError(err, "DownloadFile for lost-write check "+relPath)
		return false, err
	}
	merged := merge.ReconcileVersions(string(base), true, []string{string(written), string(headBytes)}, merge.StyleForPath(relPath))
	return merged.Kind == "keepBoth" || merged.Content != merge.NormalizeLF(string(headBytes)), nil
}

// handleRevisionErr reports a failed revision download of the lost-write check;
// a pruned revision (err == nil) is only logged, since the check then can't decide.
func (e *Engine) handleRevisionErr(err error, relPath string) {
	if err != nil {
		e.handleIOError(err, "DownloadRevision for lost-write check "+relPath)
		return
	}
	e.log(settings.LogInfo, "An earlier Drive revision is no longer available; can't check whether this device's edit survived", relPath)
}

func (e *Engine) flagVersionsConflict(
	ctx context.Context,
	rec *syncstate.FileRecord,
	hasLocal bool,
	localStat LocalStat,
	localSHA, localMD5 string,
	driveFiles []gdrive.DriveFile,
) error {
	if hasLocal {
		rec.Local = &syncstate.LocalFileState{
			Size:    localStat.Size,
			MtimeMs: localStat.MTimeMs,
			MD5:     localMD5,
			SHA256:  localSHA,
		}
	} else {
		rec.Local = nil
	}
	rec.DriveVersions = make([]syncstate.DriveVersionState, 0, len(driveFiles))
	for _, df := range driveFiles {
		rec.DriveVersions = append(rec.DriveVersions, driveFileToState(df))
	}
	rec.Conflict = &syncstate.ConflictState{
		Kind:         syncstate.ConflictVersions,
		DetectedAtMs: e.now().UnixMilli(),
		Summary:      fmt.Sprintf("%d Drive version(s) in conflict", len(driveFiles)),
	}
	rec.UpdatedAtMs = e.now().UnixMilli()
	if err := e.cache.PutFile(ctx, *rec); err != nil {
		return err
	}
	e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.ManualFlagged++ })
	e.emitGlobalStatusIfChanged()
	return nil
}

func (e *Engine) detectMarkerConflict(relPath string, data []byte) *syncstate.ConflictState {
	if !merge.IsTextMergePath(relPath) || len(data) == 0 {
		return nil
	}
	if !merge.HasConflictMarkersWith(string(data), merge.StyleForPath(relPath)) {
		return nil
	}
	if prev, ok := e.cache.GetFile(relPath); ok && prev.Conflict != nil && prev.Conflict.Kind == syncstate.ConflictMarkers {
		copied := *prev.Conflict
		return &copied
	}
	e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.ManualFlagged++ })
	return &syncstate.ConflictState{
		Kind:         syncstate.ConflictMarkers,
		DetectedAtMs: e.now().UnixMilli(),
		Summary:      "File contains unresolved conflict markers",
	}
}

func (e *Engine) saveSyncedRecord(
	ctx context.Context,
	relPath string,
	st LocalStat,
	data []byte,
	shaHex, md5Hex string,
	df gdrive.DriveFile,
) error {
	conflict := e.detectMarkerConflict(relPath, data)
	return e.saveRecordWithConflict(ctx, relPath, st, shaHex, md5Hex, df, conflict)
}

func (e *Engine) saveRecordWithConflict(
	ctx context.Context,
	relPath string,
	st LocalStat,
	shaHex, md5Hex string,
	df gdrive.DriveFile,
	conflict *syncstate.ConflictState,
) error {
	nowMs := e.now().UnixMilli()
	rec := syncstate.FileRecord{
		Path:     relPath,
		MimeType: df.MimeType,
		LastSynced: &syncstate.SyncedBaseline{
			DriveFileID:          df.ID,
			LastSyncedRevisionID: df.HeadRevisionID,
			MD5:                  md5Hex,
			SHA256:               shaHex,
			Size:                 st.Size,
			LocalMtimeMs:         st.MTimeMs,
			DriveModifiedTime:    df.ModifiedTime,
			SyncedAtMs:           nowMs,
			// The baseline's write stamp is the head's, whoever wrote it, so this
			// client can later tell whether its own write survived (§7).
			Write: df.Write.Clone(),
		},
		Local: &syncstate.LocalFileState{
			Size:    st.Size,
			MtimeMs: st.MTimeMs,
			MD5:     md5Hex,
			SHA256:  shaHex,
		},
		DriveVersions: []syncstate.DriveVersionState{driveFileToState(df)},
		Conflict:      conflict,
		UpdatedAtMs:   nowMs,
	}
	if err := e.cache.PutFile(ctx, rec); err != nil {
		return err
	}
	e.emitGlobalStatusIfChanged()
	return nil
}

// pickPrimaryDriveFile chooses among same-path Drive files by the smallest ID
// (plain string compare), so every client picks the same one without looking at
// timestamps (§7, Convergence). The smallest ID isn't necessarily the oldest.
func pickPrimaryDriveFile(files []gdrive.DriveFile) gdrive.DriveFile {
	return slices.MinFunc(files, func(a, b gdrive.DriveFile) int { return strings.Compare(a.ID, b.ID) })
}

func versionsIdentical(st LocalStat, shaHex, md5Hex string, df gdrive.DriveFile) bool {
	if df.SHA256Checksum != "" && shaHex != "" {
		return strings.EqualFold(df.SHA256Checksum, shaHex)
	}
	if df.MD5Checksum != "" && md5Hex != "" {
		return strings.EqualFold(df.MD5Checksum, md5Hex)
	}
	return st.Size == df.ByteSize() && parseDriveTimeMs(df.ModifiedTime) == st.MTimeMs
}

func localMatchesBaseline(st LocalStat, shaHex, md5Hex string, b *syncstate.SyncedBaseline) bool {
	if b.SHA256 != "" && shaHex != "" {
		return strings.EqualFold(b.SHA256, shaHex)
	}
	if b.MD5 != "" && md5Hex != "" {
		return strings.EqualFold(b.MD5, md5Hex)
	}
	return st.Size == b.Size && st.MTimeMs == b.LocalMtimeMs
}

func driveMatchesBaseline(df gdrive.DriveFile, b *syncstate.SyncedBaseline) bool {
	if df.HeadRevisionID != "" && b.LastSyncedRevisionID != "" {
		return df.ID == b.DriveFileID && df.HeadRevisionID == b.LastSyncedRevisionID
	}
	if df.MD5Checksum != "" && b.MD5 != "" {
		return df.ID == b.DriveFileID && strings.EqualFold(df.MD5Checksum, b.MD5)
	}
	return df.ID == b.DriveFileID && df.ModifiedTime == b.DriveModifiedTime && df.ByteSize() == b.Size
}

func parseDriveTimeMs(rfc string) int64 {
	if t, err := time.Parse(time.RFC3339Nano, rfc); err == nil {
		return t.UnixMilli()
	}
	if t, err := time.Parse(time.RFC3339, rfc); err == nil {
		return t.UnixMilli()
	}
	return 0
}
