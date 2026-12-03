/**
 * Unit tests for the pending-work indicator's wording and the shared
 * "Flush pending sync" action.
 *
 * @packageDocumentation
 */

import { type App, TextFileView } from 'obsidian';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { DRIVE_CHECK, type FlushResult, type GlobalStatusEvent } from '../settings.generated';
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

	/** An app with one open text view and an engine answering `result` (or failing), recording the order of calls. */
	function setup(result: FlushResult | Error): { app: App; calls: string[]; engine: { flushAndPoll: () => Promise<FlushResult> } } {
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
				return result instanceof Error ? Promise.reject(result) : Promise.resolve(result);
			},
		};
		return { app, calls, engine };
	}

	const done: FlushResult = { drained: true, driveCheck: DRIVE_CHECK.done };
	const flushed = ['save', 'flushAndPoll'];
	it.each([
		{ name: 'all sent, Drive checked', status: running, result: done, ok: true, calls: flushed, notice: undefined },
		{ name: 'not all sent', status: running, result: { ...done, drained: false }, ok: false, calls: flushed, notice: FLUSH_NOTICES.notDrained },
		{ name: 'Drive unreachable', status: running, result: { drained: false, driveCheck: DRIVE_CHECK.failed }, ok: false, calls: flushed, notice: FLUSH_NOTICES.driveFailed },
		{ name: 'Drive check behind a Full Scan', status: running, result: { ...done, driveCheck: DRIVE_CHECK.deferred }, ok: false, calls: flushed, notice: FLUSH_NOTICES.deferred },
		{ name: 'engine call fails', status: running, result: new Error('gone'), ok: false, calls: flushed, notice: FLUSH_NOTICES.notDrained },
		{ name: 'paused', status: { ...running, paused: true }, result: done, ok: false, calls: [], notice: FLUSH_NOTICES.paused },
		{ name: 'signed out', status: INITIAL_GLOBAL_STATUS, result: done, ok: false, calls: [], notice: FLUSH_NOTICES.signedOut },
		{ name: 'engine not running', status: running, result: done, ok: false, calls: [], notice: FLUSH_NOTICES.notRunning, noEngine: true },
	])('$name', async ({ status, result, ok, calls, notice, noEngine }) => {
		const s = setup(result);
		vi.spyOn(console, 'error').mockImplementation(() => undefined);
		expect(await flushPendingSync(s.app, noEngine ? null : s.engine, status)).toBe(ok);
		expect(s.calls).toEqual(calls);
		expect(notices).toEqual(notice ? [notice] : []);
	});
});
