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
		setPlatformMode('desktop');
	});

	it('renders desktop status bar controls, updates conflict pill, and routes clicks', () => {
		setPlatformMode('desktop');
		const statusBar = document.createElement('div');
		const plugin = {
			addStatusBarItem: () => statusBar,
		} as unknown as Plugin;
		const callbacks = {
			onOpenStatus: vi.fn(),
			onOpenSettings: vi.fn(),
			onOpenReconcile: vi.fn(),
			onFlush: vi.fn(),
		};

		const indicator = new GlobalStatusIndicator(plugin, callbacks);
		const statusBtn = statusBar.querySelector('.vaultshare-status-btn') as HTMLButtonElement;
		const pendingBtn = statusBar.querySelector('.vaultshare-pending') as HTMLButtonElement;
		const conflictBtn = statusBar.querySelector('.vaultshare-conflict-pill') as HTMLButtonElement;

		// Signed out -> clicking status button opens settings.
		statusBtn.click();
		expect(callbacks.onOpenSettings).toHaveBeenCalledTimes(1);
		expect(conflictBtn.classList.contains('is-hidden')).toBe(true);

		// Running with 2 conflicts -> clicking status opens status view, conflict pill visible.
		indicator.update({ ...INITIAL_GLOBAL_STATUS, needsLogin: false, conflictsTotal: 2, pendingWork: 1 });
		statusBtn.click();
		pendingBtn.click();
		conflictBtn.click();

		expect(callbacks.onOpenStatus).toHaveBeenCalledTimes(1);
		expect(callbacks.onFlush).toHaveBeenCalledTimes(1);
		expect(callbacks.onOpenReconcile).toHaveBeenCalledTimes(1);
		expect(conflictBtn.classList.contains('is-hidden')).toBe(false);
		expect(conflictBtn.textContent).toContain('2');
	});

	it('renders mobile ribbon icons (no status bar), updates icons/badges, and routes by priority', () => {
		setPlatformMode('mobile');
		const addStatusBarItem = vi.fn();
		const ribbonEls: HTMLElement[] = [];
		const ribbonCallbacks: (() => void)[] = [];
		const plugin = {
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
			onOpenReconcile: vi.fn(),
			onFlush: vi.fn(),
		};

		const indicator = new GlobalStatusIndicator(plugin, callbacks);
		expect(addStatusBarItem).not.toHaveBeenCalled();
		expect(ribbonCallbacks).toHaveLength(2);

		// First ribbon is pending flush; second is status/reconcile/settings.
		ribbonCallbacks[0]?.();
		expect(callbacks.onFlush).toHaveBeenCalledTimes(1);

		ribbonCallbacks[1]?.();
		expect(callbacks.onOpenSettings).toHaveBeenCalledTimes(1);

		indicator.update({ ...INITIAL_GLOBAL_STATUS, needsLogin: false, conflictsTotal: 3, pendingWork: 2 });
		expect(ribbonEls[0]?.textContent).toContain('2');
		expect(ribbonEls[1]?.getAttribute('data-icon')).toBe('alert-triangle');
		expect(ribbonEls[1]?.getAttribute('aria-label')).toMatch(/3 conflict/);
		ribbonCallbacks[1]?.();
		expect(callbacks.onOpenReconcile).toHaveBeenCalledTimes(1);

		indicator.update({ ...INITIAL_GLOBAL_STATUS, needsLogin: false, conflictsTotal: 0, pendingWork: 0 });
		expect(ribbonEls[1]?.getAttribute('data-icon')).not.toBe('alert-triangle');
		ribbonCallbacks[1]?.();
		expect(callbacks.onOpenStatus).toHaveBeenCalledTimes(1);
	});
});
