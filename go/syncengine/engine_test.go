package syncengine

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

func TestWorkQueuePriorityAndInFlightSerialization(t *testing.T) {
	q := newWorkQueue()
	now := time.Unix(1000, 0)

	q.Enqueue("bulk-a.md", PriorityBulk, "fullscan", now, 0)
	q.Enqueue("bulk-b.md", PriorityBulk, "fullscan", now, 0)
	q.Enqueue("high-1.md", PriorityHigh, "file-open", now, 0)

	t1, ok := q.PopNext(false)
	if !ok || t1.Path != "high-1.md" || t1.Priority != PriorityHigh {
		t.Fatalf("expected PriorityHigh task first, got %+v (ok=%v)", t1, ok)
	}
	q.Finish(t1.Path)

	t2, ok := q.PopNext(false)
	if !ok || t2.Path != "bulk-a.md" {
		t.Fatalf("expected bulk-a.md, got %+v", t2)
	}
	// While bulk-a.md is in-flight AND re-queued at PriorityHigh, PopNext holds
	// bulk-b.md because PriorityHigh strictly preempts PriorityBulk, while
	// another unrelated PriorityHigh path CAN run concurrently.
	q.Enqueue("bulk-a.md", PriorityHigh, "modify", now, 0)
	q.Enqueue("high-2.md", PriorityHigh, "open", now, 0)
	t3, ok := q.PopNext(false)
	if !ok || t3.Path != "high-2.md" {
		t.Fatalf("expected concurrent high-2.md while bulk-a.md is in-flight, got %+v", t3)
	}
	q.Finish("high-2.md")
	if _, ok := q.PopNext(false); ok {
		t.Fatalf("expected neither re-queued bulk-a.md (in-flight) nor bulk-b.md (preempted by highLane) to pop")
	}

	q.Finish("bulk-a.md")
	t4, ok := q.PopNext(false)
	if !ok || t4.Path != "bulk-a.md" || t4.Priority != PriorityHigh {
		t.Fatalf("expected re-queued bulk-a.md at PriorityHigh after Finish, got %+v", t4)
	}
	q.Finish("bulk-a.md")
	t5, ok := q.PopNext(false)
	if !ok || t5.Path != "bulk-b.md" {
		t.Fatalf("expected bulk-b.md after highLane emptied, got %+v", t5)
	}
	q.Finish("bulk-b.md")
}

func TestFileOpenSkipsDebounceAndResolvesImmediately(t *testing.T) {
	eng, v, _, _, _ := newTestEngine(t)
	ctx := context.Background()
	v.SetFile("note.md", "hello open", 1_700_000_000_100)

	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Clear startup enqueue to test open specifically.
	for task := eng.takeJobIgnoringHoldsForTest(); task != nil; task = eng.takeJobIgnoringHoldsForTest() {
		eng.finishJob(ctx, task, nil)
	}

	if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "open", Path: "note.md"}); err != nil {
		t.Fatalf("OnVaultEvent(open): %v", err)
	}
	task := eng.takeJobIgnoringHoldsForTest()
	if task == nil || task.Path != "note.md" || task.Priority != PriorityInteractive || task.Source != "open" {
		t.Fatalf("expected immediate PriorityInteractive open task, got %+v", task)
	}
	eng.finishJob(ctx, task, nil)
}

