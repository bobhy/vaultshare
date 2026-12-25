/**
 * Unit tests for N-way conflict marker parsing and editor navigation.
 *
 * @packageDocumentation
 */

import { EditorState } from '@codemirror/state';
import { EditorView } from '@codemirror/view';
import type { Editor, MarkdownView } from 'obsidian';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { getRecordedNotices, resetRecordedNotices, setPlatformMode } from '../test-helpers';
import {
	buildConflictBanner,
	conflictHighlightExtension,
	ConflictMarkerNavigator,
	parseConflictBlocks,
} from './conflict-marker-navigator';

function makeMockEditor(initialLines: string[]): {
	editor: Editor;
	lines: string[];
	setCursorPos: (line: number) => void;
} {
	const lines = [...initialLines];
	let cursor = { line: 0, ch: 0 };

	const editor = {
		lineCount: () => lines.length,
		getLine: (n: number) => lines[n] ?? '',
		getCursor: () => cursor,
		setCursor: (pos: { line: number; ch: number }) => {
			cursor = pos;
		},
		scrollIntoView: vi.fn(),
		replaceRange: (
			text: string,
			from: { line: number; ch: number },
			to: { line: number; ch: number },
		) => {
			const before = (lines[from.line] ?? '').slice(0, from.ch);
			const after = (lines[to.line] ?? '').slice(to.ch);
			const inserted = `${before}${text}${after}`.split('\n');
			lines.splice(from.line, to.line - from.line + 1, ...inserted);
		},
	} as unknown as Editor;

	return {
		editor,
		lines,
		setCursorPos: (line: number) => {
			cursor = { line, ch: 0 };
		},
	};
}

describe('ConflictMarkerNavigator & parser', () => {
	it('parses both backtick-fenced and plain N-way conflict blocks', () => {
		const mdLines = [
			'intro',
			'`<<<<< conflict`',
			'`===== base`',
			'original',
			'`===== A1`',
			'local edit',
			'`===== A2`',
			'drive edit',
			'`>>>>> conflict`',
			'between',
			'<<<<< conflict',
			'===== A1',
			'plain local',
			'===== A2',
			'plain drive',
			'>>>>> conflict',
		];
		const blocks = parseConflictBlocks(mdLines.length, (i) => mdLines[i] ?? '');
		expect(blocks).toHaveLength(2);
		expect(blocks[0]?.segments.map((s) => s.label)).toEqual(['base', 'A1', 'A2']);
		expect(blocks[1]?.segments.map((s) => s.label)).toEqual(['A1', 'A2']);
	});

	it('navigates forward and backward with wraparound across multiple blocks', () => {
		const mock = makeMockEditor([
			'top',
			'`<<<<< conflict`',
			'`===== A1`',
			'first-a',
			'`===== A2`',
			'first-b',
			'`>>>>> conflict`',
			'middle',
			'`<<<<< conflict`',
			'`===== A1`',
			'second-a',
			'`===== A2`',
			'second-b',
			'`>>>>> conflict`',
			'bottom',
		]);
		const nav = new ConflictMarkerNavigator();

		nav.navigateForward(mock.editor);
		expect(mock.editor.getCursor().line).toBe(1);

		nav.navigateForward(mock.editor);
		expect(mock.editor.getCursor().line).toBe(8);

		// Forward from last block wraps to first.
		nav.navigateForward(mock.editor);
		expect(mock.editor.getCursor().line).toBe(1);

		// Backward from first block wraps to last.
		nav.navigateBackward(mock.editor);
		expect(mock.editor.getCursor().line).toBe(8);

		// Backward from bottom lands on last block, then previous.
		mock.setCursorPos(14);
		nav.navigateBackward(mock.editor);
		expect(mock.editor.getCursor().line).toBe(8);
		nav.navigateBackward(mock.editor);
		expect(mock.editor.getCursor().line).toBe(1);
	});

	it('applies chosen resolution replacing the full conflict block', () => {
		const mock = makeMockEditor([
			'top',
			'`<<<<< conflict`',
			'`===== A1`',
			'first choice',
			'`===== A2`',
			'second choice',
			'`>>>>> conflict`',
			'bottom',
		]);
		const nav = new ConflictMarkerNavigator();
		const blocks = parseConflictBlocks(mock.editor.lineCount(), (n) =>
			mock.editor.getLine(n),
		);
		const block = blocks[0];
		const seg = block?.segments[0];
		expect(block).toBeDefined();
		expect(seg).toBeDefined();
		if (block && seg) {
			nav.applyResolution(mock.editor, block, seg.lines);
		}
		expect(mock.lines).toEqual(['top', 'first choice', 'bottom']);
	});
});

