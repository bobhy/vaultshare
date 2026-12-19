/**
 * Workspace ItemView displaying live sync telemetry, Full Scan progress,
 * priority queue/latency metrics, resolution counters, and control actions.
 *
 * @packageDocumentation
 */

import { ButtonComponent, ItemView, type WorkspaceLeaf } from 'obsidian';
import type VaultSharePlugin from '../main';
import type { SyncStatusSnapshot } from '../settings.generated';

/** Unique Obsidian view type identifier for the VaultShare sync status panel. */
export const VIEW_TYPE_SYNC_STATUS = 'vaultshare-sync-status';

const AUTO_REFRESH_MS = 2000;

type EngineActionMode = 'login' | 'initialSync' | 'resume' | 'pause';

interface StatusDomRefs {
	errorEl: HTMLElement;
	cardsEl: HTMLElement;
	deleteGuardCardEl: HTMLElement;
	deleteGuardDescEl: HTMLElement;
	deleteGuardConfirmBtn: ButtonComponent;
	deleteGuardKeepBtn: ButtonComponent;
	stateBadgeEl: HTMLElement;
	stateActionBtn: ButtonComponent;
	scanProgressEl: HTMLProgressElement;
	scanLabelEl: HTMLElement;
	queueCountsEl: HTMLElement;
	latencyEl: HTMLElement;
	catchUpEl: HTMLElement;
	presenceSummaryEl: HTMLElement;
	presenceCadenceEl: HTMLElement;
	presenceVisibleEl: HTMLElement;
	presenceMismatchEl: HTMLElement;
	presenceRootVersionEl: HTMLElement;
	presenceTableEl: HTMLElement;
	conflictsCountsEl: HTMLElement;
	reconcileBtn: ButtonComponent;
	metricCountEls: Map<string, HTMLElement>;
}

const PEER_MODE_LABELS: Record<string, string> = {
	alone: 'Alone',
	peer: 'Peer active',
	overlap: 'View overlap',
};

function formatPresenceAge(ageSec: number): string {
	const safe = Math.max(0, Math.floor(ageSec));
	if (safe < 60) {
		return `${safe} s ago`;
	}
	if (safe < 3600) {
		const mins = Math.floor(safe / 60);
		const secs = safe % 60;
		return secs > 0 ? `${mins} m ${secs} s ago` : `${mins} m ago`;
	}
	const hrs = Math.floor(safe / 3600);
	const mins = Math.floor((safe % 3600) / 60);
	return mins > 0 ? `${hrs} h ${mins} m ago` : `${hrs} h ago`;
}

const SESSION_COUNTER_LABELS: ReadonlyArray<readonly [string, keyof SyncStatusSnapshot['sessionResolutions']]> = [
	['Merged', 'merged'],
	['Pushed', 'pushed'],
	['Pulled', 'pulled'],
	['Renamed', 'renamed'],
	['Trashed', 'trashed'],
	['Kept newer', 'keptNewer'],
	['Kept older', 'keptOlder'],
	['Kept local', 'keptLocal'],
	['Kept Drive', 'keptDrive'],
	['Manual flagged', 'manualFlagged'],
];

/**
 * Displays live Go Wasm sync status telemetry and control buttons while open.
 */
export class SyncStatusView extends ItemView {
	private readonly plugin: VaultSharePlugin;
	private refs: StatusDomRefs | null = null;
	private engineActionMode: EngineActionMode = 'pause';
	private lastSnapshot: SyncStatusSnapshot | null = null;

	/** Creates a sync status workspace view bound to `plugin`. */
	constructor(leaf: WorkspaceLeaf, plugin: VaultSharePlugin) {
		super(leaf);
		this.plugin = plugin;
	}

	/** Returns the Obsidian view type string. */
	getViewType(): string {
		return VIEW_TYPE_SYNC_STATUS;
	}

	/** Returns the display title rendered in the workspace tab header. */
	getDisplayText(): string {
		return 'VaultShare sync status';
	}

	/** Returns the Lucide icon name rendered on the tab. */
	getIcon(): string {
		return 'activity';
	}

