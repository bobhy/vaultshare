package syncengine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// syncedNote seeds relPath with the same content on both sides and runs the
// baseline sync, returning the Drive file.
func syncedNote(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, parentID, relPath, content string) gdrive.DriveFile {
	t.Helper()
	v.SetFile(relPath, content, 1_700_000_000_100)
	_, name := splitParentAndName(relPath)
	df := d.SeedFile(parentID, name, content, 1_700_000_000_100, "rev-1")
	if err := eng.resolvePath(context.Background(), relPath); err != nil {
		t.Fatalf("baseline sync %s: %v", relPath, err)
	}
	return df
}

// startedEngine returns a test engine started with default settings (no loops).
func startedEngine(t *testing.T, cfg settings.PluginSettings) (*Engine, *fakeVault, *fakeDrive, *fakeSink) {
	t.Helper()
	eng, v, d, _, s := newTestEngine(t)
	if err := eng.Start(context.Background(), cfg, "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(eng.Stop)
	return eng, v, d, s
}

// runQueueIgnoringPause executes every queued task, even while the engine is
// paused, the way workers would after Resume.
func runQueueIgnoringPause(t *testing.T, eng *Engine) {
	t.Helper()
	ctx := context.Background()
	for {
		task, ok := eng.queue.PopNext(false)
		if !ok {
			return
		}
		err := eng.executeTask(ctx, task)
		eng.completeBatchTask(ctx, task.Path, task.BatchIDs, err)
		eng.finishTask(task)
		if err != nil {
			t.Fatalf("executeTask(%+v): %v", task, err)
		}
	}
}

// setupMissingNote syncs note.md, edits it locally, trashes the Drive copy, and
// resolves, which flags ConflictMissing.
func setupMissingNote(t *testing.T) (*Engine, *fakeVault, *fakeDrive, gdrive.DriveFile) {
	t.Helper()
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	df := syncedNote(t, eng, v, d, d.rootID, "note.md", "v1")
	v.SetFile("note.md", "v2 precious local edit", 1_700_000_000_500)
	_ = d.TrashFile(ctx, df.ID, otherClientStamp)
	if err := eng.resolvePath(ctx, "note.md"); err != nil {
		t.Fatalf("flag: %v", err)
	}
	if rec, _ := eng.cache.GetFile("note.md"); !hasMissingConflict(rec) {
		t.Fatalf("setup: expected ConflictMissing, got %+v", rec.Conflict)
	}
	return eng, v, d, df
}

func TestDriveFileGoneFromPath(t *testing.T) {
	tests := []struct {
		name           string
		localEdit      bool
		gone           func(d *fakeDrive, id string)
		wantLocalKept  bool
		wantMissing    bool
		wantTrashedAlt bool
		wantSummary    string
	}{
		{
			name:          "Drive 404 flags missing and keeps the unchanged local file",
			gone:          func(d *fakeDrive, id string) { delete(d.nodes, id) },
			wantLocalKept: true,
			wantMissing:   true,
			wantSummary:   "not found",
		},
		{
			name:          "trashed Drive file with unchanged local is mirrored locally",
			gone:          func(d *fakeDrive, id string) { d.nodes[id].file.Trashed = true },
			wantLocalKept: false,
		},
		{
			name:           "trashed Drive file after a local edit offers the trashed version",
			localEdit:      true,
			gone:           func(d *fakeDrive, id string) { d.nodes[id].file.Trashed = true },
			wantLocalKept:  true,
			wantMissing:    true,
			wantTrashedAlt: true,
			wantSummary:    "trashed after a local edit",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
			df := syncedNote(t, eng, v, d, d.rootID, "keep.md", "v1")
			if tc.localEdit {
				v.SetFile("keep.md", "v2", 1_700_000_000_500)
			}
			d.mu.Lock()
			tc.gone(d, df.ID)
			d.mu.Unlock()

			if err := eng.resolvePath(ctx, "keep.md"); err != nil {
				t.Fatalf("resolvePath: %v", err)
			}
			if _, ok := v.GetText("keep.md"); ok != tc.wantLocalKept {
				t.Fatalf("local file kept = %v, want %v", ok, tc.wantLocalKept)
			}
			rec, _ := eng.cache.GetFile("keep.md")
			if hasMissingConflict(rec) != tc.wantMissing {
				t.Fatalf("missing conflict = %v, want %v (%+v)", hasMissingConflict(rec), tc.wantMissing, rec.Conflict)
			}
			if tc.wantMissing && !strings.Contains(rec.Conflict.Summary, tc.wantSummary) {
				t.Fatalf("summary %q, want it to mention %q", rec.Conflict.Summary, tc.wantSummary)
			}
			gotTrashedAlt := len(rec.DriveVersions) == 1 && rec.DriveVersions[0].Trashed && rec.DriveVersions[0].FileID == df.ID
			if gotTrashedAlt != tc.wantTrashedAlt {
				t.Fatalf("trashed Drive candidate offered = %v, want %v (%+v)", gotTrashedAlt, tc.wantTrashedAlt, rec.DriveVersions)
			}
		})
	}
}

