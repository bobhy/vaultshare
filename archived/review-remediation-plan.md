# VaultShare V2 — Review Remediation Plan

Tracks the multi-batch remediation of all findings from the whole-codebase review and design/functional spec audit.

Items tagged `IR-*` come from the independent second-opinion review in `dev-docs/independent-review.md` (merged 2026-11-20), which has the mechanism and evidence for each. Sub-bullets starting **Added (IR-xx):** extend an existing item; new items are appended at the end of their batch so existing IDs stay stable.

**Status (2026-11-20): paused for a design review.**

**Update (2026-12-01):** the design review produced the multi-client design. Batch 2's open items are carried forward by `multi-client-rewrite-plan.md` (see its mapping table); Batches 3–5 remain tracked here.

**Update (2026-12-03): Batch 2 closed** (rewrite plan P8.3). Every open point was fixed, found done by a rewrite phase, or moved to the rewrite plan's backlog; each item below says which.

- Sub-batch 1a: done and committed.
- Sub-batch 2a (B2.6, B2.9, B2.11, B2.12): implemented through three review-and-fix rounds; staged, not committed. The fourth review's 11 findings are open as B2.14.
- Every other batch and sub-batch is on hold until we've reviewed how the engine's deletion, sync-folder and account state fits together.

## Workflow & Verification Rules

- Work through one batch at a time.
- After implementing a batch, run the full verification suite:
  ```sh
  GOCACHE=/tmp/go-build go test -race -count=1 ./go/... && npm test && GOCACHE=/tmp/go-build npm run build && npm run lint
  ```
- Mark completed items `[x]` in this file as they are verified.
- For bugs marked **reproduced**, add the regression test first and confirm it fails before the fix. Reproduction tests from the independent review live (until the scratchpad is cleared) in `/tmp/claude-1000/-shares-src-obsidian-vaultshare/7a78068b-c29c-49ae-b71e-cc1e6cb76e00/scratchpad/{enginerepro,mergeprop}/`; if they are gone, rewrite them from `dev-docs/independent-review.md`.
- When a full batch has been completed, run `/code-review` on the sub-batch's uncommitted changes. Fix its important findings (or list any deliberately deferred, with the reason, under the item), add a test for each fix, and re-run the verification suite. Added 2026-11-20 after the review of 2a found seven important bugs that the tests had missed.
- Stop at the end of each sub-batch for manual testing and git commit. Batches run in order 1 → 5; sub-batches:

  | Sub-batch | Items | Theme |
  | :-- | :-- | :-- |
  | 1a | B1.7 | Line endings; merge property test |
  | 2a | B2.9, B2.6, B2.11, B2.12 | Deletion safety |
  | 2b | B2.1, B2.10, B2.13, B2.7 | Liveness |
  | 2c | B2.3, B2.4, B2.5 | Drive folders and renames |
  | 2d | B2.2, B2.8 | Drive client, token manager, settings |
  | 3a | B3.1, B3.3, B3.5 | Wasm crash and lifecycle safety |
  | 3b | B3.2, B3.7 | Per-vault storage identity and migrations |
  | 3c | B3.4 | Vault port, `trashFile`, transport |
  | 3d | B3.6 | Bundle size |
  | 4a | B4.1, B4.2 | Settings propagation; conflict navigator |
  | 4b | B4.3, B4.4, B4.6 | Views, lifecycle, reconcile actions, Notices |
  | 4c | B4.5 | OAuth handoff (touches the Worker repo `~/src/obsidian/vault-share`; needs explicit go-ahead to deploy) |
  | 5 | B5.1–B5.4 | CI, codegen, hygiene, docs |

- Cross-batch dependencies: the B2.11 guard lands before its bulk action in B4.4 (until then, held deletions are ordinary `missing` conflicts resolved one at a time); the B3.2 key change lands before B4.6 deletes the TS helper; B4.1 sets `MAX_MIDDLE_RULES = 2` and B5.2 replaces it with a generated constant; the B2.12 test fake uses flat-trash semantics that B3.4 then implements for real.

---

## Batch 1: Go Merge Engine (`go/merge/`)

- [x] **B1.1 (`C1`) Fix `Diff3Merge` overlap boundary (`diff3.go`):**
  - Fix `hunksOverlap` so an empty insertion hunk `[s, s)` at the exact start of a non-empty edit/delete hunk `[s, e)` (`s <= hStart && hStart < e`) is recognized as overlapping.
  - Ensure `basePos` is strictly monotonic, `aStart`/`bStart` never go out of bounds (preventing Wasm slice panics), and `Diff3Merge(a, o, b)` is symmetric with `Diff3Merge(b, o, a)`.
- [x] **B1.2 (`C2`, `H9`) Fix `localizeClean` 3+ version drops and general N-way folding (`nway.go`):**
  - Fix `localizeClean` pre-region loop (`blocks[bi].Buf1Start+blocks[bi].Buf1Len < r.start`) so insertions at `r.start` and empty-base regions (`r.start == r.end`, including 2-way `mintTwoWay` and 3-way pure insertions) are not skipped before computing `cStart`.
  - Support N-way (`N >= 3`) folding when version 3+ makes disjoint clean edits or opens additional conflict regions outside existing regions (simultaneous multi-version merge / parsed-version expansion fallback), both with a common base (`hasBase == true`) and in 2-way fallback (`hasBase == false`).
- [x] **B1.3 (`C3`) Replace `O(N · M)` 2D `lcsPairs` DP table with linear-space / anchored diff (`diff3.go`):**
  - Intern lines to integer IDs for fast comparisons.
  - Use Patience unique-line anchoring + linear-space Hirschberg LCS (`O(N + M)` memory) with a safe cell budget fallback so large files (5,000–10,000+ lines) never OOM Wasm or freeze the UI thread.
