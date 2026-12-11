# Wasm Bridge & UI Views Design (Agent Spec)

Compact reference for the TypeScript shell (`src/`), Wasm RPC/host bridge (`src/wasm/`, `go/cmd/plugin/`), codegen (`go/cmd/gents/`), and UI.
Human-readable docs live in module TSDoc (`src/**/*.ts`) and package godoc (`go/cmd/plugin/`, `go/settings/`).
Note: `manifest.json` has `minAppVersion: "1.13.0"` and `isDesktopOnly: false` (Pattern 1 `syscall/js` `Await` works on Desktop, Android, iOS).

## 1. Startup, Lifecycle & Mutual Exclusion (`src/main.ts`)

1. `onload()`:
   - Run `isLegacyVaultShareEnabled(app)` (see `src/auth/oauth.ts`). If legacy `vault-share` is enabled, display a persistent
     Notice (`new Notice(msg, 0)`) and abort initialization (remain dormant: no protocol handler, no Vault listeners, no Wasm load).
   - Load settings merged with `DEFAULT_SETTINGS`, register `vault-share-auth` protocol handler, CM6 extensions (`conflictHighlightExtension` and
     `openFileLockExtension`, an empty lock compartment), views (`SyncStatusView`, `LogView`, `ReconcileView`), commands, global indicator, and
     declarative `PluginSettingTab`.
   - Defer Wasm instantiation until `app.workspace.onLayoutReady(...)` so Obsidian startup is never blocked.
2. `onLayoutReady()`:
   - Initialize `GoWasmBridge`, inject `window.__vaultshareHost`, call `bridge.start(settings)` (loads DB, secret token, starts engine).
   - Register `vault` events (`create`, `modify`, `delete`, `rename`), `workspace.on('file-open')`, `document` `visibilitychange`, and
     desktop (`!Platform.isMobile`) `window` `blur` / `focus` (`src/sync-triggers.ts`):
     - On `hidden`: record `hiddenAt = Date.now()`, call `bridge.setVisible(false)` first (never after the flush, so a newer visible
       state is never overwritten), then save dirty open editors (`saveOpenEditors`) before calling `bridge.flushHighPriority()`.
     - On `visible`: compute `longAbsence = hiddenAt > 0 && Date.now() - hiddenAt >= 60_000`, reset `hiddenAt`, and call
       `bridge.setVisible(true, longAbsence)`. Right after `bridge.start`, call `reportVisibility` once because the engine assumes
       visible and a hide during startup reached no engine.
     - On desktop `blur`: start a 1,500 ms settle timer that calls `saveOpenEditors` + `bridge.flushHighPriority()`, cancelled if `focus`,
       `visible`, or unload occurs first.
     - When leaving a file (`workspace.on('active-leaf-change')`, or when `layout-change` sees the previous active file is no longer
       shown): save dirty editors for that file (`saveFileEditors`) and call `bridge.flushPath(leftPath)`.
   - Also register the Drive poll triggers of `sync-engine-design.md` §2 (`src/sync-triggers.ts`), calling
     `bridge.requestPoll(reason)`: `window` `online` (`"online"`), desktop `window` `focus` (`"focus"`), and
     `workspace.on('active-leaf-change')` (`"focus"`). `file-open` needs no extra call: Go triggers a poll from the `"open"` vault event,
     and `visibilitychange` (`visible`) triggers a poll (and optional local scan on `longAbsence`) inside `setVisible`.
     All use `this.registerDomEvent` / `this.registerEvent`, and do nothing until the engine has started (a trigger never starts Wasm).
   - Call `bridge.setOpenPaths(...)` once after `bridge.start`, on every `workspace.on('layout-change')`, and on `workspace.on('file-open')`
     (`src/ui/open-paths.ts`; see the RPC table).
3. `onunload()`:
   - Call `bridge.unload()` (`__vaultshare.shutdown()`), closing IDB, canceling Go goroutines, releasing `js.Func` callbacks, deleting globals.

## 2. Go ↔ TypeScript Bridge Contract

### TS → Go RPC (`window.__vaultshare.invoke(method, payloadJson): Promise<string>`)
Every call returns a JS `Promise` (Go spawns a goroutine via `newJSPromise` in `go/cmd/plugin/main.go`, never blocking the JS thread).
Runtime validators in `src/wasm/validators.ts` narrow parsed JSON without `any`.

