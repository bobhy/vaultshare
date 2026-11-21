# Go Sync Engine Design (Agent Spec)

Compact architectural reference for the VaultShare V2 sync engine (`go/syncengine/`) and N-way text merge (`go/merge/`).
Human-readable design docs live in package/symbol godoc under `go/syncengine/` and `go/merge/`.

## 1. Pure-Go Packages & Port Interfaces (Zero `syscall/js`)

All orchestration, scheduling, conflict resolution, and metrics live in pure Go so `go test ./go/...` runs natively without Electron/Wasm.

### Port Interfaces Injected into `syncengine.Engine`

```go
type VaultPort interface {
	Stat(ctx context.Context, path string) (LocalStat, bool, error)
	ListAllStats(ctx context.Context) ([]LocalStat, error) // reads Obsidian in-memory vault.getFiles()
	ReadBytes(ctx context.Context, path string) ([]byte, LocalStat, error)
	WriteText(ctx context.Context, path string, text string) (LocalStat, error)   // vault.modify/create for text views
	WriteBytes(ctx context.Context, path string, data []byte) (LocalStat, error)  // vault.modifyBinary/createBinary
	Rename(ctx context.Context, oldPath, newPath string) error                    // vault.rename (no cross-note link rewrites)
	Trash(ctx context.Context, path string) error
	ExistsInTrash(ctx context.Context, path string, size int64) (bool, error)     // scans .trash (handles flat + " N" suffixes)
	// Shows "Synchronizing..." overlay + read-only editor guard only if path is open in a view.
	WithOpenFileLock(ctx context.Context, path string, fn func(context.Context) error) error
}

type DrivePort interface {
	EnsureSyncRoot(ctx context.Context, syncRootFolder string) (SyncRootIDs, error)
	ListChildren(ctx context.Context, folderID string) ([]DriveEntry, error)
	FindByPath(ctx context.Context, rootID, relPath string) ([]DriveFile, error) // [] supports duplicates
	GetFileMeta(ctx context.Context, fileID string) (DriveFile, bool, error)
	DownloadFile(ctx context.Context, fileID string) ([]byte, DriveFile, error)
	DownloadRevision(ctx context.Context, fileID, revisionID string) ([]byte, bool, error)
	CreateFile(ctx context.Context, parentID, name, mimeType string, mtimeMs int64, data []byte) (DriveFile, error)
	UpdateFile(ctx context.Context, fileID string, mtimeMs int64, data []byte) (DriveFile, error)
	MoveRenameFile(ctx context.Context, fileID, newParentID, newName string) (DriveFile, error)
	TrashFile(ctx context.Context, fileID string) error
	UntrashFile(ctx context.Context, fileID string) (DriveFile, error) // result may stay trashed if a parent folder is
	AccountID(ctx context.Context) (string, error)                     // about.get user.permissionId
	EnsureFolderPath(ctx context.Context, rootID, relDir string) (folderID string, created []FolderRecord, err error)
	GetStartPageToken(ctx context.Context) (string, error)
	ListChanges(ctx context.Context, pageToken string) (ChangePage, error)
}

type EventSink interface {
	EmitGlobalStatus(ev settings.GlobalStatusEvent) // {Paused, NeedsLogin, ConflictsTotal}
	EmitLog(entry settings.LogEntry)
	EmitNotice(message string) // TS renders persistent Notice (duration = 0)
}
```

- **Upload timestamps**: `CreateFile` and `UpdateFile` pass the local file's `mtimeMs` as Drive `modifiedTime` so `Keep newest` / `Keep oldest`
  compare real edit timestamps instead of upload times.

### `go/merge/` Extensions (Ported from `../test-gdoc/go/merge`)
- Add `MarkerStyle`: `MarkerStyleBacktick` for `.md` (`\`<<<<< conflict\``, `\`===== base\``, `\`>>>>> conflict\``) and `MarkerStylePlain`
  (`<<<<< conflict`, `===== base`, `>>>>> conflict`) for other text files.
