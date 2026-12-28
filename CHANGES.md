# Changelog

## [2.4.1] - 2026-12-28

### Fixed
- **Obsidian Community review lint & license cleanup**: Updated `LICENSE` to verbatim standard MIT wording so GitHub detects `MIT`; committed `src/settings.generated.ts` so TypeScript and ESLint checks pass without installing Go; moved the Vitest DOM polyfill from `src/test-setup.ts` to `tests/test-setup.ts` and replaced direct `style.display` assignments with `setProperty`/`removeProperty`; and removed an unnecessary non-null assertion in `src/ui/log-view.ts`. No user-facing runtime behavior changed.

## [2.4.0] - 2026-12-28

Production release to Community registry.

### Added
- **Live 2-vault end-to-end smoke test**: Added `tests/live/two-vault.live.test.ts` (run via `npm run test:live` against `~/obsidian-test/test1` and `~/obsidian-test/test2`). Provides basic end-to-end, live-Drive smoke test.  Use with a test account.
- **Disclosures in Readme to satisfy Obsidian Community review**: just so.

### Changes
- **Updated user and developer documentation**: for better, if not perfect, agreement with the code.
- **Non-destructive IndexedDB schema migrations**: Database schema upgrades now run sequential per-version migrations (`syncstate.RunSchemaMigrations`) instead of dropping and recreating object stores, preserving existing sync history across future upgrades.
- **Drive concurrency setting controls workers, not HTTP requests**: Renamed the Drive concurrency setting to **Max concurrent Drive file workers** (`maxConcurrentWorkers`, default `3`, range `1–10`; migrates saved `maxPendingRequests` automatically) and wired it to both the file-sync worker limit and the outbound Drive HTTP request cap (`maxConcurrentWorkers + 3`).
- Changed the project license from 0BSD to MIT.

### Fixed
- **Wait for newly created non-text files to finish writing before uploading**: When a new image, PDF, or other non-text file was just created (modified within the last 2 seconds), VaultShare now waits 500 ms and re-checks its size and modification time before uploading. If the file is still changing, it defers the upload and retries instead of pushing a partial copy to Google Drive. Files not so recently changed (such as during initial sync) still upload immediately.

## [2.3.5] - 2026-12-24
### Added
- **Toolbar Full Scan indicator**: The global status indicator now highlights when a Full Scan is in progress (`Scan` badge and tooltip) across desktop status bar and mobile floating pill/ribbon.
- **Settings version display**: Added an **About** section in **Settings** showing selectable **VaultShare version** and **Obsidian version** strings for manual copy/paste into issue reports.
- **Sync status failure and account-check visibility**: **Sync status** now displays a **Repeated sync failures** card for paths failing repeatedly (with attempt count and last error) and a warning banner when Google account verification is pending (`Confirming Google account… sync is on hold until verification succeeds.`).
- **Bulk deletion for missing conflicts**: **Reconcile conflicts** now offers a two-step **Apply all N deletions** action when multiple `missing` conflicts are present, and opens `.md` conflict tabs directly in source mode.

### Changed
- **Independent V2 Google OAuth2 app & encrypted token handoff**: VaultShare V2 now uses its own Google OAuth 2.0 application, independent `vaultshare-auth` Cloudflare Worker relay (`https://vaultshare-auth.bob-hyman.workers.dev`), and `obsidian://vaultshare-auth` callback protocol. The relay encrypts the refresh token transiently using ephemeral ECDH P-256 + HKDF-SHA-256 + AES-GCM (never placing plaintext tokens in the redirect URI), pending OAuth state is persisted with a 10-minute TTL across `sessionStorage`/`localStorage` to survive mobile WebView eviction, and OAuth errors are surfaced directly via persistent notices.
- **Hardened Reconcile conflicts actions**: **Delete everywhere** now requires a two-step confirmation; Drive-trashed candidates are labeled **Restore Drive version** (untrash-and-pull); **Keep local** sends the primary live `driveFileId`; and redundant refreshes no longer reset armed confirmations or lose selections.
- **Sync-root reset Notice wording**: Updating the sync root folder in **Settings** now shows a persistent confirmation notice (noting when sync is paused), and the Go pause notice directs users to **Resume sync** in **Sync status** or the command palette.
- **Simplified Synchronization settings**: Replaced the three timer controls in **Settings → Synchronization** with **Minimum polling interval (seconds)** (default `10`, range `2..3600`) and **Maximum polling interval (seconds)** (default `60`, range `2..3600`, `max >= min`), which clamp adaptive Drive polling across all activity levels. `openLockTimeoutSec`, `quitFlushTimeoutSec`, and `fullScanIntervalMin` remain honored as `data.json`-only advanced overrides. Added `schemaVersion: 1` to `data.json`.

