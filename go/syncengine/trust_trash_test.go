package syncengine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

func TestMassDeletionGuardCountsMissingFiles(t *testing.T) {
	type source struct {
		name string
		// gone makes the files missing (no trash signal) and runs the batch.
		gone func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, files []gdrive.DriveFile)
		// driveSide says the Drive copies are the ones gone (else the local ones).
		driveSide bool
	}
	sources := []source{
		{
			name: "Drive change batch with purged files",
			gone: func(t *testing.T, eng *Engine, _ *fakeVault, d *fakeDrive, files []gdrive.DriveFile) {
				purgeDriveFiles(d, files)
				d.mu.Lock()
				d.changes = nil
				for _, f := range files {
					d.changes = append(d.changes, gdrive.ChangeItem{FileID: f.ID, Removed: true})
				}
				d.mu.Unlock()
				if err := eng.pollDriveChangesOnce(context.Background()); err != nil {
					t.Fatalf("poll: %v", err)
				}
			},
			driveSide: true,
		},
		{
			name: "startup check with local files gone",
			gone: func(t *testing.T, eng *Engine, v *fakeVault, _ *fakeDrive, files []gdrive.DriveFile) {
				removeLocalFiles(v, files)
				if err := eng.StartupLocalDiff(context.Background()); err != nil {
					t.Fatalf("StartupLocalDiff: %v", err)
				}
			},
		},
		{
			name: "Full Scan with local files gone",
			gone: func(t *testing.T, eng *Engine, v *fakeVault, _ *fakeDrive, files []gdrive.DriveFile) {
				removeLocalFiles(v, files)
				if err := eng.runFullScan(context.Background()); err != nil {
					t.Fatalf("runFullScan: %v", err)
				}
			},
		},
		{
			name: "Full Scan with Drive copies purged",
			gone: func(t *testing.T, eng *Engine, _ *fakeVault, d *fakeDrive, files []gdrive.DriveFile) {
				purgeDriveFiles(d, files)
				if err := eng.runFullScan(context.Background()); err != nil {
					t.Fatalf("runFullScan: %v", err)
				}
			},
			driveSide: true,
		},
	}
	for _, src := range sources {
		for _, n := range []int{massMissingThreshold, massMissingThreshold + 1} {
			held := n > massMissingThreshold
			t.Run(fmt.Sprintf("%s, %d files, held=%v", src.name, n, held), func(t *testing.T) {
				eng, v, d, s := startedEngine(t, settings.DefaultSettings())
				files := syncedNotes(t, eng, v, d, n)

				src.gone(t, eng, v, d, files)
				if held {
					for _, f := range files {
						rec, _ := eng.cache.GetFile(f.Name)
						if !hasMissingConflict(rec) || !strings.HasPrefix(rec.Conflict.Summary, "Held for review:") {
							t.Fatalf("%s not held: %+v", f.Name, rec.Conflict)
						}
						if src.driveSide && len(rec.DriveVersions) != 0 {
							t.Fatalf("%s: held conflict still offers the gone Drive version %+v", f.Name, rec.DriveVersions)
						}
						if !src.driveSide && (rec.Local == nil || rec.Local.DeletedAtMs == 0) {
							t.Fatalf("%s: held conflict still offers the gone local version", f.Name)
						}
					}
				}
				runQueueIgnoringPause(t, eng)

				if eng.IsPaused() != held {
					t.Fatalf("paused = %v, want %v", eng.IsPaused(), held)
				}
				for _, f := range files {
					rec, _ := eng.cache.GetFile(f.Name)
					if !hasMissingConflict(rec) {
						t.Fatalf("%s: a missing file must become a missing conflict, got %+v", f.Name, rec.Conflict)
					}
					if held && strings.HasPrefix(rec.Conflict.Summary, "Held for review:") {
						t.Fatalf("%s was held but never re-resolved", f.Name)
					}
					if src.driveSide && !hasText(v, f.Name) {
						t.Fatalf("%s: a missing Drive copy must never delete the local file", f.Name)
					}
					if !src.driveSide && d.nodes[f.ID].file.Trashed {
						t.Fatalf("%s: a missing local file must never trash the Drive copy", f.Name)
					}
				}
				if got := strings.Contains(noticesOf(s), "can't find"); got != held {
					t.Fatalf("guard Notice shown = %v, want %v", got, held)
				}
			})
		}
	}
}

