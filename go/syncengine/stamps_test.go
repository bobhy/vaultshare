package syncengine

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestEngineCreatesClientIDOnceAndKeepsIt(t *testing.T) {
	ctx := context.Background()
	store := syncstate.NewMemoryStore()
	eng, _, _, _, _ := newTestEngineWithStore(t, store)
	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	id := eng.cache.ClientID().ID
	if !uuidV4.MatchString(id) {
		t.Fatalf("client ID %q is not a version 4 UUID", id)
	}
	eng.Stop()

	again, _, _, _, _ := newTestEngineWithStore(t, store)
	if err := again.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("restart: %v", err)
	}
	defer again.Stop()
	if got := again.cache.ClientID().ID; got != id {
		t.Fatalf("client ID changed across a restart: %q -> %q", id, got)
	}

	if err := again.ClearAllState(ctx); err != nil {
		t.Fatalf("ClearAllState: %v", err)
	}
	if got := again.cache.ClientID().ID; !uuidV4.MatchString(got) {
		t.Fatalf("after ClearAllState the engine has no valid client ID: %q", got)
	}
}

// TestWritesCarryThisClientsStamp covers rewrite plan P2.7: a create, an
// upload, a merged upload and a trash each carry this client's ID and the
// revision the change started from.
func TestWritesCarryThisClientsStamp(t *testing.T) {
	h := newHarness(t, "A", "B")
	a, b := h.Device("A"), h.Device("B")
	idA, idB := a.eng.cache.ClientID().ID, b.eng.cache.ClientID().ID
	if idA == idB {
		t.Fatalf("two devices share client ID %q", idA)
	}

	h.Edit(a, "n.md", "1\n2\n3\n")
	h.Settle()
	created := h.drive.fileNamed(t, "n.md")
	if want := (syncstate.Stamp{Client: idA}); created.Write == nil || *created.Write != want {
		t.Fatalf("create stamp = %+v, want %+v", created.Write, want)
	}

	h.Edit(a, "n.md", "1\n2\n3\n4\n")
	h.Settle()
	updated := h.drive.fileNamed(t, "n.md")
	if want := (syncstate.Stamp{Client: idA, Base: created.HeadRevisionID}); updated.Write == nil || *updated.Write != want {
		t.Fatalf("upload stamp = %+v, want %+v (base = the revision A edited)", updated.Write, want)
	}

	// B edits the top while A, offline, edits the bottom; A merges B's head in.
	h.Offline(a)
	h.Edit(a, "n.md", "1\n2\n3\n4-A\n")
	h.Edit(b, "n.md", "1-B\n2\n3\n4\n")
	h.Settle()
	headB := h.drive.fileNamed(t, "n.md")
	h.Online(a)
	h.Settle()
	merged := h.drive.fileNamed(t, "n.md")
	if want := (syncstate.Stamp{Client: idA, Base: headB.HeadRevisionID}); merged.Write == nil || *merged.Write != want {
		t.Fatalf("merged upload stamp = %+v, want %+v (base = the head merged in)", merged.Write, want)
	}

	h.Delete(b, "n.md")
	h.Settle()
	trashed := h.drive.fileNamed(t, "n.md")
	if !trashed.Trashed || !trashed.ExplicitlyTrashed {
		t.Fatalf("n.md not trashed explicitly: %+v", trashed)
	}
	if want := (syncstate.Stamp{Client: idB, Base: merged.HeadRevisionID}); trashed.Trash == nil || *trashed.Trash != want {
		t.Fatalf("trash stamp = %+v, want %+v", trashed.Trash, want)
	}
	if trashed.Write == nil || *trashed.Write != *merged.Write {
		t.Fatalf("trash changed the write stamp: %+v, want %+v", trashed.Write, merged.Write)
	}
}

