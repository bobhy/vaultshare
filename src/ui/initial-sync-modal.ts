/**
 * Modal prompting the user to choose an initial sync policy when a new sync
 * session starts with populated local and Drive folders (or after a manual
 * sync-history reset).
 *
 * @packageDocumentation
 */

import { type App, ButtonComponent, Modal, Notice } from 'obsidian';
import type { GlobalStatusEvent, InitialSyncSummary } from '../settings.generated';
import type { GoWasmBridge } from '../wasm/bridge';

const SUMMARY_POLL_MS = 1000;

export type InitialSyncPolicyChoice = 'merge' | 'preferDrive' | 'preferLocal';

/**
 * Non-destructive setup modal showing qualitative Local/Drive inventory and
 * collecting the user's initial sync policy choice.
 */
export class InitialSyncModal extends Modal {
	private readonly bridge: GoWasmBridge;
	private readonly onConfirmed: (status: GlobalStatusEvent) => void;
	private readonly onClosed: () => void;

	private policy: InitialSyncPolicyChoice = 'merge';
	private preferDriveDelete = false;
	private preferLocalDelete = false;
	private submitting = false;
	private pollTimer: number | null = null;

	private localStatusEl: HTMLElement | null = null;
	private driveStatusEl: HTMLElement | null = null;
	private preferDriveSubEl: HTMLElement | null = null;
	private preferLocalSubEl: HTMLElement | null = null;
	private startBtn: ButtonComponent | null = null;

	/** Creates an initial-sync modal backed by `bridge`. */
	constructor(
		app: App,
		bridge: GoWasmBridge,
		callbacks: {
			onConfirmed: (status: GlobalStatusEvent) => void;
			onClosed?: () => void;
		},
	) {
		super(app);
		this.bridge = bridge;
		this.onConfirmed = callbacks.onConfirmed;
		this.onClosed = callbacks.onClosed ?? (() => undefined);
	}

	/** Renders inventory status placeholders and policy radio options. */
	onOpen(): void {
		const { contentEl } = this;
		contentEl.empty();
		contentEl.addClass('vaultshare-initial-sync-modal');

		contentEl.createEl('h3', { text: 'Initial sync setup' });
		contentEl.createEl('p', {
			cls: 'vaultshare-muted',
			text: 'Choose how VaultShare should initialize sync between this vault and Google Drive.',
		});

		const invCard = contentEl.createDiv({ cls: 'vaultshare-card vaultshare-initial-summary' });
		const localRow = invCard.createDiv({ cls: 'vaultshare-row' });
		localRow.createSpan({ cls: 'vaultshare-card-heading', text: 'Local vault' });
		this.localStatusEl = localRow.createSpan({ cls: 'vaultshare-muted', text: 'Checking…' });

		const driveRow = invCard.createDiv({ cls: 'vaultshare-row' });
		driveRow.createSpan({ cls: 'vaultshare-card-heading', text: 'Google Drive' });
		this.driveStatusEl = driveRow.createSpan({ cls: 'vaultshare-muted', text: 'Scanning…' });

		const optionsEl = contentEl.createDiv({ cls: 'vaultshare-initial-options' });

		this.renderPolicyOption(
			optionsEl,
			'merge',
			'Merge local and Drive',
			'Combine files from both locations using your conflict handling rules.',
			true,
		);

		const driveOpt = this.renderPolicyOption(
			optionsEl,
			'preferDrive',
			'Prefer Drive',
			'Download Drive files and overwrite differing pre-existing local files (identical files match without transfer).',
			false,
		);
		this.preferDriveSubEl = driveOpt.createDiv({ cls: 'vaultshare-initial-suboptions' });
		this.renderDeleteChoice(
			this.preferDriveSubEl,
			'preferDriveDelete',
			'Keep local-only files',
			'Move local-only files to trash',
			false,
			(del) => {
				this.preferDriveDelete = del;
			},
		);

		const localOpt = this.renderPolicyOption(
			optionsEl,
			'preferLocal',
			'Prefer local',
			'Upload local files and overwrite differing pre-existing Drive files (identical files match without transfer).',
			false,
		);
		this.preferLocalSubEl = localOpt.createDiv({ cls: 'vaultshare-initial-suboptions' });
		this.renderDeleteChoice(
			this.preferLocalSubEl,
			'preferLocalDelete',
			'Keep Drive-only files',
			'Move Drive-only files to trash',
			false,
			(del) => {
				this.preferLocalDelete = del;
			},
		);

		this.syncSubOptionVisibility();

		const actionsEl = contentEl.createDiv({ cls: 'vaultshare-initial-actions' });
		new ButtonComponent(actionsEl).setButtonText('Cancel').onClick(() => {
			this.close();
		});
		this.startBtn = new ButtonComponent(actionsEl)
			.setButtonText('Start sync')
			.setCta()
			.onClick(() => {
				void this.submit();
			});

		void this.refreshSummary();
	}