describe('buildConflictBanner (desktop vs mobile)', () => {
	const sampleBlock = {
		startLine: 1,
		endLine: 6,
		segments: [
			{ label: 'base', lines: ['orig'] },
			{ label: 'A1', lines: ['local'] },
			{ label: 'A2', lines: ['drive'] },
		],
	};

	it.each([
		{ name: 'desktop docks at top', isMobile: false, wantTop: true },
		{ name: 'mobile docks at bottom', isMobile: true, wantTop: false },
	])('$name', ({ isMobile, wantTop }) => {
		const onResolve = vi.fn();
		const onNavigate = vi.fn();
		const onClose = vi.fn();
		const panel = buildConflictBanner(sampleBlock, 0, 2, isMobile, {
			onResolve,
			onNavigate,
			onClose,
		});
		expect(panel.top).toBe(wantTop);
		expect(panel.dom.textContent).toContain('Conflict 1 of 2');

		const buttons = Array.from(panel.dom.querySelectorAll('button'));
		buttons.find((b) => b.textContent === 'base')?.click();
		expect(onResolve).toHaveBeenCalledWith('base', 0);
		buttons.find((b) => b.textContent === 'A2')?.click();
		expect(onResolve).toHaveBeenCalledWith('A2', 2);

		const prevBtn = panel.dom.querySelector('button[aria-label="Previous conflict"]');
		prevBtn?.dispatchEvent(new Event('click', { cancelable: true }));
		expect(onNavigate).toHaveBeenCalledWith('backward');

		// touchend must NOT trigger button activation (standard click only).
		const nextBtn = panel.dom.querySelector('button[aria-label="Next conflict"]');
		nextBtn?.dispatchEvent(new Event('touchend', { cancelable: true }));
		expect(onNavigate).toHaveBeenCalledTimes(1);
		nextBtn?.dispatchEvent(new Event('click', { cancelable: true }));
		expect(onNavigate).toHaveBeenCalledWith('forward');

		panel.dom.querySelector<HTMLButtonElement>('button[aria-label="Close"]')?.click();
		expect(onClose).toHaveBeenCalledTimes(1);
	});
});

describe('ConflictMarkerNavigator mobile pill routing', () => {
	afterEach(() => {
		setPlatformMode('desktop');
		resetRecordedNotices();
	});

	it('mounts conflict banner in mobile pill handler instead of CM6 bottom panel and clears on close', () => {
		setPlatformMode('mobile');
		const mounted: Array<HTMLElement | null> = [];
		const onMobileBanner = vi.fn((dom: HTMLElement | null) => {
			mounted.push(dom);
			return true;
		});
		const lines = [
			'`<<<<< conflict`',
			'`===== A1`',
			'local line',
			'`===== A2`',
			'drive line',
			'`>>>>> conflict`',
		];
		const dispatch = vi.fn();
		const editor = {
			lineCount: () => lines.length,
			getLine: (n: number) => lines[n] ?? '',
			getCursor: () => ({ line: 0, ch: 0 }),
			setCursor: vi.fn(),
			scrollIntoView: vi.fn(),
			replaceRange: vi.fn(),
			cm: {
				dispatch,
				state: {
					doc: {
						lines: lines.length,
						line: (n: number) => ({ from: (n - 1) * 10 }),
					},
				},
			},
		} as unknown as Editor;
		const view = { file: { path: 'notes/a.md' } } as unknown as MarkdownView;

		const nav = new ConflictMarkerNavigator(undefined, onMobileBanner);
		nav.navigateForward(editor, view);

		// Only the highlight dispatch hits CM6; panel goes to the mobile pill.
		expect(dispatch).toHaveBeenCalledTimes(1);
		expect(mounted).toHaveLength(1);
		expect(mounted[0]?.textContent).toContain('Conflict 1 of 1');
		expect(mounted[0]?.textContent).toContain('A1');
		expect(mounted[0]?.textContent).toContain('A2');
		expect(getRecordedNotices()).toHaveLength(0);

		mounted[0]?.querySelector<HTMLButtonElement>('button[aria-label="Close"]')?.click();
		expect(mounted[mounted.length - 1]).toBeNull();
	});
});

