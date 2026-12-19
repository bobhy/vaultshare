package syncengine

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

func strPtr(s string) *string { return &s }

func TestLiveE2EImpossiblyFastChecks(t *testing.T) {
	t.Run("fakeDrive enforces feedDelay before exposing runtime writes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			delay := testFeedDelay(t)
			d := newFakeDrive()
			d.recordFeed = true
			d.SetFeedDelay(delay, time.Now)

			tok, err := d.GetStartPageToken(context.Background())
			if err != nil {
				t.Fatalf("GetStartPageToken: %v", err)
			}
			d.SeedFile(d.rootID, "delayed.md", "v1", time.Now().UnixMilli(), "")

			time.Sleep(delay - 100*time.Millisecond)
			synctest.Wait()
			pageEarly, err := d.ListChanges(context.Background(), tok)
			if err != nil {
				t.Fatalf("early ListChanges: %v", err)
			}
			if len(pageEarly.Changes) != 0 {
				t.Fatalf("impossibly fast feed entry at %v (< %v): %+v", delay-100*time.Millisecond, delay, pageEarly.Changes)
			}

			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
			pageReady, err := d.ListChanges(context.Background(), tok)
			if err != nil {
				t.Fatalf("ready ListChanges: %v", err)
			}
			if len(pageReady.Changes) != 1 || pageReady.Changes[0].File == nil || pageReady.Changes[0].File.Name != "delayed.md" {
				t.Fatalf("expected delayed.md at t=%v, got %+v", delay, pageReady.Changes)
			}
		})
	})

	t.Run("fakeDrive snapshots prevent later writes leaking into earlier polls", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			delay := 2 * time.Second
			d := newFakeDrive()
			d.recordFeed = true
			d.SetFeedDelay(delay, time.Now)

			tok, _ := d.GetStartPageToken(context.Background())
			df := d.SeedFile(d.rootID, "snap.md", "v1", time.Now().UnixMilli(), "")
			time.Sleep(1 * time.Second)
			synctest.Wait()
			d.UpdateRemoteFile(df.ID, "v2", time.Now().UnixMilli())

			// At t=2.1s, v1 is visible but v2 (written at t=1.0s) must NOT have leaked into v1's entry.
			time.Sleep(1100 * time.Millisecond)
			synctest.Wait()
			page, err := d.ListChanges(context.Background(), tok)
			if err != nil {
				t.Fatalf("ListChanges: %v", err)
			}
			if len(page.Changes) != 1 || page.Changes[0].File == nil {
				t.Fatalf("expected 1 change at t=2.1s, got %+v", page.Changes)
			}
			if page.Changes[0].File.Version != 1 {
				t.Fatalf("v2 leaked into v1 snapshot: got version %d, want 1", page.Changes[0].File.Version)
			}

			// At t=3.0s, v2 becomes visible.
			time.Sleep(900 * time.Millisecond)
			synctest.Wait()
			page2, err := d.ListChanges(context.Background(), page.NewStartPageToken)
			if err != nil {
				t.Fatalf("ListChanges 2: %v", err)
			}
			if len(page2.Changes) != 1 || page2.Changes[0].File == nil || page2.Changes[0].File.Version != 2 {
				t.Fatalf("expected v2 at t=3.0s, got %+v", page2.Changes)
			}
		})
	})

	t.Run("invariant checker flags impossibly fast responses", func(t *testing.T) {
		selfKeys := map[string]string{"A": "vsp_aaaaaaaa"}
		feedDelay := 2 * time.Second
		cases := []struct {
			name    string
			calls   []driveCall
			wantSub string
		}{
			{
				name: "feed delivery faster than feedDelay",
				calls: []driveCall{
					{
						At: 1500 * time.Millisecond, Client: "A", Op: "ListChanges",
						Observations: []feedObservation{{FileID: "f1", Version: 2, HasWriteTime: true, WrittenAtOffset: 0}},
					},
				},
				wantSub: "impossibly fast feed delivery",
			},
			{
				name: "consecutive non-paginated polls faster than minPollSpacing",
				calls: []driveCall{
					{At: 10 * time.Second, Client: "A", Op: "ListChanges", PageToken: "t1"},
					{At: 13 * time.Second, Client: "A", Op: "ListChanges", PageToken: "t2"},
				},
				wantSub: "impossibly fast poll",
			},
			{
				name: "view-change presence PATCH faster than tViewDebounce",
				calls: []driveCall{
					{At: 10 * time.Second, Client: "A", Op: "PatchAppProperties", PatchProps: map[string]*string{"vsp_aaaaaaaa": strPtr("100:aaaaaa")}, ReturnedVersion: 2},
					{At: 15 * time.Second, Client: "A", Op: "PatchAppProperties", PatchProps: map[string]*string{"vsp_aaaaaaaa": strPtr("105:bbbbbb")}, ReturnedVersion: 3},
				},
				wantSub: "impossibly fast view-change PATCH",
			},
			{
				name: "redundant identical-hash presence PATCH before tRenew",
				calls: []driveCall{
					{At: 10 * time.Second, Client: "A", Op: "PatchAppProperties", PatchProps: map[string]*string{"vsp_aaaaaaaa": strPtr("100:aaaaaa")}, ReturnedVersion: 2},
					{At: 40 * time.Second, Client: "A", Op: "PatchAppProperties", PatchProps: map[string]*string{"vsp_aaaaaaaa": strPtr("130:aaaaaa")}, ReturnedVersion: 3},
				},
				wantSub: "redundant no-op presence PATCH",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := checkTrafficInvariants(tc.calls, feedDelay, selfKeys, nil)
				if len(got) == 0 || !strings.Contains(strings.Join(got, "\n"), tc.wantSub) {
					t.Fatalf("expected error containing %q, got %v", tc.wantSub, got)
				}
			})
		}

		if err := checkNotBefore(true, 9*time.Second, 10*time.Second, "view-patch"); err == nil {
			t.Fatal("checkNotBefore should fail when condTrue before earliest")
		}
		if err := checkNotBefore(false, 9*time.Second, 10*time.Second, "view-patch"); err != nil {
			t.Fatalf("checkNotBefore should pass when condTrue is false: %v", err)
		}
		if err := checkNotBefore(true, 10*time.Second, 10*time.Second, "view-patch"); err != nil {
			t.Fatalf("checkNotBefore should pass at earliest: %v", err)
		}
	})
}

