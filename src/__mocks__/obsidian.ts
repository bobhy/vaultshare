/**
 * Obsidian API mock for Vitest unit tests running in Node.js.
 *
 * @packageDocumentation
 */

import type { RequestUrlParam, RequestUrlResponse } from 'obsidian';

/** Mirrors Obsidian's `apiVersion` matching `manifest.json` `minAppVersion`. */
export const apiVersion = '1.13.0';

/** Mirrors Obsidian's `Platform` flags for unit tests. */
export const Platform = {
	isDesktop: true,
	isDesktopApp: true,
	isMobile: false,
	isMobileApp: false,
	isIosApp: false,
	isAndroidApp: false,
};

/** Recorded notice entry for unit-test assertions. */
export interface RecordedNotice {
	/** Notice message text. */
	message: string;
	/** Duration argument passed to `new Notice(message, duration)`. */
	duration?: number;
}

/** Minimal `Notice` mock that records constructed instances for assertions. */
export class Notice {
	/** All notices constructed since the last `Notice.reset()`. */
	static readonly instances: RecordedNotice[] = [];

	/** Clears recorded notice instances. */
	static reset(): void {
		Notice.instances.length = 0;
	}

	message: string;
	readonly duration?: number;

	/** Records the notice message and optional duration. */
	constructor(message: string, duration?: number) {
		this.message = message;
		this.duration = duration;
		Notice.instances.push({ message, duration });
	}

	/** Updates the notice message. */
	setMessage(message: string): this {
		this.message = message;
		return this;
	}

	/** No-op hide stub. */
	hide(): void {
		// no-op in unit tests
	}
}

/** Mirrors Obsidian's `normalizePath` (NFC, NBSP replacement, POSIX slashes). */
export function normalizePath(path: string): string {
	return path
		.normalize('NFC')
		.replace(/[\u00A0\u202F]/g, ' ')
		.replace(/\\/g, '/')
		.replace(/\/+/g, '/')
		.replace(/^\/+|\/+$/g, '');
}

type EventCallback = (...data: unknown[]) => unknown;

interface RegisteredListener {
	callback: EventCallback;
	ctx?: unknown;
}

/** Minimal `Events` mock supporting `on`, `off`, `offref`, `trigger`, and `tryTrigger`. */
export class Events {
	private readonly listeners = new Map<string, Set<RegisteredListener>>();

	/** Registers a callback for the named event and returns an `EventRef` handle. */
	on(name: string, callback: EventCallback, ctx?: unknown): { name: string; callback: EventCallback; ctx?: unknown } {
		let set = this.listeners.get(name);
		if (!set) {
			set = new Set();
			this.listeners.set(name, set);
		}
		const entry: RegisteredListener = { callback, ctx };
		set.add(entry);
		return { name, callback, ctx };
	}

	/** Removes a callback registered for `name`. */
	off(name: string, callback: EventCallback): void {
		const set = this.listeners.get(name);
		if (!set) {
			return;
		}
		for (const entry of set) {
			if (entry.callback === callback) {
				set.delete(entry);
			}
		}
	}

	/** Removes a previously registered event reference. */
	offref(ref: { name: string; callback: EventCallback }): void {
		this.off(ref.name, ref.callback);
	}

	/** Invokes all listeners for `name`, isolating exceptions as Obsidian does. */
	trigger(name: string, ...data: unknown[]): void {
		const set = this.listeners.get(name);
		if (!set) {
			return;
		}
		for (const entry of [...set]) {
			try {
				entry.callback.apply(entry.ctx, data);
			} catch {
				// Obsidian isolates listener exceptions so remaining listeners run.
			}
		}
	}

	/** Invokes a single event reference with `args`. */
	tryTrigger(evt: { callback: EventCallback; ctx?: unknown }, args: unknown[]): void {
		try {
			evt.callback.apply(evt.ctx, args);
		} catch {
			// Obsidian isolates listener exceptions.
		}
	}
}

/** Minimal `Component` lifecycle base class. */
export class Component {
	private readonly intervals: number[] = [];

	/** Registers a cleanup callback. */
	register(_cb: () => unknown): void {
		// no-op in unit tests
	}

	/** Registers an event reference for cleanup. */
	registerEvent(_eventRef: unknown): void {
		// no-op in unit tests
	}

	/** Registers a DOM event listener for cleanup. */
	registerDomEvent(_el: unknown, _type: string, _callback: (...args: unknown[]) => unknown): void {
		// no-op in unit tests
	}

	/** Registers an interval handle for cleanup. */
	registerInterval(id: number): number {
		this.intervals.push(id);
		return id;
	}

