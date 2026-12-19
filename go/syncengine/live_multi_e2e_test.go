package syncengine

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

func TestLiveMultiE2ELateJoinInitialSyncPolicies(t *testing.T) {
	t.Run("merge policy with live Overlap peers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{
					"shared.md":    "s0\n",
					"peer-edit.md": "p0\n",
				},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
				},
			})
			a, b := h.Client("A"), h.Client("B")
			h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)
			h.AssertTier(a, settings.PeerModeOverlap, 10, 10, 15)
			h.AssertTier(b, settings.PeerModeOverlap, 10, 10, 15)

			joinAt := h.Now()
			c := h.AddClient(liveClientSpec{
				Name:             "C",
				PreSyncWithDrive: false,
				LocalFiles: map[string]string{
					"shared.md":     "s0\n",
					"local-only.md": "from-C\n",
				},
				Visible:   true,
				OpenViews: []string{"shared.md"},
			})
			h.Advance(2 * time.Second)
			if !c.eng.GetStatusSnapshot().AwaitingInitialSync {
				t.Fatalf("expected late-joining C to await initial sync confirmation")
			}
			for _, op := range []string{"CreateFile", "UpdateFile", "DownloadFile"} {
				if got := h.CountSince(joinAt, "C", op); got != 0 {
					t.Fatalf("expected 0 %s calls from C while awaiting initial sync, got %d", op, got)
				}
			}

			// Confirm merge on C while A concurrently edits peer-edit.md.
			if err := h.ConfirmInitialSync(c, settings.ConfirmInitialSyncRequest{
				Policy: syncstate.InitialPolicyMerge,
			}); err != nil {
				t.Fatalf("ConfirmInitialSync(merge): %v", err)
			}
			h.Edit(a, "peer-edit.md", "p1-from-A\n")

			h.Advance(quietOverlap + h.feedDelay + pollOverlap + 15*time.Second)
			if sess := c.eng.cache.Session(); sess.State != syncstate.SessionStateDone {
				t.Fatalf("expected C session=done, got %q", sess.State)
			}
			h.AssertConverged("s0", "from-C", "p1-from-A")
			h.AssertTier(a, settings.PeerModeOverlap, 10, 10, 15)
			h.AssertTier(b, settings.PeerModeOverlap, 10, 10, 15)
			h.AssertTier(c, settings.PeerModeOverlap, 10, 10, 15)
		})
	})

	t.Run("preferDrive with DeleteUnmatched, postStartLocal edit, and mid-scan interactive open", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{
					"overwrite-me.md": "drive-ver\n",
					"post-start.md":   "line1\nline2\nline3\n",
					"open-me.md":      "drive-open\n",
				},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"overwrite-me.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"overwrite-me.md"}},
				},
			})
			h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)

			c := h.AddClient(liveClientSpec{
				Name:             "C",
				PreSyncWithDrive: false,
				LocalFiles: map[string]string{
					"overwrite-me.md":    "stale-local\n",
					"post-start.md":      "line1\nline2\nline3\n",
					"open-me.md":         "local-open\n",
					"unmatched-local.md": "trash-me\n",
				},
				Visible: true,
			})
			h.Advance(2 * time.Second)
			if !c.eng.GetStatusSnapshot().AwaitingInitialSync {
				t.Fatalf("expected C to await initial sync")
			}

			var lockMu sync.Mutex
			var lockedOpenMe bool
			c.vault.mu.Lock()
			c.vault.onLock = func(relPath string, enter bool) {
				if enter && relPath == "open-me.md" {
					lockMu.Lock()
					lockedOpenMe = true
					lockMu.Unlock()
				}
			}
			c.vault.mu.Unlock()

			// Fire post-start edit and interactive open once C's initial Full Scan enters ListChildren.
			var hookOnce sync.Once
			var hookErr atomic.Value
			h.drive.SetOnListChildren(func(string) {
				if c.eng.cache.Session().State != syncstate.SessionStateRunning {
					return
				}
				hookOnce.Do(func() {
					mtime := h.nextMtimeMs(c)
					content := "line1\nline2\nline3-post-start\n"
					c.vault.SetFile("post-start.md", content, mtime)
					if err := c.eng.OnVaultEvent(h.ctx, settings.VaultEventPayload{
						Kind:    "modify",
						Path:    "post-start.md",
						Size:    int64(len(content)),
						MTimeMs: mtime,
					}); err != nil {
						hookErr.Store(err)
						return
					}
					c.eng.TriggerEventSync(h.ctx, "open", "open-me.md")
				})
			})
			defer h.drive.SetOnListChildren(nil)

			if err := h.ConfirmInitialSync(c, settings.ConfirmInitialSyncRequest{
				Policy:          syncstate.InitialPolicyPreferDrive,
				DeleteUnmatched: true,
			}); err != nil {
				t.Fatalf("ConfirmInitialSync(preferDrive): %v", err)
			}

			h.Advance(quietPeer + h.feedDelay + pollPeer + 20*time.Second)
			if v := hookErr.Load(); v != nil {
				t.Fatalf("mid-scan hook error: %v", v)
			}
			if sess := c.eng.cache.Session(); sess.State != syncstate.SessionStateDone {
				t.Fatalf("expected C session=done, got %q", sess.State)
			}
			lockMu.Lock()
			gotLock := lockedOpenMe
			lockMu.Unlock()
			if !gotLock {
				t.Fatalf("expected interactive open on open-me.md to acquire WithOpenFileLock")
			}

			h.AssertVaultFile(c, "overwrite-me.md", "drive-ver\n")
			h.AssertVaultFile(c, "open-me.md", "drive-open\n")
			h.AssertVaultMissing(c, "unmatched-local.md")
			h.AssertDriveMissing("unmatched-local.md")

			// postStartLocal prevents preferDrive from overwriting C's edit and
			// falls back to merge; with LastSynced==nil, 2-way merge keeps both
			// versions inside conflict markers.
			postLocal, ok := c.vault.GetText("post-start.md")
			if !ok || !strings.Contains(postLocal, "line3-post-start") {
				t.Fatalf("expected C post-start.md to preserve line3-post-start, ok=%v got=%q", ok, postLocal)
			}
			driveFiles, _ := h.drive.LiveTree()
			if !strings.Contains(driveFiles["post-start.md"], "line3-post-start") {
				t.Fatalf("expected Drive post-start.md to preserve line3-post-start, got=%q", driveFiles["post-start.md"])
			}
			var postKind string
			for _, item := range c.eng.ListConflicts() {
				if item.Path == "post-start.md" {
					postKind = item.Kind
				}
			}
			if postKind != syncstate.ConflictMarkers {
				t.Fatalf("expected C post-start.md conflict kind=%q, got %q", syncstate.ConflictMarkers, postKind)
			}
			h.Edit(c, "post-start.md", "line1\nline2\nline3-post-start\n")
			if err := c.eng.ClearMarkerConflict(h.ctx, "post-start.md"); err != nil {
				t.Fatalf("ClearMarkerConflict(post-start.md): %v", err)
			}
			h.Advance(quietPeer + h.feedDelay + pollPeer + 10*time.Second)
			h.AssertDriveFile("post-start.md", "line1\nline2\nline3-post-start\n")
			h.AssertConverged("drive-ver", "drive-open", "line3-post-start")
		})
	})

	t.Run("preferLocal with DeleteUnmatched", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{
					"shared.md":     "drive-old\n",
					"drive-only.md": "remove-me\n",
				},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
				},
			})
			h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)

			c := h.AddClient(liveClientSpec{
				Name:             "C",
				PreSyncWithDrive: false,
				LocalFiles: map[string]string{
					"shared.md": "local-wins\n",
					"c-new.md":  "from-C\n",
				},
				Visible: true,
			})
			h.Advance(2 * time.Second)
			if err := h.ConfirmInitialSync(c, settings.ConfirmInitialSyncRequest{
				Policy:          syncstate.InitialPolicyPreferLocal,
				DeleteUnmatched: true,
			}); err != nil {
				t.Fatalf("ConfirmInitialSync(preferLocal): %v", err)
			}

			h.Advance(quietPeer + h.feedDelay + pollPeer + 20*time.Second)
			if sess := c.eng.cache.Session(); sess.State != syncstate.SessionStateDone {
				t.Fatalf("expected C session=done, got %q", sess.State)
			}
			h.AssertDriveMissing("drive-only.md")
			h.AssertDriveFile("shared.md", "local-wins\n")
			h.AssertDriveFile("c-new.md", "from-C\n")
			h.AssertConverged("local-wins", "from-C")
		})
	})
}