func TestLiveE2EHiddenStartupAndInactiveOptionB(t *testing.T) {
	t.Run("hidden startup C emits zero presence patches and zero periodic polls while A and B stay Peer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"a.md": "a0", "b.md": "b0"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"a.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"b.md"}},
					{Name: "C", PreSyncWithDrive: true, SkipReportVisibility: true},
				},
			})
			a, b, c := h.Client("A"), h.Client("B"), h.Client("C")
			// Drain initial startup polls before measuring the steady hidden window.
			h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)
			afterStart := h.Now()
			h.AssertTier(a, settings.PeerModePeer, 30, 15, 30)
			h.AssertTier(b, settings.PeerModePeer, 30, 15, 30)

			h.Advance(5 * time.Minute)
			if got := h.Count("C", "PatchAppProperties"); got != 0 {
				t.Fatalf("hidden startup C sent %d PatchAppProperties, want 0", got)
			}
			if got := h.CountSince(afterStart, "C", "ListChanges"); got != 0 {
				t.Fatalf("hidden startup C made %d periodic polls over 5m, want 0", got)
			}
			h.AssertTier(a, settings.PeerModePeer, 30, 15, 30)
			h.AssertTier(b, settings.PeerModePeer, 30, 15, 30)
			if _, ok := h.rootAppProps()[c.selfKey]; ok {
				t.Fatalf("hidden startup C key %s unexpectedly present on Drive", c.selfKey)
			}
		})
	})

	modes := []struct {
		name  string
		sleep func(h *liveHarness, c *liveClient)
		wake  func(h *liveHarness, c *liveClient)
	}{
		{
			name:  "SetVisible(false) then SetVisible(true)",
			sleep: func(h *liveHarness, c *liveClient) { h.SetVisible(c, false) },
			wake:  func(h *liveHarness, c *liveClient) { h.SetVisible(c, true) },
		},
		{
			name:  "SetUserActive(false) then SetUserActive(true)",
			sleep: func(h *liveHarness, c *liveClient) { h.SetUserActive(c, false) },
			wake:  func(h *liveHarness, c *liveClient) { h.SetUserActive(c, true) },
		},
		{
			name: "quit-style SetUserActive(false) + FlushPending then wake",
			sleep: func(h *liveHarness, c *liveClient) {
				h.SetUserActive(c, false)
				h.FlushPending(c, false)
			},
			wake: func(h *liveHarness, c *liveClient) { h.SetUserActive(c, true) },
		},
	}

	for _, tc := range modes {
		t.Run("Option B Inactive holds new edits: "+tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newLiveHarness(t, liveHarnessOpts{
					SeedDrive: map[string]string{"a.md": "a0", "b.md": "b0"},
					Clients: []liveClientSpec{
						{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"a.md"}},
						{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"b.md"}},
						{Name: "C", PreSyncWithDrive: true, Visible: false},
					},
				})
				a, b := h.Client("A"), h.Client("B")
				h.Advance(h.feedDelay + 2*time.Second)

				// Dirty visible edit on A flushes on Active -> Inactive exit.
				h.Edit(a, "a.md", "a-exit")
				tc.sleep(h, a)
				h.Advance(h.feedDelay + 2*time.Second)

				h.AssertDriveFile("a.md", "a-exit")
				if _, ok := h.rootAppProps()[a.selfKey]; ok {
					t.Fatalf("A key %s still present on Drive after entering Inactive", a.selfKey)
				}

				// New edit while Inactive must stay held locally with zero Drive traffic from A.
				inactiveStart := h.Now()
				h.Edit(a, "a-held.md", "held-while-inactive")
				h.Edit(b, "b.md", "b-while-a-inactive")
				h.Advance(3 * time.Minute)

				h.AssertDriveMissing("a-held.md")
				if got := h.CountSince(inactiveStart, "A", ""); got != 0 {
					t.Fatalf("Inactive A made %d Drive calls over 3m, want 0: %+v", got, h.TrafficSince(inactiveStart, "A", ""))
				}
				h.AssertDriveFile("b.md", "b-while-a-inactive")

				// Wake A: immediately re-PATCHes vsp_A, pulls b.md, flushes a-held.md.
				tc.wake(h, a)
				h.Advance(tOneAndDone + h.feedDelay + pollPeer + 3*time.Second)

				if _, ok := h.rootAppProps()[a.selfKey]; !ok {
					t.Fatalf("A key %s missing on Drive after wake", a.selfKey)
				}
				h.AssertVaultFile(a, "b.md", "b-while-a-inactive")
				h.AssertDriveFile("a-held.md", "held-while-inactive")
				h.AssertVaultFile(b, "a-held.md", "held-while-inactive")
			})
		})
	}
}

