package syncengine

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// Poll cadence, continuous sync modes, triggers, and periodic Full Scan timer
// on synctest's virtual clock.

func cadenceRun(t *testing.T, cfg settings.PluginSettings, d time.Duration, act func(eng *Engine)) (polls int32, offline bool) {
	t.Helper()
	times, offline := cadenceRecord(t, cfg, d, func(_ *testing.T, eng *Engine, _ *fakeDrive, _ *fakeVault) {
		if act != nil {
			act(eng)
		}
	})
	return int32(len(times)), offline
}

func cadenceRecord(t *testing.T, cfg settings.PluginSettings, d time.Duration, act func(t *testing.T, eng *Engine, drive *fakeDrive, vault *fakeVault)) (times []time.Duration, offline bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var at []time.Time
		eng, drive, vault, _ := virtualEngine(t, cfg, func(drive *fakeDrive) {
			drive.beforeListChanges = func(string) error {
				mu.Lock()
				at = append(at, time.Now())
				mu.Unlock()
				return nil
			}
		})
		start := time.Now()
		if act != nil {
			act(t, eng, drive, vault)
		}
		time.Sleep(time.Until(start.Add(d)))
		synctest.Wait()
		mu.Lock()
		for _, a := range at {
			times = append(times, a.Sub(start))
		}
		mu.Unlock()
		offline = eng.isOffline()
	})
	return times, offline
}

func virtualEngine(t *testing.T, cfg settings.PluginSettings, prep func(drive *fakeDrive)) (*Engine, *fakeDrive, *fakeVault, *fakeSink) {
	t.Helper()
	drive := newFakeDrive()
	drive.recordFeed = true
	if prep != nil {
		prep(drive)
	}
	vault, sink := newFakeVault(), &fakeSink{}
	eng := NewEngine(EngineDeps{
		Vault:       vault,
		Drive:       drive,
		Auth:        &fakeAuth{token: "refresh-tok"},
		Store:       syncstate.NewMemoryStore(),
		Sink:        sink,
		Now:         time.Now,
		WorkerCount: 1,
	})
	t.Cleanup(eng.Close)
	if err := eng.Start(context.Background(), cfg, "MyVault", true); err != nil {
		t.Fatalf("Start: %v", err)
	}
	synctest.Wait()
	return eng, drive, vault, sink
}

func multiModeSettings(pollIntervalSec int) settings.PluginSettings {
	cfg := settings.DefaultSettings()
	cfg.CollaborationMode = settings.CollaborationMulti
	cfg.DriveSyncLatencySec = pollIntervalSec
	return cfg
}

