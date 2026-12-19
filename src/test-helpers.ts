/**
 * Shared test helpers for constructing mock Obsidian `App`, `Workspace`,
 * `Plugin`, and `TextFileView` instances across Vitest suites.
 *
 * @packageDocumentation
 */

import { type App, Notice, Platform, type Plugin, TFile, TextFileView } from 'obsidian';
import { vi } from 'vitest';

/** Simulated Obsidian platform mode for unit tests. */
export type PlatformMode = 'desktop' | 'mobile' | 'ios';

/** Sets mocked `Platform` flags and `document.body`'s `.is-mobile` class. */
export function setPlatformMode(mode: PlatformMode): void {
	const isMobile = mode !== 'desktop';
	const p = Platform as unknown as {
		isDesktop: boolean;
		isDesktopApp: boolean;
		isMobile: boolean;
		isMobileApp: boolean;
		isIosApp: boolean;
	};
	p.isDesktop = !isMobile;
	p.isDesktopApp = !isMobile;
	p.isMobile = isMobile;
	p.isMobileApp = isMobile;
	p.isIosApp = mode === 'ios';
	if (typeof window !== 'undefined' && window.document.body) {
		window.document.body.classList.toggle('is-mobile', isMobile);
	}
}

/** Recorded notice entry exposed by the `obsidian` Vitest mock. */
export interface MockNoticeEntry {
	/** Notice message text. */
	message: string;
	/** Duration passed to `new Notice(message, duration)`. */
	duration?: number;
}

interface MockNoticeClass {
	readonly instances: MockNoticeEntry[];
	reset(): void;
}

/** Returns notices recorded by the mocked `Notice` class. */
export function getRecordedNotices(): readonly MockNoticeEntry[] {
	return (Notice as unknown as MockNoticeClass).instances;
}

/** Clears notices recorded by the mocked `Notice` class. */
export function resetRecordedNotices(): void {
	(Notice as unknown as MockNoticeClass).reset();
}

/** Creates a `TFile` instance populated with `path`. */
export function makeTFile(path: string): TFile {
	const file = new TFile();
	const idx = path.lastIndexOf('/');
	const name = idx >= 0 ? path.slice(idx + 1) : path;
	const dot = name.lastIndexOf('.');
	file.path = path;
	file.name = name;
	file.basename = dot >= 0 ? name.slice(0, dot) : name;
	file.extension = dot >= 0 ? name.slice(dot + 1) : '';
	file.stat = { ctime: 0, mtime: 0, size: 0 };
	return file;
}

/** Creates a `TextFileView` instance with optional file path, visibility, save hook, and extra fields. */
export function makeTextFileView(options: {
	path?: string;
	shown?: boolean;
	save?: () => Promise<void>;
	extra?: Record<string, unknown>;
} = {}): TextFileView {
	const view = Object.create(TextFileView.prototype) as TextFileView;
	view.file = options.path !== undefined ? makeTFile(options.path) : null;
	view.containerEl = { isShown: () => options.shown ?? true } as unknown as HTMLElement;
	if (options.save) {
		view.save = options.save;
	}
	if (options.extra) {
		Object.assign(view, options.extra);
	}
	return view;
}

/** Creates a mock `App` whose `workspace` exposes the given leaves and active file/view. */
export function makeWorkspaceApp(options: {
	getViews: () => TextFileView[];
	getActiveView?: () => TextFileView | null;
	getActiveFilePath?: () => string | null;
}): App {
	return {
		workspace: {
			iterateAllLeaves: (cb: (leaf: { view: TextFileView }) => void) => {
				for (const view of options.getViews()) {
					cb({ view });
				}
			},
			getActiveViewOfType: () => options.getActiveView?.() ?? null,
			getActiveFile: () => {
				const p = options.getActiveFilePath?.();
				return p ? makeTFile(p) : null;
			},
		},
	} as unknown as App;
}

/** Creates a mock `App` with vault config/adapter and optional plugin registry. */
export function makeVaultApp(options: {
	vaultName?: string;
	configDir?: string;
	enabledPlugins?: string[];
	omitRegistry?: boolean;
	communityPluginsJson?: string;
}): App {
	const configDir = options.configDir ?? 'test-config';
	return {
		vault: {
			configDir,
			getName: () => options.vaultName ?? 'My Vault',
			adapter: {
				exists: vi.fn((p: string) =>
					Promise.resolve(
						p === `${configDir}/community-plugins.json` && options.communityPluginsJson !== undefined,
					),
				),
				read: vi.fn(() => Promise.resolve(options.communityPluginsJson ?? '[]')),
			},
		},
		...(options.omitRegistry
			? {}
			: {
				plugins: {
					enabledPlugins: new Set(options.enabledPlugins ?? []),
				},
			}),
	} as unknown as App;
}

type EventHandler = (...args: unknown[]) => void;

/** Creates a mock `Plugin` recording multiple listeners per event name with a microtask-flushing `fire`. */
export function makeFakePlugin(
	views: TextFileView[] = [],
	getActiveFilePath: () => string | null = () => views[0]?.file?.path ?? null,
): {
	plugin: Plugin;
	fire: (event: string, ...args: unknown[]) => Promise<void>;
	cleanups: Array<() => void>;
	domOptions: Map<string, Array<boolean | AddEventListenerOptions | undefined>>;
	domTargets: Map<string, unknown[]>;
} {
	const handlers = new Map<string, EventHandler[]>();
	const domOptions = new Map<string, Array<boolean | AddEventListenerOptions | undefined>>();
	const domTargets = new Map<string, unknown[]>();
	const cleanups: Array<() => void> = [];
	const add = (name: string, cb: EventHandler): void => {
		const list = handlers.get(name) ?? [];
		list.push(cb);
		handlers.set(name, list);
	};
	const storage = new Map<string, unknown>();
	const plugin = {
		register: (cb: () => void) => {
			cleanups.push(cb);
		},
		registerDomEvent: (
			el: unknown,
			type: string,
			cb: EventHandler,
			options?: boolean | AddEventListenerOptions,
		) => {
			add(type, cb);
			const opts = domOptions.get(type) ?? [];
			opts.push(options);
			domOptions.set(type, opts);
			const targets = domTargets.get(type) ?? [];
			targets.push(el);
			domTargets.set(type, targets);
		},
		registerEvent: () => undefined,
		app: {
			loadLocalStorage: (key: string) => storage.get(key) ?? null,
			saveLocalStorage: (key: string, data: unknown) => {
				if (data === null) {
					storage.delete(key);
				} else {
					storage.set(key, data);
				}
			},
			workspace: {
				iterateAllLeaves: (cb: (leaf: { view: TextFileView }) => void) => {
					for (const view of views) {
						cb({ view });
					}
				},
				getActiveFile: () => {
					const p = getActiveFilePath();
					return p ? makeTFile(p) : null;
				},
				on: (name: string, cb: EventHandler) => {
					add(name, cb);
					return {};
				},
			},
		},
	} as unknown as Plugin;
	const fire = async (event: string, ...args: unknown[]): Promise<void> => {
		for (const cb of handlers.get(event) ?? []) {
			cb(...args);
		}
		// Drain chained microtasks (e.g. saveOpenEditors().then(() => flushHighPriority())).
		for (let i = 0; i < 6; i++) {
			await Promise.resolve();
		}
	};
	return { plugin, fire, cleanups, domOptions, domTargets };
}
