# Go Sync Engine Design (Agent Spec)

Compact architectural reference for the VaultShare V2 sync engine (`go/syncengine/`) and N-way text merge (`go/merge/`).
Human-readable design docs live in package/symbol godoc under `go/syncengine/` and `go/merge/`.

**Multi-client scope**: one Google account, one OAuth client, one Drive sync folder, several devices active at the same time. Sharing
between different Google accounts is out of scope (`drive.file` visibility and owner-only trash make it a different design).

## 0. Drive API Features Relied Upon

Drive v3 has **no conditional write**: `files.update` takes no `If-Match` or other precondition, and the v3 `File` has no `etag`. A client
therefore cannot prevent another client from overwriting a revision it has not seen. The engine makes such overwrites rare (timely
polling), detects them (stamps) and repairs them (merge). Everything below serves one of those three.

| Drive feature | What Google documents | How the engine uses it |
| :--- | :--- | :--- |
| `changes.list` + page token | Chronological feed of every change visible to the user; tokens don't expire; `removed` means deleted or access lost. | The only remote-change notification. One call covers the whole vault and returns an empty page when idle. A persisted token lets a client catch up after any time offline. |
| `headRevisionId` | New ID for each content upload of a binary-content file (any uploaded file: `.md`, PNG, MP4). Not changed by metadata edits (inferred). | Identity of a content version. Baselines, echo detection and merge bases compare revision IDs, never timestamps. |
| `md5Checksum` / `sha256Checksum` | Server-computed content hashes. | Detect identical content without downloading; recover from a crash between upload and local commit; never upload bytes equal to the head. |
| `appProperties` | Private to the app; 30 per file; 124 bytes per key + value; writable in the same `files.update` / `files.create` as content or `trashed`. | **Stamps** (§7) on files (writer/base/trash); **Presence leases** (§2) on the sync root folder (`vsp_<8-char-client>`). Absent stamp = external application. |
| `version` | Monotonically incremented stringified integer on every content or metadata edit. | Distinguishes stale pre-write sync-root feed snapshots from newer peer clobbers on presence keys. |
| Revisions (`revisions.get?alt=media`) | Old revisions are kept 30 days after newer content, or until 100 newer unkept revisions; `keepForever` on at most 200 per file. | Merge base for three-way merge, so no local copy of every base is stored. A pruned base degrades to two-way (§8, C12). |
| `trashed` / `explicitlyTrashed` | Trash is recoverable for 30 days. A file inside a trashed folder reports `trashed` with `explicitlyTrashed=false`. | A trash is a trusted, visible deletion signal (unlike a `404`). `explicitlyTrashed` tells a file trash from an inherited folder trash. |
| `files.generateIds` | A retried create with a pre-generated ID returns `409` instead of a second file. | Idempotent creates: one client never produces its own duplicates. |
| Stable file ID across rename/move | `files.update` with `name` / `addParents` / `removeParents` keeps the ID; a file has exactly one parent. | A rename by one client is seen by the others as a rename of the same file, not a delete plus a create. |
| Duplicate names allowed | Drive does not enforce unique names in a folder. | Not a benefit: two clients creating the same path both succeed. The engine must detect and consolidate (§8, C4, C5). |
| Quota units | 325,000 units per minute per user; list 100, edit 50, download 200, read 5. | Polling is not quota-bound (one poll per second would use 2% of the budget). Cadence is tuned for battery and traffic only. |
| Batch requests | Up to 100 metadata calls, not atomic, no media. | Optional for bulk moves, trashes and stamp writes. Never for content. |

Not available, and designed around: conditional writes (above); push notifications (they need a public HTTPS webhook, which a plugin
cannot host); any documented bound on how long a change takes to appear in the feed.

### Assumptions Verified by Live Test

Each is undocumented or documented ambiguously, so each was checked against real Drive by `go/cmd/drivecheck` (build tag `livedrive`;
run it again with `go run -tags livedrive ./go/cmd/drivecheck -token-file <file>`). V1–V6 held on **2026-12-02**, and V7 held on **2026-12-18**, on a
dedicated test account.

- **V1 Revision download**: the manage-revisions guide says only revisions marked Keep Forever can be downloaded
  (`downloadRestrictedForRevision`). **Not so**: a middle revision that was neither head nor Keep Forever downloaded with the content
  that was uploaded. `keepRevisionForever` is not needed. Not tested: download after the 30-day or 100-revision pruning (C12 covers it).
- **V2 Atomic stamp**: content + `appProperties`, and `trashed` + `appProperties`, in one request are applied together. **Held**: 54
  reads made during 8 stamped writes never saw new content without its own stamp; the feed showed content and stamp together, and
  trash and trash stamp together; untrash with `null` stamp values cleared the trash stamp and kept the write stamp.
- **V3 Metadata edits keep `headRevisionId`**: writing and clearing `appProperties`, renaming, moving, trashing and untrashing do not
  create a revision. **Held**; each edit bumps the file's `version` instead.
- **V4 Feed completeness**: a change is not skipped when two clients write at nearly the same time. **Held** for 12 files written by
  two concurrent writers while a poller followed the feed. Delay from write to feed entry: 1.2 s min, 2.3 s mean, 3.1 s max.
- **V5 Interrupted resumable update**: no partial revision becomes the head. **Held** for a session abandoned after one chunk and one
  dropped mid-chunk, checked again 5 s later.
- **V6 Trashed entries**: a trash appears in the feed as a normal entry with `file.trashed=true`, not as `removed`. **Held**, with
  `explicitlyTrashed=true` for a direct trash. A file inside a trashed folder gets its own entry with `explicitlyTrashed=false`, about
  6 s after the folder's. A permanent delete appears as `removed=true`.
- **V7 Folder `appProperties` presence mechanics**: confirmed on **2026-12-18** on a dedicated test account:
  - Folder `appProperties` `PATCH` arrives in `changes.list` in 0.2–2.6 s (including 1 s poll interval), bumping `version` and `modifiedTime`.
  - Sequential and 6-way concurrent distinct-key `PATCH`es merged cleanly (0 errors, 8/8 keys survived).
  - Selective `null` deletion removed only the target key and appeared in the feed in 207 ms.
  - No-op `PATCH` (writing an identical value) still bumped `version` and `modifiedTime` and emitted a feed entry (~2.5 s) → clients must suppress redundant writes.
  - Limits confirmed on folders: 124 UTF-8 bytes per `key+value` (125 B ASCII and 126 B multi-byte UTF-8 rejected with `403 propertyLengthLimitExceeded`), 30 private keys per app (31st rejected with `403 propertyCountLimitExceeded`), and atomic prune+insert (`{"k01": nil, "k31": "1"}`) at the 30-key cap succeeded with `200 OK`.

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
	Trash(ctx context.Context, path string) error                                   // app.fileManager.trashFile (respects Obsidian Deleted files setting)
	ExistsInTrash(ctx context.Context, path string, size int64) (bool, error)     // scans .trash (handles flat + " N" suffixes)
	// Shows "Synchronizing..." overlay + read-only editor guard only if path is open in a view.
	WithOpenFileLock(ctx context.Context, path string, fn func(context.Context) error) error
}

type DrivePort interface {
	FindSyncRoot(ctx context.Context, syncRootFolder string) (SyncRootIDs, bool, error) // read-only lookup; never creates folders
	EnsureSyncRoot(ctx context.Context, syncRootFolder string) (SyncRootIDs, error)
	ListChildren(ctx context.Context, folderID string) ([]DriveEntry, error)
	FindByPath(ctx context.Context, rootID, relPath string) ([]DriveFile, error) // [] supports duplicates
	GetFileMeta(ctx context.Context, fileID string) (DriveFile, bool, error)
	DownloadFile(ctx context.Context, fileID string) ([]byte, DriveFile, error)
	DownloadRevision(ctx context.Context, fileID, revisionID string) ([]byte, bool, error)
	// Writes carry a stamp, sent in the same request as the content or the trashed flag (§7).
	CreateFile(ctx context.Context, parentID, name, mimeType string, mtimeMs int64, data []byte, stamp syncstate.Stamp) (DriveFile, error)
	UpdateFile(ctx context.Context, fileID, mimeType string, mtimeMs int64, data []byte, stamp syncstate.Stamp) (DriveFile, error)
	MoveRenameFile(ctx context.Context, fileID, newParentID, newName string) (DriveFile, error)
	TrashFile(ctx context.Context, fileID string, stamp syncstate.Stamp) error
	UntrashFile(ctx context.Context, fileID string) (DriveFile, error) // clears the trash stamp; may stay trashed if a parent folder is
	PatchAppProperties(ctx context.Context, fileID string, props map[string]*string) (DriveFile, error) // metadata-only PATCH; nil deletes one key
	ServerClockOffset() time.Duration                                                                   // server-minus-local offset from HTTP Date headers
	AccountID(ctx context.Context) (string, error)                     // about.get user.permissionId
	EnsureFolderPath(ctx context.Context, rootID, relDir string) (folderID string, created []FolderRecord, err error)
	GetStartPageToken(ctx context.Context) (string, error)
	ListChanges(ctx context.Context, pageToken string) (ChangePage, error)
}

