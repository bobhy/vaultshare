package syncengine

import (
	"context"
	"strings"
	"testing"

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
	s.mu.Lock()
	notified := strings.Contains(strings.Join(s.notices, "\n"), "different Google account")
	s.mu.Unlock()
	if !notified {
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
