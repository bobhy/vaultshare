/**
 * Window and workspace events that drive the Go engine's Drive polling
 * (`sync-engine-design.md` §2; `bridge-ui-design.md`, lifecycle):
 *
 * - `visibilitychange` to hidden: report the window hidden, so no timer polls
 *   run meanwhile, and flush pending high-priority sync (best effort). The
 *   report goes first, not after the flush, so a late "hidden" can never
 *   override a newer "visible".
 * - engine start: {@link reportVisibility}, since a change while the engine
 *   was starting reached no engine.
 * - `visibilitychange` to visible: ask for a poll (`'visible'`; Go also
 *   restarts its poll timer).
 * - `window` `online`: ask for a poll (`'online'`).
 * - `active-leaf-change`: ask for a poll (`'focus'`).
 *
 * `file-open` needs no call here: the engine polls on the open vault event.
 * The engine coalesces bursts, so the handlers don't debounce.
 *
 * @packageDocumentation
 */

import type { Plugin } from 'obsidian';
import type { PollReason } from './wasm/bridge';

/** The engine calls the triggers make. */
export interface SyncTriggerTarget {
	/** Sends pending local changes now (the window is being hidden). */
	flushHighPriority(): Promise<unknown>;
	/** Tells the engine whether the Obsidian window is visible. */
	setVisible(visible: boolean): Promise<void>;
	/** Asks for a Drive poll soon (`visible` also restarts the poll timer). */
	requestPoll(reason: PollReason): Promise<void>;
}

/**
 * Registers the triggers on `plugin` (removed with it on unload). `target`
 * returns the engine, or `null` while it isn't running: a trigger must never be
 * what starts the Wasm runtime.
 */
export function registerSyncTriggers(plugin: Plugin, target: () => SyncTriggerTarget | null): void {
	const report = (what: string) => (err: unknown) => {
		console.error(`VaultShare: ${what} failed:`, err);
	};
	const poll = (reason: PollReason): void => {
		void target()?.requestPoll(reason).catch(report(`poll request (${reason})`));
	};

	plugin.registerDomEvent(activeDocument, 'visibilitychange', () => {
		const engine = target();
		if (!engine) {
			return;
		}
		if (activeDocument.visibilityState === 'hidden') {
			void engine.setVisible(false).catch(report('hidden report'));
			void engine.flushHighPriority().catch(() => {
				// Best effort: the window may be backgrounded before the flush ends.
			});
			return;
		}
		poll('visible');
	});
	plugin.registerDomEvent(activeWindow, 'online', () => {
		poll('online');
	});
	plugin.registerEvent(
		plugin.app.workspace.on('active-leaf-change', () => {
			poll('focus');
		}),
	);
}

/**
 * Tells a just-started engine whether the window is visible now: the engine
 * assumes visible, and a hide during startup reached no engine.
 */
export async function reportVisibility(engine: SyncTriggerTarget): Promise<void> {
	await engine.setVisible(activeDocument.visibilityState === 'visible');
}