- Keep whole-line diff3 conflict regions and add iterative N-way folding across `N >= 2` versions (local + 1..K Drive duplicates) against the
  fetched `LastSyncedRevisionID` base (or 2-way N-way fallback when pruned/unseeded).
- Line endings: inputs are LF-normalized for diffing, and versions differing only in line endings count as one. `ReconcileTextWith` and
  `ReconcileVersions` re-emit `Content` in the dominant line ending of the first input with a line break (the resolver passes local first),
  so a merge keeps a CRLF file CRLF. Mixed-ending files come out uniform.

## 2. Event Ingestion, Debouncing, Echo Suppression & Rename Handling

### Local Vault Events (`src/main.ts` → Go)
- **`OnLocalOpen(path)`** (`workspace.on('file-open')`): **never debounced**; enqueues immediately at `PriorityHigh`.
- **`OnLocalRename(oldPath, newPath)`** (`vault.on('rename')`): authoritative in-Obsidian rename (for `TFolder`, walks all tracked descendant paths
  in `Cache`). Suppresses follow-up echo, mirrors via `DrivePort.MoveRenameFile` + `Cache.MigrateFilePath` (preserving `LastSyncedRevisionID`),
  or falls back to conflict check if missing on Drive. Remote renames mirror locally via `VaultPort.Rename` (`vault.rename`, no link rewrites).
- **`OnLocalModify(path)` / `OnLocalCreate(path)`**:
  1. Check `recentLocalWrites` / `LastSynced` checksum+mtime to ignore self-echoes.
  2. For `Create`, check `pendingDeletes` first (size + hash match → symmetric rename correlation).
  3. Otherwise start/reset per-path trailing hold-down debounce timer with max-wait cap (Advanced settings) → enqueue at `PriorityHigh`.
- **`OnLocalDelete(path)`**:
  1. If `TFolder`, expands to all tracked descendant paths in `Cache`.
  2. Held in `pendingDeletes` (1–2 s) alongside cached `{size, md5, sha256}` from `Cache`.
  3. Symmetrically checks `pendingCreates` (handling external renames where `create` arrives before `delete`).
  4. On match: converts to a single rename operation; on expiry without match: records in-session local delete and enqueues `PriorityHigh` check.
  5. Deletes the engine made itself (`trashLocal`: mirroring a Drive trash, or **Delete everywhere**) are recognized by a short echo window
     and ignored, so they never become in-session deletes.
- **In-session delete marks** have no expiry, so deletions made while paused, logged out, or offline are still confirmed when sync resumes.
  A mark is cleared when the Drive trash it confirmed succeeds, when the path turns out absent on both sides, or when a check that began
  after the mark finds the file present (a mark made during the check, such as a delete landing mid-resolve, is kept).
- **Scope & exclusions**: Exclude `app.vault.configDir` (`.obsidian/`), `.trash/`, and non-folder Google Docs native MIME types
  (`application/vnd.google-apps.*`, logged `WARN` once so Docs/Sheets/Shortcuts never poison scans) across local events, `changes.list`, and
  `Full Scan`.
- **Startup local stat diff**: Immediately after `Cache.LoadAll(ctx)`, compare `VaultPort.ListAllStats` against `Cache.Files` in memory:
  - Correlate vanished vs. new local files by size + SHA-256/MD5 hash (offline renames while Obsidian was closed).
  - Enqueue all modified/created/deleted/renamed local files at `PriorityHigh`.
- **TODO (slow non-text file creation)**: Open Question #1 (`functional spec.md`) remains deferred — add a size/mtime stability probe before
  uploading newly created non-text files.

