/**
 * Unit tests for `SyncStatusView` telemetry rendering, auto-refresh countdown,
 * error handling, and close cleanup.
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
	fullScan: { active: false, scanned: 10, total: 10, filesPerSec: 0 },
	queued: { high: 1, bulk: 2 },
	inFlight: 1,
	pollIntervalMs: 30_000,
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
};

describe('SyncStatusView', () => {
	beforeEach(() => {
		vi.useFakeTimers();
	});

	afterEach(() => {
		vi.useRealTimers();
	});

	it('renders telemetry on open, counts down every second, and refreshes at 3s', async () => {
		const events = new Events();
		const getStatusSnapshot = vi.fn(() => Promise.resolve(sampleSnapshot));
		const plugin = {
			getBridge: () => ({
				on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
				getStatusSnapshot,
			}),
			startFullScan: vi.fn(() => Promise.resolve()),
			flushPendingSync: vi.fn(() => Promise.resolve()),
			pauseSync: vi.fn(() => Promise.resolve()),
			resumeSync: vi.fn(() => Promise.resolve()),
			startLogin: vi.fn(),
			openReconcileView: vi.fn(() => Promise.resolve()),
		} as unknown as VaultSharePlugin;

		const view = new SyncStatusView({} as WorkspaceLeaf, plugin);
		await view.onOpen();

		expect(getStatusSnapshot).toHaveBeenCalledTimes(1);
		expect(view.contentEl.textContent).toContain('Sync status');

		await vi.advanceTimersByTimeAsync(1000);
		expect(view.contentEl.textContent).toContain('Refresh (2s)');

		await vi.advanceTimersByTimeAsync(2000);
		expect(getStatusSnapshot).toHaveBeenCalledTimes(2);

		await view.onClose();
	});

	it('renders an error card when getStatusSnapshot rejects', async () => {
		const plugin = {
			getBridge: () => ({
				on: () => ({}),
				getStatusSnapshot: () => Promise.reject(new Error('bridge down')),
			}),
		} as unknown as VaultSharePlugin;

		const view = new SyncStatusView({} as WorkspaceLeaf, plugin);
		await view.onOpen();
		expect(view.contentEl.textContent).toContain('bridge down');
		await view.onClose();
	});
});
