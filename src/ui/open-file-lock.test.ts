/**
 * Unit tests for the open-file lock: nested locks on one path keep the editor
 * read-only until the last holder releases.
 *
 * @packageDocumentation
 */

import { type App, TextFileView } from 'obsidian';
import { describe, expect, it, vi } from 'vitest';
import { EditorState } from '@codemirror/state';
import { EditorView } from '@codemirror/view';
import { lockEditorEffect, OpenFileLocker, openFileLockExtension } from './open-file-lock';

interface FakeLeaf {
	view: TextFileView;
	overlays: { removed: boolean }[];
	dispatch: ReturnType<typeof vi.fn>;
	saves: number;
}

function makeLeaf(path: string, save: () => Promise<void> = () => Promise.resolve()): FakeLeaf {
	const overlays: { removed: boolean }[] = [];
	const dispatch = vi.fn();
	const overlayEl = (): HTMLElement => {
		const state = { removed: false };
		overlays.push(state);
		const el = {
			createDiv: () => el,
			createSpan: () => el,
			remove: () => {
				state.removed = true;
			},
		};
		return el as unknown as HTMLElement;
	};
	const leaf: FakeLeaf = { view: undefined as unknown as TextFileView, overlays, dispatch, saves: 0 };
	leaf.view = Object.assign(Object.create(TextFileView.prototype) as TextFileView, {
		file: { path },
		containerEl: { createDiv: overlayEl },
		save: () => {
			leaf.saves++;
			return save();
		},
		editor: { cm: { dispatch } },
	});
	return leaf;
}

function makeApp(leaves: FakeLeaf[]): App {
	return {
		workspace: {
			iterateAllLeaves: (cb: (leaf: { view: TextFileView }) => void) => {
				for (const leaf of leaves) {
					cb({ view: leaf.view });
				}
			},
		},
	} as unknown as App;
}

/** Number of overlays still shown on leaf. */
function shownOverlays(leaf: FakeLeaf): number {
	return leaf.overlays.filter((o) => !o.removed).length;
}

describe('OpenFileLocker', () => {
	it('keeps a nested lock read-only until the outer holder releases', async () => {
		const leaf = makeLeaf('n.md');
		const locker = new OpenFileLocker(makeApp([leaf]));
		let shownAfterInner = -1;
		let unlocksAfterInner = -1;
		await locker.withLock('n.md', async () => {
			await locker.withLock('n.md', () => Promise.resolve());
			shownAfterInner = shownOverlays(leaf);
			unlocksAfterInner = leaf.dispatch.mock.calls.length;
		});
		expect(shownAfterInner).toBe(1);
		expect(unlocksAfterInner).toBe(1); // only the initial read-only dispatch
		expect(leaf.overlays).toHaveLength(1);
		expect(shownOverlays(leaf)).toBe(0);
		expect(leaf.dispatch).toHaveBeenCalledTimes(2); // lock, then unlock
	});

	it('unlocks after a failing callback and runs without leaves', async () => {
		const leaf = makeLeaf('n.md');
		const locker = new OpenFileLocker(makeApp([leaf]));
		await expect(
			locker.withLock('n.md', () => Promise.reject(new Error('boom'))),
		).rejects.toThrow('boom');
		expect(shownOverlays(leaf)).toBe(0);
		const ran = vi.fn(() => Promise.resolve());
		await locker.withLock('other.md', ran);
		expect(ran).toHaveBeenCalledOnce();
		await locker.withLock('n.md', () => Promise.resolve());
		expect(leaf.overlays).toHaveLength(2);
		expect(shownOverlays(leaf)).toBe(0);
	});

	it('locks a leaf opened during the lock, and never re-saves a locked leaf', async () => {
		const first = makeLeaf('n.md');
		const leaves = [first];
		const locker = new OpenFileLocker(makeApp(leaves));
		const second = makeLeaf('n.md');
		await locker.withLock('n.md', async () => {
			leaves.push(second); // the user opens n.md in a new split
			await locker.withLock('n.md', () => {
				expect(shownOverlays(second)).toBe(1);
				return Promise.resolve();
			});
			expect(shownOverlays(second)).toBe(1); // still held by the outer lock
		});
		expect(first.saves).toBe(1);
		expect(second.saves).toBe(1);
		expect(shownOverlays(first)).toBe(0);
		expect(shownOverlays(second)).toBe(0);
	});

	it('runs a nested holder only after the first flush finishes', async () => {
		let finishFlush: () => void = () => undefined;
		const flush = new Promise<void>((resolve) => {
			finishFlush = resolve;
		});
		const leaf = makeLeaf('n.md', () => flush);
		const locker = new OpenFileLocker(makeApp([leaf]));
		const order: string[] = [];
		const outer = locker.withLock('n.md', () => {
			order.push('outer');
			return Promise.resolve();
		});
		const inner = locker.withLock('n.md', () => {
			order.push('inner');
			return Promise.resolve();
		});
		await Promise.resolve();
		expect(order).toEqual([]);
		finishFlush();
		await Promise.all([outer, inner]);
		expect(order.sort()).toEqual(['inner', 'outer']);
		expect(leaf.saves).toBe(1);
	});
});

/**
 * The lock against a real CodeMirror state carrying Obsidian's own
 * `contenteditable: "true"` content attribute, which overrides `editable` in
 * the DOM: the lock's attribute must come first (highest precedence wins).
 */
describe('lockEditorEffect', () => {
	const obsidianLike = EditorView.contentAttributes.of({ contenteditable: 'true' });
	const contentEditable = (state: EditorState): string | undefined => {
		for (const attrs of state.facet(EditorView.contentAttributes)) {
			const value = typeof attrs === 'function' ? undefined : attrs.contenteditable;
			if (value !== undefined) {
				return value;
			}
		}
		return undefined;
	};

	it.each([
		{ name: 'locked', locked: true, editable: false, readOnly: true, attr: 'false' },
		{ name: 'unlocked again', locked: false, editable: true, readOnly: false, attr: 'true' },
	])('$name', ({ locked, editable, readOnly, attr }) => {
		let state = EditorState.create({ extensions: [obsidianLike, openFileLockExtension] });
		state = state.update({ effects: lockEditorEffect(true) }).state;
		if (!locked) {
			state = state.update({ effects: lockEditorEffect(false) }).state;
		}
		expect(state.facet(EditorView.editable)).toBe(editable);
		expect(state.readOnly).toBe(readOnly);
		expect(contentEditable(state)).toBe(attr);
	});
});