type EventSink interface {
	EmitGlobalStatus(ev settings.GlobalStatusEvent) // {Paused, NeedsLogin, AwaitingInitialSync, PendingInitialDeletes, ConflictsTotal, PendingWork, CatchingUp, FullScanActive}
	EmitLog(entry settings.LogEntry)
	EmitNotice(message string) // TS renders persistent Notice (duration = 0)
}
```

- **Upload timestamps**: `CreateFile` and `UpdateFile` pass the local file's `mtimeMs` as Drive `modifiedTime` so `Keep newest` / `Keep oldest`
  compare real edit timestamps instead of upload times. Timestamps come from device clocks, so they serve only those two user-chosen
  rules; the engine never uses them to decide which version descends from which.
- `DriveFile` (and so `FindByPath`, `GetFileMeta`, `ListChildren`, `ListChanges`) carries the parsed stamps and
  `ExplicitlyTrashed`; `appProperties` and `explicitlyTrashed` join the standard file projection.

### `go/merge/` Extensions (Ported from `../test-gdoc/go/merge`)
- Add `MarkerStyle`: `MarkerStyleBacktick` for `.md` (`\`<<<<< conflict\``, `\`===== base\``, `\`>>>>> conflict\``) and `MarkerStylePlain`
  (`<<<<< conflict`, `===== base`, `>>>>> conflict`) for other text files.
- Keep whole-line diff3 conflict regions and add iterative N-way folding across `N >= 2` versions (local + 1..K Drive duplicates) against the
  fetched `LastSyncedRevisionID` base (or 2-way N-way fallback when pruned/unseeded).
- **Conflict minimization (`zdiff3`-style boundary trimming)**: leading and trailing lines shared by all alternatives (`A1..Ak`) are hoisted
  outside the conflict region regardless of `base` (and trimmed from `base` when `base` matches them). This differs from classic `diff3` and
  is inspired by Git's `zdiff3` (not full Git `zdiff3` compatibility, since VaultShare uses LCS/Patience/Hirschberg and N-way canonical
  markers). When hoisting changes what `base` reconstructs to, `localizeClean` / `foldInto` fall back to re-expanding and re-merging from
  the original `cleanBase`.
- Line endings: **the engine relies on Obsidian for LF and doesn't normalize** (decided 2026-12-02, replacing the earlier "LF
  everywhere" option). Obsidian's editor (CodeMirror 6) keeps notes LF on all platforms and converts a CRLF note when it is opened or
  saved (community reports and plugins, 2026-12-02; no official Obsidian documentation), so CR line breaks come only from other apps
  and older files.
  - Merges: inputs are LF-normalized for diffing, versions differing only in line endings count as one, and `ReconcileVersions` always
    emits LF. (`ReconcileTextWith`, which the engine doesn't use, keeps the local side's line ending.)
  - Plain pushes and pulls copy bytes unchanged, so a CRLF file stays CRLF on every device until a merge or an Obsidian edit makes it
    LF (accepted gap).
  - No ping-pong: the engine never creates a new CRLF version. Every write is a byte copy of an existing version or LF merge output,
    and LF is a fixed point of the merge, so CRLF on disk costs at most one or two extra cycles. Only an outside tool that keeps
    turning LF back into CRLF can cause repeated syncs, one per change it makes (`TestCRLFOnDiskSettles`).
- **Order-independent output**: two clients merging the same set of versions must produce identical bytes, or each sees the other's
  result as a new change (§7, Convergence). `ReconcileVersions` therefore sorts its versions first by the MD5 of their LF-normalized
  text (raw bytes break ties), so marker alternatives (A1, A2, ...), folding order and line ending never depend on caller order. A
  property test checks every permutation of random version sets.

## 2. Event Ingestion, Debouncing, Echo Suppression & Rename Handling

### Local Vault Events (`src/main.ts` → Go)
- **`TriggerEventSync(ctx, reason, path)`** (`file-open`, `active-leaf-change`, `layout-change` tab close, desktop `focus`, `online`): drains `eventCh`, flushes all `dirtyLocal`/debounced paths to `PriorityHigh`, and requests a coalesced `changes.list` poll (§2), relying on the feed + `pendingRemote` to pull any Drive change at `PriorityInteractive` (with 1b early locking for the active file, §7). On `reason == "open"` during `session.State == "running"`, immediately enqueues an untouched (`LastSynced == nil` and not `postStartLocal`) `path` at `PriorityInteractive` (with `EarlyLock` for `"merge"` / `"preferDrive"`, never for `"preferLocal"`). (`OnVaultEvent` covers filesystem mutations `"create"|"modify"|"delete"|"rename"` only.) `OpenPathsTracker` (`src/ui/open-paths.ts`) pushes `SetOpenPaths` after each open/layout change.
- **`SetOpenPaths(paths, active)`**: the files currently **visible** in workspace views (ordered active-first, excluding hidden background tabs) and the active file, pushed by TypeScript
  (`src/ui/open-paths.ts`) at engine start, on `layout-change`, on `active-leaf-change`, and on `file-open`. The coordinator keeps the list as `openPaths`
  (and `visiblePaths` for presence hashing) and promotes any entry also in `pendingRemote` to `PriorityInteractive`.
- **`OnLocalRename(oldPath, newPath)`** (`vault.on('rename')`): authoritative in-Obsidian rename (for `TFolder`, walks all tracked descendant paths
  in `Cache`). Suppresses follow-up echo, mirrors via `DrivePort.MoveRenameFile` + `Cache.MigrateFilePath` (preserving `LastSyncedRevisionID`),
  then, when the old path had an edit pending (a `dirtyLocal` entry, hold-down, or queued task, which the rename cancels or orphans; recorded at ingestion
  in `SyncTask.EditPending`), queues the new path at High so the edit is uploaded now instead of at the next Full Scan. Renames of
  unchanged files, such as a folder's, queue nothing. If recording the rename fails after the Drive move, both paths are queued. Falls
  back to conflict check if missing on Drive. Remote renames mirror locally via `VaultPort.Rename` (`vault.rename`, no link rewrites).
- **`OnLocalModify(path)` / `OnLocalCreate(path)`**:
  1. Check `recentLocalWrites` / `LastSynced` checksum+mtime to ignore self-echoes.
  2. For `Create`, check `pendingDeletes` first (size + hash match → symmetric rename correlation).
  3. If `session.State == "running"`, record `path` in `postStartLocal` (alongside its `mtimeMs >= StartedAtMs`) so `"preferDrive"` never overwrites or deletes edits/creates made by the user after policy selection.
  4. Schedule upload according to the **Presence Protocol & Adaptive Cadence** below:
     - **Non-visible file (one-and-done edit)**: coalesce briefly (`T_one_and_done = 2 s`) and enqueue at `PriorityHigh` across all active states.
     - **Visible file (ongoing stream)**: record `path` in the coordinator's in-memory `dirtyLocal` map (`{firstDirtyAt, lastDirtyAt}`, included in `pendingWork()`), and run peer-scaled trailing quiet (`T_quiet`) and continuous-typing cap (`T_stream`) timers. All `dirtyLocal` entries flush to `PriorityHigh` together (O(K) over the in-memory map, never scanning the DB or vault) on timer expiry or any event-driven trigger (`TriggerEventSync` or `FlushPending`). On mobile `SetVisible(true)`, any `dirtyLocal` entry whose wall-clock age reached `T_quiet` or `T_stream` while backgrounded flushes immediately, and failed `retries` wake immediately.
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
- **Slow non-text file creation (`waitForStableBinaryCreate` in `resolver.go`)**: Before uploading a newly created non-text file whose
  local `mtime` is within `2 s` of `now`, wait `500 ms` and re-stat. If the file vanished, skip; if its size or `mtime` changed, log
  and re-enqueue at `PriorityHigh` (`binary-stability-retry`) instead of uploading mid-write. Older files (e.g., during an initial sync)
  upload immediately with zero delay.

