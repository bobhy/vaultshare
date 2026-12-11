/**
 * Tracks the files open in a view and reports them to the Go engine
 * (`setOpenPaths`) so open files with pending Drive changes run in the
 * interactive lane with the active file first (`sync-engine-design.md` §3, §7).
 *
 * @packageDocumentation
 */

import { type App, TextFileView } from 'obsidian';

/** Sends the open files and the active one to the engine. */
export type OpenPathsSender = (paths: string[], active: string) => Promise<void>;

/** Keeps the engine's list of open files current. */
export class OpenPathsTracker {
	private readonly app: App;
	private readonly send: OpenPathsSender;
	/** The last report sent, to skip repeats (layout changes are frequent). */
	private lastSent = '';

	/** Creates a tracker reading the workspace of `app` and reporting with `send`. */
	constructor(app: App, send: OpenPathsSender) {
		this.app = app;
		this.send = send;
	}

	/** Reports the current open files and active file, if they changed. */
	async report(): Promise<void> {
		const paths = [...this.shownPaths()].sort();
		const active = this.app.workspace.getActiveFile()?.path ?? '';
		const key = JSON.stringify([paths, active]);
		if (key === this.lastSent) {
			return;
		}
		this.lastSent = key;
		await this.send(paths, active);
	}

	/** Paths of the files shown in any text view. */
	private shownPaths(): Set<string> {
		const shown = new Set<string>();
		this.app.workspace.iterateAllLeaves((leaf) => {
			const view = leaf.view;
			if (view instanceof TextFileView && view.file) {
				shown.add(view.file.path);
			}
		});
		return shown;
	}
}
