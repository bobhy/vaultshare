/**
 * Unit tests for the engine's poll and visibility triggers.
 *
 * @packageDocumentation
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { registerSyncTriggers, reportVisibility, type SyncTriggerTarget } from './sync-triggers';
import { makeFakePlugin } from './test-helpers';

function fakeEngine(): { engine: SyncTriggerTarget; calls: string[] } {
	const calls: string[] = [];
	const engine: SyncTriggerTarget = {
		flushHighPriority: () => {
			calls.push('flush');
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
});
