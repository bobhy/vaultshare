package syncengine

import (
	"context"
	"errors"
	"time"

	"vaultshare/go/settings"
)

// Opening a file (dev-docs/sync-engine-design.md §7, Open File With a Known
// Pending Change). The task of a file the user just opened may run before the
// drain gate opens, if the file's Drive copy is still where the cache says; and
// when its Drive copy has changed, it holds the open-file lock from before the
// download, so the user doesn't type into a version about to be replaced.

// errGateDeferred sends an opened task back to wait for the drain gate: running
// it now could act on folder or rename changes the drain hasn't applied yet.
var errGateDeferred = errors.New("syncengine: opened file waits for the drain")

// resolveOpened syncs a file the user just opened.
//   - Before the drain (gateBypass): only a synced file whose Drive copy has the
//     cached name and parent and isn't trashed runs now; any other waits.
//   - Early lock: if the Drive head isn't the synced revision, and the Open file
//     wait limit (counted from the open) hasn't passed, the open-file lock is
//     held while the file is resolved, at most until the limit. After that the
//     resolve goes on without it, and its own late lock merges anything typed
//     meanwhile.
func (e *Engine) resolveOpened(ctx context.Context, task *SyncTask) error {
	relPath := task.Path
	rec, tracked := e.cache.GetFile(relPath)
	synced := tracked && rec.LastSynced != nil && rec.LastSynced.DriveFileID != ""
	if task.gateBypass && !synced {
		return errGateDeferred
	}
	limit := time.Duration(e.getSettings().OpenLockTimeoutMs) * time.Millisecond
	deadline := task.OpenedAt.Add(limit)
	wantLock := synced && limit > 0 && e.now().Before(deadline)
	if !task.gateBypass && !wantLock {
		return e.resolvePath(ctx, relPath)
	}

	meta, found, err := e.drive.GetFileMeta(ctx, rec.LastSynced.DriveFileID)
	if err != nil {
		e.handleIOError(err, "GetFileMeta on open "+relPath)
		if task.gateBypass {
			return errGateDeferred
		}
		return e.resolvePath(ctx, relPath)
	}
	if task.gateBypass && (!found || !e.isLiveAtPath(meta, e.cache.SyncRoot().RootFolderID, relPath)) {
		return errGateDeferred
	}
	if !wantLock || !found || meta.HeadRevisionID == rec.LastSynced.LastSyncedRevisionID {
		return e.resolvePath(ctx, relPath)
	}
	return e.resolveUnderEarlyLock(ctx, relPath, deadline)
}

// resolveUnderEarlyLock resolves relPath in a child goroutine while holding the
// open-file lock, until the resolve ends or deadline passes, whichever is first.
// The resolver's own late lock nests inside (the TypeScript lock counts holders).
func (e *Engine) resolveUnderEarlyLock(ctx context.Context, relPath string, deadline time.Time) error {
	done := make(chan error, 1)
	go func() { done <- e.resolvePath(ctx, relPath) }()
	var result error
	finished := false
	lockErr := e.vault.WithOpenFileLock(ctx, relPath, func(lockCtx context.Context) error {
		timer := time.NewTimer(max(deadline.Sub(e.now()), 0))
		defer timer.Stop()
		select {
		case result = <-done:
			finished = true
		case <-timer.C:
			e.log(settings.LogInfo, "Open file wait limit reached; the file stays editable and the Drive version is merged when it arrives", relPath)
		case <-lockCtx.Done():
		}
		return nil
	})
	if !finished {
		result = <-done
	}
	if result == nil && lockErr != nil && !errors.Is(lockErr, context.Canceled) {
		e.log(settings.LogWarning, "Open-file lock failed", relPath+": "+lockErr.Error())
	}
	return result
}
