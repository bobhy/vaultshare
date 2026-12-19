package syncstate

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"sync"
	"testing"
)

func newLoadedCache(t *testing.T) (*MemoryStore, *Cache) {
	t.Helper()
	store := NewMemoryStore()
	return store, reloadCache(t, store)
}

func reloadCache(t *testing.T, store Store) *Cache {
	t.Helper()
	cache := NewCache(store)
	if err := cache.LoadAll(context.Background()); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	return cache
}

type yieldingStore struct {
	Store
}

func (s *yieldingStore) PutFile(ctx context.Context, rec FileRecord) error {
	runtime.Gosched()
	return s.Store.PutFile(ctx, rec)
}

func TestCacheDriveIDsAndMigrateFilePath(t *testing.T) {
	ctx := context.Background()
	_, cache := newLoadedCache(t)

	rec := FileRecord{
		Path:     "Notes/Old.md",
		MimeType: "text/markdown",
		LastSynced: &SyncedBaseline{
			DriveFileID:          "drv-1",
			LastSyncedRevisionID: "rev-42",
		},
		DriveVersions: []DriveVersionState{
			{FileID: "drv-1", Name: "Old.md"},
			{FileID: "drv-dup", Name: "Old.md"},
		},
		Conflict: &ConflictState{Kind: ConflictVersions, Summary: "2 duplicates"},
	}
	if err := cache.PutFile(ctx, rec); err != nil {
		t.Fatalf("PutFile: %v", err)
	}

	wantIDs := []string{"drv-1", "drv-dup"}
	got, ok := cache.GetFile("Notes/Old.md")
	if !ok || !reflect.DeepEqual(got.DriveFileIDs, wantIDs) {
		t.Fatalf("DriveFileIDs = %v, want %v", got.DriveFileIDs, wantIDs)
	}

	if byID, found := cache.GetFileByDriveID("drv-dup"); !found || byID.Path != "Notes/Old.md" {
		t.Fatalf("GetFileByDriveID(drv-dup) = (%+v, %v)", byID, found)
	}
	if counts := cache.ConflictCounts(); counts.Versions != 1 || counts.Total != 1 {
		t.Fatalf("ConflictCounts = %+v", counts)
	}

	// Rename/migrate path while preserving LastSyncedRevisionID.
	migrated := got
	migrated.Conflict = nil
	migrated.DriveVersions = []DriveVersionState{{FileID: "drv-1", Name: "New.md"}}
	if err := cache.MigrateFilePath(ctx, "Notes/Old.md", "Notes/New.md", migrated); err != nil {
		t.Fatalf("MigrateFilePath: %v", err)
	}

	if _, exists := cache.GetFile("Notes/Old.md"); exists {
		t.Fatal("old path still present after MigrateFilePath")
	}
	if _, exists := cache.GetFileByDriveID("drv-dup"); exists {
		t.Fatal("stale duplicate drive ID still indexed after MigrateFilePath")
	}
	after, ok := cache.GetFileByDriveID("drv-1")
	if !ok || after.Path != "Notes/New.md" || after.LastSynced.LastSyncedRevisionID != "rev-42" {
		t.Fatalf("after MigrateFilePath: got (%+v, %v)", after, ok)
	}
	if counts := cache.ConflictCounts(); counts.Total != 0 {
		t.Fatalf("ConflictCounts after clearing conflict = %+v", counts)
	}
}

func TestCacheDuplicateFoldersAndPathResolution(t *testing.T) {
	ctx := context.Background()
	_, cache := newLoadedCache(t)

	if err := cache.PutSyncRoot(ctx, SyncRootMeta{
		VaultShareFolderID: "vs-id",
		RootFolderID:       "root-id",
		RootFolderName:     "Vault",
	}); err != nil {
		t.Fatalf("PutSyncRoot: %v", err)
	}

	folders := []FolderRecord{
		{DriveFolderID: "f-a1", ParentID: "root-id", Name: "Work", Path: "Work"},
		{DriveFolderID: "f-a2", ParentID: "root-id", Name: "Work", Path: "Work"},
		{DriveFolderID: "f-sub", ParentID: "f-a1", Name: "Projects", Path: "Work/Projects"},
		{DriveFolderID: "f-trash", ParentID: "root-id", Name: "Old", Path: "Old", Trashed: true},
	}
	if err := cache.PutFolders(ctx, folders); err != nil {
		t.Fatalf("PutFolders: %v", err)
	}

	if dups := cache.GetFoldersByPath("Work"); len(dups) != 2 {
		t.Fatalf("GetFoldersByPath(Work) len = %d, want 2", len(dups))
	}
	if trashed := cache.GetFoldersByPath("Old"); len(trashed) != 0 {
		t.Fatalf("trashed folder leaked into GetFoldersByPath: %v", trashed)
	}

	if rel, inScope := cache.ResolveFolderPath("f-sub"); !inScope || rel != "Work/Projects" {
		t.Fatalf("ResolveFolderPath(f-sub) = (%q, %v)", rel, inScope)
	}
	if rel, inScope := cache.ResolveFolderPath("root-id"); !inScope || rel != "" {
		t.Fatalf("ResolveFolderPath(root-id) = (%q, %v)", rel, inScope)
	}
	if _, inScope := cache.ResolveFolderPath("f-trash"); inScope {
		t.Fatal("trashed folder reported as inScope")
	}
	if _, inScope := cache.ResolveFolderPath("outside-id"); inScope {
		t.Fatal("unknown folder reported as inScope")
	}
}