### Fixed
- **Conflict marker navigator live-edit safety & navigation**: Editing a note while the conflict banner is open now re-parses and maps conflict ranges on `tr.docChanged` (syncing or dismissing desktop and mobile banners cleanly) and resolves against fresh editor lines; **All conflicts resolved** now awaits `view.save()` before clearing the conflict flag in Go; empty-segment resolution removes the trailing newline cleanly; line-0 **Find next conflict**, inside-block **Find previous conflict**, and mobile `click`-only activation (no accidental `touchend` triggers while scrolling) are fixed.
- **View restoration, startup/unload guards & save-before-flush**: Restored **Sync log**, **Sync status**, and **Reconcile conflicts** tabs now wait safely for engine startup (`isEngineStarted()`) and connect immediately once the engine notifies listeners; open `TextFileView` buffers are saved before `flushPending()` in **Sync changes**; and startup/unload guards prevent post-unload DOM or bridge calls.
- **Open-file locking & Sync log reliability**: `OpenFileLocker` now suppresses `view.save()` modify echoes while locked, blocks keyboard/input events on locked leaves (`EditorState.readOnly` + capturing DOM blockers), guards per-handle cleanup in `try/catch`, and unlocks all held leaves on `onunload()`. **Sync log** honors `logHorizon` and `logMinSeverity`, appends/evicts single live rows incrementally without clearing text selection, and ref-counts active log views before disabling `setLogStream`. Mobile ribbon priority now prioritizes **Sign in** and **Initial sync setup** over conflict badges.
- **Better tolerate pre-existing Drive folders and transient network errors**:
Avoid creating duplicates when a network request is retried, and automatically reconciles the file instead of failing if another device just uploaded it.
- **Misc Drive API edge cases**: Randomized backoff on rate-limit retries; 
all supported plain-text file extensions are uploaded as text files on Drive;
file moves still succeed even if the previous folder wasn't cached locally;
expired recent-edit tracking entries are cleaned up automatically.
- **Treat `.md` with invalid UTF-8 or binary bytes as binary conflicts**: just so.
- **Identical lines in both alternatives of text diff not factored out of conflict sections**: Previously, would only factor out lines shared by *base* and all alternatives. 
Now, we factor lines out of the base that all alternatives agree have changed the same way.  This is similar to "zdiff3" merge in `git merge`, and tends to make the conflict alternatives as small as possible.

## [2.3.4] - 2026-12-20
### Changed
- **View Status Page**: "simplifications"
  - Move Full Sync to bottom of page
  - relabel Peers: alone, active, conflict -> Notification mode: slow, normal, fast
  - remove Flush and Sync button - available on sync icon at bottom of each page
  - simplify registered peers table
  - display "idle - not checking for peers" as engine status when app loses focus and sits idle for a few minutes
- **Reconciliation View Page**: warn user to use external editor when non-md text files have conflict regions

### Added
- **Improved test coverage for typscript modules**: Did a thorough review of TS code and tests,
added a bunch of missing test cases, also cleaned up the design docs where they had gone stale. Enabled code coverage reporting.

### Fixed
- **Conflict choices obscured on mobile**: When manually reconciling text file conflicts, the choice buttons "base", "A1", "A2"... 
were sometimes obscured by the keyboard or by other UI elements, making it difficult to actually reconcile the file.  
Fixed by moving the choice buttons from their own container to the UI pill element that contains the sync and flush icons.

## [2.3.3] - 2026-12-18
- **bug fix: sync status showing local client inactive, couldn't be awakened by mouse/kbd activity**: problem was plugin accidentally registered window event listeners on settings (non-main-Obsidian) window, 
had no active listeners when settings window closed.

