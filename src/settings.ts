/**
 * Declarative settings tab and re-exported Go-backed settings types for VaultShare.
 *
 * @packageDocumentation
 */

import {
	type App,
	type ButtonComponent,
	type EventRef,
	Notice,
	PluginSettingTab,
	type SettingDefinitionItem,
} from 'obsidian';
import type VaultSharePlugin from './main';
import {
	DEFAULT_SETTINGS,
	type GlobalStatusEvent,
	type PluginSettings,
	SETTINGS_LIMITS,
} from './settings.generated';

export { DEFAULT_SETTINGS, type PluginSettings };

/** Allowed conflict resolution strategies ordered after `merge` and before `manual`. */
export const MIDDLE_RESOLUTION_OPTIONS = [
	'keepNewest',
	'keepOldest',
	'keepLocal',
	'keepDrive',
] as const;

/** Fallback strategy selection exposed by the simplified conflict-handling dropdown. */
export type FallbackResolutionOption = 'none' | (typeof MIDDLE_RESOLUTION_OPTIONS)[number];

const FALLBACK_LABELS: Record<FallbackResolutionOption, string> = {
	none: 'None (manual only)',
	keepNewest: 'Keep newest',
	keepOldest: 'Keep oldest',
	keepLocal: 'Keep local',
	keepDrive: 'Keep Drive',
};

const MAX_MIDDLE_RULES = 2;

/**
 * Normalizes a `syncResolution` rule list using the same invariants as Go's
 * `settings.NormalizeSyncResolution`: deduplicates, pins `merge` first if
 * present, caps middle strategies at 2, and pins `manual` last.
 */
export function normalizeSyncResolutionRules(rules: readonly string[]): string[] {
	let hasMerge = false;
	const middle: string[] = [];
	const seen = new Set<string>();

	for (const r of rules) {
		if (r === 'merge') {
			hasMerge = true;
		} else if (
			(MIDDLE_RESOLUTION_OPTIONS as readonly string[]).includes(r) &&
			!seen.has(r) &&
			middle.length < MAX_MIDDLE_RULES
		) {
			seen.add(r);
			middle.push(r);
		}
	}

	if (!hasMerge && middle.length === 0 && rules.length === 0) {
		return [...DEFAULT_SETTINGS.syncResolution];
	}
	const out: string[] = [];
	if (hasMerge) {
		out.push('merge');
	}
	out.push(...middle, 'manual');
	return out;
}

/**
 * Derives the simplified conflict-handling UI values (`mergeText` toggle and
 * `fallback` dropdown) from persisted `PluginSettings`.
 */
export function readConflictHandling(
	cfg: Pick<PluginSettings, 'syncResolution' | 'disableTextMerge'>,
): { mergeText: boolean; fallback: FallbackResolutionOption } {
	const rules = normalizeSyncResolutionRules(cfg.syncResolution);
	const mergeText = !cfg.disableTextMerge && rules[0] === 'merge';
	const firstMiddle = rules.find((r): r is (typeof MIDDLE_RESOLUTION_OPTIONS)[number] =>
		(MIDDLE_RESOLUTION_OPTIONS as readonly string[]).includes(r),
	);
	return {
		mergeText,
		fallback: firstMiddle ?? 'none',
	};
}

/** Builds a normalized `syncResolution` rule chain from the two UI controls. */
export function buildSyncResolution(
	mergeText: boolean,
	fallback: FallbackResolutionOption,
): string[] {
	const combined: string[] = [];
	if (mergeText) {
		combined.push('merge');
	}
	if (fallback !== 'none') {
		combined.push(fallback);
	}
	combined.push('manual');
	return normalizeSyncResolutionRules(combined);
}

/**
 * Checks the minimum time between full scans against the full scan audit
 * interval: Go caps the spacing at the interval (`NormalizeSettings`), so a
 * larger value would be saved but never used. Returns the message to show, or
 * `undefined` when the value is accepted.
 */
export function fullScanSpacingError(spacingMin: number, intervalMin: number): string | undefined {
	if (spacingMin > intervalMin) {
		return `Must be at most the full scan audit interval (${intervalMin} minutes).`;
	}
	return undefined;
}

/**
 * Obsidian declarative settings tab exposing Google Drive account login,
 * trash safety checks, simplified conflict handling, timers, logging, and
 * initial-sync reset controls.
 */
export class VaultShareSettingTab extends PluginSettingTab {
	private readonly plugin: VaultSharePlugin;
	private statusRef: EventRef | null = null;

	/** Creates the settings tab bound to the active plugin instance. */
	constructor(app: App, plugin: VaultSharePlugin) {
		super(app, plugin);
		this.plugin = plugin;
	}

	/** Detaches any live global status listener when the settings tab closes. */
	hide(): void {
		const bridge = this.plugin.getBridge();
		if (bridge && this.statusRef) {
			bridge.offref(this.statusRef);
		}
		this.statusRef = null;
	}