func TestCacheMetaRoundTripAndResetSyncScope(t *testing.T) {
	ctx := context.Background()
	store, cache := newLoadedCache(t)

	for _, err := range []error{
		cache.PutClientID(ctx, ClientIDMeta{ID: "client-uuid"}),
		cache.PutEngineState(ctx, EngineStateMeta{Paused: true}),
		cache.PutSyncRoot(ctx, SyncRootMeta{RootFolderID: "r1", RootFolderName: "VaultA"}),
		cache.PutChangeToken(ctx, ChangeTokenMeta{StartPageToken: "tok-99", UpdatedAtMs: 1234}),
		cache.PutSession(ctx, SessionMeta{State: SessionStateDone, Policy: InitialPolicyMerge, StartedAtMs: 100, LastCompletedAtMs: 200, NextFolderID: "f-2"}),
		cache.PutRetryPaths(ctx, []string{"b.md", "a.md", "b.md", ""}),
		cache.PutDriveAccount(ctx, DriveAccountMeta{PermissionID: "perm-1"}),
		cache.PutFile(ctx, FileRecord{Path: "a.md", Conflict: &ConflictState{Kind: ConflictMarkers}}),
		cache.PutFolders(ctx, []FolderRecord{{DriveFolderID: "d1", ParentID: "r1", Name: "Sub", Path: "Sub"}}),
	} {
		if err != nil {
			t.Fatalf("seed meta/records: %v", err)
		}
	}

	// Reload fresh cache from same Store to verify persistence.
	reloaded := reloadCache(t, store)
	if reloaded.ClientID().ID != "client-uuid" || !reloaded.EngineState().Paused {
		t.Fatalf("client/engine meta mismatch: %+v %+v", reloaded.ClientID(), reloaded.EngineState())
	}
	if reloaded.ChangeToken().StartPageToken != "tok-99" || reloaded.Session().State != SessionStateDone || reloaded.Session().NextFolderID != "f-2" {
		t.Fatalf("token/session mismatch: %+v %+v", reloaded.ChangeToken(), reloaded.Session())
	}
	if got, want := reloaded.RetryPaths(), []string{"a.md", "b.md"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("retryPaths = %v, want %v", got, want)
	}
	if reloaded.DriveAccount().PermissionID != "perm-1" {
		t.Fatalf("driveAccount mismatch: %+v", reloaded.DriveAccount())
	}
	if c := reloaded.ConflictCounts(); c.Markers != 1 || c.Total != 1 {
		t.Fatalf("ConflictCounts mismatch: %+v", c)
	}

	// ResetSyncScope clears files/folders/syncRoot/changeToken/session but keeps clientId, engineState & driveAccount.
	if err := reloaded.ResetSyncScope(ctx); err != nil {
		t.Fatalf("ResetSyncScope: %v", err)
	}
	if len(reloaded.ListFiles()) != 0 || len(reloaded.ListFolders()) != 0 {
		t.Fatal("files/folders not cleared by ResetSyncScope")
	}
	sessAfterReset := reloaded.Session()
	if reloaded.ChangeToken().StartPageToken != "" || reloaded.SyncRoot().RootFolderID != "" || sessAfterReset.State != SessionStatePending || sessAfterReset.ForcePrompt || sessAfterReset.LastCompletedAtMs != 0 || len(reloaded.RetryPaths()) != 0 {
		t.Fatalf("syncRoot/changeToken/session/retryPaths not reset cleanly: tok=%+v root=%+v sess=%+v retries=%v", reloaded.ChangeToken(), reloaded.SyncRoot(), sessAfterReset, reloaded.RetryPaths())
	}
	reloadedAgain := reloadCache(t, store)
	if got := reloadedAgain.Session(); got != DefaultSessionMeta(false) {
		t.Fatalf("persisted session after ResetSyncScope = %+v, want %+v", got, DefaultSessionMeta(false))
	}
	if reloaded.ClientID().ID != "client-uuid" || !reloaded.EngineState().Paused {
		t.Fatal("clientId or engineState lost during ResetSyncScope")
	}
	if reloaded.DriveAccount().PermissionID != "perm-1" {
		t.Fatal("driveAccount lost during ResetSyncScope")
	}
}

