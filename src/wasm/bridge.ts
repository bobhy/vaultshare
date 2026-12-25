/**
 * Lazy-loading bridge between the Obsidian TypeScript plugin and the embedded Go Wasm module.
 *
 * @packageDocumentation
 */

import * as obsidian from 'obsidian';
import type { App } from 'obsidian';
import '../../build/wasm_exec.js';
import wasmGzipBytes from '../../build/plugin.wasm.gz';
import type {
	ConfirmInitialSyncRequest,
	ConflictItem,
	FlushPendingRequest,
	FlushResult,
	GetConflictContentRequest,
	GetConflictContentResult,
	GetLogsRequest,
	GlobalStatusEvent,
	InitialSyncSummary,
	LogEntry,
	PathRequest,
	PluginSettings,
	ResolveInitialDeleteGuardRequest,
	ResolveVersionConflictRequest,
	SetLogStreamRequest,
	SetOpenPathsRequest,
	SetRefreshTokenRequest,
	SetUserActiveRequest,
	SetVisibleRequest,
	SyncStatusSnapshot,
	TriggerEventSyncRequest,
	VaultEventPayload,
} from '../settings.generated';
import type { WasmBridgeApi, WasmWindowGlobals } from './types';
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

const INIT_TIMEOUT_MS = 5000;
const POLL_INTERVAL_MS = 10;

/** Callback type supplied by UI open-file locking to serialize local file writes. */
export type OpenFileLockHandler = (path: string, fn: () => Promise<void>) => Promise<void>;

function wasmGlobals(): WasmWindowGlobals {
	return window as unknown as WasmWindowGlobals;
}

async function inflateWasm(compressed: Uint8Array): Promise<ArrayBuffer> {
	if (typeof DecompressionStream === 'undefined') {
		throw new Error('DecompressionStream API is unavailable in this runtime');
	}
	const stream = new Blob([new Uint8Array(compressed)])
		.stream()
		.pipeThrough(new DecompressionStream('gzip'));
	return await new Response(stream).arrayBuffer();
}

/**
 * Manages the lifecycle of the Go WebAssembly runtime and marshals Promise-based
 * RPC calls between Obsidian TypeScript code and Go.
 */
export class GoWasmBridge {
	private readyPromise: Promise<WasmBridgeApi> | null = null;
	private initGen = 0;
	private readonly app: App;
	private readonly events = new obsidian.Events();
	private lockHandler: OpenFileLockHandler;

	/** Creates a Wasm bridge bound to the active Obsidian `App`. */
	constructor(app: App, lockHandler?: OpenFileLockHandler) {
		this.app = app;
		this.lockHandler = lockHandler ?? (async (_path, fn) => {
			await fn();
		});
	}

	/** Replaces the open-file lock handler invoked by Go before local writes. */
	setOpenFileLockHandler(handler: OpenFileLockHandler): void {
		this.lockHandler = handler;
	}

	/** Subscribes to Go `globalStatus` updates. */
	on(name: 'globalStatus', callback: (ev: GlobalStatusEvent) => unknown): obsidian.EventRef;
	/** Subscribes to live Go `logEntry` events. */
	on(name: 'logEntry', callback: (entry: LogEntry) => unknown): obsidian.EventRef;
	/** Subscribes to custom Go-emitted UI events. */
	on(name: string, callback: (...data: unknown[]) => unknown): obsidian.EventRef;
	on(name: string, callback: (...data: never[]) => unknown): obsidian.EventRef {
		return this.events.on(name, callback as (...data: unknown[]) => unknown);
	}

	/** Unsubscribes a previously registered event listener. */
	offref(ref: obsidian.EventRef): void {
		this.events.offref(ref);
	}

	/** Re-broadcasts a validated `GlobalStatusEvent` to bridge listeners. */
	notifyGlobalStatus(ev: GlobalStatusEvent): void {
		try {
			this.events.trigger('globalStatus', ev);
		} catch (err: unknown) {
			console.error('VaultShare host notifyGlobalStatus error:', err);
		}
	}

	/** Initializes the Wasm runtime, loads persisted state, and starts the Go sync engine. */
	async start(
		settings: PluginSettings,
		options?: { prevQuitLogs?: LogEntry[]; pluginVersion?: string },
	): Promise<GlobalStatusEvent> {
		const payload = options ? { ...settings, ...options } : settings;
		return parseGlobalStatusEvent(await this.invoke('start', payload));
	}

	/** Pushes updated plugin settings to the running Go engine. */
	async updateSettings(settings: PluginSettings): Promise<GlobalStatusEvent> {
		return parseGlobalStatusEvent(await this.invoke('updateSettings', settings));
	}

