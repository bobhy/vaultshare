package syncengine

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// Poll cadence and triggers (rewrite plan P4.5; remediation B2.1), on a virtual
// clock: synctest advances time whenever every goroutine of the engine is
// blocked, so half an hour of cadence runs in milliseconds.

// cadenceRun starts a live engine with cfg, runs act, lets virtual time pass for
// d, and returns how many changes.list calls were made and whether the engine
// ended offline.
func cadenceRun(t *testing.T, cfg settings.PluginSettings, d time.Duration, act func(eng *Engine)) (polls int32, offline bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		drive := newFakeDrive()
		var n atomic.Int32
		drive.beforeListChanges = func(string) error {
			n.Add(1)
			return nil
		}
		eng := NewEngine(EngineDeps{
			Vault:       newFakeVault(),
			Drive:       drive,
			Auth:        &fakeAuth{token: "refresh-tok"},
			Store:       syncstate.NewMemoryStore(),
			Sink:        &fakeSink{},
			Now:         time.Now, // the bubble's virtual clock
			WorkerCount: 1,
		})
		t.Cleanup(eng.Close) // also on failure, or the bubble never empties
		if err := eng.Start(context.Background(), cfg, "MyVault", true); err != nil {
			t.Fatalf("Start: %v", err)
		}
		synctest.Wait() // the startup job and its first drain
		if act != nil {
			act(eng)
		}
		time.Sleep(d)
		synctest.Wait()
		polls, offline = n.Load(), eng.isOffline()
	})
	return polls, offline
}

func cadenceSettings(activeMs, idleMs int) settings.PluginSettings {
	cfg := settings.DefaultSettings()
	cfg.DrivePollActiveMs, cfg.DrivePollIdleMs = activeMs, idleMs
	return cfg
}

func TestCadenceTimerSurvivesHeartbeat(t *testing.T) {
	cases := []struct {
		name        string
		cfg         settings.PluginSettings
		act         func(eng *Engine)
		atLeast     int32
		atMost      int32
		wantOffline bool
	}{
		{
			// Idle cadence 10 min: before B2.1's fix the 1-minute heartbeat reset
			// the timer, so it never fired.
			name: "default idle cadence fires", cfg: settings.DefaultSettings(),
			atLeast: 4, atMost: 5, wantOffline: false,
		},
		{
			name: "a 90 s interval fires", cfg: cadenceSettings(90_000, 90_000),
			atLeast: 18, atMost: 23, wantOffline: false,
		},
		{
			// Offline uses the idle cadence and a successful poll ends it.
			name: "recovers after going offline", cfg: cadenceSettings(90_000, 90_000),
			act:     func(eng *Engine) { eng.setOffline(true) },
			atLeast: 18, atMost: 23, wantOffline: false,
		},
		{
			name: "no timer polls while hidden", cfg: cadenceSettings(90_000, 90_000),
			act:     func(eng *Engine) { eng.SetVisible(false) },
			atLeast: 1, atMost: 1, wantOffline: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			polls, offline := cadenceRun(t, tc.cfg, 31*time.Minute, tc.act)
			if polls < tc.atLeast || polls > tc.atMost {
				t.Fatalf("%d polls in 31 virtual minutes, want %d..%d", polls, tc.atLeast, tc.atMost)
			}
			if offline != tc.wantOffline {
				t.Fatalf("offline=%v at the end, want %v", offline, tc.wantOffline)
			}
		})
	}
}

// TestCadenceActiveAfterLocalActivity: local editing switches to the active
// cadence for activityWindow, then back to idle.
func TestCadenceActiveAfterLocalActivity(t *testing.T) {
	// 30 s active, 10 min idle; activity at the start: about 10 polls in the
	// first 5 minutes, then none until the idle timer.
	polls, _ := cadenceRun(t, cadenceSettings(30_000, 600_000), 9*time.Minute, func(eng *Engine) {
		eng.noteActivity(activityLocal)
	})
	if polls < 9 || polls > 13 {
		t.Fatalf("%d polls, want about 10 at the active cadence then idle", polls)
	}
}

// TestCadenceTriggersCoalesce: a burst of triggers costs at most two polls (one
// now, one after minPollSpacing), and the window becoming visible polls at once.
func TestCadenceTriggersCoalesce(t *testing.T) {
	polls, _ := cadenceRun(t, settings.DefaultSettings(), 10*time.Second, func(eng *Engine) {
		for range 20 {
			eng.RequestPoll("focus")
		}
	})
	// 1 startup drain + at most 2 for the burst.
	if polls < 2 || polls > 3 {
		t.Fatalf("%d polls for a burst of 20 triggers, want 2..3", polls)
	}

	polls, _ = cadenceRun(t, settings.DefaultSettings(), 10*time.Second, func(eng *Engine) {
		eng.SetVisible(false)
		time.Sleep(time.Minute)
		eng.RequestPoll("visible")
	})
	if polls != 2 {
		t.Fatalf("%d polls, want the startup drain plus one when the window is shown", polls)
	}
}

// TestFailedPathRetriedAfterBackoff covers B2.10: a path whose task failed runs
// again after its backoff without any new event for it.
func TestFailedPathRetriedAfterBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		vault := newFakeVault()
		drive := newFakeDrive()
		eng := NewEngine(EngineDeps{
			Vault: vault, Drive: drive, Auth: &fakeAuth{token: "refresh-tok"},
			Store: syncstate.NewMemoryStore(), Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
		})
		t.Cleanup(eng.Close)
		if err := eng.Start(context.Background(), settings.DefaultSettings(), "MyVault", true); err != nil {
			t.Fatalf("Start: %v", err)
		}
		synctest.Wait()
		drive.mu.Lock()
		df := drive.seedFileLocked(drive.rootID, "flaky.md", []byte("from drive"), 1_700_000_000_100, "")
		drive.failDownloadID = df.ID
		drive.changes = []gdrive.ChangeItem{{FileID: df.ID, File: &df}}
		drive.mu.Unlock()
		eng.RequestPoll("focus")
		synctest.Wait()
		if _, ok := vault.GetText("flaky.md"); ok {
			t.Fatalf("setup: the download should have failed")
		}
		drive.mu.Lock()
		drive.failDownloadID = ""
		drive.mu.Unlock()
		time.Sleep(retryBaseDelay + time.Second)
		synctest.Wait()
		if txt, ok := vault.GetText("flaky.md"); !ok || txt != "from drive" {
			t.Fatalf("the failed path was not retried after its backoff (ok=%v, %q)", ok, txt)
		}
	})
}
