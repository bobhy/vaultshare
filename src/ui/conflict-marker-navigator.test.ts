/**
 * Unit tests for N-way conflict marker parsing and editor navigation.
 *
 * @packageDocumentation
 */

import type { Editor, MarkdownView } from 'obsidian';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { setPlatformMode } from '../test-helpers';
import {
	buildConflictBanner,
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
		expect(onResolve).toHaveBeenCalledWith(['orig']);
		buttons.find((b) => b.textContent === 'A2')?.click();
		expect(onResolve).toHaveBeenCalledWith(['drive']);

		const prevBtn = panel.dom.querySelector('button[aria-label="Previous conflict"]');
		prevBtn?.dispatchEvent(new Event('click', { cancelable: true }));
		expect(onNavigate).toHaveBeenCalledWith('backward');

		const nextBtn = panel.dom.querySelector('button[aria-label="Next conflict"]');
		nextBtn?.dispatchEvent(new Event('touchend', { cancelable: true }));
		expect(onNavigate).toHaveBeenCalledWith('forward');

		panel.dom.querySelector<HTMLButtonElement>('button[aria-label="Close"]')?.click();
		expect(onClose).toHaveBeenCalledTimes(1);
	});
});

describe('ConflictMarkerNavigator mobile pill routing', () => {
	afterEach(() => {
		setPlatformMode('desktop');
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

		mounted[0]?.querySelector<HTMLButtonElement>('button[aria-label="Close"]')?.click();
		expect(mounted[mounted.length - 1]).toBeNull();
	});
});
