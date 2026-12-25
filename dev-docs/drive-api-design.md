# Google Drive OAuth & API Layer Design (Agent Spec)

Compact reference for VaultShare V2 authentication (`src/auth/`, `go/gdrive/`) and the Drive v3 client behind `syncengine.DrivePort`.
Human-readable docs live in package godoc (`go/gdrive/`) and module TSDoc (`src/auth/`).
Prior art to port: `../test-gdoc/go/gdrive/{auth,transport,client}.go`, `../test-gdoc/src/auth/oauth.ts`,
and `../test-gdoc/go/cmd/plugin/roundtripper.go`.

The multi-client items here (stamps, `explicitlyTrashed`, the canonical-folder rule) support several devices of one Google account syncing at the same time; the protocol and the reason for each Drive feature are in
`sync-engine-design.md` §0 and §7.

## 1. Decisions (Settled)

| Decision | Choice | Consequence |
| :--- | :--- | :--- |
| OAuth scope | `https://www.googleapis.com/auth/drive.file` (non-sensitive) | Plugin sees only files created by this OAuth client (any device). |
| OAuth client & relay | Dedicated V2 Google OAuth2 app + independent `vaultshare-auth` Cloudflare Worker | Isolated V2 `obsidian://vaultshare-auth` handler and encrypted handoff; existing `vault-share-auth` Worker stays in place for V1. |
| Auth failure | Distinct `NeedsLogin` engine state (separate from user Pause) | Re-login resumes automatically; persisted `Paused` untouched. |

- **`drive.file` limitation (user-facing, must be documented)**: Files added to the sync folder via Drive web UI, Google Drive desktop, or other
  apps are invisible to `changes.list`, `files.list`, and Full Scan. The full `drive` scope is *restricted* (Google verification + security
  assessment) and is out of scope.
- **Constants** (single source in `src/auth/constants.ts`, mirrored in `go/gdrive/auth.go` where needed):
  - `GOOGLE_CLIENT_ID = '86246034869-p9f458b5m1h9ni22kmjoorlvjrgpme6r.apps.googleusercontent.com'`
  - `RELAY_BASE_URL = 'https://vaultshare-auth.bob-hyman.workers.dev'` (`/google/callback`, `/google/token/refresh`)
  - `OAUTH_PROTOCOL_ACTION = 'vaultshare-auth'` (V2-only protocol action; `LEGACY_VAULT_SHARE_PLUGIN_ID = 'vault-share'` remains enforced for V1 mutual exclusion)

## 2. Login Flow (TypeScript Shell, `src/auth/oauth.ts` & `obsidian-google-auth-relay`)

1. Settings **Log in** button (or Sync Status **Log in**) → `await OAuthFlow.startLogin()` / `await getAuthorizationUrl()`:
   - Generates an ephemeral ECDH P-256 keypair (`crypto.subtle.generateKey`), exports raw 65-byte `pub` (`0x04 || X || Y`) and JWK `privateKeyJwk`, and creates a 32-char cryptographic `nonce`.
   - Encodes `state = base64url(JSON.stringify({ app: 'vaultshare', nonce, pub }))` and persists `{ state, privateKeyJwk, expiresAtMs: Date.now() + 600_000 }` (10-minute TTL) to memory, `sessionStorage`, and `localStorage` (`vaultshare:pendingOAuth`) so mobile WebView eviction during browser consent does not break login.
   - Builds Google OAuth URL (`response_type=code`, `access_type=offline`, `prompt=consent`, `scope=https://www.googleapis.com/auth/drive.file`, `redirect_uri=${RELAY_BASE_URL}/google/callback`, `state`).
2. Open URL in system browser (`window.open(url, '_blank', 'noopener,noreferrer')`, catching async rejections in `VaultSharePlugin.startGoogleLogin()` with a persistent Notice).
   - The `vaultshare-auth` Cloudflare Worker (`GET /google/callback`) validates base64url+UTF-8 `state`, verifies `app === 'vaultshare'` and raw 65-byte P-256 `pub` (HTTP 400 on invalid key/state), forwards any Google `error`/`error_description` (or `missing_refresh_token`) via `redirectPage` (`URLSearchParams`), exchanges `code` for tokens, generates an ephemeral server ECDH P-256 keypair, derives a 256-bit AES-GCM key via `HKDF-SHA-256` (empty salt, info `'vaultshare-oauth-v2'`), encrypts `refresh_token` (`12`-byte random `iv`, `additionalData = UTF-8(stateRaw)`), and redirects to `obsidian://vaultshare-auth?state=...&srv_pub=...&iv=...&ct=...` (no plaintext `refresh_token` or `access_token` ever appears in the redirect URI).
