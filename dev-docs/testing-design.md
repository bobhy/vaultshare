# Testing Architecture & Shared Helpers (Agent Spec)

Compact reference for VaultShare's Go and TypeScript test suites (`go/**/*_test.go`, `src/**/*.test.ts`), shared test doubles (`go/syncengine/fakes_test.go`, `src/__mocks__/obsidian.ts`), and test helpers (`go/syncengine/helpers_test.go`, `go/syncengine/harness_test.go`, `go/gdrive/testutil_test.go`, `src/test-helpers.ts`, `tests/test-setup.ts`, `vitest.config.ts`).

## 1. Universal Conventions

- **Verification commands**:
  - Go: `go test -race -count=1 ./go/...` (always race-clean; no `-race` flakes).
  - Go coverage (optional): `npm run test:go:cov` (writes `build/coverage-go.out` and `build/coverage-go.html`, prints per-function summary).
  - TypeScript: `npm test` (`vitest run`), plus `npm run build` (`tsc -noEmit`) and `npm run lint` (`eslint .`).
  - TypeScript coverage (optional): `npm run test:cov` (writes `build/coverage-ts/` HTML report and prints summary via `@vitest/coverage-v8`).
- **Subtests & parameterization**:
  - Go: group related scenarios under a topic `Test*` function using `t.Run(...)` or table-driven `cases := []struct{ name string; ... }`. Avoid bare `{ ... }` blocks or historical grab-bag files (`phase*_test.go`, `review*_test.go`).
  - TypeScript: use `describe(...)` + `it.each([...])('$name', ...)` for multi-case behaviors.
- **Determinism (no wall-clock sleeps)**:
  - Never use `time.Sleep` to wait for goroutines or timers. Use `testing/synctest` (`synctest.Test` + `synctest.Wait()`) for timer/loop tests in Go, channels/barriers for concurrency cap tests, and chained `Promise.resolve()` microtasks (not `setTimeout(resolve, 0)`) in Vitest.
  - Never call `t.Fatalf` from a non-test goroutine (e.g., an `httptest.Server` handler); use `t.Errorf` and return.
- **Cleanup**:
  - Every `Engine` created in tests must be closed via `t.Cleanup(eng.Close)` (not just `eng.Stop`) so coordinator and event-router goroutines do not leak. `newTestEngineWithStore`, `startedEngine`, `virtualEngine`, and `harness.AddDevice` register `eng.Close` automatically.
  - In Vitest, call `resetRecordedNotices()` in `beforeEach` when asserting notices and `vi.restoreAllMocks()` in `afterEach` when spying on globals like `console.error`.

---

## 2. Go `syncengine` Test Architecture (`go/syncengine/`)

Choose the lightest execution model that fits the behavior under test:

| Model | Entry Point | When to Use |
| :--- | :--- | :--- |
| **Single-engine direct** | `startedEngine(t, cfg)` / `newTestEngineWithStore(t, store)` (`helpers_test.go`, `fakes_test.go`) | Deterministic unit/integration tests of `resolvePath`, `OnVaultEvent`, `runFullScan`, `applyFileChange`, manual resolution, holds, and fault injection (`faultyStore`) without background loops. |
| **Virtual-clock loops** | `virtualEngine(t, cfg, prep)` inside `synctest.Test` (`cadence_test.go`) | Live coordinator/worker/poller loop behavior: presence-driven adaptive polling & publish cadence (`Inactive`/`Alone`/`Peer`/`Overlap`, `T_quiet`/`T_stream`/`T_one_and_done`/`T_renew`), periodic Full Scan timer, startup job cancellation. |
| **Live multi-client E2E** | `newLiveHarness(t, opts)` inside `synctest.Test` (`live_harness_test.go`, `live_e2e_test.go`, `live_single_e2e_test.go`, `live_multi_e2e_test.go`) | Live engines sharing `fakeDrive` with deterministic per-test-case randomized feed latency (1.5–3.0 s snapshots), per-client Drive traffic recording, lower-bound "impossibly fast" invariant checks, 3-client state-machine arc coverage, single-vault fault/lifecycle E2E scenarios, and multi-vault E2E scenarios (late-join initial sync, renames/folder moves, conflicts/lost-write/manual resolution, long-absence drain gate, and churn/presence-cap stress). |
| **Multi-device harness** | `newHarness(t, "A", "B")` (`harness_test.go`) | Multi-client convergence, race windows (`dev.BeforeNextUpdate` / `dev.BeforeNextCreate`), conflict catalogue (`conflicts_test.go`), lost-write detection, and held-feed delivery. |

