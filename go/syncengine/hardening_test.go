package syncengine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

func TestEchoMapSweepingOnInsertAndHeartbeat(t *testing.T) {
	t.Run("insert sweeps expired entries across all echo maps", func(t *testing.T) {
		now := time.UnixMilli(1_700_000_000_000)
		eng := NewEngine(EngineDeps{
			Vault: newFakeVault(),
			Drive: newFakeDrive(),
			Auth:  &fakeAuth{token: "refresh-tok"},
			Store: syncstate.NewMemoryStore(),
			Sink:  &fakeSink{},
			Now:   func() time.Time { return now },
		})
		t.Cleanup(eng.Close)

		c := newCoordinatorState(eng)
		handle := func(m any) {
			if !c.handleLocal(m) {
				t.Fatalf("handleLocal rejected %T", m)
			}
		}

		// Insert initial entries at t=0 (expire at t=echoTTL).
		r1 := make(chan ack, 1)
		handle(msgLocalWriteEnd{path: "old-local.md", ok: true, md5: "m1", mtimeMs: 1, reply: r1})
		<-r1
		r2 := make(chan ack, 1)
		handle(msgRecordDriveEcho{fileID: "old-drive", md5: "d1", reply: r2})
		<-r2
		r3 := make(chan ack, 1)
		handle(msgLocalTrashEcho{path: "old-trash.md", set: true, reply: r3})
		<-r3

		// Advance past echoTTL - 5s and insert entries that stay valid past t=echoTTL+1s.
		now = now.Add(echoTTL - 5*time.Second)
		r4 := make(chan ack, 1)
		handle(msgLocalWriteEnd{path: "fresh-local.md", ok: true, md5: "m2", mtimeMs: 2, reply: r4})
		<-r4
		r5 := make(chan ack, 1)
		handle(msgRecordDriveEcho{fileID: "fresh-drive", md5: "d2", reply: r5})
		<-r5
		r6 := make(chan ack, 1)
		handle(msgLocalTrashEcho{path: "fresh-trash.md", set: true, reply: r6})
		<-r6

		if len(c.local.recentLocalWrites) != 2 || len(c.local.recentDriveWrites) != 2 || len(c.local.recentLocalTrashes) != 2 {
			t.Fatalf("expected 2 entries in each echo map before expiry, got local=%d drive=%d trash=%d",
				len(c.local.recentLocalWrites), len(c.local.recentDriveWrites), len(c.local.recentLocalTrashes))
		}

		// Advance just past the first batch's expiry (now > t0+echoTTL), then insert one new echo per map.
		now = now.Add(6 * time.Second)
		r7 := make(chan ack, 1)
		handle(msgLocalWriteEnd{path: "newest-local.md", ok: true, md5: "m3", mtimeMs: 3, reply: r7})
		<-r7
		r8 := make(chan ack, 1)
		handle(msgRecordDriveEcho{fileID: "newest-drive", md5: "d3", reply: r8})
		<-r8
		r9 := make(chan ack, 1)
		handle(msgLocalTrashEcho{path: "newest-trash.md", set: true, reply: r9})
		<-r9

		if _, ok := c.local.recentLocalWrites["old-local.md"]; ok {
			t.Fatal("expected expired recentLocalWrites entry swept on insert")
		}
		if _, ok := c.local.recentLocalWrites["fresh-local.md"]; !ok {
			t.Fatal("expected non-expired recentLocalWrites entry preserved")
		}
		if _, ok := c.local.recentDriveWrites["old-drive"]; ok {
			t.Fatal("expected expired recentDriveWrites entry swept on insert")
		}
		if _, ok := c.local.recentDriveWrites["fresh-drive"]; !ok {
			t.Fatal("expected non-expired recentDriveWrites entry preserved")
		}
		if _, ok := c.local.recentLocalTrashes["old-trash.md"]; ok {
			t.Fatal("expected expired recentLocalTrashes entry swept on insert")
		}
		if _, ok := c.local.recentLocalTrashes["fresh-trash.md"]; !ok {
			t.Fatal("expected non-expired recentLocalTrashes entry preserved")
		}
	})

	t.Run("heartbeat sweeps expired entries without new inserts", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			cfg := settings.DefaultSettings()
			cfg.FullScanIntervalMin = 24 * 60
			eng, _, vault, _ := virtualEngine(t, cfg, nil)

			// Seed stale-trash file in vault so trashLocal records an echo.
			vault.SetFile("stale-trash.md", "bye", 1_700_000_000_100)
			vault.SetFile("fresh-trash.md", "stay", 1_700_000_000_100)

			// At t=40s (20s before 1m heartbeat), insert entries that expire at t=55s.
			time.Sleep(40 * time.Second)
			synctest.Wait()
			finStale := eng.beginLocalWrite("stale-local.md")
			finStale(true, "m1", 100)
			eng.recordDriveEcho("stale-drive", "d1")
			if err := eng.trashLocal(ctx, "stale-trash.md"); err != nil {
				t.Fatalf("trashLocal stale: %v", err)
			}

			// At t=50s (10s before heartbeat), insert entries that expire at t=65s.
			// At t=50s, stale-* entries (expiring at t=55s) are still unexpired.
			time.Sleep(10 * time.Second)
			synctest.Wait()
			finFresh := eng.beginLocalWrite("fresh-local.md")
			finFresh(true, "m2", 200)
			eng.recordDriveEcho("fresh-drive", "d2")
			if err := eng.trashLocal(ctx, "fresh-trash.md"); err != nil {
				t.Fatalf("trashLocal fresh: %v", err)
			}

			// Sleep past the 1m heartbeat (to t=61s) with NO new echo insertions.
			time.Sleep(11 * time.Second)
			synctest.Wait()

			// Close stops the coordinator goroutine cleanly so reading c.local is race-free.
			eng.Close()

			local := &eng.coState.local
			if _, ok := local.recentLocalWrites["stale-local.md"]; ok {
				t.Fatal("expected stale-local.md swept by coordinator heartbeat")
			}
			if _, ok := local.recentLocalWrites["fresh-local.md"]; !ok {
				t.Fatal("expected fresh-local.md kept by coordinator heartbeat")
			}
			if _, ok := local.recentDriveWrites["stale-drive"]; ok {
				t.Fatal("expected stale-drive swept by coordinator heartbeat")
			}
			if _, ok := local.recentDriveWrites["fresh-drive"]; !ok {
				t.Fatal("expected fresh-drive kept by coordinator heartbeat")
			}
			if _, ok := local.recentLocalTrashes["stale-trash.md"]; ok {
				t.Fatal("expected stale-trash.md swept by coordinator heartbeat")
			}
			if _, ok := local.recentLocalTrashes["fresh-trash.md"]; !ok {
				t.Fatal("expected fresh-trash.md kept by coordinator heartbeat")
			}
		})
	})
}

