/**
 * The "Flush pending sync" action, shared by the command, the pending-work
 * indicator and the Sync status page: save open editors, ask the engine for a
 * Drive poll, and wait until this device's changes are sent and what the poll
 * found is applied (`GoWasmBridge.flushAndPoll`).
 *
 * When sync is paused or signed out nothing can be sent, so the action only
 * says why. A successful flush shows no notice: the indicator going inactive
 * is the confirmation.
 *
 * @packageDocumentation
 */

import { type App, Notice, TextFileView } from 'obsidian';
import type { FlushResult, GlobalStatusEvent } from '../settings.generated';

/** The engine call the action makes. */
export interface FlushTarget {
	flushAndPoll(): Promise<FlushResult>;
}

/** Notice texts, exported for tests. @internal */
export const FLUSH_NOTICES = {
	paused: "Sync is paused, so pending changes can't be sent.",
	signedOut: "Signed out of Google Drive, so pending changes can't be sent.",
	notDrained: 'Some changes are still waiting to be sent. VaultShare keeps trying.',
} as const;

/**
 * Runs the flush. `status` is the engine's latest global status; returns
 * whether everything was sent and applied.
 */
export async function flushPendingSync(
	app: App,
	engine: FlushTarget,
	status: GlobalStatusEvent,
): Promise<boolean> {
	if (status.needsLogin) {
		new Notice(FLUSH_NOTICES.signedOut, 0);
		return false;
	}
	if (status.paused) {
		new Notice(FLUSH_NOTICES.paused, 0);
		return false;
	}
	await saveOpenEditors(app);
	const res = await engine.flushAndPoll();
	if (!res.drained) {
		new Notice(FLUSH_NOTICES.notDrained, 0);
	}
	return res.drained;
}

/**
 * Saves every open text view, so typing still in Obsidian's 2 s save buffer
 * reaches the vault (and the engine) before the flush.
 */
async function saveOpenEditors(app: App): Promise<void> {
	const saves: Promise<void>[] = [];
	app.workspace.iterateAllLeaves((leaf) => {
		if (leaf.view instanceof TextFileView) {
			saves.push(leaf.view.save().catch(() => undefined));
		}
	});
	await Promise.all(saves);
}