### Google Drive Poller (`changes.list`)
- Capture `GetStartPageToken()` **before** the initial Full Scan starts (or when auto-completing an empty-both-sides session).
- **Poll triggers**, in addition to the adaptive presence timer. All coalesce into one pending `changes.list` poll in the coordinator, with `minPollSpacing` (5 s) so a burst of triggers costs one call:
  - `TriggerEventSync(reason, path?)` from `file-open`, `active-leaf-change`, `layout-change` (tab close), desktop window `focus`, and `online` (flushes all `dirtyLocal` / debounced edits to `PriorityHigh` and requests a coalesced `changes.list` poll).
  - Window or app becoming visible (`SetVisible(true, longAbsence)`: flushes buffered local edits and wakes failed retries; when `longAbsence` is true, also runs `StartupLocalDiff` when `session.State == "done"` and closes the drain gate before polling) and `SetUserActive(true)` waking from idle.
  - Start, login, **Resume sync** (the drain gate, §7), and `FlushPending(poll=true)`.
- **Presence-driven polling schedule** (replaces manual `"single"` / `"multi"` mode; see **Presence Protocol & Adaptive Cadence** below):
  - When **Inactive** (`hidden` or idle `>= T_idle`): periodic timer polling is **off** (event-driven polls and `SetVisible(true)` / `SetUserActive(true)` still poll immediately).
  - When **Active**: timer interval adapts across **Alone** (`60 s`, or `30 s` while dirty), **Peer** (`30 s`), and **Overlap** (`10 s`). The 1-minute global-status heartbeat pauses while hidden and never resets the poll timer.
- **Periodic Full Scan timer** (decoupled from polls so inactive/adaptive polling never starves it):
  - When `session.State == "done"` and the window is visible, the coordinator arms a dedicated `scanTimer` for `max(0, FullScanIntervalMin - (now - session.LastCompletedAtMs))`. No Full Scan runs on startup unless already overdue (or required by initial sync); no 10-minute cross-session `autoScanRetrySpacing`.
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
- **Duplicate Drive folders**: When `len(foldersByPath[p]) > 1`, `FindByPath` queries all matching parent IDs, writes target one canonical folder
  (smallest ID; §7, Convergence), and `Full Scan` consolidates/cleans duplicate folders: it moves the children of every other duplicate
  into the canonical folder, then trashes the emptied duplicates.
- **Crash-safe token commit**: the drain's paths form one change batch; `meta["changeToken"]` is persisted once the drain has read its
  last page and every task of the batch has finished. A drain that fails part-way never commits. A task that fails does not hold the
  cursor back: the path goes to an in-memory **retry set** with exponential backoff (30 s doubling, capped at 30 min) and is persisted
  in `meta["retryPaths"]` **before** `meta["changeToken"]` advances so a restart re-queues failed paths (`Start()` seeds them via
  `msgSeedRetries`). From the third failure each one is logged as a warning. A token Drive rejects (`400`/`404`) is replaced with a
  fresh start token, followed by a Full Scan.
- **Page-by-page ingest**: `ListChanges` returns one page per call, and each page is applied as it arrives, so the engine learns of a
  pending change as early as possible during a long catch-up. Paths found missing without a trash signal are held until the drain
  ends, so the mass-deletion guard counts the whole drain at once.
- **`pendingRemote`**: in-memory set of paths that have a Drive change the engine has seen but not resolved. A path is
  added when the poller enqueues it and when Full Scan finds its Drive side differs from the baseline; it is removed when that path's
  task finishes. It is not persisted: after a restart, the uncommitted token replays the same entries.

### Dual Echo Suppression
- `recentLocalWrites[path]` and `recentDriveWrites[fileID]` store `{expiresAtMs, md5, mtimeMs}` (~15 s TTL) to drop immediate watcher/poll echoes.
- Secondary check against `FileRecord.LastSynced` handles delayed polls or expired TTLs deterministically.
- A feed entry is this client's own echo exactly when its `headRevisionId` equals `LastSynced.LastSyncedRevisionID`
  (and its name, parent and `trashed` match the record, and the record has no conflict: a restore from the Drive trash keeps the
  revision but must still be resolved). The TTL map is only a shortcut. After a crash between an upload and the local
  commit, the head carries this client's writer stamp and its MD5 equals the local file's: the task re-baselines without transfer.
- A Drive rename is mirrored locally only when nothing is at the new local path; otherwise both paths are resolved (§8, C9), so a
  rename never overwrites a local file. A feed entry that carries a rename and a newer head also queues the new path for the pull.

### Presence Protocol & Adaptive Cadence

Active devices advertise presence in `appProperties` on the Drive sync root folder (Mechanism A, confirmed by live test V7) and clear it (`null`) on `hidden`, `quit`, or user idle (`T_idle`). No separate `inactive` tombstone is written.

#### Wire format (`appProperties` on the sync root folder)
- **Key (12 B)**: `vsp_<8-char-client>` (first 8 characters of this device's client UUID; up to ~25 concurrent devices within Drive's 30-key limit).
- **Value (<= 107 B, keeping `key + value <= 119 B <= 124 B`)**: `<unix-sec>:<h1><h2>...`
  - `<unix-sec>`: server-adjusted Unix seconds (`gdrive.Client.ServerNow()`, derived from HTTP `Date` headers to avoid device clock skew).
  - `<h1><h2>...`: concatenated 6-char base64url (36-bit) truncated SHA-256 hashes of each visible open view's `driveFileID`, ordered active-first, capped at 16 views (`16 * 6 = 96 B`). `// Future direction:` add explicit overflow handling (e.g., trailing `+` marker or Mechanism C folder) if >16 simultaneous visible views ever matter in practice.
  - Reverse lookup (`36-bit hash -> path`) is maintained purely in memory inside `syncstate.Cache` (no IndexedDB schema bump).
- **Suppress redundant writes**: Per V7 #5, even an identical `PATCH` emits a `changes.list` entry. Only `PATCH` when entering/leaving `Active`, when the hashed visible-view list changes (debounced `T_view_debounce`), or on `T_renew` expiry.

#### Timeouts & invariants

| Constant | Value | Role / invariant |
| :--- | :--- | :--- |
| `T_min` | `10 s` | Minimum interaction latency floor for view-change presence writes, overlap polling, and overlap stream publishing |
| `T_one_and_done` | `2 s` | Coalesce window for non-visible file edits |
| `T_blur_flush` | `10 s` | Desktop `blur` settle delay before flushing dirty local edits (does not mark a visible window `Inactive`) |
| `T_view_debounce` | `10 s` | Min spacing between `Active` presence `PATCH`es on visible-view switches (`== T_min`) |
| `T_renew` | `2 min` | Coarse lease renewal while `Active` (reset whenever a view-change `PATCH` runs) |
| `T_idle` | `5 min` | Zero pointer/key/wheel/touch input in Obsidian → `Active → Inactive` (`> T_renew`) |
| `T_lease` | `5 min` | Peer expiry TTL (`2.5 × T_renew` → tolerates 1 missed renewal + jitter) |
| `T_prune` | `10 min` | Guard-banded GC threshold (`2 × T_lease`) before peers `nil`-delete an expired key |

#### Peer-tier cadence

| State | `changes.list` poll | Visible edit quiet pause (`T_quiet`) | Visible continuous-typing cap (`T_stream`) | Non-visible edit |
| :--- | :--- | :--- | :--- | :--- |
| **Inactive** (`hidden` / `quit` / `T_idle`) | **Off** (poll ASAP on wake, coalesced by `minPollSpacing = 5 s`) | Exit flush on blur/hidden/quit/idle; new edits while `Inactive` held in `dirtyLocal` until `Active` | Held until `Active` | Held until `Active` |
| **Active: Alone** (0 live peers) | `60 s` (`30 s` while dirty) | `60 s` | `300 s` | `2 s` |
| **Active: Peer** (>= 1 live peer, no view match) | `30 s` | `15 s` | `30 s` | `2 s` |
| **Active: Overlap** (>= 1 live peer shares a visible view) | `10 s` | `10 s` | `15 s` | `2 s` |

#### State transition diagram

