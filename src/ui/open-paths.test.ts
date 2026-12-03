/**
 * Unit tests for the open-file list reported to the engine: only files that
 * have been in the active editor are reported, whatever order Obsidian fires
 * `layout-change` and `file-open` in.
 *
 * @packageDocumentation
 */

import { type App, TextFileView } from 'obsidian';
import { describe, expect, it } from 'vitest';
import { OpenPathsTracker } from './open-paths';

/** A workspace whose shown files and active file the test sets directly. */
class FakeWorkspace {
	shown: string[] = [];
	active = '';

	app(): App {
		return {
			workspace: {
				iterateAllLeaves: (cb: (leaf: { view: TextFileView }) => void) => {
					for (const path of this.shown) {
						const view = Object.assign(Object.create(TextFileView.prototype) as TextFileView, {
							file: { path },
						});
						cb({ view });
					}
				},
				getActiveFile: () => (this.active ? { path: this.active } : null),
			},
		} as unknown as App;
	}
}

function setup(): { ws: FakeWorkspace; sent: [string[], string][]; tracker: OpenPathsTracker } {
	const ws = new FakeWorkspace();
	const sent: [string[], string][] = [];
	const tracker = new OpenPathsTracker(ws.app(), (paths, active) => {
		sent.push([paths, active]);
		return Promise.resolve();
	});
	return { ws, sent, tracker };
}

/** The most recent report. */
function last(sent: [string[], string][]): [string[], string] | undefined {
	return sent[sent.length - 1];
}

describe('OpenPathsTracker', () => {
	it('leaves a newly shown file out until its own open event', async () => {
		const { ws, sent, tracker } = setup();
		ws.shown = ['a.md'];
		ws.active = 'a.md';
		await tracker.report(); // layout-change before file-open
		expect(last(sent)).toEqual([[], 'a.md']);
		await tracker.opened('a.md');
		expect(last(sent)).toEqual([['a.md'], 'a.md']);
	});

	it('keeps a seen file while shown, so switching back to it is a tab switch', async () => {
		const { ws, sent, tracker } = setup();
		ws.shown = ['a.md'];
		ws.active = 'a.md';
		await tracker.opened('a.md');
		ws.shown = ['a.md', 'b.md'];
		ws.active = 'b.md';
		await tracker.opened('b.md');
		ws.active = 'a.md';
		await tracker.report();
		expect(last(sent)).toEqual([['a.md', 'b.md'], 'a.md']);
	});

	it('forgets a closed file, so opening it again is a new open', async () => {
		const { ws, sent, tracker } = setup();
		ws.shown = ['a.md', 'b.md'];
		ws.active = 'a.md';
		await tracker.opened('a.md');
		await tracker.opened('b.md');
		ws.shown = ['a.md']; // b.md's tab closed
		await tracker.report();
		ws.shown = ['a.md', 'b.md']; // b.md shown again, not opened yet
		await tracker.report();
		expect(last(sent)).toEqual([['a.md'], 'a.md']);
	});

	it('skips a report identical to the last one', async () => {
		const { ws, sent, tracker } = setup();
		ws.shown = ['a.md'];
		ws.active = 'a.md';
		await tracker.opened('a.md');
		await tracker.report();
		await tracker.report();
		expect(sent).toHaveLength(1);
	});
});