func TestMassDeletionGuardTrustsTrashes(t *testing.T) {
	const n = massMissingThreshold + 5
	tests := []struct {
		name string
		// trash trashes the files on one side and runs the batch.
		trash func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, files []gdrive.DriveFile)
		// deletesLocal says the trash is mirrored onto the local files.
		deletesLocal bool
		wantNotice   string
	}{
		{
			name: "a Drive change batch of trashed files",
			trash: func(t *testing.T, eng *Engine, _ *fakeVault, d *fakeDrive, files []gdrive.DriveFile) {
				d.mu.Lock()
				d.changes = nil
				for _, f := range files {
					d.setTrashedLocked(f.ID, true)
					cp := d.nodes[f.ID].file
					d.changes = append(d.changes, gdrive.ChangeItem{FileID: f.ID, File: &cp})
				}
				d.mu.Unlock()
				if err := eng.pollDriveChangesOnce(context.Background()); err != nil {
					t.Fatalf("poll: %v", err)
				}
			},
			deletesLocal: true,
		},
		{
			name: "a startup check with local files in Obsidian's trash",
			trash: func(t *testing.T, eng *Engine, v *fakeVault, _ *fakeDrive, files []gdrive.DriveFile) {
				for _, f := range files {
					_ = v.Trash(context.Background(), f.Name)
				}
				if err := eng.StartupLocalDiff(context.Background()); err != nil {
					t.Fatalf("StartupLocalDiff: %v", err)
				}
			},
		},
		{
			name: "a Full Scan with the Drive copies trashed",
			trash: func(t *testing.T, eng *Engine, _ *fakeVault, d *fakeDrive, files []gdrive.DriveFile) {
				d.mu.Lock()
				for _, f := range files {
					d.setTrashedLocked(f.ID, true)
				}
				d.mu.Unlock()
				if err := eng.runFullScan(context.Background()); err != nil {
					t.Fatalf("runFullScan: %v", err)
				}
			},
			deletesLocal: true,
		},
		{
			name: "a Full Scan after the vault's Drive folder itself was trashed",
			trash: func(t *testing.T, eng *Engine, _ *fakeVault, d *fakeDrive, _ []gdrive.DriveFile) {
				d.mu.Lock()
				d.setTrashedLocked(d.rootID, true)
				d.mu.Unlock()
				if err := eng.runFullScan(context.Background()); err != nil {
					t.Fatalf("runFullScan: %v", err)
				}
			},
			deletesLocal: true,
			wantNotice:   "is in the Drive trash",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eng, v, d, s := startedEngine(t, settings.DefaultSettings())
			files := syncedNotes(t, eng, v, d, n)

			tc.trash(t, eng, v, d, files)
			runQueueIgnoringPause(t, eng)

			if eng.IsPaused() {
				t.Fatalf("trashes are trusted; the guard must not pause")
			}
			for _, f := range files {
				if tc.deletesLocal && hasText(v, f.Name) {
					t.Fatalf("%s: the Drive trash wasn't mirrored locally", f.Name)
				}
				if !tc.deletesLocal && !d.nodes[f.ID].file.Trashed {
					t.Fatalf("%s: the local trash wasn't mirrored to Drive", f.Name)
				}
			}
			notices := noticesOf(s)
			if strings.Contains(notices, "can't find") {
				t.Fatalf("unexpected guard Notice: %s", notices)
			}
			if tc.wantNotice != "" && !strings.Contains(notices, tc.wantNotice) {
				t.Fatalf("want a Notice containing %q, got:\n%s", tc.wantNotice, notices)
			}
		})
	}
}