	/** Clears all intervals registered via `registerInterval`. */
	unload(): void {
		for (const id of this.intervals.splice(0)) {
			clearInterval(id);
		}
	}
}

/** Minimal `Plugin` base class for tests importing `src/main.ts` or plugin helpers. */
export class Plugin extends Component {
	app: unknown;
	manifest: unknown;

	/** Stores `app` and `manifest` references. */
	constructor(app?: unknown, manifest?: unknown) {
		super();
		this.app = app;
		this.manifest = manifest;
	}
}

/** Minimal `TAbstractFile` base class. */
export class TAbstractFile {
	path: string;
	name: string;

	/** Initializes path and basename. */
	constructor(path = '') {
		this.path = path;
		const idx = path.lastIndexOf('/');
		this.name = idx >= 0 ? path.slice(idx + 1) : path;
	}
}

/** Minimal `TFile` mock extending `TAbstractFile`. */
export class TFile extends TAbstractFile {
	stat: { ctime: number; mtime: number; size: number };
	basename: string;
	extension: string;

	/** Initializes file path, name, extension, and stat. */
	constructor(path = '', stat = { ctime: 0, mtime: 0, size: 0 }) {
		super(path);
		this.stat = stat;
		const dot = this.name.lastIndexOf('.');
		this.basename = dot >= 0 ? this.name.slice(0, dot) : this.name;
		this.extension = dot >= 0 ? this.name.slice(dot + 1) : '';
	}
}

/** Minimal `TFolder` mock extending `TAbstractFile`. */
export class TFolder extends TAbstractFile {
	children: TAbstractFile[] = [];
}

/** Minimal `PluginSettingTab` stub supporting Obsidian 1.13+ declarative settings. */
export class PluginSettingTab {
	app: unknown;
	plugin: unknown;
	containerEl: unknown = {};

	/** Stores references for mocked tab construction. */
	constructor(app: unknown, plugin: unknown) {
		this.app = app;
		this.plugin = plugin;
	}

	/** Default declarative settings hook (overridden by subclasses). */
	getSettingDefinitions(): unknown[] {
		return [];
	}

	/** Default display stub. */
	display(): void {
		// no-op
	}

	/** Default hide stub. */
	hide(): void {
		// no-op
	}

	/** No-op declarative settings update stub. */
	update(): void {
		// no-op
	}

	/** No-op declarative settings DOM refresh stub. */
	refreshDomState(): void {
		// no-op
	}

	/** Default declarative setting reader stub. */
	getControlValue(_key: string): unknown {
		return undefined;
	}

	/** Default declarative setting writer stub. */
	setControlValue(_key: string, _value: unknown): void | Promise<void> {
		// no-op
	}
}

/** Minimal `ItemView` stub extending `Component`. */
export class ItemView extends Component {
	leaf: unknown;
	containerEl: HTMLElement;
	contentEl: HTMLElement;

	/** Stores the workspace leaf and initializes real DOM containers when available. */
	constructor(leaf?: unknown) {
		super();
		this.leaf = leaf;
		if (typeof document !== 'undefined') {
			this.containerEl = document.createElement('div');
			this.contentEl = document.createElement('div');
			this.containerEl.appendChild(this.contentEl);
		} else {
			this.containerEl = {} as HTMLElement;
			this.contentEl = {} as HTMLElement;
		}
	}
}

/** Minimal `Modal` stub with DOM-backed containers and `open()` / `close()` hooks. */
export class Modal {
	app: unknown;
	containerEl: HTMLElement;
	modalEl: HTMLElement;
	contentEl: HTMLElement;
	titleEl: HTMLElement;

	/** Stores `app` and creates DOM elements when `document` is available. */
	constructor(app: unknown) {
		this.app = app;
		if (typeof document !== 'undefined') {
			this.containerEl = document.createElement('div');
			this.modalEl = document.createElement('div');
			this.titleEl = document.createElement('div');
			this.contentEl = document.createElement('div');
			this.modalEl.appendChild(this.titleEl);
			this.modalEl.appendChild(this.contentEl);
			this.containerEl.appendChild(this.modalEl);
			document.body.appendChild(this.containerEl);
		} else {
			this.containerEl = {} as HTMLElement;
			this.modalEl = {} as HTMLElement;
			this.titleEl = {} as HTMLElement;
			this.contentEl = {} as HTMLElement;
		}
	}

	/** Opens the modal and triggers `onOpen()`. */
	open(): void {
		this.onOpen();
	}

