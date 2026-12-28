# VaultShare V2 — Backlog

Single living list of remaining pre-release blockers. Completed items are removed as they ship; post-release items have been migrated to GitHub Issues (listed below). Historical context for closed work lives in `archived/review-remediation-plan.md`, `archived/multi-client-rewrite-plan.md`, and `archived/independent-review.md`.

---

## Remaining must-fix items before release

### Documentation & store readiness

- [ ] **B5.4 (`H25`, `IR-M8`, Spec §5) Remaining `README.md` disclosures & caveats:**
  - Disclose the **Cloudflare Worker OAuth relay** (sees the refresh token on every token refresh) alongside the Google Drive API and Google account requirement, and adjust the current wording saying no user data is sent to a third-party server.
  - Note as an **Open Issue** (not a permanent restriction) that no synchronization takes place while Obsidian is minimized on Desktop.
  - Document `C13` cross-platform filename/case collisions (tracked in [#6](https://github.com/bobhy/vaultshare/issues/6)).
  - Briefly note manual V1 (`vault-share`) → V2 migration (disable V1 before enabling V2).
  - *(Design docs `dev-docs/functional spec.md`, `sync-engine-design.md`, `drive-api-design.md`, `db-design.md`, and `bridge-ui-design.md` are synchronized.)*

### Sync engine

- [ ] **Slow non-text file creation (`go/syncengine/resolver.go:62`, `dev-docs/functional spec.md` Open Question #1, `sync-engine-design.md`):**
  - Add a size/mtime stability probe before syncing newly created non-text files so partial writes/exports are not uploaded mid-copy.

### Verification

- [ ] **Real Obsidian 2-vault multi-client smoke test (`tests/live/`):**
  - Run one manual desktop + mobile smoke test (fresh login, initial sync, rename/delete/conflict, upgrade migration) against real Google Drive before cutting the release. *(3-client behavioral & traffic E2E is already covered on `synctest` in `go/syncengine/live_e2e_test.go`, `live_single_e2e_test.go`, and `live_multi_e2e_test.go`.)*

---

## Migrated to GitHub Issues

| Issue | Item |
| :--- | :--- |
| [#1](https://github.com/bobhy/vaultshare/issues/1) | Auto-open `find-next-conflict` on `file-open` for notes with conflict markers |
| [#2](https://github.com/bobhy/vaultshare/issues/2) | Simplify rename & folder-lifecycle handling (incl. `B2.5` / `IR-M4` single Drive move on folder rename) |
| [#3](https://github.com/bobhy/vaultshare/issues/3) | `B2.13` (`IR-L7`) Full Scan performance: skip unchanged clean files & incremental path index |
| [#4](https://github.com/bobhy/vaultshare/issues/4) | `B3.6` (`IR-M6`) Spike: further shrink `main.js` by dropping `net/http` |
| [#5](https://github.com/bobhy/vaultshare/issues/5) | Add **Repair Google Drive duplicates** command & live `C5` duplicate-folder consolidation |
| [#6](https://github.com/bobhy/vaultshare/issues/6) | `C13` Cross-platform path collisions (case-only or OS-invalid characters) |
| [#7](https://github.com/bobhy/vaultshare/issues/7) | Inline conflict-marker chooser in `ReconcileView` for non-Markdown text files |
| [#8](https://github.com/bobhy/vaultshare/issues/8) | Optional **Exclusive mode** to discourage concurrent edits across devices |