interface RealCmHarness {
	cm: EditorView;
	editor: Editor;
	view: MarkdownView;
	saveMock: ReturnType<typeof vi.fn<() => Promise<void>>>;
	destroy: () => void;
	getText: () => string;
	getLines: () => string[];
}

function makeRealCmHarness(
	initialLines: string[],
	options: { path?: string; saveImpl?: () => Promise<void> } = {},
): RealCmHarness {
	const parent = document.createElement('div');
	document.body.appendChild(parent);
	const cm = new EditorView({
		state: EditorState.create({
			doc: initialLines.join('\n'),
			extensions: [conflictHighlightExtension],
		}),
		parent,
	});

	const editor = {
		lineCount: () => cm.state.doc.lines,
		getLine: (n: number) => {
			if (n < 0 || n >= cm.state.doc.lines) {
				return '';
			}
			return cm.state.doc.line(n + 1).text;
		},
		getCursor: () => {
			const head = cm.state.selection.main.head;
			const lineObj = cm.state.doc.lineAt(head);
			return { line: lineObj.number - 1, ch: head - lineObj.from };
		},
		setCursor: (pos: { line: number; ch: number }) => {
			const clampedLine = Math.min(Math.max(0, pos.line), cm.state.doc.lines - 1);
			const lineObj = cm.state.doc.line(clampedLine + 1);
			const anchor = Math.min(lineObj.to, lineObj.from + Math.max(0, pos.ch));
			cm.dispatch({ selection: { anchor } });
		},
		scrollIntoView: vi.fn(),
		replaceRange: (
			text: string,
			from: { line: number; ch: number },
			to: { line: number; ch: number },
		) => {
			const fromLine = cm.state.doc.line(from.line + 1);
			const toLine = cm.state.doc.line(to.line + 1);
			cm.dispatch({
				changes: {
					from: fromLine.from + from.ch,
					to: toLine.from + to.ch,
					insert: text,
				},
			});
		},
		cm,
	} as unknown as Editor;

	const saveMock = vi.fn<() => Promise<void>>(options.saveImpl ?? (() => Promise.resolve()));
	const view = {
		file: { path: options.path ?? 'notes/conflict.md' },
		editor,
		save: saveMock,
	} as unknown as MarkdownView;

	return {
		cm,
		editor,
		view,
		saveMock,
		destroy: () => {
			cm.destroy();
			parent.remove();
		},
		getText: () => cm.state.doc.toString(),
		getLines: () => cm.state.doc.toString().split('\n'),
	};
}

function flushMicrotasks(): Promise<void> {
	return new Promise((resolve) => setTimeout(resolve, 0));
}

