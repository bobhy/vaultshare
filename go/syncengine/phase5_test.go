package syncengine

import (
	"context"
	"strings"
	"testing"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// TestFeedSkipsHeadAlreadySynced covers P5.2: a feed entry whose head is the
// revision this client last synced, at the same path, is an echo (or a
// metadata-only change) and isn't resolved; a new head is.
func TestFeedSkipsHeadAlreadySynced(t *testing.T) {
	cases := []struct {
		name     string
		newHead  bool
		affected bool
	}{
		{name: "own write echoed back", newHead: false, affected: false},
		{name: "another device's write", newHead: true, affected: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
			df := syncedNote(t, eng, v, d, d.rootID, "n.md", "one")
			if tc.newHead {
				d.UpdateRemoteFile(df.ID, "two", 1_700_000_000_900)
			}
			d.mu.Lock()
			head := d.nodes[df.ID].file
			d.mu.Unlock()
			affected, missing := map[string]bool{}, map[string]bool{}
			eng.applyFileChange(ctx, gdrive.ChangeItem{FileID: df.ID, File: &head}, ".obsidian", &foldIndex{}, affected, missing, true)
			if affected["n.md"] != tc.affected {
				t.Fatalf("n.md affected = %v, want %v", affected["n.md"], tc.affected)
			}
		})
	}
}

// TestNoUploadOfContentDriveHas covers P5.5: a local file whose content equals
// the Drive head (here touched without a content change) isn't uploaded again.
func TestNoUploadOfContentDriveHas(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	syncedNote(t, eng, v, d, d.rootID, "n.md", "same")
	updates := 0
	d.beforeUpdateHook = func(string) { updates++ }
	v.SetFile("n.md", "same", 1_700_000_009_000)
	if err := eng.resolvePath(ctx, "n.md"); err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	if updates != 0 {
		t.Fatalf("uploaded content Drive already has (%d updates)", updates)
	}
}

// TestWouldBeMissingSeesLiveCopyAtPath covers P5.9a: a synced file whose Drive
// file is gone is missing, unless another Drive file is live at its path.
func TestWouldBeMissingSeesLiveCopyAtPath(t *testing.T) {
	cases := []struct {
		name     string
		liveTwin bool
		missing  bool
	}{
		{name: "nothing at the path", liveTwin: false, missing: true},
		{name: "a live copy at the path", liveTwin: true, missing: false},
	}
	for _, tc := range cases {
		for _, cached := range []bool{false, true} {
			name := tc.name + ", fresh lookup"
			if cached {
				name = tc.name + ", one listing per folder"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
				df := syncedNote(t, eng, v, d, d.rootID, "n.md", "one")
				d.PurgeFile(df.ID)
				if tc.liveTwin {
					d.SeedFile(d.rootID, "n.md", "twin", 1_700_000_000_900, "")
				}
				var live *liveNames
				if cached {
					live = &liveNames{}
				}
				if got := eng.wouldBeMissing(ctx, "n.md", live); got != tc.missing {
					t.Fatalf("wouldBeMissing = %v, want %v", got, tc.missing)
				}
			})
		}
	}
}

// TestTrashedSyncRootIsAnExpectedHold covers P5.9a: a task held because the sync
// folder is in the Drive trash is neither logged as a failure nor retried.
func TestTrashedSyncRootIsAnExpectedHold(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	d.mu.Lock()
	d.setTrashedLocked(d.rootID, true)
	d.mu.Unlock()
	v.SetFile("new.md", "fresh", 1_700_000_000_900)
	eng.enqueue("new.md", PriorityHigh, "test", 0)
	task := eng.takeJobIgnoringHoldsForTest()
	if task == nil {
		t.Fatalf("expected new.md queued")
	}
	err := eng.executeTask(ctx, task)
	eng.finishJob(ctx, task, err)
	if n := eng.retryAttemptsForTest("new.md"); n != 0 {
		t.Fatalf("a trashed-folder hold was put in the retry set (%d attempts)", n)
	}
	for _, l := range eng.GetLogs(settings.LogError) {
		if strings.Contains(l.Message+l.Detail, "new.md") {
			t.Fatalf("a trashed-folder hold was logged as a failure: %s", l.Message)
		}
	}
	eng.Stop()
}

