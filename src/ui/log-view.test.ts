/**
 * Unit tests for `LogView` and its log severity ordering and single-line formatting helpers.
 *
 * @packageDocumentation
 */

import { Events, type WorkspaceLeaf } from 'obsidian';
import { describe, expect, it, vi } from 'vitest';
import type VaultSharePlugin from '../main';
import { formatLogLine, formatLogMessage, LogView, severityRank } from './log-view';

describe('log-view formatting helpers', () => {
	it('orders log severities monotonically', () => {
		expect(severityRank('DEBUG')).toBeLessThan(severityRank('INFO'));
		expect(severityRank('INFO')).toBeLessThan(severityRank('WARNING'));
		expect(severityRank('WARNING')).toBeLessThan(severityRank('ERROR'));
	});

	it.each([
		{
			name: 'joins message and detail with colon',
			entry: { timestampMs: 1, severity: 'INFO' as const, message: 'Full Scan completed', detail: 'scanned=2' },
			want: 'Full Scan completed: scanned=2',
		},
		{
			name: 'preserves spaces in file paths',
			entry: { timestampMs: 2, severity: 'INFO' as const, message: 'Pushed local edit to Drive', detail: 'Second note.md' },
			want: 'Pushed local edit to Drive: Second note.md',
		},
		{
			name: 'flattens newlines in detail',
			entry: { timestampMs: 3, severity: 'WARNING' as const, message: 'Drive error', detail: 'line 1\nline 2' },
			want: 'Drive error: line 1 line 2',
		},
		{
			name: 'omits colon when detail is absent',
			entry: { timestampMs: 4, severity: 'INFO' as const, message: 'Conflict resolution paused' },
			want: 'Conflict resolution paused',
		},
	])('formatLogMessage: $name', ({ entry, want }) => {
		expect(formatLogMessage(entry)).toBe(want);
	});

	it('formats a full log line with severity and message', () => {
		expect(
			formatLogLine({
				timestampMs: 1700000000000,
				severity: 'WARNING',
				message: 'Drive mismatch',
				detail: 'Welcome.md',
			}),
		).toMatch(/WARNING Drive mismatch: Welcome\.md$/);
	});
});

