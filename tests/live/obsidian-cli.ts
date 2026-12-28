/**
 * Shared Node harness for driving a live Obsidian test vault (`~/obsidian-test/<vault>`)
 * via `obsidian-testvault` during opt-in local live tests (`npm run test:live`).
 *
 * @packageDocumentation
 */

import { execFileSync } from 'node:child_process';
import path from 'node:path';

/** Default test vault folder under `~/obsidian-test/`. Override with `OBSIDIAN_LIVE_VAULT`. */
export const LIVE_VAULT = process.env.OBSIDIAN_LIVE_VAULT ?? 'test1';

const REPO_ROOT = path.resolve(import.meta.dirname, '../..');
const DEPLOY_SCRIPT = path.join(REPO_ROOT, '.agents/skills/obsidian-dev-loop/scripts/deploy.sh');

let deployedVault: string | null = null;

/** Throws if invoked in a CI environment where live Obsidian tests must never run. */
export function assertNotCI(): void {
	if (process.env.CI) {
		throw new Error('Live Obsidian tests are local-only and must not run in CI.');
	}
}

/** Runs `obsidian-testvault <vault> <args...>` and returns trimmed stdout. */
export function runObsidian(args: string[], vault = LIVE_VAULT): string {
	assertNotCI();
	const out = execFileSync('obsidian-testvault', [vault, ...args], {
		cwd: REPO_ROOT,
		encoding: 'utf8',
		stdio: ['ignore', 'pipe', 'pipe'],
	});
	return out.trim();
}

/**
 * Ensures Obsidian is running on `vault` (the first `obsidian-testvault` call
 * launches it if needed), deploys the plugin once per test run, and waits for
 * the Go Wasm engine to report `engineStarted: true`.
 */
export function ensureLiveVaultReady(vault = LIVE_VAULT): void {
	assertNotCI();
	if (deployedVault === vault) {
		return;
	}
	// First CLI call auto-launches Obsidian on the registered test vault if closed.
	const vaultInfo = runObsidian(['vault'], vault);
	if (!vaultInfo || /vault not found/i.test(vaultInfo)) {
		throw new Error(`Test vault "${vault}" is not registered in Obsidian: ${vaultInfo}`);
	}

	const deployArgs = [vault];
	if (process.env.OBSIDIAN_LIVE_NO_BUILD !== '1') {
		deployArgs.push('--build');
	}
	execFileSync(DEPLOY_SCRIPT, deployArgs, {
		cwd: REPO_ROOT,
		encoding: 'utf8',
		stdio: ['ignore', 'pipe', 'pipe'],
	});
	deployedVault = vault;
}

/**
 * Evaluates an async JS body inside Obsidian's main window and parses its JSON return value.
 * `body` must return a JSON-serializable value (not an Obsidian/DOM object).
 */
export function evalObsidianJson<T>(body: string, vault = LIVE_VAULT): T {
	const wrapped = `await (async () => { const __res = await (async () => { ${body} })(); return JSON.stringify(__res ?? null); })()`;
	const raw = runObsidian(['eval', `code=${wrapped}`], vault);
	const lines = raw.split(/\r?\n/).filter((l) => l.trim().length > 0);
	const lastLine = lines[lines.length - 1] ?? '';
	const payload = lastLine.replace(/^=>\s*/, '').trim();
	if (!payload) {
		throw new Error(`obsidian eval returned empty output for body:\n${body}`);
	}
	return JSON.parse(payload) as T;
}

/** Clears Obsidian's captured uncaught JS error buffer. */
export function clearObsidianErrors(vault = LIVE_VAULT): void {
	runObsidian(['dev:errors', 'clear'], vault);
}

/** Returns captured uncaught JS errors, or an empty string when clean. */
export function getObsidianErrors(vault = LIVE_VAULT): string {
	const out = runObsidian(['dev:errors'], vault);
	if (!out || /^no errors( captured)?\.?$/i.test(out)) {
		return '';
	}
	return out;
}

/** Enables Obsidian mobile emulation and overrides the viewport dimensions via CDP. */
export function setMobileViewport(width: number, height: number, vault = LIVE_VAULT): void {
	runObsidian(['dev:debug', 'on'], vault);
	runObsidian(['dev:mobile', 'on'], vault);
	runObsidian(
		[
			'dev:cdp',
			'method=Emulation.setDeviceMetricsOverride',
			`params=${JSON.stringify({
				width,
				height,
				deviceScaleFactor: 2,
				mobile: true,
			})}`,
		],
		vault,
	);
}

/** Restores desktop layout, clears any CDP viewport override, and detaches the debugger. */
export function restoreDesktopViewport(vault = LIVE_VAULT): void {
	runObsidian(['dev:cdp', 'method=Emulation.clearDeviceMetricsOverride', 'params={}'], vault);
	runObsidian(['dev:mobile', 'off'], vault);
	runObsidian(['dev:debug', 'off'], vault);
}

/** Live status snapshot read from the running VaultShare plugin instance. */
export interface LivePluginStatus {
	loaded: boolean;
	engineStarted: boolean;
	paused: boolean;
	needsLogin: boolean;
	awaitingInitialSync: boolean;
	conflictsTotal: number;
	pendingWork: number;
	catchingUp: boolean;
}

/** Reads the live VaultShare plugin status from `app.plugins.plugins['vaultshare']`. */
export function getLivePluginStatus(vault = LIVE_VAULT): LivePluginStatus {
	return evalObsidianJson<LivePluginStatus>(
		`const p = app.plugins.plugins['vaultshare'];
		if (!p) return { loaded: false, engineStarted: false, paused: false, needsLogin: true, awaitingInitialSync: false, conflictsTotal: 0, pendingWork: 0, catchingUp: false };
		const s = p.currentStatus ?? {};
		return {
			loaded: true,
			engineStarted: Boolean(p.engineStarted),
			paused: Boolean(s.paused),
			needsLogin: Boolean(s.needsLogin),
			awaitingInitialSync: Boolean(s.awaitingInitialSync),
			conflictsTotal: Number(s.conflictsTotal ?? 0),
			pendingWork: Number(s.pendingWork ?? 0),
			catchingUp: Boolean(s.catchingUp),
		};`,
		vault,
	);
}