	/** Forwards a newly acquired OAuth refresh token to Go for persistence and sync resume. */
	async setRefreshToken(token: string): Promise<GlobalStatusEvent> {
		const req: SetRefreshTokenRequest = { token };
		return parseGlobalStatusEvent(await this.invoke('setRefreshToken', req));
	}

	/** Clears local OAuth credentials in Go and enters `NeedsLogin`. */
	async logout(): Promise<GlobalStatusEvent> {
		return parseGlobalStatusEvent(await this.invoke('logout', {}));
	}

	/** Delivers an Obsidian Vault mutation event to Go's debouncer / dirtyLocal set. */
	async onVaultEvent(payload: VaultEventPayload): Promise<void> {
		await this.invoke('onVaultEvent', payload);
	}

	/** Flushes all dirty local edits / debounces and requests a coalesced Drive poll. */
	async triggerEventSync(req: TriggerEventSyncRequest): Promise<void> {
		await this.invoke('triggerEventSync', req);
	}

	/** Drains local edits and High-priority sync tasks, optionally polling Drive first. */
	async flushPending(req: FlushPendingRequest): Promise<FlushResult> {
		return parseFlushResult(await this.invoke('flushPending', req));
	}

	/** Fetches qualitative local and progressive Drive inventory for Initial Sync UI. */
	async getInitialSyncSummary(): Promise<InitialSyncSummary> {
		return parseInitialSyncSummary(await this.invoke('getInitialSyncSummary', {}));
	}

	/** Confirms the user's chosen initial sync policy and starts sync. */
	async confirmInitialSync(req: ConfirmInitialSyncRequest): Promise<GlobalStatusEvent> {
		return parseGlobalStatusEvent(await this.invoke('confirmInitialSync', req));
	}

	/** Resolves the >20-file unmatched deletion guard raised during initial sync. */
	async resolveInitialDeleteGuard(confirmDelete: boolean): Promise<GlobalStatusEvent> {
		const req: ResolveInitialDeleteGuardRequest = { confirmDelete };
		return parseGlobalStatusEvent(await this.invoke('resolveInitialDeleteGuard', req));
	}

	/** Pauses conflict resolution and persists pause state in IndexedDB. */
	async pause(): Promise<GlobalStatusEvent> {
		return parseGlobalStatusEvent(await this.invoke('pause', {}));
	}

	/** Resumes conflict resolution and wakes sync workers. */
	async resume(): Promise<GlobalStatusEvent> {
		return parseGlobalStatusEvent(await this.invoke('resume', {}));
	}

	/** Manually initiates a randomized Full Scan pass in the background. */
	async startFullScan(): Promise<void> {
		await this.invoke('startFullScan', {});
	}

	/** Fetches an O(1) telemetry snapshot for `SyncStatusView`. */
	async getStatusSnapshot(): Promise<SyncStatusSnapshot> {
		return parseSyncStatusSnapshot(await this.invoke('getStatusSnapshot', {}));
	}

	/** Hydrates buffered logs from Go filtered by optional minimum severity. */
	async getLogs(minSeverity?: string): Promise<LogEntry[]> {
		const req: GetLogsRequest = minSeverity === undefined ? {} : { minSeverity };
		return parseLogEntries(await this.invoke('getLogs', req));
	}

	/**
	 * Reports the files open in any text view and the active file (`''` if none).
	 */
	async setOpenPaths(paths: string[], active: string): Promise<void> {
		const req: SetOpenPathsRequest = { paths, active };
		await this.invoke('setOpenPaths', req);
	}

	/**
	 * Reports window visibility: while hidden the engine runs no timer polls or
	 * periodic scans; when `visible` is true, wakes expired dirtyLocal/retries
	 * and polls (plus local diff + gate close on `longAbsence`).
	 */
	async setVisible(visible: boolean, longAbsence?: boolean): Promise<void> {
		const req: SetVisibleRequest = longAbsence ? { visible, longAbsence } : { visible };
		await this.invoke('setVisible', req);
	}

	/**
	 * Reports whether the user is actively interacting with Obsidian (`false`
	 * after the idle timeout, `true` immediately on input).
	 */
	async setUserActive(active: boolean): Promise<void> {
		const req: SetUserActiveRequest = { active };
		await this.invoke('setUserActive', req);
	}

	/** Toggles live `logEntry` pushes while `LogView` is open or closed. */
	async setLogStream(enabled: boolean): Promise<void> {
		const req: SetLogStreamRequest = { enabled };
		await this.invoke('setLogStream', req);
	}

	/** Lists all pending manual conflicts for `ReconcileView`. */
	async listConflicts(): Promise<ConflictItem[]> {
		return parseConflictItems(await this.invoke('listConflicts', {}));
	}