3. `registerObsidianProtocolHandler(OAUTH_PROTOCOL_ACTION, ...)` → `await OAuthFlow.handleAuthCallback(params)`:
   - Surfaces `params.error`/`error_description` clearly (clearing pending state only when `params.state` matches), enforces the 10-minute TTL and one-shot `state` match (consuming the pending record before crypto), derives the same `ECDH` + `HKDF-SHA-256` + `AES-GCM` key to decrypt `refresh_token`, and passes it to Go via `bridge.setRefreshToken(token)`. TS never stores tokens itself.
4. **Log out** → Clear only the local `SecretStorage` key (do **not** call Google `/revoke`, which revokes the OAuth grant across all devices
   sharing that Google account).
- Before registering the protocol handler, `onload()` runs the V1 mutual-exclusion check (`isLegacyVaultShareEnabled`) and stays dormant
  with a persistent Notice if the legacy `vault-share` plugin is enabled.

## 3. Token Management (Go, `go/gdrive/auth.go`)

Port `TokenManager` from test-gdoc unchanged in behavior:
- Access token cached in memory only; proactive refresh 60 s before expiry via `POST ${RELAY_BASE_URL}/google/token/refresh`.
- Single-flight refresh under mutex; refresh requests bypass the Drive concurrency semaphore (unthrottled transport).
- `400`/`401` from relay → `*AuthError`, records failure time, 60 s cooldown before retry.
- Rotated refresh tokens replace the stored one, unless a login or logout replaced the token the refresh was made with: that refresh's
  result (rotated token, access token or auth failure) is then dropped and the caller refreshes with the current token. A `persistMu`
  orders every refresh-token save and load with that check, so an old refresh can't overwrite a new login or put it in the failure
  cooldown, and a startup load can't put back a token a rotation just replaced. If saving a rotated token fails it is still used in
  memory (Google has retired the old one) and the save error is returned, so it is logged; the access token stays cached.
- **Persistence (changed from test-gdoc)**: Go owns the refresh token in `app.secretStorage` via the injected `app` handle (Pattern 1):
  key `vaultshare-<vaultSlug>-refresh-token` (slug: lowercase `[a-z0-9-]`, `"default"` fallback). Loaded at bridge init; written on login and on
  rotation; cleared (`""`) on logout. Access tokens and expiry are never persisted.
- A Drive API `401` with a locally valid token → `Invalidate()` once and retry (handles external revocation/re-consent elsewhere).

### `NeedsLogin` State
- Entered when: no refresh token at startup, or `TokenManager` returns `*AuthError` (relay `400`/`401`, e.g. `invalid_grant`).
- Effect: engine stops dispatching tasks and stops the `changes.list` poller and Full Scan; local events still queue in memory (debounced).
  Persisted `engineState.Paused` is **not** modified.
- UI: `GlobalStatusEvent.NeedsLogin = true` (edge-triggered + 1-minute heartbeat) → indicator shows "needs login"; one persistent Notice
  (`duration = 0`) with a **Log in** action, not repeated while state persists.
- Exit: successful `setRefreshToken` + first successful token refresh → clear `NeedsLogin`, resume (unless user `Paused`), and immediately
  run a local stat diff + `changes.list` poll.

## 4. HTTP Transport (Go, `go/gdrive/transport.go` + `go/cmd/plugin/roundtripper.go`)

- `gdrive.Transport` implements `http.RoundTripper` over a `DoFunc`; Wasm `DoFunc` calls Obsidian `requestUrl` (CORS-free, mobile-safe) with
  `throw: false`, bodies as `ArrayBuffer` via `js.CopyBytesToJS` / `js.CopyBytesToGo`.