func TestLiveMultiE2ERenamesFolderMovesAndEmptyFolderCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newLiveHarness(t, liveHarnessOpts{
			SeedDrive: map[string]string{
				"Docs/note.md": "v1\n",
				"Sub/last.md":  "bye\n",
				"dirty.md":     "d0\n",
			},
			Clients: []liveClientSpec{
				{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"Docs/note.md"}},
				{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"Docs/note.md"}},
				{Name: "C", PreSyncWithDrive: true, Visible: false},
			},
		})
		a, b, c := h.Client("A"), h.Client("B"), h.Client("C")
		h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)
		h.AssertTier(a, settings.PeerModeOverlap, 10, 10, 15)
		h.AssertTier(b, settings.PeerModeOverlap, 10, 10, 15)

		// Dirty rename (EditPending): edit still in hold-down reaches Drive under new name.
		h.Edit(a, "dirty.md", "d1-dirty\n")
		h.Rename(a, "dirty.md", "renamed.md")
		h.Advance(h.feedDelay + pollOverlap + 5*time.Second)
		h.AssertDriveFile("renamed.md", "d1-dirty\n")
		h.AssertDriveMissing("dirty.md")
		h.AssertVaultFile(b, "renamed.md", "d1-dirty\n")
		h.AssertVaultMissing(b, "dirty.md")

		// Folder rename preserves Drive file ID (and therefore ViewHash & Overlap without view-change PATCH).
		origID := h.drive.fileNamed(t, "note.md").ID
		aPatchesBefore := h.Count("A", "PatchAppProperties")
		bPatchesBefore := h.Count("B", "PatchAppProperties")

		h.RenameFolder(a, "Docs", "Archive")
		h.SetOpenViews(a, "Archive/note.md")
		h.Advance(h.feedDelay + pollOverlap + 3*time.Second)

		if gotID := h.drive.fileNamed(t, "note.md").ID; gotID != origID {
			t.Fatalf("folder rename changed note.md Drive ID: got %s, want %s", gotID, origID)
		}
		h.AssertVaultFile(b, "Archive/note.md", "v1\n")
		h.AssertVaultMissing(b, "Docs/note.md")
		h.SetOpenViews(b, "Archive/note.md")
		h.Advance(tViewDebounce + 2*time.Second)

		h.AssertTier(a, settings.PeerModeOverlap, 10, 10, 15)
		h.AssertTier(b, settings.PeerModeOverlap, 10, 10, 15)
		if got := h.Count("A", "PatchAppProperties"); got != aPatchesBefore {
			t.Fatalf("A emitted unexpected presence PATCH (%d -> %d) after ID-preserving folder rename", aPatchesBefore, got)
		}
		if got := h.Count("B", "PatchAppProperties"); got != bPatchesBefore {
			t.Fatalf("B emitted unexpected presence PATCH (%d -> %d) after ID-preserving folder rename", bPatchesBefore, got)
		}

		// Empty folder cleanup (TaskTrashEmptyFolder): deleting last file in Sub trashes Sub folder on Drive.
		h.Delete(a, "Sub/last.md")
		h.Advance(renameCorrelateDelay + h.feedDelay + pollOverlap + 5*time.Second)
		h.AssertDriveMissing("Sub/last.md")
		h.AssertVaultMissing(b, "Sub/last.md")
		h.drive.mu.Lock()
		var liveSubFolders int
		for _, n := range h.drive.nodes {
			if n.file.MimeType == gdrive.FolderMimeType && n.file.Name == "Sub" && !n.file.Trashed {
				liveSubFolders++
			}
		}
		h.drive.mu.Unlock()
		if liveSubFolders != 0 {
			t.Fatalf("expected Drive folder Sub to be trashed when empty, found %d live", liveSubFolders)
		}

		// C wakes from hidden via long-absence ReturnToForeground and converges.
		h.ReturnToForeground(c, true)
		h.Advance(h.feedDelay + pollOverlap + 10*time.Second)
		h.AssertVaultMissing(c, "Sub/last.md")
		h.AssertVaultMissing(c, "dirty.md")
		h.AssertVaultMissing(c, "Docs/note.md")
		h.AssertConverged("d1-dirty", "v1")
	})
}

