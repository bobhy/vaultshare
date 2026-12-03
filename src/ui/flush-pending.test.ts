/**
 * Unit tests for the pending-work indicator's wording and the shared
 * "Flush pending sync" action.
 *
 * @packageDocumentation
 */

import { type App, TextFileView } from 'obsidian';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { GlobalStatusEvent } from '../settings.generated';
import { FLUSH_NOTICES, flushPendingSync } from './flush-pending';
import { describePendingWork, INITIAL_GLOBAL_STATUS } from './global-status-bar';

const notices = vi.hoisted(() => [] as string[]);
vi.mock('obsidian', async (importOriginal) => {
	const mod = await importOriginal<typeof import('obsidian')>();
	return {
		...mod,
		Notice: class {
			constructor(message: string) {
				notices.push(message);
			}
		},
	};
});

const running: GlobalStatusEvent = { ...INITIAL_GLOBAL_STATUS, needsLogin: false };

describe('describePendingWork', () => {
	it.each([
		{ name: 'nothing pending', ev: running, active: false, badge: '', label: /safe to close/ },
		{ name: 'one file', ev: { ...running, pendingWork: 1 }, active: true, badge: '1', label: /^1 file waiting/ },
		{ name: 'several files', ev: { ...running, pendingWork: 3 }, active: true, badge: '3', label: /^3 files waiting/ },
		{ name: 'startup catch-up', ev: { ...running, catchingUp: true }, active: true, badge: '', label: /Catching up/ },
		{ name: 'paused keeps the count', ev: { ...running, paused: true, pendingWork: 2 }, active: true, badge: '2', label: /^2 files/ },
	])('$name', ({ ev, active, badge, label }) => {
		const got = describePendingWork(ev);
		expect(got.active).toBe(active);
		expect(got.badge).toBe(badge);
		expect(got.label).toMatch(label);
	});
});

describe('flushPendingSync', () => {
	beforeEach(() => {
		notices.length = 0;
	});

	/** An app with one open text view, recording the order of calls. */
	function setup(drained: boolean): { app: App; calls: string[]; engine: { flushAndPoll: () => Promise<{ drained: boolean }> } } {
		const calls: string[] = [];
		const view = Object.assign(Object.create(TextFileView.prototype) as TextFileView, {
			save: () => {
				calls.push('save');
				return Promise.resolve();
			},
		});
		const app = {
			workspace: {
				iterateAllLeaves: (cb: (leaf: { view: TextFileView }) => void) => cb({ view }),
			},
		} as unknown as App;
		const engine = {
			flushAndPoll: () => {
				calls.push('flushAndPoll');
				return Promise.resolve({ drained });
			},
		};
		return { app, calls, engine };
	}

	it.each([
		{ name: 'running, all sent', status: running, drained: true, ok: true, calls: ['save', 'flushAndPoll'], notice: undefined },
		{ name: 'running, not all sent', status: running, drained: false, ok: false, calls: ['save', 'flushAndPoll'], notice: FLUSH_NOTICES.notDrained },
		{ name: 'paused', status: { ...running, paused: true }, drained: true, ok: false, calls: [], notice: FLUSH_NOTICES.paused },
		{ name: 'signed out', status: INITIAL_GLOBAL_STATUS, drained: true, ok: false, calls: [], notice: FLUSH_NOTICES.signedOut },
	])('$name', async ({ status, drained, ok, calls, notice }) => {
		const s = setup(drained);
		expect(await flushPendingSync(s.app, s.engine, status)).toBe(ok);
		expect(s.calls).toEqual(calls);
		expect(notices).toEqual(notice ? [notice] : []);
	});
});
