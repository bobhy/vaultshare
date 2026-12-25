/**
 * Obsidian plugin entrypoint managing VaultShare V2 lifecycle, mutual-exclusion
 * checks, OAuth callback handling, settings persistence, and the Go Wasm bridge.
 *
 * @packageDocumentation
 */

import {
	MarkdownView,
	Notice,
	Plugin,
	type TAbstractFile,
	TFile,
	TFolder,
	type WorkspaceLeaf,
} from 'obsidian';
import { OAUTH_PROTOCOL_ACTION, OAuthFlow, isLegacyVaultShareEnabled } from './auth/oauth';
import {
	normalizePluginSettings,
	VaultShareSettingTab,
	type PluginSettings,
} from './settings';
import type { GlobalStatusEvent, VaultEventPayload } from './settings.generated';
import {
	ConflictMarkerNavigator,
	conflictHighlightExtension,
} from './ui/conflict-marker-navigator';
import { registerSyncTriggers, reportVisibility, takePreviousQuitLogs } from './sync-triggers';
import { GlobalStatusIndicator, INITIAL_GLOBAL_STATUS } from './ui/global-status-bar';
import { InitialSyncModal } from './ui/initial-sync-modal';
import { LogView, VIEW_TYPE_LOG_VIEW } from './ui/log-view';
import { OpenFileLocker, openFileLockExtension } from './ui/open-file-lock';
import { OpenPathsTracker } from './ui/open-paths';
import { syncChanges } from './ui/flush-pending';
import { ReconcileView, VIEW_TYPE_RECONCILE } from './ui/reconcile-view';
import { SyncStatusView, VIEW_TYPE_SYNC_STATUS } from './ui/sync-status-view';
import { GoWasmBridge } from './wasm/bridge';

/**
 * VaultShare V2 Obsidian plugin entry point.
 */
export default class VaultSharePlugin extends Plugin {
	/** Plugin settings synchronized with the Go `settings.PluginSettings` struct. */
	settings!: PluginSettings;
	private readonly oauth = new OAuthFlow();
	private wasmBridge: GoWasmBridge | null = null;
	private statusIndicator: GlobalStatusIndicator | null = null;
	private currentStatus: GlobalStatusEvent = { ...INITIAL_GLOBAL_STATUS };
	private markerNavigator!: ConflictMarkerNavigator;
	private dormant = false;
	private unloaded = false;
	private engineStarted = false;
	private locker: OpenFileLocker | null = null;
	private openPaths: OpenPathsTracker | null = null;
	private initialSyncModal: InitialSyncModal | null = null;
	private readonly activatingViews = new Map<string, Promise<void>>();

