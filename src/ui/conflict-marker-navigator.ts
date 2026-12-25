/**
 * Editor-side support for VaultShare N-way conflict markers (both Markdown
 * backtick-fenced markers and plain Git-style markers).
 *
 * @packageDocumentation
 */

import { type Editor, type MarkdownView, Notice, Platform, setIcon } from 'obsidian';
import { type Extension, type Range, StateEffect, StateField } from '@codemirror/state';
import {
	Decoration,
	type DecorationSet,
	EditorView,
	type Panel,
	type ViewUpdate,
	showPanel,
} from '@codemirror/view';

/** Opening conflict marker for `.md` files (inline backticks matching Go `merge.MarkerOpen`). */
export const MARKER_OPEN_BACKTICK = '`<<<<< conflict`';
/** Closing conflict marker for `.md` files (matching Go `merge.MarkerClose`). */
export const MARKER_CLOSE_BACKTICK = '`>>>>> conflict`';
/** Segment header pattern for backtick-wrapped conflict markers (`` `===== <label>` ``). */
export const SEGMENT_BACKTICK_RE = /^`===== (.+)`$/;

/** Opening conflict marker for plain-text non-Markdown files (matching Go `merge.PlainMarkerOpen`). */
export const MARKER_OPEN_PLAIN = '<<<<< conflict';
/** Closing conflict marker for plain-text non-Markdown files (matching Go `merge.PlainMarkerClose`). */
export const MARKER_CLOSE_PLAIN = '>>>>> conflict';
/** Segment header pattern for plain conflict markers (`===== <label>`). */
export const SEGMENT_PLAIN_RE = /^===== (.+)$/;

/** One labelled segment of a conflict region: `base` or an alternative `A<n>`. */
export interface ConflictSegment {
	/** `base` or `A<n>`, as written after the segment header. */
	label: string;
	/** The segment's content lines, without the header. */
	lines: string[];
}

/** A parsed conflict region spanning `startLine..endLine` inclusive. */
export interface ConflictBlock {
	/** 0-based line of the opening marker. */
	startLine: number;
	/** 0-based line of the closing marker. */
	endLine: number;
	/** The region's segments in file order. */
	segments: ConflictSegment[];
}

/** Callbacks the resolution panel invokes when its buttons are activated. */
export interface ConflictBannerCallbacks {
	/** Replaces the region with the chosen segment identified by `(label, index)`. */
	onResolve(label: string, segIndex: number): void;
	/** Moves to the next or previous conflict region. */
	onNavigate(direction: 'forward' | 'backward'): void;
	/** Closes the panel without changing the note. */
	onClose(): void;
}

const setConflictHighlight = StateEffect.define<Range<Decoration>[] | null>();

const conflictHighlightField = StateField.define<DecorationSet>({
	create: () => Decoration.none,
	update(deco, tr) {
		deco = deco.map(tr.changes);
		for (const effect of tr.effects) {
			if (effect.is(setConflictHighlight)) {
				deco = effect.value === null ? Decoration.none : Decoration.set(effect.value, true);
			}
		}
		return deco;
	},
	provide: (f) => EditorView.decorations.from(f),
});

const setConflictPanel = StateEffect.define<((view: EditorView) => Panel) | null>();

const conflictPanelField = StateField.define<((view: EditorView) => Panel) | null>({
	create: () => null,
	update(value, tr) {
		for (const effect of tr.effects) {
			if (effect.is(setConflictPanel)) {
				return effect.value;
			}
		}
		return value;
	},
	provide: (f) => showPanel.from(f),
});

const activeNavigators = new Set<ConflictMarkerNavigator>();

const conflictUpdateListener = EditorView.updateListener.of((update) => {
	if (!update.docChanged) {
		return;
	}
	for (const nav of [...activeNavigators]) {
		nav.handleDocUpdate(update);
	}
});

/**
 * CodeMirror 6 extension bundle enabling rounded-rectangle conflict highlights
 * and the floating CM6 conflict resolution panel.
 */
export const conflictHighlightExtension: Extension = [
	conflictHighlightField,
	conflictPanelField,
	conflictUpdateListener,
];

/**
 * Parses all N-way conflict blocks (supporting both backtick-fenced and plain
 * markers) in document order.
 */
