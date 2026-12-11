package syncengine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// lockWatch counts open-file lock holders and signals the first entry and the
// last exit.
type lockWatch struct {
	depth   atomic.Int32
	entered chan struct{}
	left    chan struct{}
	enters  atomic.Int32
}

func newLockWatch(v *fakeVault) *lockWatch {
	w := &lockWatch{entered: make(chan struct{}, 8), left: make(chan struct{}, 8)}
	v.onLock = func(_ string, enter bool) {
		if enter {
			w.enters.Add(1)
			w.depth.Add(1)
			w.entered <- struct{}{}
			return
		}
		if w.depth.Add(-1) == 0 {
			w.left <- struct{}{}
		}
	}
	return w
}

// waitFor reports whether ch signals within d.
func waitFor(ch chan struct{}, d time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(d):
		return false
	}
}

// takeActiveAndRun takes the next runnable task and executes it the way a worker does.
func takeActiveAndRun(t *testing.T, eng *Engine) error {
	t.Helper()
	ctx := context.Background()
	task := eng.takeJobIgnoringHoldsForTest()
	if task == nil {
		t.Fatalf("expected a queued task")
	}
	err := eng.executeTask(ctx, task)
	eng.finishJob(ctx, task, err)
	return err
}

// TestOpenFileEarlyLock covers 1b early locking: when changes.list reports a
// pending Drive change for the active open file, its task locks early before the
// download finishes; a zero wait limit, an unchanged file, a background open tab,
// or a purely local edit never locks before the download.
func TestOpenFileEarlyLock(t *testing.T) {
	cases := []struct {
		name          string
		limitMs       int
		remoteChange  bool
		localEditOnly bool
		activePath    string
		wantEarlyLock bool
	}{
		{name: "active file with pending remote change locks early", limitMs: 5000, remoteChange: true, activePath: "n.md", wantEarlyLock: true},
		{name: "zero limit never locks early", limitMs: 0, remoteChange: true, activePath: "n.md"},
		{name: "no remote change never locks", limitMs: 5000, activePath: "n.md"},
		{name: "background open tab never locks early", limitMs: 5000, remoteChange: true, activePath: "other.md"},
		{name: "local edit on active file never locks early", limitMs: 5000, localEditOnly: true, activePath: "n.md"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := settings.DefaultSettings()
				cfg.OpenLockTimeoutMs = tc.limitMs
				eng, v, d, _ := startedEngine(t, cfg)
				df := syncedNote(t, eng, v, d, d.rootID, "n.md", "one\n")
				eng.SetOpenPaths([]string{"n.md", "other.md"}, tc.activePath)
				if tc.remoteChange {
					updated := d.UpdateRemoteFile(df.ID, "two\n", 1_700_000_000_900)
					d.mu.Lock()
					d.changes = []gdrive.ChangeItem{{FileID: updated.ID, File: &updated}}
					d.mu.Unlock()
					if err := eng.pollDriveChangesOnce(context.Background()); err != nil {
						t.Fatalf("pollDriveChangesOnce: %v", err)
					}
				} else if tc.localEditOnly {
					v.SetFile("n.md", "local\n", 1_700_000_000_950)
					eng.enqueue("n.md", PriorityInteractive, "modify", 0)
				} else {
					eng.enqueue("n.md", PriorityInteractive, "noop", 0)
				}

				w := newLockWatch(v)
				var lockedDuringDownload atomic.Bool
				d.onDownloadFile = func(string) {
					// Give an early lock time to be entered before the content arrives.
					if waitFor(w.entered, 200*time.Millisecond) {
						lockedDuringDownload.Store(true)
					}
				}
				if err := takeActiveAndRun(t, eng); err != nil {
					t.Fatalf("task failed: %v", err)
				}
				if !tc.remoteChange && !tc.localEditOnly && w.enters.Load() != 0 {
					t.Fatalf("unchanged sync took the lock %d times", w.enters.Load())
				}
				if got := lockedDuringDownload.Load(); got != tc.wantEarlyLock {
					t.Fatalf("lock held during the download = %v, want %v", got, tc.wantEarlyLock)
				}
				want := "one\n"
				if tc.remoteChange {
					want = "two\n"
				} else if tc.localEditOnly {
					want = "local\n"
				}
				if got, _ := v.GetText("n.md"); got != want {
					t.Fatalf("n.md = %q, want %q", got, want)
				}
			})
		})
	}
}

