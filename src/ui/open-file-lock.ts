/**
 * CodeMirror 6 read-only compartment lock and visual synchronizing overlay used
 * when Go Wasm writes to an actively open Obsidian note.
 *
 * @packageDocumentation
 */

import { type App, TextFileView } from 'obsidian';
import { Compartment, EditorState, Prec, type Extension, type StateEffect } from '@codemirror/state';
import { EditorView } from '@codemirror/view';

const lockCompartment = new Compartment();

/**
 * What a locked editor holds, at highest precedence. `editable` alone isn't
 * enough: Obsidian's editor sets `contenteditable: "true"` through
 * `EditorView.contentAttributes`, which overrides the value CodeMirror derives
 * from `editable`, so the DOM would stay typeable. `readOnly` also stops
 * keyboard commands and other edits that respect it.
 */
const lockedEditor: Extension = Prec.highest([
	EditorView.editable.of(false),
	EditorView.contentAttributes.of({ contenteditable: 'false' }),
	EditorState.readOnly.of(true),
]);

/**
 * CM6 editor extension that must be registered once during `Plugin.onload`
 * so open leaves can be toggled read-only during Go Wasm file writes. Unlocked,
 * it adds nothing.
 */
export const openFileLockExtension: Extension = lockCompartment.of([]);

/**
 * The effect that locks or unlocks an editor carrying
 * {@link openFileLockExtension}.
 *
 * @internal Exported for tests.
 */
export function lockEditorEffect(locked: boolean): StateEffect<unknown> {
	return lockCompartment.reconfigure(locked ? lockedEditor : []);
}

interface LockedLeafHandle {
	cm?: EditorView;
	overlayEl: HTMLElement;
	cleanupListeners: () => void;
	view: TextFileView;
}

const BLOCKED_INPUT_EVENTS = [
	'keydown',
	'keypress',
	'keyup',
	'beforeinput',
	'input',
	'paste',
	'drop',
] as const;

/** The leaves locked for one path, their flushes, and how many callers hold the lock. */
interface HeldLock {
	count: number;
	handles: LockedLeafHandle[];
	/** One settled-safe promise per locked leaf's flush (`view.save()`). */
	flushes: Promise<void>[];
}

/**
 * Acquires an editor read-only lock, visual overlay, and flush-save across all
 * split-pane leaves displaying `path` before executing a Go Wasm write callback.
 *
 * Locks on one path nest: Go may hold an early lock while a file opens and take
 * its usual late lock inside it. Each holder locks and flushes only the leaves
 * not locked yet (a leaf opened meanwhile), never re-saves a locked leaf (its
 * buffer may be older than a file Go just wrote), and waits for every flush in
 * progress. The leaves stay read-only, with one overlay each, until the last
 * holder releases.
 */
export class OpenFileLocker {
	private readonly app: App;
	private readonly held = new Map<string, HeldLock>();

	/** Creates an `OpenFileLocker` bound to the Obsidian workspace. */
	constructor(app: App) {
		this.app = app;
	}

	/** Reports whether at least one lock holder currently holds `path`. */
	isLocked(path: string): boolean {
		return this.held.has(path);
	}

	/**
	 * Locks every open leaf matching `path` (if any), flushes Obsidian's 2 s save
	 * buffer before `fn()` executes, and restores editability once the last
	 * holder of the lock on `path` is done.
	 */
	async withLock(path: string, fn: () => Promise<void>): Promise<void> {
		let lock = this.held.get(path);
		if (!lock) {
			lock = { count: 0, handles: [], flushes: [] };
			this.held.set(path, lock);
		}
		lock.count++;
		try {
			const fresh = this.lockLeaves(path, lock.handles);
			lock.handles.push(...fresh);
			const mine = fresh.map((handle) => handle.view.save());
			const earlier = lock.flushes;
			lock.flushes = [...earlier, ...mine.map((flush) => flush.catch(() => undefined))];
			await Promise.all([...earlier, ...mine]);
			await fn();
		} finally {
			this.release(path);
		}
	}