func TestMsgClaimPendingCreateCancelsHeldDelete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := settings.DefaultSettings()
		cfg.FullScanIntervalMin = 24 * 60
		eng, _, vault, _ := virtualEngine(t, cfg, nil)

		// Baseline sync old.md so holdPendingDelete holds it in pendingDeletes.
		localEdit(t, eng, vault, "old.md", "same body", "create")
		time.Sleep(time.Minute)
		synctest.Wait()

		// Record a pending create for new.md and a held pending delete for old.md.
		eng.recordPendingCreate("new.md", int64(len("same body")))
		eng.holdPendingDelete("old.md")
		synctest.Wait()

		claimed := call(eng, func(r chan bool) any {
			return msgClaimPendingCreate{oldPath: "old.md", candPath: "new.md", reply: r}
		})
		if !claimed {
			t.Fatal("expected msgClaimPendingCreate to claim pending create")
		}
		// Drain the correlated rename task immediately, before the delete timer would have fired.
		synctest.Wait()

		// Advance past renameCorrelateDelay: the canceled old.md delete timer must NOT fire.
		time.Sleep(2 * renameCorrelateDelay)
		synctest.Wait()

		if eng.isQueuedForTest("old.md") {
			t.Fatal("expected old.md not re-enqueued by expired pending delete timer")
		}
		// Close coordinator before reading local.pendingDeletes directly.
		eng.Close()
		if _, ok := eng.coState.local.pendingDeletes["old.md"]; ok {
			t.Fatal("expected pendingDeletes[old.md] deleted by msgClaimPendingCreate")
		}
	})
}

type failTokenStore struct {
	syncstate.Store
	mu  sync.Mutex
	err error
}