	/** Checks V1 mutual exclusion, loads settings, and defers Wasm init until layout ready. */
	async onload(): Promise<void> {
		this.unloaded = false;
		if (await isLegacyVaultShareEnabled(this.app)) {
			this.dormant = true;
			new Notice(
				'VaultShare cannot run while the legacy vault-share plugin is enabled. Please disable vault-share and reload VaultShare.',
				0,
			);
			return;
		}
		if (this.unloaded) {
			return;
		}

		this.registerView(VIEW_TYPE_SYNC_STATUS, (leaf) => new SyncStatusView(leaf, this));
		this.registerView(VIEW_TYPE_LOG_VIEW, (leaf) => new LogView(leaf, this));
		this.registerView(VIEW_TYPE_RECONCILE, (leaf) => new ReconcileView(leaf, this));

		await this.loadSettings();
		if (this.unloaded) {
			return;
		}
		const locker = new OpenFileLocker(this.app);
		this.locker = locker;
		this.wasmBridge = new GoWasmBridge(this.app, (path, fn) =>
			locker.withLock(path, fn),
		);
		this.markerNavigator = new ConflictMarkerNavigator(
			async (filePath) => {
				const bridge = this.wasmBridge;
				if (!bridge || this.dormant || this.unloaded || !this.engineStarted) {
					return;
				}
				try {
					await bridge.clearMarkerConflict(filePath);
				} catch (err: unknown) {
					if (this.unloaded) {
						return;
					}
					const msg = err instanceof Error ? err.message : String(err);
					new Notice(`Failed to clear conflict marker flag for ${filePath}: ${msg}`, 0);
				}
			},
			(bannerDom) => this.statusIndicator?.setConflictBanner(bannerDom) ?? false,
		);

		this.registerEditorExtension([
			openFileLockExtension,
			conflictHighlightExtension,
		]);

		this.statusIndicator = new GlobalStatusIndicator(this, {
			onOpenStatus: () => {
				void this.openSyncStatusView();
			},
			onOpenSettings: () => {
				this.openPluginSettings();
			},
			onOpenInitialSync: () => {
				this.openInitialSyncModal();
			},
			onOpenReconcile: () => {
				void this.openReconcileView();
			},
			onFlush: () => {
				void this.syncChanges();
			},
		});

		this.registerEvent(
			this.wasmBridge.on('globalStatus', (payload) => {
				this.applyGlobalStatus(payload);
			}),
		);

		this.registerObsidianProtocolHandler(OAUTH_PROTOCOL_ACTION, (params) => {
			void this.handleOAuthCallback(params);
		});

		this.addSettingTab(new VaultShareSettingTab(this.app, this));
		this.registerCommands();

		registerSyncTriggers(
			this,
			() => (this.engineStarted && !this.dormant && !this.unloaded ? this.wasmBridge : null),
			() => this.settings.quitFlushTimeoutSec * 1000,
		);

		this.app.workspace.onLayoutReady(() => {
			if (!this.unloaded && !this.dormant) {
				void this.startEngineAndWatchers();
			}
		});
	}

	/** Shuts down the Go WebAssembly runtime when the plugin is unloaded. */
	onunload(): void {
		this.unloaded = true;
		this.engineStarted = false;
		this.openPaths = null;
		this.initialSyncModal?.close();
		this.initialSyncModal = null;
		this.activatingViews.clear();
		this.markerNavigator?.dismiss();
		this.locker?.unlockAll();
		this.locker = null;
		this.wasmBridge?.unload();
		this.wasmBridge = null;
	}

	/** Loads persisted settings merged with normalized defaults generated from Go. */
	async loadSettings(): Promise<void> {
		this.settings = normalizePluginSettings(
			(await this.loadData()) as Partial<PluginSettings> | null | undefined,
		);
	}

	/** Persists the current plugin settings and notifies the Go engine if running. */
	async saveSettings(): Promise<void> {
		await this.saveData(this.settings);
		if (this.wasmBridge && !this.dormant && !this.unloaded) {
			try {
				await this.wasmBridge.updateSettings(this.settings);
			} catch (err: unknown) {
				console.error('Failed to push settings update to Go engine:', err);
			}
		}
	}

	/** Launches the Google OAuth 2.0 consent flow in the user's system browser. */
	startGoogleLogin(): void {
		if (this.dormant || this.unloaded) {
			return;
		}
		void this.runGoogleLogin();
	}

	private async runGoogleLogin(): Promise<void> {
		try {
			await this.oauth.startLogin();
		} catch (err: unknown) {
			if (this.unloaded) {
				return;
			}
			const msg = err instanceof Error ? err.message : String(err);
			new Notice(`Google Drive login failed: ${msg}`, 0);
		}
	}

	/** Clears local OAuth credentials without revoking other devices' grants. */
	async logoutFromGoogle(): Promise<void> {
		const bridge = this.wasmBridge;
		if (!bridge || this.dormant || this.unloaded) {
			return;
		}
		try {
			const status = await bridge.logout();
			if (this.unloaded || this.dormant || this.wasmBridge !== bridge) {
				return;
			}
			this.applyGlobalStatus(status);
			new Notice('Logged out of Google Drive.', 0);
		} catch (err: unknown) {
			if (this.unloaded) {
				return;
			}
			const msg = err instanceof Error ? err.message : String(err);
			new Notice(`VaultShare logout error: ${msg}`, 0);
		}
	}

	/** Exposes the active Wasm bridge instance for Milestone 6 workspace views. */
	getBridge(): GoWasmBridge | null {
		return this.wasmBridge;
	}

	/** Reports whether the Go sync engine has completed `bridge.start()`. */
	isEngineStarted(): boolean {
		return this.engineStarted;
	}