	/** Unlocks all currently held leaves (for example during plugin unload). */
	unlockAll(): void {
		const handles: LockedLeafHandle[] = [];
		for (const lock of this.held.values()) {
			handles.push(...lock.handles);
		}
		this.held.clear();
		for (const handle of handles) {
			this.unlockHandle(handle);
		}
	}

	/**
	 * Makes every leaf showing `path` that isn't in `locked` read-only, covers it
	 * with the overlay, and returns the new handles.
	 */
	private lockLeaves(path: string, locked: LockedLeafHandle[]): LockedLeafHandle[] {
		const handles: LockedLeafHandle[] = [];
		this.app.workspace.iterateAllLeaves((leaf) => {
			const view = leaf.view;
			if (
				view instanceof TextFileView &&
				view.file?.path === path &&
				!locked.some((handle) => handle.view === view)
			) {
				const cm = getEditorViewFromTextFileView(view);
				if (cm) {
					cm.dispatch({ effects: lockEditorEffect(true) });
				}
				const cleanupListeners = attachInputBlockers(view.containerEl);
				const overlayEl = attachSyncOverlay(view.containerEl);
				handles.push({ cm, overlayEl, cleanupListeners, view });
			}
		});
		return handles;
	}

	/** Drops one holder of the lock on `path`; the last one unlocks the leaves. */
	private release(path: string): void {
		const lock = this.held.get(path);
		if (!lock) {
			return;
		}
		lock.count--;
		if (lock.count > 0) {
			return;
		}
		this.held.delete(path);
		for (const handle of lock.handles) {
			this.unlockHandle(handle);
		}
	}

	private unlockHandle(handle: LockedLeafHandle): void {
		const run = (step: () => void): void => {
			try {
				step();
			} catch (err: unknown) {
				console.error('VaultShare failed to unlock leaf:', err);
			}
		};
		run(() => handle.cleanupListeners());
		run(() => handle.overlayEl.remove());
		run(() => handle.cm?.dispatch({ effects: lockEditorEffect(false) }));
		run(() => this.restoreFocus(handle));
	}

	/**
	 * Puts keyboard focus back into an unlocked editor: a locked editor can't
	 * hold focus, so the browser drops it (to the page body) and typing after
	 * the lock would go nowhere. Only for the active view, and only when nothing
	 * else took focus meanwhile (focus is on the body or still inside the view).
	 */
	private restoreFocus(handle: LockedLeafHandle): void {
		if (!handle.cm || this.app.workspace.getActiveViewOfType(TextFileView) !== handle.view) {
			return;
		}
		const container = handle.view.containerEl;
		const focused = container.ownerDocument.activeElement;
		if (focused && focused !== container.ownerDocument.body && !container.contains(focused)) {
			return;
		}
		handle.cm.focus();
	}
}

function getEditorViewFromTextFileView(view: TextFileView): EditorView | undefined {
	const maybeWithEditor = view as unknown as {
		editor?: { cm?: EditorView };
	};
	return maybeWithEditor.editor?.cm;
}

function attachSyncOverlay(containerEl: HTMLElement): HTMLElement {
	const overlay = containerEl.createDiv({ cls: 'vaultshare-lock-overlay' });
	overlay.createDiv({ cls: 'vaultshare-lock-spinner' });
	overlay.createSpan({ cls: 'vaultshare-lock-label', text: 'Synchronizing...' });
	return overlay;
}

function attachInputBlockers(containerEl: HTMLElement): () => void {
	if (typeof containerEl.addEventListener !== 'function') {
		return () => undefined;
	}
	const block = (ev: Event): void => {
		ev.preventDefault();
		ev.stopPropagation();
	};
	for (const type of BLOCKED_INPUT_EVENTS) {
		containerEl.addEventListener(type, block, { capture: true });
	}
	return () => {
		if (typeof containerEl.removeEventListener !== 'function') {
			return;
		}
		for (const type of BLOCKED_INPUT_EVENTS) {
			containerEl.removeEventListener(type, block, { capture: true });
		}
	};
}