func TestCacheWriteGatePreventsStoreMemoryInversion(t *testing.T) {
	ctx := context.Background()
	store := &yieldingStore{Store: NewMemoryStore()}
	cache := reloadCache(t, store)

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			rec := FileRecord{
				Path:        "shared.md",
				UpdatedAtMs: int64(n),
				LastSynced: &SyncedBaseline{
					DriveFileID: fmt.Sprintf("f-%d", n),
				},
			}
			if err := cache.PutFile(ctx, rec); err != nil {
				t.Errorf("PutFile(%d): %v", n, err)
			}
		}(i)
	}
	wg.Wait()

	cached, ok := cache.GetFile("shared.md")
	if !ok {
		t.Fatal("expected shared.md in Cache")
	}
	reloaded := reloadCache(t, store)
	persisted, ok := reloaded.GetFile("shared.md")
	if !ok {
		t.Fatal("expected shared.md in Store")
	}
	if !reflect.DeepEqual(cached, persisted) {
		t.Fatalf("Store/Cache diverged: cached=%+v persisted=%+v", cached, persisted)
	}
}

func TestClearAllKeepsDriveAccount(t *testing.T) {
	ctx := context.Background()
	store, cache := newLoadedCache(t)
	for _, err := range []error{
		cache.PutDriveAccount(ctx, DriveAccountMeta{PermissionID: "perm-1", CheckPending: true}),
		cache.PutClientID(ctx, ClientIDMeta{ID: "client-uuid"}),
		cache.PutSession(ctx, SessionMeta{State: SessionStateDone, Policy: InitialPolicyMerge, LastCompletedAtMs: 500}),
		cache.PutRetryPaths(ctx, []string{"x.md"}),
		cache.PutFile(ctx, FileRecord{Path: "a.md"}),
	} {
		if err != nil {
			t.Fatalf("seed ClearAll: %v", err)
		}
	}

	if err := cache.ClearAll(ctx); err != nil {
		t.Fatalf("ClearAll: %v", err)
	}
	reloaded := reloadCache(t, store)
	if got := reloaded.DriveAccount(); got.PermissionID != "perm-1" || !got.CheckPending {
		t.Fatalf("driveAccount after ClearAll = %+v; it must survive in the same write", got)
	}
	if cache.DriveAccount().PermissionID != "perm-1" {
		t.Fatalf("the cache dropped driveAccount on ClearAll")
	}
	if got := reloaded.Session(); got != DefaultSessionMeta(true) {
		t.Fatalf("persisted session after ClearAll = %+v, want %+v", got, DefaultSessionMeta(true))
	}
	if got := cache.Session(); got != DefaultSessionMeta(true) {
		t.Fatalf("cached session after ClearAll = %+v, want %+v", got, DefaultSessionMeta(true))
	}
	if reloaded.ClientID().ID != "" || len(reloaded.ListFiles()) != 0 || len(reloaded.RetryPaths()) != 0 {
		t.Fatalf("ClearAll must still clear everything else")
	}
}

type failingStore struct {
	Store
	err error
}

func (f *failingStore) PutFile(context.Context, FileRecord) error    { return f.err }
func (f *failingStore) DeleteFile(context.Context, string) error     { return f.err }
func (f *failingStore) PutFolders(context.Context, []FolderRecord) error { return f.err }
func (f *failingStore) DeleteFolder(context.Context, string) error   { return f.err }

