/**
 * Unit tests for settings-tab validation, conflict resolution mapping, and
 * `VaultShareSettingTab` declarative UI behavior.
 *
 * @packageDocumentation
 */

import {
	apiVersion,
	type App,
	ButtonComponent,
	DropdownComponent,
	Events,
	type Setting,
	type SettingDefinitionGroup,
	type SettingDefinitionItem,
	type SettingGroup,
} from 'obsidian';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type VaultSharePlugin from './main';
import {
	buildSyncResolution,
	DEFAULT_SETTINGS,
	type FallbackResolutionOption,
	normalizePluginSettings,
	normalizeSyncResolutionRules,
	type PluginSettings,
	readConflictHandling,
	VaultShareSettingTab,
} from './settings';
import { type GlobalStatusEvent, SETTINGS_LIMITS } from './settings.generated';
import { getRecordedNotices, resetRecordedNotices } from './test-helpers';
import { INITIAL_GLOBAL_STATUS } from './ui/global-status-bar';

interface FakeSettingHarness {
	setting: Setting;
	settingEl: HTMLElement;
	descEl: HTMLElement;
	controlEl: HTMLElement;
	buttons: ButtonComponent[];
	dropdowns: DropdownComponent[];
	setTextInput: (value: string) => void;
	toggleValue: () => boolean;
	setToggle: (value: boolean) => void;
}

/** Builds a minimal DOM-backed `Setting` harness for `render(setting)` callbacks. */
function makeFakeSetting(): FakeSettingHarness {
	const settingEl = document.createElement('div');
	const descEl = settingEl.createDiv();
	const controlEl = settingEl.createDiv();
	const buttons: ButtonComponent[] = [];
	const dropdowns: DropdownComponent[] = [];
	let onTextChange: ((val: string) => void) | null = null;
	let toggleVal = false;
	let onToggleChange: ((val: boolean) => unknown) | null = null;

	const setting = {
		settingEl,
		descEl,
		controlEl,
		addButton: (cb: (btn: ButtonComponent) => unknown) => {
			const btn = new ButtonComponent(controlEl);
			buttons.push(btn);
			cb(btn);
			return setting;
		},
		addDropdown: (cb: (dd: DropdownComponent) => unknown) => {
			const dd = new DropdownComponent(controlEl);
			dropdowns.push(dd);
			cb(dd);
			return setting;
		},
		addToggle: (cb: (toggle: unknown) => unknown) => {
			const toggleComp = {
				setValue: (v: boolean) => {
					toggleVal = v;
					return toggleComp;
				},
				onChange: (handler: (val: boolean) => unknown) => {
					onToggleChange = handler;
					return toggleComp;
				},
			};
			cb(toggleComp);
			return setting;
		},
		addText: (cb: (text: unknown) => unknown) => {
			const textComp = {
				setPlaceholder: () => textComp,
				setValue: () => textComp,
				onChange: (handler: (val: string) => void) => {
					onTextChange = handler;
					return textComp;
				},
			};
			cb(textComp);
			return setting;
		},
	} as unknown as Setting;

	return {
		setting,
		settingEl,
		descEl,
		controlEl,
		buttons,
		dropdowns,
		setTextInput: (value: string) => {
			onTextChange?.(value);
		},
		toggleValue: () => toggleVal,
		setToggle: (value: boolean) => {
			toggleVal = value;
			void onToggleChange?.(value);
		},
	};
}

/** Narrows a declarative setting definition item to a `group` entry. */
function isSettingGroup(
	def: SettingDefinitionItem<keyof PluginSettings>,
): def is SettingDefinitionGroup<keyof PluginSettings> {
	return 'type' in def && def.type === 'group';
}

/** Flushes queued microtasks so async click handlers and `inspectTrashOption` settle. */
async function flushMicrotasks(): Promise<void> {
	for (let i = 0; i < 6; i++) {
		await Promise.resolve();
	}
}

interface SettingTabFixture {
	tab: VaultShareSettingTab;
	bridge: Events;
	settings: PluginSettings;
	readAdapter: ReturnType<typeof vi.fn<(path: string) => Promise<string>>>;
	startGoogleLogin: ReturnType<typeof vi.fn>;
	logoutFromGoogle: ReturnType<typeof vi.fn>;
	saveSettings: ReturnType<typeof vi.fn>;
	clearAllState: ReturnType<typeof vi.fn>;
	findCustomItem: (name: string) => (setting: Setting) => void | (() => void);
}