describe('ConflictMarkerNavigator live-edit safety & banner sync', () => {
	const activeHarnesses: RealCmHarness[] = [];
	const track = (h: RealCmHarness): RealCmHarness => {
		activeHarnesses.push(h);
		return h;
	};

	afterEach(() => {
		for (const h of activeHarnesses.splice(0)) {
			h.destroy();
		}
		setPlatformMode('desktop');
		resetRecordedNotices();
	});

	it('updates active block offsets on edits before the block and resolves accurately', async () => {
		const h = track(
			makeRealCmHarness([
				'intro',
				'`<<<<< conflict`',
				'`===== A1`',
				'local edit',
				'`===== A2`',
				'drive edit',
				'`>>>>> conflict`',
				'outro',
			]),
		);
		const onAllResolved = vi.fn();
		const nav = new ConflictMarkerNavigator(onAllResolved);

		nav.navigateForward(h.editor, h.view);

		// Insert two lines before the conflict block while banner is open.
		h.cm.dispatch({ changes: { from: 0, insert: 'header 1\nheader 2\n' } });
		expect(getRecordedNotices()).toHaveLength(0);

		const banner = h.cm.dom.querySelector('.vaultshare-conflict-banner');
		expect(banner).not.toBeNull();
		const a2Btn = Array.from(banner?.querySelectorAll('button') ?? []).find(
			(b) => b.textContent === 'A2',
		);
		a2Btn?.click();
		await flushMicrotasks();

		expect(h.getLines()).toEqual(['header 1', 'header 2', 'intro', 'drive edit', 'outro']);
		expect(h.saveMock).toHaveBeenCalledTimes(1);
		expect(onAllResolved).toHaveBeenCalledWith('notes/conflict.md');
	});

	it('re-parses fresh segment lines and updates highlights when editing inside the active block', async () => {
		const h = track(
			makeRealCmHarness([
				'intro',
				'`<<<<< conflict`',
				'`===== A1`',
				'old line',
				'`===== A2`',
				'drive edit',
				'`>>>>> conflict`',
				'outro',
			]),
		);
		const nav = new ConflictMarkerNavigator();
		nav.navigateForward(h.editor, h.view);

		// Edit inside segment A1 to add a second line.
		const a1Line = h.cm.state.doc.line(4);
		h.cm.dispatch({
			changes: { from: a1Line.from, to: a1Line.to, insert: 'fresh line 1\nfresh line 2' },
		});

		const highlightedLines = Array.from(
			h.cm.dom.querySelectorAll('.vaultshare-conflict-line'),
		);
		expect(highlightedLines.length).toBeGreaterThanOrEqual(7);
		expect(
			h.cm.dom.querySelectorAll('.vaultshare-conflict-line-first'),
		).toHaveLength(1);
		expect(
			h.cm.dom.querySelectorAll('.vaultshare-conflict-line-last'),
		).toHaveLength(1);

		const a1Btn = Array.from(
			h.cm.dom.querySelectorAll('.vaultshare-conflict-banner button'),
		).find((b) => b.textContent === 'A1') as HTMLButtonElement | undefined;
		a1Btn?.click();
		await flushMicrotasks();

		expect(h.getLines()).toEqual(['intro', 'fresh line 1', 'fresh line 2', 'outro']);
	});

	it('refreshes both desktop panel and mobile pill when another conflict block is added', () => {
		const h = track(
			makeRealCmHarness([
				'top',
				'`<<<<< conflict`',
				'`===== A1`',
				'a',
				'`===== A2`',
				'b',
				'`>>>>> conflict`',
				'tail',
			]),
		);

		// Desktop refresh check
		const desktopNav = new ConflictMarkerNavigator();
		desktopNav.navigateForward(h.editor, h.view);
		expect(h.cm.dom.querySelector('.vaultshare-conflict-banner-label')?.textContent).toBe(
			'Conflict 1 of 1',
		);

		const endPos = h.cm.state.doc.length;
		h.cm.dispatch({
			changes: {
				from: endPos,
				insert: '\n`<<<<< conflict`\n`===== A1`\nc\n`===== A2`\nd\n`>>>>> conflict`',
			},
		});
		expect(h.cm.dom.querySelector('.vaultshare-conflict-banner-label')?.textContent).toBe(
			'Conflict 1 of 2',
		);

		h.cm.dom.querySelector<HTMLButtonElement>('button[aria-label="Close"]')?.click();

		// Mobile pill refresh check
		setPlatformMode('mobile');
		h.editor.setCursor({ line: 0, ch: 0 });
		const mounted: Array<HTMLElement | null> = [];
		const mobileNav = new ConflictMarkerNavigator(undefined, (dom) => {
			mounted.push(dom);
			return true;
		});
		mobileNav.navigateForward(h.editor, h.view);
		expect(mounted[mounted.length - 1]?.textContent).toContain('Conflict 1 of 2');

		// Remove the second conflict block
		const line9 = h.cm.state.doc.line(9);
		h.cm.dispatch({ changes: { from: line9.from - 1, to: h.cm.state.doc.length, insert: '' } });
		expect(mounted[mounted.length - 1]?.textContent).toContain('Conflict 1 of 1');
	});

	it('dismisses desktop panel, highlights, and mobile pill with notice when active block is broken or removed', () => {
		setPlatformMode('mobile');
		const mounted: Array<HTMLElement | null> = [];
		const h = track(
			makeRealCmHarness([
				'top',
				'`<<<<< conflict`',
				'`===== A1`',
				'a',
				'`===== A2`',
				'b',
				'`>>>>> conflict`',
			]),
		);
		const nav = new ConflictMarkerNavigator(undefined, (dom) => {
			mounted.push(dom);
			return true;
		});
		nav.navigateForward(h.editor, h.view);
		expect(mounted[mounted.length - 1]).not.toBeNull();
		expect(h.cm.dom.querySelectorAll('.vaultshare-conflict-line').length).toBeGreaterThan(0);

		// Corrupt the closing marker.
		const closeLine = h.cm.state.doc.line(7);
		h.cm.dispatch({
			changes: { from: closeLine.from, to: closeLine.to, insert: 'broken' },
		});

		expect(mounted[mounted.length - 1]).toBeNull();
		expect(h.cm.dom.querySelectorAll('.vaultshare-conflict-line')).toHaveLength(0);
		expect(getRecordedNotices().map((n) => n.message)).toContain(
			'Conflict block was modified or removed.',
		);
	});

	it('dismisses desktop CM6 panel when active block is removed', () => {
		const h = track(
			makeRealCmHarness([
				'`<<<<< conflict`',
				'`===== A1`',
				'a',
				'`===== A2`',
				'b',
				'`>>>>> conflict`',
			]),
		);
		const nav = new ConflictMarkerNavigator();
		nav.navigateForward(h.editor, h.view);
		expect(h.cm.dom.querySelector('.vaultshare-conflict-banner')).not.toBeNull();

		h.cm.dispatch({ changes: { from: 0, to: h.cm.state.doc.length, insert: 'clean' } });
		expect(h.cm.dom.querySelector('.vaultshare-conflict-banner')).toBeNull();
		expect(getRecordedNotices().map((n) => n.message)).toContain(
			'Conflict block was modified or removed.',
		);
	});

	it('falls back to unique label when segment index shifts and guards async re-entrancy', async () => {
		const h = track(
			makeRealCmHarness([
				'`<<<<< conflict`',
				'`===== base`',
				'orig',
				'`===== A1`',
				'local',
				'`===== A2`',
				'drive',
				'`>>>>> conflict`',
			]),
		);
		let resolveSave!: () => void;
		const savePending = new Promise<void>((res) => {
			resolveSave = res;
		});
		h.saveMock.mockImplementation(() => savePending);

		const onAllResolved = vi.fn();
		const nav = new ConflictMarkerNavigator(onAllResolved);
		nav.navigateForward(h.editor, h.view);

		// Capture button reference for A1 (segIndex 1) before removing `base` (moving A1 to index 0).
		const a1BtnBefore = Array.from(
			h.cm.dom.querySelectorAll('.vaultshare-conflict-banner button'),
		).find((b) => b.textContent === 'A1') as HTMLButtonElement | undefined;

		// Test re-entrancy while async save/onAllResolved is in flight.
		a1BtnBefore?.click();
		a1BtnBefore?.click();
		expect(h.getLines()).toEqual(['local']);
		expect(h.saveMock).toHaveBeenCalledTimes(1);
		expect(onAllResolved).not.toHaveBeenCalled();

		resolveSave();
		await flushMicrotasks();
		expect(onAllResolved).toHaveBeenCalledTimes(1);
	});

	it('matches segment by unique label when an earlier segment is removed before click', async () => {
		const lines = [
			'`<<<<< conflict`',
			'`===== base`',
			'orig',
			'`===== A1`',
			'local',
			'`===== A2`',
			'drive',
			'`>>>>> conflict`',
		];
		const mock = makeMockEditor(lines);
		let capturedPanel: ReturnType<typeof buildConflictBanner> | null = null;
		const editorWithPartialCm = {
			...mock.editor,
			cm: {
				dispatch: (tr: { effects?: unknown }) => {
					const effects = Array.isArray(tr.effects) ? tr.effects : [tr.effects];
					for (const eff of effects) {
						const val = (eff as { value?: unknown })?.value;
						if (typeof val === 'function') {
							capturedPanel = (val as () => ReturnType<typeof buildConflictBanner>)();
						}
					}
				},
				state: {
					doc: {
						lines: lines.length,
						line: (n: number) => ({ from: (n - 1) * 10 }),
					},
				},
			},
		} as unknown as Editor;
		const view = { file: { path: 'notes/a.md' } } as unknown as MarkdownView;

		const nav = new ConflictMarkerNavigator();
		nav.navigateForward(editorWithPartialCm, view);
		expect(capturedPanel).not.toBeNull();

		// Remove `base` segment lines directly while keeping block start/end lines intact.
		mock.lines.splice(1, 2, '`===== A1`', 'edited local');
		// Wait: keep endLine equal so block range matches, only segment A1 shifted index from 1 to 0.
		mock.lines.splice(
			0,
			mock.lines.length,
			'`<<<<< conflict`',
			'`===== A1`',
			'edited',
			'local',
			'`===== A2`',
			'drive',
			'extra',
			'`>>>>> conflict`',
		);

		const a1Btn = Array.from(capturedPanel!.dom.querySelectorAll('button')).find(
			(b) => b.textContent === 'A1',
		);
		a1Btn?.click();
		await flushMicrotasks();

		expect(mock.lines).toEqual(['edited', 'local']);
	});
});

