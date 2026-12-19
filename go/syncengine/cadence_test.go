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

// Presence-driven adaptive poll cadence, quiet/stream publish timers,
// non-visible one-and-done edits, triggers, and periodic Full Scan timer on
// synctest's virtual clock.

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

// seedPeerPresence writes a fresh peer key onto drive.rootID and feeds it to
// eng through the coordinator so tests don't depend on feed delay.
func seedPeerPresence(t *testing.T, eng *Engine, drive *fakeDrive, peerKey string, at time.Time, viewHashes ...string) {
	t.Helper()
	val := encodePresenceValue(at.Unix(), viewHashes)
	ptr := &val
	updated, err := drive.PatchAppProperties(context.Background(), drive.rootID, map[string]*string{peerKey: ptr})
	if err != nil {
		t.Fatalf("seedPeerPresence PatchAppProperties: %v", err)
	}
	eng.observeSyncRootPresence(updated.Version, updated.AppProperties)
	synctest.Wait()
}

func TestCadencePresenceTiersAndInactive(t *testing.T) {
	cases := []struct {
		name        string
		act         func(t *testing.T, eng *Engine, drive *fakeDrive, vault *fakeVault)
		window      time.Duration
		atLeast     int
		atMost      int
		wantOffline bool
	}{
		{
			name:    "Alone clean polls every 60s",
			window:  31 * time.Minute,
			atLeast: 31, atMost: 33,
		},
		{
			name: "Alone dirty polls every 30s",
			act: func(t *testing.T, eng *Engine, _ *fakeDrive, vault *fakeVault) {
				eng.SetOpenPaths([]string{"open.md"}, "open.md")
				localEdit(t, eng, vault, "open.md", "draft", "create")
			},
			// 0s startup drain, 5s triggered by SetOpenPaths, 35s periodic dirty poll (30s spacing).
			window:  45 * time.Second,
			atLeast: 3, atMost: 3,
		},
		{
			name: "Peer polls every 30s",
			act: func(t *testing.T, eng *Engine, drive *fakeDrive, _ *fakeVault) {
				seedPeerPresence(t, eng, drive, "vsp_peer1111", time.Now())
			},
			window:  125 * time.Second,
			atLeast: 4, atMost: 5,
		},
		{
			name: "Overlap polls every 10s",
			act: func(t *testing.T, eng *Engine, drive *fakeDrive, vault *fakeVault) {
				df := drive.SeedFile(drive.rootID, "shared.md", "v1", time.Now().UnixMilli(), "")
				if err := eng.cache.PutFile(context.Background(), syncstate.FileRecord{
					Path:       "shared.md",
					LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
				}); err != nil {
					t.Fatal(err)
				}
				eng.SetOpenPaths([]string{"shared.md"}, "shared.md")
				seedPeerPresence(t, eng, drive, "vsp_peer2222", time.Now(), syncstate.ViewHash(df.ID))
			},
			// 0s startup drain, 5s triggered by SetOpenPaths, then 15s/25s/35s/45s (10s spacing).
			window:  45 * time.Second,
			atLeast: 5, atMost: 6,
		},
		{
			name: "Inactive via SetVisible(false) suppresses timer polls",
			act: func(_ *testing.T, eng *Engine, _ *fakeDrive, _ *fakeVault) {
				eng.SetVisible(false)
			},
			// Only the startup drain at 0s; zero timer polls over 31m.
			window:  31 * time.Minute,
			atLeast: 1, atMost: 1,
		},
		{
			name: "Inactive via SetUserActive(false) suppresses timer polls",
			act: func(_ *testing.T, eng *Engine, _ *fakeDrive, _ *fakeVault) {
				eng.SetUserActive(false)
			},
			// Only the startup drain at 0s; zero timer polls over 31m.
			window:  31 * time.Minute,
			atLeast: 1, atMost: 1,
		},
		{
			name: "Alone recovers after going offline",
			act: func(_ *testing.T, eng *Engine, _ *fakeDrive, _ *fakeVault) {
				eng.setOffline(true)
			},
			window:      5 * time.Minute,
			atLeast:     4,
			atMost:      6,
			wantOffline: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			times, offline := cadenceRecord(t, settings.DefaultSettings(), tc.window, tc.act)
			if len(times) < tc.atLeast || len(times) > tc.atMost {
				t.Fatalf("%d polls in %v (%v), want %d..%d", len(times), tc.window, times, tc.atLeast, tc.atMost)
			}
			if offline != tc.wantOffline {
				t.Fatalf("offline=%v at the end, want %v", offline, tc.wantOffline)
			}
		})
	}
}

