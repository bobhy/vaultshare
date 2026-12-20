/**
 * Live end-to-end Google Drive sync tests running against the signed-in test
 * account in `~/obsidian-test/test1` inside an isolated scratch folder.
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
	runObsidian,
} from './obsidian-cli';

/** Waits up to `timeoutMs` for `pendingWork` to reach 0 after flushing. */
function waitForPendingDrain(timeoutMs = 30_000): {
	drained: boolean;
	pendingWork: number;
	conflictsTotal: number;
} {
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
	);
}

describe('Live Google Drive End-to-End Sync', () => {
	const scratchDir = `_live-e2e-${Date.now()}`;
	const notePath = `${scratchDir}/note.md`;
	const renamedPath = `${scratchDir}/renamed.md`;
	let canSyncDrive = false;
	let initialConflicts = 0;

	beforeAll(() => {
		ensureLiveVaultReady();
		clearObsidianErrors();
		const status = getLivePluginStatus();
		canSyncDrive =
			status.loaded &&
			status.engineStarted &&
			!status.needsLogin &&
			!status.paused &&
			!status.awaitingInitialSync;
		initialConflicts = status.conflictsTotal;
	});

	afterAll(() => {
		try {
			evalObsidianJson(
				`const dir = app.vault.getAbstractFileByPath(${JSON.stringify(scratchDir)});
				if (dir) await app.vault.trash(dir, false);
				return true;`,
			);
			if (canSyncDrive) {
				runObsidian(['command', 'id=vaultshare:flush-pending-sync']);
				waitForPendingDrain(20_000);
			}
		} catch {
			// Best-effort cleanup of scratch folder on Drive and locally.
		}
	});

	it('creates, modifies, renames, and trashes a note end-to-end against Google Drive', () => {
		if (!canSyncDrive) {
			// Skip cleanly when test1 is signed out or paused.
			return;
		}
		clearObsidianErrors();

		// 1. Create folder + note and flush to Drive.
		evalObsidianJson(
			`await app.vault.createFolder(${JSON.stringify(scratchDir)});
			await app.vault.create(${JSON.stringify(notePath)}, '# E2E Create\\nhello drive\\n');
			return true;`,
		);
		runObsidian(['command', 'id=vaultshare:flush-pending-sync']);
		const afterCreate = waitForPendingDrain();
		expect(afterCreate.drained).toBe(true);
		expect(afterCreate.conflictsTotal).toBe(initialConflicts);

		// 2. Modify note and flush to Drive.
		evalObsidianJson(
			`const f = app.vault.getAbstractFileByPath(${JSON.stringify(notePath)});
			if (!f) throw new Error('note missing before modify');
			await app.vault.modify(f, '# E2E Modify\\nupdated content\\n');
			return true;`,
		);
		runObsidian(['command', 'id=vaultshare:flush-pending-sync']);
		const afterModify = waitForPendingDrain();
		expect(afterModify.drained).toBe(true);
		expect(afterModify.conflictsTotal).toBe(initialConflicts);

		// 3. Rename note and flush to Drive.
		evalObsidianJson(
			`const f = app.vault.getAbstractFileByPath(${JSON.stringify(notePath)});
			if (!f) throw new Error('note missing before rename');
			await app.fileManager.renameFile(f, ${JSON.stringify(renamedPath)});
			return true;`,
		);
		runObsidian(['command', 'id=vaultshare:flush-pending-sync']);
		const afterRename = waitForPendingDrain();
		expect(afterRename.drained).toBe(true);
		expect(afterRename.conflictsTotal).toBe(initialConflicts);

		// 4. Trash renamed note and flush to Drive.
		evalObsidianJson(
			`const f = app.vault.getAbstractFileByPath(${JSON.stringify(renamedPath)});
			if (!f) throw new Error('renamed note missing before trash');
			await app.vault.trash(f, false);
			return true;`,
		);
		runObsidian(['command', 'id=vaultshare:flush-pending-sync']);
		const afterTrash = waitForPendingDrain();
		expect(afterTrash.drained).toBe(true);
		expect(afterTrash.conflictsTotal).toBe(initialConflicts);

		expect(getObsidianErrors()).toBe('');
	});

	it('completes a manual Full Scan cleanly with zero JS errors', () => {
		if (!canSyncDrive) {
			return;
		}
		clearObsidianErrors();
		runObsidian(['command', 'id=vaultshare:run-full-scan']);

		const scanResult = evalObsidianJson<{ finished: boolean; scanned: number }>(
			`const p = app.plugins.plugins['vaultshare'];
			const deadline = Date.now() + 30_000;
			let sawActive = false;
			while (Date.now() < deadline) {
				const snap = await p.getBridge().getStatusSnapshot();
				if (snap.fullScan?.active) sawActive = true;
				if (!snap.fullScan?.active && (sawActive || snap.fullScan?.scanned >= 0)) {
					return { finished: true, scanned: Number(snap.fullScan?.scanned ?? 0) };
				}
				await new Promise((r) => setTimeout(r, 300));
			}
			return { finished: false, scanned: -1 };`,
		);
		expect(scanResult.finished).toBe(true);
		expect(getObsidianErrors()).toBe('');
	});
});
