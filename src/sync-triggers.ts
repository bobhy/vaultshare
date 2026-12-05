/**
 * Window and workspace events that drive the Go engine's Drive polling and
 * best-effort quit flushing (`sync-engine-design.md` §2; `bridge-ui-design.md`):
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
 * - `workspace` `quit`: when `quitFlushTimeoutMs > 0` and the engine is running,
 *   save open editors and run a bounded `flushAndPoll(timeoutMs)` (Drive poll +
 *   high-priority flush) via Obsidian's `Tasks` queue, then capture the last 5 s
 *   of standard `LogEntry` records into vault `localStorage` (`finally`) so the
 *   next startup replays them at the top of **Sync log**.
 *
 * `file-open` needs no call here: the engine polls on the open vault event.
 * The engine coalesces bursts, so the handlers don't debounce.
 *
 * @packageDocumentation
 */

import type { App, Plugin } from 'obsidian';
import type { LogEntry } from './settings.generated';
import { saveOpenEditors } from './ui/flush-pending';
import type { PollReason } from './wasm/bridge';
import { parseLogEntries } from './wasm/validators';

/** Vault-scoped `localStorage` key storing the last 5 s of logs captured on quit. */
export const PREV_QUIT_LOGS_KEY = 'vaultshare:prevQuitLogs';

const QUIT_LOG_WINDOW_MS = 5000;
const QUIT_LOG_CAPTURE_TIMEOUT_MS = 500;

/** The engine calls the triggers make. */
export interface SyncTriggerTarget {
	/** Sends pending local changes now (the window is being hidden). */
	flushHighPriority(): Promise<unknown>;
	/** Polls Drive and drains pending high-priority work within `timeoutMs`. */
	flushAndPoll(timeoutMs?: number): Promise<unknown>;
	/** Reads buffered log entries from Go (optional for older test doubles). */
	getLogs?(minSeverity?: string): Promise<LogEntry[]>;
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
export function registerSyncTriggers(
	plugin: Plugin,
	target: () => SyncTriggerTarget | null,
	quitFlushTimeoutMs?: () => number,
): void {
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
	plugin.registerEvent(
		plugin.app.workspace.on('quit', (tasks) => {
			const timeoutMs = quitFlushTimeoutMs?.() ?? 0;
			if (timeoutMs <= 0) {
				return;
			}
			const engine = target();
			if (!engine) {
				return;
			}
			tasks.add(async () => {
				const startedAtMs = Date.now();
				let timer: number | undefined;
				let timedOut = false;
				let flushErr: string | null = null;
				try {
					const outcome = await Promise.race([
						(async () => {
							await saveOpenEditors(plugin.app);
							await engine.flushAndPoll(timeoutMs);
							return 'done' as const;
						})(),
						new Promise<'timeout'>((resolve) => {
							timer = window.setTimeout(() => resolve('timeout'), timeoutMs);
						}),
					]);
					if (outcome === 'timeout') {
						timedOut = true;
					}
				} catch (err: unknown) {
					flushErr = err instanceof Error ? err.message : String(err);
				} finally {
					if (timer !== undefined) {
						window.clearTimeout(timer);
					}
					await captureQuitLogs(plugin.app, engine, startedAtMs, timeoutMs, timedOut, flushErr);
				}
			});
		}),
	);
}

/**
 * Captures the last 5 seconds of Go's in-memory log buffer (plus any quit
 * timeout/error entry) into vault-scoped `localStorage` for next-startup replay.
 */
async function captureQuitLogs(
	app: App,
	engine: SyncTriggerTarget,
	startedAtMs: number,
	timeoutMs: number,
	timedOut: boolean,
	flushErr: string | null,
): Promise<void> {
	const now = Date.now();
	const cutoff = now - QUIT_LOG_WINDOW_MS;
	let recent: LogEntry[] = [];

	if (engine.getLogs) {
		let capTimer: number | undefined;
		try {
			const all = await Promise.race([
				engine.getLogs('DEBUG'),
				new Promise<LogEntry[]>((resolve) => {
					capTimer = window.setTimeout(() => resolve([]), QUIT_LOG_CAPTURE_TIMEOUT_MS);
				}),
			]);
			recent = all.filter((e) => e.timestampMs >= cutoff);
		} catch {
			// Best effort: still record the quit entry and any timeout/error below.
		} finally {
			if (capTimer !== undefined) {
				window.clearTimeout(capTimer);
			}
		}
	}

	recent.push({
		timestampMs: startedAtMs,
		severity: 'INFO',
		message: 'Quitting Obsidian; flushing pending sync',
		detail: `timeout ${timeoutMs}ms`,
	});
	recent.sort((a, b) => a.timestampMs - b.timestampMs);

	if (timedOut) {
		recent.push({
			timestampMs: now,
			severity: 'WARNING',
			message: 'Quit flush timed out',
		});
	} else if (flushErr) {
		recent.push({
			timestampMs: now,
			severity: 'WARNING',
			message: 'Quit flush failed',
			detail: flushErr,
		});
	}

	try {
		app.saveLocalStorage(PREV_QUIT_LOGS_KEY, recent);
	} catch {
		// Best effort on shutdown.
	}
}

/**
 * Reads and clears any quit-tail log entries saved during the previous
 * session so they can be replayed into the new session's log on startup.
 */
export function takePreviousQuitLogs(app: App): LogEntry[] {
	let raw: unknown;
	try {
		raw = app.loadLocalStorage(PREV_QUIT_LOGS_KEY);
		app.saveLocalStorage(PREV_QUIT_LOGS_KEY, null);
	} catch {
		return [];
	}
	if (raw == null) {
		return [];
	}
	try {
		return parseLogEntries(raw);
	} catch {
		// Ignore malformed or stale localStorage payloads.
		return [];
	}
}

/**
 * Tells a just-started engine whether the window is visible now: the engine
 * assumes visible, and a hide during startup reached no engine.
 */
export async function reportVisibility(engine: SyncTriggerTarget): Promise<void> {
	await engine.setVisible(activeDocument.visibilityState === 'visible');
}
