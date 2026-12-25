# Obsidian VaultShare 2.0 Plugin

Shares local vault with Google Drive and, through it, to other Obsidian devices with access to the same Drive folder.

Sharing even a single vault provides a durable backup in Drive.

It is a complete rewrite of Vault-Share V 1.x, using name VaultShare V2.x for ease of migration.  It uses more efficient Drive APIs and is written in Go / Wasm and Typescript to see whether that's a viable platform.

"sharing"  What we're doing with vault data between local and Google Drive, and among multiple devices referencing the same folder in Google Drive
"peer" One of potentially many devices with a local vault sharing to the same Google Drive folder

The plugin has limited access to your Google Drive.  It uses your Google Drive login, but can only read or delete Drive files that it itself has written.  

## Initial setup
1. Install [VaultShare plugin](https://community.obsidian.md/plugins/vault-share) from the Browse button in Community Plugins in Obsidian Settings, 
or by  the indispensible [BRAT plugin](https://community.obsidian.md/plugins/obsidian42-brat) directly from [Github](https://github.com/bobhy/vaultshare).
2. Enable the plugin and open its Settings
3. Under settings,
    1. review the Sync root folder: this is the folder under which VaultShare will mirror your vault, and it defaults to the name of your local vault.
	2. click "Log in". 

Your default browser will open at a login page for Google.  

4. In the browser, click on the Google account you want the plugin to use, and provide the password or other credential if prompted.
5. In the second, consent page, review the plugin's terms of use and privacy policy (pretty innocuous - we don't handle any user data on any third-party server), then click "Continue".

This should bring you back to Obsidian, with the plugin now logged in to Google Drive.  On the plugin Settings page, the "Log in" button has changed to "Log out" and there will be a popup notice which you should click on to dismiss when you're done.

The plugin will remain logged in across many Obsidian sessions, but you can log out at any time by clicking "Log out" again.

... And that's it!  Proceed to use Obsidian as you normally would and Google Drive will accumulate a backup copy of your entire local vault.  

... But wait, there's more!  If you install the  plugin on another device that has a local vault of the same name, or if you change the Sync root folder to match the first device, the second device's local vault will be synchronized with the first! Changes you make on either device will automatically appear on the other.  Though not immediately: see below for caveats.

## Routine use
This plugin is highly dependent on the specifics of the Google Drive API, this allows it to be efficient but also means it's not likely to be adapted to other cloud storage providers, such as Dropbox, in the forseeable future.  But it's open source: if you have a hankering to tackle an adaptation, I'm glad to talk about it.

Some of the consequences of Google Drive API are described below.
### Security and Google Drive permissions


### Conflict handling
### Synchronization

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

Open **Settings → Community plugins → VaultShare** to configure sync behavior. Most changes apply
immediately without restarting Obsidian.

### Drive

Settings for the connection to Google Drive

**Google Drive account**  
Sign in (**Log in**) or sign out (**Log out**) of the Google account used
for syncing. Shows whether you are currently connected. 

**Sync root folder** *(default: your vault's name)*  
Name of the folder created under `My Drive/VaultShare/`. Leave blank to use your vault's name (with Drive-disallowed characters replaced by `-`). Changing it requires a two-step **Apply root → Confirm reset**; VaultShare resets its local sync history and re-matches your notes against the new folder without deleting any files.

**Trash safety check**:  
Read-only status check for **Settings → Files and links → Deleted files**.
Warns you unless Obsidian is set to **Move to Obsidian trash (.trash folder)**, which is recommended so
deletions made offline can still be recognized safely.

**Max concurrent Drive file workers** *(default: `3`, range: `1–10`)*:   
Maximum number of files synced
with Google Drive at the same time. Raising it speeds up large initial syncs or bulk updates, at the
cost of higher memory use and Drive API traffic. VaultShare allows up to `3` extra HTTP requests beyond
this number (default `6`, max `13`) so background change checks, peer-presence updates, and conflict
actions aren't starved behind file transfers.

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

VaultShare automatically adjusts how often it checks Google Drive for changes based on whether other
devices are active in the same sync root folder on Google Drive.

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

