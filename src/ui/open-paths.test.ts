/**
 * Unit tests for the open-file list reported to the engine.
 *
 * @packageDocumentation
 */

import { describe, expect, it } from 'vitest';
import { makeTextFileView, makeWorkspaceApp } from '../test-helpers';
import { OpenPathsTracker } from './open-paths';

function setup(): {
	ws: { shown: string[]; active: string };
	sent: [string[], string][];
	tracker: OpenPathsTracker;
} {
	const ws = { shown: [] as string[], active: '' };
	const sent: [string[], string][] = [];
	const app = makeWorkspaceApp({
		getViews: () => ws.shown.map((path) => makeTextFileView({ path })),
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
	it('reports all currently shown views and the active file immediately (including restored startup tabs)', async () => {
		const { ws, sent, tracker } = setup();
		ws.shown = ['b.md', 'a.md'];
		ws.active = 'a.md';
		await tracker.report();
		expect(last(sent)).toEqual([['a.md', 'b.md'], 'a.md']);
	});

	it('updates open paths when tabs switch or close', async () => {
		const { ws, sent, tracker } = setup();
		ws.shown = ['a.md', 'b.md'];
		ws.active = 'a.md';
		await tracker.report();
		ws.active = 'b.md';
		await tracker.report();
		expect(last(sent)).toEqual([['a.md', 'b.md'], 'b.md']);
		ws.shown = ['b.md'];
		await tracker.report();
		expect(last(sent)).toEqual([['b.md'], 'b.md']);
	});

	it('skips a report identical to the last one', async () => {
		const { ws, sent, tracker } = setup();
		ws.shown = ['a.md'];
		ws.active = 'a.md';
		await tracker.report();
		await tracker.report();
		expect(sent).toHaveLength(1);
	});
});
