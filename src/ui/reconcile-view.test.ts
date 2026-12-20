/**
 * Unit tests for `ReconcileView` empty state, conflict list rendering,
 * mergeable gating, and error handling.
 *
 * @packageDocumentation
 */

import { Events, type WorkspaceLeaf } from 'obsidian';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type VaultSharePlugin from '../main';
import type { ConflictItem } from '../settings.generated';
import { getRecordedNotices, resetRecordedNotices } from '../test-helpers';
import { ReconcileView } from './reconcile-view';

describe('ReconcileView', () => {
	beforeEach(() => {
		resetRecordedNotices();
	});
	it('renders empty state when there are no conflicts', async () => {
		const events = new Events();
		const plugin = {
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
		await view.onClose();
	});

	it('renders an error card when listConflicts rejects', async () => {
		const plugin = {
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

	it('warns for non-.md marker conflicts without Open in editor, and supports Open in editor for .md', async () => {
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
		const plugin = {
			getBridge: () => ({
				on: () => ({}),
				listConflicts: vi.fn(() => Promise.resolve([mdItem, txtItem])),
				clearMarkerConflict,
			}),
		} as unknown as VaultSharePlugin;

		const view = new ReconcileView({} as WorkspaceLeaf, plugin);
		await view.onOpen();

		const buttons = () => [...view.contentEl.querySelectorAll<HTMLButtonElement>('button')];
		// First conflict is .md: shows Open in editor and Mark resolved.
		expect(view.contentEl.textContent).toContain('Conflict 1 of 2');
		expect(buttons().some((b) => b.textContent === 'Open in editor')).toBe(true);
		expect(buttons().some((b) => b.textContent === 'Mark resolved')).toBe(true);
		expect(view.contentEl.querySelector('.vaultshare-warning')).toBeNull();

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

	it('previews text/binary/error, resolves versions, keeps conflict on error, and reloads on globalStatus', async () => {
		const events = new Events();
		const item: ConflictItem = {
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
		const listConflicts = vi.fn(() => Promise.resolve([item]));
		const getConflictContent = vi
			.fn()
			.mockResolvedValueOnce({ text: 'hello local', isBinary: false, mimeType: 'text/markdown', size: 10 })
			.mockResolvedValueOnce({ isBinary: true, mimeType: 'image/png', size: 20 })
			.mockRejectedValueOnce(new Error('preview failed'));
		const resolveVersionConflict = vi
			.fn()
			.mockRejectedValueOnce(new Error('merge overlap'))
			.mockResolvedValueOnce(undefined)
			.mockResolvedValueOnce(undefined);

		const plugin = {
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

		// Keep local and Delete everywhere pass expected winners.
		buttons().find((b) => b.textContent === 'Keep local')?.click();
		for (let i = 0; i < 6; i++) {
			await Promise.resolve();
		}
		expect(resolveVersionConflict).toHaveBeenLastCalledWith({ path: 'notes/a.md', winner: 'local', driveFileId: undefined });

		buttons().find((b) => b.textContent === 'Delete everywhere')?.click();
		for (let i = 0; i < 6; i++) {
			await Promise.resolve();
		}
		expect(resolveVersionConflict).toHaveBeenLastCalledWith({ path: 'notes/a.md', winner: 'delete', driveFileId: undefined });

		// globalStatus reloads conflict list.
		const countBefore = listConflicts.mock.calls.length;
		events.trigger('globalStatus');
		await Promise.resolve();
		await Promise.resolve();
		expect(listConflicts.mock.calls.length).toBe(countBefore + 1);

		await view.onClose();
	});
});