func (s *failTokenStore) PutMeta(ctx context.Context, key string, value any) error {
	if key == syncstate.MetaKeyChangeToken {
		s.mu.Lock()
		err := s.err
		s.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return s.Store.PutMeta(ctx, key, value)
}

func TestFinishJobLogsWarningOnChangeTokenCommitFailure(t *testing.T) {
	t.Run("non-cancellation error logs LogWarning", func(t *testing.T) {
		ctx := context.Background()
		store := &failTokenStore{Store: syncstate.NewMemoryStore()}
		eng, _, d, _, _ := newTestEngineWithStore(t, store)
		df := d.SeedFile(d.rootID, "a.md", "hello", 1_700_000_000_100, "rev-1")

		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
			t.Fatalf("Start: %v", err)
		}
		d.mu.Lock()
		dfCopy := d.nodes[df.ID].file
		d.changes = []gdrive.ChangeItem{{FileID: df.ID, File: &dfCopy}}
		d.mu.Unlock()
		if err := eng.pollDriveChangesOnce(ctx); err != nil {
			t.Fatalf("pollDriveChangesOnce: %v", err)
		}

		store.mu.Lock()
		store.err = errors.New("indexeddb quota exceeded")
		store.mu.Unlock()

		task := eng.takeJobIgnoringHoldsForTest()
		if task == nil {
			t.Fatal("expected queued task")
		}
		err := eng.executeTask(ctx, task)
		eng.finishJob(ctx, task, err)
		if err != nil {
			t.Fatalf("executeTask: %v", err)
		}

		var foundWarn bool
		for _, entry := range eng.GetLogs(settings.LogWarning) {
			if entry.Severity == settings.LogWarning &&
				strings.Contains(entry.Message, "Failed to commit Drive change token") &&
				strings.Contains(entry.Detail, "indexeddb quota exceeded") {
				foundWarn = true
				break
			}
		}
		if !foundWarn {
			t.Fatalf("expected LogWarning for failed PutChangeToken, got logs: %+v", eng.GetLogs(settings.LogDebug))
		}
	})

	t.Run("context.Canceled does not log warning", func(t *testing.T) {
		ctx := context.Background()
		store := &failTokenStore{Store: syncstate.NewMemoryStore()}
		eng, _, d, _, _ := newTestEngineWithStore(t, store)
		df := d.SeedFile(d.rootID, "b.md", "hello", 1_700_000_000_100, "rev-1")

		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
			t.Fatalf("Start: %v", err)
		}
		d.mu.Lock()
		dfCopy := d.nodes[df.ID].file
		d.changes = []gdrive.ChangeItem{{FileID: df.ID, File: &dfCopy}}
		d.mu.Unlock()
		if err := eng.pollDriveChangesOnce(ctx); err != nil {
			t.Fatalf("pollDriveChangesOnce: %v", err)
		}

		store.mu.Lock()
		store.err = context.Canceled
		store.mu.Unlock()

		task := eng.takeJobIgnoringHoldsForTest()
		if task == nil {
			t.Fatal("expected queued task")
		}
		err := eng.executeTask(ctx, task)
		eng.finishJob(ctx, task, err)

		for _, entry := range eng.GetLogs(settings.LogWarning) {
			if strings.Contains(entry.Message, "Failed to commit Drive change token") {
				t.Fatalf("unexpected LogWarning on context.Canceled: %+v", entry)
			}
		}
	})
}

