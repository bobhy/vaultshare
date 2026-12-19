package syncengine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

func TestPresenceCodec(t *testing.T) {
	t.Run("presenceKey strips hyphens and caps at 8 chars", func(t *testing.T) {
		if got := presenceKey("12345678-90ab-cdef-1234-567890abcdef"); got != "vsp_12345678" {
			t.Fatalf("got %q, want %q", got, "vsp_12345678")
		}
		if got := presenceKey("ab-cd"); got != "vsp_abcd" {
			t.Fatalf("got %q, want %q", got, "vsp_abcd")
		}
		if got := presenceKey("---"); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("encodePresenceValue deduplicates, skips invalid lengths, and caps at 16", func(t *testing.T) {
		hashes := make([]string, 0, 20)
		hashes = append(hashes, "bad", "aaaaaa", "aaaaaa")
		for i := range 18 {
			hashes = append(hashes, fmt.Sprintf("h%05d", i))
		}
		got := encodePresenceValue(1700000000, hashes)
		ts, parsed, ok := parsePresenceValue(got)
		if !ok {
			t.Fatalf("parsePresenceValue(%q) failed", got)
		}
		if ts != 1700000000 {
			t.Fatalf("ts = %d, want 1700000000", ts)
		}
		if len(parsed) != presenceMaxViews {
			t.Fatalf("len(parsed) = %d, want %d", len(parsed), presenceMaxViews)
		}
		if parsed[0] != "aaaaaa" || parsed[1] != "h00000" || parsed[15] != "h00014" {
			t.Fatalf("unexpected parsed hashes: %v", parsed)
		}
	})

	t.Run("parsePresenceValue rejects malformed values", func(t *testing.T) {
		for _, raw := range []string{"", "1700000000", ":aaaaaa", "0:aaaaaa", "-5:aaaaaa", "abc:aaaaaa", "1700000000:abcde"} {
			if _, _, ok := parsePresenceValue(raw); ok {
				t.Errorf("parsePresenceValue(%q) unexpectedly succeeded", raw)
			}
		}
	})
}

func TestPresenceLifecycleDebounceRenewAndSuppress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var patches atomic.Int32
		eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), func(d *fakeDrive) {
			d.beforePatchAppProps = func(string, map[string]*string) error {
				patches.Add(1)
				return nil
			}
		})
		myKey := presenceKey(eng.cache.ClientID().ID)
		if patches.Load() != 1 {
			t.Fatalf("startup should emit exactly 1 presence PATCH, got %d", patches.Load())
		}

		// Seed two synced notes so SetOpenPaths produces real ViewHashes.
		dfA := drive.SeedFile(drive.rootID, "a.md", "a", time.Now().UnixMilli(), "")
		dfB := drive.SeedFile(drive.rootID, "b.md", "b", time.Now().UnixMilli(), "")
		for _, item := range []struct {
			path string
			df   gdrive.DriveFile
		}{{"a.md", dfA}, {"b.md", dfB}} {
			if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
				Path:       item.path,
				LastSynced: &syncstate.SyncedBaseline{DriveFileID: item.df.ID, LastSyncedRevisionID: item.df.HeadRevisionID},
			}); err != nil {
				t.Fatal(err)
			}
		}

		// Repeating identical empty view state does not trigger a no-op PATCH.
		eng.SetOpenPaths(nil, "")
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if patches.Load() != 1 {
			t.Fatalf("redundant empty SetOpenPaths triggered PATCH (count=%d)", patches.Load())
		}

		// Rapid tab flips before T_view_debounce coalesce into one PATCH.
		eng.SetOpenPaths([]string{"a.md"}, "a.md")
		time.Sleep(4 * time.Second)
		eng.SetOpenPaths([]string{"b.md"}, "b.md")
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if patches.Load() != 1 {
			t.Fatalf("view switch PATCH fired before T_view_debounce (count=%d)", patches.Load())
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if patches.Load() != 2 {
			t.Fatalf("coalesced view switch should produce 1 PATCH (count=%d)", patches.Load())
		}

		// Flipping away and back before T_view_debounce suppresses the write.
		eng.SetOpenPaths([]string{"a.md"}, "a.md")
		time.Sleep(3 * time.Second)
		eng.SetOpenPaths([]string{"b.md"}, "b.md")
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if patches.Load() != 2 {
			t.Fatalf("flip-back within debounce should suppress PATCH (count=%d)", patches.Load())
		}

		// Advance past T_renew (2m) since the last PATCH: lease renews once.
		time.Sleep(tRenew)
		synctest.Wait()
		if patches.Load() != 3 {
			t.Fatalf("expected renewal PATCH after T_renew (count=%d)", patches.Load())
		}

		// Verify encoded self entry contains b.md's hash.
		meta, ok, _ := drive.GetFileMeta(ctx, drive.rootID)
		if !ok {
			t.Fatal("root missing")
		}
		if raw := meta.AppProperties[myKey]; !strings.HasSuffix(raw, ":"+syncstate.ViewHash(dfB.ID)) {
			t.Fatalf("root[%s] = %q, want suffix :%s", myKey, raw, syncstate.ViewHash(dfB.ID))
		}

		// Going idle clears own key and FlushPending waits for the clear.
		eng.SetUserActive(false)
		flushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		eng.FlushPending(flushCtx, false)
		meta, _, _ = drive.GetFileMeta(ctx, drive.rootID)
		if _, present := meta.AppProperties[myKey]; present {
			t.Fatalf("own presence key %s was not cleared on SetUserActive(false)", myKey)
		}

		// Calling SetVisible(false) while already idle emits no redundant clear PATCH.
		afterIdlePatches := patches.Load()
		eng.SetVisible(false)
		synctest.Wait()
		if patches.Load() != afterIdlePatches {
			t.Fatalf("redundant clear emitted on SetVisible(false) while already idle (%d -> %d)", afterIdlePatches, patches.Load())
		}

		// Returning active writes presence immediately.
		eng.SetVisible(true)
		synctest.Wait()
		if patches.Load() != afterIdlePatches+1 {
			t.Fatalf("expected immediate presence PATCH on wake (%d -> %d)", afterIdlePatches, patches.Load())
		}
	})
}