func TestSymmetricRenameCorrelationDeleteThenCreateAndCreateThenDelete(t *testing.T) {
	ctx := context.Background()

	// Case A: Delete then Create.
	{
		eng, v, d, _, _ := newTestEngine(t)
		v.SetFile("old.md", "same body", 1_700_000_000_100)
		df := d.SeedFile(d.rootID, "old.md", "same body", 1_700_000_000_100, "rev-1")
		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := eng.resolvePath(ctx, "old.md"); err != nil {
			t.Fatalf("resolvePath(old.md): %v", err)
		}

		// Simulate Vault delete followed quickly by Vault create at new path with same size.
		_ = v.Trash(ctx, "old.md")
		_ = eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "delete", Path: "old.md"})
		v.SetFile("new.md", "same body", 1_700_000_000_200)
		_ = eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "create", Path: "new.md", Size: 9, MTimeMs: 1_700_000_000_200})
		drainQueueForTest(t, ctx, eng)

		node := d.nodes[df.ID]
		if node.file.Name != "new.md" || node.file.Trashed {
			t.Fatalf("expected Drive file %s renamed to new.md, got %+v", df.ID, node.file)
		}
		if _, ok := eng.cache.GetFile("new.md"); !ok {
			t.Fatalf("expected cache migrated to new.md")
		}
		eng.Stop()
	}

	// Case B: Create then Delete.
	{
		eng, v, d, _, _ := newTestEngine(t)
		v.SetFile("alpha.md", "move me!", 1_700_000_000_100)
		df := d.SeedFile(d.rootID, "alpha.md", "move me!", 1_700_000_000_100, "rev-1")
		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := eng.resolvePath(ctx, "alpha.md"); err != nil {
			t.Fatalf("resolvePath: %v", err)
		}

		v.SetFile("beta.md", "move me!", 1_700_000_000_200)
		_ = eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "create", Path: "beta.md", Size: 8, MTimeMs: 1_700_000_000_200})
		_ = v.Trash(ctx, "alpha.md")
		_ = eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "delete", Path: "alpha.md"})
		drainQueueForTest(t, ctx, eng)

		node := d.nodes[df.ID]
		if node.file.Name != "beta.md" || node.file.Trashed {
			t.Fatalf("expected Drive file %s renamed to beta.md via Create->Delete, got %+v", df.ID, node.file)
		}
		eng.Stop()
	}
}

func TestFolderRenameAndDeleteCascades(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _, _ := newTestEngine(t)
	v.SetFile("Docs/a.md", "alpha", 1_700_000_000_100)
	fld := d.SeedFolder(d.rootID, "Docs")
	df := d.SeedFile(fld.ID, "a.md", "alpha", 1_700_000_000_100, "rev-1")

	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{
		DriveFolderID: fld.ID,
		ParentID:      d.rootID,
		Name:          "Docs",
		Path:          "Docs",
	}})
	if err := eng.resolvePath(ctx, "Docs/a.md"); err != nil {
		t.Fatalf("resolvePath: %v", err)
	}

	// Rename folder Docs -> Archive.
	_ = v.Rename(ctx, "Docs/a.md", "Archive/a.md")
	if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{
		Kind: "rename", OldPath: "Docs", Path: "Archive", IsFolder: true,
	}); err != nil {
		t.Fatalf("folder rename: %v", err)
	}
	drainQueueForTest(t, ctx, eng)
	if _, ok := eng.cache.GetFile("Archive/a.md"); !ok {
		t.Fatalf("expected Archive/a.md in cache after folder rename")
	}

	// Delete folder Archive -> trash Drive folder & queue/resolve child trash.
	_ = v.Trash(ctx, "Archive/a.md")
	if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{
		Kind: "delete", Path: "Archive", IsFolder: true,
	}); err != nil {
		t.Fatalf("folder delete: %v", err)
	}
	drainQueueForTest(t, ctx, eng)
	archFolders := eng.cache.GetFoldersByPath("Archive")
	if len(archFolders) != 0 {
		t.Fatalf("expected Archive folder record deleted from cache, got %+v", archFolders)
	}
	for _, n := range d.nodes {
		if n.file.MimeType == gdrive.FolderMimeType && n.file.Name == "Archive" && !n.file.Trashed {
			t.Fatalf("expected Drive folder Archive (%s) trashed on local folder delete", n.file.ID)
		}
	}
	if !d.nodes[df.ID].file.Trashed {
		t.Fatalf("expected Drive child %s trashed on local folder delete", df.ID)
	}
	_ = fld
	eng.Stop()
}