func TestLiveE2EThreeClientTierLadderAndTraffic(t *testing.T) {
	t.Run("Alone -> Peer -> Overlap -> Peer -> Alone with asymmetric C traffic", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"shared.md": "s0", "other.md": "o0"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: false},
					{Name: "C", PreSyncWithDrive: true, Visible: false},
				},
			})
			a, b, c := h.Client("A"), h.Client("B"), h.Client("C")
			h.AssertTier(a, settings.PeerModeAlone, 60, 60, 300)

			// Alone clean polls at 60s.
			tAlone := h.Now()
			h.Advance(185 * time.Second)
			if got := h.CountSince(tAlone, "A", "ListChanges"); got < 2 || got > 4 {
				t.Fatalf("Alone clean A made %d polls in 185s, want 2..4", got)
			}

			// B wakes viewing other.md; A must NOT observe B before feedDelay.
			bWakeAt := h.Now()
			h.SetOpenViews(b, "other.md")
			h.SetVisible(b, true)
			h.Advance(h.feedDelay - 100*time.Millisecond)
			h.AssertNotBefore("A sees B presence", func() bool {
				return a.eng.GetStatusSnapshot().Presence.PeerMode != settings.PeerModeAlone
			}, bWakeAt+h.feedDelay)

			// Wait until A's next poll sees B -> Peer (30/15/30).
			h.Advance(pollAloneClean + 2*time.Second)
			h.AssertTier(a, settings.PeerModePeer, 30, 15, 30)
			h.AssertTier(b, settings.PeerModePeer, 30, 15, 30)

			// C wakes viewing other.md; B switches to shared.md.
			h.SetOpenViews(c, "other.md")
			h.SetVisible(c, true)
			switchAt := h.Now()
			patchesBeforeSwitch := h.Count("B", "PatchAppProperties")
			h.SetOpenViews(b, "shared.md")

			// B's view-change PATCH must wait >= tViewDebounce (10s).
			h.Advance(tViewDebounce - time.Second)
			h.AssertNotBefore("B view-change PATCH", func() bool {
				return h.Count("B", "PatchAppProperties") > patchesBeforeSwitch
			}, switchAt+tViewDebounce)

			// After debounce + feedDelay + peer poll, A & B enter Overlap while C stays Peer.
			h.Advance(time.Second + h.feedDelay + pollPeer + 2*time.Second)
			h.AssertTier(a, settings.PeerModeOverlap, 10, 10, 15)
			h.AssertTier(b, settings.PeerModeOverlap, 10, 10, 15)
			h.AssertTier(c, settings.PeerModePeer, 30, 15, 30)

			// Over 90s steady window, A & B poll ~9x while C polls ~3x.
			winStart := h.Now()
			h.Advance(90 * time.Second)
			pollsA := h.CountSince(winStart, "A", "ListChanges")
			pollsB := h.CountSince(winStart, "B", "ListChanges")
			pollsC := h.CountSince(winStart, "C", "ListChanges")
			if pollsA < 8 || pollsA > 10 || pollsB < 8 || pollsB > 10 {
				t.Fatalf("Overlap poll counts in 90s: A=%d B=%d, want 8..10 each", pollsA, pollsB)
			}
			if pollsC < 2 || pollsC > 4 {
				t.Fatalf("Peer C poll count in 90s: C=%d, want 2..4", pollsC)
			}

			// B switches back to other.md -> A drops Overlap -> Peer (not Alone, since B & C are active),
			// while B & C enter Overlap on other.md.
			h.SetOpenViews(b, "other.md")
			h.Advance(tViewDebounce + h.feedDelay + pollPeer + 2*time.Second)
			h.AssertTier(a, settings.PeerModePeer, 30, 15, 30)
			h.AssertTier(b, settings.PeerModeOverlap, 10, 10, 15)
			h.AssertTier(c, settings.PeerModeOverlap, 10, 10, 15)

			// B & C go Inactive -> A drops Peer -> Alone (60s).
			h.SetVisible(b, false)
			h.SetVisible(c, false)
			h.Advance(h.feedDelay + pollPeer + 2*time.Second)
			h.AssertTier(a, settings.PeerModeAlone, 60, 60, 300)

			// Confirm relaxed 60s Alone poll spacing.
			aloneWin := h.Now()
			h.Advance(55 * time.Second)
			if got := h.CountSince(aloneWin, "A", "ListChanges"); got > 1 {
				t.Fatalf("A did not relax to 60s after dropping to Alone: %d polls in 55s", got)
			}
		})
	})

	t.Run("Direct Alone <-> Overlap when peer wakes already viewing shared note", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"shared.md": "s0"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: false, OpenViews: []string{"shared.md"}},
					{Name: "C", PreSyncWithDrive: true, Visible: false},
				},
			})
			a, b := h.Client("A"), h.Client("B")
			h.AssertTier(a, settings.PeerModeAlone, 60, 60, 300)

			h.SetVisible(b, true)
			h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)
			h.AssertTier(a, settings.PeerModeOverlap, 10, 10, 15)
			h.AssertTier(b, settings.PeerModeOverlap, 10, 10, 15)

			h.SetVisible(b, false)
			h.Advance(h.feedDelay + pollOverlap + 2*time.Second)
			h.AssertTier(a, settings.PeerModeAlone, 60, 60, 300)
		})
	})
}

