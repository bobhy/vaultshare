# Sync State DB Design (Agent Spec)

Compact architectural reference for the VaultShare V2 IndexedDB persistence layer and in-memory cache.
Human-readable design docs live in Go `doc.go`/package godoc under `go/syncstate/` and `go/cmd/plugin/`.

## 1. Package Ownership & Runtime

- **Pure-Go core (`go/syncstate/`)**: Domain structs, `Store` interface, write-through `Cache`, and `MemoryStore` for native `go test ./go/...`.
  Zero `syscall/js` imports.
- **IndexedDB adapter (`go/cmd/plugin/idb_store.go`, `//go:build js && wasm`)**: Implements `syncstate.Store` over `window.indexedDB` via
  `github.com/bobhy/go-indexeddb` (`replace github.com/hack-pad/go-indexeddb => github.com/bobhy/go-indexeddb` in `go.mod`).
- **Boundary serialization**: Marshal/unmarshal one JSON blob per record (`JSON.parse` / `JSON.stringify`), never unpack fields via `syscall/js`.
- **DB naming & isolation**: `vaultshare-<vaultId>` where `vaultId` is a random 128-bit hex ID generated once per vault and stored in Obsidian's vault-scoped `app.saveLocalStorage('vaultshare:vaultId')` (distinct from v1 `vault-share-<name>`, immune to vault renames and slug collisions; refresh token uses `vaultshare-<vaultId>-refresh-token`).
- **Schema versioning**: `syncstate.IDBSchemaVersion = 2`. `openDBOnce` invokes `syncstate.RunSchemaMigrations` (`go/syncstate/schema.go`) to run sequential, non-destructive per-version steps (`v1`, `v2`, ...) that only create missing stores/indexes and never drop existing object stores or rows. On upgrade from a pre-release `v1` DB, existing stores remain intact and `Cache.LoadAll` defaults a missing `meta["session"]` to `SessionStatePending` (no pre-release `meta["fullScan"]` translation shim). If a future migration must change an existing store's `keyPath` or copy rows atomically inside `onupgradeneeded`, `github.com/bobhy/go-indexeddb` will need to expose `event.target.transaction` first.

## 2. Write-Through Cache & Secondary Indexes

`Cache` (`go/syncstate/`) loads all 3 stores once at startup via `Store.LoadAll(ctx)` (queues all 3 `getAll()` requests in one `readonly` transaction, awaits `tx.Await(ctx)`, and reads `.Result()`).

- **Write-through invariant**: All Store+Cache writes serialize through a context-aware channel `writeGate` (never holding `sync.Mutex` across
  IDB `Await`), persisting to `Store` (IDB) **first** and mutating in-memory maps **only after** IDB succeeds so Store and Cache never invert.
- **Read performance**: All hot lookups (`changes.list` parent-chain scope checks, conflict count badges, 1 Hz Sync Status snapshots, rename
  correlation) read O(1) from memory with zero IDB transactions.
- **In-memory indexes** maintained by `Cache`:
  - `filesByPath map[string]*FileRecord`
  - `driveIDToPath map[string]string` (every `fileId` in `LastSynced.DriveFileID` and `DriveVersions[*].FileID` → vault `path`)
  - `foldersByID map[string]*FolderRecord`
  - `foldersByPath map[string][]*FolderRecord` (slice tolerates duplicate-named Drive folders at the same path)
  - `conflictPaths map[string]string` (`path` → `ConflictState.Kind` for O(1) counts and Reconcile iteration)

## 3. Object Stores (3 Stores)

No `bases` blob store (revisions live in Drive via `lastSyncedRevisionId`) and no `pending_tasks` store (work queue lives in memory).

### Store 1: `files`
- **Primary key**: `path` (normalized vault-relative POSIX path, e.g. `"Notes/Ideas.md"`, no leading `/`).
- **Index**: `byDriveFileId` on `driveFileIds` (`unique: false`, `multiEntry: true`).