func TestGuardPausesEvenWhenFilesCantBeMarked(t *testing.T) {
	const n = massMissingThreshold + 5
	for _, failing := range []int{5, n} {
		t.Run(fmt.Sprintf("%d of %d marks fail", failing, n), func(t *testing.T) {
			ctx := context.Background()
			store := &faultyStore{Store: syncstate.NewMemoryStore(), failPut: map[string]bool{}}
			eng, v, d, _, s := newTestEngineWithStore(t, store)
			if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(eng.Stop)
			files := syncedNotes(t, eng, v, d, n)
			store.mu.Lock()
			for _, f := range files[:failing] {
				store.failPut[f.Name] = true
			}
			store.mu.Unlock()

			purgeDriveFiles(d, files)
			d.mu.Lock()
			for _, f := range files {
				d.changes = append(d.changes, gdrive.ChangeItem{FileID: f.ID, Removed: true})
			}
			d.mu.Unlock()
			if err := eng.pollDriveChangesOnce(ctx); err != nil {
				t.Fatalf("poll: %v", err)
			}

			if !eng.IsPaused() {
				t.Fatalf("the guard must fail closed and pause")
			}
			notice := noticesOf(s)
			for _, want := range []string{fmt.Sprintf("can't find %d files", n), fmt.Sprintf("%d of them couldn't be marked", failing)} {
				if !strings.Contains(notice, want) {
					t.Fatalf("Notice %q should contain %q", notice, want)
				}
			}
		})
	}
}

func TestMissingSyncRootPausesAndResumeRecreates(t *testing.T) {
	tests := []struct {
		name    string
		trigger func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, oldRoot string)
	}{
		{
			name: "a login finds the cached folder gone",
			trigger: func(t *testing.T, eng *Engine, _ *fakeVault, _ *fakeDrive, _ string) {
				if err := eng.SetRefreshToken(context.Background(), "tok-2"); err != nil {
					t.Fatalf("a missing sync folder must not fail the login: %v", err)
				}
			},
		},
		{
			name: "a Drive change reports the folder removed",
			trigger: func(t *testing.T, eng *Engine, _ *fakeVault, d *fakeDrive, oldRoot string) {
				d.mu.Lock()
				d.changes = []gdrive.ChangeItem{{FileID: oldRoot, Removed: true}}
				d.mu.Unlock()
				if err := eng.pollDriveChangesOnce(context.Background()); err != nil {
					t.Fatalf("poll: %v", err)
				}
			},
		},
		{
			name: "uploading a new note finds the folder gone",
			trigger: func(t *testing.T, eng *Engine, v *fakeVault, _ *fakeDrive, _ string) {
				v.SetFile("new.md", "fresh", 1_700_000_000_900)
				if err := eng.resolvePath(context.Background(), "new.md"); !errors.Is(err, errSyncRootMissing) {
					t.Fatalf("resolvePath error = %v, want errSyncRootMissing", err)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			eng, v, d, s := startedEngine(t, settings.DefaultSettings())
			syncedNote(t, eng, v, d, d.rootID, "a.md", "one")

			// The vault folder is deleted permanently; resolving by name would now
			// create a new folder.
			oldRoot := d.rootID
			d.mu.Lock()
			delete(d.nodes, oldRoot)
			d.rootID = "vault-root-2"
			d.nodes[d.rootID] = &fakeDriveNode{file: gdrive.DriveFile{ID: d.rootID, Name: "MyVault", MimeType: gdrive.FolderMimeType, Parents: []string{d.vaultShareID}}}
			d.mu.Unlock()

			tc.trigger(t, eng, v, d, oldRoot)
			if !eng.IsPaused() || !strings.Contains(noticesOf(s), "can't be found") {
				t.Fatalf("expected sync paused with a Notice (paused=%v):\n%s", eng.IsPaused(), noticesOf(s))
			}
			if got := eng.cache.SyncRoot().RootFolderID; got != oldRoot {
				t.Fatalf("the folder must not be re-created before Resume (root = %q)", got)
			}

			if err := eng.Resume(ctx); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			if eng.IsPaused() {
				t.Fatalf("expected sync running after Resume")
			}
			if got := eng.cache.SyncRoot().RootFolderID; got != "vault-root-2" {
				t.Fatalf("Resume should re-create the folder; root = %q", got)
			}
			if rec, ok := eng.cache.GetFile("a.md"); ok && rec.LastSynced != nil {
				t.Fatalf("Resume should start fresh, but a.md kept its old baseline")
			}
			if !hasText(v, "a.md") {
				t.Fatalf("starting fresh must not delete local files")
			}
			if !strings.Contains(noticesOf(s), "created a new") {
				t.Fatalf("expected the started-fresh Notice")
			}
		})
	}
}

