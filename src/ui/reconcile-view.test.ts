/**
 * Unit tests for `ReconcileView` empty state, conflict list rendering,
 * mergeable gating, and error handling.
 *
 * @packageDocumentation
 */

import { Events, MarkdownView, type WorkspaceLeaf } from 'obsidian';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type VaultSharePlugin from '../main';
import type { ConflictItem } from '../settings.generated';
import { getRecordedNotices, makeTFile, resetRecordedNotices } from '../test-helpers';
import { ReconcileView } from './reconcile-view';

describe('ReconcileView', () => {
	beforeEach(() => {
		resetRecordedNotices();
	});
	it('renders empty state when there are no conflicts', async () => {
		const events = new Events();
		const plugin = {
			isEngineStarted: () => true,
			getBridge: () => ({
				on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
				listConflicts: vi.fn(() => Promise.resolve([] as ConflictItem[])),
			}),
		} as unknown as VaultSharePlugin;

		const view = new ReconcileView({} as WorkspaceLeaf, plugin);
		await view.onOpen();
		expect(view.contentEl.textContent).toContain('All clear.');
		await view.onClose();
	});

	it.each([
		{ name: 'shows button when mergeable is true', mergeable: true },
		{ name: 'hides button when mergeable is false', mergeable: false },
	])('gates "Merge all versions" on item.mergeable ($name)', async ({ mergeable }) => {
		const item: ConflictItem = {
			path: 'notes/a.md',
			kind: 'versions',
			summary: '2 versions',
			detectedAtMs: 1_700_000_000_000,
			mergeable,
			candidates: [
				{ source: 'local', name: 'a.md', mimeType: 'text/markdown', modifiedTime: '2026-12-01T00:00:00Z', size: 10 },
				{ source: 'drive', fileId: 'd-1', name: 'a.md', mimeType: 'text/markdown', modifiedTime: '2026-12-01T00:01:00Z', size: 12 },
			],
		};
		const plugin = {
			isEngineStarted: () => true,
			getBridge: () => ({
				on: () => ({}),
				listConflicts: vi.fn(() => Promise.resolve([item])),
			}),
		} as unknown as VaultSharePlugin;

		const view = new ReconcileView({} as WorkspaceLeaf, plugin);
		await view.onOpen();
		expect(view.contentEl.textContent).toContain('notes/a.md');
		if (mergeable) {
			expect(view.contentEl.textContent).toContain('Merge all versions');
		} else {
			expect(view.contentEl.textContent).not.toContain('Merge all versions');
		}
		expect(view.contentEl.textContent).not.toContain('Skip');
		await view.onClose();
	});

	it('renders an error card when listConflicts rejects', async () => {
		const plugin = {
			isEngineStarted: () => true,
			getBridge: () => ({
				on: () => ({}),
				listConflicts: () => Promise.reject(new Error('rpc failed')),
			}),
		} as unknown as VaultSharePlugin;

		const view = new ReconcileView({} as WorkspaceLeaf, plugin);
		await view.onOpen();
		expect(view.contentEl.textContent).toContain('Failed to load conflicts: rpc failed');
		await view.onClose();
	});

	it('warns for non-.md marker conflicts without Open in editor, and opens .md in source mode', async () => {
		const mdItem: ConflictItem = {
			path: 'notes/conflict.md',
			kind: 'markers',
			summary: 'Unresolved markers',
			detectedAtMs: 1_700_000_000_000,
			mergeable: false,
			candidates: [],
		};
		const txtItem: ConflictItem = {
			path: 'data/config.txt',
			kind: 'markers',
			summary: 'Unresolved markers',
			detectedAtMs: 1_700_000_000_000,
			mergeable: false,
			candidates: [],
		};
		const clearMarkerConflict = vi.fn(() => Promise.resolve());
		const navigateForward = vi.fn();
		const openFile = vi.fn(() => Promise.resolve());
		const mdFile = makeTFile('notes/conflict.md');
		const mdView = Object.create(MarkdownView.prototype) as MarkdownView;
		mdView.editor = {} as MarkdownView['editor'];
		const leaf = { openFile, view: mdView };
		const plugin = {
			isEngineStarted: () => true,
			getMarkerNavigator: () => ({ navigateForward }),
			getBridge: () => ({
				on: () => ({}),
				listConflicts: vi.fn(() => Promise.resolve([mdItem, txtItem])),
				clearMarkerConflict,
			}),
		} as unknown as VaultSharePlugin;

		const view = new ReconcileView({} as WorkspaceLeaf, plugin);
		(view as unknown as { app: unknown }).app = {
			vault: {
				getAbstractFileByPath: (p: string) => (p === 'notes/conflict.md' ? mdFile : null),
			},
			workspace: {
				getLeaf: () => leaf,
			},
		};
		await view.onOpen();

		const buttons = () => [...view.contentEl.querySelectorAll<HTMLButtonElement>('button')];
		// First conflict is .md: shows Open in editor and Mark resolved.
		expect(view.contentEl.textContent).toContain('Conflict 1 of 2');
		expect(buttons().some((b) => b.textContent === 'Open in editor')).toBe(true);
		expect(buttons().some((b) => b.textContent === 'Mark resolved')).toBe(true);
		expect(view.contentEl.querySelector('.vaultshare-warning')).toBeNull();

		// Open in editor opens .md in source mode and navigates forward.
		buttons().find((b) => b.textContent === 'Open in editor')?.click();
		await Promise.resolve();
		await Promise.resolve();
		expect(openFile).toHaveBeenCalledWith(mdFile, { state: { mode: 'source', source: true } });
		expect(navigateForward).toHaveBeenCalledWith(mdView.editor, mdView);

		// Next -> non-.md: omits Open in editor, shows external-editor warning, keeps Mark resolved.
		buttons().find((b) => b.textContent === 'Next')?.click();
		expect(view.contentEl.textContent).toContain('Conflict 2 of 2');
		expect(view.contentEl.textContent).toContain('data/config.txt');
		expect(buttons().some((b) => b.textContent === 'Open in editor')).toBe(false);
		expect(view.contentEl.querySelector('.vaultshare-warning')?.textContent).toContain('external editor');

		buttons().find((b) => b.textContent === 'Mark resolved')?.click();
		await Promise.resolve();
		await Promise.resolve();
		expect(clearMarkerConflict).toHaveBeenCalledWith('data/config.txt');

		// Previous wraps back to .md conflict.
		buttons().find((b) => b.textContent === 'Previous')?.click();
		expect(view.contentEl.textContent).toContain('Conflict 1 of 2');

		await view.onClose();
	});

	it('previews text/binary/error, labels trashed Drive candidate, requires two-step delete, and reloads on globalStatus change', async () => {
		const events = new Events();
		let currentItem: ConflictItem = {
			path: 'notes/a.md',
			kind: 'versions',
			summary: '2 versions',
			detectedAtMs: 1_700_000_000_000,
			mergeable: true,
			candidates: [
				{ source: 'local', name: 'a.md', mimeType: 'text/markdown', modifiedTime: '2026-12-01T00:00:00Z', size: 10 },
				{ source: 'drive', fileId: 'd-12345678', name: 'a.md', mimeType: 'image/png', modifiedTime: '2026-12-01T00:01:00Z', size: 20, trashed: true },
			],
		};
		const listConflicts = vi.fn(() => Promise.resolve([currentItem]));
		const getConflictContent = vi
			.fn()
			.mockResolvedValueOnce({ text: 'hello local', isBinary: false, mimeType: 'text/markdown', size: 10 })
			.mockResolvedValueOnce({ isBinary: true, mimeType: 'image/png', size: 20 })
			.mockRejectedValueOnce(new Error('preview failed'));
		const resolveVersionConflict = vi
			.fn()
			.mockRejectedValueOnce(new Error('merge overlap'))
			.mockResolvedValueOnce(undefined)
			.mockResolvedValueOnce(undefined)
			.mockResolvedValueOnce(undefined);

		const plugin = {
			isEngineStarted: () => true,
			getBridge: () => ({
				on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
				listConflicts,
				getConflictContent,
				resolveVersionConflict,
			}),
		} as unknown as VaultSharePlugin;

		const view = new ReconcileView({} as WorkspaceLeaf, plugin);
		await view.onOpen();

		expect(view.contentEl.textContent).toContain('10 bytes • Modified 2026-12-01T00:00:00Z');
		expect(view.contentEl.textContent).toContain('20 bytes • Modified 2026-12-01T00:01:00Z • Trashed');

		const buttons = () => [...view.contentEl.querySelectorAll<HTMLButtonElement>('button')];
		// Trashed Drive candidate uses "Restore Drive version" and calls winner='drive'.
		const restoreBtn = buttons().find((b) => b.textContent === 'Restore Drive version');
		expect(restoreBtn).toBeDefined();

		// Preview text, binary, and error.
		buttons().filter((b) => b.textContent === 'Preview')[0]?.click();
		await Promise.resolve();
		await Promise.resolve();
		expect(view.contentEl.textContent).toContain('hello local');

		buttons().filter((b) => b.textContent === 'Preview')[1]?.click();
		await Promise.resolve();
		await Promise.resolve();
		expect(view.contentEl.textContent).toContain('Binary preview unavailable (image/png, 20 bytes).');

		buttons().filter((b) => b.textContent === 'Preview')[0]?.click();
		await Promise.resolve();
		await Promise.resolve();
		expect(getRecordedNotices().some((n) => n.message.includes('Failed to load preview: preview failed') && n.duration === 0)).toBe(true);

		// Failed merge keeps conflict listed and emits persistent Notice.
		buttons().find((b) => b.textContent === 'Merge all versions')?.click();
		await Promise.resolve();
		await Promise.resolve();
		expect(resolveVersionConflict).toHaveBeenCalledWith({ path: 'notes/a.md', winner: 'merge', driveFileId: undefined });
		expect(getRecordedNotices().some((n) => n.message.includes('Resolution failed: merge overlap') && n.duration === 0)).toBe(true);
		expect(view.contentEl.textContent).toContain('notes/a.md');

		// Restore Drive version sends winner='drive' and fileId.
		restoreBtn?.click();
		for (let i = 0; i < 6; i++) {
			await Promise.resolve();
		}
		expect(resolveVersionConflict).toHaveBeenLastCalledWith({
			path: 'notes/a.md',
			winner: 'drive',
			driveFileId: 'd-12345678',
		});

		// Keep local sends undefined driveFileId when only trashed Drive copy exists.
		buttons().find((b) => b.textContent === 'Keep local')?.click();
		for (let i = 0; i < 6; i++) {
			await Promise.resolve();
		}
		expect(resolveVersionConflict).toHaveBeenLastCalledWith({ path: 'notes/a.md', winner: 'local', driveFileId: undefined });

		// Two-step Delete everywhere confirmation: 1st click arms ("Confirm delete"), preserved across heartbeat and preview.
		const callsBeforeArm = resolveVersionConflict.mock.calls.length;
		buttons().find((b) => b.textContent === 'Delete everywhere')?.click();
		expect(resolveVersionConflict.mock.calls.length).toBe(callsBeforeArm);
		const armedBtn = buttons().find((b) => b.textContent === 'Confirm delete');
		expect(armedBtn).toBeDefined();
		expect(armedBtn?.classList.contains('mod-warning')).toBe(true);

		// Harmless globalStatus heartbeat preserves armed state and skips redundant DOM rebuild.
		const countBefore = listConflicts.mock.calls.length;
		events.trigger('globalStatus');
		await Promise.resolve();
		await Promise.resolve();
		expect(listConflicts.mock.calls.length).toBe(countBefore + 1);
		expect(buttons().find((b) => b.textContent === 'Confirm delete')).toBe(armedBtn);

		// Second click executes delete.
		armedBtn?.click();
		for (let i = 0; i < 6; i++) {
			await Promise.resolve();
		}
		expect(resolveVersionConflict).toHaveBeenLastCalledWith({ path: 'notes/a.md', winner: 'delete', driveFileId: undefined });

		// Updated conflict list triggers re-render on globalStatus.
		currentItem = { ...currentItem, summary: 'updated summary' };
		events.trigger('globalStatus');
		await Promise.resolve();
		await Promise.resolve();
		expect(view.contentEl.textContent).toContain('updated summary');

		await view.onClose();
	});

	it('sends smallest non-trashed driveFileId on Keep local and disarms delete when switching selection', async () => {
		const item1: ConflictItem = {
			path: 'notes/first.md',
			kind: 'versions',
			summary: '3 versions',
			detectedAtMs: 1_700_000_000_000,
			mergeable: false,
			candidates: [
				{ source: 'local', name: 'first.md', mimeType: 'text/markdown', modifiedTime: '2026-12-01T00:00:00Z', size: 10 },
				{ source: 'drive', fileId: 'd-000', name: 'first.md', mimeType: 'text/markdown', modifiedTime: '2026-12-01T00:00:30Z', size: 10, trashed: true },
				{ source: 'drive', fileId: 'd-b2', name: 'first.md', mimeType: 'text/markdown', modifiedTime: '2026-12-01T00:01:00Z', size: 11 },
				{ source: 'drive', fileId: 'd-a1', name: 'first.md', mimeType: 'text/markdown', modifiedTime: '2026-12-01T00:02:00Z', size: 12 },
			],
		};
		const item2: ConflictItem = {
			path: 'notes/second.md',
			kind: 'versions',
			summary: '2 versions',
			detectedAtMs: 1_700_000_000_000,
			mergeable: false,
			candidates: [
				{ source: 'local', name: 'second.md', mimeType: 'text/markdown', modifiedTime: '2026-12-01T00:00:00Z', size: 5 },
			],
		};
		const resolveVersionConflict = vi.fn(() => Promise.resolve());
		const plugin = {
			isEngineStarted: () => true,
			getBridge: () => ({
				on: () => ({}),
				listConflicts: vi.fn(() => Promise.resolve([item1, item2])),
				resolveVersionConflict,
			}),
		} as unknown as VaultSharePlugin;

		const view = new ReconcileView({} as WorkspaceLeaf, plugin);
		await view.onOpen();
		const buttons = () => [...view.contentEl.querySelectorAll<HTMLButtonElement>('button')];

		// Arm Delete everywhere on first.md, then switch to second.md via Next -> disarms.
		buttons().find((b) => b.textContent === 'Delete everywhere')?.click();
		expect(buttons().some((b) => b.textContent === 'Confirm delete')).toBe(true);
		buttons().find((b) => b.textContent === 'Next')?.click();
		expect(buttons().some((b) => b.textContent === 'Confirm delete')).toBe(false);
		expect(buttons().some((b) => b.textContent === 'Delete everywhere')).toBe(true);

		// Switch back to first.md and click Keep local -> picks smallest non-trashed driveFileId ('d-a1').
		buttons().find((b) => b.textContent === 'Previous')?.click();
		buttons().find((b) => b.textContent === 'Keep local')?.click();
		for (let i = 0; i < 6; i++) {
			await Promise.resolve();
		}
		expect(resolveVersionConflict).toHaveBeenCalledWith({
			path: 'notes/first.md',
			winner: 'local',
			driveFileId: 'd-a1',
		});

		await view.onClose();
	});

	it('supports bulk Apply all N deletions with two-step confirmation, failure notices, and mid-loop guards', async () => {
		const missing1: ConflictItem = {
			path: 'notes/m1.md',
			kind: 'missing',
			summary: 'Deleted locally',
			detectedAtMs: 1,
			mergeable: false,
			candidates: [],
		};
		const missing2: ConflictItem = {
			path: 'notes/m2.md',
			kind: 'missing',
			summary: 'Deleted locally',
			detectedAtMs: 2,
			mergeable: false,
			candidates: [],
		};
		let remaining = [missing1, missing2];
		const resolveVersionConflict = vi
			.fn()
			.mockResolvedValueOnce(undefined)
			.mockRejectedValueOnce(new Error('drive 500'));
		const plugin = {
			isEngineStarted: () => true,
			getBridge: () => ({
				on: () => ({}),
				listConflicts: vi.fn(() => Promise.resolve(remaining)),
				resolveVersionConflict,
			}),
		} as unknown as VaultSharePlugin;

		const view = new ReconcileView({} as WorkspaceLeaf, plugin);
		await view.onOpen();
		const buttons = () => [...view.contentEl.querySelectorAll<HTMLButtonElement>('button')];

		const bulkBtn = buttons().find((b) => b.textContent === 'Apply all 2 deletions');
		expect(bulkBtn).toBeDefined();
		bulkBtn?.click();
		expect(resolveVersionConflict).not.toHaveBeenCalled();

		const confirmBulk = buttons().find((b) => b.textContent === 'Confirm delete 2 files');
		expect(confirmBulk).toBeDefined();
		expect(confirmBulk?.classList.contains('mod-warning')).toBe(true);

		remaining = [missing2];
		confirmBulk?.click();
		for (let i = 0; i < 8; i++) {
			await Promise.resolve();
		}
		expect(resolveVersionConflict).toHaveBeenNthCalledWith(1, { path: 'notes/m1.md', winner: 'delete' });
		expect(resolveVersionConflict).toHaveBeenNthCalledWith(2, { path: 'notes/m2.md', winner: 'delete' });
		expect(
			getRecordedNotices().some(
				(n) => n.message.includes('Bulk delete failed for 1 file(s)') && n.duration === 0,
			),
		).toBe(true);

		await view.onClose();
	});

	it('guards pre-start, serializes concurrent loadConflicts, pauses auto-reload while busy, and ignores post-close results', async () => {
		const events = new Events();
		let started = false;
		let resolveList!: (items: ConflictItem[]) => void;
		const listConflicts = vi.fn(
			() =>
				new Promise<ConflictItem[]>((r) => {
					resolveList = r;
				}),
		);
		let resolveSlowResolve!: () => void;
		const resolveVersionConflict = vi.fn(
			() =>
				new Promise<void>((r) => {
					resolveSlowResolve = r;
				}),
		);
		const plugin = {
			isEngineStarted: () => started,
			getBridge: () => ({
				on: (name: string, cb: (...data: unknown[]) => unknown) => events.on(name, cb),
				listConflicts,
				resolveVersionConflict,
			}),
		} as unknown as VaultSharePlugin;

		const view = new ReconcileView({} as WorkspaceLeaf, plugin);
		await view.onOpen();
		expect(listConflicts).not.toHaveBeenCalled();
		expect(view.contentEl.textContent).toContain('Waiting for sync engine to start...');

		started = true;
		// Trigger two concurrent globalStatus reloads -> serialized single-flight + pending rerun.
		events.trigger('globalStatus');
		events.trigger('globalStatus');
		expect(listConflicts).toHaveBeenCalledTimes(1);

		const item: ConflictItem = {
			path: 'notes/busy.md',
			kind: 'versions',
			summary: '2 versions',
			detectedAtMs: 1,
			mergeable: false,
			candidates: [
				{ source: 'local', name: 'busy.md', mimeType: 'text/markdown', modifiedTime: '2026-12-01T00:00:00Z', size: 1 },
			],
		};
		resolveList([item]);
		await Promise.resolve();
		await Promise.resolve();
		expect(listConflicts).toHaveBeenCalledTimes(2);
		resolveList([item]);
		await Promise.resolve();
		await Promise.resolve();

		// While resolveVersionConflict is in flight (busy=true), globalStatus does not auto-reload.
		const buttons = () => [...view.contentEl.querySelectorAll<HTMLButtonElement>('button')];
		buttons().find((b) => b.textContent === 'Keep local')?.click();
		const callsDuringBusy = listConflicts.mock.calls.length;
		events.trigger('globalStatus');
		expect(listConflicts.mock.calls.length).toBe(callsDuringBusy);

		// Closing mid-resolve ignores post-await cleanup cleanly.
		await view.onClose();
		resolveSlowResolve();
		for (let i = 0; i < 6; i++) {
			await Promise.resolve();
		}
		expect(listConflicts.mock.calls.length).toBe(callsDuringBusy);
	});
});
