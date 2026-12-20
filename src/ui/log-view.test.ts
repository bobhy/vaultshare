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
			getCurrentStatus: () => ({ paused: false, needsLogin: false, conflictsTotal: 0, pendingWork: 0, catchingUp: false }),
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
});