### Google Drive Poller (`changes.list`)
- Capture `GetStartPageToken()` **before** startup `Full Scan` begins. Poll on active/idle cadence (Advanced settings); skip while `Paused`.
- Processes `ChangePage` entries:
  1. Check `foldersByID[change.FileID]` **before** inspecting `change.File` (permanently deleted folders with `removed: true` omit `file`).
     Update `folders` cache across all transitions: rename in place, move within sync root, move into sync root (walk subtree), move out of
     sync root, and `trashed`/`removed` (cascade path migrations or local trash/conflict checks across descendant `folders` and `files`).
     Only `file.trashed` marks a folder trashed. A folder that leaves the sync scope without being trashed (`removed`: purged or no longer
     visible; moved out of the sync root; renamed to an excluded name such as `.trash`) is treated like a Drive `404` (`leaveFolderScope`):
     the folder and its subfolders, found by parent links (a same-named duplicate keeps its own), are forgotten, so their files resolve as
     `missing`, never as deletions; they count toward the mass-deletion guard. A change to the sync-root folder itself updates
     `syncRootTrashed`; a `removed` root pauses sync (see Sync root check).
  2. Filter scope in O(depth) memory via `foldersByID` parent chain (ignore items outside `syncRoot.RootFolderID` or in excluded paths/MIME).
  3. Resolve path (via `driveIDToPath[fileId]` for existing/renamed/trashed files, or `folder.Path + "/" + name` for new files).
  4. Filter echoes via `recentDriveWrites` and `LastSynced` revision/checksum match; enqueue affected paths at `PriorityHigh`.
- **Duplicate Drive folders**: When `len(foldersByPath[p]) > 1`, `FindByPath` queries all matching parent IDs, writes target one canonical folder,
  and `Full Scan` consolidates/cleans duplicate folders.
- **Crash-safe token commit**: Track batch completion via a `pendingBatchPaths` set; persist `meta["changeToken"]` once non-errored batch paths
  finish (errored/offline paths move to retry so they cannot starve Drive polling).

### Dual Echo Suppression
- `recentLocalWrites[path]` and `recentDriveWrites[fileID]` store `{expiresAtMs, md5, mtimeMs}` (~15 s TTL) to drop immediate watcher/poll echoes.
- Secondary check against `FileRecord.LastSynced` handles delayed polls or expired TTLs deterministically.

## 3. Two-Lane Priority Queue, Worker Pool & Lifecycle

- **Strict priority lanes**: `PriorityHigh` (live Vault/Drive events, `file-open`, startup local stat diff) drains completely before any
  `PriorityBulk` (Full Scan) item is popped.
- **Queue deduplication & per-path execution lock**:
  - `queued map[string]*Task` indexes items currently waiting in either lane (`High` or `Bulk`).
  - `inFlight map[string]bool` tracks paths currently executing in a worker; tasks are removed from `queued` upon worker pickup.
  - Enqueue deduplicates only against `queued[path]` (upgrading `Bulk → High` if needed). If an event arrives while `inFlight[path]` is true,
    it naturally enqueues once in `queued` without a separate `rerun` flag.
  - Dispatcher skips queued items whose `path` is currently `inFlight` until that worker finishes.
- **Concurrency & Parallel I/O**:
  - Worker pool of `N` goroutines (default 4; outbound Drive HTTP concurrency bounded by `MaxPendingRequests`).
  - Inside each task, Vault `Stat`/`Read` and Drive metadata/download requests run concurrently in child goroutines via `syscall/js` `Await`.
  - **Deadlock invariant**: Never hold any Go `sync.Mutex` (`queueMu`, `cacheMu`, etc.) across `awaitPromise`, `VaultPort`, `DrivePort`,
    `syncstate.Store`, or `EventSink` calls, so JS→Go re-entry cannot deadlock waiting goroutines.
- **Pause / Resume**:
  - `Pause()` sets and persists `meta["engineState"].Paused = true`; active workers finish cleanly, no new tasks dequeue, and **Full Scan pauses**.
  - On startup, if `engineState.Paused == true`, keep workers paused and call `EventSink.EmitNotice(...)` (persistent Notice, `duration = 0`).
  - `Resume()` sets `Paused = false`, persists `meta["engineState"]`, wakes workers, `changes.list` poller, and paused Full Scan.