func TestGetConflictContentInvalidUTF8MarkdownIsBinary(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())

	invalidBytes := []byte{0xff, 0xfe, 'n', 'o', 't', '-', 'u', 't', 'f', '8'}
	nulBytes := []byte("hello\x00world")
	validText := "# Valid markdown\nhello\n"

	v.SetFile("bad-local.md", string(invalidBytes), 1_700_000_000_100)
	v.SetFile("nul-local.md", string(nulBytes), 1_700_000_000_100)
	v.SetFile("good.md", validText, 1_700_000_000_100)
	dfInvalid := d.SeedFile(d.rootID, "bad-drive.md", string(invalidBytes), 1_700_000_000_200, "r1")
	dfValid := d.SeedFile(d.rootID, "good.md", validText, 1_700_000_000_200, "r2")

	for _, tc := range []struct {
		name       string
		req        settings.GetConflictContentRequest
		wantBinary bool
		wantText   string
		wantSize   int64
	}{
		{
			name:       "local .md with invalid UTF-8 is binary",
			req:        settings.GetConflictContentRequest{Path: "bad-local.md", Source: "local"},
			wantBinary: true,
			wantSize:   int64(len(invalidBytes)),
		},
		{
			name:       "local .md with NUL byte is binary",
			req:        settings.GetConflictContentRequest{Path: "nul-local.md", Source: "local"},
			wantBinary: true,
			wantSize:   int64(len(nulBytes)),
		},
		{
			name:       "drive .md with invalid UTF-8 is binary",
			req:        settings.GetConflictContentRequest{Path: "bad-drive.md", Source: "drive", FileID: dfInvalid.ID},
			wantBinary: true,
			wantSize:   int64(len(invalidBytes)),
		},
		{
			name:       "local valid UTF-8 .md is text",
			req:        settings.GetConflictContentRequest{Path: "good.md", Source: "local"},
			wantBinary: false,
			wantText:   validText,
			wantSize:   int64(len(validText)),
		},
		{
			name:       "drive valid UTF-8 .md is text",
			req:        settings.GetConflictContentRequest{Path: "good.md", Source: "drive", FileID: dfValid.ID},
			wantBinary: false,
			wantText:   validText,
			wantSize:   int64(len(validText)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := eng.GetConflictContent(ctx, tc.req)
			if err != nil {
				t.Fatalf("GetConflictContent: %v", err)
			}
			if got.IsBinary != tc.wantBinary || got.Text != tc.wantText || got.Size != tc.wantSize {
				t.Fatalf("GetConflictContent = %+v, want IsBinary=%v Text=%q Size=%d",
					got, tc.wantBinary, tc.wantText, tc.wantSize)
			}
		})
	}
}

func TestGlobalStatusFullScanActiveTransitionsAndEquality(t *testing.T) {
	a := settings.GlobalStatusEvent{FullScanActive: false}
	b := settings.GlobalStatusEvent{FullScanActive: true}
	if globalStatusEqual(a, b) {
		t.Fatal("expected globalStatusEqual to return false when FullScanActive differs")
	}
	if !globalStatusEqual(b, settings.GlobalStatusEvent{FullScanActive: true}) {
		t.Fatal("expected globalStatusEqual to return true when FullScanActive matches")
	}

	ctx := context.Background()
	eng, _, _, sink := startedEngine(t, settings.DefaultSettings())
	if eng.GlobalStatus().FullScanActive {
		t.Fatal("expected FullScanActive=false before scan")
	}

	sink.mu.Lock()
	startIdx := len(sink.events)
	sink.mu.Unlock()

	if !call(eng, func(r chan bool) any { return msgFullScanBegin{reply: r} }) {
		t.Fatal("expected msgFullScanBegin to succeed")
	}
	if !eng.GlobalStatus().FullScanActive {
		t.Fatal("expected GlobalStatus().FullScanActive=true while scan active")
	}
	call(eng, func(r chan ack) any { return msgFullScanEnd{reply: r} })
	if eng.GlobalStatus().FullScanActive {
		t.Fatal("expected GlobalStatus().FullScanActive=false after scan end")
	}

	if err := eng.runFullScan(ctx); err != nil {
		t.Fatalf("runFullScan: %v", err)
	}

	sink.mu.Lock()
	events := slices.Clone(sink.events[startIdx:])
	sink.mu.Unlock()

	var sawTrue, sawFalseAfterTrue bool
	for _, ev := range events {
		if ev.FullScanActive {
			sawTrue = true
		} else if sawTrue {
			sawFalseAfterTrue = true
		}
	}
	if !sawTrue || !sawFalseAfterTrue {
		t.Fatalf("expected FullScanActive true->false transitions in sink events, got %+v", events)
	}
}