func TestLiveE2EAdaptivePublishTimersAndTriggers(t *testing.T) {
	t.Run("mid-stream Alone -> Overlap escalation publishes without manual flush", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"shared.md": "s0", "other.md": "o0"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: false},
					{Name: "C", PreSyncWithDrive: true, Visible: false},
				},
			})
			a, b, c := h.Client("A"), h.Client("B"), h.Client("C")

			// Continuous typing every 7s in Alone must NOT upload at +25s.
			h.Edit(a, "shared.md", "s1")
			h.Advance(7 * time.Second)
			h.Edit(a, "shared.md", "s2")
			h.Advance(7 * time.Second)
			h.Edit(a, "shared.md", "s3")
			h.Advance(7 * time.Second)
			h.Edit(a, "shared.md", "s4")
			h.Advance(4 * time.Second)
			h.AssertDriveFile("shared.md", "s0")

			// B wakes viewing shared.md, C wakes viewing other.md.
			h.SetOpenViews(b, "shared.md")
			h.SetVisible(b, true)
			h.SetOpenViews(c, "other.md")
			h.SetVisible(c, true)

			// Wait for A to discover B & enter Overlap (Alone dirty poll = 30s).
			h.Advance(h.feedDelay + pollAloneDirty + 2*time.Second)
			h.AssertTier(a, settings.PeerModeOverlap, 10, 10, 15)
			h.AssertTier(b, settings.PeerModeOverlap, 10, 10, 15)
			h.AssertTier(c, settings.PeerModePeer, 30, 15, 30)

			// A should have flushed on Overlap stream cap (15s) or soon after; wait at most streamOverlap+feedDelay+pollOverlap.
			h.Advance(streamOverlap + h.feedDelay + pollOverlap + 2*time.Second)
			h.AssertDriveFile("shared.md", "s4")
			h.AssertVaultFile(b, "shared.md", "s4")

			// C (Peer 30s) converges by +pollPeer.
			h.Advance(pollPeer + 2*time.Second)
			h.AssertVaultFile(c, "shared.md", "s4")
			h.AssertConverged("s4")
		})
	})

	t.Run("non-visible one-and-done edit batches dirty visible edit at T_one_and_done", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"shared.md": "s0", "bg.md": "bg0"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"bg.md"}},
					{Name: "C", PreSyncWithDrive: true, Visible: false},
				},
			})
			a, b := h.Client("A"), h.Client("B")
			h.Advance(h.feedDelay + 2*time.Second)

			h.Edit(a, "shared.md", "dirty-visible")
			h.Advance(3 * time.Second)
			h.AssertDriveFile("shared.md", "s0")

			bgAt := h.Now()
			h.Edit(a, "bg.md", "one-and-done")
			h.Advance(1500 * time.Millisecond)
			h.AssertNotBefore("bg.md uploaded", func() bool {
				files, _ := h.drive.LiveTree()
				return files["bg.md"] == "one-and-done"
			}, bgAt+tOneAndDone)
			h.AssertDriveFile("shared.md", "s0")

			h.Advance(1 * time.Second)
			h.AssertDriveFile("bg.md", "one-and-done")
			h.AssertDriveFile("shared.md", "dirty-visible")

			h.Advance(h.feedDelay + pollPeer + 2*time.Second)
			h.AssertVaultFile(b, "bg.md", "one-and-done")
			h.AssertVaultFile(b, "shared.md", "dirty-visible")
		})
	})

	t.Run("newly created visible file publishes ViewHash after T_view_debounce", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"a.md": "a0"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"a.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"a.md"}},
					{Name: "C", PreSyncWithDrive: true, Visible: false},
				},
			})
			a, b := h.Client("A"), h.Client("B")
			h.Advance(h.feedDelay + pollPeer + 2*time.Second)

			h.Edit(a, "new.md", "brand new")
			h.SetOpenViews(a, "new.md")
			// Trigger immediate upload via FlushPending(false) so we test post-upload ViewHash publication.
			h.FlushPending(a, false)
			newFile := h.drive.fileNamed(t, "new.md")
			newHash := syncstate.ViewHash(newFile.ID)

			// Wait for debounce + feedDelay + overlap poll: B downloads new.md and A's new hash appears.
			h.Advance(tViewDebounce + h.feedDelay + pollOverlap + 3*time.Second)
			props := h.rootAppProps()
			if !strings.Contains(props[a.selfKey], newHash) {
				t.Fatalf("expected A presence %q to contain new.md hash %q", props[a.selfKey], newHash)
			}
			h.AssertVaultFile(b, "new.md", "brand new")
			h.SetOpenViews(b, "new.md")
			h.Advance(tViewDebounce + h.feedDelay + pollPeer + 2*time.Second)
			h.AssertTier(a, settings.PeerModeOverlap, 10, 10, 15)
			h.AssertTier(b, settings.PeerModeOverlap, 10, 10, 15)
		})
	})

	t.Run("tab leave and desktop blur flush dirty edits without clearing Active presence", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"shared.md": "s0"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
					{Name: "C", PreSyncWithDrive: true, Visible: false},
				},
			})
			a, b := h.Client("A"), h.Client("B")
			h.Advance(h.feedDelay + pollPeer + 2*time.Second)

			// Tab leave trigger flushes immediately while keeping A Active.
			h.Edit(a, "shared.md", "s-leave")
			h.TriggerEvent(a, "layout-change", "")
			h.Advance(h.feedDelay + pollOverlap + 2*time.Second)
			h.AssertDriveFile("shared.md", "s-leave")
			h.AssertVaultFile(b, "shared.md", "s-leave")

			// Desktop blur Option B: 10s settle flush without clearing presence.
			h.Edit(a, "shared.md", "s-blur")
			h.Advance(10 * time.Second)
			h.FlushPending(a, false)
			h.Advance(h.feedDelay + pollOverlap + 2*time.Second)
			h.AssertDriveFile("shared.md", "s-blur")
			h.AssertVaultFile(b, "shared.md", "s-blur")

			for _, p := range h.Traffic("A", "PatchAppProperties") {
				if v, ok := p.PatchProps[a.selfKey]; ok && v == nil {
					t.Fatalf("tab leave / desktop blur unexpectedly cleared %s: %+v", a.selfKey, p)
				}
			}
		})
	})
}