func TestCadencePublishTimersByTierAndVisibility(t *testing.T) {
	t.Run("non-visible edit flushes at T_one_and_done (2s) together with dirty visible edits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			eng, drive, vault, _ := virtualEngine(t, settings.DefaultSettings(), nil)
			eng.SetOpenPaths([]string{"vis.md"}, "vis.md")
			localEdit(t, eng, vault, "vis.md", "visible", "create")
			time.Sleep(10 * time.Second)
			synctest.Wait()
			if driveHasFile(drive, "vis.md", "visible") {
				t.Fatal("visible edit flushed prematurely in Alone mode")
			}

			localEdit(t, eng, vault, "bg.md", "background", "create")
			time.Sleep(1500 * time.Millisecond)
			synctest.Wait()
			if driveHasFile(drive, "bg.md", "background") {
				t.Fatal("non-visible edit flushed before 2s")
			}

			time.Sleep(time.Second)
			synctest.Wait()
			if !driveHasFile(drive, "bg.md", "background") || !driveHasFile(drive, "vis.md", "visible") {
				t.Fatal("expected non-visible edit and dirty batch to flush at 2s")
			}
		})
	})

	quietCases := []struct {
		name       string
		setupPeer  func(t *testing.T, eng *Engine, drive *fakeDrive, fileID string)
		quiet      time.Duration
		streamCap  time.Duration
		editPeriod time.Duration
	}{
		{
			name:       "Alone quiet=60s stream=300s",
			setupPeer:  func(*testing.T, *Engine, *fakeDrive, string) {},
			quiet:      60 * time.Second,
			streamCap:  300 * time.Second,
			editPeriod: 40 * time.Second,
		},
		{
			name: "Peer quiet=15s stream=30s",
			setupPeer: func(t *testing.T, eng *Engine, drive *fakeDrive, _ string) {
				seedPeerPresence(t, eng, drive, "vsp_peer3333", time.Now())
			},
			quiet:      15 * time.Second,
			streamCap:  30 * time.Second,
			editPeriod: 10 * time.Second,
		},
		{
			name: "Overlap quiet=10s stream=15s",
			setupPeer: func(t *testing.T, eng *Engine, drive *fakeDrive, fileID string) {
				seedPeerPresence(t, eng, drive, "vsp_peer4444", time.Now(), syncstate.ViewHash(fileID))
			},
			quiet:      10 * time.Second,
			streamCap:  15 * time.Second,
			editPeriod: 6 * time.Second,
		},
	}

	for _, tc := range quietCases {
		t.Run(tc.name+" quiet pause", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				eng, drive, vault, _ := virtualEngine(t, settings.DefaultSettings(), nil)
				df := drive.SeedFile(drive.rootID, "note.md", "v0", time.Now().UnixMilli(), "")
				if err := eng.cache.PutFile(context.Background(), syncstate.FileRecord{
					Path:       "note.md",
					LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
				}); err != nil {
					t.Fatal(err)
				}
				eng.SetOpenPaths([]string{"note.md"}, "note.md")
				tc.setupPeer(t, eng, drive, df.ID)

				localEdit(t, eng, vault, "note.md", "quiet-edit", "modify")
				time.Sleep(tc.quiet - time.Second)
				synctest.Wait()
				if driveHasFile(drive, "note.md", "quiet-edit") {
					t.Fatalf("flushed before quiet pause %v", tc.quiet)
				}

				time.Sleep(2 * time.Second)
				synctest.Wait()
				if !driveHasFile(drive, "note.md", "quiet-edit") {
					t.Fatalf("did not flush after quiet pause %v", tc.quiet)
				}
			})
		})

		t.Run(tc.name+" stream cap", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				eng, drive, vault, _ := virtualEngine(t, settings.DefaultSettings(), nil)
				df := drive.SeedFile(drive.rootID, "stream.md", "v0", time.Now().UnixMilli(), "")
				if err := eng.cache.PutFile(context.Background(), syncstate.FileRecord{
					Path:       "stream.md",
					LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
				}); err != nil {
					t.Fatal(err)
				}
				eng.SetOpenPaths([]string{"stream.md"}, "stream.md")
				tc.setupPeer(t, eng, drive, df.ID)

				start := time.Now()
				localEdit(t, eng, vault, "stream.md", "s0", "modify")
				step := 0
				for time.Since(start)+tc.editPeriod < tc.streamCap {
					step++
					time.Sleep(tc.editPeriod)
					synctest.Wait()
					val := fmt.Sprintf("s%d", step)
					if driveHasFile(drive, "stream.md", fmt.Sprintf("s%d", step-1)) {
						t.Fatalf("flushed prematurely at %v before stream cap %v", time.Since(start), tc.streamCap)
					}
					localEdit(t, eng, vault, "stream.md", val, "modify")
				}
				lastVal := fmt.Sprintf("s%d", step)
				remain := tc.streamCap - time.Since(start) + time.Second
				time.Sleep(remain)
				synctest.Wait()
				if !driveHasFile(drive, "stream.md", lastVal) {
					t.Fatalf("did not flush at stream cap %v", tc.streamCap)
				}
			})
		})
	}
}

func TestMobileWakeFlushesExpiredDirtyAndWakesRetries(t *testing.T) {
	t.Run("SetVisible(true) flushes visible dirtyLocal when wall-clock age exceeds T_quiet", func(t *testing.T) {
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
			if err := eng.Start(context.Background(), settings.DefaultSettings(), "MyVault", true); err != nil {
				t.Fatalf("Start: %v", err)
			}
			synctest.Wait()

			eng.SetOpenPaths([]string{"mobile.md"}, "mobile.md")
			eng.SetVisible(false)
			localEdit(t, eng, vault, "mobile.md", "offline edit", "create")
			advanceWallClock(2 * time.Minute)
			eng.SetVisible(true)
			synctest.Wait()

			if !driveHasFile(drive, "mobile.md", "offline edit") {
				t.Fatal("SetVisible(true) did not flush wall-clock expired dirtyLocal entry")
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

func TestPeriodicFullScanTimer(t *testing.T) {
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