func TestSyncStatusSnapshotFailingPathsAndAccountCheckPending(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	eng := NewEngine(EngineDeps{
		Vault: newFakeVault(),
		Drive: newFakeDrive(),
		Auth:  &fakeAuth{token: "refresh-tok"},
		Store: syncstate.NewMemoryStore(),
		Sink:  &fakeSink{},
		Now:   func() time.Time { return now },
	})
	t.Cleanup(eng.Close)

	snap0 := eng.GetStatusSnapshot()
	if snap0.FailingPaths == nil || len(snap0.FailingPaths) != 0 {
		t.Fatalf("expected non-nil empty FailingPaths initially, got %#v", snap0.FailingPaths)
	}
	if snap0.AccountCheckPending {
		t.Fatal("expected AccountCheckPending=false initially")
	}

	eng.setLoginPending(true)
	if !eng.GetStatusSnapshot().AccountCheckPending {
		t.Fatal("expected AccountCheckPending=true while loginPending")
	}
	eng.setLoginPending(false)
	if eng.GetStatusSnapshot().AccountCheckPending {
		t.Fatal("expected AccountCheckPending=false after clearing loginPending")
	}

	failTask := func(p string, msg string) {
		task := &SyncTask{Kind: TaskSync, Path: p}
		eng.finishJob(context.Background(), task, errors.New(msg))
	}

	// below retryWarnAfter (2 attempts) must be omitted.
	failTask("below.md", "transient-1")
	failTask("below.md", "transient-2")

	// z.md has 3 attempts; a.md has 4 attempts -> sorted ascending (a.md, z.md).
	failTask("z.md", "z-err-1")
	failTask("z.md", "z-err-2")
	failTask("z.md", "z-err-3")

	failTask("a.md", "a-err-1")
	failTask("a.md", "a-err-2")
	failTask("a.md", "a-err-3")
	failTask("a.md", "a-err-4")

	snap := eng.GetStatusSnapshot()
	if len(snap.FailingPaths) != 2 {
		t.Fatalf("expected 2 failing paths, got %+v", snap.FailingPaths)
	}
	if snap.FailingPaths[0].Path != "a.md" ||
		snap.FailingPaths[0].Attempts != 4 ||
		snap.FailingPaths[0].LastError != "a-err-4" ||
		snap.FailingPaths[0].NextRetryAtMs <= now.UnixMilli() {
		t.Fatalf("unexpected first failing path entry: %+v", snap.FailingPaths[0])
	}
	if snap.FailingPaths[1].Path != "z.md" ||
		snap.FailingPaths[1].Attempts != 3 ||
		snap.FailingPaths[1].LastError != "z-err-3" ||
		snap.FailingPaths[1].NextRetryAtMs <= now.UnixMilli() {
		t.Fatalf("unexpected second failing path entry: %+v", snap.FailingPaths[1])
	}

	// Success removes a.md from FailingPaths.
	eng.finishJob(context.Background(), &SyncTask{Kind: TaskSync, Path: "a.md"}, nil)
	snapAfter := eng.GetStatusSnapshot()
	if len(snapAfter.FailingPaths) != 1 || snapAfter.FailingPaths[0].Path != "z.md" {
		t.Fatalf("expected only z.md after a.md succeeded, got %+v", snapAfter.FailingPaths)
	}
}

func TestB214PausedNotices(t *testing.T) {
	ctx := context.Background()
	store := syncstate.NewMemoryStore()
	if err := store.PutMeta(ctx, syncstate.MetaKeyEngineState, syncstate.EngineStateMeta{Paused: true}); err != nil {
		t.Fatal(err)
	}
	eng, _, _, _, sink := newTestEngineWithStore(t, store)
	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}

	notices := noticesOf(sink)
	if !strings.Contains(notices, "Sync status or the command palette") || strings.Contains(notices, "in Settings") {
		t.Fatalf("unexpected pauseNoticeMessage: %q", notices)
	}

	sink.mu.Lock()
	sink.notices = nil
	sink.mu.Unlock()

	cfg := settings.DefaultSettings()
	cfg.SyncRootFolder = "OtherFolder"
	if err := eng.UpdateSettings(ctx, cfg); err != nil {
		t.Fatalf("UpdateSettings while paused: %v", err)
	}
	want := "Sync root folder updated and local sync baselines reset. Sync is paused; run Resume sync to continue."
	if got := noticesOf(sink); !strings.Contains(got, want) {
		t.Fatalf("expected paused UpdateSettings notice %q, got %q", want, got)
	}
}

