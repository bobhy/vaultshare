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
		expect(view.contentEl.textContent).not.toContain('Collaboration mode:');
		expect(view.contentEl.textContent).not.toContain('Local: Active');
		expect(view.contentEl.textContent).not.toContain('Local: Inactive');
		expect(view.contentEl.textContent).toContain('Peers: Alone');
		expect(view.contentEl.textContent).toContain(
			'Drive poll: 60 s • Local publish: 60 s quiet / 300 s max',
		);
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

	it('renders decomposed Presence card and Drive presence table without local-active alert banner', async () => {
		let snapshot: SyncStatusSnapshot = {
			...sampleSnapshot,
			presence: {
				localActive: true,
				peerMode: 'overlap',
				pollIntervalSec: 10,
				quietDelaySec: 10,
				streamCapSec: 15,
				visiblePaths: ['Notes/a.md', 'Notes/b.md'],
				rootVersion: 17,
				selfPresentOnDrive: false,
				entries: [
					{
						clientKey: 'vsp_self1234',
						isSelf: true,
						updatedAtSec: 1700000000,
						ageSec: 365,
						fresh: false,
						views: ['Notes/a.md'],
					},
					{
						clientKey: 'vsp_peer5678',
						isSelf: false,
						updatedAtSec: 1700000350,
						ageSec: 15,
						fresh: true,
						views: ['Notes/a.md', 'AbCd12'],
					},
					{
						clientKey: 'vsp_idle9999',
						isSelf: false,
						updatedAtSec: 1700000245,
						ageSec: 120,
						fresh: true,
						views: [],
					},
				],
			},
		};
		const plugin = {
			getBridge: () => ({
				on: () => ({}),
				getStatusSnapshot: () => Promise.resolve(snapshot),
			}),
		} as unknown as VaultSharePlugin;

		const view = new SyncStatusView({} as WorkspaceLeaf, plugin);
		await view.onOpen();

		expect(view.contentEl.textContent).toContain('Peers: View overlap');
		expect(view.contentEl.textContent).not.toContain('Local: Active');
		expect(view.contentEl.textContent).not.toContain('Local: Inactive');
		expect(view.contentEl.querySelector('.vaultshare-presence-mismatch')).toBeNull();
		expect(view.contentEl.textContent).toContain(
			'Drive poll: 10 s • Local publish: 10 s quiet / 15 s max',
		);
		expect(view.contentEl.textContent).toContain('Visible views: Notes/a.md, Notes/b.md');
		expect(view.contentEl.textContent).toContain('Root version: 17');

		const rows = [...view.contentEl.querySelectorAll('.vaultshare-presence-row')];
		expect(rows).toHaveLength(3);
		expect(rows[0]?.textContent).toContain('vsp_self1234');
		expect(rows[0]?.textContent).toContain('(this device)');
		expect(rows[0]?.textContent).toContain('Expired');
		expect(rows[0]?.textContent).toContain('6 m 5 s ago');
		expect(rows[0]?.textContent).toContain('Notes/a.md');

		expect(rows[1]?.textContent).toContain('vsp_peer5678');
		expect(rows[1]?.textContent).not.toContain('(this device)');
		expect(rows[1]?.textContent).toContain('Fresh');
		expect(rows[1]?.textContent).toContain('15 s ago');
		expect(rows[1]?.textContent).toContain('Notes/a.md, AbCd12');

		expect(rows[2]?.textContent).toContain('vsp_idle9999');
		expect(rows[2]?.textContent).toContain('2 m ago');
		expect(rows[2]?.textContent).toContain('No open views');

		// When locally inactive with pollIntervalSec=0 and quietDelaySec=0, show Off / Off and empty state.
		snapshot = {
			...sampleSnapshot,
			presence: {
				localActive: false,
				peerMode: 'alone',
				pollIntervalSec: 0,
				quietDelaySec: 0,
				streamCapSec: 0,
				visiblePaths: [],
				rootVersion: 18,
				selfPresentOnDrive: false,
				entries: [],
			},
		};
		await vi.advanceTimersByTimeAsync(2000);
		expect(view.contentEl.textContent).toContain('Peers: Alone');
		expect(view.contentEl.textContent).toContain('Drive poll: Off • Local publish: Off');
		expect(view.contentEl.textContent).toContain('Visible views: none');
		expect(view.contentEl.textContent).toContain('No devices recorded on Drive.');

		// When held (e.g. paused), show Local publish: Paused instead of 0 s quiet / 0 s max.
		snapshot = {
			...snapshot,
			paused: true,
		};
		await vi.advanceTimersByTimeAsync(2000);
		expect(view.contentEl.textContent).toContain('Drive poll: Off • Local publish: Paused');

		await view.onClose();
	});
});
