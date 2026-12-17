# VaultShare V2 — Backlog

Single living list of open bugs, deferred improvements, and documentation tasks. Completed items are removed as they ship; historical context for closed work lives in `archived/review-remediation-plan.md`, `archived/multi-client-rewrite-plan.md`, and `archived/independent-review.md`.

> **Dependencies & ordering notes:**
> - **B3.2** (per-vault ID) must land before **B4.6** removes `refreshTokenSecretKey` in TypeScript.
> - **B3.4** (`fileManager.trashFile`) must land to make `README.md`'s deletion behavior accurate.
> - **B2.8** timer bounds feed **B5.2**'s generated constants (`src/settings.ts` then switches from hand-set limits to generated constants).

---

## 1. Wasm Bridge, IndexedDB & Vault Port

- [ ] **B3.1 (`C8`) Fix `awaitPromise` primitive rejection panic (`go/cmd/plugin/jsutil.go`):**
  - Check `args[0].Type() == js.TypeObject || args[0].Type() == js.TypeFunction` before calling `.Get("message")`, stringify primitive/object fallbacks via `js.Global().Get("String").Invoke(args[0])`, and guard `promise` thenability.

- [ ] **B3.2 (`C9`, `H14`, `M8`, `IR-H6`) Fix IndexedDB cancellation, `tx.Await`, `onclose` recovery, `tx.Abort`, and per-vault storage identity (`go/cmd/plugin/idb_store.go`, `jsutil.go`, `secret_store.go`):**
  - Check `ctx.Err()` after `req.Await(ctx)` in `openDBOnce`; in `LoadAll`, await `tx.Await(ctx)` after queuing the three `GetAll()` calls and read `.Result()`.
  - Add `tx.Abort()` on mid-transaction errors in `MigrateFilePath`, `PutFolders`, `ResetSyncScope`, and `ClearAll`.
  - Handle unexpected IDB connection closure (`onclose` / `InvalidStateError`) by clearing `s.db` so `openDB` reconnects (critical on iOS mobile backgrounding); guard `window.indexedDB` before `idb.Global()`.
  - Replace `slugifyVaultName` (`jsutil.go`, `idb_store.go`, `secret_store.go`): generate a random per-vault ID once and persist it with `app.saveLocalStorage` (vault-scoped, since Obsidian 1.8.7), using it for `vaultshare-<id>` and the refresh-token secret key. Migrate once: if a slug-named DB exists and its `syncRoot.RootFolderName` matches this vault, copy its rows into the new DB, delete the old DB, and move the secret to the new key. Remove `SetVaultName` re-keying and update `dev-docs/db-design.md`.
  - Return an error in `jsSecretPort.SaveRefreshToken` if `secretStorage` is unavailable, and guard `setSecret` calls against JS throws.

- [ ] **B3.3 (`C10`) Fix `syncService.handleStart` premature publication, error rollback, and `shutdown()` race (`go/cmd/plugin/service.go`, `go/syncengine/engine.go`):**
  - Single-flight `handleStart` and keep `s.engine` unpublished until `eng.Start(...)` succeeds; close `store` and clear state if `Start` fails or `shutdown` occurred during startup; check `ctx.Err()` in `Engine.Start` before launching epoch loops.

- [ ] **B3.4 (`H10`, `H11`, `H12`, `H15`, `M1`) Fix `jsVaultPort` trash API, `WithOpenFileLock` callback lifetime, post-write stat, and HTTP transport (`go/cmd/plugin/vault_port.go`, `roundtripper.go`, `service.go`):** *(Note: flat `.trash` lookup with collision suffixes and size match in `ExistsInTrash` shipped in `2.0.1`.)*
  - Use `h.fileManager.Call("trashFile", af)` in `jsVaultPort.Trash` so engine-made deletes follow the user's **Deleted files** preference (makes `README.md`'s deletion section true; update `dev-docs/sync-engine-design.md` and `dev-docs/functional spec.md` where they assume `.trash`).
  - In `WithOpenFileLock`, do not release `cb` on `ctx.Done()` before JS invokes/settles it, and wait for `fn` if already running.
  - Refresh file stat after `vault.modify` / `modifyBinary` via `adapter.stat(relPath)` if needed, exclude hidden dotfiles not indexed by Obsidian's `Vault` API, and wrap missing-file errors with `os.ErrNotExist`.
  - Configure a request timeout and `CheckRedirect: http.ErrUseLastResponse` on Drive `http.Client`, set `contentType` and empty-PUT `Content-Length: 0` in `roundtripper.go`, and check `ctx.Err()` before firing `requestUrl`.