function makeSettingTabFixture(options?: {
	globalStatus?: GlobalStatusEvent;
	settings?: Partial<PluginSettings>;
	readImpl?: (path: string) => Promise<string>;
}): SettingTabFixture {
	const bridge = new Events();
	const settings: PluginSettings = {
		...DEFAULT_SETTINGS,
		syncResolution: [...DEFAULT_SETTINGS.syncResolution],
		...options?.settings,
	};
	let status: GlobalStatusEvent = options?.globalStatus ?? { ...INITIAL_GLOBAL_STATUS };
	const readAdapter = vi.fn<(path: string) => Promise<string>>(
		options?.readImpl ?? (() => Promise.resolve(JSON.stringify({ trashOption: 'local' }))),
	);
	const app = {
		vault: {
			configDir: 'test-config',
			getName: () => 'TestVault',
			adapter: { read: readAdapter },
		},
	} as unknown as App;

	const startGoogleLogin = vi.fn();
	const logoutFromGoogle = vi.fn(() => Promise.resolve());
	const saveSettings = vi.fn(() => Promise.resolve());
	const clearAllState = vi.fn(() => Promise.resolve());

	const plugin = {
		manifest: { version: '2.3.4' },
		settings,
		getBridge: () => bridge,
		getGlobalStatus: () => status,
		startGoogleLogin,
		logoutFromGoogle,
		saveSettings,
		clearAllState,
	} as unknown as VaultSharePlugin;

	bridge.on('globalStatus', (ev: unknown) => {
		status = ev as GlobalStatusEvent;
	});

	const tab = new VaultShareSettingTab(app, plugin);

	const findCustomItem = (name: string): ((setting: Setting) => void | (() => void)) => {
		for (const def of tab.getSettingDefinitions()) {
			if (isSettingGroup(def)) {
				for (const item of def.items ?? []) {
					if (item.name === name && 'render' in item && typeof item.render === 'function') {
						const render = item.render;
						return (setting: Setting) => render(setting, {} as unknown as SettingGroup);
					}
				}
			}
		}
		throw new Error(`custom setting item "${name}" not found`);
	};

	return {
		tab,
		bridge,
		get settings() {
			return plugin.settings;
		},
		readAdapter,
		startGoogleLogin,
		logoutFromGoogle,
		saveSettings,
		clearAllState,
		findCustomItem,
	};
}

describe('normalizeSyncResolutionRules', () => {
	it.each([
		{
			name: 'empty list falls back to default chain',
			input: [],
			want: ['merge', 'keepNewest', 'manual'],
		},
		{
			name: 'deduplicates, pins merge first and manual last, caps middle rules at 2',
			input: ['manual', 'keepLocal', 'merge', 'keepLocal', 'keepDrive', 'keepOldest'],
			want: ['merge', 'keepLocal', 'keepDrive', 'manual'],
		},
		{
			name: 'appends manual terminator when absent',
			input: ['keepDrive'],
			want: ['keepDrive', 'manual'],
		},
	])('$name', ({ input, want }) => {
		expect(normalizeSyncResolutionRules(input)).toEqual(want);
	});
});

describe('readConflictHandling and buildSyncResolution', () => {
	it.each<{
		name: string;
		cfg: Pick<PluginSettings, 'syncResolution'>;
		wantMerge: boolean;
		wantFallback: FallbackResolutionOption;
	}>([
		{
			name: 'default merge + keepNewest',
			cfg: { syncResolution: ['merge', 'keepNewest', 'manual'] },
			wantMerge: true,
			wantFallback: 'keepNewest',
		},
		{
			name: 'without merge rule disables text merge',
			cfg: { syncResolution: ['keepDrive', 'manual'] },
			wantMerge: false,
			wantFallback: 'keepDrive',
		},
		{
			name: 'manual only maps to merge off and fallback none',
			cfg: { syncResolution: ['manual'] },
			wantMerge: false,
			wantFallback: 'none',
		},
		{
			name: 'legacy multi-rule list picks first middle strategy',
			cfg: { syncResolution: ['merge', 'keepLocal', 'keepDrive', 'manual'] },
			wantMerge: true,
			wantFallback: 'keepLocal',
		},
	])('$name', ({ cfg, wantMerge, wantFallback }) => {
		expect(readConflictHandling(cfg)).toEqual({
			mergeText: wantMerge,
			fallback: wantFallback,
		});
	});

	it('builds normalized chains for merge + fallback combinations', () => {
		expect(buildSyncResolution(true, 'keepNewest')).toEqual(['merge', 'keepNewest', 'manual']);
		expect(buildSyncResolution(true, 'none')).toEqual(['merge', 'manual']);
		expect(buildSyncResolution(false, 'keepDrive')).toEqual(['keepDrive', 'manual']);
		expect(buildSyncResolution(false, 'none')).toEqual(['manual']);
	});
});

