/**
 * Live 2-vault end-to-end Google Drive smoke tests running against two real
 * Obsidian test vaults (`~/obsidian-test/test1` and `~/obsidian-test/test2`,
 * overridable via `OBSIDIAN_LIVE_VAULT` and `OBSIDIAN_LIVE_VAULT_2`).
 *
 * Covers:
 * 1. End-to-end bidirectional sync between the two vaults.
 * 2. Offline edits made while one vault is paused/offline being picked up cleanly
 *    in both directions when that vault comes back online.
 * 3. Desktop `workspace` `quit` flushing all dirty files (including an unsaved
 *    open editor buffer) to Google Drive so the peer vault receives them.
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
	LIVE_VAULT,
	runObsidian,
} from './obsidian-cli';

/** Second test vault folder under `~/obsidian-test/`. Override with `OBSIDIAN_LIVE_VAULT_2`. */
const VAULT_A = LIVE_VAULT;
const VAULT_B = process.env.OBSIDIAN_LIVE_VAULT_2 ?? 'test2';

function waitForPendingDrain(
	vault: string,
	timeoutMs = 30_000,
): { drained: boolean; pendingWork: number; conflictsTotal: number } {
	return evalObsidianJson<{ drained: boolean; pendingWork: number; conflictsTotal: number }>(
		`const p = app.plugins.plugins['vaultshare'];
		const deadline = Date.now() + ${timeoutMs};
		while (Date.now() < deadline) {
			const s = p.currentStatus ?? {};
			if (!s.catchingUp && Number(s.pendingWork ?? 0) === 0) {
				return { drained: true, pendingWork: 0, conflictsTotal: Number(s.conflictsTotal ?? 0) };
			}
			await new Promise((r) => setTimeout(r, 300));
		}
		const s = p.currentStatus ?? {};
		return {
			drained: false,
			pendingWork: Number(s.pendingWork ?? -1),
			conflictsTotal: Number(s.conflictsTotal ?? 0),
		};`,
		vault,
	);
}

function readVaultText(vault: string, relPath: string): string | null {
	return evalObsidianJson<string | null>(
		`const f = app.vault.getAbstractFileByPath(${JSON.stringify(relPath)});
		if (!f) return null;
		return await app.vault.read(f);`,
		vault,
	);
}

function waitForFileText(
	vault: string,
	relPath: string,
	expected: string,
	timeoutMs = 40_000,
): { matched: boolean; actual: string | null } {
	return evalObsidianJson<{ matched: boolean; actual: string | null }>(
		`const deadline = Date.now() + ${timeoutMs};
		let last = null;
		while (Date.now() < deadline) {
			const f = app.vault.getAbstractFileByPath(${JSON.stringify(relPath)});
			if (f) {
				last = await app.vault.read(f);
				if (last === ${JSON.stringify(expected)}) {
					return { matched: true, actual: last };
				}
			}
			await new Promise((r) => setTimeout(r, 400));
		}
		return { matched: false, actual: last };`,
		vault,
	);
}

function syncVault(vault: string): void {
	runObsidian(['command', 'id=vaultshare:flush-pending-sync'], vault);
}

