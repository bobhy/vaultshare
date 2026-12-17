package syncengine

import (
	"context"
	"errors"
	"time"

	"vaultshare/go/settings"
)

// Active open file early locking (dev-docs/sync-engine-design.md §7, Open File
// With a Known Pending Change). When changes.list reports a pending Drive
// change for the active open file (EarlyLock), it holds the open-file lock from
// before the download so the user doesn't type into a version about to be
// replaced, bounded by OpenLockTimeoutSec.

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
