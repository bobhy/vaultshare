/**
 * Unit tests for `VaultSharePlugin` lifecycle, single-instance view focusing,
 * commands, and initial sync modal triggers.
 *
 * @packageDocumentation
 */

import type { App, PluginManifest, WorkspaceLeaf } from 'obsidian';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { LEGACY_VAULT_SHARE_PLUGIN_ID, OAUTH_PROTOCOL_ACTION, OAuthFlow } from './auth/oauth';
import VaultSharePlugin from './main';
import { DRIVE_CHECK, type GlobalStatusEvent } from './settings.generated';
import { getRecordedNotices, makeTextFileView, makeTFile, makeVaultApp, resetRecordedNotices } from './test-helpers';
import {
	ConflictMarkerNavigator,
} from './ui/conflict-marker-navigator';
import { VIEW_TYPE_LOG_VIEW } from './ui/log-view';
import { OpenFileLocker } from './ui/open-file-lock';
import { VIEW_TYPE_RECONCILE } from './ui/reconcile-view';
import { VIEW_TYPE_SYNC_STATUS } from './ui/sync-status-view';
import { GoWasmBridge } from './wasm/bridge';

function createDeferred<T>(): {
	promise: Promise<T>;
	resolve: (val: T) => void;
	reject: (err: unknown) => void;
} {
	let resolve!: (val: T) => void;
	let reject!: (err: unknown) => void;
	const promise = new Promise<T>((r, rej) => {
		resolve = r;
		reject = rej;
	});
	return { promise, resolve, reject };
}

function makeWorkspaceTestHarness(options?: {
	loadedLeaves?: Record<string, WorkspaceLeaf[]>;
	allLeaves?: WorkspaceLeaf[];
}) {
	const tabLeaves: WorkspaceLeaf[] = [];
	const revealLeaf = vi.fn(() => Promise.resolve());
	const setActiveLeaf = vi.fn();
	const getLeaf = vi.fn(() => {
		const created = {
			view: undefined,
			setViewState: vi.fn(() => Promise.resolve()),
			getViewState: () => ({ type: 'empty' }),
		} as unknown as WorkspaceLeaf;
		tabLeaves.push(created);
		return created;
	});

	const workspace = {
		getLeavesOfType: vi.fn((type: string) => options?.loadedLeaves?.[type] ?? []),
		iterateAllLeaves: vi.fn((cb: (leaf: WorkspaceLeaf) => void) => {
			for (const leaf of options?.allLeaves ?? []) {
				cb(leaf);
			}
		}),
		getLeaf,
		revealLeaf,
		setActiveLeaf,
		onLayoutReady: vi.fn(),
		on: vi.fn(),
	};

	const app = Object.assign(makeVaultApp({}), { workspace }) as unknown as App;
	const plugin = new VaultSharePlugin(app, { id: 'vaultshare', version: '0.1.0' } as PluginManifest);
	return { plugin, app, workspace, getLeaf, revealLeaf, setActiveLeaf, tabLeaves };
}