func TestPresenceLeaseExpiryAndOpportunisticPruning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), nil)

		now := time.Now()
		// Add a peer that is 4m old (fresh now, expires in ~1m).
		seedPeerPresence(t, eng, drive, "vsp_expiring", now.Add(-4*time.Minute))
		if snap := eng.GetStatusSnapshot().Presence; snap.PeerMode != settings.PeerModePeer {
			t.Fatalf("PeerMode = %q, want %q", snap.PeerMode, settings.PeerModePeer)
		}

		// Wait past T_lease (5m) for that peer -> auto-downgrades to Alone.
		time.Sleep(65 * time.Second)
		synctest.Wait()
		if snap := eng.GetStatusSnapshot().Presence; snap.PeerMode != settings.PeerModeAlone {
			t.Fatalf("PeerMode after lease expiry = %q, want %q", snap.PeerMode, settings.PeerModeAlone)
		}

		// Seed one peer > T_prune (10m) and fill to >= 25 keys with > T_lease peers.
		staleVal := encodePresenceValue(time.Now().Add(-12*time.Minute).Unix(), nil)
		batch := map[string]*string{"vsp_staleold": &staleVal}
		for i := range 25 {
			age := time.Duration(6+i%3) * time.Minute // 6..8m (>5m, <10m)
			if i == 0 {
				age = 9 * time.Minute // oldest in the 5..10m band
			}
			v := encodePresenceValue(time.Now().Add(-age).Unix(), nil)
			batch[fmt.Sprintf("vsp_cap%05d", i)] = &v
		}
		updated, err := drive.PatchAppProperties(ctx, drive.rootID, batch)
		if err != nil {
			t.Fatalf("seed batch: %v", err)
		}
		eng.observeSyncRootPresence(updated.Version, updated.AppProperties)

		// Trigger a forced renewal via T_renew so atomic prune+insert runs.
		time.Sleep(tRenew + time.Second)
		synctest.Wait()

		meta, _, _ := drive.GetFileMeta(ctx, drive.rootID)
		if _, exists := meta.AppProperties["vsp_staleold"]; exists {
			t.Fatal("peer older than T_prune (10m) was not pruned")
		}
		if _, exists := meta.AppProperties["vsp_cap00000"]; exists {
			t.Fatal("oldest >T_lease peer was not pruned when key count >= 25")
		}
		if len(meta.AppProperties) >= presencePruneKeyCap {
			t.Fatalf("key count after prune = %d, want < %d", len(meta.AppProperties), presencePruneKeyCap)
		}
	})
}

func TestPresenceServerClockOffsetAndSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), nil)

		// Simulate local clock lagging 4 minutes behind server clock.
		drive.mu.Lock()
		drive.clockOffset = 4 * time.Minute
		drive.mu.Unlock()

		// A peer stamped at "server now - 2m" looks 2m old (fresh) under server clock,
		// whereas naive local clock would see it as 2m in the future.
		serverNow := time.Now().Add(4 * time.Minute)
		unknownHash := "zzzzzz"
		seedPeerPresence(t, eng, drive, "vsp_skewpeer", serverNow.Add(-2*time.Minute), unknownHash)

		df := drive.SeedFile(drive.rootID, "decoded.md", "body", serverNow.UnixMilli(), "")
		if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
			Path:       "decoded.md",
			LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
		}); err != nil {
			t.Fatal(err)
		}
		seedPeerPresence(t, eng, drive, "vsp_knowpeer", serverNow.Add(-1*time.Minute), syncstate.ViewHash(df.ID))
		eng.SetOpenPaths([]string{"decoded.md"}, "decoded.md")
		synctest.Wait()

		snap := eng.GetStatusSnapshot().Presence
		if !snap.LocalActive || snap.PeerMode != settings.PeerModeOverlap {
			t.Fatalf("unexpected local judgement: %+v", snap)
		}
		if snap.PollIntervalSec != 10 || snap.QuietDelaySec != 10 || snap.StreamCapSec != 15 {
			t.Fatalf("unexpected overlap cadence: %+v", snap)
		}
		if !slices.Equal(snap.VisiblePaths, []string{"decoded.md"}) {
			t.Fatalf("VisiblePaths = %v, want [decoded.md]", snap.VisiblePaths)
		}
		foundSkew, foundKnown := false, false
		for _, ent := range snap.Entries {
			if ent.ClientKey == "vsp_skewpeer" {
				foundSkew = true
				if !ent.Fresh || ent.AgeSec < 115 || ent.AgeSec > 125 {
					t.Fatalf("skewed peer entry age/fresh wrong: %+v", ent)
				}
				if !slices.Equal(ent.Views, []string{unknownHash}) {
					t.Fatalf("unknown hash should fall back to raw hash, got %v", ent.Views)
				}
			}
			if ent.ClientKey == "vsp_knowpeer" {
				foundKnown = true
				if !slices.Equal(ent.Views, []string{"decoded.md"}) {
					t.Fatalf("known hash should decode to decoded.md, got %v", ent.Views)
				}
			}
		}
		if !foundSkew || !foundKnown {
			t.Fatalf("missing expected peer entries in snapshot: %+v", snap.Entries)
		}
	})
}

func TestPresenceHoldSuppressionAndResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var patches atomic.Int32
		eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), func(d *fakeDrive) {
			d.beforePatchAppProps = func(string, map[string]*string) error {
				patches.Add(1)
				return nil
			}
		})
		if patches.Load() != 1 {
			t.Fatalf("startup PATCH count = %d, want 1", patches.Load())
		}

		if err := eng.Pause(ctx); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if patches.Load() != 1 {
			t.Fatalf("presence PATCH ran while paused (count=%d)", patches.Load())
		}

		if err := eng.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if patches.Load() != 2 {
			t.Fatalf("Resume did not write presence immediately (count=%d)", patches.Load())
		}

		eng.setNeedsLogin(true)
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if patches.Load() != 2 {
			t.Fatalf("presence PATCH ran while needsLogin (count=%d)", patches.Load())
		}

		eng.setNeedsLogin(false)
		synctest.Wait()
		if patches.Load() != 3 {
			t.Fatalf("clearing needsLogin did not write presence immediately (count=%d)", patches.Load())
		}

		// Simulate offline (Drive unreachable) and recovery.
		drive.mu.Lock()
		drive.beforeListChanges = func(string) error { return gdrive.ErrOffline }
		drive.mu.Unlock()
		eng.setOffline(true)
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if patches.Load() != 3 {
			t.Fatalf("presence PATCH ran while offline (count=%d)", patches.Load())
		}
		drive.mu.Lock()
		drive.beforeListChanges = nil
		drive.mu.Unlock()
		eng.setOffline(false)
		synctest.Wait()
		if patches.Load() != 4 {
			t.Fatalf("coming back online did not write presence immediately (count=%d)", patches.Load())
		}
		_ = drive
	})
}

