/**
 * Runtime boundary validators narrowing unknown JSON payloads returned by Go Wasm
 * without unsafe `any` casts.
 *
 * @packageDocumentation
 */

import type {
	CatchUpStatus,
	ConflictCandidate,
	ConflictCounts,
	ConflictItem,
	FailingPathEntry,
	FlushResult,
	FullScanStatus,
	GetConflictContentResult,
	GlobalStatusEvent,
	InitialDeleteGuard,
	InitialSyncSummary,
	LatencyStats,
	LogEntry,
	PresencePeerEntry,
	PresenceStatus,
	QueueCounts,
	ResolutionCounters,
	SyncStatusSnapshot,
} from '../settings.generated';

function asRecord(value: unknown, label: string): Record<string, unknown> {
	if (typeof value !== 'object' || value === null || Array.isArray(value)) {
		throw new Error(`Expected object for ${label}`);
	}
	return value as Record<string, unknown>;
}

function expectBool(rec: Record<string, unknown>, key: string, label: string): boolean {
	const v = rec[key];
	if (typeof v !== 'boolean') {
		throw new Error(`Expected boolean ${label}.${key}`);
	}
	return v;
}

function expectNumber(rec: Record<string, unknown>, key: string, label: string): number {
	const v = rec[key];
	if (typeof v !== 'number' || Number.isNaN(v)) {
		throw new Error(`Expected number ${label}.${key}`);
	}
	return v;
}

function expectString(rec: Record<string, unknown>, key: string, label: string): string {
	const v = rec[key];
	if (typeof v !== 'string') {
		throw new Error(`Expected string ${label}.${key}`);
	}
	return v;
}

function optionalString(rec: Record<string, unknown>, key: string, label: string): string | undefined {
	const v = rec[key];
	if (v === undefined) {
		return undefined;
	}
	if (typeof v !== 'string') {
		throw new Error(`Expected optional string ${label}.${key}`);
	}
	return v;
}

function optionalBool(rec: Record<string, unknown>, key: string, label: string): boolean | undefined {
	const v = rec[key];
	if (v === undefined) {
		return undefined;
	}
	if (typeof v !== 'boolean') {
		throw new Error(`Expected optional boolean ${label}.${key}`);
	}
	return v;
}

function optionalNumber(rec: Record<string, unknown>, key: string, label: string): number | undefined {
	const v = rec[key];
	if (v === undefined) {
		return undefined;
	}
	if (typeof v !== 'number' || Number.isNaN(v)) {
		throw new Error(`Expected optional number ${label}.${key}`);
	}
	return v;
}

function parseInitialDeleteGuard(value: unknown): InitialDeleteGuard | undefined {
	if (value === undefined || value === null) {
		return undefined;
	}
	const rec = asRecord(value, 'InitialDeleteGuard');
	return {
		count: expectNumber(rec, 'count', 'InitialDeleteGuard'),
		side: expectString(rec, 'side', 'InitialDeleteGuard'),
	};
}

/** Validates and returns a `GlobalStatusEvent`. */
export function parseGlobalStatusEvent(value: unknown): GlobalStatusEvent {
	const rec = asRecord(value, 'GlobalStatusEvent');
	return {
		paused: expectBool(rec, 'paused', 'GlobalStatusEvent'),
		needsLogin: expectBool(rec, 'needsLogin', 'GlobalStatusEvent'),
		awaitingInitialSync: expectBool(rec, 'awaitingInitialSync', 'GlobalStatusEvent'),
		pendingInitialDeletes: parseInitialDeleteGuard(rec.pendingInitialDeletes),
		conflictsTotal: expectNumber(rec, 'conflictsTotal', 'GlobalStatusEvent'),
		pendingWork: expectNumber(rec, 'pendingWork', 'GlobalStatusEvent'),
		catchingUp: expectBool(rec, 'catchingUp', 'GlobalStatusEvent'),
		fullScanActive: expectBool(rec, 'fullScanActive', 'GlobalStatusEvent'),
	};
}

/** Validates and returns an `InitialSyncSummary`. */
export function parseInitialSyncSummary(value: unknown): InitialSyncSummary {
	const rec = asRecord(value, 'InitialSyncSummary');
	return {
		localStatus: expectString(rec, 'localStatus', 'InitialSyncSummary'),
		driveStatus: expectString(rec, 'driveStatus', 'InitialSyncSummary'),
	};
}

/** Validates and returns a `FlushResult`. */
export function parseFlushResult(value: unknown): FlushResult {
	const rec = asRecord(value, 'FlushResult');
	return {
		drained: expectBool(rec, 'drained', 'FlushResult'),
		driveCheck: expectString(rec, 'driveCheck', 'FlushResult'),
	};
}

function parseFullScanStatus(value: unknown): FullScanStatus {
	const rec = asRecord(value, 'FullScanStatus');
	return {
		active: expectBool(rec, 'active', 'FullScanStatus'),
		scanned: expectNumber(rec, 'scanned', 'FullScanStatus'),
		total: expectNumber(rec, 'total', 'FullScanStatus'),
		filesPerSec: expectNumber(rec, 'filesPerSec', 'FullScanStatus'),
	};
}

