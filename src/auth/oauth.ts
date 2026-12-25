/**
 * Google OAuth 2.0 browser-consent flow, V2 ECDH/AES-GCM callback decryption,
 * and V1 mutual-exclusion check.
 *
 * VaultShare V2 uses an independent Cloudflare relay (`RELAY_BASE_URL`) and
 * `obsidian://vaultshare-auth` protocol handler. Only the system-browser
 * authorization URL generation and encrypted callback verification/decryption
 * live in TypeScript; refresh-token persistence (`SecretStorage`) and token
 * refreshing live in Go.
 *
 * @packageDocumentation
 */

import { type App, normalizePath } from 'obsidian';
import {
	GOOGLE_CLIENT_ID,
	LEGACY_VAULT_SHARE_PLUGIN_ID,
	OAUTH_PROTOCOL_ACTION,
	RELAY_BASE_URL,
} from './constants';

export { GOOGLE_CLIENT_ID, LEGACY_VAULT_SHARE_PLUGIN_ID, OAUTH_PROTOCOL_ACTION, RELAY_BASE_URL };

const GOOGLE_AUTH_URL = 'https://accounts.google.com/o/oauth2/v2/auth';
const DRIVE_FILE_SCOPE = 'https://www.googleapis.com/auth/drive.file';
const NONCE_CHARS = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789';
const OAUTH_APP_ID = 'vaultshare';
const HKDF_INFO = 'vaultshare-oauth-v2';
const PENDING_STORAGE_KEY = 'vaultshare:pendingOAuth';
const PENDING_TTL_MS = 600_000;

interface ObsidianPluginsRegistry {
	plugins?: {
		enabledPlugins?: Set<string>;
	};
}

interface PendingOAuthRecord {
	state: string;
	privateKeyJwk: JsonWebKey;
	expiresAtMs: number;
}

/**
 * Returns `true` when the legacy `vault-share` plugin is currently enabled in
 * this vault. Installed-but-disabled `vault-share` does not conflict because it
 * is not active and does not register the shared `vault-share-auth` handler.
 */
export async function isLegacyVaultShareEnabled(app: App): Promise<boolean> {
	const registry = (app as unknown as ObsidianPluginsRegistry).plugins;
	if (registry?.enabledPlugins) {
		return registry.enabledPlugins.has(LEGACY_VAULT_SHARE_PLUGIN_ID);
	}

	const communityPluginsPath = normalizePath(`${app.vault.configDir}/community-plugins.json`);
	try {
		if (!(await app.vault.adapter.exists(communityPluginsPath))) {
			return false;
		}
		const raw = await app.vault.adapter.read(communityPluginsPath);
		const parsed: unknown = JSON.parse(raw);
		return Array.isArray(parsed) && parsed.includes(LEGACY_VAULT_SHARE_PLUGIN_ID);
	} catch {
		return false;
	}
}

/**
 * Coordinates the interactive OAuth 2.0 browser login flow, ephemeral ECDH
 * P-256 key generation, TTL persistence across mobile WebView evictions, and
 * AES-GCM callback decryption for `obsidian://vaultshare-auth` callbacks.
 */
export class OAuthFlow {
	private pending: PendingOAuthRecord | null = null;

	/**
	 * Generates a Google OAuth 2.0 authorization URL with an ephemeral ECDH
	 * P-256 public key in `state` and persists the matching private key and
	 * 10-minute TTL to memory, `sessionStorage`, and `localStorage`.
	 */
	async getAuthorizationUrl(): Promise<string> {
		const keyPair = await crypto.subtle.generateKey(
			{ name: 'ECDH', namedCurve: 'P-256' },
			true,
			['deriveBits'],
		);
		const pubRaw = await crypto.subtle.exportKey('raw', keyPair.publicKey);
		const privateKeyJwk = await crypto.subtle.exportKey('jwk', keyPair.privateKey);
		const nonce = generateNonce(32);
		const stateJson = JSON.stringify({
			app: OAUTH_APP_ID,
			nonce,
			pub: base64UrlEncode(new Uint8Array(pubRaw)),
		});
		const state = base64UrlEncode(new TextEncoder().encode(stateJson));

		const record: PendingOAuthRecord = {
			state,
			privateKeyJwk,
			expiresAtMs: Date.now() + PENDING_TTL_MS,
		};
		this.savePending(record);

		const params = new URLSearchParams({
			client_id: GOOGLE_CLIENT_ID,
			redirect_uri: `${RELAY_BASE_URL}/google/callback`,
			response_type: 'code',
			scope: DRIVE_FILE_SCOPE,
			access_type: 'offline',
			prompt: 'consent',
			state,
		});
		return `${GOOGLE_AUTH_URL}?${params.toString()}`;
	}