func TestFindDriveFilesAtPathDiscoversUncachedSubfoldersWithoutCreating(t *testing.T) {
	ctx := context.Background()

	t.Run("discovers nested preexisting folders, caches them, and merges without creating folders", func(t *testing.T) {
		eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
		// Preexisting nested Drive folder hierarchy, NOT cached in eng.cache yet (no Full Scan).
		projects := d.SeedFolder(d.rootID, "Projects")
		sub := d.SeedFolder(projects.ID, "Sub")
		// Also create a trashed folder of the same name that must be ignored.
		trashedProjects := d.SeedFolder(d.rootID, "Projects")
		d.SetTrashed(trashedProjects.ID, true)

		remoteFile := d.SeedFile(sub.ID, "note.md", "line1\nshared\nline3-drive\n", 1_700_000_000_200, "rev-1")
		v.SetFile("Projects/Sub/note.md", "line1-local\nshared\nline3\n", 1_700_000_000_100)

		nodeCountBefore := len(d.nodes)
		if err := eng.resolvePath(ctx, "Projects/Sub/note.md"); err != nil {
			t.Fatalf("resolvePath: %v", err)
		}

		// No extra folder or duplicate file should have been created on Drive.
		if len(d.nodes) != nodeCountBefore {
			t.Fatalf("expected no new Drive nodes created, had %d now %d", nodeCountBefore, len(d.nodes))
		}
		// Discovered FolderRecords must be cached.
		gotProjects := eng.cache.GetFoldersByPath("Projects")
		if len(gotProjects) != 1 || gotProjects[0].DriveFolderID != projects.ID {
			t.Fatalf("expected cached Projects folder %s, got %+v", projects.ID, gotProjects)
		}
		gotSub := eng.cache.GetFoldersByPath("Projects/Sub")
		if len(gotSub) != 1 || gotSub[0].DriveFolderID != sub.ID {
			t.Fatalf("expected cached Projects/Sub folder %s, got %+v", sub.ID, gotSub)
		}
		// Preexisting Drive file should be merged (2-way merge with conflict markers) into the existing Drive file.
		gotLocal, ok := v.GetText("Projects/Sub/note.md")
		if !ok || !strings.Contains(gotLocal, "line1-local") || !strings.Contains(gotLocal, "line3-drive") {
			t.Fatalf("local merged text missing both sides: ok=%v %q", ok, gotLocal)
		}
		if got := string(d.nodes[remoteFile.ID].data); got != gotLocal {
			t.Fatalf("drive merged text = %q, want %q", got, gotLocal)
		}
	})

	t.Run("walks from deepest cached ancestor and ignores 404 parent", func(t *testing.T) {
		eng, _, d, _ := startedEngine(t, settings.DefaultSettings())
		projects := d.SeedFolder(d.rootID, "Projects")
		sub := d.SeedFolder(projects.ID, "Sub")
		target := d.SeedFile(sub.ID, "item.md", "remote", 1_700_000_000_200, "rev-1")

		// Seed Projects with one valid ID and one purged (404) ID; Sub is uncached.
		if err := eng.cache.PutFolders(ctx, []syncstate.FolderRecord{
			{DriveFolderID: "missing-parent-404", ParentID: d.rootID, Name: "Projects", Path: "Projects"},
			{DriveFolderID: projects.ID, ParentID: d.rootID, Name: "Projects", Path: "Projects"},
		}); err != nil {
			t.Fatal(err)
		}
		d.failListChildrenID = "missing-parent-404"
		d.failListChildrenErr = &gdrive.APIError{StatusCode: 404, Message: "not found"}

		var listed []string
		d.SetOnListChildren(func(folderID string) {
			listed = append(listed, folderID)
		})

		files, err := eng.findDriveFilesAtPath(ctx, d.rootID, "Projects/Sub/item.md")
		if err != nil {
			t.Fatalf("findDriveFilesAtPath: %v", err)
		}
		if len(files) != 1 || files[0].ID != target.ID {
			t.Fatalf("expected file %s, got %+v", target.ID, files)
		}
		if slices.Contains(listed, d.rootID) {
			t.Fatalf("expected deepest cached prefix to skip listing rootID, listed=%v", listed)
		}
		if gotSub := eng.cache.GetFoldersByPath("Projects/Sub"); len(gotSub) != 1 || gotSub[0].DriveFolderID != sub.ID {
			t.Fatalf("expected Projects/Sub cached, got %+v", gotSub)
		}
	})

	t.Run("missing segment returns nil without creating folders and caches found ancestors", func(t *testing.T) {
		eng, _, d, _ := startedEngine(t, settings.DefaultSettings())
		projects := d.SeedFolder(d.rootID, "Projects")
		nodeCountBefore := len(d.nodes)

		files, err := eng.findDriveFilesAtPath(ctx, d.rootID, "Projects/Absent/note.md")
		if err != nil {
			t.Fatalf("findDriveFilesAtPath: %v", err)
		}
		if len(files) != 0 {
			t.Fatalf("expected no files for missing segment, got %+v", files)
		}
		if len(d.nodes) != nodeCountBefore {
			t.Fatalf("expected zero folders created on Drive, nodes went %d -> %d", nodeCountBefore, len(d.nodes))
		}
		if got := eng.cache.GetFoldersByPath("Projects"); len(got) != 1 || got[0].DriveFolderID != projects.ID {
			t.Fatalf("expected discovered ancestor Projects cached, got %+v", got)
		}
		if got := eng.cache.GetFoldersByPath("Projects/Absent"); len(got) != 0 {
			t.Fatalf("expected no cached record for Projects/Absent, got %+v", got)
		}
	})
}