func TestMissingConflictIsNeverDeletedAutomatically(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, df gdrive.DriveFile)
		check func(t *testing.T, v *fakeVault, d *fakeDrive, df gdrive.DriveFile)
	}{
		{
			name: "reverting the local edit doesn't let the Drive trash delete it",
			setup: func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, df gdrive.DriveFile) {
				v.SetFile("n.md", "v2", 1_700_000_000_500)
				_ = d.TrashFile(context.Background(), df.ID, otherClientStamp)
				if err := eng.resolvePath(context.Background(), "n.md"); err != nil {
					t.Fatalf("flag: %v", err)
				}
				v.SetFile("n.md", "v1", 1_700_000_000_100)
			},
			check: func(t *testing.T, v *fakeVault, _ *fakeDrive, _ gdrive.DriveFile) {
				if _, ok := v.GetText("n.md"); !ok {
					t.Fatalf("local file was trashed although it is held as a missing conflict")
				}
			},
		},
		{
			name: "a later delete confirmation doesn't trash the held Drive copy",
			setup: func(t *testing.T, eng *Engine, v *fakeVault, _ *fakeDrive, _ gdrive.DriveFile) {
				v.mu.Lock()
				delete(v.files, "n.md") // gone without trash or event: unconfirmed
				v.mu.Unlock()
				if err := eng.resolvePath(context.Background(), "n.md"); err != nil {
					t.Fatalf("flag: %v", err)
				}
				eng.markInSessionDelete("n.md")
			},
			check: func(t *testing.T, _ *fakeVault, d *fakeDrive, df gdrive.DriveFile) {
				if d.nodes[df.ID].file.Trashed {
					t.Fatalf("Drive copy was trashed although it is held as a missing conflict")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
			df := syncedNote(t, eng, v, d, d.rootID, "n.md", "v1")
			tc.setup(t, eng, v, d, df)
			if err := eng.resolvePath(context.Background(), "n.md"); err != nil {
				t.Fatalf("resolvePath: %v", err)
			}
			if rec, _ := eng.cache.GetFile("n.md"); !hasMissingConflict(rec) {
				t.Fatalf("expected the missing conflict to stay, got %+v", rec.Conflict)
			}
			tc.check(t, v, d, df)
		})
	}
}