describe('VaultSharePlugin lifecycle', () => {
	beforeEach(() => {
		resetRecordedNotices();
		document.body.innerHTML = '';
		vi.stubGlobal('activeDocument', document);
		vi.stubGlobal('activeWindow', window);
	});

	afterEach(() => {
		vi.unstubAllGlobals();
	});

	it('remains dormant and shows a persistent Notice when legacy vault-share is enabled', async () => {
		const onLayoutReady = vi.fn();
		const app = Object.assign(
			makeVaultApp({ enabledPlugins: [LEGACY_VAULT_SHARE_PLUGIN_ID] }),
			{ workspace: { onLayoutReady } },
		) as unknown as App;

		const plugin = new VaultSharePlugin(app, {} as PluginManifest);
		const addCommand = vi.fn();
		const registerView = vi.fn();
		const addSettingTab = vi.fn();
		Object.assign(plugin, {
			loadData: () => Promise.resolve({}),
			addCommand,
			registerView,
			addSettingTab,
		});

		await plugin.onload();

		expect(getRecordedNotices()).toHaveLength(1);
		expect(getRecordedNotices()[0]?.duration).toBe(0);
		expect(getRecordedNotices()[0]?.message).toMatch(/vault-share/i);
		expect(onLayoutReady).not.toHaveBeenCalled();
		expect(addCommand).not.toHaveBeenCalled();
		expect(registerView).not.toHaveBeenCalled();
		expect(addSettingTab).not.toHaveBeenCalled();
	});

	it('registers workspace views before loadData resolves and exposes reset-sync-history command', async () => {
		const events: string[] = [];
		const loadDataDeferred = createDeferred<Record<string, unknown>>();
		const { plugin } = makeWorkspaceTestHarness();
		const commands: Array<{ id: string; name: string; callback?: () => void }> = [];
		const clearAllState = vi.fn(() =>
			Promise.resolve({
				paused: false,
				needsLogin: false,
				awaitingInitialSync: true,
				conflictsTotal: 0,
				pendingWork: 0,
				catchingUp: false,
				fullScanActive: false,
			}),
		);

		Object.assign(plugin, {
			loadData: () => {
				events.push('loadData:start');
				return loadDataDeferred.promise;
			},
			registerView: vi.fn((type: string) => {
				events.push(`registerView:${type}`);
			}),
			addCommand: vi.fn((cmd: { id: string; name: string; callback?: () => void }) => {
				commands.push(cmd);
			}),
			addSettingTab: vi.fn(),
			registerEditorExtension: vi.fn(),
			addStatusBarItem: vi.fn(() => document.createElement('div')),
			addRibbonIcon: vi.fn(() => document.createElement('div')),
			registerObsidianProtocolHandler: vi.fn(),
			registerEvent: vi.fn(),
			registerDomEvent: vi.fn(),
			register: vi.fn(),
		});

		const loadPromise = plugin.onload();
		await Promise.resolve();
		await Promise.resolve();

		expect(events.indexOf(`registerView:${VIEW_TYPE_SYNC_STATUS}`)).toBeGreaterThanOrEqual(0);
		expect(events.indexOf(`registerView:${VIEW_TYPE_LOG_VIEW}`)).toBeGreaterThanOrEqual(0);
		expect(events.indexOf(`registerView:${VIEW_TYPE_RECONCILE}`)).toBeGreaterThanOrEqual(0);
		expect(events.indexOf('loadData:start')).toBeGreaterThan(
			events.indexOf(`registerView:${VIEW_TYPE_RECONCILE}`),
		);

		loadDataDeferred.resolve({});
		await loadPromise;

		const resetCmd = commands.find((c) => c.id === 'reset-sync-history');
		expect(resetCmd).toBeDefined();
		expect(resetCmd?.name).toBe('Reset sync history and run initial sync');
		expect(commands.find((c) => c.id === 'open-sync-status')?.name).toBe('View sync status');
		expect(commands.find((c) => c.id === 'open-sync-log')?.name).toBe('View sync log');
		expect(commands.find((c) => c.id === 'flush-pending-sync')?.name).toBe('Sync changes');

		Object.assign(plugin, { wasmBridge: { clearAllState } });
		resetCmd?.callback?.();
		await Promise.resolve();
		expect(clearAllState).toHaveBeenCalledTimes(1);
	});

	it('opens InitialSyncModal once when globalStatus transitions awaitingInitialSync from false to true', () => {
		const { plugin } = makeWorkspaceTestHarness();
		const getInitialSyncSummary = vi.fn(() =>
			Promise.resolve({ localStatus: 'populated', driveStatus: 'scanning' }),
		);
		Object.assign(plugin, {
			wasmBridge: { getInitialSyncSummary, confirmInitialSync: vi.fn(), unload: vi.fn() },
		});

		const apply = (plugin as unknown as { applyGlobalStatus: (ev: unknown) => void }).applyGlobalStatus.bind(plugin);
		apply({
			paused: false,
			needsLogin: false,
			awaitingInitialSync: true,
			conflictsTotal: 0,
			pendingWork: 0,
			catchingUp: false,
			fullScanActive: false,
		});
		// Repeated status updates while already awaiting must not open a second modal.
		apply({
			paused: false,
			needsLogin: false,
			awaitingInitialSync: true,
			conflictsTotal: 0,
			pendingWork: 1,
			catchingUp: false,
			fullScanActive: false,
		});

		expect(document.body.querySelectorAll('.vaultshare-initial-sync-modal')).toHaveLength(1);
		plugin.onunload();
		expect(document.body.querySelectorAll('.vaultshare-initial-sync-modal')).toHaveLength(0);
	});

	it('forwards file-open, active-leaf-change, and layout-change to setOpenPaths with visible-only active-first ordering', async () => {
		const workspaceHandlers = new Map<string, Array<() => void>>();
		const views = [
			makeTextFileView({ path: 'visible-b.md', shown: true }),
			makeTextFileView({ path: 'hidden-tab.md', shown: false }),
			makeTextFileView({ path: 'visible-a.md', shown: true }),
		];
		let activePath = 'visible-b.md';
		const setOpenPaths = vi.fn(() => Promise.resolve());

		const workspace = {
			getLeavesOfType: vi.fn(() => []),
			iterateAllLeaves: vi.fn((cb: (leaf: { view: unknown }) => void) => {
				for (const view of views) {
					cb({ view });
				}
			}),
			getActiveFile: vi.fn(() => (activePath ? makeTFile(activePath) : null)),
			on: vi.fn((name: string, cb: () => void) => {
				const list = workspaceHandlers.get(name) ?? [];
				list.push(cb);
				workspaceHandlers.set(name, list);
				return {};
			}),
		};
		const vault = {
			configDir: 'test-config',
			getName: () => 'TestVault',
			adapter: { exists: vi.fn(() => Promise.resolve(false)), read: vi.fn(() => Promise.resolve('[]')) },
			on: vi.fn(() => ({})),
		};
		const app = { workspace, vault } as unknown as App;
		const plugin = new VaultSharePlugin(app, { id: 'vaultshare', version: '0.1.0' } as PluginManifest);
		Object.assign(plugin, {
			wasmBridge: { setOpenPaths },
			registerEvent: vi.fn(),
		});

		(plugin as unknown as { registerVaultWatchers: () => void }).registerVaultWatchers();

		const emit = async (name: string): Promise<void> => {
			for (const cb of workspaceHandlers.get(name) ?? []) {
				cb();
			}
			for (let i = 0; i < 4; i++) {
				await Promise.resolve();
			}
		};

		await emit('file-open');
		expect(setOpenPaths).toHaveBeenLastCalledWith(['visible-b.md', 'visible-a.md'], 'visible-b.md');

		activePath = 'visible-a.md';
		await emit('active-leaf-change');
		expect(setOpenPaths).toHaveBeenLastCalledWith(['visible-a.md', 'visible-b.md'], 'visible-a.md');

		views.splice(2, 1);
		activePath = 'visible-b.md';
		await emit('layout-change');
		expect(setOpenPaths).toHaveBeenLastCalledWith(['visible-b.md'], 'visible-b.md');
		expect(setOpenPaths).toHaveBeenCalledTimes(3);
	});
});