- [ ] **B3.5 (`H13`, `M15`, `IR-L5`) Harden `GoWasmBridge` lifecycle and expand `src/wasm/bridge.test.ts` (`src/wasm/bridge.ts`, `validators.ts`, `bridge.test.ts`):**
  - Wrap `emitEvent` in `try/catch` so JS listener errors never panic Go Wasm.
  - Handle `unload()` during in-flight `init()`, reset `readyPromise` and notify on unexpected `go.run()` exit, normalize `candidates: null` in `validators.ts`, use generated request types in `bridge.ts`, and add unit tests for `GoWasmBridge` lifecycle and RPC methods.
  - Give `GoWasmBridge.on()` typed overloads per event kind so callers drop unvalidated casts (`src/main.ts`, `src/ui/log-view.ts`, `src/settings.ts`).

- [ ] **B3.6 (`IR-M6`) Shrink `main.js` (`esbuild.config.mjs`, `src/wasm/bridge.ts`, `package.json`):**
  - Embed `build/plugin.wasm` gzipped and inflate at load with `DecompressionStream('gzip')`, failing with a clear message if the API is missing. Record `main.js` size and cold-start time before and after.
  - Separate spike: measure how much dropping `net/http` (`crypto/tls`, `crypto/x509`, HTTP/2) saves if `gdrive` speaks `HTTPRequest` / `DoFunc` directly, then decide whether to do it.

- [ ] **B3.7 (`IR-L4`) Real IndexedDB schema migrations (`go/cmd/plugin/idb_store.go`):**
  - Replace the destructive `openDBOnce` upgrade callback (which drops every store on a schema bump) with lossless per-version upgrade steps before 1.0, sharing row-copy code with the B3.2 migration. Update `dev-docs/db-design.md`.

---

## 2. TypeScript UI, Settings, Lifecycle & OAuth

- [ ] **B4.1 (`C6`, `H18`, `H23`, `M12`) Fix Settings live reactivity and settings races (`src/settings.ts`, `src/main.ts`):** *(Note: `MAX_MIDDLE_RULES = 2` is already set.)*
  - Override `setControlValue(key, value)` in `VaultShareSettingTab` (or hook `saveSettings`) with input validation so all declarative `control:` settings propagate live to the running Go engine via `wasmBridge.updateSettings()`.
  - Clone `DEFAULT_SETTINGS` deeply in `loadSettings()` (guarding `Array.isArray(syncResolution)`), serialize `saveRules()` in `renderResolutionEditor` (if still present), reset `button.removeDestructive()` and disarm on edit in `Sync root folder`, and return a listener cleanup closure from Account `render()`.

- [ ] **B4.2 (`C7`, `H19`) Fix `ConflictMarkerNavigator` live-edit safety, `view.save()` ordering, empty-segment newline, and navigation (`src/ui/conflict-marker-navigator.ts`, `src/main.ts`):**
  - Re-parse or map conflict block ranges on document changes (`tr.docChanged`) and resolve against fresh editor lines so editing while the banner is open never overwrites wrong lines.
  - Flush `await view.save()` before invoking `wasmBridge.clearMarkerConflict(filePath)`.
  - Remove the trailing line break when applying an empty segment (`lines.length === 0`) so resolving an empty `base` or deletion leaves no blank line.
  - Fix line-0 `navigateForward`, inside-block `navigateBackward`, mobile `touchend` scroll/double-fire (use standard `click`), and add an inline plain-marker segment chooser in `ReconcileView` for non-`.md` text files.

- [ ] **B4.3 (`H17`, `M2`, `M10`, `H21`, `H23`) Fix view restoration across restart, startup/unload races, editor save before flush, and mobile wake (`src/main.ts`, `src/ui/log-view.ts`, `src/ui/sync-status-view.ts`, `src/ui/reconcile-view.ts`):**
  - Trigger `globalStatus` listeners after setting `this.engineStarted = true` in `startEngineAndWatchers()` so a restored `LogView` connects immediately on startup.
  - Guard `SyncStatusView` and `ReconcileView` on `this.plugin.isEngineStarted()` before calling `bridge` RPCs, and re-check DOM refs after `await` in `catch` blocks.
  - Register vault watchers and check unload state cleanly across `startEngineAndWatchers()`; save dirty open `TextFileView` buffers before `flushPending()` in `syncChanges()` (save-before-flush on `visibilitychange` hide, desktop `blur` settle, leave-file flush, and `longAbsence` foreground poll/local diff are now implemented).