describe('normalizePluginSettings', () => {
	it('deep-clones defaults and handles missing or non-array syncResolution', () => {
		const a = normalizePluginSettings({ syncResolution: 'bad' as unknown as string[] });
		const b = normalizePluginSettings(undefined);
		expect(a.syncResolution).toEqual(['merge', 'keepNewest', 'manual']);
		a.syncResolution.push('keepLocal');
		expect(DEFAULT_SETTINGS.syncResolution).toEqual(['merge', 'keepNewest', 'manual']);
		expect(b.syncResolution).toEqual(['merge', 'keepNewest', 'manual']);
	});

	it('preserves 0 for openLockTimeoutSec and quitFlushTimeoutSec while defaulting negative/missing and clamping to max', () => {
		expect(normalizePluginSettings({}).openLockTimeoutSec).toBe(DEFAULT_SETTINGS.openLockTimeoutSec);
		expect(normalizePluginSettings({ openLockTimeoutSec: 0, quitFlushTimeoutSec: 0 })).toMatchObject({
			openLockTimeoutSec: 0,
			quitFlushTimeoutSec: 0,
		});
		expect(
			normalizePluginSettings({
				openLockTimeoutSec: -5,
				quitFlushTimeoutSec: SETTINGS_LIMITS.maxQuitFlushTimeoutSec + 10,
			}),
		).toMatchObject({
			openLockTimeoutSec: DEFAULT_SETTINGS.openLockTimeoutSec,
			quitFlushTimeoutSec: SETTINGS_LIMITS.maxQuitFlushTimeoutSec,
		});
	});

	it('normalizes schemaVersion and min/max poll interval bounds', () => {
		expect(normalizePluginSettings({})).toMatchObject({
			schemaVersion: 1,
			minPollIntervalSec: 10,
			maxPollIntervalSec: 60,
		});
		expect(
			normalizePluginSettings({
				schemaVersion: 0,
				minPollIntervalSec: 1,
				maxPollIntervalSec: 99999,
			}),
		).toMatchObject({
			schemaVersion: 1,
			minPollIntervalSec: SETTINGS_LIMITS.minPollIntervalSec,
			maxPollIntervalSec: SETTINGS_LIMITS.maxPollIntervalSec,
		});
		expect(
			normalizePluginSettings({
				schemaVersion: 2,
				minPollIntervalSec: 120,
				maxPollIntervalSec: 30,
			}),
		).toMatchObject({
			schemaVersion: 2,
			minPollIntervalSec: 120,
			maxPollIntervalSec: 120,
		});
		expect(
			normalizePluginSettings({
				minPollIntervalSec: 2,
				maxPollIntervalSec: 2,
			}),
		).toMatchObject({
			minPollIntervalSec: 2,
			maxPollIntervalSec: 2,
		});
	});

	it('clamps positive-only numeric timers and concurrency to Go SETTINGS_LIMITS', () => {
		const got = normalizePluginSettings({
			fullScanIntervalMin: 99999,
			maxConcurrentWorkers: 99,
			logHorizon: 5,
			logMinSeverity: 'NOPE',
		});
		expect(got).toMatchObject({
			fullScanIntervalMin: SETTINGS_LIMITS.maxFullScanIntervalMin,
			maxConcurrentWorkers: SETTINGS_LIMITS.maxConcurrentWorkers,
			logHorizon: SETTINGS_LIMITS.minLogHorizon,
			logMinSeverity: DEFAULT_SETTINGS.logMinSeverity,
		});
	});

	it('migrates legacy maxPendingRequests when maxConcurrentWorkers is absent', () => {
		const legacy = { maxPendingRequests: 7 } as unknown as Partial<PluginSettings>;
		expect(normalizePluginSettings(legacy).maxConcurrentWorkers).toBe(7);
		const both = {
			maxPendingRequests: 7,
			maxConcurrentWorkers: 4,
		} as unknown as Partial<PluginSettings>;
		expect(normalizePluginSettings(both).maxConcurrentWorkers).toBe(4);
	});

	it('silently ignores retired collaboration keys in saved data.json', () => {
		const legacy = {
			syncRootFolder: 'MyVault',
			collaborationMode: 'multi',
			idleSyncDelaySec: 120,
			localEditLatencySec: 15,
			driveSyncLatencySec: 30,
		};
		const got = normalizePluginSettings(legacy);
		expect(got.syncRootFolder).toBe('MyVault');
		expect('collaborationMode' in got).toBe(false);
		expect('idleSyncDelaySec' in got).toBe(false);
		expect('localEditLatencySec' in got).toBe(false);
		expect('driveSyncLatencySec' in got).toBe(false);
	});
});

