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
	eng, vault, sink := virtualEngineOnDrive(t, drive, cfg)
	return eng, drive, vault, sink
}

func virtualEngineOnDrive(t *testing.T, drive *fakeDrive, cfg settings.PluginSettings) (*Engine, *fakeVault, *fakeSink) {
	t.Helper()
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
	eng.SetVisible(true)
	synctest.Wait()
	return eng, vault, sink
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
			eng.SetVisible(true)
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
		eng.SetVisible(true)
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
		eng.SetVisible(true)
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
		eng.SetVisible(true)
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

func TestCadenceDynamicEscalationAndDeescalation(t *testing.T) {
	t.Run("mid-edit quiet escalation from Alone to Overlap", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			eng, drive, vault, _ := virtualEngine(t, settings.DefaultSettings(), nil)
			df := drive.SeedFile(drive.rootID, "note.md", "v0", time.Now().UnixMilli(), "")
			if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
				Path:       "note.md",
				LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
			}); err != nil {
				t.Fatal(err)
			}
			eng.SetOpenPaths([]string{"note.md"}, "note.md")
			localEdit(t, eng, vault, "note.md", "v1-edit", "modify")

			// At +20s in Alone mode (quiet=60s), note.md must still be buffered.
			time.Sleep(20 * time.Second)
			synctest.Wait()
			if driveHasFile(drive, "note.md", "v1-edit") {
				t.Fatal("note.md uploaded before quiet pause while Alone")
			}

			// Peer opens note.md -> Overlap quiet=10s already elapsed (20s > 10s), flushes immediately.
			seedPeerPresence(t, eng, drive, "vsp_ovpeer", time.Now(), syncstate.ViewHash(df.ID))
			if !driveHasFile(drive, "note.md", "v1-edit") {
				t.Fatal("note.md did not flush immediately on Alone -> Overlap escalation")
			}
		})
	})

	t.Run("mid-stream escalation from Alone to Peer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			eng, drive, vault, _ := virtualEngine(t, settings.DefaultSettings(), nil)
			df := drive.SeedFile(drive.rootID, "stream.md", "v0", time.Now().UnixMilli(), "")
			if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
				Path:       "stream.md",
				LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
			}); err != nil {
				t.Fatal(err)
			}
			eng.SetOpenPaths([]string{"stream.md"}, "stream.md")

			// Continuous typing every 12s up to +36s while Alone (stream=300s).
			localEdit(t, eng, vault, "stream.md", "s0", "modify")
			for i := 1; i <= 3; i++ {
				time.Sleep(12 * time.Second)
				synctest.Wait()
				if driveHasFile(drive, "stream.md", fmt.Sprintf("s%d", i-1)) {
					t.Fatalf("stream.md flushed prematurely at +%ds while Alone", i*12)
				}
				localEdit(t, eng, vault, "stream.md", fmt.Sprintf("s%d", i), "modify")
			}

			// Peer joins -> Peer stream cap=30s already exceeded (36s > 30s), flushes immediately.
			seedPeerPresence(t, eng, drive, "vsp_stpeer", time.Now())
			if !driveHasFile(drive, "stream.md", "s3") {
				t.Fatal("stream.md did not flush immediately on Alone -> Peer stream escalation")
			}
		})
	})

	t.Run("mid-interval poll acceleration and explicit peer-clear deceleration", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			var mu sync.Mutex
			var polls []time.Duration
			start := time.Now()
			eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), func(d *fakeDrive) {
				d.beforeListChanges = func(string) error {
					mu.Lock()
					polls = append(polls, time.Since(start))
					mu.Unlock()
					return nil
				}
			})
			start = time.Now()
			mu.Lock()
			polls = nil
			mu.Unlock()

			df := drive.SeedFile(drive.rootID, "shared.md", "v0", time.Now().UnixMilli(), "")
			if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
				Path:       "shared.md",
				LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
			}); err != nil {
				t.Fatal(err)
			}
			// SetOpenPaths triggers a poll at +5s, then next Alone poll would be +65s.
			eng.SetOpenPaths([]string{"shared.md"}, "shared.md")
			time.Sleep(15 * time.Second)
			synctest.Wait()

			mu.Lock()
			beforeOverlap := len(polls)
			mu.Unlock()
			if beforeOverlap != 1 {
				t.Fatalf("expected 1 triggered poll at +5s before overlap, got %d (%v)", beforeOverlap, polls)
			}

			// At +15s, peer overlaps shared.md (10s poll already due since +5s) -> immediate poll + another by +26s.
			seedPeerPresence(t, eng, drive, "vsp_accpeer", time.Now(), syncstate.ViewHash(df.ID))
			mu.Lock()
			atOverlap := len(polls)
			mu.Unlock()
			if atOverlap <= beforeOverlap {
				t.Fatalf("expected immediate poll on Alone -> Overlap acceleration, got %v", polls)
			}
			time.Sleep(11 * time.Second)
			synctest.Wait()
			mu.Lock()
			afterSecondOverlapPoll := len(polls)
			mu.Unlock()
			if afterSecondOverlapPoll <= atOverlap {
				t.Fatalf("expected recurring 10s overlap poll, got %v", polls)
			}

			// Peer explicitly clears its presence key on Drive; next overlap poll observes it and drops to Alone.
			if _, err := drive.PatchAppProperties(ctx, drive.rootID, map[string]*string{"vsp_accpeer": nil}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(12 * time.Second)
			synctest.Wait()
			if snap := eng.GetStatusSnapshot().Presence; snap.PeerMode != settings.PeerModeAlone || snap.PollIntervalSec != 60 {
				t.Fatalf("expected immediate drop to Alone (60s) on peer clear, got %+v", snap)
			}

			mu.Lock()
			afterDropCount := len(polls)
			lastPoll := polls[len(polls)-1]
			mu.Unlock()
			// Wait until 55s after the last poll -> 0 additional polls (relaxed back to 60s).
			waitQuiet := lastPoll + 55*time.Second - time.Since(start)
			if waitQuiet > 0 {
				time.Sleep(waitQuiet)
				synctest.Wait()
			}
			mu.Lock()
			duringRelax := len(polls)
			mu.Unlock()
			if duringRelax != afterDropCount {
				t.Fatalf("expected 0 polls within 55s after relaxing to Alone, got %v", polls[afterDropCount:])
			}
			// By +65s after lastPoll, the 60s Alone poll must fire.
			time.Sleep(10 * time.Second)
			synctest.Wait()
			mu.Lock()
			afterRelaxPoll := len(polls)
			mu.Unlock()
			if afterRelaxPoll <= afterDropCount {
				t.Fatalf("expected Alone 60s poll to fire by +65s, got %v", polls)
			}
		})
	})
}