describe('Live 2-Vault Google Drive Smoke Tests', () => {
	const scratchDir = `_live-2v-${Date.now()}`;
	const sharedNote = `${scratchDir}/shared.md`;
	const offlineANote = `${scratchDir}/offline-from-a.md`;
	const offlineBNote = `${scratchDir}/offline-from-b.md`;
	const quitDirtyNewNote = `${scratchDir}/quit-new.md`;
	const quitDirtyEditorNote = `${scratchDir}/quit-editor.md`;

	let canSyncBoth = false;
	let initialConflictsA = 0;
	let initialConflictsB = 0;

	beforeAll(() => {
		ensureLiveVaultReady(VAULT_A);
		ensureLiveVaultReady(VAULT_B);
		clearObsidianErrors(VAULT_A);
		clearObsidianErrors(VAULT_B);

		const statusA = getLivePluginStatus(VAULT_A);
		const statusB = getLivePluginStatus(VAULT_B);
		const rootA = evalObsidianJson<string>(
			`return app.plugins.plugins['vaultshare']?.settings?.syncRootFolder ?? '';`,
			VAULT_A,
		);
		const rootB = evalObsidianJson<string>(
			`return app.plugins.plugins['vaultshare']?.settings?.syncRootFolder ?? '';`,
			VAULT_B,
		);

		canSyncBoth =
			statusA.loaded &&
			statusA.engineStarted &&
			!statusA.needsLogin &&
			!statusA.paused &&
			!statusA.awaitingInitialSync &&
			statusB.loaded &&
			statusB.engineStarted &&
			!statusB.needsLogin &&
			!statusB.paused &&
			!statusB.awaitingInitialSync &&
			rootA === rootB;

		initialConflictsA = statusA.conflictsTotal;
		initialConflictsB = statusB.conflictsTotal;
	});

	afterAll(() => {
		try {
			// Ensure neither vault is left paused or marked inactive after a failure.
			runObsidian(['command', 'id=vaultshare:resume-sync'], VAULT_B);
			evalObsidianJson(
				`const p = app.plugins.plugins['vaultshare'];
				await p?.getBridge?.()?.setUserActive?.(true);
				return true;`,
				VAULT_A,
			);
			evalObsidianJson(
				`const dir = app.vault.getAbstractFileByPath(${JSON.stringify(scratchDir)});
				if (dir) await app.vault.trash(dir, false);
				return true;`,
				VAULT_A,
			);
			if (canSyncBoth) {
				syncVault(VAULT_A);
				waitForPendingDrain(VAULT_A, 20_000);
				syncVault(VAULT_B);
				waitForPendingDrain(VAULT_B, 20_000);
			}
		} catch {
			// Best-effort cleanup of scratch folder on Drive and both vaults.
		}
	});

	it('syncs a note change end-to-end in both directions between vaults', () => {
		if (!canSyncBoth) {
			return;
		}
		clearObsidianErrors(VAULT_A);
		clearObsidianErrors(VAULT_B);

		const v1 = '# Two-Vault Sync\ncreated on vault A\n';
		evalObsidianJson(
			`await app.vault.createFolder(${JSON.stringify(scratchDir)});
			await app.vault.create(${JSON.stringify(sharedNote)}, ${JSON.stringify(v1)});
			return true;`,
			VAULT_A,
		);
		syncVault(VAULT_A);
		expect(waitForPendingDrain(VAULT_A).drained).toBe(true);

		syncVault(VAULT_B);
		const arrivedB = waitForFileText(VAULT_B, sharedNote, v1);
		expect(arrivedB.matched).toBe(true);

		const v2 = '# Two-Vault Sync\nupdated on vault B\n';
		evalObsidianJson(
			`const f = app.vault.getAbstractFileByPath(${JSON.stringify(sharedNote)});
			if (!f) throw new Error('shared note missing on vault B');
			await app.vault.modify(f, ${JSON.stringify(v2)});
			return true;`,
			VAULT_B,
		);
		syncVault(VAULT_B);
		expect(waitForPendingDrain(VAULT_B).drained).toBe(true);

		syncVault(VAULT_A);
		const arrivedA = waitForFileText(VAULT_A, sharedNote, v2);
		expect(arrivedA.matched).toBe(true);

		expect(getLivePluginStatus(VAULT_A).conflictsTotal).toBe(initialConflictsA);
		expect(getLivePluginStatus(VAULT_B).conflictsTotal).toBe(initialConflictsB);
		expect(getObsidianErrors(VAULT_A)).toBe('');
		expect(getObsidianErrors(VAULT_B)).toBe('');
	});

	it('picks up changes made while one vault is offline once it comes back online', () => {
		if (!canSyncBoth) {
			return;
		}
		clearObsidianErrors(VAULT_A);
		clearObsidianErrors(VAULT_B);

		// Simulate vault B going offline by pausing its sync engine.
		runObsidian(['command', 'id=vaultshare:pause-sync'], VAULT_B);
		expect(getLivePluginStatus(VAULT_B).paused).toBe(true);

		const contentA = '# Offline A\nwritten while vault B was offline\n';
		evalObsidianJson(
			`await app.vault.create(${JSON.stringify(offlineANote)}, ${JSON.stringify(contentA)});
			return true;`,
			VAULT_A,
		);
		syncVault(VAULT_A);
		expect(waitForPendingDrain(VAULT_A).drained).toBe(true);

		const contentB = '# Offline B\nwritten locally on vault B while offline\n';
		evalObsidianJson(
			`const dir = app.vault.getAbstractFileByPath(${JSON.stringify(scratchDir)});
			if (!dir) await app.vault.createFolder(${JSON.stringify(scratchDir)});
			await app.vault.create(${JSON.stringify(offlineBNote)}, ${JSON.stringify(contentB)});
			return true;`,
			VAULT_B,
		);

		// While offline, neither side should have received the other's new note.
		expect(readVaultText(VAULT_B, offlineANote)).toBeNull();
		expect(readVaultText(VAULT_A, offlineBNote)).toBeNull();

		// Bring vault B back online and flush both vaults.
		runObsidian(['command', 'id=vaultshare:resume-sync'], VAULT_B);
		expect(getLivePluginStatus(VAULT_B).paused).toBe(false);
		syncVault(VAULT_B);
		expect(waitForPendingDrain(VAULT_B).drained).toBe(true);

		const arrivedB = waitForFileText(VAULT_B, offlineANote, contentA);
		expect(arrivedB.matched).toBe(true);

		syncVault(VAULT_A);
		expect(waitForPendingDrain(VAULT_A).drained).toBe(true);
		const arrivedA = waitForFileText(VAULT_A, offlineBNote, contentB);
		expect(arrivedA.matched).toBe(true);

		expect(getLivePluginStatus(VAULT_A).conflictsTotal).toBe(initialConflictsA);
		expect(getLivePluginStatus(VAULT_B).conflictsTotal).toBe(initialConflictsB);
		expect(getObsidianErrors(VAULT_A)).toBe('');
		expect(getObsidianErrors(VAULT_B)).toBe('');
	});

	it('flushes all dirty files (including unsaved editor edits) on desktop quit', () => {
		if (!canSyncBoth) {
			return;
		}
		clearObsidianErrors(VAULT_A);
		clearObsidianErrors(VAULT_B);

		const newFileContent = '# Quit Flush New\ncreated right before quit\n';
		const initialEditorContent = '# Quit Flush Editor\nbefore edit\n';
		const unsavedEditorContent = '# Quit Flush Editor\nunsaved edit flushed on quit\n';

		// Create the base editor note and sync it first so we test an unsaved in-editor change.
		evalObsidianJson(
			`await app.vault.create(${JSON.stringify(quitDirtyEditorNote)}, ${JSON.stringify(initialEditorContent)});
			return true;`,
			VAULT_A,
		);
		syncVault(VAULT_A);
		expect(waitForPendingDrain(VAULT_A).drained).toBe(true);
		syncVault(VAULT_B);
		expect(waitForFileText(VAULT_B, quitDirtyEditorNote, initialEditorContent).matched).toBe(true);

		// Open the note in vault A, make an unsaved editor edit, create a second dirty file,
		// and immediately trigger Obsidian's workspace 'quit' event with its Tasks queue.
		const quitResult = evalObsidianJson<{ taskCount: number; hasPrevQuitLogs: boolean }>(
			`const f = app.vault.getAbstractFileByPath(${JSON.stringify(quitDirtyEditorNote)});
			if (!f) throw new Error('quit editor note missing');
			const leaf = app.workspace.getLeaf('tab');
			await leaf.openFile(f, { state: { mode: 'source', source: true } });
			if (leaf.view?.editor) {
				leaf.view.editor.setValue(${JSON.stringify(unsavedEditorContent)});
			} else {
				throw new Error('MarkdownView editor not available for quit flush test');
			}
			await app.vault.create(${JSON.stringify(quitDirtyNewNote)}, ${JSON.stringify(newFileContent)});

			const promises = [];
			const tasks = {
				add: (fn) => {
					promises.push(Promise.resolve().then(fn));
				},
				addPromise: (p) => {
					promises.push(Promise.resolve(p));
				},
			};
			app.workspace.trigger('quit', tasks);
			await Promise.all(promises);

			const prevLogs = app.loadLocalStorage?.('vaultshare:prevQuitLogs') ?? null;
			return { taskCount: promises.length, hasPrevQuitLogs: prevLogs !== null };`,
			VAULT_A,
		);

		expect(quitResult.taskCount).toBeGreaterThan(0);
		expect(quitResult.hasPrevQuitLogs).toBe(true);

		// Restore active state on vault A for subsequent cleanup.
		evalObsidianJson(
			`await app.plugins.plugins['vaultshare']?.getBridge?.()?.setUserActive?.(true);
			return true;`,
			VAULT_A,
		);

		// Peer vault B must receive both dirty files from Google Drive.
		syncVault(VAULT_B);
		expect(waitForPendingDrain(VAULT_B).drained).toBe(true);
		expect(waitForFileText(VAULT_B, quitDirtyNewNote, newFileContent).matched).toBe(true);
		expect(waitForFileText(VAULT_B, quitDirtyEditorNote, unsavedEditorContent).matched).toBe(true);

		expect(getLivePluginStatus(VAULT_A).conflictsTotal).toBe(initialConflictsA);
		expect(getLivePluginStatus(VAULT_B).conflictsTotal).toBe(initialConflictsB);
		expect(getObsidianErrors(VAULT_A)).toBe('');
		expect(getObsidianErrors(VAULT_B)).toBe('');
	});
});
