package syncengine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// faultyStore wraps a Store and fails PutFile for chosen paths and, when
// set, ResetSyncScope (failReset) or MigrateFilePath (failMigrate).
type faultyStore struct {
	syncstate.Store
	mu          sync.Mutex
	failPut     map[string]bool
	failReset   bool
	failMigrate bool
}

func (s *faultyStore) MigrateFilePath(ctx context.Context, oldPath, newPath string, updated syncstate.FileRecord) error {
	s.mu.Lock()
	fail := s.failMigrate
	s.mu.Unlock()
	if fail {
		return errors.New("injected MigrateFilePath failure")
	}
	return s.Store.MigrateFilePath(ctx, oldPath, newPath, updated)
}

func (s *faultyStore) PutFile(ctx context.Context, rec syncstate.FileRecord) error {
	s.mu.Lock()
	fail := s.failPut[rec.Path]
	s.mu.Unlock()
	if fail {
		return errors.New("injected PutFile failure")
	}
	return s.Store.PutFile(ctx, rec)
}

func (s *faultyStore) ResetSyncScope(ctx context.Context) error {
	s.mu.Lock()
	fail := s.failReset
	s.mu.Unlock()
	if fail {
		return errors.New("injected ResetSyncScope failure")
	}
	return s.Store.ResetSyncScope(ctx)
}

func TestForgettingRemovedFolderKeepsSameNamedTwin(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	a := d.SeedFolder(d.rootID, "Sub")
	b := d.SeedFolder(d.rootID, "Sub")
	deep := d.SeedFolder(b.ID, "Deep")
	_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{
		{DriveFolderID: a.ID, ParentID: d.rootID, Name: "Sub", Path: "Sub"},
		{DriveFolderID: b.ID, ParentID: d.rootID, Name: "Sub", Path: "Sub"},
		{DriveFolderID: deep.ID, ParentID: b.ID, Name: "Deep", Path: "Sub/Deep"},
	})
	syncedNote(t, eng, v, d, deep.ID, "Sub/Deep/x.md", "x")

	d.mu.Lock()
	delete(d.nodes, a.ID)
	d.changes = []gdrive.ChangeItem{{FileID: a.ID, Removed: true}}
	d.mu.Unlock()
	if err := eng.pollDriveChangesOnce(ctx); err != nil {
		t.Fatalf("poll: %v", err)
	}
	drainQueueForTest(t, ctx, eng)

	if len(eng.cache.GetFoldersByPath("Sub/Deep")) != 1 {
		t.Fatalf("the live twin's subfolder was forgotten: %+v", eng.cache.GetFoldersByPath("Sub/Deep"))
	}
	if rec, _ := eng.cache.GetFile("Sub/Deep/x.md"); rec.Conflict != nil {
		t.Fatalf("a live file under the twin became a conflict: %+v", rec.Conflict)
	}
}

func TestFolderLeavingTheVaultKeepsLocalFiles(t *testing.T) {
	tests := []struct {
		name string
		// leave changes the Drive folder and returns its new metadata.
		leave func(d *fakeDrive, fld gdrive.DriveFile) gdrive.DriveFile
	}{
		{
			name: "moved out of the vault folder",
			leave: func(d *fakeDrive, fld gdrive.DriveFile) gdrive.DriveFile {
				d.nodes[fld.ID].file.Parents = []string{"my-drive-archive"}
				return d.nodes[fld.ID].file
			},
		},
		{
			name: "renamed to .trash",
			leave: func(d *fakeDrive, fld gdrive.DriveFile) gdrive.DriveFile {
				d.nodes[fld.ID].file.Name = ".trash"
				return d.nodes[fld.ID].file
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
			fld := d.SeedFolder(d.rootID, "Sub")
			_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{DriveFolderID: fld.ID, ParentID: d.rootID, Name: "Sub", Path: "Sub"}})
			const n = 3
			for i := range n {
				syncedNote(t, eng, v, d, fld.ID, fmt.Sprintf("Sub/n%d.md", i), fmt.Sprintf("note %d", i))
			}

			d.mu.Lock()
			cur := tc.leave(d, fld)
			d.changes = []gdrive.ChangeItem{{FileID: fld.ID, File: &cur}}
			d.mu.Unlock()
			if err := eng.pollDriveChangesOnce(ctx); err != nil {
				t.Fatalf("poll: %v", err)
			}
			drainQueueForTest(t, ctx, eng)

			for i := range n {
				p := fmt.Sprintf("Sub/n%d.md", i)
				if _, ok := v.GetText(p); !ok {
					t.Fatalf("%s was deleted or moved locally when its Drive folder left the vault", p)
				}
				if rec, _ := eng.cache.GetFile(p); !hasMissingConflict(rec) {
					t.Fatalf("%s: expected a missing conflict, got %+v", p, rec.Conflict)
				}
				if _, name := splitParentAndName(p); hasText(v, ".trash/"+name) {
					t.Fatalf("%s was renamed into an excluded folder", p)
				}
			}
			if len(eng.cache.GetFoldersByPath("Sub")) != 0 {
				t.Fatalf("expected the departed folder forgotten")
			}
			if eng.IsPaused() {
				t.Fatalf("nothing was deleted, so the guard must not pause")
			}
		})
	}
}

