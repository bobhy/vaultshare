package syncengine

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// driveCalls records, in order, the changes.list and Full Scan listing calls a
// live engine makes, with their virtual times.
type driveCalls struct {
	mu    sync.Mutex
	kinds []string
	at    []time.Time
}

func (c *driveCalls) add(kind string) {
	c.mu.Lock()
	c.kinds = append(c.kinds, kind)
	c.at = append(c.at, time.Now())
	c.mu.Unlock()
}

func (c *driveCalls) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.kinds)
}

func (c *driveCalls) first(kind string) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, k := range c.kinds {
		if k == kind {
			return c.at[i], true
		}
	}
	return time.Time{}, false
}

// liveInBubble starts a live engine on the bubble's virtual clock with store,
// recording Drive calls; drainDelay slows each changes.list call.
func liveInBubble(t *testing.T, store syncstate.Store, drainDelay time.Duration) (*Engine, *driveCalls) {
	t.Helper()
	drive := newFakeDrive()
	calls := &driveCalls{}
	drive.beforeListChanges = func(string) error {
		calls.add("changes")
		time.Sleep(drainDelay)
		return nil
	}
	drive.onListChildren = func(string) { calls.add("scan") }
	eng := NewEngine(EngineDeps{
		Vault: newFakeVault(), Drive: drive, Auth: &fakeAuth{token: "refresh-tok"},
		Store: store, Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
	})
	t.Cleanup(eng.Close)
	if err := eng.Start(context.Background(), settings.DefaultSettings(), "MyVault", true); err != nil {
		t.Fatalf("Start: %v", err)
	}
	eng.SetVisible(true)
	return eng, calls
}

// TestFirstScanWaitsForTheDrain: a session's first Full Scan (when overdue or
// resuming an interrupted initial sync) starts only after its first changes.list
// drain has been applied, and the catch-up statistic times that drain.
func TestFirstScanWaitsForTheDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		store := syncstate.NewMemoryStore()
		if err := store.PutMeta(context.Background(), syncstate.MetaKeySession, syncstate.SessionMeta{
			State:             syncstate.SessionStateDone,
			Policy:            syncstate.InitialPolicyMerge,
			LastCompletedAtMs: start.Add(-25 * time.Hour).UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		eng, calls := liveInBubble(t, store, 30*time.Second)
		if !eng.metrics.CatchUp().Running {
			t.Fatalf("the catch-up should be running right after Start")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		drain, okDrain := calls.first("changes")
		scan, okScan := calls.first("scan")
		if !okDrain || !okScan {
			t.Fatalf("expected a drain and a scan (drain=%v scan=%v)", okDrain, okScan)
		}
		if !scan.After(drain.Add(29 * time.Second)) {
			t.Fatalf("the scan began at +%s, before the drain finished (+%s + 30s)", scan.Sub(start), drain.Sub(start))
		}
		cu := eng.metrics.CatchUp()
		if cu.Running || cu.LastMs < 30_000 {
			t.Fatalf("catch-up = %+v, want finished and at least the 30 s drain", cu)
		}
	})
}

// TestPeriodicScanAndInitialResumeAcrossSessions verifies:
//   - when a scan completed recently (within FullScanIntervalMin), startup does
//     not run a Full Scan;
//   - when a scan is overdue (> FullScanIntervalMin), startup runs it right
//     after the drain (no 10-minute cross-session retry spacing);
//   - when session State is "running" (interrupted initial setup), startup
//     resumes the initial Full Scan right away after the drain.
func TestPeriodicScanAndInitialResumeAcrossSessions(t *testing.T) {
	t.Run("recent scan is not repeated on startup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store := syncstate.NewMemoryStore()
			start := time.Now()
			if err := store.PutMeta(context.Background(), syncstate.MetaKeySession, syncstate.SessionMeta{
				State:             syncstate.SessionStateDone,
				Policy:            syncstate.InitialPolicyMerge,
				LastCompletedAtMs: start.Add(-time.Minute).UnixMilli(),
			}); err != nil {
				t.Fatal(err)
			}
			_, calls := liveInBubble(t, store, 0)
			time.Sleep(15 * time.Minute)
			synctest.Wait()
			if at, ok := calls.first("scan"); ok {
				t.Fatalf("unexpected startup Full Scan at +%s when last cycle finished 1m ago", at.Sub(start))
			}
		})
	})

	t.Run("overdue scan runs right after drain without 10-min spacing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store := syncstate.NewMemoryStore()
			start := time.Now()
			if err := store.PutMeta(context.Background(), syncstate.MetaKeySession, syncstate.SessionMeta{
				State:             syncstate.SessionStateDone,
				Policy:            syncstate.InitialPolicyMerge,
				LastCompletedAtMs: start.Add(-25 * time.Hour).UnixMilli(),
			}); err != nil {
				t.Fatal(err)
			}
			_, calls := liveInBubble(t, store, 0)
			synctest.Wait()
			at, ok := calls.first("scan")
			if !ok {
				t.Fatalf("expected overdue scan right after startup drain")
			}
			if d := at.Sub(start); d > time.Minute {
				t.Fatalf("overdue scan waited %s, want immediate after drain", d)
			}
		})
	})

	t.Run("interrupted initial scan resumes without waiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store := syncstate.NewMemoryStore()
			start := time.Now()
			if err := store.PutMeta(context.Background(), syncstate.MetaKeySession, syncstate.SessionMeta{
				State:  syncstate.SessionStateRunning,
				Policy: syncstate.InitialPolicyMerge,
			}); err != nil {
				t.Fatal(err)
			}
			_, calls := liveInBubble(t, store, 0)
			synctest.Wait()
			at, ok := calls.first("scan")
			if !ok {
				t.Fatalf("interrupted initial session did not resume Full Scan")
			}
			if d := at.Sub(start); d > time.Minute {
				t.Fatalf("initial scan waited %s, want immediate resume", d)
			}
		})
	})
}

