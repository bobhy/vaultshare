# Presence-Driven Sync Rework Plan

Implements Mechanism A presence (`appProperties` on the Drive sync root folder) and adaptive publish/poll cadence as specified in `dev-docs/functional spec.md`, `dev-docs/drive-api-design.md`, `dev-docs/sync-engine-design.md` (§2 **Presence Protocol & Adaptive Cadence**), and `dev-docs/bridge-ui-design.md`.

## Verification & Workflow

- Check off each item (`- [x]`) as it is implemented and verified.
- Full verification gate required before finishing each phase (and before archiving this plan):
  ```sh
  go test -race -count=1 ./go/... && npm test && npm run build && npm run lint
  ```
- Once all phases are checked off (or remaining items moved to `dev-docs/backlog.md`), move this file to `archived/`.

---

## Phase 1 — Drive API & SyncState Foundation
Scope: `go/gdrive/`, `go/syncstate/`, `go/syncengine/ports.go`, `go/syncengine/fakes_test.go`

- [x] **1.1 `DriveFile` projection & fields (`go/gdrive/`)**:
  - Add `version` to `fileFields` in `go/gdrive/client.go`.
  - Parse `Version int64` (from Drive's stringified integer `version`) and preserve raw `AppProperties map[string]string` on `DriveFile`.
- [x] **1.2 Server clock tracking (`go/gdrive/`)**:
  - Parse the HTTP `Date` response header on Drive API responses to maintain a server-to-local offset (`ServerNow() time.Time`, falling back to `time.Now()` before any response).
- [x] **1.3 `PatchAppProperties` (`go/gdrive/`, `go/syncengine/ports.go`)**:
  - Add `PatchAppProperties(ctx context.Context, fileID string, props map[string]*string) (gdrive.DriveFile, error)` to `DrivePort` and `*gdrive.Client`.
  - Serialize `nil` values as JSON `null` (selective key deletion without clobbering sibling keys); enforce the 124 UTF-8 byte `key+value` guard pre-flight.
- [x] **1.4 36-bit `ViewHash` & in-memory lookup (`go/syncstate/`)**:
  - Add `ViewHash(driveFileID string) string` (6-char base64url truncated SHA-256 of `driveFileID`).
  - Maintain an in-memory `viewHashToPath map[string]string` index inside `syncstate.Cache` (updated alongside `PutFile` / `DeleteFile` / `MigrateFilePath` / `LoadAll` — no IndexedDB schema bump).
- [x] **1.5 Test doubles & unit tests**:
  - Update `fakeDrive` (`go/syncengine/fakes_test.go`) to model V7 semantics: `AppProperties` merge/`null` delete, monotonic `Version`, 124-byte/30-key limits (`403`), and feed entries on metadata patches.
  - Add `go/gdrive/` `httptest` tests for `PatchAppProperties`, `Version` parsing, `Date` header `ServerNow()`, and `go/syncstate/` tests for `ViewHash` lookup.

---

## Phase 2 — Settings & RPC Schema
Scope: `go/settings/`, `go/cmd/gents/`, `go/cmd/plugin/`, `src/wasm/`

- [x] **2.1 Retire manual collaboration settings (`go/settings/`)**: *(Sequenced after Phase 3 and Phase 4.3/4.4 remove all Go/TS callers so every phase passes the full build/test gate.)*
  - Remove `CollaborationMode`, `IdleSyncDelaySec`, `LocalEditLatencySec`, `DriveSyncLatencySec` (and unused bounds/constants) from `PluginSettings` and `DefaultSettings()`. Ensure `NormalizeSettings` and TS settings loading silently ignore legacy keys in saved `data.json`.
- [x] **2.2 Presence telemetry & `SetUserActive` RPC types (`go/settings/`, `go/cmd/gents/`)**:
  - Add `PresencePeerEntry` (`ClientKey`, `IsSelf`, `UpdatedAtSec`, `AgeSec`, `Fresh`, `Views []string`) and `PresenceStatus` (`LocalActive`, `PeerMode`, `PollIntervalSec`, `QuietDelaySec`, `StreamCapSec`, `VisiblePaths`, `RootVersion`, `SelfPresentOnDrive`, `Entries []PresencePeerEntry`) to `SyncStatusSnapshot`.
  - Add `SetUserActiveRequest` (`Active bool`).
  - Run `npm run build:wasm` to regenerate `src/settings.generated.ts` (update `go/cmd/gents` if needed).
- [x] **2.3 Wasm bridge & validators (`go/cmd/plugin/`, `src/wasm/`)**:
  - Wire `setUserActive` in `go/cmd/plugin/service.go` and `src/wasm/bridge.ts`.
  - Update `src/wasm/validators.ts` and `validators.test.ts` / `bridge.test.ts` for `PresenceStatus` and removal of legacy collaboration fields.

---

## Phase 3 — Sync Engine Presence Manager & Adaptive Cadence
Scope: `go/syncengine/`

- [x] **3.1 Presence state & wire codec (`go/syncengine/`)**:
  - Implement `vsp_<8-char-client>` key/value formatting (`<unix-sec>:<h1><h2>...`, active view first, max 16 hashes, with a `// Future direction:` comment for overflow) and redundant-write suppression (skip `PATCH` when encoded value is unchanged and `T_renew` has not elapsed).
  - Track `localActive` (`visible && userActive`), `visiblePaths` (via `SetOpenPaths`), `myLastPatchVersion`, and observed `rootAppProperties` (`syncRoot` presence table).
- [x] **3.2 Lifecycle, timers & opportunistic pruning (`go/syncengine/`)**:
  - Add `SetUserActive(active bool)` and integrate with `SetVisible`, `Start`, `Pause`/`Resume`, `NeedsLogin`, `Offline`, and `FlushPending` (`quit`).
  - Schedule `T_view_debounce = 10 s` on visible-view changes, `T_renew = 2 min` lease renewal, `T_lease = 5 min` peer freshness, and `T_prune = 10 min` (or oldest `> 5 min` at `>= 25` keys) atomic `nil`-pruning inside scheduled `PATCH`es.
  - Dispatch `PatchAppProperties` on the system/dedicated async worker (never blocking the coordinator).
- [x] **3.3 Feed ingest & clobber recovery (`go/syncengine/drivefeed.go`)**:
  - Parse `ch.File.AppProperties` and `ch.File.Version` when `ch.FileID == rootID` without marking `externalWork` or touching files.
  - Ignore stale snapshots (`Version <= myLastPatchVersion`); if `Version > myLastPatchVersion` while `localActive` and own `vsp_*` key is missing, schedule a jittered `1–2 s` re-`PATCH` (loop-capped).
- [x] **3.4 Adaptive publishing & polling (`go/syncengine/`)**:
  - Replace `"single"` / `"multi"` branches with `Alone` / `Peer` / `Overlap` cadence (`poll`: `60s` [`30s` dirty] / `30s` / `10s`; `T_quiet`: `60s` / `15s` / `10s`; `T_stream`: `300s` / `30s` / `15s`; non-visible edits `T_one_and_done = 2s`).
  - Expose decomposed `PresenceStatus` in `GetStatusSnapshot()`.
- [x] **3.5 Deterministic & multi-device tests (`go/syncengine/`)**:
  - `synctest` virtual-clock tests (`cadence_test.go` / `presence_test.go`) covering all transitions (`Inactive` ↔ `Alone` ↔ `Peer` ↔ `Overlap`), `T_renew`, `T_view_debounce`, `T_one_and_done`, `T_quiet`, `T_stream`, no-op write suppression, and mobile wake catch-up.
  - Multi-device harness tests (`harness_test.go` / `conflicts_test.go`) covering two-client discovery, view overlap escalation, and the A-renew vs. B-prune clobber recovery race.

---

## Phase 4 — TypeScript Shell, Visible Views, Idle Tracker & Sync Status UI
Scope: `src/`, `styles.css`

- [x] **4.1 Visible-only `OpenPathsTracker` (`src/ui/open-paths.ts`)**:
  - Filter `iterateAllLeaves` using `view.containerEl.isShown()` (plus `getActiveFile()`, active first) so background tabs and collapsed sidebar panes do not claim presence overlap.
  - Update `open-paths.test.ts`.
- [x] **4.2 Passive throttled idle tracker & `quit` clear (`src/sync-triggers.ts`, `src/main.ts`)**:
  - Register passive `pointerdown`, `keydown`, `wheel`, `touchstart`, `pointermove` listeners on `activeWindow` (throttled ~5–10 s in JS) driving `bridge.setUserActive(false)` after `T_idle = 5 min` and `bridge.setUserActive(true)` immediately on input.
  - Preserve Option B on desktop `blur` (`10 s` settle flushes dirty edits only without clearing presence) and clear presence on `hidden` / `quit`.
  - Update `sync-triggers.test.ts` and `main.test.ts`.
- [x] **4.3 Remove Collaboration settings UI (`src/settings.ts`, `src/settings.test.ts`)**:
  - Remove the **Collaboration** section (`collaborationMode`, `idleSyncDelaySec`, `localEditLatencySec`, `driveSyncLatencySec`) and clean up `settings.test.ts`.
- [x] **4.4 Decomposed Presence card in `SyncStatusView` (`src/ui/sync-status-view.ts`, `styles.css`)**:
  - Replace the Collaboration mode row with a **Presence** card rendering **(a) Local judgement** (active/inactive, `Alone`/`Peer`/`Overlap`, effective poll & publish cadence, visible views) and **(b) Drive presence table** (all `vsp_*` entries including `(this device)`, server-adjusted age, freshness, decoded view paths / raw hashes, and mismatch indicator when locally active but absent/expired on Drive).
  - Update `sync-status-view.test.ts`.

---

## Phase 5 — Live Verification & Cleanup
Scope: live `test1` vault, `dev-docs/`, `archived/`

- [ ] **5.1 Full automated verification gate**:
  - Pass `go test -race -count=1 ./go/... && npm test && npm run build && npm run lint`.
- [ ] **5.2 Live Obsidian verification (`obsidian-dev-loop`)**:
  - Deploy to `~/obsidian-test/test1`, verify `view.containerEl.isShown()` distinguishes split panes from background tabs, exercise desktop + mobile **Sync status** UI (screenshot inspection), and verify live Drive `appProperties` presence write/renew/clear with zero `dev:errors`.
- [ ] **5.3 Backlog & plan retirement**:
  - Update `dev-docs/backlog.md` for any follow-ups/overflow notes, check off all items above, and move `dev-docs/presence-sync-plan.md` to `archived/`.