func TestTrashedSyncRootMirrorsDeletesAndHoldsUploads(t *testing.T) {
	ctx := context.Background()
	eng, v, d, s := startedEngine(t, settings.DefaultSettings())
	syncedNote(t, eng, v, d, d.rootID, "a.md", "one")
	syncedNote(t, eng, v, d, d.rootID, "b.md", "two")
	v.SetFile("b.md", "two, edited", 1_700_000_000_600)
	d.mu.Lock()
	d.setTrashedLocked(d.rootID, true)
	d.mu.Unlock()

	t.Run("an unchanged note is deleted locally", func(t *testing.T) {
		if err := eng.resolvePath(ctx, "a.md"); err != nil {
			t.Fatalf("resolvePath: %v", err)
		}
		if hasText(v, "a.md") {
			t.Fatalf("a trashed vault folder's trash must be mirrored")
		}
	})
	t.Run("an edited note becomes a conflict instead", func(t *testing.T) {
		if err := eng.resolvePath(ctx, "b.md"); err != nil {
			t.Fatalf("resolvePath: %v", err)
		}
		if rec, _ := eng.cache.GetFile("b.md"); !hasText(v, "b.md") || !hasMissingConflict(rec) {
			t.Fatalf("expected the edited note kept as a missing conflict, got %+v", rec.Conflict)
		}
	})
	t.Run("a new note isn't uploaded into the trash", func(t *testing.T) {
		v.SetFile("new.md", "fresh", 1_700_000_000_900)
		if err := eng.resolvePath(ctx, "new.md"); !errors.Is(err, errSyncRootTrashed) {
			t.Fatalf("resolvePath error = %v, want errSyncRootTrashed", err)
		}
		if !strings.Contains(noticesOf(s), "is in the Drive trash") {
			t.Fatalf("expected the trashed-folder Notice")
		}
	})
	t.Run("keep local is refused", func(t *testing.T) {
		err := eng.ResolveVersionConflict(ctx, settings.ResolveVersionConflictRequest{Path: "b.md", Winner: "local"})
		if !errors.Is(err, errSyncRootTrashed) {
			t.Fatalf("Keep local error = %v, want errSyncRootTrashed", err)
		}
	})
	t.Run("restoring the folder lets uploads resume without a restart", func(t *testing.T) {
		d.mu.Lock()
		d.setTrashedLocked(d.rootID, false)
		d.mu.Unlock()
		if err := eng.resolvePath(ctx, "new.md"); err != nil {
			t.Fatalf("resolvePath after the restore: %v", err)
		}
		if live, _ := d.FindInParents(ctx, []string{d.rootID}, "new.md"); len(live) != 1 {
			t.Fatalf("expected new.md uploaded once the folder was restored")
		}
	})
}

func TestInterruptedLoginStaysBlockedUntilConfirmed(t *testing.T) {
	t.Run("the undo uses a context the interruption can't cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		eng, _, d, a, _ := newTestEngine(t)
		if err := eng.Start(context.Background(), settings.DefaultSettings(), "MyVault", false); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(eng.Stop)
		d.onAccountID = func() {
			cancel() // Obsidian unloads mid-check
			d.accountErr = context.Canceled
		}
		if err := eng.SetRefreshToken(ctx, "tok-2"); err == nil {
			t.Fatalf("expected the login to fail")
		}
		a.mu.Lock()
		ctxErr, token := a.logoutCtxErr, a.token
		a.mu.Unlock()
		if ctxErr != nil || token != "" {
			t.Fatalf("the undo must run with a live context and clear the token (ctxErr=%v, token=%q)", ctxErr, token)
		}
		if eng.cache.DriveAccount().CheckPending {
			t.Fatalf("with the token gone, nothing is left to confirm")
		}
	})
	t.Run("a failed undo keeps sync blocked across a restart until a check succeeds", func(t *testing.T) {
		ctx := context.Background()
		eng, _, d, a, _ := newTestEngine(t)
		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(eng.Stop)
		d.mu.Lock()
		d.accountErr = errors.New("offline")
		d.mu.Unlock()
		a.mu.Lock()
		a.logoutErr = errors.New("secret storage unavailable")
		a.mu.Unlock()
		if err := eng.SetRefreshToken(ctx, "tok-2"); err == nil {
			t.Fatalf("expected the login to fail")
		}
		if !eng.cache.DriveAccount().CheckPending {
			t.Fatalf("the outstanding check must be recorded")
		}

		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
			t.Fatalf("restart: %v", err)
		}
		if !eng.syncBlocked() {
			t.Fatalf("sync must stay blocked while the stored token's account is unconfirmed")
		}

		d.mu.Lock()
		d.accountErr = nil
		d.mu.Unlock()
		eng.retryAccountCheck(ctx)
		if eng.syncBlocked() || eng.cache.DriveAccount().CheckPending {
			t.Fatalf("a successful retry must unblock sync and clear the pending check")
		}
	})
}

