package syncengine

// The conflict catalogue as tests (rewrite plan P1.4): one multi-engine case per
// conflict C1–C16 in dev-docs/sync-engine-design.md §8, named by its ID. A case
// for behavior that isn't built yet is skipped, naming the plan item that will
// enable it; that item turns the skip into a passing test.

import (
	"testing"
)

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
	{id: "C3", name: "lost write", enabledIn: "P5.3: needs write stamps"},
	{
		id: "C4", name: "duplicate file",
		run: func(t *testing.T) {
			// Both devices create the same path; B's create lands between A's
			// check and A's create, so Drive briefly holds two files.
			// Handling "same": asserts one file and agreement, not which content
			// survives (today the newer one replaces the other without a merge).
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
			h.AssertConverged()
		},
	},
	{
		id: "C5", name: "duplicate folder",
		enabledIn: "P5.5: on the baseline code the second folder is never consolidated and its files never reach any vault",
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
	{id: "C6", name: "edit versus trash", enabledIn: "P5.4: needs trash stamps and the manual choice"},
	{id: "C7", name: "missing without trash", enabledIn: "P5.8: manual choice for a missing side"},
	{id: "C8", name: "rename versus rename", enabledIn: "P5.6: latent bug, interim handling"},
	{id: "C9", name: "rename onto an occupied path", enabledIn: "P5.6: handled as C4"},
	{id: "C10", name: "write into a trashed or removed folder", enabledIn: "P5.6: latent bug, interim handling"},
	{id: "C11", name: "folder trash versus change inside", enabledIn: "P5.4: needs explicitlyTrashed on DriveFile (P2.2)"},
	{id: "C12", name: "merge base unavailable", enabledIn: "P5.7: two-way fallback on a pruned base"},
	{id: "C13", name: "name collision across platforms", enabledIn: "P5.6: latent bug, treated as C4"},
	{id: "C14", name: "external change", enabledIn: "P5.6: latent bug, needs write stamps"},
	{id: "C15", name: "mass missing", enabledIn: "P5.8: multi-device case of the mass-deletion guard"},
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
