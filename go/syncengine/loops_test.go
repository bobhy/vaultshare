package syncengine

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// Tests of the live coordinator and workers (Start with runLoops), running on
// synctest's virtual clock for deterministic, zero-wall-clock execution.

const loopWait = 5 * time.Second

// liveEngine starts an engine with its loops on the bubble's virtual clock and
// closes it when the test ends.
func liveEngine(t *testing.T) (*Engine, *fakeVault, *fakeDrive) {
	t.Helper()
	v := newFakeVault()
	d := newFakeDrive()
	eng := NewEngine(EngineDeps{
		Vault:       v,
		Drive:       d,
		Auth:        &fakeAuth{token: "refresh-tok"},
		Store:       syncstate.NewMemoryStore(),
		Sink:        &fakeSink{},
		Now:         time.Now,
		WorkerCount: 2,
	})
	t.Cleanup(eng.Close)
	cfg := settings.DefaultSettings()
	if err := eng.Start(context.Background(), cfg, "MyVault", true); err != nil {
		t.Fatalf("Start: %v", err)
	}
	eng.SetVisible(true)
	synctest.Wait()
	return eng, v, d
}

// TestLoopsWorkersRunDispatchedTasks: a local edit reaches Drive through a file
// worker, and FlushPending(false) reports the queue drained.
func TestLoopsWorkersRunDispatchedTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng, v, d := liveEngine(t)
		v.SetFile("live.md", "hello", 1_700_000_000_100)
		if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "create", Path: "live.md", Size: 5, MTimeMs: 1_700_000_000_100}); err != nil {
			t.Fatalf("OnVaultEvent: %v", err)
		}
		flushCtx, cancel := context.WithTimeout(ctx, loopWait)
		defer cancel()
		if res := eng.FlushPending(flushCtx, false); !res.Drained {
			t.Fatalf("FlushPending(false) = %+v; want drained", res)
		}
		if !driveHasFile(d, "live.md", "hello") {
			t.Fatalf("live.md was not uploaded by a worker")
		}
	})
}

// TestLoopsSystemWorkerPolls: a Drive change reaches the vault through a poll
// run on the system worker at the poll cadence.
func TestLoopsSystemWorkerPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng, v, d := liveEngine(t)
		d.mu.Lock()
		df := d.seedFileLocked(d.rootID, "remote.md", []byte("from drive"), 1_700_000_000_100, "")
		d.changes = []gdrive.ChangeItem{{FileID: df.ID, File: &df}}
		d.mu.Unlock()
		time.Sleep(time.Minute + time.Second)
		synctest.Wait()
		if txt, ok := v.GetText("remote.md"); !ok || txt != "from drive" {
			t.Fatalf("remote.md = (%q, %v), want %q", txt, ok, "from drive")
		}
		_ = eng
	})
}

// TestLoopsPauseHoldsDispatchUntilResume: while paused nothing is dispatched;
// Resume lets the queued task run.
func TestLoopsPauseHoldsDispatchUntilResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng, v, d := liveEngine(t)
		if err := eng.Pause(ctx); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		v.SetFile("held.md", "wait", 1_700_000_000_100)
		if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "modify", Path: "held.md", Size: 4, MTimeMs: 1_700_000_000_100}); err != nil {
			t.Fatalf("OnVaultEvent: %v", err)
		}
		eng.FlushLocalChanges()
		time.Sleep(time.Second)
		synctest.Wait()
		if driveHasFile(d, "held.md", "wait") {
			t.Fatalf("a task ran while paused")
		}
		if high, _, _ := eng.queueCountsForTest(); high != 1 {
			t.Fatalf("expected the task held in the queue, high=%d", high)
		}
		if err := eng.Resume(ctx); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		synctest.Wait()
		if !driveHasFile(d, "held.md", "wait") {
			t.Fatalf("the held task did not run after Resume")
		}
	})
}

// TestLoopsStopAndCloseShutDown: Stop ends the workers (the queue keeps its
// tasks), Start brings them back, and Close ends the coordinator; later calls
// return without blocking.
func TestLoopsStopAndCloseShutDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng, v, d := liveEngine(t)
		eng.Stop()
		if eng.loopsActive() {
			t.Fatalf("loops still active after Stop")
		}
		v.SetFile("after.md", "x", 1_700_000_000_100)
		if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "modify", Path: "after.md", Size: 1, MTimeMs: 1_700_000_000_100}); err != nil {
			t.Fatalf("OnVaultEvent after Stop: %v", err)
		}
		eng.FlushLocalChanges()
		time.Sleep(time.Second)
		synctest.Wait()
		if driveHasFile(d, "after.md", "x") {
			t.Fatalf("a task ran after Stop")
		}
		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
			t.Fatalf("restart: %v", err)
		}
		eng.SetVisible(true)
		synctest.Wait()
		if !driveHasFile(d, "after.md", "x") {
			t.Fatalf("the queued task did not run after restart")
		}

		eng.Close()
		select {
		case <-eng.co.done:
		default:
			t.Fatalf("coordinator still running after Close")
		}
		done := make(chan struct{})
		go func() {
			eng.TriggerEventSync(ctx, "open", "after.md")
			eng.FlushLocalChanges()
			_ = eng.IsPaused()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(loopWait):
			t.Fatalf("calls after Close blocked")
		}
	})
}

