package syncengine

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"

	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

func TestLoginHoldsSyncUntilAccountConfirmed(t *testing.T) {
	eng, _, d, _ := startedEngine(t, settings.DefaultSettings())
	var blockedDuringCheck bool
	d.onAccountID = func() { blockedDuringCheck = eng.syncBlocked() }

	if err := eng.SetRefreshToken(context.Background(), "tok-2"); err != nil {
		t.Fatalf("SetRefreshToken: %v", err)
	}
	if !blockedDuringCheck {
		t.Fatalf("sync was allowed to run while the new login's account was unconfirmed")
	}
	if eng.syncBlocked() {
		t.Fatalf("sync still blocked after the account was confirmed")
	}
}

func TestClearAllStateKeepsDriveAccount(t *testing.T) {
	ctx := context.Background()
	eng, v, d, s := startedEngine(t, settings.DefaultSettings())
	if err := eng.ClearAllState(ctx); err != nil {
		t.Fatalf("ClearAllState: %v", err)
	}
	if got := eng.cache.DriveAccount().PermissionID; got != "acct-1" {
		t.Fatalf("recorded account after clearing = %q, want acct-1", got)
	}

	// Sync starts over under the same account; a later login with another one
	// must still be detected.
	if err := eng.cache.PutSyncRoot(ctx, syncstate.SyncRootMeta{RootFolderID: d.rootID, RootFolderName: "MyVault"}); err != nil {
		t.Fatalf("PutSyncRoot: %v", err)
	}
	syncedNote(t, eng, v, d, d.rootID, "a.md", "one")
	d.mu.Lock()
	d.accountID = "acct-2"
	d.mu.Unlock()
	if err := eng.SetRefreshToken(ctx, "tok-2"); err != nil {
		t.Fatalf("SetRefreshToken: %v", err)
	}
	if rec, ok := eng.cache.GetFile("a.md"); ok && rec.LastSynced != nil {
		t.Fatalf("an account switch after Clear all wasn't detected")
	}
	if !strings.Contains(noticesOf(s), "different Google account") {
		t.Fatalf("expected the account-changed Notice")
	}
}

func TestStartWithFailedAccountResetNeedsLogin(t *testing.T) {
	ctx := context.Background()
	store := &faultyStore{Store: syncstate.NewMemoryStore()}
	eng, v, d, _, _ := newTestEngineWithStore(t, store)
	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(eng.Stop)
	syncedNote(t, eng, v, d, d.rootID, "a.md", "one")

	d.mu.Lock()
	d.accountID = "acct-2"
	d.mu.Unlock()
	store.mu.Lock()
	store.failReset = true
	store.mu.Unlock()
	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if !eng.NeedsLogin() {
		t.Fatalf("a detected account switch whose reset failed must not keep syncing")
	}
	if got := eng.cache.DriveAccount().PermissionID; got != "acct-1" {
		t.Fatalf("recorded account = %q; the new account must not be recorded before its reset succeeds", got)
	}
}

// TestStartupAccountSwitchResetsAndRediffs: a different Google account found by
// the startup job resets the sync scope, drops what the old scope queued, and
// diffs the vault again against the empty scope.
func TestStartupAccountSwitchResetsAndRediffs(t *testing.T) {
	ctx := context.Background()
	store := syncstate.NewMemoryStore()
	if err := store.PutMeta(ctx, syncstate.MetaKeyDriveAccount, syncstate.DriveAccountMeta{PermissionID: "old-account"}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutFile(ctx, syncstate.FileRecord{Path: "a.md", LastSynced: &syncstate.SyncedBaseline{DriveFileID: "old-id", LastSyncedRevisionID: "r1"}}); err != nil {
		t.Fatal(err)
	}
	eng, v, _, _, _ := newTestEngineWithStore(t, store) // the fake signs in as acct-1
	v.SetFile("a.md", "hello", 1_700_000_000_100)
	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", false); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if rec, ok := eng.cache.GetFile("a.md"); ok && rec.LastSynced != nil {
		t.Fatalf("the old account's baseline survived the switch: %+v", rec.LastSynced)
	}
	if eng.cache.DriveAccount().PermissionID != "acct-1" {
		t.Fatalf("the new account wasn't recorded")
	}
	if err := eng.TriggerFullScan(ctx); err != nil {
		t.Fatalf("initial Full Scan after reset: %v", err)
	}
	if !eng.isQueuedForTest("a.md") {
		t.Fatalf("the vault wasn't scanned again after the reset")
	}
}

// TestStartupJobStoppedQuietly: stopping the loops while the startup job waits
// for the account-check lease shows no "can't confirm" notice: a cancelled wait
// is not a failed check.
func TestStartupJobStoppedQuietly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		store := syncstate.NewMemoryStore()
		if err := store.PutMeta(ctx, syncstate.MetaKeyDriveAccount, syncstate.DriveAccountMeta{PermissionID: "acct-1", CheckPending: true}); err != nil {
			t.Fatal(err)
		}
		eng, _, _, _, sink := newTestEngineWithStore(t, store)
		// Hold the account-check lease, as a login in progress would.
		release, err := eng.acquireLease(ctx, []string{accountLeaseKey})
		if err != nil {
			t.Fatal(err)
		}
		if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
			t.Fatalf("Start: %v", err)
		}
		eng.SetVisible(true)
		synctest.Wait() // wait until the startup job blocks on the lease
		eng.Stop()      // cancels the startup job's wait
		release()
		if strings.Contains(noticesOf(sink), "can't yet confirm") {
			t.Fatalf("stopping showed a false account notice: %q", noticesOf(sink))
		}
	})
}