func TestManualResolutionOnTrashedOrMissingDrive(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, df gdrive.DriveFile)
		req     func(df gdrive.DriveFile) settings.ResolveVersionConflictRequest
		wantErr bool
		check   func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, df gdrive.DriveFile)
	}{
		{
			name: "keep local re-creates the Drive copy and survives the next resolve",
			req: func(gdrive.DriveFile) settings.ResolveVersionConflictRequest {
				return settings.ResolveVersionConflictRequest{Path: "note.md", Winner: "local"}
			},
			check: func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, df gdrive.DriveFile) {
				if err := eng.resolvePath(context.Background(), "note.md"); err != nil {
					t.Fatalf("follow-up resolve: %v", err)
				}
				if txt, ok := v.GetText("note.md"); !ok || txt != "v2 precious local edit" {
					t.Fatalf("local file = %q (exists %v), want the kept local edit", txt, ok)
				}
				live, _ := d.FindInParents(context.Background(), []string{d.rootID}, "note.md")
				if len(live) != 1 || live[0].ID == df.ID || string(d.nodes[live[0].ID].data) != "v2 precious local edit" {
					t.Fatalf("expected one new live Drive copy with the local content, got %+v", live)
				}
			},
		},
		{
			name: "keep Drive restores a trashed version",
			req: func(df gdrive.DriveFile) settings.ResolveVersionConflictRequest {
				return settings.ResolveVersionConflictRequest{Path: "note.md", Winner: "drive", DriveFileID: df.ID}
			},
			check: func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, df gdrive.DriveFile) {
				if txt, ok := v.GetText("note.md"); !ok || txt != "v1" {
					t.Fatalf("local file = %q (exists %v), want the restored Drive version", txt, ok)
				}
				if d.nodes[df.ID].file.Trashed {
					t.Fatalf("expected the Drive version untrashed")
				}
				rec, _ := eng.cache.GetFile("note.md")
				if rec.Conflict != nil || rec.LastSynced == nil || rec.LastSynced.DriveFileID != df.ID {
					t.Fatalf("expected a clean record synced to %s, got %+v", df.ID, rec)
				}
			},
		},
		{
			name: "keep Drive on a version Drive can't find fails and keeps local",
			setup: func(_ *testing.T, _ *Engine, _ *fakeVault, d *fakeDrive, df gdrive.DriveFile) {
				delete(d.nodes, df.ID)
			},
			req: func(df gdrive.DriveFile) settings.ResolveVersionConflictRequest {
				return settings.ResolveVersionConflictRequest{Path: "note.md", Winner: "drive", DriveFileID: df.ID}
			},
			wantErr: true,
			check: func(t *testing.T, _ *Engine, v *fakeVault, _ *fakeDrive, _ gdrive.DriveFile) {
				if txt, _ := v.GetText("note.md"); txt != "v2 precious local edit" {
					t.Fatalf("local file = %q, want it untouched", txt)
				}
			},
		},
		{
			name: "delete everywhere keeps the conflict and the local file when a Drive trash fails",
			setup: func(_ *testing.T, _ *Engine, _ *fakeVault, d *fakeDrive, df gdrive.DriveFile) {
				d.nodes[df.ID].file.Trashed = false // a live copy at the path, whose trash fails
				d.failTrashID = df.ID
			},
			req: func(gdrive.DriveFile) settings.ResolveVersionConflictRequest {
				return settings.ResolveVersionConflictRequest{Path: "note.md", Winner: "delete"}
			},
			wantErr: true,
			check: func(t *testing.T, eng *Engine, v *fakeVault, _ *fakeDrive, _ gdrive.DriveFile) {
				if rec, ok := eng.cache.GetFile("note.md"); !ok || !hasMissingConflict(rec) {
					t.Fatalf("expected the conflict kept for a retry, got %+v (exists %v)", rec.Conflict, ok)
				}
				if _, ok := v.GetText("note.md"); !ok {
					t.Fatalf("expected the local file untouched when the Drive trash fails")
				}
			},
		},
		{
			name: "delete everywhere succeeds when the recorded Drive file was purged",
			setup: func(_ *testing.T, _ *Engine, _ *fakeVault, d *fakeDrive, df gdrive.DriveFile) {
				delete(d.nodes, df.ID)
			},
			req: func(gdrive.DriveFile) settings.ResolveVersionConflictRequest {
				return settings.ResolveVersionConflictRequest{Path: "note.md", Winner: "delete"}
			},
			check: func(t *testing.T, eng *Engine, v *fakeVault, _ *fakeDrive, _ gdrive.DriveFile) {
				if _, ok := eng.cache.GetFile("note.md"); ok {
					t.Fatalf("expected the record deleted")
				}
				if _, ok := v.GetText("note.md"); ok {
					t.Fatalf("expected the local file trashed")
				}
			},
		},
		{
			name: "delete everywhere leaves a Drive copy moved out of the vault alone",
			setup: func(_ *testing.T, _ *Engine, _ *fakeVault, d *fakeDrive, df gdrive.DriveFile) {
				d.nodes[df.ID].file.Trashed = false
				d.nodes[df.ID].file.Parents = []string{"my-drive-archive"}
			},
			req: func(gdrive.DriveFile) settings.ResolveVersionConflictRequest {
				return settings.ResolveVersionConflictRequest{Path: "note.md", Winner: "delete"}
			},
			check: func(t *testing.T, eng *Engine, _ *fakeVault, d *fakeDrive, df gdrive.DriveFile) {
				if d.nodes[df.ID].file.Trashed {
					t.Fatalf("a Drive file moved out of the vault was trashed")
				}
				if _, ok := eng.cache.GetFile("note.md"); ok {
					t.Fatalf("expected the record deleted")
				}
			},
		},
		{
			name: "delete everywhere trashes both sides and drops the record",
			req: func(gdrive.DriveFile) settings.ResolveVersionConflictRequest {
				return settings.ResolveVersionConflictRequest{Path: "note.md", Winner: "delete"}
			},
			check: func(t *testing.T, eng *Engine, v *fakeVault, _ *fakeDrive, _ gdrive.DriveFile) {
				if _, ok := v.GetText("note.md"); ok {
					t.Fatalf("expected the local file trashed")
				}
				if _, ok := eng.cache.GetFile("note.md"); ok {
					t.Fatalf("expected the record deleted")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eng, v, d, df := setupMissingNote(t)
			if tc.setup != nil {
				d.mu.Lock()
				tc.setup(t, eng, v, d, df)
				d.mu.Unlock()
			}
			err := eng.ResolveVersionConflict(context.Background(), tc.req(df))
			if (err != nil) != tc.wantErr {
				t.Fatalf("ResolveVersionConflict error = %v, wantErr %v", err, tc.wantErr)
			}
			tc.check(t, eng, v, d, df)
		})
	}
}