```go
type FileRecord struct {
	Path          string              `json:"path"`
	MimeType      string              `json:"mimeType"`
	LastSynced    *SyncedBaseline     `json:"lastSynced,omitempty"`
	Local         *LocalFileState     `json:"local,omitempty"`
	DriveVersions []DriveVersionState `json:"driveVersions,omitempty"`
	DriveFileIDs  []string            `json:"driveFileIds,omitempty"`
	Conflict      *ConflictState      `json:"conflict,omitempty"`
	UpdatedAtMs   int64               `json:"updatedAtMs"`
}

type SyncedBaseline struct {
	DriveFileID          string `json:"driveFileId"`
	LastSyncedRevisionID string `json:"lastSyncedRevisionId"`
	MD5                  string `json:"md5"`
	SHA256               string `json:"sha256"`
	Size                 int64  `json:"size"`
	LocalMtimeMs         int64  `json:"localMtimeMs"`
	DriveModifiedTime    string `json:"driveModifiedTime"` // RFC3339
	SyncedAtMs           int64  `json:"syncedAtMs"`
	// Write stamp of the baseline revision, whoever uploaded it; nil when that revision carried none.
	Write *Stamp `json:"write,omitempty"`
}

// Stamp records which client made a change to a Drive file and which revision it started from.
// The one type serves write stamps and trash stamps, in records and in `gdrive` (which already imports `syncstate`).
type Stamp struct {
	Client string `json:"client"`         // meta["clientId"] of the client that wrote (vsw) or trashed (vst)
	Base   string `json:"base,omitempty"` // headRevisionId it started from (vsb / vstb); "" on create
}

type LocalFileState struct {
	Size        int64  `json:"size"`
	MtimeMs     int64  `json:"mtimeMs"`
	MD5         string `json:"md5"`
	SHA256      string `json:"sha256"`
	DeletedAtMs int64  `json:"deletedAtMs,omitempty"` // short retention for delete+create rename matching
}

type DriveVersionState struct {
	FileID         string `json:"fileId"`
	ParentID       string `json:"parentId"`
	Name           string `json:"name"`
	MimeType       string `json:"mimeType"`
	ModifiedTime   string `json:"modifiedTime"`
	Size           int64  `json:"size"`
	MD5            string `json:"md5"`
	SHA256         string `json:"sha256"`
	HeadRevisionID string `json:"headRevisionId"`
	Trashed        bool   `json:"trashed,omitempty"`
	// Stamps and trash origin as last seen on Drive (nil = no stamp: changed outside the plugin).
	ExplicitlyTrashed bool   `json:"explicitlyTrashed,omitempty"`
	Write             *Stamp `json:"write,omitempty"` // vsw, vsb
	Trash             *Stamp `json:"trash,omitempty"` // vst, vstb
}

type ConflictState struct {
	Kind         string `json:"kind"` // "markers" | "versions" | "missing"
	DetectedAtMs int64  `json:"detectedAtMs"`
	Summary      string `json:"summary"`
}
```

- **Invariants**:
  - `DriveFileIDs` must be recomputed before every write as the sorted unique union of `LastSynced.DriveFileID` (if non-empty) and every
    `DriveVersions[i].FileID`.
  - `DriveVersions` slice natively captures 0, 1, or N duplicate-named Drive files at `path` for N-way merge and Reconcile UI listing.
  - `LastSynced.Write` is always the write stamp of `LastSyncedRevisionID`, copied from the Drive head in the same
    `PutFile` that advances the baseline, whether this client uploaded that revision or pulled it. There is no separate flag to keep in
    step: "authored here" is derived, `Write != nil && Write.Client == meta["clientId"].ID` (`SyncedBaseline.AuthoredBy(clientID)`).
    This is what lets a client find out later that its own upload was replaced (`sync-engine-design.md` §7, Lost-write detection).
  - `MigrateFilePath` carries `Write` unchanged, like `LastSyncedRevisionID`.
  - `ConflictState.Kind` is `"markers" | "versions" | "missing"`. The conflicts of `sync-engine-design.md` §8 that wait for the user
    are recorded as one of these three (decision D2, 2026-12-01); none needed a kind of its own.