func TestTwoLiveEnginesPresenceAndAdaptiveSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		drive := newFakeDrive()
		drive.recordFeed = true
		cfg := settings.DefaultSettings()

		engA, vaultA, _ := virtualEngineOnDrive(t, drive, cfg)
		engB, vaultB, _ := virtualEngineOnDrive(t, drive, cfg)

		// A creates shared.md and flushes it; advance 65s so B discovers both A's presence and shared.md via changes.list.
		localEdit(t, engA, vaultA, "shared.md", "v0", "create")
		engA.FlushLocalChanges()
		time.Sleep(65 * time.Second)
		synctest.Wait()

		if got, ok := vaultB.GetText("shared.md"); !ok || got != "v0" {
			t.Fatalf("B did not receive shared.md v0 (ok=%v, %q)", ok, got)
		}
		for label, eng := range map[string]*Engine{"A": engA, "B": engB} {
			snap := eng.GetStatusSnapshot().Presence
			if snap.PeerMode != settings.PeerModePeer || snap.PollIntervalSec != 30 || snap.QuietDelaySec != 15 || snap.StreamCapSec != 30 {
				t.Fatalf("%s expected Peer (30/15/30), got %+v", label, snap)
			}
		}

		// Both open shared.md -> after view debounce + peer poll, both enter Overlap and decode each other's view.
		engA.SetOpenPaths([]string{"shared.md"}, "shared.md")
		engB.SetOpenPaths([]string{"shared.md"}, "shared.md")
		time.Sleep(tViewDebounce + pollPeer + 2*time.Second)
		synctest.Wait()

		keyA := presenceKey(engA.cache.ClientID().ID)
		keyB := presenceKey(engB.cache.ClientID().ID)
		for _, pair := range []struct {
			label   string
			eng     *Engine
			peerKey string
		}{
			{"A", engA, keyB},
			{"B", engB, keyA},
		} {
			snap := pair.eng.GetStatusSnapshot().Presence
			if snap.PeerMode != settings.PeerModeOverlap || snap.PollIntervalSec != 10 || snap.QuietDelaySec != 10 || snap.StreamCapSec != 15 {
				t.Fatalf("%s expected Overlap (10/10/15), got %+v", pair.label, snap)
			}
			found := false
			for _, ent := range snap.Entries {
				if ent.ClientKey == pair.peerKey {
					found = true
					if len(ent.Views) != 1 || ent.Views[0] != "shared.md" {
						t.Fatalf("%s decoded peer %s views = %v, want [shared.md]", pair.label, pair.peerKey, ent.Views)
					}
				}
			}
			if !found {
				t.Fatalf("%s missing peer %s in %+v", pair.label, pair.peerKey, snap.Entries)
			}
		}

		// Continuous typing on A every 6s (never pausing 10s, NO manual flush).
		// Overlap stream cap (15s) + overlap poll (<=10s) delivers v2/v3 to B within 30s.
		localEdit(t, engA, vaultA, "shared.md", "v1", "modify")
		time.Sleep(6 * time.Second)
		localEdit(t, engA, vaultA, "shared.md", "v2", "modify")
		time.Sleep(6 * time.Second)
		localEdit(t, engA, vaultA, "shared.md", "v3", "modify")
		time.Sleep(18 * time.Second)
		synctest.Wait()

		if got, ok := vaultB.GetText("shared.md"); !ok || (got != "v2" && got != "v3") {
			t.Fatalf("B did not receive streamed Overlap edit within 30s (ok=%v, %q)", ok, got)
		}

		// Hide A -> clears vsp_A on Drive; within one overlap poll (+margin), B drops to Alone (60s).
		engA.SetVisible(false)
		synctest.Wait()
		meta, _, _ := drive.GetFileMeta(ctx, drive.rootID)
		if _, present := meta.AppProperties[keyA]; present {
			t.Fatalf("A presence key %s still present after SetVisible(false)", keyA)
		}
		time.Sleep(pollOverlap + 2*time.Second)
		synctest.Wait()
		if snapB := engB.GetStatusSnapshot().Presence; snapB.PeerMode != settings.PeerModeAlone || snapB.PollIntervalSec != 60 {
			t.Fatalf("B did not drop to Alone (60s) after A went hidden, got %+v", snapB)
		}
	})
}

func TestPollIntervalBoundsClampAndLiveUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		drive := newFakeDrive()
		drive.recordFeed = true

		cfg := settings.DefaultSettings()
		cfg.MinPollIntervalSec = 2
		cfg.MaxPollIntervalSec = 5

		engA, _, _ := virtualEngineOnDrive(t, drive, cfg)

		// Alone clean normally polls at 60s; MaxPollIntervalSec=5 clamps poll to 5s
		// while leaving quiet (60s) and stream (300s) untouched.
		snap := engA.GetStatusSnapshot().Presence
		if snap.PeerMode != settings.PeerModeAlone || snap.PollIntervalSec != 5 || snap.QuietDelaySec != 60 || snap.StreamCapSec != 300 {
			t.Fatalf("expected Alone clamped max (5/60/300), got %+v", snap)
		}

		// Live update raises MinPollIntervalSec above Alone/Overlap timings.
		cfg.MinPollIntervalSec = 20
		cfg.MaxPollIntervalSec = 90
		if err := engA.UpdateSettings(ctx, cfg); err != nil {
			t.Fatalf("UpdateSettings(min=20, max=90): %v", err)
		}
		synctest.Wait()
		if snap = engA.GetStatusSnapshot().Presence; snap.PollIntervalSec != 60 {
			t.Fatalf("expected Alone poll restored to 60s, got %+v", snap)
		}

		// Bring a peer onto the same open file -> Overlap (normally 10/10/15).
		peerCfg := settings.DefaultSettings()
		engB, vaultB, _ := virtualEngineOnDrive(t, drive, peerCfg)
		localEdit(t, engB, vaultB, "shared.md", "hello", "create")
		engB.FlushLocalChanges()
		engA.SetOpenPaths([]string{"shared.md"}, "shared.md")
		engB.SetOpenPaths([]string{"shared.md"}, "shared.md")
		time.Sleep(tViewDebounce + pollAloneClean + 5*time.Second)
		synctest.Wait()

		// MinPollIntervalSec=20 raises Overlap poll from 10s to 20s; quiet/stream stay 10s/15s.
		snap = engA.GetStatusSnapshot().Presence
		if snap.PeerMode != settings.PeerModeOverlap || snap.PollIntervalSec != 20 || snap.QuietDelaySec != 10 || snap.StreamCapSec != 15 {
			t.Fatalf("expected Overlap clamped min (20/10/15), got %+v", snap)
		}

		// Live-lower MaxPollIntervalSec below Overlap (10s) -> poll drops immediately to 4s.
		cfg.MinPollIntervalSec = 2
		cfg.MaxPollIntervalSec = 4
		if err := engA.UpdateSettings(ctx, cfg); err != nil {
			t.Fatalf("UpdateSettings(min=2, max=4): %v", err)
		}
		synctest.Wait()
		if snap = engA.GetStatusSnapshot().Presence; snap.PeerMode != settings.PeerModeOverlap || snap.PollIntervalSec != 4 || snap.QuietDelaySec != 10 || snap.StreamCapSec != 15 {
			t.Fatalf("expected Overlap live-clamped max (4/10/15), got %+v", snap)
		}
	})
}
