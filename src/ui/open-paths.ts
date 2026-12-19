/**
 * Tracks the files currently visible in a view and reports them to the Go engine
 * (`setOpenPaths`) so visible open files drive presence overlap and pending
 * Drive changes run in the interactive lane with the active file first
 * (`sync-engine-design.md` §2, §3, §7).
 *
 * @packageDocumentation
 */

import { type App, TextFileView } from 'obsidian';

/** Sends the visible open files (active first) and the active file to the engine. */
export type OpenPathsSender = (paths: string[], active: string) => Promise<void>;

/** Keeps the engine's list of visible open files current. */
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

	/** Reports the currently visible open files (active first) and active file, if they changed. */
	async report(): Promise<void> {
		const active = this.app.workspace.getActiveFile()?.path ?? '';
		const shown = this.shownPaths();
		const others = [...shown].filter((p) => p !== active).sort();
		const paths = active ? [active, ...others] : others;
		const key = JSON.stringify([paths, active]);
		if (key === this.lastSent) {
			return;
		}
		this.lastSent = key;
		await this.send(paths, active);
	}

	/** Paths of the files currently visible in a text view (`containerEl.isShown()`). */
	private shownPaths(): Set<string> {
		const shown = new Set<string>();
		this.app.workspace.iterateAllLeaves((leaf) => {
			const view = leaf.view;
			if (!(view instanceof TextFileView) || !view.file) {
				return;
			}
			const el = view.containerEl;
			const visible = el && typeof el.isShown === 'function' ? el.isShown() : true;
			if (visible) {
				shown.add(view.file.path);
			}
		});
		return shown;
	}
}