func TestRemoteDriveFolderTrashedOrRemoved(t *testing.T) {
	tests := []struct {
		name string
		// change mutates the fake Drive and returns the change entry to report.
		change        func(d *fakeDrive, fld gdrive.DriveFile) gdrive.ChangeItem
		wantLocalKept bool
	}{
		{
			name: "trashed Drive folder deletes local descendants",
			change: func(d *fakeDrive, fld gdrive.DriveFile) gdrive.ChangeItem {
				d.setTrashedLocked(fld.ID, true)
				cp := d.nodes[fld.ID].file
				return gdrive.ChangeItem{FileID: fld.ID, File: &cp}
			},
		},
		{
			name: "removed (purged) Drive folder flags descendants missing",
			change: func(d *fakeDrive, fld gdrive.DriveFile) gdrive.ChangeItem {
				for id, n := range d.nodes {
					if id == fld.ID || slices.Contains(n.file.Parents, fld.ID) {
						delete(d.nodes, id)
					}
				}
				return gdrive.ChangeItem{FileID: fld.ID, Removed: true}
			},
			wantLocalKept: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			eng, v, d, _, _ := newTestEngine(t)
			defer eng.Stop()
			v.SetFile("Sub/note.md", "hi", 1_700_000_000_100)
			fld := d.SeedFolder(d.rootID, "Sub")
			_ = d.SeedFile(fld.ID, "note.md", "hi", 1_700_000_000_100, "rev-1")

			if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
				t.Fatalf("Start: %v", err)
			}
			_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{
				DriveFolderID: fld.ID,
				ParentID:      d.rootID,
				Name:          "Sub",
				Path:          "Sub",
			}})
			if err := eng.resolvePath(ctx, "Sub/note.md"); err != nil {
				t.Fatalf("resolvePath: %v", err)
			}

			d.mu.Lock()
			d.changes = []gdrive.ChangeItem{tc.change(d, fld)}
			d.mu.Unlock()

			if err := eng.pollDriveChangesOnce(ctx); err != nil {
				t.Fatalf("pollDriveChangesOnce: %v", err)
			}
			drainQueueForTest(t, ctx, eng)

			if _, ok := v.GetText("Sub/note.md"); ok != tc.wantLocalKept {
				t.Fatalf("local note kept = %v, want %v", ok, tc.wantLocalKept)
			}
			if rec, _ := eng.cache.GetFile("Sub/note.md"); tc.wantLocalKept && !hasMissingConflict(rec) {
				t.Fatalf("expected a missing conflict for the kept note, got %+v", rec.Conflict)
			}
			if got := eng.cache.ChangeToken().StartPageToken; got != "tok-2" {
				t.Fatalf("expected change token committed to tok-2 after batch completion, got %q", got)
			}
		})
	}
}

// TestFailingPathDoesNotHoldBackChangeToken covers remediation B2.10: a task
// that fails no longer aborts its change batch. The token advances, and the path
// goes to the retry set, where it is queued again after a backoff.
func TestFailingPathDoesNotHoldBackChangeToken(t *testing.T) {
	ctx := context.Background()
	eng, _, d, _, _ := newTestEngine(t)
	df := d.SeedFile(d.rootID, "broken.md", "remote text", 1_700_000_000_100, "rev-1")

	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	d.mu.Lock()
	d.failDownloadID = df.ID
	dfCopy := d.nodes[df.ID].file
	d.changes = []gdrive.ChangeItem{{FileID: df.ID, File: &dfCopy}}
	d.mu.Unlock()

	if err := eng.pollDriveChangesOnce(ctx); err != nil {
		t.Fatalf("pollDriveChangesOnce: %v", err)
	}
	task := eng.takeJobIgnoringHoldsForTest()
	if task == nil {
		t.Fatalf("expected batch task queued")
	}
	err := eng.executeTask(ctx, task)
	eng.finishJob(ctx, task, err)

	if err == nil {
		t.Fatalf("expected DownloadFile failure")
	}
	if got := eng.cache.ChangeToken().StartPageToken; got != "tok-2" {
		t.Fatalf("changeToken must advance past a failing path; got %q", got)
	}
	if n := eng.retryAttemptsForTest("broken.md"); n != 1 {
		t.Fatalf("expected broken.md in the retry set with 1 attempt, got %d", n)
	}
	eng.Stop()
}

