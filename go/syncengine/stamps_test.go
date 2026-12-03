package syncengine

import (
	"context"
	"regexp"
	"testing"

	"vaultshare/go/gdrive"
	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// fileNamed returns the Drive file called name (trashed or not), failing the
// test unless there is exactly one.
func (d *fakeDrive) fileNamed(t *testing.T, name string) gdrive.DriveFile {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	var found []gdrive.DriveFile
	for _, n := range d.nodes {
		if n.file.Name == name {
			found = append(found, n.file)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one Drive file named %q, found %d", name, len(found))
	}
	return found[0]
}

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