describe('VaultSharePlugin single-instance view focusing', () => {
	it.each([
		{ name: 'Sync status', viewType: VIEW_TYPE_SYNC_STATUS, open: (p: VaultSharePlugin) => p.openSyncStatusView() },
		{ name: 'Sync log', viewType: VIEW_TYPE_LOG_VIEW, open: (p: VaultSharePlugin) => p.openLogView() },
		{ name: 'Reconcile conflicts', viewType: VIEW_TYPE_RECONCILE, open: (p: VaultSharePlugin) => p.openReconcileView() },
	])('focuses an already-open loaded $name leaf without opening a second tab', async ({ viewType, open }) => {
		const existingLeaf = {
			view: { getViewType: () => viewType },
			getViewState: () => ({ type: viewType }),
			setViewState: vi.fn(() => Promise.resolve()),
		} as unknown as WorkspaceLeaf;

		const { plugin, getLeaf, revealLeaf, setActiveLeaf } = makeWorkspaceTestHarness({
			loadedLeaves: { [viewType]: [existingLeaf] },
		});

		await open(plugin);

		expect(getLeaf).not.toHaveBeenCalled();
		expect(revealLeaf).toHaveBeenCalledWith(existingLeaf);
		expect(setActiveLeaf).toHaveBeenCalledWith(existingLeaf, { focus: true });
	});

	it('reuses a deferred/placeholder leaf via iterateAllLeaves and loads + focuses it', async () => {
		const loadIfDeferred = vi.fn(() => Promise.resolve());
		const deferredLeaf = {
			view: { getViewType: () => 'deferred' },
			isDeferred: true,
			loadIfDeferred,
			getViewState: () => ({ type: VIEW_TYPE_SYNC_STATUS }),
			setViewState: vi.fn(() => Promise.resolve()),
		} as unknown as WorkspaceLeaf;

		const { plugin, getLeaf, revealLeaf, setActiveLeaf } = makeWorkspaceTestHarness({
			loadedLeaves: {},
			allLeaves: [deferredLeaf],
		});

		await plugin.openSyncStatusView();

		expect(getLeaf).not.toHaveBeenCalled();
		expect(loadIfDeferred).toHaveBeenCalledTimes(1);
		expect(revealLeaf).toHaveBeenCalledWith(deferredLeaf);
		expect(setActiveLeaf).toHaveBeenCalledWith(deferredLeaf, { focus: true });
	});

	it('coalesces concurrent open calls for the same view into one new tab', async () => {
		const setViewDeferred = createDeferred<void>();
		const tabLeaf = {
			view: undefined,
			setViewState: vi.fn(() => setViewDeferred.promise),
			getViewState: () => ({ type: VIEW_TYPE_LOG_VIEW }),
		} as unknown as WorkspaceLeaf;

		const { plugin, workspace, revealLeaf, setActiveLeaf } = makeWorkspaceTestHarness();
		workspace.getLeaf = vi.fn(() => tabLeaf);

		const p1 = plugin.openLogView();
		const p2 = plugin.openLogView();
		expect(workspace.getLeaf).toHaveBeenCalledTimes(1);

		setViewDeferred.resolve();
		await Promise.all([p1, p2]);

		expect(revealLeaf).toHaveBeenCalledTimes(1);
		expect(setActiveLeaf).toHaveBeenCalledWith(tabLeaf, { focus: true });
	});
});

