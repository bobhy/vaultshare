/**
 * Unit tests for Wasm boundary JSON validators.
 *
 * @packageDocumentation
 */

import { describe, expect, it } from 'vitest';
import {
	parseConflictItems,
	parseFlushResult,
	parseGetConflictContentResult,
	parseGlobalStatusEvent,
	parseLogEntries,
	parseLogEntry,
	parseSyncStatusSnapshot,
} from './validators';

describe('Wasm JSON validators', () => {
	it('parses valid GlobalStatusEvent and FlushResult payloads', () => {
		const status = { paused: false, needsLogin: true, conflictsTotal: 3, pendingWork: 2, catchingUp: true };
		expect(parseGlobalStatusEvent(status)).toEqual(status);
		expect(parseFlushResult({ drained: true, driveCheck: 'done' })).toEqual({ drained: true, driveCheck: 'done' });
	});

	it.each([
		{ name: 'null payload', input: null, error: /Expected object/ },
		{ name: 'wrong field type', input: { paused: 'no' }, error: /GlobalStatusEvent\.paused/ },
	])('rejects malformed GlobalStatusEvent ($name)', ({ input, error }) => {
		expect(() => parseGlobalStatusEvent(input)).toThrow(error);
	});

	it('parses SyncStatusSnapshot with all telemetry fields', () => {
		const snap = parseSyncStatusSnapshot({
			paused: false,
			needsLogin: false,
			fullScan: { active: true, scanned: 12, total: 50, filesPerSec: 8.5 },
			queued: { high: 1, bulk: 4 },
			inFlight: 2,
			pollIntervalMs: 5000,
			highPriLatencyMs: { ewma: 15.2, last: 12.0, max: 40.0 },
			startupCatchUp: { running: false, lastMs: 1250, maxMs: 4000 },
			sessionResolutions: {
				merged: 1,
				keptNewer: 2,
				keptOlder: 0,
				keptLocal: 1,
				keptDrive: 0,
				pushed: 5,
				pulled: 3,
				trashed: 1,
				renamed: 2,
				manualFlagged: 1,
			},
			conflicts: { markers: 1, versions: 2, missing: 0, total: 3 },
		});
		expect(snap.fullScan.filesPerSec).toBe(8.5);
		expect(snap.conflicts.total).toBe(3);
		expect(snap.pollIntervalMs).toBe(5000);
		expect(snap.startupCatchUp).toEqual({ running: false, lastMs: 1250, maxMs: 4000 });
	});

	it('normalizes null slices to empty arrays for logs and conflicts', () => {
		expect(parseLogEntries(null)).toEqual([]);
		expect(parseConflictItems(null)).toEqual([]);
	});

	it('parses ConflictItem.mergeable and rejects an item without it', () => {
		const item = { path: 'n.md', kind: 'versions', summary: 's', detectedAtMs: 1, candidates: [] };
		expect(parseConflictItems([{ ...item, mergeable: true }])[0]?.mergeable).toBe(true);
		expect(() => parseConflictItems([item])).toThrow(/mergeable/);
	});

	it('validates LogEntry and GetConflictContentResult', () => {
		const entry = parseLogEntry({
			timestampMs: 1700000000000,
			severity: 'WARNING',
			message: 'Drive mismatch',
			detail: 'note.md',
		});
		expect(entry.severity).toBe('WARNING');

		const preview = parseGetConflictContentResult({
			isBinary: true,
			mimeType: 'image/png',
			size: 2048,
		});
		expect(preview.isBinary).toBe(true);
		expect(preview.text).toBeUndefined();
	});
});