func TestKeepDriveOnVersionInTrashedFolderFailsAndKeepsLocal(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	fld := d.SeedFolder(d.rootID, "Sub")
	_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{DriveFolderID: fld.ID, ParentID: d.rootID, Name: "Sub", Path: "Sub"}})
	df := syncedNote(t, eng, v, d, fld.ID, "Sub/n.md", "v1")

	v.SetFile("Sub/n.md", "v2", 1_700_000_000_500)
	_ = d.TrashFile(ctx, df.ID, otherClientStamp)
	_ = d.TrashFile(ctx, fld.ID, otherClientStamp)
	_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{DriveFolderID: fld.ID, ParentID: d.rootID, Name: "Sub", Path: "Sub", Trashed: true}})
	if err := eng.resolvePath(ctx, "Sub/n.md"); err != nil {
		t.Fatalf("flag: %v", err)
	}

	err := eng.ResolveVersionConflict(ctx, settings.ResolveVersionConflictRequest{Path: "Sub/n.md", Winner: "drive", DriveFileID: df.ID})
	if err == nil || !strings.Contains(err.Error(), "trashed folder") {
		t.Fatalf("expected an error about the trashed folder, got %v", err)
	}
	if txt, _ := v.GetText("Sub/n.md"); txt != "v2" {
		t.Fatalf("local file = %q, want it untouched", txt)
	}
}

func TestDeferredPushDoesNotTrashDuplicates(t *testing.T) {
	ctx := context.Background()
	cfg := settings.DefaultSettings()
	cfg.SyncResolution = []string{settings.ResolutionKeepLocal}
	cfg.DisableTextMerge = true
	eng, v, d, _ := startedEngine(t, cfg)
	v.SetFile("dup.md", "local", 1_700_000_000_100)
	dups := []gdrive.DriveFile{
		d.SeedFile(d.rootID, "dup.md", "drive-1", 1_700_000_000_200, "rev-a"),
		d.SeedFile(d.rootID, "dup.md", "drive-2", 1_700_000_000_300, "rev-b"),
	}
	primary := pickPrimaryDriveFile(dups)
	bumped := false
	d.onGetFileMeta = func(fileID string) {
		if fileID == primary.ID && !bumped {
			bumped = true
			d.UpdateRemoteFile(primary.ID, "drive-2 edited", 1_700_000_000_400)
		}
	}

	if err := eng.resolvePath(ctx, "dup.md"); err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	if !bumped {
		t.Fatalf("expected the pre-upload check to run")
	}
	for _, f := range dups {
		if d.nodes[f.ID].file.Trashed {
			t.Fatalf("Drive duplicate %s was trashed although the upload was deferred", f.ID)
		}
	}
}