### Store 2: `folders`
- **Primary key**: `driveFolderId`.
- **Index**: `byPath` on `path` (`unique: false`).

```go
type FolderRecord struct {
	DriveFolderID string `json:"driveFolderId"`
	ParentID      string `json:"parentId"`
	Name          string `json:"name"`
	Path          string `json:"path"` // "" for sync root; e.g. "Notes/Work"
	Trashed       bool   `json:"trashed,omitempty"`
	ModifiedTime  string `json:"modifiedTime"`
}
```

- **Invariants**:
  - The configured sync root folder (`My Drive / VaultShare / <syncRootFolder>`) has `Path: ""`.
  - Subfolders use vault-relative POSIX paths (`"Folder/Sub"`).
  - `changes.list` resolves scope and path by walking `ParentID` in `foldersByID` (O(depth) in memory, zero API calls).

### Store 3: `meta`
- **Primary key**: `key` (stored as `{ "key": "<name>", "value": <payload> }`).

| Key | Go Struct | Fields & Semantics |
| :--- | :--- | :--- |
| `"syncRoot"` | `SyncRootMeta` | `VaultShareFolderID`, `RootFolderID`, `RootFolderName` (detects sync root setting changes) |
| `"changeToken"` | `ChangeTokenMeta` | `StartPageToken`, `UpdatedAtMs` |
| `"engineState"` | `EngineStateMeta` | `Paused bool` — persisted across restarts; if `true` on load, show persistent Notice (`duration = 0`) |
| `"clientId"` | `ClientIDMeta` | `ID string` — per-vault UUID (version 4), created by the engine at `Start` when none is stored. Also this client's identity in Drive stamps (`vsw`, `vst`), so it is created once and kept by `ResetSyncScope`: replacing it makes this client stop recognizing its own earlier uploads (they read as another client's, which is safe but skips the lost-write check for them). `ClearAll` may replace it, because it also drops every baseline. |
| `"session"` | `SessionMeta` | Unified initial-sync & Full Scan state: `State` (`"pending"` \| `"running"` \| `"done"`), `Policy` (`"merge"` \| `"preferDrive"` \| `"preferLocal"`), `DeleteUnmatched bool`, `DeleteUnmatchedConfirmed bool`, `StartedAtMs int64`, `ForcePrompt bool`, `NextFolderID string` (round-robin Drive folder cursor), `LastCompletedAtMs int64` |
| `"driveAccount"` | `DriveAccountMeta` | `PermissionID string` — Google account the sync state belongs to; a login with another account resets the sync scope. `CheckPending bool` — set before a new login's token is saved, cleared once its account is confirmed; while set, sync stays blocked, even across restarts. Kept by both `ResetSyncScope` and `ClearAll` (in the same write), since the token outlives them; see `syncstate.ResetSyncScopeMetaKeys` / `ClearAllMetaKeys` |
| `"retryPaths"` | `RetryPathsMeta` | `Paths []string` — failed sync paths persisted **before** `meta["changeToken"]` advances so a restart re-queues them via `Start()`; cleared on `ResetSyncScope` and `ClearAll` |

- **`syncRootFolder` change handling**: When `settings.syncRootFolder` differs from `meta["syncRoot"].RootFolderName`, confirm with the user,
  clear `files`, `folders`, and `changeToken` (`ResetSyncScope`, preserving `clientId`, `engineState`, and `driveAccount`), set `meta["session"] = {State: "pending", ForcePrompt: false}`, and run the new-session initial sync check.
- **`ResetSyncScope` vs. `ClearAll`**:
  - `ResetSyncScope` (sync root change, Google account change, or recreating a missing sync root folder): clears `files`, `folders`, `changeToken`, and `retryPaths` (preserving `clientId`, `engineState`, and `driveAccount`), and writes `meta["session"] = {State: "pending", ForcePrompt: false}` so empty sides auto-merge without prompting.
  - `ClearAll` (manual **Reset sync history**): clears `files`, `folders`, `changeToken`, `retryPaths`, and `engineState` (retaining `driveAccount` and regenerating `clientId`), and writes `meta["session"] = {State: "pending", ForcePrompt: true}` so the Initial Sync modal always opens.

