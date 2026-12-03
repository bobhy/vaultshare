package syncengine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vaultshare/go/settings"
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

// openAndRun sends an open event for relPath and runs the resulting task the
// way a worker would.
func openAndRun(t *testing.T, eng *Engine, relPath string) error {
	t.Helper()
	ctx := context.Background()
	if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "open", Path: relPath}); err != nil {
		t.Fatalf("open: %v", err)
	}
	task := eng.takeJobIgnoringHoldsForTest()
	if task == nil {
		t.Fatalf("expected the opened file's task")
	}
	err := eng.executeTask(ctx, task)
	eng.finishJob(ctx, task, err)
	return err
}

// TestOpenFileEarlyLock covers rewrite plan P6.1–P6.3 (§6 test list, open-lock
// lines): opening a file whose Drive copy changed locks it before the download
// finishes; a zero wait limit, an unchanged Drive copy, or a file already shown
// in a view never locks before the download.
func TestOpenFileEarlyLock(t *testing.T) {
	cases := []struct {
		name          string
		limitMs       int
		remoteChange  bool
		alreadyOpen   bool
		wantEarlyLock bool
	}{
		{name: "known remote change locks early", limitMs: 5000, remoteChange: true, wantEarlyLock: true},
		{name: "zero limit never locks early", limitMs: 0, remoteChange: true},
		{name: "no remote change never locks", limitMs: 5000},
		{name: "tab switch to an open file never locks early", limitMs: 5000, remoteChange: true, alreadyOpen: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := settings.DefaultSettings()
			cfg.OpenLockTimeoutMs = tc.limitMs
			eng, v, d, _ := startedEngine(t, cfg)
			df := syncedNote(t, eng, v, d, d.rootID, "n.md", "one\n")
			if tc.remoteChange {
				d.UpdateRemoteFile(df.ID, "two\n", 1_700_000_000_900)
			}
			if tc.alreadyOpen {
				eng.SetOpenPaths([]string{"n.md"}, "n.md")
			}
			w := newLockWatch(v)
			var lockedDuringDownload atomic.Bool
			d.onDownloadFile = func(string) {
				// Give an early lock time to be entered before the content arrives.
				if waitFor(w.entered, 200*time.Millisecond) {
					lockedDuringDownload.Store(true)
				}
			}
			if err := openAndRun(t, eng, "n.md"); err != nil {
				t.Fatalf("opened task: %v", err)
			}
			if !tc.remoteChange && w.enters.Load() != 0 {
				t.Fatalf("an open with nothing to sync took the lock %d times", w.enters.Load())
			}
			if got := lockedDuringDownload.Load(); got != tc.wantEarlyLock {
				t.Fatalf("lock held during the download = %v, want %v", got, tc.wantEarlyLock)
			}
			want := "one\n"
			if tc.remoteChange {
				want = "two\n"
			}
			if got, _ := v.GetText("n.md"); got != want {
				t.Fatalf("n.md = %q, want %q", got, want)
			}
		})
	}
}