| Method | Payload → Result | Notes |
| :--- | :--- | :--- |
| `start` | `PluginSettings` → `GlobalStatusEvent` | Loads IDB + refresh token; runs startup stat diff; starts engine/poller. |
| `updateSettings` | `PluginSettings` → `{}` | Reconfigures timers, `MaxPendingRequests`, `SyncResolution` live. |
| `setRefreshToken` | `{token}` → `GlobalStatusEvent` | Stores in `SecretStorage`, clears `NeedsLogin`, triggers immediate sync. |
| `logout` | `{}` → `GlobalStatusEvent` | Clears local SecretStorage secret (no Google `/revoke`), enters `NeedsLogin`. |
| `onVaultEvent` | `VaultEventPayload` → `{}` | `kind`: `"open"\|"create"\|"modify"\|"delete"\|"rename"`. |
| `flushHighPriority` | `{}` → `{drained: bool, driveCheck: ""}` | Drains the `eventCh` barrier, cancels local debounces, and waits for High-pri queue + in-flight High. Used on hide and desktop blur (after TS saves open editors). |
| `flushPath` | `{path}` → `{}` | Drains the `eventCh` barrier, fires `path`'s active local debounce (if any), and waits until `path` is idle (not queued or in flight). Used when leaving a file (`active-leaf-change` / closing the active tab). |
| `flushAndPoll` | `{}` → `{drained: bool, driveCheck: string}` | **Flush pending sync** (command, pending-work indicator, Sync status page; `src/ui/flush-pending.ts`): like `flushHighPriority`, but first asks for a `changes.list` poll and waits for that poll to finish, so what it found is drained too. The poll goes ahead of a due Full Scan; if a scan is already running it isn't waited for (`driveCheck: "deferred"`, the poll runs after the scan) and only local work is flushed. `driveCheck` is `DRIVE_CHECK.done`, `failed` (Drive unreachable) or `deferred` (generated from Go's `settings.DriveCheck*`). TS saves open editors first; when the engine isn't running, paused or signed out it only shows a notice saying why; otherwise one notice for a failed check, undrained work or a deferred check, none on success. Go: `Engine.FlushAndPoll`. |
| `setVisible` | `{visible, longAbsence?}` → `{}` | Window visibility: while hidden no timer polls run; `true` calls `ReturnToForeground(ctx, longAbsence)` (polls immediately, and when `longAbsence` is true, also runs `StartupLocalDiff` and closes the drain gate). Go: `Engine.SetVisible` / `Engine.ReturnToForeground`. |
| `requestPoll` | `{reason}` → `{}` | `reason`: `"visible"\|"online"\|"focus"`. Asks the coordinator for a `changes.list` poll and returns at once; Go coalesces bursts and ignores it while paused or `NeedsLogin`. `"visible"` also restarts the poll timer, which stops while hidden. |
| `pause` / `resume` | `{}` → `GlobalStatusEvent` | Persists `engineState.Paused`; pauses/resumes workers and Full Scan. |
| `startFullScan` | `{}` → `{}` | Manually triggers Full Scan walker (`PriorityBulk`). |
| `getStatusSnapshot` | `{}` → `SyncStatusSnapshot` | O(1) read from Go memory; polled by `SyncStatusView` only while open. |
| `setOpenPaths` | `{paths, active}` → `{}` | Replaces Go's `openPaths` set in one call (never one call per path): all currently shown view paths and the active file (`src/ui/open-paths.ts`). |
| `getLogs` / `setLogStream` | `{minSeverity}` / `{enabled}` | Hydrates ring buffer on `LogView` open; toggles live `logEntry` pushes. |
| `listConflicts` | `{}` → `ConflictItem[]` | Lists all flagged `markers`, `versions`, and `missing` files. `mergeable` (set by Go: a text file in a `versions` or `missing` conflict, with a live Drive copy and at least two live versions in all) says whether to offer `merge`. |
| `getConflictContent` | `{path, source, fileId?}` → `{text?, binary?, mime, size}` | Lazy preview for non-modal `ReconcileView`. |
| `resolveVersionConflict` | `{path, winner, driveFileId?}` → `{}` | `winner` is `local`, `drive`, `merge` (text only; merges the local file with every live Drive copy) or `delete`: keeps the chosen version, merges, or deletes everywhere (see sync-engine-design.md, Manual Resolution). `ReconcileView` offers `merge` when `ConflictItem.mergeable`. On an error the conflict stays listed. A failed `drive` may already have restored the Drive version from the trash; a failed `delete` may have trashed some Drive copies but leaves the local file when a Drive trash fails. |
| `clearMarkerConflict` | `{path}` → `{}` | Verifies no conflict markers remain and clears `Conflict` flag. |