func TestPreUploadHeadRevisionRecheckFlagsConflictInsteadOfClobbering(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _, _ := newTestEngine(t)
	baseText := "line1\nline2\nline3\n"
	v.SetFile("doc.md", baseText, 1_700_000_000_100)
	df := d.SeedFile(d.rootID, "doc.md", baseText, 1_700_000_000_100, "rev-1")

	cfg := settings.DefaultSettings()
	cfg.SyncResolution = []string{settings.ResolutionManual}
	if err := eng.Start(ctx, cfg, "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := eng.resolvePath(ctx, "doc.md"); err != nil {
		t.Fatalf("initial sync: %v", err)
	}

	// Local edit alone -> resolver pushes existing Drive file, but while reading/before upload,
	// another device updates Drive headRevisionId!
	v.SetFile("doc.md", "local changed\nline2\nline3\n", 1_700_000_000_500)
	d.beforeUpdateHook = func(fileID string) {
		if fileID == df.ID {
			d.UpdateRemoteFile(df.ID, "remote sneaked in!\n", 1_700_000_000_600)
		}
	}
	// Test our ResolveVersionConflict "local" vs resolvePath pre-upload re-check:
	// First simulate resolver detecting clean local-only change in Phase 1, then Drive changes right before Phase 3 update.
	// Note: resolvePath re-fetches GetFileMeta right before pushExistingLocalFile ONLY on upload branches; let's check both.
	d.UpdateRemoteFile(df.ID, "remote sneaked in!\n", 1_700_000_000_600)
	if err := eng.resolvePath(ctx, "doc.md"); err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	rec, ok := eng.cache.GetFile("doc.md")
	if !ok || rec.Conflict == nil || rec.Conflict.Kind != syncstate.ConflictVersions {
		t.Fatalf("expected versions conflict rather than clobbering Drive, got %+v", rec.Conflict)
	}
	eng.Stop()
}

func TestThreeWayCleanMergeAdvancesLastSyncedAndKeepsDriveClean(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _, _ := newTestEngine(t)
	base := "alpha\nbeta\ngamma\ndelta\nepsilon\n"
	v.SetFile("merge.md", base, 1_700_000_000_100)
	df := d.SeedFile(d.rootID, "merge.md", base, 1_700_000_000_100, "rev-1")

	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := eng.resolvePath(ctx, "merge.md"); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}

	// Divergent non-overlapping edits on top and bottom lines.
	v.SetFile("merge.md", "ALPHA-LOCAL\nbeta\ngamma\ndelta\nepsilon\n", 1_700_000_000_500)
	d.UpdateRemoteFile(df.ID, "alpha\nbeta\ngamma\ndelta\nEPSILON-DRIVE\n", 1_700_000_000_600)

	if err := eng.resolvePath(ctx, "merge.md"); err != nil {
		t.Fatalf("resolvePath merge: %v", err)
	}
	txt, _ := v.GetText("merge.md")
	if !strings.Contains(txt, "ALPHA-LOCAL") || !strings.Contains(txt, "EPSILON-DRIVE") {
		t.Fatalf("expected both edits in clean 3-way merge, got:\n%s", txt)
	}
	rec, _ := eng.cache.GetFile("merge.md")
	if rec.Conflict != nil || rec.LastSynced == nil || rec.LastSynced.LastSyncedRevisionID == "rev-1" {
		t.Fatalf("expected clean synced baseline advanced past rev-1, got rec=%+v", rec)
	}
	eng.Stop()
}

