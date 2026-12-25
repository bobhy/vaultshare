/**
 * Unit tests for legacy V1 coexistence detection and OAuth V2 ECDH/AES-GCM flow.
 *
 * @packageDocumentation
 */

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { makeVaultApp } from '../test-helpers';
import {
	GOOGLE_CLIENT_ID,
	LEGACY_VAULT_SHARE_PLUGIN_ID,
	OAUTH_PROTOCOL_ACTION,
	OAuthFlow,
	RELAY_BASE_URL,
	isLegacyVaultShareEnabled,
} from './oauth';

const PENDING_STORAGE_KEY = 'vaultshare:pendingOAuth';

function toArrayBuffer(bytes: Uint8Array): ArrayBuffer {
	return bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength) as ArrayBuffer;
}

function b64uEncode(bytes: Uint8Array): string {
	let bin = '';
	for (let i = 0; i < bytes.length; i++) {
		bin += String.fromCharCode(bytes[i]!);
	}
	return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
}

function b64uDecode(raw: string): Uint8Array {
	const padded = raw.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - (raw.length % 4)) % 4);
	const bin = atob(padded);
	const out = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) {
		out[i] = bin.charCodeAt(i);
	}
	return out;
}

async function encryptServerResponse(state: string, refreshToken: string, aadState = state) {
	const decodedState = JSON.parse(new TextDecoder().decode(b64uDecode(state))) as {
		app: string;
		nonce: string;
		pub: string;
	};
	const clientPubBytes = b64uDecode(decodedState.pub);
	const clientPubKey = await crypto.subtle.importKey(
		'raw',
		toArrayBuffer(clientPubBytes),
		{ name: 'ECDH', namedCurve: 'P-256' },
		false,
		[],
	);
	const serverKeyPair = await crypto.subtle.generateKey(
		{ name: 'ECDH', namedCurve: 'P-256' },
		true,
		['deriveBits'],
	);
	const srvPubRaw = new Uint8Array(await crypto.subtle.exportKey('raw', serverKeyPair.publicKey));
	const sharedBits = await crypto.subtle.deriveBits(
		{ name: 'ECDH', public: clientPubKey },
		serverKeyPair.privateKey,
		256,
	);
	const hkdfKey = await crypto.subtle.importKey('raw', sharedBits, 'HKDF', false, ['deriveKey']);
	const aesKey = await crypto.subtle.deriveKey(
		{
			name: 'HKDF',
			hash: 'SHA-256',
			salt: new Uint8Array(0),
			info: new TextEncoder().encode('vaultshare-oauth-v2'),
		},
		hkdfKey,
		{ name: 'AES-GCM', length: 256 },
		false,
		['encrypt'],
	);
	const iv = crypto.getRandomValues(new Uint8Array(12));
	const ct = new Uint8Array(
		await crypto.subtle.encrypt(
			{
				name: 'AES-GCM',
				iv: toArrayBuffer(iv),
				additionalData: toArrayBuffer(new TextEncoder().encode(aadState)),
			},
			aesKey,
			toArrayBuffer(new TextEncoder().encode(refreshToken)),
		),
	);
	return {
		state,
		srv_pub: b64uEncode(srvPubRaw),
		iv: b64uEncode(iv),
		ct: b64uEncode(ct),
	};
}

beforeEach(() => {
	sessionStorage.clear();
	window.localStorage.clear();
});

afterEach(() => {
	vi.useRealTimers();
	vi.restoreAllMocks();
});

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

