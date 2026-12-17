/**
 * Unit tests for `GoWasmBridge` lifecycle, single-flight initialization,
 * host event/lock routing, RPC marshaling, and teardown.
 *
 * @packageDocumentation
 */

import type { App } from 'obsidian';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { getRecordedNotices, resetRecordedNotices } from '../test-helpers';
import type { WasmBridgeApi, WasmWindowGlobals } from './types';

vi.mock('../../build/wasm_exec.js', () => ({}));
vi.mock('../../build/plugin.wasm', () => ({ default: new Uint8Array([0, 97, 115, 109]) }));

import { GoWasmBridge } from './bridge';

describe('GoWasmBridge', () => {
	let fakeWindow: Partial<WasmWindowGlobals> & { setTimeout: typeof setTimeout };
	let invokeMock: ReturnType<typeof vi.fn<(method: string, payloadJson: string) => Promise<string>>>;
	let shutdownMock: ReturnType<typeof vi.fn<() => void>>;
	let instantiateSpy: ReturnType<typeof vi.spyOn>;

	beforeEach(() => {
		resetRecordedNotices();
		invokeMock = vi.fn<(method: string, payloadJson: string) => Promise<string>>();
		shutdownMock = vi.fn<() => void>();

		fakeWindow = {
			setTimeout,
			Go: class {
				importObject: WebAssembly.Imports = {};
				run(): Promise<void> {
					fakeWindow.__vaultshare = {
						invoke: invokeMock,
						shutdown: shutdownMock,
					} satisfies WasmBridgeApi;
					return Promise.resolve();
				}
			},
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
		fakeWindow.Go = class {
			importObject: WebAssembly.Imports = {};
			run(): Promise<void> {
				fakeWindow.__vaultshare = { invoke: invokeMock, shutdown: shutdownMock };
				return Promise.resolve();
			}
		};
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

		expect(invokeMock).toHaveBeenCalledWith(
			'triggerEventSync',
			JSON.stringify({ reason: 'open', path: 'Notes/a.md' }),
		);
		expect(invokeMock).toHaveBeenCalledWith('setVisible', JSON.stringify({ visible: true }));
		expect(invokeMock).toHaveBeenCalledWith('setVisible', JSON.stringify({ visible: true, longAbsence: true }));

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
});