function parseQueueCounts(value: unknown): QueueCounts {
	const rec = asRecord(value, 'QueueCounts');
	return {
		high: expectNumber(rec, 'high', 'QueueCounts'),
		bulk: expectNumber(rec, 'bulk', 'QueueCounts'),
	};
}

function parseCatchUpStatus(value: unknown): CatchUpStatus {
	const rec = asRecord(value, 'CatchUpStatus');
	return {
		running: expectBool(rec, 'running', 'CatchUpStatus'),
		lastMs: expectNumber(rec, 'lastMs', 'CatchUpStatus'),
		maxMs: expectNumber(rec, 'maxMs', 'CatchUpStatus'),
	};
}

function parseLatencyStats(value: unknown): LatencyStats {
	const rec = asRecord(value, 'LatencyStats');
	return {
		ewma: expectNumber(rec, 'ewma', 'LatencyStats'),
		last: expectNumber(rec, 'last', 'LatencyStats'),
		max: expectNumber(rec, 'max', 'LatencyStats'),
	};
}

function parseResolutionCounters(value: unknown): ResolutionCounters {
	const rec = asRecord(value, 'ResolutionCounters');
	return {
		merged: expectNumber(rec, 'merged', 'ResolutionCounters'),
		keptNewer: expectNumber(rec, 'keptNewer', 'ResolutionCounters'),
		keptOlder: expectNumber(rec, 'keptOlder', 'ResolutionCounters'),
		keptLocal: expectNumber(rec, 'keptLocal', 'ResolutionCounters'),
		keptDrive: expectNumber(rec, 'keptDrive', 'ResolutionCounters'),
		pushed: expectNumber(rec, 'pushed', 'ResolutionCounters'),
		pulled: expectNumber(rec, 'pulled', 'ResolutionCounters'),
		trashed: expectNumber(rec, 'trashed', 'ResolutionCounters'),
		renamed: expectNumber(rec, 'renamed', 'ResolutionCounters'),
		manualFlagged: expectNumber(rec, 'manualFlagged', 'ResolutionCounters'),
	};
}

function parseConflictCounts(value: unknown): ConflictCounts {
	const rec = asRecord(value, 'ConflictCounts');
	return {
		markers: expectNumber(rec, 'markers', 'ConflictCounts'),
		versions: expectNumber(rec, 'versions', 'ConflictCounts'),
		missing: expectNumber(rec, 'missing', 'ConflictCounts'),
		total: expectNumber(rec, 'total', 'ConflictCounts'),
	};
}

function parseStringArray(value: unknown, label: string): string[] {
	if (value === null || value === undefined) {
		return [];
	}
	if (!Array.isArray(value)) {
		throw new Error(`Expected array ${label}`);
	}
	return value.map((item) => {
		if (typeof item !== 'string') {
			throw new Error(`Expected string in ${label}`);
		}
		return item;
	});
}

function parsePresencePeerEntry(value: unknown): PresencePeerEntry {
	const rec = asRecord(value, 'PresencePeerEntry');
	return {
		clientKey: expectString(rec, 'clientKey', 'PresencePeerEntry'),
		isSelf: expectBool(rec, 'isSelf', 'PresencePeerEntry'),
		updatedAtSec: expectNumber(rec, 'updatedAtSec', 'PresencePeerEntry'),
		ageSec: expectNumber(rec, 'ageSec', 'PresencePeerEntry'),
		fresh: expectBool(rec, 'fresh', 'PresencePeerEntry'),
		views: parseStringArray(rec.views, 'PresencePeerEntry.views'),
	};
}

function parsePresenceStatus(value: unknown): PresenceStatus {
	const rec = asRecord(value, 'PresenceStatus');
	const rawEntries = rec.entries === null || rec.entries === undefined ? [] : rec.entries;
	if (!Array.isArray(rawEntries)) {
		throw new Error('Expected array PresenceStatus.entries');
	}
	return {
		localActive: expectBool(rec, 'localActive', 'PresenceStatus'),
		peerMode: expectString(rec, 'peerMode', 'PresenceStatus'),
		pollIntervalSec: expectNumber(rec, 'pollIntervalSec', 'PresenceStatus'),
		quietDelaySec: expectNumber(rec, 'quietDelaySec', 'PresenceStatus'),
		streamCapSec: expectNumber(rec, 'streamCapSec', 'PresenceStatus'),
		visiblePaths: parseStringArray(rec.visiblePaths, 'PresenceStatus.visiblePaths'),
		rootVersion: expectNumber(rec, 'rootVersion', 'PresenceStatus'),
		selfPresentOnDrive: expectBool(rec, 'selfPresentOnDrive', 'PresenceStatus'),
		entries: rawEntries.map((entry) => parsePresencePeerEntry(entry)),
	};
}

function parseFailingPathEntry(value: unknown): FailingPathEntry {
	const rec = asRecord(value, 'FailingPathEntry');
	return {
		path: expectString(rec, 'path', 'FailingPathEntry'),
		attempts: expectNumber(rec, 'attempts', 'FailingPathEntry'),
		lastError: expectString(rec, 'lastError', 'FailingPathEntry'),
		nextRetryAtMs: optionalNumber(rec, 'nextRetryAtMs', 'FailingPathEntry'),
	};
}

