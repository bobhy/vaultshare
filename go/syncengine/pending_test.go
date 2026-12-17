package syncengine

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// Pending-work indicator and FlushPending (rewrite plan P8.4).

// TestPendingWorkCountsEventWork: every kind of event-driven work counts once
// per file; Full Scan (bulk) work doesn't.
func TestPendingWorkCountsEventWork(t *testing.T) {
	cases := []struct {
		name string
		set  func(c *coState, now time.Time)
		want int
	}{
		{"nothing", func(*coState, time.Time) {}, 0},
		{"edit in dirtyLocal (single mode)", func(c *coState, _ time.Time) { c.local.dirtyLocal["a.md"] = dirtyLocalEntry{} }, 1},
		{"edit in the hold-down (multi mode)", func(c *coState, _ time.Time) { c.local.debounces["a.md"] = &debounceEntry{} }, 1},
		{"delete awaiting rename matching", func(c *coState, _ time.Time) { c.local.pendingDeletes["a.md"] = &pendingDeleteEntry{} }, 1},
		// Only a memory for rename matching; the upload is counted elsewhere.
		{"recent create remembered for rename matching", func(c *coState, _ time.Time) { c.local.pendingCreates["a.md"] = &pendingCreateEntry{} }, 0},
		{"queued high", func(c *coState, now time.Time) { c.queue.Enqueue("a.md", PriorityHigh, "modify", now, 0) }, 1},
		{"queued interactive", func(c *coState, now time.Time) { c.queue.Enqueue("a.md", PriorityInteractive, "open", now, 0) }, 1},
		{"queued rename", func(c *coState, _ time.Time) {
			c.queue.EnqueueAction(SyncTask{Kind: TaskLocalRename, OldPath: "a.md", Path: "b.md", Priority: PriorityHigh})
		}, 1},
		{"queued Full Scan work", func(c *coState, now time.Time) { c.queue.Enqueue("a.md", PriorityBulk, "scan", now, 0) }, 0},
		{"one file in hold-down and queued", func(c *coState, now time.Time) {
			c.local.debounces["a.md"] = &debounceEntry{}
			c.queue.Enqueue("a.md", PriorityHigh, "modify", now, 0)
		}, 1},
		{"two files", func(c *coState, now time.Time) {
			c.local.debounces["a.md"] = &debounceEntry{}
			c.queue.Enqueue("b.md", PriorityHigh, "modify", now, 0)
		}, 2},
		// A running folder rename holds every path it locks; still one file's work.
		{"running folder rename", func(c *coState, _ time.Time) {
			t := &SyncTask{Kind: TaskLocalFolderRename, OldPath: "a", Path: "b", Priority: PriorityHigh}
			for _, p := range []string{"a", "b", "a/x.md", "b/x.md"} {
				c.queue.inFlight[p] = t
			}
		}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, _, _, _, _ := newTestEngine(t)
			c := newCoordinatorState(eng)
			tc.set(c, eng.now())
			if got := c.pendingWork(); got != tc.want {
				t.Fatalf("pendingWork = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestPendingWorkPushed: a local edit shows as pending through its hold-down
// and upload, and the count returns to 0 once it is on Drive; the startup
// catch-up is reported while it runs.
func TestPendingWorkPushed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := settings.DefaultSettings()
		cfg.ContinuousSyncMode = settings.ContinuousSyncMulti
		eng, drive, vault, sink := virtualEngine(t, cfg, nil)
		sink.mu.Lock()
		sawCatchUp := false
		for _, ev := range sink.events {
			sawCatchUp = sawCatchUp || ev.CatchingUp
		}
		sink.mu.Unlock()
		if !sawCatchUp {
			t.Fatal("startup catch-up never reported")
		}
		if ev := lastStatus(t, sink); ev.CatchingUp || ev.PendingWork != 0 {
			t.Fatalf("after startup: %+v, want idle", ev)
		}

		localEdit(t, eng, vault, "a.md", "hello", "create")
		time.Sleep(time.Second) // past the push rate limit, inside the hold-down
		synctest.Wait()
		if ev := lastStatus(t, sink); ev.PendingWork != 1 {
			t.Fatalf("during the hold-down: %+v, want 1 pending", ev)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if ev := lastStatus(t, sink); ev.PendingWork != 0 {
			t.Fatalf("after upload: %+v, want 0 pending", ev)
		}
		if !driveHasFile(drive, "a.md", "hello") {
			t.Fatal("a.md not on Drive")
		}
	})
}

// TestPendingWorkPushRateLimited: a burst that moves only the count costs one
// push at once and one after statusMinSpacing, with the final count.
func TestPendingWorkPushRateLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng, _, vault, sink := virtualEngine(t, settings.DefaultSettings(), nil)
		time.Sleep(time.Second)
		synctest.Wait()
		before, runsBefore := statusCount(sink), eng.coState.countRuns.Load()
		for i := range 20 {
			localEdit(t, eng, vault, fmt.Sprintf("n%d.md", i), "x", "create")
		}
		synctest.Wait()
		if n := statusCount(sink) - before; n > 1 {
			t.Fatalf("%d pushes during the burst, want at most 1 before the rate limit", n)
		}
		// The count walks every queued path: once for the burst, not per message.
		if n := eng.coState.countRuns.Load() - runsBefore; n > 1 {
			t.Fatalf("count computed %d times during the burst, want at most 1", n)
		}
		time.Sleep(statusMinSpacing + time.Millisecond)
		synctest.Wait()
		if ev := lastStatus(t, sink); ev.PendingWork != 20 {
			t.Fatalf("after the rate limit: %+v, want 20 pending", ev)
		}
	})
}

