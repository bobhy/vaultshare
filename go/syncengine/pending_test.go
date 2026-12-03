package syncengine

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// Pending-work indicator and FlushAndPoll (rewrite plan P8.4).

// lastStatus returns the last GlobalStatusEvent the sink received.
func lastStatus(t *testing.T, s *fakeSink) settings.GlobalStatusEvent {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.events) == 0 {
		t.Fatal("no status pushed")
	}
	return s.events[len(s.events)-1]
}

func statusCount(s *fakeSink) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

// localEdit writes relPath in the vault and reports it, as Obsidian would.
func localEdit(t *testing.T, eng *Engine, vault *fakeVault, relPath, content, kind string) {
	t.Helper()
	now := time.Now().UnixMilli()
	vault.SetFile(relPath, content, now)
	if err := eng.OnVaultEvent(context.Background(), settings.VaultEventPayload{
		Kind: kind, Path: relPath, Size: int64(len(content)), MTimeMs: now,
	}); err != nil {
		t.Fatalf("vault event: %v", err)
	}
}

// TestPendingWorkCountsEventWork: every kind of event-driven work counts once
// per file; Full Scan (bulk) work doesn't.
func TestPendingWorkCountsEventWork(t *testing.T) {
	cases := []struct {
		name string
		set  func(c *coState, now time.Time)
		want int
	}{
		{"nothing", func(*coState, time.Time) {}, 0},
		{"edit in the hold-down", func(c *coState, _ time.Time) { c.local.debounces["a.md"] = &debounceEntry{} }, 1},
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
		eng, drive, vault, sink := virtualEngine(t, settings.DefaultSettings(), nil)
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
		before := statusCount(sink)
		for i := range 20 {
			localEdit(t, eng, vault, fmt.Sprintf("n%d.md", i), "x", "create")
		}
		synctest.Wait()
		if n := statusCount(sink) - before; n > 1 {
			t.Fatalf("%d pushes during the burst, want at most 1 before the rate limit", n)
		}
		time.Sleep(statusMinSpacing + time.Millisecond)
		synctest.Wait()
		if ev := lastStatus(t, sink); ev.PendingWork != 20 {
			t.Fatalf("after the rate limit: %+v, want 20 pending", ev)
		}
	})
}

// TestFlushAndPoll: the flush waits for a poll and for what it found, so
// another client's new file is in the vault when it returns; paused, it does
// nothing and reports false.
func TestFlushAndPoll(t *testing.T) {
	cases := []struct {
		name   string
		paused bool
		want   bool
	}{
		{"running: polls and pulls", false, true},
		{"paused: nothing", true, false},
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
				if _, err := drive.CreateFile(ctx, drive.rootID, "peer.md", gdrive.ContentMimeType("peer.md"),
					time.Now().UnixMilli(), []byte("from peer"), syncstate.Stamp{Client: "peer-client"}); err != nil {
					t.Fatal(err)
				}
				flushCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				got, err := eng.FlushAndPoll(flushCtx)
				if err != nil || got != tc.want {
					t.Fatalf("FlushAndPoll = %v, %v; want %v", got, err, tc.want)
				}
				_, pulled, _ := vault.Stat(ctx, "peer.md")
				if pulled != tc.want {
					t.Fatalf("peer.md in the vault on return: %v, want %v", pulled, tc.want)
				}
			})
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
