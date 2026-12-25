/**
 * Declarative settings tab and re-exported Go-backed settings types for VaultShare.
 *
 * @packageDocumentation
 */

import {
	apiVersion,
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

const VALID_SEVERITIES = new Set(['DEBUG', 'INFO', 'WARNING', 'ERROR']);

interface PositiveBounds {
	def: number;
	min: number;
	max: number;
}

const POSITIVE_TIMER_BOUNDS = {
	minPollIntervalSec: {
		def: DEFAULT_SETTINGS.minPollIntervalSec,
		min: SETTINGS_LIMITS.minPollIntervalSec,
		max: SETTINGS_LIMITS.maxPollIntervalSec,
	},
	maxPollIntervalSec: {
		def: DEFAULT_SETTINGS.maxPollIntervalSec,
		min: SETTINGS_LIMITS.minPollIntervalSec,
		max: SETTINGS_LIMITS.maxPollIntervalSec,
	},
	fullScanIntervalMin: {
		def: DEFAULT_SETTINGS.fullScanIntervalMin,
		min: SETTINGS_LIMITS.minFullScanIntervalMin,
		max: SETTINGS_LIMITS.maxFullScanIntervalMin,
	},
	maxConcurrentWorkers: {
		def: DEFAULT_SETTINGS.maxConcurrentWorkers,
		min: SETTINGS_LIMITS.minConcurrentWorkers,
		max: SETTINGS_LIMITS.maxConcurrentWorkers,
	},
	logHorizon: {
		def: DEFAULT_SETTINGS.logHorizon,
		min: SETTINGS_LIMITS.minLogHorizon,
		max: SETTINGS_LIMITS.maxLogHorizon,
	},
} as const satisfies Record<string, PositiveBounds>;

const ZERO_ALLOWED_TIMEOUT_BOUNDS = {
	openLockTimeoutSec: {
		def: DEFAULT_SETTINGS.openLockTimeoutSec,
		max: SETTINGS_LIMITS.maxOpenLockTimeoutSec,
	},
	quitFlushTimeoutSec: {
		def: DEFAULT_SETTINGS.quitFlushTimeoutSec,
		max: SETTINGS_LIMITS.maxQuitFlushTimeoutSec,
	},
} as const;

type PositiveNumericKey = keyof typeof POSITIVE_TIMER_BOUNDS;
type ZeroAllowedNumericKey = keyof typeof ZERO_ALLOWED_TIMEOUT_BOUNDS;
type DeclarativeControlKey =
	| PositiveNumericKey
	| ZeroAllowedNumericKey
	| 'logMinSeverity';

const DECLARATIVE_CONTROL_KEYS = new Set<string>([
	'maxConcurrentWorkers',
	'minPollIntervalSec',
	'maxPollIntervalSec',
	'logMinSeverity',
	'logHorizon',
]);

function clampPositiveInt(value: unknown, bounds: PositiveBounds): number {
	if (typeof value !== 'number' || !Number.isFinite(value)) {
		return bounds.def;
	}
	const truncated = Math.trunc(value);
	if (truncated <= 0) {
		return bounds.def;
	}
	return Math.min(bounds.max, Math.max(bounds.min, truncated));
}

function clampNonNegativeInt(value: unknown, defVal: number, maxVal: number): number {
	if (typeof value !== 'number' || !Number.isFinite(value)) {
		return defVal;
	}
	const truncated = Math.trunc(value);
	if (truncated < 0) {
		return defVal;
	}
	return Math.min(maxVal, truncated);
}

/**
 * Returns a deeply cloned and bounds-normalized `PluginSettings` object matching
 * Go's `settings.NormalizeSettings` (while preserving `0` as "off" for
 * `openLockTimeoutSec` and `quitFlushTimeoutSec` and defaulting missing keys).
 */
export function normalizePluginSettings(raw?: Partial<PluginSettings> | null): PluginSettings {
	const src = raw && typeof raw === 'object' ? raw : {};
	const rawRecord = src as Record<string, unknown>;
	const rawMaxWorkers =
		src.maxConcurrentWorkers !== undefined
			? src.maxConcurrentWorkers
			: rawRecord.maxPendingRequests;
	const schemaVersion =
		typeof src.schemaVersion === 'number' &&
		Number.isFinite(src.schemaVersion) &&
		Math.trunc(src.schemaVersion) > 0
			? Math.trunc(src.schemaVersion)
			: DEFAULT_SETTINGS.schemaVersion;
	const minPollIntervalSec = clampPositiveInt(
		src.minPollIntervalSec,
		POSITIVE_TIMER_BOUNDS.minPollIntervalSec,
	);
	let maxPollIntervalSec = clampPositiveInt(
		src.maxPollIntervalSec,
		POSITIVE_TIMER_BOUNDS.maxPollIntervalSec,
	);
	if (maxPollIntervalSec < minPollIntervalSec) {
		maxPollIntervalSec = minPollIntervalSec;
	}
	return {
		schemaVersion,
		syncRootFolder:
			typeof src.syncRootFolder === 'string'
				? src.syncRootFolder.trim()
				: DEFAULT_SETTINGS.syncRootFolder,
		syncResolution: normalizeSyncResolutionRules(
			Array.isArray(src.syncResolution) ? src.syncResolution : [],
		),
		minPollIntervalSec,
		maxPollIntervalSec,
		fullScanIntervalMin: clampPositiveInt(
			src.fullScanIntervalMin,
			POSITIVE_TIMER_BOUNDS.fullScanIntervalMin,
		),
		maxConcurrentWorkers: clampPositiveInt(
			rawMaxWorkers,
			POSITIVE_TIMER_BOUNDS.maxConcurrentWorkers,
		),
		logMinSeverity:
			typeof src.logMinSeverity === 'string' && VALID_SEVERITIES.has(src.logMinSeverity)
				? src.logMinSeverity
				: DEFAULT_SETTINGS.logMinSeverity,
		logHorizon: clampPositiveInt(src.logHorizon, POSITIVE_TIMER_BOUNDS.logHorizon),
		openLockTimeoutSec: clampNonNegativeInt(
			src.openLockTimeoutSec,
			ZERO_ALLOWED_TIMEOUT_BOUNDS.openLockTimeoutSec.def,
			ZERO_ALLOWED_TIMEOUT_BOUNDS.openLockTimeoutSec.max,
		),
		quitFlushTimeoutSec: clampNonNegativeInt(
			src.quitFlushTimeoutSec,
			ZERO_ALLOWED_TIMEOUT_BOUNDS.quitFlushTimeoutSec.def,
			ZERO_ALLOWED_TIMEOUT_BOUNDS.quitFlushTimeoutSec.max,
		),
	};
}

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
			middle.length < SETTINGS_LIMITS.maxMiddleResolutions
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
	cfg: Pick<PluginSettings, 'syncResolution'>,
): { mergeText: boolean; fallback: FallbackResolutionOption } {
	const rules = normalizeSyncResolutionRules(cfg.syncResolution);
	const mergeText = rules[0] === 'merge';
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

	/** Reads a declarative setting control value from `this.plugin.settings`. */
	getControlValue(key: string): unknown {
		return this.plugin.settings[key as keyof PluginSettings];
	}

	/**
	 * Validates, persists, and pushes declarative control updates live to Go
	 * via `plugin.saveSettings()`.
	 */
	async setControlValue(key: string, value: unknown): Promise<void> {
		if (!DECLARATIVE_CONTROL_KEYS.has(key)) {
			return;
		}
		const typedKey = key as DeclarativeControlKey;
		let nextValue: unknown;
		if (typedKey === 'logMinSeverity') {
			if (typeof value !== 'string' || !VALID_SEVERITIES.has(value)) {
				return;
			}
			nextValue = value;
		} else {
			const parsed =
				typeof value === 'number'
					? value
					: typeof value === 'string' && value.trim() !== ''
						? Number(value)
						: Number.NaN;
			if (!Number.isFinite(parsed)) {
				return;
			}
			nextValue = parsed;
		}

		const candidate: PluginSettings = {
			...this.plugin.settings,
			[typedKey]: nextValue,
		};
		if (typedKey === 'maxPollIntervalSec') {
			const clampedMax = clampPositiveInt(
				nextValue,
				POSITIVE_TIMER_BOUNDS.maxPollIntervalSec,
			);
			if (clampedMax < this.plugin.settings.minPollIntervalSec) {
				candidate.minPollIntervalSec = clampedMax;
			}
		}
		this.plugin.settings = normalizePluginSettings(candidate);
		await this.plugin.saveSettings();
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
							if (!bridge) {
								return;
							}
							if (this.statusRef) {
								bridge.offref(this.statusRef);
							}
							const ref = bridge.on('globalStatus', (payload) => {
								syncAuthUI(payload);
							});
							this.statusRef = ref;
							return () => {
								bridge.offref(ref);
								if (this.statusRef === ref) {
									this.statusRef = null;
								}
							};
						},
					},
					{
						name: 'Sync root folder',
						desc: 'Folder name under My Drive / VaultShare. Changing this resets the local sync history.',
						render: (setting) => {
							let draft = this.plugin.settings.syncRootFolder;
							let armed = false;
							let applyBtn: ButtonComponent | null = null;
							const disarm = (): void => {
								if (!armed) {
									return;
								}
								armed = false;
								applyBtn?.setButtonText('Apply root').removeDestructive();
							};

							setting.addText((text) =>
								text
									.setPlaceholder(this.app.vault.getName())
									.setValue(draft)
									.onChange((val) => {
										draft = val;
										disarm();
									}),
							);
							setting.addButton((button) => {
								applyBtn = button;
								button.setButtonText('Apply root').onClick(async () => {
									const next = draft.trim();
									if (next === this.plugin.settings.syncRootFolder) {
										disarm();
										new Notice('Sync root folder is unchanged.');
										return;
									}
									if (!armed) {
										armed = true;
										button.setButtonText('Confirm reset');
										button.setDestructive();
										return;
									}
									disarm();
									this.plugin.settings.syncRootFolder = next;
									await this.plugin.saveSettings();
									const paused = this.plugin.getGlobalStatus().paused;
									new Notice(
										'Updated sync root folder and reset local sync history.' +
											(paused ? ' Sync is paused; run Resume sync to continue.' : ''),
										0,
									);
								});
							});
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
						name: 'Max concurrent Drive file workers',
						desc: `Maximum number of files synced with Google Drive in parallel (${SETTINGS_LIMITS.minConcurrentWorkers} to ${SETTINGS_LIMITS.maxConcurrentWorkers}). Up to ${SETTINGS_LIMITS.driveRequestHeadroom} additional HTTP requests may be in flight for background polling and UI actions.`,
						control: {
							type: 'slider',
							key: 'maxConcurrentWorkers',
							min: SETTINGS_LIMITS.minConcurrentWorkers,
							max: SETTINGS_LIMITS.maxConcurrentWorkers,
							step: 1,
						},
					},
				],
			},
			{
				type: 'group',
				heading: 'Conflict resolution',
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
				heading: 'Synchronization',
				items: [
					{
						name: 'Minimum polling interval (seconds)',
						desc: 'Shortest interval between Google Drive change checks across all activity levels.',
						control: {
							type: 'number',
							key: 'minPollIntervalSec',
							min: SETTINGS_LIMITS.minPollIntervalSec,
							max: SETTINGS_LIMITS.maxPollIntervalSec,
							step: 1,
						},
					},
					{
						name: 'Maximum polling interval (seconds)',
						desc: 'Longest interval between Google Drive change checks while Obsidian is active.',
						control: {
							type: 'number',
							key: 'maxPollIntervalSec',
							min: SETTINGS_LIMITS.minPollIntervalSec,
							max: SETTINGS_LIMITS.maxPollIntervalSec,
							step: 1,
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
						name: 'Reset and initialize history from file comparison',
						desc: 'Clears all prior sync history and compares local and Drive files fresh. Does not sign you out or delete files.',
						render: (setting) => {
							let armedReset = false;
							setting.addButton((btn) =>
								btn
									.setButtonText('Reset')
									.setDestructive()
									.onClick(async () => {
										if (!armedReset) {
											armedReset = true;
											btn.setButtonText('Confirm reset');
											return;
										}
										armedReset = false;
										btn.setButtonText('Reset');
										await this.plugin.clearAllState();
									}),
							);
						},
					},
				],
			},
			{
				type: 'group',
				heading: 'About',
				items: [
					{
						name: 'VaultShare version',
						desc: 'Installed version of the VaultShare plugin.',
						render: (setting) => {
							setting.controlEl.createSpan({
								cls: 'vaultshare-version-value',
								text: this.plugin.manifest?.version ?? 'unknown',
							});
						},
					},
					{
						name: 'Obsidian version',
						desc: 'Active Obsidian application version.',
						render: (setting) => {
							setting.controlEl.createSpan({
								cls: 'vaultshare-version-value',
								text: apiVersion,
							});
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
