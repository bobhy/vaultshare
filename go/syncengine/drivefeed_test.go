package syncengine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// TestFeedAppliedPageByPage covers rewrite plan P4.6: a path on the first page
// is queued, and known as a pending remote change, before the next page is even
// requested; the drain's token is committed only after every task of the batch
// has finished.
func TestFeedAppliedPageByPage(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, "A", "B")
	a, b := h.Device("A"), h.Device("B")
	for i := range 3 {
		h.Edit(a, fmt.Sprintf("n%d.md", i), fmt.Sprintf("note %d\n", i))
	}
	h.Step(a)
	h.drive.feedPageSize = 1

	before := storedToken(b)
	var queuedBeforeLastPage []string
	pages := 0
	h.drive.beforeListChanges = func(string) error {
		pages++
		if pages == 3 {
			for i := range 3 {
				p := fmt.Sprintf("n%d.md", i)
				if b.eng.isQueuedForTest(p) && b.eng.isPendingRemote(p) {
					queuedBeforeLastPage = append(queuedBeforeLastPage, p)
				}
			}
		}
		return nil
	}
	if err := b.eng.pollDriveChangesOnce(ctx); err != nil {
		t.Fatalf("poll: %v", err)
	}
	h.drive.beforeListChanges = nil
	if pages < 3 {
		t.Fatalf("expected the drain to take several pages, got %d", pages)
	}
	if len(queuedBeforeLastPage) < 2 {
		t.Fatalf("paths from earlier pages were not queued and pending before the last page: %v", queuedBeforeLastPage)
	}
	if got := storedToken(b); got != before {
		t.Fatalf("token committed (%s -> %s) before the batch's tasks ran", before, got)
	}
	h.drain(b)
	if got := storedToken(b); got == before {
		t.Fatalf("token not committed after every task of the drain finished")
	}
	for i := range 3 {
		if b.eng.isPendingRemote(fmt.Sprintf("n%d.md", i)) {
			t.Fatalf("n%d.md still pending after its task ran", i)
		}
	}
	h.drive.feedPageSize = 0
	h.AssertConverged("note 0", "note 1", "note 2")
}

// TestFeedFailedPageKeepsToken: a drain that fails part-way never commits its
// token, even after the tasks from its earlier pages finish, so the next poll
// replays the whole range.
func TestFeedFailedPageKeepsToken(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, "A", "B")
	a, b := h.Device("A"), h.Device("B")
	for i := range 3 {
		h.Edit(a, fmt.Sprintf("n%d.md", i), fmt.Sprintf("note %d\n", i))
	}
	h.Step(a)
	h.drive.feedPageSize = 1

	before := storedToken(b)
	pages := 0
	h.drive.beforeListChanges = func(string) error {
		pages++
		if pages == 2 {
			return errors.New("injected changes.list failure")
		}
		return nil
	}
	if err := b.eng.pollDriveChangesOnce(ctx); err == nil {
		t.Fatalf("expected the injected failure")
	}
	h.drive.beforeListChanges = nil
	h.drain(b)
	if got := storedToken(b); got != before {
		t.Fatalf("token committed (%s -> %s) for a drain that failed part-way", before, got)
	}
	h.drive.feedPageSize = 0
	h.AssertConverged("note 0", "note 1", "note 2")
}

// TestFeedMassMissingGuardCountsWholeDrain: missing files spread over several
// pages are counted together, so the guard trips although no single page holds
// more than its threshold.
func TestFeedMassMissingGuardCountsWholeDrain(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, "A")
	a := h.Device("A")
	n := massMissingThreshold + 5
	for i := range n {
		h.Edit(a, fmt.Sprintf("m%02d.md", i), fmt.Sprintf("m %d\n", i))
	}
	h.Settle()

	h.drive.feedPageSize = 10
	for i := range n {
		h.drive.PurgeFile(h.drive.fileNamed(t, fmt.Sprintf("m%02d.md", i)).ID)
	}
	pages := 0
	h.drive.beforeListChanges = func(string) error { pages++; return nil }
	if err := a.eng.pollDriveChangesOnce(ctx); err != nil {
		t.Fatalf("poll: %v", err)
	}
	h.drive.beforeListChanges = nil
	if pages < 3 {
		t.Fatalf("the drain took %d pages; the test needs the missing files spread over several", pages)
	}
	if !a.eng.IsPaused() {
		t.Fatalf("the guard did not trip for %d missing files spread over pages of 10", n)
	}
	if got := len(a.eng.ListConflicts()); got != n {
		t.Fatalf("expected %d files held as missing, got %d", n, got)
	}
}