// TestLostWriteDetection covers review findings 3 and 6 and the chain test of
// §7: ordinary sequential edits by another device aren't a lost write; a write
// buried under later revisions is found (text, with a warning) and merged; a
// pruned revision means "can't tell", never a false conflict.
func TestLostWriteDetection(t *testing.T) {
	cases := []struct {
		name string
		path string
		run  func(h *harness, a, b *device)
		want []string // substrings every device's file must contain
		warn bool     // whether A logs fetching buried revisions
		lost bool     // whether A reports a lost write
	}{
		{
			name: "binary edited twice by another device", path: "p.bin",
			run: func(h *harness, a, b *device) {
				h.Edit(a, "p.bin", "v1")
				h.Settle()
				h.Edit(a, "p.bin", "v2 by A")
				h.Settle()
				h.Edit(b, "p.bin", "v3 by B")
				h.Step(b)
				h.Edit(b, "p.bin", "v4 by B")
				h.Step(b)
			},
			want: []string{"v4 by B"},
		},
		{
			name: "text edited twice elsewhere while edited here", path: "n.md",
			run: func(h *harness, a, b *device) {
				h.Edit(a, "n.md", "1\n2\n3\n4\n5\n")
				h.Settle()
				h.Edit(a, "n.md", "1-A\n2\n3\n4\n5\n")
				h.Settle()
				h.Edit(b, "n.md", "1-A\n2\n3-B\n4\n5\n")
				h.Step(b)
				h.Edit(b, "n.md", "1-A\n2\n3-B\n4\n5-B\n")
				h.Step(b)
				h.Edit(a, "n.md", "1-A\n2-A\n3\n4\n5\n")
			},
			want: []string{"1-A", "2-A", "3-B", "5-B"}, warn: true,
		},
		{
			name: "lost write buried under a later edit", path: "n.md",
			run: func(h *harness, a, b *device) {
				h.Edit(a, "n.md", "1\n2\n3\n4\n5\n")
				h.Settle()
				b.BeforeNextUpdate(func(string) {
					h.Edit(a, "n.md", "1-A\n2\n3\n4\n5\n")
					h.Step(a)
				})
				h.Edit(b, "n.md", "1\n2\n3\n4\n5-B\n")
				h.Step(b)
				h.Edit(b, "n.md", "1\n2\n3-B\n4\n5-B\n")
				h.Step(b)
			},
			want: []string{"1-A", "3-B", "5-B"}, warn: true, lost: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			tc.run(h, a, b)
			h.Settle()
			for _, dev := range []*device{a, b} {
				got, _ := dev.vault.GetText(tc.path)
				for _, w := range tc.want {
					if !strings.Contains(got, w) {
						t.Fatalf("%s lost %q: %q", dev.name, w, got)
					}
				}
				if c := dev.eng.ListConflicts(); len(c) != 0 {
					t.Fatalf("%s raised conflicts %+v", dev.name, c)
				}
			}
			if got := logged(a, "replaced this device's edit"); got != tc.lost {
				t.Fatalf("lost write reported = %v, want %v", got, tc.lost)
			}
			if got := logged(a, "Fetching earlier Drive revisions"); got != tc.warn {
				t.Fatalf("buried-revision warning logged = %v, want %v", got, tc.warn)
			}
			h.assertAgree()
		})
	}
}

// TestLostWriteCheckWithPrunedRevision covers review finding 6: when a revision
// the check needs is gone from Drive, nothing is flagged and sync settles.
func TestLostWriteCheckWithPrunedRevision(t *testing.T) {
	h := newHarness(t, "A", "B")
	a, b := h.Device("A"), h.Device("B")
	h.Edit(a, "n.md", "1\n2\n3\n")
	h.Settle()
	h.Edit(a, "n.md", "1-A\n2\n3\n")
	h.Settle()
	h.Edit(b, "n.md", "1-A\n2-B\n3\n")
	h.Step(b)
	h.Edit(b, "n.md", "1-A\n2-B\n3-B\n")
	h.Step(b)
	h.drive.PruneRevisions(h.drive.fileNamed(t, "n.md").ID)
	h.Settle()
	if c := a.eng.ListConflicts(); len(c) != 0 {
		t.Fatalf("a pruned revision raised conflicts %+v", c)
	}
	if !logged(a, "no longer available") {
		t.Fatalf("the check didn't reach the pruned revision")
	}
	h.AssertConverged("1-A", "2-B", "3-B")
}

// TestFeedChangeForUnsyncedCandidate covers review finding 1: a feed change for a
// Drive file the cache knows only as a conflict candidate (no baseline) and
// without a write stamp mustn't crash the feed.
func TestFeedChangeForUnsyncedCandidate(t *testing.T) {
	ctx := context.Background()
	eng, _, d, _ := startedEngine(t, settings.DefaultSettings())
	df := d.SeedFile(d.rootID, "d.md", "dup", 1_700_000_000_100, "")
	if err := eng.cache.PutFile(ctx, syncstate.FileRecord{
		Path: "d.md", DriveFileIDs: []string{df.ID},
		DriveVersions: []syncstate.DriveVersionState{{FileID: df.ID, ParentID: d.rootID, Name: "d.md"}},
		Conflict:      &syncstate.ConflictState{Kind: syncstate.ConflictVersions},
	}); err != nil {
		t.Fatal(err)
	}
	d.ExternalEdit(t, "d.md", "edited elsewhere")
	d.mu.Lock()
	head := d.nodes[df.ID].file
	d.mu.Unlock()
	affected := map[string]bool{}
	eng.applyFileChange(ctx, gdrive.ChangeItem{FileID: df.ID, File: &head}, ".obsidian", &foldIndex{}, affected, map[string]bool{}, true)
	if !affected["d.md"] {
		t.Fatalf("the changed candidate's path wasn't queued")
	}
}

