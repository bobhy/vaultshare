/**
 * Window and workspace events that drive the Go engine's event-driven sync and
 * best-effort flushing (`sync-engine-design.md` §2; `bridge-ui-design.md`):
 *
 * - `file-open` / `active-leaf-change` / `layout-change` (tab close): save any
 *   dirty open view for the previous active file and call `triggerEventSync`
 *   (flushes dirty local edits and requests a coalesced Drive poll).
 * - `visibilitychange` to hidden: report the window hidden first (so no timer
 *   polls run meanwhile, own Drive presence is cleared, and a late "hidden"
 *   never overrides a newer "visible"), pause the idle timer, then save open
 *   editors and call `flushPending({ poll: false })`.
 * - `visibilitychange` to visible: re-arm the idle timer (sending
 *   `setUserActive(true)` if the user had gone idle), report visible (with
 *   `longAbsence: true` when away >= {@link LONG_ABSENCE_MS}) to wake expired
 *   dirty edits/retries, poll, and (after a long absence) run a local stat diff
 *   + closed-gate drain.
 * - Passive user activity (`pointerdown`, `keydown`, `wheel`, `touchstart`,
 *   `pointermove` on `activeWindow`, throttled by {@link ACTIVITY_THROTTLE_MS}):
 *   transitions idle via `setUserActive(false)` after {@link USER_IDLE_TIMEOUT_MS}
 *   without input and calls `setUserActive(true)` immediately on input after idle.
 * - Desktop (`!Platform.isMobile`) `window` `blur` / `focus`: `blur` schedules
 *   a {@link DESKTOP_BLUR_FLUSH_DELAY_MS} settle flush (`flushPending({ poll: false })`)
 *   without clearing presence (Option B); `focus` cancels it, marks the user
 *   active if idle, and either triggers a long-absence foreground return or
 *   `triggerEventSync({ reason: 'focus' })`.
 * - engine start: {@link reportVisibility}, since a change while the engine
 *   was starting reached no engine.
 * - `window` `online`: call `triggerEventSync({ reason: 'online' })`.
 * - `workspace` `quit`: when `quitFlushTimeoutSec > 0` (converted to ms) and the engine is running,
 *   call `setUserActive(false)` (so Go clears Drive presence within the flush),
 *   save open editors, and run a bounded `flushPending({ poll: true, timeoutMs })`
 *   via Obsidian's `Tasks` queue, then capture the last 5 s of standard
 *   `LogEntry` records into vault `localStorage` (`finally`) so the next
 *   startup replays them at the top of **Sync log**.
 *
 * @packageDocumentation
 */

import { type App, Platform, type Plugin, TextFileView } from 'obsidian';
import type {
	FlushPendingRequest,
	FlushResult,
	LogEntry,
	TriggerEventSyncRequest,
} from './settings.generated';
import { saveFileEditors, saveOpenEditors } from './ui/flush-pending';
import { parseLogEntries } from './wasm/validators';

/** Vault-scoped `localStorage` key storing the last 5 s of logs captured on quit. */
export const PREV_QUIT_LOGS_KEY = 'vaultshare:prevQuitLogs';

/** Duration away after which returning to foreground triggers a local stat diff + closed-gate drain. */
export const LONG_ABSENCE_MS = 300_000;

/** Delay after desktop window blur before flushing open editors (avoids brief focus dips). */
export const DESKTOP_BLUR_FLUSH_DELAY_MS = 10_000;

/** Inactivity duration after which passive user tracking marks the client idle (`T_idle`). */
export const USER_IDLE_TIMEOUT_MS = 300_000;

/** Minimum spacing between passive activity timer re-arms while the user is already active. */
export const ACTIVITY_THROTTLE_MS = 5_000;

const ACTIVITY_EVENTS = ['pointerdown', 'keydown', 'wheel', 'touchstart', 'pointermove'] as const;

const QUIT_LOG_WINDOW_MS = 5000;
const QUIT_LOG_CAPTURE_TIMEOUT_MS = 500;

/** The engine calls the triggers make. */
export interface SyncTriggerTarget {
	/** Flushes dirty local edits and requests a coalesced Drive poll. */
	triggerEventSync(req: TriggerEventSyncRequest): Promise<void>;
	/** Drains pending local edits and High-priority tasks, optionally polling Drive. */
	flushPending(req: FlushPendingRequest): Promise<FlushResult>;
	/** Reads buffered log entries from Go (optional for older test doubles). */
	getLogs?(minSeverity?: string): Promise<LogEntry[]>;
	/** Tells the engine whether the Obsidian window is visible (optionally after a long absence). */
	setVisible(visible: boolean, longAbsence?: boolean): Promise<void>;
	/** Tells the engine whether the user is actively interacting with Obsidian. */
	setUserActive(active: boolean): Promise<void>;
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
	const triggerSync = (req: TriggerEventSyncRequest): void => {
		void target()?.triggerEventSync(req).catch(report(`event sync (${req.reason})`));
	};

	let lastActivePath = plugin.app.workspace.getActiveFile?.()?.path ?? '';
	let awaySinceMs = 0;
	let blurFlushTimer: number | undefined;
	let userActive = true;
	let lastActivityHandledMs = 0;
	let idleTimer: number | undefined;