	/** Returns the latest known engine status (paused, needsLogin, conflictsTotal). */
	getGlobalStatus(): GlobalStatusEvent {
		return this.currentStatus;
	}

	/** Exposes the conflict marker navigator for editor and reconcile views. */
	getMarkerNavigator(): ConflictMarkerNavigator {
		return this.markerNavigator;
	}

	/** Opens the Initial Sync policy modal if active and not already open. */
	openInitialSyncModal(): void {
		if (!this.wasmBridge || this.dormant || this.unloaded || this.initialSyncModal) {
			return;
		}
		const modal = new InitialSyncModal(this.app, this.wasmBridge, {
			onConfirmed: (status) => {
				this.applyGlobalStatus(status);
			},
			onClosed: () => {
				if (this.initialSyncModal === modal) {
					this.initialSyncModal = null;
				}
			},
		});
		this.initialSyncModal = modal;
		modal.open();
	}

	/** Opens or focuses the VaultShare sync status view. */
	async openSyncStatusView(): Promise<void> {
		await this.activateView(VIEW_TYPE_SYNC_STATUS);
	}

	/** Opens or focuses the VaultShare sync log view. */
	async openLogView(): Promise<void> {
		await this.activateView(VIEW_TYPE_LOG_VIEW);
	}

	/** Opens or focuses the non-modal Reconcile conflicts tab. */
	async openReconcileView(): Promise<void> {
		await this.activateView(VIEW_TYPE_RECONCILE);
	}

	/** Opens Obsidian Settings directly to VaultShare's configuration tab. */
	openPluginSettings(): void {
		const settingApi = (
			this.app as unknown as {
				setting?: { open: () => void; openTabById: (id: string) => void };
			}
		).setting;
		settingApi?.open();
		settingApi?.openTabById(this.manifest.id);
	}

	/** Pauses conflict resolution and persists pause state in IndexedDB. */
	async pauseSync(): Promise<GlobalStatusEvent | null> {
		const bridge = this.wasmBridge;
		if (!bridge || this.dormant || this.unloaded) {
			return null;
		}
		const status = await bridge.pause();
		if (this.unloaded || this.dormant || this.wasmBridge !== bridge) {
			return null;
		}
		this.applyGlobalStatus(status);
		return status;
	}

	/** Resumes conflict resolution and wakes Go workers/polling. */
	async resumeSync(): Promise<GlobalStatusEvent | null> {
		const bridge = this.wasmBridge;
		if (!bridge || this.dormant || this.unloaded) {
			return null;
		}
		const status = await bridge.resume();
		if (this.unloaded || this.dormant || this.wasmBridge !== bridge) {
			return null;
		}
		this.applyGlobalStatus(status);
		return status;
	}

	/** Triggers an immediate background Full Scan pass. */
	async startFullScan(): Promise<void> {
		if (!this.wasmBridge || this.dormant || this.unloaded) {
			return;
		}
		await this.wasmBridge.startFullScan();
	}

	/**
	 * Saves open editors, polls Drive and waits until pending sync is done
	 * (`src/ui/flush-pending.ts`); a notice explains when it can't.
	 */
	syncChanges(): Promise<boolean> {
		const running =
			this.wasmBridge && !this.dormant && !this.unloaded && this.engineStarted
				? this.wasmBridge
				: null;
		return syncChanges(this.app, running, this.currentStatus);
	}

	/** Clears all local Sync State DB records while retaining OAuth credentials. */
	async clearAllState(): Promise<void> {
		const bridge = this.wasmBridge;
		if (!bridge || this.dormant || this.unloaded) {
			return;
		}
		const status = await bridge.clearAllState();
		if (this.unloaded || this.dormant || this.wasmBridge !== bridge) {
			return;
		}
		this.applyGlobalStatus(status);
		new Notice('VaultShare local sync state cleared.', 0);
	}

	private findExistingLeaf(viewType: string): WorkspaceLeaf | null {
		const loaded = this.app.workspace.getLeavesOfType(viewType);
		if (loaded.length > 0 && loaded[0]) {
			return loaded[0];
		}
		let found: WorkspaceLeaf | null = null;
		this.app.workspace.iterateAllLeaves((leaf) => {
			if (found) {
				return;
			}
			const state = leaf.getViewState?.();
			if (state?.type === viewType) {
				found = leaf;
			}
		});
		return found;
	}

