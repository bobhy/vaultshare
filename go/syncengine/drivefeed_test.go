package syncengine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"vaultshare/go/gdrive"
	"vaultshare/go/syncstate"
)

// storedToken returns the change token dev has committed.
func storedToken(dev *device) string {
	return dev.eng.cache.ChangeToken().StartPageToken
}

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
