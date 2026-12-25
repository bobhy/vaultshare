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

*(Pre-release UI, lifecycle, conflict-navigator, and V2 OAuth items `B4.2`–`B4.5` and `A7` are complete; post-release deferred items are tracked in §5 below.)*

---

## 3. Codegen, Repo Hygiene & Documentation

- [ ] **B5.4 (`H25`, `IR-M8`, Spec §5) Update `README.md`:**
  - Replace legacy sample-plugin references in `README.md` with VaultShare V2 commands, `.trash` recommendation, `drive.file` visibility scope, and community-store network/third-party disclosures (Google Drive API, Cloudflare relay seeing refresh tokens on every refresh, Google account requirement), keeping developer material out of user-facing sections.
  - Note in user docs (`README.md`) as an **Open Issue** (not a permanent restriction) that "no synchronization takes place while Obsidian is minimized, even though the Obsidian process is running (on Desktop)" (to be wordsmithed later).
  - *(Design docs `dev-docs/functional spec.md`, `sync-engine-design.md`, `drive-api-design.md`, `db-design.md`, and `bridge-ui-design.md` are synchronized.)*

---

## 4. Sync Engine & Google Drive Client

- [ ] **Slow non-text file creation (`go/syncengine/resolver.go:62`, `dev-docs/functional spec.md` Open Question #1, `sync-engine-design.md`):**
  - Add a size/mtime stability probe before syncing newly created non-text files so partial writes/exports are not uploaded mid-copy.

- [ ] **Revisit overall rename & folder-lifecycle handling design (`go/syncengine/localevents.go`, `drivefeed.go`, `coord_local.go`, `fakes_test.go`):**
  - Re-evaluate and simplify the whole rename and folder model together: in-app file/folder renames, external `Delete`↔`Create` correlation, startup offline rename diff, Drive-side renames/moves, `EditPending` hold-down interaction, wildcard `recentLocalWrites` echo suppression, empty-folder cleanup (`TaskTrashEmptyFolder`), and related `B2.5` / `C8` / `C9` behaviors (including explicit folder tracking in `fakeVault`).

- [ ] **B2.5 (`IR-M4`) Single Drive move on local folder rename (`go/syncengine/`):**
  - Replace per-file moves (`handleLocalFolderRename`) with one `MoveRenameFile` on the Drive folder plus a subtree path rewrite in `PutFolders` so the old Drive folder is not left behind.

- [ ] **B2.13 (`IR-L7`) Full Scan performance (`go/syncengine/fullscan.go`, `go/syncstate/cache.go`):**
  - Skip the marker audit for clean text files unchanged since the last sync.
  - Update the path index incrementally in `Cache.PutFolders` instead of rebuilding it on every call.

---

## 5. Later / Low Priority

- [ ] **Repair Google Drive duplicates** command (legacy `vault-share` feature; deferred 2026-12-01). `C4` (duplicate files) is accepted as handled automatically; live-event `C5` (immediate duplicate-folder consolidation outside Full Scan) is deferred (2026-12-24).
- [ ] **`C13` Cross-platform path collisions — case-only or OS-invalid characters (`go/syncengine/drivefeed.go:409`; deferred 2026-12-24):** Document as a known limitation in `README.md`.
- [ ] **`drivecheck` review findings (`go/cmd/drivecheck/REVIEW-2026-12-02.md`, `go/cmd/drivecheck/main.go:23`):** fix the 3 bugs and 6 minor items before relying on another live assumption-check run.
- [ ] **V1 → V2 coexistence / migration story (`CHANGES.md` Installation note):** decide whether V1 (`vault-share`) needs a point release or one-time migration path rather than relying only on manual disable + mutual-exclusion check.
- [ ] **Presence >16 open views overflow (`go/syncengine/presence.go`):** Mechanism A caps each client's `vsp_*` value at 16 truncated 6-char view hashes (active view first, fitting the 124-byte `appProperties` limit). If overlap detection beyond 16 simultaneously visible panes is ever needed, spill overflow hashes into a secondary key or fallback sentinel file.
- [ ] **Real Obsidian 2-vault multi-client smoke test (`tests/live/`):** Optional wall-clock smoke test driving `test1` + `test2` against real Google Drive to verify Obsidian `document.visibilityState` / `isShown()`, Wasm RPCs, and live `appProperties` delivery (deferred; 3-client behavioral & traffic E2E is covered on `synctest` in `go/syncengine/live_e2e_test.go`, `live_single_e2e_test.go`, and `live_multi_e2e_test.go`).
- [ ] **Exclusive mode (deferred 2026-12-24):** Optional mode allowing one active client to discourage Drive changes from other clients while active and notifying the user if external changes are detected while enabled.
- [ ] **Inline plain-marker segment chooser in `ReconcileView` for non-`.md` text files (deferred from `B4.2`, 2026-12-24):** Keep the `2.3.4` external-editor warning until post-release.
- [ ] **Consider auto-opening `find-next-conflict` when opening a note with conflict regions (deferred 2026-12-24):** Quiet entry point on `file-open` without `"No conflicts found."` notice; coordinate with `OpenFileLocker`, Reading View, cursor/scroll preservation, and `B4.2` fixes.