	private async activateView(viewType: string): Promise<void> {
		const inFlight = this.activatingViews.get(viewType);
		if (inFlight) {
			return inFlight;
		}
		const run = (async () => {
			let target = this.findExistingLeaf(viewType);
			if (target) {
				const loadedType = target.view ? target.view.getViewType() : '';
				if (loadedType !== viewType) {
					if (target.isDeferred) {
						await target.loadIfDeferred();
					} else {
						await target.setViewState({ type: viewType, active: true });
					}
				}
			} else {
				target = this.app.workspace.getLeaf('tab');
				await target.setViewState({ type: viewType, active: true });
			}
			await this.app.workspace.revealLeaf(target);
			this.app.workspace.setActiveLeaf(target, { focus: true });
		})();
		this.activatingViews.set(viewType, run);
		try {
			await run;
		} finally {
			this.activatingViews.delete(viewType);
		}
	}

	private registerCommands(): void {
		this.addCommand({
			id: 'reconcile-conflicts',
			name: 'Reconcile conflicts',
			callback: () => {
				void this.openReconcileView();
			},
		});
		this.addCommand({
			id: 'open-sync-status',
			name: 'View sync status',
			callback: () => {
				void this.openSyncStatusView();
			},
		});
		this.addCommand({
			id: 'open-sync-log',
			name: 'View sync log',
			callback: () => {
				void this.openLogView();
			},
		});
		this.addCommand({
			id: 'find-next-conflict',
			name: 'Find next conflict',
			editorCallback: (editor, view) => {
				const mdView = view instanceof MarkdownView ? view : undefined;
				this.markerNavigator.navigateForward(editor, mdView);
			},
		});
		this.addCommand({
			id: 'find-previous-conflict',
			name: 'Find previous conflict',
			editorCallback: (editor, view) => {
				const mdView = view instanceof MarkdownView ? view : undefined;
				this.markerNavigator.navigateBackward(editor, mdView);
			},
		});
		this.addCommand({
			id: 'pause-sync',
			name: 'Pause sync',
			callback: () => {
				void this.pauseSync();
			},
		});
		this.addCommand({
			id: 'resume-sync',
			name: 'Resume sync',
			callback: () => {
				void this.resumeSync();
			},
		});
		this.addCommand({
			id: 'run-full-scan',
			name: 'Run full scan',
			callback: () => {
				void this.startFullScan();
			},
		});
		this.addCommand({
			id: 'flush-pending-sync',
			name: 'Sync changes',
			callback: () => {
				void this.syncChanges();
			},
		});
		this.addCommand({
			id: 'reset-sync-history',
			name: 'Reset sync history and run initial sync',
			callback: () => {
				void this.clearAllState();
			},
		});
	}

	private async startEngineAndWatchers(): Promise<void> {
		const bridge = this.wasmBridge;
		if (!bridge || this.dormant || this.unloaded) {
			return;
		}
		try {
			const prevQuitLogs = takePreviousQuitLogs(this.app);
			const status = await bridge.start(this.settings, {
				prevQuitLogs,
				pluginVersion: this.manifest.version,
			});
			if (this.unloaded || this.dormant || this.wasmBridge !== bridge) {
				return;
			}
			this.engineStarted = true;
			this.applyGlobalStatus(status);
			bridge.notifyGlobalStatus(status);
			if (this.unloaded || this.dormant || this.wasmBridge !== bridge) {
				return;
			}
			this.registerVaultWatchers();
			this.openPaths = null; // a fresh engine knows no open files yet
			this.reportOpenPaths();
			void reportVisibility(bridge, this.app).catch((err: unknown) => {
				console.error('VaultShare failed to report window visibility:', err);
			});
		} catch (err: unknown) {
			if (this.unloaded || this.dormant || this.wasmBridge !== bridge) {
				return;
			}
			const msg = err instanceof Error ? err.message : String(err);
			console.error('VaultShare Wasm startup failed:', err);
			new Notice(`VaultShare failed to start: ${msg}`, 0);
		}
	}