## [2.3.2] - 2026-12-18

## Changed
- **Dropped manually configured single/multi client mode, replaced with automatic, adaptive scheme**: which was a big change and will be documented in user doc.

## Added
- **E2E test cases for single client (startup/shutdown)**: Go-only.
- **E2E test scenarios for 3 clients**: Go-only.

## [2.3.1] - 2026-12-16

**Re-login and fresh sync history on upgrade** VaultShare now identifies each vault with a random per-vault ID instead of its vault name, so upgrading requires signing in to Google Drive again and running initial sync (no local or Drive files are affected).

### Changed
- **Reorganized Settings page**: regrouped settings by function, switched millisecond timers to seconds, and show mode-specific timers only for the active **Collaboration mode**.
- **Smaller plugin bundle**: gzip-compressed the embedded WebAssembly binary (`DecompressionStream`), reducing `main.js` from ~19.3 MB to ~5.0 MB (~74% smaller).
- **Respect Obsidian trash preference**: engine-initiated local deletions now use Obsidian's **Deleted files** setting (`fileManager.trashFile`) instead of hardcoding `.trash`.

### Fixed
- **Live Settings updates & bounds**: declarative Settings controls now validate against shared Go bounds and propagate live to the running sync engine without reload.
- **Wasm bridge & IndexedDB reliability**: hardened JS promise/event boundaries, startup/unload races, open-file lock callback lifetime, HTTP request timeouts/redirects/headers, and IndexedDB transaction aborting and reconnect recovery (including mobile background eviction).
- **Startup catch-up timing**: excludes time spent waiting on login, pause, or the Initial Sync dialog.

## [2.3.0] - 2026-12-16

**DB reset on upgrade** This release of VaultShare does not preserve sync history on upgrade, so you will have to do a full scan of local vault and Google Drive folder when you install the plugin.
None of your (local or remote) files is affected, but the the first run of the plugin takes a minute or two longer to start up.  Since we have few if any other users, the inconvenience was judged
worth the code simplification.

### Added
- **initial synchronization options dialog**: Dialog appears at plugin startup if no vault doesn't have prior sync history and vault and Drive folder have user data.
Reinitializes sync history and rebuilds it from file scans in local vault and Drive folder.  Allows user to bypass usual reconciliation rules and force one source to prevail over the other
- **command VaultShare: Reset sync history and run initial sync**: invokes the initial synchronization dialog unconditionally, at user command.
- **setting Collaboration Mode**: with options single active client / multiple active clients. Allows much less synchronization overhead for the usual case of a single user active on only one device at a time.  Single Active Client becomes the default, and this implies longer latency before local changes are reflected in the Drive vault.

### Changed
- **settings drivePollActiveMs and drivePollIdleMs replaced by single drivePollIntervalMs**: a single interval controls checking for Drive changes when the plugin is otherwise idle.

### Removed

### Fixed
- Only a single copy of the sync log and sync status page can be open at a time.  The existing page gets focus if you try to open a second copy.

## [2.2.0] - 2026-12-10

Still in beta!

A big chunk of this release involved reworking sync triggering to reduce network overhead while retaining good sync fidelity for (what I deem) common usage scenarios.
1. most of the time, only one client is active at a time, so there's no need for a second client to frantically check for changes when a first client is editing a file.  
It's enough for the second client to be sure to sync up when it becomes active (meaning opens or gains focus, etc).  
The downside is we don't support low-latency collaboration on the same file among multiple active clients.  If you want that, use Google Docs!
2. most of the time, client needs to see changes to multiple files in the vault in order to render the currently open file correctly.  E.g, with DataView or Tasks plugin, current page displays query results from other pages.
So we don't need a specialized mechanism to track just the currently opened file.  
Downside: we depend on google drive `changes.list` to track all Drive changes, and that has a minimum lag of a few seconds.  It means the file you are currently viewing can flicker and get updated while you're working with it.
When this happens, we try to buffer any changes you might have been making and to keep the cursor where it was, but it might not be perfect.  And we'd like to hear from you if you don't like it!

Significant individual behavior changes flagged "efficiency:...".

