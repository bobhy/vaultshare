/**
 * The "Flush pending sync" action, shared by the command, the pending-work
 * indicator and the Sync status page: save open editors, ask the engine for a
 * Drive poll, and wait until this device's changes are sent and what the poll
 * found is applied (`GoWasmBridge.flushPending`).
 *
 * When the engine isn't running, sync is paused or signed out, nothing can be
 * sent, so the action only says why. A successful flush shows no notice: the
 * indicator going inactive is the confirmation. Otherwise one notice says what
 * didn't happen: Drive unreachable, work still pending, or the Drive check
 * deferred behind a running Full Scan.
 *
 * @packageDocumentation
 */

import { type App, Notice, TextFileView } from 'obsidian';
import {
	DRIVE_CHECK,
	type FlushPendingRequest,
	type FlushResult,
	type GlobalStatusEvent,
} from '../settings.generated';

/** The engine call the action makes. */
export interface FlushTarget {
	/** Sends pending work, checks Drive and waits (`GoWasmBridge.flushPending`). */
	flushPending(req: FlushPendingRequest): Promise<FlushResult>;
}

/** Notice texts, exported for tests. @internal */
export const FLUSH_NOTICES = {
	notRunning: "VaultShare isn't running yet, so pending changes can't be sent.",
	awaitingInitialSync: 'Choose how to initialize VaultShare sync before syncing.',
	paused: "Sync is paused, so pending changes can't be sent.",
	signedOut: "Signed out of Google Drive, so pending changes can't be sent.",
	notDrained: 'Some changes are still waiting to be sent. VaultShare keeps trying.',
	driveFailed: "Couldn't reach Google Drive, so changes from other devices weren't checked. VaultShare keeps trying.",
	deferred: 'Your changes are sent. A full scan is running, so Drive is checked for changes from other devices when it finishes.',
} as const;

/**
 * Runs the flush. `engine` is null while the engine isn't running; `status`
 * is its latest global status. Returns whether everything was sent and Drive
 * was checked.
 */
export async function flushPendingSync(
	app: App,
	engine: FlushTarget | null,
	status: GlobalStatusEvent,
): Promise<boolean> {
	if (!engine) {
		new Notice(FLUSH_NOTICES.notRunning, 0);
		return false;
	}
	if (status.needsLogin) {
		new Notice(FLUSH_NOTICES.signedOut, 0);
		return false;
	}
	if (status.awaitingInitialSync) {
		new Notice(FLUSH_NOTICES.awaitingInitialSync, 0);
		return false;
	}
	if (status.paused) {
		new Notice(FLUSH_NOTICES.paused, 0);
		return false;
	}
	await saveOpenEditors(app);
	let res: FlushResult;
	try {
		res = await engine.flushPending({ poll: true });
	} catch (err: unknown) {
		console.error('VaultShare flush failed:', err);
		res = { drained: false, driveCheck: '' };
	}
	const notice = flushNotice(res);
	if (notice) {
		new Notice(notice, 0);
	}
	return res.drained && res.driveCheck === DRIVE_CHECK.done;
}

/** The one notice for a flush result, or null when all went well. */
function flushNotice(res: FlushResult): string | null {
	if (res.driveCheck === DRIVE_CHECK.failed) {
		return FLUSH_NOTICES.driveFailed;
	}
	if (!res.drained) {
		return FLUSH_NOTICES.notDrained;
	}
	if (res.driveCheck === DRIVE_CHECK.deferred) {
		return FLUSH_NOTICES.deferred;
	}
	return null;
}

/**
 * Saves every open text view, so typing still in Obsidian's 2 s save buffer
 * reaches the vault (and the engine) before the flush.
 */
export async function saveOpenEditors(app: App): Promise<void> {
	const saves: Promise<void>[] = [];
	app.workspace.iterateAllLeaves((leaf) => {
		if (leaf.view instanceof TextFileView) {
			saves.push(leaf.view.save().catch(() => undefined));
		}
	});
	await Promise.all(saves);
}

/**
 * Saves any open text view showing `path`, so edits still in Obsidian's 2 s
 * save buffer reach the vault before a per-path flush runs.
 */
export async function saveFileEditors(app: App, path: string): Promise<void> {
	const saves: Promise<void>[] = [];
	app.workspace.iterateAllLeaves((leaf) => {
		if (leaf.view instanceof TextFileView && leaf.view.file?.path === path) {
			saves.push(leaf.view.save().catch(() => undefined));
		}
	});
	await Promise.all(saves);
}
