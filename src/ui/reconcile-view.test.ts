/**
 * Unit tests for `ReconcileView` empty state, conflict list rendering,
 * mergeable gating, and error handling.
 *
 * @packageDocumentation
 */

import { Events, type WorkspaceLeaf } from 'obsidian';
import { describe, expect, it, vi } from 'vitest';
import type VaultSharePlugin from '../main';
import type { ConflictItem } from '../settings.generated';
import { ReconcileView } from './reconcile-view';

describe('ReconcileView', () => {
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
});
