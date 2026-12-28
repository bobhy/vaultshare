# Obsidian VaultShare 2 Plugin

Shares local vault with Google Drive and, through it, with other Obsidian devices.

Sharing a single vault provides a durable backup in Drive.  

The plugin has limited access to your Google Drive.  It uses your Google Drive login, but can only read or delete Drive files that it itself has written.  

This plugin is a complete rewrite of Vault-Share V 1.x, using more of the Google Drive APIs for lower latency and higher efficiency.  The bulk of it is implemented in Go and Webassembly to see whether that's a viable platform for Obsidian.  It seems to be!

## Initial setup
1. Install [VaultShare plugin](https://community.obsidian.md/plugins/vault-share) from the Browse button in Community Plugins in Obsidian Settings, 
or by  the indispensible [BRAT plugin](https://community.obsidian.md/plugins/obsidian42-brat) directly from [Github](https://github.com/bobhy/vaultshare).
2. Enable the plugin and open its Settings
3. Under settings,
    1. Note the setting for Sync root folder: this is the Drive folder under which VaultShare will mirror your vault, and it defaults to the name of your local vault. This setting is appropriate for most users.
	2. click "Log in" to authenticate the plugin with Google Drive.

4. Your default browser will open at a login page for Google.  
   1. In the browser, click on the Google account you want the plugin to use, and provide the password or other credential if prompted.
   2. In the second, consent page, review the plugin's terms of use and privacy policy (pretty innocuous - we don't handle any user data on any third-party server), then click "Continue".

5. This should bring you back to Obsidian, with the plugin now logged in to Google Drive.  On the plugin Settings page, the "Log in" button will have changed to "Log out" and you should see a popup notice confirming login.  Click on this to dismiss it.

... And that's it!  Proceed to use Obsidian as you normally would and Google Drive will accumulate a backup copy of your entire local vault.  

... But wait, there's more!  If you install the plugin on another device that has a local vault of the same name, or if you change its Sync root folder setting to match the first device, both vaults will be kept in sync with each other! Changes you make on either device will automatically appear on the other.  

## Concepts

### Security, Google Drive permissions and duplicates
The plugin accesses your Google Drive with an [OAuth 2.0 client](https://developers.google.com/workspace/drive/api/guides/api-specific-auth) via the [Google Drive API (v3)](https://developers.google.com/workspace/drive/api/reference/rest/v3). 

This means the plugin can only access files in Google Drive that you own or are shared with you.  The plugin is using your Google account to access Drive.  

It can theoretically create files anywhere in your Drive, but we promise that the plugin will only access files under the configured "sync root" [q.v. in settings](#settings)"   under `My Drive/VaultShare/<syncRoot>/`.

We recommend you refrain from creating files under the sync root using standard Google Drive tools, such as the Drive web site at https://drive.google.com or the Google Drive app. Why?

Executive Summary: The plugin will not be able to access them and the attempt may create duplicate files or folders for reasons explained below.

The glorious detail:  
The plugin's Oauth2 client uses the `Drive.file` OAuth *scope* to access the Drive files.  Google promises that means the plugin can only access files in your Google Drive  originally created by the plugin itself (running on the current or some other device  ogged into your Google Drive account).  It enforces the scope restriction by rendering Drive files that the app didn't create invisible to the app (the VaultShare plugin).  

So if you create a file in or under the sync root folder with standard Drive tools, the plugin just doesn't see it and will not sync it to the local vault.

When the plugin wants to upload a file that you had already created using standard Drive tools, Google will not prevent it from creating a duplicate.  Internally, it assigns different *IDs* to the files and is not confused.  But you as the the user relying on file *names* can be confused.

Even more confusing, it may be a parent folder that gets duplicated, not the file itself.   For example, if you use standard Drive tools to create or upload a new file `My Drive/VaultShare/myRoot/myNote.md`, and later create and sync a note `myNote.md` in Obsidian, and if the plugin had not yet synced any other files to that root folder, then it had not yet created a `VaultShare` or `myRoot` folder, either.  When it does the first sync, the plugin will not see the `VaultShare` folder created by the standard tool and will create a duplicate folder there: you'll end up with duplicate folders at path `MyDrive/VaultShare`, each containing a single file at path `myRoot/myNote.md`.

Once the plugin creates a Drive file, however, you *can* view and even edit or delete it with standard Drive tools and those changes *will* be reflected in plugin synchronization.  It's a matter of which app *first created* the file (or folder), not which app *made the most recent change* to it.

### Synchronization and Collaboration
When it's running and connected to Google Drive, the plugin is monitoring for file changes more or less constantly. So when you update a note in the local vault, the plugin (again, normally) detects the change and uploads it to Google Drive "promptly".

When you update a note on Google Drive (by synchronizing a change made on some other device), the plugin detects that change "slightly less promptly" and downloads the new version to your local vault.

This process is automatic and intended to do the right thing without your input.  But you can force the plugin to upload and download all pending changes by clicking on the [Sync icon](#2-sync-button-middle).  

The synchronization goals of the plugin are:
1. to provide a durable backup in Drive of changes made in a local vault.  So, get the changes uploaded to Drive before the user closes the app, before the device can crash or its hard drive fail. 
2. to reflect the change on another device about as fast as a single human could put one device down and pick up the other. The goal is *not* to 
allow multiple, simultaneously active users to collaborate on a note in real time. (If you want that, use Google Docs directly).  
3. to not saturate the network with unproductive overhead when changes are not happening.  

It's a delicate balance!

The source code is provided for your ultimate edification, 
but here's a summary of the key strategies employed:

- Use the efficient `changes.list` Drive API call to get a concise list of (all) Drive changes since last call.  This lets the plugin efficiently catch up when a device is first starting and also efficiently check whether *anything* has changed in Drive in the last few minutes.
- Mark a local file "dirty" whenever Obsidian notifies that a local file has changed, but defer actual uploading until the plugin judges that the user is finished making changes to that file or that some other device is active and might be interested in interim changes.  
- Uses a presence protocol to advertise active devices and hint particular files being viewed or changed, so the local device can modulate its own uploading of dirty files and downloading of changed files.
- Take care to upload *all* dirty files when the time comes to upload one and to download *all* changed files likewise.  This supports common Obsidian plugins like DataView and Tasks which make the the view of a given file dependent on content in other files and for changes to happen to files that are not open in an edit view.  

### Conflict handling

Each device is aware of the status of local vault files and of Drive files under the sync root.  It is not directly aware of the status of local files on other devices.  So the plugin compares pairs of file metadata, not triples or larger sets.  

If one file has changed and the other has not since the last time they were known to be in sync, completing the sync operation is just a matter of updating one file to match the other.

The plugin considers a file unchanged if its modification timestamp and its content checksum are unchanged from what was last known.  

But it's possible for *both* files to have changed since they were last in sync: for example a device could be active in a given file but offline for sync purposes, while another device updates and syncs the same file.  This creates a synchronization "conflict" which cannot be resolved automatically.

The plugin provides automatic conflict resolution using 3-way diff for text files and various date or location criteria as described in [Settings](#conflict-resolution)

It also provides manual conflict resolution, on a dedicated view tab.   You see a list of pending conflicts and have an opportunity to examine the alternatives and choose a winner for each one.  The Conflicts View tab can be opened:
- by command `vaultshare: 

If the files in conflict are *text* files, the plugin provides a 3-way diff  à la `git merge`, showing potentially multiple  `>>>> conflict` section(s) containing 2 alternative versions and the corresponding shared original.  The user can manually clear the conflict by choosing a preferred version (there's a `vaultshare: find next/prev conflict` command to expedite this) or by editing the section manually.  The plugin supports 3-way diff for markdown (primarily) and any other MIME `text/*` file.

3-way diff can be turned off in Settings.

If the files are not text files, the plugin offers configurable automatic resolution policy:
- prefer newer - the file with the larger date/time of modification will prevail
- prefer older - smaller modification datetime
- prefer local - ch
- 

To handle In these cases, the plugin allows the user to provide a tie-break po

The usual situation for a single user, multiple device app like VaultShare is that a change happens to a file on one device and can be uploaded to Drive (and shared with other devices) before any other changes happen to that file. But a device could remain offline more complicated situations can arise:  a device might be offline, yet Obsidian permits vault files to be changed, and 
When unsynchronized changes happen to files, 

### Deleting notes, and getting them back

- Deleting a note in Obsidian moves its Google Drive copy to the Drive trash, and your other devices then move their copies to their
  trash too. Trashing a note in Google Drive works the same way in reverse.
- **Trashing the vault's folder in Google Drive** (`My Drive/VaultShare/<vault name>`) removes every note in it from all your devices.
  This is by design: a trash is treated as intentional. To undo it, restore the folder from the Google Drive trash within 30 days
  (Google empties its trash after that), and the notes sync back to every device. Until you restore it, new notes aren't uploaded.
- Each device puts removed notes where **Settings → Files and links → Deleted files** says. **Move to Obsidian trash (.trash folder)**
  is recommended: it keeps a copy on the device and lets VaultShare recognize deletions you make while offline. With
  **Permanently delete**, a removed note is gone from that device and only the Google Drive trash keeps it.
- If many synced notes go missing at once without being in either trash (say, the vault folder was moved, or a drive was unmounted),
  VaultShare pauses sync and shows a notice instead of acting on it. Review the notes with the **Reconcile conflicts** command, then
  run **Resume sync**.
- If the vault's folder in Google Drive disappears entirely (deleted permanently), sync pauses. **Resume sync** creates a new folder
  and uploads your notes again; nothing is deleted.

## Settings

Open **Settings → Community plugins → VaultShare** to configure sync behavior. Most changes apply immediately without restarting Obsidian.

### Drive

Settings for the connection to Google Drive

**Google Drive account**  
Sign in (**Log in**) or sign out (**Log out**) of the Google account used for syncing. Shows whether you are currently connected. 

**Sync root folder** *(default: your vault's name)*  
Name of the folder created under `My Drive/VaultShare/` under which your local vault is mirrored.  All devices sharing the same sync root folder will be kept in sync by the plugin; in the usual case, you're using the same vault name on all your devices, so they'll be kept in sync by default. 

If you have a particular need, you can point the plugin at a different sync root folder and synchronize with that instead.  If you had previously logged into Google and synchronized this vault, the plugin will discard any accumulated sync history.  This process doesn't delete any user data only cached file metadata.  So when you specify a new folder name, click the **Apply root** button once to change the folder name and a second time when it says **Confirm reset** to confirm you want to reinitialize the local sync history.   

**Trash safety check**: This warning appears only if Obsidian is not configurted to use the .trash folder.  
Read-only status check for **Obsidian Settings → Files and links → Deleted files**.
Warns you if Obsidian is not set to **Move to Obsidian trash (.trash folder)**.

This is the recommended setting for VaultShare plugin, so it can recognize note deletions performed when this device is offline.  If you aren't using Obsidian .trash folder, synchronization may treat an offline note deletion as a conflict requiring manual resolution.

**Max concurrent Drive file workers** *(default: `3`, range: `1–10`)*:   
Maximum number of files synced via the Google Drive API at the same time.  Larger values
speeds up initial syncs and bulk updates at the cost of higher memory use.

VaultShare allows up to `3` additional pending HTTP requests above this number, so background change checks, peer-presence updates, and conflict actions aren't starved behind file transfers.

### Conflict resolution

These settings control what happens when both your local copy and the Google Drive copy changed since
the last sync.

**Merge text files** *(default: on)*:  
Attempts an automatic three-way merge for text files.
Non-overlapping edits combine cleanly; overlapping edits are kept with conflict markers and queued for
review in **Reconcile conflicts**.

**Non-text conflict handling** *(default: **Keep newest**)*:  
Rule used for non-text files (and for text files when **Merge text files** is turned off).  Choose one of the following:
- **None (manual only)**: Always send the conflict to **Reconcile conflicts**.
- **Keep newest** / **Keep oldest**: Pick the copy with the newer or older modification time.
- **Keep local** / **Keep Drive**: Always prefer this device's copy or Drive's copy.
- **Manual resolution** *(always enabled)*: Read-only reminder that any conflict VaultShare cannot
resolve automatically—including text files with remaining conflict markers—stays queued in **Reconcile
conflicts** until you choose how to resolve it.

### Synchronization

VaultShare automatically adjusts how often it checks Google Drive for changes based on whether other devices are active in the same sync root folder on Google Drive.

**Minimum polling interval (seconds)** *(default: `10`, range: `2–3600`)*:  
Shortest wait between Google Drive change checks, even while you and another device are actively editing the same note. 

**Maximum polling interval (seconds)** *(default: `60`, range: `2–3600`)*:  
Longest wait between Google Drive change checks while Obsidian is active and no other device appears to be active. If set
lower than the minimum, it is raised to match the minimum.

### Logging

The command `VaultShare: View Sync Log` opens the plugin log.

**Log severity** *(default: **Info**)*:  
Lowest severity level kept in the sync log (**Debug**, **Info**, **Warning**, or **Error**). **Debug** captures much more detail for troubleshooting.

**Log buffer size** *(default: `500`, range: `50–5000`, step `50`)*:  
Maximum number of recent log entries kept in memory.

### Initial synchronization

**Reset and initialize history from file comparison**:  
Clears VaultShare's local sync history then reinitializes it by performing an Initial Sync.
Does not sign you out or delete any files (unless you specify that during Initial Sync).

### About

**VaultShare version** / **Obsidian version**:  
Read-only version strings useful when filing bug
reports.

### Advanced overrides (`data.json` only)

These options are not shown in the Settings UI. To adjust them, edit
`<vault>/.obsidian/plugins/vaultshare/data.json` and reload Obsidian (values outside the allowed range
are clamped automatically).

| Key | Default | Range | Effect |
| :--- | :--- | :--- | :--- |
| `fullScanIntervalMin` | `1440` (24 h) | `5–10080` (7 days) | How often VaultShare runs a full folder comparison against Drive to catch anything missed by incremental change checks. |
| `openLockTimeoutSec` | `5` | `0–60` | Longest time a newly opened note stays locked with the **Synchronizing…** overlay while a known pending Drive update downloads (`0` never waits). |
| `quitFlushTimeoutSec` | `5` | `0–60` | Longest time Obsidian waits on quit to save open notes, check Drive, and finish high-priority syncs (`0` disables flushing on quit). |


## Plugin commands and icons
Plugin monitoring and control functions.

### Plugin Commands

Available in the Obsidian Command Palette (`Ctrl+P` on Windows/Linux, `Cmd+P` on macOS) and type `VaultShare` to run any plugin command. You can also bind any command to a shortcut in **Settings → Hotkeys**.

| Command | Where available | What it does |
| :--- | :--- | :--- |
| **VaultShare: Sync changes** | Anywhere | Saves unsaved edits in open notes, checks Google Drive for recent changes, and waits until pending work finishes. Quiet when everything succeeds; shows a notice if sync is paused, signed out, unreachable, or still has work pending. |
| **VaultShare: View sync status** | Anywhere | Opens (or focuses) the **VaultShare sync status** tab showing engine state, queue backlog and latency, startup catch-up time, active peer devices and polling cadence, conflict counts, repeated sync failures, session counters, and full-scan progress. |
| **VaultShare: View sync log** | Anywhere | Opens (or focuses) the **VaultShare sync log** tab with live and buffered sync log entries, severity filtering (**Debug**, **Info**, **Warning**, **Error**),
**Pause** / **Resume**, **Copy**, and **Clear**. |
| **VaultShare: Reconcile conflicts** | Anywhere | Opens (or focuses) the **VaultShare reconcile conflicts** tab to inspect and resolve text marker conflicts, multi-version/binary conflicts, and missing-file conflicts. |
| **VaultShare: Find next conflict** | Open note editor | Jumps forward from the cursor (wrapping at the end of the note) to the next conflict marker block, highlights it, and opens the inline resolution bar. |
| **VaultShare: Find previous conflict** | Open note editor | Same as **Find next conflict**, moving backward from the cursor (wrapping at the top of the note). |
| **VaultShare: Pause sync** | Anywhere | Pauses syncing, background polling, and full scans. The paused state persists across Obsidian restarts until you resume. |
| **VaultShare: Resume sync** | Anywhere | Resumes syncing after a manual pause or an automatic safety pause. |
| **VaultShare: Run full scan** | Anywhere | Starts an immediate background comparison of the entire vault against Google Drive to catch anything missed by incremental change checks (also runs automatically every 24 hours by default). |
| **VaultShare: Reset sync history and run initial sync** | Anywhere | Clears VaultShare's local sync history while keeping your Google Drive login and files intact, then opens **Initial sync setup** to re-match local and Drive files. |

### 
### Status bar and mobile icons

On **desktop**, VaultShare adds a three-part indicator to Obsidian's bottom-right status bar. On **mobile** (where Obsidian hides the status bar), the same three-part indicator appears as a floating pill in the bottom-right corner (above the navigation bar on phones), and VaultShare also adds two shortcuts to the mobile ribbon menu.

#### 1. Engine status icon (left)

Shows the sync engine's current state. Hovering (on desktop) displays the status tooltip.

| Icon | Appearance | State | Clicking / tapping opens |
| :--- | :--- | :--- | :--- |
| Circular arrows | Normal color | **Syncing** — connected and running normally.|  **VaultShare sync status** |
| Circular arrows + **Scan**  | Accent color | **Full scan in progress** — comparing the full vault with Google Drive in the background. | **VaultShare sync status** |
| Pause circle  | Muted color | **Paused** — syncing is paused. | **VaultShare sync status** (click **Resume** to restart) |
| Sign-in arrow | Warning color | **Sign in required** — logged out or Google authorization expired. | **VaultShare Settings** |
| Question mark circle | Warning color | **Initial sync setup required** — waiting for an initial sync policy choice. | **Initial sync setup** dialog |

#### 2. Sync button (middle)

- **Icon & label**: Cloud with an up arrow followed by **Sync**, plus a count badge when files are waiting to sync
- **Safe-to-close signal**: The count tracks event-driven Drive work (not background full scans). When no count is shown and the tooltip reads *"No pending Drive work: safe to close Obsidian"*, all local edits have been uploaded.
- **Clicking / tapping**: Runs **VaultShare: Sync changes** (or opens **Initial sync setup** if setup is required).

#### 3. Conflict badge (right)

- **Appearance**: Red pill showing **`⚠ <N>`**, the number of files awaiting manual resolution. The whole badge is hidden when there are no conflicts.
- **Clicking / tapping**: Opens **VaultShare reconcile conflicts**.

#### Mobile ribbon icons

In addition to the floating pill, mobile devices show two icons in the ribbon menu:

1. **Sync** (`cloud-upload`, tooltip **Sync** or **Sync (N pending)**): Runs **VaultShare: Sync changes**, or opens **Initial sync setup** if setup is pending. 
2. **VaultShare status**: Shows the engine status icon above—unless you are signed in, initialized, and have unresolved conflicts, in which case it switches to a **warning triangle** (`alert-triangle`). Tapping follows this priority: **Settings** (if signed out) → **Initial sync setup** (if awaiting setup) → **VaultShare reconcile conflicts** (if conflicts exist) → **VaultShare sync status**.

> **Note:** On mobile, while you are stepping through conflict markers inside a note, the floating pill temporarily switches into the inline conflict resolution bar so it never covers the resolution buttons.

### Obsidian workspace tab and editor icons

#### Tabs

- **Pulse / waveform** (`activity`): **VaultShare sync status**
- **Scroll with text** (`scroll-text`): **VaultShare sync log**
- **Warning triangle** (`alert-triangle`): **VaultShare reconcile conflicts**

#### Inline conflict bar and sync overlay

- **Conflict resolution bar** (top of the editor on desktop, inside the floating pill on mobile when using **Find next conflict** / **Find previous conflict** or clicking **Open in editor** from **Reconcile conflicts**):
	- **Version buttons** (**`base`**, **`A1`**, **`A2`**, …): Replace the highlighted conflict block
	with that version.
	- **Up chevron**: Jump to the **Previous conflict**.
	- **Down chevron**: Jump to the **Next conflict**.
	- **`×`**: Close the resolution bar without editing the note.
- **Synchronizing overlay**: While VaultShare writes an incoming Google Drive update to an open note (or briefly waits for a known update as you open it), the editor temporarily shows a spinning indicator labeled **Synchronizing...** and pauses typing until the write completes.
