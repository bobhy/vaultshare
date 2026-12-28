/**
 * Workspace ItemView displaying live-streamed and buffered VaultShare sync logs
 * with severity filtering, pause/resume toggle, and log buffer clear.
 *
 * @packageDocumentation
 */

import { ButtonComponent, DropdownComponent, ItemView, Notice, type WorkspaceLeaf } from 'obsidian';
import type VaultSharePlugin from '../main';
import type { LogEntry } from '../settings.generated';

/** Unique Obsidian view type identifier for the VaultShare sync log panel. */
export const VIEW_TYPE_LOG_VIEW = 'vaultshare-log-view';

const DEFAULT_LOG_HORIZON = 500;
const VALID_SEVERITIES = new Set(['DEBUG', 'INFO', 'WARNING', 'ERROR']);
const streamRefCounts = new WeakMap<object, number>();

/** Severity level rank helper matching Go's `severityRank` semantics. */
export function severityRank(sev: string): number {
	switch (sev) {
		case 'DEBUG':
			return 0;
		case 'INFO':
			return 1;
		case 'WARNING':
			return 2;
		case 'ERROR':
			return 3;
		default:
			return 1;
	}
}

/**
 * Formats a `LogEntry` into a single-line message, joining non-empty details
 * with `": "` and collapsing embedded newlines into spaces.
 */
export function formatLogMessage(entry: LogEntry): string {
	const msg = entry.message.replace(/\s+/g, ' ').trim();
	const detail = entry.detail ? entry.detail.replace(/\s+/g, ' ').trim() : '';
	return detail ? `${msg}: ${detail}` : msg;
}

/** Formats a full single-line log record (`HH:MM:SS SEVERITY message: detail`) for clipboard copy. */
export function formatLogLine(entry: LogEntry): string {
	const ts = new Date(entry.timestampMs).toLocaleTimeString();
	return `${ts} ${entry.severity} ${formatLogMessage(entry)}`;
}

/**
 * Displays structured sync engine logs fetched from Go's ring buffer and pushed
 * live while open.
 */
export class LogView extends ItemView {
	private readonly plugin: VaultSharePlugin;
	private listEl: HTMLElement | null = null;
	private emptyEl: HTMLElement | null = null;
	private pauseBtn: ButtonComponent | null = null;
	private minSeverity = 'INFO';
	private entries: LogEntry[] = [];
	private rowByEntry = new WeakMap<LogEntry, HTMLElement>();
	private paused = false;
	private streamConnected = false;
	private connecting = false;
	private hasStreamRef = false;

	/** Creates a sync log workspace view bound to `plugin`. */
	constructor(leaf: WorkspaceLeaf, plugin: VaultSharePlugin) {
		super(leaf);
		this.plugin = plugin;
	}

	/** Returns the Obsidian view type string. */
	getViewType(): string {
		return VIEW_TYPE_LOG_VIEW;
	}

	/** Returns the display title rendered in the workspace tab header. */
	getDisplayText(): string {
		return 'VaultShare sync log';
	}

	/** Returns the Lucide icon name rendered on the tab. */
	getIcon(): string {
		return 'scroll-text';
	}