	private registerVaultWatchers(): void {
		this.registerEvent(
			this.app.vault.on('create', (file) => {
				this.forwardAbstractFileEvent('create', file);
			}),
		);
		this.registerEvent(
			this.app.vault.on('modify', (file) => {
				this.forwardAbstractFileEvent('modify', file);
			}),
		);
		this.registerEvent(
			this.app.vault.on('delete', (file) => {
				this.forwardAbstractFileEvent('delete', file);
			}),
		);
		this.registerEvent(
			this.app.vault.on('rename', (file, oldPath) => {
				this.forwardAbstractFileEvent('rename', file, oldPath);
			}),
		);
		this.registerEvent(
			this.app.workspace.on('file-open', () => {
				this.reportOpenPaths();
			}),
		);
		this.registerEvent(
			this.app.workspace.on('active-leaf-change', () => {
				this.reportOpenPaths();
			}),
		);
		this.registerEvent(
			this.app.workspace.on('layout-change', () => {
				this.reportOpenPaths();
			}),
		);
	}

	/** Reports the open-file list to the engine (it skips unchanged lists). */
	private reportOpenPaths(): void {
		const bridge = this.wasmBridge;
		if (!bridge || this.dormant || this.unloaded) {
			return;
		}
		void this.openPathsTracker(bridge).report().catch((err: unknown) => {
			console.error('VaultShare failed to report open files:', err);
		});
	}

	private openPathsTracker(bridge: GoWasmBridge): OpenPathsTracker {
		this.openPaths ??= new OpenPathsTracker(this.app, (paths, active) => bridge.setOpenPaths(paths, active));
		return this.openPaths;
	}

	private forwardAbstractFileEvent(
		kind: VaultEventPayload['kind'],
		file: TAbstractFile,
		oldPath?: string,
	): void {
		if (!this.wasmBridge || this.dormant || this.unloaded) {
			return;
		}
		if (kind === 'modify' && this.locker?.isLocked(file.path)) {
			return;
		}
		void this.wasmBridge.onVaultEvent(vaultEventPayload(kind, file, oldPath)).catch((err: unknown) => {
			console.error(`VaultShare failed to forward ${kind} for ${file.path}:`, err);
		});
	}

	private applyGlobalStatus(ev: GlobalStatusEvent): void {
		if (this.unloaded) {
			return;
		}
		const prev = this.currentStatus;
		this.currentStatus = ev;
		this.statusIndicator?.update(ev);
		if (!prev.awaitingInitialSync && ev.awaitingInitialSync) {
			this.openInitialSyncModal();
		} else if (!ev.awaitingInitialSync && this.initialSyncModal) {
			this.initialSyncModal.close();
			this.initialSyncModal = null;
		}
	}

	private async handleOAuthCallback(params: Record<string, string | undefined>): Promise<void> {
		const bridge = this.wasmBridge;
		if (!bridge || this.dormant || this.unloaded) {
			return;
		}
		try {
			const refreshToken = await this.oauth.handleAuthCallback(params);
			if (this.unloaded || this.dormant || this.wasmBridge !== bridge) {
				return;
			}
			const status = await bridge.setRefreshToken(refreshToken);
			if (this.unloaded || this.dormant || this.wasmBridge !== bridge) {
				return;
			}
			this.applyGlobalStatus(status);
			new Notice('Connected to Google Drive.');
		} catch (err: unknown) {
			if (this.unloaded) {
				return;
			}
			const msg = err instanceof Error ? err.message : String(err);
			new Notice(`Google Drive login failed: ${msg}`, 0);
		}
	}
}

/** Builds the payload of a vault event for `file`. */
function vaultEventPayload(
	kind: VaultEventPayload['kind'],
	file: TAbstractFile,
	oldPath?: string,
): VaultEventPayload {
	const payload: VaultEventPayload = {
		kind,
		path: file.path,
		oldPath,
		isFolder: file instanceof TFolder,
	};
	if (file instanceof TFile) {
		payload.size = file.stat.size;
		payload.mtimeMs = file.stat.mtime;
	}
	return payload;
}
