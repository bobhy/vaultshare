/**
 * Unit tests for settings-tab validation, resolution normalization, and
 * `VaultShareSettingTab` declarative UI behavior.
 *
 * @packageDocumentation
 */

import {
	type App,
	ButtonComponent,
	Events,
	type Setting,
	type SettingDefinitionGroup,
	type SettingDefinitionItem,
	type SettingGroup,
} from 'obsidian';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type VaultSharePlugin from './main';
import {
	DEFAULT_SETTINGS,
	fullScanSpacingError,
	normalizeSyncResolutionRules,
	type PluginSettings,
	VaultShareSettingTab,
} from './settings';
import type { GlobalStatusEvent } from './settings.generated';
import { getRecordedNotices, resetRecordedNotices } from './test-helpers';
import { INITIAL_GLOBAL_STATUS } from './ui/global-status-bar';

interface FakeSettingHarness {
	setting: Setting;
	settingEl: HTMLElement;
	descEl: HTMLElement;
	buttons: ButtonComponent[];
	setTextInput: (value: string) => void;
}

/** Builds a minimal DOM-backed `Setting` harness for `render(setting)` callbacks. */
function makeFakeSetting(): FakeSettingHarness {
	const settingEl = document.createElement('div');
	const descEl = settingEl.createDiv();
	const controlEl = settingEl.createDiv();
	const buttons: ButtonComponent[] = [];
	let onTextChange: ((val: string) => void) | null = null;

	const setting = {
		settingEl,
		descEl,
		addButton: (cb: (btn: ButtonComponent) => unknown) => {
			const btn = new ButtonComponent(controlEl);
			buttons.push(btn);
			cb(btn);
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
		buttons,
		setTextInput: (value: string) => {
			onTextChange?.(value);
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
	pauseSync: ReturnType<typeof vi.fn>;
	resumeSync: ReturnType<typeof vi.fn>;
	startFullScan: ReturnType<typeof vi.fn>;
	clearAllState: ReturnType<typeof vi.fn>;
	findCustomItem: (name: string) => (setting: Setting) => void;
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
	const pauseSync = vi.fn(() => Promise.resolve());
	const resumeSync = vi.fn(() => Promise.resolve());
	const startFullScan = vi.fn(() => Promise.resolve());
	const clearAllState = vi.fn(() => Promise.resolve());

	const plugin = {
		settings,
		getBridge: () => bridge,
		getGlobalStatus: () => status,
		startGoogleLogin,
		logoutFromGoogle,
		saveSettings,
		pauseSync,
		resumeSync,
		startFullScan,
		clearAllState,
	} as unknown as VaultSharePlugin;

	bridge.on('globalStatus', (ev: unknown) => {
		status = ev as GlobalStatusEvent;
	});

	const tab = new VaultShareSettingTab(app, plugin);

	const findCustomItem = (name: string): ((setting: Setting) => void) => {
		for (const def of tab.getSettingDefinitions()) {
			if (isSettingGroup(def)) {
				for (const item of def.items ?? []) {
					if (item.name === name && 'render' in item && typeof item.render === 'function') {
						const render = item.render;
						return (setting: Setting) => {
							render(setting, {} as unknown as SettingGroup);
						};
					}
				}
			}
		}
		throw new Error(`custom setting item "${name}" not found`);
	};

	return {
		tab,
		bridge,
		settings,
		readAdapter,
		startGoogleLogin,
		logoutFromGoogle,
		saveSettings,
		pauseSync,
		resumeSync,
		startFullScan,
		clearAllState,
		findCustomItem,
	};
}

describe('fullScanSpacingError', () => {
	it.each([
		{ name: 'below the interval', spacing: 10, interval: 60, rejected: false },
		{ name: 'equal to the interval', spacing: 60, interval: 60, rejected: false },
		{ name: 'above the interval', spacing: 120, interval: 60, rejected: true },
	])('$name', ({ spacing, interval, rejected }) => {
		const error = fullScanSpacingError(spacing, interval);
		if (rejected) {
			expect(error).toMatch(/60 minutes/);
		} else {
			expect(error).toBeUndefined();
		}
	});
});

describe('normalizeSyncResolutionRules', () => {
	it.each([
		{
			name: 'empty list falls back to default chain',
			input: [],
			want: ['merge', 'keepNewest', 'manual'],
		},
		{
			name: 'deduplicates, pins merge first and manual last, caps middle rules',
			input: ['manual', 'keepLocal', 'merge', 'keepLocal', 'keepDrive', 'keepOldest', 'keepNewest'],
			want: ['merge', 'keepLocal', 'keepDrive', 'keepOldest', 'manual'],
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

describe('VaultShareSettingTab', () => {
	beforeEach(() => {
		resetRecordedNotices();
	});

	afterEach(() => {
		vi.restoreAllMocks();
	});

	it('exposes Account, Sync, and Advanced groups with full-scan spacing validation', () => {
		const fx = makeSettingTabFixture({ settings: { fullScanIntervalMin: 30 } });
		const groups = fx.tab.getSettingDefinitions().filter(isSettingGroup);
		expect(groups.map((g) => g.heading)).toEqual(['Account', 'Sync', 'Advanced']);

		const advanced = groups.find((g) => g.heading === 'Advanced');
		expect(advanced).toBeDefined();
		const spacingItem = advanced?.items?.find(
			(i) => 'control' in i && i.control?.key === 'fullScanMinSpacingMin',
		);
		expect(spacingItem && 'control' in spacingItem).toBe(true);
		if (spacingItem && 'control' in spacingItem && spacingItem.control?.type === 'number') {
			expect(spacingItem.control.validate?.(30)).toBeUndefined();
			expect(spacingItem.control.validate?.(45)).toMatch(/30 minutes/);
		}
	});

	it('updates Google Drive auth button on live globalStatus events and detaches on hide()', async () => {
		const fx = makeSettingTabFixture({
			globalStatus: { ...INITIAL_GLOBAL_STATUS, needsLogin: true },
		});
		const h = makeFakeSetting();
		fx.findCustomItem('Google Drive account')(h.setting);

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

		// After hide(), further globalStatus events no longer mutate the detached UI.
		fx.tab.hide();
		fx.bridge.trigger('globalStatus', { ...INITIAL_GLOBAL_STATUS, needsLogin: true });
		expect(authBtn.textContent).toBe('Log out');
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
		expect(getRecordedNotices()).toEqual([{ message: 'Sync root folder is unchanged.', duration: 0 }]);

		// Changed value arms on first click, saves on second click.
		resetRecordedNotices();
		h.setTextInput('  RenamedVault  ');
		applyBtn.click();
		await flushMicrotasks();
		expect(applyBtn.textContent).toBe('Confirm reset');
		expect(fx.saveSettings).not.toHaveBeenCalled();

		applyBtn.click();
		await flushMicrotasks();
		expect(applyBtn.textContent).toBe('Apply root');
		expect(fx.settings.syncRootFolder).toBe('RenamedVault');
		expect(fx.saveSettings).toHaveBeenCalledTimes(1);
		expect(getRecordedNotices()).toEqual([{ message: 'Updated sync root folder.', duration: 0 }]);
	});

	it('routes engine action buttons and requires two-click confirmation for Clear local state', async () => {
		const fx = makeSettingTabFixture();
		const h = makeFakeSetting();
		fx.findCustomItem('Engine actions')(h.setting);

		const [pauseBtn, resumeBtn, scanBtn, clearBtn] = h.buttons.map((b) => b.buttonEl);
		pauseBtn!.click();
		resumeBtn!.click();
		scanBtn!.click();
		await flushMicrotasks();

		expect(fx.pauseSync).toHaveBeenCalledTimes(1);
		expect(fx.resumeSync).toHaveBeenCalledTimes(1);
		expect(fx.startFullScan).toHaveBeenCalledTimes(1);

		clearBtn!.click();
		await flushMicrotasks();
		expect(clearBtn!.textContent).toBe('Confirm clear');
		expect(fx.clearAllState).not.toHaveBeenCalled();

		clearBtn!.click();
		await flushMicrotasks();
		expect(clearBtn!.textContent).toBe('Clear local state');
		expect(fx.clearAllState).toHaveBeenCalledTimes(1);
	});

	it('edits, reorders, adds, and removes sync resolution rules', async () => {
		const fx = makeSettingTabFixture({
			settings: { syncResolution: ['merge', 'keepNewest', 'manual'] },
		});
		const h = makeFakeSetting();
		fx.findCustomItem('Sync resolution order')(h.setting);

		const editor = h.settingEl.querySelector('.vaultshare-resolution-editor')!;

		// Add a second middle rule (first remaining option is keepOldest).
		const addBtn = [...editor.querySelectorAll('button')].find((b) => b.textContent === 'Add rule');
		addBtn!.click();
		await flushMicrotasks();
		expect(fx.settings.syncResolution).toEqual(['merge', 'keepNewest', 'keepOldest', 'manual']);

		// Move second middle rule up.
		const upBtn = [...editor.querySelectorAll('button')].find((b) => b.textContent === 'Up');
		upBtn!.click();
		await flushMicrotasks();
		expect(fx.settings.syncResolution).toEqual(['merge', 'keepOldest', 'keepNewest', 'manual']);

		// Uncheck auto merge.
		const mergeCheckbox = editor.querySelector<HTMLInputElement>('input[type="checkbox"]')!;
		mergeCheckbox.checked = false;
		mergeCheckbox.dispatchEvent(new Event('change'));
		await flushMicrotasks();
		expect(fx.settings.syncResolution).toEqual(['keepOldest', 'keepNewest', 'manual']);

		// Remove first middle rule.
		const removeBtn = [...editor.querySelectorAll('button')].find((b) => b.textContent === 'Remove');
		removeBtn!.click();
		await flushMicrotasks();
		expect(fx.settings.syncResolution).toEqual(['keepNewest', 'manual']);
		expect(fx.saveSettings).toHaveBeenCalledTimes(4);
	});
});