func TestPullNeverOverwritesConcurrentLocalChange(t *testing.T) {
	tests := []struct {
		name         string
		cfg          func() settings.PluginSettings
		prepare      func(eng *Engine, v *fakeVault, d *fakeDrive, df gdrive.DriveFile)
		duringPull   func(v *fakeVault)
		wantLocal    string
		wantLocalSet bool
	}{
		{
			name: "Keep Drive keeps keystrokes typed during the download",
			cfg: func() settings.PluginSettings {
				c := settings.DefaultSettings()
				c.SyncResolution = []string{settings.ResolutionKeepDrive}
				c.DisableTextMerge = true
				return c
			},
			prepare: func(_ *Engine, v *fakeVault, d *fakeDrive, df gdrive.DriveFile) {
				v.SetFile("p.md", "v2 local", 1_700_000_000_500)
				d.UpdateRemoteFile(df.ID, "d2 drive", 1_700_000_000_600)
			},
			duringPull:   func(v *fakeVault) { v.SetFile("p.md", "v3 typed during download", 1_700_000_000_700) },
			wantLocal:    "v3 typed during download",
			wantLocalSet: true,
		},
		{
			name: "a Drive update doesn't recreate a file deleted during the download",
			cfg:  settings.DefaultSettings,
			prepare: func(_ *Engine, _ *fakeVault, d *fakeDrive, df gdrive.DriveFile) {
				d.UpdateRemoteFile(df.ID, "d2 drive", 1_700_000_000_600)
			},
			duringPull: func(v *fakeVault) {
				v.mu.Lock()
				delete(v.files, "p.md")
				v.mu.Unlock()
			},
			wantLocalSet: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eng, v, d, _ := startedEngine(t, tc.cfg())
			df := syncedNote(t, eng, v, d, d.rootID, "p.md", "v1")
			tc.prepare(eng, v, d, df)
			d.onDownloadFile = func(string) { tc.duringPull(v) }

			if err := eng.resolvePath(context.Background(), "p.md"); err != nil {
				t.Fatalf("resolvePath: %v", err)
			}
			txt, ok := v.GetText("p.md")
			if ok != tc.wantLocalSet || (ok && txt != tc.wantLocal) {
				t.Fatalf("local = %q (exists %v), want %q (exists %v)", txt, ok, tc.wantLocal, tc.wantLocalSet)
			}
			if high, _, _ := eng.queue.Counts(); high == 0 {
				t.Fatalf("expected a retry queued for the changed path")
			}
		})
	}
}