## 4. Crash-Safety & Recovery Invariants (No `pending_tasks` Store)

1. **Drive `changes.list` batching**: Capture `GetStartPageToken()` **before** the initial Full Scan starts. Track each poll batch via a
   `pendingBatchPaths` set; persist `meta["retryPaths"]` (when changed) **before** advancing `meta["changeToken"]` once non-errored batch
   paths finish (errored/offline paths move to retry rather than starving future polls, and survive restarts via `Start()`). If killed
   mid-batch, next startup replays that delta idempotently.
2. **Local edits on startup**: Immediately after `LoadAll(ctx)`, diff Obsidian's in-memory `vault.getFiles()` (`stat.mtime` + `stat.size`, zero file
   content reads) against `filesByPath` and enqueue changed/created/deleted local files at High priority (also catches edits made while closed).
3. **Crash between an upload and its baseline write**: Drive holds a head stamped with this client's ID that the DB does
   not know. On the next resolve the head's MD5 equals the local file's, so the task re-baselines without transfer and copies the
   head's write stamp into `LastSynced.Write`. Because that stamp names this client, the baseline counts as authored here again
   (`TestCrashAfterUploadRebaselines`).
4. **Schema (`syncstate.IDBSchemaVersion = 2`)**: `IDBSchemaVersion` bumped from `1` to `2` to replace `meta["fullScan"]` (`Initialized`, `LastStartedAtMs`) with unified `meta["session"]` (`SessionMeta`). Upgrades preserve existing stores and rows via `syncstate.RunSchemaMigrations`; because public users start on `v2`, no legacy `meta["fullScan"]` / `Initialized` translation shim is kept (`Cache.LoadAll` defaults a missing `meta["session"]` to `SessionStatePending`). A record without `LastSynced.Write` still reads as `Write == nil` (external unstamped write: no lost-write check until the baseline next advances).
   - If `clientId` is ever replaced, older baselines stop matching it and so stop counting as authored here, with no cleanup step.
5. **Initial Sync & Periodic Full Scan**:
   - **`session.State == "pending"`**: No `StartupLocalDiff` or sync work runs until the new-session check auto-confirms (`"merge"` if `!ForcePrompt` and local or Drive is empty) or the user picks a policy in the Initial Sync modal. If both sides are empty under auto-merge, `State` transitions straight to `"done"` (with `LastCompletedAtMs = now`) and Full Scan is skipped.
   - **`session.State == "running"`**: Skips `StartupLocalDiff` and resumes the persisted `Policy` and `NextFolderID` cursor automatically across restarts without re-prompting. `State` flips to `"done"` (recording `LastCompletedAtMs`) only once the initial Full Scan cycle finishes (`complete == true`), no >20-file `DeleteUnmatched` guard confirmation is pending, and all queued initial-scan tasks have drained.
   - **`session.State == "done"`**: Routine startups skip Full Scan and rely on persisted `changeToken`, `StartupLocalDiff`, and `meta["retryPaths"]`. A dedicated periodic Full Scan timer fires when `now - LastCompletedAtMs >= FullScanIntervalMin` (continuing from `NextFolderID`, with no 10-minute cross-session retry spacing).

## 5. `syncstate.Store` Interface & Transactions

```go
type Snapshot struct {
	Files   []FileRecord
	Folders []FolderRecord
	Meta    map[string]json.RawMessage
}

type Store interface {
	LoadAll(ctx context.Context) (*Snapshot, error)
	PutFile(ctx context.Context, rec FileRecord) error
	DeleteFile(ctx context.Context, path string) error
	MigrateFilePath(ctx context.Context, oldPath, newPath string, updated FileRecord) error
	PutFolders(ctx context.Context, folders []FolderRecord) error
	DeleteFolder(ctx context.Context, driveFolderID string) error
	PutMeta(ctx context.Context, key string, value any) error
	ClearAll(ctx context.Context) error
	Close() error
}
```

