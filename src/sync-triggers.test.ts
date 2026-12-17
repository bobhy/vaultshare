/**
 * Unit tests for the engine's poll and visibility triggers.
 *
 * @packageDocumentation
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { LogEntry } from './settings.generated';
import {
	DESKTOP_BLUR_FLUSH_DELAY_MS,
	LONG_ABSENCE_MS,
	PREV_QUIT_LOGS_KEY,
	registerSyncTriggers,
	reportVisibility,
	type SyncTriggerTarget,
	takePreviousQuitLogs,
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
	};
	return { engine, calls };
}

describe('registerSyncTriggers', () => {
	const doc = { visibilityState: 'visible' };
	beforeEach(() => {
		vi.useFakeTimers();
		setPlatformMode('desktop');
		vi.stubGlobal('activeDocument', doc);
		vi.stubGlobal('activeWindow', {});
	});
	afterEach(() => {
		vi.useRealTimers();
		setPlatformMode('desktop');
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

		// Sustained blur (>= LONG_ABSENCE_MS): flushes after delay without polling, focus triggers longAbsence return.
		calls.length = 0;
		await fire('blur');
		await vi.advanceTimersByTimeAsync(DESKTOP_BLUR_FLUSH_DELAY_MS);
		expect(save).toHaveBeenCalledTimes(1);
		expect(calls).toEqual(['flushPending(poll=false)']);

		vi.advanceTimersByTime(LONG_ABSENCE_MS);
		await fire('focus');
		expect(calls).toEqual(['flushPending(poll=false)', 'setVisible(true,long)']);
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
		expect(calls).toEqual(['flushPending(poll=true,5000)']);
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
});
