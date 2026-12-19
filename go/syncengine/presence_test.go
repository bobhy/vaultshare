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

func TestPresenceNewVisibleFilePublishesOnUpload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var patches atomic.Int32
		eng, drive, vault, _ := virtualEngine(t, settings.DefaultSettings(), func(d *fakeDrive) {
			d.beforePatchAppProps = func(string, map[string]*string) error {
				patches.Add(1)
				return nil
			}
		})
		myKey := presenceKey(eng.cache.ClientID().ID)
		if patches.Load() != 1 {
			t.Fatalf("startup PATCH count = %d, want 1", patches.Load())
		}
		meta, _, _ := drive.GetFileMeta(ctx, drive.rootID)
		if !strings.HasSuffix(meta.AppProperties[myKey], ":") {
			t.Fatalf("startup presence should have empty views, got %q", meta.AppProperties[myKey])
		}

		// Open unsynced local file and create it; initial PATCH has no DriveFileID yet.
		eng.SetOpenPaths([]string{"new.md"}, "new.md")
		localEdit(t, eng, vault, "new.md", "draft", "create")
		eng.FlushLocalChanges()
		synctest.Wait()

		df := drive.fileNamed(t, "new.md")
		if df.ID == "" {
			t.Fatal("expected new.md uploaded to Drive")
		}

		// Should publish ViewHash(df.ID) after T_view_debounce (10s), well before T_renew (2m).
		time.Sleep(tViewDebounce + time.Second)
		synctest.Wait()
		if patches.Load() != 2 {
			t.Fatalf("expected presence PATCH after upload of visible new file, got count=%d", patches.Load())
		}
		meta, _, _ = drive.GetFileMeta(ctx, drive.rootID)
		wantSuffix := ":" + syncstate.ViewHash(df.ID)
		if got := meta.AppProperties[myKey]; !strings.HasSuffix(got, wantSuffix) {
			t.Fatalf("root[%s] = %q, want suffix %q", myKey, got, wantSuffix)
		}

		// Subsequent content edit keeps the same DriveFileID -> zero extra presence PATCHes.
		localEdit(t, eng, vault, "new.md", "draft v2", "modify")
		eng.FlushLocalChanges()
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if patches.Load() != 2 {
			t.Fatalf("content modify of synced visible file triggered redundant presence PATCH (count=%d)", patches.Load())
		}
	})
}

func TestPresenceViewChangeResetsRenewTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var patches atomic.Int32
		eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), func(d *fakeDrive) {
			d.beforePatchAppProps = func(string, map[string]*string) error {
				patches.Add(1)
				return nil
			}
		})
		df := drive.SeedFile(drive.rootID, "a.md", "a", time.Now().UnixMilli(), "")
		if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
			Path:       "a.md",
			LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
		}); err != nil {
			t.Fatal(err)
		}

		// At t=+90s, switch to a.md -> view PATCH fires at t=+101s.
		time.Sleep(90 * time.Second)
		eng.SetOpenPaths([]string{"a.md"}, "a.md")
		time.Sleep(tViewDebounce + time.Second)
		synctest.Wait()
		if patches.Load() != 2 {
			t.Fatalf("expected view-change PATCH #2 at t=+101s, got %d", patches.Load())
		}

		// At t=+131s (past original t=0+2m=120s), renewal must NOT have fired.
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if patches.Load() != 2 {
			t.Fatalf("T_renew was not reset by view-change PATCH (count=%d at t=+131s)", patches.Load())
		}

		// Past t=+101s+2m=221s (advance +95s -> t=+226s), renewal PATCH #3 fires.
		time.Sleep(95 * time.Second)
		synctest.Wait()
		if patches.Load() != 3 {
			t.Fatalf("expected renewal PATCH #3 after reset T_renew, got %d", patches.Load())
		}
	})
}

func TestPresenceRenameAndRemoteFileChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var patches atomic.Int32
		eng, drive, vault, _ := virtualEngine(t, settings.DefaultSettings(), func(d *fakeDrive) {
			d.beforePatchAppProps = func(string, map[string]*string) error {
				patches.Add(1)
				return nil
			}
		})
		df := drive.SeedFile(drive.rootID, "old.md", "body", time.Now().UnixMilli(), "")
		if _, err := vault.WriteText(ctx, "old.md", "body"); err != nil {
			t.Fatal(err)
		}
		if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
			Path:       "old.md",
			LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
			DriveVersions: []syncstate.DriveVersionState{{
				FileID:         df.ID,
				Name:           "old.md",
				ParentID:       drive.rootID,
				HeadRevisionID: df.HeadRevisionID,
			}},
		}); err != nil {
			t.Fatal(err)
		}

		eng.SetOpenPaths([]string{"old.md"}, "old.md")
		time.Sleep(tViewDebounce + time.Second)
		synctest.Wait()
		if patches.Load() != 2 {
			t.Fatalf("expected PATCH #2 publishing old.md, got %d", patches.Load())
		}

		// Local rename preserves DriveFileID -> 0 extra presence PATCHes, snapshot decodes to renamed.md.
		if err := vault.Rename(ctx, "old.md", "renamed.md"); err != nil {
			t.Fatal(err)
		}
		if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{
			Kind:    "rename",
			OldPath: "old.md",
			Path:    "renamed.md",
		}); err != nil {
			t.Fatal(err)
		}
		eng.SetOpenPaths([]string{"renamed.md"}, "renamed.md")
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if patches.Load() != 2 {
			t.Fatalf("rename preserving DriveFileID emitted redundant presence PATCH (count=%d)", patches.Load())
		}
		myKey := presenceKey(eng.cache.ClientID().ID)
		assertSelfView := func(want string) {
			t.Helper()
			snap := eng.GetStatusSnapshot().Presence
			for _, ent := range snap.Entries {
				if ent.ClientKey == myKey {
					if !slices.Equal(ent.Views, []string{want}) {
						t.Fatalf("self views = %v, want [%s]", ent.Views, want)
					}
					return
				}
			}
			t.Fatalf("self entry %s missing from snapshot: %+v", myKey, snap.Entries)
		}
		assertSelfView("renamed.md")

		// Remote content change keeps DriveFileID -> pulls content, 0 extra presence PATCHes.
		if _, err := drive.UpdateFile(ctx, df.ID, "text/markdown", time.Now().Add(time.Second).UnixMilli(), []byte("remote update"), syncstate.Stamp{Client: "peer-other", Base: df.HeadRevisionID}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(minPollSpacing)
		eng.TriggerEventSync(ctx, "focus", "")
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if got, ok := vault.GetText("renamed.md"); !ok || got != "remote update" {
			t.Fatalf("vault renamed.md = (%v, %q), want remote update", ok, got)
		}
		if patches.Load() != 2 {
			t.Fatalf("remote content edit emitted redundant presence PATCH (count=%d)", patches.Load())
		}
		assertSelfView("renamed.md")
	})
}

func TestPresenceInFlightPatchThenInactiveClear(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var patchNum atomic.Int32
		startedCh := make(chan struct{})
		blockCh := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-blockCh:
			default:
				close(blockCh)
			}
		})

		eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), func(d *fakeDrive) {
			d.beforePatchAppProps = func(string, map[string]*string) error {
				if patchNum.Add(1) == 2 {
					close(startedCh)
					<-blockCh
				}
				return nil
			}
		})
		myKey := presenceKey(eng.cache.ClientID().ID)
		df := drive.SeedFile(drive.rootID, "a.md", "a", time.Now().UnixMilli(), "")
		if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
			Path:       "a.md",
			LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
		}); err != nil {
			t.Fatal(err)
		}

		eng.SetOpenPaths([]string{"a.md"}, "a.md")
		time.Sleep(tViewDebounce + time.Second)
		synctest.Wait()
		<-startedCh

		// Go inactive while active PATCH #2 is blocked in flight.
		eng.SetUserActive(false)
		flushDone := make(chan struct{})
		go func() {
			eng.FlushPending(ctx, false)
			close(flushDone)
		}()
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		select {
		case <-flushDone:
			t.Fatal("FlushPending returned before in-flight PATCH and subsequent clear completed")
		default:
		}

		// Unblock PATCH #2 -> pendingClear PATCH #3 must run and FlushPending completes.
		close(blockCh)
		synctest.Wait()
		select {
		case <-flushDone:
		default:
			t.Fatal("FlushPending did not complete after unblocking in-flight PATCH")
		}
		if patchNum.Load() != 3 {
			t.Fatalf("expected 3 PATCHes (start, view, clear), got %d", patchNum.Load())
		}
		meta, _, _ := drive.GetFileMeta(ctx, drive.rootID)
		if _, present := meta.AppProperties[myKey]; present {
			t.Fatalf("own presence key %s still present after clear", myKey)
		}
	})
}

func TestPresenceVisibleHashCapAndActiveFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), nil)
		myKey := presenceKey(eng.cache.ClientID().ID)

		ids := make([]string, 19)
		paths := make([]string, 0, 20)
		paths = append(paths, "unsynced1.md")
		for i := 1; i <= 18; i++ {
			name := fmt.Sprintf("f%02d.md", i)
			df := drive.SeedFile(drive.rootID, name, "body", time.Now().UnixMilli(), "")
			ids[i] = df.ID
			if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
				Path:       name,
				LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
			}); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, name)
		}
		paths = append(paths, "unsynced2.md")

		eng.SetOpenPaths(paths, "f18.md")
		time.Sleep(tViewDebounce + time.Second)
		synctest.Wait()

		meta, _, _ := drive.GetFileMeta(ctx, drive.rootID)
		_, hashes, ok := parsePresenceValue(meta.AppProperties[myKey])
		if !ok {
			t.Fatalf("parsePresenceValue(%q) failed", meta.AppProperties[myKey])
		}
		if len(hashes) != presenceMaxViews {
			t.Fatalf("len(hashes) = %d, want %d", len(hashes), presenceMaxViews)
		}
		if hashes[0] != syncstate.ViewHash(ids[18]) {
			t.Fatalf("hashes[0] = %q, want active f18 hash %q", hashes[0], syncstate.ViewHash(ids[18]))
		}
		for i := 1; i <= 15; i++ {
			want := syncstate.ViewHash(ids[i])
			if hashes[i] != want {
				t.Fatalf("hashes[%d] = %q, want f%02d hash %q", i, hashes[i], i, want)
			}
		}
		for _, dropped := range []string{syncstate.ViewHash(ids[16]), syncstate.ViewHash(ids[17])} {
			if slices.Contains(hashes, dropped) {
				t.Fatalf("expected dropped hash %q absent from %v", dropped, hashes)
			}
		}
	})
}

func TestPresenceTransientPatchErrorRetriesOnRenew(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{
			name: "500 backend error",
			err:  &gdrive.APIError{StatusCode: 500, Message: "backend error"},
		},
		{
			name: "403 propertyCountLimitExceeded",
			err:  &gdrive.APIError{StatusCode: 403, Message: "propertyCountLimitExceeded: limit reached"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				var fail atomic.Bool
				fail.Store(true)
				var patches atomic.Int32
				eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), func(d *fakeDrive) {
					d.beforePatchAppProps = func(string, map[string]*string) error {
						patches.Add(1)
						if fail.Load() {
							return tc.err
						}
						return nil
					}
				})
				myKey := presenceKey(eng.cache.ClientID().ID)
				afterStart := patches.Load()
				if afterStart < 1 {
					t.Fatalf("expected at least 1 startup PATCH attempt, got %d", afterStart)
				}
				if snap := eng.GetStatusSnapshot().Presence; !snap.LocalActive || snap.SelfPresentOnDrive {
					t.Fatalf("expected LocalActive=true and SelfPresentOnDrive=false after failed PATCH, got %+v", snap)
				}

				fail.Store(false)
				time.Sleep(tRenew + time.Second)
				synctest.Wait()
				if patches.Load() != afterStart+1 {
					t.Fatalf("expected renewal retry PATCH after transient error, got %d (want %d)", patches.Load(), afterStart+1)
				}
				meta, _, _ := drive.GetFileMeta(ctx, drive.rootID)
				if _, ok := meta.AppProperties[myKey]; !ok {
					t.Fatalf("expected %s present on Drive after retry", myKey)
				}
				if snap := eng.GetStatusSnapshot().Presence; !snap.SelfPresentOnDrive {
					t.Fatalf("expected SelfPresentOnDrive=true after retry, got %+v", snap)
				}
			})
		})
	}
}

