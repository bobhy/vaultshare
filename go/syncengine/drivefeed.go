package syncengine

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// The Drive change feed: one poll of changes.list, folder transitions, and Drive
// renames mirrored locally. A poll runs as a system job; the change batch it
// starts is coordinator state.

// pollDriveChangesOnce drains Drive changes since meta["changeToken"], page by
// page: it cascades folder updates, queues affected file paths at High priority
// in one change batch, and commits the drain's newStartPageToken only once every
// task of the batch has completed without error.
func (e *Engine) pollDriveChangesOnce(ctx context.Context) error {
	if e.syncBlocked() {
		return nil
	}
	if call(e, func(r chan bool) any { return msgHasActiveBatch{reply: r} }) {
		return nil
	}

	token := e.cache.ChangeToken().StartPageToken
	if token == "" {
		t, err := e.drive.GetStartPageToken(ctx)
		if err != nil {
			e.handleIOError(err, "GetStartPageToken")
			return err
		}
		if err := e.cache.PutChangeToken(ctx, syncstate.ChangeTokenMeta{
			StartPageToken: t,
			UpdatedAtMs:    e.now().UnixMilli(),
		}); err != nil {
			return err
		}
		// A fresh token has nothing behind it to drain.
		call(e, func(r chan ack) any { return msgOpenGate{reply: r} })
		return nil
	}

	// Apply the feed page by page, so a path in a long catch-up is queued (and
	// known in pendingRemote) as soon as its page arrives. Paths found missing
	// without a trash signal wait for the end of the drain, so the mass-deletion
	// guard counts the whole drain at once.
	heldMissing := make(map[string]bool)
	pageToken := token
	for {
		page, err := e.drive.ListChanges(ctx, pageToken)
		if err != nil {
			call(e, func(r chan ack) any { return msgBatchAbort{reply: r} })
			if pageToken == token && isRejectedToken(err) {
				return e.replaceRejectedToken(ctx, err)
			}
			e.handleIOError(err, "ListChanges")
			return err
		}
		affected, missing := e.applyChangePage(ctx, page)
		if e.peerWroteIn(page) {
			e.noteActivity(activityPeer)
		}
		var now []string
		for p := range affected {
			if missing[p] {
				heldMissing[p] = true
			} else {
				now = append(now, p)
			}
		}
		e.addToBatch(now)
		if page.NextPageToken == "" {
			return e.finishDrain(ctx, token, page.NewStartPageToken, heldMissing)
		}
		pageToken = page.NextPageToken
	}
}

// peerWroteIn reports whether a feed page holds a file last written or trashed
// by another client (a stamp naming someone else): a peer is active.
func (e *Engine) peerWroteIn(page gdrive.ChangePage) bool {
	me := e.cache.ClientID().ID
	for _, ch := range page.Changes {
		if ch.File == nil {
			continue
		}
		for _, s := range []*syncstate.Stamp{ch.File.Write, ch.File.Trash} {
			if s != nil && s.Client != me {
				return true
			}
		}
	}
	return false
}

// isRejectedToken reports whether changes.list refused the stored token itself
// (expired, or from another account), which no retry will fix.
func isRejectedToken(err error) bool {
	var apiErr *gdrive.APIError
	return errors.As(err, &apiErr) && (apiErr.StatusCode == 400 || apiErr.StatusCode == 404)
}

// replaceRejectedToken starts the feed over from a fresh token and asks for a
// Full Scan, which finds whatever changed while the old token was unusable.
func (e *Engine) replaceRejectedToken(ctx context.Context, cause error) error {
	e.log(settings.LogWarning, "Google Drive rejected the stored change token; starting from a fresh one and running a Full Scan", cause.Error())
	tok, err := e.drive.GetStartPageToken(ctx)
	if err != nil {
		e.handleIOError(err, "GetStartPageToken")
		return err
	}
	if err := e.cache.PutChangeToken(ctx, syncstate.ChangeTokenMeta{StartPageToken: tok, UpdatedAtMs: e.now().UnixMilli()}); err != nil {
		return err
	}
	e.RequestFullScan()
	e.send(msgRequestPoll{}) // a drain from the fresh token reopens the gate
	return nil
}

// addToBatch queues paths as part of the change batch of the current drain.
func (e *Engine) addToBatch(paths []string) {
	if len(paths) == 0 {
		return
	}
	at := e.now()
	call(e, func(r chan ack) any { return msgBatchAdd{paths: paths, at: at, reply: r} })
}