- [x] **B1.4 (`C4`) Fix plain-text `=====` false positives and line-anchor `HasConflictMarkersWith` (`nway.go`):**
  - Tighten `backtickSpec.likeRe` and `plainSpec.likeRe` to match actual VaultShare conflict markers (`<<<<< conflict`, `>>>>> conflict`, `===== (base|A\d+)`) so plain-text section dividers (`=========`) do not break merges.
  - Make `HasConflictMarkersWith` check whole lines rather than unanchored `strings.Contains`, preventing inline prose mentions of `` `<<<<< conflict` `` from flagging permanent phantom conflicts.
- [x] **B1.5 (`H9`, `M7`, `L21`) CRLF normalization, duplicate label validation, and byte-safe keys (`nway.go`):**
  - Normalize `\r\n` (CRLF) in `splitLines` / line comparisons so Windows-saved files and cross-platform LF/CRLF edits parse and merge cleanly.
  - Reject duplicate segment labels (e.g., two `A1` segments in one region) in `validRegion`.
  - Replace `json.Marshal` in `normKey` and `skeletonOf` with length-prefixed raw string encoding so non-UTF-8 byte sequences cannot collide via `\ufffd`.
- [x] **B1.6 (`M15`) Expand unit tests in `go/merge/nway_test.go`:**
  - Add regression tests for `Diff3Merge` insertion+delete/edit at same offset (both argument orders), 3+ version 2-way and pure-insertion merges, 3+ version disjoint clean edits and multi-region conflicts, plain-text `=====` dividers, inline prose `` `<<<<< conflict` `` mentions, CRLF inputs, duplicate labels, non-UTF-8 bytes, and large-file (10,000-line) diff memory/speed.
- [x] **B1.7 (`IR-L6`) Preserve line endings through merges and add the merge property test (`nway.go`, `nway_test.go`):**
  - B1.5's CRLF normalization makes merged output LF for the whole file. Detect the line-ending style of the local input and re-emit the merged result with it (CRLF in, CRLF out); test both styles and mixed inputs.
  - Move the independent review's randomized property test (`scratchpad/mergeprop/prop_test.go`: 20,000 cases checking that added lines are never lost in 3-way/N-way mode, every line is kept in 2-way mode, self-merge is idempotent, identity cases are clean) into `go/merge`. It panics on the pre-B1 code, so it guards against regressions of B1.1–B1.2.

---

## Batch 2: Go Sync Engine & Google Drive Client (`go/syncengine/`, `go/gdrive/`)

- [x] **B2.1 (`C5`, `IR-H1`, `IR-L2`) Fix `coordinatorLoop` poll timer reset and 1-minute status heartbeat (`engine.go`):**
  - Keep a persistent poll timer across `heartbeat.C` ticks so intervals > 60 s (such as `DrivePollIdleMs` when offline) are never reset by the 1-minute heartbeat. Structurally fixed in rewrite plan 4a (2026-12-02): the coordinator's poll timer is separate from the heartbeat. Done (2026-12-02, rewrite plan 4b): `cadence_test.go` runs 31 virtual minutes under `testing/synctest` (default cadence, a 90 s interval, recovery after offline, hidden window) and fails when the heartbeat resets the timer.
  - Add a forced `emitGlobalStatus()` for the 1-minute heartbeat so the global status indicator refreshes as specified.
  - **Added (IR-H1), reproduced:** `offline` is cleared only by a successful poll or `SetRefreshToken`, so after one offline blip polling (and periodic Full Scan) stops for good, and any active interval ≥ 60 s never polls. Add `testing/synctest` regression tests first (over 31 virtual minutes, the reproduction gave 0 polls offline, 0 with a 90 s active interval, 51 with defaults): recovery after going offline, a 90 s active interval fires, default cadence unchanged.
- [x] **B2.2 (`C11`) Fix resumable upload protocol bugs (`go/gdrive/upload.go`):** Done 2026-12-03 (rewrite plan P8.3), per Google's resumable-upload guide; `TestResumableUpload`.
  - Query server offset via `queryResumableOffset` before retrying failed chunk PUTs (including after 5xx/429).
  - Handle `200 OK` / `201 Created` returned by `queryResumableOffset` when the upload already completed on the server.
  - On `308 Resume Incomplete` without a `Range` header, keep `offset` at 0 bytes persisted (with a progress guard against infinite loops) instead of skipping to `end`; bound-check `nextOffset <= total`; allow recovery when `nextOffset == 0`.
- [x] **B2.3 (`C12`) Preserve & reconcile duplicate Drive folders in Full Scan (`fullscan.go`, `client.go`):** Done by rewrite plan P2.5 (smallest-ID rule) and P5.5 (consolidation).
  - Use consistent canonical folder ordering: smallest `ID` only, no timestamp (decided 2026-12-01; see `sync-engine-design.md` §7, Convergence).
  - Persist all non-trashed duplicate `FolderRecord`s in `Cache` so `GetFoldersByPath` and `ResolveFolderPath` find files and subfolders inside every duplicate folder.
  - **Added (IR-M2):** use one canonical-folder rule shared by `fullscan.go` and `gdrive.pickCanonicalFolder` (today Full Scan keeps the smallest ID while `EnsureFolderPath` writes into the oldest). The shared rule is smallest ID only; `pickPrimaryDriveFile` (`resolver.go`) takes the same rule for duplicate files. Consolidate duplicates during Full Scan, as `sync-engine-design.md` describes: move children into the canonical folder, then trash the empty duplicates.
- [x] **B2.4 (`H1`) Discover preexisting Drive subfolders before Full Scan & recover on `ErrAlreadyExists` (`resolver.go`):** Re-homed 2026-12-03 to the rewrite plan's backlog (C4 repairs the duplicate meanwhile).
  - When `cache.GetFoldersByPath(dir)` is empty in `findDriveFilesAtPath`, resolve non-trashed folder segments on Drive without creating folders (caching discovered `FolderRecord`s) so opening/creating a note in a subfolder before Full Scan merges with any preexisting Drive file.
  - If `CreateFile` returns `gdrive.ErrAlreadyExists`, re-enqueue the path for reconciliation instead of failing the task.