func TestPresenceClobberLoopCapAndWindowReset(t *testing.T) {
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
		patches.Store(0)

		pruneAndObserve := func() {
			t.Helper()
			clobbered, err := drive.PatchAppProperties(ctx, drive.rootID, map[string]*string{keyA: nil})
			if err != nil {
				t.Fatalf("simulate peer prune: %v", err)
			}
			// Do not count the simulated peer prune itself as an engine PATCH.
			patches.Add(-1)
			eng.observeSyncRootPresence(clobbered.Version, clobbered.AppProperties)
			time.Sleep(3 * time.Second)
			synctest.Wait()
		}

		for range 7 {
			pruneAndObserve()
		}
		if got := patches.Load(); got != presenceMaxClobbers {
			t.Fatalf("clobber recovery count within window = %d, want cap %d", got, presenceMaxClobbers)
		}

		// Advance past T_renew (which also clears clobberWindow): renewal restores keyA
		// and subsequent clobber detection resumes normally.
		time.Sleep(tRenew + time.Second)
		synctest.Wait()
		meta, _, _ := drive.GetFileMeta(ctx, drive.rootID)
		if _, present := meta.AppProperties[keyA]; !present {
			t.Fatalf("expected %s restored by T_renew after clobber loop cap", keyA)
		}
		beforeReset := patches.Load()
		pruneAndObserve()
		if got := patches.Load(); got != beforeReset+1 {
			t.Fatalf("expected recovery PATCH after clobber window reset (%d -> %d)", beforeReset, got)
		}
		meta, _, _ = drive.GetFileMeta(ctx, drive.rootID)
		if _, present := meta.AppProperties[keyA]; !present {
			t.Fatalf("expected %s restored after clobber window reset", keyA)
		}
	})
}

func TestPresenceRootFeedEntryIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), nil)
		tokBefore := eng.cache.ChangeToken().StartPageToken

		peerVal := encodePresenceValue(time.Now().Unix(), nil)
		updated, err := drive.PatchAppProperties(ctx, drive.rootID, map[string]*string{"vsp_other123": &peerVal})
		if err != nil {
			t.Fatal(err)
		}

		// Direct applyChangePage check: root presence entry produces no file work or externalWork.
		deferred := make(map[string]gdrive.ChangeItem)
		affected, missing, ext := eng.applyChangePage(ctx, gdrive.ChangePage{
			Changes: []gdrive.ChangeItem{{FileID: drive.rootID, File: &updated}},
		}, deferred)
		if ext || len(affected) != 0 || len(missing) != 0 || len(deferred) != 0 {
			t.Fatalf("root presence entry leaked work: ext=%v affected=%v missing=%v deferred=%v", ext, affected, missing, deferred)
		}

		// Full poll advances ChangeToken cleanly and reflects Peer mode.
		if err := eng.pollDriveChangesOnce(ctx); err != nil {
			t.Fatalf("pollDriveChangesOnce: %v", err)
		}
		if tokAfter := eng.cache.ChangeToken().StartPageToken; tokAfter == tokBefore {
			t.Fatalf("expected ChangeToken to advance past %q", tokBefore)
		}
		if snap := eng.GetStatusSnapshot().Presence; snap.PeerMode != settings.PeerModePeer {
			t.Fatalf("PeerMode = %q, want %q", snap.PeerMode, settings.PeerModePeer)
		}
	})
}

