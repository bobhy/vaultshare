/**
 * Persistent global status indicator (desktop status bar item and mobile ribbon)
 * displaying engine state (`running`, `paused`, `needsLogin`), unresolved
 * conflict count, and pending Drive work: how many files still have
 * event-driven work (not Full Scan) to do. No pending work means it is safe to
 * close Obsidian; clicking the pending-work part runs "Sync changes".
 *
 * @packageDocumentation
 */

import { Platform, type Plugin, setIcon } from 'obsidian';
import type { GlobalStatusEvent } from '../settings.generated';

/** Navigation callbacks triggered when clicking the global status indicator parts. */
export interface GlobalIndicatorCallbacks {
	/** Opens or focuses the Sync status view (engine icon, normally). */
	onOpenStatus: () => void;
	/** Opens the plugin settings to sign in (engine icon while signed out). */
	onOpenSettings: () => void;
	/** Opens the Initial Sync setup modal when awaitingInitialSync is true. */
	onOpenInitialSync: () => void;
	/** Opens Reconcile conflicts (conflict badge). */
	onOpenReconcile: () => void;
	/** Runs "Sync changes" (the Sync button). */
	onFlush: () => void;
}

/** The status assumed until the engine reports one. */
export const INITIAL_GLOBAL_STATUS: Readonly<GlobalStatusEvent> = {
	paused: false,
	needsLogin: true,
	awaitingInitialSync: false,
	conflictsTotal: 0,
	pendingWork: 0,
	catchingUp: false,
	fullScanActive: false,
};

/**
 * Renders the three-part VaultShare global status indicator on desktop and mirrors
 * status + conflict notifications on mobile where the status bar is hidden.
 */
export class GlobalStatusIndicator {
	private readonly callbacks: GlobalIndicatorCallbacks;
	private statusBtnEl: HTMLElement | null = null;
	private conflictBadgeEl: HTMLElement | null = null;
	private mobileRibbonEl: HTMLElement | null = null;
	private mobilePendingRibbonEl: HTMLElement | null = null;
	private mobilePillEl: HTMLElement | null = null;
	private mobileBannerSlotEl: HTMLElement | null = null;
	private pendingEl: HTMLElement | null = null;
	private currentState: GlobalStatusEvent = { ...INITIAL_GLOBAL_STATUS };

	/** Mounts desktop status bar item or mobile floating pill + ribbon actions on the given plugin. */
	constructor(plugin: Plugin, callbacks: GlobalIndicatorCallbacks) {
		this.callbacks = callbacks;

		if (Platform.isMobile) {
			this.mobilePendingRibbonEl = plugin.addRibbonIcon(PENDING_ICON, 'Sync', () => {
				if (this.currentState.awaitingInitialSync) {
					this.callbacks.onOpenInitialSync();
				} else {
					this.callbacks.onFlush();
				}
			});
			this.mobilePendingRibbonEl.addClass('vaultshare-pending');
			this.mobileRibbonEl = plugin.addRibbonIcon(
				'cloud-off',
				'VaultShare status',
				() => {
					if (this.currentState.needsLogin) {
						this.callbacks.onOpenSettings();
					} else if (this.currentState.awaitingInitialSync) {
						this.callbacks.onOpenInitialSync();
					} else if (this.currentState.conflictsTotal > 0) {
						this.callbacks.onOpenReconcile();
					} else {
						this.callbacks.onOpenStatus();
					}
				},
			);
			const hostEl =
				(typeof activeDocument !== 'undefined' ? activeDocument.body : null) ??
				plugin.app?.workspace?.containerEl;
			if (hostEl) {
				const pill = hostEl.createDiv({ cls: 'vaultshare-status-bar vaultshare-mobile-pill' });
				this.mobilePillEl = pill;
				this.mountButtons(plugin, pill);
				this.mobileBannerSlotEl = pill.createDiv({ cls: 'vaultshare-mobile-pill-banner is-hidden' });
				plugin.register(() => {
					this.mobilePillEl = null;
					this.mobileBannerSlotEl = null;
					pill.remove();
				});
			}
		} else {
			const root = plugin.addStatusBarItem();
			root.addClass('vaultshare-status-bar');
			this.mountButtons(plugin, root);
		}

		this.update(this.currentState);
	}