func TestLiveE2ELeaseRenewalExpiryPruneAndClobber(t *testing.T) {
	t.Run("renewal, view-switch reset, abrupt offline expiry, prune at 10m, and reconnect recovery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"a.md": "a0", "a2.md": "a2", "b.md": "b0", "c.md": "c0"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"a.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"b.md"}},
					{Name: "C", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"c.md"}},
				},
			})
			a, b, c := h.Client("A"), h.Client("B"), h.Client("C")
			h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)
			h.AssertTier(a, settings.PeerModePeer, 30, 15, 30)
			h.AssertTier(b, settings.PeerModePeer, 30, 15, 30)
			h.AssertTier(c, settings.PeerModePeer, 30, 15, 30)

			// View switch to a distinct file resets T_renew on A without overlapping B or C.
			beforeSwitch := h.Count("A", "PatchAppProperties")
			h.SetOpenViews(a, "a2.md")
			h.Advance(tViewDebounce + 1*time.Second)
			afterSwitch := h.Count("A", "PatchAppProperties")
			if afterSwitch <= beforeSwitch {
				t.Fatalf("expected A view-switch PATCH after T_view_debounce")
			}
			// Cut C abruptly (no nil clear written).
			cutAt := h.Now()
			h.CutNetwork(c)

			// Wait 4m40s (< T_lease=5m): C must still be fresh and unpruned.
			h.Advance(4*time.Minute + 40*time.Second)
			if _, ok := h.rootAppProps()[c.selfKey]; !ok {
				t.Fatalf("vsp_C pruned before T_prune at t=%v", h.Now()-cutAt)
			}
			h.AssertTier(a, settings.PeerModePeer, 30, 15, 30)

			// Hide B; at +5m15s (> T_lease, < T_prune), A drops to Alone (60s) and vsp_C is NOT pruned yet.
			h.SetVisible(b, false)
			h.Advance(35 * time.Second)
			h.AssertTier(a, settings.PeerModeAlone, 60, 60, 300)
			if _, ok := h.rootAppProps()[c.selfKey]; !ok {
				t.Fatalf("vsp_C pruned prematurely at %v (< T_prune=10m)", h.Now()-cutAt)
			}

			// Advance past T_prune + T_renew + margin: A's next renewal atomically prunes vsp_C.
			h.Advance(5*time.Minute + tRenew + 5*time.Second)
			if _, ok := h.rootAppProps()[c.selfKey]; ok {
				t.Fatalf("expected A renewal to prune stale vsp_C after T_prune=10m")
			}

			// Restore C's network: C recovers, re-writes vsp_C, and A & C re-enter Peer.
			h.RestoreNetwork(c)
			h.Advance(pollPeer + tRenew + h.feedDelay + 5*time.Second)
			if _, ok := h.rootAppProps()[c.selfKey]; !ok {
				t.Fatalf("C did not restore vsp_C after reconnecting")
			}
			h.AssertTier(a, settings.PeerModePeer, 30, 15, 30)
			h.AssertTier(c, settings.PeerModePeer, 30, 15, 30)
		})
	})

	t.Run("online clobber triggers jittered re-PATCH between 1s and 2s", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"a.md": "a0", "c.md": "c0"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"a.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: false},
					{Name: "C", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"c.md"}},
				},
			})
			c := h.Client("C")
			h.Advance(h.feedDelay + pollPeer + 2*time.Second)

			// Simulate a higher-version root update removing C's presence key.
			patchesBefore := h.Count("C", "PatchAppProperties")
			if _, err := h.drive.PatchAppProperties(h.ctx, h.drive.rootID, map[string]*string{c.selfKey: nil}); err != nil {
				t.Fatalf("simulate clobber: %v", err)
			}
			// Wait until C polls and observes the clobber.
			h.Advance(h.feedDelay + pollPeer + 2*time.Second)
			if h.Count("C", "PatchAppProperties") <= patchesBefore {
				// One more jitter window.
				h.Advance(clobberJitterHi + time.Second)
			}
			if _, ok := h.rootAppProps()[c.selfKey]; !ok {
				t.Fatalf("C did not recover from clobber by re-PATCHing %s", c.selfKey)
			}
		})
	})

	t.Run("active presence PATCH cancels pending clobber timer without redundant follow-up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"a.md": "a0"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"a.md"}},
				},
			})
			a := h.Client("A")
			h.Advance(h.feedDelay + 2*time.Second)

			// Advance until 500ms before T_renew fires, then simulate a clobber so
			// clobberTimer (1-2s jitter) is armed when T_renew completes.
			h.Advance(tRenew - h.Now() - 500*time.Millisecond)
			clobbered, err := h.drive.PatchAppProperties(h.ctx, h.drive.rootID, map[string]*string{a.selfKey: nil})
			if err != nil {
				t.Fatalf("simulate clobber: %v", err)
			}
			a.eng.observeSyncRootPresence(clobbered.Version, clobbered.AppProperties)
			synctest.Wait()

			// T_renew fires at +500ms, completing an active PATCH before clobberTimer (1-2s) elapses.
			beforePatch := h.Count("A", "PatchAppProperties")
			h.Advance(500 * time.Millisecond)

			afterPatch := h.Count("A", "PatchAppProperties")
			if afterPatch != beforePatch+1 {
				t.Fatalf("expected 1 active renewal PATCH, got %d -> %d", beforePatch, afterPatch)
			}

			// Advance past clobberJitterHi + 5s: the cancelled clobberTimer must NOT fire.
			h.Advance(clobberJitterHi + 5*time.Second)
			if got := h.Count("A", "PatchAppProperties"); got != afterPatch {
				t.Fatalf("stale clobberTimer emitted redundant PATCH: count %d -> %d", afterPatch, got)
			}
		})
	})
}