func TestMultiDevicePresenceDiscoveryOverlapAndClobberRace(t *testing.T) {
	t.Run("two-client discovery and view overlap escalation", func(t *testing.T) {
		h := newHarness(t, "A", "B")
		devA, devB := h.Device("A"), h.Device("B")

		h.Edit(devA, "shared.md", "hello")
		h.Settle()

		devA.eng.FlushPresenceOnce(h.ctx)
		devB.eng.FlushPresenceOnce(h.ctx)

		// B polls A's initial presence (no shared open views yet -> Peer mode).
		h.Step(devB)
		snapB := devB.eng.GetStatusSnapshot().Presence
		if snapB.PeerMode != settings.PeerModePeer || snapB.PollIntervalSec != 30 || snapB.QuietDelaySec != 15 || snapB.StreamCapSec != 30 {
			t.Fatalf("B expected Peer mode (30/15/30), got %+v", snapB)
		}

		// Both open shared.md; cycle A inactive -> active to publish the new view immediately.
		devA.eng.SetOpenPaths([]string{"shared.md"}, "shared.md")
		devB.eng.SetOpenPaths([]string{"shared.md"}, "shared.md")
		devA.eng.SetVisible(false)
		devA.eng.FlushPresenceOnce(h.ctx)
		devA.eng.SetVisible(true)
		devA.eng.FlushPresenceOnce(h.ctx)

		h.Step(devB)
		snapB = devB.eng.GetStatusSnapshot().Presence
		if snapB.PeerMode != settings.PeerModeOverlap || snapB.PollIntervalSec != 10 || snapB.QuietDelaySec != 10 || snapB.StreamCapSec != 15 {
			t.Fatalf("B expected Overlap mode (10/10/15), got %+v", snapB)
		}
		keyA := presenceKey(devA.eng.cache.ClientID().ID)
		foundA := false
		for _, ent := range snapB.Entries {
			if ent.ClientKey == keyA {
				foundA = true
				if !slices.Equal(ent.Views, []string{"shared.md"}) {
					t.Fatalf("B decoded A's view as %v, want [shared.md]", ent.Views)
				}
			}
		}
		if !foundA {
			t.Fatalf("B presence table missing A (%s): %+v", keyA, snapB.Entries)
		}
	})

	t.Run("stale snapshot ignored and newer peer prune triggers clobber recovery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			var patches atomic.Int32
			eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), func(d *fakeDrive) {
				d.beforePatchAppProps = func(string, map[string]*string) error {
					patches.Add(1)
					return nil
				}
			})
			keyA := presenceKey(eng.cache.ClientID().ID)
			meta, _, _ := drive.GetFileMeta(ctx, drive.rootID)
			myVer := meta.Version
			if patches.Load() != 1 {
				t.Fatalf("expected 1 startup PATCH, got %d", patches.Load())
			}

			// 1. Stale snapshot (Version <= myLastPatchVer) missing keyA must be ignored.
			eng.observeSyncRootPresence(myVer, map[string]string{})
			time.Sleep(3 * time.Second)
			synctest.Wait()
			if patches.Load() != 1 {
				t.Fatalf("stale snapshot triggered clobber recovery (patches=%d)", patches.Load())
			}

			// 2. Newer snapshot (Version > myLastPatchVer) where peer B pruned keyA
			// while A is localActive must trigger jittered 1–2s re-PATCH restoring keyA.
			clobbered, err := drive.PatchAppProperties(ctx, drive.rootID, map[string]*string{keyA: nil})
			if err != nil {
				t.Fatalf("simulate peer B prune: %v", err)
			}
			// Reset counter so only A's recovery PATCH is counted.
			patches.Store(0)
			if clobbered.Version <= myVer {
				t.Fatalf("expected version bump (%d > %d)", clobbered.Version, myVer)
			}
			eng.observeSyncRootPresence(clobbered.Version, clobbered.AppProperties)

			// Snapshot should immediately reflect SelfPresentOnDrive=false while LocalActive=true.
			if snap := eng.GetStatusSnapshot().Presence; !snap.LocalActive || snap.SelfPresentOnDrive {
				t.Fatalf("expected LocalActive=true and SelfPresentOnDrive=false before recovery, got %+v", snap)
			}

			// Before 1s: still waiting on jitter.
			time.Sleep(500 * time.Millisecond)
			synctest.Wait()
			if patches.Load() != 0 {
				t.Fatalf("clobber recovery fired before 1s jitter (patches=%d)", patches.Load())
			}

			// Past 2s: recovery re-PATCH must have restored keyA on Drive.
			time.Sleep(2 * time.Second)
			synctest.Wait()
			if patches.Load() != 1 {
				t.Fatalf("expected clobber recovery re-PATCH (patches=%d, want 1)", patches.Load())
			}
			metaAfter, _, _ := drive.GetFileMeta(ctx, drive.rootID)
			if _, present := metaAfter.AppProperties[keyA]; !present {
				t.Fatalf("keyA not restored on Drive after clobber recovery")
			}
			if snap := eng.GetStatusSnapshot().Presence; !snap.SelfPresentOnDrive {
				t.Fatalf("expected SelfPresentOnDrive=true after recovery, got %+v", snap)
			}
		})
	})
}