func TestDriveAccountChangeResetsSyncScope(t *testing.T) {
	tests := []struct {
		name       string
		newAccount string
		relogin    func(t *testing.T, eng *Engine)
		wantReset  bool
	}{
		{
			name:       "login with a different account resets baselines",
			newAccount: "acct-2",
			relogin: func(t *testing.T, eng *Engine) {
				if err := eng.SetRefreshToken(context.Background(), "tok-2"); err != nil {
					t.Fatalf("SetRefreshToken: %v", err)
				}
			},
			wantReset: true,
		},
		{
			name:       "startup with a different account resets baselines",
			newAccount: "acct-2",
			relogin: func(t *testing.T, eng *Engine) {
				if err := eng.Start(context.Background(), settings.DefaultSettings(), "MyVault", false); err != nil {
					t.Fatalf("Start: %v", err)
				}
			},
			wantReset: true,
		},
		{
			name:       "login with the same account keeps baselines",
			newAccount: "acct-1",
			relogin: func(t *testing.T, eng *Engine) {
				if err := eng.SetRefreshToken(context.Background(), "tok-2"); err != nil {
					t.Fatalf("SetRefreshToken: %v", err)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eng, v, d, s := startedEngine(t, settings.DefaultSettings())
			syncedNote(t, eng, v, d, d.rootID, "a.md", "one")
			if got := eng.cache.DriveAccount().PermissionID; got != "acct-1" {
				t.Fatalf("account recorded at start = %q, want acct-1", got)
			}

			d.mu.Lock()
			d.accountID = tc.newAccount
			d.mu.Unlock()
			tc.relogin(t, eng)

			rec, ok := eng.cache.GetFile("a.md")
			if reset := !ok || rec.LastSynced == nil; reset != tc.wantReset {
				t.Fatalf("baseline reset = %v, want %v", reset, tc.wantReset)
			}
			if got := eng.cache.DriveAccount().PermissionID; got != tc.newAccount {
				t.Fatalf("recorded account = %q, want %q", got, tc.newAccount)
			}
			if _, ok := v.GetText("a.md"); !ok {
				t.Fatalf("an account change must never delete local files")
			}
			s.mu.Lock()
			notified := strings.Contains(strings.Join(s.notices, "\n"), "different Google account")
			s.mu.Unlock()
			if notified != tc.wantReset {
				t.Fatalf("account Notice shown = %v, want %v", notified, tc.wantReset)
			}
		})
	}
}

func TestDeletionConfirmation(t *testing.T) {
	removeLocal := func(v *fakeVault, relPath string) {
		v.mu.Lock()
		delete(v.files, relPath)
		v.mu.Unlock()
	}
	tests := []struct {
		name     string
		relPath  string
		deleteIt func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, df gdrive.DriveFile, advance func(time.Duration))
		// wantTrash says whether the final resolve trashes the Drive copy.
		wantTrash bool
	}{
		{
			name:    "an in-session delete still confirms after 10 minutes",
			relPath: "n.md",
			deleteIt: func(_ *testing.T, eng *Engine, v *fakeVault, _ *fakeDrive, _ gdrive.DriveFile, advance func(time.Duration)) {
				removeLocal(v, "n.md")
				eng.markInSessionDelete("n.md")
				advance(10 * time.Minute)
			},
			wantTrash: true,
		},
		{
			name:    "a nested file found in Obsidian's flat trash is confirmed",
			relPath: "Sub/deep/n.md",
			deleteIt: func(_ *testing.T, _ *Engine, v *fakeVault, _ *fakeDrive, _ gdrive.DriveFile, _ func(time.Duration)) {
				_ = v.Trash(context.Background(), "Sub/deep/n.md")
			},
			wantTrash: true,
		},
		{
			name:    "a file that reappeared clears an older in-session delete",
			relPath: "n.md",
			deleteIt: func(t *testing.T, eng *Engine, v *fakeVault, _ *fakeDrive, _ gdrive.DriveFile, advance func(time.Duration)) {
				eng.markInSessionDelete("n.md")
				advance(time.Second)
				if err := eng.resolvePath(context.Background(), "n.md"); err != nil {
					t.Fatalf("resolve while present: %v", err)
				}
				removeLocal(v, "n.md")
			},
			wantTrash: false,
		},
		{
			name:    "a delete that lands while the file is being checked keeps its mark",
			relPath: "n.md",
			deleteIt: func(_ *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, _ gdrive.DriveFile, advance func(time.Duration)) {
				d.onFindInParents = func() {
					d.onFindInParents = nil
					advance(time.Second)
					removeLocal(v, "n.md")
					eng.markInSessionDelete("n.md")
				}
				// This resolve may fail reading the vanished file; the mark must survive.
				_ = eng.resolvePath(context.Background(), "n.md")
			},
			wantTrash: true,
		},
		{
			name:    "a failed Drive trash keeps the delete mark for the retry",
			relPath: "n.md",
			deleteIt: func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, df gdrive.DriveFile, _ func(time.Duration)) {
				removeLocal(v, "n.md")
				eng.markInSessionDelete("n.md")
				d.mu.Lock()
				d.failTrashID = df.ID
				d.mu.Unlock()
				if err := eng.resolvePath(context.Background(), "n.md"); err == nil {
					t.Fatalf("expected the injected Drive trash failure")
				}
				d.mu.Lock()
				d.failTrashID = ""
				d.mu.Unlock()
			},
			wantTrash: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
			clock := time.UnixMilli(1_700_000_000_000)
			eng.now = func() time.Time { return clock }
			advance := func(dur time.Duration) { clock = clock.Add(dur) }

			parentID := d.rootID
			if dir, _ := splitParentAndName(tc.relPath); dir != "" {
				var path string
				for seg := range strings.SplitSeq(dir, "/") {
					fld := d.SeedFolder(parentID, seg)
					path = strings.TrimPrefix(path+"/"+seg, "/")
					_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{DriveFolderID: fld.ID, ParentID: parentID, Name: seg, Path: path}})
					parentID = fld.ID
				}
			}
			df := syncedNote(t, eng, v, d, parentID, tc.relPath, "v1")

			tc.deleteIt(t, eng, v, d, df, advance)
			if err := eng.resolvePath(ctx, tc.relPath); err != nil {
				t.Fatalf("resolvePath: %v", err)
			}
			if got := d.nodes[df.ID].file.Trashed; got != tc.wantTrash {
				t.Fatalf("Drive copy trashed = %v, want %v", got, tc.wantTrash)
			}
		})
	}
}

