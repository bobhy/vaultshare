package syncengine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// TestDrainGateHoldsEverythingUntilDrain covers rewrite plan P4.7 with the
// absolute gate (decided 2026-12-02) and its one exception (Phase 6): after
// Resume nothing runs until a drain has been applied, except a file the user
// opens whose Drive copy is still where the cache says. An opened file that
// isn't synced yet waits for the gate like everything else.
func TestDrainGateHoldsEverythingUntilDrain(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, "B")
	b := h.Device("B")
	h.Edit(b, "known.md", "v1\n")
	h.Edit(b, "other.md", "o1\n")
	h.Settle()

	if err := b.eng.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := b.eng.Resume(ctx); err != nil { // closes the gate
		t.Fatalf("Resume: %v", err)
	}
	h.Edit(b, "known.md", "v2\n")
	h.Edit(b, "other.md", "o2\n") // edited, not opened: waits
	h.Edit(b, "new.md", "fresh\n")
	b.eng.FlushDebounces()
	for _, p := range []string{"known.md", "new.md"} {
		if err := b.eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "open", Path: p}); err != nil {
			t.Fatalf("open %s: %v", p, err)
		}
	}
	ran := map[string]bool{}
	for task := b.eng.tryTakeJob(); task != nil; task = b.eng.tryTakeJob() {
		if !task.gateBypass {
			t.Fatalf("gate closed: %s (%v) ran before the drain without bypass", task.Path, task.Priority)
		}
		err := b.eng.executeTask(ctx, task)
		if errors.Is(err, errGateDeferred) {
			call(b.eng, func(r chan ack) any { return msgGateDefer{task: task, reply: r} })
			continue
		}
		b.eng.finishJob(ctx, task, err)
		ran[task.Path] = true
	}
	if !ran["known.md"] || ran["new.md"] || ran["other.md"] {
		t.Fatalf("before the drain, ran %v; want only the opened, synced known.md", ran)
	}
	files, _ := h.drive.LiveTree()
	if files["known.md"] != "v2\n" {
		t.Fatalf("the opened known.md wasn't synced before the drain: %q", files["known.md"])
	}
	if _, ok := files["new.md"]; ok {
		t.Fatalf("new.md was created while the gate was closed")
	}
	if files["other.md"] != "o1\n" {
		t.Fatalf("other.md was uploaded while the gate was closed")
	}

	h.Step(b) // the drain opens the gate; everything runs
	h.AssertConverged("v2", "o2", "fresh")
}

// TestStartReturnsBeforeDriveCalls covers P4.8: with loops, Start returns while
// the account check is still blocked, and changes.list is called only later, by
// the startup job.
func TestStartReturnsBeforeDriveCalls(t *testing.T) {
	eng, _, d, _, _ := newTestEngine(t)
	t.Cleanup(eng.Close)
	release := make(chan struct{})
	var once sync.Once
	releaseCheck := func() { once.Do(func() { close(release) }) }
	t.Cleanup(releaseCheck) // never leave the startup job parked, even on failure
	listed := make(chan struct{}, 1)
	var listedEarly atomic.Bool
	d.onAccountID = func() { <-release }
	d.beforeListChanges = func(string) error {
		select {
		case <-release:
		default:
			listedEarly.Store(true) // changes.list before the account check ended
		}
		select {
		case listed <- struct{}{}:
		default:
		}
		return nil
	}

	started := make(chan error, 1)
	go func() { started <- eng.Start(context.Background(), settings.DefaultSettings(), "MyVault", true) }()
	select {
	case err := <-started:
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	case <-time.After(loopWait):
		t.Fatalf("Start waited on the Google account check")
	}
	releaseCheck()
	select {
	case <-listed:
	case <-time.After(loopWait):
		t.Fatalf("the startup job never drained the feed")
	}
	if listedEarly.Load() {
		t.Fatalf("changes.list was called before the account check finished")
	}
}

