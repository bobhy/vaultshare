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
- [ ] **B3.7 (`IR-L4`) Real IndexedDB schema migrations** (`go/cmd/plugin/idb_store.go`, `dev-docs/db-design.md`)
  - Replace destructive store-dropping upgrade callback with lossless versioned migration steps so user upgrades never wipe sync history.
- [ ] **Add `schemaVersion: 1` to `data.json` settings** (`go/settings/settings.go`, `src/settings.ts`)
  - Caveat: settings schema may still change after adding `schemaVersion: 1` and before the first public release without bumping the version.
- [ ] **Slow non-text file creation** (`go/syncengine/resolver.go:62`)
  - Stability probe (size/mtime) before syncing newly created non-text files so partial copies/exports are not uploaded mid-write.
- [ ] **B2.4 Discover preexisting Drive subfolders & recover on `ErrAlreadyExists`** (`go/syncengine/resolver.go`)
- [ ] **Phase 4a engine review nits**
  - `msgClaimPendingCreate` canceling delete held for `oldPath` (`go/syncengine/coord_local.go`)
  - Log failed change-token commit in `finishJob` (`go/syncengine/engine.go`)
  - Treat `.md` with invalid UTF-8 as binary in `GetConflictContent` (`go/syncengine/api.go`)

### 2B. Conflict UX, editor safety, lifecycle & OAuth
- [ ] **B4.2 (`C7`, `H19`) `ConflictMarkerNavigator` live-edit safety & navigation** (`src/ui/conflict-marker-navigator.ts`, `src/main.ts`)
  - Re-parse/map ranges on `tr.docChanged`, `await view.save()` before `clearMarkerConflict`, empty-segment trailing newline fix, line-0/backward navigation, mobile `touchend`→`click`, plain-marker guidance/chooser in `ReconcileView`.
- [ ] **B4.3 Startup/unload races, view restoration & save-before-flush** (`src/main.ts`, `src/ui/log-view.ts`, `src/ui/sync-status-view.ts`, `src/ui/reconcile-view.ts`)
- [ ] **B4.4 Harden `ReconcileView`, `OpenFileLocker`, `LogView`, `GlobalStatusIndicator`, `styles.css`**
  - Include two-step **Delete everywhere** confirmation, **Restore Drive version** labeling, `OpenFileLocker` read-only/echo/cleanup guards, `LogView` horizon/severity/incremental append/ref-count, mobile ribbon priority, repeat failing paths & pending account-check status.
- [ ] **Optional: Auto-collect environment info for issue reports** (`src/ui/log-view.ts` or Settings)
  - Add a **Copy environment info** button/header (VaultShare `this.manifest.version`, Obsidian `apiVersion`, platform) — or switch `.github/ISSUE_TEMPLATE/issue.md` to a `.yml` Issue Form later if you want pre-filled GitHub issue URLs.
- [ ] **B4.5 (`H16`, `M9`, `IR-M5`) OAuth flow & Cloudflare Worker relay** (`src/auth/oauth.ts`, `~/src/obsidian/vault-share`)
  - Ephemeral ECDH P-256 + AES-GCM encrypted refresh-token handoff (requires explicit go-ahead before deploying Worker), `sessionStorage`/`localStorage` TTL for mobile WebView eviction, clear `error` / `error_description` handling.

### 2C. Sync engine & Drive client hardening
- [ ] **B2.5 (`IR-M4`) Single Drive move on local folder rename** (or fold into the overall rename & folder-lifecycle revisit)
- [ ] **B2.8 (`H8`, `M1`–`M6`, `IR-M7`, `IR-L10`) Drive client hardening & echo map sweeping** (`go/gdrive/`, `go/syncengine/`)
  - Pre-generated folder IDs, `splitFolderPath` validation, `MoveRenameFile` with empty `oldParentID`, full jitter backoff + `Retry-After` clamp, `ContentMimeType` coverage, expired echo-entry sweeping.
- [ ] **Latent multi-client conflicts** (`C8`, `C10`, `C13`, `C14`) — decide per item: fix before release or document accepted behavior & defer to GitHub Issue.
  - Note: apply the canonical-design rule to each decision (compare against Git, Syncthing, Dropbox, rclone).
- [ ] **B2.13 (`IR-L7`) Full Scan performance** (skip marker audit on unchanged clean files, incremental path index) — decide: release blocker or GitHub Issue.
- [ ] **Toolbar Full Scan in-progress indicator** — decide: release blocker or GitHub Issue.

---

## Phase 3: Triage & Retire `dev-docs/backlog.md`

- [ ] **Review remaining `backlog.md` items** (`B3.6` `net/http` shrink spike, **Repair Google Drive duplicates**, `drivecheck` review findings, V1→V2 coexistence decision, >16 open views overflow, real 2-vault smoke test).
- [ ] **Migrate every deferred item to a GitHub Issue** (drafted and confirmed before posting, labeled e.g. `enhancement`, `bug`, `tech-debt`).
- [ ] **Archive/remove `dev-docs/backlog.md`** and remove references to it in `AGENTS.md` (and `dev-docs/*` if any).
- [ ] **Clean up 0-byte [user and system invariants.md](user%20and%20system%20invariants.md)** (either populate it or delete it).

---

## Phase 4: Repo Hygiene, Documentation & Community Store Readiness

- [ ] **B5.3 (`M14`, `L1`–`L6`) Repo config hygiene** (`.gitignore`, `package.json`, `eslint.config.mts`, `version-bump.mjs`, `.npmrc`).
- [ ] **Split & review user and developer documentation (`README.md`, `CONTRIBUTING.md`, `DEVELOPERS.md`)** *(in progress — release blocker)*
  - Finish and review user-facing documentation in `README.md` (VaultShare V2 commands, `.trash` recommendation, `drive.file` scope, minimized-Desktop sync caveat, network/third-party disclosures: Google Drive API, Cloudflare Worker relay, Google account requirement).
  - Move developer and contributor documentation into `CONTRIBUTING.md` and `DEVELOPERS.md`.
- [ ] **B5.4 (`H25`, `IR-M8`, Spec §5) Synchronize design docs**
  - Sync `dev-docs/functional spec.md`, `sync-engine-design.md`, `drive-api-design.md`, `db-design.md`, and `bridge-ui-design.md` with final code (and cross off the `2.1.0`-fixed Wasm unload teardown note).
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