```text
                                 ┌─────────────────────────────────────────┐
                                 │                INACTIVE                 │
                                 │  - own vsp_<id> cleared (nil) on entry  │
                                 │  - changes.list polling: OFF            │
                                 │  - lease renewal: OFF                   │
                                 └───────────────────┬─────────────────────┘
                                                     │
                startup (visible)                    │  hidden (immediate)
                visible / focus                      │  quit (immediate, bounded flush)
                any user input while idle            │  T_idle (5m no input while visible)
                  ──► PATCH own vsp_<id> ASAP        │    ──► flush dirty edits
                  ──► changes.list poll ASAP         │    ──► PATCH {"vsp_<id>": nil}
                      (coalesced, minPollSpacing=5s) │    ──► hold new edits until Active
                                                     ▼
   ┌───────────────────────────────────────────────────────────────────────────────────┐
   │                                      ACTIVE                                       │
   │  Shared invariants across all Active sub-states:                                  │
   │   • Renew own vsp_<id> every T_renew (2m), opportunistically pruning peers > 10m  │
   │   • Visible-view change → debounced PATCH (T_view_debounce = 10s); resets T_renew │
   │   • Clobber detected (root entry version > myLastPatchVer, own key absent)        │
   │       → re-PATCH own vsp_<id> after short jitter (1–2s)                           │
   │   • Any non-visible file edit → flush all dirty after T_one_and_done (2s)         │
   │   • Tab leave / desktop blur+10s → flush all dirty (stays ACTIVE)                 │
   │                                                                                   │
   │   ┌──────────────────┐  peer seen (age <= 5m)  ┌──────────────────────────────┐   │
   │   │  ACTIVE: ALONE   │ ──────────────────────► │        ACTIVE: PEER          │   │
   │   │  poll: 60s (30s  │                         │  poll: 30s                   │   │
   │   │        if dirty) │ ◄────────────────────── │  quiet: 15s / stream: 30s    │   │
   │   │  quiet: 60s      │  all peers nil or > 5m  └──────────────┬───────────────┘   │
   │   │  stream: 300s    │                                        │                   │
   │   └────────┬─────────┘                         view hash      │  no view hash     │
   │            │                                   matches a      │  matches (peer    │
   │            │  peer seen with                   live peer      │  or local changed)│
   │            │  matching view hash                              ▼                   │
   │            │  (or vice versa on                ┌──────────────────────────────┐   │
   │            └─────────────────────────────────► │       ACTIVE: OVERLAP        │   │
   │               last overlapping peer leaves     │  poll: 10s                   │   │
   │               and 0 peers remain)              │  quiet: 10s / stream: 15s    │   │
   │                                                └──────────────────────────────┘   │
   └───────────────────────────────────────────────────────────────────────────────────┘
```

*(The engine starts hidden until `reportVisibility()` reports the window state, so launching Obsidian hidden emits no active presence `PATCH`. While `Inactive`, new local edits stay buffered in `dirtyLocal` until returning `Active` — no one-way sync without polling. Presence writes, renewals, and timer polling are suppressed while `Paused`, `NeedsLogin`, `awaitingInitialSync`, or `Offline` without sending a `nil` clear `PATCH`, so any existing lease expires naturally after `T_lease = 5 min`; resuming/logging in/coming online re-enters `Active` with an immediate presence write + poll.)*