// TestRestoredFromTrashIsResolved covers review finding 2: restoring a held
// file from the Drive trash (same revision, same path) still queues the path,
// so the hold can clear.
func TestRestoredFromTrashIsResolved(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	df := syncedNote(t, eng, v, d, d.rootID, "n.md", "one")
	v.SetFile("n.md", "edited here", 1_700_000_009_000)
	d.mu.Lock()
	d.setTrashedLocked(df.ID, true)
	d.mu.Unlock()
	if err := eng.resolvePath(ctx, "n.md"); err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	if rec, _ := eng.cache.GetFile("n.md"); !hasMissingConflict(rec) {
		t.Fatalf("setup: the trash should be held, got %+v", rec.Conflict)
	}
	d.mu.Lock()
	d.setTrashedLocked(df.ID, false)
	restored := d.nodes[df.ID].file
	d.mu.Unlock()
	affected := map[string]bool{}
	eng.applyFileChange(ctx, gdrive.ChangeItem{FileID: df.ID, File: &restored}, ".obsidian", &foldIndex{}, affected, map[string]bool{}, true)
	if !affected["n.md"] {
		t.Fatalf("the restored file wasn't queued; its hold would never clear")
	}
}

// TestRestoredSyncRootRequeuesHeldUploads covers review finding 4: a note held
// while the sync folder was trashed is queued again when the folder is restored.
func TestRestoredSyncRootRequeuesHeldUploads(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	d.mu.Lock()
	d.setTrashedLocked(d.rootID, true)
	d.mu.Unlock()
	eng.setSyncRootTrashed(true)
	v.SetFile("new.md", "fresh", 1_700_000_000_900)
	eng.enqueue("new.md", PriorityHigh, "test", 0)
	task := eng.takeJobIgnoringHoldsForTest()
	if task == nil {
		t.Fatalf("expected new.md queued")
	}
	err := eng.executeTask(ctx, task)
	eng.finishJob(ctx, task, err)
	if eng.isQueuedForTest("new.md") {
		t.Fatalf("setup: new.md should be held, not queued")
	}
	eng.setSyncRootTrashed(false)
	if !eng.isQueuedForTest("new.md") {
		t.Fatalf("new.md wasn't queued again when the sync folder was restored")
	}
	eng.Stop()
}

// ListConflicts offers "merge" only when it can work: a text file, not a markers
// conflict (resolved in the editor), with a live Drive copy and at least two
// live versions in all.
func TestListConflictsMergeable(t *testing.T) {
	local := &syncstate.LocalFileState{MtimeMs: 1}
	live := syncstate.DriveVersionState{FileID: "d1"}
	live2 := syncstate.DriveVersionState{FileID: "d2"}
	trashed := syncstate.DriveVersionState{FileID: "d3", Trashed: true}
	cases := []struct {
		name, path, kind string
		local            *syncstate.LocalFileState
		drive            []syncstate.DriveVersionState
		want             bool
	}{
		{"text versions", "n.md", syncstate.ConflictVersions, local, []syncstate.DriveVersionState{live}, true},
		{"text missing, live Drive copy", "m.md", syncstate.ConflictMissing, local, []syncstate.DriveVersionState{live}, true},
		{"two Drive copies, no local", "d.md", syncstate.ConflictVersions, nil, []syncstate.DriveVersionState{live, live2}, true},
		{"Drive copy trashed", "t.md", syncstate.ConflictMissing, local, []syncstate.DriveVersionState{trashed}, false},
		{"local deleted", "x.md", syncstate.ConflictMissing, &syncstate.LocalFileState{DeletedAtMs: 5}, []syncstate.DriveVersionState{live}, false},
		{"no Drive copy", "o.md", syncstate.ConflictMissing, local, nil, false},
		{"text markers", "k.md", syncstate.ConflictMarkers, local, []syncstate.DriveVersionState{live}, false},
		{"binary versions", "p.png", syncstate.ConflictVersions, local, []syncstate.DriveVersionState{live}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, _, _, _ := startedEngine(t, settings.DefaultSettings())
			if err := eng.cache.PutFile(context.Background(), syncstate.FileRecord{
				Path: tc.path, Local: tc.local, DriveVersions: tc.drive,
				Conflict: &syncstate.ConflictState{Kind: tc.kind},
			}); err != nil {
				t.Fatal(err)
			}
			items := eng.ListConflicts()
			if len(items) != 1 || items[0].Mergeable != tc.want {
				t.Fatalf("got %+v, want one item with mergeable=%v", items, tc.want)
			}
		})
	}
}