func TestLiveE2EHoldsAndThreeClientConvergence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		initial := "line1\nline2\nline3\nline4\nline5\n"
		h := newLiveHarness(t, liveHarnessOpts{
			SeedDrive: map[string]string{"shared.md": initial},
			Clients: []liveClientSpec{
				{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
				{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
				{Name: "C", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
			},
		})
		a, b, c := h.Client("A"), h.Client("B"), h.Client("C")
		h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)
		h.AssertTier(a, settings.PeerModeOverlap, 10, 10, 15)

		// Pause B: zero Drive calls and zero nil clear while paused; lease expires naturally at 5m.
		h.SetPaused(b, true)
		pauseAt := h.Now()
		h.Advance(tLease + 30*time.Second)
		if got := h.CountSince(pauseAt, "B", ""); got != 0 {
			t.Fatalf("paused B made %d Drive calls, want 0", got)
		}
		for _, p := range h.TrafficSince(pauseAt, "B", "PatchAppProperties") {
			if v, ok := p.PatchProps[b.selfKey]; ok && v == nil {
				t.Fatalf("paused B unexpectedly sent nil clear")
			}
		}

		// Hide C and make a local edit held under Option B.
		h.SetVisible(c, false)
		h.Edit(c, "c-note.md", "from hidden C\n")
		h.Advance(h.feedDelay + pollOverlap + 2*time.Second)
		h.AssertDriveMissing("c-note.md")
		h.AssertTier(a, settings.PeerModeAlone, 60, 60, 300)

		// Resume B -> A & B re-enter Overlap and make concurrent non-overlapping edits (no manual flush).
		h.SetPaused(b, false)
		h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)
		h.AssertTier(a, settings.PeerModeOverlap, 10, 10, 15)
		h.AssertTier(b, settings.PeerModeOverlap, 10, 10, 15)

		h.Edit(a, "shared.md", "line1-from-A\nline2\nline3\nline4\nline5\n")
		h.Edit(b, "shared.md", "line1\nline2\nline3\nline4\nline5-from-B\n")
		h.Advance(quietOverlap + h.feedDelay + pollOverlap + 15*time.Second)

		// Wake C -> pulls merged shared.md, uploads c-note.md, and all 3 converge.
		h.SetVisible(c, true)
		h.Advance(tOneAndDone + quietOverlap + h.feedDelay + pollOverlap + 15*time.Second)

		h.AssertConverged("line1-from-A", "line5-from-B", "from hidden C")
	})
}