	/** Opens the generated Google OAuth URL in the user's system browser. */
	async startLogin(): Promise<void> {
		const url = await this.getAuthorizationUrl();
		window.open(url, '_blank', 'noopener,noreferrer');
	}

	/**
	 * Verifies an `obsidian://vaultshare-auth` callback's CSRF `state`, TTL,
	 * and AES-GCM payload, returning the decrypted Google OAuth refresh token
	 * for Go to persist.
	 */
	async handleAuthCallback(params: Record<string, string | undefined>): Promise<string> {
		const pending = this.loadPending();

		if (params.error) {
			if (params.state && pending && params.state === pending.state) {
				this.clearPending();
			}
			const desc = params.error_description?.trim();
			throw new Error(`Google authorization failed (${params.error}): ${desc || 'No description'}`);
		}

		if (!pending) {
			throw new Error('No pending OAuth login flow. Start from plugin settings.');
		}
		if (Date.now() > pending.expiresAtMs) {
			this.clearPending();
			throw new Error('OAuth login expired. Please start login again.');
		}
		if (!params.state || params.state !== pending.state) {
			throw new Error('OAuth state mismatch. Please try logging in again.');
		}

		// Consume the one-time record before crypto so replays are rejected even on decryption failure.
		this.clearPending();

		const srvPubBytes = params.srv_pub ? base64UrlDecode(params.srv_pub) : null;
		if (!srvPubBytes || srvPubBytes.length !== 65 || srvPubBytes[0] !== 0x04) {
			throw new Error('Invalid server public key in OAuth callback.');
		}
		const ivBytes = params.iv ? base64UrlDecode(params.iv) : null;
		if (!ivBytes || ivBytes.length !== 12) {
			throw new Error('Invalid initialization vector in OAuth callback.');
		}
		const ctBytes = params.ct ? base64UrlDecode(params.ct) : null;
		if (!ctBytes || ctBytes.length <= 16) {
			throw new Error('Invalid encrypted payload in OAuth callback.');
		}

		let plaintextBuf: ArrayBuffer;
		try {
			const privateKey = await crypto.subtle.importKey(
				'jwk',
				pending.privateKeyJwk,
				{ name: 'ECDH', namedCurve: 'P-256' },
				false,
				['deriveBits'],
			);
			const serverPubKey = await crypto.subtle.importKey(
				'raw',
				toArrayBuffer(srvPubBytes),
				{ name: 'ECDH', namedCurve: 'P-256' },
				false,
				[],
			);
			const sharedBits = await crypto.subtle.deriveBits(
				{ name: 'ECDH', public: serverPubKey },
				privateKey,
				256,
			);
			const hkdfKey = await crypto.subtle.importKey('raw', sharedBits, 'HKDF', false, ['deriveKey']);
			const aesKey = await crypto.subtle.deriveKey(
				{
					name: 'HKDF',
					hash: 'SHA-256',
					salt: new Uint8Array(0),
					info: new TextEncoder().encode(HKDF_INFO),
				},
				hkdfKey,
				{ name: 'AES-GCM', length: 256 },
				false,
				['decrypt'],
			);
			const aad = new TextEncoder().encode(params.state);
			plaintextBuf = await crypto.subtle.decrypt(
				{ name: 'AES-GCM', iv: toArrayBuffer(ivBytes), additionalData: toArrayBuffer(aad) },
				aesKey,
				toArrayBuffer(ctBytes),
			);
		} catch {
			throw new Error('Failed to decrypt OAuth refresh token.');
		}

		const token = new TextDecoder('utf-8', { fatal: true }).decode(plaintextBuf).trim();
		if (!token) {
			throw new Error('Refresh token missing from OAuth callback.');
		}
		return token;
	}