// hasText reports whether the fake vault has a file at relPath.
func hasText(v *fakeVault, relPath string) bool {
	_, ok := v.GetText(relPath)
	return ok
}

func TestGuardLeavesCallerSliceAndCountsAfterDedupe(t *testing.T) {
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	var paths []string
	for i := range massMissingThreshold - 5 {
		p := fmt.Sprintf("f%02d.md", i)
		syncedNote(t, eng, v, d, d.rootID, p, "x")
		paths = append(paths, p, p) // every path listed twice
	}
	slices.Reverse(paths)
	before := slices.Clone(paths)
	if eng.guardMassMissing(context.Background(), guardSourceFullScan, paths) {
		t.Fatalf("%d unique paths must not trip a threshold of %d", len(paths)/2, massMissingThreshold)
	}
	if !slices.Equal(paths, before) {
		t.Fatalf("the guard reordered or zeroed the caller's slice")
	}
}

func TestEngineTrashOfMissingFileRecordsNoEcho(t *testing.T) {
	ctx := context.Background()
	eng, _, _, _ := startedEngine(t, settings.DefaultSettings())
	if err := eng.trashLocal(ctx, "ghost.md"); err != nil {
		t.Fatalf("trashLocal: %v", err)
	}
	// A real delete at that path shortly after must still register.
	if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "delete", Path: "ghost.md"}); err != nil {
		t.Fatalf("OnVaultEvent: %v", err)
	}
	if !eng.hasInSessionDelete("ghost.md") {
		t.Fatalf("a user delete was swallowed by an echo of trashing a missing file")
	}
}

func TestStaleRecordQueuesEmptyFolderCheck(t *testing.T) {
	ctx := context.Background()
	eng, _, d, _ := startedEngine(t, settings.DefaultSettings())
	fld := d.SeedFolder(d.rootID, "Docs")
	_ = eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{DriveFolderID: fld.ID, ParentID: d.rootID, Name: "Docs", Path: "Docs"}})
	// A record whose file is already gone on both sides.
	if err := eng.cache.PutFile(ctx, syncstate.FileRecord{Path: "Docs/y.md"}); err != nil {
		t.Fatalf("PutFile: %v", err)
	}

	if err := eng.resolvePath(ctx, "Docs/y.md"); err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	runQueueIgnoringPause(t, eng)
	if !d.nodes[fld.ID].file.Trashed {
		t.Fatalf("expected the now-empty Drive folder trashed after its last record was cleaned up")
	}
}

func TestKeepDriveProtectsKeystrokesDuringRestore(t *testing.T) {
	eng, v, d, df := setupMissingNote(t)
	typed := false
	d.onGetFileMeta = func(fileID string) {
		if fileID == df.ID && !typed {
			typed = true
			v.SetFile("note.md", "v3 typed during the restore", 1_700_000_000_900)
		}
	}
	err := eng.ResolveVersionConflict(context.Background(), settings.ResolveVersionConflictRequest{Path: "note.md", Winner: "drive", DriveFileID: df.ID})
	if err == nil || !strings.Contains(err.Error(), "changed locally") {
		t.Fatalf("expected a changed-locally error, got %v", err)
	}
	if txt, _ := v.GetText("note.md"); txt != "v3 typed during the restore" {
		t.Fatalf("local = %q, the keystrokes were overwritten", txt)
	}
}
