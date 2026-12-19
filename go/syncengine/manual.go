package syncengine

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"vaultshare/go/gdrive"
	"vaultshare/go/merge"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// ResolveVersionConflict applies the user's explicit choice ("local", "drive",
// "merge" or "delete") for ConflictVersions or ConflictMissing records. Deferring
// is simply not calling it: the conflict stays listed.
//
// Every choice re-reads fresh Vault and Drive state instead of trusting the record's
// candidate list, and none of them deletes anything except "delete":
//   - "local" uploads the local file into a live Drive file at the path, or creates
//     one when none is live (a trashed or vanished Drive copy is never reused).
//   - "drive" restores the chosen Drive version, untrashing it first when needed,
//     and fails (leaving the local file alone) if Drive can't find it.
//   - "merge" (text only) merges the local file with every live Drive copy.
//   - "delete" trashes the local file and every Drive copy, and keeps the record
//     (so the conflict stays listed) when any trash fails.
func (e *Engine) ResolveVersionConflict(ctx context.Context, req settings.ResolveVersionConflictRequest) error {
	relPath := normalizeRelPath(req.Path)
	if relPath == "" {
		return errors.New("path is required")
	}
	return e.withPathLock(ctx, relPath, func() error {
		return e.resolveVersionConflictLocked(ctx, relPath, req)
	})
}

func (e *Engine) resolveVersionConflictLocked(ctx context.Context, relPath string, req settings.ResolveVersionConflictRequest) error {
	rec, hasRec := e.cache.GetFile(relPath)

	switch req.Winner {
	case "local":
		if err := e.manualKeepLocal(ctx, relPath, req.DriveFileID); err != nil {
			return err
		}
		e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.KeptLocal++ })

	case "drive":
		if err := e.manualKeepDrive(ctx, relPath, rec, hasRec, req.DriveFileID); err != nil {
			return err
		}
		e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.KeptDrive++ })

	case "delete":
		if err := e.manualDeleteEverywhere(ctx, relPath); err != nil {
			return err
		}
		e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.Trashed++ })

	case "merge":
		if err := e.manualMerge(ctx, relPath, rec, hasRec); err != nil {
			return err
		}

	default:
		return fmt.Errorf("unknown conflict winner %q", req.Winner)
	}

	e.log(settings.LogInfo, "Resolved conflict manually ("+req.Winner+")", relPath)
	e.emitGlobalStatusIfChanged()
	return nil
}

// manualMerge merges the local file with every live Drive copy at the path (text
// files only), the way the Merge rule does: the result is written locally and
// uploaded, and a result with conflict markers stays flagged until they are
// removed.
func (e *Engine) manualMerge(ctx context.Context, relPath string, rec syncstate.FileRecord, hasRec bool) error {
	if !merge.IsTextMergePath(relPath) {
		return errors.New("only text files can be merged: " + relPath)
	}
	rootID, err := e.ensureSyncRootID(ctx)
	if err != nil {
		e.handleIOError(err, "EnsureSyncRoot")
		return err
	}
	live, err := e.liveDriveFilesAtPath(ctx, rootID, relPath)
	if err != nil {
		return err
	}
	if len(live) == 0 {
		return errors.New("no Drive copy to merge with: " + relPath)
	}
	if !hasRec {
		rec = syncstate.FileRecord{Path: relPath}
	}
	_, localFound, err := e.vault.Stat(ctx, relPath)
	if err != nil {
		return err
	}
	handled, err := e.tryMergeConflict(ctx, rootID, relPath, &rec, localFound, live, mergeBase{})
	if err != nil {
		return err
	}
	if !handled {
		return errors.New("these versions can't be merged automatically: " + relPath)
	}
	e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.Merged++ })
	return nil
}

// manualKeepLocal uploads the local file as the winner. It targets a Drive file
// that is live at the path now (preferring preferredID), or creates a new one when
// none is, and trashes the other live copies at the path. If the target changes
// on Drive before upload, it aborts, re-queues the path for sync, skips trashing
// duplicates, and asks the user to review the conflict again.
func (e *Engine) manualKeepLocal(ctx context.Context, relPath, preferredID string) error {
	rootID, err := e.ensureSyncRootID(ctx)
	if err != nil {
		e.handleIOError(err, "EnsureSyncRoot")
		return err
	}
	data, st, err := e.readLocalFlushed(ctx, relPath)
	if err != nil {
		return err
	}
	shaHex, md5Hex := computeHashes(data)

	live, err := e.liveDriveFilesAtPath(ctx, rootID, relPath)
	if err != nil {
		return err
	}
	if len(live) == 0 {
		return e.pushNewLocalFile(ctx, rootID, relPath, st, data, shaHex, md5Hex)
	}
	target := pickPrimaryDriveFile(live)
	if i := slices.IndexFunc(live, func(f gdrive.DriveFile) bool { return f.ID == preferredID }); i >= 0 {
		target = live[i]
	}
	pushed, err := e.pushExistingLocalFile(ctx, relPath, target.ID, target.HeadRevisionID, target.HeadRevisionID, st, data, shaHex, md5Hex)
	if err != nil {
		return err
	}
	if !pushed {
		return fmt.Errorf("%s changed on Drive while uploading the local version; review the conflict again", relPath)
	}
	e.trashDuplicateDriveFiles(ctx, relPath, live, target.ID)
	return nil
}

