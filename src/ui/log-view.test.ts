/**
 * Unit tests for log severity ordering and single-line log formatting helpers.
 *
 * @packageDocumentation
 */

import { describe, expect, it } from 'vitest';
import { formatLogLine, formatLogMessage, severityRank } from './log-view';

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