	private mountButtons(plugin: Plugin, root: HTMLElement): void {
		this.statusBtnEl = root.createEl('button', {
			cls: 'vaultshare-status-btn clickable-icon',
			attr: { 'aria-label': 'VaultShare sync status' },
		});
		plugin.registerDomEvent(this.statusBtnEl, 'click', () => {
			if (this.currentState.needsLogin) {
				this.callbacks.onOpenSettings();
			} else if (this.currentState.awaitingInitialSync) {
				this.callbacks.onOpenInitialSync();
			} else {
				this.callbacks.onOpenStatus();
			}
		});

		this.pendingEl = root.createEl('button', {
			cls: 'vaultshare-pending clickable-icon',
			attr: { 'aria-label': 'Sync' },
		});
		plugin.registerDomEvent(this.pendingEl, 'click', () => {
			if (this.currentState.awaitingInitialSync) {
				this.callbacks.onOpenInitialSync();
			} else {
				this.callbacks.onFlush();
			}
		});

		this.conflictBadgeEl = root.createEl('button', {
			cls: 'vaultshare-conflict-pill',
			attr: { 'aria-label': 'Reconcile conflicts' },
		});
		plugin.registerDomEvent(this.conflictBadgeEl, 'click', () => {
			this.callbacks.onOpenReconcile();
		});
	}

	/**
	 * Shows conflict-region resolution controls inside the mobile floating pill
	 * (replacing the normal status buttons) when `bannerDom` is non-null, or
	 * restores the normal pill buttons when `bannerDom` is `null`.
	 * Returns `true` if the banner was mounted on mobile, `false` on desktop.
	 */
	setConflictBanner(bannerDom: HTMLElement | null): boolean {
		if (!this.mobilePillEl || !this.mobileBannerSlotEl) {
			return false;
		}
		this.mobileBannerSlotEl.empty();
		if (bannerDom) {
			this.mobileBannerSlotEl.appendChild(bannerDom);
			this.mobileBannerSlotEl.removeClass('is-hidden');
			this.mobilePillEl.addClass('has-conflict-banner');
			return true;
		}
		this.mobileBannerSlotEl.addClass('is-hidden');
		this.mobilePillEl.removeClass('has-conflict-banner');
		return true;
	}