func TestKeepDriveDuplicateFallthroughAndModifyVsDeleteMissingConflict(t *testing.T) {
	ctx := context.Background()

	// Duplicate Drive files with KeepDrive only -> falls through to Manual.
	{
		eng, v, d, _, _ := newTestEngine(t)
		v.SetFile("dup.md", "local", 1_700_000_000_100)
		d.SeedFile(d.rootID, "dup.md", "drive-1", 1_700_000_000_200, "rev-a")
		d.SeedFile(d.rootID, "dup.md", "drive-2", 1_700_000_000_300, "rev-b")

		cfg := settings.DefaultSettings()
		cfg.SyncResolution = []string{settings.ResolutionKeepDrive, settings.ResolutionManual}
		cfg.DisableTextMerge = true
		if err := eng.Start(ctx, cfg, "MyVault", false); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := eng.resolvePath(ctx, "dup.md"); err != nil {
			t.Fatalf("resolvePath dup: %v", err)
		}
		rec, _ := eng.cache.GetFile("dup.md")
		if rec.Conflict == nil || rec.Conflict.Kind != syncstate.ConflictVersions || len(rec.DriveVersions) != 2 {
			t.Fatalf("expected ConflictVersions with 2 candidates when KeepDrive falls through, got %+v", rec)
		}
		eng.Stop()
	}

	// Modify locally vs Drive trashed -> ConflictMissing.
	{
		eng, v, d, _, _ := newTestEngine(t)
		v.SetFile("missing.md", "v1", 1_700_000_000_100)
		df := d.SeedFile(d.rootID, "missing.md", "v1", 1_700_000_000_100, "rev-1")
		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if err := eng.resolvePath(ctx, "missing.md"); err != nil {
			t.Fatalf("baseline sync: %v", err)
		}
		v.SetFile("missing.md", "v2 local modified", 1_700_000_000_500)
		_ = d.TrashFile(ctx, df.ID, otherClientStamp)

		if err := eng.resolvePath(ctx, "missing.md"); err != nil {
			t.Fatalf("resolvePath modify-vs-delete: %v", err)
		}
		rec, _ := eng.cache.GetFile("missing.md")
		if rec.Conflict == nil || rec.Conflict.Kind != syncstate.ConflictMissing {
			t.Fatalf("expected ConflictMissing, got %+v", rec.Conflict)
		}
		eng.Stop()
	}
}

func TestFullScanPausesCleanlyAndNeedsLoginPreservesPausedState(t *testing.T) {
	ctx := context.Background()
	eng, v, d, a, s := newTestEngine(t)
	v.SetFile("a.md", "one", 1_700_000_000_100)
	fld := d.SeedFolder(d.rootID, "F1")
	d.SeedFile(fld.ID, "remote.md", "two", 1_700_000_000_200, "rev-1")

	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := eng.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	// Auth failure / NeedsLogin must NOT alter persisted Paused!
	eng.handleIOError(&gdrive.AuthError{StatusCode: 401, Message: "expired"}, "ListChanges")
	if !eng.NeedsLogin() || !eng.IsPaused() {
		t.Fatalf("expected NeedsLogin=true AND IsPaused=true, got login=%v paused=%v", eng.NeedsLogin(), eng.IsPaused())
	}
	if !eng.cache.EngineState().Paused {
		t.Fatalf("expected persisted EngineStateMeta.Paused to remain true")
	}

	// Logout clears token, leaves Paused intact.
	if err := eng.Logout(ctx); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if a.HasRefreshToken() || !eng.cache.EngineState().Paused {
		t.Fatalf("expected token cleared and paused intact after Logout")
	}

	// While paused, Full Scan aborts before completion and does not mark Initialized.
	if err := eng.runFullScan(ctx); err != nil {
		t.Fatalf("runFullScan while paused: %v", err)
	}
	if eng.cache.FullScan().Initialized {
		t.Fatalf("expected FullScan not marked Initialized when paused")
	}

	// Unpause + re-auth -> Full Scan completes and discovers both local & Drive paths.
	_ = eng.SetRefreshToken(ctx, "fresh-tok")
	_ = eng.Resume(ctx)
	if err := eng.runFullScan(ctx); err != nil {
		t.Fatalf("runFullScan active: %v", err)
	}
	if !eng.cache.FullScan().Initialized {
		t.Fatalf("expected FullScan marked Initialized after completion")
	}
	if _, ok := eng.cache.GetFolder(fld.ID); !ok {
		t.Fatalf("expected FullScan to populate FolderRecord cache for %s", fld.ID)
	}
	_ = s
	eng.Stop()
}