func TestStaleTrashedFolderCacheDoesNotDeleteLiveFile(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	fld := d.SeedFolder(d.rootID, "Sub")
	_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{DriveFolderID: fld.ID, ParentID: d.rootID, Name: "Sub", Path: "Sub"}})
	syncedNote(t, eng, v, d, fld.ID, "Sub/a.md", "live")

	// The folder was trashed and restored elsewhere while this device was offline;
	// the cache still says trashed, Drive says live.
	_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{DriveFolderID: fld.ID, ParentID: d.rootID, Name: "Sub", Path: "Sub", Trashed: true}})
	if err := eng.resolvePath(ctx, "Sub/a.md"); err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	if !hasText(v, "Sub/a.md") {
		t.Fatalf("a live note was deleted because of a stale cached trash")
	}
}

func TestDeferredFolderCheckRunsAfterManualLock(t *testing.T) {
	ctx := context.Background()
	eng, _, d, _ := startedEngine(t, settings.DefaultSettings())
	fld := d.SeedFolder(d.rootID, "Docs")
	_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{DriveFolderID: fld.ID, ParentID: d.rootID, Name: "Docs", Path: "Docs"}})

	// The check runs while a manual resolution (not a queue task) holds a path in Docs.
	err := eng.withPathLock(ctx, "Docs/x.md", func() error {
		eng.trashDriveFolderIfEmpty(ctx, "Docs")
		return nil
	})
	if err != nil {
		t.Fatalf("withPathLock: %v", err)
	}
	runQueueIgnoringPause(t, eng)
	if !d.nodes[fld.ID].file.Trashed {
		t.Fatalf("the deferred check should re-run once the manual lock was released")
	}
}

func TestFullScanQueuesGoneFilesWhenWalkStops(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	// The cycle visits folders in ID order: "Docs" (scanned first, holding the
	// gone note), then "Sub" (whose listing fails and stops the walk).
	docs := d.SeedFolder(d.rootID, "Docs")
	sub := d.SeedFolder(d.rootID, "Sub")
	if docs.ID >= sub.ID {
		t.Fatalf("setup: expected %s to sort before %s", docs.ID, sub.ID)
	}
	_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{
		{DriveFolderID: docs.ID, ParentID: d.rootID, Name: "Docs", Path: "Docs"},
		{DriveFolderID: sub.ID, ParentID: d.rootID, Name: "Sub", Path: "Sub"},
	})
	syncedNote(t, eng, v, d, docs.ID, "Docs/gone.md", "x")
	v.mu.Lock()
	delete(v.files, "Docs/gone.md")
	v.mu.Unlock()
	d.mu.Lock()
	d.failListChildrenID, d.failListChildrenErr = sub.ID, gdrive.ErrOffline
	d.mu.Unlock()

	if err := eng.runFullScan(ctx); err == nil {
		t.Fatalf("expected the walk to stop when going offline")
	}
	if !eng.isQueuedForTest("Docs/gone.md") {
		t.Fatalf("a file found gone before the walk stopped must still be queued")
	}
}

func TestWouldBeMissingSeesLiveCopyAtPath(t *testing.T) {
	cases := []struct {
		name     string
		liveTwin bool
		missing  bool
	}{
		{name: "nothing at the path", liveTwin: false, missing: true},
		{name: "a live copy at the path", liveTwin: true, missing: false},
	}
	for _, tc := range cases {
		for _, cached := range []bool{false, true} {
			name := tc.name + ", fresh lookup"
			if cached {
				name = tc.name + ", one listing per folder"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
				df := syncedNote(t, eng, v, d, d.rootID, "n.md", "one")
				d.PurgeFile(df.ID)
				if tc.liveTwin {
					d.SeedFile(d.rootID, "n.md", "twin", 1_700_000_000_900, "")
				}
				var live *liveNames
				if cached {
					live = &liveNames{}
				}
				if got := eng.wouldBeMissing(ctx, "n.md", live); got != tc.missing {
					t.Fatalf("wouldBeMissing = %v, want %v", got, tc.missing)
				}
			})
		}
	}
}

