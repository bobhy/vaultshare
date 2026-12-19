package syncengine

import (
	"context"
	"errors"
	"fmt"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// The Drive sync-root folder and the Google account check. Both run on workers
// or RPC goroutines (they do Drive I/O) and keep their flags in the coordinator's
// holds.

// ensureSyncRootID returns the Drive sync-root folder ID, resolving it by name when
// none is cached. A cached ID is checked against Drive once per start or login. If
// Drive no longer finds it (purged, or access lost), that is a missing item:
// handleSyncRootMissing pauses sync with a Notice and this returns
// errSyncRootMissing (Resume then re-creates it). A network error during the check
// keeps the cached ID and retries the check on the next call. A trashed root is
// kept; its trash is trusted like any other (see checkSyncRoot).
func (e *Engine) ensureSyncRootID(ctx context.Context) (string, error) {
	meta := e.cache.SyncRoot()
	h := e.holds()
	desiredName := settings.ResolveSyncRootFolder(h.vaultName, h.cfg.SyncRootFolder)

	if meta.RootFolderID != "" && meta.RootFolderName == desiredName {
		if h.syncRootVerified {
			return meta.RootFolderID, nil
		}
		rootMeta, found, err := e.drive.GetFileMeta(ctx, meta.RootFolderID)
		switch {
		case err != nil:
			return meta.RootFolderID, nil
		case found:
			e.setSyncRootTrashed(rootMeta.Trashed)
			e.observeSyncRootPresence(rootMeta.Version, rootMeta.AppProperties)
			e.setSyncRootVerified(true)
			return meta.RootFolderID, nil
		}
		return "", e.handleSyncRootMissing(ctx)
	}
	ids, err := e.drive.EnsureSyncRoot(ctx, desiredName)
	if err != nil {
		return "", err
	}
	if err := e.cache.PutSyncRoot(ctx, syncstate.SyncRootMeta{
		VaultShareFolderID: ids.VaultShareFolderID,
		RootFolderID:       ids.RootFolderID,
		RootFolderName:     desiredName,
	}); err != nil {
		return "", err
	}
	e.setSyncRootTrashed(false)
	e.setSyncRootVerified(true)
	return ids.RootFolderID, nil
}

// syncRootState is what Drive currently says about the sync-root folder.
type syncRootState int

const (
	syncRootLive syncRootState = iota
	syncRootIsTrashed
	syncRootIsMissing
)

// checkSyncRoot asks Drive about the sync-root folder right now. A trashed root
// updates the syncRootTrashed hold (and its Notice); a missing one goes to
// handleSyncRootMissing, whose errSyncRootMissing is returned.
func (e *Engine) checkSyncRoot(ctx context.Context) (syncRootState, error) {
	meta, found, err := e.drive.GetFileMeta(ctx, e.cache.SyncRoot().RootFolderID)
	if err != nil {
		return syncRootLive, err
	}
	if !found {
		return syncRootIsMissing, e.handleSyncRootMissing(ctx)
	}
	e.setSyncRootTrashed(meta.Trashed)
	e.observeSyncRootPresence(meta.Version, meta.AppProperties)
	if meta.Trashed {
		return syncRootIsTrashed, nil
	}
	return syncRootLive, nil
}

// errSyncRootMissing reports that the cached Drive sync-root folder can't be found
// and sync is paused until the user resumes (see handleSyncRootMissing).
var errSyncRootMissing = errors.New("the VaultShare folder in Google Drive can't be found; sync is paused until you resume it")

// handleSyncRootMissing pauses sync because the cached Drive sync-root folder is
// gone (deleted permanently, or the account lost access), shows a persistent
// Notice once, and returns errSyncRootMissing. A missing item is never guessed
// at: Resume decides (recreateSyncRootIfMissing).
func (e *Engine) handleSyncRootMissing(ctx context.Context) error {
	e.setSyncRootMissing(true, true)
	if !e.IsPaused() {
		if err := e.Pause(ctx); err != nil {
			e.log(settings.LogError, "Failed to pause sync", err.Error())
		}
	}
	return errSyncRootMissing
}

// recreateSyncRootIfMissing runs on Resume after handleSyncRootMissing paused sync.
// If the folder is back, sync just continues. Otherwise the sync scope is reset,
// which re-creates the folder by name; that is safe because with no baselines
// nothing is deleted, and files are matched again by content or uploaded again.
func (e *Engine) recreateSyncRootIfMissing(ctx context.Context) error {
	if !e.holds().syncRootMissing {
		return nil
	}
	name := e.cache.SyncRoot().RootFolderName
	if _, found, err := e.drive.GetFileMeta(ctx, e.cache.SyncRoot().RootFolderID); err != nil {
		e.handleIOError(err, "check Drive sync root")
		return err
	} else if found {
		e.setSyncRootMissing(false, false)
		e.setSyncRootVerified(false)
		return nil
	}
	// Clear the flag first: the reset's own ensureSyncRootID must create the folder,
	// not report it missing again.
	e.setSyncRootMissing(false, false)
	if err := e.resetSyncScopeLive(ctx); err != nil {
		e.setSyncRootMissing(true, false)
		return err
	}
	if e.cache.SyncRoot().RootFolderID == "" {
		e.evaluatePendingInitialSync(ctx)
	}
	// The reset only logs a failure to create the folder; check it worked before
	// reporting success and unpausing. (The reset cleared the cached ID, so an ID
	// here is the new folder's.)
	if e.cache.SyncRoot().RootFolderID == "" {
		e.setSyncRootMissing(true, false)
		return errors.New("couldn't create the VaultShare folder in Google Drive; sync stays paused, try Resume sync again")
	}
	e.log(settings.LogInfo, "Re-created the Drive sync root folder and started fresh", name)
	e.notice(fmt.Sprintf(syncRootRecreatedNoticeFormat, name))
	return nil
}

// errAccountResetFailed wraps a failed sync-scope reset after syncDriveAccount
// detected a different Google account: unlike a failed lookup, sync must not go on.
var errAccountResetFailed = errors.New("reset sync state for a different Google account")

// syncDriveAccount compares the signed-in Google account with the one the sync
// state belongs to. On a change it calls reset, which must clear the sync scope,
// before recording the new account, so a failed reset is retried by the next
// check. Clearing baselines is safe: with no baselines nothing is deleted, and the
// next scan re-links files by content.
func (e *Engine) syncDriveAccount(ctx context.Context, reset func() error) error {
	id, err := e.drive.AccountID(ctx)
	if err != nil {
		return err
	}
	acct := e.cache.DriveAccount()
	prev := acct.PermissionID
	if prev == id {
		if !acct.CheckPending {
			return nil
		}
		return e.cache.PutDriveAccount(ctx, syncstate.DriveAccountMeta{PermissionID: id})
	}
	if prev != "" {
		e.log(settings.LogWarning, "Signed in with a different Google account; resetting sync baseline", "")
		if err := reset(); err != nil {
			return fmt.Errorf("%w: %w", errAccountResetFailed, err)
		}
		e.notice(accountChangedNoticeMessage)
	}
	return e.cache.PutDriveAccount(ctx, syncstate.DriveAccountMeta{PermissionID: id})
}

// resetSyncScopeLive clears the sync scope under the epoch barrier and, when
// logged in, re-resolves the Drive root, captures a fresh change cursor, and
// re-diffs the vault before loops restart.
func (e *Engine) resetSyncScopeLive(ctx context.Context) error {
	return e.resetEpoch(func() error { return e.resetSyncScopeAndRelink(ctx) })
}

// resetSyncScopeAndRelink is resetSyncScopeLive without the epoch barrier. Call
// it directly only where no task can be running (sync is blocked) or from loop
// goroutines, which must not wait on the barrier for themselves.
func (e *Engine) resetSyncScopeAndRelink(ctx context.Context) error {
	if err := e.cache.ResetSyncScope(ctx); err != nil {
		return err
	}
	// The old folder's state doesn't carry over to the new scope.
	e.setSyncRootMissing(false, false)
	e.setSyncRootTrashed(false)
	e.setSyncRootVerified(false)
	call(e, func(r chan ack) any { return msgClearInitialState{reply: r} })
	call(e, func(r chan ack) any { return msgClearPostStartLocal{reply: r} })
	e.setInitialHolds(true, false)
	if !e.NeedsLogin() && !e.loopsActive() {
		e.evaluatePendingInitialSync(ctx)
	}
	return nil
}

// setAccountCheckPending records (persistently) whether a login's account check
// is still outstanding; see syncstate.DriveAccountMeta.CheckPending.
func (e *Engine) setAccountCheckPending(ctx context.Context, pending bool) error {
	acct := e.cache.DriveAccount()
	if acct.CheckPending == pending {
		return nil
	}
	acct.CheckPending = pending
	return e.cache.PutDriveAccount(ctx, acct)
}

// retryAccountCheck re-runs an outstanding account check (a login interrupted
// mid-check, or a start that couldn't reach Drive) so sync can resume once the
// account is confirmed. It runs as a system job on the heartbeat, so it resets
// without the epoch barrier; that is safe because sync is blocked until now.
func (e *Engine) retryAccountCheck(ctx context.Context) {
	if !e.holds().loginPending || e.NeedsLogin() {
		return
	}
	err := e.withAccountCheck(ctx, func() error {
		if !e.holds().loginPending {
			return nil // a login confirmed the account meanwhile
		}
		return e.syncDriveAccount(ctx, func() error { return e.resetSyncScopeAndRelink(ctx) })
	})
	if err != nil {
		e.handleIOError(err, "Drive account check")
		if errors.Is(err, errAccountResetFailed) {
			e.setNeedsLogin(true)
		}
		return
	}
	e.setLoginPending(false)
	if e.cache.Session().State == syncstate.SessionStatePending {
		e.evaluatePendingInitialSync(ctx)
	}
	e.log(settings.LogInfo, "Google account confirmed; sync resumes", "")
	e.wakePoller()
	e.emitGlobalStatusIfChanged()
}

// trashDriveIDs trashes each distinct non-empty Drive file ID (recording echo
// suppression first) and returns every failure joined. A 404 counts as success:
// the file is already gone.
func (e *Engine) trashDriveIDs(ctx context.Context, ids []string) error {
	var errs []error
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		e.recordDriveEcho(id, "")
		if err := e.drive.TrashFile(ctx, id, e.trashStampFor(id)); err != nil && !gdrive.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("trash Drive file %s: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// trashDuplicateDriveFiles trashes every file in files except keepID. Failures
// are logged rather than returned: the saved record already names the winner,
// and a leftover duplicate resurfaces as a conflict on the next resolve.
func (e *Engine) trashDuplicateDriveFiles(ctx context.Context, relPath string, files []gdrive.DriveFile, keepID string) {
	ids := make([]string, 0, len(files))
	for _, f := range files {
		if f.ID != keepID {
			ids = append(ids, f.ID)
		}
	}
	if err := e.trashDriveIDs(ctx, ids); err != nil {
		e.handleIOError(err, "TrashFile duplicates "+relPath)
	}
}
