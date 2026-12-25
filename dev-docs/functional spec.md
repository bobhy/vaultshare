# VaultShare functionality
Describes the intended user capabilities and architectural overview of the VaultShare plugin.
## Principals and goals
- Use Google Drive as durable backup for local vault as well as rendezvous for multi-device synchronization.
- Latency of publishing a local change
  - generally, minimize it, but sensitive to context
  - for a change deemed to be merely one in an ongoing stream of changes, balance liklihood that another device is active and interested in seeing the change against the extra overhead of publishing an intermediate change.
  - for a change deemed to be one-and-done, publish it promptly (to maximize benefit of durable backup), but still be sensitive to network traffic and API quotas.
- Latency of receiving a remote change
  - same as "latency of local ignorance" - means time from a change made at one device becoming known to other active devices. 
  - minimize latency for files the local device is viewing
  - second priority is non-viewed files in vault
  - use information about other device current activity to fine tune rate of checking for remote changes
  - pragmatics: Considering that we're likely using `changes.list` to poll Drive for changes
    - latency for viewed vs non-viewed files expected to be equal
	- information about other device activity is expected to be used to adjust polling rate of `changes.list`.
- minimality of effort
  - minimize network messages and API usage to meet goals outlined above
  - as a secondary priority, minimize local file IO
- minimality of change differences
  - minimize number and size of file changes in user data files to meet the goals outlined above.  Files used to track internal operations not subject to this constraint.
- degree of concurrency between active devices
  - an inactive client 
    - while it remains inactive - doesn't need to know about any changes made
	- when it first becomes active - needs to know about changes affecting the immediately viewed files (e,g, restoring previously opened tabs).  Sadly, the viewed file can be dependent on other files, so it needs to know about *all* changes pretty quickly.
  - a currently active client
    - there is a minimum to the interaction latency between clients that we need to support
	- suggested minimum is 10 seconds.  This is chosen to allow a human to read or write whole thoughts in a change.  We do not need to support character-by-character interaction like a chat window does.


## User Scenarios
### Coexistance with vault-share plugin
User had previously been using vault-share plugin.
User now installs VaultShare in that vault and enables it.
User gets persistent Notice that VaultShare cannot be active in the same vault as vault-share, 
recommending that user *disable* vault-share in order to use VaultShare.

If user ignores the Notice, VaultShare rejects the enable operation, or, if it cannot do that, at least does not complete initialization and remains dormant.
Later in the same Obsidian session, user *disables* or uninstalls vault-share, then enables or reinstalls VaultShare and it initializes normally.

### Initial sync

When the plugin first starts up, it determines whether it is resuming an existing sync session (consistent local Sync State DB), resuming an interrupted initial sync, or starting a new sync session.

- **Existing consistent sync session**: resumes normally without opening an initial-sync dialog and without running a Full Scan on startup (unless the periodic Full Scan timer is overdue).
- **New sync session** (fresh install, schema upgrade, changed sync root or Google account, or missing sync root):
  - If the local vault has no files, the configured Google Drive root folder does not exist, or the Drive root folder is empty, initialization proceeds silently assuming **merge local and Drive** without opening a dialog (and skips Full Scan entirely if both sides are empty).
  - If **both** the local vault and the Drive root folder are populated—or whenever the user manually invokes **Reset sync history** (in Settings or via the **Reset sync history and run initial sync** command)—VaultShare holds sync and opens the Initial Sync dialog immediately.
