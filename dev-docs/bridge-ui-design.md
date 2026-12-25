# Wasm Bridge & UI Views Design (Agent Spec)

Compact reference for the TypeScript shell (`src/`), Wasm RPC/host bridge (`src/wasm/`, `go/cmd/plugin/`), codegen (`go/cmd/gents/`), and UI.
Human-readable docs live in module TSDoc (`src/**/*.ts`) and package godoc (`go/cmd/plugin/`, `go/settings/`).
Note: `manifest.json` has `minAppVersion: "1.13.0"` and `isDesktopOnly: false` (Pattern 1 `syscall/js` `Await` works on Desktop, Android, iOS).

## 1. Startup, Lifecycle & Mutual Exclusion (`src/main.ts`)

1. `onload()`:
   - Run `isLegacyVaultShareEnabled(app)` (see `src/auth/oauth.ts`). If legacy `vault-share` is enabled, display a persistent
     Notice (`new Notice(msg, 0)`) and abort initialization (remain dormant: no protocol handler, no Vault listeners, no Wasm load).
   - Load settings merged with `DEFAULT_SETTINGS`, register `vaultshare-auth` protocol handler (`OAUTH_PROTOCOL_ACTION`), CM6 extensions (`conflictHighlightExtension` and
     `openFileLockExtension`, an empty lock compartment), views (`SyncStatusView`, `LogView`, `ReconcileView`), commands, global indicator, and
     declarative `PluginSettingTab`.
   - Defer Wasm instantiation until `app.workspace.onLayoutReady(...)` so Obsidian startup is never blocked; track `unloaded` and `engineStarted` flags so async startup/unload races never register watchers or invoke RPCs on a torn-down bridge.
2. `onLayoutReady()`:
   - Initialize `GoWasmBridge`, inject `window.__vaultshareHost`, call `bridge.start(settings)` (loads DB, secret token, starts engine), set `engineStarted = true`, apply status, and call `bridge.notifyGlobalStatus(status)` so already-mounted restored views (`LogView`, `SyncStatusView`, `ReconcileView`) connect immediately.
   - Register `vault` events (`create`, `modify` — suppressed while `locker.isLocked(file.path)` —, `delete`, `rename`), `workspace.on('file-open')`, `document` `visibilitychange`, and
     desktop (`!Platform.isMobile`) `window` `blur` / `focus` (`src/sync-triggers.ts`):
     - On `hidden`: record `hiddenAt = Date.now()`, call `bridge.setVisible(false)` first (never after the flush, so a newer visible
       state is never overwritten), then save dirty open editors (`saveOpenEditors`) before calling `bridge.flushPending({ poll: false })`.
     - On `visible`: compute `longAbsence = hiddenAt > 0 && Date.now() - hiddenAt >= 300_000` (5 min), reset `hiddenAt`, and call
       `bridge.setVisible(true, longAbsence)` (flushes buffered local edits and wakes failed retries; writes presence and requests a poll). Right after `bridge.start`, call `reportVisibility` once because the engine starts
       hidden until `reportVisibility` authoritatively reports the actual window visibility.
     - On desktop `blur`: start a 10 s settle timer that calls `saveOpenEditors` + `bridge.flushPending({ poll: false })`, cancelled if `focus`,
       `visible`, or unload occurs first (Option B: flushes dirty edits without clearing presence while the window remains visible).
     - On `quit`: save open editors and run bounded `flushPending({ poll: true, timeoutMs })`, clearing this device's Drive presence entry (`nil`) within `quitFlushTimeoutSec`.
     - Passive user-activity listeners (`pointerdown`, `keydown`, `wheel`, `touchstart`, `pointermove`, throttled 5–10 s in JS) drive `bridge.setUserActive(false)` after `5 min` without input and `bridge.setUserActive(true)` immediately on input.
     - On `file-open`, `active-leaf-change`, or `layout-change` (when leaving/closing an active file): save dirty editors for the previous file (`saveFileEditors`), push `setOpenPaths(...)`, and call a single RPC `bridge.triggerEventSync({ reason: 'open', path })` (on `file-open`) or `bridge.triggerEventSync({ reason: 'focus' })` (on `active-leaf-change` / `layout-change`).
   - Also register `window` `online` and desktop `window` `focus` (`src/sync-triggers.ts`), calling `bridge.triggerEventSync({ reason: 'online' | 'focus' })`.
     All use `this.registerDomEvent` / `this.registerEvent`, and do nothing until the engine has started (a trigger never starts Wasm).
   - Call `bridge.setOpenPaths(...)` once after `bridge.start`, on every `workspace.on('layout-change')`, on `workspace.on('active-leaf-change')`, and on `workspace.on('file-open')`
     (`src/ui/open-paths.ts`, filtering to currently visible leaves via `view.containerEl.isShown()`, active first; see the RPC table).