// manualKeepDrive makes the chosen Drive version (fileID, or the record's first
// candidate) the winner. A trashed version is untrashed first and must then be
// live at this path, judged from the metadata Drive returns rather than a search
// (which can lag). Google doesn't document untrashing a file whose parent folder
// is trashed, so that case is detected and reported rather than assumed to work;
// the untrash itself then stays done. The local file is only overwritten if it
// hasn't changed since this call began.
func (e *Engine) manualKeepDrive(ctx context.Context, relPath string, rec syncstate.FileRecord, hasRec bool, fileID string) error {
	if fileID == "" && hasRec && len(rec.DriveVersions) > 0 {
		fileID = rec.DriveVersions[0].FileID
	}
	if fileID == "" {
		return errors.New("missing Drive fileId for Drive winner")
	}
	// Snapshot first, so keystrokes typed during the Drive round trips below
	// count as a change and are never overwritten.
	snap, err := e.snapshotLocalFlushed(ctx, relPath)
	if err != nil {
		return err
	}
	meta, found, err := e.drive.GetFileMeta(ctx, fileID)
	if err != nil {
		e.handleIOError(err, "GetFileMeta "+fileID)
		return err
	}
	if !found {
		return fmt.Errorf("the chosen Drive version of %s no longer exists on Drive; keep the local version or delete it everywhere", relPath)
	}
	if meta.Trashed {
		restored, err := e.drive.UntrashFile(ctx, meta.ID)
		if err != nil {
			e.handleIOError(err, "UntrashFile "+relPath)
			return fmt.Errorf("restore the Drive version of %s from the Drive trash: %w", relPath, err)
		}
		e.log(settings.LogInfo, "Restored Drive version from the Drive trash", relPath)
		meta = restored
	}

	rootID, err := e.ensureSyncRootID(ctx)
	if err != nil {
		e.handleIOError(err, "EnsureSyncRoot")
		return err
	}
	if !e.isLiveAtPath(meta, rootID, relPath) {
		return fmt.Errorf("the chosen Drive version of %s isn't at that path on Drive (it may be in a trashed folder or have moved); restore it in Google Drive, then sync again", relPath)
	}

	err = e.pullDriveFile(ctx, relPath, meta, pullOptions{isNew: !hasRec || rec.LastSynced == nil, local: snap})
	if errors.Is(err, errLocalChangedDuringPull) {
		return fmt.Errorf("%s changed locally while the Drive version was downloading; review the conflict again", relPath)
	}
	if err != nil {
		return err
	}
	if live, err := e.liveDriveFilesAtPath(ctx, rootID, relPath); err == nil {
		e.trashDuplicateDriveFiles(ctx, relPath, live, meta.ID)
	}
	return nil
}

// manualDeleteEverywhere trashes every Drive copy live at the path now, then the
// local file, then forgets the record. Only live copies are trashed: a recorded
// Drive ID may since have moved out of the vault (the user's to keep) or been
// purged. Drive goes first because it can fail; on any failure the record, and so
// the conflict, stays listed for a retry, usually with the local file untouched.
func (e *Engine) manualDeleteEverywhere(ctx context.Context, relPath string) error {
	if rootID := e.cache.SyncRoot().RootFolderID; rootID != "" {
		live, err := e.liveDriveFilesAtPath(ctx, rootID, relPath)
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(live))
		for _, f := range live {
			ids = append(ids, f.ID)
		}
		if err := e.trashDriveIDs(ctx, ids); err != nil {
			e.handleIOError(err, "TrashFile "+relPath)
			return err
		}
	}
	if err := e.trashLocal(ctx, relPath); err != nil {
		return err
	}
	return e.cache.DeleteFile(ctx, relPath)
}

// readLocalFlushed reads relPath after any open editor has saved, so the bytes
// include the user's latest keystrokes.
func (e *Engine) readLocalFlushed(ctx context.Context, relPath string) ([]byte, LocalStat, error) {
	var data []byte
	var st LocalStat
	err := e.vault.WithOpenFileLock(ctx, relPath, func(lockCtx context.Context) error {
		var readErr error
		data, st, readErr = e.vault.ReadBytes(lockCtx, relPath)
		return readErr
	})
	return data, st, err
}

// snapshotLocalFlushed records relPath's current content (after any open editor
// has saved) for a later pull to verify against, or an absent snapshot when the
// file doesn't exist.
func (e *Engine) snapshotLocalFlushed(ctx context.Context, relPath string) (localSnapshot, error) {
	if _, found, err := e.vault.Stat(ctx, relPath); err != nil || !found {
		return localSnapshot{}, err
	}
	data, _, err := e.readLocalFlushed(ctx, relPath)
	if err != nil {
		return localSnapshot{}, err
	}
	shaHex, md5Hex := computeHashes(data)
	return localSnapshot{present: true, sha: shaHex, md5: md5Hex}, nil
}