- [x] **B2.5 (`H2`) Preserve edits across Drive rename+edit and local edit+rename (`events.go`):** Drive rename + edit done in Phase 5; local edit + rename done 2026-12-03 (P8.3, `TestEditThenRenameUploadsTheEdit`); the folder-rename point re-homed to the rewrite plan's backlog.
  - After `mirrorDriveRenameLocally` succeeds, check if `ch.File` also differs from `LastSynced` (`headRevisionId` / `md5Checksum`) and add `newPath` to `affectedPaths`; if `mirrorDriveRenameLocally` fails, add both `prevRec.Path` and `newPath` to `affectedPaths`.
  - On local rename `oldPath -> newPath`, after `handleLocalFileRenameLocked` migrates the record, enqueue `newPath` (or check if local content diverged from `LastSynced`) so pending debounced edits made right before rename are uploaded.
  - **Added (IR-M4):** a local folder rename moves each descendant file separately (`events.go:659`) and leaves the old Drive folder behind. Do one `MoveRenameFile` on the Drive folder plus a subtree path rewrite in `PutFolders` instead.
- [x] **B2.6 (`H3`, `H4`) Fix `ResolveVersionConflict` and `resolver.go` races (`engine.go`, `resolver.go`, `events.go`):**
  - In `ResolveVersionConflict(winner="local")`, verify the target Drive file is non-trashed (if trashed or missing, create a new Drive file via `pushNewLocalFile`), and read local content under `WithOpenFileLock`.
  - In `ResolveVersionConflict(winner="delete")`, propagate `TrashFile` / `vault.Trash` errors before deleting the DB record.
  - Have `pushExistingLocalFile` return `(pushed bool, err error)` so `resolveByTimestamp` and `resolveKeepLocal` do not trash extra Drive duplicates when a `push-retry` was scheduled.
  - In `tryMergeConflict`, capture `freshStat` from `ReadBytes` inside `WithOpenFileLock`, and check `!found || latestMeta.Trashed` before `UpdateFile`.
  - In `pullDriveFile` (`!opts.isNew`), treat unexpected `ReadBytes` failure/disappearance inside `WithOpenFileLock` as `errLocalChangedDuringPull`.
  - Suppress local delete echo when mirroring Drive trash locally (`resolver.go`), and guard `trashDriveFolderIfEmpty` against racing with concurrent uploads.
  - **Added (IR-H3), reproduced:** add regression tests first. (A) **Keep local** on a `missing` conflict uploads into the trashed `LastSynced` file (`UpdateFile` never untrashes, `go/gdrive/upload.go`), so the next resolve trashes the local file the user chose to keep. Give `UpdateFile` an untrash option (`trashed: false` in the metadata) as the alternative to `pushNewLocalFile`. (B) **Keep Drive** or manual `drive` on a candidate shown as trashed takes the `drive` branch (`engine.go:810`) and trashes the local file. It must untrash that Drive file and pull it. **Delete everywhere** stays the only path that deletes.
  - **Added (IR-M3):** force-overwrite pulls (`pullExistingDriveFile`, `resolver.go:350`, used by Keep newest/oldest, Keep Drive and manual `drive`) decide from a local stat taken before `WithOpenFileLock` flushes the editor. Re-hash local content inside the lock; if it changed since classification, abort and re-enqueue, as the merge and non-forced pull paths already do.
  - Done 2026-11-20 (sub-batch 2a). As implemented: manual resolution moved to `manual.go`. **Keep local** uploads into a Drive file live at the path or creates a new one; it never untrashes, so no `UpdateFile` untrash option was needed. **Keep Drive** untrashes with the new `DrivePort.UntrashFile`, then requires the version to be live at the path, because Google doesn't document untrashing a file inside a trashed folder (checked in the Drive API docs). Case 2 now lists the trashed Drive version as a candidate so it can be restored. `trashDriveFolderIfEmpty` is queued as an action after the file's lock is released, and skips folders with busy paths inside. Unused `recordLocalEcho` removed.
- [x] **B2.7 (`H5`) Queue startup offline renames on `actionLane` (`engine.go`, `events.go`):**
  - In `StartupLocalDiff`, enqueue `TaskLocalRename` onto `queue.EnqueueAction` instead of making synchronous Drive HTTP calls before `ensureSyncRootID`. Done (2026-12-02, rewrite plan 4b); `TestStartupOfflineRenameIsQueued`.
  - Dropped after verification (2026-11-20): the `H6` half, "resume an interrupted Full Scan on `Resume()`", is not needed. An interrupted scan never updates `LastCompletedAtMs`, so it reruns on the next poll after `Resume()` (`engine.go:437`); it only looked stuck because of B2.1.
- [x] **B2.8 (`H7`, `H8`, `M1`–`M6`) Fix `TokenManager` races, Drive client edge cases, settings bounds, and echo map pruning (`go/gdrive/`, `go/settings/`, `go/syncengine/`):** Token race done 2026-12-03 (P8.3, `TestRefreshReplacedByLoginMidway`); 401 retry and the 409 check were already in place; the other points re-homed to the rewrite plan's backlog.
  - In `TokenManager.AccessToken`, verify `tm.refreshToken == rt` before persisting rotated refresh tokens or stamping `authFailedAt`, and loop if `refreshToken` changed mid-refresh.
  - In `initResumableSession`, track `invalidatedOnce` for `401` retry; in `CreateFile`, check MD5 on `409` and check `GetFileMeta(generatedID)` on final-attempt error; in `createFolder`, pre-generate folder ID via `generateFileID`; validate `splitFolderPath` (no `.`/`..`, no whitespace stripping) and non-empty `fileID` / `syncRootFolder`; fix `MoveRenameFile` when `oldParentID == ""`; implement full jitter in `backoffDelay` and safe integer/clamped `parseRetryAfter`; map all mergeable text extensions in `ContentMimeType`.
  - Enforce minimum timer bounds in `settings.NormalizeSettings`, prune expired entries in `recentLocalWrites`/`recentDriveWrites`/`inSessionDeletes`, and add unit tests across `go/gdrive/` and `go/syncengine/`.
  - **Added (IR-M7):** also enforce upper bounds on the poll intervals in `NormalizeSettings`. (The `splitFolderPath` sub-bullet above also covers `IR-L10`. Note that B2.12 changes how `inSessionDeletes` expire, so prune that map accordingly.)
