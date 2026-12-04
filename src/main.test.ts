/**
 * Unit tests for `VaultSharePlugin` lifecycle: V1 coexistence mutual exclusion
 * and deferred Wasm initialization via `onLayoutReady`.
 *
 * @packageDocumentation
 */

import type { App, PluginManifest } from 'obsidian';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { LEGACY_VAULT_SHARE_PLUGIN_ID } from './auth/oauth';
import VaultSharePlugin from './main';
import { getRecordedNotices, makeVaultApp, resetRecordedNotices } from './test-helpers';

describe('VaultSharePlugin lifecycle', () => {
	beforeEach(() => {
		resetRecordedNotices();
	});

	it('remains dormant and shows a persistent Notice when legacy vault-share is enabled', async () => {
		const onLayoutReady = vi.fn();
		const app = Object.assign(
			makeVaultApp({ enabledPlugins: [LEGACY_VAULT_SHARE_PLUGIN_ID] }),
			{ workspace: { onLayoutReady } },
		) as unknown as App;

		const plugin = new VaultSharePlugin(app, {} as PluginManifest);
		const addCommand = vi.fn();
		const registerView = vi.fn();
		const addSettingTab = vi.fn();
		Object.assign(plugin, {
			loadData: () => Promise.resolve({}),
			addCommand,
			registerView,
			addSettingTab,
		});

		await plugin.onload();

		expect(getRecordedNotices()).toHaveLength(1);
		expect(getRecordedNotices()[0]?.duration).toBe(0);
		expect(getRecordedNotices()[0]?.message).toMatch(/vault-share/i);
		expect(onLayoutReady).not.toHaveBeenCalled();
		expect(addCommand).not.toHaveBeenCalled();
		expect(registerView).not.toHaveBeenCalled();
		expect(addSettingTab).not.toHaveBeenCalled();
	});
});