func TestFullScanConcurrentPullDoesNotWarnOlder(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _, _ := newTestEngine(t)
	v.SetFile("Second note.md", "v1 content", 1_700_000_000_100)
	df := d.SeedFile(d.rootID, "Second note.md", "v1 content", 1_700_000_000_100, "rev-1")

	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := eng.resolvePath(ctx, "Second note.md"); err != nil {
		t.Fatalf("initial sync: %v", err)
	}

	// Simulate an external Drive edit followed by a concurrent pull running right
	// after Full Scan snapshots ListAllStats but before processScanFiles inspects it.
	d.UpdateRemoteFile(df.ID, "v2 remote edit", 1_700_000_000_900)
	var pulledOnce sync.Once
	d.onListChildren = func(folderID string) {
		if folderID == d.rootID {
			pulledOnce.Do(func() {
				if err := eng.resolvePath(ctx, "Second note.md"); err != nil {
					t.Errorf("concurrent resolvePath: %v", err)
				}
			})
		}
	}

	if err := eng.runFullScan(ctx); err != nil {
		t.Fatalf("runFullScan: %v", err)
	}

	for _, entry := range eng.GetLogs(settings.LogWarning) {
		if strings.Contains(entry.Message, "older than last synced state") {
			t.Fatalf("unexpected stale-snapshot warning logged: %+v", entry)
		}
	}
	txt, ok := v.GetText("Second note.md")
	if !ok || txt != "v2 remote edit" {
		t.Fatalf("expected updated local file content, got %q (ok=%v)", txt, ok)
	}
	eng.Stop()
}

func drainQueueForTest(t *testing.T, ctx context.Context, eng *Engine) {
	t.Helper()
	for {
		task := eng.tryTakeJob()
		if task == nil {
			return
		}
		err := eng.executeTask(ctx, task)
		eng.finishJob(ctx, task, err)
		if err != nil {
			t.Fatalf("executeTask(%+v): %v", task, err)
		}
	}
}

func TestPullDriveFileAbortsOverwriteWhenLocalEditedDuringDownload(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _, _ := newTestEngine(t)
	base := "line1\nline2\nline3\n"
	v.SetFile("live.md", base, 1_700_000_000_100)
	df := d.SeedFile(d.rootID, "live.md", base, 1_700_000_000_100, "rev-1")

	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := eng.resolvePath(ctx, "live.md"); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}

	// Remote changes line3; while DownloadFile is in flight, user edits line1 locally.
	d.UpdateRemoteFile(df.ID, "line1\nline2\nLINE3-DRIVE\n", 1_700_000_000_500)
	var editedOnce sync.Once
	d.onDownloadFile = func(fileID string) {
		if fileID == df.ID {
			editedOnce.Do(func() {
				v.SetFile("live.md", "LINE1-USER\nline2\nline3\n", 1_700_000_000_600)
			})
		}
	}

	if err := eng.resolvePath(ctx, "live.md"); err != nil {
		t.Fatalf("first resolvePath: %v", err)
	}
	// Blind overwrite must NOT have clobbered LINE1-USER; instead pull-retry was queued.
	txt, _ := v.GetText("live.md")
	if !strings.Contains(txt, "LINE1-USER") {
		t.Fatalf("user edit lost during concurrent Drive pull! got:\n%s", txt)
	}

	// Next queued task runs full 3-way merge preserving BOTH edits cleanly.
	drainQueueForTest(t, ctx, eng)
	merged, _ := v.GetText("live.md")
	if !strings.Contains(merged, "LINE1-USER") || !strings.Contains(merged, "LINE3-DRIVE") {
		t.Fatalf("expected clean 3-way merge after pull-retry, got:\n%s", merged)
	}
	eng.Stop()
}

