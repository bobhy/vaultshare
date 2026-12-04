/**
 * Unit tests for legacy V1 coexistence detection, refresh-token secret keys,
 * and OAuth CSRF state handling.
 *
 * @packageDocumentation
 */

import { describe, expect, it } from 'vitest';
import { makeVaultApp } from '../test-helpers';
import {
	LEGACY_VAULT_SHARE_PLUGIN_ID,
	OAuthFlow,
	isLegacyVaultShareEnabled,
	refreshTokenSecretKey,
} from './oauth';

describe('isLegacyVaultShareEnabled', () => {
	it.each([
		{ name: 'absent in plugin registry', opts: { enabledPlugins: ['other-plugin'] }, want: false },
		{ name: 'active in plugin registry', opts: { enabledPlugins: [LEGACY_VAULT_SHARE_PLUGIN_ID] }, want: true },
		{ name: 'fallback json without vault-share', opts: { omitRegistry: true, communityPluginsJson: '["obsidian-git"]' }, want: false },
		{ name: 'fallback json with vault-share', opts: { omitRegistry: true, communityPluginsJson: '["vault-share"]' }, want: true },
	])('$name', async ({ opts, want }) => {
		expect(await isLegacyVaultShareEnabled(makeVaultApp(opts))).toBe(want);
	});
});

describe('refreshTokenSecretKey', () => {
	it.each([
		{ name: 'sanitizes punctuation and casing', vaultName: 'Test Vault 1!', want: 'vaultshare-test-vault-1-refresh-token' },
		{ name: 'falls back to default on whitespace', vaultName: '   ', want: 'vaultshare-default-refresh-token' },
	])('$name', ({ vaultName, want }) => {
		expect(refreshTokenSecretKey(vaultName)).toBe(want);
	});
});

describe('OAuthFlow', () => {
	it('builds an authorization URL with drive.file scope and non-empty state', () => {
		const flow = new OAuthFlow();
		const parsed = new URL(flow.getAuthorizationUrl());
		expect(parsed.searchParams.get('scope')).toBe('https://www.googleapis.com/auth/drive.file');
		expect(parsed.searchParams.get('state') ?? '').not.toBe('');
	});

	it('consumes CSRF state once and trims the returned refresh token', () => {
		const flow = new OAuthFlow();
		const state = new URL(flow.getAuthorizationUrl()).searchParams.get('state') ?? '';
		expect(flow.handleAuthCallback({ state, refresh_token: '  refresh-abc  ' })).toBe('refresh-abc');
		expect(() => flow.handleAuthCallback({ state, refresh_token: 'refresh-abc' })).toThrow('No pending OAuth login flow');
	});

	it.each([
		{ name: 'no pending flow', start: false, params: () => ({ state: 'any', refresh_token: 'rt' }), error: 'No pending OAuth login flow' },
		{ name: 'mismatched state', start: true, params: () => ({ state: 'wrong-state', refresh_token: 'rt' }), error: 'state mismatch' },
		{ name: 'missing refresh_token', start: true, params: (state: string) => ({ state }), error: 'Refresh token missing' },
	])('rejects callback with $name', ({ start, params, error }) => {
		const flow = new OAuthFlow();
		const state = start ? (new URL(flow.getAuthorizationUrl()).searchParams.get('state') ?? '') : '';
		expect(() => flow.handleAuthCallback(params(state))).toThrow(error);
	});
});