- **Google account check**: On `Start` (when a token exists, before the startup diff) and on every login, `AccountID` is compared with
  `meta["driveAccount"]`. A different account resets the sync scope (`ResetSyncScope`; under the epoch barrier when loops run) before the
  new ID is recorded, and shows a persistent Notice. This is safe: with no baselines nothing is deleted. During a login's check,
  `loginPending` makes `syncBlocked()` hold workers, the poll, and Full Scan, so nothing syncs the new token against old baselines.
  `driveAccount.CheckPending` is persisted **before** the token is saved and cleared once the account is confirmed. If the check fails,
  the login is undone (token cleared with a context the interruption can't cancel, `NeedsLogin`). If the undo itself fails, or the login
  was interrupted, the pending flag survives a restart: `Start` keeps sync blocked until a check succeeds, retried on each coordinator
  heartbeat (resetting without the epoch barrier, which is safe because sync is blocked). Otherwise, at `Start` a lookup failure is only
  logged, because the stored token's account was confirmed when it was saved; a detected mismatch whose reset fails sets `NeedsLogin`.
  `Store.ClearAll` keeps `meta["driveAccount"]` in the same write, since the token survives **Clear all local sync state**.
- **Sync root check**: The cached `syncRoot.RootFolderID` is verified with `GetFileMeta` once per start, login, and Full Scan. A network
  error keeps the cached ID and retries the check on the next call.
  - **Missing** (Drive can't find it: purged, or access lost), also reported by a `removed` change for the root or by an upload's check:
    `handleSyncRootMissing` pauses sync with a persistent Notice and returns `errSyncRootMissing` (login still succeeds). **Resume sync**
    (`recreateSyncRootIfMissing`) re-checks it: if it's back, sync continues; otherwise the sync scope is reset, which re-creates the folder
    by name and starts fresh (nothing is deleted; files are matched again by content or uploaded again).
  - **Trashed**: trusted like any trash. Every file under it reports trashed, so local copies are mirrored as deletions (users have Drive's
    30 days to restore the folder, which brings them back down). Uploads of new notes are refused while it is trashed (a file created inside a
    trashed folder is trashed itself, and would then be deleted locally): `pushNewLocalFile` asks Drive each time (`checkSyncRoot`), so the
    hold lifts as soon as the folder is restored. `syncRootTrashed` only dedupes the persistent Notice.
- **`FlushHighPriority(ctx)`**: Cancels/fires all active local debounce timers immediately and blocks until `PriorityHigh` queue and in-flight
  High tasks drain to 0 (called best-effort on `visibilitychange` and ready for a future explicit flush button).

## 4. Self-Contained Task Execution & Resolution Pipeline

Every task ignores stale trigger payloads and evaluates fresh state in two phases:

### Phase 1: Parallel Metadata Gather (No Open-File Lock)
1. Concurrently run `VaultPort.Stat(path)` and `DrivePort.FindByPath(rootID, path)` (plus `Cache.GetFile(path)`).
2. **Fast-path skip**: If local `(size, mtimeMs)` matches `LastSynced` and Drive `(size, md5, modifiedTime, count==1)` matches `LastSynced`, exit.
3. Lazily compute local SHA-256/MD5 only when local `(size, mtimeMs)` changed or `LastSynced == nil` with matching size (rebaseline check).

### Phase 2: Classify & Execute
1. **Identical versions** (equal checksum, or equal `size + mtime + mime` when checksums absent) → update `FileRecord.LastSynced` and return.
2. **Single-sided change**:
   - Local modified/created, Drive unchanged/absent → upload (`UpdateFile` / `CreateFile` with local `mtimeMs`).
   - Drive modified/created, local unchanged/absent → `DownloadFile` **before** `WithOpenFileLock` → write local inside lock.
   - One side deleted, other unchanged → **trust a deletion that is visible in a trash; an item that is simply missing is flagged**. If
     confirmed, mirror trash (`TrashFile` / `VaultPort.Trash`) and clear `FileRecord`, otherwise flag `Conflict{Kind: "missing"}`.
     - Drive side (`driveFileFate`): only the file's own `trashed` flag confirms; Drive sets it for trash inherited from any parent folder,
       so a cached ancestor marked trashed while the file isn't is stale and never trusted. A Drive `404` (purged, access lost, a different
       account) is never a confirmation; it flags `missing`. A trashed Drive version is listed as a `Trashed` candidate so the user can
       restore it.
     - Local side (`localDeleteConfirmed`, shared with the guard): an in-session `vault.on('delete')` mark, or
       `VaultPort.ExistsInTrash(path, size)` (Obsidian's `.trash` is flat: match by basename, allowing a `" N"` collision suffix, plus size).
     - After mirroring a local trash to Drive, or dropping a record whose file is gone on both sides, the parent folder is queued as a
       `TaskTrashEmptyFolder` action (`enqueueFolderTrashCheck`). It trashes the Drive folder only when the folder is empty and no queued,
       in-flight, or locked work touches a path inside it. If work is still running inside (including on its remaining records), the
       folder is deferred and `finishTask` re-queues the check after any later task once the folder is idle.
   - **A path already flagged `missing` is never deleted automatically** on either side, even if a later resolve would confirm the deletion;
     it waits for the user's choice.
3. **Modify-vs-delete conflict** (one side modified, other side trashed/missing) → flag directly as `Conflict{Kind: "missing"}` for manual
   resolution (no v1 placeholder side-files).
4. **Content / duplicate conflict (`N >= 2` distinct versions)** → walk `PluginSettings.SyncResolution` in configured order:
   - **`Merge (text only)`**: Skip if `DisableTextMerge` or non-text extension. Pre-fetch all Drive version contents + `DownloadRevision(fileID,
     LastSyncedRevisionID)` **before** locking. Inside `WithOpenFileLock`, re-read local, run N-way merge (clean text uses 3-way `diff3`; any
     marker-bearing text uses `nway` `ReconcileText` union, never raw `diff3`), write local. Release lock, re-check `GetFileMeta(fileID).
     headRevisionId` immediately before `UpdateFile` (re-run merge if Drive changed in the meantime), upload merged result to primary Drive file,
     trash extra Drive duplicates, and always advance `FileRecord.LastSynced` to the uploaded `headRevisionId` + checksum. If conflict markers
     remain, also set `Conflict{Kind: "markers"}`; if merge cannot apply cleanly (binary/malformed), fall through to next rule.
   - **`Keep newest` / `Keep oldest`**: Compare `mtimeMs` / `modifiedTime` across all N versions. If a Drive version wins, download **before**
     `WithOpenFileLock`, write local, and trash remaining Drive duplicates; if local wins, upload local and trash extra Drive duplicates.
   - **`Keep local`**: Upload local to primary Drive file (or create) and trash extra Drive duplicates.
   - **`Keep Drive`**: If `>1` distinct Drive versions exist, **fail/skip** and fall through to the next rule. Otherwise download **before**
     `WithOpenFileLock`, write local, update `LastSynced`.
   - **`Manual resolution`** (always last): Persist `Local` + `DriveVersions` on `FileRecord` and set `Conflict{Kind: "versions"}`.
   - Every pull, including rules that deliberately replace local content, re-checks the local file inside `WithOpenFileLock` against what
     classification saw (`localSnapshot`); if it changed or vanished, the path is re-enqueued instead of overwritten or recreated. A deferred
     upload (`pushExistingLocalFile` returning `pushed=false`) skips trashing duplicates.

### Mass-Deletion Guard
- Counts **missing** synced files only: gone with no trash signal. Trashes are trusted and mirrored without counting, however many.
  A single missing file is just a `missing` conflict; many at once usually mean something systemic (a moved or unmounted vault folder, lost
  access in Drive, files deleted permanently), so the guard pauses to let the user check.
- Each Drive change batch (`removed` files and folders, files or folders that left the sync root), Full Scan, and startup diff collects
  its candidates (`isGuardCandidate`: has `LastSynced`, not already `missing`) **before** dispatching any task. Full Scan holds back
  local-missing files found during the walk until the end (and queues them anyway if the walk stops early).
- Above `massMissingThreshold = 20` candidates (counted after deduplicating a copy of the caller's list), `wouldBeMissing` checks each
  with the resolver's own trash checks (`localDeleteConfirmed`, `driveFileFate`), so trashes drop out. These checks cost Drive calls, so
  they only run past the threshold.
- If more than 20 are missing, `guardMassMissing` flags each `Conflict{Kind: "missing"}` with an explanatory summary (dropping the gone
  side from its candidates, and so that the next batch doesn't count it again), pauses the engine, and emits a persistent Notice. It fails
  closed: paths it couldn't mark (a failed DB write) are logged and mentioned, and it still pauses. Paths are still enqueued (Full Scan
  enqueues all of them before its paused loop exits) and refresh their conflicts after **Resume sync**; if the cause was fixed (say, the
  vault folder remounted), the conflicts clear themselves. No pause or Notice when the epoch is being torn down.

### Manual Resolution (`ResolveVersionConflict`)
- Re-reads fresh Vault and Drive state; only `delete` deletes anything.
- `local`: reads the file after an editor flush, uploads into a Drive file that is live at the path now (or creates one; a trashed or
  vanished copy is never reused), and trashes other live copies. Refused while the sync-root folder is trashed (checked with Drive).
- `drive`: a trashed version is untrashed first and must then be live at the path, judged from the returned metadata rather than a search
  (which can lag). Google doesn't document untrashing inside a trashed folder, so that case is reported, not assumed; the untrash stays
  done. A version Drive can't find is an error. The local file is overwritten only if it hasn't changed since the call began.
- `delete`: trashes the Drive copies live at the path now (never other recorded IDs: they may have moved out of the vault, or been purged),
  then the local file, then the record. Drive goes first because it can fail; a Drive 404 counts as already gone. On any failure the record,
  and so the conflict, stays listed, usually with the local file untouched.

## 5. Full Scan Walker

- **Triggers**: Startup (after fast local stat diff), periodic audit timer (Advanced settings), mobile wake, and manual `Full Scan` command.
- **Pause coupling**: Checks `engine.IsPaused()` before each directory/chunk step and parks on a resume signal while paused (zero Drive API calls
  while paused).
- **Mobile-safe randomized restart**: On wake/start, always starts from the beginning (never skips folders based on stale checkpoints) and picks a
  randomized starting index / shuffled directory traversal order per run so partial sessions balance coverage across the vault.
- **Audit & duplicate detection**:
  - Runs inside the single `coordinatorLoop` serialized with `pollDriveChangesOnce` (manual `RequestFullScan` signals `scanTriggerCh`; never
    spawns an untracked concurrent goroutine) so `folders` updates never race.
  - Pure discovery pass: refreshes `FolderRecord`s and enqueues diverged/unknown non-busy paths at `PriorityBulk` without emitting unlocked
    per-file discrepancy warnings; `resolvePath` (holding the exclusive per-path lock with fresh Vault, Drive, and Cache state) is the sole
    authority that logs `WARN` discrepancies (e.g., disk file older than DB record) and duplicate Drive files.
- **Concurrency & transactional safety**:
  - `OnVaultEvent` routes through a single FIFO `eventRouterLoop` and enqueues rename/empty-folder-delete actions onto `workQueue.actionLane`
    (zero Drive I/O in event ingestion; `IsPaused()`/`NeedsLogin()` apply uniformly).
  - `ResetSyncScope` and `ClearAllState` execute under an epoch barrier (`resetEpoch`) that cancels and joins active loops, clears queues/timers,
    resets DB, and restarts cleanly.
  - `pullDriveFile` re-verifies local content inside `WithOpenFileLock` after editor save-flush (aborting to `pull-retry` merge on concurrent edit),
    `pushExistingLocalFile` re-checks Drive `headRevisionId` before `UpdateFile`, and `beginLocalWrite` registers echo suppression *before* Vault
    writes/renames.

## 6. Metrics, UI Status Delivery & Testing Matrix

### `SyncStatusSnapshot` & Instrumentation
- `Paused bool`, `FullScan`: `{Active bool, Scanned int, Total int, FilesPerSec float64}`.
- `Queued`: `{High int, Bulk int}`, `InFlight int`.
- `HighPriLatencyMs`: `{EWMA float64, Last float64, Max float64}` (`EWMA` with `alpha = 0.2`, measured enqueue → task completion).
- `SessionResolutions`: counters reset at plugin load (`Merged`, `KeptNewer`, `KeptOlder`, `KeptLocal`, `KeptDrive`, `Pushed`, `Pulled`, `Trashed`,
  `Renamed`, `ManualFlagged`).
- `Conflicts`: `{Markers int, Versions int, Missing int, Total int}` (from `Cache.conflictPaths`).
- **Global indicator push (`EventSink.EmitGlobalStatus`)**: Emits `GlobalStatusEvent{Paused, NeedsLogin, ConflictsTotal}` immediately on any
  `Paused`, `NeedsLogin`, or `Conflicts.Total` transition **plus a 1-minute heartbeat** so the global indicator cannot go stale.
- **Sync Status pull (`Engine.GetStatusSnapshot`)**: No Go-side 1 Hz ticker. While the Sync Status window is open, its autorefresh countdown
  timer (≥ 1 s) and Refresh button pull `SyncStatusSnapshot` O(1) from Go memory; zero snapshot traffic occurs when closed.
- **Logging stream**: Go retains an in-memory ring buffer for hydration on open and pushes `EmitLog` only while a Logging view is subscribed.

### Native Go Test Suite (`go test ./go/syncengine/...`)
- Strict lane ordering (`High` preempts `Bulk` queue during active Full Scan; `file-open` skips debounce).
- In-flight re-enqueue + per-path mutex (second event during execution queues once without `rerun` flag; concurrent workers never collide on the
  same path).
- Symmetric external rename correlation (`Delete→Create` and `Create→Delete`), in-app `OnLocalRename`, and startup offline rename diff.
- Open-file lock ordering (verify `DownloadFile` / `DownloadRevision` complete *before* `WithOpenFileLock` enters).
- N-version resolution: duplicate Drive files folded by `Merge`, skipped by `Keep Drive` to fall through to `Manual resolution`.
- Modify-vs-delete and missing-without-trash → `Conflict{Kind: "missing"}`; a Drive `404` flags `missing`, never a local trash; a path
  already flagged `missing` is never deleted automatically.
- Mass-deletion guard: 20 missing files pass and 21 pause, for each of Drive change batch, startup diff, and Full Scan (both sides);
  any number of trashes, including a trashed sync-root folder, are mirrored without pausing; the guard fails closed when marks fail.
- Manual resolution on trashed, missing, and trashed-folder Drive versions; **Delete everywhere** keeping the conflict when a trash fails.
- Account change resets baselines without deleting files; flat-trash and long-lived in-session delete confirmation; pulls never
  overwriting a concurrent local edit.
- A delete mark survives a delete that lands mid-check and a failed Drive trash; deferred empty-folder trash (including after a manual
  lock); a stale cached trashed folder never deletes a live file; an interrupted or unconfirmed login keeps sync blocked until a check
  succeeds; a missing sync root pauses and **Resume** re-creates it; a trashed one mirrors deletions and holds uploads until restored.
- Full Scan pausing cleanly when conflict resolution pauses, and randomized traversal visiting 100% of vault/Drive entries.
- `changeToken` persisted only after all tasks in a `changes.list` batch finish (remains unadvanced if paused/canceled mid-batch).