### Added
- **github workflow Build and test**: Runs Go and Vitest tests in CI.
- **efficiency:look for sync work on file or app lifecycle events**: this, on the assumption that we have not been polling frantically 
so may have accumulated a backlog of changes the local or a remote user now needs to see. Specifically added new checks when leaving a file tab, hiding the view, 
app blur and focus (desktop only) and when resuming a session with open tabs.

### Changed
- **release workflow**: validates version being released in `manifest.json` so release always matches plugin declared version.
- **minimize conflict regions**: Ensure that the base and alternatives within a marked conflict region will never all start with or end with identical line(s).
- **efficiency: updated defaults for timers**: with the goal of reducing unproductive Drive traffic.
  - Local Debounce 10 sec => 30 sec - so a short pause for thinking doesn't trigger a full file upload. We added a catch-all sync check on all the ways of leaving the file. But this may still be too short!
  - Local Max Wait 60 sec => 300 sec - (applies to continuous, steady, sustained file changes, not a common live user scenario) If you keep doing changes more rapidly than local debounce, this timer forces an eventual sync.
  - drive poll active 30 sec => 60 sec - this becomes the worst case latency if some other client is changing files that you do not have open.

### Removed
- **efficiency: Full Scan no longer done at plugin startup**:  But it continues to be done at setup for initialization and every 24h to catch external changes (and is available manually).
- **efficiency: Specialized sync tracking for open file**: Now, we poll for changes to *all* Drive files in one request (`changes.list`) and push changes to all local files as we get notified about them.  
This allowed substantial simplification to the code base without losing any truly useful capability. (sez me!)
- **Minimum time between full scans setting**: removed from **Settings → Timers** now that routine startups no longer run Full Scan (an internal 10-minute retry spacing remains for overdue periodic scans).

## [2.1.0] - 2026-12-05
Stable-ish.  Beta!

### Added
- **`npm run test:live`**: runs obsidian live in test1 vault.  (Must be logged in with test google account)
- **Flush on quit**: when quitting Obsidian, VaultShare now saves open editors, polls Drive, and flushes pending sync work up to the configurable **Quit flush timeout (ms)** setting (default 5 s; `0` disables flushing on quit).

### Changed
- **Reorganized Settings page**: grouped settings into **Drive**, **Sync conflict handling**, **Timers**, **Logging**, and **Initial synchronization**; simplified conflict handling settings
- **Reorganized Sync status page**: matched Settings typography and card styling, moved **Scan now** and **Flush and sync now** into the top right of the **Full scan** and **Queues and latency** cards.
- **Log quit Obsidian handling**: Plugin log for next session starts off with last 5 seconds of events at end of previous plugin obsidian session.  
This allows capturing errors in quit handling of previous session, if any.
- **Auto-dismissing routine notices**: routine success notices now use Obsidian's standard auto-dismiss timeout (~5 s), while errors, warnings, and important state changes stay until dismissed.

### Fixed
- **Clean plugin unload & reload**: disabling or reloading VaultShare no longer triggers uncaught `Go program has already exited` JavaScript errors from pending Wasm promises or idle runtime timers.

### Removed
- **Sync pause/resume from settings page**: These controls can be found on the Sync Status page.
- **Manual refresh in Sync Status page**: All content now dynamically updated.

## [2.0.1] - 2026-12-04

### Changed
- **Restructured test code**: refactored fake drive and many other test helpers to make the test code better structured while still testing the same functionality. 
Also added ability to do live tests in Obsidian Mobile (phone and tablet), which uncovered some code bugs.

### Fixed
- **Mobile status & pending-work indicator**: on Obsidian Mobile (where the status bar and left ribbon are hidden), VaultShare now shows a floating status pill above the bottom navigation bar with the live engine status, pending-work count, and conflict badge.
- **Phone bottom clearance**: added bottom padding to VaultShare workspace views (**Sync status**, **Sync log**, **Reconcile conflicts**) on phones so scrolled content clears the floating navigation bar and status pill.
- **Local trash detection for notes in subfolders**: trash confirmation now checks Obsidian's flat `.trash/` folder by basename with strict numeric collision suffixes (`" 1"`, `" 2"`, ...) instead of nested subfolder paths or loose prefix matches.
- **Duplicate-upload recovery check**: idempotent `409 Conflict` recovery on file creation now verifies both file size and MD5 checksum before treating an existing Drive file as the completed upload.

