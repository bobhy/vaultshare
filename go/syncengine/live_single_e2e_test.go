package syncengine

import (
	"errors"
	"fmt"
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

func TestLiveSingleE2ERestartPagedBatchAndPersistedRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newLiveHarness(t, liveHarnessOpts{
			SeedDrive: map[string]string{
				"f1.md": "v0-1",
				"f2.md": "v0-2",
				"f3.md": "v0-3",
				"f4.md": "v0-4",
			},
			Clients: []liveClientSpec{
				{Name: "A", PreSyncWithDrive: true, Visible: true},
			},
		})
		a := h.Client("A")
		h.Advance(h.feedDelay + 2*time.Second)

		h.drive.SetFeedPageSize(2)
		f1 := h.drive.fileNamed(t, "f1.md")
		f2 := h.drive.fileNamed(t, "f2.md")
		f3 := h.drive.fileNamed(t, "f3.md")
		f4 := h.drive.fileNamed(t, "f4.md")
		h.drive.SetFailDownload(f2.ID)

		nowMs := time.Now().UnixMilli()
		tokenBefore := a.eng.cache.ChangeToken().StartPageToken
		h.drive.UpdateRemoteFile(f1.ID, "v1-1", nowMs+10)
		h.drive.UpdateRemoteFile(f2.ID, "v1-2", nowMs+20)
		h.drive.UpdateRemoteFile(f3.ID, "v1-3", nowMs+30)
		h.drive.UpdateRemoteFile(f4.ID, "v1-4", nowMs+40)

		h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)

		// Verify multi-page drain occurred and cursor advanced past the batch.
		polls := h.Traffic("A", "ListChanges")
		sawContinuation := false
		for _, p := range polls {
			if p.NextPageToken != "" {
				sawContinuation = true
				break
			}
		}
		if !sawContinuation {
			t.Fatalf("expected paginated ListChanges with NextPageToken, got %d polls", len(polls))
		}
		h.AssertVaultFile(a, "f1.md", "v1-1")
		h.AssertVaultFile(a, "f2.md", "v0-2")
		h.AssertVaultFile(a, "f3.md", "v1-3")
		h.AssertVaultFile(a, "f4.md", "v1-4")

		if tok := a.eng.cache.ChangeToken().StartPageToken; tok == tokenBefore {
			t.Fatalf("expected changeToken to advance even with failed f2.md (still %q)", tok)
		}
		if retryPaths := a.eng.cache.RetryPaths(); !slices.Contains(retryPaths, "f2.md") {
			t.Fatalf("expected f2.md persisted in retryPaths, got %v", retryPaths)
		}

		// Restart with download fault cleared: msgSeedRetries re-queues f2.md on
		// startup and recovers it as soon as the startup drain gate opens.
		h.drive.SetFailDownload("")
		h.Restart(a, true)
		h.Advance(2 * time.Second)
		h.AssertVaultFile(a, "f2.md", "v1-2")
		if retryPaths := a.eng.cache.RetryPaths(); slices.Contains(retryPaths, "f2.md") {
			t.Fatalf("expected f2.md cleared from retryPaths after recovery, got %v", retryPaths)
		}

		// Verify SetVisible(true) wakes an in-session failed retry before its 30s backoff.
		h.drive.SetFailDownload(f3.ID)
		h.drive.UpdateRemoteFile(f3.ID, "v2-3", time.Now().UnixMilli())
		h.Advance(h.feedDelay + pollAloneClean + 2*time.Second)
		h.AssertVaultFile(a, "f3.md", "v1-3")

		h.SetVisible(a, false)
		h.drive.SetFailDownload("")
		h.Advance(2 * time.Second)
		h.AssertVaultFile(a, "f3.md", "v1-3")
		h.SetVisible(a, true)
		h.Advance(2 * time.Second)
		h.AssertVaultFile(a, "f3.md", "v2-3")
	})
}