describe('VaultShareSettingTab', () => {
	beforeEach(() => {
		resetRecordedNotices();
	});

	afterEach(() => {
		vi.restoreAllMocks();
	});

	it('exposes the six reorganized groups and SETTINGS_LIMITS bounds', () => {
		const fx = makeSettingTabFixture({ settings: { fullScanIntervalMin: 30 } });
		const groups = fx.tab.getSettingDefinitions().filter(isSettingGroup);
		expect(groups.map((g) => g.heading)).toEqual([
			'Drive',
			'Conflict resolution',
			'Synchronization',
			'Logging',
			'Initial synchronization',
			'About',
		]);

		const syncGroup = groups.find((g) => g.heading === 'Synchronization');
		expect(syncGroup).toBeDefined();
		const syncKeys = (syncGroup?.items ?? []).map((i) => ({
			name: i.name,
			key: 'control' in i ? i.control?.key : undefined,
			min: 'control' in i && i.control && 'min' in i.control ? i.control.min : undefined,
			max: 'control' in i && i.control && 'max' in i.control ? i.control.max : undefined,
		}));
		expect(syncKeys).toEqual([
			{
				name: 'Minimum polling interval (seconds)',
				key: 'minPollIntervalSec',
				min: SETTINGS_LIMITS.minPollIntervalSec,
				max: SETTINGS_LIMITS.maxPollIntervalSec,
			},
			{
				name: 'Maximum polling interval (seconds)',
				key: 'maxPollIntervalSec',
				min: SETTINGS_LIMITS.minPollIntervalSec,
				max: SETTINGS_LIMITS.maxPollIntervalSec,
			},
		]);
	});

	it('updates Google Drive auth button on live globalStatus events and detaches on returned cleanup or hide()', async () => {
		const fx = makeSettingTabFixture({
			globalStatus: { ...INITIAL_GLOBAL_STATUS, needsLogin: true },
		});
		const h = makeFakeSetting();
		const cleanup = fx.findCustomItem('Google Drive account')(h.setting);
		expect(typeof cleanup).toBe('function');

		const authBtn = h.buttons[0]!.buttonEl;
		expect(authBtn.textContent).toBe('Log in');
		expect(authBtn.classList.contains('mod-cta')).toBe(true);
		expect(h.descEl.textContent).toContain('Sign in required');

		authBtn.click();
		await flushMicrotasks();
		expect(fx.startGoogleLogin).toHaveBeenCalledTimes(1);

		fx.bridge.trigger('globalStatus', { ...INITIAL_GLOBAL_STATUS, needsLogin: false });
		expect(authBtn.textContent).toBe('Log out');
		expect(authBtn.classList.contains('mod-cta')).toBe(false);
		expect(h.descEl.textContent).toContain('Connected to Google Drive');

		authBtn.click();
		await flushMicrotasks();
		expect(fx.logoutFromGoogle).toHaveBeenCalledTimes(1);

		// Returned render cleanup detaches the listener immediately.
		cleanup?.();
		fx.bridge.trigger('globalStatus', { ...INITIAL_GLOBAL_STATUS, needsLogin: true });
		expect(authBtn.textContent).toBe('Log out');

		// Re-render while connected (needsLogin: false) and verify hide() also detaches cleanly.
		fx.bridge.trigger('globalStatus', { ...INITIAL_GLOBAL_STATUS, needsLogin: false });
		const h2 = makeFakeSetting();
		fx.findCustomItem('Google Drive account')(h2.setting);
		expect(h2.buttons[0]!.buttonEl.textContent).toBe('Log out');
		fx.tab.hide();
		fx.bridge.trigger('globalStatus', { ...INITIAL_GLOBAL_STATUS, needsLogin: true });
		expect(h2.buttons[0]!.buttonEl.textContent).toBe('Log out');
	});

	it('setControlValue validates, saves live via saveSettings, ignores non-finite values, and ignores demoted or retired keys', async () => {
		const fx = makeSettingTabFixture();

		await fx.tab.setControlValue('minPollIntervalSec', 1); // below min 2
		expect(fx.settings.minPollIntervalSec).toBe(SETTINGS_LIMITS.minPollIntervalSec);
		expect(fx.saveSettings).toHaveBeenCalledTimes(1);

		// Raising min above max raises max too.
		await fx.tab.setControlValue('minPollIntervalSec', 120);
		expect(fx.settings.minPollIntervalSec).toBe(120);
		expect(fx.settings.maxPollIntervalSec).toBe(120);
		expect(fx.saveSettings).toHaveBeenCalledTimes(2);

		// Lowering max below min lowers min too.
		await fx.tab.setControlValue('maxPollIntervalSec', 15);
		expect(fx.settings.minPollIntervalSec).toBe(15);
		expect(fx.settings.maxPollIntervalSec).toBe(15);
		expect(fx.saveSettings).toHaveBeenCalledTimes(3);

		// Empty / NaN numeric input is ignored without overwriting or saving.
		await fx.tab.setControlValue('minPollIntervalSec', '');
		expect(fx.settings.minPollIntervalSec).toBe(15);
		expect(fx.saveSettings).toHaveBeenCalledTimes(3);

		// Demoted data.json-only and retired collaborationMode keys are ignored by setControlValue.
		await fx.tab.setControlValue('fullScanIntervalMin', 30);
		await fx.tab.setControlValue('collaborationMode', 'multi');
		expect(fx.saveSettings).toHaveBeenCalledTimes(3);
	});

	it.each([
		{
			name: 'local trash enables delete detection without warning',
			readImpl: () => Promise.resolve(JSON.stringify({ trashOption: 'local' })),
			wantWarning: false,
			wantText: /delete detection is enabled/i,
		},
		{
			name: 'system trash shows warning',
			readImpl: () => Promise.resolve(JSON.stringify({ trashOption: 'system' })),
			wantWarning: true,
			wantText: /OS system trash/i,
		},
		{
			name: 'unreadable app.json shows fallback warning',
			readImpl: () => Promise.reject(new Error('ENOENT')),
			wantWarning: true,
			wantText: /could not verify app\.json/i,
		},
	])('trash safety check: $name', async ({ readImpl, wantWarning, wantText }) => {
		const fx = makeSettingTabFixture({ readImpl });
		const h = makeFakeSetting();
		fx.findCustomItem('Trash safety check')(h.setting);
		await flushMicrotasks();

		expect(fx.readAdapter).toHaveBeenCalledWith('test-config/app.json');
		const noteEl = h.descEl.querySelector('.vaultshare-settings-note');
		expect(noteEl?.textContent).toMatch(wantText);
		expect(noteEl?.classList.contains('vaultshare-warning')).toBe(wantWarning);
	});

	it('requires two-click confirmation before applying a changed sync root folder', async () => {
		const fx = makeSettingTabFixture({ settings: { syncRootFolder: 'MyVault' } });
		const h = makeFakeSetting();
		fx.findCustomItem('Sync root folder')(h.setting);

		const applyBtn = h.buttons[0]!.buttonEl;
		expect(applyBtn.textContent).toBe('Apply root');

		// Unchanged value notifies without arming or saving.
		applyBtn.click();
		await flushMicrotasks();
		expect(fx.saveSettings).not.toHaveBeenCalled();
		expect(getRecordedNotices()).toEqual([
			{ message: 'Sync root folder is unchanged.', duration: undefined },
		]);

		// Changed value arms on first click, clears destructive class on confirm or text edit.
		resetRecordedNotices();
		h.setTextInput('  TempDraft  ');
		applyBtn.click();
		await flushMicrotasks();
		expect(applyBtn.textContent).toBe('Confirm reset');
		expect(applyBtn.classList.contains('mod-warning')).toBe(true);
		expect(fx.saveSettings).not.toHaveBeenCalled();

		// Editing text while armed disarms the button and clears destructive styling.
		h.setTextInput('  RenamedVault  ');
		expect(applyBtn.textContent).toBe('Apply root');
		expect(applyBtn.classList.contains('mod-warning')).toBe(false);

		// Re-arm and confirm.
		applyBtn.click();
		await flushMicrotasks();
		expect(applyBtn.textContent).toBe('Confirm reset');
		expect(applyBtn.classList.contains('mod-warning')).toBe(true);

		applyBtn.click();
		await flushMicrotasks();
		expect(applyBtn.textContent).toBe('Apply root');
		expect(applyBtn.classList.contains('mod-warning')).toBe(false);
		expect(fx.settings.syncRootFolder).toBe('RenamedVault');
		expect(fx.saveSettings).toHaveBeenCalledTimes(1);
		expect(getRecordedNotices()).toEqual([
			{ message: 'Updated sync root folder and reset local sync history.', duration: 0 },
		]);

		// When paused, the reset notice also reminds the user how to resume.
		resetRecordedNotices();
		fx.bridge.trigger('globalStatus', { ...INITIAL_GLOBAL_STATUS, paused: true });
		h.setTextInput('PausedVault');
		applyBtn.click();
		await flushMicrotasks();
		applyBtn.click();
		await flushMicrotasks();
		expect(getRecordedNotices()).toEqual([
			{
				message:
					'Updated sync root folder and reset local sync history. Sync is paused; run Resume sync to continue.',
				duration: 0,
			},
		]);
	});

	it('updates simplified conflict handling controls and shows read-only manual resolution badge', async () => {
		const fx = makeSettingTabFixture({
			settings: { syncResolution: ['merge', 'keepNewest', 'manual'] },
		});

		const mergeHarness = makeFakeSetting();
		fx.findCustomItem('Merge text files')(mergeHarness.setting);
		expect(mergeHarness.toggleValue()).toBe(true);

		mergeHarness.setToggle(false);
		await flushMicrotasks();
		expect(fx.settings.syncResolution).toEqual(['keepNewest', 'manual']);

		const fallbackHarness = makeFakeSetting();
		fx.findCustomItem('Non-text conflict handling')(fallbackHarness.setting);
		const select = fallbackHarness.dropdowns[0]!.selectEl;
		expect(select.value).toBe('keepNewest');

		select.value = 'none';
		select.dispatchEvent(new Event('change'));
		await flushMicrotasks();
		expect(fx.settings.syncResolution).toEqual(['manual']);

		select.value = 'keepDrive';
		select.dispatchEvent(new Event('change'));
		await flushMicrotasks();
		expect(fx.settings.syncResolution).toEqual(['keepDrive', 'manual']);
		expect(fx.saveSettings).toHaveBeenCalledTimes(3);

		const manualHarness = makeFakeSetting();
		fx.findCustomItem('Manual resolution')(manualHarness.setting);
		expect(manualHarness.controlEl.textContent).toContain('Always enabled');
	});

	it('requires two-click confirmation for Reset and initialize history from file comparison', async () => {
		const fx = makeSettingTabFixture();
		const h = makeFakeSetting();
		fx.findCustomItem('Reset and initialize history from file comparison')(h.setting);

		const resetBtn = h.buttons[0]!.buttonEl;
		expect(resetBtn.textContent).toBe('Reset');

		resetBtn.click();
		await flushMicrotasks();
		expect(resetBtn.textContent).toBe('Confirm reset');
		expect(fx.clearAllState).not.toHaveBeenCalled();

		resetBtn.click();
		await flushMicrotasks();
		expect(resetBtn.textContent).toBe('Reset');
		expect(fx.clearAllState).toHaveBeenCalledTimes(1);
	});

	it('renders VaultShare and Obsidian versions in selectable About elements', () => {
		const fx = makeSettingTabFixture();
		const vsHarness = makeFakeSetting();
		fx.findCustomItem('VaultShare version')(vsHarness.setting);
		const vsEl = vsHarness.controlEl.querySelector('.vaultshare-version-value');
		expect(vsEl?.textContent).toBe('2.3.4');

		const obsHarness = makeFakeSetting();
		fx.findCustomItem('Obsidian version')(obsHarness.setting);
		const obsEl = obsHarness.controlEl.querySelector('.vaultshare-version-value');
		expect(obsEl?.textContent).toBe(apiVersion);
	});
});
