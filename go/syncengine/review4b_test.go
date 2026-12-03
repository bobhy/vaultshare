package syncengine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"vaultshare/go/settings"
	"vaultshare/go/syncstate"
)

// Regression tests for the 4b review round (rewrite plan, 2026-12-02).

// TestStartupAccountSwitchResetsAndRediffs (finding 4): a different Google
// account found by the startup job resets the sync scope, drops what the old
// scope queued, and diffs the vault again against the empty scope.
func TestStartupAccountSwitchResetsAndRediffs(t *testing.T) {
	ctx := context.Background()
	store := syncstate.NewMemoryStore()
	_ = store.PutMeta(ctx, syncstate.MetaKeyDriveAccount, syncstate.DriveAccountMeta{PermissionID: "old-account"})
	_ = store.PutFile(ctx, syncstate.FileRecord{Path: "a.md", LastSynced: &syncstate.SyncedBaseline{DriveFileID: "old-id", LastSyncedRevisionID: "r1"}})
	eng, v, _, _, _ := newTestEngineWithStore(t, store) // the fake signs in as acct-1
	t.Cleanup(eng.Close)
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
	if !eng.isQueuedForTest("a.md") {
		t.Fatalf("the vault wasn't diffed again after the reset")
	}
}

// TestStartupJobStoppedQuietly (finding 7): stopping the loops while the
// startup job waits for the account-check lease shows no "can't confirm"
// notice: a cancelled wait is not a failed check.
func TestStartupJobStoppedQuietly(t *testing.T) {
	ctx := context.Background()
	store := syncstate.NewMemoryStore()
	_ = store.PutMeta(ctx, syncstate.MetaKeyDriveAccount, syncstate.DriveAccountMeta{PermissionID: "acct-1", CheckPending: true})
	eng, _, _, _, sink := newTestEngineWithStore(t, store)
	t.Cleanup(eng.Close)
	// Hold the account-check lease, as a login in progress would.
	release, err := eng.acquireLease(ctx, []string{accountLeaseKey})
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Start(ctx, settings.DefaultSettings(), "MyVault", true); err != nil {
		t.Fatalf("Start: %v", err)
	}
	time.Sleep(50 * time.Millisecond) // let the startup job reach the lease
	eng.Stop()                        // cancels the startup job's wait
	release()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, n := range sink.notices {
		if strings.Contains(n, "can't yet confirm") {
			t.Fatalf("stopping showed a false account notice: %q", n)
		}
	}
}

// drainOneBatch queues paths as one feed page of a change batch.
func drainOneBatch(t *testing.T, eng *Engine, paths []string) {
	t.Helper()
	eng.addToBatch(paths)
}

// TestBatchNotCommittedPastUnrunTask (finding 8): a task handed back unrun, or
// cancelled, keeps its batch's token from being committed.
func TestBatchNotCommittedPastUnrunTask(t *testing.T) {
	for _, stopErr := range []error{errJobReturned, context.Canceled} {
		t.Run(stopErr.Error(), func(t *testing.T) {
			eng, _, _, _ := startedEngine(t, settings.DefaultSettings())
			drainOneBatch(t, eng, []string{"a.md"})
			task := eng.takeJobIgnoringHoldsForTest()
			token := call(eng, func(r chan string) any { return msgJobDone{task: task, err: stopErr, reply: r} })
			drained := call(eng, func(r chan string) any { return msgBatchDrained{newStartToken: "tok-new", reply: r} })
			if token != "" || drained != "" {
				t.Fatalf("token committed past an unrun task (done=%q drained=%q)", token, drained)
			}
		})
	}
}

// TestBatchWaitsForRequeuedPath (finding 9): a path queued again by a later page
// while its first task runs keeps the batch open until both tasks finish.
func TestBatchWaitsForRequeuedPath(t *testing.T) {
	eng, _, _, _ := startedEngine(t, settings.DefaultSettings())
	drainOneBatch(t, eng, []string{"a.md"})
	first := eng.takeJobIgnoringHoldsForTest()
	eng.addToBatch([]string{"a.md"}) // a later page, while the first task runs
	if got := call(eng, func(r chan string) any { return msgBatchDrained{newStartToken: "tok-new", reply: r} }); got != "" {
		t.Fatalf("drain committed %q with tasks outstanding", got)
	}
	if got := call(eng, func(r chan string) any { return msgJobDone{task: first, reply: r} }); got != "" {
		t.Fatalf("the first task committed %q while the requeued one waits", got)
	}
	if !eng.isPendingRemote("a.md") {
		t.Fatalf("the requeued path lost its pending mark")
	}
	second := eng.takeJobIgnoringHoldsForTest()
	if got := call(eng, func(r chan string) any { return msgJobDone{task: second, reply: r} }); got != "tok-new" {
		t.Fatalf("the last task should commit the drain's token, got %q", got)
	}
}

// TestFailedTaskKeepsPendingMark (finding 10): a failed task keeps its path in
// pendingRemote, so the retry is still known as a remote change.
func TestFailedTaskKeepsPendingMark(t *testing.T) {
	eng, _, _, _ := startedEngine(t, settings.DefaultSettings())
	drainOneBatch(t, eng, []string{"a.md"})
	task := eng.takeJobIgnoringHoldsForTest()
	call(eng, func(r chan string) any { return msgJobDone{task: task, err: errors.New("download failed"), reply: r} })
	if !eng.isPendingRemote("a.md") {
		t.Fatalf("a failed task dropped the path's pending mark")
	}
}
