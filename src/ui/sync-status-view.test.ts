/**
 * Unit tests for `SyncStatusView` telemetry rendering, dynamic in-place updates,
 * card-scoped action buttons, error handling, and close cleanup.
 *
 * @packageDocumentation
 */

import { Events, type WorkspaceLeaf } from 'obsidian';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type VaultSharePlugin from '../main';
import type { SyncStatusSnapshot } from '../settings.generated';
import { SyncStatusView } from './sync-status-view';

const sampleSnapshot: SyncStatusSnapshot = {
	paused: false,
	needsLogin: false,
	awaitingInitialSync: false,
	fullScan: { active: false, scanned: 10, total: 10, filesPerSec: 0 },
	queued: { high: 1, bulk: 2 },
	inFlight: 1,
	highPriLatencyMs: { ewma: 10, last: 12, max: 25 },
	startupCatchUp: { running: false, lastMs: 800, maxMs: 1200 },
	sessionResolutions: {
		merged: 1,
		keptNewer: 0,
		keptOlder: 0,
		keptLocal: 0,
		keptDrive: 0,
		pushed: 3,
		pulled: 2,
		trashed: 0,
		renamed: 0,
		manualFlagged: 0,
	},
	conflicts: { markers: 0, versions: 0, missing: 0, total: 0 },
	presence: {
		localActive: true,
		peerMode: 'alone',
		pollIntervalSec: 60,
		quietDelaySec: 60,
		streamCapSec: 300,
		visiblePaths: [],
		rootVersion: 0,
		selfPresentOnDrive: false,
		entries: [],
	},
};

describe('SyncStatusView', () => {
	beforeEach(() => {
		vi.useFakeTimers();
	});

	afterEach(() => {
		vi.useRealTimers();
	});

	it('updates telemetry dynamically in place without a Refresh button and places actions inside cards', async () => {
		const events = new Events();
		let snapshot = { ...sampleSnapshot };
		const getStatusSnapshot = vi.fn(() => Promise.resolve(snapshot));
		const startFullScan = vi.fn(() => Promise.resolve());
		const syncChanges = vi.fn(() => Promise.resolve());
		const openInitialSyncModal = vi.fn();
		const resolveInitialDeleteGuard = vi.fn(() => Promise.resolve());
		const plugin = {
			settings: { collaborationMode: 'single' },
			getBridge: () => ({
				on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
				getStatusSnapshot,
				resolveInitialDeleteGuard,
			}),
			startFullScan,
			syncChanges,
			openInitialSyncModal,
			pauseSync: vi.fn(() => Promise.resolve()),
			resumeSync: vi.fn(() => Promise.resolve()),
			startGoogleLogin: vi.fn(),
			openReconcileView: vi.fn(() => Promise.resolve()),
		} as unknown as VaultSharePlugin;

		const view = new SyncStatusView({} as WorkspaceLeaf, plugin);
		await view.onOpen();

		expect(getStatusSnapshot).toHaveBeenCalledTimes(1);
		expect(view.contentEl.textContent).toContain('Sync status');
		expect(view.contentEl.textContent).toContain('Collaboration mode: Single active client');
		expect(view.contentEl.textContent).not.toContain('Refresh');

		// Verify Scan now is inside Full scan card and Flush and sync now is inside Queues and latency card.
		const cards = [...view.contentEl.querySelectorAll('.vaultshare-card')];
		const scanCard = cards.find((c) => c.textContent?.includes('Full scan'));
		const queueCard = cards.find((c) => c.textContent?.includes('Queues and latency'));
		const scanBtn = scanCard?.querySelector<HTMLButtonElement>('button');
		const flushBtn = queueCard?.querySelector<HTMLButtonElement>('button');
		expect(scanBtn?.textContent).toBe('Scan now');
		expect(flushBtn?.textContent).toBe('Flush and sync now');

		// Dynamic refresh at 2s updates numbers in place without recreating button DOM nodes.
		snapshot = {
			...sampleSnapshot,
			queued: { high: 4, bulk: 0 },
			inFlight: 2,
		};
		await vi.advanceTimersByTimeAsync(2000);
		expect(getStatusSnapshot).toHaveBeenCalledTimes(2);
		expect(view.contentEl.textContent).toContain('High: 4 • Bulk: 0 • In flight: 2');
		expect(scanCard?.querySelector('button')).toBe(scanBtn);

		// Clicking card buttons triggers plugin actions.
		scanBtn?.click();
		flushBtn?.click();
		await Promise.resolve();
		expect(startFullScan).toHaveBeenCalledTimes(1);
		expect(syncChanges).toHaveBeenCalledTimes(1);

		// Awaiting initial sync & delete-guard confirmation banner updates.
		snapshot = {
			...sampleSnapshot,
			awaitingInitialSync: true,
			pendingInitialDeletes: { count: 21, side: 'local' },
		};
		await vi.advanceTimersByTimeAsync(2000);
		expect(view.contentEl.textContent).toContain('Initial sync setup required');
		expect(view.contentEl.textContent).toContain('21 unmatched local files');

		const allButtons = [...view.contentEl.querySelectorAll<HTMLButtonElement>('button')];
		allButtons.find((b) => b.textContent === 'Choose initial sync')?.click();
		expect(openInitialSyncModal).toHaveBeenCalledTimes(1);

		allButtons.find((b) => b.textContent === 'Move 21 files to trash')?.click();
		await Promise.resolve();
		expect(resolveInitialDeleteGuard).toHaveBeenCalledWith(true);

		await view.onClose();
	});

	it('renders an error message when getStatusSnapshot rejects', async () => {
		const plugin = {
			getBridge: () => ({
				on: () => ({}),
				getStatusSnapshot: () => Promise.reject(new Error('bridge down')),
			}),
		} as unknown as VaultSharePlugin;

		const view = new SyncStatusView({} as WorkspaceLeaf, plugin);
		await view.onOpen();
		expect(view.contentEl.textContent).toContain('Failed to load status: bridge down');
		await view.onClose();
	});
});