// TestRejectedTokenStartsOver covers B2.10: when Drive rejects the stored change
// token, the poll replaces it with a fresh one instead of failing every cycle.
func TestRejectedTokenStartsOver(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, "A")
	a := h.Device("A")
	if err := a.eng.cache.PutChangeToken(ctx, syncstate.ChangeTokenMeta{StartPageToken: "expired-token"}); err != nil {
		t.Fatal(err)
	}
	if err := a.eng.pollDriveChangesOnce(ctx); err != nil {
		t.Fatalf("poll with a rejected token should recover, got %v", err)
	}
	if got := storedToken(a); !strings.HasPrefix(got, feedTokenPrefix) {
		t.Fatalf("token not replaced: %q", got)
	}
	if err := a.eng.pollDriveChangesOnce(ctx); err != nil {
		t.Fatalf("poll after recovery: %v", err)
	}
}

// TestFeedMoveIntoFolderFromLaterPage covers review finding 13: a file moved
// into a folder whose own feed entry comes on a later page is mirrored as a
// rename once the drain ends, not taken for a file that left the vault.
func TestFeedMoveIntoFolderFromLaterPage(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, "A", "B")
	a, b := h.Device("A"), h.Device("B")
	h.Edit(a, "note.md", "hello\n")
	h.Settle()

	// Another client: create folder X, move the note into it, then rename X, so
	// X's latest entry comes after the note's.
	x := h.drive.SeedFolder(h.drive.rootID, "X")
	note := h.drive.fileNamed(t, "note.md")
	if _, err := h.drive.MoveRenameFile(ctx, note.ID, x.ID, h.drive.rootID, "note.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.drive.MoveRenameFile(ctx, x.ID, h.drive.rootID, h.drive.rootID, "Y"); err != nil {
		t.Fatal(err)
	}
	h.drive.feedPageSize = 1

	if err := b.eng.pollDriveChangesOnce(ctx); err != nil {
		t.Fatalf("poll: %v", err)
	}
	h.drain(b)
	if got, ok := b.vault.GetText("Y/note.md"); !ok || got != "hello\n" {
		t.Fatalf("the move wasn't mirrored as a rename into Y/: ok=%v %q", ok, got)
	}
	if conflicts := b.eng.ListConflicts(); len(conflicts) != 0 {
		t.Fatalf("the moved note was flagged: %+v", conflicts)
	}
	h.drive.feedPageSize = 0
	h.AssertConverged("hello")
}