// TestOpenFileLockReleasedAtLimit covers P6.2: a download slower than the wait
// limit releases the lock with the file untouched; what the user types after
// the release is merged with the Drive version, not overwritten.
func TestOpenFileLockReleasedAtLimit(t *testing.T) {
	ctx := context.Background()
	cfg := settings.DefaultSettings()
	cfg.OpenLockTimeoutMs = 50
	eng, v, d, _ := startedEngine(t, cfg)
	df := syncedNote(t, eng, v, d, d.rootID, "n.md", "1\n2\n3\n")
	d.UpdateRemoteFile(df.ID, "1-D\n2\n3\n", 1_700_000_000_900)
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
	err := openAndRun(t, eng, "n.md")
	if err != nil && !errors.Is(err, errLocalChangedDuringPull) {
		t.Fatalf("opened task: %v", err)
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
}

// TestOpenedFileGateCheck covers the gate exception: before the drain, an opened
// synced file runs only if its Drive copy still has the cached name and parent
// and isn't trashed; otherwise it is sent back to wait for the drain.
func TestOpenedFileGateCheck(t *testing.T) {
	cases := []struct {
		name     string
		change   func(t *testing.T, d *fakeDrive, id string)
		deferred bool
	}{
		{name: "in place", change: func(*testing.T, *fakeDrive, string) {}},
		{name: "renamed on Drive", deferred: true, change: func(t *testing.T, d *fakeDrive, id string) {
			if _, err := d.MoveRenameFile(context.Background(), id, d.rootID, d.rootID, "renamed.md"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "moved on Drive", deferred: true, change: func(t *testing.T, d *fakeDrive, id string) {
			sub := d.SeedFolder(d.rootID, "Sub")
			if _, err := d.MoveRenameFile(context.Background(), id, sub.ID, d.rootID, "n.md"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "trashed on Drive", deferred: true, change: func(_ *testing.T, d *fakeDrive, id string) {
			d.mu.Lock()
			d.setTrashedLocked(id, true)
			d.mu.Unlock()
		}},
		{name: "purged on Drive", deferred: true, change: func(_ *testing.T, d *fakeDrive, id string) { d.PurgeFile(id) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
			df := syncedNote(t, eng, v, d, d.rootID, "n.md", "one\n")
			tc.change(t, d, df.ID)
			task := &SyncTask{Kind: TaskSync, Path: "n.md", Priority: PriorityInteractive, Source: sourceOpen, OpenedAt: eng.now(), gateBypass: true}
			err := eng.executeTask(ctx, task)
			if got := errors.Is(err, errGateDeferred); got != tc.deferred {
				t.Fatalf("deferred = %v (err %v), want %v", got, err, tc.deferred)
			}
		})
	}
}

// TestGateBypassConditions covers the guards of the opened-file gate exception
// (§7, Open file): with the gate closed, only an opened task may be dispatched,
// and only after the session's startup job, with no rename or folder action
// queued or running, and not after it was sent back once.
func TestGateBypassConditions(t *testing.T) {
	cases := []struct {
		name           string
		startupPending bool
		notOpened      bool
		actionQueued   bool
		actionRunning  bool
		deferred       bool
		want           bool
	}{
		{name: "opened, startup done", want: true},
		{name: "startup job still running", startupPending: true},
		{name: "queued by an edit, not an open", notOpened: true},
		{name: "rename queued", actionQueued: true},
		{name: "rename running", actionRunning: true},
		{name: "sent back once already", deferred: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, _, _, _, _ := newTestEngine(t)
			c := newCoordinatorState(eng)
			now := eng.now()
			c.gateClosed, c.startupPending = true, tc.startupPending
			if tc.notOpened {
				c.queue.Enqueue("n.md", PriorityInteractive, "modify", now, 0)
			} else {
				c.queue.Enqueue("n.md", PriorityInteractive, sourceOpen, now, 0)
				c.queue.MarkOpened("n.md", now)
			}
			rename := SyncTask{Kind: TaskLocalRename, OldPath: "a.md", Path: "b.md", Priority: PriorityHigh}
			if tc.actionQueued || tc.actionRunning {
				c.queue.EnqueueAction(rename)
			}
			if tc.actionRunning {
				if task, ok := c.queue.PopNext(false); !ok || task.Kind != TaskLocalRename {
					t.Fatalf("setup: expected the rename in flight, got %+v", task)
				}
			}
			if tc.deferred {
				c.gateDeferred["n.md"] = true
			}
			task := c.popJob(false)
			if got := task != nil; got != tc.want {
				t.Fatalf("dispatched = %v (%+v), want %v", got, task, tc.want)
			}
			if task != nil && !task.gateBypass {
				t.Fatalf("a task dispatched past the closed gate must be marked gateBypass")
			}
		})
	}
}

// openedTaskInFlight returns a coordinator with the gate closed and the opened
// n.md dispatched past it.
func openedTaskInFlight(t *testing.T) (*coState, *SyncTask) {
	t.Helper()
	eng, _, _, _, _ := newTestEngine(t)
	c := newCoordinatorState(eng)
	c.gateEnabled, c.gateClosed = true, true
	c.queue.Enqueue("n.md", PriorityInteractive, sourceOpen, eng.now(), 0)
	c.queue.MarkOpened("n.md", eng.now())
	task := c.popJob(false)
	if task == nil {
		t.Fatalf("setup: the opened task wasn't dispatched")
	}
	return c, task
}

// TestGateDeferReleasesLeaseWaiters covers Phase 6 review finding 1: sending an
// opened task back hands its path lease to whoever waits for it (a drain
// mirroring a Drive rename), or the drain, and so the gate, would hang.
func TestGateDeferReleasesLeaseWaiters(t *testing.T) {
	c, task := openedTaskInFlight(t)
	tickets := make(chan leaseTicket, 1)
	c.handleQueue(msgAcquireLease{paths: []string{"n.md"}, reply: tickets})
	ticket := <-tickets
	if ticket.granted {
		t.Fatalf("setup: the lease should be held by the opened task")
	}
	c.handleQueue(msgGateDefer{task: task, reply: make(chan ack, 1)})
	select {
	case <-ticket.wait:
	default:
		t.Fatalf("the waiting lease wasn't granted when the opened task was sent back")
	}
}

// TestGateDeferMarks covers Phase 6 review finding 6: a task sent back marks its
// path only while the gate is closed, and closing the gate clears old marks.
func TestGateDeferMarks(t *testing.T) {
	c, task := openedTaskInFlight(t)
	c.gateClosed = false // the drain finished while the task checked Drive
	c.handleQueue(msgGateDefer{task: task, reply: make(chan ack, 1)})
	if c.gateDeferred["n.md"] {
		t.Fatalf("a send-back after the gate opened left a mark")
	}
	c.gateDeferred["old.md"] = true
	c.closeGate()
	if len(c.gateDeferred) != 0 {
		t.Fatalf("closing the gate kept old marks: %v", c.gateDeferred)
	}
}

// TestStartupPendingSurvivesOldStartupJob covers Phase 6 review finding 2: a
// startup job from an earlier session ending late doesn't clear the new
// session's startup-pending flag; the session's own startup job does.
func TestStartupPendingSurvivesOldStartupJob(t *testing.T) {
	cases := []struct {
		name        string
		newDue      bool
		wantPending bool
	}{
		{name: "old session's job ends, new one still due", newDue: true, wantPending: true},
		{name: "this session's job ends", newDue: false, wantPending: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, _, _, _, _ := newTestEngine(t)
			c := newCoordinatorState(eng)
			c.startupPending, c.sys.startupDue = true, tc.newDue
			c.sys.running = sysStartup
			c.systemJobDone(sysStartup, true)
			if c.startupPending != tc.wantPending {
				t.Fatalf("startupPending = %v, want %v", c.startupPending, tc.wantPending)
			}
		})
	}
}

// TestRequeueKeepsOpenedPriority covers Phase 6 review finding 7: an opened task
// sent back onto a path queued again at a lower priority keeps its place in
// the interactive lane.
func TestRequeueKeepsOpenedPriority(t *testing.T) {
	q := newWorkQueue()
	now := time.Now()
	q.Enqueue("n.md", PriorityInteractive, sourceOpen, now, 0)
	q.MarkOpened("n.md", now)
	task, _ := q.PopNext(false)
	q.FinishTask(task)
	q.Enqueue("n.md", PriorityHigh, "drive-change", now, 7) // queued again by the drain
	q.Requeue(task)
	got := q.queued["n.md"]
	if got.Priority != PriorityInteractive || !slices.Contains(q.interactiveLane, "n.md") || slices.Contains(q.highLane, "n.md") {
		t.Fatalf("priority %v, interactive %v, high %v: want the interactive lane only", got.Priority, q.interactiveLane, q.highLane)
	}
	if !slices.Contains(got.BatchIDs, 7) || got.OpenedAt.IsZero() {
		t.Fatalf("merge lost the batch or the open time: %+v", got)
	}
}
