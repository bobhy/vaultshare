package syncengine

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// massMissingThreshold is the most synced files a single Drive change batch, Full
// Scan, or startup diff may find missing (gone with no trash signal) before the
// mass-deletion guard pauses sync. Trashes don't count: a deletion visible in a
// trash is trusted and mirrored.
const massMissingThreshold = 20

// Sources named in mass-deletion guard logs and Notices.
const (
	guardSourcePoll     = "a Drive change batch"
	guardSourceFullScan = "the Full Scan"
	guardSourceStartup  = "the startup check"
)

// massMissingNoticeFormat is the persistent Notice shown when the guard trips; its
// arguments are the source and the number of missing files.
const massMissingNoticeFormat = "VaultShare paused sync: %s can't find %d files that were synced before, and neither trash has them. " +
	"That can mean a moved or unmounted vault folder, lost access in Google Drive, or files deleted permanently. " +
	"Review them with the Reconcile conflicts command, then run Resume sync."

// massMissingUnprotectedFormat is appended to the Notice when some files couldn't
// be marked as conflicts; its argument is how many.
const massMissingUnprotectedFormat = " %d of them couldn't be marked as conflicts; check the sync log."

// isGuardCandidate reports whether rec is a synced file whose disappearance the
// guard counts: it has a baseline and isn't already flagged missing.
func isGuardCandidate(rec syncstate.FileRecord) bool {
	return rec.LastSynced != nil && !hasMissingConflict(rec)
}

// guardMassMissing is the mass-deletion guard. Callers pass every synced path a
// batch (a Drive change batch, Full Scan, or startup diff) found gone on one side,
// before dispatching it. Up to massMissingThreshold paths pass through untouched.
// Above it, the paths that would resolve as missing rather than as a trusted trash
// (wouldBeMissing) are counted. If those still exceed the threshold, each is
// flagged ConflictMissing with an explanatory summary (so the next batch doesn't
// count it again), the engine pauses, and a persistent Notice asks the user to
// check for a systemic cause. It fails closed: a failed flag still pauses. It
// reports whether it tripped; callers still enqueue the paths as usual.
func (e *Engine) guardMassMissing(ctx context.Context, source string, paths []string) bool {
	if len(paths) <= massMissingThreshold {
		return false
	}
	paths = slices.Clone(paths) // never reorder or zero the caller's slice
	sort.Strings(paths)
	paths = slices.Compact(paths)
	if len(paths) <= massMissingThreshold {
		return false
	}
	// Checking candidates costs Drive calls, so it only runs when the guard might trip.
	var missing []string
	for _, p := range paths {
		if e.wouldBeMissing(ctx, p) {
			missing = append(missing, p)
		}
	}
	if len(missing) <= massMissingThreshold {
		return false
	}
	summary := fmt.Sprintf("Held for review: %s can't find %d synced files", source, len(missing))
	held := 0
	var unprotected []string
	for _, p := range missing {
		err := e.withPathLock(ctx, p, func() error {
			ok, err := e.holdMissingLocked(ctx, p, summary)
			if ok {
				held++
			}
			return err
		})
		if err != nil {
			unprotected = append(unprotected, p)
			e.log(settings.LogError, "Mass-deletion guard failed to mark a missing file", p+": "+err.Error())
		}
	}
	if ctx.Err() != nil {
		// The epoch is being torn down (Stop or a sync-scope reset); there is
		// nothing left to review, so don't pause or notify.
		return false
	}
	if held == 0 && len(unprotected) == 0 {
		return false // every path stopped being a candidate meanwhile
	}
	e.log(settings.LogWarning, "Mass-deletion guard paused sync", fmt.Sprintf("%s (%d held)", summary, held))
	if !e.IsPaused() {
		if err := e.Pause(ctx); err != nil {
			e.log(settings.LogError, "Mass-deletion guard failed to pause sync", err.Error())
		}
	}
	notice := fmt.Sprintf(massMissingNoticeFormat, source, len(missing))
	if len(unprotected) > 0 {
		e.log(settings.LogError, "Mass-deletion guard couldn't mark these missing files", strings.Join(unprotected, ", "))
		notice += fmt.Sprintf(massMissingUnprotectedFormat, len(unprotected))
	}
	if e.sink != nil {
		e.sink.EmitNotice(notice)
	}
	e.emitGlobalStatusIfChanged()
	return true
}

// wouldBeMissing reports whether resolving relPath now would flag it missing, as
// opposed to mirroring a trusted trash. It uses the resolver's own trash checks:
// localDeleteConfirmed when the local file is gone, driveFileFate when the Drive
// copy is. Lookup errors count as missing, erring toward pausing.
func (e *Engine) wouldBeMissing(ctx context.Context, relPath string) bool {
	rec, ok := e.cache.GetFile(relPath)
	if !ok || !isGuardCandidate(rec) {
		return false
	}
	_, localFound, err := e.vault.Stat(ctx, relPath)
	if err != nil {
		return true
	}
	if !localFound {
		return !e.localDeleteConfirmed(ctx, relPath, rec.LastSynced.Size)
	}
	fate, _, err := e.driveFileFate(ctx, rec.LastSynced.DriveFileID)
	return err != nil || fate != driveFateTrashed
}

// holdMissingLocked flags relPath ConflictMissing with summary. It also drops the
// side that is gone from the conflict's candidates (the local version if the file
// is gone locally, the Drive versions otherwise), so the conflict view doesn't
// offer a version that no longer exists; the next resolve refreshes the rest.
func (e *Engine) holdMissingLocked(ctx context.Context, relPath, summary string) (bool, error) {
	rec, ok := e.cache.GetFile(relPath)
	if !ok || !isGuardCandidate(rec) {
		return false, nil
	}
	nowMs := e.now().UnixMilli()
	if _, found, err := e.vault.Stat(ctx, relPath); err == nil {
		switch {
		case !found && rec.Local != nil:
			local := *rec.Local
			local.DeletedAtMs = nowMs
			rec.Local = &local
		case found:
			rec.DriveVersions = nil
		}
	}
	rec.Conflict = &syncstate.ConflictState{
		Kind:         syncstate.ConflictMissing,
		DetectedAtMs: nowMs,
		Summary:      summary,
	}
	rec.UpdatedAtMs = nowMs
	if err := e.cache.PutFile(ctx, rec); err != nil {
		return false, err
	}
	e.metrics.IncResolution(func(c *settings.ResolutionCounters) { c.ManualFlagged++ })
	return true, nil
}
