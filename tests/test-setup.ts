/**
 * Vitest DOM setup installing Obsidian's `HTMLElement` helper methods
 * (`createEl`, `createDiv`, `createSpan`, `empty`, `addClass`, etc.) on
 * `happy-dom` elements so UI views and settings tabs can be tested directly.
 *
 * @packageDocumentation
 */

interface DomElementInfo {
	cls?: string | string[];
	text?: string;
	attr?: Record<string, string | number | boolean | null>;
	title?: string;
	type?: string;
	value?: string;
	placeholder?: string;
}

function applyDomInfo(el: HTMLElement, info?: DomElementInfo | string): void {
	if (typeof info === 'string') {
		el.className = info;
		return;
	}
	if (!info) {
		return;
	}
	if (typeof info.cls === 'string') {
		for (const c of info.cls.split(/\s+/).filter(Boolean)) {
			el.classList.add(c);
		}
	} else if (Array.isArray(info.cls)) {
		for (const c of info.cls.filter(Boolean)) {
			el.classList.add(c);
		}
	}
	if (info.text !== undefined) {
		el.textContent = info.text;
	}
	if (info.title !== undefined) {
		el.title = info.title;
	}
	if (info.type !== undefined) {
		el.setAttribute('type', info.type);
	}
	if (info.value !== undefined) {
		(el as HTMLInputElement).value = info.value;
	}
	if (info.placeholder !== undefined) {
		el.setAttribute('placeholder', info.placeholder);
	}
	if (info.attr) {
		for (const [k, v] of Object.entries(info.attr)) {
			if (v === null) {
				el.removeAttribute(k);
			} else {
				el.setAttribute(k, String(v));
			}
		}
	}
}

interface ObsidianElementProto {
	createEl(tag: string, info?: DomElementInfo | string, cb?: (el: HTMLElement) => void): HTMLElement;
	createDiv(info?: DomElementInfo | string, cb?: (el: HTMLDivElement) => void): HTMLDivElement;
	createSpan(info?: DomElementInfo | string, cb?: (el: HTMLSpanElement) => void): HTMLSpanElement;
	empty(): void;
	setText(val: string): void;
	addClass(...classes: string[]): void;
	removeClass(...classes: string[]): void;
	toggleClass(classes: string | string[], value: boolean): void;
	setAttr(key: string, value: string | number | boolean | null): void;
	show(): void;
	hide(): void;
	toggle(show: boolean): void;
}

if (typeof HTMLElement !== 'undefined') {
	const proto = HTMLElement.prototype as unknown as ObsidianElementProto;

	proto.createEl = function (
		this: HTMLElement,
		tag: string,
		info?: DomElementInfo | string,
		cb?: (el: HTMLElement) => void,
	): HTMLElement {
		const child = this.ownerDocument.createElement(tag);
		applyDomInfo(child, info);
		this.appendChild(child);
		cb?.(child);
		return child;
	};

	proto.createDiv = function (
		this: HTMLElement,
		info?: DomElementInfo | string,
		cb?: (el: HTMLDivElement) => void,
	): HTMLDivElement {
		const child = this.ownerDocument.createElement('div');
		applyDomInfo(child, info);
		this.appendChild(child);
		cb?.(child);
		return child;
	};

	proto.createSpan = function (
		this: HTMLElement,
		info?: DomElementInfo | string,
		cb?: (el: HTMLSpanElement) => void,
	): HTMLSpanElement {
		const child = this.ownerDocument.createElement('span');
		applyDomInfo(child, info);
		this.appendChild(child);
		cb?.(child);
		return child;
	};

	proto.empty = function (this: HTMLElement): void {
		while (this.firstChild) {
			this.removeChild(this.firstChild);
		}
	};

	proto.setText = function (this: HTMLElement, val: string): void {
		this.textContent = val;
	};

	proto.addClass = function (this: HTMLElement, ...classes: string[]): void {
		for (const c of classes) {
			for (const part of c.split(/\s+/).filter(Boolean)) {
				this.classList.add(part);
			}
		}
	};

	proto.removeClass = function (this: HTMLElement, ...classes: string[]): void {
		for (const c of classes) {
			for (const part of c.split(/\s+/).filter(Boolean)) {
				this.classList.remove(part);
			}
		}
	};

	proto.toggleClass = function (this: HTMLElement, classes: string | string[], value: boolean): void {
		const list = Array.isArray(classes) ? classes : classes.split(/\s+/).filter(Boolean);
		for (const c of list) {
			this.classList.toggle(c, value);
		}
	};

	proto.setAttr = function (this: HTMLElement, key: string, value: string | number | boolean | null): void {
		if (value === null) {
			this.removeAttribute(key);
		} else {
			this.setAttribute(key, String(value));
		}
	};

	proto.show = function (this: HTMLElement): void {
		this.style.removeProperty('display');
	};

	proto.hide = function (this: HTMLElement): void {
		this.style.setProperty('display', 'none');
	};

	proto.toggle = function (this: HTMLElement, show: boolean): void {
		if (show) {
			this.style.removeProperty('display');
		} else {
			this.style.setProperty('display', 'none');
		}
	};
}

if (typeof document !== 'undefined') {
	const g = globalThis as unknown as {
		createDiv?: (info?: DomElementInfo | string) => HTMLDivElement;
		createSpan?: (info?: DomElementInfo | string) => HTMLSpanElement;
		createEl?: (tag: string, info?: DomElementInfo | string) => HTMLElement;
	};
	g.createEl = (tag: string, info?: DomElementInfo | string): HTMLElement => {
		const el = document.createElement(tag);
		applyDomInfo(el, info);
		return el;
	};
	g.createDiv = (info?: DomElementInfo | string): HTMLDivElement => {
		const el = document.createElement('div');
		applyDomInfo(el, info);
		return el;
	};
	g.createSpan = (info?: DomElementInfo | string): HTMLSpanElement => {
		const el = document.createElement('span');
		applyDomInfo(el, info);
		return el;
	};
}