export function parseConflictBlocks(
	lineCount: number,
	getLine: (index: number) => string,
): ConflictBlock[] {
	const blocks: ConflictBlock[] = [];
	let i = 0;
	while (i < lineCount) {
		const line = getLine(i);
		let closeMarker: string | null = null;
		let segRegex: RegExp | null = null;
		if (line === MARKER_OPEN_BACKTICK) {
			closeMarker = MARKER_CLOSE_BACKTICK;
			segRegex = SEGMENT_BACKTICK_RE;
		} else if (line === MARKER_OPEN_PLAIN) {
			closeMarker = MARKER_CLOSE_PLAIN;
			segRegex = SEGMENT_PLAIN_RE;
		}
		if (!closeMarker || !segRegex) {
			i++;
			continue;
		}

		const startLine = i;
		const segments: ConflictSegment[] = [];
		let current: ConflictSegment | null = null;
		let endLine = -1;

		for (let j = i + 1; j < lineCount; j++) {
			const inner = getLine(j);
			if (inner === closeMarker) {
				if (current) {
					segments.push(current);
				}
				endLine = j;
				break;
			}
			if (inner === MARKER_OPEN_BACKTICK || inner === MARKER_OPEN_PLAIN) {
				break;
			}
			const match = segRegex.exec(inner);
			if (match?.[1]) {
				if (current) {
					segments.push(current);
				}
				current = { label: match[1], lines: [] };
			} else if (current) {
				current.lines.push(inner);
			}
		}

		if (endLine !== -1 && segments.length >= 2) {
			blocks.push({ startLine, endLine, segments });
			i = endLine + 1;
		} else {
			i++;
		}
	}
	return blocks;
}

/**
 * Navigates between N-way conflict blocks inside an Obsidian Markdown/text editor
 * and displays the inline CM6 resolution panel.
 */
export class ConflictMarkerNavigator {
	private activeEditorView: EditorView | null = null;
	private activeEditor: Editor | null = null;
	private activeMarkdownView: MarkdownView | null = null;
	private activeBlockRange: { from: number; to: number } | null = null;
	private mobileBannerActive = false;
	private resolving = false;
	private suppressDocUpdate = false;
	private readonly onAllResolved?: (filePath: string) => Promise<void> | void;
	private readonly onMobileBanner?: (dom: HTMLElement | null) => boolean;

	/**
	 * Creates a navigator with optional hooks invoked when all blocks in a file
	 * are resolved or to mount/unmount the resolution banner in the mobile pill.
	 */
	constructor(
		onAllResolved?: (filePath: string) => Promise<void> | void,
		onMobileBanner?: (dom: HTMLElement | null) => boolean,
	) {
		this.onAllResolved = onAllResolved;
		this.onMobileBanner = onMobileBanner;
	}

	/** Jumps to the next conflict block after the cursor (wrapping at EOF). */
	navigateForward(editor: Editor, view?: MarkdownView): void {
		this.navigate(editor, 'forward', view);
	}

	/** Jumps to the previous conflict block before the cursor (wrapping at BOF). */
	navigateBackward(editor: Editor, view?: MarkdownView): void {
		this.navigate(editor, 'backward', view);
	}

	/**
	 * Dismisses any active desktop CM6 panel, highlights, and mobile pill banner,
	 * and unregisters this navigator from document update notifications.
	 */
	dismiss(): void {
		this.dismissBanner();
	}

	/**
	 * Handles CodeMirror `docChanged` updates while a conflict banner is active,
	 * re-parsing blocks and syncing or dismissing desktop/mobile banners.
	 */
	handleDocUpdate(update: ViewUpdate): void {
		if (!update.docChanged || this.suppressDocUpdate) {
			return;
		}
		if (
			!this.activeEditorView ||
			update.view !== this.activeEditorView ||
			!this.activeEditor ||
			!this.activeMarkdownView ||
			!this.activeBlockRange
		) {
			return;
		}

		const mappedFrom = update.changes.mapPos(this.activeBlockRange.from, 1);
		const mappedTo = update.changes.mapPos(this.activeBlockRange.to, -1);
		const doc = update.state.doc;
		const blocks = parseConflictBlocks(doc.lines, (n) => doc.line(n + 1).text);

		let matchedIndex = -1;
		if (mappedTo > mappedFrom) {
			for (let i = 0; i < blocks.length; i++) {
				const range = blockDocRange(doc, blocks[i]!);
				if (range && range.from === mappedFrom && range.to === mappedTo) {
					matchedIndex = i;
					break;
				}
			}
		}

		if (blocks.length === 0 || matchedIndex === -1) {
			this.dismissBanner();
			new Notice('Conflict block was modified or removed.');
			return;
		}

		const matched = blocks[matchedIndex]!;
		this.activeBlockRange = { from: mappedFrom, to: mappedTo };

		const decorations = buildHighlightDecorations(doc, matched);
		const isMobile = Platform.isMobile || Platform.isIosApp;
		const bannerFactory = this.createBannerFactory(
			this.activeEditor,
			matched,
			this.activeMarkdownView,
			matchedIndex,
			blocks.length,
			isMobile,
		);

		if (isMobile && this.onMobileBanner?.(bannerFactory().dom)) {
			this.mobileBannerActive = true;
			update.view.dispatch({ effects: setConflictHighlight.of(decorations) });
			return;
		}

		if (this.mobileBannerActive) {
			this.onMobileBanner?.(null);
			this.mobileBannerActive = false;
		}
		update.view.dispatch({
			effects: [
				setConflictHighlight.of(decorations),
				setConflictPanel.of(bannerFactory),
			],
		});
	}