// TestOpenFileLockReleasedAtLimit covers bounded early lock: a download slower
// than the wait limit releases the lock with the file untouched; what the user
// types after the release is merged with the Drive version, not overwritten.
func TestOpenFileLockReleasedAtLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		cfg := settings.DefaultSettings()
		cfg.OpenLockTimeoutMs = 50
		eng, v, d, _ := startedEngine(t, cfg)
		df := syncedNote(t, eng, v, d, d.rootID, "n.md", "1\n2\n3\n")
		eng.SetOpenPaths([]string{"n.md"}, "n.md")
		updated := d.UpdateRemoteFile(df.ID, "1-D\n2\n3\n", 1_700_000_000_900)
		d.mu.Lock()
		d.changes = []gdrive.ChangeItem{{FileID: updated.ID, File: &updated}}
		d.mu.Unlock()
		if err := eng.pollDriveChangesOnce(ctx); err != nil {
			t.Fatalf("pollDriveChangesOnce: %v", err)
		}
		w := newLockWatch(v)
		var releasedFirst atomic.Bool
		d.onDownloadFile = func(string) {
			if !waitFor(w.left, 2*time.Second) {
				return
			}
			releasedFirst.Store(true)
			if got, _ := v.GetText("n.md"); got != "1\n2\n3\n" {
				t.Errorf("the file changed before the download finished: %q", got)
			}
			v.SetFile("n.md", "1\n2\n3-U\n", 1_700_000_009_000) // typed after the release
		}
		err := takeActiveAndRun(t, eng)
		if err != nil && !errors.Is(err, errLocalChangedDuringPull) {
			t.Fatalf("task failed: %v", err)
		}
		if !releasedFirst.Load() {
			t.Fatalf("the lock wasn't released at the wait limit before the download finished")
		}
		d.onDownloadFile = nil
		if err := eng.resolvePath(ctx, "n.md"); err != nil {
			t.Fatalf("follow-up resolve: %v", err)
		}
		got, _ := v.GetText("n.md")
		if !strings.Contains(got, "1-D") || !strings.Contains(got, "3-U") {
			t.Fatalf("the edit typed after the release wasn't merged with Drive's: %q", got)
		}
	})
}

// TestFlushPathFlushesOnlyTargetAndDrainsEventCh verifies FlushPath cancels
// only the target file's debounce (leaving other debounces intact) and waits
// for already-queued vault events on eventCh.
func TestFlushPathFlushesOnlyTargetAndDrainsEventCh(t *testing.T) {
	ctx := context.Background()
	eng, v, _, _ := startedEngine(t, settings.DefaultSettings())
	v.SetFile("a.md", "alpha", 1_700_000_000_100)
	v.SetFile("b.md", "beta", 1_700_000_000_100)
	if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "modify", Path: "a.md", Size: 5, MTimeMs: 1_700_000_000_100}); err != nil {
		t.Fatal(err)
	}
	if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "modify", Path: "b.md", Size: 4, MTimeMs: 1_700_000_000_100}); err != nil {
		t.Fatal(err)
	}

	if flushed := eng.FlushPath(ctx, "missing.md"); flushed {
		t.Fatalf("FlushPath(missing.md) = true, want false")
	}
	if flushed := eng.FlushPath(ctx, "a.md"); !flushed {
		t.Fatalf("FlushPath(a.md) = false, want true")
	}
	if !eng.isQueuedForTest("a.md") {
		t.Fatalf("expected a.md queued after FlushPath")
	}
	if eng.isQueuedForTest("b.md") {
		t.Fatalf("expected b.md to remain debounced")
	}
}