func TestLiveMultiE2EConflictsLostWriteAndManualResolution(t *testing.T) {
	t.Run("C3 lost-write race inside feedDelay window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{
					"shared.md": "1\n2\n3\n4\n5\n",
					"other.md":  "o0\n",
				},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
					{Name: "C", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"other.md"}},
				},
			})
			a, b := h.Client("A"), h.Client("B")
			h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)
			h.AssertTier(a, settings.PeerModeOverlap, 10, 10, 15)
			h.AssertTier(b, settings.PeerModeOverlap, 10, 10, 15)

			targetID := h.drive.fileNamed(t, "shared.md").ID
			bEntered := make(chan struct{})
			bProceed := make(chan struct{})
			var gateOnce sync.Once
			h.drive.SetBeforeUpdateHook(func(fileID string) {
				if fileID != targetID {
					return
				}
				gateOnce.Do(func() {
					close(bEntered)
					<-bProceed
				})
			})
			defer h.drive.SetBeforeUpdateHook(nil)

			updatesBefore := h.Count("", "UpdateFile")
			// Trigger B's edit and let its quiet timer fire so B blocks inside UpdateFile.
			h.Edit(b, "shared.md", "1\n2\n3\n4\n5-B\n")
			h.Advance(quietOverlap + time.Second)
			select {
			case <-bEntered:
			default:
				t.Fatalf("expected B to enter UpdateFile for shared.md")
			}

			// Clear hook so A's upload lands first, then release B to overwrite A's edit.
			h.drive.SetBeforeUpdateHook(nil)
			h.Edit(a, "shared.md", "1-A\n2\n3\n4\n5\n")
			h.FlushPending(a, false)
			close(bProceed)
			synctest.Wait()

			h.Advance(h.feedDelay + pollOverlap + pollPeer + 15*time.Second)

			foundLog := false
			for _, entry := range a.eng.GetLogs(settings.LogDebug) {
				if strings.Contains(entry.Message, "replaced this device's edit") {
					foundLog = true
					break
				}
			}
			if !foundLog {
				t.Fatalf("expected A to log lost-write detection ('replaced this device's edit')")
			}
			totalUpdates := h.Count("", "UpdateFile") - updatesBefore
			if totalUpdates > 4 {
				t.Fatalf("expected bounded UpdateFile calls (<= 4) for C3 recovery, got %d", totalUpdates)
			}
			h.AssertConverged("1-A", "5-B")
		})
	})

	t.Run("C16 marker conflict and C2 binary conflict manual resolution across 3 clients", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := settings.DefaultSettings()
			cfg.SyncResolution = []string{settings.ResolutionMerge, settings.ResolutionManual}
			h := newLiveHarness(t, liveHarnessOpts{
				Settings: &cfg,
				SeedDrive: map[string]string{
					"note.md": "alpha\n",
					"img.png": "\x89PNG\r\n\x1a\n\x00PNG-0",
				},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"note.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"note.md"}},
					{Name: "C", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"note.md"}},
				},
			})
			a, b, c := h.Client("A"), h.Client("B"), h.Client("C")
			h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)

			// Diverge A offline against B online.
			h.CutNetwork(a)
			h.Edit(a, "note.md", "alpha-A\n")
			h.Edit(a, "img.png", "\x89PNG\r\n\x1a\n\x00PNG-A")
			h.Edit(b, "note.md", "alpha-B\n")
			h.Edit(b, "img.png", "\x89PNG\r\n\x1a\n\x00PNG-B")
			h.Advance(quietOverlap + h.feedDelay + pollOverlap + 10*time.Second)
			h.AssertVaultFile(c, "note.md", "alpha-B\n")
			h.AssertVaultFile(c, "img.png", "\x89PNG\r\n\x1a\n\x00PNG-B")

			// Reconnect A: note.md merges to ConflictMarkers on all 3; img.png holds ConflictVersions on A.
			h.RestoreNetwork(a)
			h.Advance(quietOverlap + h.feedDelay + pollOverlap + 15*time.Second)

			for _, cli := range []*liveClient{a, b, c} {
				txt, ok := cli.vault.GetText("note.md")
				if !ok || !strings.Contains(txt, "alpha-A") || !strings.Contains(txt, "alpha-B") {
					t.Fatalf("%s note.md missing expected conflict markers: ok=%v got=%q", cli.name, ok, txt)
				}
				var markerKind string
				for _, item := range cli.eng.ListConflicts() {
					if item.Path == "note.md" {
						markerKind = item.Kind
					}
				}
				if markerKind != syncstate.ConflictMarkers {
					t.Fatalf("%s note.md conflict kind=%q, want %q", cli.name, markerKind, syncstate.ConflictMarkers)
				}
			}

			var imgKind string
			for _, item := range a.eng.ListConflicts() {
				if item.Path == "img.png" {
					imgKind = item.Kind
				}
			}
			if imgKind != syncstate.ConflictVersions {
				t.Fatalf("A img.png conflict kind=%q, want %q", imgKind, syncstate.ConflictVersions)
			}
			for _, src := range []string{"local", "drive"} {
				preview, err := a.eng.GetConflictContent(h.ctx, settings.GetConflictContentRequest{
					Path:   "img.png",
					Source: src,
				})
				if err != nil {
					t.Fatalf("GetConflictContent(img.png, %s): %v", src, err)
				}
				if !preview.IsBinary {
					t.Fatalf("GetConflictContent(img.png, %s): expected IsBinary=true", src)
				}
			}

			// Resolve both conflicts on A and verify propagation to B & C.
			h.Edit(a, "note.md", "alpha-resolved\n")
			if err := a.eng.ClearMarkerConflict(h.ctx, "note.md"); err != nil {
				t.Fatalf("ClearMarkerConflict: %v", err)
			}
			if err := a.eng.ResolveVersionConflict(h.ctx, settings.ResolveVersionConflictRequest{
				Path:   "img.png",
				Winner: "local",
			}); err != nil {
				t.Fatalf("ResolveVersionConflict(img.png): %v", err)
			}
			h.Advance(quietOverlap + h.feedDelay + pollOverlap + 15*time.Second)

			for _, cli := range []*liveClient{a, b, c} {
				if conflicts := cli.eng.ListConflicts(); len(conflicts) != 0 {
					t.Fatalf("%s still has conflicts after resolution: %+v", cli.name, conflicts)
				}
			}
			h.AssertConverged("alpha-resolved", "PNG-A")
		})
	})

	t.Run("C6 edit-vs-trash and C11 folder-trash with Drive untrash recovery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{
					"c6.md":         "v1\n",
					"Folder/c11.md": "f1\n",
				},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"c6.md"}},
					{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"Folder/c11.md"}},
					{Name: "C", PreSyncWithDrive: true, Visible: true},
				},
			})
			a, b, c := h.Client("A"), h.Client("B"), h.Client("C")
			h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)

			// C6: A edits c6.md, then a stale-base trash lands on Drive.
			c6Orig := h.drive.fileNamed(t, "c6.md")
			h.Edit(a, "c6.md", "v2-A\n")
			h.FlushPending(a, false)
			if err := h.drive.TrashFile(h.ctx, c6Orig.ID, syncstate.Stamp{
				Client: "stale-peer",
				Base:   c6Orig.HeadRevisionID,
			}); err != nil {
				t.Fatalf("stale TrashFile: %v", err)
			}
			h.Advance(h.feedDelay + pollPeer + 10*time.Second)

			h.AssertVaultFile(a, "c6.md", "v2-A\n")
			var c6Kind string
			for _, item := range a.eng.ListConflicts() {
				if item.Path == "c6.md" {
					c6Kind = item.Kind
				}
			}
			if c6Kind != syncstate.ConflictMissing {
				t.Fatalf("expected A c6.md conflict=%q, got %q", syncstate.ConflictMissing, c6Kind)
			}
			if err := a.eng.ResolveVersionConflict(h.ctx, settings.ResolveVersionConflictRequest{
				Path:   "c6.md",
				Winner: "local",
			}); err != nil {
				t.Fatalf("ResolveVersionConflict(c6.md): %v", err)
			}
			h.Advance(h.feedDelay + pollPeer + 10*time.Second)
			for _, cli := range []*liveClient{a, b, c} {
				h.AssertVaultFile(cli, "c6.md", "v2-A\n")
				if len(cli.eng.ListConflicts()) != 0 {
					t.Fatalf("%s has unexpected conflict after C6 resolve: %+v", cli.name, cli.eng.ListConflicts())
				}
			}

			// C11 + Drive untrash recovery.
			folderID := h.drive.GetFoldersByName(t, "Folder")
			h.CutNetwork(b)
			h.Edit(b, "Folder/c11.md", "f2-B\n")
			h.drive.SetTrashed(folderID, true)
			h.Advance(h.feedDelay + pollPeer + 10*time.Second)
			h.AssertVaultMissing(a, "Folder/c11.md")
			h.AssertVaultMissing(c, "Folder/c11.md")

			h.RestoreNetwork(b)
			h.Advance(quietPeer + h.feedDelay + pollPeer + 10*time.Second)
			h.AssertVaultFile(b, "Folder/c11.md", "f2-B\n")
			var c11Kind string
			for _, item := range b.eng.ListConflicts() {
				if item.Path == "Folder/c11.md" {
					c11Kind = item.Kind
				}
			}
			if c11Kind != syncstate.ConflictMissing {
				t.Fatalf("expected B Folder/c11.md conflict=%q, got %q", syncstate.ConflictMissing, c11Kind)
			}

			// Untrash Folder on Drive: B auto-recovers, clears ConflictMissing, and pushes f2-B.
			h.drive.SetTrashed(folderID, false)
			h.Advance(quietPeer + h.feedDelay + pollPeer + 15*time.Second)
			if len(b.eng.ListConflicts()) != 0 {
				t.Fatalf("expected B conflicts cleared after Drive untrash of Folder, got %+v", b.eng.ListConflicts())
			}
			h.AssertConverged("v2-A", "f2-B")
		})
	})
}