// finishDrain runs the mass-deletion guard over the drain's missing paths,
// queues them, and marks the batch drained. The new token is committed now if
// no task of the batch is outstanding, otherwise by the worker that finishes
// the last one.
func (e *Engine) finishDrain(ctx context.Context, oldToken, newToken string, missing map[string]bool) error {
	paths := slices.Collect(maps.Keys(missing))
	e.guardMassMissing(ctx, guardSourcePoll, paths)
	e.addToBatch(paths)
	commit := call(e, func(r chan string) any { return msgBatchDrained{newStartToken: newToken, reply: r} })
	if commit == "" || commit == oldToken {
		return nil
	}
	return e.cache.PutChangeToken(ctx, syncstate.ChangeTokenMeta{StartPageToken: commit, UpdatedAtMs: e.now().UnixMilli()})
}

// applyChangePage applies one page of the feed: folder transitions first, then
// files. It returns the paths to resolve and, among them, those found gone
// without a trash signal (for the mass-deletion guard).
func (e *Engine) applyChangePage(ctx context.Context, page gdrive.ChangePage) (affectedPaths, missing map[string]bool) {
	rootID := e.cache.SyncRoot().RootFolderID
	cfgDir := e.vault.ConfigDir()
	affectedPaths = make(map[string]bool)
	// missing collects the affected synced paths this page found gone without a
	// trash signal. Trashes are trusted and not counted.
	missing = make(map[string]bool)

	// Pass 1: Process folder transitions first (check foldersByID before change.File
	// because removed: true omits change.File).
	for _, ch := range page.Changes {
		if ch.FileID == rootID {
			if ch.Removed || ch.File == nil {
				// Purged or no longer visible: pause and ask (Resume re-creates it).
				_ = e.handleSyncRootMissing(ctx)
			} else {
				e.setSyncRootTrashed(ch.File.Trashed)
			}
			continue
		}
		if prevFolder, knownFolder := e.cache.GetFolder(ch.FileID); knownFolder {
			switch {
			case ch.File != nil && ch.File.Trashed:
				prevFolder.Trashed = true
				_ = e.cache.PutFolders(ctx, []syncstate.FolderRecord{prevFolder})
				for _, f := range e.cache.ListDescendantFiles(prevFolder.Path) {
					affectedPaths[f.Path] = true
				}
			case ch.Removed || ch.File == nil:
				// Purged or no longer visible: like a Drive 404, not a confirmed deletion.
				e.leaveFolderScope(ctx, prevFolder, affectedPaths, missing)
			default:
				e.handleKnownDriveFolderChange(ctx, prevFolder, *ch.File, affectedPaths, missing)
			}
			continue
		}

		if ch.File != nil && ch.File.MimeType == gdrive.FolderMimeType && !ch.File.Trashed && !ch.Removed {
			parentRel, inScope := e.cache.ResolveFolderPath(ch.File.FirstParent())
			if !inScope {
				continue
			}
			newPath := ch.File.Name
			if parentRel != "" {
				newPath = parentRel + "/" + ch.File.Name
			}
			if isExcludedPath(newPath, cfgDir) {
				continue
			}
			fr := syncstate.FolderRecord{
				DriveFolderID: ch.File.ID,
				ParentID:      ch.File.FirstParent(),
				Name:          ch.File.Name,
				Path:          newPath,
				ModifiedTime:  ch.File.ModifiedTime,
			}
			_ = e.cache.PutFolders(ctx, []syncstate.FolderRecord{fr})
			// Folder may have been moved into sync root with existing children.
			e.collectDriveSubtreePaths(ctx, fr.DriveFolderID, fr.Path, affectedPaths)
		}
	}

	// Pass 2: Process file changes.
	for _, ch := range page.Changes {
		if _, isFolder := e.cache.GetFolder(ch.FileID); isFolder || ch.FileID == rootID {
			continue
		}
		if ch.File != nil && ch.File.MimeType == gdrive.FolderMimeType {
			continue
		}
		if ch.File != nil && gdrive.IsGoogleNativeDoc(ch.File.MimeType) {
			e.logOnceNativeDoc(ch.File.ID, ch.File.Name)
			continue
		}

		md5Hex := ""
		if ch.File != nil {
			md5Hex = ch.File.MD5Checksum
		}
		if e.consumeDriveEcho(ch.FileID, md5Hex) {
			continue
		}

		if prevRec, known := e.cache.GetFileByDriveID(ch.FileID); known {
			if ch.Removed || ch.File == nil || ch.File.Trashed {
				affectedPaths[prevRec.Path] = true
				// A trash is trusted; a removal (purge, lost access) is a missing file.
				if (ch.File == nil || !ch.File.Trashed) && isGuardCandidate(prevRec) {
					missing[prevRec.Path] = true
				}
				continue
			}
			parentRel, inScope := e.cache.ResolveFolderPath(ch.File.FirstParent())
			if !inScope {
				// Moved out of sync root: missing from the vault's point of view.
				affectedPaths[prevRec.Path] = true
				if isGuardCandidate(prevRec) {
					missing[prevRec.Path] = true
				}
				continue
			}
			newPath := ch.File.Name
			if parentRel != "" {
				newPath = parentRel + "/" + ch.File.Name
			}
			if newPath != prevRec.Path && !isExcludedPath(newPath, cfgDir) {
				// Drive-side rename/move detected.
				if err := e.mirrorDriveRenameLocally(ctx, prevRec, *ch.File, newPath); err == nil {
					continue
				}
			}
			affectedPaths[prevRec.Path] = true
			continue
		}

		if ch.Removed || ch.File == nil || ch.File.Trashed {
			continue
		}
		parentRel, inScope := e.cache.ResolveFolderPath(ch.File.FirstParent())
		if !inScope {
			continue
		}
		relPath := ch.File.Name
		if parentRel != "" {
			relPath = parentRel + "/" + ch.File.Name
		}
		if !isExcludedPath(relPath, cfgDir) {
			affectedPaths[relPath] = true
		}
	}

	return affectedPaths, missing
}