func TestCadenceModesAndHeartbeat(t *testing.T) {
	cases := []struct {
		name        string
		cfg         settings.PluginSettings
		act         func(eng *Engine)
		atLeast     int32
		atMost      int32
		wantOffline bool
	}{
		{
			name:    "single active client (default) runs no timer polls",
			cfg:     settings.DefaultSettings(),
			atLeast: 1, atMost: 1, wantOffline: false,
		},
		{
			name:    "multi mode default 30s polls repeatedly and survives heartbeat",
			cfg:     multiModeSettings(30),
			atLeast: 60, atMost: 64, wantOffline: false,
		},
		{
			name:    "multi mode 90s interval fires",
			cfg:     multiModeSettings(90),
			atLeast: 18, atMost: 23, wantOffline: false,
		},
		{
			name:    "multi mode recovers after going offline",
			cfg:     multiModeSettings(90),
			act:     func(eng *Engine) { eng.setOffline(true) },
			atLeast: 18, atMost: 23, wantOffline: false,
		},
		{
			name:    "multi mode suppresses timer polls while hidden",
			cfg:     multiModeSettings(90),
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

func TestSingleModeDirtyLocalIdleFlushAndMobileWake(t *testing.T) {
	t.Run("trailing idle-flush timer resets across edits and flushes batch at IdleSyncDelaySec", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := settings.DefaultSettings()
			cfg.CollaborationMode = settings.CollaborationSingle
			cfg.IdleSyncDelaySec = 60
			eng, drive, vault, _ := virtualEngine(t, cfg, nil)

			localEdit(t, eng, vault, "a.md", "alpha", "create")
			time.Sleep(40 * time.Second)
			synctest.Wait()
			if driveHasFile(drive, "a.md", "alpha") {
				t.Fatal("a.md flushed before IdleSyncDelaySec")
			}

			// Second edit resets trailing idle timer to another 60s (total 100s from start).
			localEdit(t, eng, vault, "b.md", "beta", "create")
			time.Sleep(40 * time.Second)
			synctest.Wait()
			if driveHasFile(drive, "a.md", "alpha") || driveHasFile(drive, "b.md", "beta") {
				t.Fatal("dirtyLocal flushed before trailing idle deadline")
			}

			time.Sleep(25 * time.Second)
			synctest.Wait()
			if !driveHasFile(drive, "a.md", "alpha") || !driveHasFile(drive, "b.md", "beta") {
				t.Fatalf("dirtyLocal batch did not flush after trailing idle wait")
			}
		})
	})

	t.Run("SetVisible(true) flushes dirtyLocal immediately when wall-clock age exceeds IdleSyncDelaySec", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var clockMu sync.Mutex
			now := time.Unix(1_700_000_000, 0)
			getNow := func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return now
			}
			advanceWallClock := func(d time.Duration) {
				clockMu.Lock()
				now = now.Add(d)
				clockMu.Unlock()
			}

			drive := newFakeDrive()
			drive.recordFeed = true
			vault := newFakeVault()
			eng := NewEngine(EngineDeps{
				Vault: vault, Drive: drive, Auth: &fakeAuth{token: "refresh-tok"},
				Store: syncstate.NewMemoryStore(), Sink: &fakeSink{}, Now: getNow, WorkerCount: 1,
			})
			t.Cleanup(eng.Close)
			cfg := settings.DefaultSettings()
			cfg.IdleSyncDelaySec = 300
			if err := eng.Start(context.Background(), cfg, "MyVault", true); err != nil {
				t.Fatalf("Start: %v", err)
			}
			synctest.Wait()

			eng.SetVisible(false)
			localEdit(t, eng, vault, "mobile.md", "offline edit", "create")
			// Simulate mobile OS freezing background timers while 6 minutes pass on wall clock.
			advanceWallClock(6 * time.Minute)
			eng.SetVisible(true)
			synctest.Wait()

			if !driveHasFile(drive, "mobile.md", "offline edit") {
				t.Fatal("SetVisible(true) did not flush wall-clock expired dirtyLocal entry")
			}
		})
	})

	t.Run("live UpdateSettings reducing IdleSyncDelaySec in single mode immediately flushes or rearms dirtyLocal", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			cfg := settings.DefaultSettings()
			cfg.CollaborationMode = settings.CollaborationSingle
			cfg.IdleSyncDelaySec = 300
			eng, drive, vault, _ := virtualEngine(t, cfg, nil)

			localEdit(t, eng, vault, "rearm.md", "waiting", "create")
			time.Sleep(15 * time.Second)
			synctest.Wait()
			if driveHasFile(drive, "rearm.md", "waiting") {
				t.Fatal("setup: edit flushed prematurely")
			}

			next := cfg
			next.IdleSyncDelaySec = 10
			if err := eng.UpdateSettings(ctx, next); err != nil {
				t.Fatalf("UpdateSettings: %v", err)
			}
			synctest.Wait()
			if !driveHasFile(drive, "rearm.md", "waiting") {
				t.Fatal("UpdateSettings reducing IdleSyncDelaySec did not flush elapsed dirtyLocal entry")
			}
		})
	})

	t.Run("SetVisible(true) immediately wakes retries waiting on backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			eng, drive, vault, _ := virtualEngine(t, settings.DefaultSettings(), nil)
			drive.mu.Lock()
			df := drive.seedFileLocked(drive.rootID, "wake.md", []byte("recovered"), 1_700_000_000_100, "")
			drive.failDownloadID = df.ID
			drive.changes = []gdrive.ChangeItem{{FileID: df.ID, File: &df}}
			drive.mu.Unlock()

			time.Sleep(minPollSpacing)
			eng.TriggerEventSync(context.Background(), "focus", "")
			synctest.Wait()
			if eng.retryAttemptsForTest("wake.md") != 1 {
				t.Fatalf("setup: expected wake.md in retry set, got attempts=%d", eng.retryAttemptsForTest("wake.md"))
			}
			if _, ok := vault.GetText("wake.md"); ok {
				t.Fatal("setup: download should have failed")
			}

			drive.mu.Lock()
			drive.failDownloadID = ""
			drive.mu.Unlock()

			// Retry backoff is 30s; advance only 2s then foreground the app.
			eng.SetVisible(false)
			time.Sleep(2 * time.Second)
			eng.SetVisible(true)
			synctest.Wait()

			if txt, ok := vault.GetText("wake.md"); !ok || txt != "recovered" {
				t.Fatalf("SetVisible(true) did not wake retry immediately (ok=%v txt=%q)", ok, txt)
			}
		})
	})
}

func TestMultiModeContinuousTypingCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := multiModeSettings(30)
		cfg.LocalEditLatencySec = 30
		// Even if IdleSyncDelaySec is shorter than 5m, multi mode uses its internal 5m cap.
		cfg.IdleSyncDelaySec = 10
		eng, drive, vault, _ := virtualEngine(t, cfg, nil)

		localEdit(t, eng, vault, "typing.md", "v0", "create")
		for i := 1; i <= 14; i++ {
			time.Sleep(20 * time.Second)
			synctest.Wait()
			if i == 14 && driveHasFile(drive, "typing.md", "v14") {
				t.Fatalf("continuous typing flushed prematurely at %ds before 5m cap", (i)*20)
			}
			localEdit(t, eng, vault, "typing.md", "v"+string(rune('a'+i)), "modify")
		}
		// 14*20s = 280s elapsed so far; wait past 300s (multiModeMinMaxWait = 5m).
		time.Sleep(25 * time.Second)
		synctest.Wait()
		if !driveHasFile(drive, "typing.md", "v"+string(rune('a'+14))) {
			t.Fatal("multi mode internal continuous-typing cap did not flush at 5m")
		}
	})
}

func TestLiveSettingsSwitchBetweenSingleAndMulti(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		cfg := settings.DefaultSettings()
		cfg.CollaborationMode = settings.CollaborationSingle
		cfg.IdleSyncDelaySec = 300
		cfg.DriveSyncLatencySec = 30

		var polls atomic.Int32
		eng, drive, vault, _ := virtualEngine(t, cfg, func(d *fakeDrive) {
			d.beforeListChanges = func(string) error {
				polls.Add(1)
				return nil
			}
		})

		localEdit(t, eng, vault, "queued-by-switch.md", "switch me", "create")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if driveHasFile(drive, "queued-by-switch.md", "switch me") {
			t.Fatal("setup: expected edit to remain in dirtyLocal")
		}

		// Switch live to Multi active clients mode: flushes dirtyLocal and starts 30s polls.
		next := cfg
		next.CollaborationMode = settings.CollaborationMulti
		if err := eng.UpdateSettings(ctx, next); err != nil {
			t.Fatalf("UpdateSettings: %v", err)
		}
		synctest.Wait()
		if !driveHasFile(drive, "queued-by-switch.md", "switch me") {
			t.Fatal("mode switch did not flush dirtyLocal")
		}

		before := polls.Load()
		time.Sleep(65 * time.Second)
		synctest.Wait()
		if polls.Load()-before < 2 {
			t.Fatalf("multi mode poll timer did not run after mode switch (delta polls=%d)", polls.Load()-before)
		}
	})
}