describe('LogView', () => {
	it('hydrates logs, enables stream, filters by severity, and disables stream on close', async () => {
		const events = new Events();
		const setLogStream = vi.fn(() => Promise.resolve());
		const getLogs = vi.fn(() =>
			Promise.resolve([
				{ timestampMs: 1, severity: 'DEBUG', message: 'debug line' },
				{ timestampMs: 2, severity: 'WARNING', message: 'warn line' },
			]),
		);
		const plugin = {
			isEngineStarted: () => true,
			getCurrentStatus: () => ({ paused: false, needsLogin: false, conflictsTotal: 0, pendingWork: 0, catchingUp: false, fullScanActive: false }),
			getBridge: () => ({
				on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
				getStatusSnapshot: () => Promise.resolve({ paused: false }),
				getLogs,
				setLogStream,
			}),
		} as unknown as VaultSharePlugin;

		const view = new LogView({} as WorkspaceLeaf, plugin);
		await view.onOpen();

		expect(getLogs).toHaveBeenCalledTimes(1);
		expect(setLogStream).toHaveBeenCalledWith(true);
		// Default minSeverity is INFO, so DEBUG is filtered out.
		expect(view.contentEl.textContent).toContain('warn line');
		expect(view.contentEl.textContent).not.toContain('debug line');

		events.trigger('logEntry', { timestampMs: 3, severity: 'ERROR', message: 'live error' });
		expect(view.contentEl.textContent).toContain('live error');

		await view.onClose();
		expect(setLogStream).toHaveBeenCalledWith(false);
	});

	it('supports severity dropdown change, Clear, and synced Pause/Resume buttons', async () => {
		const events = new Events();
		const pauseSync = vi.fn(() => Promise.resolve());
		const resumeSync = vi.fn(() => Promise.resolve());
		const getLogs = vi.fn(() =>
			Promise.resolve([
				{ timestampMs: 1, severity: 'DEBUG', message: 'debug line' },
				{ timestampMs: 2, severity: 'INFO', message: 'info line' },
			]),
		);
		let paused = false;
		const plugin = {
			isEngineStarted: () => true,
			getCurrentStatus: () => ({ paused, needsLogin: false, conflictsTotal: 0, pendingWork: 0, catchingUp: false, fullScanActive: false }),
			pauseSync,
			resumeSync,
			getBridge: () => ({
				on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
				getStatusSnapshot: () => Promise.resolve({ paused }),
				getLogs,
				setLogStream: vi.fn(() => Promise.resolve()),
			}),
		} as unknown as VaultSharePlugin;

		const view = new LogView({} as WorkspaceLeaf, plugin);
		await view.onOpen();

		// Switching severity dropdown to DEBUG reveals debug entries.
		const select = view.contentEl.querySelector('select');
		expect(select).not.toBeNull();
		select!.value = 'DEBUG';
		select!.dispatchEvent(new Event('change'));
		await Promise.resolve();
		await Promise.resolve();
		expect(getLogs).toHaveBeenLastCalledWith('DEBUG');
		expect(view.contentEl.textContent).toContain('debug line');

		// Pause button calls pauseSync; updating status switches it to Resume.
		const buttons = () => [...view.contentEl.querySelectorAll<HTMLButtonElement>('button')];
		buttons().find((b) => b.textContent === 'Pause')?.click();
		await Promise.resolve();
		expect(pauseSync).toHaveBeenCalledTimes(1);

		paused = true;
		events.trigger('globalStatus', { paused: true, needsLogin: false, conflictsTotal: 0, pendingWork: 0, catchingUp: false, fullScanActive: false });
		buttons().find((b) => b.textContent === 'Resume')?.click();
		await Promise.resolve();
		expect(resumeSync).toHaveBeenCalledTimes(1);

		// Clear empties displayed log entries.
		buttons().find((b) => b.textContent === 'Clear')?.click();
		expect(view.contentEl.textContent).not.toContain('debug line');
		expect(view.contentEl.textContent).not.toContain('info line');

		await view.onClose();
	});

	it('renders error and pre-start states cleanly', async () => {
		const preStartPlugin = {
			isEngineStarted: () => false,
			getCurrentStatus: () => ({ paused: false, needsLogin: false, conflictsTotal: 0, pendingWork: 0, catchingUp: false, fullScanActive: false }),
			getBridge: () => null,
		} as unknown as VaultSharePlugin;
		const preStartView = new LogView({} as WorkspaceLeaf, preStartPlugin);
		await preStartView.onOpen();
		expect(preStartView.contentEl.textContent).toContain('Engine not started yet.');
		await preStartView.onClose();

		const errPlugin = {
			isEngineStarted: () => true,
			getCurrentStatus: () => ({ paused: false, needsLogin: false, conflictsTotal: 0, pendingWork: 0, catchingUp: false, fullScanActive: false }),
			getBridge: () => ({
				on: () => ({}),
				getStatusSnapshot: () => Promise.resolve({ paused: false }),
				getLogs: () => Promise.reject(new Error('log read failed')),
				setLogStream: vi.fn(() => Promise.resolve()),
			}),
		} as unknown as VaultSharePlugin;
		const errView = new LogView({} as WorkspaceLeaf, errPlugin);
		await errView.onOpen();
		expect(errView.contentEl.textContent).toContain('log read failed');
		await errView.onClose();
	});

	it('honors settings.logMinSeverity, evicts oldest row via rowByEntry, and preserves existing rows on prepend', async () => {
		const events = new Events();
		const plugin = {
			isEngineStarted: () => true,
			settings: { logMinSeverity: 'WARNING', logHorizon: 2 },
			getBridge: () => ({
				on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
				getStatusSnapshot: () => Promise.resolve({ paused: false }),
				getLogs: () =>
					Promise.resolve([
						{ timestampMs: 1, severity: 'INFO', message: 'info ignored' },
						{ timestampMs: 2, severity: 'WARNING', message: 'warn one' },
					]),
				setLogStream: vi.fn(() => Promise.resolve()),
			}),
		} as unknown as VaultSharePlugin;

		const view = new LogView({} as WorkspaceLeaf, plugin);
		await view.onOpen();
		expect(view.contentEl.textContent).toContain('warn one');
		expect(view.contentEl.textContent).not.toContain('info ignored');

		const initialWarnRow = view.contentEl.querySelector('.vaultshare-log-row');
		expect(initialWarnRow).not.toBeNull();

		// Appending an ERROR entry evicts the oldest (INFO, unrendered) entry and prepends ERROR without rebuilding warnRow.
		events.trigger('logEntry', { timestampMs: 3, severity: 'ERROR', message: 'err two' });
		const rowsAfterErr = [...view.contentEl.querySelectorAll('.vaultshare-log-row')];
		expect(rowsAfterErr).toHaveLength(2);
		expect(rowsAfterErr[0]?.textContent).toContain('err two');
		expect(rowsAfterErr[1]).toBe(initialWarnRow);

		// Appending another INFO entry evicts 'warn one' (rendered) and leaves only 'err two'.
		events.trigger('logEntry', { timestampMs: 4, severity: 'INFO', message: 'info three' });
		const rowsAfterInfo = [...view.contentEl.querySelectorAll('.vaultshare-log-row')];
		expect(rowsAfterInfo).toHaveLength(1);
		expect(rowsAfterInfo[0]?.textContent).toContain('err two');
		expect(view.contentEl.textContent).not.toContain('warn one');

		// Two more INFO entries evict 'err two' and 'info three', restoring empty placeholder.
		events.trigger('logEntry', { timestampMs: 5, severity: 'INFO', message: 'info four' });
		events.trigger('logEntry', { timestampMs: 6, severity: 'INFO', message: 'info five' });
		expect(view.contentEl.querySelectorAll('.vaultshare-log-row')).toHaveLength(0);
		expect(view.contentEl.textContent).toContain('No matching log entries.');

		await view.onClose();
	});

	it('ref-counts stream subscriptions across multiple LogViews and handles mid-await close', async () => {
		const events = new Events();
		const setLogStream = vi.fn(() => Promise.resolve());
		const bridge = {
			on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
			getStatusSnapshot: () => Promise.resolve({ paused: false }),
			getLogs: () => Promise.resolve([]),
			setLogStream,
		};
		const plugin = {
			isEngineStarted: () => true,
			getBridge: () => bridge,
		} as unknown as VaultSharePlugin;

		const v1 = new LogView({} as WorkspaceLeaf, plugin);
		const v2 = new LogView({} as WorkspaceLeaf, plugin);
		await v1.onOpen();
		expect(setLogStream).toHaveBeenCalledTimes(1);
		expect(setLogStream).toHaveBeenLastCalledWith(true);

		await v2.onOpen();
		// Second open reuses active stream without calling setLogStream(true) again.
		expect(setLogStream).toHaveBeenCalledTimes(1);

		await v1.onClose();
		// Closing first view keeps stream active while second is open.
		expect(setLogStream).toHaveBeenCalledTimes(1);

		await v2.onClose();
		expect(setLogStream).toHaveBeenCalledTimes(2);
		expect(setLogStream).toHaveBeenLastCalledWith(false);

		// Closing mid-await setLogStream(true) releases stream ref cleanly.
		let resolveStream!: () => void;
		const slowSetLogStream = vi.fn(
			(enabled: boolean) =>
				enabled
					? new Promise<void>((r) => {
						resolveStream = r;
					})
					: Promise.resolve(),
		);
		const slowBridge = {
			on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
			getStatusSnapshot: () => Promise.resolve({ paused: false }),
			getLogs: () => Promise.resolve([]),
			setLogStream: slowSetLogStream,
		};
		const slowPlugin = {
			isEngineStarted: () => true,
			getBridge: () => slowBridge,
		} as unknown as VaultSharePlugin;
		const v3 = new LogView({} as WorkspaceLeaf, slowPlugin);
		const openPromise = v3.onOpen();
		await Promise.resolve();
		await Promise.resolve();
		await v3.onClose();
		resolveStream();
		await openPromise;
		expect(slowSetLogStream).toHaveBeenCalledWith(true);
		expect(slowSetLogStream).toHaveBeenCalledWith(false);

		// Closing mid-Promise.all skips setLogStream(true) entirely.
		let resolveLogs!: (entries: []) => void;
		const slowLogsBridge = {
			on: () => ({}),
			getStatusSnapshot: () => Promise.resolve({ paused: false }),
			getLogs: () => new Promise<[]>((r) => {
				resolveLogs = r;
			}),
			setLogStream: vi.fn(() => Promise.resolve()),
		};
		const v4 = new LogView(
			{} as WorkspaceLeaf,
			{ isEngineStarted: () => true, getBridge: () => slowLogsBridge } as unknown as VaultSharePlugin,
		);
		const open4 = v4.onOpen();
		await v4.onClose();
		resolveLogs([]);
		await open4;
		expect(slowLogsBridge.setLogStream).not.toHaveBeenCalled();
	});
});
