# VaultShare First Public Release Plan

Working checklist to take VaultShare from beta (`2.3.4`, [manifest.json](../manifest.json)) to its first public release.
Once every item is complete or moved to a GitHub Issue, move this file to `archived/` and retire `dev-docs/backlog.md`.

---

## Phase 1: Agent Rules, Schema Contract & GitHub Issues Setup

- [x] **Update [AGENTS.md](../AGENTS.md) with the agreed public-release rules**
  - GitHub Issues rule: **do not** require GitHub Issues for code changes until *after* the first public release; once released, track user-facing bugs and feature requests in GitHub Issues and retire `dev-docs/backlog.md`. Review/draft via `gh`, require user confirmation before posting, and sanitize tokens/paths/Drive IDs/private note text.
  - Canonical-design rule: trigger on user-visible behavior, merge/sync invariants, latency/backoff, settings surface, and bug-report triage; compare concisely (2–5 lines) against reference systems (Git, Syncthing, Dropbox, Obsidian Sync, rclone, VS Code/Obsidian core); verify compatibility claims empirically before stating them; record accepted divergences in `dev-docs/*-design.md`.
  - Release/compatibility contract: follow SemVer for allowed scope of changes; require versioned schemas (migration or backward compatibility) for `data.json`, IndexedDB, Drive `appProperties` stamps, and conflict markers; update `CHANGES.md` (`## [unreleased]`) alongside user-visible changes.
- [x] **Add [.github/ISSUE_TEMPLATE/issue.md](../.github/ISSUE_TEMPLATE/issue.md)**
  - Unified issue report template for bugs and feature requests (`Repro scenario`, `What you expected, or want to happen`, `What you actually observed`, `Environment`, `Additional detail`).
