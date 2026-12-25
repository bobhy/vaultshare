/**
 * OAuth 2.0 constants shared with the VaultShare V2 Google Cloud project and relay worker.
 *
 * @packageDocumentation
 */

/** Plugin ID of the legacy V1 sister plugin (`vault-share`) that must remain disabled alongside V2. */
export const LEGACY_VAULT_SHARE_PLUGIN_ID = 'vault-share';

/** Protocol action registered with `registerObsidianProtocolHandler` for V2 OAuth callbacks (`obsidian://vaultshare-auth`). */
export const OAUTH_PROTOCOL_ACTION = 'vaultshare-auth';

/** Google OAuth 2.0 client ID for VaultShare V2. */
export const GOOGLE_CLIENT_ID = '86246034869-p9f458b5m1h9ni22kmjoorlvjrgpme6r.apps.googleusercontent.com';

/** Cloudflare Worker URL relaying Google's authorization callback and token refresh for VaultShare V2. */
export const RELAY_BASE_URL = 'https://vaultshare-auth.bob-hyman.workers.dev';