	/**
	 * Returns declarative setting definitions for Obsidian 1.13.0+ (rendered
	 * automatically and indexed in global settings search).
	 */
	getSettingDefinitions(): SettingDefinitionItem<keyof PluginSettings>[] {
		return [
			{
				type: 'group',
				heading: 'Drive',
				items: [
					{
						name: 'Google Drive account',
						desc: 'Only files created by VaultShare are visible under the drive.file scope.',
						render: (setting) => {
							const statusEl = setting.descEl.createDiv({
								cls: 'vaultshare-settings-note',
							});
							let authBtn: ButtonComponent | null = null;
							let needsLogin = this.plugin.getGlobalStatus().needsLogin;

							const syncAuthUI = (ev: GlobalStatusEvent): void => {
								needsLogin = ev.needsLogin;
								statusEl.setText(
									needsLogin
										? 'Status: Sign in required'
										: 'Status: Connected to Google Drive',
								);
								if (!authBtn) {
									return;
								}
								if (needsLogin) {
									authBtn.setButtonText('Log in').setCta();
								} else {
									authBtn.setButtonText('Log out').removeCta();
								}
							};

							setting.addButton((button) => {
								authBtn = button;
								button.onClick(async () => {
									if (needsLogin) {
										this.plugin.startGoogleLogin();
									} else {
										await this.plugin.logoutFromGoogle();
									}
								});
							});

							syncAuthUI(this.plugin.getGlobalStatus());

							const bridge = this.plugin.getBridge();
							if (bridge) {
								if (this.statusRef) {
									bridge.offref(this.statusRef);
								}
								this.statusRef = bridge.on('globalStatus', (payload: unknown) => {
									syncAuthUI(payload as GlobalStatusEvent);
								});
							}
						},
					},
					{
						name: 'Sync root folder',
						desc: 'Folder name under My Drive / VaultShare. Changing this resets the local sync history.',
						render: (setting) => {
							let draft = this.plugin.settings.syncRootFolder;
							setting.addText((text) =>
								text
									.setPlaceholder(this.app.vault.getName())
									.setValue(draft)
									.onChange((val) => {
										draft = val;
									}),
							);
							let armed = false;
							setting.addButton((button) =>
								button.setButtonText('Apply root').onClick(async () => {
									const next = draft.trim();
									if (next === this.plugin.settings.syncRootFolder) {
										new Notice('Sync root folder is unchanged.', 0);
										return;
									}
									if (!armed) {
										armed = true;
										button.setButtonText('Confirm reset');
										button.setDestructive();
										return;
									}
									armed = false;
									button.setButtonText('Apply root');
									this.plugin.settings.syncRootFolder = next;
									await this.plugin.saveSettings();
									new Notice('Updated sync root folder.', 0);
								}),
							);
						},
					},
					{
						name: 'Trash safety check',
						desc: 'Checks whether Obsidian deletes files to the local .trash folder.',
						render: (setting) => {
							const noteEl = setting.descEl.createDiv({
								cls: 'vaultshare-settings-note',
								text: 'Checking Obsidian trash preference...',
							});
							void this.inspectTrashOption(noteEl);
						},
					},
					{
						name: 'Max concurrent Drive requests',
						desc: `Maximum number of parallel HTTP requests to Google Drive (${SETTINGS_LIMITS.minPendingRequests} to ${SETTINGS_LIMITS.maxPendingRequests}).`,
						control: {
							type: 'slider',
							key: 'maxPendingRequests',
							min: SETTINGS_LIMITS.minPendingRequests,
							max: SETTINGS_LIMITS.maxPendingRequests,
							step: 1,
						},
					},
				],
			},
			{
				type: 'group',
				heading: 'Sync conflict handling',
				items: [
					{
						name: '',
						desc: 'When both local and Drive file have changed since last sync.',
						searchable: false,
						render: () => {},
					},
					{
						name: 'Merge text files',
						desc: 'For text files: try automatic three-way merge, but may leave conflict markers for manual resolution.',
						render: (setting) => {
							const current = readConflictHandling(this.plugin.settings);
							setting.addToggle((toggle) =>
								toggle.setValue(current.mergeText).onChange(async (enabled) => {
									const { fallback } = readConflictHandling(this.plugin.settings);
									this.plugin.settings.disableTextMerge = !enabled;
									this.plugin.settings.syncResolution = buildSyncResolution(
										enabled,
										fallback,
									);
									await this.plugin.saveSettings();
								}),
							);
						},
					},
					{
						name: 'Non-text conflict handling',
						desc: 'Handling non-text files (and text files if "Merge" above is disabled).',
						render: (setting) => {
							const current = readConflictHandling(this.plugin.settings);
							setting.addDropdown((dropdown) =>
								dropdown
									.addOptions(FALLBACK_LABELS)
									.setValue(current.fallback)
									.onChange(async (value) => {
										const nextFallback: FallbackResolutionOption =
											value in FALLBACK_LABELS
												? (value as FallbackResolutionOption)
												: 'none';
										const { mergeText } = readConflictHandling(
											this.plugin.settings,
										);
										this.plugin.settings.syncResolution = buildSyncResolution(
											mergeText,
											nextFallback,
										);
										await this.plugin.saveSettings();
									}),
							);
						},
					},
					{
						name: 'Manual resolution',
						desc: 'Conflicts that cannot be resolved automatically (including text files with remaining conflict markers) are queued in Reconcile conflicts.',
						render: (setting) => {
							setting.controlEl.createSpan({
								cls: 'vaultshare-badge',
								text: 'Always enabled',
							});
						},
					},
				],
			},
			{
				type: 'group',
				heading: 'Timers',
				items: [
					{
						name: 'Local edit hold-down (ms)',
						desc: 'Trailing debounce delay before queuing local file modifications.',
						control: {
							type: 'number',
							key: 'localDebounceMs',
							min: 500,
							step: 500,
						},
					},
					{
						name: 'Local edit max wait (ms)',
						desc: 'Maximum wait before syncing continuous typing.',
						control: {
							type: 'number',
							key: 'localMaxWaitMs',
							min: 1000,
							step: 1000,
						},
					},
					{
						name: 'Open file wait limit (ms)',
						desc: 'Longest time opening a file waits for a newer version on Google Drive before showing it. 0 never waits.',
						control: {
							type: 'number',
							key: 'openLockTimeoutMs',
							min: 0,
							max: SETTINGS_LIMITS.maxOpenLockTimeoutMs,
							step: 1000,
						},
					},
					{
						name: 'Quit flush timeout (ms)',
						desc: 'Max time to wait for Drive when quitting Obsidian. 0 skips flushing on quit.',
						control: {
							type: 'number',
							key: 'quitFlushTimeoutMs',
							min: 0,
							max: SETTINGS_LIMITS.maxQuitFlushTimeoutMs,
							step: 1000,
						},
					},
					{
						name: 'Drive active poll interval (ms)',
						desc: 'Polling interval for Google Drive changes while Obsidian is active.',
						control: {
							type: 'number',
							key: 'drivePollActiveMs',
							min: 5000,
							step: 1000,
						},
					},
					{
						name: 'Drive idle poll interval (ms)',
						desc: 'Polling interval for Google Drive changes when idle or recovering offline.',
						control: {
							type: 'number',
							key: 'drivePollIdleMs',
							min: 10000,
							step: 5000,
						},
					},
					{
						name: 'Minimum time between full scans (minutes)',
						desc: 'Shortest time between two automatic full scans, also across restarts; at most the full scan audit interval. A scan you start yourself runs at once.',
						control: {
							type: 'number',
							key: 'fullScanMinSpacingMin',
							min: 1,
							step: 5,
							validate: (value) =>
								fullScanSpacingError(value, this.plugin.settings.fullScanIntervalMin),
						},
					},
					{
						name: 'Full scan audit interval (minutes)',
						desc: 'Interval between periodic full-vault audit scans.',
						control: {
							type: 'number',
							key: 'fullScanIntervalMin',
							min: 5,
							step: 5,
						},
					},
				],
			},
			{
				type: 'group',
				heading: 'Logging',
				items: [
					{
						name: 'Log severity',
						desc: 'Minimum severity retained in the log buffer.',
						control: {
							type: 'dropdown',
							key: 'logMinSeverity',
							options: {
								DEBUG: 'Debug',
								INFO: 'Info',
								WARNING: 'Warning',
								ERROR: 'Error',
							},
						},
					},
					{
						name: 'Log buffer size',
						desc: 'Maximum number of recent log entries kept in memory.',
						control: {
							type: 'number',
							key: 'logHorizon',
							min: SETTINGS_LIMITS.minLogHorizon,
							max: SETTINGS_LIMITS.maxLogHorizon,
							step: 50,
						},
					},
				],
			},
			{
				type: 'group',
				heading: 'Initial synchronization',
				items: [
					{
						name: 'Reset sync history',
						desc: 'Clears all prior sync history, does a fresh initial scan. Does not sign you out or delete files.',
						render: (setting) => {
							let armedReset = false;
							setting.addButton((btn) =>
								btn
									.setButtonText('Reset sync history')
									.setDestructive()
									.onClick(async () => {
										if (!armedReset) {
											armedReset = true;
											btn.setButtonText('Confirm reset');
											return;
										}
										armedReset = false;
										btn.setButtonText('Reset sync history');
										await this.plugin.clearAllState();
									}),
							);
						},
					},
				],
			},
		];
	}

	private async inspectTrashOption(noteEl: HTMLElement): Promise<void> {
		try {
			const raw = await this.app.vault.adapter.read(
				`${this.app.vault.configDir}/app.json`,
			);
			const parsed = JSON.parse(raw) as { trashOption?: unknown };
			if (parsed.trashOption === 'local') {
				noteEl.setText('Obsidian uses local .trash; delete detection is enabled.');
				noteEl.removeClass('vaultshare-warning');
				return;
			}
			noteEl.setText(
				'Warning: Obsidian is set to OS system trash or permanent deletion. Set Deleted files to Move to Obsidian trash for safer cross-device delete detection.',
			);
			noteEl.addClass('vaultshare-warning');
		} catch {
			noteEl.setText(
				'Warning: could not verify app.json trashOption (defaults to OS trash). Move to Obsidian trash is recommended.',
			);
			noteEl.addClass('vaultshare-warning');
		}
	}
}
