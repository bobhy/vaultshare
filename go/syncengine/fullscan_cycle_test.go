package syncengine

import (
	"context"
	"slices"
	"sync"
	"testing"

	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// seedCachedFolders creates Drive folders under the root and records them in
// the cache, as earlier scans would have.
func seedCachedFolders(t *testing.T, eng *Engine, d *fakeDrive, names ...string) []string {
	t.Helper()
	ids := make([]string, 0, len(names))
	for _, n := range names {
		f := d.SeedFolder(d.rootID, n)
		if err := eng.cache.PutFolders(context.Background(), []syncstate.FolderRecord{{DriveFolderID: f.ID, ParentID: d.rootID, Name: n, Path: n}}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, f.ID)
	}
	return ids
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
	first := &listedFolders{}
	d.onListChildren = first.hook(nil)
	d.mu.Lock()
	d.failListChildrenID = all[2]
	d.mu.Unlock()
	if err := eng.runFullScan(context.Background()); err == nil {
		t.Fatalf("expected the interrupted scan to stop early")
	}
	d.mu.Lock()
	d.failListChildrenID = ""
	d.mu.Unlock()
	if !slices.Equal(first.ids, all[:3]) {
		t.Fatalf("session 1 listed %v, want the first three folders in ID order %v", first.ids, all[:3])
	}
	if got := eng.cache.FullScan().NextFolderID; got != all[2] {
		t.Fatalf("cursor after session 1 = %q, want %q", got, all[2])
	}
	if eng.cache.FullScan().Initialized {
		t.Fatalf("an interrupted cycle must not count as completed")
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
	meta := eng.cache.FullScan()
	if !meta.Initialized || meta.LastCompletedAtMs == 0 {
		t.Fatalf("a full cycle must mark the scan completed: %+v", meta)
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
