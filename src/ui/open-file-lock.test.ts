/**
 * Unit tests for the open-file lock: nested locks on one path keep the editor
 * read-only until the last holder releases.
 *
 * @packageDocumentation
 */

import type { App, TextFileView } from 'obsidian';
import { describe, expect, it, vi } from 'vitest';
import { EditorState } from '@codemirror/state';
import { EditorView } from '@codemirror/view';
import { makeTextFileView, makeWorkspaceApp } from '../test-helpers';
import { lockEditorEffect, OpenFileLocker, openFileLockExtension } from './open-file-lock';

interface FakeLeaf {
	view: TextFileView;
	overlays: { removed: boolean }[];
	dispatch: ReturnType<typeof vi.fn>;
	focus: ReturnType<typeof vi.fn>;
	saves: number;
	/** What the view's document reports as focused: body, inside the view, or elsewhere. */
	focusedAt: 'body' | 'inside' | 'elsewhere';
}

function makeLeaf(path: string, save: () => Promise<void> = () => Promise.resolve()): FakeLeaf {
	const overlays: { removed: boolean }[] = [];
	const dispatch = vi.fn();
	const focus = vi.fn();
	const body = { tag: 'body' };
	const inside = { tag: 'inside' };
	const elsewhere = { tag: 'elsewhere' };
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
	const leaf: FakeLeaf = {
		view: undefined as unknown as TextFileView,
		overlays,
		dispatch,
		focus,
		saves: 0,
		focusedAt: 'body',
	};
	const ownerDocument = {
		body,
		get activeElement() {
			return { body, inside, elsewhere }[leaf.focusedAt];
		},
	};
	leaf.view = makeTextFileView({
		path,
		save: () => {
			leaf.saves++;
			return save();
		},
		extra: {
			containerEl: { createDiv: overlayEl, ownerDocument, contains: (el: unknown) => el === inside },
			editor: { cm: { dispatch, focus } },
		},
	});
	return leaf;
}