- [x] **Document baseline versioned schema inventory** in [db-design.md](db-design.md#7-persistent--interchange-schema-inventory)
  - Covers IndexedDB, `data.json`, Drive `appProperties`, and conflict markers.

---

## Phase 2: Public-Release Blockers (from `dev-docs/backlog.md`)

Triage every item in [backlog.md](backlog.md) into **fix before release**, **defer to GitHub Issue**, or **close/drop**.

### 2A. Data safety & schema migrations
- [x] **B3.7 (`IR-L4`) Real IndexedDB schema migrations** (`go/syncstate/schema.go`, `go/cmd/plugin/idb_store.go`, `dev-docs/db-design.md`)
  - Replaced destructive store-dropping upgrade callback with non-destructive sequential per-version migration steps (`syncstate.RunSchemaMigrations`, preserving existing stores/rows; no pre-release `meta["fullScan"]` shim). Note in `db-design.md`: extend `bobhy/go-indexeddb` with `event.target.transaction` if a future version changes a `keyPath`.
- [x] **Add `schemaVersion: 1` to `data.json` settings** (`go/settings/settings.go`, `src/settings.ts`)
  - Caveat: settings schema may still change after adding `schemaVersion: 1` and before the first public release without bumping the version.
- [x] **A1: Simplify Synchronization timer settings** (`go/settings/settings.go`, `go/syncengine/presence.go`, `go/syncengine/coordinator.go`, `src/settings.ts`)
  - Demoted `openLockTimeoutSec`, `quitFlushTimeoutSec`, and `fullScanIntervalMin` to `data.json`-only advanced overrides; added `minPollIntervalSec` (default `10`, `2..3600`) and `maxPollIntervalSec` (default `60`, `2..3600`, `max >= min`) clamping adaptive Drive polling across all presence modes. *(Exclusive mode deferred to `dev-docs/backlog.md`.)*
- [ ] **Slow non-text file creation** (`go/syncengine/resolver.go:62`)
  - Stability probe (size/mtime) before syncing newly created non-text files so partial copies/exports are not uploaded mid-write.
- [x] **B2.4 Discover preexisting Drive subfolders & recover on `ErrAlreadyExists`** (`go/syncengine/resolver.go`) *(merged in `029d4d2`)*
- [x] **Phase 4a engine review nits** *(merged in `029d4d2`)*
  - `msgClaimPendingCreate` canceling delete held for `oldPath` (`go/syncengine/coord_local.go`)
  - Log failed change-token commit in `finishJob` (`go/syncengine/engine.go`)
  - Treat `.md` with invalid UTF-8 as binary in `GetConflictContent` (`go/syncengine/api.go`)

### 2B. Conflict UX, editor safety, lifecycle & OAuth
- [x] **B4.2 (`C7`, `H19`) `ConflictMarkerNavigator` live-edit safety & navigation** (`src/ui/conflict-marker-navigator.ts`, `src/main.ts`)
  - Re-parse/map ranges on `tr.docChanged`, `await view.save()` before `clearMarkerConflict`, empty-segment trailing newline fix, line-0/backward navigation, mobile `touchend`→`click`. *(Plain-marker chooser in `ReconcileView` and auto-open `find-next-conflict` deferred to post-release.)*
- [x] **B4.3 Startup/unload races, view restoration & save-before-flush** (`src/main.ts`, `src/ui/log-view.ts`, `src/ui/sync-status-view.ts`, `src/ui/reconcile-view.ts`)
- [x] **B4.4 Harden `ReconcileView`, `OpenFileLocker`, `LogView`, `GlobalStatusIndicator`, `styles.css`**
  - Include two-step **Delete everywhere** confirmation, **Restore Drive version** labeling, `OpenFileLocker` read-only/echo/cleanup guards, `LogView` horizon/severity/incremental append/ref-count, mobile ribbon priority, repeat failing paths & pending account-check status.
- [x] **A7: Display VaultShare & Obsidian versions on Settings page** (`src/settings.ts`)
  - Display VaultShare (`this.manifest.version`) and Obsidian (`apiVersion`) versions on the Settings page so users can copy/paste them manually into issue reports.
- [x] **B4.5 (`H16`, `M9`, `IR-M5`) New Google OAuth2 app, Cloudflare Worker relay & OAuth hardening** (`src/auth/oauth.ts`, `obsidian-google-auth-relay`)
  - Independent V2 `vaultshare-auth` Cloudflare Worker (`https://vaultshare-auth.bob-hyman.workers.dev`) and Google OAuth2 app (`86246034869-p9f458b5m1h9ni22kmjoorlvjrgpme6r.apps.googleusercontent.com`, `obsidian://vaultshare-auth`, `app: "vaultshare"`) wired and ready for deployment (`npx wrangler secret put GOOGLE_CLIENT_SECRET` + `npm run deploy`; old `vault-share` Worker remains separate for V1).
  - Ephemeral ECDH P-256 + HKDF-SHA-256 + AES-GCM encrypted refresh-token handoff, `sessionStorage`/`localStorage` 10-minute TTL for mobile WebView eviction, clear `error` / `error_description` handling.

### 2C. Sync engine & Drive client hardening
- [ ] **B2.5 (`IR-M4`) Single Drive move on local folder rename** (or fold into the overall rename & folder-lifecycle revisit)
- [x] **B2.8 (`H8`, `M1`–`M6`, `IR-M7`, `IR-L10`) Drive client hardening & echo map sweeping** (`go/gdrive/`, `go/syncengine/`) *(merged in `029d4d2`)*
  - Pre-generated folder IDs, `splitFolderPath` validation, `MoveRenameFile` with empty `oldParentID`, full jitter backoff + `Retry-After` clamp, `ContentMimeType` coverage, expired echo-entry sweeping.
- [x] **Latent multi-client conflicts (`C8`, `C10`, `C13`, `C14`) — triaged (2026-12-24)**
  - `C8`, `C10`, `C14`: accepted as desirable behavior; no fixes needed.
  - `C13` (cross-platform case-only / OS-invalid filename chars): deferred to post-release; document caveat in `README.md` (Phase 4).
- [ ] **B2.13 (`IR-L7`) Full Scan performance** (skip marker audit on unchanged clean files, incremental path index) — decide: release blocker or GitHub Issue.
- [x] **A7: Toolbar Full Scan in-progress indicator** (pre-release)

---

## Phase 3: Triage & Retire `dev-docs/backlog.md`

- [ ] **Review remaining `backlog.md` items** (`B3.6` `net/http` shrink spike, **Repair Google Drive duplicates**, `drivecheck` review findings, V1→V2 coexistence decision, >16 open views overflow, real 2-vault smoke test).
- [ ] **Migrate every deferred item to a GitHub Issue** (drafted and confirmed before posting, labeled e.g. `enhancement`, `bug`, `tech-debt`).
- [ ] **Archive/remove `dev-docs/backlog.md`** and remove references to it in `AGENTS.md` (and `dev-docs/*` if any).
- [ ] **Clean up 0-byte [user and system invariants.md](user%20and%20system%20invariants.md)** (either populate it or delete it).

---

## Phase 4: Repo Hygiene, Documentation & Community Store Readiness

- [x] **B5.3 (`M14`, `L1`–`L6`) Repo config hygiene** (`.gitignore`, `package.json`, `eslint.config.mts`, `version-bump.mjs`, `.npmrc`) *(merged in `029d4d2`)*.
- [ ] **Split & review user and developer documentation (`README.md`, `CONTRIBUTING.md`, `DEVELOPERS.md`)** *(in progress — release blocker)*
  - Finish and review user-facing documentation in `README.md` (VaultShare V2 commands, manual V1 → V2 migration steps, `C4` automatic duplicate-file handling, `C13` cross-platform filename/case caveat, `.trash` recommendation, `drive.file` scope, minimized-Desktop sync documented as an **Open Issue**, network/third-party disclosures: Google Drive API, Cloudflare Worker relay, Google account requirement). *(Live-event `C5` duplicate-folder consolidation deferred post-release.)*
  - Move developer and contributor documentation into `CONTRIBUTING.md` and `DEVELOPERS.md`.
- [x] **B5.4 (`H25`, `IR-M8`, Spec §5) Synchronize design docs**
  - Sync `dev-docs/functional spec.md`, `sync-engine-design.md`, `drive-api-design.md`, `db-design.md`, and `bridge-ui-design.md` with final code (clean Wasm unload teardown confirmed shipped in `2.1.0`).
- [ ] **Verify Obsidian Community Plugin guidelines**
  - Check `manifest.json` (`id`, `name`, `version`, `minAppVersion`, `description`, `author`, `isDesktopOnly: false`), no Node/Electron APIs in `src/`, sentence-case UI copy, no unexpected network traffic.
  - Note: confirm whether `minAppVersion` (`1.13.0`) and `main.js` size (~4.8 MiB) are acceptable for community review.
- [ ] **Check `dev-docs/*-design.md` canonical divergences** so public issue replies can link directly to documented trade-offs (e.g. `zdiff3`-style merge, adaptive peer polling, single-file `changes.list` latency, `drive.file` scope).

---

## Phase 5: Verification, Smoke Testing & Release Cut

- [ ] **Automated checks pass on clean tree**:
  `npm run test:go && npm test && npm run build && npm run lint`
- [ ] **Live smoke test on desktop + mobile** (via `obsidian-dev-loop` on test vault and real mobile device if available):
  - Fresh login & initial sync
  - Upgrade from previous version (confirm versioned schema migration preserves sync state)
  - Basic edit/rename/delete/conflict/manual-resolution flow
  - Verify `zdiff3`-style conflict minimization on a real Markdown list conflict
- [ ] **Prepare release notes & cut release**
  - Finalize `CHANGES.md` `## [unreleased]` section.
  - Decide release version (stay on `2.x` patch/minor vs. milestone minor) and run `npm version patch|minor|major`.
  - Push tag matching `manifest.json` version exactly (no `v` prefix), verify `.github/workflows/release.yml` creates the draft release with `manifest.json`, `main.js`, and `styles.css`.
  - Publish release with `gh release edit <version> --draft=false`.
- [ ] **Retire this plan**: move `dev-docs/public-release-plan.md` to `archived/`.
