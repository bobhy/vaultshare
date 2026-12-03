/**
 * Shared TypeScript interfaces for the Go WebAssembly runtime bridge and host handles.
 *
 * @packageDocumentation
 */

import type { App } from 'obsidian';

/** Shape of the global `Go` class installed by Go's `wasm_exec.js`. */
export interface GoRuntimeInstance {
	/** Imports to pass to `WebAssembly.instantiate`. */
	importObject: WebAssembly.Imports;
	/** Runs the Go program; resolves when it exits. */
	run(instance: WebAssembly.Instance): Promise<void>;
}

/** Constructor for Go's `wasm_exec.js` runtime class. */
export type GoRuntimeConstructor = new () => GoRuntimeInstance;

/** Functions exported onto `window.__vaultshare` by `go/cmd/plugin`. */
export interface WasmBridgeApi {
	/** Calls a bridge method with a JSON payload; resolves with the JSON result. */
	invoke(method: string, payloadJson: string): Promise<string>;
	/** Stops the engine and lets the Go program exit. */
	shutdown(): void;
}

/** Single-root host capabilities injected once onto `window.__vaultshareHost`. */
export interface WasmHostBridge {
	/** The Obsidian app, Go's single root for vault and workspace calls. */
	app: App;
	/** The `obsidian` module, for classes such as `Notice`. */
	obsidian: typeof import('obsidian');
	/** Runs `fn` with `path`'s open editors locked (`OpenFileLocker.withLock`). */
	withOpenFileLock: (path: string, fn: () => Promise<void>) => Promise<void>;
	/** Delivers a Go event (`kind`, JSON payload) to TypeScript listeners. */
	emitEvent: (kind: string, jsonPayload: string) => void;
}

/** Window extension exposing the Go runtime constructor and plugin Wasm bridge. */
export interface WasmWindowGlobals {
	/** Set by `wasm_exec.js`. */
	Go?: GoRuntimeConstructor;
	/** Set by the Go program once it is ready. */
	__vaultshare?: WasmBridgeApi;
	/** Set by TypeScript before the Go program starts. */
	__vaultshareHost?: WasmHostBridge;
}
