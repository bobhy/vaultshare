package syncengine

// The conflict catalogue as tests (rewrite plan P1.4): one multi-engine case per
// conflict C1–C16 in dev-docs/sync-engine-design.md §8, named by its ID. A case
// for behavior that isn't built yet is skipped, naming the plan item that will
// enable it; that item turns the skip into a passing test.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// logged reports whether dev's log holds a message containing text.
func logged(dev *device, text string) bool {
	for _, l := range dev.eng.GetLogs(settings.LogDebug) {
		if strings.Contains(l.Message, text) {
			return true
		}
	}
	return false
}

type conflictCase struct {
	id   string
	name string
	// enabledIn is empty when the case runs now; otherwise the plan item that
	// enables it, and why it is skipped until then.
	enabledIn string
	run       func(t *testing.T)
}

var conflictCases = []conflictCase{
	{
		id: "C1", name: "concurrent edit, text",
		run: func(t *testing.T) {
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			h.Edit(a, "n.md", "1\n2\n3\n4\n5\n")
			h.Settle()
			h.Offline(a)
			h.Edit(a, "n.md", "1-A\n2\n3\n4\n5\n")
			h.Edit(b, "n.md", "1\n2\n3\n4\n5-B\n")
			h.Settle()
			h.Online(a)
			h.AssertConverged("1-A", "5-B")
		},
	},
	{
		id: "C2", name: "concurrent edit, non-text",
		run: func(t *testing.T) {
			// Handling "same": the default SyncResolution (merge, keep newest,
			// manual) keeps the newer version, so A's older edit is replaced.
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			h.Edit(a, "p.png", "PNG-0")
			h.Settle()
			h.Offline(a)
			h.Edit(a, "p.png", "PNG-A")
			h.Edit(b, "p.png", "PNG-B (newer)")
			h.Settle()
			h.Online(a)
			h.AssertConverged("PNG-B (newer)")
		},
	},
	{
		id: "C3", name: "lost write",
		run: func(t *testing.T) {
			// B passes its last check, then A's upload lands, then B's upload
			// replaces it: A's edit is not in the head. A detects it (same base)
			// and resolves it like a concurrent edit: both edits survive.
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			h.Edit(a, "n.md", "1\n2\n3\n4\n5\n")
			h.Settle()
			b.BeforeNextUpdate(func(string) {
				h.Edit(a, "n.md", "1-A\n2\n3\n4\n5\n")
				h.Step(a)
			})
			h.Edit(b, "n.md", "1\n2\n3\n4\n5-B\n")
			h.Step(b)
			h.Step(a)
			if !logged(a, "replaced this device's edit") {
				t.Fatalf("A didn't detect its lost write")
			}
			h.AssertConverged("1-A", "5-B")
		},
	},
	{
		id: "C4", name: "duplicate file",
		run: func(t *testing.T) {
			// Both devices create the same path; B's create lands between A's
			// check and A's create, so Drive briefly holds two files.
			// Handling "same" (N-version resolution, merge first). The duplicates
			// merge two-way, so every device gets the same result: both versions,
			// in conflict markers for the user (nothing is dropped silently).
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			h.Edit(a, "d.md", "from A\n")
			raced := false
			a.BeforeNextCreate(func(_, _ string) {
				raced = true
				h.Edit(b, "d.md", "from B\n")
				h.Step(b)
			})
			h.Step(a)
			if !raced {
				t.Fatal("A never created d.md, so the race this case needs did not happen")
			}
			h.AssertConvergedWithConflicts(map[string]string{"d.md": syncstate.ConflictMarkers}, "from A", "from B")
		},
	},
	{
		id: "C5", name: "duplicate folder",
		run: func(t *testing.T) {
			h := newHarness(t)
			d1 := h.drive.SeedFolder(h.drive.rootID, "dir")
			d2 := h.drive.SeedFolder(h.drive.rootID, "dir")
			h.drive.SeedFile(d1.ID, "x.md", "x\n", 1_700_000_000_000, "")
			h.drive.SeedFile(d2.ID, "y.md", "y\n", 1_700_000_000_000, "")
			h.AddDevice("A")
			h.AddDevice("B")
			h.AssertConverged("x\n", "y\n")
		},
	},
	{
		id: "C6", name: "edit versus trash",
		run: func(t *testing.T) {
			// B trashes the note without having seen A's newer upload (a stale
			// trash): A holds it for review instead of deleting its copy; keeping
			// the local version restores it everywhere.
			ctx := context.Background()
			h := newHarness(t, "A", "B")
			a := h.Device("A")
			h.Edit(a, "n.md", "v1\n")
			h.Settle()
			first := h.drive.fileNamed(t, "n.md")
			h.Edit(a, "n.md", "v2 from A\n")
			h.Step(a)
			if err := h.drive.TrashFile(ctx, first.ID, syncstate.Stamp{Client: "B-stale", Base: first.HeadRevisionID}); err != nil {
				t.Fatal(err)
			}
			h.Step(a)
			conflicts := a.eng.ListConflicts()
			if len(conflicts) != 1 || conflicts[0].Kind != syncstate.ConflictMissing {
				t.Fatalf("A should hold the stale trash for review, got %+v", conflicts)
			}
			if got, ok := a.vault.GetText("n.md"); !ok || got != "v2 from A\n" {
				t.Fatalf("A's copy must survive a stale trash: ok=%v %q", ok, got)
			}
			if err := a.eng.ResolveVersionConflict(ctx, settings.ResolveVersionConflictRequest{Path: "n.md", Winner: "local"}); err != nil {
				t.Fatalf("keep local: %v", err)
			}
			h.AssertConverged("v2 from A")
		},
	},
	{
		id: "C7", name: "missing without trash",
		run: func(t *testing.T) {
			// The Drive copy is purged (no trash): both devices flag it, never
			// delete; keeping the local version uploads it again.
			ctx := context.Background()
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			h.Edit(a, "n.md", "keep me\n")
			h.Settle()
			h.drive.PurgeFile(h.drive.fileNamed(t, "n.md").ID)
			h.Settle()
			for _, dev := range []*device{a, b} {
				if c := dev.eng.ListConflicts(); len(c) != 1 || c[0].Kind != syncstate.ConflictMissing {
					t.Fatalf("%s should flag the missing file, got %+v", dev.name, c)
				}
			}
			if err := a.eng.ResolveVersionConflict(ctx, settings.ResolveVersionConflictRequest{Path: "n.md", Winner: "local"}); err != nil {
				t.Fatalf("keep local: %v", err)
			}
			if err := b.eng.ResolveVersionConflict(ctx, settings.ResolveVersionConflictRequest{Path: "n.md", Winner: "local"}); err != nil {
				t.Fatalf("keep local on B: %v", err)
			}
			h.AssertConverged("keep me")
		},
	},
	{
		id: "C8", name: "rename versus rename",
		run: func(t *testing.T) {
			// Latent bug, interim: both rename; the later rename wins everywhere.
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			h.Edit(a, "n.md", "text\n")
			h.Settle()
			h.Offline(b)
			h.Rename(a, "n.md", "from-a.md")
			h.Settle()
			h.Rename(b, "n.md", "from-b.md")
			h.Online(b)
			h.AssertConverged("text")
		},
	},
	{
		id: "C9", name: "rename onto an occupied path",
		run: func(t *testing.T) {
			// B renames y.md onto x.md, which A just created: two files at one
			// path, resolved like C4. A, which has its own x.md, doesn't mirror the
			// rename over it: its old y.md is held for review instead.
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			h.Edit(b, "y.md", "from B\n")
			h.Settle()
			h.Offline(b)
			h.Edit(a, "x.md", "from A\n")
			h.Settle()
			h.Rename(b, "y.md", "x.md")
			h.Online(b)
			h.Settle()
			if _, dups := h.drive.LiveTree(); len(dups) != 0 {
				t.Fatalf("duplicates left at %v", dups)
			}
			// x.md: both versions, the same everywhere, flagged for the user.
			want, _ := b.vault.GetText("x.md")
			if !strings.Contains(want, "from A") || !strings.Contains(want, "from B") {
				t.Fatalf("a version was lost: %q", want)
			}
			if got, _ := a.vault.GetText("x.md"); got != want {
				t.Fatalf("A's x.md = %q, want %q", got, want)
			}
			// A's old copy of y.md (its Drive file moved away) is held, not deleted.
			if _, ok := a.vault.GetText("y.md"); !ok {
				t.Fatalf("A's y.md was deleted on a guess")
			}
			if err := a.eng.ResolveVersionConflict(context.Background(), settings.ResolveVersionConflictRequest{Path: "y.md", Winner: "delete"}); err != nil {
				t.Fatalf("delete y.md: %v", err)
			}
			h.assertAgree()
		},
	},
	{
		id: "C10", name: "write into a trashed or removed folder",
		run: func(t *testing.T) {
			// Latent bug, interim: A trashes folder Docs while B, offline, writes a
			// new note in it; the note is kept (in a new Docs folder) everywhere.
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			h.Edit(a, "Docs/old.md", "old\n")
			h.Settle()
			h.Offline(b)
			h.Delete(a, "Docs/old.md")
			h.Settle()
			h.Edit(b, "Docs/new.md", "new\n")
			h.Online(b)
			h.AssertConverged("new")
		},
	},
	{
		id: "C11", name: "folder trash versus change inside",
		run: func(t *testing.T) {
			// A trashes folder Docs on Drive while B edits a note inside it: B
			// keeps its edited copy and flags it (same as today).
			ctx := context.Background()
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			h.Edit(a, "Docs/n.md", "v1\n")
			h.Settle()
			h.Offline(b)
			h.Edit(b, "Docs/n.md", "edited on B\n")
			docs := h.drive.GetFoldersByName(t, "Docs")
			if err := h.drive.TrashFile(ctx, docs, syncstate.Stamp{Client: "A"}); err != nil {
				t.Fatal(err)
			}
			h.Online(b)
			h.Settle()
			if got, ok := b.vault.GetText("Docs/n.md"); !ok || got != "edited on B\n" {
				t.Fatalf("B's edit must survive the folder trash: ok=%v %q", ok, got)
			}
			if c := b.eng.ListConflicts(); len(c) != 1 || c[0].Kind != syncstate.ConflictMissing {
				t.Fatalf("B should flag its edited file, got %+v", c)
			}
			_ = a
		},
	},
	{
		id: "C12", name: "merge base unavailable",
		run: func(t *testing.T) {
			// C1 with the base revision pruned: the two-way fallback still keeps
			// both edits (inside conflict markers if they can't be told apart).
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			h.Edit(a, "n.md", "1\n2\n3\n4\n5\n")
			h.Settle()
			h.Offline(a)
			h.Edit(a, "n.md", "1-A\n2\n3\n4\n5\n")
			h.Edit(b, "n.md", "1\n2\n3\n4\n5-B\n")
			h.Settle()
			h.drive.PruneRevisions(h.drive.fileNamed(t, "n.md").ID)
			h.Online(a)
			h.Settle()
			got, _ := a.vault.GetText("n.md")
			if !strings.Contains(got, "1-A") || !strings.Contains(got, "5-B") {
				t.Fatalf("an edit was lost without a merge base: %q", got)
			}
			h.assertAgree()
		},
	},
	{
		id: "C13", name: "name collision across platforms",
		run: func(t *testing.T) {
			// Latent bug, interim: names differing only by case are both kept (this
			// fake vault is case-sensitive) and logged.
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			h.Edit(a, "Note.md", "upper\n")
			h.Settle()
			h.Edit(b, "note.md", "lower\n")
			h.Settle()
			h.AssertConverged("upper", "lower")
			if !logged(a, "differ only by case") {
				t.Fatalf("the case-only clash wasn't logged")
			}
		},
	},
	{
		id: "C14", name: "external change",
		run: func(t *testing.T) {
			// Latent bug, interim: an edit by another app (no write stamp) syncs as
			// usual and is logged.
			h := newHarness(t, "A")
			a := h.Device("A")
			h.Edit(a, "n.md", "v1\n")
			h.Settle()
			h.drive.ExternalEdit(t, "n.md", "edited elsewhere\n")
			h.Settle()
			if got, _ := a.vault.GetText("n.md"); got != "edited elsewhere\n" {
				t.Fatalf("the external edit wasn't pulled: %q", got)
			}
			if !logged(a, "changed outside VaultShare") {
				t.Fatalf("the external change wasn't logged")
			}
			h.AssertConverged("edited elsewhere")
		},
	},
	{
		id: "C15", name: "mass missing",
		run: func(t *testing.T) {
			// More than the threshold of synced files purged on Drive: the guard
			// pauses sync and holds them all for review; nothing is deleted.
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			n := massMissingThreshold + 3
			for i := range n {
				h.Edit(a, fmt.Sprintf("m%02d.md", i), fmt.Sprintf("m %d\n", i))
			}
			h.Settle()
			for i := range n {
				h.drive.PurgeFile(h.drive.fileNamed(t, fmt.Sprintf("m%02d.md", i)).ID)
			}
			h.Step(b)
			if !b.eng.IsPaused() || len(b.eng.ListConflicts()) != n {
				t.Fatalf("B: paused=%v, %d held; want paused and %d held", b.eng.IsPaused(), len(b.eng.ListConflicts()), n)
			}
			if files := b.contents(); len(files) != n {
				t.Fatalf("B deleted local files: %d left of %d", len(files), n)
			}
		},
	},
	{
		id: "C16", name: "unresolved merge markers",
		run: func(t *testing.T) {
			// Two devices create the same note while one is offline; with no
			// common base the merge keeps both versions inside conflict markers.
			// Handling "manual": both devices flag it and hold the same content.
			h := newHarness(t, "A", "B")
			a, b := h.Device("A"), h.Device("B")
			h.Offline(a)
			h.Edit(a, "m.md", "from A\n")
			h.Edit(b, "m.md", "from B\n")
			h.Settle()
			h.Online(a)
			h.AssertConvergedWithConflicts(map[string]string{"m.md": "markers"}, "from A", "from B")
		},
	},
}

func TestConflictCatalogue(t *testing.T) {
	for _, c := range conflictCases {
		t.Run(c.id+" "+c.name, func(t *testing.T) {
			if c.enabledIn != "" {
				t.Skip("enabled in " + c.enabledIn)
			}
			c.run(t)
		})
	}
}
