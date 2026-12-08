# VaultShare V2 — Multi-Client Sync Rewrite Plan

Turns the multi-client design into code. The design is everything tagged **(multi-client)** in `sync-engine-design.md` (§0, §7, §8 and
tagged items), `drive-api-design.md`, `db-design.md`, `bridge-ui-design.md`, and the **Multiple devices** and **Opening a file that is
known to be out of date** sections of `functional spec.md`. Baseline code: commit `5aec36b`.

**Status (2026-12-02): Phases 0–4a done. Phase 4b built; awaiting review and commit.**

## Why a Rewrite and Not a Patch

- `go/syncengine` coordinates through many independently locked pieces of state (`engine.go`, `events.go` and `queue.go` hold most of
  the package's `sync.Mutex` use). Four review rounds of sub-batch 2a kept finding races between them.
- The new design adds more shared state of the same kind: `pendingRemote`, `openPaths`, the drain gate, a third priority lane, poll
  triggers and the peer-active cadence. Adding each behind another mutex would repeat the problem.
- So Phase 4 moves ownership of all scheduling state into one coordinator goroutine that hands jobs to channel-fed workers and receives
  results as messages. A mutex remains only around the truly shared `syncstate.Cache`. Decided 2026-12-01 (D1).

## Relationship to `review-remediation-plan.md`

That plan stays the record for Batches 1, 3, 4 and 5. For Batch 2, before starting each phase here, re-read the open items that touch
the same files and either fold them in (as acceptance tests of the rewritten code) or mark them obsolete there:

| Remediation item | Handled here in |
| :--- | :--- |
| B2.2, B2.8 (resumable upload, token manager, Drive client edge cases) | Phase 2, same files as the stamp changes |
| B2.3 (duplicate folders, canonical rule) | Phase 2 (rule) and Phase 5 (consolidation) |
| B2.1, B2.7, B2.10, B2.13 (coordinator timer, action lane, change cursor, worker wakeup) | Phase 4, replaced by the coordinator |
| B2.14 (account-check serialization and the other open fourth-review findings) | Phase 4, as coordinator-owned holds |
| B2.4, B2.5 (subfolder discovery, rename + edit) | Phase 5 |

## Workflow & Verification Rules

- One phase at a time, in order. Each phase lists its **exit tests**; the phase is done when they pass, not when a review runs clean.
- Test first: for every behavior item, add the failing test, then the code.
- After each phase run:
  ```sh
  GOCACHE=/tmp/go-build go test -race -count=1 ./go/... && npm test && GOCACHE=/tmp/go-build npm run build && npm run lint
  ```
- Then ask the user which effort level to use (`low`, `medium`, `high`, ...) and run `/code-review <level>` on the phase's uncommitted changes. Report the findings and agree on which to fix before changing anything.
  A finding outside the phase's scope goes to the **Backlog** section at the end of this file, not into the phase.
- Mark items `[x]` as they are verified. Update the design doc and godoc/TSDoc in the same phase as the code, and remove the
  **(multi-client)** tag from each design item once it is implemented.
- Stop at the end of each phase for manual testing and the user's commit.

## Phase 0: Verify the Drive Assumptions (Live)

The design rests on six behaviors Google documents ambiguously or not at all (`sync-engine-design.md` §0, V1–V6). Check them before
writing code that depends on them.

- [x] **P0.1** A Go program under `go/cmd/drivecheck/` (build tag `livedrive`, never part of the plugin build) that runs V1–V6 against a
  scratch folder using the real `go/gdrive` client and a refresh token taken from the environment. Runs against the test account the
  user is setting up (D3); writing the program does not wait for it, running it does.
- [x] **P0.2** Run it; record each result with the date next to the assumption in `sync-engine-design.md` §0.
- [x] **P0.3** Apply the consequences:
  - V1 (old revision not downloadable without Keep Forever) → add the `keepRevisionForever` and kept-revision cleanup items to
    Phase 2, text files only.
  - V2 or V3 false (stamp not atomic with content; metadata edits create a revision) → stop and revise §7 before Phase 2.
  - V4–V6 → adjust the fake Drive in Phase 1 to behave as observed.
  - **Result (2026-12-02)**: all six held. V1 held, so no `keepRevisionForever` work is added. V4 and V6 feed P1.1: a write reaches the
    feed after 1–3 s, and a file inherits a folder's trash in its own entry several seconds after the folder's.

**Exit**: all six results recorded; design docs amended where a result contradicts them.

## Phase 1: Two-Engine Test Harness

Reviews did not converge partly because the tests exercise one engine against a cooperative fake. Build the harness that can fail.

- [x] **P1.1** Extract `fakeDrive` and `fakeVault` from `go/syncengine/engine_test.go` into shared test files. Extend the fake Drive to
  match real Drive: duplicate names allowed, no conditional write, `appProperties`, `explicitlyTrashed` (inherited trash), a new
  `headRevisionId` per content update, revision pruning on demand, and a feed whose delivery delay each test controls. Inherited
  trash is delivered as a separate entry per file (`explicitlyTrashed=false`), later than the folder's, as observed in V6.
  - Done in `go/syncengine/fakes_test.go`. The feed is opt-in (`recordFeed`) because single-engine tests inject entries by hand.
    `explicitlyTrashed` is tracked inside the fake, and `appProperties` is not modelled yet: `gdrive.DriveFile` has neither field
    until P2.2, so the fake gains both with P2.2/P2.3.
- [x] **P1.2** A harness that runs N engines, each with its own vault and store, against one fake Drive, with helpers to take a device
  offline, to interleave two writes inside the check-then-write window, and to wait until all engines are idle.
  - Done in `go/syncengine/harness_test.go`. Engines run without background loops and the harness steps them, so tests are
    deterministic. The one-shot `BeforeNextUpdate` / `BeforeNextCreate` hooks open the check-then-write window. Phase 4 replaces
    the engine internals the harness calls (`pollDriveChangesOnce`, the queue drain); keep the harness API stable then.
- [x] **P1.3** One convergence assertion used by every multi-engine test: all vaults hold identical content, no content version was
  lost, and a further idle period produces no uploads.
  - Done: `harness.AssertConverged(keep...)` also requires Drive to match every vault, at most one live item per path, no flagged
    conflicts, and no Drive change from a further Full Scan and round on every device. A case that must end in manual conflicts
    uses `AssertConvergedWithConflicts`, which checks the same things with the expected conflicts flagged on every device.
  - Review fixes (2026-12-02): engines and vault writes share one harness clock that advances between rounds; feed tokens never
    move backwards; regression tests guard both.
- [x] **P1.4** A parameterized table with one case per conflict C1–C16 (`sync-engine-design.md` §8), each named by its ID. Cases for
  behavior not yet built are skipped with the phase that will enable them.
  - Done in `go/syncengine/conflicts_test.go`. Running now: C1, C2, C4, C16. Skipped, each naming the enabling plan item: the rest.
  - **Findings on the baseline code** (for Phase 5):
    - **C5**: duplicate folders are never consolidated, and files inside the second folder never reach any vault. The §8 "Today"
      column ("Full Scan consolidates") does not hold. The case is written and skipped until P5.5.
    - **C4**: in a create race, the newer file replaces the other without a merge, although merge is first in the default
      resolution order. The case asserts only one file and agreement, not which content survives.

**Exit**: existing engine tests pass on the extracted fakes; the harness runs a two-engine edit-and-pull case green.

## Phase 2: Data Model and Drive Client (`go/syncstate`, `go/gdrive`, `go/settings`)

- [x] **P2.1** `syncstate.Stamp{Client, Base}`; `SyncedBaseline.Write`; `DriveVersionState.Write`, `.Trash`, `.ExplicitlyTrashed`;
  `SyncedBaseline.AuthoredBy(clientID)`. `DB_VERSION` stays 1. `clientId` kept by `ResetSyncScope`.
- [x] **P2.2** `gdrive`: add `explicitlyTrashed,appProperties` to `fileFields`; parse stamps into `DriveFile.Write` / `.Trash`.
- [x] **P2.3** `CreateFile`, `UpdateFile`, `TrashFile` take a `Stamp` and send it in the same request (multipart metadata part;
  resumable initiating request); `UntrashFile` and content uploads clear the trash stamp; over-long values rejected before sending.
- [x] **P2.4** `DownloadRevision`: `403 downloadRestrictedForRevision` → not-found (a guard only; V1 showed Drive doesn't enforce it).
- [x] **P2.5** `pickCanonicalFolder`: smallest ID only.
- [x] **P2.6** `PluginSettings.OpenLockTimeoutMs` (default 5000, `0` = off, max 60000) with normalization; regenerate TS via `gents`.
- [x] **P2.7** Update `DrivePort` and every caller to pass stamps (engine passes its `clientId` and current baseline revision). No
  stamp is interpreted yet.
  - Done. The engine creates `clientId` (a version 4 UUID) at `Start` when none is stored, and again after `ClearAllState`; nothing
    created it before. Stamp bases: create `""`, upload the path's baseline revision, merged upload the Drive head merged in, trash
    the last revision seen for that file (`""` for folders). The fake Drive now stores stamps and `explicitlyTrashed` on its files.
  - `OpenLockTimeoutMs`: `0` means off, so unlike the other durations it is not replaced by the default when zero; a key missing
    from saved settings is filled from `DEFAULT_SETTINGS` in TypeScript before Go sees it.

**Exit**: the `go/gdrive` and `go/syncstate` test lists in `drive-api-design.md` §7 and `db-design.md` §6, including the multi-client
lines; all existing tests green.

## Phase 3: Order-Independent Merge (`go/merge`)

- [x] **P3.1** Order N-way inputs by content MD5 instead of caller order, for marker order and for the dominant line ending.
- [x] **P3.2** Property test: every permutation of the same versions yields identical bytes (extend `prop_test.go`).
- [x] **P3.3** Engine callers stop relying on "local first".
  - Done. The sort key is the MD5 of the LF-normalized text, and the merge result is always LF (decided 2026-12-02 after the
    Phase 3 review: text files are LF everywhere; P5.9 extends this to uploads and pulls). The engine's only caller needed no code
    change, only a comment. `ReconcileText` / `ReconcileTextWith` keep local-first line endings; nothing in the engine calls them.

**Exit**: permutation property holds; existing merge tests updated where marker order changed.

## Phase 4: Engine Core as Coordinator and Workers (`go/syncengine`)

Split into two review-and-commit steps (decided 2026-12-02): **4a** is behavior-preserving (P4.1–P4.3), **4b** adds the new
scheduling (P4.4–P4.8). The design is `sync-engine-design.md` §3, Coordinator and Workers: typed messages, one coordinator goroutine,
file workers plus one system worker for poll and Full Scan. The log ring and metrics keep their own mutexes, and the coordinator may
write logs; **ask the user before giving the coordinator any other I/O**, naming the benefit.

- [x] **P4.1** One coordinator goroutine owns: the lanes and `queued` / `inFlight` maps, debounce timers, pending deletes and creates,
  echo maps, the `folders` view used for feed scoping, poll and Full Scan scheduling, and every hold (paused, `NeedsLogin`, login
  pending, account check, sync root missing, mass-missing guard). Inputs arrive as messages: vault events, RPCs, timer ticks, worker
  results.
- [x] **P4.2** Workers receive a job on a channel only when the coordinator has decided it is safe to run, and report the outcome as a
  message. Workers hold no engine locks. `syncstate.Cache` keeps its own synchronization.
- [x] **P4.3** Split `engine.go` and `events.go` (about 1,300 lines each) along the coordinator's message types. Port the existing
  tests; the deletion-safety, trust-trash, drive-scope and login-account suites must pass unchanged in intent.
  - **4a done (2026-12-02)**. Files: `coordinator.go` (loop, holds, status, system jobs), `coord_queue.go` (queue, leases, jobs,
    batch), `coord_local.go` (echoes, delete marks, debounces, rename correlation), `engine.go` (lifecycle, workers, wrappers),
    `api.go` (RPCs), `holds.go`, `syncroot.go`, `localevents.go`, `drivefeed.go`. Every worker request waits for a reply (the
    diagram's one-way sends became replies: same order, and a caller sees its own change at once). New `Engine.Close` ends the
    coordinator; the plugin calls it at shutdown. Polls and Full Scans run on a system worker instead of the coordinator. A
    blocking job request gets nil when loops stop, and a stopping worker hands back an unrun task. Tests: existing suites ported
    to test helpers (one test called `resolvePath` on a dispatched task and would now wait on its own lease; it calls
    `executeTask`), plus `loops_test.go` for live workers, the system-worker poll, pause/resume dispatch, and Stop/Start/Close.
  - Remediation: B2.13's wakeup race is obsolete; B2.14's `withPathLocks` defer nit is fixed; B2.1's timer reset is
    structurally fixed, its regression tests move to P4.5. B2.7, B2.10 and the rest of B2.13/B2.14 stay for 4b.
- [x] **4b also fixes these 4a review findings** (2026-12-02; old behavior that 4a moved unchanged):
  - Resume reports "re-created the Drive sync folder" when re-creating failed: `resetSyncScopeAndRelink` only logs the
    `ensureSyncRootID` error, so the missing flag is cleared and sync unpauses with no folder; settings changes and account resets hide
    the same failure (`syncroot.go`; also open as a B2.14 nit).
  - A user who starts logged out never gets the persistent login Notice: Start sets `needsLogin` silently, and `setNeedsLogin` then
    notifies only on a change (`coordinator.go`).
  - A Full Scan can be dispatched during a pending login check (`dispatchSystem` and `setLoops` test only paused and `needsLogin`, not
    `blocked()`); harmless today because `runFullScan` exits on any hold. Fix with the drain gate (P4.7).
  - Done (2026-12-02): the Resume check (`TestResumeReportsFailedRecreate`) and the Full Scan hold. The login Notice is **not changed**:
    the spec and bridge design surface a logged-out state through the status bar's **Log in** prompt, and the Notice is for a token
    that stops working; a vault started without a token (never logged in, or logged out on purpose) gets no Notice by design.
- [x] **P4.4** `PriorityInteractive` lane above `PriorityHigh`, active file first; `SetOpenPaths` and the `openPaths` set.
- [x] **P4.5** Poll triggers with coalescing and minimum spacing; active, idle and hidden cadence; peer-active detection from stamps
  seen in the feed.
- [x] **P4.6** Page-by-page feed ingest; `pendingRemote` filled by the poller and by Full Scan, cleared on task completion; token
  committed only for a completed drain.
- [x] **P4.7** Drain gate at start, login, resume and reconnect, with the exception for interactive tasks on a known Drive ID.
- [x] **P4.8** `start` returns before the first `changes.list` call.
  - **4b done (2026-12-02)**, in five steps, each with tests:
    - P4.6: `gdrive.ListChanges` returns one page per call (`ChangePage.NextPageToken`); the poll applies each page and grows one batch;
      missing paths wait for the drain's end so the mass-deletion guard counts the whole drain; `pendingRemote` from feed and Full Scan
      (`drivefeed_test.go`).
    - P4.4: `PriorityInteractive` (a third value, so existing values don't change), active file first, `Engine.SetOpenPaths`; an open file
      with a pending Drive change is promoted (`interactive_test.go`).
    - P4.7/P4.8: the drain gate (closes at start with loops, login, Resume and going offline; opens on a completed drain; only an
      interactive task on a known Drive ID passes); `Start` keeps only local work, the rest is the startup system job, then a drain and
      one Full Scan; account checks share a lease (`gate_test.go`). The gate is on with loops, and in the harness (`drainGateInTests`).
    - P4.5: triggers (open, active-file change, `RequestPoll`, `SetVisible`, before an upload after idle), 2 s spacing, active/idle/
      hidden cadence with a 5-minute activity window, peer-active from other clients' stamps (`cadence_test.go`, virtual clock).
    - B2.10: failing paths go to a retry set with backoff and no longer hold back the token; a rejected token is replaced.
    - Also: `Close` now stops the vault-event goroutine (a leak), and a late `OnVaultEvent` returns instead of waiting forever.
    - Full Scan is a resumable round-robin cycle over Drive folder IDs (decided 2026-12-02 for short sessions; replaces the randomized
      order): the cursor `FullScanMeta.NextFolderID` is saved after each folder, and each session wraps to revisit earlier folders and
      stops where it began (`fullscan_cycle_test.go`).

**Exit (4a after P4.3, 4b after P4.8)**: `go test -race` clean with no engine mutex outside `Cache`, the log ring and metrics; the Phase 4 lines of the test list in `sync-engine-design.md` §6;
remediation items B2.1, B2.7, B2.10, B2.13 and B2.14 each closed by a test or marked obsolete.

## Phase 5: Stamps in the Resolver, Conflict Detection (`go/syncengine`)

Resolution policy is the **Handling** column of `sync-engine-design.md` §8 (D2). "Manual" there means the user chooses the local
file, the remote file, an N-way merge (text only) or to defer; choosing a deleted or missing side deletes the other.

- [x] **P5.1** Every upload and trash carries the stamp; the baseline's `Write` is copied from the Drive head whenever it advances.
- [x] **P5.2** Echo detection by revision ID; crash-after-upload re-baseline without transfer.
- [x] **P5.3** Lost-write detection (C3): run the three-way merge on `Write.Base` as the test. Result equals the head (or, for a
  non-text file, local MD5 equals the head's): no conflict, no upload. Otherwise raise a manual conflict.
  - Revised after the Phase 5 review (2026-12-02): the first version flagged ordinary sequential edits. Now two tests (same base; for
    text, a merge of the written revision with the head, logged as a warning) and an undecidable case counts as not lost. A lost
    write resolves automatically like C1 instead of manually (§7, §8).
- [x] **P5.4** Stale-trash detection from the trash stamp (C6); inherited folder trash versus a change inside (C11).
- [x] **P5.5** Primary Drive file is the smallest ID (`pickPrimaryDriveFile`); never upload content whose MD5 equals the head's;
  duplicate-file and duplicate-folder repairs stay automatic and are idempotent when two engines run them at once (C4, C5).
  Folder consolidation also covers duplicate folders that already exist in a vault from before this rewrite: Phase 2 changed
  `pickCanonicalFolder` from oldest to smallest ID, so an existing vault may hold files in a folder the new rule doesn't pick
  (Phase 2 review, 2026-12-02).
- [x] **P5.6** Latent bugs, interim handling only, each with a `TODO(C<n>)` comment at the detection site pointing to §8:
  rename versus rename (C8, last `files.update` wins); write into a trashed or removed folder (C10, log message); cross-platform
  name collision (C13, treated as C4); external change (C14, log message naming the file and what changed). Rename onto an occupied
  path (C9) is handled as C4.
- [x] **P5.7** Missing merge base falls back to two-way (C12).
- [x] **P5.9a** Re-homed from remediation B2.14 (2026-12-02): `wouldBeMissing` should treat a Drive copy live at the path as not
  missing; `holdMissingLocked` should re-check "still missing" under the lease; while the sync folder is trashed, a new note's failure
  should be logged once as an expected hold (the batch no longer fails since B2.10).
- [x] **P5.8** Manual conflicts (C6, C7, C16; C3 became automatic after review) offer local, remote, N-way merge (text) and defer; add any new
  `ConflictState.Kind` values this needs. C16 stays a conflict until the markers are gone. The rest keep today's behaviour.

- [x] **P5.9** Line endings: text files are LF on every device and on Drive (decided 2026-12-02, option A: CRLF must never reach a
  non-Windows device). Normalize text files (`merge.IsTextMergePath`) to LF on upload and on pull, on every platform including
  Windows; a local CRLF file is rewritten LF on its first sync. Change detection must then compare LF-normalized content where it
  compares local and Drive bytes. **Open first**: check what Obsidian on Windows actually writes (does it ever create CRLF itself, or
  only external editors?), then confirm the approach before coding.
  - 2026-12-02: no official Obsidian documentation; community reports and plugins (Line Ending Controller, Fix Line Endings on Copy)
    agree that Obsidian's editor keeps notes LF on Windows and converts CRLF notes on open or save. **Decision (replaces option A)**:
    rely on Obsidian; the engine doesn't normalize (a normalizer was built and then removed). `TestCRLFOnDiskSettles` guards that a
    CRLF file on disk always settles (see `sync-engine-design.md` §1, Line endings).

**Exit**: every case in the Phase 1 conflict table enabled and converging, with P5.8 cases either automatic or asserting a manual
conflict.

## Phase 6: Open File With a Known Pending Change (`go/syncengine`, `go/cmd/plugin`)

- [x] **P6.1** Early lock when `OnLocalOpen` finds the path in `pendingRemote`: download starts first, the locked section waits for the
  download or `OpenLockTimeoutMs`.
  - Changed by decision (2026-12-02): the trigger is the open task's fresh metadata check (head ≠ synced revision), not
    `pendingRemote`, and the opened file may run before the drain gate opens, with the guards in `sync-engine-design.md` §7 (Pull
    Before Push). The TypeScript lock counts nested holders (`open-file-lock.ts`).
- [x] **P6.2** Release at the timeout, or at once when offline, paused or `NeedsLogin`, leaving the file untouched; the later write
  takes the normal late lock and merges edits typed in between.
  - Offline, paused or `NeedsLogin`: the task isn't dispatched at all, so nothing locks. The limit counts from the open event.
- [x] **P6.3** No early lock for a file that is already open, or when the change is not yet known.
  - "Already open" is the path being in `openPaths` at the open event; until P7.1/P7.2 send `openPaths`, every open counts as new.
    "Not yet known" no longer applies: the fresh check finds the change.

**Exit**: the open-lock lines of the test list in `sync-engine-design.md` §6.

## Phase 7: TypeScript Shell (`src/`, `go/cmd/plugin/service.go`)

- [x] **P7.1** RPCs `requestPoll`, `setOpenPaths` and `setVisible` in `service.go`, `src/wasm/bridge.ts` and `validators.ts`, with bridge
  tests. The Go side exists (`Engine.RequestPoll`, `SetOpenPaths`, `SetVisible`; 4b).
  - `setOpenPaths` done in Phase 6 (review finding 3, 2026-12-02): `service.go`, `bridge.ts`, generated `SetOpenPathsRequest`;
    no validator (it returns nothing).
  - `requestPoll` and `setVisible` done 2026-12-03 (`RequestPollRequest`, `SetVisibleRequest`, `PollReason`); like `setOpenPaths`,
    they return nothing, so no validator and no bridge test beyond the trigger tests (`src/sync-triggers.test.ts`).
- [x] **P7.2** `src/main.ts`: register visible/hidden (`setVisible`), `online` and `active-leaf-change` triggers and `layout-change` → `setOpenPaths`, all
  through `this.register*`.
  - `layout-change` and `file-open` → `setOpenPaths` done in Phase 6 (`src/ui/open-paths.ts`, `OpenPathsTracker`). The order
    question is settled by design: the list holds only files already seen by `file-open`, and the open event is awaited before the
    list is sent. Confirmed live (2026-12-02, `test1`): `file-open` fires on a tab switch, and the list already holds the file then.
  - Visible/hidden, `online` and `active-leaf-change` done 2026-12-03 in `src/sync-triggers.ts` (`registerSyncTriggers`; replaces the
    old `visibilitychange` handler in `main.ts`).
  - Review fixes (medium, 2026-12-03): "hidden" is sent at once with the flush alongside, not after it (a late "hidden" could
    override a newer "visible"); the current visibility is reported once after engine start (`reportVisibility`).
- [x] **P7.3** Settings: **Open file wait limit** and **Minimum time between Full Scans** (`fullScanMinSpacingMin`) under Advanced,
  in the declarative settings definitions.
  - Done 2026-12-03.
    gents now emits `SETTINGS_LIMITS` from the Go bounds; the new and the existing number controls use it.
  - Review fix (2026-12-03): the spacing control's `validate` rejects a value above the full scan audit interval
    (`fullScanSpacingError`), which Go would silently cap.
- [x] **P7.4** For the conflict kinds and choices P5.8 adds: `ConflictItem`, `ReconcileView` and the status counts.
  - Done 2026-12-03. P5.8 added no new kind, so the counts were already complete. New: `ConflictItem.mergeable` (Go-computed) and
    **Merge all versions** in `ReconcileView`; defer is leaving the item listed, as before.
  - Review fix (2026-12-03): `mergeable` also needs a live Drive copy and at least two live versions (`conflictMergeable`), so a
    modify-vs-delete conflict with the Drive copy trashed doesn't offer a merge that always fails.

**Exit**: `npm test`, `npm run build`, `npm run lint` green.

## Phase 8: Two-Device Check and Close-Out

- [x] **P8.1** With the `obsidian-dev-loop` skill, run two test vaults against one Drive folder and walk the functional spec's
  **Multiple devices** scenarios, including one device offline and the open-file wait.
  - Run 2026-12-03 (`test1` = A, `test2` = B, both on `VaultShare/test1`): basic sync, picking up a note B just edited (A showed
    B's version under the overlay within 1 s), coming back online (pause standing in for offline: A pulled before pushing), and the
    same note edited on both (merged, no conflict) all passed. C4 and C9 behaved as §8 says (markers on both; for C9 A kept its own
    target and held the old path as `missing`); the user accepted both (2026-12-03), now described in the functional spec. C14 not run (needs an upload through the Drive website).
  - Bug found and fixed (2026-12-03, present since the lock was built): the open-file lock didn't block typing. Obsidian's editor sets
    `contenteditable: "true"` through `EditorView.contentAttributes`, overriding `EditorView.editable`. The lock now adds
    `contenteditable: "false"` and `readOnly` at highest precedence (`src/ui/open-file-lock.ts`; real-CodeMirror tests; live typing
    test passes). Follow-up found by the user's manual test: the locked editor loses focus and typing after the lock went nowhere;
    the last release now restores focus to the active view unless the user focused something else (`restoreFocus`, tests).
- [x] **P8.4** (added 2026-12-03, before P8.2) **Pending-work indicator**: a part of the global status indicator (status bar on desktop,
  ribbon on mobile) showing how many files have event-driven Drive work pending: edits in the hold-down, deletes awaiting rename
  correlation, queued and in-flight high-priority tasks, and the startup catch-up. Full Scan (bulk) work doesn't count. Inactive at 0:
  safe to close Obsidian. Go counts in the coordinator and pushes the count in `GlobalStatusEvent` (rate-limited). Click: when sync runs,
  save open editors, request a poll, then flush (the flush must also wait for what the poll queues), with a notice if it can't finish;
  when paused or signed out, a notice saying why and nothing else. While paused the count is shown as usual. Replaces the backlog's
  start-up catch-up icon (the Full Scan icon stays in the backlog).
  - Done 2026-12-03. Go: `coState.pendingWork` (hold-downs, pending deletes, `workQueue.eventPaths`; not `pendingCreates`, which only
    remembers creates for rename matching), `GlobalStatusEvent.pendingWork`/`catchingUp`, status re-checked after every coordinator
    message with count-only changes limited to one push per 250 ms, `Engine.FlushAndPoll` (poll-cycle waiters) and the `flushAndPoll` RPC.
    TS: `src/ui/flush-pending.ts` (one action for the command, the indicator and the Sync status page; no notice on success, the
    indicator is the confirmation), pending-work part of `GlobalStatusIndicator` (status bar; own ribbon icon on mobile). Tests:
    `pending_test.go`, `flush-pending.test.ts`; each fix mutation-checked.
  - Live check found the RPC replies (`pause`, `resume`, `start` …) built their own `GlobalStatusEvent` in `service.go` without the new
    fields, resetting the count to 0; now one source, `coState.globalStatus` (`Engine.GlobalStatus`), test `TestGlobalStatusMatchesPush`.
  - Medium review of P8.4 + P8.5 (2026-12-03), all fixed as proposed, each mutation-checked: a flush's poll goes ahead of a due Full
    Scan and doesn't wait for a running one (`DriveCheckDeferred`); a poll that fails is reported (`FlushResult.driveCheck`, poll-cycle
    outcome in `msgSystemJobDone.ok`); the count is recomputed at most every 250 ms, not per message; `catchingUp` only while sync can
    run; a running rename counts once; TS notices for engine not running, Drive unreachable and check deferred, and engine-call errors
    caught; stale TSDoc removed; `EngineDeps.Now` documented as wall or synctest clock. `save()` on unchanged notes checked live: no
    write, no change needed.
- [x] **P8.5** (added 2026-12-03, before P8.2) **Adaptive polling**: after a `changes.list` that yields actionable changes (another device's
  or an outside app's changes inside the sync root; not this device's echoes), the next timer poll comes after a fixed 5 s (never below
  `minPollSpacing`, 2 s); each empty poll doubles the interval, up to `drivePollActiveMs` while the user edited within 5 minutes and up
  to `drivePollIdleMs` otherwise. Replaces the "peer seen recently" cadence rule. No new setting; the Sync status page shows the current
  interval. Check the published Drive API quota before fixing the 5 s floor.
  - Done 2026-12-03. Quota: `changes.list` costs 100 units; the default per-user limit is 325,000 units a minute, so 5 s polls use
    under 0.4%. `activityPeer` became `activityFeedWork` (paths to sync or another client's stamp); `adaptPollStep` on each poll cycle.
    Tests on the virtual clock: `TestAdaptivePollBacksOff` (5, 10, 20 … 320 s, then idle), `…StaysFastWhileAPeerWrites`,
    `…IgnoresOwnUploads`; each mutation-checked. `cadenceRun` now wraps `cadenceRecord`, whose fake Drive records a real change feed.
- [x] **P8.2** Remove remaining **(multi-client)** tags and the status note in `sync-engine-design.md`; godoc and TSDoc complete for
  every new exported symbol.
  - Done 2026-12-03: tags and status notes removed from `sync-engine-design.md`, `db-design.md`, `drive-api-design.md` and the
    functional spec (**Multiple devices** no longer "proposed"; its open-file scenario now names the overlay and wait limit). Each
    tagged item was checked against the code first; the one without a test, crash between an upload and its baseline write, got
    `TestCrashAfterUploadRebaselines` (mutation-checked). P8.1 ticked: every scenario run except C14, skipped by the user.
    Docs: every exported Go symbol and package documented (checked with a `go/ast` scan; added `AuthError.Error` and
    `APIError.Error`), every `src/` module, export and public interface member has TSDoc (TypeScript compiler API scan; 26
    interface members documented).
- [x] **P8.3** Close or re-home what is left of remediation Batch 2; update that plan's status.
  - Done 2026-12-03. Each open Batch 2 point was checked against the code: several mapped to Phases 2 and 5 had never been picked up.
    Fixed now (user decision: the risky ones), each with a test that fails on the old code: B2.2 resumable upload follows Google's
    documented protocol (`upload_test.go`); B2.8 a refresh made with a token a login replaced is dropped (`persistMu`,
    `TestRefreshReplacedByLoginMidway`); B2.5 an edit made just before a local rename is uploaded at once
    (`TestEditThenRenameUploadsTheEdit`). Already done elsewhere: B2.3 (P2.5, P5.5), B2.5's Drive rename + edit, B2.14's engine items
    (P5.9a). The rest moved to the backlog below; B2.14's README item stays with remediation B3.4.
  - Medium review of these fixes (2026-12-03), all fixed as proposed, each mutation-checked: the upload gives up when Drive keeps
    losing acknowledged bytes (it could loop forever), counts a `2xx` that arrives as the context is cancelled, and backs off after a
    reply without progress; a rename queues the new path only when an edit was pending, recorded at ingestion (`EditPending`), since
    ingestion cancels the hold-down before the rename task runs (asking only at run time found nothing; the test caught it); a failed DB write
    after the Drive move queues both paths; a rotated token whose save fails is kept in memory; `LoadFromSecrets` takes `persistMu`.
    The review's claim that queueing a renamed file reads it was wrong (the resolver's stat fast path skips the read); the real cost
    was one Drive `files.list` per file, which the test now counts.

## Decisions and Prerequisites

- **D1 (decided 2026-12-01)**: restructure `go/syncengine` around a coordinator goroutine and channel-fed workers (Phase 4).
- [x] **D2 (decided 2026-12-01)**: the **Handling** column of `sync-engine-design.md` §8. C3 uses the merge as its test and is manual
  only when a write was really lost (revised after the Phase 5 review: a lost write now resolves automatically, like C1); C4 stays automatic; C8, C10, C13 and C14 are latent bugs with interim handling and a `TODO` in
  the code (P5.6).
- [x] **D3 (ready 2026-12-01)**: a dedicated test Google account. The live check reads its refresh token from the environment and
  creates and trashes files only inside its own scratch folder there.

## Backlog

Review findings and ideas outside the current phase's scope.

- **Repair Google Drive duplicates** command (exists in the legacy plugin; deferred 2026-12-01).
- Proper resolutions for the latent bugs C8, C10, C13 and C14 (`sync-engine-design.md` §8); P5.6 leaves a `TODO` at each.
- Revisit much later: nine open review findings on the Phase 0 live check (three bugs, six minor), in
  `go/cmd/drivecheck/REVIEW-2026-12-02.md`. None changes the 2026-12-02 results; fix them before relying on another run.
- From the Phase 4a review (2026-12-02), old behavior moved unchanged:
  - `msgClaimPendingCreate` doesn't cancel a delete already held for `oldPath`; if one were held, it could later trash the file the
    rename moved. Not reachable in today's event order (a delete is held only after this match fails). Harden when the rename code is
    next touched (`coord_local.go`).
  - `finishJob` ignores a failed change-token commit; changes are then reprocessed with nothing logged. Log it (`engine.go`).
  - `GetConflictContent` previews a `.md` file with invalid UTF-8 as garbled text instead of treating it as binary (`api.go`).
- Re-homed from remediation Batch 2 (P8.3, 2026-12-03):
  - B2.4: before the first Full Scan has listed a subfolder, a note created there doesn't find an existing Drive copy and creates a
    duplicate (C4 repairs it later); resolve the folder path on Drive without creating folders (`findDriveFilesAtPath`). Handle
    `gdrive.ErrAlreadyExists` from a create by re-queueing the path.
  - B2.5: a local folder rename moves each file separately and leaves the old Drive folder behind; do one `MoveRenameFile` on the folder
    plus a subtree path rewrite (`handleLocalFolderRename`).
  - B2.8, Drive client: pre-generate folder IDs so a retried folder create can't make a duplicate (`createFolder`); validate
    `splitFolderPath` (no `.`/`..`, no whitespace trimming) and non-empty IDs; full jitter in `backoffDelay`; clamp a huge `Retry-After`
    before converting it (`parseRetryAfter`); map every mergeable text extension in `ContentMimeType`.
  - B2.8, settings and engine: minimum and maximum bounds for the timer settings in `NormalizeSettings` (also remediation B5's emitted
    constants); sweep expired entries from `recentLocalWrites` / `recentDriveWrites` (today dropped only when looked up).
- Full Scan performance (re-homed from remediation B2.13, 2026-12-02): skip the marker audit for text files unchanged since the last
  sync; make `Cache.PutFolders` update the path index incrementally instead of rebuilding it on every call.
- **For Phase 7 (UI)**, added 2026-12-02: toolbar status icon showing a Full Scan is in progress (its round-robin cycle hasn't come
  back to where this session started); Go needs to report it, for example as a field of `GlobalStatusEvent`. (The start-up catch-up
  icon first listed here became part of the pending-work indicator, P8.4.)
- **4b review round done (2026-12-02)**. Decided: absolute drain gate (no interactive exception); every loop start is a session start
  (startup job, drain, then scan); closing the gate abandons the current batch; first Full Scan only after the first drain; automatic
  scans at least `FullScanMinSpacingMin` apart (new setting, default 10, across sessions; **Scan now** doesn't wait); startup catch-up
  duration on the Sync status page. Fixed: findings 4–11, 13–17 and the nits (regression tests in `review4b_test.go`,
  `scanspacing_test.go`, `drivefeed_test.go`, `fullscan_cycle_test.go`). Not tested directly: finding 11 (a cancelled retry is
  re-armed). The design, spec and bridge docs are updated.
- ~~Revisit later: let an opened file bypass the drain gate again.~~ Done in Phase 6 (2026-12-02), with the guards listed there.
- **Incomplete Wasm teardown on unload (found 2026-12-02, Phase 6 live check; pre-existing, not caused by Phase 6)**: about 5 s
  after a plugin reload, the old instance throws `Uncaught Error: Go program has already exited` (stack in `wasm_exec.js`'s
  `scheduleTimeoutEvent` callback). Cause: `bridge.unload()` shuts the Go program down, but the Go runtime's pending timers (poll
  timer, heartbeat, retry backoff) are JavaScript `setTimeout`s that stay armed; the first to fire calls `_resume()` on the exited
  program. Harmless in practice, but `onunload()` doesn't tear Wasm down completely (CLAUDE.md, Lifecycle). Rejected for now
  (decided 2026-12-02): clearing `wasm_exec.js`'s private `_scheduledTimeouts` map in `unload()`, because it depends on Go's
  internals. To consider more deeply later: stopping every Go timer before the program exits, or another supported way to
  end the instance with nothing scheduled. Reproduce with the `obsidian-dev-loop` skill: reload the plugin, wait 5 s, `dev:errors`.
