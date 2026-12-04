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
	return eng, calls
}

// TestFirstScanWaitsForTheDrain: a session's first Full Scan starts only after
// its first changes.list drain has been applied, and the catch-up statistic
// times the startup diff plus that drain.
func TestFirstScanWaitsForTheDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		eng, calls := liveInBubble(t, syncstate.NewMemoryStore(), 30*time.Second)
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

// TestAutoScanSpacingAcrossSessions: when the previous session started a scan
// 2 minutes ago, the new session's first scan waits until FullScanMinSpacingMin
// (default 10) has passed since then.
func TestAutoScanSpacingAcrossSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := syncstate.NewMemoryStore()
		start := time.Now()
		if err := store.PutMeta(context.Background(), syncstate.MetaKeyFullScan, syncstate.FullScanMeta{
			Initialized: true, LastStartedAtMs: start.Add(-2 * time.Minute).UnixMilli(),
			LastCompletedAtMs: start.Add(-time.Minute).UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		_, calls := liveInBubble(t, store, 0)
		time.Sleep(7 * time.Minute)
		synctest.Wait()
		if at, ok := calls.first("scan"); ok {
			t.Fatalf("a scan ran at +%s, within the spacing", at.Sub(start))
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		at, ok := calls.first("scan")
		if !ok {
			t.Fatalf("no scan once the spacing had passed")
		}
		if d := at.Sub(start); d < 8*time.Minute || d > 8*time.Minute+5*time.Second {
			t.Fatalf("the scan ran at +%s, want +8m (10m after the last scan started)", d)
		}
	})
}

// TestResumeDrainsPromptly (4b low review): after Resume the drain runs at once,
// not at the next timer poll: the gate is closed only after the hold is lifted.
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