	private savePending(record: PendingOAuthRecord): void {
		this.pending = record;
		const serialized = JSON.stringify(record);
		for (const storage of getAvailableStorages()) {
			try {
				storage.setItem(PENDING_STORAGE_KEY, serialized);
			} catch {
				// best-effort persistence
			}
		}
	}

	private loadPending(): PendingOAuthRecord | null {
		if (this.pending) {
			return this.pending;
		}
		for (const storage of getAvailableStorages()) {
			try {
				const raw = storage.getItem(PENDING_STORAGE_KEY);
				if (!raw) {
					continue;
				}
				const parsed = parsePendingRecord(raw);
				if (parsed) {
					this.pending = parsed;
					return parsed;
				}
			} catch {
				// ignore storage errors
			}
		}
		return null;
	}

	private clearPending(): void {
		this.pending = null;
		for (const storage of getAvailableStorages()) {
			try {
				storage.removeItem(PENDING_STORAGE_KEY);
			} catch {
				// best-effort cleanup
			}
		}
	}
}

function getAvailableStorages(): Storage[] {
	const storages: Storage[] = [];
	try {
		if (typeof sessionStorage !== 'undefined') {
			storages.push(sessionStorage);
		}
	} catch {
		// ignore unavailable sessionStorage
	}
	try {
		if (typeof window !== 'undefined' && window.localStorage) {
			storages.push(window.localStorage);
		}
	} catch {
		// ignore unavailable localStorage
	}
	return storages;
}

function parsePendingRecord(raw: string): PendingOAuthRecord | null {
	try {
		const parsed: unknown = JSON.parse(raw);
		if (!parsed || typeof parsed !== 'object') {
			return null;
		}
		const rec = parsed as Record<string, unknown>;
		if (
			typeof rec.state !== 'string' ||
			typeof rec.expiresAtMs !== 'number' ||
			!Number.isFinite(rec.expiresAtMs) ||
			!rec.privateKeyJwk ||
			typeof rec.privateKeyJwk !== 'object'
		) {
			return null;
		}
		return {
			state: rec.state,
			privateKeyJwk: rec.privateKeyJwk,
			expiresAtMs: rec.expiresAtMs,
		};
	} catch {
		return null;
	}
}

function toArrayBuffer(bytes: Uint8Array): ArrayBuffer {
	return bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength) as ArrayBuffer;
}

function base64UrlEncode(bytes: Uint8Array): string {
	let bin = '';
	for (let i = 0; i < bytes.length; i++) {
		bin += String.fromCharCode(bytes[i]!);
	}
	return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
}

function base64UrlDecode(raw: string): Uint8Array | null {
	if (!raw || !/^[A-Za-z0-9_-]+=*$/.test(raw)) {
		return null;
	}
	const unpadded = raw.replace(/=+$/g, '');
	if (unpadded.length % 4 === 1) {
		return null;
	}
	const padded = unpadded.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - (unpadded.length % 4)) % 4);
	try {
		const bin = atob(padded);
		const out = new Uint8Array(bin.length);
		for (let i = 0; i < bin.length; i++) {
			out[i] = bin.charCodeAt(i);
		}
		return out;
	} catch {
		return null;
	}
}

function generateNonce(length: number): string {
	const limit = 256 - (256 % NONCE_CHARS.length);
	const out: string[] = [];
	while (out.length < length) {
		const bytes = new Uint8Array(length - out.length);
		crypto.getRandomValues(bytes);
		for (const b of bytes) {
			if (b < limit && out.length < length) {
				out.push(NONCE_CHARS.charAt(b % NONCE_CHARS.length));
			}
		}
	}
	return out.join('');
}