- **Initial Sync dialog**:
  - Shows qualitative status (`Empty` or `Populated`) for the local vault immediately and for Google Drive progressively (`Scanning…` live-updating up to a cap to `Not created yet`, `Empty`, or `Populated`).
  - Offers three policies, and lets the user click **Start sync** immediately without waiting for Drive scanning to finish (or **Cancel** to keep sync on hold):
    1. **Merge local and Drive** — conflicting files present in both stores are resolved per configured [](#sync-resolution-operations).
    2. **Prefer Drive** — Drive files overwrite any local file at the same path regardless of normal sync resolution (Drive duplicates at one path fall back to normal sync resolution/manual). For local-only files, the user chooses whether to **keep** them (sync up to Drive) or **move them to trash** (mirroring Drive).
    3. **Prefer local** — local files overwrite any Drive file at the same path. For Drive-only files, the user chooses whether to **keep** them (sync down to local) or **move them to trash** (mirroring local).
  - If the user chose to move unmatched files to trash and more than 20 unmatched files are found, the 20-file mass-deletion guard pauses sync and asks the user to confirm trashing the exact count `N` (or switch to keeping them).
  - Files the user creates or edits locally after confirming a policy are protected from **Prefer Drive** overwrite/deletion.

After selecting an option, the initial Full Scan proceeds in the background and the user can keep using Obsidian. If Obsidian closes before the initial scan finishes, the next startup resumes the chosen policy automatically without re-prompting.

When the user opens an untouched file during initial sync, the plugin prioritizes synchronizing that file with Drive immediately so the user does not work on stale data.
 
### Adaptive multi-device synchronization
From the user's perspective, synchronization is always active while the plugin is enabled, adapting automatically without a manual mode switch:
- Each active device advertises lightweight presence (a server-adjusted timestamp and its currently visible open views) in hidden `appProperties` on the Google Drive sync root folder, clearing it when inactive (`hidden`, `quit`, or after 5 minutes without user input; on desktop, window `blur` flushes dirty edits after 10 seconds without marking a visible window inactive).
- Based on what it sees from other devices, an active device automatically adjusts its publish and Drive-poll cadence across three states:
  - **Alone** (no other active device): slows `changes.list` polling (`60 s`, or `30 s` while local edits are waiting) and holds ongoing typing in a visible note longer (`60 s` quiet pause, `300 s` continuous-typing cap) to save battery and revisions.
  - **Peer** (≥ 1 other active device, no overlapping visible view): polls every `30 s` and shortens visible-note hold-downs (`15 s` quiet pause, `30 s` continuous-typing cap).
  - **Overlap** (≥ 1 other active device is viewing a file also visible here): polls every `10 s` and publishes visible-note edits every `10 s` quiet pause (`15 s` continuous-typing cap).
- In all active states, a local change to a file that is *not* open in a visible view (a one-and-done edit) publishes promptly (`2 s` coalesce), and leaving a tab, blurring desktop Obsidian (`10 s`), hiding, or quitting flushes all buffered edits immediately.

Regardless of continuous sync mode, the user can count on seeing the most current version of a file when first opening it, and receiving all changed files from Drive whenever Drive is checked.  

Most of the sync operations don't affect files the user is looking at and get done invisibly 
in background (though perhaps updating the folder tree or status indicators).

If a sync operation needs to modify a file the user *is* looking at, then user sees a brief interruption:
s/he sees a spinner and is prevented from changing the file while synchronization is updating it.
Any edits already typed before the interruption are preserved, while keystrokes during the brief lock are blocked rather than being replayed afterward.

## Architectural Concepts
Key concepts in the user's mental model and perhaps also in the implementation of the plugin.

### "files" vs "versions (of a file)"
A terminology thing: the term "file" in this spec generally means an entry in the vault index or in the Sync State DB. 
The term "version" (short for "versions of a file") means an instance of the "file" in the file system or Drive folder 
(despite the API docs for the file system also calling its entities `files`.)
Usually, we're talking about *conflicting* versions of the Obsidian file in different filesystems or Drive folders, and how to reconcile them to a single result.

### Sync State DB
A store of information about files and versions maintained by the plugin to manage synchronization.  

### sync resolution operations

These are the different ways the plugin can resolve conflicting versions of the same Obsidian "file". 

If there is only one version, or all the versions that exist are considered identical, then there is no conflict to resolve.
Versions are considered identical when they have identical metadata (size, modification date, mime type) 
*or*, if checksums are known or can be computed, if the checksums are equal.

There may be more than 2 distinct versions of a file, not just one in Drive and another in the local vault.  
For example, a version might be modified in different ways on 3 clients sharing the same Drive root, or there might be multiple duplicate-named versions in
Google Drive.  So the resolution options are all defined to handle N (`>2`) distinct versions.

Users configure resolution using the **Merge text files** toggle (tried first for text files when enabled) and a **Non-text conflict handling** fallback option (`None (manual only)`, `Keep newest`, `Keep oldest`, `Keep local`, or `Keep Drive`), followed by **Manual resolution** last.

The options are:
- (for text files only) Merge - Combine all versions into a single, minimal N-way diff with conflict markers
- Keep newer - comparing modification timestamp
- Keep older - comparing modification timestamp
- Keep the local version
- Keep the Drive version
- Manual intervention - user manually reviews the alternative versions and decides how to handle the conflict

### Text file merge

Applies to `.md` files, with conflict markers delimited by backtick.
Also applies to other text files, with same conflict markers, but not delimited by backtick.

Uses N-way diff algorithm pioneered in vault-share to produce minimal conflict regions that are whole lines 
(meaning a conflict marker can never appear within a content line).

The Sync State DB records `lastSyncedRevisionId` (taking a hard dependency on Google Drive revision history).
When a concurrent edit requires a merge, VaultShare fetches that base revision on demand from Drive for a 3-way merge,
falling back to 2-way N-way diff if Drive has pruned the old revision.

The merge may leave conflict markers in the result file, which flags the file for [manual intervention](#manual-intervention).

### Manual Intervention

The sync resolution operations may fail to produce a conflict-free resolution.  

When this happens, the file is flagged as needing manual intervention in the Sync State DB.

At some later time, the user can step through the flagged files and decide how to deal with each one.  
User's options:
- merged text with unresolved conflict markers: edit the file manually and remove all conflicts and conflict markers (plugin provides editor tooling to expedite this)
- conflicting versions of a file: review a list of the available versions, possibly view the individual contents as well, 
then decide which one to keep and which other(s) to discard. ((different from vault-share: since conflicts are not renamed, no particular need
to offer a way to rename result file here.))
- leave it for later (no warning is needed if the user leaves reconciliation without having reviewed all conflicts).

(see [](#command-reconcile-conflicts))

### handling Google Drive duplicated files
Google Drive API is not atomic and it is possible to find multiple Drive files with the same name and directory path (but different file IDs).
Plugin should avoid creating duplicates in the first place.
But if drive duplicates do appear, the [sync resolution operations](#sync-resolution-operations) 
will treat them as additional conflicting versions of a file to be reconciled.

"Merge (text only)" handles duplicate named Drive files if they are text.  It treats them as additional versions to be merged into a result file.
"Keep Oldest/Newest" also handles duplicate named Drive files.  It considers the modification date of each duplicate in determining a result file.
"Keep Drive" cannot produce a result for duplicated files.  Conflict processing will skip to the next specified resolution option.

Duplicate Drive files may not be detected by event-driven sync as an efficiency concern, but are always detected by Full Scan.

When duplicates are reconciled, the surviving Drive file (or folder) is always the one with the smallest Drive ID, never the newest or
oldest. The ID says nothing about age; it is just a choice every device makes the same way, so two devices repairing the same duplicates
agree on the outcome. Nothing is lost by the choice: the reconciled content is written to the survivor before the other files are
trashed, and a duplicate folder is trashed only after its contents were moved into the survivor.

### handling file renames
In-Obsidian renames are handled directly via `vault.on('rename')`. For external renames (where Obsidian emits separate delete and create
events in unspecified order), the plugin correlates pending deletes and creates symmetrically by size/checksum, and matches vanished vs.
new files on startup, mirroring inferred renames on the other side with native move/rename operations.

### handling file deletions

File deletion initiated by the user and not part of a file rename is detected by the plugin and mirrored on the "other" side
with a native trash operation on that store: Google Drive Trash (`trashed: true`, which `changes.list` and `files.get` report explicitly)
and Obsidian's `app.fileManager.trashFile`.
Because Obsidian plugins cannot inspect OS system trash, documentation should recommend using Obsidian's `.trash` folder,
and the Settings page may show a warning notice if `.trash` is not configured.

Then, when one client detects a remote version is missing from the location recorded in its Sync State DB, 
it can look in the archive or wastebasket to confirm some other instance of the plugin initiated the operation.  
If it can't find the version, it treats the missing version as a file conflict requiring manual intervention.  
User then has an opportunity to restore a "missing" version or to actually delete it.

### event-driven sync

Event driven sync may be initiated by a per-file event, but applies changes queued for all local files and looks for changes in all Drive files.
(implementation note: Use the google drive `changes.list` api, and iterate through the list of files).
Its goal is to ensure:
- user starts with globally current data when opening the plugin
- user sees globally current data when working with a particular file
- a local client cannot fail to upload pending changes for "too" long when the client goes idle.

When a notification event is received, ignore it if the referenced file is not within the scope of the plugin: 
ie, on Google Drive, files must be under the sync root folder.
Also ignore it if it's a change event caused by a recently run resolution task, 
or if that file already has a task in the queue (because the task will do whatever resolution is necessary given the state of things when it runs).

Plugin lifecycle events (`startup`, `visible`, `online`, `quit`, and desktop `focus`) and file/view events (`file-open`, `active-leaf-change`, and closing an active tab on `layout-change`) flush all buffered local edits and check Drive via `changes.list`. On `hidden` and `quit`, VaultShare flushes all buffered local edits, clears this device's Drive presence entry, and completes whatever network I/O is necessary (best effort); on desktop `blur` (`10 s` settle), VaultShare flushes local edits without clearing presence while the window remains visible; after `5 min` without user input, an idle window clears its presence entry and stops polling.

Local `delete` and `rename` events sync immediately (after brief delete/create rename correlation). Local `modify` and `create` events depend on whether the file is currently visible:
- **Non-visible file (one-and-done edit)**: coalesces briefly (`2 s`) and enqueues at `PriorityHigh` in all active states.
- **Visible file (ongoing stream until quiet pause)**: stays buffered in memory (counted in the **Sync** indicator) until the peer-scaled quiet pause (`60 s` alone / `15 s` peer / `10 s` overlap) or continuous-typing cap (`300 s` alone / `30 s` peer / `15 s` overlap) elapses, or until any event-driven trigger (`file-open`, tab leave, `focus`, `blur + 10 s`, `hidden`, `quit`, `online`, **Sync** click) flushes all buffered dirty edits together.

State transitions must be crash-safe (advancing `startPageToken` only after Drive changes are recorded/processed, and flushing debounced edits
on `visibilitychange` as a best effort) because Obsidian does not reliably await async cleanup on exit or mobile backgrounding.

Tasks queued by event notifications are queued at higher priority than tasks queued by full scan.

### full scan sync
Traverses all local and Drive files by directory (not sync state DB), initializing or updating Sync State DB as needed, but queuing
resolution tasks to handle any resolution of any conflicts detected. These resolution tasks are queued at lower priority than event-driven sync.

This operation is initiated during [](#initial-sync) (when needed by the session and policy) and periodically via a dedicated timer while a session is active (configurable in Advanced settings), when it always implements the "merge local and Drive" policy. Routine startups skip Full Scan unless the periodic interval has elapsed.

This may discover previously unknown files, or, in the case of Drive, duplicate-named files.

The scan runs to completion without user interaction, though it may flag conflicts for later manual intervention.

Current status and performance of the scan is visible on the Sync Status page
(and any newly discovered conflicts update the [](#global-conflict-indicator)).
However, the scan does *not* show a distracting Notice when it's done.

On mobile, Obsidian's WebView runtime does not support background plugin execution, so Full Scan cannot continue while backgrounded.
So that many short sessions still cover the whole vault, Full Scan works through every Google Drive folder in a fixed round-robin order
and remembers where it stopped. The next session continues from there, wraps around to the beginning, and stops when it is back where
that session started: folders finished in an earlier session are scanned again, because they may have changed since.

When reconciling a file against the Sync State DB, VaultShare logs INFO messages for unknown or newer files it finds, and logs WARN messages for discrepancies (e.g. a file on disk appearing *older* than info in Sync State DB).

Full Scan, each batch of Drive changes, and the startup check also run a "reasonability" check. Deletions visible in a trash are
trusted and mirrored, however many there are. But if one of them finds more than 20 synced files simply missing (gone with no trace in
either trash), the plugin pauses sync, flags each file for manual intervention, and shows a persistent notice: that many missing files
usually means something systemic, such as a moved or unmounted vault folder, lost access in Google Drive, or files deleted permanently.
A single missing file just becomes a conflict.

The vault's own folder in Google Drive follows the same rule:
- If it is in the Drive trash, that trash is trusted: every note in it is removed from each device too (into that device's trash), and
  new notes aren't uploaded until the folder is restored. Restoring the folder in Google Drive within 30 days brings everything back.
- If the vault's sync root folder itself can't be found at all (deleted permanently or access lost; missing subfolders are handled per-file as missing conflicts above), the plugin pauses sync with a notice. Resuming sync clears local sync baselines, creates a fresh sync root folder in Drive, and uploads local files silently (no Initial Sync dialog, since the new Drive folder is empty): nothing is deleted.

### conflict handling tasks 

Both event-driven and full scan queue tasks to perform sync resolutions on identified files.
The tasks are self-contained, in that they can perform any or all resolution actions and
determine what to do based on metadata and Sync State DB data collected when they run. This avoids status race conditions and
allows requests for the same file to be coalesced into one.

Executing tasks are removed from the queue when picked up by a worker.
Deduplication applies only against currently queued tasks by path (upgrading priority to high if a high-priority event arrives for a queued path).
A per-path execution lock prevents two workers from running the same path concurrently; if a new event arrives while a worker is running,
it naturally re-enqueues once without needing a separate rerun flag.

There are three strict priority levels—interactive (currently open/active files), high (live events), and bulk (Full Scan)—such that each higher priority level drains completely before any lower-priority work starts.

## User visible commands and settings
(not exhaustive)

### Setting: sync root folder
The folder in Drive that corresponds to the root of the local vault.  Default is the name of the local vault (sanitized as needed for Drive).
The full folder path in Drive is `My Drive / VaultShare / <syncRootFolder>`.  All folders created by the plugin are children of `VaultShare`. Changing it requires a two-step **Confirm reset** and emits a persistent notice confirming the local sync history reset (and noting if sync is paused).

### Setting: About
Displays the **VaultShare version** and **Obsidian version** as selectable text for manual copy/paste into bug reports.

#### Setting: Sync Resolution options
Users configure resolution via two controls:
- **Merge text files** (toggle, enabled by default): tries automatic three-way text merge first for text files.
- **Non-text conflict handling** (fallback rule, used for non-text files or when text merge is disabled): `None (manual only)`, `Keep newest` (default), `Keep oldest`, `Keep local`, or `Keep Drive`.
- **Manual resolution** is always enabled last (`Reconcile conflicts`).

When resolving a conflict, VaultShare tries the enabled merge rule (for text files), then the configured fallback rule, and finally queues unresolved conflicts for **Manual resolution**.

Alternative fallback setting appropriate for a secondary "slave" client: **Merge text files** enabled + **Keep Drive** fallback.

### Settings: Synchronization
Manual collaboration mode and fixed polling/edit-latency settings have been replaced by automatic presence-driven cadence (legacy keys in saved settings are ignored on upgrade). Configurable synchronization limits and periodic audit timing in Settings:
- **Drive file open limit (seconds)** (`openLockTimeoutSec`, default `5` s; `0` means never wait): the longest a newly opened file stays locked while a pending Drive version is fetched.
- **Quit flush timeout (seconds)** (`quitFlushTimeoutSec`, default `5` s; `0` skips flushing on quit): max time Obsidian waits on quit to flush and poll Drive.
- **Full scan audit interval (minutes)** (`fullScanIntervalMin`, default `1440` min / 24 h): dedicated periodic Full Scan interval measured from the last completed Full Scan (no startup Full Scan unless overdue).

### Command: Reset sync history and run initial sync

Clears local sync history (retaining Google Drive login and local/Drive files) and always opens the Initial Sync dialog so the user can pick a fresh initial sync policy. Also available via **Reset and initialize history from file comparison** (**Reset**) in Settings.

### Command: Full Scan

Allows user to manually initiate a Full Scan, described in [](#full-scan-sync).

### Command: Pause/Resume Conflict Resolution

Allows user to pause execution of conflict resolution tasks.
When user says Pause, any currently active task runs to completion, but no more tasks are dequeued.
When user says Resume, the next task is started.

Global status indicator shows current state.
The paused state persists across plugin restarts; if the plugin loads paused, it displays a persistent Notice
(errors, warnings, and important state-change notices persist until dismissed; routine success notices auto-dismiss).

Full Scan has no separate pause control, but automatically pauses whenever conflict resolution is paused and resumes when resumed.

### Command: Reconcile conflicts

Primary command **Reconcile conflicts** opens or focuses a dedicated non-modal workspace tab (`ItemView` via `workspace.getLeaf('tab')`)
that steps through all files flagged for manual intervention in the Sync State DB (`Conflict 1 of N`, with `Previous` and `Next`; leaving reconciliation without reviewing all conflicts requires no warning, and there is no **Skip** button).
Additional editor commands **Find next conflict** and **Find previous conflict** navigate markers inside an open file.

If the conflict is a merged `.md` text file containing conflict markers, VaultShare opens the note in a normal editor tab in source mode and uses a
CodeMirror 6 editor extension to highlight conflict regions and float a panel with per-segment resolution buttons (`base`, `A1`, `A2`, …, plus previous/next chevron icon buttons and close), re-parsing if the note is edited while the panel is open, saving the buffer before clearing the conflict flag in the Sync State DB once no conflict markers remain. *(Auto-opening `find-next-conflict` on file open and an inline plain-marker chooser in `Reconcile conflicts` remain deferred post-release.)* For non-`.md` text files (which Obsidian does not edit natively), **Reconcile conflicts** shows a warning to resolve the markers in an external editor and keeps **Mark resolved**.

If the conflict involves multiple conflicting versions of the file, the non-modal tab shows:
- a list of candidate versions with metadata (Local vs. Drive, Drive file ID for duplicates, modified time, size, trashed status),
- a non-modal **Preview** action for inspecting individual versions,
- **Keep local** / **Keep Drive** (labeled **Restore Drive version** when the Drive candidate is trashed, untrashing and pulling it) actions to choose the winner and discard the rest (no rename control needed),
- for a text file, **Merge all versions**: combines every version into one (if they overlap, nothing changes and the conflict stays),
- two-step **Delete everywhere** confirmation (and two-step bulk **Apply all N deletions** when more than one `missing` conflict is listed), and
- leaving the conflict for later: moving on or closing the tab keeps it listed without a warning.

### Global conflict indicator
A single compact status bar item on desktop (`addStatusBarItem()`), mirrored by a floating pill and ribbon icons on mobile (where the status bar is hidden),
using a three-part layout:
- **Engine icon (left)**: shows conflict resolution state (**paused**, **running**, **sign in required**, or **initial setup**) plus a **Scan** indicator when a Full Scan is in progress. Clicking opens or focuses **Sync Status** (or Settings when signed out, or the Initial Sync dialog when awaiting initial setup); on the mobile status ribbon icon, sign-in and initial-sync setup take priority over the conflict warning icon.
- **Sync (middle; its own ribbon icon on mobile)**: renders icon + `"Sync"` label (and pending file count when `> 0`, e.g., `Sync 3`) on desktop and the mobile floating pill; on the mobile ribbon icon, shows the pending count in the hover tooltip (`"Sync"` / `"Sync (N pending)"`). It always uses normal text color (never faint) so the user knows it is always clickable. Shows how many files still have pending local edits or Drive changes to apply, not counting Full Scan. Clicking it opens the Initial Sync dialog if awaiting setup, otherwise runs **Sync changes**: VaultShare saves open notes, checks Drive, and sends and applies everything pending straight away instead of waiting for its timers. While sync is paused or you are signed out, the count still shows, and clicking explains why nothing can be sent. A notice also says when Google Drive couldn't be reached, when changes are still waiting after the flush, or when a Full Scan is running: your changes are still sent then, and Drive is checked for other devices' changes once the scan finishes.
- **Conflict badge (right, shown only when conflicts > 0)**: high-contrast count pill (e.g., `⚠ 3`) for pending manual interventions.
  Clicking opens **Reconcile conflicts**.

### Side window: Logging
Uses technology from "vault-share" project, honoring configured **Log severity** and **Log buffer size** settings, appending live entries incrementally without disturbing text selection, and ref-counting active log tabs.
Filterable severity.
Has Pause/Resume, Copy, and Clear buttons.

### Side window: Sync Status

Shows current state and statistics for all sync operations and includes controls for managing them, updating live while open (including a **Repeated sync failures** card for paths failing repeatedly and a warning banner when Google account verification is pending). Surfaces multi-device presence in the **Peer Devices** card, decomposed with **(a) Presence table from Drive** above **(b) Local judgement**:
- **(a) Presence table from Drive**: every `vsp_*` entry last observed on the sync root folder (including this device's own Drive entry, which can lag behind or show absent/expired even while the local client is active), with server-adjusted age, freshness, and decoded view paths (or raw hash).
- **(b) Local judgement**: notification mode (**Slow - no peers detected** / **Normal - peer(s) detected** / **Fast - sharing same view(s)**), current effective `changes.list` poll interval and publish cadence, and locally tracked visible views. When the window is idle on desktop, Engine shows **Idle** and **Peer Devices** shows **Not checking for peers while idle.** and **Notification mode: Off — window idle**.

### Updating an open file, file locking
A sync event or Full Scan may need to update a file while the user has it open.  When that happens, the open file view will display an overlay with text "Synchronizing..." that prevents user changes to the file.  
Any unsaved edits typed before the lock are flushed before reading, while keystrokes during the overlay are blocked rather than buffered.
Sync will then read the content of the file if needed for the sync operation, write back the updated content and finally remove the overlay, allowing 
user interaction once again.
Sync will arrange the order of operations to minimize the time that the file is locked out. (e.g, will read any necessary content from Google Drive before locking the file)

#### Opening a file that is out of date
Catching up with Drive at startup and Full Scan both run in the background. Neither delays Obsidian or plugin load, and neither blocks
the user from working.

The one exception: when opening or activating a file with a pending Drive change (discovered via `changes.list` or during initial sync), the file shows the `"Synchronizing..."` overlay before the user can type while the new version is fetched; the overlay is removed as soon as the file is up to date.

The wait is limited by the **Drive file open limit (seconds)** setting, counted from when the sync wait begins. If the new version has not arrived in that time (slow network), the overlay is removed and the user can edit the version they have; when the Drive version does arrive, it is reconciled with their edits in the usual way. Offline, paused, or signed out, the file opens normally.

Right after Obsidian starts, the plugin catches up in the background: it checks local changes made while closed (unless awaiting initial sync) and drains what changed in Google Drive (the **Sync status** view shows how long catch-up took). During an active initial sync, opening an untouched file prioritizes syncing it immediately under the active initial policy (showing the `"Synchronizing..."` overlay for `"merge"` and `"prefer Drive"`).

## Multiple devices

The user runs VaultShare on several devices, all logged in to the same Google account and using the same sync root folder. All of them
may be active at once. Sharing a folder between different Google accounts is not supported.

### A device comes back online
Device B changed notes while device A was offline. When A reconnects (or Obsidian starts), A first applies everything that changed in
Drive, and only then sends its own changes. A never overwrites a change it has not seen: a note changed on both devices goes through the
[sync resolution operations](#sync-resolution-operations).

### Picking up a note another device was editing
The user edits a note on device B, then opens it on device A. A checks Drive when the note is opened and shows B's version before the
user types, with the "Synchronizing..." overlay in the meantime (see [Opening a file that is out of date](#opening-a-file-that-is-out-of-date)).
If B's version arrives only after the user started typing (B hadn't sent it yet, or the **Drive file open limit (seconds)** ran out), both sets of
edits are kept and reconciled; neither is dropped.

### Both devices change the same note at the same moment
Google Drive cannot reject a save that is based on an out-of-date version, so one device's save can replace the other's. The plugin
marks every save with the device that made it and the version it started from. The device whose save was replaced notices, and puts its
changes back by merging. For files that cannot be merged (images, video, PDF), the two versions become a conflict.

### Conflicts between devices
The situations the plugin recognizes are listed in `sync-engine-design.md` §8: the same note edited in two places, the same new note or
folder created in two places, a note edited on one device and deleted on another, a note renamed differently on two devices, a note
written into a folder another device deleted, and names that differ only by letter case. Which of these are resolved automatically and
which wait for the user is decided in the **Handling** column of that table (decision D2, 2026-12-01).

#### The same new note created on two devices
If two devices each create a note with the same name before either has seen the other's, Drive briefly holds two files with that name.
VaultShare combines them into one note on every device. The versions have no common history, so where they differ the note shows both
versions between conflict markers, and the note is listed under **Reconcile conflicts** until you remove the markers. Nothing is lost,
and the extra Drive file is moved to the Drive trash.

#### A note renamed onto a name another device is already using
If one device renames a note to a name where another device already has a different note of its own, the second device keeps its own
note under that name instead of following the rename. The two notes are combined into one, with conflict markers where they differ, as
above. The renamed note's old name stays on the second device as a **missing** conflict in **Reconcile conflicts**: its Drive copy has
moved away, so you choose whether to keep the local file (upload it again) or delete it.

### Changes made outside the plugin
If a synced file is edited, renamed, moved or trashed through the Drive web site or another application, the plugin accepts the change
and logs a message naming the file and what was changed outside VaultShare. Files *created* outside the plugin stay invisible to it
(the `drive.file` limitation).

## Open questions
1. Slow creation of non-text files: if a non-text file is being written slowly (e.g. during initial Full Scan or an external export),
   syncing before writes finish could cause destructive updates.
2. ~~Quick edit and immediate app switch~~: addressed 2026-12-03 by the pending-work indicator (see **Global conflict indicator**): it
   shows whether anything is still to be sent, and tapping it flushes. Original question: quick edit and immediate app switch (especially mobile): crash-safe persistence handles eventual recovery, but if a user edits a note and
   immediately switches away before high-priority sync runs, the edit won't be pushed until Obsidian is reopened. Consider an explicit
   "Leave Obsidian" / "Flush & Sync Now" button to cancel hold-down timers and drain high-priority sync before switching apps
   (note: Obsidian's mobile plugin API cannot programmatically minimize or switch apps on iOS/Android, so this would likely show a clear
   "Synced — safe to switch" confirmation instead of auto-minimizing).
3. ~~Multiple devices: automatic or manual resolution for each conflict~~: decided 2026-12-01, see the **Handling** column of
   `sync-engine-design.md` §8.
4. ~~Multiple devices: undocumented Drive behaviors V1–V6~~: all six confirmed by live test on 2026-12-02, and **V7** (folder `appProperties` presence leases, concurrent `PATCH` merge, atomic prune+insert at the 30-key cap, and feed latency) confirmed by live test on 2026-12-18 (`sync-engine-design.md` §0).
   Three-way merge works as designed without Keep Forever revisions.