func TestCadenceTriggersCoalesce(t *testing.T) {
	polls, _ := cadenceRun(t, settings.DefaultSettings(), 10*time.Second, func(eng *Engine) {
		for range 20 {
			eng.TriggerEventSync(context.Background(), "focus", "")
		}
	})
	if polls < 2 || polls > 3 {
		t.Fatalf("%d polls for a burst of 20 triggers, want 2..3", polls)
	}

	polls, _ = cadenceRun(t, settings.DefaultSettings(), 10*time.Second, func(eng *Engine) {
		eng.SetVisible(false)
		time.Sleep(time.Minute)
		eng.SetVisible(true)
	})
	if polls != 2 {
		t.Fatalf("%d polls, want the startup drain plus one when the window is shown", polls)
	}
}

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
		eng.TriggerEventSync(context.Background(), "focus", "")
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

func TestPeriodicFullScanTimerInSingleMode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		store := syncstate.NewMemoryStore()
		start := time.Now()
		if err := store.PutMeta(ctx, syncstate.MetaKeySession, syncstate.SessionMeta{
			State:             syncstate.SessionStateDone,
			Policy:            syncstate.InitialPolicyMerge,
			LastCompletedAtMs: start.Add(-time.Minute).UnixMilli(),
		}); err != nil {
			t.Fatal(err)
		}
		var scanMu sync.Mutex
		scanAt := []time.Time{}
		drive := newFakeDrive()
		drive.onListChildren = func(id string) {
			if id == drive.rootID {
				scanMu.Lock()
				scanAt = append(scanAt, time.Now())
				scanMu.Unlock()
			}
		}
		eng := NewEngine(EngineDeps{
			Vault: newFakeVault(), Drive: drive, Auth: &fakeAuth{token: "refresh-tok"},
			Store: store, Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
		})
		t.Cleanup(eng.Close)
		cfg := settings.DefaultSettings()
		cfg.CollaborationMode = settings.CollaborationSingle
		cfg.FullScanIntervalMin = 10
		if err := eng.Start(ctx, cfg, "MyVault", true); err != nil {
			t.Fatalf("Start: %v", err)
		}
		synctest.Wait()

		time.Sleep(8 * time.Minute)
		synctest.Wait()
		scanMu.Lock()
		countBefore := len(scanAt)
		scanMu.Unlock()
		if countBefore != 0 {
			t.Fatalf("expected 0 periodic scans at +8m, got %d", countBefore)
		}

		// Should fire at +9m (10m interval - 1m already elapsed before start).
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		scanMu.Lock()
		countAfter := len(scanAt)
		scanMu.Unlock()
		if countAfter != 1 {
			t.Fatalf("expected 1 periodic scan by +10m, got %d", countAfter)
		}
	})
}

// TestHeartbeatPausesWhileHidden verifies that the 1-minute heartbeat skips
// background wakes while hidden and catches up on becoming visible again.
func TestHeartbeatPausesWhileHidden(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		store := syncstate.NewMemoryStore()
		if err := store.PutMeta(ctx, syncstate.MetaKeyDriveAccount, syncstate.DriveAccountMeta{
			PermissionID: "acct-1",
			CheckPending: true,
		}); err != nil {
			t.Fatal(err)
		}
		eng, _, d, _, _ := newTestEngineWithStore(t, store)
		d.mu.Lock()
		d.accountErr = errors.New("offline")
		d.mu.Unlock()
		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(eng.Close)
		synctest.Wait()

		eng.SetVisible(false)
		d.mu.Lock()
		d.accountErr = nil
		d.mu.Unlock()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if !eng.holds().loginPending {
			t.Fatalf("heartbeat ran retryAccountCheck while hidden")
		}

		eng.SetVisible(true)
		synctest.Wait()
		if eng.holds().loginPending || eng.syncBlocked() {
			t.Fatalf("SetVisible(true) did not confirm pending account check (loginPending=%v, blocked=%v)",
				eng.holds().loginPending, eng.syncBlocked())
		}
	})
}