// listedFolders records the folder IDs Full Scan lists, in order.
type listedFolders struct {
	mu  sync.Mutex
	ids []string
}

func (l *listedFolders) hook(onEach func(n int)) func(string) {
	return func(id string) {
		l.mu.Lock()
		l.ids = append(l.ids, id)
		n := len(l.ids)
		l.mu.Unlock()
		if onEach != nil {
			onEach(n)
		}
	}
}

// TestFullScanCycleResumesAndWraps: a cycle cut short resumes at the next folder
// in the following session, wraps around to revisit the folders finished before
// (they may have changed since), and stops back where that session started.
func TestFullScanCycleResumesAndWraps(t *testing.T) {
	eng, _, d, _ := startedEngine(t, settings.DefaultSettings())
	seedCachedFolders(t, eng, d, "A", "B", "C", "D")
	all := append([]string{d.rootID}, func() []string {
		var ids []string
		for _, f := range eng.cache.ListFolders() {
			if f.DriveFolderID != d.rootID && f.Path != "" {
				ids = append(ids, f.DriveFolderID)
			}
		}
		return ids
	}()...)
	slices.Sort(all)

	// Session 1 is cut short at its third folder, whose listing fails: the first
	// two are recorded as done, the interrupted one is not.
	if err := eng.cache.PutSession(context.Background(), syncstate.SessionMeta{State: syncstate.SessionStateRunning, Policy: syncstate.InitialPolicyMerge}); err != nil {
		t.Fatal(err)
	}
	first := &listedFolders{}
	d.onListChildren = first.hook(nil)
	d.mu.Lock()
	d.failListChildrenID, d.failListChildrenErr = all[2], gdrive.ErrOffline
	d.mu.Unlock()
	if err := eng.runFullScan(context.Background()); err == nil {
		t.Fatalf("expected the interrupted scan to stop early")
	}
	eng.setOffline(false)
	d.mu.Lock()
	d.failListChildrenID, d.failListChildrenErr = "", nil
	d.mu.Unlock()
	if !slices.Equal(first.ids, all[:3]) {
		t.Fatalf("session 1 listed %v, want the first three folders in ID order %v", first.ids, all[:3])
	}
	if got := eng.cache.Session().NextFolderID; got != all[2] {
		t.Fatalf("cursor after session 1 = %q, want %q", got, all[2])
	}
	if eng.cache.Session().State == syncstate.SessionStateDone {
		t.Fatalf("an interrupted cycle must not mark session done")
	}

	// Session 2 resumes there and goes all the way round.
	second := &listedFolders{}
	d.onListChildren = second.hook(nil)
	if err := eng.runFullScan(context.Background()); err != nil {
		t.Fatalf("session 2: %v", err)
	}
	want := append(slices.Clone(all[2:]), all[:2]...)
	if !slices.Equal(second.ids, want) {
		t.Fatalf("session 2 listed %v, want a full cycle from the cursor %v", second.ids, want)
	}
	meta := eng.cache.Session()
	if meta.State != syncstate.SessionStateDone || meta.LastCompletedAtMs == 0 {
		t.Fatalf("a full cycle must mark session done: %+v", meta)
	}
	if meta.NextFolderID != all[2] {
		t.Fatalf("after a full cycle the cursor should be back at %q, got %q", all[2], meta.NextFolderID)
	}
}

// TestFullScanCycleVisitsDiscoveredFolders: a Drive folder the cache doesn't know
// yet is scanned in the same session, and its files are found.
func TestFullScanCycleVisitsDiscoveredFolders(t *testing.T) {
	eng, _, d, _ := startedEngine(t, settings.DefaultSettings())
	ids := seedCachedFolders(t, eng, d, "A")
	hidden := d.SeedFolder(ids[0], "Inner") // on Drive only
	d.SeedFile(hidden.ID, "deep.md", "deep", 1_700_000_000_100, "")
	seen := &listedFolders{}
	d.onListChildren = seen.hook(nil)
	if err := eng.runFullScan(context.Background()); err != nil {
		t.Fatalf("runFullScan: %v", err)
	}
	if !slices.Contains(seen.ids, hidden.ID) {
		t.Fatalf("the discovered folder was not scanned this session: %v", seen.ids)
	}
	if !eng.isQueuedForTest("A/Inner/deep.md") {
		t.Fatalf("the discovered folder's file was not queued")
	}
}