// TestFlushPending: FlushPending(true) waits for a poll and for what it found,
// so another client's new file is in the vault when it returns; it reports a
// poll that failed, and does nothing when paused. FlushPending(false) drains
// local work without calling changes.list.
func TestFlushPending(t *testing.T) {
	errOffline := fmt.Errorf("offline")
	cases := []struct {
		name      string
		paused    bool
		pollFails bool
		want      settings.FlushResult
		pulled    bool
	}{
		{"running: polls and pulls", false, false, settings.FlushResult{Drained: true, DriveCheck: settings.DriveCheckDone}, true},
		{"poll fails: reported", false, true, settings.FlushResult{Drained: true, DriveCheck: settings.DriveCheckFailed}, false},
		{"paused: nothing", true, false, settings.FlushResult{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				eng, drive, vault, _ := virtualEngine(t, settings.DefaultSettings(), nil)
				if tc.paused {
					if err := eng.Pause(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if tc.pollFails {
					drive.mu.Lock()
					drive.beforeListChanges = func(string) error { return errOffline }
					drive.mu.Unlock()
				}
				if _, err := drive.CreateFile(ctx, drive.rootID, "peer.md", gdrive.ContentMimeType("peer.md"),
					time.Now().UnixMilli(), []byte("from peer"), syncstate.Stamp{Client: "peer-client"}); err != nil {
					t.Fatal(err)
				}
				flushCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				if got := eng.FlushPending(flushCtx, true); got != tc.want {
					t.Fatalf("FlushPending(true) = %+v, want %+v", got, tc.want)
				}
				_, pulled, _ := vault.Stat(ctx, "peer.md")
				if pulled != tc.pulled {
					t.Fatalf("peer.md in the vault on return: %v, want %v", pulled, tc.pulled)
				}
			})
		})
	}

	t.Run("poll=false drains local edit without calling changes.list", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			eng, drive, vault, _ := virtualEngine(t, settings.DefaultSettings(), nil)
			listCalls := 0
			drive.mu.Lock()
			drive.beforeListChanges = func(string) error {
				listCalls++
				return nil
			}
			drive.mu.Unlock()
			localEdit(t, eng, vault, "local.md", "hello", "create")
			flushCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			got := eng.FlushPending(flushCtx, false)
			if got != (settings.FlushResult{Drained: true}) {
				t.Fatalf("FlushPending(false) = %+v, want {Drained:true}", got)
			}
			if listCalls != 0 {
				t.Fatalf("FlushPending(false) called changes.list %d times, want 0", listCalls)
			}
			if !driveHasFile(drive, "local.md", "hello") {
				t.Fatal("local.md not uploaded by FlushPending(false)")
			}
		})
	})
}

