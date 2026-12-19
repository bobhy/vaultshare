package syncengine

import (
	"context"
	"strings"
	"sync"
	"testing"

	"vaultshare/go/merge"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

func TestUpdateSettings(t *testing.T) {
	ctx := context.Background()

	t.Run("non-root setting change keeps sync baseline", func(t *testing.T) {
		eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
		syncedNote(t, eng, v, d, d.rootID, "keep.md", "v1")

		cfg := settings.DefaultSettings()
		cfg.FullScanIntervalMin = 15
		if err := eng.UpdateSettings(ctx, cfg); err != nil {
			t.Fatalf("UpdateSettings: %v", err)
		}
		if rec, ok := eng.cache.GetFile("keep.md"); !ok || rec.LastSynced == nil {
			t.Fatalf("expected baseline preserved after non-root UpdateSettings, got %+v", rec)
		}
	})

	t.Run("changing SyncRootFolder resets sync scope", func(t *testing.T) {
		eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
		syncedNote(t, eng, v, d, d.rootID, "keep.md", "v1")

		cfg := settings.DefaultSettings()
		cfg.SyncRootFolder = "OtherRoot"
		if err := eng.UpdateSettings(ctx, cfg); err != nil {
			t.Fatalf("UpdateSettings: %v", err)
		}
		if rec, ok := eng.cache.GetFile("keep.md"); ok && rec.LastSynced != nil {
			t.Fatalf("expected sync baseline reset on SyncRootFolder change, got %+v", rec)
		}
	})
}

func TestGetConflictContent(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	v.SetFile("note.md", "local text", 1_700_000_000_100)
	v.SetFile("pic.png", string([]byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01}), 1_700_000_000_100)
	df1 := d.SeedFile(d.rootID, "note.md", "drive-1 text", 1_700_000_000_200, "r1")
	df2 := d.SeedFile(d.rootID, "note.md", "drive-2 text", 1_700_000_000_300, "r2")
	if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
		Path:     "note.md",
		MimeType: "text/markdown",
		DriveVersions: []syncstate.DriveVersionState{
			{FileID: df1.ID, Name: "note.md", MimeType: "text/markdown"},
			{FileID: df2.ID, Name: "note.md", MimeType: "text/markdown"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("local text", func(t *testing.T) {
		got, err := eng.GetConflictContent(ctx, settings.GetConflictContentRequest{Path: "note.md", Source: "local"})
		if err != nil || got.IsBinary || got.Text != "local text" {
			t.Fatalf("GetConflictContent(local) = (%+v, %v)", got, err)
		}
	})

	t.Run("local binary", func(t *testing.T) {
		got, err := eng.GetConflictContent(ctx, settings.GetConflictContentRequest{Path: "pic.png", Source: "local"})
		if err != nil || !got.IsBinary || got.Text != "" || got.Size != 6 {
			t.Fatalf("GetConflictContent(binary) = (%+v, %v)", got, err)
		}
	})

	t.Run("drive defaults to first candidate", func(t *testing.T) {
		got, err := eng.GetConflictContent(ctx, settings.GetConflictContentRequest{Path: "note.md", Source: "drive"})
		if err != nil || got.Text != "drive-1 text" {
			t.Fatalf("GetConflictContent(drive default) = (%+v, %v)", got, err)
		}
	})

	t.Run("drive explicit fileId", func(t *testing.T) {
		got, err := eng.GetConflictContent(ctx, settings.GetConflictContentRequest{Path: "note.md", Source: "drive", FileID: df2.ID})
		if err != nil || got.Text != "drive-2 text" {
			t.Fatalf("GetConflictContent(drive df2) = (%+v, %v)", got, err)
		}
	})

	t.Run("drive missing fileId error", func(t *testing.T) {
		if _, err := eng.GetConflictContent(ctx, settings.GetConflictContentRequest{Path: "untracked.md", Source: "drive"}); err == nil {
			t.Fatal("expected error when no Drive fileId is available")
		}
	})

	t.Run("unknown source error", func(t *testing.T) {
		if _, err := eng.GetConflictContent(ctx, settings.GetConflictContentRequest{Path: "note.md", Source: "cloud"}); err == nil {
			t.Fatal("expected error for unknown source")
		}
	})
}

func TestClearMarkerConflict(t *testing.T) {
	ctx := context.Background()

	t.Run("rejects empty path", func(t *testing.T) {
		eng, _, _, _ := startedEngine(t, settings.DefaultSettings())
		if err := eng.ClearMarkerConflict(ctx, "   "); err == nil {
			t.Fatal("expected error on empty path")
		}
	})

	t.Run("rejects when markers remain in file", func(t *testing.T) {
		eng, v, _, _ := startedEngine(t, settings.DefaultSettings())
		v.SetFile("m.md", "`<<<<< conflict`\n`===== A1`\na\n`===== A2`\nb\n`>>>>> conflict`\n", 1_700_000_000_100)
		if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
			Path:     "m.md",
			Conflict: &syncstate.ConflictState{Kind: syncstate.ConflictMarkers},
		}); err != nil {
			t.Fatal(err)
		}
		if err := eng.ClearMarkerConflict(ctx, "m.md"); err == nil {
			t.Fatal("expected error while conflict markers are still present")
		}
	})

	t.Run("rejects untracked path", func(t *testing.T) {
		eng, v, _, _ := startedEngine(t, settings.DefaultSettings())
		v.SetFile("untracked.md", "clean text", 1_700_000_000_100)
		if err := eng.ClearMarkerConflict(ctx, "untracked.md"); err == nil {
			t.Fatal("expected error for untracked path")
		}
	})

	t.Run("clears flag and enqueues PriorityHigh when markers removed", func(t *testing.T) {
		eng, v, _, _ := startedEngine(t, settings.DefaultSettings())
		v.SetFile("m.md", "resolved cleanly\n", 1_700_000_000_100)
		if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
			Path:     "m.md",
			Conflict: &syncstate.ConflictState{Kind: syncstate.ConflictMarkers},
		}); err != nil {
			t.Fatal(err)
		}
		if err := eng.ClearMarkerConflict(ctx, "m.md"); err != nil {
			t.Fatalf("ClearMarkerConflict: %v", err)
		}
		rec, ok := eng.cache.GetFile("m.md")
		if !ok || rec.Conflict != nil {
			t.Fatalf("expected conflict cleared, got %+v", rec)
		}
		if !eng.isQueuedForTest("m.md") {
			t.Fatal("expected m.md enqueued after clearing marker conflict")
		}
	})
}

func TestResolveVersionConflictMergeAndValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("validation errors", func(t *testing.T) {
		eng, _, _, _ := startedEngine(t, settings.DefaultSettings())
		if err := eng.ResolveVersionConflict(ctx, settings.ResolveVersionConflictRequest{Path: "", Winner: "local"}); err == nil {
			t.Fatal("expected error on empty path")
		}
		if err := eng.ResolveVersionConflict(ctx, settings.ResolveVersionConflictRequest{Path: "a.md", Winner: "bogus"}); err == nil {
			t.Fatal("expected error on unknown winner")
		}
		if err := eng.ResolveVersionConflict(ctx, settings.ResolveVersionConflictRequest{Path: "pic.png", Winner: "merge"}); err == nil {
			t.Fatal("expected error when merging binary file")
		}
		if err := eng.ResolveVersionConflict(ctx, settings.ResolveVersionConflictRequest{Path: "missing.md", Winner: "merge"}); err == nil {
			t.Fatal("expected error when no live Drive copy exists")
		}
	})

	t.Run("manual merge combines local and live Drive copy", func(t *testing.T) {
		eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
		v.SetFile("m.md", "local version\n", 1_700_000_000_100)
		d.SeedFile(d.rootID, "m.md", "drive version\n", 1_700_000_000_200, "r1")
		if err := eng.ResolveVersionConflict(ctx, settings.ResolveVersionConflictRequest{Path: "m.md", Winner: "merge"}); err != nil {
			t.Fatalf("ResolveVersionConflict(merge): %v", err)
		}
		got, ok := v.GetText("m.md")
		if !ok || !strings.Contains(got, "local version") || !strings.Contains(got, "drive version") {
			t.Fatalf("merged local text missing both sides: ok=%v %q", ok, got)
		}
		if !merge.HasConflictMarkersWith(got, merge.MarkerStyleBacktick) {
			t.Fatalf("expected backtick conflict markers for 2-way divergent merge: %q", got)
		}
	})
}