- Dynamic counting semaphore capped by `settings.MaxHTTPRequests(cfg)` (`MaxConcurrentWorkers + DriveRequestHeadroom`, i.e. workers clamp 1–10 default 3, headroom 3 → HTTP cap 4–13 default 6); only the RoundTrip holds a permit,
  backoff sleeps happen outside it.
- `requestUrl` cannot be aborted: context cancellation abandons the wait only; the response is discarded when it arrives.
- Retry policy (`RetryOptions`): up to 6 attempts, 0.5 s base doubling to 30 s max, full jitter, on network errors, `429`, `5xx`, and
  `403` with reason `rateLimitExceeded` / `userRateLimitExceeded`. Never retry other `4xx`.
- Offline handling: repeated network errors surface as `ErrOffline`; engine re-queues the task (not a conflict) and waits for the next active poll tick or the next event / `online` trigger until a request succeeds.

## 5. Drive v3 Client Operations (`go/gdrive/client.go`)

All requests use explicit `fields` projections. Standard file projection:
`id,name,mimeType,parents,trashed,explicitlyTrashed,modifiedTime,size,md5Checksum,sha256Checksum,headRevisionId,version,appProperties`.
The projection includes `explicitlyTrashed,version,appProperties`. Because `changes.list`, `files.list` and `files.get` all use
it, stamps, sync-root presence, and folder `version` arrive with the metadata the engine already fetches, at no extra request.

| `DrivePort` method | Drive call(s) | Notes |
| :--- | :--- | :--- |
| `FindSyncRoot` | `files.list` (folders) | Read-only lookup of `My Drive/VaultShare/<syncRootFolder>` without creating any folder; returns `(ids, false, nil)` when absent (used by initial-sync detection and bounded inventory). |
| `EnsureSyncRoot` | `files.list` + `files.create` (folder) | Resolves/creates `My Drive/VaultShare/<syncRootFolder>`; caches IDs in `meta`. |
| `EnsureFolderPath` | `files.list` per segment + `files.create` | **Recursive** (test-gdoc was flat); returns created `FolderRecord`s. |
| `ListChildren` | `files.list` `q='<id>' in parents and trashed=false`, `pageSize=1000` | Paged; folders and files. |
| `FindByPath` | Folder walk via cache, then `files.list` `name='<n>' and '<parent>' in parents` | Returns all matches (duplicates). |
| `GetFileMeta` | `files.get` | |
| `DownloadFile` | `files.get?alt=media` | |
| `DownloadRevision` | `revisions.get?alt=media` | `404` → `(nil, false, nil)` (pruned) → engine uses 2-way merge. |
| `CreateFile` | `files.generateIds` + upload with `id` in metadata | Idempotent retry (see below); sets `modifiedTime` from local mtime. Metadata carries the write stamp. |
| `UpdateFile` | `files.update` upload (`uploadType=multipart`/`resumable`) | Sets `modifiedTime` from local mtime. Metadata carries the write stamp and clears any trash stamp. |
| `MoveRenameFile` | `files.update?addParents=&removeParents=` + `name` | `parents` is not writable in the body. |
| `TrashFile` | `files.update` body `{"trashed": true}` | Recoverable; other clients see `trashed` via `changes.list`. Same body carries the trash stamp. |
| `UntrashFile` | `files.update` body `{"trashed": false}` | Same body clears the trash stamp. Google's documented restore. Behavior for a file trashed only via a trashed parent is undocumented, so callers check the returned `trashed` and location. |
| `PatchAppProperties` | `files.update` body `{"appProperties": {...}}` | Metadata-only `PATCH` accepting `map[string]*string` (`nil` serializes as JSON `null` to delete one key without clobbering siblings). Returns refreshed `DriveFile` (with updated `Version` and raw `AppProperties`). |
| `AccountID` | `about.get?fields=user(permissionId)` | `fields` is required; allowed with `drive.file`. Detects a login with a different account. |
| `GetStartPageToken` | `changes.getStartPageToken` | |
| `ListChanges` | `changes.list` (see below) | |