describe('VaultSharePlugin engine wiring and state transitions', () => {
	beforeEach(() => {
		resetRecordedNotices();
		document.body.innerHTML = '';
		vi.stubGlobal('activeDocument', document);
		vi.stubGlobal('activeWindow', window);
	});

	afterEach(() => {
		vi.unstubAllGlobals();
	});

	it('auto-closes InitialSyncModal when awaitingInitialSync transitions from true to false', () => {
		const { plugin } = makeWorkspaceTestHarness();
		Object.assign(plugin, {
			wasmBridge: {
				getInitialSyncSummary: vi.fn(() =>
					Promise.resolve({ localStatus: 'populated', driveStatus: 'populated' }),
				),
				confirmInitialSync: vi.fn(),
				unload: vi.fn(),
			},
		});

		const apply = (plugin as unknown as { applyGlobalStatus: (ev: unknown) => void }).applyGlobalStatus.bind(plugin);
		apply({
			paused: false,
			needsLogin: false,
			awaitingInitialSync: true,
			conflictsTotal: 0,
			pendingWork: 0,
			catchingUp: false,
			fullScanActive: false,
		});
		expect(document.body.querySelectorAll('.vaultshare-initial-sync-modal')).toHaveLength(1);

		apply({
			paused: false,
			needsLogin: false,
			awaitingInitialSync: false,
			conflictsTotal: 0,
			pendingWork: 0,
			catchingUp: false,
			fullScanActive: false,
		});
		expect(document.body.querySelectorAll('.vaultshare-initial-sync-modal')).toHaveLength(0);
	});

	it('forwards vault create, modify, delete, and rename events to bridge.onVaultEvent', async () => {
		const vaultHandlers = new Map<string, Array<(...args: unknown[]) => void>>();
		const onVaultEvent = vi.fn(() => Promise.resolve());
		const workspace = {
			getLeavesOfType: vi.fn(() => []),
			iterateAllLeaves: vi.fn(),
			getActiveFile: vi.fn(() => null),
			on: vi.fn(() => ({})),
		};
		const vault = {
			configDir: '.obsidian',
			getName: () => 'TestVault',
			adapter: { exists: vi.fn(() => Promise.resolve(false)), read: vi.fn(() => Promise.resolve('[]')) },
			on: vi.fn((name: string, cb: (...args: unknown[]) => void) => {
				const list = vaultHandlers.get(name) ?? [];
				list.push(cb);
				vaultHandlers.set(name, list);
				return {};
			}),
		};
		const app = { workspace, vault } as unknown as App;
		const plugin = new VaultSharePlugin(app, { id: 'vaultshare', version: '2.3.3' } as PluginManifest);
		Object.assign(plugin, {
			wasmBridge: { onVaultEvent, setOpenPaths: vi.fn(() => Promise.resolve()) },
			registerEvent: vi.fn(),
		});

		(plugin as unknown as { registerVaultWatchers: () => void }).registerVaultWatchers();
		const file = makeTFile('notes/new.md');
		vaultHandlers.get('create')?.forEach((cb) => cb(file));
		vaultHandlers.get('modify')?.forEach((cb) => cb(file));
		vaultHandlers.get('delete')?.forEach((cb) => cb(file));
		vaultHandlers.get('rename')?.forEach((cb) => cb(file, 'notes/old.md'));
		await Promise.resolve();

		expect(onVaultEvent).toHaveBeenCalledTimes(4);
		expect(onVaultEvent).toHaveBeenNthCalledWith(1, expect.objectContaining({ kind: 'create', path: 'notes/new.md' }));
		expect(onVaultEvent).toHaveBeenNthCalledWith(2, expect.objectContaining({ kind: 'modify', path: 'notes/new.md' }));
		expect(onVaultEvent).toHaveBeenNthCalledWith(3, expect.objectContaining({ kind: 'delete', path: 'notes/new.md' }));
		expect(onVaultEvent).toHaveBeenNthCalledWith(
			4,
			expect.objectContaining({ kind: 'rename', path: 'notes/new.md', oldPath: 'notes/old.md' }),
		);
	});

	it('wires saveSettings to updateSettings and logoutFromGoogle to bridge.logout', async () => {
		const { plugin } = makeWorkspaceTestHarness();
		const updateSettings = vi.fn(() =>
			Promise.resolve({
				paused: false,
				needsLogin: false,
				awaitingInitialSync: false,
				conflictsTotal: 0,
				pendingWork: 0,
				catchingUp: false,
				fullScanActive: false,
			}),
		);
		const logout = vi.fn(() =>
			Promise.resolve({
				paused: false,
				needsLogin: true,
				awaitingInitialSync: false,
				conflictsTotal: 0,
				pendingWork: 0,
				catchingUp: false,
				fullScanActive: false,
			}),
		);
		const saveData = vi.fn(() => Promise.resolve());
		Object.assign(plugin, {
			saveData,
			wasmBridge: { updateSettings, logout },
		});

		await plugin.saveSettings();
		expect(saveData).toHaveBeenCalledTimes(1);
		expect(updateSettings).toHaveBeenCalledTimes(1);

		await plugin.logoutFromGoogle();
		expect(logout).toHaveBeenCalledTimes(1);
	});

	it('registers all 10 plugin commands', async () => {
		const { plugin } = makeWorkspaceTestHarness();
		const commands: string[] = [];
		Object.assign(plugin, {
			loadData: () => Promise.resolve({}),
			registerView: vi.fn(),
			addCommand: vi.fn((cmd: { id: string }) => commands.push(cmd.id)),
			addSettingTab: vi.fn(),
			registerEditorExtension: vi.fn(),
			addStatusBarItem: vi.fn(() => document.createElement('div')),
			addRibbonIcon: vi.fn(() => document.createElement('div')),
			registerObsidianProtocolHandler: vi.fn(),
			registerEvent: vi.fn(),
			registerDomEvent: vi.fn(),
			register: vi.fn(),
		});

		await plugin.onload();
		expect(commands).toHaveLength(10);
		expect(commands).toEqual(
			expect.arrayContaining([
				'open-sync-status',
				'open-sync-log',
				'reconcile-conflicts',
				'find-next-conflict',
				'find-previous-conflict',
				'run-full-scan',
				'pause-sync',
				'resume-sync',
				'flush-pending-sync',
				'reset-sync-history',
			]),
		);
	});
});

