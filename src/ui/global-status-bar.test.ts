/**
 * Unit tests for `GlobalStatusIndicator` desktop status bar and mobile ribbon behavior.
 *
 * @packageDocumentation
 */

import type { Plugin } from 'obsidian';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { setPlatformMode } from '../test-helpers';
import { GlobalStatusIndicator, INITIAL_GLOBAL_STATUS } from './global-status-bar';

describe('GlobalStatusIndicator', () => {
	afterEach(() => {
		vi.unstubAllGlobals();
		setPlatformMode('desktop');
	});

	it('renders desktop status bar controls, updates conflict pill, and routes clicks', () => {
		setPlatformMode('desktop');
		const statusBar = document.createElement('div');
		const registerDomEvent = vi.fn((el: HTMLElement, type: string, cb: EventListener) => {
			el.addEventListener(type, cb);
		});
		const plugin = {
			addStatusBarItem: () => statusBar,
			registerDomEvent,
		} as unknown as Plugin;
		const callbacks = {
			onOpenStatus: vi.fn(),
			onOpenSettings: vi.fn(),
			onOpenInitialSync: vi.fn(),
			onOpenReconcile: vi.fn(),
			onFlush: vi.fn(),
		};

		const indicator = new GlobalStatusIndicator(plugin, callbacks);
		expect(registerDomEvent).toHaveBeenCalledTimes(3);
		const statusBtn = statusBar.querySelector('.vaultshare-status-btn') as HTMLButtonElement;
		const pendingBtn = statusBar.querySelector('.vaultshare-pending') as HTMLButtonElement;
		const conflictBtn = statusBar.querySelector('.vaultshare-conflict-pill') as HTMLButtonElement;

		// Always renders "Sync" label.
		expect(pendingBtn.textContent).toContain('Sync');

		// Signed out -> clicking status button opens settings.
		statusBtn.click();
		expect(callbacks.onOpenSettings).toHaveBeenCalledTimes(1);
		expect(conflictBtn.classList.contains('is-hidden')).toBe(true);

		// Awaiting initial sync -> clicking status or Sync button opens Initial Sync modal.
		indicator.update({ ...INITIAL_GLOBAL_STATUS, needsLogin: false, awaitingInitialSync: true });
		statusBtn.click();
		pendingBtn.click();
		expect(callbacks.onOpenInitialSync).toHaveBeenCalledTimes(2);

		// Running with 2 conflicts -> clicking status opens status view, Sync runs flush, conflict pill visible.
		indicator.update({
			...INITIAL_GLOBAL_STATUS,
			needsLogin: false,
			awaitingInitialSync: false,
			conflictsTotal: 2,
			pendingWork: 1,
		});
		statusBtn.click();
		pendingBtn.click();
		conflictBtn.click();

		expect(callbacks.onOpenStatus).toHaveBeenCalledTimes(1);
		expect(callbacks.onFlush).toHaveBeenCalledTimes(1);
		expect(callbacks.onOpenReconcile).toHaveBeenCalledTimes(1);
		expect(pendingBtn.textContent).toContain('Sync');
		expect(pendingBtn.textContent).toContain('1');
		expect(conflictBtn.classList.contains('is-hidden')).toBe(false);
		expect(conflictBtn.textContent).toContain('⚠');
		expect(conflictBtn.textContent).toContain('2');

		// Full scan active renders .is-scanning, Scan badge, and scanning label.
		indicator.update({
			...INITIAL_GLOBAL_STATUS,
			needsLogin: false,
			fullScanActive: true,
		});
		expect(statusBtn.classList.contains('is-scanning')).toBe(true);
		expect(statusBtn.querySelector('.vaultshare-scan-label')?.textContent).toBe('Scan');
		expect(statusBtn.getAttribute('aria-label')).toBe('VaultShare: syncing (full scan in progress)');
		expect(statusBtn.getAttribute('title')).toBe('VaultShare: syncing (full scan in progress)');

		// Paused state suppresses scanning badge and shows paused aria-label/tooltip.
		indicator.update({ ...INITIAL_GLOBAL_STATUS, needsLogin: false, paused: true, fullScanActive: true, conflictsTotal: 0 });
		expect(statusBtn.classList.contains('is-scanning')).toBe(false);
		expect(statusBtn.querySelector('.vaultshare-scan-label')).toBeNull();
		expect(statusBtn.getAttribute('aria-label')?.toLowerCase()).toContain('paused');
	});

	it('renders mobile floating pill and ribbon icons (no status bar), updates badges, and cleans up on unload', () => {
		setPlatformMode('mobile');
		const addStatusBarItem = vi.fn();
		const workspaceEl = document.createElement('div');
		const cleanups: (() => void)[] = [];
		const ribbonEls: HTMLElement[] = [];
		const ribbonCallbacks: (() => void)[] = [];
		const plugin = {
			app: { workspace: { containerEl: workspaceEl } },
			register: (cb: () => void) => cleanups.push(cb),
			registerDomEvent: (el: HTMLElement, type: string, cb: EventListener) => {
				el.addEventListener(type, cb);
			},
			addStatusBarItem,
			addRibbonIcon: (_icon: string, _title: string, cb: () => void) => {
				const el = document.createElement('div');
				ribbonEls.push(el);
				ribbonCallbacks.push(cb);
				return el;
			},
		} as unknown as Plugin;
		const callbacks = {
			onOpenStatus: vi.fn(),
			onOpenSettings: vi.fn(),
			onOpenInitialSync: vi.fn(),
			onOpenReconcile: vi.fn(),
			onFlush: vi.fn(),
		};

		const indicator = new GlobalStatusIndicator(plugin, callbacks);
		expect(addStatusBarItem).not.toHaveBeenCalled();
		expect(ribbonCallbacks).toHaveLength(2);
		const pill = workspaceEl.querySelector('.vaultshare-mobile-pill');
		expect(pill).not.toBeNull();

		// First ribbon is pending flush; second is status/reconcile/settings.
		ribbonCallbacks[0]?.();
		expect(callbacks.onFlush).toHaveBeenCalledTimes(1);
		expect(ribbonEls[0]?.getAttribute('aria-label')).toBe('Sync');

		ribbonCallbacks[1]?.();
		expect(callbacks.onOpenSettings).toHaveBeenCalledTimes(1);

		indicator.update({ ...INITIAL_GLOBAL_STATUS, needsLogin: false, conflictsTotal: 3, pendingWork: 2 });
		expect(ribbonEls[0]?.getAttribute('aria-label')).toBe('Sync (2 pending)');
		expect(ribbonEls[0]?.getAttribute('title')).toBe('Sync (2 pending)');
		expect(ribbonEls[1]?.getAttribute('data-icon')).toBe('alert-triangle');
		expect(ribbonEls[1]?.getAttribute('aria-label')).toMatch(/3 conflict/);
		expect(pill?.querySelector('.vaultshare-pending')?.textContent).toContain('Sync');
		expect(pill?.querySelector('.vaultshare-pending')?.textContent).toContain('2');
		expect(pill?.querySelector('.vaultshare-conflict-pill')?.textContent).toContain('3');
		(pill?.querySelector('.vaultshare-conflict-pill') as HTMLButtonElement | null)?.click();
		expect(callbacks.onOpenReconcile).toHaveBeenCalledTimes(1);
		(pill?.querySelector('.vaultshare-status-btn') as HTMLButtonElement | null)?.click();
		expect(callbacks.onOpenStatus).toHaveBeenCalledTimes(1);
		(pill?.querySelector('.vaultshare-pending') as HTMLButtonElement | null)?.click();
		expect(callbacks.onFlush).toHaveBeenCalledTimes(2);

		ribbonCallbacks[1]?.();
		expect(callbacks.onOpenReconcile).toHaveBeenCalledTimes(2);

		// Awaiting initial sync on mobile routes ribbon clicks to onOpenInitialSync.
		indicator.update({ ...INITIAL_GLOBAL_STATUS, needsLogin: false, awaitingInitialSync: true, conflictsTotal: 0 });
		ribbonCallbacks[0]?.();
		ribbonCallbacks[1]?.();
		expect(callbacks.onOpenInitialSync).toHaveBeenCalledTimes(2);

		indicator.update({ ...INITIAL_GLOBAL_STATUS, needsLogin: false, conflictsTotal: 0, pendingWork: 0 });
		expect(ribbonEls[1]?.getAttribute('data-icon')).not.toBe('alert-triangle');
		expect(pill?.querySelector('.vaultshare-conflict-pill')?.classList.contains('is-hidden')).toBe(true);
		ribbonCallbacks[1]?.();
		expect(callbacks.onOpenStatus).toHaveBeenCalledTimes(2);

		// Unload cleanup removes the floating mobile pill.
		expect(cleanups).toHaveLength(1);
		cleanups[0]?.();
		expect(workspaceEl.querySelector('.vaultshare-mobile-pill')).toBeNull();

		// When needsLogin or awaitingInitialSync is true alongside conflictsTotal > 0, mobile ribbon prioritizes login/setup over alert-triangle.
		indicator.update({ ...INITIAL_GLOBAL_STATUS, needsLogin: true, conflictsTotal: 4 });
		expect(ribbonEls[1]?.getAttribute('data-icon')).toBe('log-in');
		indicator.update({ ...INITIAL_GLOBAL_STATUS, needsLogin: false, awaitingInitialSync: true, conflictsTotal: 4 });
		expect(ribbonEls[1]?.getAttribute('data-icon')).toBe('help-circle');
	});

	it('mounts mobile floating pill on activeDocument.body when available and removes it on unload', () => {
		setPlatformMode('mobile');
		vi.stubGlobal('activeDocument', document);
		const workspaceEl = document.createElement('div');
		const cleanups: (() => void)[] = [];
		const plugin = {
			app: { workspace: { containerEl: workspaceEl } },
			register: (cb: () => void) => cleanups.push(cb),
			registerDomEvent: (el: HTMLElement, type: string, cb: EventListener) => {
				el.addEventListener(type, cb);
			},
			addStatusBarItem: vi.fn(),
			addRibbonIcon: () => document.createElement('div'),
		} as unknown as Plugin;
		const callbacks = {
			onOpenStatus: vi.fn(),
			onOpenSettings: vi.fn(),
			onOpenInitialSync: vi.fn(),
			onOpenReconcile: vi.fn(),
			onFlush: vi.fn(),
		};

		new GlobalStatusIndicator(plugin, callbacks);
		expect(document.body.querySelector('.vaultshare-mobile-pill')).not.toBeNull();
		expect(workspaceEl.querySelector('.vaultshare-mobile-pill')).toBeNull();

		expect(cleanups).toHaveLength(1);
		cleanups[0]?.();
		expect(document.body.querySelector('.vaultshare-mobile-pill')).toBeNull();
	});

	it('swaps mobile floating pill contents with conflict banner and restores buttons when cleared', () => {
		setPlatformMode('mobile');
		vi.stubGlobal('activeDocument', document);
		const plugin = {
			app: { workspace: { containerEl: document.createElement('div') } },
			register: vi.fn(),
			registerDomEvent: (el: HTMLElement, type: string, cb: EventListener) => {
				el.addEventListener(type, cb);
			},
			addStatusBarItem: vi.fn(),
			addRibbonIcon: () => document.createElement('div'),
		} as unknown as Plugin;
		const indicator = new GlobalStatusIndicator(plugin, {
			onOpenStatus: vi.fn(),
			onOpenSettings: vi.fn(),
			onOpenInitialSync: vi.fn(),
			onOpenReconcile: vi.fn(),
			onFlush: vi.fn(),
		});

		const pill = document.body.querySelector('.vaultshare-mobile-pill')!;
		const bannerSlot = pill.querySelector('.vaultshare-mobile-pill-banner')!;
		expect(pill.classList.contains('has-conflict-banner')).toBe(false);
		expect(bannerSlot.classList.contains('is-hidden')).toBe(true);

		const banner = document.createElement('div');
		banner.textContent = 'Conflict 1 of 2';
		expect(indicator.setConflictBanner(banner)).toBe(true);
		expect(pill.classList.contains('has-conflict-banner')).toBe(true);
		expect(bannerSlot.classList.contains('is-hidden')).toBe(false);
		expect(bannerSlot.textContent).toBe('Conflict 1 of 2');

		expect(indicator.setConflictBanner(null)).toBe(true);
		expect(pill.classList.contains('has-conflict-banner')).toBe(false);
		expect(bannerSlot.classList.contains('is-hidden')).toBe(true);
		expect(bannerSlot.textContent).toBe('');
	});

	it('returns false from setConflictBanner on desktop', () => {
		setPlatformMode('desktop');
		const statusBar = document.createElement('div');
		const plugin = {
			addStatusBarItem: () => statusBar,
			registerDomEvent: (el: HTMLElement, type: string, cb: EventListener) => {
				el.addEventListener(type, cb);
			},
		} as unknown as Plugin;
		const indicator = new GlobalStatusIndicator(plugin, {
			onOpenStatus: vi.fn(),
			onOpenSettings: vi.fn(),
			onOpenInitialSync: vi.fn(),
			onOpenReconcile: vi.fn(),
			onFlush: vi.fn(),
		});

		expect(indicator.setConflictBanner(document.createElement('div'))).toBe(false);
	});
});