	/** Replaces `block` lines with the user-chosen `replacement` lines. */
	applyResolution(editor: Editor, block: ConflictBlock, replacement: string[]): void {
		let from: { line: number; ch: number };
		let to: { line: number; ch: number };
		if (replacement.length === 0) {
			if (block.endLine < editor.lineCount() - 1) {
				from = { line: block.startLine, ch: 0 };
				to = { line: block.endLine + 1, ch: 0 };
			} else if (block.startLine > 0) {
				const prevLine = block.startLine - 1;
				from = { line: prevLine, ch: editor.getLine(prevLine).length };
				to = { line: block.endLine, ch: editor.getLine(block.endLine).length };
			} else {
				from = { line: 0, ch: 0 };
				to = { line: block.endLine, ch: editor.getLine(block.endLine).length };
			}
			editor.replaceRange('', from, to);
		} else {
			from = { line: block.startLine, ch: 0 };
			to = { line: block.endLine, ch: editor.getLine(block.endLine).length };
			editor.replaceRange(replacement.join('\n'), from, to);
		}
		const targetLine = Math.min(block.startLine, Math.max(0, editor.lineCount() - 1));
		editor.setCursor({ line: targetLine, ch: 0 });
	}

	private navigate(editor: Editor, direction: 'forward' | 'backward', view?: MarkdownView): void {
		const blocks = parseConflictBlocks(editor.lineCount(), (n) => editor.getLine(n));
		if (blocks.length === 0) {
			this.dismissBanner();
			new Notice('No conflicts found.');
			return;
		}

		const cursorLine = editor.getCursor().line;
		const cm = cmOf(editor);
		const insideIdx = blocks.findIndex(
			(b) => cursorLine >= b.startLine && cursorLine <= b.endLine,
		);
		const isInitialLineZeroEntry =
			direction === 'forward' &&
			insideIdx >= 0 &&
			cursorLine === 0 &&
			blocks[0]!.startLine === 0 &&
			cm !== undefined &&
			this.activeEditorView !== cm;

		const targetIndex = findTargetBlockIndex(
			blocks,
			cursorLine,
			direction,
			insideIdx,
			isInitialLineZeroEntry,
		);
		const target = blocks[targetIndex]!;
		const alreadyTargetingSole =
			!isInitialLineZeroEntry &&
			blocks.length === 1 &&
			insideIdx === 0;

		if (alreadyTargetingSole) {
			new Notice('No other conflicts.');
			if (view) {
				this.showBanner(editor, target, view, targetIndex, blocks.length);
			}
			this.setHighlight(editor, target);
			return;
		}

		this.focusBlock(editor, target, view, targetIndex, blocks.length);
	}

	private focusBlock(
		editor: Editor,
		target: ConflictBlock,
		view: MarkdownView | undefined,
		targetIndex: number,
		total: number,
	): void {
		editor.setCursor({ line: target.startLine, ch: 0 });
		editor.scrollIntoView(
			{ from: { line: target.startLine, ch: 0 }, to: { line: target.endLine, ch: 0 } },
			true,
		);

		if (view) {
			this.showBanner(editor, target, view, targetIndex, total);
		}
		this.setHighlight(editor, target);
	}

	private createBannerFactory(
		editor: Editor,
		block: ConflictBlock,
		view: MarkdownView,
		index: number,
		total: number,
		isMobile: boolean,
	): () => { dom: HTMLElement; top: boolean } {
		return () =>
			buildConflictBanner(block, index, total, isMobile, {
				onResolve: (label, segIndex) => {
					void this.resolveBannerSegment(editor, view, label, segIndex);
				},
				onNavigate: (dir) => {
					this.navigate(editor, dir, view);
				},
				onClose: () => {
					this.dismissBanner();
				},
			});
	}