- [ ] **B4.4 (`H20`, `H22`, `H24`, `M11`, `M12`, `IR-H3`, `IR-H5`, `B2.10`/`B2.14` UI) Harden `ReconcileView`, `OpenFileLocker`, `LogView`, `GlobalStatusIndicator`, and `styles.css`:**
  - `ReconcileView`: add two-step confirmation on **Delete everywhere**, label Drive-trashed candidates **Restore Drive version** (wired to untrash-and-pull), send `driveFileId` for **Keep local**, add a **Skip** button, switch opened `.md` conflict tabs to source mode, serialize `loadConflicts()` / `loadPreview()`, and add a bulk **Apply all N deletions** action (with confirmation) for deletions held by the mass-deletion guard.
  - `OpenFileLocker`: suppress `view.save()` modify echoes, add `EditorState.readOnly.of(true)` + keyboard event blocking on the locked container, wrap `finally` per-handle cleanup in `try/catch`, and unlock all active handles on `onunload()`.
  - `LogView`: honor `this.plugin.settings.logHorizon` and `logMinSeverity`, append single live log rows incrementally (preserving active text selection), and ref-count active `LogView` leaves before calling `setLogStream(false)`.
  - Status & visibility: fix mobile ribbon priority when `needsLogin && conflictsTotal > 0`, use `plugin.registerDomEvent`, add missing CSS rules in `styles.css`, surface repeat failing paths (`B2.10`) and pending account-check status (`B2.14`) in Sync Status, and refine sync-scope reset Notice wording (`B2.14`).

- [ ] **B4.5 (`H16`, `M9`, `IR-M5`) Upgrade OAuth flow and Cloudflare Worker relay (`src/auth/oauth.ts`, `~/src/obsidian/vault-share`):**
  - Update the Cloudflare Worker in `~/src/obsidian/vault-share` to support V2 ephemeral ECDH P-256 + AES-GCM encrypted refresh-token handoff when `state` includes `pub`, preserving plaintext redirect for V1 clients (needs explicit go-ahead before deploying).
  - Persist pending OAuth state/private key in `sessionStorage` / `localStorage` with a TTL so mobile WebView eviction during browser consent does not break login, and surface `params.error` / `error_description` clearly.

- [ ] **B4.6 (`IR-L8`) Remove the dead TS secret-key helper (`src/auth/oauth.ts`):** *(Depends on B3.2; routine Notice auto-dismissal shipped in `2.1.0`.)*
  - Delete `refreshTokenSecretKey` (`src/auth/oauth.ts`, used only by tests) and its tests once Go owns the per-vault storage key via B3.2.

- [ ] **Toolbar Full Scan in-progress indicator (rewrite backlog, 2026-12-02):**
  - Show in the status indicator when a Full Scan cycle is in progress (has not returned to where this session started); report it from Go (e.g., as a field of `GlobalStatusEvent`).

- [ ] **Settings reorganization & timer audit (`src/settings.ts`, `dev-docs/bridge-ui-design.md`, `dev-docs/functional spec.md`) — needs focused design discussion:**
  - Audit timer settings for any redundant or duplicative timers.
  - Consider renaming **Continuous sync & conflict handling** (e.g., to **Synchronization**) and renaming **Continuous sync mode** (e.g., to **Collaboration mode**).
  - Consider moving relevant timers/counters directly under the mode setting.

---

## 3. Codegen, Repo Hygiene & Documentation

- [ ] **B5.2 (`H25`, `IR-M7`) Harden `go/cmd/gents/main.go` and emit remaining shared constants:** *(Note: `minLogHorizon`/`maxLogHorizon`, `minPendingRequests`/`maxPendingRequests`, `maxOpenLockTimeoutMs`, `maxQuitFlushTimeoutMs`, and `DRIVE_CHECK` are already emitted.)*
  - Skip unexported fields, handle `reflect.Map` in `omitempty`, escape control characters in `tsLiteral`, emit `MAX_MIDDLE_RESOLUTIONS` and the B2.8 timer/poll-interval bounds, and add `go/cmd/gents/main_test.go`.
  - Switch `src/settings.ts` (`normalizeSyncResolutionRules` and timer bounds) to the generated constants and add a Vitest parity test against Go's behavior.

- [ ] **B5.3 (`M14`, `L1`–`L6`) Repo config hygiene (`.gitignore`, `package.json`, `eslint.config.mts`, `version-bump.mjs`, `.npmrc`):**
  - Check/fix `.gitignore` LF line endings and `.vscode` trailing space; remove unused `devDependencies` in `package.json`; remove obsolete sample-plugin comment/rule in `eslint.config.mts`; ensure trailing newlines in `version-bump.mjs` and `.npmrc`.