	/** Renders the status view, subscribes to status events, and starts live polling. */
	async onOpen(): Promise<void> {
		const { contentEl } = this;
		contentEl.empty();
		contentEl.addClass('vaultshare-view');
		contentEl.addClass('vaultshare-status-view');

		const header = contentEl.createDiv({ cls: 'vaultshare-view-header' });
		header.createEl('h4', { cls: 'vaultshare-status-title', text: 'Sync status' });

		this.refs = this.mountLayout(contentEl);

		const bridge = this.plugin.getBridge();
		if (bridge) {
			this.registerEvent(
				bridge.on('globalStatus', () => {
					void this.refreshSnapshot();
				}),
			);
		}

		this.registerInterval(
			window.setInterval(() => {
				void this.refreshSnapshot();
			}, AUTO_REFRESH_MS),
		);

		await this.refreshSnapshot();
	}

	/** Clears temporary view DOM references on panel close. */
	onClose(): Promise<void> {
		this.refs = null;
		this.lastSnapshot = null;
		return Promise.resolve();
	}

	private mountLayout(container: HTMLElement): StatusDomRefs {
		const errorEl = container.createDiv({ cls: 'vaultshare-error is-hidden' });
		const cardsEl = container.createDiv({ cls: 'vaultshare-status-body' });

		// Initial sync >20-file deletion confirmation banner (hidden when absent).
		const deleteGuardCardEl = cardsEl.createDiv({ cls: 'vaultshare-card is-hidden' });
		deleteGuardCardEl.createSpan({
			cls: 'vaultshare-card-heading',
			text: 'Initial sync deletion confirmation',
		});
		const deleteGuardDescEl = deleteGuardCardEl.createDiv({ cls: 'vaultshare-warning' });
		const deleteGuardActions = deleteGuardCardEl.createDiv({ cls: 'vaultshare-toolbar' });
		const deleteGuardConfirmBtn = new ButtonComponent(deleteGuardActions)
			.setButtonText('Move files to trash')
			.setDestructive()
			.onClick(() => {
				void this.resolveDeleteGuard(true);
			});
		const deleteGuardKeepBtn = new ButtonComponent(deleteGuardActions)
			.setButtonText('Keep files instead')
			.onClick(() => {
				void this.resolveDeleteGuard(false);
			});

		// Engine state card.
		const stateCard = cardsEl.createDiv({ cls: 'vaultshare-card' });
		const stateRow = stateCard.createDiv({ cls: 'vaultshare-row' });
		const stateBadgeEl = stateRow.createSpan({ cls: 'vaultshare-card-heading', text: 'Loading…' });
		const stateActionBtn = new ButtonComponent(stateRow)
			.setButtonText('Pause')
			.onClick(() => {
				if (this.engineActionMode === 'login') {
					this.plugin.startGoogleLogin();
				} else if (this.engineActionMode === 'initialSync') {
					this.plugin.openInitialSyncModal();
				} else if (this.engineActionMode === 'resume') {
					void this.plugin.resumeSync().then(() => this.refreshSnapshot());
				} else {
					void this.plugin.pauseSync().then(() => this.refreshSnapshot());
				}
			});

		// Full scan card (Scan now button at top right).
		const scanCard = cardsEl.createDiv({ cls: 'vaultshare-card' });
		const scanHeader = scanCard.createDiv({ cls: 'vaultshare-row' });
		scanHeader.createSpan({ cls: 'vaultshare-card-heading', text: 'Full scan' });
		new ButtonComponent(scanHeader)
			.setButtonText('Scan now')
			.onClick(() => {
				void this.plugin.startFullScan().then(() => this.refreshSnapshot());
			});
		const scanProgressEl = scanCard.createEl('progress');
		scanProgressEl.max = 100;
		scanProgressEl.value = 0;
		const scanLabelEl = scanCard.createDiv({ cls: 'vaultshare-muted', text: 'Idle' });

		// Queues and latency card (Flush and sync now button at top right).
		const queueCard = cardsEl.createDiv({ cls: 'vaultshare-card' });
		const queueHeader = queueCard.createDiv({ cls: 'vaultshare-row' });
		queueHeader.createSpan({ cls: 'vaultshare-card-heading', text: 'Queues and latency' });
		new ButtonComponent(queueHeader)
			.setButtonText('Flush and sync now')
			.setCta()
			.onClick(() => {
				void this.plugin.syncChanges().then(() => this.refreshSnapshot());
			});
		const queueCountsEl = queueCard.createDiv({ cls: 'vaultshare-status-primary' });
		const latencyEl = queueCard.createDiv({ cls: 'vaultshare-muted' });
		const catchUpEl = queueCard.createDiv({ cls: 'vaultshare-muted' });

		// Presence card (decomposed: local judgement + Drive presence table).
		const presenceCard = cardsEl.createDiv({ cls: 'vaultshare-card' });
		presenceCard.createSpan({ cls: 'vaultshare-card-heading', text: 'Presence' });

		const localSection = presenceCard.createDiv({ cls: 'vaultshare-presence-section' });
		localSection.createDiv({ cls: 'vaultshare-presence-subheading', text: 'Local judgement' });
		const presenceSummaryEl = localSection.createDiv({ cls: 'vaultshare-status-primary' });
		const presenceCadenceEl = localSection.createDiv({ cls: 'vaultshare-muted' });
		const presenceVisibleEl = localSection.createDiv({ cls: 'vaultshare-muted' });
		const presenceMismatchEl = localSection.createDiv({
			cls: 'vaultshare-warning vaultshare-presence-mismatch is-hidden',
			text: 'Locally active, but this device is absent or expired in the Drive presence table.',
		});

		const tableSection = presenceCard.createDiv({ cls: 'vaultshare-presence-section' });
		const tableHeader = tableSection.createDiv({ cls: 'vaultshare-row' });
		tableHeader.createDiv({ cls: 'vaultshare-presence-subheading', text: 'Drive presence table' });
		const presenceRootVersionEl = tableHeader.createSpan({ cls: 'vaultshare-muted' });
		const presenceTableEl = tableSection.createDiv({ cls: 'vaultshare-presence-table' });

		// Conflicts card (Reconcile button at top right when conflicts > 0).
		const confCard = cardsEl.createDiv({ cls: 'vaultshare-card' });
		const confHeader = confCard.createDiv({ cls: 'vaultshare-row' });
		confHeader.createSpan({ cls: 'vaultshare-card-heading', text: 'Conflicts' });
		const reconcileBtn = new ButtonComponent(confHeader)
			.setButtonText('Reconcile')
			.setCta()
			.onClick(() => {
				void this.plugin.openReconcileView();
			});
		reconcileBtn.buttonEl.addClass('is-hidden');
		const conflictsCountsEl = confCard.createDiv({ cls: 'vaultshare-status-primary' });

		// Session resolution counters card.
		const resCard = cardsEl.createDiv({ cls: 'vaultshare-card' });
		resCard.createSpan({ cls: 'vaultshare-card-heading', text: 'Session resolutions' });
		const grid = resCard.createDiv({ cls: 'vaultshare-metrics-grid' });
		const metricCountEls = new Map<string, HTMLElement>();
		for (const [label, key] of SESSION_COUNTER_LABELS) {
			const cell = grid.createDiv({ cls: 'vaultshare-metric-cell' });
			cell.createSpan({ cls: 'vaultshare-muted', text: label });
			const valEl = cell.createSpan({ cls: 'vaultshare-status-primary', text: '0' });
			metricCountEls.set(key, valEl);
		}

		return {
			errorEl,
			cardsEl,
			deleteGuardCardEl,
			deleteGuardDescEl,
			deleteGuardConfirmBtn,
			deleteGuardKeepBtn,
			stateBadgeEl,
			stateActionBtn,
			scanProgressEl,
			scanLabelEl,
			queueCountsEl,
			latencyEl,
			catchUpEl,
			presenceSummaryEl,
			presenceCadenceEl,
			presenceVisibleEl,
			presenceMismatchEl,
			presenceRootVersionEl,
			presenceTableEl,
			conflictsCountsEl,
			reconcileBtn,
			metricCountEls,
		};
	}