func TestPresenceHiddenStartupWritesNoPresence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var patches atomic.Int32
		var polls atomic.Int32
		drive := newFakeDrive()
		drive.recordFeed = true
		drive.beforePatchAppProps = func(string, map[string]*string) error {
			patches.Add(1)
			return nil
		}
		drive.beforeListChanges = func(string) error {
			polls.Add(1)
			return nil
		}
		vault := newFakeVault()
		eng := NewEngine(EngineDeps{
			Vault: vault, Drive: drive, Auth: &fakeAuth{token: "refresh-tok"},
			Store: syncstate.NewMemoryStore(), Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
		})
		t.Cleanup(eng.Close)
		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
			t.Fatalf("Start: %v", err)
		}
		eng.SetVisible(false)
		synctest.Wait()

		pollsAfterStart := polls.Load()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if patches.Load() != 0 {
			t.Fatalf("hidden startup emitted %d presence PATCHes over 5m, want 0", patches.Load())
		}
		if polls.Load() != pollsAfterStart {
			t.Fatalf("hidden startup ran periodic polls (%d -> %d)", pollsAfterStart, polls.Load())
		}

		// First visible report writes presence immediately and starts polling.
		eng.SetVisible(true)
		synctest.Wait()
		if patches.Load() != 1 {
			t.Fatalf("expected 1 presence PATCH on becoming visible, got %d", patches.Load())
		}
		if polls.Load() <= pollsAfterStart {
			t.Fatalf("expected immediate poll on becoming visible (%d -> %d)", pollsAfterStart, polls.Load())
		}
	})
}

func TestPresenceInactiveExitFlushOptionBHoldAndWake(t *testing.T) {
	cases := []struct {
		name  string
		sleep func(eng *Engine)
		wake  func(eng *Engine)
	}{
		{
			name:  "idle via SetUserActive(false) -> SetUserActive(true)",
			sleep: func(eng *Engine) { eng.SetUserActive(false) },
			wake:  func(eng *Engine) { eng.SetUserActive(true) },
		},
		{
			name:  "hidden via SetVisible(false) -> SetVisible(true)",
			sleep: func(eng *Engine) { eng.SetVisible(false) },
			wake:  func(eng *Engine) { eng.SetVisible(true) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				var patches atomic.Int32
				var polls atomic.Int32
				eng, drive, vault, _ := virtualEngine(t, settings.DefaultSettings(), func(d *fakeDrive) {
					d.beforePatchAppProps = func(string, map[string]*string) error {
						patches.Add(1)
						return nil
					}
					d.beforeListChanges = func(string) error {
						polls.Add(1)
						return nil
					}
				})
				myKey := presenceKey(eng.cache.ClientID().ID)

				// Buffer a visible edit while Active (Alone quiet=60s), and let
				// SetOpenPaths' triggered poll settle before entering Inactive.
				eng.SetOpenPaths([]string{"pre.md"}, "pre.md")
				time.Sleep(minPollSpacing + time.Second)
				synctest.Wait()
				localEdit(t, eng, vault, "pre.md", "before-inactive", "create")

				// Transition to Inactive -> pre.md flushes immediately and own vsp_* key clears.
				tc.sleep(eng)
				synctest.Wait()
				if !driveHasFile(drive, "pre.md", "before-inactive") {
					t.Fatal("expected pre.md flushed immediately on entering Inactive")
				}
				meta, _, _ := drive.GetFileMeta(ctx, drive.rootID)
				if _, present := meta.AppProperties[myKey]; present {
					t.Fatalf("own presence key %s was not cleared on Inactive", myKey)
				}

				patchesWhileInactive := patches.Load()
				pollsWhileInactive := polls.Load()

				// Option B: new edits (both visible and non-visible) made while Inactive are held.
				localEdit(t, eng, vault, "vis-inactive.md", "held-vis", "create")
				localEdit(t, eng, vault, "bg-inactive.md", "held-bg", "create")
				time.Sleep(5 * time.Minute)
				synctest.Wait()

				if driveHasFile(drive, "vis-inactive.md", "held-vis") || driveHasFile(drive, "bg-inactive.md", "held-bg") {
					t.Fatal("Option B violation: local edits uploaded while Inactive")
				}
				if patches.Load() != patchesWhileInactive {
					t.Fatalf("unexpected renewal PATCH while Inactive (%d -> %d)", patchesWhileInactive, patches.Load())
				}
				if polls.Load() != pollsWhileInactive {
					t.Fatalf("unexpected periodic poll while Inactive (%d -> %d)", pollsWhileInactive, polls.Load())
				}

				// Wake -> writes presence ASAP, polls ASAP, and flushes held edits.
				tc.wake(eng)
				synctest.Wait()
				if patches.Load() != patchesWhileInactive+1 {
					t.Fatalf("expected immediate presence PATCH on wake (%d -> %d)", patchesWhileInactive, patches.Load())
				}
				if polls.Load() <= pollsWhileInactive {
					t.Fatalf("expected immediate poll on wake (%d -> %d)", pollsWhileInactive, polls.Load())
				}
				if !driveHasFile(drive, "vis-inactive.md", "held-vis") || !driveHasFile(drive, "bg-inactive.md", "held-bg") {
					t.Fatal("held edits did not flush on returning Active")
				}
			})
		})
	}
}