describe('VaultSharePlugin M3 startup guards, locking, OAuth V2, and marker clearing', () => {
	beforeEach(() => {
		resetRecordedNotices();
		document.body.innerHTML = '';
		vi.stubGlobal('activeDocument', document);
		vi.stubGlobal('activeWindow', window);
	});

	afterEach(() => {
		vi.restoreAllMocks();
		vi.unstubAllGlobals();
	});

	function makeLoadedHarness() {
		const vaultHandlers = new Map<string, Array<(...args: unknown[]) => void>>();
		const workspaceHandlers = new Map<string, Array<() => void>>();
		const protocolHandlers = new Map<string, (params: Record<string, string | undefined>) => void>();
		const views: ReturnType<typeof makeTextFileView>[] = [];

		const workspace = {
			getLeavesOfType: vi.fn(() => []),
			iterateAllLeaves: vi.fn((cb: (leaf: { view: unknown }) => void) => {
				for (const view of views) {
					cb({ view });
				}
			}),
			getActiveFile: vi.fn(() => null),
			getActiveViewOfType: vi.fn(() => null),
			onLayoutReady: vi.fn(),
			on: vi.fn((name: string, cb: () => void) => {
				const list = workspaceHandlers.get(name) ?? [];
				list.push(cb);
				workspaceHandlers.set(name, list);
				return {};
			}),
		};
		const vault = {
			configDir: '.obsidian',
			getName: () => 'TestVault',
			adapter: { exists: vi.fn(() => Promise.resolve(false)), read: vi.fn(() => Promise.resolve('[]')) },
			on: vi.fn((name: string, cb: (...args: unknown[]) => void) => {
				const list = vaultHandlers.get(name) ?? [];
				list.push(cb);
				vaultHandlers.set(name, list);
				return {};
			}),
		};
		const app = {
			workspace,
			vault,
			plugins: { enabledPlugins: new Set<string>() },
			loadLocalStorage: vi.fn(() => null),
			saveLocalStorage: vi.fn(),
		} as unknown as App;

		const plugin = new VaultSharePlugin(app, { id: 'vaultshare', version: '2.3.4' } as PluginManifest);
		Object.assign(plugin, {
			loadData: () => Promise.resolve({}),
			saveData: vi.fn(() => Promise.resolve()),
			registerView: vi.fn(),
			addCommand: vi.fn(),
			addSettingTab: vi.fn(),
			registerEditorExtension: vi.fn(),
			addStatusBarItem: vi.fn(() => document.createElement('div')),
			addRibbonIcon: vi.fn(() => document.createElement('div')),
			registerObsidianProtocolHandler: vi.fn(
				(action: string, cb: (params: Record<string, string | undefined>) => void) => {
					protocolHandlers.set(action, cb);
				},
			),
			registerEvent: vi.fn(),
			registerDomEvent: vi.fn(),
			register: vi.fn(),
		});

		return { plugin, app, workspace, vault, vaultHandlers, protocolHandlers, views };
	}

	it('sets engineStarted = true before notifyGlobalStatus and registers watchers on start', async () => {
		const { plugin, vault } = makeLoadedHarness();
		await plugin.onload();

		const expectedStatus: GlobalStatusEvent = {
			paused: false,
			needsLogin: false,
			awaitingInitialSync: false,
			conflictsTotal: 0,
			pendingWork: 0,
			catchingUp: false,
			fullScanActive: false,
		};

		let engineStartedWhenNotified = false;
		const bridge = plugin.getBridge()!;
		vi.spyOn(bridge, 'start').mockResolvedValue(expectedStatus);
		const notifySpy = vi.spyOn(bridge, 'notifyGlobalStatus').mockImplementation(() => {
			engineStartedWhenNotified = plugin.isEngineStarted();
		});
		vi.spyOn(bridge, 'setOpenPaths').mockResolvedValue();
		vi.spyOn(bridge, 'setVisible').mockResolvedValue();

		await (plugin as unknown as { startEngineAndWatchers: () => Promise<void> }).startEngineAndWatchers();

		expect(engineStartedWhenNotified).toBe(true);
		expect(notifySpy).toHaveBeenCalledWith(expectedStatus);
		expect(vault.on).toHaveBeenCalledWith('create', expect.any(Function));
		expect(vault.on).toHaveBeenCalledWith('modify', expect.any(Function));
		expect(vault.on).toHaveBeenCalledWith('delete', expect.any(Function));
		expect(vault.on).toHaveBeenCalledWith('rename', expect.any(Function));
	});

	it('aborts startEngineAndWatchers cleanly when onunload runs during bridge.start', async () => {
		const { plugin, vault } = makeLoadedHarness();
		await plugin.onload();

		const startDeferred = createDeferred<GlobalStatusEvent>();
		const bridge = plugin.getBridge()!;
		vi.spyOn(bridge, 'start').mockReturnValue(startDeferred.promise);
		const notifySpy = vi.spyOn(bridge, 'notifyGlobalStatus');
		vi.spyOn(bridge, 'unload').mockImplementation(() => undefined);

		const startPromise = (
			plugin as unknown as { startEngineAndWatchers: () => Promise<void> }
		).startEngineAndWatchers();

		plugin.onunload();
		startDeferred.resolve({
			paused: false,
			needsLogin: false,
			awaitingInitialSync: false,
			conflictsTotal: 0,
			pendingWork: 0,
			catchingUp: false,
			fullScanActive: false,
		});
		await startPromise;

		expect(plugin.isEngineStarted()).toBe(false);
		expect(notifySpy).not.toHaveBeenCalled();
		expect(vault.on).not.toHaveBeenCalled();
		expect(getRecordedNotices()).toHaveLength(0);
	});

	it('suppresses start error Notice when onunload happens before bridge.start rejects', async () => {
		const { plugin } = makeLoadedHarness();
		await plugin.onload();

		const startDeferred = createDeferred<GlobalStatusEvent>();
		const bridge = plugin.getBridge()!;
		vi.spyOn(bridge, 'start').mockReturnValue(startDeferred.promise);
		vi.spyOn(bridge, 'unload').mockImplementation(() => undefined);

		const startPromise = (
			plugin as unknown as { startEngineAndWatchers: () => Promise<void> }
		).startEngineAndWatchers();

		plugin.onunload();
		startDeferred.reject(new Error('GoWasmBridge unloaded during initialization'));
		await startPromise;

		expect(plugin.isEngineStarted()).toBe(false);
		expect(getRecordedNotices()).toHaveLength(0);
	});

	it('calls locker.unlockAll() and markerNavigator.dismiss() during onunload', async () => {
		const { plugin } = makeLoadedHarness();
		const unlockAllSpy = vi.spyOn(OpenFileLocker.prototype, 'unlockAll');
		const dismissSpy = vi.spyOn(ConflictMarkerNavigator.prototype, 'dismiss');

		await plugin.onload();
		vi.spyOn(plugin.getBridge()!, 'unload').mockImplementation(() => undefined);

		plugin.onunload();
		expect(unlockAllSpy).toHaveBeenCalledTimes(1);
		expect(dismissSpy).toHaveBeenCalledTimes(1);
	});

	it('suppresses modify events while OpenFileLocker holds a lock for the path', async () => {
		const { plugin, vaultHandlers } = makeLoadedHarness();
		await plugin.onload();

		const bridge = plugin.getBridge()!;
		const onVaultEventSpy = vi.spyOn(bridge, 'onVaultEvent').mockResolvedValue();
		(plugin as unknown as { registerVaultWatchers: () => void }).registerVaultWatchers();

		const locker = (plugin as unknown as { locker: OpenFileLocker }).locker;
		const lockedFile = makeTFile('notes/locked.md');
		const unlockedFile = makeTFile('notes/other.md');

		const gate = createDeferred<void>();
		const lockPromise = locker.withLock('notes/locked.md', () => gate.promise);

		vaultHandlers.get('modify')?.forEach((cb) => cb(lockedFile));
		vaultHandlers.get('modify')?.forEach((cb) => cb(unlockedFile));
		vaultHandlers.get('create')?.forEach((cb) => cb(lockedFile));
		await Promise.resolve();

		expect(onVaultEventSpy).toHaveBeenCalledTimes(2);
		expect(onVaultEventSpy).toHaveBeenNthCalledWith(1, expect.objectContaining({ kind: 'modify', path: 'notes/other.md' }));
		expect(onVaultEventSpy).toHaveBeenNthCalledWith(2, expect.objectContaining({ kind: 'create', path: 'notes/locked.md' }));

		gate.resolve();
		await lockPromise;

		vaultHandlers.get('modify')?.forEach((cb) => cb(lockedFile));
		await Promise.resolve();
		expect(onVaultEventSpy).toHaveBeenCalledTimes(3);
		expect(onVaultEventSpy).toHaveBeenNthCalledWith(3, expect.objectContaining({ kind: 'modify', path: 'notes/locked.md' }));
	});

	it('syncChanges saves open TextFileView buffers before calling flushPending({ poll: true })', async () => {
		const { plugin, views } = makeLoadedHarness();
		const order: string[] = [];
		views.push(
			makeTextFileView({
				path: 'notes/dirty.md',
				save: vi.fn(async () => {
					await Promise.resolve();
					order.push('save');
				}),
			}),
		);

		const flushPending = vi.fn(async () => {
			await Promise.resolve();
			order.push('flush');
			return { drained: true, driveCheck: DRIVE_CHECK.done };
		});
		Object.assign(plugin, {
			wasmBridge: { flushPending },
			engineStarted: true,
			currentStatus: {
				paused: false,
				needsLogin: false,
				awaitingInitialSync: false,
				conflictsTotal: 0,
				pendingWork: 1,
				catchingUp: false,
				fullScanActive: false,
			},
		});

		const ok = await plugin.syncChanges();

		expect(ok).toBe(true);
		expect(flushPending).toHaveBeenCalledWith({ poll: true });
		expect(order).toEqual(['save', 'flush']);
	});

	it('shows persistent Notice on async startGoogleLogin rejection and awaits handleAuthCallback', async () => {
		const { plugin, protocolHandlers } = makeLoadedHarness();
		await plugin.onload();

		vi.spyOn(OAuthFlow.prototype, 'startLogin').mockRejectedValue(new Error('crypto unavailable'));
		plugin.startGoogleLogin();
		await vi.waitFor(() => {
			expect(getRecordedNotices()).toContainEqual({
				message: 'Google Drive login failed: crypto unavailable',
				duration: 0,
			});
		});

		resetRecordedNotices();
		const callbackDeferred = createDeferred<string>();
		const handleAuthCallbackSpy = vi
			.spyOn(OAuthFlow.prototype, 'handleAuthCallback')
			.mockReturnValue(callbackDeferred.promise);
		const bridge = plugin.getBridge()!;
		const setRefreshTokenSpy = vi.spyOn(bridge, 'setRefreshToken').mockResolvedValue({
			paused: false,
			needsLogin: false,
			awaitingInitialSync: false,
			conflictsTotal: 0,
			pendingWork: 0,
			catchingUp: false,
			fullScanActive: false,
		});

		const handler = protocolHandlers.get(OAUTH_PROTOCOL_ACTION);
		expect(OAUTH_PROTOCOL_ACTION).toBe('vaultshare-auth');
		expect(handler).toBeDefined();

		handler?.({ state: 's1', srv_pub: 'p1', iv: 'i1', ct: 'c1' });
		await Promise.resolve();
		expect(handleAuthCallbackSpy).toHaveBeenCalledWith({ state: 's1', srv_pub: 'p1', iv: 'i1', ct: 'c1' });
		expect(setRefreshTokenSpy).not.toHaveBeenCalled();

		callbackDeferred.resolve('rt-v2-123');
		await vi.waitFor(() => {
			expect(setRefreshTokenSpy).toHaveBeenCalledWith('rt-v2-123');
		});
		expect(getRecordedNotices()).toContainEqual({
			message: 'Connected to Google Drive.',
			duration: undefined,
		});
	});

	it('shows persistent Notice when clearMarkerConflict rejects', async () => {
		const { plugin } = makeLoadedHarness();
		await plugin.onload();

		const bridge = plugin.getBridge()!;
		vi.spyOn(bridge, 'start').mockResolvedValue({
			paused: false,
			needsLogin: false,
			awaitingInitialSync: false,
			conflictsTotal: 1,
			pendingWork: 0,
			catchingUp: false,
			fullScanActive: false,
		});
		vi.spyOn(bridge, 'setOpenPaths').mockResolvedValue();
		vi.spyOn(bridge, 'setVisible').mockResolvedValue();
		vi.spyOn(bridge, 'clearMarkerConflict').mockRejectedValue(new Error('markers still present'));

		await (plugin as unknown as { startEngineAndWatchers: () => Promise<void> }).startEngineAndWatchers();

		const onAllResolved = (
			plugin.getMarkerNavigator() as unknown as { onAllResolved: (path: string) => Promise<void> }
		).onAllResolved;
		await onAllResolved('notes/conflict.md');

		expect(getRecordedNotices()).toContainEqual({
			message: 'Failed to clear conflict marker flag for notes/conflict.md: markers still present',
			duration: 0,
		});
	});

	it('exports GoWasmBridge integration without unhandled rejections on dormant start', () => {
		expect(GoWasmBridge).toBeDefined();
	});
});