func TestLiveSingleE2ESyncRootHazardsAndAccountSwitch(t *testing.T) {
	t.Run("trashed sync root mirrors trash, holds uploads and presence, and recovers on restore", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"keep.md": "keep-v0"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"keep.md"}},
				},
			})
			a := h.Client("A")
			h.Advance(h.feedDelay + 2*time.Second)

			h.drive.SetTrashed(h.drive.rootID, true)
			h.Advance(h.feedDelay + pollAloneClean + 5*time.Second)

			h.AssertVaultMissing(a, "keep.md")
			a.sink.mu.Lock()
			notices := slices.Clone(a.sink.notices)
			a.sink.mu.Unlock()
			foundNotice := false
			for _, n := range notices {
				if strings.Contains(n, "in the Drive trash") {
					foundNotice = true
					break
				}
			}
			if !foundNotice {
				t.Fatalf("expected sync-root-trashed persistent Notice, got %v", notices)
			}

			// New local edit while sync root is trashed is held without CreateFile retries or presence writes.
			holdStart := h.Now()
			h.Edit(a, "new-while-trashed.md", "held-content")
			h.Advance(tOneAndDone + 2*time.Minute + 5*time.Second)

			h.AssertDriveMissing("new-while-trashed.md")
			if got := h.CountSince(holdStart, "A", "CreateFile"); got != 0 {
				t.Fatalf("expected 0 CreateFile calls while sync root is trashed, got %d", got)
			}
			if got := h.CountSince(holdStart, "A", "PatchAppProperties"); got != 0 {
				t.Fatalf("expected 0 presence PATCHes while sync root is trashed, got %d", got)
			}

			// Restore sync root: keep.md pulls back, held new note uploads, and presence resumes.
			h.drive.SetTrashed(h.drive.rootID, false)
			h.Advance(h.feedDelay + pollAloneClean + 5*time.Second)

			h.AssertVaultFile(a, "keep.md", "keep-v0")
			h.AssertDriveFile("new-while-trashed.md", "held-content")
			if _, ok := h.rootAppProps()[a.selfKey]; !ok {
				t.Fatalf("expected presence key %s restored after sync root untrashed", a.selfKey)
			}
		})
	})

	t.Run("missing purged sync root pauses cleanly and Resume recreates it without deleting local files", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"local.md": "preserve-me"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true},
				},
			})
			a := h.Client("A")
			h.Advance(h.feedDelay + 2*time.Second)

			h.drive.PurgeFile(h.drive.rootID)
			h.Advance(h.feedDelay + pollAloneClean + 5*time.Second)

			if !a.eng.IsPaused() {
				t.Fatalf("expected engine to pause when sync root is purged")
			}
			h.AssertVaultFile(a, "local.md", "preserve-me")
			pausedAt := h.Now()
			h.Advance(3 * time.Minute)
			if got := h.CountSince(pausedAt, "A", ""); got != 0 {
				t.Fatalf("expected 0 Drive calls while paused on missing root, got %d", got)
			}

			// Resume recreates a new sync root folder and uploads local.md.
			h.SetPaused(a, false)
			h.Advance(h.feedDelay + 10*time.Second)
			h.AssertVaultFile(a, "local.md", "preserve-me")
			h.AssertDriveFile("local.md", "preserve-me")
		})
	})

	t.Run("interrupted login CheckPending stays blocked across restart until heartbeat confirms new account", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"note.md": "keep-local"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true},
				},
			})
			a := h.Client("A")
			h.Advance(h.feedDelay + 2*time.Second)

			// Simulate interrupted login where both account check and rollback logout fail.
			h.drive.SetAccount("acct-2", errors.New("temp account check error"))
			a.auth.mu.Lock()
			a.auth.logoutErr = errors.New("logout failed")
			a.auth.mu.Unlock()
			if err := h.SetRefreshToken(a, "tok-acct-2"); err == nil {
				t.Fatalf("expected SetRefreshToken to fail while account check fails")
			}

			// Restart: CheckPending remains persisted, keeping sync blocked.
			h.Restart(a, true)
			blockedAt := h.Now()
			h.Advance(30 * time.Second)
			if got := h.CountSince(blockedAt, "A", "ListChanges"); got != 0 {
				t.Fatalf("expected 0 ListChanges while CheckPending is blocked, got %d", got)
			}
			if got := h.CountSince(blockedAt, "A", "PatchAppProperties"); got != 0 {
				t.Fatalf("expected 0 PatchAppProperties while CheckPending is blocked, got %d", got)
			}

			// Restore account lookup: next heartbeat confirms acct-2, resets scope safely, keeps note.md.
			h.drive.SetAccount("acct-2", nil)
			h.Advance(statusHeartbeatPeriod + h.feedDelay + 10*time.Second)

			if a.eng.cache.DriveAccount().CheckPending {
				t.Fatalf("expected CheckPending cleared after heartbeat confirmation")
			}
			if got := a.eng.cache.DriveAccount().PermissionID; got != "acct-2" {
				t.Fatalf("expected DriveAccount PermissionID=acct-2, got %q", got)
			}
			h.AssertVaultFile(a, "note.md", "keep-local")
		})
	})
}

