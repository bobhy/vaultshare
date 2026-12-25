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
	parseInitialSyncSummary,
	parseLogEntries,
	parseLogEntry,
	parseSyncStatusSnapshot,
} from './validators';

const validSnapshot = {
	paused: false,
	needsLogin: false,
	awaitingInitialSync: false,
	accountCheckPending: false,
	fullScan: { active: true, scanned: 12, total: 50, filesPerSec: 8.5 },
	queued: { high: 1, bulk: 4 },
	inFlight: 2,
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
	presence: {
		localActive: true,
		peerMode: 'overlap',
		pollIntervalSec: 10,
		quietDelaySec: 10,
		streamCapSec: 15,
		visiblePaths: ['Notes/a.md'],
		rootVersion: 7,
		selfPresentOnDrive: true,
		entries: [
			{
				clientKey: 'vsp_abcd1234',
				isSelf: true,
				updatedAtSec: 1700000000,
				ageSec: 4,
				fresh: true,
				views: ['Notes/a.md'],
			},
		],
	},
	failingPaths: [
		{
			path: 'Broken.md',
			attempts: 3,
			lastError: 'download failed',
			nextRetryAtMs: 1700000120000,
		},
	],
};

describe('Wasm JSON validators', () => {
	it('parses valid GlobalStatusEvent, FlushResult, and InitialSyncSummary payloads', () => {
		const status = {
			paused: false,
			needsLogin: true,
			awaitingInitialSync: true,
			pendingInitialDeletes: { count: 21, side: 'local' },
			conflictsTotal: 3,
			pendingWork: 2,
			catchingUp: true,
			fullScanActive: true,
		};
		expect(parseGlobalStatusEvent(status)).toEqual(status);
		expect(parseFlushResult({ drained: true, driveCheck: 'done' })).toEqual({ drained: true, driveCheck: 'done' });
		expect(parseInitialSyncSummary({ localStatus: 'populated', driveStatus: 'notCreated' })).toEqual({
			localStatus: 'populated',
			driveStatus: 'notCreated',
		});
	});

	it.each([
		{ name: 'null payload', input: null, error: /Expected object/ },
		{ name: 'array payload', input: [], error: /Expected object/ },
		{ name: 'wrong bool type', input: { paused: 'no' }, error: /GlobalStatusEvent\.paused/ },
		{
			name: 'NaN number field',
			input: {
				paused: false,
				needsLogin: false,
				awaitingInitialSync: false,
				conflictsTotal: Number.NaN,
				pendingWork: 0,
				catchingUp: false,
				fullScanActive: false,
			},
			error: /GlobalStatusEvent\.conflictsTotal/,
		},
		{
			name: 'missing fullScanActive',
			input: {
				paused: false,
				needsLogin: false,
				awaitingInitialSync: false,
				conflictsTotal: 0,
				pendingWork: 0,
				catchingUp: false,
			},
			error: /GlobalStatusEvent\.fullScanActive/,
		},
	])('rejects malformed GlobalStatusEvent ($name)', ({ input, error }) => {
		expect(() => parseGlobalStatusEvent(input)).toThrow(error);
	});

	it.each([
		{ name: 'non-object', input: 'bad', error: /Expected object for FlushResult/ },
		{ name: 'missing driveCheck', input: { drained: true }, error: /FlushResult\.driveCheck/ },
	])('rejects malformed FlushResult ($name)', ({ input, error }) => {
		expect(() => parseFlushResult(input)).toThrow(error);
	});

	it('parses SyncStatusSnapshot with all telemetry fields', () => {
		const snap = parseSyncStatusSnapshot(validSnapshot);
		expect(snap.fullScan.filesPerSec).toBe(8.5);
		expect(snap.conflicts.total).toBe(3);
		expect(snap.awaitingInitialSync).toBe(false);
		expect(snap.startupCatchUp).toEqual({ running: false, lastMs: 1250, maxMs: 4000 });
		expect(snap.presence).toEqual(validSnapshot.presence);
		expect(snap.accountCheckPending).toBe(false);
		expect(snap.failingPaths).toEqual(validSnapshot.failingPaths);

		const normalized = parseSyncStatusSnapshot({
			...validSnapshot,
			failingPaths: null,
			presence: {
				...validSnapshot.presence,
				visiblePaths: null,
				entries: null,
			},
		});
		expect(normalized.failingPaths).toEqual([]);
		expect(normalized.presence.visiblePaths).toEqual([]);
		expect(normalized.presence.entries).toEqual([]);

		const normalizedViews = parseSyncStatusSnapshot({
			...validSnapshot,
			presence: {
				...validSnapshot.presence,
				entries: [{ ...validSnapshot.presence.entries[0], views: null }],
			},
		});
		expect(normalizedViews.presence.entries[0]?.views).toEqual([]);
	});

	it.each([
		{ name: 'bad fullScan', patch: { fullScan: null }, error: /FullScanStatus/ },
		{ name: 'bad queued', patch: { queued: { high: 'x', bulk: 0 } }, error: /QueueCounts\.high/ },
		{ name: 'bad highPriLatencyMs', patch: { highPriLatencyMs: [] }, error: /LatencyStats/ },
		{ name: 'bad startupCatchUp', patch: { startupCatchUp: { running: 'no', lastMs: 0, maxMs: 0 } }, error: /CatchUpStatus\.running/ },
		{ name: 'bad sessionResolutions', patch: { sessionResolutions: {} }, error: /ResolutionCounters\.merged/ },
		{ name: 'bad conflicts', patch: { conflicts: null }, error: /ConflictCounts/ },
		{ name: 'missing presence', patch: { presence: null }, error: /Expected object for PresenceStatus/ },
		{ name: 'bad presence.peerMode', patch: { presence: { ...validSnapshot.presence, peerMode: 12 } }, error: /PresenceStatus\.peerMode/ },
		{ name: 'bad presence.visiblePaths type', patch: { presence: { ...validSnapshot.presence, visiblePaths: 'a.md' } }, error: /Expected array PresenceStatus\.visiblePaths/ },
		{ name: 'bad presence.visiblePaths item', patch: { presence: { ...validSnapshot.presence, visiblePaths: [42] } }, error: /Expected string in PresenceStatus\.visiblePaths/ },
		{ name: 'bad presence.entries type', patch: { presence: { ...validSnapshot.presence, entries: {} } }, error: /Expected array PresenceStatus\.entries/ },
		{ name: 'bad PresencePeerEntry.clientKey', patch: { presence: { ...validSnapshot.presence, entries: [{ ...validSnapshot.presence.entries[0], clientKey: null }] } }, error: /PresencePeerEntry\.clientKey/ },
		{ name: 'bad PresencePeerEntry.views item', patch: { presence: { ...validSnapshot.presence, entries: [{ ...validSnapshot.presence.entries[0], views: [true] }] } }, error: /Expected string in PresencePeerEntry\.views/ },
		{ name: 'bad accountCheckPending', patch: { accountCheckPending: 'yes' }, error: /SyncStatusSnapshot\.accountCheckPending/ },
		{ name: 'bad failingPaths type', patch: { failingPaths: {} }, error: /Expected array SyncStatusSnapshot\.failingPaths/ },
		{ name: 'bad FailingPathEntry.attempts', patch: { failingPaths: [{ path: 'a.md', attempts: 'three', lastError: 'err' }] }, error: /FailingPathEntry\.attempts/ },
		{ name: 'bad FailingPathEntry.nextRetryAtMs', patch: { failingPaths: [{ path: 'a.md', attempts: 3, lastError: 'err', nextRetryAtMs: 'soon' }] }, error: /FailingPathEntry\.nextRetryAtMs/ },
	])('rejects malformed SyncStatusSnapshot ($name)', ({ patch, error }) => {
		expect(() => parseSyncStatusSnapshot({ ...validSnapshot, ...patch })).toThrow(error);
	});

	it('normalizes null slices to empty arrays and rejects non-arrays for logs and conflicts', () => {
		expect(parseLogEntries(null)).toEqual([]);
		expect(parseConflictItems(null)).toEqual([]);
		expect(
			parseConflictItems([
				{
					path: 'n.md',
					kind: 'missing',
					summary: 'Gone',
					detectedAtMs: 100,
					candidates: null,
					mergeable: false,
				},
			]),
		).toEqual([
			{
				path: 'n.md',
				kind: 'missing',
				summary: 'Gone',
				detectedAtMs: 100,
				candidates: [],
				mergeable: false,
			},
		]);
		expect(() => parseLogEntries({})).toThrow(/Expected array for LogEntry/);
		expect(() => parseConflictItems({})).toThrow(/Expected array for ConflictItem/);
	});

	it('parses ConflictItem and ConflictCandidate fields and rejects malformed entries', () => {
		const candidate = {
			source: 'drive',
			fileId: 'f-1',
			name: 'n.md',
			mimeType: 'text/markdown',
			modifiedTime: '2026-12-01T00:00:00Z',
			size: 42,
			trashed: false,
			md5: 'abc123',
		};
		const item = {
			path: 'n.md',
			kind: 'versions',
			summary: 's',
			detectedAtMs: 1,
			candidates: [candidate],
			mergeable: true,
		};
		const parsed = parseConflictItems([item]);
		expect(parsed).toEqual([item]);

		expect(() => parseConflictItems([{ ...item, mergeable: undefined }])).toThrow(/mergeable/);
		expect(() => parseConflictItems([{ ...item, candidates: 'bad' }])).toThrow(/ConflictItem\.candidates/);
		expect(() => parseConflictItems([{ ...item, candidates: [{ ...candidate, trashed: 'no' }] }])).toThrow(
			/ConflictCandidate\.trashed/,
		);
		expect(() => parseConflictItems([{ ...item, candidates: [{ ...candidate, md5: 123 }] }])).toThrow(
			/ConflictCandidate\.md5/,
		);
	});

	it('validates LogEntry and GetConflictContentResult (binary and text)', () => {
		const entry = parseLogEntry({
			timestampMs: 1700000000000,
			severity: 'WARNING',
			message: 'Drive mismatch',
			detail: 'note.md',
		});
		expect(entry.severity).toBe('WARNING');
		expect(() => parseLogEntry({ timestampMs: 1, severity: 'INFO', message: 'ok', detail: 42 })).toThrow(
			/LogEntry\.detail/,
		);

		const binPreview = parseGetConflictContentResult({
			isBinary: true,
			mimeType: 'image/png',
			size: 2048,
		});
		expect(binPreview.isBinary).toBe(true);
		expect(binPreview.text).toBeUndefined();

		const textPreview = parseGetConflictContentResult({
			text: 'hello',
			isBinary: false,
			mimeType: 'text/markdown',
			size: 5,
		});
		expect(textPreview.text).toBe('hello');
		expect(() => parseGetConflictContentResult({ text: 99, isBinary: false, mimeType: 'text/plain', size: 1 })).toThrow(
			/GetConflictContentResult\.text/,
		);
	});
});