### Shared Files
- **`fakes_test.go`** — Test doubles implementing `ports.go`:
  - `fakeVault`: in-memory files + flat `.trash` (with `" N"` collision suffixes), strict `Rename` (rejects overwriting an existing destination), `RemoveWithoutTrash(paths...)`, `WithOpenFileLock` (honors `ctx.Err()` and guards `onLock` under `v.mu`).
  - `fakeDrive`: in-memory Drive v3 double. Models `MD5Checksum` + `SHA256Checksum`, `RFC3339Nano` `ModifiedTime` (empty when `mtimeMs <= 0`), `&gdrive.APIError{StatusCode: 404}` on missing files (`403` on folder download), `gdrive.ErrInvalidStamp` on empty `stamp.Client`, Google native doc filtering in `ListChildren`/`FindInParents`, folder filtering in `FindInParents`, parent-trash inheritance on create/move/untrash, cascading folder `PurgeFile`, all-segment `EnsureFolderPath`, cloned `Parents` slices, automatic `recordFeed` with `HoldFeed`/`ReleaseFeed`, `SetTrashed(id, trashed)`, `fileNamed(t, name)`, deterministic `GetFoldersByName(t, name)`, and deterministic `ExternalEdit(t, name, content)`.
  - `fakeAuth` and `fakeSink`.
  - **Concurrency rule**: all hook/error fields on `fakeDrive` and `fakeVault` are read under `d.mu`/`v.mu` before invocation; never mutate `d.nodes` or `v.files` directly from tests when a helper (`SetTrashed`, `PurgeFile`, `RemoveWithoutTrash`) exists.
- **`harness_test.go`** — Multi-device deterministic runner:
  - `Edit`, `Delete`, `Rename`, `Offline`, `Online`, `Step`, `Settle`, `AssertConverged`, `AssertConvergedWithConflicts`, `assertAgree` (verifies no duplicate live Drive items and exact vault/Drive equality).
  - Single atomic shared clock (`h.clockMs`); each edit/write ticks forward so mtimes stay strictly ordered.
- **`helpers_test.go`** — Reusable single-engine helpers:
  - Setup & seeding: `startedEngine`, `syncedNote`, `syncedNotes`, `seedCachedFolders`.
  - Queue execution: `runNextTask(t, ctx, eng, ignoreHolds)`, `drainQueueForTest`, `runQueueIgnoringPause`.
  - Mutations & assertions: `localEdit`, `purgeDriveFiles`, `removeLocalFiles`, `noticesOf`, `lastStatus`, `statusCount`, `logged`, `storedToken`, `driveHasFile`, `driveHasFileAt`.
  - Fault injection: `faultyStore` (`failPut`, `failReset`, `failMigrate`).

### Topic File Layout (`go/syncengine/*_test.go`)
Keep new tests in the matching topic file rather than creating numbered/review files:
- `engine_test.go` — core resolver, rename correlation, pre-upload recheck, echo suppression, conflict markers, epoch reset
- `api_manual_test.go` — RPC entrypoints (`UpdateSettings`, `GetConflictContent`, `ClearMarkerConflict`, `ResolveVersionConflict`), download-before-lock ordering, resolution policies & plain markers
- `conflicts_test.go` — multi-device conflict catalogue (C1–C16)
- `deletion_safety_test.go`, `trust_trash_test.go`, `drive_scope_test.go` — deletion confirmation, mass-deletion guard, trashed sync root, folder scope
- `drivefeed_test.go` — `changes.list` paging, batch token commit guards, restored/unsynced candidates
- `stamps_test.go` — client IDs, write/trash stamps, lost-write detection, no-op upload skip
- `cadence_test.go`, `live_harness_test.go`, `live_e2e_test.go`, `live_single_e2e_test.go`, `live_multi_e2e_test.go`, `fullscan_test.go`, `initialsync_test.go` — presence-driven adaptive polling & publish cadence, 3-client, single-vault, and multi-vault virtual-clock E2E scenarios with feed latency and traffic invariants, periodic Full Scan timer & cycling, initial-sync session detection & policies
- `queue_test.go`, `gate_test.go`, `openlock_test.go`, `interactive_test.go`, `pending_test.go` — work queue lanes, drain gate, open-file lock, interactive priority, pending-work indicator
- `login_account_test.go`, `rename_edit_test.go`, `lineendings_test.go`, `loops_test.go` — account switching/startup jobs, rename+edit races, CRLF handling, live loop smoke tests