	/** Closes the modal, triggers `onClose()`, and detaches its DOM container. */
	close(): void {
		this.onClose();
		if (typeof document !== 'undefined' && this.containerEl.parentNode) {
			this.containerEl.parentNode.removeChild(this.containerEl);
		}
	}

	/** Lifecycle hook overridden by subclasses. */
	onOpen(): void {}

	/** Lifecycle hook overridden by subclasses. */
	onClose(): void {}
}

/** Minimal `TextFileView` stub extending `ItemView`. */
export class TextFileView extends ItemView {
	file: TFile | null = null;

	/** Default no-op save stub. */
	save(): Promise<void> {
		return Promise.resolve();
	}
}

/** Minimal `MarkdownView` stub extending `TextFileView`. */
export class MarkdownView extends TextFileView {
	editor: unknown;
}

/** Minimal `ButtonComponent` stub rendering a real `<button>` in DOM tests. */
export class ButtonComponent {
	readonly buttonEl: HTMLButtonElement | null = null;

	/** Creates and appends a `<button>` when `containerEl` is a DOM element. */
	constructor(containerEl?: unknown) {
		if (typeof document !== 'undefined' && containerEl instanceof HTMLElement) {
			this.buttonEl = document.createElement('button');
			containerEl.appendChild(this.buttonEl);
		}
	}

	/** Sets button text. */
	setButtonText(name: string): this {
		if (this.buttonEl) {
			this.buttonEl.textContent = name;
		}
		return this;
	}

	/** Sets button tooltip (`aria-label` / `title`). */
	setTooltip(tooltip: string): this {
		if (this.buttonEl) {
			this.buttonEl.setAttribute('aria-label', tooltip);
			this.buttonEl.title = tooltip;
		}
		return this;
	}

	/** Marks button as CTA. */
	setCta(): this {
		this.buttonEl?.classList.add('mod-cta');
		return this;
	}

	/** Removes CTA styling from the button. */
	removeCta(): this {
		this.buttonEl?.classList.remove('mod-cta');
		return this;
	}

	/** Marks button as warning. */
	setWarning(): this {
		this.buttonEl?.classList.add('mod-warning');
		return this;
	}

	/** Marks button as destructive. */
	setDestructive(): this {
		this.buttonEl?.classList.add('mod-warning');
		return this;
	}

	/** Removes destructive styling from the button. */
	removeDestructive(): this {
		this.buttonEl?.classList.remove('mod-warning');
		return this;
	}

	/** Disables or enables button. */
	setDisabled(disabled: boolean): this {
		if (this.buttonEl) {
			this.buttonEl.disabled = disabled;
		}
		return this;
	}

	/** Registers click handler. */
	onClick(cb: () => unknown): this {
		this.buttonEl?.addEventListener('click', () => {
			void cb();
		});
		return this;
	}
}

/** Minimal `DropdownComponent` stub rendering a real `<select>` in DOM tests. */
export class DropdownComponent {
	readonly selectEl: HTMLSelectElement | null = null;

	/** Creates and appends a `<select>` when `containerEl` is a DOM element. */
	constructor(containerEl?: unknown) {
		if (typeof document !== 'undefined' && containerEl instanceof HTMLElement) {
			this.selectEl = document.createElement('select');
			containerEl.appendChild(this.selectEl);
		}
	}

	/** Adds a single option. */
	addOption(value: string, display: string): this {
		if (this.selectEl) {
			const opt = document.createElement('option');
			opt.value = value;
			opt.textContent = display;
			this.selectEl.appendChild(opt);
		}
		return this;
	}

	/** Adds multiple options from a value-to-label map. */
	addOptions(options: Record<string, string>): this {
		for (const [value, display] of Object.entries(options)) {
			this.addOption(value, display);
		}
		return this;
	}

	/** Sets selected value. */
	setValue(value: string): this {
		if (this.selectEl) {
			this.selectEl.value = value;
		}
		return this;
	}

	/** Registers change handler. */
	onChange(cb: (value: string) => unknown): this {
		this.selectEl?.addEventListener('change', () => {
			void cb(this.selectEl?.value ?? '');
		});
		return this;
	}
}

/** No-op `setIcon` mock setting a data attribute on the element when present. */
export function setIcon(el: { setAttribute?: (k: string, v: string) => void }, icon: string): void {
	el.setAttribute?.('data-icon', icon);
}

/** Fallback stub for `requestUrl`; unit tests inject a mock requester directly. */
export function requestUrl(_request: RequestUrlParam | string): Promise<RequestUrlResponse> {
	return Promise.reject(new Error('requestUrl mock not configured'));
}
