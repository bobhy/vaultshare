/**
 * Unit tests for the open-file list reported to the engine.
 *
 * @packageDocumentation
 */

import type { TextFileView } from 'obsidian';
import { describe, expect, it } from 'vitest';
import { makeTextFileView, makeWorkspaceApp } from '../test-helpers';
import { OpenPathsTracker } from './open-paths';

interface ViewEntry {
	path: string;
	shown?: boolean;
	extra?: Record<string, unknown>;
}

function setup(): {
	ws: { views: ViewEntry[]; active: string };
	sent: [string[], string][];
	tracker: OpenPathsTracker;
} {
	const ws = { views: [] as ViewEntry[], active: '' };
	const sent: [string[], string][] = [];
	const app = makeWorkspaceApp({
		getViews: (): TextFileView[] =>
			ws.views.map((v) => makeTextFileView({ path: v.path, shown: v.shown, extra: v.extra })),
		getActiveFilePath: () => ws.active || null,
	});
	const tracker = new OpenPathsTracker(app, (paths, active) => {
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
	it('reports all currently visible views active-first (including restored startup tabs)', async () => {
		const { ws, sent, tracker } = setup();
		ws.views = [{ path: 'b.md' }, { path: 'a.md' }];
		ws.active = 'a.md';
		await tracker.report();
		expect(last(sent)).toEqual([['a.md', 'b.md'], 'a.md']);
	});

	it('updates open paths and active-first ordering when tabs switch or close', async () => {
		const { ws, sent, tracker } = setup();
		ws.views = [{ path: 'a.md' }, { path: 'b.md' }, { path: 'c.md' }];
		ws.active = 'a.md';
		await tracker.report();
		expect(last(sent)).toEqual([['a.md', 'b.md', 'c.md'], 'a.md']);

		ws.active = 'b.md';
		await tracker.report();
		expect(last(sent)).toEqual([['b.md', 'a.md', 'c.md'], 'b.md']);

		ws.views = [{ path: 'b.md' }];
		await tracker.report();
		expect(last(sent)).toEqual([['b.md'], 'b.md']);
	});

	it('excludes hidden background tabs and collapsed sidebar panes while keeping visible splits', async () => {
		const { ws, sent, tracker } = setup();
		ws.views = [
			{ path: 'split-left.md', shown: true },
			{ path: 'background-tab.md', shown: false },
			{ path: 'sidebar-collapsed.md', shown: false },
			{ path: 'split-right.md', shown: true },
		];
		ws.active = 'split-right.md';
		await tracker.report();
		expect(last(sent)).toEqual([['split-right.md', 'split-left.md'], 'split-right.md']);
	});

	it('places active file first even if not backed by a TextFileView and deduplicates splits', async () => {
		const { ws, sent, tracker } = setup();
		ws.views = [
			{ path: 'alpha.md', shown: true },
			{ path: 'alpha.md', shown: true },
			{ path: 'beta.md', shown: true },
		];
		ws.active = 'zeta.md';
		await tracker.report();
		expect(last(sent)).toEqual([['zeta.md', 'alpha.md', 'beta.md'], 'zeta.md']);
	});

	it('reports visible paths sorted alphabetically when active file is null', async () => {
		const { ws, sent, tracker } = setup();
		ws.views = [
			{ path: 'c.md', shown: true },
			{ path: 'a.md', shown: true },
			{ path: 'b.md', shown: false },
		];
		ws.active = '';
		await tracker.report();
		expect(last(sent)).toEqual([['a.md', 'c.md'], '']);
	});

	it('treats a view whose containerEl lacks isShown as visible', async () => {
		const { ws, sent, tracker } = setup();
		ws.views = [{ path: 'stub.md', extra: { containerEl: {} } }];
		ws.active = '';
		await tracker.report();
		expect(last(sent)).toEqual([['stub.md'], '']);
	});

	it('skips a report identical to the last one', async () => {
		const { ws, sent, tracker } = setup();
		ws.views = [{ path: 'a.md' }];
		ws.active = 'a.md';
		await tracker.report();
		await tracker.report();
		expect(sent).toHaveLength(1);
	});
});