3. `onunload()`:
   - Set `unloaded = true`, `engineStarted = false`, call `locker.unlockAll()` to remove any active overlays/input blockers and unlock CM6 compartments, close any open `InitialSyncModal`, and call `bridge.unload()` (`__vaultshare.shutdown()`), closing IDB, canceling Go goroutines, releasing `js.Func` callbacks, and deleting globals.

## 2. Go ↔ TypeScript Bridge Contract

### TS → Go RPC (`window.__vaultshare.invoke(method, payloadJson): Promise<string>`)
Every call returns a JS `Promise` (Go spawns a goroutine via `newJSPromise` in `go/cmd/plugin/main.go`, never blocking the JS thread).
Runtime validators in `src/wasm/validators.ts` narrow parsed JSON without `any`.

| Method | Payload → Result | Notes |
| :--- | :--- | :--- |
| `start` | `PluginSettings & { prevQuitLogs?, pluginVersion? }` → `GlobalStatusEvent` | Loads IDB + refresh token; runs startup stat diff (when `session.State == "done"`); starts engine/poller. |
| `updateSettings` | `PluginSettings` → `GlobalStatusEvent` | Reconfigures timers, `MaxConcurrentWorkers` (and HTTP cap `MaxHTTPRequests`), `SyncResolution` live. |
| `setRefreshToken` | `{token}` → `GlobalStatusEvent` | Stores in `SecretStorage`, clears `NeedsLogin`, triggers immediate sync. |
| `logout` | `{}` → `GlobalStatusEvent` | Clears local SecretStorage secret (no Google `/revoke`), enters `NeedsLogin`. |
| `clearAllState` | `{}` → `GlobalStatusEvent` | Halts workers under epoch barrier, clears sync state via `ClearAll` (retaining `driveAccount`, setting `session = {State: "pending", ForcePrompt: true}`), and restarts in `awaitingInitialSync` state so the Initial Sync modal opens. |
| `onVaultEvent` | `VaultEventPayload` → `{}` | `kind`: `"create"\|"modify"\|"delete"\|"rename"` (filesystem mutations only). |
| `triggerEventSync` | `{reason, path?}` → `{}` | `reason`: `"open"\|"focus"\|"online"`. Drains `eventCh`, flushes all `dirtyLocal`/debounced paths to `PriorityHigh`, and requests a coalesced `changes.list` poll (`minPollSpacing = 5 s`), returning at once. Optional `path` on `"open"` prioritizes an untouched file at `PriorityInteractive` during `session.State == "running"` (with `EarlyLock` for `"merge"` / `"preferDrive"`). |
| `flushPending` | `{poll, timeoutMs?}` → `{drained: bool, driveCheck: string}` | Drains `eventCh`, flushes all `dirtyLocal`/debounces/held deletes, and blocks until `PriorityHigh` drains (bounded by `timeoutMs` when set). `poll: false` is used on `hidden` and desktop `blur` (`driveCheck: ""`). `poll: true` is **Sync changes** (command, **Sync** indicator, `quit`): requests a `changes.list` poll first and waits for it (or returns `driveCheck: "deferred"` behind a running Full Scan, flushing local work only). TS saves open editors first; when paused, signed out, or `awaitingInitialSync`, a notice explains why; otherwise one notice on failed check, undrained work, or deferred check, none on success. Go: `Engine.FlushPending`. |
| `setVisible` | `{visible, longAbsence?}` → `{}` | Window visibility: while hidden no timer polls run and own Drive presence is cleared; `true` calls `ReturnToForeground(ctx, longAbsence)` (flushes buffered local edits + wakes retries, writes presence + polls immediately, and when `longAbsence` is true and `session.State == "done"`, also runs `StartupLocalDiff` and closes the drain gate). Go: `Engine.SetVisible` / `Engine.ReturnToForeground`. |
| `setUserActive` | `{active}` → `{}` | User input activity (`true` immediately on pointer/key/wheel/touch input after idle; `false` after `5 min` without input). `false` clears Drive presence and stops timer polling; `true` writes presence and polls immediately. Go: `Engine.SetUserActive`. |
| `getInitialSyncSummary` | `{}` → `InitialSyncSummary` | Returns qualitative local status (`"empty"\|"populated"`) and progressive Drive status (`"scanning"\|"notCreated"\|"empty"\|"populated"`), starting/polling the bounded BFS Drive probe up to its cap. |
| `confirmInitialSync` | `{policy, deleteUnmatched}` → `GlobalStatusEvent` | Persists `SessionMeta` (`"merge"\|"preferDrive"\|"preferLocal"`, `DeleteUnmatched`, `StartedAtMs`), ensures sync root, captures `GetStartPageToken()`, clears `awaitingInitialSync`, and starts initial Full Scan (or finishes immediately if both sides are empty under `"merge"`). |
| `resolveInitialDeleteGuard` | `{confirmDelete}` → `GlobalStatusEvent` | Resolves `pendingInitialDeletes` (`>20` unmatched files): `true` sets `DeleteUnmatchedConfirmed` and resumes trashing them; `false` clears `DeleteUnmatched` and resumes syncing them normally. |
| `pause` / `resume` | `{}` → `GlobalStatusEvent` | Persists `engineState.Paused`; pauses/resumes workers and Full Scan. |
| `startFullScan` | `{}` → `{}` | Manually triggers Full Scan walker (`PriorityBulk`). |
| `getStatusSnapshot` | `{}` → `SyncStatusSnapshot` | O(1) read from Go memory; polled by `SyncStatusView` only while open. |
| `setOpenPaths` | `{paths, active}` → `{}` | Replaces Go's `openPaths` set in one call (never one call per path): currently visible view paths (`view.containerEl.isShown()`, active first) and the active file (`src/ui/open-paths.ts`). |
| `getLogs` / `setLogStream` | `{minSeverity}` / `{enabled}` | Hydrates ring buffer on `LogView` open; toggles live `logEntry` pushes. |
| `listConflicts` | `{}` → `ConflictItem[]` | Lists all flagged `markers`, `versions`, and `missing` files. `mergeable` (set by Go: a text file in a `versions` or `missing` conflict, with a live Drive copy and at least two live versions in all) says whether to offer `merge`. |
| `getConflictContent` | `{path, source, fileId?}` → `{text?, isBinary, mimeType, size}` | Lazy preview for non-modal `ReconcileView`. |
| `resolveVersionConflict` | `{path, winner, driveFileId?}` → `{}` | `winner` is `local`, `drive`, `merge` (text only; merges the local file with every live Drive copy) or `delete`: keeps the chosen version, merges, or deletes everywhere (see sync-engine-design.md, Manual Resolution). `ReconcileView` offers `merge` when `ConflictItem.mergeable`. On an error the conflict stays listed. A failed `drive` may already have restored the Drive version from the trash; a failed `delete` may have trashed some Drive copies but leaves the local file when a Drive trash fails. |
| `clearMarkerConflict` | `{path}` → `{}` | Verifies no conflict markers remain and clears `Conflict` flag. |