func TestLiveMultiE2ELongAbsenceDrainGatePullBeforePush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newLiveHarness(t, liveHarnessOpts{
			SeedDrive: map[string]string{
				"Docs/move-me.md": "m0\n",
				"other.md":        "1\n2\n3\n4\n5\n",
			},
			Clients: []liveClientSpec{
				{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"other.md"}},
				{Name: "B", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"Docs/move-me.md"}},
				{Name: "C", PreSyncWithDrive: true, Visible: true},
			},
		})
		a, b, c := h.Client("A"), h.Client("B"), h.Client("C")
		h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)

		// Take C offline and hidden.
		h.SetVisible(c, false)
		h.CutNetwork(c)

		// While C is away, A reorganizes Docs -> Reorg, B edits the moved file, A edits other.md.
		h.RenameFolder(a, "Docs", "Reorg")
		h.Advance(h.feedDelay + pollPeer + 5*time.Second)
		h.AssertVaultFile(b, "Reorg/move-me.md", "m0\n")
		h.Edit(b, "Reorg/move-me.md", "m0\nfrom-B\n")
		h.Edit(a, "other.md", "1-A\n2\n3\n4\n5\n")
		h.Advance(quietPeer + h.feedDelay + pollPeer + 10*time.Second)

		// Simulate offline edits in C's vault without firing live OnVaultEvent.
		mtime := h.nextMtimeMs(c)
		c.vault.SetFile("other.md", "1\n2\n3\n4\n5-C\n", mtime)
		c.vault.SetFile("c-offline.md", "offline-note\n", mtime)

		wakeAt := h.Now()
		h.RestoreNetwork(c)
		h.ReturnToForeground(c, true)
		h.Advance(quietPeer + h.feedDelay + pollOverlap + pollPeer + 15*time.Second)

		// Drain gate invariant: C's first ListChanges must precede its first CreateFile/UpdateFile.
		calls := h.TrafficSince(wakeAt, "C", "")
		firstPollIdx := -1
		firstPushIdx := -1
		for i, call := range calls {
			if firstPollIdx == -1 && call.Op == "ListChanges" {
				firstPollIdx = i
			}
			if firstPushIdx == -1 && (call.Op == "CreateFile" || call.Op == "UpdateFile") {
				firstPushIdx = i
			}
		}
		if firstPollIdx == -1 {
			t.Fatalf("expected C to call ListChanges after ReturnToForeground(true)")
		}
		if firstPushIdx != -1 && firstPushIdx < firstPollIdx {
			t.Fatalf("drain gate violated: C pushed (%s at idx %d) before polling (ListChanges at idx %d)",
				calls[firstPushIdx].Op, firstPushIdx, firstPollIdx)
		}

		// No files must have been recreated under Docs/ on Drive (handleLocalFolderRename
		// moves child files without trashing the emptied Docs folder itself).
		h.AssertDriveMissing("Docs/move-me.md")
		files, _ := h.drive.LiveTree()
		for p := range files {
			if strings.HasPrefix(p, "Docs/") {
				t.Fatalf("expected no live files recreated under Docs/ on Drive, found %q", p)
			}
		}
		h.AssertConverged("1-A", "5-C", "m0\nfrom-B", "offline-note")
	})
}