- [ ] **B5.4 (`H25`, `IR-M8`, Spec §5) Update `README.md` and synchronize `dev-docs/*.md`:**
  - Replace legacy sample-plugin references in `README.md` with VaultShare V2 commands, `.trash` recommendation, `drive.file` visibility scope, and community-store network/third-party disclosures (Google Drive API, Cloudflare relay seeing refresh tokens on every refresh, Google account requirement), keeping developer material out of user-facing sections.
  - Synchronize `dev-docs/functional spec.md`, `sync-engine-design.md`, `drive-api-design.md`, `db-design.md`, and `bridge-ui-design.md` with the final V2 interfaces and behavior (and cross off the `2.1.0`-fixed Wasm unload teardown note).

---

## 4. Sync Engine & Google Drive Client

- [ ] **Proper resolutions for latent multi-client conflicts (`dev-docs/sync-engine-design.md` §8):**
  - `TODO(C8)` Rename vs. rename (`go/syncengine/localevents.go:299`).
  - `TODO(C10)` Write into a folder another client trashed or moved out of the root (`go/syncengine/resolver.go:455`).
  - `TODO(C13)` Cross-platform path collisions — case-only or OS-invalid characters (`go/syncengine/drivefeed.go:409`).
  - `TODO(C14)` External content/name/location/trash changes made outside VaultShare (`go/syncengine/drivefeed.go:372`).

- [ ] **Slow non-text file creation (`go/syncengine/resolver.go:62`, `dev-docs/functional spec.md` Open Question #1, `sync-engine-design.md`):**
  - Add a size/mtime stability probe before syncing newly created non-text files so partial writes/exports are not uploaded mid-copy.

- [ ] **B2.4 Discover preexisting Drive subfolders before first Full Scan & recover on `ErrAlreadyExists` (`go/syncengine/resolver.go`):**
  - When `cache.GetFoldersByPath(dir)` is empty in `findDriveFilesAtPath`, resolve non-trashed folder segments on Drive without creating folders (caching discovered `FolderRecord`s).
  - If `CreateFile` returns `gdrive.ErrAlreadyExists`, re-enqueue the path for reconciliation instead of failing the task.

- [ ] **B2.5 (`IR-M4`) Single Drive move on local folder rename (`go/syncengine/`):**
  - Replace per-file moves (`handleLocalFolderRename`) with one `MoveRenameFile` on the Drive folder plus a subtree path rewrite in `PutFolders` so the old Drive folder is not left behind.

- [ ] **B2.8 (`H8`, `M1`–`M6`, `IR-M7`, `IR-L10`) Drive client hardening, settings timer bounds, and echo map sweeping (`go/gdrive/`, `go/settings/`, `go/syncengine/`):**
  - `go/gdrive/`: pre-generate folder ID via `generateFileID` in `createFolder`; validate `splitFolderPath` (no `.`/`..`, no whitespace stripping) and non-empty `fileID` / `syncRootFolder`; fix `MoveRenameFile` when `oldParentID == ""`; implement full jitter in `backoffDelay` and clamp huge `Retry-After` in `parseRetryAfter`; map every mergeable text extension in `ContentMimeType`.
  - `go/settings/`: enforce minimum and maximum timer/poll-interval bounds in `NormalizeSettings`.
  - `go/syncengine/`: sweep expired entries from `recentLocalWrites` and `recentDriveWrites` (currently dropped only on lookup).

- [ ] **B2.13 (`IR-L7`) Full Scan performance (`go/syncengine/fullscan.go`, `go/syncstate/cache.go`):**
  - Skip the marker audit for clean text files unchanged since the last sync.
  - Update the path index incrementally in `Cache.PutFolders` instead of rebuilding it on every call.

- [ ] **Phase 4a engine review nits:**
  - `msgClaimPendingCreate` should cancel any delete already held for `oldPath` (`go/syncengine/coord_local.go`).
  - Log a failed change-token commit in `finishJob` instead of silently ignoring it (`go/syncengine/engine.go`).
  - Treat a `.md` file with invalid UTF-8 as binary in `GetConflictContent` instead of previewing garbled text (`go/syncengine/api.go`).

---

## 5. Later / Low Priority

- [ ] **Repair Google Drive duplicates** command (legacy `vault-share` feature; deferred 2026-12-01).
- [ ] **`drivecheck` review findings (`go/cmd/drivecheck/REVIEW-2026-12-02.md`, `go/cmd/drivecheck/main.go:23`):** fix the 3 bugs and 6 minor items before relying on another live assumption-check run.
- [ ] **V1 → V2 coexistence / migration story (`CHANGES.md` Installation note):** decide whether V1 (`vault-share`) needs a point release or one-time migration path rather than relying only on manual disable + mutual-exclusion check.