func TestCacheQueriesDeletesAndWriteThroughRollback(t *testing.T) {
	ctx := context.Background()

	t.Run("ListDescendantFiles respects folder prefix boundaries", func(t *testing.T) {
		_, cache := newLoadedCache(t)
		for _, p := range []string{"Notes/a.md", "Notes/sub/b.md", "Notes2/c.md", "root.md"} {
			if err := cache.PutFile(ctx, FileRecord{Path: p}); err != nil {
				t.Fatal(err)
			}
		}
		got := cache.ListDescendantFiles("Notes")
		if len(got) != 2 || got[0].Path != "Notes/a.md" || got[1].Path != "Notes/sub/b.md" {
			t.Fatalf("ListDescendantFiles(Notes) = %+v", got)
		}
	})

	t.Run("DeleteFile, ListConflicts, GetFolder, DeleteFolder", func(t *testing.T) {
		_, cache := newLoadedCache(t)
		if err := cache.PutFile(ctx, FileRecord{
			Path:         "c.md",
			DriveFileIDs: []string{"d-1"},
			Conflict:     &ConflictState{Kind: ConflictMissing},
		}); err != nil {
			t.Fatal(err)
		}
		if conflicts := cache.ListConflicts(); len(conflicts) != 1 || conflicts[0].Path != "c.md" {
			t.Fatalf("ListConflicts = %+v", conflicts)
		}
		if counts := cache.ConflictCounts(); counts.Missing != 1 || counts.Total != 1 {
			t.Fatalf("ConflictCounts = %+v", counts)
		}
		if err := cache.DeleteFile(ctx, "c.md"); err != nil {
			t.Fatal(err)
		}
		if _, ok := cache.GetFile("c.md"); ok {
			t.Fatal("c.md still present after DeleteFile")
		}
		if _, ok := cache.GetFileByDriveID("d-1"); ok {
			t.Fatal("d-1 still indexed after DeleteFile")
		}
		if len(cache.ListConflicts()) != 0 {
			t.Fatal("conflict still listed after DeleteFile")
		}

		if err := cache.PutFolders(ctx, []FolderRecord{{DriveFolderID: "fld-1", ParentID: "root", Name: "Sub", Path: "Sub"}}); err != nil {
			t.Fatal(err)
		}
		if f, ok := cache.GetFolder("fld-1"); !ok || f.Name != "Sub" {
			t.Fatalf("GetFolder = (%+v, %v)", f, ok)
		}
		if err := cache.DeleteFolder(ctx, "fld-1"); err != nil {
			t.Fatal(err)
		}
		if _, ok := cache.GetFolder("fld-1"); ok {
			t.Fatal("fld-1 still present after DeleteFolder")
		}
	})

	t.Run("MigrateFilePath cleans stale indexes on overwritten destination", func(t *testing.T) {
		_, cache := newLoadedCache(t)
		if err := cache.PutFile(ctx, FileRecord{Path: "old.md", DriveFileIDs: []string{"id-old"}}); err != nil {
			t.Fatal(err)
		}
		if err := cache.PutFile(ctx, FileRecord{Path: "new.md", DriveFileIDs: []string{"id-stale"}}); err != nil {
			t.Fatal(err)
		}
		if err := cache.MigrateFilePath(ctx, "old.md", "new.md", FileRecord{Path: "new.md", DriveFileIDs: []string{"id-old"}}); err != nil {
			t.Fatal(err)
		}
		if _, ok := cache.GetFileByDriveID("id-stale"); ok {
			t.Fatal("overwritten destination's DriveFileID remained indexed")
		}
	})

	t.Run("ResolveFolderPath guards against empty syncRoot and parent cycles", func(t *testing.T) {
		_, cache := newLoadedCache(t)
		if _, ok := cache.ResolveFolderPath("any"); ok {
			t.Fatal("expected false when syncRoot is empty")
		}
		if err := cache.PutSyncRoot(ctx, SyncRootMeta{RootFolderID: "root"}); err != nil {
			t.Fatal(err)
		}
		if err := cache.PutFolders(ctx, []FolderRecord{
			{DriveFolderID: "a", ParentID: "b", Name: "A", Path: "A"},
			{DriveFolderID: "b", ParentID: "a", Name: "B", Path: "B"},
		}); err != nil {
			t.Fatal(err)
		}
		if _, ok := cache.ResolveFolderPath("a"); ok {
			t.Fatal("expected cycle to resolve as out-of-scope")
		}
	})

	t.Run("write-through failure leaves in-memory cache unchanged", func(t *testing.T) {
		mem := NewMemoryStore()
		if err := mem.PutFile(ctx, FileRecord{Path: "keep.md", DriveFileIDs: []string{"id-1"}}); err != nil {
			t.Fatal(err)
		}
		cache := reloadCache(t, &failingStore{Store: mem, err: errors.New("idb write failed")})
		if err := cache.PutFile(ctx, FileRecord{Path: "new.md"}); err == nil {
			t.Fatal("expected PutFile error")
		}
		if _, ok := cache.GetFile("new.md"); ok {
			t.Fatal("failed PutFile mutated in-memory cache")
		}
		if err := cache.DeleteFile(ctx, "keep.md"); err == nil {
			t.Fatal("expected DeleteFile error")
		}
		if _, ok := cache.GetFile("keep.md"); !ok {
			t.Fatal("failed DeleteFile removed record from in-memory cache")
		}
	})
}