	private async resolveDeleteGuard(confirmDelete: boolean): Promise<void> {
		const bridge = this.plugin.getBridge();
		if (!bridge) {
			return;
		}
		this.refs?.deleteGuardConfirmBtn.setDisabled(true);
		this.refs?.deleteGuardKeepBtn.setDisabled(true);
		try {
			await bridge.resolveInitialDeleteGuard(confirmDelete);
			await this.refreshSnapshot();
		} finally {
			this.refs?.deleteGuardConfirmBtn.setDisabled(false);
			this.refs?.deleteGuardKeepBtn.setDisabled(false);
		}
	}

	private async refreshSnapshot(): Promise<void> {
		const bridge = this.plugin.getBridge();
		if (!bridge || !this.refs) {
			return;
		}
		try {
			this.lastSnapshot = await bridge.getStatusSnapshot();
			this.updateLayout();
		} catch (err: unknown) {
			if (!this.refs) {
				return;
			}
			const msg = err instanceof Error ? err.message : String(err);
			this.refs.errorEl.setText(`Failed to load status: ${msg}`);
			this.refs.errorEl.removeClass('is-hidden');
			this.refs.cardsEl.addClass('is-hidden');
		}
	}

	private updateLayout(): void {
		if (!this.refs || !this.lastSnapshot) {
			return;
		}
		const r = this.refs;
		const snap = this.lastSnapshot;
		r.errorEl.addClass('is-hidden');
		r.cardsEl.removeClass('is-hidden');

		// Initial sync >20-file deletion confirmation banner.
		if (snap.pendingInitialDeletes) {
			const sideLabel = snap.pendingInitialDeletes.side === 'local' ? 'local' : 'Google Drive';
			r.deleteGuardCardEl.removeClass('is-hidden');
			r.deleteGuardDescEl.setText(
				`${snap.pendingInitialDeletes.count} unmatched ${sideLabel} files would be moved to trash by your initial sync choice.`,
			);
			r.deleteGuardConfirmBtn.setButtonText(
				`Move ${snap.pendingInitialDeletes.count} files to trash`,
			);
		} else {
			r.deleteGuardCardEl.addClass('is-hidden');
		}

		// Engine state & primary button.
		if (snap.needsLogin) {
			this.engineActionMode = 'login';
			r.stateBadgeEl.setText('Authorization required');
			r.stateActionBtn.setButtonText('Log in').setCta();
		} else if (snap.awaitingInitialSync) {
			this.engineActionMode = 'initialSync';
			r.stateBadgeEl.setText('Initial sync setup required');
			r.stateActionBtn.setButtonText('Choose initial sync').setCta();
		} else if (snap.paused) {
			this.engineActionMode = 'resume';
			r.stateBadgeEl.setText('Paused');
			r.stateActionBtn.setButtonText('Resume').setCta();
		} else {
			this.engineActionMode = 'pause';
			r.stateBadgeEl.setText('Running');
			r.stateActionBtn.setButtonText('Pause').removeCta();
		}

		// Full scan progress.
		const pct =
			snap.fullScan.total > 0
				? Math.min(100, Math.round((snap.fullScan.scanned / snap.fullScan.total) * 100))
				: 0;
		r.scanProgressEl.value = snap.fullScan.active ? pct : 0;
		const scanLabel = snap.fullScan.active
			? `${snap.fullScan.scanned} / ${snap.fullScan.total} (${snap.fullScan.filesPerSec.toFixed(1)} files/s)`
			: snap.fullScan.scanned > 0
				? `Idle — last scan checked ${snap.fullScan.scanned} files (${snap.fullScan.filesPerSec.toFixed(1)} files/s)`
				: 'Idle';
		r.scanLabelEl.setText(scanLabel);

		// Queues & latency.
		r.queueCountsEl.setText(
			`High: ${snap.queued.high} • Bulk: ${snap.queued.bulk} • In flight: ${snap.inFlight}`,
		);
		r.latencyEl.setText(`High-priority latency EWMA: ${snap.highPriLatencyMs.ewma.toFixed(1)} ms`);
		r.latencyEl.setAttribute(
			'title',
			`Last: ${snap.highPriLatencyMs.last.toFixed(1)} ms • Max: ${snap.highPriLatencyMs.max.toFixed(1)} ms`,
		);

		// Startup catch-up: local changes diff plus the first Drive changes drain,
		// during which nothing else syncs.
		const cu = snap.startupCatchUp;
		r.catchUpEl.setText(
			cu.running
				? 'Startup catch-up: running…'
				: cu.maxMs === 0
					? 'Startup catch-up: not run yet'
					: `Startup catch-up: ${(cu.lastMs / 1000).toFixed(1)} s (longest ${(cu.maxMs / 1000).toFixed(1)} s)`,
		);

		// Presence (local judgement + Drive presence table).
		const p = snap.presence;
		const localStateLabel = p.localActive ? 'Active' : 'Inactive';
		const peerModeLabel = PEER_MODE_LABELS[p.peerMode] ?? p.peerMode;
		r.presenceSummaryEl.setText(`Local: ${localStateLabel} • Peers: ${peerModeLabel}`);
		const pollText = p.pollIntervalSec > 0 ? `${p.pollIntervalSec} s` : 'Off';
		r.presenceCadenceEl.setText(
			`Drive poll: ${pollText} • Local publish: ${p.quietDelaySec} s quiet / ${p.streamCapSec} s max`,
		);
		r.presenceVisibleEl.setText(
			p.visiblePaths.length > 0
				? `Visible views: ${p.visiblePaths.join(', ')}`
				: 'Visible views: none',
		);
		r.presenceMismatchEl.toggleClass('is-hidden', !(p.localActive && !p.selfPresentOnDrive));

		r.presenceRootVersionEl.setText(`Root version: ${p.rootVersion}`);
		r.presenceTableEl.empty();
		if (p.entries.length === 0) {
			r.presenceTableEl.createDiv({
				cls: 'vaultshare-muted',
				text: 'No devices recorded on Drive.',
			});
		} else {
			for (const entry of p.entries) {
				const row = r.presenceTableEl.createDiv({ cls: 'vaultshare-presence-row' });
				const rowHeader = row.createDiv({ cls: 'vaultshare-presence-row-header' });
				rowHeader.createSpan({ cls: 'vaultshare-presence-key', text: entry.clientKey });
				if (entry.isSelf) {
					rowHeader.createSpan({ cls: 'vaultshare-badge', text: '(this device)' });
				}
				rowHeader.createSpan({
					cls: `vaultshare-badge ${entry.fresh ? 'vaultshare-presence-fresh' : 'vaultshare-presence-expired'}`,
					text: entry.fresh ? 'Fresh' : 'Expired',
				});
				rowHeader.createSpan({
					cls: 'vaultshare-muted',
					text: formatPresenceAge(entry.ageSec),
				});
				row.createDiv({
					cls: 'vaultshare-muted vaultshare-presence-views',
					text: entry.views.length > 0 ? entry.views.join(', ') : 'No open views',
				});
			}
		}

		// Conflicts.
		r.conflictsCountsEl.setText(
			`Markers: ${snap.conflicts.markers} • Versions: ${snap.conflicts.versions} • Missing: ${snap.conflicts.missing}`,
		);
		if (snap.conflicts.total > 0) {
			r.reconcileBtn.setButtonText(`Reconcile (${snap.conflicts.total})`);
			r.reconcileBtn.buttonEl.removeClass('is-hidden');
		} else {
			r.reconcileBtn.buttonEl.addClass('is-hidden');
		}

		// Session resolution counters.
		for (const [, key] of SESSION_COUNTER_LABELS) {
			r.metricCountEls.get(key)?.setText(String(snap.sessionResolutions[key]));
		}
	}
}
