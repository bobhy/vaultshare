/**
 * Tracks the files open in a view and reports them to the Go engine
 * (`setOpenPaths`), which uses the list to tell a tab switch from a real open
 * (`sync-engine-design.md` §7, Open File With a Known Pending Change).
 *
 * The report holds only files that have been in the active editor since their
 * view opened (seen through `file-open`). That keeps it independent of whether
 * Obsidian fires `layout-change` before or after `file-open`: a file opened in a
 * new view, or in a background tab, is not in the report until its own open
 * event has reached the engine.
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
	/** Files shown in a view that have been in the active editor. */
	private readonly seen = new Set<string>();
	/** The last report sent, to skip repeats (layout changes are frequent). */
	private lastSent = '';

	/** Creates a tracker reading the workspace of `app` and reporting with `send`. */
	constructor(app: App, send: OpenPathsSender) {
		this.app = app;
		this.send = send;
	}

	/**
	 * Records that `path` was opened in the active editor and reports. Call it
	 * after the open event for `path` has reached the engine.
	 */
	async opened(path: string): Promise<void> {
		this.seen.add(path);
		await this.report();
	}

	/** Reports the current open files, if they changed (on `layout-change`). */
	async report(): Promise<void> {
		const shown = this.shownPaths();
		for (const path of [...this.seen]) {
			if (!shown.has(path)) {
				this.seen.delete(path); // closed: opening it again is a new open
			}
		}
		const paths = [...this.seen].sort();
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