	/** Stops inventory polling and releases modal state. */
	onClose(): void {
		this.stopSummaryPoll();
		this.contentEl.empty();
		this.onClosed();
	}

	private renderPolicyOption(
		parent: HTMLElement,
		value: InitialSyncPolicyChoice,
		label: string,
		desc: string,
		checked: boolean,
	): HTMLElement {
		const card = parent.createDiv({ cls: 'vaultshare-card vaultshare-initial-option' });
		const labelEl = card.createEl('label', { cls: 'vaultshare-initial-radio-label' });
		const input = labelEl.createEl('input', {
			attr: { type: 'radio', name: 'vaultshare-initial-policy', value },
		});
		input.checked = checked;
		input.addEventListener('change', () => {
			if (input.checked) {
				this.policy = value;
				this.syncSubOptionVisibility();
			}
		});
		labelEl.createSpan({ cls: 'vaultshare-card-heading', text: label });
		card.createDiv({ cls: 'vaultshare-muted', text: desc });
		return card;
	}

	private renderDeleteChoice(
		parent: HTMLElement,
		groupName: string,
		keepLabel: string,
		deleteLabel: string,
		initialDelete: boolean,
		onChange: (del: boolean) => void,
	): void {
		for (const item of [
			{ label: keepLabel, del: false },
			{ label: deleteLabel, del: true },
		]) {
			const row = parent.createEl('label', { cls: 'vaultshare-initial-sublabel' });
			const input = row.createEl('input', {
				attr: { type: 'radio', name: groupName },
			});
			input.checked = item.del === initialDelete;
			input.addEventListener('change', () => {
				if (input.checked) {
					onChange(item.del);
				}
			});
			row.createSpan({ text: item.label });
		}
	}

	private syncSubOptionVisibility(): void {
		if (this.preferDriveSubEl) {
			this.preferDriveSubEl.toggleClass('is-hidden', this.policy !== 'preferDrive');
		}
		if (this.preferLocalSubEl) {
			this.preferLocalSubEl.toggleClass('is-hidden', this.policy !== 'preferLocal');
		}
	}

	private async refreshSummary(): Promise<void> {
		try {
			const summary = await this.bridge.getInitialSyncSummary();
			if (!this.localStatusEl || !this.driveStatusEl) {
				return;
			}
			this.applySummary(summary);
			if (summary.driveStatus === 'scanning') {
				this.scheduleSummaryPoll();
			} else {
				this.stopSummaryPoll();
			}
		} catch {
			// Best-effort status hint; Start sync remains available.
		}
	}

	private applySummary(summary: InitialSyncSummary): void {
		this.localStatusEl?.setText(summary.localStatus === 'populated' ? 'Populated' : 'Empty');
		const driveText =
			summary.driveStatus === 'populated'
				? 'Populated'
				: summary.driveStatus === 'notCreated'
					? 'Not created yet'
					: summary.driveStatus === 'empty'
						? 'Empty'
						: 'Scanning…';
		this.driveStatusEl?.setText(driveText);
	}

	private scheduleSummaryPoll(): void {
		if (this.pollTimer !== null) {
			return;
		}
		this.pollTimer = window.setTimeout(() => {
			this.pollTimer = null;
			void this.refreshSummary();
		}, SUMMARY_POLL_MS);
	}

	private stopSummaryPoll(): void {
		if (this.pollTimer !== null) {
			window.clearTimeout(this.pollTimer);
			this.pollTimer = null;
		}
	}

	private async submit(): Promise<void> {
		if (this.submitting) {
			return;
		}
		this.submitting = true;
		this.startBtn?.setDisabled(true);
		this.stopSummaryPoll();

		const deleteUnmatched =
			(this.policy === 'preferDrive' && this.preferDriveDelete) ||
			(this.policy === 'preferLocal' && this.preferLocalDelete);

		try {
			const status = await this.bridge.confirmInitialSync({
				policy: this.policy,
				deleteUnmatched,
			});
			this.onConfirmed(status);
			this.close();
		} catch (err: unknown) {
			const msg = err instanceof Error ? err.message : String(err);
			new Notice(`Failed to start initial sync: ${msg}`, 0);
			this.submitting = false;
			this.startBtn?.setDisabled(false);
		}
	}
}