### Go → TS Single-Root Host (`window.__vaultshareHost`)
Injected once before `bridge.start(...)` (zero per-API JSON fat thunks):
- `app`: `this.app` (Go accesses `app.secretStorage`, `app.vault`, `app.fileManager.trashFile`, `.trash` listing, and `loadLocalStorage`/`saveLocalStorage` via opaque `js.Value` + `awaitPromise`; `WriteText` uses
  `vault.modify`/`create` + `adapter.stat` refresh for text notes, `WriteBytes` uses `vault.modifyBinary`/`createBinary` + `adapter.stat` with freshly allocated `ArrayBuffer`
  `byteOffset === 0` via `js.CopyBytesToJS`/`Go`, and `Rename` uses `vault.rename` to avoid cross-note wikilink rewrites).
- `obsidian`: `{ Notice, requestUrl }` (used by `roundtripper.go` — sets top-level `contentType` and `Content-Length: 0` on empty `PUT` — and persistent Notices `new Notice(msg, 0)`).
- `withOpenFileLock(path: string, fn: () => Promise<void>): Promise<void>`: acquires open-file UI lock only if `path` is open in a view (Go awaits lock promise settlement before releasing callbacks).
- `emitEvent(kind: string, jsonPayload: string): void`: wrapped in `try/catch` so TS errors never panic Go Wasm; routes `globalStatus`, `logEntry`, and `notice` to typed `GoWasmBridge.on(...)` listeners / `Notice`. `GoWasmBridge.notifyGlobalStatus(ev)` triggers `globalStatus` listeners safely from TS (e.g., on startup once `engineStarted = true`).
- Wasm packaging & lifecycle (`src/wasm/bridge.ts`): `build/plugin.wasm.gz` is bundled and inflated lazily via `DecompressionStream('gzip')`; `unload()` aborts in-flight `init()` cleanly and unexpected `go.run()` exits reset `readyPromise` and show a persistent Notice.

