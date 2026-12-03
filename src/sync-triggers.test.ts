/**
 * Unit tests for the engine's poll and visibility triggers.
 *
 * @packageDocumentation
 */

import type { Plugin } from 'obsidian';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { registerSyncTriggers, reportVisibility, type SyncTriggerTarget } from './sync-triggers';

type Handler = () => void;

/** Records the handlers a plugin registers, by event name. */
function fakePlugin(): { plugin: Plugin; fire: (event: string) => Promise<void> } {
	const handlers = new Map<string, Handler>();
	const plugin = {
		registerDomEvent: (_el: unknown, type: string, cb: Handler) => handlers.set(type, cb),
		registerEvent: () => undefined,
		app: {
			workspace: {
				on: (name: string, cb: Handler) => {
					handlers.set(name, cb);
					return {};
				},
			},
		},
	} as unknown as Plugin;
	const fire = async (event: string): Promise<void> => {
		handlers.get(event)?.();
		await new Promise((resolve) => setTimeout(resolve, 0)); // let the promise chains run
	};
	return { plugin, fire };
}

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
		const { plugin, fire } = fakePlugin();
		const { engine, calls } = fakeEngine();
		registerSyncTriggers(plugin, () => engine);
		doc.visibilityState = state;
		await fire(event);
		expect(calls).toEqual(want);
	});

	it('reports hidden even when the flush fails', async () => {
		const { plugin, fire } = fakePlugin();
		const { engine, calls } = fakeEngine();
		engine.flushHighPriority = () => Promise.reject(new Error('offline'));
		registerSyncTriggers(plugin, () => engine);
		doc.visibilityState = 'hidden';
		await fire('visibilitychange');
		expect(calls).toEqual(['setVisible(false)']);
	});

	it.each(['hidden', 'visible'])(
		'does nothing while the engine is not running, and reaches it once started (%s)',
		async (state) => {
			const { plugin, fire } = fakePlugin();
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
			expect(calls).not.toEqual([]);
		},
	);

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