func TestViewHashAndCacheIndex(t *testing.T) {
	ctx := context.Background()

	t.Run("ViewHash format and determinism", func(t *testing.T) {
		if got := ViewHash(""); got != "" {
			t.Fatalf("ViewHash empty = %q, want empty", got)
		}
		h1 := ViewHash("1u8tGn9IJ8orpkxz6WWqGWs_DnRRHDZ2b")
		h2 := ViewHash("1u8tGn9IJ8orpkxz6WWqGWs_DnRRHDZ2b")
		if h1 != h2 {
			t.Fatalf("ViewHash not deterministic: %q != %q", h1, h2)
		}
		if len(h1) != ViewHashLen {
			t.Fatalf("len(ViewHash) = %d, want %d", len(h1), ViewHashLen)
		}
		for _, ch := range h1 {
			isBase64URL := (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_'
			if !isBase64URL {
				t.Fatalf("ViewHash char %q is not base64url in %q", ch, h1)
			}
		}
	})

	t.Run("PathByViewHash stays in sync across Cache lifecycle", func(t *testing.T) {
		store, cache := newLoadedCache(t)
		h1, h2 := ViewHash("drv-1"), ViewHash("drv-dup")

		rec := FileRecord{
			Path: "Notes/A.md",
			LastSynced: &SyncedBaseline{
				DriveFileID: "drv-1",
			},
			DriveVersions: []DriveVersionState{
				{FileID: "drv-1", Name: "A.md"},
				{FileID: "drv-dup", Name: "A.md"},
			},
		}
		if err := cache.PutFile(ctx, rec); err != nil {
			t.Fatal(err)
		}
		if p, ok := cache.PathByViewHash(h1); !ok || p != "Notes/A.md" {
			t.Fatalf("PathByViewHash(h1) = (%q, %v)", p, ok)
		}
		if p, ok := cache.PathByViewHash(h2); !ok || p != "Notes/A.md" {
			t.Fatalf("PathByViewHash(h2) = (%q, %v)", p, ok)
		}

		// Reload populates reverse index from Store.
		reloaded := reloadCache(t, store)
		if p, ok := reloaded.PathByViewHash(h1); !ok || p != "Notes/A.md" {
			t.Fatalf("reloaded PathByViewHash(h1) = (%q, %v)", p, ok)
		}

		// MigrateFilePath remaps surviving ID and evicts removed duplicate.
		migrated := rec
		migrated.DriveVersions = []DriveVersionState{{FileID: "drv-1", Name: "B.md"}}
		if err := cache.MigrateFilePath(ctx, "Notes/A.md", "Notes/B.md", migrated); err != nil {
			t.Fatal(err)
		}
		if p, ok := cache.PathByViewHash(h1); !ok || p != "Notes/B.md" {
			t.Fatalf("after migrate PathByViewHash(h1) = (%q, %v)", p, ok)
		}
		if _, ok := cache.PathByViewHash(h2); ok {
			t.Fatal("stale duplicate hash remained after MigrateFilePath")
		}

		// DeleteFile removes hash.
		if err := cache.DeleteFile(ctx, "Notes/B.md"); err != nil {
			t.Fatal(err)
		}
		if _, ok := cache.PathByViewHash(h1); ok {
			t.Fatal("hash remained after DeleteFile")
		}

		// ResetSyncScope clears index.
		if err := cache.PutFile(ctx, FileRecord{Path: "C.md", DriveFileIDs: []string{"drv-c"}}); err != nil {
			t.Fatal(err)
		}
		if err := cache.ResetSyncScope(ctx); err != nil {
			t.Fatal(err)
		}
		if _, ok := cache.PathByViewHash(ViewHash("drv-c")); ok {
			t.Fatal("hash remained after ResetSyncScope")
		}

		// ClearAll clears index.
		if err := cache.PutFile(ctx, FileRecord{Path: "D.md", DriveFileIDs: []string{"drv-d"}}); err != nil {
			t.Fatal(err)
		}
		if err := cache.ClearAll(ctx); err != nil {
			t.Fatal(err)
		}
		if _, ok := cache.PathByViewHash(ViewHash("drv-d")); ok {
			t.Fatal("hash remained after ClearAll")
		}
	})
}