	const clearBlurTimer = (): void => {
		if (blurFlushTimer !== undefined) {
			window.clearTimeout(blurFlushTimer);
			blurFlushTimer = undefined;
		}
	};
	const clearIdleTimer = (): void => {
		if (idleTimer !== undefined) {
			window.clearTimeout(idleTimer);
			idleTimer = undefined;
		}
	};
	plugin.register?.(() => {
		clearBlurTimer();
		clearIdleTimer();
	});

	const armIdleTimer = (): void => {
		clearIdleTimer();
		if (activeDocument.visibilityState === 'hidden' || !userActive) {
			return;
		}
		idleTimer = window.setTimeout(() => {
			idleTimer = undefined;
			if (activeDocument.visibilityState === 'hidden' || !userActive) {
				return;
			}
			const current = target();
			if (!current) {
				return;
			}
			userActive = false;
			void current.setUserActive(false).catch(report('user idle report'));
		}, USER_IDLE_TIMEOUT_MS);
	};

	const markUserActive = (engine: SyncTriggerTarget | null): void => {
		lastActivityHandledMs = Date.now();
		if (!userActive) {
			userActive = true;
			if (engine) {
				void engine.setUserActive(true).catch(report('user active report'));
			}
		}
		armIdleTimer();
	};

	const onUserActivity = (): void => {
		if (activeDocument.visibilityState === 'hidden') {
			return;
		}
		if (!userActive) {
			markUserActive(target());
			return;
		}
		const now = Date.now();
		if (idleTimer !== undefined && now - lastActivityHandledMs < ACTIVITY_THROTTLE_MS) {
			return;
		}
		lastActivityHandledMs = now;
		armIdleTimer();
	};

	armIdleTimer();
	for (const ev of ACTIVITY_EVENTS) {
		plugin.registerDomEvent(activeWindow, ev, onUserActivity, { passive: true });
	}

	const flushAllLocal = async (engine: SyncTriggerTarget): Promise<void> => {
		await saveOpenEditors(plugin.app);
		await engine.flushPending({ poll: false });
	};

	const saveLeftFileAndSync = (prevPath: string, req: TriggerEventSyncRequest): void => {
		const engine = target();
		if (!engine) {
			return;
		}
		if (!prevPath) {
			void engine.triggerEventSync(req).catch(report(`event sync (${req.reason})`));
			return;
		}
		void saveFileEditors(plugin.app, prevPath)
			.then(() => engine.triggerEventSync(req))
			.catch(report(`event sync on leave (${prevPath})`));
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
			clearIdleTimer();
			if (awaySinceMs === 0) {
				awaySinceMs = Date.now();
			}
			void engine.setVisible(false).catch(report('hidden report'));
			void flushAllLocal(engine).catch(() => {
				// Best effort: the window may be backgrounded before the flush ends.
			});
			return;
		}
		clearBlurTimer();
		const longAbsence = awaySinceMs > 0 && Date.now() - awaySinceMs >= LONG_ABSENCE_MS;
		awaySinceMs = 0;
		markUserActive(engine);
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
				void flushAllLocal(current).catch(() => {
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
			markUserActive(engine);
			if (longAbsence) {
				void engine.setVisible(true, true).catch(report('foreground return'));
			} else {
				triggerSync({ reason: 'focus' });
			}
		});
	}

	plugin.registerDomEvent(activeWindow, 'online', () => {
		triggerSync({ reason: 'online' });
	});
	plugin.registerEvent(
		plugin.app.workspace.on('file-open', (file) => {
			const nextPath = file?.path ?? '';
			const prevPath = lastActivePath && lastActivePath !== nextPath ? lastActivePath : '';
			lastActivePath = nextPath;
			saveLeftFileAndSync(prevPath, { reason: 'open', path: nextPath || undefined });
		}),
	);
	plugin.registerEvent(
		plugin.app.workspace.on('active-leaf-change', () => {
			const nextPath = plugin.app.workspace.getActiveFile?.()?.path ?? '';
			const prevPath = lastActivePath && lastActivePath !== nextPath ? lastActivePath : '';
			lastActivePath = nextPath;
			saveLeftFileAndSync(prevPath, { reason: 'focus' });
		}),
	);
	plugin.registerEvent(
		plugin.app.workspace.on('layout-change', () => {
			const closedPath = lastActivePath && !isPathShown(lastActivePath) ? lastActivePath : '';
			lastActivePath = plugin.app.workspace.getActiveFile?.()?.path ?? '';
			if (closedPath) {
				saveLeftFileAndSync(closedPath, { reason: 'focus' });
			}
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
			clearBlurTimer();
			clearIdleTimer();
			tasks.add(async () => {
				const startedAtMs = Date.now();
				let timer: number | undefined;
				let timedOut = false;
				let flushErr: string | null = null;
				try {
					const outcome = await Promise.race([
						(async () => {
							await engine.setUserActive(false);
							await saveOpenEditors(plugin.app);
							await engine.flushPending({ poll: true, timeoutMs });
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
 * Authoritatively reports the window visibility to a just-started engine: the
 * engine starts hidden until this call tells it whether the window is visible.
 */
export async function reportVisibility(engine: SyncTriggerTarget): Promise<void> {
	await engine.setVisible(activeDocument.visibilityState === 'visible');
}
