# Obsidian VaultShare 2 Plugin

Shares local vault with Google Drive and, through it, with other Obsidian devices.

Sharing a single vault provides a durable backup in Drive.  

The plugin has limited access to your Google Drive.  It uses your Google Drive login, but can only read or delete Drive files that it itself has written.  

This plugin is a complete rewrite of Vault-Share v1.x. It uses more of the Google Drive API for lower latency and higher efficiency. The bulk of it is written in Go and WebAssembly to test whether that is a viable platform for Obsidian. It seems to be!

## Initial setup

1. Install the [VaultShare plugin](https://community.obsidian.md/plugins/vaultshare) from **Settings → Community plugins → Browse**, or with the indispensible [BRAT plugin](https://community.obsidian.md/plugins/obsidian42-brat) directly from [GitHub](https://github.com/bobhy/vaultshare).
2. Enable **VaultShare** and open its settings (**Settings → Community plugins → VaultShare**).
3. Review **Sync root folder**. This is the Google Drive folder where VaultShare mirrors your vault. It defaults to your local vault's name, which works for most users.
4. Click **Log in** to connect VaultShare to Google Drive. Your default browser opens to Google's sign-in page.
5. In the browser, choose the Google account you want VaultShare to use, and sign in if prompted.
6. On Google's consent page, review the terms of use and privacy policy, then click **Continue**. Your notes are sent only between your device and your Google Drive—never to a third-party server. (Only Google OAuth sign-in and token refreshes pass through VaultShare's OAuth relay; see **Network and account requirements** below.)
7. Return to Obsidian. On the VaultShare settings page, **Log in** changes to **Log out**, and a confirmation notice appears. Click the notice to dismiss it.

... And that's it! Use Obsidian as you normally would, and VaultShare automatically backs up your local vault to Google Drive.

... But wait, there's more!  To sync with a second device, just install VaultShare on that device and use the same vault name (or set **Sync root folder** to match the first device). VaultShare then keeps both vaults in sync automatically.

### Migrating from Vault-Share v1.x

VaultShare 2 cannot run at the same time as the legacy `vault-share` plugin. If you have v1.x installed, **disable** it in **Settings → Community plugins** before enabling VaultShare 2. If both are enabled, VaultShare 2 displays a notice and stays dormant until you disable v1.x and reload.

## Concepts

### Network and account requirements

- **Google account required:** You need a Google account with Google Drive enabled.
- **Google Drive API:** VaultShare sends your notes and sync metadata directly to Google Drive (`drive.file` scope).
- **OAuth relay (Cloudflare Worker):** Because Obsidian plugins cannot safely store Google's OAuth client secret, VaultShare uses a Cloudflare Worker relay to complete sign-in and refresh your access token. The relay handles your Google OAuth refresh token during sign-in and on each token refresh, so it sees that token in transit, but it does **not** store your token, your Google password, or any of your notes. VaultShare makes no other third-party network requests.

### Security, Google Drive permissions, and duplicates

