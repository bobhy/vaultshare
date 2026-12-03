package syncengine

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"vaultshare/go/settings"
)

// TestEditThenRenameUploadsTheEdit (remediation B2.5): an edit still in its
// hold-down when the note is renamed reaches Drive under the new name without
// waiting for a Full Scan. A rename alone uploads nothing.
func TestEditThenRenameUploadsTheEdit(t *testing.T) {
	cases := []struct {
		name    string
		edit    bool
		want    string
		uploads int // content uploads after the rename
	}{
		{"edit in the hold-down, then rename", true, "v2", 1},
		{"rename only", false, "v1", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				cfg := settings.DefaultSettings()
				cfg.FullScanIntervalMin = 24 * 60 // no periodic Full Scan to find the edit instead
				eng, drive, vault, _ := virtualEngine(t, cfg, nil)
				localEdit(t, eng, vault, "n.md", "v1", "create")
				time.Sleep(time.Minute)
				synctest.Wait()

				if tc.edit {
					localEdit(t, eng, vault, "n.md", "v2", "modify")
				}
				uploads := 0
				drive.mu.Lock()
				drive.beforeUpdateHook = func(string) { uploads++ }
				drive.mu.Unlock()
				if err := vault.Rename(ctx, "n.md", "m.md"); err != nil {
					t.Fatal(err)
				}
				if err := eng.OnVaultEvent(ctx, settings.VaultEventPayload{Kind: "rename", OldPath: "n.md", Path: "m.md"}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Minute)
				synctest.Wait()

				if !driveHasFile(drive, "m.md", tc.want) {
					t.Fatalf("m.md on Drive isn't %q a minute after the rename", tc.want)
				}
				drive.mu.Lock()
				defer drive.mu.Unlock()
				if uploads != tc.uploads {
					t.Fatalf("%d content uploads after the rename, want %d", uploads, tc.uploads)
				}
			})
		})
	}
}