func TestLiveMultiE2ERapidChurnAndPresenceCapStress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const numNotes = 15
		seed := make(map[string]string, numNotes)
		for i := range numNotes {
			seed[fmt.Sprintf("n%02d.md", i)] = "L1\nL2\nL3\nL4\nL5\nL6\nL7\nL8\nL9\n"
		}
		h := newLiveHarness(t, liveHarnessOpts{
			SeedDrive: seed,
			Clients: []liveClientSpec{
				{Name: "A", PreSyncWithDrive: true, Visible: false},
				{Name: "B", PreSyncWithDrive: true, Visible: false},
				{Name: "C", PreSyncWithDrive: true, Visible: false},
			},
		})
		a, b, c := h.Client("A"), h.Client("B"), h.Client("C")

		// Seed 27 stale vsp_* keys (3 > tPrune, 24 aged 6m..8m) so A+B+C reaches Drive's 30-key cap.
		nowSec := time.Now().Unix()
		stale := make(map[string]string, 27)
		for i := range 3 {
			stale[fmt.Sprintf("vsp_dead%04d", i)] = encodePresenceValue(nowSec-int64(12*60+i*10), []string{"aaaaaa"})
		}
		for i := range 24 {
			ageSec := int64(6*60 + (i%3)*60 + i)
			stale[fmt.Sprintf("vsp_old%05d", i)] = encodePresenceValue(nowSec-ageSec, []string{"bbbbbb"})
		}
		h.drive.SeedRootAppProps(stale)

		// Wake A, B, C sequentially; initial PATCHes must all succeed with zero HTTP 403 errors.
		h.SetVisible(a, true)
		h.SetVisible(b, true)
		h.SetVisible(c, true)
		h.Advance(h.feedDelay + 2*time.Second)

		// Rapid 20-virtual-minute churn: switch views every 2.5s and periodically edit lines 1/5/9.
		latestA := make([]string, numNotes)
		latestB := make([]string, numNotes)
		latestC := make([]string, numNotes)
		for i := range numNotes {
			latestA[i], latestB[i], latestC[i] = "L1", "L5", "L9"
		}
		applyEdit := func(cli *liveClient, idx int, lineTag string, val string) {
			name := fmt.Sprintf("n%02d.md", idx)
			cur, ok := cli.vault.GetText(name)
			if !ok {
				return
			}
			lines := strings.Split(strings.TrimSuffix(cur, "\n"), "\n")
			if len(lines) < 9 {
				return
			}
			switch lineTag {
			case "A":
				lines[0] = val
				latestA[idx] = val
			case "B":
				lines[4] = val
				latestB[idx] = val
			case "C":
				lines[8] = val
				latestC[idx] = val
			}
			h.Edit(cli, name, strings.Join(lines, "\n")+"\n")
		}

		sawPrunedBelowCap := false
		steps := int((20 * time.Minute) / (2500 * time.Millisecond))
		for step := range steps {
			h.SetOpenViews(a, fmt.Sprintf("n%02d.md", step%numNotes))
			h.SetOpenViews(b, fmt.Sprintf("n%02d.md", (step+5)%numNotes))
			h.SetOpenViews(c, fmt.Sprintf("n%02d.md", (step+10)%numNotes))

			if step > 0 && step%48 == 0 { // every 2 minutes: non-overlapping line edits
				idx := (step / 48) % numNotes
				applyEdit(a, idx, "A", fmt.Sprintf("L1-A-%d", step))
				applyEdit(b, idx, "B", fmt.Sprintf("L5-B-%d", step))
				applyEdit(c, idx, "C", fmt.Sprintf("L9-C-%d", step))
			}

			h.Advance(2500 * time.Millisecond)
			if !sawPrunedBelowCap && len(h.rootAppProps()) < presencePruneKeyCap {
				sawPrunedBelowCap = true
			}
		}

		if !sawPrunedBelowCap {
			t.Fatalf("expected atomic pruning to drop root appProperties below %d during churn, current=%d",
				presencePruneKeyCap, len(h.rootAppProps()))
		}
		for _, call := range h.Traffic("", "PatchAppProperties") {
			if call.Err != nil {
				t.Fatalf("unexpected PatchAppProperties error by %s at t=%v: %v", call.Client, call.At, call.Err)
			}
		}

		// Stop all churn and settle for 2m.
		h.Advance(2 * time.Minute)
		if props := h.rootAppProps(); len(props) != 3 {
			t.Fatalf("expected exactly 3 live presence keys after settle, got %d: %v", len(props), slices.Sorted(maps.Keys(props)))
		}

		var keep []string
		for i := range numNotes {
			if latestA[i] != "L1" {
				keep = append(keep, latestA[i])
			}
			if latestB[i] != "L5" {
				keep = append(keep, latestB[i])
			}
			if latestC[i] != "L9" {
				keep = append(keep, latestC[i])
			}
		}
		h.AssertConverged(keep...)

		// Quiet 5-minute steady window: zero Drive file mutations ("no ping-pong / no storms").
		quietStart := h.Now()
		h.Advance(5 * time.Minute)
		for _, op := range []string{"CreateFile", "UpdateFile", "MoveRenameFile", "TrashFile"} {
			if got := h.CountSince(quietStart, "", op); got != 0 {
				t.Fatalf("expected 0 %s calls during 5m quiet window, got %d", op, got)
			}
		}
	})
}