func TestLiveSingleE2EMassDeletionGuard(t *testing.T) {
	makeFiles := func(prefix string, n int) map[string]string {
		out := make(map[string]string, n)
		for i := 1; i <= n; i++ {
			name := fmt.Sprintf("%s%02d.md", prefix, i)
			out[name] = "content-" + name
		}
		return out
	}

	t.Run("Drive purge of 21 files via live feed pauses with 21 missing conflicts", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			files := makeFiles("n", 21)
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: files,
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true},
				},
			})
			a := h.Client("A")
			h.Advance(h.feedDelay + 2*time.Second)

			for name := range files {
				df := h.drive.fileNamed(t, name)
				h.drive.PurgeFile(df.ID)
			}
			h.Advance(h.feedDelay + pollAloneClean + 5*time.Second)

			if !a.eng.IsPaused() {
				t.Fatalf("expected engine to pause after 21 missing Drive files")
			}
			if got := len(a.eng.ListConflicts()); got != 21 {
				t.Fatalf("expected 21 missing conflicts, got %d", got)
			}
			for name, content := range files {
				h.AssertVaultFile(a, name, content)
			}
			pausedAt := h.Now()
			h.Advance(3 * time.Minute)
			if got := h.CountSince(pausedAt, "A", ""); got != 0 {
				t.Fatalf("expected 0 Drive calls while paused by mass-deletion guard, got %d", got)
			}
		})
	})

	t.Run("local unmount of 21 files on ReturnToForeground(true) pauses and clears after restore + Resume", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			files := makeFiles("u", 21)
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: files,
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true},
				},
			})
			a := h.Client("A")
			h.Advance(h.feedDelay + 2*time.Second)

			h.SetVisible(a, false)
			names := make([]string, 0, len(files))
			for name := range files {
				names = append(names, name)
			}
			a.vault.RemoveWithoutTrash(names...)

			h.ReturnToForeground(a, true)
			h.Advance(5 * time.Second)

			if !a.eng.IsPaused() {
				t.Fatalf("expected engine to pause on 21 missing local files")
			}
			if got := len(a.eng.ListConflicts()); got != 21 {
				t.Fatalf("expected 21 missing conflicts, got %d", got)
			}
			pausedAt := h.Now()
			h.Advance(3 * time.Minute)
			if got := h.CountSince(pausedAt, "A", ""); got != 0 {
				t.Fatalf("expected 0 Drive calls while paused, got %d", got)
			}

			// Restore local files and Resume: all 21 conflicts auto-clear.
			nowMs := time.Now().UnixMilli()
			for name, content := range files {
				a.vault.SetFile(name, content, nowMs)
			}
			h.SetPaused(a, false)
			h.Advance(h.feedDelay + 10*time.Second)
			if got := len(a.eng.ListConflicts()); got != 0 {
				t.Fatalf("expected 0 conflicts after restoring files and resuming, got %d", got)
			}
			for name, content := range files {
				h.AssertDriveFile(name, content)
			}
		})
	})

	for _, confirmDelete := range []bool{false, true} {
		label := "decline delete keeps and uploads 21 files"
		if confirmDelete {
			label = "confirm delete trashes 21 unmatched local files"
		}
		t.Run("initial sync DeleteUnmatched >20 guard: "+label, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				localFiles := makeFiles("loc", 21)
				localFiles["shared.md"] = "local-shared"
				h := newLiveHarness(t, liveHarnessOpts{
					SeedDrive: map[string]string{"shared.md": "drive-shared"},
					Clients: []liveClientSpec{
						{Name: "A", PreSyncWithDrive: false, LocalFiles: localFiles, Visible: true},
					},
				})
				a := h.Client("A")
				h.Advance(5 * time.Second)

				gs := a.eng.GlobalStatus()
				if !gs.AwaitingInitialSync {
					t.Fatalf("expected AwaitingInitialSync=true, got %+v", gs)
				}
				if got := h.Count("A", "PatchAppProperties"); got != 0 {
					t.Fatalf("expected 0 presence PATCHes while awaiting initial sync, got %d", got)
				}

				if err := a.eng.ConfirmInitialSync(h.ctx, settings.ConfirmInitialSyncRequest{
					Policy:          syncstate.InitialPolicyPreferDrive,
					DeleteUnmatched: true,
				}); err != nil {
					t.Fatalf("ConfirmInitialSync: %v", err)
				}
				h.Advance(5 * time.Second)

				gs = a.eng.GlobalStatus()
				if gs.PendingInitialDeletes == nil || gs.PendingInitialDeletes.Count != 21 {
					t.Fatalf("expected PendingInitialDeletes.Count=21, got %+v", gs.PendingInitialDeletes)
				}
				if !a.eng.holds().blocked() {
					t.Fatalf("expected engine held awaiting delete guard confirmation")
				}
				pausedAt := h.Now()
				h.Advance(time.Minute)
				if got := h.CountSince(pausedAt, "A", ""); got != 0 {
					t.Fatalf("expected 0 Drive calls while paused on initial delete guard, got %d", got)
				}

				if err := a.eng.ResolveInitialDeleteGuard(h.ctx, confirmDelete); err != nil {
					t.Fatalf("ResolveInitialDeleteGuard: %v", err)
				}
				h.Advance(10 * time.Second)

				if sess := a.eng.cache.Session(); sess.State != syncstate.SessionStateDone {
					t.Fatalf("expected SessionState=done, got %q", sess.State)
				}
				h.AssertVaultFile(a, "shared.md", "drive-shared")
				if confirmDelete {
					for i := 1; i <= 21; i++ {
						name := fmt.Sprintf("loc%02d.md", i)
						h.AssertVaultMissing(a, name)
						h.AssertDriveMissing(name)
					}
				} else {
					for i := 1; i <= 21; i++ {
						name := fmt.Sprintf("loc%02d.md", i)
						h.AssertVaultFile(a, name, "content-"+name)
						h.AssertDriveFile(name, "content-"+name)
					}
				}
			})
		})
	}
}