	/** Loads local or Drive candidate content for non-modal conflict preview. */
	async getConflictContent(req: GetConflictContentRequest): Promise<GetConflictContentResult> {
		return parseGetConflictContentResult(await this.invoke('getConflictContent', req));
	}

	/** Resolves a version or missing conflict with the user's explicit choice. */
	async resolveVersionConflict(req: ResolveVersionConflictRequest): Promise<void> {
		await this.invoke('resolveVersionConflict', req);
	}

	/** Verifies conflict markers were removed and clears a `markers` conflict flag. */
	async clearMarkerConflict(path: string): Promise<void> {
		const req: PathRequest = { path };
		await this.invoke('clearMarkerConflict', req);
	}

	/** Clears all local Sync State DB records while retaining OAuth credentials. */
	async clearAllState(): Promise<GlobalStatusEvent> {
		return parseGlobalStatusEvent(await this.invoke('clearAllState', {}));
	}

	/** Shuts down the Go Wasm runtime and releases registered JS callbacks. */
	unload(): void {
		this.initGen++;
		const globals = wasmGlobals();
		globals.__vaultshare?.shutdown();
		delete globals.__vaultshareHost;
		this.readyPromise = null;
	}

	private async invoke(method: string, payload: unknown): Promise<unknown> {
		const api = await this.ensureInitialized();
		const rawJson = await api.invoke(method, JSON.stringify(payload));
		return JSON.parse(rawJson) as unknown;
	}

	private ensureInitialized(): Promise<WasmBridgeApi> {
		if (!this.readyPromise) {
			this.readyPromise = this.init().catch((err: unknown) => {
				this.readyPromise = null;
				throw err;
			});
		}
		return this.readyPromise;
	}

	private async init(): Promise<WasmBridgeApi> {
		const gen = ++this.initGen;
		const globals = wasmGlobals();
		const GoCtor = globals.Go;
		if (!GoCtor) {
			throw new Error('Go wasm_exec.js runtime is not loaded');
		}

		globals.__vaultshareHost = {
			app: this.app,
			obsidian,
			withOpenFileLock: async (path: string, fn: () => Promise<void>): Promise<void> => {
				await this.lockHandler(path, fn);
			},
			emitEvent: (kind: string, jsonPayload: string): void => {
				try {
					const parsed: unknown = JSON.parse(jsonPayload);
					if (kind === 'notice' && typeof parsed === 'object' && parsed !== null) {
						const msg = (parsed as { message?: unknown }).message;
						if (typeof msg === 'string') {
							new obsidian.Notice(msg, 0);
						}
						return;
					}
					if (kind === 'globalStatus') {
						this.events.trigger(kind, parseGlobalStatusEvent(parsed));
						return;
					}
					if (kind === 'logEntry') {
						this.events.trigger(kind, parseLogEntry(parsed));
						return;
					}
					this.events.trigger(kind, parsed);
				} catch (err: unknown) {
					console.error('VaultShare host emitEvent error:', err);
				}
			},
		};

		const go = new GoCtor();
		const wasmBinary = await inflateWasm(wasmGzipBytes);
		if (gen !== this.initGen) {
			delete globals.__vaultshareHost;
			throw new Error('GoWasmBridge unloaded during initialization');
		}
		const result = await WebAssembly.instantiate(
			wasmBinary,
			go.importObject,
		);
		if (gen !== this.initGen) {
			delete globals.__vaultshareHost;
			throw new Error('GoWasmBridge unloaded during initialization');
		}

		const onUnexpectedExit = (err?: unknown): void => {
			if (gen !== this.initGen) {
				return;
			}
			this.readyPromise = null;
			delete globals.__vaultshareHost;
			if (err !== undefined) {
				console.error('Go Wasm runtime exited with error:', err);
			} else {
				console.error('Go Wasm runtime exited unexpectedly.');
			}
			new obsidian.Notice(
				'VaultShare sync engine stopped unexpectedly. Reload the plugin to restart.',
				0,
			);
		};

		void go.run(result.instance).then(
			() => onUnexpectedExit(),
			(err: unknown) => onUnexpectedExit(err),
		);

		const api = await waitForBridge(INIT_TIMEOUT_MS);
		if (gen !== this.initGen) {
			api.shutdown();
			delete globals.__vaultshareHost;
			throw new Error('GoWasmBridge unloaded during initialization');
		}
		return api;
	}
}

async function waitForBridge(timeoutMs: number): Promise<WasmBridgeApi> {
	const deadline = Date.now() + timeoutMs;
	while (Date.now() < deadline) {
		const api = wasmGlobals().__vaultshare;
		if (api) {
			return api;
		}
		await new Promise<void>((resolve) => {
			window.setTimeout(resolve, POLL_INTERVAL_MS);
		});
	}
	throw new Error('Timed out waiting for Go Wasm bridge initialization');
}