// TestFullScanCycleFindsLocalOnlyFiles: local files Drive doesn't have are
// queued, in a folder's directory and in a directory with no Drive folder.
func TestFullScanCycleFindsLocalOnlyFiles(t *testing.T) {
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	seedCachedFolders(t, eng, d, "A")
	v.SetFile("A/local.md", "only here", 1_700_000_000_100)
	v.SetFile("NewDir/fresh.md", "new folder", 1_700_000_000_100)
	if err := eng.runFullScan(context.Background()); err != nil {
		t.Fatalf("runFullScan: %v", err)
	}
	for _, p := range []string{"A/local.md", "NewDir/fresh.md"} {
		if !eng.isQueuedForTest(p) {
			t.Fatalf("local-only %s was not queued", p)
		}
	}
}

// TestFullScanStepsPastAFailingFolder covers review finding 17: a folder that
// keeps failing to list (no access, a server error) is logged and passed over,
// the rest of the cycle still runs, and the cycle doesn't count as complete.
func TestFullScanStepsPastAFailingFolder(t *testing.T) {
	eng, _, d, _ := startedEngine(t, settings.DefaultSettings())
	if err := eng.cache.PutSession(context.Background(), syncstate.SessionMeta{State: syncstate.SessionStateRunning, Policy: syncstate.InitialPolicyMerge}); err != nil {
		t.Fatal(err)
	}
	ids := seedCachedFolders(t, eng, d, "A", "B", "C")
	d.mu.Lock()
	d.failListChildrenID = ids[0] // a generic error: not offline, not auth
	d.mu.Unlock()
	seen := &listedFolders{}
	d.onListChildren = seen.hook(nil)
	if err := eng.runFullScan(context.Background()); err != nil {
		t.Fatalf("one failing folder stopped the scan: %v", err)
	}
	for _, id := range ids[1:] {
		if !slices.Contains(seen.ids, id) {
			t.Fatalf("folder %s after the failing one wasn't scanned: %v", id, seen.ids)
		}
	}
	if eng.cache.Session().State == syncstate.SessionStateDone {
		t.Fatalf("a cycle with an unlisted folder must not count as complete")
	}
}

// TestFullScanUsesCurrentFolderPath covers review findings 14 and 15: a folder
// renamed since the cycle was planned is scanned under its new path, and one
// moved out of the sync root is forgotten, not scanned.
func TestFullScanUsesCurrentFolderPath(t *testing.T) {
	ctx := context.Background()
	eng, _, d, _ := startedEngine(t, settings.DefaultSettings())
	ids := seedCachedFolders(t, eng, d, "old", "gone")
	d.SeedFile(ids[0], "x.md", "x", 1_700_000_000_100, "")
	// A subfolder of "gone", planned in the cycle too.
	sub := d.SeedFolder(ids[1], "sub")
	if err := eng.cache.PutFolders(ctx, []syncstate.FolderRecord{{DriveFolderID: sub.ID, ParentID: ids[1], Name: "sub", Path: "gone/sub"}}); err != nil {
		t.Fatal(err)
	}
	d.SeedFile(sub.ID, "deep.md", "deep", 1_700_000_000_100, "")
	// Another client renames "old" to "new" and moves "gone" out of the sync
	// root. The cache has the new name and parent (as the feed would record),
	// but the cycle's plan still holds the old paths.
	outside := d.SeedFolder(d.vaultShareID, "Outside")
	if _, err := d.MoveRenameFile(ctx, ids[0], d.rootID, d.rootID, "new"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.MoveRenameFile(ctx, ids[1], outside.ID, d.rootID, "gone"); err != nil {
		t.Fatal(err)
	}
	if err := eng.cache.PutFolders(ctx, []syncstate.FolderRecord{
		{DriveFolderID: ids[0], ParentID: d.rootID, Name: "new", Path: "old"},
		{DriveFolderID: ids[1], ParentID: outside.ID, Name: "gone", Path: "gone"},
	}); err != nil {
		t.Fatal(err)
	}
	seen := &listedFolders{}
	d.onListChildren = seen.hook(nil)
	if err := eng.runFullScan(ctx); err != nil {
		t.Fatalf("runFullScan: %v", err)
	}
	if !eng.isQueuedForTest("new/x.md") || eng.isQueuedForTest("old/x.md") {
		t.Fatalf("the renamed folder's file wasn't found under its new path")
	}
	if slices.Contains(seen.ids, ids[1]) || slices.Contains(seen.ids, sub.ID) {
		t.Fatalf("a folder moved out of the sync root, or its subfolder, was scanned: %v", seen.ids)
	}
	if eng.isQueuedForTest("gone/sub/deep.md") {
		t.Fatalf("a file under the moved-out folder was queued at its old path")
	}
	if _, ok := eng.cache.GetFolder(ids[1]); ok {
		t.Fatalf("the out-of-root folder should be forgotten")
	}
}
