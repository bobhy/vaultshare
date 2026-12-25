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
	accountCheckPending: false,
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
	failingPaths: [],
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
		const openInitialSyncModal = vi.fn();
		const resolveInitialDeleteGuard = vi.fn(() => Promise.resolve());
		const plugin = {
			isEngineStarted: () => true,
			getBridge: () => ({
				on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
				getStatusSnapshot,
				resolveInitialDeleteGuard,
			}),
			startFullScan,
			openInitialSyncModal,
			pauseSync: vi.fn(() => Promise.resolve()),
			resumeSync: vi.fn(() => Promise.resolve()),
			startGoogleLogin: vi.fn(),
			openReconcileView: vi.fn(() => Promise.resolve()),
		} as unknown as VaultSharePlugin;

		const view = new SyncStatusView({} as WorkspaceLeaf, plugin);
		await view.onOpen();

		expect(getStatusSnapshot).toHaveBeenCalledTimes(1);
		expect(view.contentEl.textContent).toContain('Engine:');
		expect(view.contentEl.textContent).toContain('Notification mode: Slow');
		expect(view.contentEl.textContent).toContain(
			'Drive poll: 60 s • Local publish: 60 s quiet / 300 s max',
		);
		
		// Verify Scan now is inside Full scan card.
		const cards = [...view.contentEl.querySelectorAll('.vaultshare-card')];
		const scanCard = cards.find((c) => c.textContent?.includes('Full scan'));
		const scanBtn = scanCard?.querySelector<HTMLButtonElement>('button');
		expect(scanBtn?.textContent).toBe('Scan now');
		
		// Dynamic refresh at 2s updates numbers in place without recreating button DOM nodes.
		snapshot = {
			...sampleSnapshot,
			queued: { high: 4, bulk: 0 },
			inFlight: 2,
		};
		await vi.advanceTimersByTimeAsync(2000);
		expect(getStatusSnapshot).toHaveBeenCalledTimes(2);
		expect(view.contentEl.textContent).toContain('Files in flight: 2 • Queued: High priority: 4 • Normal: 0');
		expect(scanCard?.querySelector('button')).toBe(scanBtn);

		// Clicking card buttons triggers plugin actions.
		scanBtn?.click();
		await Promise.resolve();
		expect(startFullScan).toHaveBeenCalledTimes(1);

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
			isEngineStarted: () => true,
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

	it('renders decomposed Peer Devices card and Drive presence table', async () => {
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
			isEngineStarted: () => true,
			getBridge: () => ({
				on: () => ({}),
				getStatusSnapshot: () => Promise.resolve(snapshot),
			}),
		} as unknown as VaultSharePlugin;

		const view = new SyncStatusView({} as WorkspaceLeaf, plugin);
		await view.onOpen();

		expect(view.contentEl.textContent).toContain('Notification mode: Fast');
		expect(view.contentEl.textContent).toContain(
			'Drive poll: 10 s • Local publish: 10 s quiet / 15 s max',
		);
		expect(view.contentEl.textContent).toContain('Visible views: Notes/a.md, Notes/b.md');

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

		// When locally inactive with pollIntervalSec=0 and quietDelaySec=0, show Idle UI.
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
		expect(view.contentEl.textContent).toContain('Engine: Idle');
		expect(view.contentEl.textContent).toContain('Notification mode: Off — window idle');
		expect(view.contentEl.textContent).toContain('Not checking for peers while idle.');
		expect(view.contentEl.textContent).toContain('Drive poll: Off • Local publish: Off');
		expect(view.contentEl.textContent).toContain('Visible views: none');

		// When held (e.g. paused), show Engine: Paused and Local publish: Paused instead of Idle UI.
		snapshot = {
			...snapshot,
			paused: true,
		};
		await vi.advanceTimersByTimeAsync(2000);
		expect(view.contentEl.textContent).toContain('Engine: Paused');
		expect(view.contentEl.textContent).toContain('Notification mode: Slow');
		expect(view.contentEl.textContent).toContain('Drive poll: Off • Local publish: Paused');
		expect(view.contentEl.textContent).toContain('None found.');

		await view.onClose();
	});

	it('stops 2s polling on unload and handles globalStatus refresh, card states, and Keep files instead', async () => {
		const events = new Events();
		let snapshot: SyncStatusSnapshot = {
			...sampleSnapshot,
			fullScan: { active: true, scanned: 5, total: 10, filesPerSec: 2.5 },
			startupCatchUp: { running: true, lastMs: 0, maxMs: 0 },
			conflicts: { markers: 1, versions: 2, missing: 1, total: 4 },
			sessionResolutions: {
				...sampleSnapshot.sessionResolutions,
				merged: 3,
				pushed: 7,
				manualFlagged: 2,
			},
			pendingInitialDeletes: { count: 25, side: 'drive' },
		};
		const getStatusSnapshot = vi.fn(() => Promise.resolve(snapshot));
		const resolveInitialDeleteGuard = vi.fn(() => Promise.resolve());
		const pauseSync = vi.fn(() => Promise.resolve());
		const resumeSync = vi.fn(() => Promise.resolve());
		const startGoogleLogin = vi.fn();
		const openReconcileView = vi.fn(() => Promise.resolve());

		const plugin = {
			isEngineStarted: () => true,
			getBridge: () => ({
				on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
				getStatusSnapshot,
				resolveInitialDeleteGuard,
			}),
			startFullScan: vi.fn(() => Promise.resolve()),
			openInitialSyncModal: vi.fn(),
			pauseSync,
			resumeSync,
			startGoogleLogin,
			openReconcileView,
		} as unknown as VaultSharePlugin;

		const view = new SyncStatusView({} as WorkspaceLeaf, plugin);
		await view.onOpen();

		// Active full scan, startup catch-up, latency tooltip, conflicts, session counters.
		expect(view.contentEl.textContent).toContain('5 / 10 (2.5 files/s)');
		expect(view.contentEl.querySelector('progress')?.value).toBe(50);
		expect(view.contentEl.textContent).toContain('Startup catch-up: running…');
		expect(view.contentEl.textContent).toContain('Markers: 1 • Versions: 2 • Missing: 1');
		expect(view.contentEl.textContent).toContain('25 unmatched Google Drive files');

		const latencyEl = [...view.contentEl.querySelectorAll('.vaultshare-muted')].find((el) =>
			el.textContent?.includes('High-priority latency EWMA:'),
		);
		expect(latencyEl?.getAttribute('title')).toBe('Last: 12.0 ms • Max: 25.0 ms');

		const buttons = () => [...view.contentEl.querySelectorAll<HTMLButtonElement>('button')];
		buttons().find((b) => b.textContent === 'Reconcile (4)')?.click();
		expect(openReconcileView).toHaveBeenCalledTimes(1);

		buttons().find((b) => b.textContent === 'Keep files instead')?.click();
		await Promise.resolve();
		expect(resolveInitialDeleteGuard).toHaveBeenCalledWith(false);

		buttons().find((b) => b.textContent === 'Pause')?.click();
		await Promise.resolve();
		expect(pauseSync).toHaveBeenCalledTimes(1);

		// globalStatus event triggers an immediate refresh.
		const callsBeforeEvent = getStatusSnapshot.mock.calls.length;
		snapshot = {
			...sampleSnapshot,
			paused: true,
			startupCatchUp: { running: false, lastMs: 0, maxMs: 0 },
		};
		events.trigger('globalStatus');
		await Promise.resolve();
		await Promise.resolve();
		expect(getStatusSnapshot.mock.calls.length).toBe(callsBeforeEvent + 1);
		expect(view.contentEl.textContent).toContain('Startup catch-up: not run yet');

		buttons().find((b) => b.textContent === 'Resume')?.click();
		await Promise.resolve();
		expect(resumeSync).toHaveBeenCalledTimes(1);

		// needsLogin state routes button to startGoogleLogin.
		snapshot = { ...sampleSnapshot, needsLogin: true };
		await vi.advanceTimersByTimeAsync(2000);
		expect(view.contentEl.textContent).toContain('Engine: Authorization required');
		buttons().find((b) => b.textContent === 'Log in')?.click();
		expect(startGoogleLogin).toHaveBeenCalledTimes(1);

		// Interval stops when the view is unloaded.
		await view.onClose();
		view.unload();
		const callsAfterUnload = getStatusSnapshot.mock.calls.length;
		await vi.advanceTimersByTimeAsync(6000);
		expect(getStatusSnapshot.mock.calls.length).toBe(callsAfterUnload);
	});

	it('waits for engine start, refreshes on globalStatus after start, and guards post-close awaits', async () => {
		const events = new Events();
		let started = false;
		const getStatusSnapshot = vi.fn(() => Promise.resolve(sampleSnapshot));
		const plugin = {
			isEngineStarted: () => started,
			getBridge: () => ({
				on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
				getStatusSnapshot,
			}),
		} as unknown as VaultSharePlugin;

		const view = new SyncStatusView({} as WorkspaceLeaf, plugin);
		await view.onOpen();
		expect(getStatusSnapshot).not.toHaveBeenCalled();
		expect(view.contentEl.textContent).toContain('Waiting for sync engine to start...');

		started = true;
		events.trigger('globalStatus');
		await Promise.resolve();
		await Promise.resolve();
		expect(getStatusSnapshot).toHaveBeenCalledTimes(1);
		expect(view.contentEl.textContent).toContain('Engine: Running');

		await view.onClose();

		// Closing while getStatusSnapshot is in flight ignores resolution and rejection cleanly.
		let rejectSnap!: (err: Error) => void;
		const slowPlugin = {
			isEngineStarted: () => true,
			getBridge: () => ({
				on: () => ({}),
				getStatusSnapshot: () =>
					new Promise<SyncStatusSnapshot>((_res, rej) => {
						rejectSnap = rej;
					}),
			}),
		} as unknown as VaultSharePlugin;
		const slowView = new SyncStatusView({} as WorkspaceLeaf, slowPlugin);
		const openPromise = slowView.onOpen();
		await slowView.onClose();
		rejectSnap(new Error('late failure'));
		await openPromise;
		expect(slowView.contentEl.textContent).not.toContain('late failure');
	});

	it('renders accountCheckPending warning and Repeated sync failures card', async () => {
		let snapshot: SyncStatusSnapshot = {
			...sampleSnapshot,
			accountCheckPending: true,
			failingPaths: [
				{ path: 'notes/stuck.md', attempts: 4, lastError: 'HTTP 403 rateLimitExceeded' },
			],
		};
		const plugin = {
			isEngineStarted: () => true,
			getBridge: () => ({
				on: () => ({}),
				getStatusSnapshot: () => Promise.resolve(snapshot),
			}),
		} as unknown as VaultSharePlugin;

		const view = new SyncStatusView({} as WorkspaceLeaf, plugin);
		await view.onOpen();

		expect(view.contentEl.textContent).toContain(
			'Confirming Google account… sync is on hold until verification succeeds.',
		);
		const cards = [...view.contentEl.querySelectorAll('.vaultshare-card')];
		const failingCard = cards.find((c) => c.textContent?.includes('Repeated sync failures'));
		expect(failingCard?.classList.contains('is-hidden')).toBe(false);
		expect(failingCard?.textContent).toContain('notes/stuck.md (4 attempts)');
		expect(failingCard?.textContent).toContain('HTTP 403 rateLimitExceeded');

		// Clearing both hides the cards.
		snapshot = { ...sampleSnapshot, accountCheckPending: false, failingPaths: [] };
		await vi.advanceTimersByTimeAsync(2000);
		expect(failingCard?.classList.contains('is-hidden')).toBe(true);
		const acctCard = cards.find((c) => c.textContent?.includes('Confirming Google account'));
		expect(acctCard?.classList.contains('is-hidden')).toBe(true);

		await view.onClose();
	});
});