- **`changes.list` request**: `pageToken`, `includeRemoved=true`, `spaces=drive`, `pageSize=1000`,
  `fields=nextPageToken,newStartPageToken,changes(fileId,removed,file(<standard projection>))`. `ListChanges` returns **one page**
  per call (`ChangePage.NextPageToken` while more follow), so the engine applies each page as it arrives; the last page carries
  `newStartPageToken`, which the engine persists only after the whole drain's tasks finish (see sync-engine-design.md).
- **Server clock offset**: `gdrive.Client` parses the HTTP `Date` response header on Drive API responses to maintain a server-to-local clock offset (`ServerClockOffset()` / `ServerNow()`), keeping presence TTL evaluations immune to device clock skew (falling back to local `time.Now()` before the first response).
- **Stamps & sync-root presence**: `appProperties` written in the same request as the change they describe, never in a follow-up call.
  A property is removed by sending it as `null`.
  - File stamps (`vsw`/`vsb`, `vst`/`vstb`) live on synced files; per-client presence leases (`vsp_<8-char-client>` → `<unix-sec>:<6-char-hashes>`) live on the sync root folder (`sync-engine-design.md` §2). Max 124 UTF-8 bytes per `key+value`, max 30 private keys per file/folder (Drive returns `403` `propertyLengthLimitExceeded` / `propertyCountLimitExceeded`).

  | Operation | Argument | `appProperties` sent |
  | :--- | :--- | :--- |
  | Write (`CreateFile`, `UpdateFile`) | `syncstate.Stamp{Client, Base}` | `vsw=<Client>`, `vsb=<Base>`, `vst=null`, `vstb=null` |
  | Trash (`TrashFile`) | `syncstate.Stamp{Client, Base}` | `vst=<Client>`, `vstb=<Base>` |
  | Untrash (`UntrashFile`) | none | `vst=null`, `vstb=null` |

  - One type serves both kinds; the method decides which pair of keys it is written to. It is defined in `go/syncstate` (see
    `db-design.md`) because the same value is persisted in the sync records.

  - For `multipart` and `resumable` uploads the stamp goes in the metadata part (the session-initiating request for `resumable`), so
    content and stamp belong to one update.
  - Each key + value must fit in 124 bytes (UTF-8). `Client` is a UUID (36 bytes); the client rejects a longer value
    before sending, instead of letting Drive fail the upload.
  - `DriveFile` exposes parsed stamps (`Write *syncstate.Stamp`, `Trash *syncstate.Stamp`), raw `AppProperties map[string]string` (so `syncengine` can read sync-root `vsp_*` presence keys), `Version int64` (parsed from Drive's stringified integer `version`), and `ExplicitlyTrashed`. Unknown `appProperties`
    keys are ignored. `gdrive` only carries metadata; `syncengine` interprets stamps and presence.
- **No conditional write**: `files.update` accepts no `If-Match` or other precondition, so the client offers no
  compare-and-set. `UpdateFile` and `TrashFile` always apply; detecting an overwrite is the engine's job.
- **`keepRevisionForever`**: not sent, and not needed. Live test V1 (`sync-engine-design.md` §0, 2026-12-02) downloaded a revision
  that was neither head nor Keep Forever.
- **Uploads**: `multipart` when size ≤ 5 MiB; otherwise `resumable` session with chunks that are multiples of 256 KiB (default 4 MiB),
  omitting `Authorization` on chunk `PUT`s (pre-authorized session URI), and restarting the session on `404`/`410`. The protocol follows
  Google's "Upload file data" guide (resumable section): a `308`'s `Range` says how much Drive holds, and no `Range` means nothing (start
  again at byte 0); a chunk `PUT` is sent once, and after an interruption or a retryable error (`5xx`, `429`, rate-limit `403`) the client
  backs off, queries the offset with an empty `PUT` (`Content-Range: bytes */<total>`) and resumes there; a `200`/`201` to that query means
  the upload completed (its body is the file's metadata). A `2xx` counts even if the context was cancelled as it arrived, so the caller
  records the new revision instead of uploading again. A `Range` past the file's end is an error. A request without progress is followed
  by a backoff; the upload gives up after `RetryOptions.MaxAttempts` of them in a row, or after Drive has reported holding less than it
  had acknowledged that many times.
- **Duplicate prevention**:
  - Call `files.generateIds` (`space=drive`, `type=files`) **once before** the retry loop; a retried create reuses that ID and treats
    `409 Conflict` → `files.get` verification (exists, non-trashed, matching size/md5) as idempotent success.
  - Per-`(parentID, name)` in-process single-flight lock (not folder-wide across 30 s retries) with a `files.list` existence check before create.
    When `foldersByPath` has duplicate Drive folders, `EnsureFolderPath`/creates target one canonical folder: the one with the
    smallest ID (plain string comparison). No timestamp takes part, so every client picks the same folder (`sync-engine-design.md` §7,
    Convergence). Implemented in `pickCanonicalFolder`.
    Meanwhile `FindByPath` queries all matching parent IDs. Cross-client duplicates are resolved by Full Scan + N-version resolution.

## 6. Field Semantics Relied Upon (Verified in Drive v3 `File` Reference)

- `modifiedTime`: writable ("Note that setting modifiedTime also updates modifiedByMeTime").
- `headRevisionId`, `md5Checksum`: output only, available for files with binary content (all plugin uploads; not Google Docs editors files).
- `sha256Checksum`: output only, populated for files with content stored in Drive.
- Revisions: non-head revisions are auto-pruned (~30 days or after 100 revisions); `lastSyncedRevisionId` may disappear, so callers must
  handle `DownloadRevision` returning not-found.
- **Conflict with Google's guide, settled by test**: the manage-revisions guide says only revisions marked Keep Forever can be
  downloaded (`403 downloadRestrictedForRevision`). Live test V1 (2026-12-02) showed otherwise. `DownloadRevision` still treats that
  `403` like not-found, as a cheap guard in case Google starts enforcing it.
- `headRevisionId` applies to every uploaded (binary-content) file, whatever its type: Markdown, PNG, MP4.
- `appProperties`: private to the requesting app; at most 30 per file per app; 124 bytes per key + value; `null` clears an entry.
- `explicitlyTrashed`: true when the file itself was trashed, false when it only inherits `trashed` from a parent folder.
- `changes.list`: entries are chronological and page tokens do not expire. Google documents no bound on how long a write takes to appear,
  and does not say a file appears only once per page.
- `version`: monotonic stringified integer incremented by Drive on every content or metadata edit (verified in live test V7); used to detect whether a sync-root feed entry predates or postdates a local presence `PATCH`.
- Not relied upon: ordering by `modifiedTime`.

## 7. Testing (`go test ./go/gdrive/...`)

- Fake `DoFunc` / `httptest` server covering: token refresh single-flight, cooldown after `400`/`401`, rotated token persistence callback,
  `401` invalidate-and-retry-once, retry/backoff classification (`429`, `5xx`, `403 rateLimitExceeded` retried; other `4xx` not).
- Semaphore cap honored under concurrent calls; refresh bypasses the semaphore.
- `changes.list` paging and `newStartPageToken` handoff; `includeRemoved` / `trashed` mapping.
- `CreateFile` idempotency: simulated timeout then retry with the same generated ID yields one file.
- Resumable upload through each interruption, against a fake session following the documented protocol (`upload_test.go`): resume from
  the queried offset after a `5xx`, restart at 0 after a `308` without `Range`, completion reported by the status query, a `Range` past
  the end, no progress, repeated loss of acknowledged bytes, backoffs, and a `200` arriving as the context is cancelled.
- A login while a refresh with the old token is in flight: the new token is kept and not put in the cooldown; a rotated token whose
  save fails is still used; a startup load during a rotation leaves memory and storage agreeing (`auth_test.go`).
- `DownloadRevision` `404` → not-found (no error).
- Stamps: write, trash and untrash requests carry exactly the `appProperties` in the table above, in the same
  request as content or `trashed` (multipart metadata part; resumable initiating request); stamps parse back from `files.get`,
  `files.list` and `changes.list`; an over-long stamp value is rejected before any request; `explicitlyTrashed` is mapped.
- `DownloadRevision` `403 downloadRestrictedForRevision` → not-found (no error); any other `403` stays an error.
- `pickCanonicalFolder` picks the smallest ID whatever the folders' `modifiedTime`.
- `NeedsLogin` transitions tested in `go/syncengine` with a fake `DrivePort` returning `*gdrive.AuthError`.