// TestFlushPendingDuringFullScan: a running Full Scan isn't waited for; the
// flush still sends local work and reports its Drive check as deferred.
func TestFlushPendingDuringFullScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng, drive, vault, _ := virtualEngine(t, settings.DefaultSettings(), nil)
		time.Sleep(time.Minute)
		synctest.Wait()
		started, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		drive.mu.Lock()
		drive.onListChildren = func(string) {
			once.Do(func() {
				close(started)
				<-release
			})
		}
		drive.mu.Unlock()
		eng.RequestFullScan()
		<-started
		localEdit(t, eng, vault, "a.md", "hello", "create")
		flushCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		got := eng.FlushPending(flushCtx, true)
		close(release)
		want := settings.FlushResult{Drained: true, DriveCheck: settings.DriveCheckDeferred}
		if got != want {
			t.Fatalf("FlushPending = %+v, want %+v", got, want)
		}
		if !driveHasFile(drive, "a.md", "hello") {
			t.Fatal("a.md not on Drive after the flush")
		}
	})
}

// TestFlushPollGoesAheadOfScan: with a poll and a Full Scan both due, the
// system worker gets the poll first only when a flush waits for it.
func TestFlushPollGoesAheadOfScan(t *testing.T) {
	cases := []struct {
		name       string
		flushWaits bool
		want       systemJobKind
	}{
		{"no flush waiting: scan first", false, sysFullScan},
		{"flush waiting: poll first", true, sysPollCycle},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, _, _, _, _ := newTestEngine(t)
			c := newCoordinatorState(eng)
			c.h.needsLogin, c.h.paused, c.gateClosed = false, false, false
			c.sys.scanDue, c.sys.pollDue = true, true
			if tc.flushWaits {
				c.pollWaiters = []chan string{make(chan string, 1)}
			}
			taker := make(chan systemJobKind, 1)
			c.sys.taker = taker
			c.dispatchSystem()
			if got := <-taker; got != tc.want {
				t.Fatalf("dispatched %v, want %v", got, tc.want)
			}
		})
	}
}

// TestCatchingUpOnlyWhileSyncCanRun: the catch-up flag is off while it can't
// progress, so the indicator doesn't claim work is under way.
func TestCatchingUpOnlyWhileSyncCanRun(t *testing.T) {
	cases := []struct {
		name string
		set  func(h *holdState)
		want bool
	}{
		{"running", func(*holdState) {}, true},
		{"paused", func(h *holdState) { h.paused = true }, false},
		{"signed out", func(h *holdState) { h.needsLogin = true }, false},
		{"offline", func(h *holdState) { h.offline = true }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, _, _, _, _ := newTestEngine(t)
			c := newCoordinatorState(eng)
			c.h.needsLogin, c.h.paused, c.h.loopsActive, c.gateClosed = false, false, true, true
			tc.set(&c.h)
			if got := c.globalStatus().CatchingUp; got != tc.want {
				t.Fatalf("CatchingUp = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGlobalStatusMatchesPush: the status RPCs return (Engine.GlobalStatus)
// carries the same pending-work count as the push, so a reply can't reset it.
func TestGlobalStatusMatchesPush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		eng, _, vault, sink := virtualEngine(t, settings.DefaultSettings(), nil)
		localEdit(t, eng, vault, "a.md", "hello", "create")
		time.Sleep(time.Second)
		synctest.Wait()
		if got, pushed := eng.GlobalStatus(), lastStatus(t, sink); got != pushed || got.PendingWork != 1 {
			t.Fatalf("GlobalStatus %+v, pushed %+v; want equal, 1 pending", got, pushed)
		}
	})
}