	private async resolveBannerSegment(
		editor: Editor,
		view: MarkdownView,
		label: string,
		segIndex: number,
	): Promise<void> {
		if (this.resolving) {
			return;
		}
		this.resolving = true;
		try {
			const cm = cmOf(editor);
			if (
				!cm ||
				this.activeEditorView !== cm ||
				this.activeMarkdownView !== view ||
				!this.activeBlockRange
			) {
				return;
			}

			const blocks = parseConflictBlocks(editor.lineCount(), (n) => editor.getLine(n));
			const freshBlock = blocks.find((b) => {
				const range = blockDocRange(cm.state.doc, b, editor);
				return (
					range !== null &&
					range.from === this.activeBlockRange?.from &&
					range.to === this.activeBlockRange?.to
				);
			});
			const matchedSeg = freshBlock ? findMatchingSegment(freshBlock, label, segIndex) : null;
			if (!freshBlock || !matchedSeg) {
				this.dismissBanner();
				new Notice('Conflict block was modified or removed.');
				return;
			}

			this.suppressDocUpdate = true;
			try {
				this.applyResolution(editor, freshBlock, matchedSeg.lines);
			} finally {
				this.suppressDocUpdate = false;
			}

			const remaining = parseConflictBlocks(editor.lineCount(), (n) => editor.getLine(n));
			if (remaining.length === 0) {
				this.dismissBanner();
				new Notice('All conflicts resolved.');
				const filePath = view.file?.path;
				if (filePath && this.onAllResolved) {
					try {
						const maybeTextView = view as unknown as { save?: () => Promise<void> };
						if (typeof maybeTextView.save === 'function') {
							await maybeTextView.save();
						}
						if (view.file?.path === filePath && (!view.editor || view.editor === editor)) {
							await this.onAllResolved(filePath);
						}
					} catch (err: unknown) {
						const msg = err instanceof Error ? err.message : String(err);
						new Notice(`Failed to resolve conflict: ${msg}`, 0);
					}
				}
				return;
			}

			const cursorLine = editor.getCursor().line;
			const afterIdx = remaining.findIndex((b) => b.startLine >= cursorLine);
			const nextIdx = afterIdx === -1 ? 0 : afterIdx;
			this.focusBlock(editor, remaining[nextIdx]!, view, nextIdx, remaining.length);
		} finally {
			this.resolving = false;
		}
	}

	private showBanner(
		editor: Editor,
		block: ConflictBlock,
		view: MarkdownView,
		index: number,
		total: number,
	): void {
		const cm = cmOf(editor);
		if (!cm) {
			return;
		}
		this.dismissBanner();
		this.activeEditorView = cm;
		this.activeEditor = editor;
		this.activeMarkdownView = view;
		this.activeBlockRange = blockDocRange(cm.state.doc, block, editor);
		activeNavigators.add(this);

		const isMobile = Platform.isMobile || Platform.isIosApp;
		const bannerFactory = this.createBannerFactory(editor, block, view, index, total, isMobile);

		if (isMobile && this.onMobileBanner?.(bannerFactory().dom)) {
			this.mobileBannerActive = true;
			return;
		}
		cm.dispatch({ effects: setConflictPanel.of(bannerFactory) });
	}

	private setHighlight(editor: Editor, block: ConflictBlock): void {
		const cm = cmOf(editor);
		if (!cm) {
			return;
		}
		const decorations = buildHighlightDecorations(cm.state.doc, block);
		cm.dispatch({ effects: setConflictHighlight.of(decorations) });
	}

	private dismissBanner(): void {
		activeNavigators.delete(this);
		if (this.mobileBannerActive) {
			this.onMobileBanner?.(null);
			this.mobileBannerActive = false;
		}
		if (this.activeEditorView) {
			this.activeEditorView.dispatch({
				effects: [setConflictPanel.of(null), setConflictHighlight.of(null)],
			});
			this.activeEditorView = null;
		}
		this.activeEditor = null;
		this.activeMarkdownView = null;
		this.activeBlockRange = null;
	}
}

