package syncengine

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// TestEditThenRenameUploadsTheEdit (remediation B2.5): an edit still in its
// hold-down when the note is renamed reaches Drive under the new name without
// waiting for a Full Scan. A rename alone uploads nothing.
func TestEditThenRenameUploadsTheEdit(t *testing.T) {
	cases := []struct {
		name    string
		edit    bool
		want    string
		uploads int // content uploads after the rename
	}{
		{"edit in the hold-down, then rename", true, "v2", 1},
		{"rename only", false, "v1", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				cfg := settings.DefaultSettings()
				cfg.FullScanIntervalMin = 24 * 60 // no periodic Full Scan to find the edit instead
				eng, drive, vault, _ := virtualEngine(t, cfg, nil)
				localEdit(t, eng, vault, "n.md", "v1", "create")
				time.Sleep(time.Minute)
				synctest.Wait()

				if tc.edit {
					localEdit(t, eng, vault, "n.md", "v2", "modify")
				}
				uploads := 0
				drive.mu.Lock()
				drive.beforeUpdateHook = func(string) { uploads++ }
				drive.mu.Unlock()
				if err := vault.Rename(ctx, "n.md", "m.md"); err != nil {
					t.Fatal(err)
				}
				if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "rename", OldPath: "n.md", Path: "m.md"}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Minute)
				synctest.Wait()

				if !driveHasFileAt(drive, "m.md", tc.want) {
					t.Fatalf("m.md on Drive isn't %q a minute after the rename", tc.want)
				}
				drive.mu.Lock()
				defer drive.mu.Unlock()
				if uploads != tc.uploads {
					t.Fatalf("%d content uploads after the rename, want %d", uploads, tc.uploads)
				}
			})
		})
	}
}

// TestRenameWithoutEditCostsNoLookups: renaming unchanged files, one by one or
// as a folder, neither reads them nor looks them up on Drive again (review of
// B2.5: queueing every renamed file cost a files.list per file of a folder).
func TestRenameWithoutEditCostsNoLookups(t *testing.T) {
	cases := []struct {
		name  string
		files []string // created under these paths, then renamed
		event settings.VaultEventPayload
		moved map[string]string
	}{
		{"file", []string{"n.md"},
			settings.VaultEventPayload{Kind: "rename", OldPath: "n.md", Path: "m.md"},
			map[string]string{"n.md": "m.md"}},
		{"folder", []string{"Docs/a.md", "Docs/b.md"},
			settings.VaultEventPayload{Kind: "rename", OldPath: "Docs", Path: "Archive", IsFolder: true},
			map[string]string{"Docs/a.md": "Archive/a.md", "Docs/b.md": "Archive/b.md"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				cfg := settings.DefaultSettings()
				cfg.FullScanIntervalMin = 24 * 60
				eng, drive, vault, _ := virtualEngine(t, cfg, nil)
				for _, p := range tc.files {
					localEdit(t, eng, vault, p, "same "+p, "create")
				}
				time.Sleep(time.Minute)
				synctest.Wait()

				var mu sync.Mutex
				var reads []string
				lookups := 0
				vault.mu.Lock()
				vault.onReadBytes = func(p string) {
					mu.Lock()
					reads = append(reads, p)
					mu.Unlock()
				}
				vault.mu.Unlock()
				drive.mu.Lock()
				drive.onFindInParents = func() {
					mu.Lock()
					lookups++
					mu.Unlock()
				}
				drive.mu.Unlock()
				for from, to := range tc.moved {
					if err := vault.Rename(ctx, from, to); err != nil {
						t.Fatal(err)
					}
				}
				if err := eng.OnVaultEvent(ctx, tc.event); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Minute)
				synctest.Wait()

				for from, to := range tc.moved {
					if !driveHasFileAt(drive, to, "same "+from) {
						t.Fatalf("%s not on Drive after the rename", to)
					}
				}
				mu.Lock()
				defer mu.Unlock()
				if len(reads) != 0 || lookups != 0 {
					t.Fatalf("after renaming unchanged files: read %v, %d Drive path lookups; want none", reads, lookups)
				}
			})
		})
	}
}

// TestRenameFallsBackWhenDBWriteFails: if recording the rename fails after
// Drive moved the file, both paths are queued, so an edit the rename overtook
// isn't left for the next Full Scan.
func TestRenameFallsBackWhenDBWriteFails(t *testing.T) {
	ctx := context.Background()
	store := &faultyStore{Store: syncstate.NewMemoryStore()}
	eng, v, d, _, _ := newTestEngineWithStore(t, store)
	t.Cleanup(eng.Close)
	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	syncedNote(t, eng, v, d, d.rootID, "n.md", "v1")
	v.SetFile("n.md", "v2", 1_700_000_005_000)
	_ = v.Rename(ctx, "n.md", "m.md")
	store.mu.Lock()
	store.failMigrate = true
	store.mu.Unlock()

	if err := eng.handleLocalFileRename(ctx, "n.md", "m.md", false); err == nil {
		t.Fatal("handleLocalFileRename succeeded despite the failed DB write")
	}
	for _, p := range []string{"n.md", "m.md"} {
		if !eng.isQueuedForTest(p) {
			t.Fatalf("%s not queued after the failed DB write", p)
		}
	}
}

// TestRenameStartingReportsPendingEdit: the rename reports an edit pending at
// the old path, in the hold-down or already queued.
func TestRenameStartingReportsPendingEdit(t *testing.T) {
	cases := []struct {
		name string
		set  func(c *coState, now time.Time)
		want bool
	}{
		{"nothing pending", func(*coState, time.Time) {}, false},
		{"edit in the hold-down", func(c *coState, _ time.Time) {
			c.local.debounces["n.md"] = &debounceEntry{timer: time.NewTimer(time.Hour)}
		}, true},
		{"edit already queued", func(c *coState, now time.Time) { c.queue.Enqueue("n.md", PriorityHigh, "modify", now, 0) }, true},
		{"only the new path pending", func(c *coState, now time.Time) { c.queue.Enqueue("m.md", PriorityHigh, "modify", now, 0) }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, _, _, _, _ := newTestEngine(t)
			c := newCoordinatorState(eng)
			tc.set(c, eng.now())
			reply := make(chan bool, 1)
			c.handle(msgRenameStarting{oldPath: "n.md", newPath: "m.md", reply: reply})
			if got := <-reply; got != tc.want {
				t.Fatalf("edit pending = %v, want %v", got, tc.want)
			}
		})
	}
}