func TestStartCanceledContextDoesNotLaunchLoops(t *testing.T) {
	v := newFakeVault()
	d := newFakeDrive()
	eng := NewEngine(EngineDeps{
		Vault:       v,
		Drive:       d,
		Auth:        &fakeAuth{token: "refresh-tok"},
		Store:       syncstate.NewMemoryStore(),
		Sink:        &fakeSink{},
		WorkerCount: 1,
	})
	t.Cleanup(eng.Close)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true)
	if err == nil {
		t.Fatal("expected canceled Start error, got nil")
	}
	if eng.loopsActive() {
		t.Fatal("loops became active after canceled Start")
	}
}

type blockingCreateDrive struct {
	*fakeDrive
	started chan string
	release chan struct{}
}

func (b *blockingCreateDrive) CreateFile(ctx context.Context, parentID, name, mimeType string, mtimeMs int64, data []byte, stamp syncstate.Stamp) (gdrive.DriveFile, error) {
	b.started <- name
	<-b.release
	return b.fakeDrive.CreateFile(ctx, parentID, name, mimeType, mtimeMs, data, stamp)
}

func TestLoopsDynamicWorkerLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		v := newFakeVault()
		fd := newFakeDrive()
		d := &blockingCreateDrive{
			fakeDrive: fd,
			started:   make(chan string, 10),
			release:   make(chan struct{}),
		}
		eng := NewEngine(EngineDeps{
			Vault: v,
			Drive: d,
			Auth:  &fakeAuth{token: "refresh-tok"},
			Store: syncstate.NewMemoryStore(),
			Sink:  &fakeSink{},
			Now:   time.Now,
			// WorkerCount left 0 so the production pool scales dynamically via settings.
		})
		t.Cleanup(eng.Close)

		cfg := settings.DefaultSettings()
		cfg.MaxConcurrentWorkers = 2
		if err := eng.Start(ctx, cfg, "MyVault", true); err != nil {
			t.Fatalf("Start: %v", err)
		}
		eng.SetVisible(true)
		synctest.Wait()

		files := []string{"f1.md", "f2.md", "f3.md", "f4.md", "f5.md", "f6.md"}
		for _, f := range files {
			v.SetFile(f, "body-"+f, 1_700_000_000_100)
			if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "create", Path: f, Size: int64(len("body-" + f)), MTimeMs: 1_700_000_000_100}); err != nil {
				t.Fatalf("OnVaultEvent(%s): %v", f, err)
			}
		}
		eng.FlushLocalChanges()
		synctest.Wait()

		if high, _, inFlight := eng.queueCountsForTest(); inFlight != 2 || high != 4 {
			t.Fatalf("with limit 2: got (high=%d, inFlight=%d), want (4, 2)", high, inFlight)
		}

		cfg.MaxConcurrentWorkers = 5
		if err := eng.UpdateSettings(ctx, cfg); err != nil {
			t.Fatalf("UpdateSettings(5): %v", err)
		}
		synctest.Wait()

		if high, _, inFlight := eng.queueCountsForTest(); inFlight != 5 || high != 1 {
			t.Fatalf("after raising limit to 5: got (high=%d, inFlight=%d), want (1, 5)", high, inFlight)
		}

		// Lowering the limit holds the remaining queued task until in-flight drops below 2.
		cfg.MaxConcurrentWorkers = 2
		if err := eng.UpdateSettings(ctx, cfg); err != nil {
			t.Fatalf("UpdateSettings(2): %v", err)
		}
		d.release <- struct{}{}
		synctest.Wait()
		if high, _, inFlight := eng.queueCountsForTest(); inFlight != 4 || high != 1 {
			t.Fatalf("after lowering limit to 2 and releasing 1: got (high=%d, inFlight=%d), want (1, 4)", high, inFlight)
		}

		close(d.release)
		flushCtx, cancel := context.WithTimeout(ctx, loopWait)
		defer cancel()
		if res := eng.FlushPending(flushCtx, false); !res.Drained {
			t.Fatalf("FlushPending(false) = %+v; want drained", res)
		}
		for _, f := range files {
			if !driveHasFile(fd, f, "body-"+f) {
				t.Fatalf("%s was not uploaded", f)
			}
		}
	})
}