func TestIsRejectedToken(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"404", &gdrive.APIError{StatusCode: 404, Message: "Drive API error (404): not found"}, true},
		{"400 naming the page token", &gdrive.APIError{StatusCode: 400, Message: `Drive API error (400): {"location":"pageToken"}`}, true},
		{"400 for something else", &gdrive.APIError{StatusCode: 400, Message: "Drive API error (400): invalid fields"}, false},
		{"500", &gdrive.APIError{StatusCode: 500, Message: "pageToken"}, false},
		{"not an API error", errors.New("pageToken"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRejectedToken(tc.err); got != tc.want {
				t.Fatalf("isRejectedToken = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBatchCommitGuards(t *testing.T) {
	t.Run("not committed past unrun or canceled task", func(t *testing.T) {
		for _, stopErr := range []error{errJobReturned, context.Canceled} {
			t.Run(stopErr.Error(), func(t *testing.T) {
				eng, _, _, _ := startedEngine(t, settings.DefaultSettings())
				eng.addToBatch([]string{"a.md"})
				task := eng.takeJobIgnoringHoldsForTest()
				res := call(eng, func(r chan jobDoneResult) any { return msgJobDone{task: task, err: stopErr, reply: r} })
				drained := call(eng, func(r chan string) any { return msgBatchDrained{newStartToken: "tok-new", reply: r} })
				if res.commitToken != "" || drained != "" {
					t.Fatalf("token committed past an unrun task (done=%q drained=%q)", res.commitToken, drained)
				}
			})
		}
	})

	t.Run("waits for requeued path", func(t *testing.T) {
		eng, _, _, _ := startedEngine(t, settings.DefaultSettings())
		eng.addToBatch([]string{"a.md"})
		first := eng.takeJobIgnoringHoldsForTest()
		eng.addToBatch([]string{"a.md"}) // a later page, while the first task runs
		if got := call(eng, func(r chan string) any { return msgBatchDrained{newStartToken: "tok-new", reply: r} }); got != "" {
			t.Fatalf("drain committed %q with tasks outstanding", got)
		}
		if got := call(eng, func(r chan jobDoneResult) any { return msgJobDone{task: first, reply: r} }); got.commitToken != "" {
			t.Fatalf("the first task committed %q while the requeued one waits", got.commitToken)
		}
		if !eng.isPendingRemote("a.md") {
			t.Fatalf("the requeued path lost its pending mark")
		}
		second := eng.takeJobIgnoringHoldsForTest()
		if got := call(eng, func(r chan jobDoneResult) any { return msgJobDone{task: second, reply: r} }); got.commitToken != "tok-new" {
			t.Fatalf("the last task should commit the drain's token, got %q", got.commitToken)
		}
	})

	t.Run("failed task keeps pending mark", func(t *testing.T) {
		eng, _, _, _ := startedEngine(t, settings.DefaultSettings())
		eng.addToBatch([]string{"a.md"})
		task := eng.takeJobIgnoringHoldsForTest()
		call(eng, func(r chan jobDoneResult) any { return msgJobDone{task: task, err: errors.New("download failed"), reply: r} })
		if !eng.isPendingRemote("a.md") {
			t.Fatalf("a failed task dropped the path's pending mark")
		}
	})
}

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
			head := d.fileNamed(t, "n.md")
			affected, missing := map[string]bool{}, map[string]bool{}
			eng.applyFileChange(ctx, gdrive.ChangeItem{FileID: df.ID, File: &head}, ".obsidian", &foldIndex{}, affected, missing, true)
			if affected["n.md"] != tc.affected {
				t.Fatalf("n.md affected = %v, want %v", affected["n.md"], tc.affected)
			}
		})
	}
}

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
	head := d.fileNamed(t, "d.md")
	affected := map[string]bool{}
	eng.applyFileChange(ctx, gdrive.ChangeItem{FileID: df.ID, File: &head}, ".obsidian", &foldIndex{}, affected, map[string]bool{}, true)
	if !affected["d.md"] {
		t.Fatalf("the changed candidate's path wasn't queued")
	}
}

func TestRestoredFromTrashIsResolved(t *testing.T) {
	ctx := context.Background()
	eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
	df := syncedNote(t, eng, v, d, d.rootID, "n.md", "one")
	v.SetFile("n.md", "edited here", 1_700_000_009_000)
	d.SetTrashed(df.ID, true)
	if err := eng.resolvePath(ctx, "n.md"); err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	if rec, _ := eng.cache.GetFile("n.md"); !hasMissingConflict(rec) {
		t.Fatalf("setup: the trash should be held, got %+v", rec.Conflict)
	}
	d.SetTrashed(df.ID, false)
	restored := d.fileNamed(t, "n.md")
	affected := map[string]bool{}
	eng.applyFileChange(ctx, gdrive.ChangeItem{FileID: df.ID, File: &restored}, ".obsidian", &foldIndex{}, affected, map[string]bool{}, true)
	if !affected["n.md"] {
		t.Fatalf("the restored file wasn't queued; its hold would never clear")
	}
}