	/** Hydrates the Go log ring buffer and enables live log streaming while open. */
	async onOpen(): Promise<void> {
		const { contentEl } = this;
		contentEl.empty();
		contentEl.addClass('vaultshare-view');

		const configuredSeverity = this.plugin.settings?.logMinSeverity;
		this.minSeverity =
			typeof configuredSeverity === 'string' && VALID_SEVERITIES.has(configuredSeverity)
				? configuredSeverity
				: 'INFO';

		const header = contentEl.createDiv({ cls: 'vaultshare-view-header' });
		header.createEl('h4', { text: 'Sync log' });

		const toolbar = header.createDiv({ cls: 'vaultshare-toolbar' });
		new DropdownComponent(toolbar)
			.addOptions({
				DEBUG: 'Debug',
				INFO: 'Info',
				WARNING: 'Warning',
				ERROR: 'Error',
			})
			.setValue(this.minSeverity)
			.onChange((val) => {
				this.minSeverity = val;
				this.renderEntries();
			});

		this.pauseBtn = new ButtonComponent(toolbar)
			.setButtonText('Pause')
			.onClick(() => {
				if (this.paused) {
					void this.plugin.resumeSync();
				} else {
					void this.plugin.pauseSync();
				}
			});

		new ButtonComponent(toolbar)
			.setButtonText('Copy')
			.onClick(async () => {
				const filtered = this.filteredEntries();
				const text = filtered.reverse().map((e) => formatLogLine(e)).join('\n');
				if (!text) {
					new Notice('No log entries to copy.');
					return;
				}
				try {
					await navigator.clipboard.writeText(text);
					new Notice(`Copied ${filtered.length} log line(s) to clipboard.`);
				} catch (err: unknown) {
					const msg = err instanceof Error ? err.message : String(err);
					new Notice(`Failed to copy logs: ${msg}`, 0);
				}
			});

		new ButtonComponent(toolbar)
			.setButtonText('Clear')
			.onClick(() => {
				this.entries = [];
				this.rowByEntry = new WeakMap<LogEntry, HTMLElement>();
				this.renderEntries();
			});

		this.listEl = contentEl.createDiv({ cls: 'vaultshare-log-list' });
		this.emptyEl = null;
		this.streamConnected = false;
		this.connecting = false;
		this.hasStreamRef = false;

		const bridge = this.plugin.getBridge();
		if (!bridge) {
			this.listEl.createDiv({ cls: 'vaultshare-muted', text: 'Engine not started yet.' });
			return;
		}

		this.registerEvent(
			bridge.on('logEntry', (entry) => {
				this.appendLiveEntry(entry);
			}),
		);
		this.registerEvent(
			bridge.on('globalStatus', (ev) => {
				this.paused = ev.paused;
				this.pauseBtn?.setButtonText(this.paused ? 'Resume' : 'Pause');
				if (!this.streamConnected) {
					void this.connectToStream();
				}
			}),
		);

		await this.connectToStream();
	}

	/** Disables live log streaming from Go when the panel closes. */
	async onClose(): Promise<void> {
		this.listEl = null;
		this.emptyEl = null;
		this.pauseBtn = null;
		this.streamConnected = false;
		this.connecting = false;
		const bridge = this.plugin.getBridge();
		await this.releaseStreamRef(bridge, this.plugin.isEngineStarted());
	}

	private getHorizon(): number {
		const raw = this.plugin.settings?.logHorizon;
		if (typeof raw === 'number' && Number.isFinite(raw) && raw > 0) {
			return Math.trunc(raw);
		}
		return DEFAULT_LOG_HORIZON;
	}

	private acquireStreamRef(bridge: object): boolean {
		if (this.hasStreamRef) {
			return false;
		}
		const prev = streamRefCounts.get(bridge) ?? 0;
		streamRefCounts.set(bridge, prev + 1);
		this.hasStreamRef = true;
		return prev === 0;
	}

	private async releaseStreamRef(
		bridge: ReturnType<VaultSharePlugin['getBridge']>,
		disableIfZero: boolean,
	): Promise<void> {
		if (!this.hasStreamRef || !bridge) {
			this.hasStreamRef = false;
			return;
		}
		this.hasStreamRef = false;
		const prev = streamRefCounts.get(bridge) ?? 0;
		const next = Math.max(0, prev - 1);
		if (next === 0) {
			streamRefCounts.delete(bridge);
			if (disableIfZero) {
				try {
					await bridge.setLogStream(false);
				} catch {
					// Bridge may already be unloading.
				}
			}
		} else {
			streamRefCounts.set(bridge, next);
		}
	}