function buildHighlightDecorations(
	doc: EditorView['state']['doc'],
	block: ConflictBlock,
): Range<Decoration>[] {
	const decorations: Range<Decoration>[] = [];
	for (let lineNo = block.startLine + 1; lineNo <= block.endLine + 1; lineNo++) {
		if (lineNo > doc.lines) {
			break;
		}
		const cls = ['vaultshare-conflict-line'];
		if (lineNo === block.startLine + 1) {
			cls.push('vaultshare-conflict-line-first');
		}
		if (lineNo === block.endLine + 1) {
			cls.push('vaultshare-conflict-line-last');
		}
		decorations.push(
			Decoration.line({ attributes: { class: cls.join(' ') } }).range(
				doc.line(lineNo).from,
			),
		);
	}
	return decorations;
}

function blockDocRange(
	doc: EditorView['state']['doc'],
	block: ConflictBlock,
	editor?: Editor,
): { from: number; to: number } | null {
	const startLineNo = block.startLine + 1;
	const endLineNo = block.endLine + 1;
	if (startLineNo < 1 || endLineNo > doc.lines) {
		return null;
	}
	const startInfo = doc.line(startLineNo);
	const endInfo = doc.line(endLineNo);
	const endTo =
		typeof endInfo.to === 'number'
			? endInfo.to
			: endInfo.from + (editor ? editor.getLine(block.endLine).length : 0);
	return { from: startInfo.from, to: endTo };
}

function findMatchingSegment(
	block: ConflictBlock,
	label: string,
	segIndex: number,
): ConflictSegment | null {
	const atIndex = block.segments[segIndex];
	if (atIndex && atIndex.label === label) {
		return atIndex;
	}
	const matches = block.segments.filter((seg) => seg.label === label);
	return matches.length === 1 ? matches[0]! : null;
}

function findTargetBlockIndex(
	blocks: ConflictBlock[],
	cursorLine: number,
	direction: 'forward' | 'backward',
	insideIdx: number,
	isInitialLineZeroEntry: boolean,
): number {
	if (direction === 'forward') {
		if (insideIdx >= 0) {
			return isInitialLineZeroEntry ? 0 : (insideIdx + 1) % blocks.length;
		}
		const idx = blocks.findIndex((b) => b.startLine > cursorLine);
		return idx === -1 ? 0 : idx;
	}
	if (insideIdx >= 0) {
		return (insideIdx - 1 + blocks.length) % blocks.length;
	}
	for (let i = blocks.length - 1; i >= 0; i--) {
		if (blocks[i]!.startLine < cursorLine) {
			return i;
		}
	}
	return blocks.length - 1;
}

function cmOf(editor: Editor): EditorView | undefined {
	return (editor as unknown as { cm?: EditorView }).cm;
}

function bindActivate(el: HTMLElement, handler: () => void): void {
	el.addEventListener('click', handler);
}

/**
 * Pure builder for the conflict marker resolution panel DOM and mobile/desktop
 * docking side (`top: !isMobile`).
 */
export function buildConflictBanner(
	block: ConflictBlock,
	index: number,
	total: number,
	isMobile: boolean,
	callbacks: ConflictBannerCallbacks,
): { dom: HTMLElement; top: boolean } {
	const dom = createDiv({ cls: 'vaultshare-conflict-banner' });
	dom.createSpan({
		cls: 'vaultshare-conflict-banner-label',
		text: `Conflict ${index + 1} of ${total}`,
	});

	for (let segIndex = 0; segIndex < block.segments.length; segIndex++) {
		const seg = block.segments[segIndex]!;
		const btn = dom.createEl('button', {
			cls: 'vaultshare-conflict-banner-btn',
			text: seg.label,
		});
		bindActivate(btn, () => {
			callbacks.onResolve(seg.label, segIndex);
		});
	}

	dom.createSpan({ cls: 'vaultshare-conflict-banner-sep' });

	const addNavBtn = (iconName: string, label: string, dir: 'forward' | 'backward'): void => {
		const btn = dom.createEl('button', {
			cls: 'vaultshare-conflict-banner-nav',
			attr: { 'aria-label': label },
		});
		setIcon(btn, iconName);
		bindActivate(btn, () => {
			callbacks.onNavigate(dir);
		});
	};
	addNavBtn('chevron-up', 'Previous conflict', 'backward');
	addNavBtn('chevron-down', 'Next conflict', 'forward');

	const closeBtn = dom.createEl('button', {
		cls: 'vaultshare-conflict-banner-close',
		text: '×',
		attr: { 'aria-label': 'Close' },
	});
	bindActivate(closeBtn, () => {
		callbacks.onClose();
	});

	return { dom, top: !isMobile };
}