### Go → TS Single-Root Host (`window.__vaultshareHost`)
Injected once before `bridge.start(...)` (zero per-API JSON fat thunks):
- `app`: `this.app` (Go accesses `app.secretStorage`, `app.vault`, `.trash` listing via opaque `js.Value` + `awaitPromise`; `WriteText` uses
  `vault.modify`/`create` for text notes, `WriteBytes` uses `vault.modifyBinary`/`createBinary` with freshly allocated `ArrayBuffer`
  `byteOffset === 0` via `js.CopyBytesToJS`/`Go`, and `Rename` uses `vault.rename` to avoid cross-note wikilink rewrites).
- `obsidian`: `{ Notice, requestUrl }` (used by `roundtripper.go` and persistent Notices `new Notice(msg, 0)`).
- `withOpenFileLock(path: string, fn: () => Promise<void>): Promise<void>`: acquires open-file UI lock only if `path` is open in a view.
- `emitEvent(kind: string, jsonPayload: string): void`: routes `globalStatus`, `logEntry`, and `notice` to Obsidian `Events` / `Notice`.

### Codegen (`go/cmd/gents/main.go` → `src/settings.generated.ts`)
Extend `gents` (currently primitive-only) in Milestone 1 to emit recursive structs, slices, pointers (`omitempty` → `?:`), and maps for
`PluginSettings`, `SyncStatusSnapshot`, `GlobalStatusEvent`, `LogEntry`, `ConflictItem`, `DEFAULT_SETTINGS`, and `SETTINGS_LIMITS` (the
numeric bounds `NormalizeSettings` enforces, used as the settings controls' min/max). Never hand-edit generated TS.

## 3. Open-File Locking Overlay (`src/ui/open-file-lock.ts`)

1. Go completes all Drive downloads/revision fetches **before** calling `host.withOpenFileLock(path, fn)`.
2. TS collects **all** open leaves (`app.workspace.getLeavesOfType('markdown')` plus matching `TextFileView`s for split panes) matching
   `file.path === path`:
   - If none open: invoke `await fn()` immediately with zero UI overhead.
   - If open: **first** lock the editor (`lockEditorEffect(true)`: at `Prec.highest`, `EditorView.editable.of(false)`,
     `EditorView.contentAttributes.of({contenteditable: 'false'})` and `EditorState.readOnly.of(true)`; `editable` alone isn't enough,
     because Obsidian's editor sets `contenteditable: "true"` through `contentAttributes`, which overrides it) and attach `"Synchronizing..."` overlay
     (`pointer-events: all`, spinner + label) on every matching leaf's `containerEl`, **then** call `await view.save()` on each so Obsidian's
     2 s `requestSave` buffer flushes before Go reads (keystrokes during the lock are blocked, not buffered).
3. Suppress local `modify` echoes during the lock, run `await fn()` (`WriteText`/`WriteBytes`), then empty the lock compartment
   (`lockEditorEffect(false)`) and remove overlays in `finally`. A locked editor can't hold focus (the browser drops it to the page
   body), so the last release puts focus back into the editor when its view is the active one and focus is on the body or still
   inside the view; focus the user moved elsewhere is left alone.
4. **Early lock (1b)**: step 1 has one exception. When `popJob` pops the active file from `PriorityInteractive` and it is in
   `pendingRemote`, Go marks `EarlyLock` and calls `withOpenFileLock` *before* the download completes; `fn` waits for the sync or for
   `openLockTimeoutMs` (`sync-engine-design.md` §7). The
   timeout lives in Go, so `fn` always returns and the overlay is always removed. Go's usual late lock then runs *inside* the early
   one, so `OpenFileLocker` counts holders per path. Every holder locks (and flushes) only the leaves showing the path that aren't
   locked yet, such as a split opened during the lock; it never saves an already locked leaf again, since that leaf's buffer may be
   older than a file Go just wrote; and it waits for every flush in progress before running. The last holder to finish restores
   editability and removes the overlays.

## 4. Global Conflict Indicator (`src/ui/global-status-bar.ts`)

- **Placement**: Single `addStatusBarItem()` on desktop; when `Platform.isMobile`, rendered as a persistent floating pill (`vaultshare-mobile-pill`, positioned above the phone navbar on `.is-phone` and bottom-right on tablet, removed on `onunload`) in addition to the mobile ribbon menu actions (since modern Obsidian Mobile hides the left `.side-dock-ribbon`).
- **Three-part layout**:
  - **Engine icon (left)**: shows **paused**, **running**, or **needs login** (Full Scan omitted to keep it clean). Click opens/focuses
    `SyncStatusView` (or Settings login when `NeedsLogin`).
  - **Pending work (middle; on mobile its own ribbon icon)**: `GlobalStatusEvent.pendingWork`, the number of files with event-driven
    Drive work pending (edits in the hold-down, deletes awaiting rename matching, queued or running tasks other than Full Scan), shown
    as a count; also active during the startup catch-up (`catchingUp`, reported only while sync can run: not when paused, signed out or
    offline). A running task counts once by its target path, however many paths it locks. Faint when idle: safe to close Obsidian. While paused the count
    shows as usual. Click runs **Flush pending sync** (`flushAndPoll`). Rewrite plan P8.4.
  - **Conflict badge (right, hidden when `conflictsTotal === 0`)**: high-contrast pill `⚠ <N>`. Click runs `Reconcile conflicts`.
- **Freshness**: Driven by `GlobalStatusEvent`, which Go re-checks after every coordinator message and pushes when it changed, plus the
  1-minute Go heartbeat. The pending-work count walks every queued path, so it is recomputed at most every 250 ms (and with any other
  status change); the other fields go out at once.

## 5. Workspace Views (`ItemView` in `src/ui/`)

### `SyncStatusView` (`src/ui/sync-status-view.ts`)
- **Layout**: Settings-matched typography (`--font-interface`, `--font-ui-medium`, `--font-ui-small`, `--background-secondary` cards), with
  each action button placed at the top right of its card: **Pause / Resume / Log in** (Engine), **Scan now** (Full scan), **Flush and sync
  now** (Queues and latency — cancels local debounces, calls `flushHighPriority()`, displays `"Synced — safe to switch"` confirmation), and
  **Reconcile (N)** (Conflicts, when `total > 0`).
- **Live updates**: Subscribes to `globalStatus` events and polls `bridge.getStatusSnapshot()` every 2 s via `registerInterval` (stops in
  `onClose()`), updating values and progress in place without a **Refresh** button or DOM rebuilds.
- **Displays**: Full Scan status + progress bar + `files/s`; High & Bulk queue counts + In-flight count; High-pri latency (`EWMA`, `Last`,
  `Max` tooltip); session resolution counters; conflict counts by kind (`Markers`, `Versions`, `Missing`).

### `LogView` (`src/ui/log-view.ts`)
- Ported from `../vault-share` log UI + severity filter (`DEBUG` / `INFO` / `WARNING` / `ERROR`), **Clear**, and synced **Pause / Resume**.
- `onOpen()` fetches ring buffer via `getLogs` and enables `setLogStream(true)`; `onClose()` disables `setLogStream(false)`.

### `ReconcileView` & Editor Marker Extension (`src/ui/reconcile-view.ts`, `src/ui/conflict-marker-navigator.ts`)
- **Primary command (`Reconcile conflicts`)**: Opens/focuses a **non-modal** main-panel tab (`workspace.getLeaf('tab')`) stepping through
  flagged conflicts (`Conflict 1 of N`, `Previous`, `Next`, `Skip`).
- **Multi-version / missing conflicts**: Lists candidate versions (`Local` vs. `Drive`, `DriveFileID` for duplicates, `ModifiedTime`, `Size`,
  trashed/missing flag), non-modal **Preview** (lazy-fetched via `getConflictContent`), and **Keep local** / **Keep Drive** per candidate (no
  rename control). Below the candidates: **Merge all versions** when `ConflictItem.mergeable`, and **Delete everywhere**. Leaving the item
  (**Next**, **Skip**, closing the tab) defers it: it stays listed.
- **Text marker conflicts**: For `.md` notes, opens in an editor tab and jumps to the first marker via `Next conflict marker`. For non-`.md`
  text files (which Obsidian does not open natively in `MarkdownView`), `ReconcileView` renders an inline segment chooser for plain markers.
- **CM6 extension** (ported from `../vault-share/src/ui/conflict-marker-navigator.ts`): Highlights conflict regions and floats a CM6 panel (top
  on desktop, bottom on mobile) with per-segment buttons (`base`, `A1`, `A2`, ..., `Next`, `Prev`). Commands: **Reconcile conflicts**,
  **Next conflict marker**, **Previous conflict marker**.

## 6. Declarative Settings Tab (`src/settings.ts`)

Path A (`minAppVersion: "1.13.0"`): implement `getSettingDefinitions()` only (no `display()`). Sentence case on all UI strings.
- **Drive**:
  - Auth status + **Log in** / **Log out** button (`render`); visible `drive.file` limitation note.
  - `syncRootFolder` (default sanitized vault name → `My Drive/VaultShare/<syncRootFolder>`; changing resets local sync history after confirmation).
  - **Trash safety check**: visible warning notice row when Obsidian's trash setting is not `.trash`. Because `Vault.getConfig` and `trashOption` are not public in `obsidian.d.ts`, defensively read `${app.vault.configDir}/app.json` via `vault.adapter.read` (treating missing `trashOption` as system trash).
  - `maxPendingRequests` slider (`SETTINGS_LIMITS`).
- **Sync conflict handling** (*When both local and Drive file have changed since last sync*):
  - **Merge text files** toggle: controls `'merge'` first in `syncResolution` and keeps `disableTextMerge` in sync.
  - **Non-text conflict handling** dropdown: `None (manual only)`, `Keep newest`, `Keep oldest`, `Keep local`, or `Keep Drive` (single fallback rule in `syncResolution` before `'manual'`, used for non-text files or when text merge is disabled).
  - **Manual resolution** read-only row (`Always enabled` badge) reminding the user unresolved conflicts always go to **Reconcile conflicts**.
- **Timers**: `localDebounceMs`, `localMaxWaitMs`, `openLockTimeoutMs`, `quitFlushTimeoutMs`, `drivePollActiveMs`, `drivePollIdleMs`, `fullScanMinSpacingMin`, `fullScanIntervalMin`. Bounds come from `SETTINGS_LIMITS`. Declarative definitions only: `minAppVersion` is 1.13.0, so there is no `display()` fallback.
  - `openLockTimeoutMs` (**Open file wait limit**; default 5000, `0` = never make the user wait, max 60000): the
    longest the **Synchronizing...** overlay holds a newly opened file while a known Drive change is fetched.
  - `quitFlushTimeoutMs` (**Quit flush timeout**; default 5000, `0` = skip flushing on quit, max 60000): max time `workspace.on('quit', tasks)`
    waits to save open editors, poll `changes.list`, and flush high-priority work (`flushAndPoll(timeoutMs)`). In `finally`, captures the
    last 5 s of `LogEntry` records (plus any timeout/error entry) into vault `localStorage` (`vaultshare:prevQuitLogs`); on the next
    `start()`, the engine replays them into the fresh log, writes `Welcome to VaultShare v<version>`, and continues initializing.
  - `fullScanMinSpacingMin` (**Minimum time between full scans**; default 10 minutes, capped at
    `fullScanIntervalMin`, and the control's `validate` rejects a larger value): automatic Full Scans start at least this far apart,
    across sessions too; **Scan now** isn't held back.
  - No other new setting: `drivePollActiveMs` caps the timer interval while the user is editing and `drivePollIdleMs` otherwise;
    polls that find other devices' changes speed the timer up to a fixed 5 s, and empty ones slow it again (sync-engine-design.md §2,
    Cadence). Event-triggered polls and the fast interval are not configurable.
- **Logging**: `logMinSeverity` dropdown, `logHorizon` number (`SETTINGS_LIMITS`).
- **Initial synchronization**: **Reset sync history** two-click destructive button (`clearAllState()`). **Pause**, **Resume**, and **Scan now** live on **Sync status** rather than Settings.
- **Sync status view**: also shows the startup catch-up (local diff plus first drain): its last and longest duration, or that it is
  running (`SyncStatusSnapshot.startupCatchUp`; done 2026-12-02), and the Drive check interval in use
  (`SyncStatusSnapshot.pollIntervalMs`; rewrite plan P8.5).
- Mutating settings calls `saveSettings()` + `bridge.updateSettings(settings)`.

## 7. Testing (`npm test` via Vitest + `npm run build && npm run lint`)

- **`src/wasm/validators.test.ts` & `bridge.test.ts`**: Mocked `__vaultshare` validating all RPC payloads, `NeedsLogin` / `GlobalStatusEvent`,
  and clean `unload()`.
- **`src/auth/oauth.test.ts`**: State CSRF verification, protocol callback, `isLegacyVaultShareEnabled`.
- **`src/ui/` tests**: `OpenFileLock` (non-open fast path, open-file CM6 `editable=false` + overlay cleanup on error), `GlobalStatusBar`,
  `ConflictMarkerNavigator` (backtick + plain markers), and `SyncStatusView` (countdown refresh stops on `onClose`).