## [2.0.0] - 2026-12-03
An alpha release.  I have no idea whether this is stable enough to be a beta!

Taking dependency on Google Drive API V3 to optimize performance (described below).  This means VaultShare will not likely be supporting other cloud file stores in the near future.

### Added
- **Pending-work indicator** in the status bar (a ribbon icon on mobile): counts down the number of currently pending sync operations.  
If you click on it, it saved any open notes and checks Drive for any new changes and adds all of that to the pending operation count.
So when the indicator is zero, local client has finished applying all recent changes it could find and now is a good time to exit Obsidian.
If you exit Obsidian while the indicator is not zero, no data is lost, but remote clients won't find out about the pending sync operations till you restart this Obsidian session.
- **Reconcile conflicts** tab: now includes all vault files with unresolved conflict markers files needing manual intervention, 
so it's one stop shopping for reconciling all sync conflicts.
- **Conflict resolution strategies:** added ability to prefer the local or vault version of a conflicting file, in addition to newer.  
Allows you to specify whether text merge should be tried for text files. And always falls through to manual intervention if all else fails.
If you want the a resolution like the V1 "Keep Both", you would omit the Keep options and rely on manual intervention.

### Changed
- **Remote changes are detected via change polling rather than full drive scan** 
Polls Google Drive with `changes.list` on an adaptive polling cycle to keep up to date with changes to remote files made by other clients. 
This API lists just the files with changes, so it's more efficient than scanning metadata on all drive files.  
Plugin cannot use Google Drive's full change notification event because the plugin can't host a webhook sink URL within Obsidian.
The full drive scan is retained running in the background as a double check.
- **Renames and moves** are mirrored as renames on Drive, including folders and renames made outside Obsidian, instead of as a
  delete plus an upload.
- **Conflicts no longer create renamed copies.** Conflicting versions are flagged for manual intervention instead and the files are never renamed.
- **Merges use Google Drive's revision history** as their common base instead of each client keeping a copy.  
This means new clients or a freshly-reset local vault can access them, as well as saving space.
If the revision has been pruned by Drive, text diff falls back to a two-way merge.
- **Deletes go to a trash on both sides** (the Obsidian trash and the Google Drive trash) and can be restored. 
However, you must manually enable Obsidian to use Obsidian trash (in Settings -> Files and Links -> Deleted files), this is not its default.
- **Mass-deletion safeguard:** instead of asking you to confirm when a share would change more than 10% of files, VaultShare trusts
  deletions it can see in a trash, and pauses sync only when more than 20 synced files have vanished without a trace.
- **Full scans resume where they stopped,** so many short sessions (typical on mobile) eventually cover the whole vault. 
- **Drive folder layout:** each vault syncs to `My Drive/VaultShare/<vault name>`.
- **Settings** use Obsidian's built-in settings layout (needs Obsidian 1.13 or later).
- **Exclude rules and statistics reset are gone.** The **Sync status** window shows this session's counts instead.
- **Under the hood:** the sync engine is rewritten in Go, compiled to WebAssembly, behind a thin TypeScript user interface.

### Fixed
- Remote changes to files not currently are synced with less delay than in V1.
- Duplicate files with the same name in Google Drive are detected and reconciled the same way on every device, and there should be fewer duplicate Drive files and folders.
- A file being updated while you have it open is briefly locked with a **Synchronizing…** overlay, intended to prevent sync from overwriting what
  you are typing.

## [0.0.2]

### Added
- `CHANGES.md` following the Keep a Changelog format.
- Forked from `obsidian-sample-plugin`.

### Changed
- Updated toolchain and `devDependencies` for Node 26 LTS, bumped `minAppVersion` to `1.13.0` for declarative settings, and updated `LICENSE` copyright with `obsidian-sample-plugin` attribution.

## Format
All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## Installation

VaultShare 2.x is currently released with a distinct plugin name (`vaultshare`), so it can be installed alongside rather than over Vault Share 1.x (`vault-share`). 
But this is not supported and does not work smoothly.  We recommend you disable or remove Vault Share V1.x before enabling VaultShare V2.x, and the latter checks for this before running.