- `MigrateFilePath` runs `Delete(oldPath)` + `Put(updated)` inside **one `readwrite` transaction** on `files` so renames atomically preserve
  `LastSynced.LastSyncedRevisionID` and `driveIDToPath`.
- `PutFolders` writes all supplied `FolderRecord`s in **one `readwrite` transaction** on `folders` (used for folder discovery and subtree path
  rewrites after folder renames/moves).
- **IDB safety invariants**:
  - `openDB` must single-flight `factory.Open` under a mutex/channel so concurrent startup callers never open duplicate connections (`onblocked`), checking `window.indexedDB` availability and closing `db` if `openDBOnce` rejects or `ctx` cancels during open.
  - Inside any open IDB transaction, queue all `GetAll`/`Put`/`Delete` requests synchronously and await `tx.Await(ctx)` (calling `tx.Abort()` on mid-transaction errors in multi-step transactions such as `MigrateFilePath`, `PutFolders`, `ResetSyncScope`, and `ClearAll`)—never yield on Go channels mid-transaction (which causes IDB auto-commit and `TransactionInactiveError`).
  - `withDB` catches `InvalidStateError` / closing-connection errors (e.g. mobile/iOS background IDB eviction), invalidates the closed handle, reconnects, and retries the operation once.

## 6. Testing Contract (`go test ./go/syncstate/...`)

Run a shared behavioral test suite against `MemoryStore` + `Cache` covering:
- Recomputing `DriveFileIDs` and maintaining `driveIDToPath` across `PutFile`, `DeleteFile`, and `MigrateFilePath` (with duplicate Drive IDs).
- Duplicate-named Drive folders stored at the same `Path` in `foldersByPath` without overwriting each other.
- Subtree path updates via `PutFolders` + `MigrateFilePath` on folder rename/move.
- `conflictPaths` secondary index consistency across setting/clearing `FileRecord.Conflict`.
- `LastSynced.Write` round-trips, survives `MigrateFilePath`, and is `nil` for a record stored without it;
  `AuthoredBy` is true only for a stamp naming the given client (false for `nil` and for another client); `clientId` is unchanged by
  `ResetSyncScope`; `Write` / `Trash` on `DriveVersionState` round-trip.
- Meta persistence round-trip, `ResetSyncScope` (`SessionMeta{State: "pending", ForcePrompt: false}`), and `ClearAll` (`SessionMeta{State: "pending", ForcePrompt: true}`) for all 7 keys (`syncRoot`, `changeToken`, `engineState`, `clientId`, `session`, `driveAccount`, `retryPaths`).
- `schema_test.go`: `RunSchemaMigrations` covering fresh install (`0 → 2`), non-destructive upgrade (`1 → 2`) preserving existing stores and rows (including partial `v1` DBs missing one store), no-op (`2 → 2`), downgrade/unsupported-version rejection, step ordering, and error propagation.

## 7. Persistent & Interchange Schema Inventory

Baseline versions for the four persistent/interchange contracts (see `AGENTS.md` — **SemVer & versioned schemas**):

| Surface | Source | Current Version / Keys | Upgrade Behavior Today |
| :--- | :--- | :--- | :--- |
| IndexedDB | `go/syncstate/schema.go`, `go/cmd/plugin/idb_store.go` | `IDBSchemaVersion = 2` (`files`, `folders`, `meta`; indexes `byDriveFileId`, `byPath`) | Non-destructive sequential per-version migrations (`syncstate.RunSchemaMigrations`); preserves existing stores/rows on upgrade |
| Settings (`data.json`) | `go/settings/settings.go`, `src/settings.ts` | `schemaVersion = 1` *(may evolve pre-release without bumping)* | Missing keys get TS defaults; numeric values clamped |
| Drive `appProperties` | `go/gdrive/stamp.go`, `go/syncengine/presence.go` | `vsw`, `vsb`, `vst`, `vstb`, `vsp_<8-char-client>` | Unknown keys ignored on read |
| Conflict markers | `go/merge/nway.go` | Backtick-fenced (`.md`) / plain (other text), no version tag | Strict parser (`ParseConflictFile`) rejects unknown markers |