func TestResolveVersionConflictKeepLocalAbortsWhenDriveChanged(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	v.SetFile("note.md", "local choice\n", 1_700_000_000_100)
	primary := d.SeedFile(d.rootID, "note.md", "drive-v1\n", 1_700_000_000_200, "r1")
	dup := d.SeedFile(d.rootID, "note.md", "drive-dup\n", 1_700_000_000_250, "r2")
	if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
		Path: "note.md",
		Conflict: &syncstate.ConflictState{
			Kind:         syncstate.ConflictVersions,
			Summary:      "2 Drive versions in conflict",
			DetectedAtMs: 1_700_000_000_300,
		},
		DriveVersions: []syncstate.DriveVersionState{driveFileToState(primary), driveFileToState(dup)},
	}); err != nil {
		t.Fatalf("seed conflict record: %v", err)
	}

	var uploads int
	d.SetBeforeUpdateHook(func(string) { uploads++ })
	var once sync.Once
	d.mu.Lock()
	d.onGetFileMeta = func(fileID string) {
		if fileID != primary.ID {
			return
		}
		once.Do(func() {
			d.UpdateRemoteFile(primary.ID, "newer-remote\n", 1_700_000_000_900)
		})
	}
	d.mu.Unlock()

	err := eng.ResolveVersionConflict(ctx, settings.ResolveVersionConflictRequest{
		Path:   "note.md",
		Winner: "local",
	})
	if err == nil || !strings.Contains(err.Error(), "changed on Drive") {
		t.Fatalf("expected error containing %q, got %v", "changed on Drive", err)
	}
	if uploads != 0 {
		t.Fatalf("expected 0 uploads after abort, got %d", uploads)
	}
	if dupMeta, found, _ := d.GetFileMeta(ctx, dup.ID); !found || dupMeta.Trashed {
		t.Fatalf("expected duplicate %s kept untrashed on abort, found=%v trashed=%v", dup.ID, found, dupMeta.Trashed)
	}
	if !eng.isQueuedForTest("note.md") {
		t.Fatalf("expected note.md re-queued after pre-upload abort")
	}
	if conflicts := eng.ListConflicts(); len(conflicts) != 1 || conflicts[0].Path != "note.md" {
		t.Fatalf("expected conflict on note.md preserved, got %+v", conflicts)
	}
}

func TestPullDownloadsBeforeEnteringOpenFileLock(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	df := syncedNote(t, eng, v, d, d.rootID, "open.md", "v1")
	d.UpdateRemoteFile(df.ID, "v2 from drive", 1_700_000_000_500)

	var order []string
	d.onDownloadFile = func(string) { order = append(order, "download") }
	v.onLock = func(_ string, enter bool) {
		if enter {
			order = append(order, "lock-enter")
		}
	}

	if err := eng.resolvePath(ctx, "open.md"); err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	if len(order) < 2 || order[0] != "download" || order[1] != "lock-enter" {
		t.Fatalf("expected download before lock-enter, got %v", order)
	}
}

func TestResolutionPoliciesAndPlainMarkers(t *testing.T) {
	ctx := context.Background()

	t.Run("ResolutionKeepOldest picks older mtime", func(t *testing.T) {
		cfg := settings.DefaultSettings()
		cfg.SyncResolution = []string{settings.ResolutionKeepOldest, settings.ResolutionManual}
		eng, v, d, _ := startedEngine(t, cfg)
		df := syncedNote(t, eng, v, d, d.rootID, "old.md", "base")
		v.SetFile("old.md", "older-local", 1_700_000_000_200)
		d.UpdateRemoteFile(df.ID, "newer-drive", 1_700_000_000_900)

		if err := eng.resolvePath(ctx, "old.md"); err != nil {
			t.Fatalf("resolvePath: %v", err)
		}
		if got, _ := v.GetText("old.md"); got != "older-local" {
			t.Fatalf("expected older-local to win KeepOldest, got %q", got)
		}
		if !driveHasFile(d, "old.md", "older-local") {
			t.Fatalf("expected older-local pushed to Drive")
		}
	})

	t.Run("plain conflict markers used for non-markdown text files", func(t *testing.T) {
		eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
		df := syncedNote(t, eng, v, d, d.rootID, "notes.txt", "line1\nshared\nline3\n")
		v.SetFile("notes.txt", "line1\nlocal\nline3\n", 1_700_000_000_200)
		d.UpdateRemoteFile(df.ID, "line1\ndrive\nline3\n", 1_700_000_000_300)

		if err := eng.resolvePath(ctx, "notes.txt"); err != nil {
			t.Fatalf("resolvePath: %v", err)
		}
		got, _ := v.GetText("notes.txt")
		if !merge.HasConflictMarkersWith(got, merge.MarkerStylePlain) {
			t.Fatalf("expected plain conflict markers for .txt, got:\n%s", got)
		}
		if merge.HasConflictMarkersWith(got, merge.MarkerStyleBacktick) {
			t.Fatalf("unexpected backtick conflict markers for .txt:\n%s", got)
		}
	})
}

func TestReplayLogsAndWelcomeOrder(t *testing.T) {
	eng, _, _, _, _ := newTestEngine(t)
	eng.ReplayLogs([]settings.LogEntry{
		{TimestampMs: 1000, Severity: settings.LogWarning, Message: "prev quit warning", Detail: "timeout"},
	})
	eng.LogWelcome("2.0.2")
	eng.log(settings.LogInfo, "sync started", "")
	got := eng.GetLogs(settings.LogDebug)
	if len(got) != 3 {
		t.Fatalf("GetLogs returned %d entries, want 3: %+v", len(got), got)
	}
	if got[0].Message != "prev quit warning" ||
		got[1].Message != "Welcome to VaultShare v2.0.2" ||
		got[2].Message != "sync started" {
		t.Fatalf("unexpected log order: %+v", got)
	}
}