func TestApplyFileChangeExternalWorkClassification(t *testing.T) {
	ctx := context.Background()

	t.Run("own in-flight write and trash echoes queue path without externalWork", func(t *testing.T) {
		eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
		df := syncedNote(t, eng, v, d, d.rootID, "n.md", "v1")
		me := eng.cache.ClientID().ID

		// Simulate our own UpdateFile landing on Drive before PutFile updates LastSynced.
		ownWrite := df
		ownWrite.HeadRevisionID = "rev-own-next"
		ownWrite.Write = &syncstate.Stamp{Client: me}
		affected := map[string]bool{}
		_, ext := eng.applyFileChange(ctx, gdrive.ChangeItem{FileID: df.ID, File: &ownWrite}, ".obsidian", &foldIndex{}, affected, map[string]bool{}, true)
		if !affected["n.md"] || ext {
			t.Fatalf("own write echo: affected=%v externalWork=%v, want affected=true externalWork=false", affected["n.md"], ext)
		}

		// Simulate our own TrashFile landing on Drive before cache clears the record.
		ownTrash := df
		ownTrash.Trashed = true
		ownTrash.Trash = &syncstate.Stamp{Client: me}
		affected = map[string]bool{}
		_, ext = eng.applyFileChange(ctx, gdrive.ChangeItem{FileID: df.ID, File: &ownTrash}, ".obsidian", &foldIndex{}, affected, map[string]bool{}, true)
		if !affected["n.md"] || ext {
			t.Fatalf("own trash echo: affected=%v externalWork=%v, want affected=true externalWork=false", affected["n.md"], ext)
		}
	})

	t.Run("peer write, unstamped edit, and restore from trash report externalWork", func(t *testing.T) {
		eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
		df := syncedNote(t, eng, v, d, d.rootID, "n.md", "v1")
		me := eng.cache.ClientID().ID

		peerWrite := df
		peerWrite.HeadRevisionID = "rev-peer"
		peerWrite.Write = &syncstate.Stamp{Client: "other-client"}
		affected := map[string]bool{}
		_, ext := eng.applyFileChange(ctx, gdrive.ChangeItem{FileID: df.ID, File: &peerWrite}, ".obsidian", &foldIndex{}, affected, map[string]bool{}, true)
		if !affected["n.md"] || !ext {
			t.Fatalf("peer write: affected=%v externalWork=%v, want true/true", affected["n.md"], ext)
		}

		webEdit := df
		webEdit.HeadRevisionID = "rev-web"
		webEdit.Write = nil
		affected = map[string]bool{}
		_, ext = eng.applyFileChange(ctx, gdrive.ChangeItem{FileID: df.ID, File: &webEdit}, ".obsidian", &foldIndex{}, affected, map[string]bool{}, true)
		if !affected["n.md"] || !ext {
			t.Fatalf("unstamped web edit: affected=%v externalWork=%v, want true/true", affected["n.md"], ext)
		}

		// Restored from trash when cache recorded it trashed (even if Write.Client == me).
		rec, _ := eng.cache.GetFile("n.md")
		rec.DriveVersions = []syncstate.DriveVersionState{{FileID: df.ID, Trashed: true}}
		if err := eng.cache.PutFile(ctx, rec); err != nil {
			t.Fatal(err)
		}
		restored := df
		restored.Trashed = false
		restored.Write = &syncstate.Stamp{Client: me}
		affected = map[string]bool{}
		_, ext = eng.applyFileChange(ctx, gdrive.ChangeItem{FileID: df.ID, File: &restored}, ".obsidian", &foldIndex{}, affected, map[string]bool{}, true)
		if !affected["n.md"] || !ext {
			t.Fatalf("restored from trash: affected=%v externalWork=%v, want true/true", affected["n.md"], ext)
		}
	})
}