### Codegen (`go/cmd/gents/main.go` → `src/settings.generated.ts`)
`gents` emits recursive structs, slices, pointers (`omitempty` → `?:`), and maps for
`PluginSettings`, `SyncStatusSnapshot` (including `accountCheckPending`, `failingPaths`), `GlobalStatusEvent` (including `fullScanActive`), `LogEntry`, `ConflictItem`, `DEFAULT_SETTINGS`, and `SETTINGS_LIMITS` (the
numeric bounds `NormalizeSettings` enforces, used as the settings controls' min/max). Never hand-edit generated TS.

## 3. Open-File Locking Overlay (`src/ui/open-file-lock.ts`)

1. Go completes all Drive downloads/revision fetches **before** calling `host.withOpenFileLock(path, fn)`.
2. TS exposes `locker.isLocked(path)` (used by `VaultSharePlugin` to suppress `vault.on('modify')` echoes from `view.save()`) and collects **all** open leaves (`app.workspace.getLeavesOfType('markdown')` plus matching `TextFileView`s for split panes) matching
   `file.path === path`:
   - If none open: invoke `await fn()` immediately with zero UI overhead.
   - If open: **first** lock the editor (`lockEditorEffect(true)`: at `Prec.highest`, `EditorView.editable.of(false)`,
     `EditorView.contentAttributes.of({contenteditable: 'false'})`, and `EditorState.readOnly.of(true)`; `editable` alone isn't enough,
     because Obsidian's editor sets `contenteditable: "true"` through `contentAttributes`, which overrides it), attach capturing DOM input blockers (`keydown`, `keypress`, `keyup`, `beforeinput`, `input`, `paste`, `drop` with `preventDefault()` + `stopPropagation()`) on each leaf's `containerEl`, and attach `"Synchronizing..."` overlay
     (`pointer-events: all`, spinner + label) on every matching leaf's `containerEl`, **then** call `await view.save()` on each so Obsidian's
     2 s `requestSave` buffer flushes before Go reads (keystrokes during the lock are blocked, not buffered).
3. Suppress local `modify` echoes during the lock, run `await fn()` (`WriteText`/`WriteBytes`), then clean up each handle in `finally` (each step—listener removal, `overlayEl.remove()`, `lockEditorEffect(false)`, and `restoreFocus`—wrapped in `try/catch` so one failing leaf never blocks unlocking siblings). `unlockAll()` tears down all active locks on `onunload()`. A locked editor can't hold focus (the browser drops it to the page
   body), so the last release puts focus back into the editor when its view is the active one and focus is on the body or still
   inside the view; focus the user moved elsewhere is left alone.
4. **Early lock (1b)**: step 1 has one exception. When `popJob` pops the active file from `PriorityInteractive` and it is in
   `pendingRemote`, Go marks `EarlyLock` and calls `withOpenFileLock` *before* the download completes; `fn` waits for the sync or for
   `openLockTimeoutSec` (`sync-engine-design.md` §7). The
   timeout lives in Go, so `fn` always returns and the overlay is always removed. Go's usual late lock then runs *inside* the early
   one, so `OpenFileLocker` counts holders per path. Every holder locks (and flushes) only the leaves showing the path that aren't
   locked yet, such as a split opened during the lock; it never saves an already locked leaf again, since that leaf's buffer may be
   older than a file Go just wrote; and it waits for every flush in progress before running. The last holder to finish restores
   editability and removes the overlays.

## 4. Global Conflict Indicator (`src/ui/global-status-bar.ts`)

- **Placement**: Single `addStatusBarItem()` on desktop; when `Platform.isMobile`, rendered as a persistent floating pill (`vaultshare-mobile-pill`, positioned above the phone navbar on `.is-phone` and bottom-right on tablet, removed on `onunload`) in addition to the mobile ribbon menu actions (since modern Obsidian Mobile hides the left `.side-dock-ribbon`). All status bar and mobile pill button listeners use `plugin.registerDomEvent`.
- **Three-part layout**:
  - **Engine icon (left)**: shows **paused**, **running** (plus `.is-scanning` and a `"Scan"` badge with `'VaultShare: syncing (full scan in progress)'` label when `ev.fullScanActive` is true), **needs login**, or **setup required** (`awaitingInitialSync`). Click opens/focuses `SyncStatusView` (or Settings login when `NeedsLogin`, or Initial Sync modal when `awaitingInitialSync`). On the mobile status ribbon icon, `'alert-triangle'` is shown only when `!ev.needsLogin && !ev.awaitingInitialSync && ev.conflictsTotal > 0` (matching click priority).
  - **Sync (middle; on mobile its own ribbon icon)**: icon + `"Sync"` label (+ count when `pendingWork > 0`) on desktop status bar and mobile floating pill; compact icon on mobile ribbon with count shown in tooltip on hover (`"Sync"` / `"Sync (N pending)"`). **Always normal text color (`--text-normal`)** — never faint (`--text-faint`) or idle-dimmed, so the user always knows they can click to sync. Counts `GlobalStatusEvent.pendingWork` (`dirtyLocal`, debounces, deletes awaiting rename matching, queued or running tasks other than Full Scan) and reflects `catchingUp` during startup catch-up. Click opens the Initial Sync modal if `awaitingInitialSync`, otherwise runs **Sync changes** (`saveOpenEditors` + `flushPending({ poll: true })`).
  - **Conflict badge (right, hidden when `conflictsTotal === 0`)**: high-contrast pill `⚠ <N>`. Click runs `Reconcile conflicts`.
- **Freshness**: Driven by `GlobalStatusEvent`, which Go re-checks after every coordinator message and pushes when it changed, plus the
  1-minute Go heartbeat. The pending-work count walks every queued path, so it is recomputed at most every 250 ms (and with any other
  status change); the other fields go out at once.

## 5. Workspace Views (`ItemView` in `src/ui/`) & Initial Sync Modal

All three workspace views (**Sync status**, **Sync log**, and **Reconcile conflicts**) register early in `onload()` (before `loadSettings()`) and use a single-instance serialized `activateView()` helper: it checks `getLeavesOfType()` and falls back to `iterateAllLeaves()` matching `getViewState().type` (reusing deferred/unloaded placeholder or popout leaves rather than opening duplicates), calls `revealLeaf()` + `setActiveLeaf(leaf, { focus: true })`, and coalesces concurrent open calls for the same view type.

### Initial Sync Modal (`src/ui/initial-sync-modal.ts`)
- Opens automatically when `GlobalStatusEvent.awaitingInitialSync` transitions to `true` (and on demand via **Sync** / engine indicator click, `SyncStatusView`, or the **Reset sync history and run initial sync** command).
- Displays qualitative status for both stores (`Empty` / `Populated` for Local immediately; `Scanning…` → `Not created yet` / `Empty` / `Populated` for Drive via `getInitialSyncSummary` polling while open, bounded up to a cap).
- Policy choices: **Merge local and Drive**, **Prefer Drive** (with `Keep local-only files` / `Move local-only files to trash`), and **Prefer local** (with `Keep Drive-only files` / `Move Drive-only files to trash`).
- **Start sync** is enabled immediately (clicking cancels any ongoing Drive inventory scan and calls `confirmInitialSync`); **Cancel** leaves sync on hold (`awaitingInitialSync: true`).

### `SyncStatusView` (`src/ui/sync-status-view.ts`)
- **Layout**: Settings-matched typography (`--font-interface`, `--font-ui-medium`, `--font-ui-small`, `--background-secondary` cards). Cards appear in order: **Engine**, **Backlog and latency** (no **Flush and sync now** button; flushing lives on the **Sync** indicator and command), **Peer Devices**, **Conflicts**, **Repeated sync failures** (hidden when `failingPaths` is empty), **Session resolutions**, and **Full scan** (at the bottom). Each action button sits at the top right of its card: **Pause / Resume / Log in / Choose initial sync** (Engine), **Reconcile (N)** (Conflicts, when `total > 0`), and **Scan now** (Full scan).
- **Startup & unmount guards**: `refreshSnapshot()` guards on `this.plugin.isEngineStarted()` (showing `'Waiting for sync engine to start...'` until `globalStatus` fires after engine startup) and re-checks `this.refs` after `await` in both `try` and `catch` blocks.
- **Pending account-check & mass-deletion guard banners**: When `snap.accountCheckPending` is true, shows a warning card (`'Confirming Google account… sync is on hold until verification succeeds.'`). When `pendingInitialDeletes` is present (`>20` unmatched files awaiting confirmation), displays the count `N` and side (`local` / `Drive`) with **Move N files to trash** and **Keep files instead** (`resolveInitialDeleteGuard`).
- **Live updates**: Subscribes to `globalStatus` events and polls `bridge.getStatusSnapshot()` every 2 s via `registerInterval` (stops in
  `onClose()`), updating values and progress in place without a **Refresh** button or DOM rebuilds.
- **Displays**: Full Scan status + progress bar + `files/s`; High & Bulk queue counts + In-flight count; High-pri latency (`EWMA`, `Last`, `Max` tooltip); **Repeated sync failures** list (`path`, attempt count, `lastError` for paths at or above `retryWarnAfter = 3`); session resolution counters; conflict counts by kind (`Markers`, `Versions`, `Missing`); plus a decomposed **Peer Devices** card (table above local judgement):
  - **(a) Presence table (Drive)**: every `vsp_*` entry last observed on the sync root folder (marking `(this device)`, server-adjusted age, freshness, and decoded view paths or raw 6-char hashes; `rootVersion` is not displayed; absence or expiry on Drive is shown directly without alert styling). When `!snap.presence.localActive` and not paused/signed-out/awaiting setup, Engine shows **Engine: Idle** (button remains **Pause**), the table shows `Not checking for peers while idle.`, and the notification line shows `Notification mode: Off — window idle`.
  - **(b) Local judgement**: `Notification mode: Slow - no peers detected` / `Normal - peer(s) detected` / `Fast - sharing same view(s)`, effective `changes.list` poll interval (`Off` when `0`) and publish cadence (`quiet` / `max`, or `Paused` / `Off` when `0`), and locally tracked visible views (no redundant local active/inactive line or mismatch alert).

### `LogView` (`src/ui/log-view.ts`)
- Ported from `../vault-share` log UI + severity filter (`DEBUG` / `INFO` / `WARNING` / `ERROR`, defaulting to `plugin.settings.logMinSeverity`), **Copy**, **Clear**, and synced **Pause / Resume**, honoring `plugin.settings.logHorizon` (default `500`).
- **Startup & incremental updates**: Waits for `isEngineStarted()` (reconnecting automatically on `globalStatus`), hydrates the ring buffer via `getLogs`, tracks per-bridge stream reference counts (`WeakMap<object, number>`) so `setLogStream(true/false)` is sent only on `0 → 1` / `1 → 0` transitions (including cleanup if closed mid-`await`), and maps each rendered `LogEntry` in `rowByEntry` to prepend/evict single live rows without `listEl.empty()`, preserving active text selection.

### `ReconcileView` & Editor Marker Extension (`src/ui/reconcile-view.ts`, `src/ui/conflict-marker-navigator.ts`)
- **Primary command (`Reconcile conflicts`)**: Opens/focuses a **non-modal** main-panel tab (`workspace.getLeaf('tab')`) stepping through
  flagged conflicts (`Conflict 1 of N`, `Previous`, `Next` when more than one conflict is listed). Serializes `loadConflicts()` (`loading`/`reloadRequested`, skipping redundant `render()` when JSON is unchanged so armed confirmations are preserved across status heartbeats), guards on `isEngineStarted()`, re-checks `listEl`/`detailEl` after every `await` in `try`/`catch`, pauses auto-reload while `busy`, and cancels stale `loadPreview()` results via `previewGen`.
- **Multi-version / missing conflicts**: Lists candidate versions (`Local` vs. `Drive`, `DriveFileID` for duplicates, `ModifiedTime`, `Size`,
  trashed/missing flag), non-modal **Preview** (lazy-fetched via `getConflictContent`), and **Keep local** (passing the primary live `driveFileId` when present) / **Keep Drive** (labeled **Restore Drive version** when `cand.trashed` is true, wired to untrash-and-pull). Below the candidates: **Merge all versions** when `ConflictItem.mergeable`, and two-step **Delete everywhere** (`Confirm delete`). When more than one `missing` conflict is listed, renders a two-step bulk **Apply all N deletions** (`Confirm delete N files`) button. Leaving the item (**Next** or closing the tab) defers it with no warning (no **Skip** button): it stays listed.
- **Text marker conflicts**: For `.md` notes, opens in an editor tab in source mode (`{ state: { mode: 'source', source: true } }`) and jumps to the first marker via **Find next conflict**. For non-`.md`
  text files (which Obsidian does not open natively in `MarkdownView`), `ReconcileView` omits **Open in editor**, shows a warning that the conflict markers must be resolved in an external editor, and keeps **Mark resolved** *(inline plain-marker chooser deferred post-release)*.
- **CM6 extension** (`src/ui/conflict-marker-navigator.ts`): Highlights conflict regions and floats a CM6 panel at the top on desktop; on mobile, mounts the same panel controls inside the floating sync pill (`GlobalStatusIndicator.setConflictBanner`) instead of at the bottom of the editor so the pill never covers them. Includes an `EditorView.updateListener` that maps active block bounds on `tr.docChanged` and re-parses lines (updating both desktop and mobile banners, or dismissing with `'Conflict block was modified or removed.'` if the block disappears), resolves by `(label, index)` under a `resolving` re-entrancy guard, awaits `view.save()` before `clearMarkerConflict` (surfacing errors in a persistent Notice), strips the trailing newline cleanly on empty-segment resolution, fixes line-0 `navigateForward` initial entry and inside-block `navigateBackward`, and binds buttons via `click` only (no `touchend` scroll/double-fire). Panel buttons: (`base`, `A1`, `A2`, ..., plus Lucide `chevron-up`/`chevron-down` icon buttons with `aria-label="Previous conflict"` / `"Next conflict"` and `×` close). Commands: **Reconcile conflicts**,
  **Find next conflict**, **Find previous conflict** *(auto-open on `file-open` deferred post-release)*.

## 6. Declarative Settings Tab (`src/settings.ts`)

Path A (`minAppVersion: "1.13.0"`): implement `getSettingDefinitions()` only (no `display()`). Sentence case on all UI strings.
- **Drive**:
  - Auth status + **Log in** / **Log out** button (`render`); visible `drive.file` limitation note.
  - `syncRootFolder` (default sanitized vault name → `My Drive/VaultShare/<syncRootFolder>`; changing resets local sync history after two-step confirmation and emits a persistent confirmation Notice, noting when sync is paused).
  - **Trash safety check**: visible warning notice row when Obsidian's trash setting is not `.trash`. Because `Vault.getConfig` and `trashOption` are not public in `obsidian.d.ts`, defensively read `${app.vault.configDir}/app.json` via `vault.adapter.read` (treating missing `trashOption` as system trash).
  - `maxConcurrentWorkers` slider (**Max concurrent Drive file syncs**, `SETTINGS_LIMITS`; gates both file workers and the Drive HTTP cap at `maxConcurrentWorkers + driveRequestHeadroom`). Migrates legacy `maxPendingRequests` from saved `data.json` when absent.
- **Conflict resolution** (*Conflict rules*):
  - Explanatory note: `"When both local and Drive file have changed since last sync."`
  - **Merge text files** toggle: controls whether `'merge'` is first in `syncResolution` (no separate `disableTextMerge` field).
  - **Non-text conflict handling** dropdown: `None (manual only)`, `Keep newest`, `Keep oldest`, `Keep local`, or `Keep Drive` (single fallback rule in `syncResolution` before `'manual'`, used for non-text files or when text merge is disabled).
  - **Manual resolution** read-only row (`Always enabled` badge) reminding the user unresolved conflicts always go to **Reconcile conflicts**.
- **Synchronization**:
  *(Manual **Collaboration mode** and fixed latency fields were replaced by automatic presence-driven cadence; legacy keys in `data.json` are ignored.)*
  - `minPollIntervalSec` (**Minimum polling interval (seconds)**; default `10`, min `2`, max `3600`): lower clamp applied to adaptive Drive `changes.list` polling across all presence modes.
  - `maxPollIntervalSec` (**Maximum polling interval (seconds)**; default `60`, min `2`, max `3600`, normalized so `max >= min`): upper clamp applied to adaptive Drive `changes.list` polling while Obsidian is active.
  - `data.json`-only advanced overrides (no longer shown in Settings UI; defaults/clamping preserved):
    - `openLockTimeoutSec` (default `5`, `0` = never make the user wait, max `60`): the
      longest the **Synchronizing...** overlay holds a newly opened file while a known Drive change is fetched.
    - `quitFlushTimeoutSec` (default `5`, `0` = skip flushing on quit, max `60`): max time `workspace.on('quit', tasks)`
      waits to save open editors, poll `changes.list`, and flush high-priority work (`flushPending({ poll: true, timeoutMs })` with `timeoutMs = quitFlushTimeoutSec * 1000`). In `finally`, captures the
      last 5 s of `LogEntry` records (plus any timeout/error entry) into vault `localStorage` (`vaultshare:prevQuitLogs`); on the next
      `start()`, the engine replays them into the fresh log, writes `Welcome to VaultShare v<version>`, and continues initializing.
    - `fullScanIntervalMin` (default `1440`, min `5`, max `10080`; periodic Full Scan timer, no 10-minute cross-session retry spacing).
  - Bounds come from `SETTINGS_LIMITS`. Declarative definitions only: `minAppVersion` is 1.13.0, so there is no `display()` fallback; `setControlValue` validates/clamps inputs and saves live via `saveSettings()` (`bridge.updateSettings(settings)`).
- **Logging**: `logMinSeverity` dropdown, `logHorizon` number (`SETTINGS_LIMITS`).
- **Initial synchronization**: **Reset and initialize history from file comparison** two-click destructive button labeled **Reset** (`clearAllState()`, sets `ForcePrompt: true` and opens the Initial Sync modal; also exposed via the **Reset sync history and run initial sync** command). **Pause**, **Resume**, and **Scan now** live on **Sync status** rather than Settings.
- **About**: Displays **VaultShare version** (`this.plugin.manifest?.version ?? 'unknown'`) and **Obsidian version** (`apiVersion`) inside selectable (`user-select: text`) elements for manual copy/paste into issue reports.
- **Sync status view**: also shows the startup catch-up (local diff plus first drain): its last and longest duration, or that it is
  running (`SyncStatusSnapshot.startupCatchUp`; done 2026-12-02).
- Mutating custom/declarative settings calls `saveSettings()` + `bridge.updateSettings(settings)`.

## 7. Testing (`npm test` via Vitest + `npm run build && npm run lint`)

- **`src/wasm/validators.test.ts` & `bridge.test.ts`**: Mocked `__vaultshare` validating all RPC payloads, `NeedsLogin` / `GlobalStatusEvent` (`fullScanActive`), `SyncStatusSnapshot` (`accountCheckPending`, `failingPaths`), `notifyGlobalStatus`, and clean `unload()`.
- **`src/auth/oauth.test.ts`**: Ephemeral ECDH P-256 + HKDF-SHA-256 + AES-GCM handoff round-trip, `sessionStorage`/`localStorage` 10-minute TTL persistence/expiry, `error`/`error_description` handling, state CSRF verification, protocol callback, `isLegacyVaultShareEnabled`.
- **`src/ui/` tests**: `OpenFileLock` (non-open fast path, open-file CM6 `editable=false` + `readOnly` + DOM input blockers + overlay cleanup on error + `unlockAll`), `GlobalStatusBar` (`fullScanActive`, mobile ribbon priority), `LogView` (horizon/severity/incremental append/stream ref-count), `ReconcileView` (two-step delete, **Restore Drive version**, `driveFileId`, source mode, bulk delete, serialized loads), `ConflictMarkerNavigator` (backtick + plain markers, live-edit safety, `view.save()`, empty-segment newline, line-0/backward nav, click-only), and `SyncStatusView` (2 s polling interval stops on `onClose`, `accountCheckPending`, `failingPaths`).