VaultShare accesses your Google Drive through an [OAuth 2.0 client](https://developers.google.com/workspace/drive/api/guides/api-specific-auth) and the [Google Drive API (v3)](https://developers.google.com/workspace/drive/api/reference/rest/v3). It uses your Google account, so it can only reach files in your Drive that you own or that are shared with you.

VaultShare only accesses files under your configured **Sync root folder** at `My Drive/VaultShare/<syncRoot>/`.

Avoid creating files under that folder with standard Google Drive tools (such as the Drive website or mobile app). VaultShare cannot see those files, and uploading a file with the same name from Obsidian can create duplicates.

Why this happens:
- VaultShare uses Google's `drive.file` OAuth scope. Under this scope, Google only lets the plugin see files and folders that VaultShare itself created (on this device or another device using the same Google account and OAuth client).
- Files you create with standard Drive tools stay invisible to VaultShare, so the plugin does not sync them to your local vault.
- When VaultShare uploads a note with the same name as a file you created directly in Drive, Google allows both files to exist. Google tracks them by internal ID, so it is not confused, but the duplicate names can be confusing for you.
- Parent folders can be duplicated the same way. For example, suppose you upload `My Drive/VaultShare/myRoot/myNote.md` using the Drive website before VaultShare has synced anything. When VaultShare runs its first sync, it cannot see the `VaultShare` or `myRoot` folders you created, so it creates new ones. You end up with two `My Drive/VaultShare` folders, each holding its own distinct version of `myRoot/myNote.md`.
- Once VaultShare creates a file in Drive, you *can* view, edit, or delete it using standard Drive tools, and VaultShare syncs those changes. Visibility to VaultShare depends on which app or tool *first created* the file or folder, not which app or tool changed it last.

### Synchronization and collaboration

While running and connected to Google Drive, VaultShare monitors your vault continuously. When you edit a note locally, the plugin detects the change and uploads it to Google Drive promptly. When another device uploads a change to Drive, VaultShare detects it and downloads the new version to your local vault though not always as promptly.

This process is automatic and normally needs no input from you. To upload and download pending changes immediately, click the [Sync icon](#2-sync-button-middle) or run **VaultShare: Sync changes**.

VaultShare balances three goals:
1. Back up your local changes to Drive before you close Obsidian, so your work is protected against crashes or drive failure.
2. Reflect changes on another device about as fast as you could put one device down and pick up the other. VaultShare is *not* designed for multiple people editing the same note at the exact same moment (use Google Docs for real-time collaboration).
3. Avoid wasting network traffic when nothing is changing.

To balance those goals, VaultShare uses these strategies:
- It asks Google Drive for a compact list of changes since the last check (using the Drive `changes.list` API). This lets the plugin catch up quickly at startup and poll efficiently while idle.
- When Obsidian reports a local edit, VaultShare marks the file as pending and waits briefly before uploading. It uploads sooner if you appear done editing or if another device is active.
- It uses a presence signal to see whether other devices are active and which files they have open, and adjusts its polling speed accordingly.
- When it syncs, it uploads *all* pending local files and downloads *all* changed Drive files together. This keeps cross-file plugins such as Dataview and Tasks consistent even for notes that are not currently open.

### Conflict handling

Each device tracks your local vault files and the Google Drive files under the sync root. It caches local file and Drive metadata locally (in the Sync history database) and compares this with actual file metadata to detect changes.

VaultShare considers a file unchanged when its modification time and content checksum match the last synced version. If only one side changed since the last sync, the plugin updates the other side to match.

If *both* sides changed since the last sync (for example, while one device was offline), a **sync conflict** occurs.

VaultShare handles conflicts according to your [Conflict resolution](#conflict-resolution) settings:
- **Text files** (including Markdown): By default, VaultShare runs an automatic three-way merge, similar to `git merge`. Non-overlapping edits combine cleanly. Overlapping edits are kept in the file inside `<<<<< conflict` / `>>>>> conflict` blocks showing each version alongside the original, and the file is queued for manual review. You can turn off automatic text merging in Settings.
- **Non-text files** (and text files when merging is off): VaultShare applies your chosen **Non-text conflict handling** rule: **Keep newest**, **Keep oldest**, **Keep local**, **Keep Drive**, or **None (manual only)**.
- **Manual resolution**: Whenever VaultShare cannot resolve a conflict automatically, it adds the file to the **Reconcile conflicts** tab so you can inspect the alternatives and pick a winner.

You can open **Reconcile conflicts** by clicking the conflict badge or running **VaultShare: Reconcile conflicts**. For conflict markers inside a note, use **VaultShare: Find next conflict** and **VaultShare: Find previous conflict** to jump between blocks and choose a version, or edit the text directly.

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
Name of the folder created under `My Drive/VaultShare/` where VaultShare mirrors your local vault. Devices using the same sync root folder stay in sync with each other. Most users keep the default (their vault name).

To sync with a different Drive folder, enter its name, click **Apply root**, and then click **Confirm reset**. If you already synced this vault, VaultShare clears its local sync history (cached metadata only—no user files are deleted) and re-matches your notes against the new folder.

**Trash safety check**  
Read-only check of **Settings → Files and links → Deleted files**. VaultShare displays a warning unless Obsidian is set to **Move to Obsidian trash (.trash folder)**. Using Obsidian's `.trash` folder lets the plugin recognize deletions you make while offline instead of treating them as conflicts.

**Max concurrent Drive file workers** *(default: `3`, range: `1–10`)*  
Maximum number of files VaultShare syncs with Google Drive at the same time. Higher values speed up initial syncs and bulk updates, at the cost of higher memory use.

VaultShare allows up to `3` additional HTTP requests beyond this number, so background change checks, peer-presence updates, and conflict actions are not starved behind file transfers.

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
Longest wait between Google Drive change checks while Obsidian is active and no other device appears to be active. If set lower than the minimum in Settings, the minimum is lowered to match it. (If edited directly in `data.json` to a value below the minimum, the maximum is raised to match the minimum on load.)

### Logging

The command `VaultShare: View sync log` opens the plugin log.

**Log severity** *(default: **Info**)*:  
Lowest severity level kept in the sync log (**Debug**, **Info**, **Warning**, or **Error**). **Debug** captures much more detail for troubleshooting.

**Log buffer size** *(default: `500`, range: `50–5000`, step `50`)*:  
Maximum number of recent log entries kept in memory.

### Initial synchronization

**Reset and initialize history from file comparison**:  
Two-step **Reset → Confirm reset** button that clears VaultShare's local sync history and opens the **Initial sync setup** modal so you can choose a policy to re-match your local and Drive files.
Does not sign you out or delete any files (unless you choose to during Initial Sync).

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

### Plugin commands

Open the Obsidian Command Palette (`Ctrl+P` on Windows/Linux, `Cmd+P` on macOS) and type `VaultShare` to run any command. You can also assign shortcuts in **Settings → Hotkeys**.

| Command | Where available | What it does |
| :--- | :--- | :--- |
| **VaultShare: Sync changes** | Anywhere | Saves unsaved edits in open notes, checks Google Drive for recent changes, and waits until pending work finishes. Quiet when everything succeeds; shows a notice if sync is paused, signed out, unreachable, or still has work pending. |
| **VaultShare: View sync status** | Anywhere | Opens (or focuses) the **VaultShare sync status** tab showing engine state, queue backlog and latency, startup catch-up time, active peer devices and polling cadence, conflict counts, repeated sync failures, session counters, and full-scan progress. |
| **VaultShare: View sync log** | Anywhere | Opens (or focuses) the **VaultShare sync log** tab with live and buffered sync log entries, severity filtering (**Debug**, **Info**, **Warning**, **Error**), **Pause** / **Resume**, **Copy**, and **Clear**. |
| **VaultShare: Reconcile conflicts** | Anywhere | Opens (or focuses) the **VaultShare reconcile conflicts** tab so you can inspect and resolve text marker conflicts, multi-version or binary conflicts, and missing-file conflicts. |
| **VaultShare: Find next conflict** | Open note editor | Jumps forward from your cursor (wrapping at the end of the note) to the next conflict marker block, highlights it, and opens the inline resolution bar. |
| **VaultShare: Find previous conflict** | Open note editor | Jumps backward from your cursor (wrapping at the top of the note) to the previous conflict marker block, highlights it, and opens the inline resolution bar. |
| **VaultShare: Pause sync** | Anywhere | Pauses syncing, background polling, and full scans. The paused state persists across Obsidian restarts until you resume. |
| **VaultShare: Resume sync** | Anywhere | Resumes syncing after a manual pause or an automatic safety pause. |
| **VaultShare: Run full scan** | Anywhere | Starts an immediate background comparison of the entire vault against Google Drive to catch anything missed by incremental checks (also runs automatically every 24 hours by default). |
| **VaultShare: Reset sync history and run initial sync** | Anywhere | Clears VaultShare's local sync history while keeping your Google Drive login and files intact, then opens **Initial sync setup** so you can re-match local and Drive files. |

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

1. **Sync** (tooltip **Sync** or **Sync (N pending)**): Runs **VaultShare: Sync changes**, or opens **Initial sync setup** if setup is pending.
2. **VaultShare status**: Shows the engine status icon above—unless you are signed in, initialized, and have unresolved conflicts, in which case VaultShare switches it to a **warning triangle**. Tapping follows this priority: **Settings** (if signed out) → **Initial sync setup** (if awaiting setup) → **VaultShare reconcile conflicts** (if conflicts exist) → **VaultShare sync status**.

> **Note:** On mobile, while you step through conflict markers inside a note, the floating pill temporarily switches to the inline conflict resolution bar so it never covers the resolution buttons.

### Obsidian workspace tab and editor icons

#### Tabs

- **Pulse / waveform**: **VaultShare sync status**
- **Scroll with text**: **VaultShare sync log**
- **Warning triangle**: **VaultShare reconcile conflicts**

#### Inline conflict bar and sync overlay

- **Conflict resolution bar** (top of the editor on desktop, inside the floating pill on mobile when you use **Find next conflict** / **Find previous conflict** or click **Open in editor** from **Reconcile conflicts**):
	- **Version buttons** (**`base`**, **`A1`**, **`A2`**, …): Replace the highlighted conflict block with that version.
	- **Up chevron**: Jump to the **Previous conflict**.
	- **Down chevron**: Jump to the **Next conflict**.
	- **`×`**: Close the resolution bar without editing the note.
- **Synchronizing overlay**: While VaultShare writes an incoming Google Drive update to an open note (or briefly waits for a known update as you open it), the editor temporarily shows a spinning indicator labeled **Synchronizing...** and pauses typing until the write finishes.

## Known limitations and open issues

- **Open issue — no background sync while minimized (Desktop):** On desktop, VaultShare does not sync while the Obsidian window is minimized, even though Obsidian keeps running in the background. Sync resumes automatically when you bring the window back into view. This is an open issue, not a permanent limitation.
- **Cross-platform filename and case collisions ([#6](https://github.com/bobhy/vaultshare/issues/6)):** Files or folders whose names differ only by letter case (for example, `Note.md` and `note.md`) or contain characters disallowed by another OS can collide when you sync between different operating systems. Until proper handling lands, avoid names that differ only by case or use OS-restricted characters.
