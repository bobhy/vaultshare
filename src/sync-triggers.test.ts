/**
 * Unit tests for the engine's poll and visibility triggers.
 *
 * @packageDocumentation
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { LogEntry } from './settings.generated';
import {
	PREV_QUIT_LOGS_KEY,
	registerSyncTriggers,
	reportVisibility,
	type SyncTriggerTarget,
	takePreviousQuitLogs,
} from './sync-triggers';
import { makeFakePlugin, makeTextFileView } from './test-helpers';

function fakeEngine(): { engine: SyncTriggerTarget; calls: string[] } {
	const calls: string[] = [];
	const engine: SyncTriggerTarget = {
		flushHighPriority: () => {
			calls.push('flush');
			return Promise.resolve();
		},
		flushAndPoll: (timeoutMs) => {
			calls.push(`flushAndPoll(${timeoutMs ?? ''})`);
			return Promise.resolve();
		},
		setVisible: (visible) => {
			calls.push(`setVisible(${String(visible)})`);
			return Promise.resolve();
		},
		requestPoll: (reason) => {
			calls.push(`requestPoll(${reason})`);
			return Promise.resolve();
		},
	};
	return { engine, calls };
}

describe('registerSyncTriggers', () => {
	const doc = { visibilityState: 'visible' };
	beforeEach(() => {
		vi.stubGlobal('activeDocument', doc);
		vi.stubGlobal('activeWindow', {});
	});
	afterEach(() => {
		vi.unstubAllGlobals();
	});

	it.each([
		{ name: 'window hidden', event: 'visibilitychange', state: 'hidden', want: ['setVisible(false)', 'flush'] },
		{ name: 'window shown', event: 'visibilitychange', state: 'visible', want: ['requestPoll(visible)'] },
		{ name: 'back online', event: 'online', state: 'visible', want: ['requestPoll(online)'] },
		{ name: 'active editor changed', event: 'active-leaf-change', state: 'visible', want: ['requestPoll(focus)'] },
	])('$name', async ({ event, state, want }) => {
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);
		doc.visibilityState = state;
		await fire(event);
		expect(calls).toEqual(want);
	});

	it('reports hidden even when the flush fails', async () => {
		const { plugin, fire } = makeFakePlugin();
		const { engine, calls } = fakeEngine();
		engine.flushHighPriority = () => Promise.reject(new Error('offline'));
		registerSyncTriggers(plugin, () => engine);
		doc.visibilityState = 'hidden';
		await fire('visibilitychange');
		expect(calls).toEqual(['setVisible(false)']);
	});

	it.each([
		{
			name: 'hidden',
			state: 'hidden',
			wantAfterStart: ['setVisible(false)', 'flush', 'requestPoll(online)', 'requestPoll(focus)'],
		},
		{
			name: 'visible',
			state: 'visible',
			wantAfterStart: ['requestPoll(visible)', 'requestPoll(online)', 'requestPoll(focus)'],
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

	it('on quit with timeout > 0 saves open editors and runs bounded flushAndPoll', async () => {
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
		expect(calls).toEqual(['flushAndPoll(5000)']);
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
		engine.flushAndPoll = () => Promise.reject(new Error('drive unreachable'));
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