func TestDeleteMarkForFileGoneEverywhereIsCleared(t *testing.T) {
	ctx := context.Background()
	eng, v, _, _ := startedEngine(t, settings.DefaultSettings())
	// A scratch note deleted before it was ever uploaded.
	if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "delete", Path: "Untitled.md"}); err != nil {
		t.Fatalf("OnVaultEvent: %v", err)
	}
	if !eng.hasInSessionDelete("Untitled.md") {
		t.Fatalf("setup: expected an in-session delete mark")
	}
	if _, ok := v.GetText("Untitled.md"); ok {
		t.Fatalf("setup: the note should not exist")
	}
	if err := eng.resolvePath(ctx, "Untitled.md"); err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	if eng.hasInSessionDelete("Untitled.md") {
		t.Fatalf("the mark outlived a resolve that found the file gone on both sides")
	}
}

func TestEngineTrashIsNotRecordedAsUserDelete(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	df := syncedNote(t, eng, v, d, d.rootID, "e.md", "v1")
	_ = d.TrashFile(ctx, df.ID, otherClientStamp)
	if err := eng.resolvePath(ctx, "e.md"); err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	if _, ok := v.GetText("e.md"); ok {
		t.Fatalf("setup: expected the Drive trash mirrored locally")
	}
	// Obsidian then reports the delete the engine caused.
	if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "delete", Path: "e.md"}); err != nil {
		t.Fatalf("OnVaultEvent: %v", err)
	}
	eng.echoMu.Lock()
	_, marked := eng.inSessionDeletes["e.md"]
	eng.echoMu.Unlock()
	if marked {
		t.Fatalf("the engine's own trash was recorded as a user deletion")
	}
}

func TestTrashEmptyDriveFolderWaitsForBusyPaths(t *testing.T) {
	tests := []struct {
		name string
		// makeBusy occupies a path inside Docs and returns how to finish that work.
		makeBusy func(t *testing.T, eng *Engine) (finish func())
	}{
		{
			name: "a queued sibling task",
			makeBusy: func(t *testing.T, eng *Engine) func() {
				eng.queue.Enqueue("Docs/b.md", PriorityHigh, "test", eng.now(), 0)
				return func() {
					task, ok := eng.queue.PopNext(false)
					if !ok || task.Path != "Docs/b.md" {
						t.Fatalf("expected the queued sibling, got %+v", task)
					}
					if err := eng.executeTask(context.Background(), task); err != nil {
						t.Fatalf("executeTask: %v", err)
					}
					eng.finishTask(task)
				}
			},
		},
		{
			name: "a locked path, followed by any finished task",
			makeBusy: func(t *testing.T, eng *Engine) func() {
				release, err := eng.pathLocks.Acquire(context.Background(), "Docs/new.md")
				if err != nil {
					t.Fatalf("Acquire: %v", err)
				}
				return func() {
					release()
					eng.queue.Enqueue("other.md", PriorityHigh, "test", eng.now(), 0)
					task, _ := eng.queue.PopNext(false)
					eng.finishTask(task)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			eng, _, d, _ := startedEngine(t, settings.DefaultSettings())
			fld := d.SeedFolder(d.rootID, "Docs")
			_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{DriveFolderID: fld.ID, ParentID: d.rootID, Name: "Docs", Path: "Docs"}})

			finish := tc.makeBusy(t, eng)
			eng.trashDriveFolderIfEmpty(ctx, "Docs")
			if d.nodes[fld.ID].file.Trashed {
				t.Fatalf("folder trashed while a path inside it was busy")
			}
			finish()
			runQueueIgnoringPause(t, eng)
			if !d.nodes[fld.ID].file.Trashed {
				t.Fatalf("expected the deferred check to trash the empty folder once the work inside it finished")
			}
		})
	}
}

func TestLoginUndoneWhenAccountCheckFails(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	syncedNote(t, eng, v, d, d.rootID, "a.md", "one")
	d.mu.Lock()
	d.accountErr = errors.New("about.get: 503")
	d.mu.Unlock()

	if err := eng.SetRefreshToken(ctx, "tok-2"); err == nil {
		t.Fatalf("expected the login to fail when the account can't be confirmed")
	}
	if !eng.NeedsLogin() || eng.auth.HasRefreshToken() {
		t.Fatalf("expected the login undone (NeedsLogin=%v, token kept=%v)", eng.NeedsLogin(), eng.auth.HasRefreshToken())
	}
	if rec, ok := eng.cache.GetFile("a.md"); !ok || rec.LastSynced == nil {
		t.Fatalf("baselines must not change when the account is unknown")
	}
}
