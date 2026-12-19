/**
 * Unit tests for the engine's poll and visibility triggers.
 *
 * @packageDocumentation
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { LogEntry } from './settings.generated';
import {
	ACTIVITY_THROTTLE_MS,
	DESKTOP_BLUR_FLUSH_DELAY_MS,
	LONG_ABSENCE_MS,
	PREV_QUIT_LOGS_KEY,
	registerSyncTriggers,
	reportVisibility,
	type SyncTriggerTarget,
	takePreviousQuitLogs,
	USER_IDLE_TIMEOUT_MS,
} from './sync-triggers';
import { makeFakePlugin, makeTextFileView, setPlatformMode } from './test-helpers';

function fakeEngine(): { engine: SyncTriggerTarget; calls: string[] } {
	const calls: string[] = [];
	const engine: SyncTriggerTarget = {
		triggerEventSync: (req) => {
			calls.push(`triggerEventSync(${req.reason}${req.path ? `:${req.path}` : ''})`);
			return Promise.resolve();
		},
		flushPending: (req) => {
			calls.push(`flushPending(poll=${String(req.poll)}${req.timeoutMs !== undefined ? `,${req.timeoutMs}` : ''})`);
			return Promise.resolve({ drained: true, driveCheck: 'done' });
		},
		setVisible: (visible, longAbsence) => {
			calls.push(`setVisible(${String(visible)}${longAbsence ? ',long' : ''})`);
			return Promise.resolve();
		},
		setUserActive: (active) => {
			calls.push(`setUserActive(${String(active)})`);
			return Promise.resolve();
		},
	};
	return { engine, calls };
}

describe('registerSyncTriggers', () => {
	let visState = 'visible';
	let origVisDesc: PropertyDescriptor | undefined;
	const doc = {
		get visibilityState() {
			return visState;
		},
		set visibilityState(v: string) {
			visState = v;
		},
	};
	beforeEach(() => {
		vi.useFakeTimers();
		setPlatformMode('desktop');
		visState = 'visible';
		origVisDesc = Object.getOwnPropertyDescriptor(window.document, 'visibilityState');
		Object.defineProperty(window.document, 'visibilityState', {
			configurable: true,
			get: () => visState,
		});
	});
	afterEach(() => {
		vi.useRealTimers();
		setPlatformMode('desktop');
		if (origVisDesc) {
			Object.defineProperty(window.document, 'visibilityState', origVisDesc);
		} else {
			Reflect.deleteProperty(window.document, 'visibilityState');
		}
		vi.unstubAllGlobals();
	});

	it.each([
		{ name: 'window hidden', event: 'visibilitychange', state: 'hidden', want: ['setVisible(false)', 'flushPending(poll=false)'] },
		{ name: 'window shown', event: 'visibilitychange', state: 'visible', want: ['setVisible(true)'] },
		{ name: 'back online', event: 'online', state: 'visible', want: ['triggerEventSync(online)'] },
		{ name: 'active editor changed', event: 'active-leaf-change', state: 'visible', want: ['triggerEventSync(focus)'] },
	])('$name', async ({ event, state, want }) => {
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);
		doc.visibilityState = state;
		await fire(event);
		expect(calls).toEqual(want);
	});

	it('saves open editors before flushPending({ poll: false }) when window is hidden', async () => {
		const order: string[] = [];
		const save = vi.fn(() => {
			order.push('save');
			return Promise.resolve();
		});
		const { plugin, fire } = makeFakePlugin([makeTextFileView({ path: 'a.md', save })]);
		const { engine } = fakeEngine();
		engine.setVisible = (v) => {
			order.push(`setVisible(${String(v)})`);
			return Promise.resolve();
		};
		engine.flushPending = (req) => {
			order.push(`flushPending(poll=${String(req.poll)})`);
			return Promise.resolve({ drained: true, driveCheck: 'done' });
		};
		registerSyncTriggers(plugin, () => engine);
		doc.visibilityState = 'hidden';
		await fire('visibilitychange');
		expect(order).toEqual(['setVisible(false)', 'save', 'flushPending(poll=false)']);
	});

	it('reports longAbsence=true when returning after >= LONG_ABSENCE_MS', async () => {
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);

		doc.visibilityState = 'hidden';
		await fire('visibilitychange');
		vi.advanceTimersByTime(LONG_ABSENCE_MS);
		doc.visibilityState = 'visible';
		await fire('visibilitychange');

		expect(calls).toEqual(['setVisible(false)', 'flushPending(poll=false)', 'setVisible(true,long)']);
	});

	it('saves the left file and triggers event sync on active-leaf-change, file-open, and closing the active tab', async () => {
		let active: string | null = 'a.md';
		const saveA = vi.fn(() => Promise.resolve());
		const saveB = vi.fn(() => Promise.resolve());
		const views = [
			makeTextFileView({ path: 'a.md', save: saveA }),
			makeTextFileView({ path: 'b.md', save: saveB }),
		];
		const { plugin, fire } = makeFakePlugin(views, () => active);
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);

		// Switch from a.md to b.md -> saves a.md and triggers event sync.
		active = 'b.md';
		await fire('active-leaf-change');
		expect(saveA).toHaveBeenCalledTimes(1);
		expect(saveB).not.toHaveBeenCalled();
		expect(calls).toEqual(['triggerEventSync(focus)']);

		// File open passes opened path in triggerEventSync({ reason: 'open', path }).
		calls.length = 0;
		await fire('file-open', { path: 'c.md' });
		expect(saveB).toHaveBeenCalledTimes(1);
		expect(calls).toEqual(['triggerEventSync(open:c.md)']);

		// Close c.md tab -> layout-change triggers focus event sync.
		calls.length = 0;
		await fire('layout-change');
		expect(calls).toEqual(['triggerEventSync(focus)']);
	});

	it('desktop blur flushes after settle delay unless focus returns quickly, and focus after long absence triggers longAbsence', async () => {
		const save = vi.fn(() => Promise.resolve());
		const { plugin, fire } = makeFakePlugin([makeTextFileView({ path: 'a.md', save })]);
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);

		// Brief blur (< delay): cancelled on focus.
		await fire('blur');
		vi.advanceTimersByTime(DESKTOP_BLUR_FLUSH_DELAY_MS - 100);
		await fire('focus');
		vi.advanceTimersByTime(500);
		expect(save).not.toHaveBeenCalled();
		expect(calls).toEqual(['triggerEventSync(focus)']);

		// Sustained blur (>= LONG_ABSENCE_MS): flushes after delay without polling or clearing presence;
		// crossing USER_IDLE_TIMEOUT_MS transitions idle; focus restores active + longAbsence return.
		calls.length = 0;
		await fire('blur');
		await vi.advanceTimersByTimeAsync(DESKTOP_BLUR_FLUSH_DELAY_MS);
		expect(save).toHaveBeenCalledTimes(1);
		expect(calls).toEqual(['flushPending(poll=false)']);

		vi.advanceTimersByTime(LONG_ABSENCE_MS);
		expect(calls).toEqual(['flushPending(poll=false)', 'setUserActive(false)']);

		await fire('focus');
		expect(calls).toEqual([
			'flushPending(poll=false)',
			'setUserActive(false)',
			'setUserActive(true)',
			'setVisible(true,long)',
		]);
	});

	it('mobile skips desktop blur and focus listeners', async () => {
		setPlatformMode('mobile');
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);

		await fire('blur');
		await vi.advanceTimersByTimeAsync(DESKTOP_BLUR_FLUSH_DELAY_MS + 100);
		await fire('focus');
		expect(calls).toEqual([]);
	});

	it('reports hidden even when the flush fails', async () => {
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		engine.flushPending = () => Promise.reject(new Error('offline'));
		registerSyncTriggers(plugin, () => engine);
		doc.visibilityState = 'hidden';
		await fire('visibilitychange');
		expect(calls).toEqual(['setVisible(false)']);
	});

	it.each([
		{
			name: 'hidden',
			state: 'hidden',
			wantAfterStart: ['setVisible(false)', 'flushPending(poll=false)', 'triggerEventSync(online)', 'triggerEventSync(focus)'],
		},
		{
			name: 'visible',
			state: 'visible',
			wantAfterStart: ['setVisible(true)', 'triggerEventSync(online)', 'triggerEventSync(focus)'],
		},
	])('does nothing while not running, and reaches engine once started ($name)', async ({ state, wantAfterStart }) => {
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		let running = false;
		registerSyncTriggers(plugin, () => (running ? engine : null));
		doc.visibilityState = state;
		const events = ['visibilitychange', 'online', 'active-leaf-change'];
		for (const event of events) {
			await fire(event);
		}
		expect(calls).toEqual([]);
		running = true;
		for (const event of events) {
			await fire(event);
		}
		expect(calls).toEqual(wantAfterStart);
	});

	it.each([
		{ state: 'hidden', want: ['setVisible(false)'] },
		{ state: 'visible', want: ['setVisible(true)'] },
	])('reportVisibility at engine start ($state)', async ({ state, want }) => {
		const { engine, calls } = fakeEngine();
		doc.visibilityState = state;
		await reportVisibility(engine);
		expect(calls).toEqual(want);
	});

	it('on quit with timeout > 0 saves open editors and runs bounded flushPending({ poll: true, timeoutMs })', async () => {
		const save = vi.fn(() => Promise.resolve());
		const { plugin, fire } = makeFakePlugin([makeTextFileView({ path: 'a.md', save })]);
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine, () => 5000);

		const added: Promise<unknown>[] = [];
		const tasks = {
			add: (cb: () => Promise<unknown>) => {
				added.push(cb());
			},
		};
		await fire('quit', tasks);
		expect(added).toHaveLength(1);
		await Promise.all(added);
		expect(save).toHaveBeenCalledTimes(1);
		expect(calls).toEqual(['setUserActive(false)', 'flushPending(poll=true,5000)']);
	});

	it('on quit with timeout 0 or stopped engine registers no quit task', async () => {
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		let timeout = 0;
		let running = true;
		registerSyncTriggers(
			plugin,
			() => (running ? engine : null),
			() => timeout,
		);

		const add = vi.fn();
		await fire('quit', { add });
		expect(add).not.toHaveBeenCalled();

		timeout = 5000;
		running = false;
		await fire('quit', { add });
		expect(add).not.toHaveBeenCalled();
		expect(calls).toEqual([]);
	});

	it('captures last 5 s of logs on quit (even on error) and replays them on next startup', async () => {
		const now = Date.now();
		const { plugin, fire } = makeFakePlugin();
		const { engine } = fakeEngine();
		engine.flushPending = () => Promise.reject(new Error('drive unreachable'));
		engine.getLogs = () =>
			Promise.resolve<LogEntry[]>([
				{ timestampMs: now - 20_000, severity: 'INFO', message: 'old log' },
				{ timestampMs: now - 1_000, severity: 'INFO', message: 'recent quit log' },
			]);
		registerSyncTriggers(plugin, () => engine, () => 5000);

		const added: Promise<unknown>[] = [];
		await fire('quit', {
			add: (cb: () => Promise<unknown>) => {
				added.push(cb());
			},
		});
		await Promise.all(added);

		const saved = plugin.app.loadLocalStorage(PREV_QUIT_LOGS_KEY) as LogEntry[];
		expect(saved.map((e) => e.message)).toEqual([
			'recent quit log',
			'Quitting Obsidian; flushing pending sync',
			'Quit flush failed',
		]);

		const replayed = takePreviousQuitLogs(plugin.app);
		expect(replayed.map((e) => e.message)).toEqual([
			'recent quit log',
			'Quitting Obsidian; flushing pending sync',
			'Quit flush failed',
		]);
		expect(plugin.app.loadLocalStorage(PREV_QUIT_LOGS_KEY)).toBeNull();
	});

	it('registers all five user activity events with passive: true', () => {
		const { plugin, domOptions } = makeFakePlugin();
		const { engine } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);

		for (const ev of ['pointerdown', 'keydown', 'wheel', 'touchstart', 'pointermove']) {
			expect(domOptions.get(ev)).toEqual([{ passive: true }]);
		}
	});

	it('transitions idle after USER_IDLE_TIMEOUT_MS and returns active immediately on input', async () => {
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);

		vi.advanceTimersByTime(USER_IDLE_TIMEOUT_MS - 1);
		expect(calls).toEqual([]);

		vi.advanceTimersByTime(1);
		expect(calls).toEqual(['setUserActive(false)']);

		// Input immediately exits idle without waiting for ACTIVITY_THROTTLE_MS.
		await fire('keydown');
		expect(calls).toEqual(['setUserActive(false)', 'setUserActive(true)']);
	});

	it('throttles repeated activity events while active and postpones idle once throttle expires', async () => {
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);

		// First activity event sets the throttle anchor.
		await fire('pointerdown');
		expect(calls).toEqual([]);

		// Activity just before throttle elapses does not re-arm the idle timer.
		vi.advanceTimersByTime(ACTIVITY_THROTTLE_MS - 1);
		await fire('pointermove');
		expect(calls).toEqual([]);

		// Wait until original idle deadline from pointerdown (ACTIVITY_THROTTLE_MS - 1 already elapsed).
		vi.advanceTimersByTime(USER_IDLE_TIMEOUT_MS - ACTIVITY_THROTTLE_MS + 1);
		expect(calls).toEqual(['setUserActive(false)']);

		// Reset and verify an event after the throttle window DOES postpone idle.
		calls.length = 0;
		await fire('keydown');
		expect(calls).toEqual(['setUserActive(true)']);

		vi.advanceTimersByTime(USER_IDLE_TIMEOUT_MS / 2);
		await fire('wheel');
		expect(calls).toEqual(['setUserActive(true)']);

		vi.advanceTimersByTime(USER_IDLE_TIMEOUT_MS / 2);
		expect(calls).toEqual(['setUserActive(true)']);

		vi.advanceTimersByTime(USER_IDLE_TIMEOUT_MS / 2);
		expect(calls).toEqual(['setUserActive(true)', 'setUserActive(false)']);
	});

	it('pauses idle timer while hidden and restores active state when returning visible', async () => {
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);

		// Hide window -> cancels idle timer so hidden duration doesn't emit setUserActive(false).
		doc.visibilityState = 'hidden';
		await fire('visibilitychange');
		vi.advanceTimersByTime(USER_IDLE_TIMEOUT_MS + 10_000);
		expect(calls).toEqual(['setVisible(false)', 'flushPending(poll=false)']);

		// Return visible -> re-arms idle timer without redundant setUserActive(true).
		doc.visibilityState = 'visible';
		await fire('visibilitychange');
		expect(calls).toEqual(['setVisible(false)', 'flushPending(poll=false)', 'setVisible(true,long)']);

		// Now go idle while visible, hide, then return visible -> emits setUserActive(true).
		calls.length = 0;
		vi.advanceTimersByTime(USER_IDLE_TIMEOUT_MS);
		expect(calls).toEqual(['setUserActive(false)']);
		doc.visibilityState = 'hidden';
		await fire('visibilitychange');
		doc.visibilityState = 'visible';
		await fire('visibilitychange');
		expect(calls).toEqual([
			'setUserActive(false)',
			'setVisible(false)',
			'flushPending(poll=false)',
			'setUserActive(true)',
			'setVisible(true)',
		]);
	});

	it('clears pending blur and idle timers on plugin unload cleanup', async () => {
		const { plugin, fire, cleanups } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);

		await fire('blur');
		for (const fn of cleanups) {
			fn();
		}
		await vi.advanceTimersByTimeAsync(USER_IDLE_TIMEOUT_MS + DESKTOP_BLUR_FLUSH_DELAY_MS);
		expect(calls).toEqual([]);
	});

	it('on quit bounds a hung setUserActive(false) by quitFlushTimeoutMs and logs timeout', async () => {
		const { plugin, fire } = makeFakePlugin();
		const { engine } = fakeEngine();
		engine.setUserActive = () => new Promise<void>(() => undefined);
		registerSyncTriggers(plugin, () => engine, () => 2500);

		const added: Promise<unknown>[] = [];
		await fire('quit', {
			add: (cb: () => Promise<unknown>) => {
				added.push(cb());
			},
		});
		expect(added).toHaveLength(1);
		await vi.advanceTimersByTimeAsync(2500);
		await Promise.all(added);

		const saved = plugin.app.loadLocalStorage(PREV_QUIT_LOGS_KEY) as LogEntry[];
		expect(saved.map((e) => e.message)).toContain('Quit flush timed out');
	});

	it('binds listeners to main window even when activeWindow is a Settings popout at onload()', async () => {
		const settingsWin = {};
		const settingsDoc = { visibilityState: 'hidden' };
		vi.stubGlobal('activeWindow', settingsWin);
		vi.stubGlobal('activeDocument', settingsDoc);

		const { plugin, fire, domTargets } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);

		expect(domTargets.get('pointermove')).toEqual([window]);
		expect(domTargets.get('pointerdown')).toEqual([window]);
		expect(domTargets.get('visibilitychange')).toEqual([window.document]);

		vi.advanceTimersByTime(USER_IDLE_TIMEOUT_MS);
		expect(calls).toEqual(['setUserActive(false)']);

		await fire('pointermove');
		expect(calls).toEqual(['setUserActive(false)', 'setUserActive(true)']);

		calls.length = 0;
		await reportVisibility(engine);
		expect(calls).toEqual(['setVisible(true)']);
	});

	it('tracks popout workspace windows on window-open and detaches them on window-close', async () => {
		const popoutDoc = Object.assign(new EventTarget(), { visibilityState: 'visible' });
		const popoutWin = Object.assign(new EventTarget(), { document: popoutDoc });
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);

		await fire('window-open', null, popoutWin);

		// Activity inside the popout window exits idle.
		vi.advanceTimersByTime(USER_IDLE_TIMEOUT_MS);
		expect(calls).toEqual(['setUserActive(false)']);
		popoutWin.dispatchEvent(new Event('pointermove'));
		expect(calls).toEqual(['setUserActive(false)', 'setUserActive(true)']);

		// Establish visible steady state before hiding main.
		await fire('visibilitychange');

		// Hiding main while popout is visible keeps the app visible.
		calls.length = 0;
		doc.visibilityState = 'hidden';
		await fire('visibilitychange');
		expect(calls).toEqual([]);

		// Hiding popout too hides the app.
		popoutDoc.visibilityState = 'hidden';
		popoutDoc.dispatchEvent(new Event('visibilitychange'));
		for (let i = 0; i < 6; i++) {
			await Promise.resolve();
		}
		expect(calls).toEqual(['setVisible(false)', 'flushPending(poll=false)']);

		// Showing popout restores visibility.
		calls.length = 0;
		popoutDoc.visibilityState = 'visible';
		popoutDoc.dispatchEvent(new Event('visibilitychange'));
		expect(calls).toEqual(['setVisible(true)']);

		// Closing the last visible popout while main is hidden hides the app and detaches listeners.
		calls.length = 0;
		await fire('window-close', null, popoutWin);
		expect(calls).toEqual(['setVisible(false)', 'flushPending(poll=false)']);

		calls.length = 0;
		popoutWin.dispatchEvent(new Event('pointermove'));
		expect(calls).toEqual([]);
	});

	it('focus reconciles hidden state if visibilitychange visible was missed', async () => {
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);

		doc.visibilityState = 'hidden';
		await fire('visibilitychange');
		expect(calls).toEqual(['setVisible(false)', 'flushPending(poll=false)']);

		// Window became visible again without firing visibilitychange.
		calls.length = 0;
		doc.visibilityState = 'visible';
		await fire('focus');
		expect(calls).toEqual(['setVisible(true)']);
	});
});