---

## 3. Go Core Packages (`go/gdrive/`, `go/syncstate/`, `go/merge/`, `go/settings/`, `go/cmd/gents/`)

- **`go/gdrive/testutil_test.go`**:
  - Prefer `newTestClientWithAuth(t, handler)` over `newTestClient`: it automatically serves `/google/token/refresh` with incrementing Bearer tokens (`tok-1`, `tok-2`, …), returns a refresh counter, and asserts `Authorization: Bearer ...` on every `/drive/` and `/upload/` request.
  - Use `writeJSON(w, v)` for JSON responses and `writeDriveError(w, status, reason, message)` for Drive v3 JSON error envelopes (e.g., `403 userRateLimitExceeded`).
  - Verify Drive API query/header contracts (`includeRemoved=true`, `spaces=drive`, `alt=media`, `multipart/related`, `Content-Range`) rather than matching only URL paths.
- **`go/syncstate/store_test.go`**:
  - Use `newLoadedCache(t)` and `reloadCache(t, store)` (both check `LoadAll` errors via `t.Helper()`).
  - Use `yieldingStore` (calls `runtime.Gosched()` inside `PutFile`) for write-gate concurrency tests and `failingStore` for write-through rollback invariants.
- **`go/merge/`**:
  - Deterministic unit cases live in `nway_test.go`; randomized invariants live in `prop_test.go`.
- **`go/settings/`**:
  - Table-driven subtests in `settings_test.go` covering normalization, clamping, and folder-name sanitization.
- **`go/cmd/gents/`**:
  - Unit and smoke tests in `main_test.go` covering JSON tag parsing, Go→TS type mapping, literal escaping, nested interface ordering, and full `rootTypes` generation.

---

## 4. TypeScript Test Architecture (`src/`)

`vitest.config.ts` runs `src/**/*.test.ts` under `environment: 'happy-dom'` with:
- `alias`: `'obsidian'` → `src/__mocks__/obsidian.ts`.
- `plugins`: `mock-wasm-binary` (`enforce: 'pre'`) intercepts `.wasm` imports and returns `export default new Uint8Array([0, 97, 115, 109])`, preventing Vite from parsing Go's `plugin.wasm` `"gojs"` import as ESM Wasm. This allows `src/wasm/bridge.test.ts` and `src/main.test.ts` to import production modules directly.
- `setupFiles`: `tests/test-setup.ts` installs Obsidian's `HTMLElement` prototype helpers (`createEl`, `createDiv`, `createSpan`, `empty`, `setText`, `addClass`, `removeClass`, `toggleClass`, `setAttr`, `show`, `hide`, `toggle`) and global `createEl`/`createDiv`/`createSpan` on `happy-dom`.

### Shared Mock & Helpers
- **`src/__mocks__/obsidian.ts`** — Module-level Obsidian API mock:
  - Preserves real Obsidian class inheritance: `MarkdownView extends TextFileView extends ItemView extends Component`, `Plugin extends Component`, `TFile extends TAbstractFile`, `TFolder extends TAbstractFile`.
  - DOM-backed UI primitives: `ItemView` initializes real `containerEl`/`contentEl` `<div>` nodes; `ButtonComponent` renders `<button>` (`setButtonText`, `setTooltip`, `setCta`, `setWarning`, `setDestructive`, `setDisabled`, `onClick`); `DropdownComponent` renders `<select>` (`addOption`, `addOptions`, `setValue`, `onChange`).
  - Includes `PluginSettingTab` (Obsidian 1.13+ declarative methods), `Platform`, `normalizePath` (NFC + NBSP), `Events` (`on`/`off`/`offref`/`trigger`/`tryTrigger` with exception isolation), `setIcon`, and `requestUrl`.
  - `Notice` records `{ message, duration }` in `Notice.instances` (cleared by `Notice.reset()`), so tests never need `vi.mock('obsidian')` just to capture notices and can assert persistent `duration === 0`.