// TestStartupOfflineRenameIsQueued covers B2.7: a rename made while Obsidian
// was closed is found by the startup diff and queued as an action, not mirrored
// to Drive inside Start.
func TestStartupOfflineRenameIsQueued(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	df := syncedNote(t, eng, v, d, d.rootID, "a.md", "content")
	if err := v.Rename(ctx, "a.md", "b.md"); err != nil {
		t.Fatal(err)
	}
	if err := eng.StartupLocalDiff(ctx); err != nil {
		t.Fatalf("StartupLocalDiff: %v", err)
	}
	if name := d.nodes[df.ID].file.Name; name != "a.md" {
		t.Fatalf("the startup diff renamed the Drive file itself (%s)", name)
	}
	drainQueueForTest(t, ctx, eng)
	if name := d.nodes[df.ID].file.Name; name != "b.md" {
		t.Fatalf("the queued rename didn't reach Drive: %s", name)
	}
}

// TestLoginSaveFailureKeepsEarlierHold covers B2.14: a login whose token can't
// be saved restores an account-check hold that existed before it, instead of
// clearing it and letting an unconfirmed token sync.
func TestLoginSaveFailureKeepsEarlierHold(t *testing.T) {
	ctx := context.Background()
	store := syncstate.NewMemoryStore()
	if err := store.PutMeta(ctx, syncstate.MetaKeyDriveAccount, syncstate.DriveAccountMeta{PermissionID: "acct-1", CheckPending: true}); err != nil {
		t.Fatal(err)
	}
	eng, _, d, a, _ := newTestEngineWithStore(t, store)
	t.Cleanup(eng.Close)
	d.accountErr = errors.New("about.get: 503") // the start can't confirm the account
	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !eng.syncBlocked() {
		t.Fatalf("setup: expected sync held for the unconfirmed account")
	}
	a.setErr = errors.New("secret storage unavailable")
	if err := eng.SetRefreshToken(ctx, "tok-2"); err == nil {
		t.Fatalf("expected the failed save to fail the login")
	}
	if !eng.syncBlocked() || !eng.cache.DriveAccount().CheckPending {
		t.Fatalf("the earlier hold was lifted (blocked=%v, pending=%v)", eng.syncBlocked(), eng.cache.DriveAccount().CheckPending)
	}
}

// TestResumeReportsFailedRecreate: when Resume can't re-create a missing sync
// folder, it says so and stays paused, instead of announcing a new folder.
func TestResumeReportsFailedRecreate(t *testing.T) {
	ctx := context.Background()
	eng, _, d, sink := startedEngine(t, settings.DefaultSettings())
	d.mu.Lock()
	delete(d.nodes, d.rootID)
	d.ensureSyncRootErr = errors.New("files.create: 500")
	d.mu.Unlock()
	_ = eng.handleSyncRootMissing(ctx)
	if !eng.IsPaused() {
		t.Fatalf("setup: expected the missing root to pause sync")
	}

	if err := eng.Resume(ctx); err == nil {
		t.Fatalf("Resume reported success although the folder couldn't be created")
	}
	if !eng.IsPaused() || !eng.holds().syncRootMissing {
		t.Fatalf("expected to stay paused with the root still missing")
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, n := range sink.notices {
		if strings.Contains(n, "created a new") {
			t.Fatalf("announced a new folder: %q", n)
		}
	}
}

// TestResumeDrainsPromptly: after Resume the drain runs at once, not at the
// next timer poll: the gate is closed only after the hold is lifted.
func TestResumeDrainsPromptly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng, calls := liveInBubble(t, syncstate.NewMemoryStore(), 0)
		synctest.Wait()
		if err := eng.Pause(context.Background()); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		before := calls.count()
		resumedAt := time.Now()
		if err := eng.Resume(context.Background()); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		calls.mu.Lock()
		var drainAt time.Time
		for i := before; i < len(calls.kinds); i++ {
			if calls.kinds[i] == "changes" {
				drainAt = calls.at[i]
				break
			}
		}
		calls.mu.Unlock()
		if drainAt.IsZero() || drainAt.Sub(resumedAt) > 3*time.Second {
			t.Fatalf("no drain within seconds of Resume (at %v after)", drainAt.Sub(resumedAt))
		}
		if eng.gateClosedForTest() {
			t.Fatalf("the gate is still closed after the drain")
		}
	})
}