func TestLiveSingleE2EPeriodicFullScanRejectedTokenAndDupFolders(t *testing.T) {
	t.Run("periodic Full Scan pauses mid-scan, resumes from NextFolderID, and consolidates duplicate folders", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := settings.DefaultSettings()
			cfg.FullScanIntervalMin = 5
			h := newLiveHarness(t, liveHarnessOpts{
				Settings:  &cfg,
				SeedDrive: map[string]string{"keep.md": "keep"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true},
				},
			})
			a := h.Client("A")
			h.Advance(h.feedDelay + 2*time.Second)

			// Seed two duplicate "dup" folders while holding the feed so Full Scan discovers them.
			h.drive.HoldFeed()
			nowMs := time.Now().UnixMilli()
			dup1 := h.drive.SeedFolder(h.drive.rootID, "dup")
			dup2 := h.drive.SeedFolder(h.drive.rootID, "dup")
			canonicalID := dup1.ID
			extraID := dup2.ID
			if extraID < canonicalID {
				canonicalID, extraID = extraID, canonicalID
			}
			h.drive.SeedFile(dup1.ID, "a.md", "alpha", nowMs, "")
			h.drive.SeedFile(dup2.ID, "b.md", "beta", nowMs, "")

			var pauseOnce sync.Once
			h.drive.SetOnListChildren(func(string) {
				pauseOnce.Do(func() {
					a.eng.setPaused(true)
				})
			})

			// Advance past FullScanIntervalMin (5m) -> periodic scan starts and pauses after first folder.
			h.Advance(5*time.Minute + 5*time.Second)
			if !a.eng.IsPaused() {
				t.Fatalf("expected mid-scan hook to pause engine")
			}
			pausedAt := h.Now()
			h.Advance(2 * time.Minute)
			if got := h.CountSince(pausedAt, "A", ""); got != 0 {
				t.Fatalf("expected 0 Drive calls while paused mid-scan, got %d", got)
			}

			// Resume -> Full Scan finishes cycle, consolidates dup folders into canonicalID, pulls both files.
			h.drive.SetOnListChildren(nil)
			h.SetPaused(a, false)
			h.Advance(h.feedDelay + 15*time.Second)

			h.AssertVaultFile(a, "dup/a.md", "alpha")
			h.AssertVaultFile(a, "dup/b.md", "beta")

			h.drive.mu.Lock()
			extraTrashed := h.drive.nodes[extraID].file.Trashed
			canonicalTrashed := h.drive.nodes[canonicalID].file.Trashed
			h.drive.mu.Unlock()
			if !extraTrashed {
				t.Fatalf("expected duplicate folder %s trashed after consolidation", extraID)
			}
			if canonicalTrashed {
				t.Fatalf("expected canonical folder %s to remain live", canonicalID)
			}
		})
	})

	t.Run("rejected 400 invalid pageToken refreshes token, triggers Full Scan, and pulls missed file", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newLiveHarness(t, liveHarnessOpts{
				SeedDrive: map[string]string{"keep.md": "keep"},
				Clients: []liveClientSpec{
					{Name: "A", PreSyncWithDrive: true, Visible: true},
				},
			})
			a := h.Client("A")
			h.Advance(h.feedDelay + 2*time.Second)

			// Hold feed and add an unseen file, then reject the next poll token once.
			h.drive.HoldFeed()
			h.drive.SeedFile(h.drive.rootID, "missed.md", "recovered-by-scan", time.Now().UnixMilli(), "")
			var rejectOnce sync.Once
			h.drive.SetBeforeListChanges(func(string) error {
				var err error
				rejectOnce.Do(func() {
					err = &gdrive.APIError{StatusCode: 400, Message: "invalid pageToken"}
				})
				return err
			})

			startTokensBefore := h.Count("A", "GetStartPageToken")
			h.Advance(pollAloneClean + h.feedDelay + 10*time.Second)

			if got := h.Count("A", "GetStartPageToken"); got <= startTokensBefore {
				t.Fatalf("expected GetStartPageToken after rejected token (before=%d after=%d)", startTokensBefore, got)
			}
			h.AssertVaultFile(a, "missed.md", "recovered-by-scan")
		})
	})
}