describe('OAuthFlow', () => {
	it('builds an authorization URL with V2 constants, base64url state, and ECDH public key', async () => {
		const flow = new OAuthFlow();
		const parsed = new URL(await flow.getAuthorizationUrl());
		expect(parsed.searchParams.get('client_id')).toBe(GOOGLE_CLIENT_ID);
		expect(parsed.searchParams.get('redirect_uri')).toBe(`${RELAY_BASE_URL}/google/callback`);
		expect(parsed.searchParams.get('scope')).toBe('https://www.googleapis.com/auth/drive.file');
		expect(OAUTH_PROTOCOL_ACTION).toBe('vaultshare-auth');

		const state = parsed.searchParams.get('state') ?? '';
		expect(state).not.toBe('');
		const decoded = JSON.parse(new TextDecoder().decode(b64uDecode(state))) as {
			app: string;
			nonce: string;
			pub: string;
		};
		expect(decoded.app).toBe('vaultshare');
		expect(decoded.nonce).toHaveLength(32);
		const pubBytes = b64uDecode(decoded.pub);
		expect(pubBytes).toHaveLength(65);
		expect(pubBytes[0]).toBe(0x04);

		expect(sessionStorage.getItem(PENDING_STORAGE_KEY)).not.toBeNull();
		expect(window.localStorage.getItem(PENDING_STORAGE_KEY)).not.toBeNull();
	});

	it('decrypts ECDH + HKDF + AES-GCM handoff, trims refresh token, and consumes state once', async () => {
		const flow = new OAuthFlow();
		const state = new URL(await flow.getAuthorizationUrl()).searchParams.get('state') ?? '';
		const callbackParams = await encryptServerResponse(state, '  refresh-abc  ');

		await expect(flow.handleAuthCallback(callbackParams)).resolves.toBe('refresh-abc');
		expect(sessionStorage.getItem(PENDING_STORAGE_KEY)).toBeNull();
		expect(window.localStorage.getItem(PENDING_STORAGE_KEY)).toBeNull();
		await expect(flow.handleAuthCallback(callbackParams)).rejects.toThrow('No pending OAuth login flow');
	});

	it('falls back to localStorage across mobile WebView eviction / new OAuthFlow instance', async () => {
		const starter = new OAuthFlow();
		const state = new URL(await starter.getAuthorizationUrl()).searchParams.get('state') ?? '';
		sessionStorage.clear();

		const resumed = new OAuthFlow();
		const callbackParams = await encryptServerResponse(state, 'rt-mobile');
		await expect(resumed.handleAuthCallback(callbackParams)).resolves.toBe('rt-mobile');
		expect(window.localStorage.getItem(PENDING_STORAGE_KEY)).toBeNull();
	});

	it('rejects expired pending OAuth login after 10-minute TTL and clears storage', async () => {
		vi.useFakeTimers();
		vi.setSystemTime(new Date('2026-12-25T00:00:00Z'));

		const flow = new OAuthFlow();
		const state = new URL(await flow.getAuthorizationUrl()).searchParams.get('state') ?? '';
		const callbackParams = await encryptServerResponse(state, 'rt-late');

		vi.advanceTimersByTime(600_001);
		await expect(flow.handleAuthCallback(callbackParams)).rejects.toThrow('OAuth login expired');
		expect(sessionStorage.getItem(PENDING_STORAGE_KEY)).toBeNull();
		expect(window.localStorage.getItem(PENDING_STORAGE_KEY)).toBeNull();
	});

	it('surfaces params.error and clears pending state only when state matches', async () => {
		const flow = new OAuthFlow();
		const state = new URL(await flow.getAuthorizationUrl()).searchParams.get('state') ?? '';

		await expect(
			flow.handleAuthCallback({ error: 'access_denied', error_description: 'Denied', state: 'other-state' }),
		).rejects.toThrow('Google authorization failed (access_denied): Denied');
		expect(window.localStorage.getItem(PENDING_STORAGE_KEY)).not.toBeNull();

		await expect(
			flow.handleAuthCallback({ error: 'access_denied', state }),
		).rejects.toThrow('Google authorization failed (access_denied): No description');
		expect(sessionStorage.getItem(PENDING_STORAGE_KEY)).toBeNull();
		expect(window.localStorage.getItem(PENDING_STORAGE_KEY)).toBeNull();
	});

	it('rejects tampered ciphertext, wrong state, invalid payload parameters, and empty tokens', async () => {
		const flow1 = new OAuthFlow();
		const state1 = new URL(await flow1.getAuthorizationUrl()).searchParams.get('state') ?? '';
		await expect(flow1.handleAuthCallback({ state: 'wrong-state', srv_pub: 'x', iv: 'y', ct: 'z' }))
			.rejects.toThrow('state mismatch');

		const validParams = await encryptServerResponse(state1, 'rt-good');
		const tamperedCtBytes = b64uDecode(validParams.ct);
		tamperedCtBytes[0] = (tamperedCtBytes[0] ?? 0) ^ 0xff;
		await expect(
			flow1.handleAuthCallback({ ...validParams, ct: b64uEncode(tamperedCtBytes) }),
		).rejects.toThrow('Failed to decrypt OAuth refresh token');

		const flow2 = new OAuthFlow();
		const state2 = new URL(await flow2.getAuthorizationUrl()).searchParams.get('state') ?? '';
		await expect(flow2.handleAuthCallback({ state: state2, srv_pub: 'short', iv: 'y', ct: 'z' }))
			.rejects.toThrow('Invalid server public key');

		const flow3 = new OAuthFlow();
		const state3 = new URL(await flow3.getAuthorizationUrl()).searchParams.get('state') ?? '';
		const emptyTokenParams = await encryptServerResponse(state3, '   ');
		await expect(flow3.handleAuthCallback(emptyTokenParams)).rejects.toThrow('Refresh token missing');
	});

	it('opens the authorization URL in a new window on async startLogin()', async () => {
		const openSpy = vi.spyOn(window, 'open').mockImplementation(() => null);
		const flow = new OAuthFlow();
		await flow.startLogin();
		expect(openSpy).toHaveBeenCalledTimes(1);
		const [url, target, features] = openSpy.mock.calls[0]!;
		expect(typeof url).toBe('string');
		expect(String(url)).toContain('https://accounts.google.com/o/oauth2/v2/auth');
		expect(target).toBe('_blank');
		expect(features).toBe('noopener,noreferrer');
	});
});