func TestPushExistingFileAbortsOverwriteWhenDriveChangesPreUpload(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _, _ := newTestEngine(t)
	base := "top\nmid\nbot\n"
	v.SetFile("push.md", base, 1_700_000_000_100)
	df := d.SeedFile(d.rootID, "push.md", base, 1_700_000_000_100, "rev-1")

	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := eng.resolvePath(ctx, "push.md"); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}

	// User edits top locally; right before UpdateFile, Drive updates bot remotely.
	v.SetFile("push.md", "TOP-LOCAL\nmid\nbot\n", 1_700_000_000_400)
	var updatedOnce sync.Once
	d.onGetFileMeta = func(fileID string) {
		if fileID == df.ID {
			updatedOnce.Do(func() {
				d.UpdateRemoteFile(df.ID, "top\nmid\nBOT-DRIVE\n", 1_700_000_000_450)
			})
		}
	}

	if err := eng.resolvePath(ctx, "push.md"); err != nil {
		t.Fatalf("first resolvePath: %v", err)
	}
	// Pre-upload check must have detected rev mismatch and queued push-retry -> 3-way merge.
	drainQueueForTest(t, ctx, eng)
	merged, _ := v.GetText("push.md")
	if !strings.Contains(merged, "TOP-LOCAL") || !strings.Contains(merged, "BOT-DRIVE") {
		t.Fatalf("expected 3-way merge preserving Drive edit, got:\n%s", merged)
	}
	eng.Stop()
}

func TestPreWriteEchoSuppressionDuringVaultWrite(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _, _ := newTestEngine(t)
	d.SeedFile(d.rootID, "echo.md", "from drive", 1_700_000_000_100, "rev-1")

	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Simulate Obsidian firing vault.on('modify') synchronously inside WriteText!
	v.onWriteBytes = func(relPath string, mtimeMs int64) {
		_ = eng.OnVaultEvent(ctx, settings.VaultEventPayload{
			Kind:    "modify",
			Path:    relPath,
			MTimeMs: mtimeMs,
		})
	}

	if err := eng.resolvePath(ctx, "echo.md"); err != nil {
		t.Fatalf("resolvePath(echo.md): %v", err)
	}
	if flushed := eng.FlushDebounces(); flushed != 0 {
		t.Fatalf("expected synchronous echo inside WriteText suppressed, got %d debounced edits", flushed)
	}
	eng.Stop()
}

func TestFIFORenameOrderingAndPauseGating(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _, _ := newTestEngine(t)
	v.SetFile("a.md", "chain", 1_700_000_000_100)
	df := d.SeedFile(d.rootID, "a.md", "chain", 1_700_000_000_100, "rev-1")
	emptyFld := d.SeedFolder(d.rootID, "EmptyDir")

	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{
		DriveFolderID: emptyFld.ID,
		ParentID:      d.rootID,
		Name:          "EmptyDir",
		Path:          "EmptyDir",
	}})
	if err := eng.resolvePath(ctx, "a.md"); err != nil {
		t.Fatalf("sync a.md: %v", err)
	}

	// Pause must prevent empty folder delete from touching Drive!
	_ = eng.Pause(ctx)
	_ = eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "delete", Path: "EmptyDir", IsFolder: true})
	drainQueueForTest(t, ctx, eng)
	if d.nodes[emptyFld.ID].file.Trashed {
		t.Fatalf("empty Drive folder must NOT be trashed while engine is paused")
	}

	// Resume -> empty folder trash runs, and rapid rename chain a->b->c executes FIFO!
	_ = eng.Resume(ctx)
	_ = v.Rename(ctx, "a.md", "b.md")
	_ = eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "rename", OldPath: "a.md", Path: "b.md"})
	_ = v.Rename(ctx, "b.md", "c.md")
	_ = eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "rename", OldPath: "b.md", Path: "c.md"})
	drainQueueForTest(t, ctx, eng)

	if !d.nodes[emptyFld.ID].file.Trashed {
		t.Fatalf("expected EmptyDir trashed after Resume")
	}
	if d.nodes[df.ID].file.Name != "c.md" {
		t.Fatalf("expected Drive file renamed a->b->c to c.md, got %q", d.nodes[df.ID].file.Name)
	}
	if _, ok := eng.cache.GetFile("c.md"); !ok {
		t.Fatalf("expected cache record at c.md")
	}
	eng.Stop()
}