	/** Updates indicator icons, tooltips, and conflict pill visibility from `GlobalStatusEvent`. */
	update(ev: GlobalStatusEvent): void {
		this.currentState = ev;
		const { iconName, label, cls, scanning } = describeEngineStatus(ev);

		if (this.statusBtnEl) {
			this.statusBtnEl.empty();
			setIcon(this.statusBtnEl, iconName);
			if (scanning) {
				this.statusBtnEl.createSpan({ cls: 'vaultshare-scan-label', text: 'Scan' });
			}
			this.statusBtnEl.setAttribute('aria-label', label);
			this.statusBtnEl.setAttribute('title', label);
			this.statusBtnEl.classList.remove('is-paused', 'is-needs-login', 'is-running', 'is-scanning');
			this.statusBtnEl.addClass(cls);
			if (scanning) {
				this.statusBtnEl.addClass('is-scanning');
			}
		}

		const pending = describePendingWork(ev);
		if (this.pendingEl) {
			this.pendingEl.empty();
			setIcon(this.pendingEl, PENDING_ICON);
			this.pendingEl.createSpan({ cls: 'vaultshare-pending-label', text: 'Sync' });
			if (pending.badge) {
				this.pendingEl.createSpan({ cls: 'vaultshare-pending-count', text: pending.badge });
			}
			this.pendingEl.setAttribute('aria-label', pending.label);
			this.pendingEl.setAttribute('title', pending.label);
		}

		if (this.mobilePendingRibbonEl) {
			this.mobilePendingRibbonEl.empty();
			setIcon(this.mobilePendingRibbonEl, PENDING_ICON);
			const ribbonTooltip = ev.pendingWork > 0 ? `Sync (${ev.pendingWork} pending)` : 'Sync';
			this.mobilePendingRibbonEl.setAttribute('aria-label', ribbonTooltip);
			this.mobilePendingRibbonEl.setAttribute('title', ribbonTooltip);
		}

		if (this.conflictBadgeEl) {
			if (ev.conflictsTotal > 0) {
				this.conflictBadgeEl.removeClass('is-hidden');
				this.conflictBadgeEl.setText(`⚠ ${ev.conflictsTotal}`);
				this.conflictBadgeEl.setAttribute(
					'title',
					`${ev.conflictsTotal} file conflict(s) require resolution`,
				);
			} else {
				this.conflictBadgeEl.addClass('is-hidden');
			}
		}

		if (this.mobileRibbonEl) {
			const showConflictIcon =
				!ev.needsLogin && !ev.awaitingInitialSync && ev.conflictsTotal > 0;
			const ribbonLabel = showConflictIcon
				? `${label} — ${ev.conflictsTotal} conflict(s)`
				: label;
			setIcon(this.mobileRibbonEl, showConflictIcon ? 'alert-triangle' : iconName);
			this.mobileRibbonEl.setAttribute('aria-label', ribbonLabel);
		}
	}
}

/** Icon of the pending-work part. */
const PENDING_ICON = 'cloud-upload';

/**
 * How the pending-work part shows `ev`: active with a count while files have
 * pending work or the startup catch-up runs, idle otherwise.
 *
 * @internal Exported for tests.
 */
export function describePendingWork(ev: GlobalStatusEvent): {
	active: boolean;
	badge: string;
	label: string;
} {
	if (ev.awaitingInitialSync) {
		return {
			active: true,
			badge: '',
			label: 'Initial sync setup required. Click to choose policy.',
		};
	}
	if (ev.pendingWork > 0) {
		const files = ev.pendingWork === 1 ? '1 file' : `${ev.pendingWork} files`;
		return {
			active: true,
			badge: String(ev.pendingWork),
			label: `${files} waiting to sync with Google Drive. Click to sync now.`,
		};
	}
	if (ev.catchingUp) {
		return {
			active: true,
			badge: '',
			label: 'Catching up with Google Drive. Click to sync now.',
		};
	}
	return {
		active: false,
		badge: '',
		label: 'No pending Drive work: safe to close Obsidian. Click to check Drive now.',
	};
}

function describeEngineStatus(ev: GlobalStatusEvent): {
	iconName: string;
	label: string;
	cls: string;
	scanning: boolean;
} {
	if (ev.needsLogin) {
		return {
			iconName: 'log-in',
			label: 'VaultShare: sign in required',
			cls: 'is-needs-login',
			scanning: false,
		};
	}
	if (ev.awaitingInitialSync) {
		return {
			iconName: 'help-circle',
			label: 'VaultShare: initial sync setup required',
			cls: 'is-needs-login',
			scanning: false,
		};
	}
	if (ev.paused) {
		return {
			iconName: 'pause-circle',
			label: 'VaultShare: paused',
			cls: 'is-paused',
			scanning: false,
		};
	}
	if (ev.fullScanActive) {
		return {
			iconName: 'refresh-cw',
			label: 'VaultShare: syncing (full scan in progress)',
			cls: 'is-running',
			scanning: true,
		};
	}
	return {
		iconName: 'refresh-cw',
		label: 'VaultShare: syncing',
		cls: 'is-running',
		scanning: false,
	};
}