- [x] **B2.9 (`IR-H2`) Treat a Drive `404` as missing, not trashed; detect a Google account change (`resolver.go`, `engine.go`, `go/gdrive/`, `go/syncstate/`):**
  - **Reproduced:** add the regression test first. `isDriveFileTrashed` (`resolver.go:246`) returns `true` for `!found || meta.Trashed`, so a Drive `404` (file purged, access lost, different account) trashes an unchanged local file through Case 2 (`resolver.go:131-152`). Only `meta.Trashed` (on the file or a cached ancestor) confirms a deletion; `!found` flags `Conflict{Kind: "missing"}`, as the functional spec requires. Apply the same rule in the parent walk.
  - Record the Drive account identity: add a `gdrive` method calling `about.get` (`fields=user(permissionId)`), store it in a new `syncstate` meta row on login, and call `ResetSyncScope` automatically (with a log entry and Notice) when it changes. This is safe because with no baselines nothing is deleted; it just re-links by content. Today `Logout` (`engine.go:540`) keeps all sync state, so logging in with another account would 404 every `LastSynced` ID.
  - After login, verify the cached sync-root ID with `GetFileMeta` instead of trusting it by name (`ensureSyncRootID`, `engine.go:966`).
  - Update `sync-engine-design.md` (missing handling, account check), `db-design.md` (new meta row) and `drive-api-design.md` (`about.get`).
  - Done 2026-11-20 (sub-batch 2a). As implemented: `driveFileFate` returns live/trashed/missing. The account check runs in `Start` before the startup diff and on every login. The cached sync root is verified once per start or login; a 404 re-resolves it by name, while a trashed root is kept and logged.
- [x] **B2.10 (`IR-H4`, `IR-M10`, `IR-L11`) Keep the change cursor moving past failing paths (`events.go`):**
  - Any task error aborts the change batch and the token is not advanced (`completeBatchTask`, `events.go:1064`), so one persistently failing path re-lists a growing backlog every poll. Move failing paths to an in-memory retry set with backoff, still advance the cursor, and surface repeat failures in the Sync Status view and logs. Full Scan is the backstop after a restart. Replace `TestBatchGatedChangeTokenSkipsCommitOnTaskError`, which locks in the current behavior. This implements the design doc's "move to retry so they cannot starve Drive polling". Done (2026-12-02, rewrite plan 4b): the coordinator's retry set (30 s doubling to 30 min, warnings from the third failure); `TestFailingPathDoesNotHoldBackChangeToken` replaces the old test, `TestFailedPathRetriedAfterBackoff`. Repeat failures in the Sync Status view belong with B4.4.
  - When `changes.list` rejects the stored token (400/404; account switch, expiry), `pollDriveChangesOnce` (`events.go:788`) fails every cycle. Fetch a new start token and run a Full Scan. Done (2026-12-02, rewrite plan 4b); `TestRejectedTokenStartsOver`.
  - Cross-platform name hazards (characters invalid on this OS such as `:` `?` `*` on Windows/Android, case-only collisions on case-insensitive file systems) become conflicts with a clear message instead of failing forever. Re-homed (2026-12-02, rewrite plan 4b) to conflict C13, rewrite plan P5.6.
