/**
 * Unit tests for `GoWasmBridge` lifecycle, single-flight initialization,
 * host event/lock routing, RPC marshaling, and teardown.
 *
 * @packageDocumentation
 */

import type { App } from 'obsidian';
import { afterEach, beforeEach, describe, expect, it, vi, type MockInstance } from 'vitest';
import { getRecordedNotices, resetRecordedNotices } from '../test-helpers';
import type { WasmBridgeApi, WasmWindowGlobals } from './types';

vi.mock('../../build/wasm_exec.js', () => ({}));

import { GoWasmBridge } from './bridge';

describe('GoWasmBridge', () => {
	let fakeWindow: Partial<WasmWindowGlobals> & { setTimeout: typeof setTimeout };
	let invokeMock: ReturnType<typeof vi.fn<(method: string, payloadJson: string) => Promise<string>>>;
	let shutdownMock: ReturnType<typeof vi.fn<() => void>>;
	let resolveRun!: () => void;
	let rejectRun!: (err: unknown) => void;
	let instantiateSpy: MockInstance<typeof WebAssembly.instantiate>;

	function makeGoClass(): WasmWindowGlobals['Go'] {
		return class {
			importObject: WebAssembly.Imports = {};
			run(): Promise<void> {
				const exitPromise = new Promise<void>((resolve, reject) => {
					resolveRun = resolve;
					rejectRun = reject;
				});
				fakeWindow.__vaultshare = {
					invoke: invokeMock,
					shutdown: () => {
						shutdownMock();
						resolveRun();
					},
				} satisfies WasmBridgeApi;
				return exitPromise;
			}
		};
	}

	beforeEach(() => {
		resetRecordedNotices();
		invokeMock = vi.fn<(method: string, payloadJson: string) => Promise<string>>();
		shutdownMock = vi.fn<() => void>();

		fakeWindow = {
			setTimeout,
			Go: makeGoClass(),
		};
		vi.stubGlobal('window', fakeWindow);
		instantiateSpy = vi.spyOn(WebAssembly, 'instantiate').mockImplementation(
			() =>
				Promise.resolve({
					instance: {},
					module: {},
				}) as unknown as Promise<WebAssembly.Instance>,
		);
	});

	afterEach(() => {
		vi.restoreAllMocks();
		vi.unstubAllGlobals();
	});

	it('initializes lazily once across concurrent RPCs and marshals payloads', async () => {
		const statusPayload = {
			paused: false,
			needsLogin: false,
			awaitingInitialSync: false,
			conflictsTotal: 0,
			pendingWork: 1,
			catchingUp: false,
		};
		invokeMock.mockResolvedValue(JSON.stringify(statusPayload));

		const bridge = new GoWasmBridge({} as App);
		expect(instantiateSpy).not.toHaveBeenCalled();

		const [r1, r2] = await Promise.all([bridge.pause(), bridge.resume()]);
		expect(r1).toEqual(statusPayload);
		expect(r2).toEqual(statusPayload);
		expect(instantiateSpy).toHaveBeenCalledTimes(1);
		expect(invokeMock).toHaveBeenCalledWith('pause', '{}');
		expect(invokeMock).toHaveBeenCalledWith('resume', '{}');
	});

	it('resets readyPromise when initialization fails so a later call can retry', async () => {
		delete fakeWindow.Go;
		const bridge = new GoWasmBridge({} as App);
		await expect(bridge.pause()).rejects.toThrow(/Go wasm_exec\.js runtime is not loaded/);

		// Restore Go runtime and verify retry succeeds.
		fakeWindow.Go = makeGoClass();
		const statusPayload = {
			paused: true,
			needsLogin: false,
			awaitingInitialSync: false,
			conflictsTotal: 0,
			pendingWork: 0,
			catchingUp: false,
		};
		invokeMock.mockResolvedValue(JSON.stringify(statusPayload));
		expect(await bridge.pause()).toEqual(statusPayload);
	});

	it('routes __vaultshareHost emitEvent and withOpenFileLock and cleans up on unload', async () => {
		invokeMock.mockResolvedValue(JSON.stringify({ drained: true, driveCheck: 'done' }));
		const lockOrder: string[] = [];
		const bridge = new GoWasmBridge({} as App, async (path, fn) => {
			lockOrder.push(`lock:${path}`);
			await fn();
			lockOrder.push(`unlock:${path}`);
		});

		const statuses: unknown[] = [];
		const logs: unknown[] = [];
		const custom: unknown[] = [];
		const ref = bridge.on('globalStatus', (ev) => statuses.push(ev));
		bridge.on('logEntry', (entry) => logs.push(entry));
		bridge.on('customEvent', (payload) => custom.push(payload));

		await bridge.flushPending({ poll: false });
		const host = fakeWindow.__vaultshareHost;
		expect(host).toBeDefined();

		await host?.withOpenFileLock('a.md', () => {
			lockOrder.push('body');
			return Promise.resolve();
		});
		expect(lockOrder).toEqual(['lock:a.md', 'body', 'unlock:a.md']);

		host?.emitEvent('notice', JSON.stringify({ message: 'Sync paused' }));
		expect(getRecordedNotices()).toEqual([{ message: 'Sync paused', duration: 0 }]);

		const ev = {
			paused: false,
			needsLogin: false,
			awaitingInitialSync: false,
			conflictsTotal: 2,
			pendingWork: 0,
			catchingUp: false,
		};
		host?.emitEvent('globalStatus', JSON.stringify(ev));
		expect(statuses).toEqual([ev]);

		const log = { timestampMs: 100, severity: 'INFO', message: 'Synced' };
		host?.emitEvent('logEntry', JSON.stringify(log));
		expect(logs).toEqual([log]);

		host?.emitEvent('customEvent', JSON.stringify({ ok: true }));
		expect(custom).toEqual([{ ok: true }]);

		bridge.offref(ref);
		host?.emitEvent('globalStatus', JSON.stringify(ev));
		expect(statuses).toHaveLength(1);

		bridge.unload();
		expect(shutdownMock).toHaveBeenCalledTimes(1);
		expect(fakeWindow.__vaultshareHost).toBeUndefined();
	});

	it('marshals triggerEventSync, initial sync RPCs, and setVisible(visible, longAbsence)', async () => {
		invokeMock.mockResolvedValue(JSON.stringify({}));
		const bridge = new GoWasmBridge({} as App);

		await bridge.triggerEventSync({ reason: 'open', path: 'Notes/a.md' });
		await bridge.setVisible(true);
		await bridge.setVisible(true, true);
		await bridge.setUserActive(true);
		await bridge.setUserActive(false);

		expect(invokeMock).toHaveBeenCalledWith(
			'triggerEventSync',
			JSON.stringify({ reason: 'open', path: 'Notes/a.md' }),
		);
		expect(invokeMock).toHaveBeenCalledWith('setVisible', JSON.stringify({ visible: true }));
		expect(invokeMock).toHaveBeenCalledWith('setVisible', JSON.stringify({ visible: true, longAbsence: true }));
		expect(invokeMock).toHaveBeenCalledWith('setUserActive', JSON.stringify({ active: true }));
		expect(invokeMock).toHaveBeenCalledWith('setUserActive', JSON.stringify({ active: false }));

		invokeMock.mockResolvedValueOnce(
			JSON.stringify({ localStatus: 'populated', driveStatus: 'scanning' }),
		);
		expect(await bridge.getInitialSyncSummary()).toEqual({
			localStatus: 'populated',
			driveStatus: 'scanning',
		});

		const doneStatus = {
			paused: false,
			needsLogin: false,
			awaitingInitialSync: false,
			conflictsTotal: 0,
			pendingWork: 0,
			catchingUp: false,
		};
		invokeMock.mockResolvedValueOnce(JSON.stringify(doneStatus));
		expect(await bridge.confirmInitialSync({ policy: 'merge', deleteUnmatched: false })).toEqual(doneStatus);
		expect(invokeMock).toHaveBeenCalledWith(
			'confirmInitialSync',
			JSON.stringify({ policy: 'merge', deleteUnmatched: false }),
		);

		invokeMock.mockResolvedValueOnce(JSON.stringify(doneStatus));
		expect(await bridge.resolveInitialDeleteGuard(true)).toEqual(doneStatus);
		expect(invokeMock).toHaveBeenCalledWith(
			'resolveInitialDeleteGuard',
			JSON.stringify({ confirmDelete: true }),
		);
	});

	it('catches listener, parser, and Notice throws in emitEvent without escaping to Go', async () => {
		invokeMock.mockResolvedValue(JSON.stringify({}));
		const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
		const bridge = new GoWasmBridge({} as App);
		bridge.on('globalStatus', () => {
			throw new Error('listener boom');
		});

		await bridge.setVisible(true);
		const ev = {
			paused: false,
			needsLogin: false,
			awaitingInitialSync: false,
			conflictsTotal: 0,
			pendingWork: 0,
			catchingUp: false,
		};
		expect(() => fakeWindow.__vaultshareHost?.emitEvent('globalStatus', JSON.stringify(ev))).not.toThrow();
		expect(() => fakeWindow.__vaultshareHost?.emitEvent('globalStatus', '{bad json')).not.toThrow();
		expect(() => fakeWindow.__vaultshareHost?.emitEvent('globalStatus', JSON.stringify({}))).not.toThrow();
		expect(errSpy).toHaveBeenCalledTimes(2);
	});

	it('aborts in-flight init when unload() is called during instantiate', async () => {
		let releaseInstantiate!: (val: WebAssembly.Instance) => void;
		let markEntered!: () => void;
		const instantiateEntered = new Promise<void>((resolve) => {
			markEntered = resolve;
		});
		instantiateSpy.mockImplementation(
			() =>
				new Promise<WebAssembly.Instance>((resolve) => {
					releaseInstantiate = resolve;
					markEntered();
				}),
		);

		const bridge = new GoWasmBridge({} as App);
		const startPromise = bridge.pause();
		await instantiateEntered;
		bridge.unload();
		expect(fakeWindow.__vaultshareHost).toBeUndefined();

		releaseInstantiate({ module: {}, instance: {} } as unknown as WebAssembly.Instance);
		await expect(startPromise).rejects.toThrow(/unloaded during initialization/);
		expect(fakeWindow.__vaultshareHost).toBeUndefined();
	});

	it('resets readyPromise and notifies when go.run() exits unexpectedly, allowing re-init', async () => {
		const statusPayload = {
			paused: false,
			needsLogin: false,
			awaitingInitialSync: false,
			conflictsTotal: 0,
			pendingWork: 0,
			catchingUp: false,
		};
		invokeMock.mockResolvedValue(JSON.stringify(statusPayload));
		const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {});

		const bridge = new GoWasmBridge({} as App);
		await bridge.pause();
		expect(instantiateSpy).toHaveBeenCalledTimes(1);

		rejectRun(new Error('wasm crashed'));
		await Promise.resolve();
		await Promise.resolve();

		expect(errSpy).toHaveBeenCalled();
		expect(getRecordedNotices()).toEqual([
			{
				message: 'VaultShare sync engine stopped unexpectedly. Reload the plugin to restart.',
				duration: 0,
			},
		]);
		expect(fakeWindow.__vaultshareHost).toBeUndefined();

		// Calling an RPC again re-initializes cleanly.
		await bridge.pause();
		expect(instantiateSpy).toHaveBeenCalledTimes(2);
	});

	it('fails with a clear error when DecompressionStream is unavailable', async () => {
		vi.stubGlobal('DecompressionStream', undefined);
		const bridge = new GoWasmBridge({} as App);
		await expect(bridge.pause()).rejects.toThrow(/DecompressionStream API is unavailable/);
		expect(instantiateSpy).not.toHaveBeenCalled();
	});
});