func TestLiveSingleE2EOpenFileEarlyLockTimeoutAndMerge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := settings.DefaultSettings()
		cfg.OpenLockTimeoutSec = 5
		h := newLiveHarness(t, liveHarnessOpts{
			Settings:  &cfg,
			SeedDrive: map[string]string{"shared.md": "line1\nline2\nline3\n"},
			Clients: []liveClientSpec{
				{Name: "A", PreSyncWithDrive: true, Visible: true, OpenViews: []string{"shared.md"}},
			},
		})
		a := h.Client("A")
		h.Advance(h.feedDelay + 2*time.Second)

		var lockMu sync.Mutex
		var lockDepth int
		var lockEnters int
		var lockExits int
		a.vault.mu.Lock()
		a.vault.onLock = func(_ string, enter bool) {
			lockMu.Lock()
			if enter {
				lockDepth++
				lockEnters++
			} else {
				lockDepth--
				lockExits++
			}
			lockMu.Unlock()
		}
		a.vault.mu.Unlock()

		// Delay only the first download of shared.md to 8s (slower than OpenLockTimeoutSec=5s).
		shared := h.drive.fileNamed(t, "shared.md")
		var slowOnce atomic.Bool
		h.drive.SetOnDownloadFile(func(fileID string) {
			if fileID == shared.ID && slowOnce.CompareAndSwap(false, true) {
				time.Sleep(8 * time.Second)
			}
		})

		h.drive.UpdateRemoteFile(shared.ID, "line1-drive\nline2\nline3\n", time.Now().UnixMilli())
		h.Advance(h.feedDelay + 100*time.Millisecond)
		// Trigger an immediate poll so shared.md enters PriorityInteractive with EarlyLock.
		h.TriggerEvent(a, "file-open", "shared.md")

		// Early lock must be held at +4.9s and released after +5.0s with the file untouched.
		h.Advance(4900 * time.Millisecond)
		lockMu.Lock()
		heldAt4900 := lockDepth > 0
		entersAt4900 := lockEnters
		lockMu.Unlock()
		if !heldAt4900 || entersAt4900 == 0 {
			t.Fatalf("expected early lock held at 4.9s (enters=%d held=%v)", entersAt4900, heldAt4900)
		}

		h.Advance(200 * time.Millisecond)
		lockMu.Lock()
		heldAt5100 := lockDepth > 0
		exitsAt5100 := lockExits
		lockMu.Unlock()
		if heldAt5100 || exitsAt5100 == 0 {
			t.Fatalf("expected early lock released at 5.1s (held=%v exits=%d)", heldAt5100, exitsAt5100)
		}
		h.AssertVaultFile(a, "shared.md", "line1\nline2\nline3\n")

		// User types locally at ~6s while the 8s download is still in flight.
		h.Advance(900 * time.Millisecond)
		h.Edit(a, "shared.md", "line1\nline2\nline3-local\n")

		// Finish download and let the late-lock snapshot re-check trigger clean merge.
		h.Advance(tOneAndDone + 5*time.Second)
		want := "line1-drive\nline2\nline3-local\n"
		h.AssertVaultFile(a, "shared.md", want)
		h.AssertDriveFile("shared.md", want)
		if conflicts := a.eng.ListConflicts(); len(conflicts) != 0 {
			t.Fatalf("expected 0 conflicts after clean merge, got %+v", conflicts)
		}
	})
}