// leaveFolderScope handles a known Drive folder that left the vault's sync scope
// without being trashed (removed, moved out, or renamed to an excluded name): its
// files are queued (and counted in missing, for the mass-deletion guard) and
// resolve as missing conflicts, never as local deletions.
func (e *Engine) leaveFolderScope(ctx context.Context, fld syncstate.FolderRecord, affectedPaths, missing map[string]bool) {
	for _, f := range e.cache.ListDescendantFiles(fld.Path) {
		affectedPaths[f.Path] = true
		if isGuardCandidate(f) {
			missing[f.Path] = true
		}
	}
	e.forgetFolderSubtree(ctx, fld)
}

// forgetFolderSubtree drops the cached FolderRecords for fld and every folder
// below it, found by parent links: a same-named duplicate folder shares fld's
// path, and its subfolders must stay.
func (e *Engine) forgetFolderSubtree(ctx context.Context, fld syncstate.FolderRecord) {
	folders := e.cache.ListFolders()
	doomed := map[string]bool{fld.DriveFolderID: true}
	for grew := true; grew; {
		grew = false
		for _, f := range folders {
			if !doomed[f.DriveFolderID] && doomed[f.ParentID] {
				doomed[f.DriveFolderID] = true
				grew = true
			}
		}
	}
	for id := range doomed {
		_ = e.cache.DeleteFolder(ctx, id)
	}
}

