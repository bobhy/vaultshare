/**
 * Window and workspace events that drive the Go engine's Drive polling and
 * best-effort flushing (`sync-engine-design.md` §2; `bridge-ui-design.md`):
 *
 * - `active-leaf-change` / `layout-change` (leaving a file): save any open view
 *   for the previous active file and flush its debounce (`flushPath`), then
 *   ask for a Drive poll (`'focus'`).
 * - `visibilitychange` to hidden: report the window hidden first (so no timer
 *   polls run meanwhile and a late "hidden" never overrides a newer "visible"),
 *   then save open editors and flush high-priority sync (`flushHighPriority`).
 * - `visibilitychange` to visible: report visible (with `longAbsence: true`
 *   when away >= {@link LONG_ABSENCE_MS}) to restart polling and, after a long
 *   absence, run a local stat diff + closed-gate drain.
 * - Desktop (`!Platform.isMobile`) `window` `blur` / `focus`: `blur` schedules
 *   a {@link DESKTOP_BLUR_FLUSH_DELAY_MS} settle flush of open editors; `focus`
 *   cancels it and either triggers a long-absence foreground return or a
 *   `'focus'` poll.
 * - engine start: {@link reportVisibility}, since a change while the engine
 *   was starting reached no engine.
 * - `window` `online`: ask for a poll (`'online'`).
 * - `workspace` `quit`: when `quitFlushTimeoutMs > 0` and the engine is running,
 *   save open editors and run a bounded `flushAndPoll(timeoutMs)` (Drive poll +
 *   high-priority flush) via Obsidian's `Tasks` queue, then capture the last 5 s
 *   of standard `LogEntry` records into vault `localStorage` (`finally`) so the
 *   next startup replays them at the top of **Sync log**.
 *
 * The engine coalesces poll bursts, so the handlers don't debounce polls.
 *
 * @packageDocumentation
 */

import { type App, Platform, type Plugin, TextFileView } from 'obsidian';
import type { LogEntry } from './settings.generated';
import { saveFileEditors, saveOpenEditors } from './ui/flush-pending';
import type { PollReason } from './wasm/bridge';
import { parseLogEntries } from './wasm/validators';

/** Vault-scoped `localStorage` key storing the last 5 s of logs captured on quit. */
export const PREV_QUIT_LOGS_KEY = 'vaultshare:prevQuitLogs';

/** Duration away after which returning to foreground triggers a local stat diff + closed-gate drain. */
export const LONG_ABSENCE_MS = 300_000;

/** Delay after desktop window blur before flushing open editors (avoids brief focus dips). */
export const DESKTOP_BLUR_FLUSH_DELAY_MS = 10_000;

const QUIT_LOG_WINDOW_MS = 5000;
const QUIT_LOG_CAPTURE_TIMEOUT_MS = 500;

/** The engine calls the triggers make. */
export interface SyncTriggerTarget {
	/** Sends pending local changes now (the window is being hidden). */
	flushHighPriority(): Promise<unknown>;
	/** Flushes any pending local debounce timer for `path` (when leaving a file). */
	flushPath(path: string): Promise<unknown>;
	/** Polls Drive and drains pending high-priority work within `timeoutMs`. */
	flushAndPoll(timeoutMs?: number): Promise<unknown>;
	/** Reads buffered log entries from Go (optional for older test doubles). */
	getLogs?(minSeverity?: string): Promise<LogEntry[]>;
	/** Tells the engine whether the Obsidian window is visible (optionally after a long absence). */
	setVisible(visible: boolean, longAbsence?: boolean): Promise<void>;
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

	let lastActivePath = plugin.app.workspace.getActiveFile?.()?.path ?? '';
	let awaySinceMs = 0;
	let blurFlushTimer: number | undefined;

	const clearBlurTimer = (): void => {
		if (blurFlushTimer !== undefined) {
			window.clearTimeout(blurFlushTimer);
			blurFlushTimer = undefined;
		}
	};
	plugin.register?.(() => clearBlurTimer());

	const flushAllOpen = async (engine: SyncTriggerTarget): Promise<void> => {
		await saveOpenEditors(plugin.app);
		await engine.flushHighPriority();
	};

	const flushLeftFile = (prevPath: string): void => {
		const engine = target();
		if (!engine || !prevPath) {
			return;
		}
		void saveFileEditors(plugin.app, prevPath)
			.then(() => engine.flushPath(prevPath))
			.catch(report(`flush on leave (${prevPath})`));
	};

	const isPathShown = (path: string): boolean => {
		let shown = false;
		plugin.app.workspace.iterateAllLeaves((leaf) => {
			if (leaf.view instanceof TextFileView && leaf.view.file?.path === path) {
				shown = true;
			}
		});
		return shown;
	};

	plugin.registerDomEvent(activeDocument, 'visibilitychange', () => {
		const engine = target();
		if (!engine) {
			return;
		}
		if (activeDocument.visibilityState === 'hidden') {
			clearBlurTimer();
			if (awaySinceMs === 0) {
				awaySinceMs = Date.now();
			}
			void engine.setVisible(false).catch(report('hidden report'));
			void flushAllOpen(engine).catch(() => {
				// Best effort: the window may be backgrounded before the flush ends.
			});
			return;
		}
		clearBlurTimer();
		const longAbsence = awaySinceMs > 0 && Date.now() - awaySinceMs >= LONG_ABSENCE_MS;
		awaySinceMs = 0;
		void engine.setVisible(true, longAbsence).catch(report('visible report'));
	});

	if (!Platform.isMobile) {
		plugin.registerDomEvent(activeWindow, 'blur', () => {
			const engine = target();
			if (!engine) {
				return;
			}
			if (awaySinceMs === 0) {
				awaySinceMs = Date.now();
			}
			if (blurFlushTimer !== undefined) {
				return;
			}
			blurFlushTimer = window.setTimeout(() => {
				blurFlushTimer = undefined;
				const current = target();
				if (!current) {
					return;
				}
				void flushAllOpen(current).catch(() => {
					// Best effort on window blur.
				});
			}, DESKTOP_BLUR_FLUSH_DELAY_MS);
		});

		plugin.registerDomEvent(activeWindow, 'focus', () => {
			clearBlurTimer();
			const engine = target();
			if (!engine) {
				awaySinceMs = 0;
				return;
			}
			const longAbsence = awaySinceMs > 0 && Date.now() - awaySinceMs >= LONG_ABSENCE_MS;
			awaySinceMs = 0;
			if (longAbsence) {
				void engine.setVisible(true, true).catch(report('foreground return'));
			} else {
				poll('focus');
			}
		});
	}

	plugin.registerDomEvent(activeWindow, 'online', () => {
		poll('online');
	});
	plugin.registerEvent(
		plugin.app.workspace.on('active-leaf-change', () => {
			const nextPath = plugin.app.workspace.getActiveFile?.()?.path ?? '';
			if (lastActivePath && lastActivePath !== nextPath) {
				flushLeftFile(lastActivePath);
			}
			lastActivePath = nextPath;
			poll('focus');
		}),
	);
	plugin.registerEvent(
		plugin.app.workspace.on('layout-change', () => {
			if (lastActivePath && !isPathShown(lastActivePath)) {
				flushLeftFile(lastActivePath);
			}
			lastActivePath = plugin.app.workspace.getActiveFile?.()?.path ?? '';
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
