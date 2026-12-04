/**
 * Live UI, CodeMirror conflict navigation, and mobile viewport smoke tests
 * running against a real Obsidian test vault (`~/obsidian-test/test1`).
 *
 * @packageDocumentation
 */

import { afterAll, beforeAll, describe, expect, it } from 'vitest';
import {
	clearObsidianErrors,
	ensureLiveVaultReady,
	evalObsidianJson,
	getLivePluginStatus,
	getObsidianErrors,
	restoreDesktopViewport,
	runObsidian,
	setMobileViewport,
} from './obsidian-cli';

describe('Live Obsidian UI & Mobile Layout', () => {
	const scratchNote = `_live-ui-conflict-${Date.now()}.md`;

	beforeAll(() => {
		ensureLiveVaultReady();
		clearObsidianErrors();
	});

	afterAll(() => {
		try {
			restoreDesktopViewport();
		} catch {
			// Best-effort cleanup if Obsidian closed early.
		}
		try {
			evalObsidianJson(
				`const f = app.vault.getAbstractFileByPath(${JSON.stringify(scratchNote)});
				if (f) await app.vault.delete(f);
				return true;`,
			);
		} catch {
			// Best-effort cleanup of scratch note.
		}
	});

	it('loads VaultShare, starts the Go Wasm engine, and registers commands without JS errors', () => {
		const status = getLivePluginStatus();
		expect(status.loaded).toBe(true);
		expect(status.engineStarted).toBe(true);

		const commands = runObsidian(['commands', 'filter=vaultshare']);
		expect(commands).toContain('vaultshare:open-sync-status');
		expect(commands).toContain('vaultshare:open-sync-log');
		expect(commands).toContain('vaultshare:reconcile-conflicts');
		expect(getObsidianErrors()).toBe('');
	});

	it('opens Sync status, Sync log, and Reconcile conflicts views cleanly', () => {
		clearObsidianErrors();
		const viewText = (viewType: string) =>
			evalObsidianJson<string>(
				`await new Promise((r) => setTimeout(r, 150));
				const leaf = app.workspace.getLeavesOfType(${JSON.stringify(viewType)})[0];
				return leaf?.view?.containerEl?.textContent ?? '';`,
			);

		runObsidian(['command', 'id=vaultshare:open-sync-status']);
		expect(viewText('vaultshare-sync-status')).toMatch(/sync status/i);

		runObsidian(['command', 'id=vaultshare:open-sync-log']);
		expect(viewText('vaultshare-log-view')).toMatch(/sync log/i);

		runObsidian(['command', 'id=vaultshare:reconcile-conflicts']);
		expect(viewText('vaultshare-reconcile')).toMatch(/reconcile conflicts/i);

		expect(getObsidianErrors()).toBe('');
	});

	it('navigates conflict markers in a real CodeMirror editor', () => {
		clearObsidianErrors();
		const content = [
			'# Live conflict test',
			'',
			'`<<<<< conflict`',
			'`===== base`',
			'base line',
			'`===== A1`',
			'local line',
			'`===== A2`',
			'remote line',
			'`>>>>> conflict`',
			'',
			'Middle paragraph',
			'',
			'`<<<<< conflict`',
			'`===== base`',
			'second base',
			'`===== A1`',
			'second local',
			'`===== A2`',
			'second remote',
			'`>>>>> conflict`',
		].join('\n');

		evalObsidianJson(
			`const f = await app.vault.create(${JSON.stringify(scratchNote)}, ${JSON.stringify(content)});
			const leaf = app.workspace.getLeaf(false);
			await leaf.openFile(f);
			return f.path;`,
		);

		runObsidian(['command', 'id=vaultshare:find-next-conflict']);
		const cursorAfterNext = evalObsidianJson<{ line: number; bannerVisible: boolean }>(
			`const view = app.workspace.activeEditor;
			const line = view?.editor?.getCursor()?.line ?? -1;
			const bannerVisible = Boolean(document.querySelector('.vaultshare-conflict-banner'));
			return { line, bannerVisible };`,
		);
		expect(cursorAfterNext.line).toBeGreaterThanOrEqual(2);
		expect(cursorAfterNext.bannerVisible).toBe(true);

		runObsidian(['command', 'id=vaultshare:find-next-conflict']);
		const cursorAfterSecond = evalObsidianJson<number>(
			`return app.workspace.activeEditor?.editor?.getCursor()?.line ?? -1;`,
		);
		expect(cursorAfterSecond).toBeGreaterThan(cursorAfterNext.line);

		runObsidian(['command', 'id=vaultshare:find-previous-conflict']);
		const cursorAfterPrev = evalObsidianJson<number>(
			`return app.workspace.activeEditor?.editor?.getCursor()?.line ?? -1;`,
		);
		expect(cursorAfterPrev).toBe(cursorAfterNext.line);
		expect(getObsidianErrors()).toBe('');
	});

	it.each([
		{ name: 'phone (390x844)', width: 390, height: 844 },
		{ name: 'tablet (820x1180)', width: 820, height: 1180 },
	])('renders mobile status pill in-viewport and clears bottom bar on $name', ({ width, height }) => {
		clearObsidianErrors();
		setMobileViewport(width, height);
		try {
			runObsidian(['plugin:reload', 'id=vaultshare']);
			runObsidian(['command', 'id=vaultshare:open-sync-status']);

			const layout = evalObsidianJson<{
				isMobile: boolean;
				viewportWidth: number;
				viewportHeight: number;
				pillFound: boolean;
				pillRight: number;
				pillBottom: number;
				pillWidth: number;
				pillHeight: number;
				viewPaddingBottom: number;
			}>(
				`await new Promise((r) => setTimeout(r, 400));
				const pill = document.querySelector('.vaultshare-mobile-pill');
				const leaf = app.workspace.getLeavesOfType('vaultshare-sync-status')[0];
				const view = leaf?.view?.containerEl?.querySelector('.vaultshare-view') ?? document.querySelector('.vaultshare-view');
				const rect = pill?.getBoundingClientRect();
				const pad = view ? parseFloat(getComputedStyle(view).paddingBottom) : 0;
				return {
					isMobile: document.body.classList.contains('is-mobile'),
					viewportWidth: window.innerWidth,
					viewportHeight: window.innerHeight,
					pillFound: Boolean(pill),
					pillRight: rect ? Math.round(rect.right) : -1,
					pillBottom: rect ? Math.round(rect.bottom) : -1,
					pillWidth: rect ? Math.round(rect.width) : 0,
					pillHeight: rect ? Math.round(rect.height) : 0,
					viewPaddingBottom: Math.round(pad),
				};`,
			);

			expect(layout.isMobile).toBe(true);
			expect(layout.pillFound).toBe(true);
			expect(layout.pillWidth).toBeGreaterThan(20);
			expect(layout.pillHeight).toBeGreaterThan(20);
			expect(layout.pillRight).toBeGreaterThan(0);
			expect(layout.pillRight).toBeLessThanOrEqual(layout.viewportWidth);
			expect(layout.pillBottom).toBeGreaterThan(0);
			expect(layout.pillBottom).toBeLessThanOrEqual(layout.viewportHeight);
			expect(layout.viewPaddingBottom).toBeGreaterThanOrEqual(72);
			expect(getObsidianErrors()).toBe('');
		} finally {
			restoreDesktopViewport();
			runObsidian(['plugin:reload', 'id=vaultshare']);
		}
	});
});
