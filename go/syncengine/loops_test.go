package syncengine

import (
	"context"
	"strings"
	"testing"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
)

// Tests of the live coordinator and workers (Start with runLoops). They run real
// goroutines, so they wait for an outcome with a deadline instead of stepping.

const loopWait = 5 * time.Second

// eventually polls cond until it holds or loopWait passes.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(loopWait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// liveEngine starts an engine with its loops and a short poll cadence, and
// closes it when the test ends.
func liveEngine(t *testing.T) (*Engine, *fakeVault, *fakeDrive) {
	t.Helper()
	eng, v, d, _, _ := newTestEngine(t)
	cfg := settings.DefaultSettings()
	cfg.DrivePollActiveMs = 20
	cfg.DrivePollIdleMs = 20
	if err := eng.Start(context.Background(), cfg, "MyVault", true); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(eng.Close)
	return eng, v, d
}

func driveHasFile(d *fakeDrive, name, content string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, n := range d.nodes {
		if n.file.Name == name && !n.file.Trashed && string(n.data) == content {
			return true
		}
	}
	return false
}

// driveHasFileAt is driveHasFile by path: relPath's folders are followed from
// the sync root, so a file of the right name in another folder doesn't count.
func driveHasFileAt(d *fakeDrive, relPath, content string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	parent := d.rootID
	parts := strings.Split(relPath, "/")
	for i, name := range parts {
		found := ""
		for id, n := range d.nodes {
			if n.file.Name == name && !n.file.Trashed && n.file.FirstParent() == parent &&
				(i < len(parts)-1 || string(n.data) == content) {
				found = id
				break
			}
		}
		if found == "" {
			return false
		}
		parent = found
	}
	return true
}

// TestLoopsWorkersRunDispatchedTasks: a local edit reaches Drive through a file
// worker, and FlushHighPriority reports the queue drained.
func TestLoopsWorkersRunDispatchedTasks(t *testing.T) {
	ctx := context.Background()
	eng, v, d := liveEngine(t)
	v.SetFile("live.md", "hello", 1_700_000_000_100)
	if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "create", Path: "live.md", Size: 5, MTimeMs: 1_700_000_000_100}); err != nil {
		t.Fatalf("OnVaultEvent: %v", err)
	}
	flushCtx, cancel := context.WithTimeout(ctx, loopWait)
	defer cancel()
	if drained, err := eng.FlushHighPriority(flushCtx); err != nil || !drained {
		t.Fatalf("FlushHighPriority = %v, %v; want drained", drained, err)
	}
	if !driveHasFile(d, "live.md", "hello") {
		t.Fatalf("live.md was not uploaded by a worker")
	}
}

// TestLoopsSystemWorkerPolls: a Drive change reaches the vault through a poll
// run on the system worker at the poll cadence.
func TestLoopsSystemWorkerPolls(t *testing.T) {
	eng, v, d := liveEngine(t)
	d.mu.Lock()
	df := d.seedFileLocked(d.rootID, "remote.md", []byte("from drive"), 1_700_000_000_100, "")
	d.changes = []gdrive.ChangeItem{{FileID: df.ID, File: &df}}
	d.mu.Unlock()
	eventually(t, "the poll to pull remote.md", func() bool {
		txt, ok := v.GetText("remote.md")
		return ok && txt == "from drive"
	})
	_ = eng
}

// TestLoopsPauseHoldsDispatchUntilResume: while paused nothing is dispatched;
// Resume lets the queued task run.
func TestLoopsPauseHoldsDispatchUntilResume(t *testing.T) {
	ctx := context.Background()
	eng, v, d := liveEngine(t)
	if err := eng.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	v.SetFile("held.md", "wait", 1_700_000_000_100)
	if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "open", Path: "held.md"}); err != nil {
		t.Fatalf("OnVaultEvent: %v", err)
	}
	time.Sleep(100 * time.Millisecond) // a worker would have picked it up by now
	if driveHasFile(d, "held.md", "wait") {
		t.Fatalf("a task ran while paused")
	}
	if high, _, _ := eng.queueCountsForTest(); high != 1 {
		t.Fatalf("expected the task held in the queue, high=%d", high)
	}
	if err := eng.Resume(ctx); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	eventually(t, "the held task to run after Resume", func() bool { return driveHasFile(d, "held.md", "wait") })
}

// TestLoopsStopAndCloseShutDown: Stop ends the workers (the queue keeps its
// tasks), Start brings them back, and Close ends the coordinator; later calls
// return without blocking.
func TestLoopsStopAndCloseShutDown(t *testing.T) {
	ctx := context.Background()
	eng, v, d := liveEngine(t)
	eng.Stop()
	if eng.loopsActive() {
		t.Fatalf("loops still active after Stop")
	}
	v.SetFile("after.md", "x", 1_700_000_000_100)
	if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "open", Path: "after.md"}); err != nil {
		t.Fatalf("OnVaultEvent after Stop: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if driveHasFile(d, "after.md", "x") {
		t.Fatalf("a task ran after Stop")
	}
	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
		t.Fatalf("restart: %v", err)
	}
	eventually(t, "the queued task to run after restart", func() bool { return driveHasFile(d, "after.md", "x") })

	eng.Close()
	select {
	case <-eng.co.done:
	default:
		t.Fatalf("coordinator still running after Close")
	}
	done := make(chan struct{})
	go func() {
		_ = eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "open", Path: "after.md"})
		eng.FlushDebounces()
		_ = eng.IsPaused()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(loopWait):
		t.Fatalf("calls after Close blocked")
	}
}