#### Prune race & clobber recovery
- **Guard band (`T_lease = 5 min` vs `T_prune = 10 min`)**: Peers stop treating a key as active at `age > 5 min`, but only `nil`-prune it in their next scheduled `PATCH` once `age > 10 min` (unless total keys `>= 25`, in which case the oldest key `> 5 min` may be pruned to stay under the 30-key cap). Per V7 #6c, prune + insert runs atomically in one `PATCH`.
- **Monotonic `version` clobber check**: Every sync-root `PatchAppProperties` records `myLastPatchVersion = resp.Version`. When `drivefeed` observes a sync-root entry (`ch.FileID == rootID`), it ignores stale pre-write snapshots (`ch.File.Version <= myLastPatchVersion`). If `ch.File.Version > myLastPatchVersion` while locally `Active` and our `vsp_<id>` key is absent (clobbered by a peer's concurrent prune), the engine schedules a jittered `1–2 s` re-`PATCH` (loop-capped).

#### Sync Status telemetry (`SyncStatusSnapshot.Presence`)
Decomposed into two distinct views so discrepancies are obvious during debugging and use:
1. **Local judgement**: `peerMode` (`"alone" | "peer" | "overlap"`), `pollIntervalSec`, `quietDelaySec`, `streamCapSec`, and `visiblePaths` (the UI does not repeat a local active/inactive line or raise an alert if this device is absent/expired on Drive; `localActive` and `selfPresentOnDrive` remain in the snapshot payload for diagnostics/tests).
2. **Raw Drive presence table**: every `vsp_*` key last observed on the sync root folder (`clientKey`, `isSelf`, `updatedAtSec`, `ageSec`, `fresh`, `views` decoded to vault paths or raw 6-char hashes). Absence or expiry of this device's own entry is shown directly in the table without alert styling. (`rootVersion` remains in the snapshot payload for diagnostics/tests and is not displayed in the Sync status UI, matching `localActive` and `selfPresentOnDrive`.)

## 3. Two-Lane Priority Queue, Worker Pool & Lifecycle

- **Strict priority lanes**: `PriorityHigh` (live Vault/Drive events, `file-open`, startup local stat diff) drains completely before any
  `PriorityBulk` (Full Scan) item is popped.
- **`PriorityInteractive`**, above `PriorityHigh`: the file the user is looking at. A path enters it when it is in both `openPaths` and
  `pendingRemote` (either already queued lower and upgraded, or newly promoted). The active file is popped first. The lane is small by
  construction (open tabs only), so it cannot starve `PriorityHigh`.
- **Nothing here delays plugin load**: `onload` starts no sync work; `start` returns once the DB is loaded, persisted `meta["retryPaths"]` are re-seeded, and—only when `session.State == "done"`—`StartupLocalDiff` is queued (offline renames it finds are queued as actions, not mirrored inside `start`). Its Drive work (account check, session/initial-sync check, sync root, first token) runs as the startup system job. **Every loop start is a session start** (`Start`, and the restart after a scope reset):
  - **`session.State == "pending"`** (new DB, `DB_VERSION = 2` upgrade, `ResetSyncScope`, or manual **Reset sync history**): sets `awaitingInitialSync = true` (included in `blocked()`), skips `StartupLocalDiff`, and **does not** eagerly create the Drive sync root folder. Once logged in & online, `sysStartup` checks local in-scope count (`ListAllStats`) and Drive (`FindSyncRoot` + `ListChildren` if needed):
    - If `!ForcePrompt` and (local is empty OR Drive root does not exist OR Drive root is empty): silently auto-confirms `Policy = "merge"`. If **both** local and Drive are empty, ensures Drive root, captures `GetStartPageToken()`, sets `session.State = "done"` and `LastCompletedAtMs = now`, and skips Full Scan. If one side has files, ensures Drive root, captures `GetStartPageToken()`, sets `session.State = "running"`, and starts initial Full Scan.
    - Otherwise (`ForcePrompt == true` or both sides populated): keeps `awaitingInitialSync = true` and emits `GlobalStatusEvent.AwaitingInitialSync = true` so TS opens the Initial Sync modal immediately (running a bounded progressive `ListChildren` check up to a cap for `"Empty"` / `"Populated"` UI status).
  - **`session.State == "running"`** (interrupted initial sync): skips `StartupLocalDiff`, resumes the persisted `Policy` and `NextFolderID` cursor automatically without re-prompting, drains behind the closed gate, and completes the initial Full Scan.
  - **`session.State == "done"`** (consistent existing DB): normal startup catch-up (`StartupLocalDiff` + closed-gate drain), skipping Full Scan unless the dedicated periodic Full Scan timer (`FullScanIntervalMin` since `LastCompletedAtMs`) is due. The duration of the startup catch-up (local diff plus first drain) is on the Sync status page (`SyncStatusSnapshot.StartupCatchUp`). `ReturnToForeground(ctx, longAbsence)` re-runs `StartupLocalDiff` (when `session.State == "done"`) and closes the drain gate before polling when returning after a long absence, and flushes buffered local edits plus wakes failed retries. The only thing that ever holds the user is the open-file lock, and only for one file at a time.
- **Queue deduplication & per-path execution lock**:
  - `queued map[string]*Task` indexes items currently waiting in either lane (`High` or `Bulk`).
  - `inFlight map[string]bool` tracks paths currently executing in a worker; tasks are removed from `queued` upon worker pickup.
  - Enqueue deduplicates only against `queued[path]` (upgrading `Bulk → High` if needed). If an event arrives while `inFlight[path]` is true,
    it naturally enqueues once in `queued` without a separate `rerun` flag.
  - Dispatcher skips queued items whose `path` is currently `inFlight` until that worker finishes.
- **Concurrency & Parallel I/O**:
  - Worker pool of up to `MaxConcurrentWorkersLimit` (10) goroutines; the coordinator dispatches up to `PluginSettings.MaxConcurrentWorkers` concurrently (default 3; tests may pin `EngineDeps.WorkerCount`), and outbound Drive HTTP concurrency is bounded by `settings.MaxHTTPRequests(cfg)` (`MaxConcurrentWorkers + DriveRequestHeadroom`, default `6`).
  - Inside each task, Vault `Stat`/`Read` and Drive metadata/download requests run concurrently in child goroutines via `syscall/js` `Await`.

### Coordinator and Workers (rewrite plan Phase 4)

One goroutine, the **coordinator**, owns all scheduling state; workers do the I/O. Decided 2026-12-01 (plan D1); the message style
(typed messages, not closures) and the 4a/4b split were decided 2026-12-02.

- **Concurrency rule (standing)**: engine concurrency is message passing. Workers wait on channels, and the coordinator sends a job only
  when it is safe to run it; results come back as messages. Don't write lock / do / unlock code in goroutines, and don't fix a race by
  adding a mutex-guarded flag or counter: move the state into the coordinator and make the change a message. Locks are only for a
  resource many goroutines genuinely share and call directly, such as `syncstate.Cache` (and the log ring and metrics counters below).
  Why: in sub-batch 2a (2026-11-20), four review rounds kept finding races between independently locked state (login vs. heartbeat,
  guard count vs. hold, flags not cleared on reset); this design replaced it.

- **Goroutines**, all started by the engine:
  - **Coordinator** (one, for the engine's lifetime): a `select` loop over its inbox channel and its timers (poll cadence, heartbeat).
    It owns the lanes and the `queued` / `inFlight` maps, path leases, debounce entries, pending deletes and creates, the echo maps,
    in-session delete marks, deferred folder-trash checks, the active change batch, Full Scan and poll scheduling, settings, and every
    hold (paused, `NeedsLogin`, login pending, `awaitingInitialSync`, offline, sync root trashed or missing, mass-missing guard, `pendingInitialDeletes`). Nothing else touches them, so
    they need no mutex.
  - **File workers** (pool up to `MaxConcurrentWorkersLimit`, active dispatch gated by `PluginSettings.MaxConcurrentWorkers`, default 3; tests may pin `EngineDeps.WorkerCount`): each loops on a job channel fed by the coordinator and reports `JobDone`.
  - **System worker** (one): runs poll and Full Scan jobs, so a long scan never takes every file worker, a poll never waits behind a
    slow upload, and a poll and a Full Scan never run at once.
  - Workers are restarted per **epoch** (clear all, sync-root change, account reset): the old ones are stopped and drained before the
    reset runs. The coordinator keeps running.
  - **Timers** (per-path debounce, delete correlation) are `time.AfterFunc` whose callback only sends a message, such as
    `DebounceFired{path, gen}`; the generation lets the coordinator ignore a timer that fired after it was cancelled.
  - **RPC callers** (bridge calls from TypeScript) and the TS event stream send a message and wait for the reply.
- **Typed messages**: one Go type per operation (`VaultEvent`, `DebounceFired`, `Job`, `JobDone`, `Enqueue`, `RecordDriveEcho`,
  `ConsumeDriveEcho`, `ClearDeleteMarkBefore`, `SetHold`, `AcquireLease`, ...), handled by one `switch` in the coordinator. A message
  that needs an answer carries a reply channel; the rest are one-way. The inbox is FIFO, so one-way messages from one sender are
  applied in the order sent, and a message sent before an action is applied before anything that action causes (for example
  `RecordDriveEcho` before the upload can appear in the feed).
- **Deadlock rule**: the coordinator never waits on a worker or on network, Vault or Drive I/O; it only sends one-way messages and
  replies. A worker or RPC waits on the coordinator only for a short reply. Exceptions, decided 2026-12-02: the coordinator may write
  log messages (the log ring and the metrics counters keep their own small mutexes; they take no part in scheduling), and it may push
  notices and status to TypeScript (`EmitNotice`, `EmitGlobalStatus`), the same kind of quick synchronous call into JS. It does not
  write `Cache`: the worker that finishes a change batch's last task gets the token in its reply and commits it. **Any other I/O on
  the coordinator is proposed to the user first**, with the benefit it brings.
- **Published holds**: settings and holds (paused, `NeedsLogin`, login pending, offline, sync-root flags) are read far more often
  than they change, so after each change the coordinator publishes an immutable copy through one `atomic.Pointer`. Any goroutine
  reads it without a message; every change is still a message, answered after the new copy is published, so a caller that changes a
  hold sees it at once.
- **Lifetime**: the coordinator and the vault-event goroutine run from `NewEngine` until `Close`; `Stop` ends only the workers
  (the queue keeps its tasks, and `Start` resumes them). A worker told to stop hands back a task it was given but never ran.
- **Path leases** replace both the old `pathLocker` and the queue's `inFlight` check: the coordinator grants a lease when it dispatches a
  job, and manual-resolution RPCs and the mass-missing guard ask for the same lease by message. A job never holds two leases except a
  rename's old and new paths, granted together.
- **`syncstate.Cache`** is the one object shared between goroutines; workers call it directly and it keeps its own synchronization.
- **Tests**: with `runLoops=false` the coordinator still runs but no workers do; the test harness executes dispatched jobs on the test
  goroutine, so multi-device tests stay deterministic.
- Behavior is preserved first (4a: P4.1–P4.3), then the new scheduling is added (4b: P4.4–P4.8).

- **Pause / Resume & Sync-root reset notices**:
  - `Pause()` sets and persists `meta["engineState"].Paused = true`; active workers finish cleanly, no new tasks dequeue, and **Full Scan pauses**.
  - On startup, if `engineState.Paused == true`, keep workers paused and call `EventSink.EmitNotice(...)` (`"VaultShare conflict resolution is paused. Use Resume sync in Sync status or the command palette to continue."`, persistent Notice `duration = 0`).
  - `Resume()` sets `Paused = false`, persists `meta["engineState"]`, wakes workers, `changes.list` poller, and paused Full Scan.
  - When `UpdateSettings` changes `syncRootFolder` while `Paused == true`, Go emits an informative persistent Notice (`"Sync root folder updated and local sync baselines reset. Sync is paused; run Resume sync to continue."`).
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
- **`TriggerEventSync(ctx, reason, path)` & `FlushPending(ctx, poll)`**: Both drain the `eventCh` FIFO barrier so any preceding `vault.on('modify')` reaches the coordinator first, then flush all `dirtyLocal` paths, active local debounces, and held pending deletes onto `PriorityHigh`. `TriggerEventSync` returns immediately and asks the coordinator for a coalesced `changes.list` poll (`minPollSpacing = 5 s`), used on `file-open` (with `path` to prioritize untouched files during initial sync), `active-leaf-change`, `layout-change` (tab close), desktop `focus`, and `online`. `FlushPending(ctx, poll)` blocks until `PriorityHigh` drains: `poll=false` is used on `visibilitychange` `hidden` and desktop `blur` settle; `poll=true` first waits for a `changes.list` poll (unless deferred behind an active Full Scan) and is used on `quit`, the **Sync** indicator click, and Sync Status **Flush and sync now**. (`FlushPath` / `msgFlushPath` are removed.)

## 4. Self-Contained Task Execution & Resolution Pipeline

Every task ignores stale trigger payloads and evaluates fresh state in two phases:

### Phase 1: Parallel Metadata Gather (No Open-File Lock)
1. Concurrently run `VaultPort.Stat(path)` and `DrivePort.FindByPath(rootID, path)` (plus `Cache.GetFile(path)`).
2. **Fast-path skip**: If local `(size, mtimeMs)` matches `LastSynced` and Drive `(size, md5, modifiedTime, count==1)` matches `LastSynced`, exit.
3. Lazily compute local SHA-256/MD5 only when local `(size, mtimeMs)` changed or `LastSynced == nil` with matching size (rebaseline check).

### Phase 2: Classify & Execute

Classification first runs the stamp checks of §7 on each Drive version: a lost write (C3) or a stale trash (C6) turns
an apparent single-sided change into a conflict. Every upload and trash below carries a stamp. Which conflicts are resolved automatically
and which wait for the user is decided per entry in §8; the rules below are the current behavior.

1. **Identical versions** (equal checksum, or equal `size + mtime + mime` when checksums absent) → update `FileRecord.LastSynced` and return.
2. **Single-sided change**:
   - Local modified/created, Drive unchanged/absent → upload (`UpdateFile` / `CreateFile` with local `mtimeMs`).
   - Drive modified/created, local unchanged/absent → `DownloadFile` **before** `WithOpenFileLock` → write local inside lock.
   - One side deleted, other unchanged → **trust a deletion that is visible in a trash; an item that is simply missing is flagged**. If
     confirmed, mirror trash (`TrashFile` / `VaultPort.Trash` via `app.fileManager.trashFile`) and clear `FileRecord`, otherwise flag `Conflict{Kind: "missing"}`.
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
   - **Primary Drive file**: when several Drive files share the path, the one with the smallest ID receives the result and the others
     are trashed after it is written (§7, Convergence). This choice only decides which file ID survives. Which *content* survives is
     decided by the rule below, and timestamps take part in that only under `Keep newest` / `Keep oldest`, where the user asked for it.
   - **`Merge (text only)`**: Skip if not in `SyncResolution` or non-text extension. Pre-fetch all Drive version contents + `DownloadRevision(fileID,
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
  with the resolver's own trash checks (`localDeleteConfirmed`, `driveFileFate`), so trashes drop out, and a Drive file live at the path
  means not missing. These checks cost Drive calls, so they only run past the threshold; the live-at-path check lists each folder once
  per pass (`liveNames`). Each path is checked again under its lease, with a fresh lookup, just before it is flagged.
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
- `merge` (text only): merges the local file with every Drive copy live at the path now, as the Merge rule does (the baseline
  revision as base), writes the result locally and uploads it. A result with markers becomes a `markers` conflict; an unmergeable set is an error
  and the conflict stays listed. Deferring is no call at all.
- `delete`: trashes the Drive copies live at the path now (never other recorded IDs: they may have moved out of the vault, or been purged),
  then the local file, then the record. Drive goes first because it can fail; a Drive 404 counts as already gone. On any failure the record,
  and so the conflict, stays listed, usually with the local file untouched.

## 5. Full Scan Walker & Initial Sync Policy Execution

- **Triggers**: initial sync (`session.State == "running"`), the dedicated periodic audit timer (`FullScanIntervalMin` since `session.LastCompletedAtMs`, no 10-min `autoScanRetrySpacing`), rejected `changes.list` tokens, and the manual `Full Scan` command. Routine startups with `session.State == "done"` skip Full Scan unless the periodic timer is due.
- **Initial Sync Policies (`ConfirmInitialSync` / `ResolveInitialDeleteGuard`)**:
  - Only active while `session.State == "running"`, `rec.LastSynced == nil`, and `path` is not marked in `postStartLocal` (or local `mtimeMs < session.StartedAtMs`). Post-start user edits/creates, periodic scans, and manual scans always use `"merge"`.
  - **`"merge"`**: standard §4 resolution pipeline (`SyncResolution`).
  - **`"preferDrive"`**: identical checksums re-baseline without transfer; 1 live Drive file overwrites local under `WithOpenFileLock` (even if local differs) and updates `LastSynced`; `>1` Drive duplicates fall back to normal `SyncResolution`/`Manual`; Drive-only files download; local-only files either upload (`!DeleteUnmatched`) or enter `initialDeleteCandidates` (`DeleteUnmatched`).
  - **`"preferLocal"`**: identical checksums re-baseline without transfer; local file uploads to primary Drive file (smallest ID) and trashes extra Drive duplicates; local-only files upload; Drive-only files either download (`!DeleteUnmatched`) or enter `initialDeleteCandidates` (`DeleteUnmatched`).
  - **20-file mass-deletion guard on `DeleteUnmatched`**: `initialDeleteCandidates` are held until the initial Full Scan cycle finishes (`complete == true`). If `<= 20` or `DeleteUnmatchedConfirmed == true`, they are moved to native trash (`VaultPort.Trash` / stamped `DrivePort.TrashFile`). If `> 20` and `!DeleteUnmatchedConfirmed`, the engine pauses, records `PendingInitialDeletes{Count, Side}` (included in `GlobalStatusEvent`), and emits a persistent Notice naming the exact count `N`; `ResolveInitialDeleteGuard(confirmDelete)` either sets `DeleteUnmatchedConfirmed = true` and resumes trashing them, or clears `DeleteUnmatched` and resumes syncing them normally.
  - **Clean completion invariant**: `session.State` flips to `"done"` (recording `LastCompletedAtMs`) **only** once the initial Full Scan cycle finishes (`complete == true`), no `PendingInitialDeletes` confirmation is outstanding, **and** all queued initial-scan tasks have drained (so workers never lose the active policy mid-queue).
- **Pause coupling**: checks the holds before each folder; when sync is paused (or otherwise held) the scan stops, keeping its cycle position, and the next scan continues the cycle (zero Drive API calls while paused).
- **Round-robin cycle**: a scan is one cycle over every known Drive folder ID (the sync root and the cached `FolderRecord`s) sorted by ID. It starts at `meta["session"].NextFolderID`, records the next ID after each folder it finishes, wraps from the end of the list to the start, and stops back at the folder this session started from. Folders done in an earlier session are visited again (they may have changed), short sessions continue the cycle instead of starting over, and a folder interrupted mid-listing is rescanned. Folders found during the cycle are added to it; a cached folder Drive no longer has is forgotten. Only a full cycle advances `LastCompletedAtMs` (and, when initial tasks drain, marks `session.State = "done"`).
  - Local files absent on Drive are found per directory, once every Drive folder at that path has been listed this session; local files
    in a directory with no Drive folder are found in a final pass that needs no Drive call. Missing files from the whole session still
    go past the mass-deletion guard together.
- **Audit & duplicate detection**:
  - Runs as a job on the system worker, which runs one poll or Full Scan at a time (`RequestFullScan` asks the coordinator for one), so
    `folders` updates never race.
  - Pure discovery pass: refreshes `FolderRecord`s and enqueues diverged/unknown non-busy paths at `PriorityBulk` without emitting unlocked
    per-file discrepancy warnings; `resolvePath` (holding the exclusive per-path lock with fresh Vault, Drive, and Cache state) is the sole
    authority that logs `WARN` discrepancies (e.g., disk file older than DB record) and duplicate Drive files.
- **Concurrency & transactional safety**:
  - `OnVaultEvent` routes through the vault-event goroutine (`eventRouterLoop`, FIFO, for the engine's life), which enqueues
    rename/empty-folder-delete actions onto the action lane by message (zero Drive I/O in event ingestion; holds apply uniformly).
  - `ResetSyncScope` and `ClearAllState` execute under an epoch barrier (`resetEpoch`) that cancels and joins active loops, clears queues/timers,
    resets DB, and restarts cleanly.
  - `pullDriveFile` re-verifies local content inside `WithOpenFileLock` after editor save-flush (aborting to `pull-retry` merge on concurrent edit),
    `pushExistingLocalFile` re-checks Drive `headRevisionId` before `UpdateFile`, and `beginLocalWrite` registers echo suppression *before* Vault
    writes/renames.

## 6. Metrics, UI Status Delivery & Testing Matrix

### `SyncStatusSnapshot` & Instrumentation
- `Paused bool`, `AccountCheckPending bool` (mirrors `h.loginPending` while a Google account verification is still pending), `FullScan`: `{Active bool, Scanned int, Total int, FilesPerSec float64}`.
- `Queued`: `{High int, Bulk int}`, `InFlight int`.
- `HighPriLatencyMs`: `{EWMA float64, Last float64, Max float64}` (`EWMA` with `alpha = 0.2`, measured enqueue → task completion).
- `SessionResolutions`: counters reset at plugin load (`Merged`, `KeptNewer`, `KeptOlder`, `KeptLocal`, `KeptDrive`, `Pushed`, `Pulled`, `Trashed`,
  `Renamed`, `ManualFlagged`).
- `Conflicts`: `{Markers int, Versions int, Missing int, Total int}` (from `Cache.conflictPaths`).
- `FailingPaths`: `[]FailingPathEntry` (`{Path, Attempts, LastError, NextRetryAtMs?}`), populated from `coState.retries` for entries with `attempts >= retryWarnAfter` (`3`), sorted ascending by `Path` (always serialized non-nil `[]`).
- `AwaitingInitialSync bool`, `PendingInitialDeletes *InitialDeleteGuard` (in `GlobalStatusEvent`); `Presence` (`PresenceStatus` — decomposed local judgement + Drive presence table, see §2).
- **Global indicator push (`EventSink.EmitGlobalStatus`)**: Emits `GlobalStatusEvent{Paused, NeedsLogin, AwaitingInitialSync, PendingInitialDeletes, ConflictsTotal, PendingWork, CatchingUp, FullScanActive}` immediately on any status transition **plus a 1-minute heartbeat** so the global indicator cannot go stale.
- **Sync Status pull (`Engine.GetStatusSnapshot`)**: No Go-side 1 Hz ticker. While the Sync Status window is open, it polls `SyncStatusSnapshot` O(1) from Go memory every 2 s (and on `globalStatus` events) without a Refresh button; zero snapshot traffic occurs when closed.
- **Logging stream**: Go retains an in-memory ring buffer for hydration on open and pushes `EmitLog` only while a Logging view is subscribed.

### Native Go Test Suite (`go test ./go/syncengine/...`)
- Strict lane ordering (`High` preempts `Bulk` queue during active Full Scan; `file-open` skips debounce).
- In-flight re-enqueue + per-path mutex (second event during execution queues once without `rerun` flag; concurrent workers never collide on the
  same path).
- Symmetric external rename correlation (`Delete→Create` and `Create→Delete`), in-app `OnLocalRename`, and startup offline rename diff.
- Open-file lock ordering (verify `DownloadFile` / `DownloadRevision` complete *before* `WithOpenFileLock` enters).
- Open with a pending Drive change (`openlock_test.go`): early lock is taken (`Task.EarlyLock`) when popping the active file from
  `PriorityInteractive` while in `pendingRemote`; it is released at `OpenLockTimeoutSec` with the file untouched, and edits typed after
  the release are merged; `0` or an absent `pendingRemote` entry never locks before the download; opening a file requests a poll
  without blindly enqueueing `TaskSync`.
- Interactive lane, gate, initial sync, continuous modes, and start (`interactive_test.go`, `gate_test.go`, `drivefeed_test.go`, `cadence_test.go`, `loops_test.go`, `initialsync_test.go`):
  `PriorityInteractive` preempts `PriorityHigh`, active file first; **everything** (except the startup system job) waits while the drain
  gate is closed or `awaitingInitialSync` is true; `pendingRemote` is filled per page and by Full Scan, and cleared on a task's success; `start` returns before the
  first `changes.list` call; presence-driven adaptive cadence (`Inactive` / `Alone` / `Peer` / `Overlap`, `T_quiet` / `T_stream` / `T_one_and_done` publish timers, `T_renew` / `T_view_debounce` / `T_lease` / `T_prune`, mobile `SetVisible(true)` buffered-edit flush + retry wake); a failing path doesn't hold back the token and is persisted in
  `meta["retryPaths"]` before the token commits; initial sync session detection (auto-merge when empty, empty-both-sides skips Full Scan, `ForcePrompt` always prompts, `preferDrive` / `preferLocal` with `postStartLocal` protection, `>20` `DeleteUnmatched` mass-deletion guard pause/confirm, and `State = "done"` only after initial tasks drain); periodic Full Scan respects `FullScanIntervalMin` from `LastCompletedAtMs` without running on routine startups; 1-minute heartbeat pauses while hidden and catches
  up on `SetVisible(true)` (`cadence_test.go`); `TriggerEventSync` drains the `eventCh` barrier, flushes all `dirtyLocal`/debounces, and requests a coalesced poll; `ReturnToForeground(ctx, true)` closes the gate + runs `StartupLocalDiff` (`loops_test.go`).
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
  A held upload is an expected hold, not a failure (no error log, no retry): the coordinator keeps its path and queues it again when
  the folder is restored.
- Full Scan pausing cleanly when conflict resolution pauses; the round-robin cycle resuming after an interruption, wrapping to revisit
  earlier folders, scanning folders found during the cycle, and finding local-only files (`fullscan_cycle_test.go`).
- `changeToken` persisted only after all tasks in a `changes.list` batch finish (remains unadvanced if paused/canceled mid-batch).
- Two engines sharing one fake Drive (which allows duplicate names, has no conditional write, and delivers the feed
  with a controllable delay), one parameterized case per §8 entry: both engines reach the same final state, no content is lost, and
  neither uploads again once they agree. Plus: drain gate holds uploads until the feed is applied; poll triggers coalesce; own echo and
  crash-after-upload re-baseline without transfer; unstamped writes are reported as external (`conflicts_test.go` runs the §8
  catalogue; `gate_test.go`, `cadence_test.go`, `stamps_test.go`).

## 7. Multi-Client Protocol

### Stamps (`appProperties`)

Written in the same request as the change they describe. Keys are short because key + value is limited to 124 bytes.

| Key | Set by | Value |
| :--- | :--- | :--- |
| `vsw` | `CreateFile`, `UpdateFile` | Writer: `meta["clientId"]` of the uploading client. |
| `vsb` | `CreateFile`, `UpdateFile` | Base: the `headRevisionId` the uploaded content was derived from (the client's baseline at upload; empty on create; for a conflict resolution uploading over a Drive head — merge, manual Keep local, `keepLocal`, `keepNewest`/`keepOldest` local win, or `preferLocal` — the Drive head that was resolved/overridden). |
| `vst` | `TrashFile` | Trasher: `clientId` of the client that trashed the file. Cleared (`null`) by `UntrashFile` and by any content upload. |
| `vstb` | `TrashFile` | The `headRevisionId` the trashing client had as its baseline. Cleared with `vst`. |

- Stamps live on the file, not on each revision: they describe only the latest write and the latest trash.
- A head with no `vsw`, or a trashed file with no `vst` (and `explicitlyTrashed=true`), was changed outside the plugin (§8, C14).
- One Go type, `syncstate.Stamp{Client, Base}`, carries both kinds: (`vsw`, `vsb`) as a file's `Write` stamp and (`vst`, `vstb`) as
  its `Trash` stamp.
- `SyncedBaseline` gains `Write *Stamp`: the write stamp of the baseline revision, copied from the Drive head whenever the baseline
  advances (upload or pull). A baseline is **authored here** when `Write.Client` is this client's `clientId`; then `Write.Base` is the
  revision that upload started from. This is derived on use, not stored, so a client can later tell whether its own write survived.

### Pull Before Push (Client Was Offline, or Just Started)

- **Drain gate** (absolute): at every session start, login, **Resume sync**, long-absence foreground return (`ReturnToForeground(ctx, true)`),
  and after going offline, workers stay parked until one full `changes.list` drain from the persisted token has been ingested (only
  system jobs such as startup run behind the closed gate). Reason: folder renames, moves and trashes made by other clients must reach
  the `folders` cache before any path-based task runs, or a queued upload would re-create a file at its old path.
  - Lifting a hold (Resume, login) closes the gate in the same coordinator step, so no queued upload runs before the drain. Closing the
    gate abandons the current change batch (its token is never committed; the next drain re-reads from the saved token). Going offline
    closes it without asking for a poll; the next successful poll reopens it.
- **Per-task fresh state**: each task then gathers both sides anew (§4, Phase 1) and compares the Drive head with its baseline. If the
  head is still the baseline revision, the local change uploads. Otherwise it is a content conflict (C1, C2), resolved before upload.
- **Last check**: `GetFileMeta` immediately before `UpdateFile` (existing), now also reading the stamps.

### Fresh on Focus (Client Starts Editing a File Another Client Changed)

- `file-open`, `active-leaf-change`, `layout-change` (tab close), and desktop `focus` call `TriggerEventSync(ctx, reason, path?)` (which flushes `dirtyLocal`/debounces and requests a coalesced `changes.list` poll, §2), and any pending change for an open tab enters
  `PriorityInteractive` (active file first).
- During an active initial sync (`session.State == "running"`), `TriggerEventSync(ctx, "open", path)` on an untouched file (`LastSynced == nil`, not `postStartLocal`) also promotes that path directly to `PriorityInteractive` (with early lock for `"merge"` / `"preferDrive"`, never for `"preferLocal"`).
- If the local file is unchanged since its baseline, the newer Drive content replaces it under `WithOpenFileLock` before the user types.
- Obsidian cannot hold back typing while that runs. Edits made in the gap make the same file a content conflict (C1), so the merge path
  is required regardless of how fast notification is.

### Open File With a Known Pending Change (1b Early Lock)

The feed drain and Full Scan run in the background and never hold the user. The one case where the user waits up front is when the
active file already has a known remote change in `pendingRemote`:

- **Lock early on `pendingRemote`** (`coord_queue.go`, `openlock.go`): when `popJob` picks the active file from `PriorityInteractive` and
  `pendingRemote[path]` is true, it marks `SyncTask.EarlyLock = true`. `resolveUnderEarlyLock` resolves the file while holding the
  open-file lock up front so the **Synchronizing...** overlay is up before the user types. Everywhere else the lock is taken late,
  around the local write only. The resolver's own late lock nests inside the early one; the TypeScript lock counts holders per path.
  - Relying on `changes.list` + `pendingRemote` (replacing the earlier per-open `GetFileMeta` pre-check and `gateBypass`) avoids redundant
    Drive API lookups on ordinary opens while still updating linked notes in the same feed drain.
- **Bounded wait**: `PluginSettings.OpenLockTimeoutSec` (default `5` s; `0` turns early locking off; clamped to `60` s), counted from when
  the early lock begins. The lock is released when the resolve ends or at that deadline, with the file unchanged. The resolve keeps
  running: when the content arrives it takes the normal late lock, and the `localSnapshot` re-check sends anything the user typed
  meanwhile to the merge path (C1) instead of overwriting it. Offline, paused or `NeedsLogin`, the task isn't dispatched, so nothing locks.

### Lost-Write Detection (No Conditional Write)

Two clients can both pass the last check and upload; the second upload silently replaces the first as head. The client whose write was
replaced detects it, because it still holds that content locally:

- On seeing a Drive head `H` that is not its baseline revision, a client reads `H`'s `vsb`:
  - `vsb` = its baseline revision → `H` descends from what this client has. Ordinary remote change.
  - Baseline not authored here → this client only missed intermediate revisions. Ordinary remote change; the authors of those
    revisions check their own.
  - No `vsw` on `H` → external write (C14). Its interim handling (§8) is an ordinary remote change plus a log message, so it is not
    tested as a lost write: an unstamped head says nothing about its base (decided 2026-12-03, user accepted the Phase 5 choice).
  - Baseline authored here and `vsb` ≠ baseline revision → either the write was lost, or other clients made ordinary edits on top of
    it (B edits twice: `H`'s base is B's first edit). Two tests tell them apart (decided 2026-12-02, after the Phase 5 review):
    - **Same base**: `H`'s `vsb` equals the `vsb` of this client's write. `H` was written from the same revision, so it can't contain
      the write: lost. Works for every file type and costs no download; it catches the direct race.
    - **Buried write, text only**: three-way merge with base = the write's `vsb`, sides = the revision this client wrote and `H`. The
      write was included exactly when the result equals `H`. The local file is not a side, so later local edits don't matter. This
      fetches two earlier revisions and is logged as a warning.
    - Anything else can't be decided and counts as not lost: a binary file with another base, a revision Drive has pruned (logged),
      or a write that created the file (empty `vsb`).
  - A lost write is resolved **automatically, like a concurrent edit (C1)**: the `SyncResolution` rules, where the merge uses the
    write's `vsb` as base so both the write's edits and `H`'s count. Not lost → the ordinary paths (pull, or C1 with the baseline as
    base).
- A client offline when its write is replaced runs the same check when it returns; its local file keeps the content until then.

### Trash Stamps

- A trashed file whose `vstb` differs from its `headRevisionId` was trashed by a client that had not seen the latest content (C6).
- Trashing a folder stamps only the folder. Its files report `trashed` with `explicitlyTrashed=false` and no `vst`; folders have no
  revision, so there is no `vstb` for them (C11).

### Convergence (No Ping-Pong)

All clients must reach the same state from the same inputs without coordinating:

- **Order-independent merge** (§1): the same versions give the same bytes on every client.
- **No redundant upload**: a client never uploads content whose MD5 equals the current head's; it re-baselines instead.
- **One tie-break rule** wherever a winner must be picked among Drive items (duplicate files, duplicate folders, competing names):
  the smallest ID, by plain string comparison. Never a timestamp: `modifiedTime` comes from device clocks, and a folder's changes when
  it is renamed or moved, so two clients can read different values and pick different winners.
  - IDs are opaque (Google documents no structure or ordering), and `files.generateIds` hands them out before the file exists, so the
    smallest ID is not the oldest item. The rule is arbitrary on purpose; it only has to be the same everywhere.
  - Picking a survivor never discards content: a duplicate file is trashed only after the resolved content is in the primary, and a
    duplicate folder only after its children were moved out. Repairing duplicates is therefore deterministic and repeatable.
  - `gdrive.pickCanonicalFolder`, Full Scan's folder choice and `pickPrimaryDriveFile` use this rule.
- **Duplicates merge two-way**: with more than one Drive file at a path (C4, C9), each client's baseline names a different one of
  them, so a three-way base would make clients disagree about which side changed. The merge of duplicates is two-way, which depends
  only on the versions.
- **Idempotent repairs**: consolidating duplicates or restoring a lost write may be done by two clients at once; the second finds the
  work done (same MD5, already trashed, already moved) and stops.
- **Feed lag**: a write reaches the feed after about 1–3 s, and a file inherits a folder's trash several seconds after the folder's own
  entry (V4, V6). The token is persisted only after a batch is applied (§2), a file may appear more than once, and Full Scan remains the
  backstop for anything the feed missed.

## 8. Conflict Catalogue

Each entry names the situation, how it is detected and how it is handled (decided 2026-12-01).

- **Today** is what §4 currently does, for reference.
- **Handling** is the resolution to implement. "Same" means as **Today**.
- **Manual** means the user chooses: keep the local file, keep the remote file, run an N-way merge (text only), or defer. If one side
  is deleted or missing, choosing that side deletes the other file.
- **Latent bug** means the condition is not detected today. The interim handling is listed; each has a `TODO(C<n>)` in the code for a
  proper resolution later.

| ID | Conflict | Detection | Today | Handling |
| :--- | :--- | :--- | :--- | :--- |
| C1 | **Concurrent edit, text**: local file changed and the Drive head is no longer the baseline. | Local hash ≠ baseline and `headRevisionId` ≠ baseline revision. | `SyncResolution` rules; merge may leave `markers`. | Same. |
| C2 | **Concurrent edit, non-text** (PNG, MP4, PDF): as C1 but no merge is possible. | As C1, non-text extension. | `SyncResolution` rules without merge; else `versions`. | Same. |
| C3 | **Lost write**: this client's upload was replaced by an upload that was not based on it. | §7: baseline authored here, head `vsb` ≠ baseline revision, and the same-base or buried-write test says lost. | Not detected before Phase 5. | Automatic, like C1, merging against the write's own base (decided 2026-12-02; was manual). |
| C4 | **Duplicate file**: two clients created the same path; Drive holds two files with one name. | `FindByPath` returns more than one live file. | N-version resolution; extras trashed. Since Phase 5 the duplicates merge two-way (§7), so text versions that can't be combined end in `markers`. | Same. |
| C5 | **Duplicate folder**: two clients created the same folder path. | `len(foldersByPath[p]) > 1`. | Before Phase 5, never consolidated: files in a non-canonical folder never reached any vault. Full Scan now moves each duplicate's children into the canonical folder and trashes it. | Same. |
| C6 | **Edit versus trash**: one side changed the content, the other trashed the file. Includes a stale trash. | Local changed and Drive trashed; or Drive head changed and local delete confirmed; or `vstb` ≠ `headRevisionId`. | `missing` (a stale trash is held, not mirrored, since Phase 5). | Manual. |
| C7 | **Missing without trash**: a synced file is gone on one side with no trash signal (`404`, purged, vault folder unmounted). | Absent, and neither `driveFileFate` nor `localDeleteConfirmed` confirms. | `missing`; never auto-deleted. | Manual. |
| C8 | **Rename versus rename**: two clients gave the same file different names or parents. | A pending local rename for a file ID whose Drive name or parent changed from the baseline to something else. | Not distinguished; last `files.update` wins, with a log message. | Same (accepted behavior, 2026-12-24: last `files.update` wins). |
| C9 | **Rename onto an occupied path**: a rename or move lands on a path where another client created or moved a different file. | After the rename, the path has more than one live file. | Falls into C4. A client holding its own file at the target doesn't mirror the rename; its old path is held as `missing`. | As C4. |
| C10 | **Write into a trashed or removed folder**: a create, upload or move targets a folder another client trashed or moved out of the root. | Target `FolderRecord` trashed or forgotten; or the created file comes back `trashed`. | Only the sync root is checked; a created file that comes back `trashed` is logged. | Same (accepted behavior, 2026-12-24, plus a log message naming the file and the folder). |
| C11 | **Folder trash versus change inside**: one client trashed a folder while another edited or created a file in it. | File `trashed` with `explicitlyTrashed=false` while local changed or is new. | Mirrored as deletions, or `missing` if local changed. | Same. |
| C12 | **Merge base unavailable**: C1 or C3 where the base revision was pruned (over 30 days offline, or 100 revisions) or cannot be downloaded (V1). | `DownloadRevision` reports not found. | Two-way merge fallback. | Same. |
| C13 | **Name collision across platforms**: Drive files whose paths differ only by case, or contain characters a device cannot store. | Case-folded or sanitized path equals another tracked path. | Paths differing only by case are logged and resolved like duplicates (C4); unstorable characters are not handled. | Deferred (2026-12-24; document caveat in `README.md`). Interim: treat case-only as C4. |
| C14 | **External change**: content, name, location or trash state changed by something other than the plugin. | Head without `vsw`; explicit trash without `vst`; move out of the sync root. | Treated as an ordinary remote change; a content change without `vsw` is logged. | Same (accepted behavior, 2026-12-24, plus a log message naming the file and what changed). |
| C15 | **Mass missing**: more than 20 synced files missing at once. | Mass-deletion guard (§4). | Flags each `missing`, pauses. | Same. |
| C16 | **Unresolved merge markers**: a merged file still contains conflict regions. | Markers present after merge. | `markers`. | Manual; stays a conflict until the markers are removed. |

- C3 is a new detection. C8, C10, C13 and C14 are latent bugs: detection is added now, a full resolution is not. The others exist and
  gain stamp-based precision.
- C14: with `drive.file`, files *created* by other applications are invisible to the engine and cannot be reported at all.