	private async connectToStream(): Promise<void> {
		if (this.streamConnected || this.connecting || !this.listEl) {
			return;
		}
		const bridge = this.plugin.getBridge();
		if (!bridge || !this.plugin.isEngineStarted()) {
			this.listEl.empty();
			this.emptyEl = this.listEl.createDiv({
				cls: 'vaultshare-muted',
				text: 'Waiting for sync engine to start...',
			});
			return;
		}

		this.connecting = true;
		let acquiredHere = false;
		try {
			const [snap, initial] = await Promise.all([
				bridge.getStatusSnapshot(),
				bridge.getLogs('DEBUG'),
			]);
			if (!this.listEl) {
				return;
			}
			this.paused = snap.paused;
			this.pauseBtn?.setButtonText(this.paused ? 'Resume' : 'Pause');
			const horizon = this.getHorizon();
			this.entries =
				initial.length > horizon
					? initial.slice(initial.length - horizon)
					: initial;
			this.renderEntries();

			const shouldEnable = this.acquireStreamRef(bridge);
			acquiredHere = true;
			if (shouldEnable) {
				await bridge.setLogStream(true);
			}
			if (!this.listEl) {
				await this.releaseStreamRef(bridge, this.plugin.isEngineStarted());
				return;
			}
			this.streamConnected = true;
		} catch (err: unknown) {
			if (acquiredHere) {
				await this.releaseStreamRef(bridge, false);
			}
			if (this.listEl) {
				this.listEl.empty();
				this.emptyEl = null;
				const msg = err instanceof Error ? err.message : String(err);
				this.listEl.createDiv({ cls: 'vaultshare-error', text: `Failed to load logs: ${msg}` });
			}
		} finally {
			this.connecting = false;
		}
	}

	private filteredEntries(): LogEntry[] {
		const minRank = severityRank(this.minSeverity);
		return this.entries.filter((e) => severityRank(e.severity) >= minRank);
	}

	private appendLiveEntry(entry: LogEntry): void {
		this.entries.push(entry);
		const horizon = this.getHorizon();
		while (this.entries.length > horizon) {
			const oldest = this.entries.shift()!;
			const oldRow = this.rowByEntry.get(oldest);
			if (oldRow) {
				oldRow.remove();
				this.rowByEntry.delete(oldest);
			}
		}
		if (!this.listEl) {
			return;
		}
		if (severityRank(entry.severity) >= severityRank(this.minSeverity)) {
			if (this.emptyEl) {
				this.emptyEl.remove();
				this.emptyEl = null;
			}
			const row = this.createRowElement(entry);
			if (this.listEl.firstChild && this.listEl.firstChild !== row) {
				this.listEl.insertBefore(row, this.listEl.firstChild);
			}
		} else if (this.listEl.childElementCount === 0 && !this.emptyEl) {
			this.emptyEl = this.listEl.createDiv({
				cls: 'vaultshare-muted',
				text: 'No matching log entries.',
			});
		}
	}

	private renderEntries(): void {
		if (!this.listEl) {
			return;
		}
		this.listEl.empty();
		this.emptyEl = null;
		this.rowByEntry = new WeakMap<LogEntry, HTMLElement>();
		const filtered = this.filteredEntries();
		if (filtered.length === 0) {
			this.emptyEl = this.listEl.createDiv({
				cls: 'vaultshare-muted',
				text: 'No matching log entries.',
			});
			return;
		}

		for (let i = filtered.length - 1; i >= 0; i--) {
			const entry = filtered[i];
			if (entry) {
				this.createRowElement(entry);
			}
		}
	}

	private createRowElement(e: LogEntry): HTMLElement {
		const row = this.listEl!.createDiv({
			cls: `vaultshare-log-row sev-${e.severity.toLowerCase()}`,
		});
		const ts = new Date(e.timestampMs).toLocaleTimeString();
		const msg = e.message.replace(/\s+/g, ' ').trim();
		const detail = e.detail ? e.detail.replace(/\s+/g, ' ').trim() : '';
		row.createSpan({ cls: 'vaultshare-log-time', text: ts });
		row.createSpan({ cls: 'vaultshare-log-sev', text: e.severity });
		row.createSpan({
			cls: 'vaultshare-log-msg',
			text: detail ? `${msg}: ` : msg,
		});
		if (detail) {
			row.createSpan({ cls: 'vaultshare-log-detail', text: detail });
		}
		row.setAttribute('title', formatLogMessage(e));
		this.rowByEntry.set(e, row);
		return row;
	}
}
