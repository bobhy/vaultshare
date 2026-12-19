# VaultShare V2 — Backlog

Single living list of open bugs, deferred improvements, and documentation tasks. Completed items are removed as they ship; historical context for closed work lives in `archived/review-remediation-plan.md`, `archived/multi-client-rewrite-plan.md`, and `archived/independent-review.md`.

---

## 1. Wasm Bridge & IndexedDB

- [ ] **B3.6 (`IR-M6`) Further shrink `main.js` (optional `net/http` removal spike):** *(Note: gzipped Wasm bundling via `plugin.wasm.gz` + `DecompressionStream('gzip')` shipped, cutting `main.js` from 19,311,034 bytes to 5,008,788 bytes / 4.8 MiB, a 74% reduction.)*
  - Separate spike: measure how much dropping `net/http` (`crypto/tls`, `crypto/x509`, HTTP/2) saves if `gdrive` speaks `HTTPRequest` / `DoFunc` directly, then decide whether to do it.

- [ ] **B3.7 (`IR-L4`) Real IndexedDB schema migrations (`go/cmd/plugin/idb_store.go`):**
  - Replace the destructive `openDBOnce` upgrade callback (which drops every store on a schema bump) with lossless per-version upgrade steps before 1.0, sharing row-copy code for versioned migrations. Update `dev-docs/db-design.md`.

---

## 2. TypeScript UI, Settings, Lifecycle & OAuth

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

- [ ] **Toolbar Full Scan in-progress indicator (rewrite backlog, 2026-12-02):**
  - Show in the status indicator when a Full Scan cycle is in progress (has not returned to where this session started); report it from Go (e.g., as a field of `GlobalStatusEvent`).

---

## 3. Codegen, Repo Hygiene & Documentation

- [ ] **B5.3 (`M14`, `L1`–`L6`) Repo config hygiene (`.gitignore`, `package.json`, `eslint.config.mts`, `version-bump.mjs`, `.npmrc`):**
  - Check/fix `.gitignore` LF line endings and `.vscode` trailing space; remove unused `devDependencies` in `package.json`; remove obsolete sample-plugin comment/rule in `eslint.config.mts`; ensure trailing newlines in `version-bump.mjs` and `.npmrc`.

- [ ] **B5.4 (`H25`, `IR-M8`, Spec §5) Update `README.md` and synchronize `dev-docs/*.md`:**
  - Replace legacy sample-plugin references in `README.md` with VaultShare V2 commands, `.trash` recommendation, `drive.file` visibility scope, and community-store network/third-party disclosures (Google Drive API, Cloudflare relay seeing refresh tokens on every refresh, Google account requirement), keeping developer material out of user-facing sections.
  - Note in user docs (`README.md`) that "no synchronization takes place while Obsidian is minimized, even though the Obsidian process is running (on Desktop)" (to be wordsmithed later).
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

- [ ] **Revisit overall rename & folder-lifecycle handling design (`go/syncengine/localevents.go`, `drivefeed.go`, `coord_local.go`, `fakes_test.go`):**
  - Re-evaluate and simplify the whole rename and folder model together: in-app file/folder renames, external `Delete`↔`Create` correlation, startup offline rename diff, Drive-side renames/moves, `EditPending` hold-down interaction, wildcard `recentLocalWrites` echo suppression, empty-folder cleanup (`TaskTrashEmptyFolder`), and related `B2.5` / `C8` / `C9` behaviors (including explicit folder tracking in `fakeVault`).

- [ ] **B2.5 (`IR-M4`) Single Drive move on local folder rename (`go/syncengine/`):**
  - Replace per-file moves (`handleLocalFolderRename`) with one `MoveRenameFile` on the Drive folder plus a subtree path rewrite in `PutFolders` so the old Drive folder is not left behind.

- [ ] **B2.8 (`H8`, `M1`–`M6`, `IR-M7`, `IR-L10`) Drive client hardening and echo map sweeping (`go/gdrive/`, `go/syncengine/`):**
  - `go/gdrive/`: pre-generate folder ID via `generateFileID` in `createFolder`; validate `splitFolderPath` (no `.`/`..`, no whitespace stripping) and non-empty `fileID` / `syncRootFolder`; fix `MoveRenameFile` when `oldParentID == ""`; implement full jitter in `backoffDelay` and clamp huge `Retry-After` in `parseRetryAfter`; map every mergeable text extension in `ContentMimeType`.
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
- [ ] **Presence >16 open views overflow (`go/syncengine/presence.go`):** Mechanism A caps each client's `vsp_*` value at 16 truncated 6-char view hashes (active view first, fitting the 124-byte `appProperties` limit). If overlap detection beyond 16 simultaneously visible panes is ever needed, spill overflow hashes into a secondary key or fallback sentinel file.
- [ ] **Real Obsidian 2-vault multi-client smoke test (`tests/live/`):** Optional wall-clock smoke test driving `test1` + `test2` against real Google Drive to verify Obsidian `document.visibilityState` / `isShown()`, Wasm RPCs, and live `appProperties` delivery (deferred; 3-client behavioral & traffic E2E is covered on `synctest` in `go/syncengine/live_e2e_test.go`, `live_single_e2e_test.go`, and `live_multi_e2e_test.go`).