func TestPresenceOverlapToPeerDeescalation(t *testing.T) {
	t.Run("local switches away from shared view", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), nil)
			df := drive.SeedFile(drive.rootID, "shared.md", "s", time.Now().UnixMilli(), "")
			if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
				Path:       "shared.md",
				LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
			}); err != nil {
				t.Fatal(err)
			}
			eng.SetOpenPaths([]string{"shared.md"}, "shared.md")
			seedPeerPresence(t, eng, drive, "vsp_ovpeer1", time.Now(), syncstate.ViewHash(df.ID))
			if snap := eng.GetStatusSnapshot().Presence; snap.PeerMode != settings.PeerModeOverlap {
				t.Fatalf("setup: PeerMode = %q, want overlap", snap.PeerMode)
			}

			eng.SetOpenPaths([]string{"other.md"}, "other.md")
			synctest.Wait()
			snap := eng.GetStatusSnapshot().Presence
			if snap.PeerMode != settings.PeerModePeer || snap.PollIntervalSec != 30 || snap.QuietDelaySec != 15 || snap.StreamCapSec != 30 {
				t.Fatalf("expected Peer (30/15/30) after local left shared.md, got %+v", snap)
			}
		})
	})

	t.Run("remote peer switches away while staying active", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), nil)
			dfShared := drive.SeedFile(drive.rootID, "shared.md", "s", time.Now().UnixMilli(), "")
			dfOther := drive.SeedFile(drive.rootID, "other.md", "o", time.Now().UnixMilli(), "")
			if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
				Path:       "shared.md",
				LastSynced: &syncstate.SyncedBaseline{DriveFileID: dfShared.ID, LastSyncedRevisionID: dfShared.HeadRevisionID},
			}); err != nil {
				t.Fatal(err)
			}
			eng.SetOpenPaths([]string{"shared.md"}, "shared.md")
			seedPeerPresence(t, eng, drive, "vsp_ovpeer2", time.Now(), syncstate.ViewHash(dfShared.ID))
			if snap := eng.GetStatusSnapshot().Presence; snap.PeerMode != settings.PeerModeOverlap {
				t.Fatalf("setup: PeerMode = %q, want overlap", snap.PeerMode)
			}

			// Peer remains fresh but switches view hash from shared.md to other.md.
			seedPeerPresence(t, eng, drive, "vsp_ovpeer2", time.Now(), syncstate.ViewHash(dfOther.ID))
			snap := eng.GetStatusSnapshot().Presence
			if snap.PeerMode != settings.PeerModePeer || snap.PollIntervalSec != 30 || snap.QuietDelaySec != 15 || snap.StreamCapSec != 30 {
				t.Fatalf("expected Peer (30/15/30) after peer left shared.md, got %+v", snap)
			}
		})
	})
}