- **`src/test-helpers.ts`** — Typed builders compatible with `tsc -noEmit` against real `node_modules/obsidian/obsidian.d.ts`:
  - `makeTFile(path)` and `makeTextFileView({ path, save, extra })` — centralizes `TextFileView` construction (abstract in `obsidian.d.ts`).
  - `makeWorkspaceApp({ getViews, getActiveView, getActiveFilePath })` — shared `App` stub for workspace leaf/view tests.
  - `makeVaultApp({ vaultName, configDir, enabledPlugins, omitRegistry, communityPluginsJson })` — defaults `configDir` to `'test-config'` (non-`.obsidian`) to prove production code respects `vault.configDir` and satisfy `obsidianmd/hardcoded-config-path`.
  - `makeFakePlugin()` — supports multiple listeners per event name and flushes chained microtasks in `fire(event)`.
  - `getRecordedNotices()` / `resetRecordedNotices()` — strict-typed access to mocked `Notice` calls.
  - `setPlatformMode('desktop' | 'mobile' | 'ios')` — toggles `Platform` flags and `document.body`'s `.is-mobile` class (reset to `'desktop'` in `afterEach`).

### File Placement
Mirror each production module with a sibling `*.test.ts`:
- `src/main.test.ts`, `src/settings.test.ts`, `src/sync-triggers.test.ts`
- `src/wasm/validators.test.ts`, `src/wasm/bridge.test.ts`
- `src/auth/oauth.test.ts`
- `src/ui/{global-status-bar,sync-status-view,log-view,reconcile-view,initial-sync-modal,conflict-marker-navigator,flush-pending,open-file-lock,open-paths}.test.ts`

---

## 5. Boundaries & Live Verification

- Unit tests run pure Go (`go test -race -count=1 ./go/...`) and `happy-dom` Vitest (`npm test`) separately.
- **Opt-in local live suite (`npm run test:live`)**:
  - Configured by `vitest.live.config.ts` (`environment: 'node'`, `fileParallelism: false`), excluded from `npm test` and GitHub CI (and guarded with `assertNotCI()`).
  - `tests/live/obsidian-cli.ts` drives `~/obsidian-test/<vault>` (default `test1`, override via `OBSIDIAN_LIVE_VAULT`; set `OBSIDIAN_LIVE_NO_BUILD=1` to skip rebuilding) via `obsidian-testvault` (which auto-launches Obsidian if closed) and `.agents/skills/obsidian-dev-loop/scripts/deploy.sh`.
  - `tests/live/ui.live.test.ts` verifies plugin load, Go Wasm startup, workspace views, real CodeMirror conflict navigation, and mobile phone (`390×844`) + tablet (`820×1180`) layout.
  - `tests/live/drive-e2e.live.test.ts` runs create → modify → rename → trash + Full Scan end-to-end against `test1`'s signed-in test account inside an isolated `_live-e2e-<ts>` scratch folder (skips cleanly if signed out or paused).
- **Interactive `quit` hook debugging (without closing Obsidian):** in DevTools or via `obsidian-testvault test1 eval`, create `const t = new (app.plugins.plugins['vaultshare'].constructor.prototype ? window.require('obsidian').Tasks : Object)()` (or `new obsidian.Tasks()` inside a plugin/eval context), call `app.workspace.trigger('quit', t)`, and `await t.promise()` — Obsidian stays open so you can inspect **Sync log**, `dev:console`, and `app.loadLocalStorage('vaultshare:prevQuitLogs')` live.
- Ad-hoc interactive debugging and visual screenshots use the `obsidian-dev-loop` skill.
