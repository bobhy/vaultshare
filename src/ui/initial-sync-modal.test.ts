/**
 * Unit tests for `InitialSyncModal`: progressive Drive inventory polling,
 * policy cards with conditional keep/trash sub-options, and safe cancellation.
 *
 * @packageDocumentation
 */

import type { App } from 'obsidian';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { GlobalStatusEvent, InitialSyncSummary } from '../settings.generated';
import type { GoWasmBridge } from '../wasm/bridge';
import { INITIAL_GLOBAL_STATUS } from './global-status-bar';
import { InitialSyncModal } from './initial-sync-modal';

/** Flushes queued microtasks so async clicks and summary refreshes settle. */
async function flushMicrotasks(): Promise<void> {
	for (let i = 0; i < 6; i++) {
		await Promise.resolve();
	}
}

describe('InitialSyncModal', () => {
	beforeEach(() => {
		vi.useFakeTimers();
		document.body.innerHTML = '';
	});

	afterEach(() => {
		vi.useRealTimers();
		document.body.innerHTML = '';
	});

	it('opens with Scanning placeholder, polls until Drive status settles, and shows qualitative statuses', async () => {
		const summaries: InitialSyncSummary[] = [
			{ localStatus: 'populated', driveStatus: 'scanning' },
			{ localStatus: 'populated', driveStatus: 'populated' },
		];
		const getInitialSyncSummary = vi.fn(() =>
			Promise.resolve(summaries.shift() ?? { localStatus: 'populated', driveStatus: 'populated' }),
		);
		const bridge = {
			getInitialSyncSummary,
			confirmInitialSync: vi.fn(),
		} as unknown as GoWasmBridge;

		const modal = new InitialSyncModal({} as App, bridge, {
			onConfirmed: vi.fn(),
		});
		modal.open();
		expect(modal.contentEl.textContent).toContain('Scanning…');

		await flushMicrotasks();
		expect(getInitialSyncSummary).toHaveBeenCalledTimes(1);
		expect(modal.contentEl.textContent).toContain('Populated');
		expect(modal.contentEl.textContent).toContain('Scanning…');

		await vi.advanceTimersByTimeAsync(1000);
		await flushMicrotasks();
		expect(getInitialSyncSummary).toHaveBeenCalledTimes(2);
		expect(modal.contentEl.textContent).not.toContain('Scanning…');

		// Polling stops once Drive status is no longer scanning.
		await vi.advanceTimersByTimeAsync(5000);
		expect(getInitialSyncSummary).toHaveBeenCalledTimes(2);

		modal.close();
	});

	it.each([
		{
			name: 'notCreated Drive root renders Not created yet',
			summary: { localStatus: 'empty', driveStatus: 'notCreated' } satisfies InitialSyncSummary,
			wantDrive: 'Not created yet',
		},
		{
			name: 'empty Drive root renders Empty',
			summary: { localStatus: 'empty', driveStatus: 'empty' } satisfies InitialSyncSummary,
			wantDrive: 'Empty',
		},
	])('$name', async ({ summary, wantDrive }) => {
		const bridge = {
			getInitialSyncSummary: vi.fn(() => Promise.resolve(summary)),
			confirmInitialSync: vi.fn(),
		} as unknown as GoWasmBridge;

		const modal = new InitialSyncModal({} as App, bridge, { onConfirmed: vi.fn() });
		modal.open();
		await flushMicrotasks();

		expect(modal.contentEl.textContent).toContain('Empty');
		expect(modal.contentEl.textContent).toContain(wantDrive);
		modal.close();
	});

	it('reveals keep/trash sub-options for preferDrive/preferLocal and submits confirmed choice', async () => {
		const updatedStatus: GlobalStatusEvent = {
			...INITIAL_GLOBAL_STATUS,
			awaitingInitialSync: false,
		};
		const confirmInitialSync = vi.fn(() => Promise.resolve(updatedStatus));
		const bridge = {
			getInitialSyncSummary: vi.fn(() =>
				Promise.resolve({ localStatus: 'populated', driveStatus: 'populated' } satisfies InitialSyncSummary),
			),
			confirmInitialSync,
		} as unknown as GoWasmBridge;
		const onConfirmed = vi.fn();
		const onClosed = vi.fn();

		const modal = new InitialSyncModal({} as App, bridge, { onConfirmed, onClosed });
		modal.open();
		await flushMicrotasks();

		const subOptions = modal.contentEl.querySelectorAll('.vaultshare-initial-suboptions');
		expect(subOptions).toHaveLength(2);
		expect(subOptions[0]?.classList.contains('is-hidden')).toBe(true);
		expect(subOptions[1]?.classList.contains('is-hidden')).toBe(true);

		const preferDriveRadio = modal.contentEl.querySelector<HTMLInputElement>(
			'input[name="vaultshare-initial-policy"][value="preferDrive"]',
		);
		expect(preferDriveRadio).not.toBeNull();
		preferDriveRadio!.checked = true;
		preferDriveRadio!.dispatchEvent(new Event('change'));
		expect(subOptions[0]?.classList.contains('is-hidden')).toBe(false);
		expect(subOptions[1]?.classList.contains('is-hidden')).toBe(true);

		const trashRadios = modal.contentEl.querySelectorAll<HTMLInputElement>(
			'input[name="preferDriveDelete"]',
		);
		expect(trashRadios).toHaveLength(2);
		trashRadios[1]!.checked = true;
		trashRadios[1]!.dispatchEvent(new Event('change'));

		const buttons = Array.from(modal.contentEl.querySelectorAll('button'));
		const startBtn = buttons.find((b) => b.textContent === 'Start sync');
		expect(startBtn).toBeDefined();
		startBtn!.click();
		await flushMicrotasks();

		expect(confirmInitialSync).toHaveBeenCalledWith({
			policy: 'preferDrive',
			deleteUnmatched: true,
		});
		expect(onConfirmed).toHaveBeenCalledWith(updatedStatus);
		expect(onClosed).toHaveBeenCalledTimes(1);
	});

	it('cancels without confirming and stops pending summary timer', async () => {
		const getInitialSyncSummary = vi.fn(() =>
			Promise.resolve({ localStatus: 'populated', driveStatus: 'scanning' } satisfies InitialSyncSummary),
		);
		const confirmInitialSync = vi.fn();
		const bridge = {
			getInitialSyncSummary,
			confirmInitialSync,
		} as unknown as GoWasmBridge;
		const onClosed = vi.fn();

		const modal = new InitialSyncModal({} as App, bridge, {
			onConfirmed: vi.fn(),
			onClosed,
		});
		modal.open();
		await flushMicrotasks();

		const cancelBtn = Array.from(modal.contentEl.querySelectorAll('button')).find(
			(b) => b.textContent === 'Cancel',
		);
		cancelBtn!.click();
		await vi.advanceTimersByTimeAsync(3000);

		expect(confirmInitialSync).not.toHaveBeenCalled();
		expect(onClosed).toHaveBeenCalledTimes(1);
		expect(getInitialSyncSummary).toHaveBeenCalledTimes(1);
	});

	it('cancels scanning poll when Start sync is clicked immediately and supports merge/preferLocal', async () => {
		const getInitialSyncSummary = vi.fn(() =>
			Promise.resolve({ localStatus: 'populated', driveStatus: 'scanning' } satisfies InitialSyncSummary),
		);
		const confirmInitialSync = vi.fn(() =>
			Promise.resolve({ ...INITIAL_GLOBAL_STATUS, awaitingInitialSync: false }),
		);
		const bridge = {
			getInitialSyncSummary,
			confirmInitialSync,
		} as unknown as GoWasmBridge;

		const modal = new InitialSyncModal({} as App, bridge, { onConfirmed: vi.fn() });
		modal.open();
		await flushMicrotasks();

		const startBtn = Array.from(modal.contentEl.querySelectorAll('button')).find(
			(b) => b.textContent === 'Start sync',
		);
		startBtn!.click();
		await flushMicrotasks();
		expect(confirmInitialSync).toHaveBeenCalledWith({ policy: 'merge', deleteUnmatched: false });

		await vi.advanceTimersByTimeAsync(5000);
		expect(getInitialSyncSummary).toHaveBeenCalledTimes(1);

		// preferLocal with deleteUnmatched=true.
		const modal2 = new InitialSyncModal({} as App, bridge, { onConfirmed: vi.fn() });
		modal2.open();
		await flushMicrotasks();
		const preferLocalRadio = modal2.contentEl.querySelector<HTMLInputElement>(
			'input[name="vaultshare-initial-policy"][value="preferLocal"]',
		);
		preferLocalRadio!.checked = true;
		preferLocalRadio!.dispatchEvent(new Event('change'));
		const localTrashRadios = modal2.contentEl.querySelectorAll<HTMLInputElement>(
			'input[name="preferLocalDelete"]',
		);
		localTrashRadios[1]!.checked = true;
		localTrashRadios[1]!.dispatchEvent(new Event('change'));
		Array.from(modal2.contentEl.querySelectorAll('button'))
			.find((b) => b.textContent === 'Start sync')!
			.click();
		await flushMicrotasks();
		expect(confirmInitialSync).toHaveBeenLastCalledWith({ policy: 'preferLocal', deleteUnmatched: true });
	});

	it('re-enables Start sync and shows persistent Notice when confirmInitialSync rejects', async () => {
		const { getRecordedNotices, resetRecordedNotices } = await import('../test-helpers');
		resetRecordedNotices();
		const bridge = {
			getInitialSyncSummary: vi.fn(() =>
				Promise.resolve({ localStatus: 'populated', driveStatus: 'populated' } satisfies InitialSyncSummary),
			),
			confirmInitialSync: vi.fn(() => Promise.reject(new Error('network down'))),
		} as unknown as GoWasmBridge;

		const modal = new InitialSyncModal({} as App, bridge, { onConfirmed: vi.fn() });
		modal.open();
		await flushMicrotasks();

		const startBtn = Array.from(modal.contentEl.querySelectorAll('button')).find(
			(b) => b.textContent === 'Start sync',
		)!;
		startBtn.click();
		await flushMicrotasks();

		expect(startBtn.disabled).toBe(false);
		expect(getRecordedNotices().some((n) => n.message.includes('network down') && n.duration === 0)).toBe(true);
		modal.close();
	});
});