func TestPresenceMultiPeerStaggeredLeaseExpiry(t *testing.T) {
	t.Run("two peers staggered expiry (Overlap -> Peer -> Alone)", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), nil)
			df := drive.SeedFile(drive.rootID, "shared.md", "s", time.Now().UnixMilli(), "")
			if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
				Path:       "shared.md",
				LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
			}); err != nil {
				t.Fatal(err)
			}
			eng.SetOpenPaths([]string{"shared.md"}, "shared.md")
			now := time.Now()
			// Peer 1 (overlapping) expires in ~1m; Peer 2 (non-overlapping) expires in ~3m.
			seedPeerPresence(t, eng, drive, "vsp_peerexp1", now.Add(-4*time.Minute), syncstate.ViewHash(df.ID))
			seedPeerPresence(t, eng, drive, "vsp_peerexp2", now.Add(-2*time.Minute), "zzzzzz")
			if snap := eng.GetStatusSnapshot().Presence; snap.PeerMode != settings.PeerModeOverlap || snap.PollIntervalSec != 10 {
				t.Fatalf("initial expected Overlap (10s), got %+v", snap)
			}

			// Peer 1 expires; Peer 2 remains fresh -> Peer (30s).
			time.Sleep(65 * time.Second)
			synctest.Wait()
			if snap := eng.GetStatusSnapshot().Presence; snap.PeerMode != settings.PeerModePeer || snap.PollIntervalSec != 30 {
				t.Fatalf("after Peer 1 expiry expected Peer (30s), got %+v", snap)
			}

			// Peer 2 expires -> Alone (60s).
			time.Sleep(2*time.Minute + 5*time.Second)
			synctest.Wait()
			if snap := eng.GetStatusSnapshot().Presence; snap.PeerMode != settings.PeerModeAlone || snap.PollIntervalSec != 60 {
				t.Fatalf("after Peer 2 expiry expected Alone (60s), got %+v", snap)
			}
		})
	})

	t.Run("single overlapping peer lease expiry (Overlap -> Alone direct)", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			eng, drive, _, _ := virtualEngine(t, settings.DefaultSettings(), nil)
			df := drive.SeedFile(drive.rootID, "shared.md", "s", time.Now().UnixMilli(), "")
			if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
				Path:       "shared.md",
				LastSynced: &syncstate.SyncedBaseline{DriveFileID: df.ID, LastSyncedRevisionID: df.HeadRevisionID},
			}); err != nil {
				t.Fatal(err)
			}
			eng.SetOpenPaths([]string{"shared.md"}, "shared.md")
			seedPeerPresence(t, eng, drive, "vsp_ovexp", time.Now().Add(-4*time.Minute), syncstate.ViewHash(df.ID))
			if snap := eng.GetStatusSnapshot().Presence; snap.PeerMode != settings.PeerModeOverlap {
				t.Fatalf("setup: PeerMode = %q, want overlap", snap.PeerMode)
			}

			time.Sleep(65 * time.Second)
			synctest.Wait()
			if snap := eng.GetStatusSnapshot().Presence; snap.PeerMode != settings.PeerModeAlone || snap.PollIntervalSec != 60 {
				t.Fatalf("expected direct Overlap -> Alone (60s) on lease expiry, got %+v", snap)
			}
		})
	})
}

func TestPresenceAwaitingInitialSyncHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var patches atomic.Int32
		drive := newFakeDrive()
		drive.recordFeed = true
		drive.SeedFile(drive.rootID, "remote.md", "from drive", time.Now().UnixMilli(), "")
		drive.beforePatchAppProps = func(string, map[string]*string) error {
			patches.Add(1)
			return nil
		}
		vault := newFakeVault()
		if _, err := vault.WriteText(ctx, "local.md", "from local"); err != nil {
			t.Fatal(err)
		}
		eng := NewEngine(EngineDeps{
			Vault: vault, Drive: drive, Auth: &fakeAuth{token: "refresh-tok"},
			Store: syncstate.NewMemoryStore(), Sink: &fakeSink{}, Now: time.Now, WorkerCount: 1,
		})
		t.Cleanup(eng.Close)
		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
			t.Fatalf("Start: %v", err)
		}
		eng.SetVisible(true)
		synctest.Wait()

		if !eng.GlobalStatus().AwaitingInitialSync {
			t.Fatal("setup: expected AwaitingInitialSync=true when both local and Drive are populated")
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if patches.Load() != 0 {
			t.Fatalf("presence PATCH ran while awaitingInitialSync (count=%d)", patches.Load())
		}

		if err := eng.ConfirmInitialSync(ctx, settings.ConfirmInitialSyncRequest{Policy: syncstate.InitialPolicyMerge}); err != nil {
			t.Fatalf("ConfirmInitialSync: %v", err)
		}
		synctest.Wait()
		if patches.Load() < 1 {
			t.Fatalf("expected presence PATCH immediately after ConfirmInitialSync, got %d", patches.Load())
		}
		if snap := eng.GetStatusSnapshot().Presence; !snap.SelfPresentOnDrive {
			t.Fatalf("expected SelfPresentOnDrive=true after ConfirmInitialSync, got %+v", snap)
		}
	})
}