// handleKnownDriveFolderChange applies a Drive rename or move of a known folder,
// adding affected descendant paths to affectedPaths. A folder that leaves the
// vault folder, or is renamed to an excluded name, goes to leaveFolderScope.
func (e *Engine) handleKnownDriveFolderChange(
	ctx context.Context,
	prev syncstate.FolderRecord,
	cur gdrive.DriveFile,
	affectedPaths, missing map[string]bool,
) {
	parentRel, inScope := e.cache.ResolveFolderPath(cur.FirstParent())
	newPath := cur.Name
	if parentRel != "" {
		newPath = parentRel + "/" + cur.Name
	}
	if !inScope || isExcludedPath(newPath, e.vault.ConfigDir()) {
		e.leaveFolderScope(ctx, prev, affectedPaths, missing)
		return
	}

	oldPath := prev.Path
	prev.ParentID = cur.FirstParent()
	prev.Name = cur.Name
	prev.Path = newPath
	prev.ModifiedTime = cur.ModifiedTime
	prev.Trashed = false

	updatedFolders := []syncstate.FolderRecord{prev}
	if newPath != oldPath {
		for _, f := range e.cache.ListFolders() {
			if f.DriveFolderID == prev.DriveFolderID {
				continue
			}
			if strings.HasPrefix(f.Path, oldPath+"/") {
				f.Path = newPath + strings.TrimPrefix(f.Path, oldPath)
				updatedFolders = append(updatedFolders, f)
			}
		}
	}
	_ = e.cache.PutFolders(ctx, updatedFolders)

	if newPath != oldPath {
		for _, rec := range e.cache.ListDescendantFiles(oldPath) {
			suffix := strings.TrimPrefix(rec.Path, oldPath)
			dstPath := normalizeRelPath(newPath + suffix)
			oldChildPath := rec.Path
			err := e.withPathLocks(ctx, []string{oldChildPath, dstPath}, func() error {
				latestRec, ok := e.cache.GetFile(oldChildPath)
				if !ok {
					return nil
				}
				endEcho := e.beginLocalWrite(dstPath)
				if err := e.vault.Rename(ctx, oldChildPath, dstPath); err != nil {
					endEcho(false, "", 0)
					return err
				}
				endEcho(true, "", 0)
				return e.cache.MigrateFilePath(ctx, oldChildPath, dstPath, latestRec)
			})
			if err != nil {
				affectedPaths[oldChildPath] = true
				affectedPaths[dstPath] = true
			}
		}
	}
}

func (e *Engine) collectDriveSubtreePaths(ctx context.Context, folderID, relDir string, out map[string]bool) {
	subfolders, files, err := e.drive.ListChildren(ctx, folderID)
	if err != nil {
		return
	}
	cfgDir := e.vault.ConfigDir()
	var recs []syncstate.FolderRecord
	for _, sf := range subfolders {
		p := sf.Name
		if relDir != "" {
			p = relDir + "/" + sf.Name
		}
		if isExcludedPath(p, cfgDir) {
			continue
		}
		recs = append(recs, syncstate.FolderRecord{
			DriveFolderID: sf.ID,
			ParentID:      folderID,
			Name:          sf.Name,
			Path:          p,
			ModifiedTime:  sf.ModifiedTime,
		})
	}
	if len(recs) > 0 {
		_ = e.cache.PutFolders(ctx, recs)
	}
	for _, f := range files {
		p := f.Name
		if relDir != "" {
			p = relDir + "/" + f.Name
		}
		if !isExcludedPath(p, cfgDir) {
			out[p] = true
		}
	}
	for _, sf := range recs {
		e.collectDriveSubtreePaths(ctx, sf.DriveFolderID, sf.Path, out)
	}
}

func (e *Engine) mirrorDriveRenameLocally(ctx context.Context, prev syncstate.FileRecord, moved gdrive.DriveFile, newPath string) error {
	oldPath := prev.Path
	return e.withPathLocks(ctx, []string{oldPath, newPath}, func() error {
		latest, ok := e.cache.GetFile(oldPath)
		if !ok {
			return nil
		}
		endEcho := e.beginLocalWrite(newPath)
		if err := e.vault.Rename(ctx, oldPath, newPath); err != nil {
			endEcho(false, "", 0)
			return err
		}
		endEcho(true, "", 0)
		latest.DriveVersions = []syncstate.DriveVersionState{driveFileToState(moved)}
		latest.UpdatedAtMs = e.now().UnixMilli()
		if err := e.cache.MigrateFilePath(ctx, oldPath, newPath, latest); err != nil {
			return err
		}
		e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.Renamed++ })
		e.log(settings.LogInfo, "Mirrored Drive rename locally", oldPath+" -> "+newPath)
		return nil
	})
}

func driveFileToState(f gdrive.DriveFile) syncstate.DriveVersionState {
	return syncstate.DriveVersionState{
		FileID:         f.ID,
		ParentID:       f.FirstParent(),
		Name:           f.Name,
		MimeType:       f.MimeType,
		ModifiedTime:   f.ModifiedTime,
		Size:           f.ByteSize(),
		MD5:            strings.ToLower(strings.TrimSpace(f.MD5Checksum)),
		SHA256:         strings.ToLower(strings.TrimSpace(f.SHA256Checksum)),
		HeadRevisionID: f.HeadRevisionID,
		Trashed:        f.Trashed,
	}
}