type alreadyExistsOnceDrive struct {
	*fakeDrive
	mu           sync.Mutex
	intercept    bool
	seedContent  string
	seededDriveF gdrive.DriveFile
}

func (d *alreadyExistsOnceDrive) CreateFile(ctx context.Context, parentID, name, mimeType string, mtimeMs int64, data []byte, stamp syncstate.Stamp) (gdrive.DriveFile, error) {
	d.mu.Lock()
	shouldIntercept := d.intercept
	if shouldIntercept {
		d.intercept = false
	}
	seedContent := d.seedContent
	d.mu.Unlock()
	if shouldIntercept {
		// Simulate the concurrent file already present on Drive that caused 409.
		d.seededDriveF = d.fakeDrive.SeedFile(parentID, name, seedContent, mtimeMs+100, "rev-peer")
		return gdrive.DriveFile{}, gdrive.ErrAlreadyExists
	}
	return d.fakeDrive.CreateFile(ctx, parentID, name, mimeType, mtimeMs, data, stamp)
}

func TestPushNewLocalFileErrAlreadyExistsReenqueuesForReconciliation(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDrive()
	drive := &alreadyExistsOnceDrive{
		fakeDrive:   fd,
		intercept:   true,
		seedContent: "line1\nshared\nline3-peer\n",
	}
	vault := newFakeVault()
	auth := &fakeAuth{token: "refresh-tok"}
	sink := &fakeSink{}
	now := time.UnixMilli(1_700_000_000_000)
	eng := NewEngine(EngineDeps{
		Vault:       vault,
		Drive:       drive,
		Auth:        auth,
		Store:       syncstate.NewMemoryStore(),
		Sink:        sink,
		Now:         func() time.Time { return now },
		WorkerCount: 1,
	})
	t.Cleanup(eng.Close)
	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}

	vault.SetFile("race.md", "line1-local\nshared\nline3\n", 1_700_000_000_100)
	eng.enqueue("race.md", PriorityHigh, "create", 0)

	task := eng.takeJobIgnoringHoldsForTest()
	if task == nil {
		t.Fatal("expected initial queued task")
	}
	err := eng.executeTask(ctx, task)
	eng.finishJob(ctx, task, err)
	if err != nil {
		t.Fatalf("expected nil error on ErrAlreadyExists retry, got %v", err)
	}
	if n := eng.retryAttemptsForTest("race.md"); n != 0 {
		t.Fatalf("expected 0 retry failure attempts, got %d", n)
	}
	for _, entry := range eng.GetLogs(settings.LogError) {
		if entry.Severity == settings.LogError {
			t.Fatalf("unexpected LogError on ErrAlreadyExists: %+v", entry)
		}
	}
	if !eng.isQueuedForTest("race.md") {
		t.Fatal("expected race.md re-enqueued on PriorityHigh after ErrAlreadyExists")
	}

	// Next task resolution sees the preexisting Drive copy and reconciles cleanly.
	task2 := eng.takeJobIgnoringHoldsForTest()
	if task2 == nil || task2.Priority != PriorityHigh || task2.Source != "create-exists-retry" {
		t.Fatalf("expected PriorityHigh create-exists-retry task, got %+v", task2)
	}
	err2 := eng.executeTask(ctx, task2)
	eng.finishJob(ctx, task2, err2)
	if err2 != nil {
		t.Fatalf("reconcile task failed: %v", err2)
	}

	gotLocal, ok := vault.GetText("race.md")
	if !ok || !strings.Contains(gotLocal, "line1-local") || !strings.Contains(gotLocal, "line3-peer") {
		t.Fatalf("local reconciled text missing both sides: ok=%v %q", ok, gotLocal)
	}
	if got := string(fd.nodes[drive.seededDriveF.ID].data); got != gotLocal {
		t.Fatalf("drive reconciled text = %q, want %q", got, gotLocal)
	}
}