function makeApp(leaves: FakeLeaf[], active: () => FakeLeaf | null = () => null): App {
	return makeWorkspaceApp({
		getViews: () => leaves.map((l) => l.view),
		getActiveView: () => active()?.view ?? null,
	});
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

	it('locks and shows Synchronizing... overlay before view.save() and fn(), leaving unrelated leaves untouched', async () => {
		const order: string[] = [];
		const overlayClasses: string[] = [];
		const overlayTexts: string[] = [];
		const dispatch = vi.fn(() => {
			order.push('lock-dispatch');
		});
		const save = vi.fn(() => {
			order.push('save');
			return Promise.resolve();
		});
		const overlayEl = (opts?: { cls?: string }): HTMLElement => {
			if (opts?.cls) {
				overlayClasses.push(opts.cls);
			}
			const el = {
				createDiv: (childOpts?: { cls?: string; text?: string }) => {
					if (childOpts?.cls) {
						overlayClasses.push(childOpts.cls);
					}
					if (childOpts?.text) {
						overlayTexts.push(childOpts.text);
					}
					return el;
				},
				createSpan: (childOpts?: { cls?: string; text?: string }) => {
					if (childOpts?.cls) {
						overlayClasses.push(childOpts.cls);
					}
					if (childOpts?.text) {
						overlayTexts.push(childOpts.text);
					}
					return el;
				},
				remove: vi.fn(),
			};
			return el as unknown as HTMLElement;
		};
		const makePane = (path: string, paneSave: () => Promise<void>, paneDispatch: () => void) =>
			makeTextFileView({
				path,
				save: paneSave,
				extra: {
					containerEl: { createDiv: overlayEl, ownerDocument: { body: {}, activeElement: null }, contains: () => false },
					editor: { cm: { dispatch: paneDispatch, focus: vi.fn() } },
				},
			});
		const splitSave = vi.fn(() => {
			order.push('split-save');
			return Promise.resolve();
		});
		const splitDispatch = vi.fn(() => {
			order.push('split-dispatch');
		});
		const unrelatedSave = vi.fn(() => Promise.resolve());
		const unrelatedDispatch = vi.fn();
		const target = makePane('a.md', save, dispatch);
		const split = makePane('a.md', splitSave, splitDispatch);
		const other = makePane('b.md', unrelatedSave, unrelatedDispatch);

		const locker = new OpenFileLocker(
			makeWorkspaceApp({ getViews: () => [target, split, other], getActiveView: () => null }),
		);
		await locker.withLock('a.md', () => {
			order.push('fn');
			return Promise.resolve();
		});

		expect(overlayTexts).toContain('Synchronizing...');
		expect(overlayClasses.some((c) => c.includes('spinner'))).toBe(true);
		expect(order.indexOf('lock-dispatch')).toBeLessThan(order.indexOf('save'));
		expect(order.indexOf('split-dispatch')).toBeLessThan(order.indexOf('split-save'));
		expect(order.indexOf('save')).toBeLessThan(order.indexOf('fn'));
		expect(order.indexOf('split-save')).toBeLessThan(order.indexOf('fn'));
		expect(unrelatedSave).not.toHaveBeenCalled();
		expect(unrelatedDispatch).not.toHaveBeenCalled();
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

	it('reports isLocked(path), blocks capture-phase input events while locked, and removes listeners on unlock', async () => {
		const container = document.createElement('div');
		const dispatch = vi.fn();
		const view = makeTextFileView({
			path: 'locked.md',
			save: () => Promise.resolve(),
			extra: {
				containerEl: container,
				editor: { cm: { dispatch, focus: vi.fn() } },
			},
		});
		const locker = new OpenFileLocker(makeWorkspaceApp({ getViews: () => [view], getActiveView: () => null }));
		expect(locker.isLocked('locked.md')).toBe(false);

		const child = document.createElement('div');
		container.appendChild(child);

		let lockedInside = false;
		let blockedInside = false;
		let stoppedInside = false;
		child.addEventListener('keydown', () => {
			// Should not fire during capture block when stopPropagation is called.
		});

		await locker.withLock('locked.md', () => {
			lockedInside = locker.isLocked('locked.md');
			const keyEv = new KeyboardEvent('keydown', { key: 'a', cancelable: true, bubbles: true });
			const stopSpy = vi.spyOn(keyEv, 'stopPropagation');
			child.dispatchEvent(keyEv);
			blockedInside = keyEv.defaultPrevented;
			stoppedInside = stopSpy.mock.calls.length > 0;
			return Promise.resolve();
		});

		expect(lockedInside).toBe(true);
		expect(blockedInside).toBe(true);
		expect(stoppedInside).toBe(true);
		expect(locker.isLocked('locked.md')).toBe(false);

		const afterEv = new KeyboardEvent('keydown', { key: 'b', cancelable: true, bubbles: true });
		child.dispatchEvent(afterEv);
		expect(afterEv.defaultPrevented).toBe(false);
	});

	it('isolates per-handle cleanup errors during release and unlocks all handles on unlockAll()', async () => {
		const errSpy = vi.spyOn(console, 'error').mockImplementation(() => undefined);
		const first = makeLeaf('a.md');
		const second = makeLeaf('a.md');
		const other = makeLeaf('b.md');
		const locker = new OpenFileLocker(makeApp([first, second, other]));

		const throwingView = makeTextFileView({
			path: 'throw.md',
			save: () => Promise.resolve(),
			extra: {
				containerEl: {
					createDiv: () => {
						const el = {
							createDiv: () => el,
							createSpan: () => el,
							remove: () => {
								throw new Error('remove failed');
							},
						};
						return el;
					},
					ownerDocument: { body: {}, activeElement: null },
					contains: () => false,
				},
				editor: { cm: { dispatch: vi.fn(), focus: vi.fn() } },
			},
		});
		const healthyView = makeLeaf('throw.md');
		const isolatedLocker = new OpenFileLocker(
			makeWorkspaceApp({ getViews: () => [throwingView, healthyView.view], getActiveView: () => null }),
		);
		await isolatedLocker.withLock('throw.md', () => Promise.resolve());
		expect(errSpy).toHaveBeenCalled();
		expect(shownOverlays(healthyView)).toBe(0);
		expect(healthyView.dispatch).toHaveBeenCalledTimes(2);
		errSpy.mockRestore();

		// unlockAll() unlocks leaves held across multiple paths.
		let enterA!: () => void;
		let enterB!: () => void;
		const enteredA = new Promise<void>((r) => {
			enterA = r;
		});
		const enteredB = new Promise<void>((r) => {
			enterB = r;
		});
		let releaseA!: () => void;
		let releaseB!: () => void;
		const pA = locker.withLock('a.md', () => {
			enterA();
			return new Promise<void>((r) => {
				releaseA = r;
			});
		});
		const pB = locker.withLock('b.md', () => {
			enterB();
			return new Promise<void>((r) => {
				releaseB = r;
			});
		});
		await Promise.all([enteredA, enteredB]);
		expect(locker.isLocked('a.md')).toBe(true);
		expect(locker.isLocked('b.md')).toBe(true);
		expect(shownOverlays(first)).toBe(1);
		expect(shownOverlays(other)).toBe(1);

		locker.unlockAll();
		expect(locker.isLocked('a.md')).toBe(false);
		expect(locker.isLocked('b.md')).toBe(false);
		expect(shownOverlays(first)).toBe(0);
		expect(shownOverlays(other)).toBe(0);

		releaseA();
		releaseB();
		await Promise.all([pA, pB]);
	});
});

describe('focus after the lock', () => {
	it.each([
		{ name: 'active view, focus dropped to the body', active: true, focusedAt: 'body' as const, refocused: true },
		{ name: 'active view, focus still inside it', active: true, focusedAt: 'inside' as const, refocused: true },
		{ name: 'active view, user focused something else', active: true, focusedAt: 'elsewhere' as const, refocused: false },
		{ name: 'another view is active', active: false, focusedAt: 'body' as const, refocused: false },
	])('$name', async ({ active, focusedAt, refocused }) => {
		const leaf = makeLeaf('n.md');
		const locker = new OpenFileLocker(makeApp([leaf], () => (active ? leaf : null)));
		await locker.withLock('n.md', () => {
			leaf.focusedAt = focusedAt;
			return Promise.resolve();
		});
		expect(leaf.focus).toHaveBeenCalledTimes(refocused ? 1 : 0);
	});

	it('restores focus only when the last holder releases', async () => {
		const leaf = makeLeaf('n.md');
		const locker = new OpenFileLocker(makeApp([leaf], () => leaf));
		let focusAfterInner = -1;
		await locker.withLock('n.md', async () => {
			await locker.withLock('n.md', () => Promise.resolve());
			focusAfterInner = leaf.focus.mock.calls.length;
		});
		expect(focusAfterInner).toBe(0);
		expect(leaf.focus).toHaveBeenCalledTimes(1);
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
