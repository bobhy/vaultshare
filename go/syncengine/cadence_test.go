package syncengine

import (
	"context"
	"errors"
	"fmt"
	"sync"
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
	times, offline := cadenceRecord(t, cfg, d, func(_ *testing.T, eng *Engine, _ *fakeDrive, _ *fakeVault) {
		if act != nil {
			act(eng)
		}
	})
	return int32(len(times)), offline
}

// cadenceRecord is cadenceRun with access to the fakes, returning when
// each changes.list call was made, counted from just after the startup drain
// (the startup drain itself is at a negative or zero offset).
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

// virtualEngine starts an engine with its loops on fakes, inside a synctest
// bubble (virtual clock), and waits for its startup job and first drain. The
// fake Drive records a real change feed, so other clients' writes show up;
// prep can adjust it before the engine starts.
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
		Now:         time.Now, // the bubble's virtual clock
		WorkerCount: 1,
	})
	t.Cleanup(eng.Close) // also on failure, or the bubble never empties
	if err := eng.Start(context.Background(), cfg, "MyVault", true); err != nil {
		t.Fatalf("Start: %v", err)
	}
	synctest.Wait() // the startup job and its first drain
	return eng, drive, vault, sink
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

// gapsAfter returns the gaps between consecutive polls made after from.
func gapsAfter(times []time.Duration, from time.Duration) []time.Duration {
	var gaps []time.Duration
	var prev time.Duration = -1
	for _, at := range times {
		if at < from {
			continue
		}
		if prev >= 0 {
			gaps = append(gaps, (at - prev).Round(time.Second))
		}
		prev = at
	}
	return gaps
}

// seedAndPull creates a file on Drive as another client would (stamped, and in
// the change feed) and polls once, so it is synced and the poll finds work.
func seedAndPull(t *testing.T, eng *Engine, drive *fakeDrive, name string) {
	t.Helper()
	if _, err := drive.CreateFile(context.Background(), drive.rootID, name, gdrive.ContentMimeType(name),
		time.Now().UnixMilli(), []byte("v0"), syncstate.Stamp{Client: "peer-client"}); err != nil {
		t.Fatalf("peer create: %v", err)
	}
	eng.RequestPoll("focus")
	synctest.Wait()
}

// TestAdaptivePoll (rewrite plan P8.5) covers adaptive poll cadence backoff,
// staying fast on peer edits, and ignoring this client's own uploads.
func TestAdaptivePoll(t *testing.T) {
	t.Run("backs off from fast poll to idle", func(t *testing.T) {
		times, _ := cadenceRecord(t, cadenceSettings(30_000, 600_000), 25*time.Minute,
			func(t *testing.T, eng *Engine, drive *fakeDrive, _ *fakeVault) {
				seedAndPull(t, eng, drive, "peer.md")
			})
		// From the triggered poll that found the file (minPollSpacing after the
		// request): 5 s, then doubling, then the idle cadence.
		want := []time.Duration{5, 10, 20, 40, 80, 160, 320, 600}
		got := gapsAfter(times, minPollSpacing)
		if len(got) < len(want) {
			t.Fatalf("gaps %v, want at least %v s", got, want)
		}
		for i, w := range want {
			if got[i] != w*time.Second {
				t.Fatalf("gaps %v, want %v s first", got, want)
			}
		}
	})

	t.Run("stays fast while a peer writes", func(t *testing.T) {
		times, _ := cadenceRecord(t, cadenceSettings(30_000, 600_000), 3*time.Minute,
			func(t *testing.T, eng *Engine, drive *fakeDrive, _ *fakeVault) {
				seedAndPull(t, eng, drive, "peer.md")
				go func() {
					for i := range 10 {
						time.Sleep(12 * time.Second)
						drive.ExternalEdit(t, "peer.md", fmt.Sprintf("v%d", i+1))
					}
				}()
			})
		during := 0
		for _, at := range times {
			if at > 0 && at <= 2*time.Minute {
				during++
			}
		}
		if during < 12 {
			t.Fatalf("%d polls in the 2 minutes of peer edits (times %v), want at least 12", during, times)
		}
	})

	t.Run("ignores own uploads", func(t *testing.T) {
		cfg := cadenceSettings(30_000, 600_000)
		cfg.LocalDebounceMs = 10_000
		times, _ := cadenceRecord(t, cfg, 4*time.Minute,
			func(t *testing.T, eng *Engine, _ *fakeDrive, vault *fakeVault) {
				go func() {
					// Offset from t=0 and use 13s spacing so debounced uploads (t+10s)
					// never land on the exact same virtual tick as the 30s poll timer.
					time.Sleep(2 * time.Second)
					for i := range 10 {
						content := fmt.Sprintf("local %d", i)
						kind := "modify"
						if i == 0 {
							kind = "create"
						}
						localEdit(t, eng, vault, "mine.md", content, kind)
						time.Sleep(13 * time.Second)
					}
				}()
			})
		for _, g := range gapsAfter(times, 0) {
			if g > 0 && g <= 2*fastPollInterval {
				t.Fatalf("poll gaps %v: a fast-cadence gap after own uploads", gapsAfter(times, 0))
			}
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

		// Hide the window, heal the network, and advance past several heartbeat periods:
		// no account check should run while hidden.
		eng.SetVisible(false)
		d.mu.Lock()
		d.accountErr = nil
		d.mu.Unlock()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if !eng.holds().loginPending {
			t.Fatalf("heartbeat ran retryAccountCheck while hidden")
		}

		// Returning visible triggers an immediate check and restarts the heartbeat.
		eng.SetVisible(true)
		synctest.Wait()
		if eng.holds().loginPending || eng.syncBlocked() {
			t.Fatalf("SetVisible(true) did not confirm pending account check (loginPending=%v, blocked=%v)",
				eng.holds().loginPending, eng.syncBlocked())
		}
	})
}