func TestTrashedSyncRootHold(t *testing.T) {
	t.Run("expected hold is not logged or retried", func(t *testing.T) {
		ctx := context.Background()
		eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
		d.SetTrashed(d.rootID, true)
		v.SetFile("new.md", "fresh", 1_700_000_000_900)
		eng.enqueue("new.md", PriorityHigh, "test", 0)
		task := eng.takeJobIgnoringHoldsForTest()
		if task == nil {
			t.Fatalf("expected new.md queued")
		}
		err := eng.executeTask(ctx, task)
		eng.finishJob(ctx, task, err)
		if n := eng.retryAttemptsForTest("new.md"); n != 0 {
			t.Fatalf("a trashed-folder hold was put in the retry set (%d attempts)", n)
		}
		for _, l := range eng.GetLogs(settings.LogError) {
			if strings.Contains(l.Message+l.Detail, "new.md") {
				t.Fatalf("a trashed-folder hold was logged as a failure: %s", l.Message)
			}
		}
	})

	t.Run("restored sync root requeues held uploads", func(t *testing.T) {
		ctx := context.Background()
		eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
		d.SetTrashed(d.rootID, true)
		eng.setSyncRootTrashed(true)
		v.SetFile("new.md", "fresh", 1_700_000_000_900)
		eng.enqueue("new.md", PriorityHigh, "test", 0)
		task := eng.takeJobIgnoringHoldsForTest()
		if task == nil {
			t.Fatalf("expected new.md queued")
		}
		err := eng.executeTask(ctx, task)
		eng.finishJob(ctx, task, err)
		if eng.isQueuedForTest("new.md") {
			t.Fatalf("setup: new.md should be held, not queued")
		}
		eng.setSyncRootTrashed(false)
		if !eng.isQueuedForTest("new.md") {
			t.Fatalf("new.md wasn't queued again when the sync folder was restored")
		}
	})
}

func TestListConflictsMergeable(t *testing.T) {
	local := &syncstate.LocalFileState{MtimeMs: 1}
	live := syncstate.DriveVersionState{FileID: "d1"}
	live2 := syncstate.DriveVersionState{FileID: "d2"}
	trashed := syncstate.DriveVersionState{FileID: "d3", Trashed: true}
	cases := []struct {
		name, path, kind string
		local            *syncstate.LocalFileState
		drive            []syncstate.DriveVersionState
		want             bool
	}{
		{"text versions", "n.md", syncstate.ConflictVersions, local, []syncstate.DriveVersionState{live}, true},
		{"text missing, live Drive copy", "m.md", syncstate.ConflictMissing, local, []syncstate.DriveVersionState{live}, true},
		{"two Drive copies, no local", "d.md", syncstate.ConflictVersions, nil, []syncstate.DriveVersionState{live, live2}, true},
		{"Drive copy trashed", "t.md", syncstate.ConflictMissing, local, []syncstate.DriveVersionState{trashed}, false},
		{"local deleted", "x.md", syncstate.ConflictMissing, &syncstate.LocalFileState{DeletedAtMs: 5}, []syncstate.DriveVersionState{live}, false},
		{"no Drive copy", "o.md", syncstate.ConflictMissing, local, nil, false},
		{"text markers", "k.md", syncstate.ConflictMarkers, local, []syncstate.DriveVersionState{live}, false},
		{"binary versions", "p.png", syncstate.ConflictVersions, local, []syncstate.DriveVersionState{live}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, _, _, _ := startedEngine(t, settings.DefaultSettings())
			if err := eng.cache.PutFile(context.Background(), syncstate.FileRecord{
				Path: tc.path, Local: tc.local, DriveVersions: tc.drive,
				Conflict: &syncstate.ConflictState{Kind: tc.kind},
			}); err != nil {
				t.Fatal(err)
			}
			items := eng.ListConflicts()
			if len(items) != 1 || items[0].Mergeable != tc.want {
				t.Fatalf("got %+v, want one item with mergeable=%v", items, tc.want)
			}
		})
	}
}