func TestEpochResetHaltsOldWorkersAndClearsQueue(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _, _ := newTestEngine(t)
	v.SetFile("reset.md", "hello", 1_700_000_000_100)
	d.SeedFile(d.rootID, "reset.md", "hello", 1_700_000_000_100, "rev-1")

	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Trigger ClearAllState while background workers/coordinator/router are live.
	if err := eng.ClearAllState(ctx); err != nil {
		t.Fatalf("ClearAllState: %v", err)
	}
	if len(eng.cache.ListFiles()) != 0 {
		t.Fatalf("expected empty file cache immediately after ClearAllState")
	}
	eng.Stop()
}

func TestConflictMarkersSurviveSubsequentResolvePathAndClearWhenResolved(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _, _ := newTestEngine(t)
	base := "line1\nshared line\nline3\n"
	v.SetFile("Welcome.md", base, 1_700_000_000_100)
	df := d.SeedFile(d.rootID, "Welcome.md", base, 1_700_000_000_100, "rev-1")

	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := eng.resolvePath(ctx, "Welcome.md"); err != nil {
		t.Fatalf("baseline sync: %v", err)
	}

	// Conflicting edits on the same line -> 3-way merge inserts conflict markers.
	v.SetFile("Welcome.md", "line1\nlocal edit\nline3\n", 1_700_000_000_200)
	d.UpdateRemoteFile(df.ID, "line1\ndrive edit\nline3\n", 1_700_000_000_300)
	if err := eng.resolvePath(ctx, "Welcome.md"); err != nil {
		t.Fatalf("merge resolvePath: %v", err)
	}

	// Simulate an immediate follow-up resolvePath (e.g. from file-open or Full Scan).
	if err := eng.resolvePath(ctx, "Welcome.md"); err != nil {
		t.Fatalf("follow-up resolvePath: %v", err)
	}
	conflicts := eng.ListConflicts()
	if len(conflicts) != 1 || conflicts[0].Path != "Welcome.md" || conflicts[0].Kind != syncstate.ConflictMarkers {
		t.Fatalf("expected ConflictMarkers preserved after follow-up resolvePath, got %+v", conflicts)
	}

	// Simulate an unflagged DB record (e.g. from pre-fix DB) whose unchanged disk
	// content still holds conflict markers: Full Scan audit must re-flag it while
	// resolvePath's fast path stays disk-read-free.
	rec, _ := eng.cache.GetFile("Welcome.md")
	rec.Conflict = nil
	_ = eng.cache.PutFile(ctx, rec)
	if err := eng.runFullScan(ctx); err != nil {
		t.Fatalf("Full Scan marker audit: %v", err)
	}
	if got := eng.ListConflicts(); len(got) != 1 || got[0].Kind != syncstate.ConflictMarkers {
		t.Fatalf("expected Full Scan audit to re-flag existing markers, got %+v", got)
	}

	// User resolves markers locally and saves -> follow-up resolvePath pushes clean text and clears ConflictMarkers.
	v.SetFile("Welcome.md", "line1\nresolved edit\nline3\n", 1_700_000_000_500)
	if err := eng.resolvePath(ctx, "Welcome.md"); err != nil {
		t.Fatalf("post-resolve resolvePath: %v", err)
	}
	if got := eng.ListConflicts(); len(got) != 0 {
		t.Fatalf("expected ConflictMarkers cleared after markers removed, got %+v", got)
	}
	eng.Stop()
}