// TestReturnToForegroundLongAbsence verifies ReturnToForeground(true) runs
// StartupLocalDiff and closes the drain gate, while ReturnToForeground(false)
// does neither.
func TestReturnToForegroundLongAbsence(t *testing.T) {
	ctx := context.Background()
	eng, v, _, _, _ := newTestEngine(t)
	t.Cleanup(eng.Close)
	eng.drainGateInTests = true
	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := eng.pollDriveChangesOnce(ctx); err != nil {
		t.Fatalf("initial drain: %v", err)
	}
	if eng.gateClosedForTest() {
		t.Fatalf("setup: expected gate open after initial drain")
	}

	// Short absence: no local diff, gate stays open.
	v.SetFile("short.md", "short", 1_700_000_000_100)
	eng.ReturnToForeground(ctx, false)
	if eng.gateClosedForTest() {
		t.Fatalf("short absence closed the drain gate")
	}
	if eng.isQueuedForTest("short.md") {
		t.Fatalf("short absence ran StartupLocalDiff")
	}

	// Long absence: runs StartupLocalDiff and closes the drain gate.
	v.SetFile("away.md", "away", 1_700_000_000_200)
	eng.ReturnToForeground(ctx, true)
	if !eng.gateClosedForTest() {
		t.Fatalf("long absence did not close the drain gate")
	}
	if !eng.isQueuedForTest("away.md") {
		t.Fatalf("long absence did not queue away.md via StartupLocalDiff")
	}
}

// TestPersistedRetryPathsAcrossRestart verifies failed paths from a prior
// session are persisted in meta["retryPaths"] (even when changeToken advances),
// re-queued by the next Start(), and cleared once they succeed.
func TestPersistedRetryPathsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	store := syncstate.NewMemoryStore()

	// Session 1: a.md fails to sync, persists in retryPaths while token advances.
	eng1, _, d1, _, _ := newTestEngineWithStore(t, store)
	if err := eng1.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start 1: %v", err)
	}
	df := d1.SeedFile(d1.rootID, "a.md", "remote-v1", 1_700_000_000_100, "")
	d1.mu.Lock()
	d1.changes = []gdrive.ChangeItem{{FileID: df.ID, File: &df}}
	d1.failDownloadID = df.ID
	d1.mu.Unlock()
	if err := eng1.pollDriveChangesOnce(ctx); err != nil {
		t.Fatalf("pollDriveChangesOnce: %v", err)
	}
	task := eng1.takeJobIgnoringHoldsForTest()
	if task == nil || task.Path != "a.md" {
		t.Fatalf("expected a.md task, got %+v", task)
	}
	err := eng1.executeTask(ctx, task)
	if err == nil {
		t.Fatalf("expected download failure")
	}
	eng1.finishJob(ctx, task, err)
	eng1.Close()

	reloaded := syncstate.NewCache(store)
	if err := reloaded.LoadAll(ctx); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if got := reloaded.RetryPaths(); !slices.Equal(got, []string{"a.md"}) {
		t.Fatalf("persisted RetryPaths = %v, want [a.md]", got)
	}

	// Session 2: same Drive + Store, download error cleared; Start re-queues a.md.
	d1.mu.Lock()
	d1.failDownloadID = ""
	d1.mu.Unlock()
	v2 := newFakeVault()
	eng2 := NewEngine(EngineDeps{
		Vault: v2, Drive: d1, Auth: &fakeAuth{token: "refresh-tok"},
		Store: store, Sink: &fakeSink{}, WorkerCount: 1,
	})
	t.Cleanup(eng2.Close)
	if err := eng2.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	if !eng2.isQueuedForTest("a.md") {
		t.Fatalf("expected a.md re-queued at Start 2 from persisted retryPaths")
	}
	drainQueueForTest(t, ctx, eng2)
	if got, ok := v2.GetText("a.md"); !ok || got != "remote-v1" {
		t.Fatalf("a.md after retry = (%q, %v), want %q", got, ok, "remote-v1")
	}
	if got := eng2.cache.RetryPaths(); len(got) != 0 {
		t.Fatalf("RetryPaths after recovery = %v, want empty", got)
	}
}