// TestCrashAfterUploadRebaselines covers db-design.md §3 (crash between an
// upload and its baseline write): Drive's head is this client's upload, the
// DB never recorded it, and the local file matches. The next resolve
// re-baselines without a transfer and takes the head's stamp, so the baseline
// counts as written here again.
func TestCrashAfterUploadRebaselines(t *testing.T) {
	cases := []struct {
		name string
		// upload puts this client's write on Drive as if the crash came right
		// after it; it returns the Drive file.
		upload func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, stamp syncstate.Stamp) gdrive.DriveFile
	}{
		{"new file", func(t *testing.T, _ *Engine, v *fakeVault, d *fakeDrive, stamp syncstate.Stamp) gdrive.DriveFile {
			v.SetFile("n.md", "mine\n", 1_700_000_001_000)
			df, err := d.CreateFile(context.Background(), d.rootID, "n.md", gdrive.ContentMimeType("n.md"),
				1_700_000_001_000, []byte("mine\n"), stamp)
			if err != nil {
				t.Fatal(err)
			}
			return df
		}},
		{"edit of a synced file", func(t *testing.T, eng *Engine, v *fakeVault, d *fakeDrive, stamp syncstate.Stamp) gdrive.DriveFile {
			old := syncedNote(t, eng, v, d, d.rootID, "n.md", "old\n")
			v.SetFile("n.md", "mine\n", 1_700_000_001_000)
			stamp.Base = old.HeadRevisionID
			df, err := d.UpdateFile(context.Background(), old.ID, gdrive.ContentMimeType("n.md"),
				1_700_000_001_000, []byte("mine\n"), stamp)
			if err != nil {
				t.Fatal(err)
			}
			return df
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, v, d, _ := startedEngine(t, settings.DefaultSettings())
			own := eng.cache.ClientID().ID
			head := tc.upload(t, eng, v, d, syncstate.Stamp{Client: own})
			transfers := 0
			d.beforeCreateHook = func() { transfers++ }
			d.beforeUpdateHook = func(string) { transfers++ }
			d.onDownloadFile = func(string) { transfers++ }

			if err := eng.resolvePath(context.Background(), "n.md"); err != nil {
				t.Fatalf("resolvePath: %v", err)
			}
			if transfers != 0 {
				t.Fatalf("%d transfers, want a re-baseline without one", transfers)
			}
			rec, ok := eng.cache.GetFile("n.md")
			if !ok || rec.LastSynced == nil || rec.LastSynced.LastSyncedRevisionID != head.HeadRevisionID {
				t.Fatalf("baseline %+v, want the head revision %q", rec.LastSynced, head.HeadRevisionID)
			}
			if !rec.LastSynced.AuthoredBy(own) {
				t.Fatalf("baseline stamp %+v: not authored here", rec.LastSynced.Write)
			}
		})
	}
}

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

	t.Run("pruned revision settles without false conflict", func(t *testing.T) {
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
	})
}

// TestManualKeepLocalStampsResolvedDriveHead verifies that manual "Keep local"
// stamps the upload with the Drive head revision it explicitly overrides, so
// peers do not misinterpret the resolution as a C3 lost write.
func TestManualKeepLocalStampsResolvedDriveHead(t *testing.T) {
	ctx := context.Background()
	cfg := settings.DefaultSettings()
	cfg.SyncResolution = []string{settings.ResolutionMerge, settings.ResolutionManual}
	h := newHarness(t, "A", "B")
	a, b := h.Device("A"), h.Device("B")
	if err := a.eng.UpdateSettings(ctx, cfg); err != nil {
		t.Fatalf("A UpdateSettings: %v", err)
	}
	if err := b.eng.UpdateSettings(ctx, cfg); err != nil {
		t.Fatalf("B UpdateSettings: %v", err)
	}
	idA := a.eng.cache.ClientID().ID

	h.Edit(a, "pic.png", "\x89PNG\r\n\x1a\n\x00v0")
	h.Settle()

	h.Offline(a)
	h.Edit(a, "pic.png", "\x89PNG\r\n\x1a\n\x00vA")
	h.Edit(b, "pic.png", "\x89PNG\r\n\x1a\n\x00vB")
	h.Settle()
	headB := h.drive.fileNamed(t, "pic.png")

	h.Online(a)
	h.Settle()
	conflicts := a.eng.ListConflicts()
	if len(conflicts) != 1 || conflicts[0].Path != "pic.png" || conflicts[0].Kind != syncstate.ConflictVersions {
		t.Fatalf("expected ConflictVersions on A for pic.png, got %+v", conflicts)
	}

	if err := a.eng.ResolveVersionConflict(ctx, settings.ResolveVersionConflictRequest{
		Path:   "pic.png",
		Winner: "local",
	}); err != nil {
		t.Fatalf("ResolveVersionConflict: %v", err)
	}
	resolved := h.drive.fileNamed(t, "pic.png")
	wantStamp := syncstate.Stamp{Client: idA, Base: headB.HeadRevisionID}
	if resolved.Write == nil || *resolved.Write != wantStamp {
		t.Fatalf("manual Keep local stamp = %+v, want %+v", resolved.Write, wantStamp)
	}

	h.Settle()
	if c := b.eng.ListConflicts(); len(c) != 0 {
		t.Fatalf("B reopened conflicts after manual Keep local: %+v", c)
	}
	h.AssertConverged("vA")
}