describe('ConflictMarkerNavigator save-before-clear, empty segments, and navigation', () => {
	const activeHarnesses: RealCmHarness[] = [];
	const track = (h: RealCmHarness): RealCmHarness => {
		activeHarnesses.push(h);
		return h;
	};

	afterEach(() => {
		for (const h of activeHarnesses.splice(0)) {
			h.destroy();
		}
		resetRecordedNotices();
	});

	it('awaits view.save() before invoking onAllResolved when last conflict resolves', async () => {
		const order: string[] = [];
		const h = track(
			makeRealCmHarness(
				[
					'`<<<<< conflict`',
					'`===== A1`',
					'kept',
					'`===== A2`',
					'dropped',
					'`>>>>> conflict`',
				],
				{
					saveImpl: async () => {
						await flushMicrotasks();
						order.push('save');
					},
				},
			),
		);
		const onAllResolved = vi.fn(async () => {
			await Promise.resolve();
			order.push('clear');
		});
		const nav = new ConflictMarkerNavigator(onAllResolved);
		nav.navigateForward(h.editor, h.view);

		const a1Btn = Array.from(
			h.cm.dom.querySelectorAll('.vaultshare-conflict-banner button'),
		).find((b) => b.textContent === 'A1') as HTMLButtonElement | undefined;
		a1Btn?.click();
		await flushMicrotasks();
		await flushMicrotasks();

		expect(order).toEqual(['save', 'clear']);
		expect(onAllResolved).toHaveBeenCalledWith('notes/conflict.md');
	});

	it('does not invoke onAllResolved if view.save() rejects and resets resolving flag', async () => {
		const h = track(
			makeRealCmHarness(
				[
					'`<<<<< conflict`',
					'`===== A1`',
					'kept',
					'`===== A2`',
					'dropped',
					'`>>>>> conflict`',
				],
				{
					saveImpl: () => Promise.reject(new Error('disk full')),
				},
			),
		);
		const onAllResolved = vi.fn();
		const nav = new ConflictMarkerNavigator(onAllResolved);
		nav.navigateForward(h.editor, h.view);

		const a1Btn = Array.from(
			h.cm.dom.querySelectorAll('.vaultshare-conflict-banner button'),
		).find((b) => b.textContent === 'A1') as HTMLButtonElement | undefined;
		a1Btn?.click();
		await flushMicrotasks();

		expect(onAllResolved).not.toHaveBeenCalled();
		expect(getRecordedNotices()).toContainEqual({
			message: 'Failed to resolve conflict: disk full',
			duration: 0,
		});
	});

	it.each([
		{
			name: 'empty segment in middle removes trailing newline cleanly',
			lines: ['top', '`<<<<< conflict`', '`===== base`', '`===== A1`', 'x', '`>>>>> conflict`', 'bottom'],
			wantLines: ['top', 'bottom'],
			wantCursorLine: 1,
		},
		{
			name: 'empty segment at BOF removes trailing newline cleanly',
			lines: ['`<<<<< conflict`', '`===== base`', '`===== A1`', 'x', '`>>>>> conflict`', 'bottom'],
			wantLines: ['bottom'],
			wantCursorLine: 0,
		},
		{
			name: 'empty segment at EOF removes preceding newline and clamps cursor',
			lines: ['top', '`<<<<< conflict`', '`===== base`', '`===== A1`', 'x', '`>>>>> conflict`'],
			wantLines: ['top'],
			wantCursorLine: 0,
		},
		{
			name: 'empty segment spanning entire document leaves single empty line',
			lines: ['`<<<<< conflict`', '`===== base`', '`===== A1`', 'x', '`>>>>> conflict`'],
			wantLines: [''],
			wantCursorLine: 0,
		},
	])('$name', ({ lines, wantLines, wantCursorLine }) => {
		const mock = makeMockEditor(lines);
		const nav = new ConflictMarkerNavigator();
		const blocks = parseConflictBlocks(mock.editor.lineCount(), (n) =>
			mock.editor.getLine(n),
		);
		const block = blocks[0]!;
		expect(block.segments[0]?.lines).toEqual([]);
		nav.applyResolution(mock.editor, block, block.segments[0]!.lines);

		expect(mock.lines).toEqual(wantLines);
		expect(mock.editor.getCursor().line).toBe(wantCursorLine);
	});

	it('enters block at line 0 on initial navigateForward when view/cm are present, then advances on subsequent calls', () => {
		const h = track(
			makeRealCmHarness([
				'`<<<<< conflict`',
				'`===== A1`',
				'first-a',
				'`===== A2`',
				'first-b',
				'`>>>>> conflict`',
				'middle',
				'`<<<<< conflict`',
				'`===== A1`',
				'second-a',
				'`===== A2`',
				'second-b',
				'`>>>>> conflict`',
			]),
		);
		const nav = new ConflictMarkerNavigator();
		expect(h.editor.getCursor().line).toBe(0);

		// Initial entry from line 0 lands on conflict 1 (line 0), not conflict 2.
		nav.navigateForward(h.editor, h.view);
		expect(h.editor.getCursor().line).toBe(0);
		expect(h.cm.dom.querySelector('.vaultshare-conflict-banner-label')?.textContent).toBe(
			'Conflict 1 of 2',
		);
		expect(getRecordedNotices()).toHaveLength(0);

		// Subsequent navigateForward while banner is open advances to conflict 2.
		nav.navigateForward(h.editor, h.view);
		expect(h.editor.getCursor().line).toBe(7);
		expect(h.cm.dom.querySelector('.vaultshare-conflict-banner-label')?.textContent).toBe(
			'Conflict 2 of 2',
		);
	});

	it('shows "No other conflicts." only when already targeting sole block, not on initial line-0 entry', () => {
		const h = track(
			makeRealCmHarness([
				'`<<<<< conflict`',
				'`===== A1`',
				'a',
				'`===== A2`',
				'b',
				'`>>>>> conflict`',
			]),
		);
		const nav = new ConflictMarkerNavigator();

		// Initial entry at line 0: no "No other conflicts." notice.
		nav.navigateForward(h.editor, h.view);
		expect(getRecordedNotices()).toHaveLength(0);

		// Second navigateForward on sole block: shows "No other conflicts.".
		nav.navigateForward(h.editor, h.view);
		expect(getRecordedNotices().map((n) => n.message)).toEqual(['No other conflicts.']);
	});

	it('jumps to previous block when navigateBackward is called with cursor inside a block', () => {
		const mock = makeMockEditor([
			'top',
			'`<<<<< conflict`',
			'`===== A1`',
			'first-a',
			'`===== A2`',
			'first-b',
			'`>>>>> conflict`',
			'middle',
			'`<<<<< conflict`',
			'`===== A1`',
			'second-a',
			'`===== A2`',
			'second-b',
			'`>>>>> conflict`',
		]);
		const nav = new ConflictMarkerNavigator();

		// Cursor inside block 2 (line 10): backward jumps to block 1 (line 1), not line 8.
		mock.setCursorPos(10);
		nav.navigateBackward(mock.editor);
		expect(mock.editor.getCursor().line).toBe(1);

		// Cursor inside block 1 (line 3): backward wraps to block 2 (line 8).
		mock.setCursorPos(3);
		nav.navigateBackward(mock.editor);
		expect(mock.editor.getCursor().line).toBe(8);
	});

	it('dismiss() clears active banner/highlights and stops docChanged notifications on the dismissed navigator', () => {
		const h = track(
			makeRealCmHarness([
				'top',
				'`<<<<< conflict`',
				'`===== A1`',
				'local',
				'`===== A2`',
				'drive',
				'`>>>>> conflict`',
			]),
		);
		const nav1 = new ConflictMarkerNavigator();
		const handleDocUpdateSpy1 = vi.spyOn(nav1, 'handleDocUpdate');
		nav1.navigateForward(h.editor, h.view);
		expect(h.cm.dom.querySelector('.vaultshare-conflict-banner')).not.toBeNull();
		expect(h.cm.dom.querySelectorAll('.vaultshare-conflict-line').length).toBeGreaterThan(0);

		nav1.dismiss();
		expect(h.cm.dom.querySelector('.vaultshare-conflict-banner')).toBeNull();
		expect(h.cm.dom.querySelectorAll('.vaultshare-conflict-line')).toHaveLength(0);

		// A fresh navigator (e.g., after plugin reload) works cleanly while nav1 is never called again.
		const nav2 = new ConflictMarkerNavigator();
		const handleDocUpdateSpy2 = vi.spyOn(nav2, 'handleDocUpdate');
		nav2.navigateForward(h.editor, h.view);

		h.cm.dispatch({ changes: { from: 0, insert: 'prefix\n' } });
		expect(handleDocUpdateSpy1).not.toHaveBeenCalled();
		expect(handleDocUpdateSpy2).toHaveBeenCalledTimes(1);
		expect(h.cm.dom.querySelector('.vaultshare-conflict-banner')).not.toBeNull();
	});
});