- [x] **B2.11 (`IR-H5`) Mass-deletion guard (`events.go`, `resolver.go`, `fullscan.go`):**
  - Before dispatching a poll batch, Full Scan or startup diff, count the deletions it would apply (local trash or Drive trash of tracked files). Above the Go constant `massDeleteThreshold = 20`, flag those paths as `Conflict{Kind: "missing"}` instead of trashing, pause the engine (so later batches can't apply the rest piecemeal), and show a persistent Notice naming the count and scope. The bulk **Apply all N deletions** action is B4.4.
  - Implements the functional spec's Full Scan "reasonability checks"; update the spec and `sync-engine-design.md`.
  - Done 2026-11-20 (sub-batch 2a) in `deleteguard.go`. Needed one more rule so a hold sticks: the resolver never deletes a path already flagged `missing`, on either side; only the user's choice does.
  - Review follow-up (2026-11-20, `/code-review` of 2a; all fixed with tests):
    - The guard counts only confirmed deletions; a Drive `removed` (file or folder) is treated as missing, not trashed.
    - **Delete everywhere** trashes only Drive copies live at the path, Drive first, and treats a 404 as gone.
    - Delete marks survive a delete landing mid-check and a failed Drive trash, and are cleared when a file is gone on both sides.
    - The empty-folder trash is deferred and re-queued after busy work finishes.
    - A login is undone if the account check fails.
    - A trashed sync root (`syncRootTrashed`) holds uploads, local deletions and **Keep local**.
    - **Keep Drive** verifies the restore from metadata; Full Scan enqueues held paths; there's no pause or Notice when nothing was held.
    - A shared live-files lookup helper.
  - Second review follow-up (2026-11-20, all 14 findings fixed with tests):
    - Before mirroring a Drive trash or counting one for the guard, the engine re-checks whether the sync root itself is trashed. *(Superseded by the third follow-up: a trashed root is now trusted.)*
    - A login holds all sync until its account is confirmed; **Clear all local sync state** keeps the recorded account; at startup, a detected account switch whose reset fails needs login.
    - A removed sync root is resolved again at once *(superseded by the third follow-up: it now pauses)*; forgetting a removed folder follows parent links, so a same-named twin keeps its subfolders.
    - Decided by the user: a Drive folder moved out of the vault, or renamed to an excluded name, keeps its local files as `missing` conflicts instead of deleting them.
    - Guard: works on a copy of the caller's list, dedupes before the threshold, and reports the number actually held plus any unprotected paths.
    - Smaller fixes: `trashLocal` records an echo only for an existing file; dropping a stale record queues the parent folder check, which also defers while records inside are busy; **Keep Drive** snapshots local first; `enqueueFolderTrashCheck` replaces three copies.
  - Third review follow-up (2026-11-20; all 12 findings addressed with tests). Rules decided by the user:
    - **Trust a deletion visible in a trash; an item that is simply missing is flagged.** The mass-deletion guard counts only missing synced files (gone with no trace in either trash). Over 20 in one batch pauses sync with a Notice; a single missing file is just a `missing` conflict; trashes are mirrored however many.
    - The vault's Drive folder: **trashed** is trusted (local copies are mirrored as deletions; new notes aren't uploaded until it's restored, checked with Drive each time). This is harsh but recoverable within Drive's 30 days, and it's documented in the README. **Missing** pauses sync with a Notice; **Resume sync** re-creates it and starts fresh (nothing is deleted).
    - Fixed as well: the guard fails closed when marks fail; a login's account check is recorded before its token is saved, and sync stays blocked across restarts until a check succeeds (retried on the heartbeat; the undo-logout can't be cancelled); `Store.ClearAll` keeps the account in the same write; a stale cached trashed folder is never trusted (only the file's own trashed flag, which Drive sets for inherited trash); the guard and the resolver share one trash check; deferred folder checks re-run after any path lock is released; Full Scan queues held-back candidates on early exit and re-checks the root on every scan; held conflicts drop the gone side's candidate.
    - Findings 3, 4 and 9 (stale trashed-root flag, conflict flood, missing root reported as trashed) went away with the new rules. Finding 7 (deletions trickling in per batch) is moot: missing files are never deleted, and trashes are trusted.
- [x] **B2.12 (`IR-M1`, engine side) Confirm deletions made while paused, offline or closed (`events.go`, `engine_test.go`):**
  - Keep in-session deletes until they are processed rather than for a fixed 5-minute TTL (`events.go:342`).
  - Fix `fakeVault.ExistsInTrash` (`engine_test.go:140`) to Obsidian's flat-trash behavior (`.trash/<basename>`, verified in Obsidian 1.15), so engine tests catch nested-path assumptions. The real `ExistsInTrash` is fixed in B3.4.
- [x] **B2.13 (`IR-L1`, `IR-L3`, `IR-L7`) Worker wakeup race, startup scan, Full Scan performance (`engine.go`, `queue.go`, `fullscan.go`, `go/syncstate/cache.go`):**
  - ~~`workerLoop` (`engine.go:342`) calls `PopNext` and `WakeChan` under separate locks (lost-wakeup race); return the wake channel from `PopNext`.~~ Obsolete (2026-12-02, rewrite plan 4a): the coordinator hands jobs to waiting workers; there is no wake channel.
  - Run a Full Scan once per startup, as the spec says, rather than only when the interval has elapsed (`engine.go:209-213`). Done (2026-12-02, rewrite plan 4b): the startup system job asks for a drain, then a Full Scan.
  - Full Scan reads every clean text file to audit markers (`fullscan.go:297`); skip files unchanged since the last sync. `Cache.PutFolders` rebuilds the whole path index on every call (quadratic over a scan); update it incrementally. Re-homed (2026-12-02, rewrite plan 4b) to the rewrite plan's Backlog (performance, not scheduling).
- [x] **B2.14 Fourth review of sub-batch 2a (2026-11-20): closed or re-homed (2026-12-02, rewrite plan 4a/4b)**
  - Important:
    - [x] A failed token save in `SetRefreshToken` clears an account-check hold that existed before the call (`loginPending` and the persisted `CheckPending`), so sync resumes on an unconfirmed token (`engine.go`). Done (2026-12-02, rewrite plan 4b); `TestLoginSaveFailureKeepsEarlierHold`.
    - [x] The heartbeat's `retryAccountCheck` can run during a login: it can lift the hold before the new token's account is checked, or reset concurrently and end the login in `NeedsLogin`. Account checks need serializing (`engine.go`). Done (2026-12-02, rewrite plan 4b): login, start and the heartbeat retry share an account-check lease.
    - [x] The mass-deletion guard counts files that are live at their path, for example under a surviving same-named twin folder or missed by a lagging Full Scan listing; `wouldBeMissing` should treat a Drive copy live at the path as not missing (`deleteguard.go`). Re-homed (2026-12-02, rewrite plan 4b) to rewrite plan Phase 5 (guard logic, not scheduling). Done in rewrite plan P5.9a.
  - Nits:
    - [x] **Resume** can announce "created a new folder" when `EnsureSyncRoot` failed; check that the root exists before unpausing (`recreateSyncRootIfMissing`). Done (2026-12-02, rewrite plan 4b); `TestResumeReportsFailedRecreate`.
    - [x] Choosing another sync folder (or **Clear all**) leaves `syncRootMissing` / `syncRootTrashed` stale and sync paused; clear them on a sync-scope reset and make the Notice say to run **Resume sync** afterwards. Flags cleared on every sync-scope reset (2026-12-02, rewrite plan 4b); the Notice wording is left to B4.4 with the other status text.
    - [x] A pending account check blocks sync while the status UI looks healthy. Show a Notice now; the status field belongs with B4.4. Notice added (2026-12-02, rewrite plan 4b).
    - [x] `withPathLocks` no longer releases in a `defer`, so a recovered panic leaves the path locked forever. Fixed in rewrite plan 4a (2026-12-02): the path lease is released in a `defer`.
    - [x] The guard can hold a file that recovered between its count and its hold; re-check "still missing" under the lock (`holdMissingLocked`). Re-homed (2026-12-02, rewrite plan 4b) to rewrite plan Phase 5. Done in rewrite plan P5.9a.
    - [x] Every stale-record cleanup queues its own empty-folder check; duplicates in the FIFO action lane stall High and Bulk work. Deduplicate per folder. Done (2026-12-02, rewrite plan 4b); `TestQueueDedupesEmptyFolderChecks`.
    - [x] While the sync folder is trashed, each new note logs a "Sync task failed" error and fails its change batch; treat it as an expected hold (log once, no batch failure). The batch no longer fails (2026-12-02, rewrite plan 4b) (B2.10); logging once is re-homed to rewrite plan Phase 5. Done in rewrite plan P5.9a.
    - [ ] The README's deletion section describes the `fileManager.trashFile` behavior that B3.4 will introduce; the vault port still uses `vault.trash(file, false)`. Make it true with B3.4.

---

## Batch 3: Go Wasm Bridge, IndexedDB & Vault Port (`go/cmd/plugin/`, `src/wasm/`)

- [ ] **B3.1 (`C8`) Fix `awaitPromise` primitive rejection panic (`jsutil.go`):**
  - Check `args[0].Type() == js.TypeObject || args[0].Type() == js.TypeFunction` before calling `.Get("message")`, stringify primitive/object fallbacks via `js.Global().Get("String").Invoke(args[0])`, and guard `promise` thenability.
- [ ] **B3.2 (`C9`, `H14`, `M8`) Fix IndexedDB cancellation, `tx.Await`, `onclose` recovery, `tx.Abort`, and multi-vault DB naming (`idb_store.go`, `jsutil.go`, `secret_store.go`):**
  - Check `ctx.Err()` after `req.Await(ctx)` in `openDBOnce`; in `LoadAll`, await `tx.Await(ctx)` after queuing the three `GetAll()` calls and read `.Result()`.
  - Add `tx.Abort()` on mid-transaction errors in `MigrateFilePath`, `PutFolders`, `ResetSyncScope`, and `ClearAll`.
  - Handle unexpected IDB connection closure (`onclose` / `InvalidStateError`) by clearing `s.db` so `openDB` reconnects (critical on iOS mobile backgrounding); guard `window.indexedDB` before `idb.Global()`.
  - **Replaced by IR-H6 (2026-11-20).** The original sub-bullet ("append a hash of the raw vault name to `slugifyVaultName` when lossy") would still collide for same-named vaults in different folders and re-key on vault rename. Instead: generate a random per-vault ID once and persist it with `app.saveLocalStorage` (public, vault-scoped, since 1.8.7). Use it for the DB name (`vaultshare-<id>`) and the refresh-token secret key, replacing `slugifyVaultName` in `jsutil.go`, `idb_store.go` and `secret_store.go`. Migrate once: if a slug-named DB exists and its `syncRoot.RootFolderName` matches this vault, copy its rows into the new DB and delete the old one; move the secret to the new key. Re-keying on vault rename (`SetVaultName`) is then unnecessary. Update `db-design.md`.
  - Return an error in `jsSecretPort.SaveRefreshToken` if `secretStorage` is unavailable, and guard `setSecret` calls against JS throws.
- [ ] **B3.3 (`C10`) Fix `syncService.handleStart` premature publication, error rollback, and `shutdown()` race (`service.go`, `engine.go`):**
  - Single-flight `handleStart` and keep `s.engine` unpublished until `eng.Start(...)` succeeds; close `store` and clear state if `Start` fails or `shutdown` occurred during startup; check `ctx.Err()` in `Engine.Start` before launching epoch loops.
- [ ] **B3.4 (`H10`, `H11`, `H12`, `H15`, `M1`) Fix `jsVaultPort` trash API, flat `.trash` lookup, `WithOpenFileLock` callback lifetime, post-write stat, and HTTP transport (`vault_port.go`, `roundtripper.go`, `service.go`):**
  - Use `h.fileManager.Call("trashFile", af)` in `jsVaultPort.Trash` (aligned with Obsidian plugin guidelines). Decided 2026-11-20: engine-made deletes then follow the user's **Deleted files** preference. Confirming deletions the user made while offline still needs Obsidian's `.trash`, so B5.4 keeps recommending it. Update `sync-engine-design.md` and the functional spec where they assume `.trash`.
  - In `ExistsInTrash`, check both Obsidian's flat `.trash/<basename>` (with integer collision suffix `<stem> <N><ext>` and `type == "file"`) and nested `.trash/<relPath>`.
  - **Added (IR-M1):** the flat-trash match must also require the size to match, since basenames collide across folders. Flat trash was verified in Obsidian 1.15 (trashing `…/sub/probe-note.md` produced `.trash/probe-note.md`).
  - In `WithOpenFileLock`, do not release `cb` on `ctx.Done()` before JS invokes/settles it, and wait for `fn` if already running.
  - Refresh file stat after `vault.modify`/`modifyBinary` via `adapter.stat(relPath)` if needed, exclude hidden dotfiles not indexed by Obsidian's `Vault` API, and wrap missing-file errors with `os.ErrNotExist`.
  - Configure a request timeout and `CheckRedirect: http.ErrUseLastResponse` on Drive `http.Client`, set `contentType` and empty-PUT `Content-Length: 0` in `roundtripper.go`, and check `ctx.Err()` before firing `requestUrl`.
- [ ] **B3.5 (`H13`, `M15`) Harden `GoWasmBridge` lifecycle and expand `src/wasm/bridge.test.ts` (`bridge.ts`, `validators.ts`, `bridge.test.ts`):**
  - Wrap `emitEvent` in `try/catch` so JS listener errors never panic Go Wasm.
  - Handle `unload()` during in-flight `init()`, reset `readyPromise` and notify on unexpected `go.run()` exit, normalize `candidates: null` in `validators.ts`, use generated request types in `bridge.ts`, and add unit tests for `GoWasmBridge` lifecycle and RPC methods.
  - **Added (IR-L5):** give `GoWasmBridge.on()` typed overloads per event kind (the bridge already validates payloads), so callers drop their unvalidated casts (`main.ts:92`, `log-view.ts:152,162`, `settings.ts:156`).
- [ ] **B3.6 (`IR-M6`) Shrink `main.js` (`esbuild.config.mjs`, `src/wasm/bridge.ts`, `package.json`):**
  - `build/plugin.wasm` is 13.7 MB and `main.js` 18.3 MB (base64); the Wasm gzips to 3.5 MB. Embed it gzipped and inflate at load with `DecompressionStream('gzip')`, failing with a clear message if the API is missing (needs a recent WebView, e.g. iOS 16.4+). Record `main.js` size and cold-start time before and after.
  - Separate spike: `net/http` pulls `crypto/tls`, `crypto/x509` and HTTP/2 into the Wasm although every request goes through `requestUrl`. Measure how much having `gdrive` speak `HTTPRequest`/`DoFunc` directly would save, then decide whether to do it.
- [ ] **B3.7 (`IR-L4`) Real IndexedDB schema migrations (`idb_store.go`):**
  - The `openDBOnce` upgrade callback drops every store on a schema bump. That isn't lossless (unsynced deletions resurrect; diverged files lose their merge base and get 2-way markers). Replace it with per-version upgrade steps before 1.0. Shares row-copy code with the B3.2 migration. Update `db-design.md`.

---

## Batch 4: TypeScript UI, Settings, Lifecycle & OAuth (`src/`, `styles.css`, `../vault-share/`)

- [ ] **B4.1 (`C6`, `H18`, `H23`, `M12`) Fix Settings reactivity, `MAX_MIDDLE_RULES = 2`, and settings races (`src/settings.ts`, `src/main.ts`):**
  - Override `setControlValue(key, value)` in `VaultShareSettingTab` (or hook `saveSettings`) with input validation so all 9 declarative `control:` settings propagate live to the running Go engine via `wasmBridge.updateSettings()`.
  - Set `MAX_MIDDLE_RULES = 2` (matching Go's `MaxMiddleResolutions = 2`).
  - Clone `DEFAULT_SETTINGS` deeply in `loadSettings()` (guarding `Array.isArray(syncResolution)`), serialize `saveRules()` in `renderResolutionEditor`, reset `button.removeDestructive()` and disarm on edit in `Sync root folder`, and return a listener cleanup closure from Account `render()`.
  - Verification note (2026-11-20): the deep clone is a nit, since `syncResolution` is always replaced, never mutated in place. The `setControlValue` override is the important part: confirmed that `PluginSettingTab.setControlValue` only mutates and persists `this.plugin.settings` (`obsidian.d.ts`), so today the 9 `control:` settings reach the engine only on restart.
- [ ] **B4.2 (`C7`, `H19`) Fix `ConflictMarkerNavigator` live-edit safety, `view.save()` before `clearMarkerConflict`, empty-segment newline, and navigation (`src/ui/conflict-marker-navigator.ts`, `src/main.ts`):**
  - Re-parse or map conflict block ranges on document changes (`tr.docChanged`) and resolve against fresh editor lines so editing while the banner is open never overwrites wrong lines.
  - Flush `await view.save()` before invoking `wasmBridge.clearMarkerConflict(filePath)`.
  - Remove the trailing line break when applying an empty segment (`lines.length === 0`) so resolving an empty `base` or deletion leaves no blank line.
  - Fix line-0 `navigateForward`, inside-block `navigateBackward`, mobile `touchend` scroll/double-fire (use standard `click`), and add an inline plain-marker segment chooser in `ReconcileView` for non-`.md` text files.
- [ ] **B4.3 (`H17`, `M2`, `M10`, `H21`, `H23`) Fix view restoration across restart, startup/unload races, editor save before flush, and mobile wake (`src/main.ts`, `src/ui/log-view.ts`, `src/ui/sync-status-view.ts`, `src/ui/reconcile-view.ts`):**
  - Trigger `globalStatus` listeners after setting `this.engineStarted = true` in `startEngineAndWatchers()` so a restored `LogView` connects immediately on startup.
  - Guard `SyncStatusView` and `ReconcileView` on `this.plugin.isEngineStarted()` before calling `bridge` RPCs, and re-check DOM refs after `await` in `catch` blocks.
  - Register vault watchers and check unload state cleanly across `startEngineAndWatchers()`; save dirty open `TextFileView` buffers before `flushHighPriority()` in `flushAndNotify()` and `visibilitychange` (`hidden`); trigger poll/scan on `visibilitychange` (`visible`).
- [ ] **B4.4 (`H20`, `H22`, `H24`, `M11`, `M12`) Harden `ReconcileView`, `OpenFileLocker`, `LogView`, `GlobalStatusIndicator`, and `styles.css`:**
  - Add two-step confirmation on **Delete everywhere**, clarify trashed Drive candidate actions, add `Skip` button, switch opened `.md` conflict tabs to source mode, and serialize `loadConflicts()` / `loadPreview()`.
  - In `OpenFileLocker`, suppress `view.save()` modify echoes, add `EditorState.readOnly.of(true)` + keyboard event blocking on the locked container, wrap `finally` per-handle cleanup in `try/catch`, and unlock all active handles on `onunload()`.
  - In `LogView`, use `this.plugin.settings.logHorizon` and `logMinSeverity`, append single live log rows incrementally (preserving active text selection), and ref-count active `LogView` leaves before calling `setLogStream(false)`.
  - Fix mobile ribbon priority when `needsLogin && conflictsTotal > 0`, use `plugin.registerDomEvent`, and add missing CSS rules in `styles.css`.
  - **Added (IR-H3, IR-H5, UI side):** in `ReconcileView`, label Drive-trashed candidates **Restore Drive version** (wired to B2.6's untrash-and-pull) and send `driveFileId` for **Keep local**. Add a bulk **Apply all N deletions** action, with confirmation, for deletions held by the B2.11 guard.
- [ ] **B4.5 (`H16`, `M9`) Upgrade OAuth flow and Cloudflare Worker relay (`src/auth/oauth.ts`, `~/src/obsidian/vault-share`):**
  - Update the Cloudflare Worker in `~/src/obsidian/vault-share` to support V2 ephemeral ECDH P-256 + AES-GCM encrypted refresh-token handoff when `state` includes `pub` while preserving the existing plaintext redirect for V1 clients (retaining the existing Google OAuth Client ID and `client_secret`).
  - Persist pending OAuth state/private key in `sessionStorage`/`localStorage` with a TTL so mobile WebView eviction during browser consent does not break login, and surface `params.error` / `error_description` clearly.
  - Also covers `IR-M5` (refresh token in the `obsidian://` callback URL; in-memory `pendingState`). The encrypted handoff above is preferred over the independent review's one-time-ticket idea, which would need relay storage plus a PKCE-style verifier.
- [ ] **B4.6 (`IR-L8`, `IR-L9`) Remove the dead TS secret-key helper; auto-dismiss success Notices (`src/auth/oauth.ts`, `src/ui/`, `src/main.ts`, `src/settings.ts`, `AGENTS.md`):**
  - Delete `refreshTokenSecretKey` (`src/auth/oauth.ts:62`, used only by tests) and its tests. It duplicates Go key logic and goes stale after B3.2.
  - Decided 2026-11-20: success Notices auto-dismiss; warnings and errors stay persistent. Add one Notice helper module with a single source for the success duration (`0` for warnings and errors), and convert the success call sites in `reconcile-view.ts`, `log-view.ts`, `settings.ts`, `main.ts` and `conflict-marker-navigator.ts` ("Resolved X", "Copied N log lines", "Connected to Google Drive", and so on). Go-emitted Notices (pause, needs login) stay persistent. Update the AGENTS.md **Notices** rule in the same change.

---

## Batch 5: Codegen, CI/Release Workflows, Config & Documentation (`go/cmd/gents/`, `.github/workflows/`, `dev-docs/`, `AGENTS.md`, `README.md`)

- [x] **B5.1 (`C13`, `H25`) Fix GitHub Actions workflows and `versions.json` (`.github/workflows/lint.yml`, `.github/workflows/release.yml`, `versions.json`):** Done 2026-12-08: `versions.json` was already updated through `2.1.0`; both workflows now pin Go via `actions/setup-go@v6` (`go-version-file: go.mod`) and run `npm run test:go`, `npm test`, and `npm run lint`; `release.yml` fails early if the git tag does not match `manifest.json`'s `version`.
  - Add `actions/setup-go` (with Go 1.27 matching `go.mod`) and run `npm run test:go` + `npm test` in CI.
  - Update `versions.json` to include `"2.0.0": "1.13.0"`.
  - **Added (IR-M9):** pin Go with `actions/setup-go` `go-version-file: go.mod`, and make the release workflow fail when the tag doesn't equal `manifest.json`'s `version`.
- [ ] **B5.2 (`H25`) Harden `go/cmd/gents/main.go` and emit shared constants:**
  - Skip unexported fields, handle `reflect.Map` in `omitempty`, escape control characters in `tsLiteral`, emit shared settings constants (`MAX_MIDDLE_RESOLUTIONS`, bounds), and add `go/cmd/gents/main_test.go`.
  - **Added (IR-M7):** include the poll-interval bounds from B2.8 in the emitted constants. Switch the TS normalizer in `src/settings.ts` (`normalizeSyncResolutionRules`, which reimplements Go's `NormalizeSyncResolution`) to the generated constants, replacing B4.1's hand-set `2`, and add a vitest parity test against Go's behavior.
- [ ] **B5.3 (`M14`, `L1`–`L6`) Repo config hygiene (`.gitignore`, `package.json`, `eslint.config.mts`, `version-bump.mjs`, `.npmrc`):**
  - Fix `.gitignore` LF line endings and `.vscode` trailing space; fix `"license": "0BSD"` and remove unused `devDependencies` in `package.json`; clean up obsolete sample-plugin rules in `eslint.config.mts`; ensure trailing newlines in `version-bump.mjs` and `.npmrc`.
- [ ] **B5.4 (`H25`, Spec Section 5) Update `AGENTS.md`, `README.md`, and `dev-docs/*.md`:**
  - `AGENTS.md`: done 2026-11-20. Rewritten to hold only stable rules and to defer architecture, interfaces and layout to `dev-docs/` and godoc/TSDoc. Don't add V2 architecture back into it.
  - Replace legacy sample-plugin references in `README.md` with VaultShare V2 architecture, commands, `npm test`, `.trash` recommendation, and `drive.file` scope documentation.
  - Synchronize `dev-docs/{functional spec.md,sync-engine-design.md,drive-api-design.md,db-design.md,bridge-ui-design.md}` with the final V2 interfaces and behavior.
  - **Added (IR-M8):** the README must carry the disclosures community-store policy requires: use of the Google Drive API, the Cloudflare relay (which sees the refresh token on every refresh), the need for a Google account, the `drive.file` visibility limit (only files the plugin created are visible), and the `.trash` recommendation (needed to confirm deletions made while offline, see B3.4). Keep developer material (architecture, `npm test`) out of the user-facing sections.