function parseFailingPaths(value: unknown): FailingPathEntry[] {
	if (value === null || value === undefined) {
		return [];
	}
	if (!Array.isArray(value)) {
		throw new Error('Expected array SyncStatusSnapshot.failingPaths');
	}
	return value.map((item) => parseFailingPathEntry(item));
}

/** Validates and returns a `SyncStatusSnapshot`. */
export function parseSyncStatusSnapshot(value: unknown): SyncStatusSnapshot {
	const rec = asRecord(value, 'SyncStatusSnapshot');
	return {
		paused: expectBool(rec, 'paused', 'SyncStatusSnapshot'),
		needsLogin: expectBool(rec, 'needsLogin', 'SyncStatusSnapshot'),
		awaitingInitialSync: expectBool(rec, 'awaitingInitialSync', 'SyncStatusSnapshot'),
		pendingInitialDeletes: parseInitialDeleteGuard(rec.pendingInitialDeletes),
		accountCheckPending: expectBool(rec, 'accountCheckPending', 'SyncStatusSnapshot'),
		fullScan: parseFullScanStatus(rec.fullScan),
		queued: parseQueueCounts(rec.queued),
		inFlight: expectNumber(rec, 'inFlight', 'SyncStatusSnapshot'),
		highPriLatencyMs: parseLatencyStats(rec.highPriLatencyMs),
		startupCatchUp: parseCatchUpStatus(rec.startupCatchUp),
		sessionResolutions: parseResolutionCounters(rec.sessionResolutions),
		conflicts: parseConflictCounts(rec.conflicts),
		presence: parsePresenceStatus(rec.presence),
		failingPaths: parseFailingPaths(rec.failingPaths),
	};
}

/** Validates and returns a single `LogEntry`. */
export function parseLogEntry(value: unknown): LogEntry {
	const rec = asRecord(value, 'LogEntry');
	return {
		timestampMs: expectNumber(rec, 'timestampMs', 'LogEntry'),
		severity: expectString(rec, 'severity', 'LogEntry'),
		message: expectString(rec, 'message', 'LogEntry'),
		detail: optionalString(rec, 'detail', 'LogEntry'),
	};
}

/** Validates and returns an array of `LogEntry` items (normalizing null to `[]`). */
export function parseLogEntries(value: unknown): LogEntry[] {
	if (value === null) {
		return [];
	}
	if (!Array.isArray(value)) {
		throw new Error('Expected array for LogEntry[]');
	}
	return value.map((item) => parseLogEntry(item));
}

function parseConflictCandidate(value: unknown): ConflictCandidate {
	const rec = asRecord(value, 'ConflictCandidate');
	return {
		source: expectString(rec, 'source', 'ConflictCandidate'),
		fileId: optionalString(rec, 'fileId', 'ConflictCandidate'),
		name: expectString(rec, 'name', 'ConflictCandidate'),
		mimeType: expectString(rec, 'mimeType', 'ConflictCandidate'),
		modifiedTime: expectString(rec, 'modifiedTime', 'ConflictCandidate'),
		size: expectNumber(rec, 'size', 'ConflictCandidate'),
		trashed: optionalBool(rec, 'trashed', 'ConflictCandidate'),
		md5: optionalString(rec, 'md5', 'ConflictCandidate'),
	};
}

/** Validates and returns an array of `ConflictItem` entries (normalizing null to `[]`). */
export function parseConflictItems(value: unknown): ConflictItem[] {
	if (value === null) {
		return [];
	}
	if (!Array.isArray(value)) {
		throw new Error('Expected array for ConflictItem[]');
	}
	return value.map((item) => {
		const rec = asRecord(item, 'ConflictItem');
		const rawCandidates = rec.candidates === null || rec.candidates === undefined ? [] : rec.candidates;
		if (!Array.isArray(rawCandidates)) {
			throw new Error('Expected array ConflictItem.candidates');
		}
		return {
			path: expectString(rec, 'path', 'ConflictItem'),
			kind: expectString(rec, 'kind', 'ConflictItem'),
			summary: expectString(rec, 'summary', 'ConflictItem'),
			detectedAtMs: expectNumber(rec, 'detectedAtMs', 'ConflictItem'),
			candidates: rawCandidates.map((c) => parseConflictCandidate(c)),
			mergeable: expectBool(rec, 'mergeable', 'ConflictItem'),
		};
	});
}

/** Validates and returns a `GetConflictContentResult`. */
export function parseGetConflictContentResult(value: unknown): GetConflictContentResult {
	const rec = asRecord(value, 'GetConflictContentResult');
	return {
		text: optionalString(rec, 'text', 'GetConflictContentResult'),
		isBinary: expectBool(rec, 'isBinary', 'GetConflictContentResult'),
		mimeType: expectString(rec, 'mimeType', 'GetConflictContentResult'),
		size: expectNumber(rec, 'size', 'GetConflictContentResult'),
	};
}
