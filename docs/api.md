# API and realtime protocol

The Server exposes a JSON HTTP API under `/api/v1`, a small set of
server-rendered portal pages, and one multiplexed WebSocket per client. JSON
request and response fields are camelCase. Realtime traffic uses protocol v2
(WTP v2) over the `waystation.v2` WebSocket subprotocol.

- Browser requests authenticate with the HttpOnly `ws_session` cookie.
- API clients may send `Authorization: Bearer <accessToken>`.
- Connector routes authenticate with the paired Connector token in the
  `Authorization: Bearer` header. The Connector WebSocket rejects
  `?token=` query-string credentials.
- Access tokens are bound to a device; a token whose device has been revoked is
  rejected on REST and realtime requests.
- A realtime socket is bound to the device claimed by its access token or
  ticket; see [Realtime (WTP v2)](#realtime-wtp-v2).
- Errors use one envelope; the optional `detail` is intended for operators.

```json
{"error":{"code":"unauthenticated","message":"authentication required","retryable":false}}
```

Protobuf definitions for the realtime protocol live in
`src/packages/protocol/proto/waystation/v2`; generated Go and TypeScript
bindings are under `src/packages/protocol/gen`.

## Service and metadata

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/healthz` | Liveness probe |
| GET | `/readyz` | PostgreSQL readiness; Redis is reported separately and is not fatal |
| GET | `/metrics` | Prometheus text exposition. When `WAYSTATION_METRICS_TOKEN` is set it is always required; without one, only development exposes it. Unauthorized requests get 404 |
| GET | `/api/v1/meta` | API/protocol version, server capabilities, Google sign-in availability |
| GET | `/` | Static web client from `WAYSTATION_WEB_DIR`; returns a small JSON banner when the client is not built |
| GET | `/h`, `/h/*` | Explicit 404 for the retired gateway prefix |

`GET /api/v1/meta` returns:

```json
{
  "apiVersion": "v1",
  "protocolVersion": "v2",
  "capabilities": ["host.desktop", "connector.wss", "events.v2", "snapshot.v2", "fetch.v2", "ack.v2", "runtime.v2", "backfill.v2", "command.v2", "session.selection", "notice.v2", "queue.v2", "steer"],
  "serverTime": "2026-01-01T00:00:00Z",
  "google": {"web": false, "desktopClientId": ""}
}
```

`queue.v2` and `steer` are present only while the durable queue is enabled. The
WebSocket `hello` frame advertises the same protocol capabilities without the
transport markers `host.desktop` and `connector.wss`.

## Portal and sign-in pages

These routes return HTML or redirects, not JSON.

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/portal` | Account portal |
| GET, POST | `/portal/login` | Login page and form submit |
| POST | `/portal/logout` | Clear portal session |
| GET | `/login` | Login page |
| GET, POST | `/portal/register` | Registration page and form submit |
| GET | `/register` | Registration page |
| GET | `/auth/email/verified` | Email verification result page |
| GET | `/auth/google/link` | Google account link page |
| POST | `/portal/google/link` | Confirm a Google link |
| GET, POST | `/auth/google/native-link` | Native-client Google link page and confirm |
| GET | `/auth/app/complete` | Complete a native app sign-in |
| GET | `/auth/app/boot` | Consume the one-time hand-off and start the app session |

## Authentication

| Method | Path | Request / response |
| --- | --- | --- |
| POST | `/api/v1/auth/register` | `{email, password, displayName?, inviteCode?, deviceId?, deviceName?, platform?}`; 201 with `{accessToken, expiresIn, user, device}` |
| POST | `/api/v1/auth/login` | `{email, password, deviceId?, deviceName?, platform?}`; 200 with the same token envelope |
| POST | `/api/v1/auth/refresh` | Rotates the `ws_refresh` cookie; 200 with a fresh access token and the same user/device envelope |
| POST | `/api/v1/auth/logout` | Revokes the refresh-token family and clears cookies; 200 `{ok:true}` |
| GET | `/api/v1/auth/me` | `{user:{id,email,displayName,emailVerified,locale}}` |
| PATCH | `/api/v1/auth/me` | `{locale}` with `zh` or `en`; locale is the only mutable profile field |
| GET | `/api/v1/auth/email/verify?token=` | Consumes a verification token and redirects to the result page |
| POST | `/api/v1/auth/email/resend` | Sends another verification email; 202 with `expiresIn` and `resendAfterSeconds` |
| GET | `/api/v1/auth/google/start` | Starts browser Google OIDC; 501 `google_not_configured` when disabled. Query `app` selects the app flow (`android`, `desktop` or `1`), and `redirect_uri`, `code_challenge`, `code_challenge_method=S256` and `state` start the Android PKCE hand-off |
| GET | `/api/v1/auth/google/callback` | OIDC callback |
| POST | `/api/v1/auth/app/token` | Exchanges a PKCE authorization code for a one-time `/auth/app/boot` ticket; body `{grant_type:"authorization_code", client_id:"waystation-android", redirect_uri:"waystation://oauth/callback", code, code_verifier}`; 200 `{next}` |
| POST | `/api/v1/auth/google/link` | Confirms the pending Google-account link for the signed-in account |
| POST | `/api/v1/auth/google/native` | Exchanges a native Google ID token for an app sign-in; body `{idToken, platform}` where platform is `android` or `desktop`; 200 `{next}` (the boot ticket, or the account-link page when the Google identity must be linked first) |

Registration returns `201`, login `200`. `POST /api/v1/devices/pairing-code`
requires a verified email and is rejected with `email_verification_required`
otherwise. Access tokens carry the issuing device id. Revoking the device makes
its access tokens fail on each use and makes refresh rotation fail, so the
device's access and refresh credentials stop working together.

`POST /api/v1/auth/refresh` returns `401 invalid_refresh_token` when the refresh
cookie is missing, expired, revoked or belongs to a revoked device. A client
should treat a `401`/`403` response as a confirmed auth rejection; network
failures, timeouts, `429` and `5xx` are transient, and the web client reports
them as the retryable `auth_unverified` state without clearing the session or
redirecting to login. The web client sends one refresh POST per 401 cycle and
reuses its outcome for 1 second.

### Mobile PKCE hand-off

The Android shell can use its native Google sign-in plugin (Credential Manager,
then the legacy Play services intent) and post the ID token to
`POST /api/v1/auth/google/native`. When a build has no native Google client, or
native sign-in is unavailable on the device, the Connect screen falls back to
the system browser. It generates a PKCE verifier plus an opaque `state`, then
opens `/api/v1/auth/google/start?...&app=android&redirect_uri=waystation://oauth/callback`.
The Server stores the challenge in a signed, HTTP-only cookie, runs its normal
Google OIDC flow, and redirects the browser to
`waystation://oauth/callback?code=…&state=…` with a one-time code bound to that
challenge (5 minute TTL, stored hashed). The app exchanges the code plus its
verifier at `POST /api/v1/auth/app/token` and navigates the WebView to the
returned `/auth/app/boot?ticket=…`, which sets the usual session cookies. A boot
ticket is single-use and expires after 2 minutes.

The redirect URI is allow-listed exactly, the client id is fixed, a failed
verifier burns the code, and the exchanged value is only a short-lived boot
ticket — never a Google token or the server's OAuth client secret. A browser
flow without PKCE parameters still uses the 8-character code page
(`/auth/app/complete`) and `/auth/app/boot?code=…` for older clients.

## Hosts, pairing and realtime access

| Method | Path | Body / query | Purpose |
| --- | --- | --- | --- |
| POST | `/api/v1/devices/pairing-code` | — | Mint a one-time Connector pairing code; 201 `{code, expiresIn}` |
| POST | `/api/v1/connectors/pair` | `{code, deviceId?, deviceName, hostname, platform, version, hostKind}` | Pair a Connector; returns `{connectorId, deviceId, userId, token, hostKind}` |
| GET | `/api/v1/hosts` | — | Host catalog plus online state, harnesses, agents and the latest metrics summary |
| GET | `/api/v1/hosts/metrics` | — | `{metrics:{<hostId>: summary}}` for Hosts that have reported a sample |
| GET | `/api/v1/hosts/{id}/details` | — | On-demand process/accelerator/Docker view from the online Connector |
| PATCH | `/api/v1/hosts/{id}` | `{name}` | Rename a Host; name is at most 64 characters |
| DELETE | `/api/v1/hosts/{id}` | — | Remove a Host and its derived rows; returns `{ok, uninstalled}` |
| POST | `/api/v1/realtime/ticket` | `{hostId, deviceId?}` | Mint a single-use 60-second WTP ticket for that online Host; omitting `deviceId` derives the access-token device, a supplied device is validated/created (403 `device_forbidden`/`device_revoked`); returns `{ticket, expiresAt, expiresIn, hostId, url, protocol}` |
| GET | `/api/present.host` | — | Stock client host probe; always reports `{name:"Waystation", available:false, fileManager:null}` |

`uninstalled` is `true` only when an online Connector advertised
`uninstall.v1` and acknowledged the self-uninstall request. An offline Host is
still removed server-side. See [Host monitoring](monitoring.md) for the metrics
payloads and error codes.

## Files

| Method | Path | Query | Purpose |
| --- | --- | --- | --- |
| GET | `/api/file` | `path=` (absolute), `hostId?`, `sessionId?` | Stream one Host file through the online Connector |
| GET | `/api/v1/files` | same | Alias of `/api/file` |
| GET | `/api/v1/sessions/{id}/files` | — | Up to 30 session file references `{files:[{path, name, turnId?, turnIndex?}]}` derived from tool calls |

`sessionId` selects that session's Host and resolves through session aliases;
`hostId` selects an owned Host; without either the Server tries the account's
online Hosts in most-recently-seen order. The download is a normal authenticated
response with `Content-Disposition: attachment`; the Connector streams chunks of
1 MiB, a chunk request times out after 25 seconds and the Server caps one
download at 256 MiB. Failures return `404 not_found` when no candidate can serve
the file or `502 file_download_failed`. See [Host files](files.md).

The preview panel, resolving relative Markdown paths against the session
workspace, and handing external http(s) links to the system browser are client
behaviors backed by `/api/file`; they are not separate API endpoints.

## Sessions and the durable queue

| Method | Path | Body / query | Purpose |
| --- | --- | --- | --- |
| GET | `/api/v1/sessions` | `hostId?`, `query?` (alias `q?`), `limit?`, `cursor?` | `{sessions:[...], nextCursor?}` with runtime status; keyset pagination |
| GET | `/api/v1/sessions/{id}` | — | Session detail, runtime and (when enabled) the queue snapshot |
| POST | `/api/v1/sessions/{id}/read` | `{seq}` | Advance the shared read cursor |
| POST | `/api/v1/sessions/{id}/archive` | — | Archive |
| POST | `/api/v1/sessions/{id}/unarchive` | — | Unarchive |
| GET | `/api/v1/sessions/{id}/queue` | — | Inbox snapshot `{sessionId, revision, items[]}` |
| POST | `/api/v1/sessions/{id}/queue` | `{clientItemId, content[], prepend?}` | Enqueue one row; 201, or 200 for an idempotent replay |
| PATCH | `/api/v1/sessions/{id}/queue/{itemId}` | `{revision, content[]}` | Edit a queued or failed row (CAS on revision) |
| DELETE | `/api/v1/sessions/{id}/queue/{itemId}` | `revision=` | Remove one row (idempotent for terminal rows) |
| DELETE | `/api/v1/sessions/{id}/queue` | `all=true` | Cancel every queued or failed row |
| POST | `/api/v1/sessions/{id}/queue/{itemId}/retry` | `{revision}` | Move a failed row back to queued |
| POST | `/api/v1/sessions/{id}/queue/{itemId}/steer` | `{revision}` | Inject a queued row into the active turn; 202 with `{commandId, itemId}` |

`content[]` blocks are `{type:"text", text}` or
`{type:"image"|"file", assetId, mime?, name?}`. Queue routes answer 404
`host_queue_disabled` when `WAYSTATION_HOST_QUEUE=0`. The queue snapshot lists
only queued and failed rows. See [Durable send queue](queue.md) for limits,
states, steering rules and every queue error code.

### Session list search and pagination

`GET /api/v1/sessions` returns one page of the account's active sessions,
ordered by native update time (newest first, sessions without one last), then
server update time and id. `limit` defaults to 100 and clamps to 200; `cursor`
is the opaque `nextCursor` from the previous page. The response omits
`nextCursor` on the last page. An invalid cursor returns `400 invalid_request`.

- `query` (or its alias `q`) does a case-insensitive substring match over the
  session title, working directory, native session id, harness kind and display
  name, and Host name and hostname. Transcript content is never searched.
- Archived sessions and sessions whose harness is disabled are excluded from
  both the list and search results.
- `hostId` narrows the result to one owned Host. The search endpoint does not
  return a match snippet; clients may render the session row as usual.

### Harnesses, canonical sessions and aliases

- `GET /api/v1/hosts` exposes one enabled Harness per Native Store family
  (Claude Code, Codex, DeepSeek Harness) plus standalone ACP Harnesses for
  agents without a native file store. Bound ACP drivers are folded into their
  native Harness; that Harness's `capabilities` array is the union of every
  bound driver's probe result.
- A session id is deterministic for its canonical Harness and
  `native_session_id`. A session migrated from an older ACP Claude Harness is
  archived and recorded in `session_aliases`; its old id still resolves on
  session detail, read/archive, queue, session files, asset/session validation,
  realtime subscribe/fetch/ack/unsubscribe and client commands. Responses use
  the canonical session id.
- Realtime `snapshot`, `events`, `queue` and `runtime` frames always carry the
  canonical session id. The web client follows `/s/<legacy-id>` through
  `GET /api/v1/sessions/{id}` and rewrites the URL to the canonical id before
  opening the workspace.

## Push notifications

| Method | Path | Body | Purpose |
| --- | --- | --- | --- |
| GET | `/api/v1/push/config` | — | `{enabled}` plus `vapidPublicKey` when enabled |
| POST | `/api/v1/push/subscriptions` | `{endpoint, keys:{p256dh, auth}}` | Register a browser push subscription; 201 |
| DELETE | `/api/v1/push/subscriptions` | `{endpoint}` or `?endpoint=` | Remove a subscription |

`POST /api/v1/push/subscriptions` validates the endpoint before storing it: it
must be an `https://` URL on an allowlisted push-service host, with no embedded
credentials, IP literal or local/private name. The built-in allowlist covers
FCM, Mozilla, Apple and Windows notification services, and
`WAYSTATION_PUSH_ALLOWED_ENDPOINT_HOSTS` appends comma-separated host or
`*.suffix` patterns. A rejected endpoint returns `400 invalid_request` with the
reason (for example `push endpoint must use https` or `push endpoint host is not
an allowed push service`). Every stored subscription is revalidated immediately
before a notification is sent; rows that no longer pass the allowlist (for
example from an older server) are skipped and deleted.

Push requires VAPID keys to survive a Server restart; without configured keys
the Server uses ephemeral keys and warns. Notifications are sent only when the
account has no online browser, and payloads are `{title, body, tag, url}`. The
client registers the shipped `/sw.js` service worker; the account settings
dialog exposes the enable/disable control and its states.

## Audit log

| Method | Path | Query | Purpose |
| --- | --- | --- | --- |
| GET | `/api/v1/audit` | `limit?`, `cursor?`, `action?` | The signed-in user's audit timeline, newest first |

The response is `{events:[...], nextCursor?}`. `limit` defaults to 50 and
clamps to 200; `cursor` is the opaque value from the previous page, omitted
`nextCursor` marks the last page, and `action` filters by exact action name.
Each event has `{id, action, resourceType, resourceId, metadata, createdAt}`;
client IP and user agent are stored server-side but not returned. The list is
always scoped to the authenticated account, and rows without a user id (such as
failed password logins) are not returned. There is no export or
administrator-wide view yet. Rows older than `WAYSTATION_AUDIT_RETENTION`
(default `720h`) are pruned periodically; anonymous logout calls are IP-rate-
limited and do not write audit rows. Audit writes are best-effort and never change
the response of the action they record. Stable action names include
`auth.login`, `auth.login_failed`, `auth.register`, `auth.logout`,
`auth.email_verified`, `auth.google_link`, `device.pairing_code.create`,
`connector.pair`, `host.rename`, `host.delete`, `session.archive`,
`session.unarchive`, `queue.add`, `queue.update`, `queue.remove`,
`queue.retry`, `queue.steer`, `asset.upload`, `asset.delete`, `file.download`,
`push.subscribe`, `push.unsubscribe`, `command.create_session`,
`command.send_message`, `command.interrupt_session`, `command.respond_notice`
and `command.update_selection`.

## Assets (attachments)

| Method | Path | Body / query | Purpose |
| --- | --- | --- | --- |
| POST | `/api/v1/assets` | `multipart/form-data` with `file` and optional `sessionId` | Upload as the signed-in user |
| POST | `/api/v1/connector/assets` | `multipart/form-data` with `file` and required `sessionId` | Connector-only image upload bound to its Host |
| GET | `/api/v1/assets/{id}` | — | `{id, name, mime, size, sha256, url, thumbnailUrl:null}` |
| GET | `/api/v1/assets/{id}/content` | `expires=`, `sig=` | Signed content URL; unauthenticated but only valid while the signature lasts |
| DELETE | `/api/v1/assets/{id}` | — | Delete metadata and the object when no other reference remains; 409 `asset_in_use` while a queued prompt references it |

Uploads are content-sniffed against the allowed MIME list and limited by image
and generic size caps. The Connector route additionally accepts images only and
requires a session owned by its user and hosted by that Connector. Deleting an
asset that is still referenced by a queued prompt fails with `asset_in_use`; an
asset store that is not writable answers `503 asset_storage_unavailable`.

## Realtime (WTP v2)

| Endpoint | Who | Subprotocol |
| --- | --- | --- |
| `GET /api/v1/realtime` | Browsers, desktop and Android shells | `waystation.v2` |
| `GET /api/v1/connector/ws` | Connectors | `waystation.v2` |

The browser socket is authenticated by the first frame (`auth`), which carries
a ticket or access token and the device id. The HTTP handshake can also carry
the session cookie. A realtime ticket is single-use, valid for 60 seconds and
bound to the Host id named in the auth frame; that expiry is checked only when
the ticket is consumed at authentication and does not close the established
socket. Unauthenticated sockets are closed
with a policy violation. The access token or ticket's claimed device is
authoritative: a differing `auth.device_id` is ignored (the credential device
is used and no client device is provisioned), and a claimed device missing from
`devices` is rejected (credentials without a device claim keep the legacy
viewer-provisioning behavior; an omitted `device_id` resolves to the claimed
device). Idle sockets are
revalidated at `min(30s, access-token expiry)`; transient store lookup errors keep
the socket open, while revoked or expired credentials close it. Connector
sockets authenticate from the `Authorization: Bearer` header (not a query
parameter).

### Client → Server frames

| Frame | Purpose |
| --- | --- |
| `auth` | Authenticate the connection |
| `subscribe` | Subscribe to a session, optionally after a known `seq` |
| `unsubscribe` | Stop receiving a session |
| `ack` | Acknowledge the highest applied `seq` |
| `fetch` | Load an older page (`before_seq`, `limit`, `cursor`) |
| `command` | Create a session, send a message, interrupt, answer a notice or update model selection |
| `ping` | RTT / liveness |

### Server → Client frames

| Frame | Purpose |
| --- | --- |
| `hello` | Protocol version, event-schema version, capabilities, frame budget |
| `snapshot` | Contiguous window plus coverage, runtime, queue and history anchors |
| `events` | Replay or live append in `seq` order |
| `transient_delta` | Live assistant text; never sequenced or persisted |
| `fetch_result` | Older page; split parts share `page_id`, last part has `done=true` |
| `command_result` | Terminal or intermediate command state |
| `runtime` | Session runtime status |
| `queue` | Durable queue snapshot |
| `resync` | Cursor unusable; re-subscribe from the required `seq` |
| `error` | `{code,message,retryable}` for the request id |
| `pong` | Ping response |

### Commands

| Command | Fields |
| --- | --- |
| `create_session` | `cwd`, `initial_text`, `model`, `reasoning_effort`, `permission_mode`, `attachment_ids` |
| `send_message` | `text`, `attachment_ids`, `mode` (`queue` or `steer`) |
| `interrupt_session` | — |
| `respond_notice` | `notice_id`, `notice_revision`, `option_id`, `response_json` |
| `update_selection` | `catalog_revision`, `selection_json` |

Every command has a client-supplied `command_id`; the Server treats it as the
idempotency key and returns the outcome as `command_result`. The command frame
also carries `session_id`, `host_id`, `harness_id` and `client_message_id`; a
create command names the harness and a send carries the client message id that
the durable queue uses to correlate the prompt. A command is marked dispatched
only after the Connector's writer queue accepts the frame; if the socket was
closed or full, the command is not marked dispatched, a queued row reverts to
`queued`, and the result reports `host_offline` truthfully instead of losing
the row.

### Subscribe, replay and older pages

- A subscription with `after_seq=0` receives a snapshot of the newest complete
  turns. A cursor inside the retained window receives a replay of events after
  it; a cursor that is too far behind or outside the window gets a fresh
  snapshot instead. If a replay detects a hole in the retained log, the Server
  sends `resync` so the client re-subscribes from a snapshot.
- While the initial snapshot/replay is being sent, live events for the
  subscription are held in a bounded pending buffer (256 frames or 2 MiB) and
  then flushed in order after the snapshot/runtime/queue frames. If that buffer
  overflows, the Server closes the socket with a policy-violation status so the
  client reconnects and resynchronizes instead of missing events silently.
  Event frames are chunked to the frame byte budget, and live broadcasts never
  block ingest.
- Tail materialization for an empty window uses a priming gate with per-
  subscriber claims. A Connector advertising `events.materialization.final`
  completes only on `EventBatch.Final` (10-second initial/escape timeout
  extended on chunks, with an in-flight watchdog). If the watchdog expires
  with a chunk still in flight, the Server removes the gate immediately without
  DB I/O, records a repair obligation/epoch in memory and a bounded-retry
  worker persists `needs_repair`; no unlocked fallback snapshot is broadcast.
  While the old multi-chunk stream is still open, reset/rebuild and a new gate
  wait until that stream ends (its `Final` for Final-capable Connectors,
  idle/quiescence for legacy Connectors, or Connector loss); old chunks and
  `Final` never close or clear the repair gate. Repair then resets/materializes
  and publishes a `Final` snapshot; a successful `Final` clears speculative `needs_repair` only while
  the gate still exists, the epoch is unchanged and no watchdog repair is owed.
  An accepted materialization re-arms the initial timeout/generation; a
  legacy Connector without
  that capability completes about two seconds after its last chunk becomes
  idle. The no-relay full-backfill fallback
  sends a non-pending snapshot. Releasing one failed subscriber's claim does not
  open another subscriber's gate, and only the last unrequested claim publishes
  a refreshed non-pending snapshot. On Connector reconnect, subscribed empty
  windows are re-armed for materialization and healthy subscribed windows are
  tail-reconciled.
- Ingest/materialization identity conflicts (including an open step re-described
  under a scoped id) set `session_event_coverage.needs_repair`; the Server resets
  and re-materializes the window for active subscribers without requiring a
  resubscribe. Replay and identity checks only run against retained events.
- `fetch(before_seq, limit, cursor)` reads older events. Inside the retained
  window it pages PostgreSQL; below the window it relays a native page from the
  Connector (`history.relay.v1`); those events are streamed, not stored, and
  numbered below the live seq space. Pages align to complete turns. The `cursor`
  anchors the next native page and is returned as `history_cursor` /
  `next_cursor`.
- A page larger than one frame is split into several `fetch_result` frames with
  the same `page_id`; only the last one has `done=true`.
- `ack` advances the client's device-scoped applied position; it does not
  delete server data.
- `transient_delta` carries live text that may never be persisted; clients drop
  it on reconnect and recover the same content from the periodic durable
  `assistant/delta` checkpoint.
- The reserved snapshot, coverage, turn index and event reads for one
  subscription run in a single repeatable-read transaction, so the window it
  carries matches its coverage even while ingest continues. Per-session writes
  are committed and broadcast under one session lock, so subscribers observe
  strictly increasing `seq`.

### Capabilities and errors

The Server advertises protocol capabilities in `hello`, and the full list
(including `host.desktop` and `connector.wss`) in `GET /api/v1/meta`: see the
list above. A Connector advertises `steer`, `conversation.v2`,
`history.relay.v1`, `uninstall.v1`, `host.file.v1`, `host.metrics.v1`,
`host.metrics.details.v1` and `events.materialization.final`, plus optional
section capabilities such as
`host.metrics.docker` and the vendor GPU capabilities.

Realtime errors use the same `{code,message,retryable}` shape inside an `error`
frame. Common codes include `invalid_frame`, `invalid_command`, `unauthorized`,
`protocol_mismatch`, `forbidden`, `session_not_found`, `harness_not_found`,
`command_id_conflict`, `rate_limited`, `session/not-running`,
`session/steer-unavailable`, `session/steer-stale`, `history_unavailable`,
`host_offline`, `host_timeout`, `host_busy` and `internal`. Command results
carry the Connector's failure code, for example `session_busy`,
`invalid_payload` or `unsupported_capability`.

After a Connector hello, pending commands are redispatched once it publishes
its first complete non-delta `SessionSnapshot` (`Complete=true`), with a
10-second fallback.

`unauthorized`/`unauthenticated` error frames and authentication policy closes
start the client's single-flight auth recovery. A confirmed rejection (or a
second rejection after a successful refresh) is terminal: the client stops
reconnecting and redirects to login. A transient refresh or probe failure
(network, timeout, 5xx or 429) is reported as retryable `auth_unverified` and
reconnects with backoff instead of logging out; a failed recovery reconnect or
socket connect timeout closes the stale socket and arms that backoff. Auth HTTP
probes/refresh time out after 8 seconds each, recovery verification
(`ensureAuth` + `me`) has one 8-second total deadline, and a concurrent connect
during transient recovery returns retryable `reconnect_pending` unless called
with `retryNow` (session creation does). `protocol_mismatch` is always
terminal. Other policy closes such as command rate limiting and slow-consumer
closes are transient and reconnect with backoff.

## Common HTTP error codes

| Code | Typical status | Meaning |
| --- | --- | --- |
| `invalid_request` | 400 | Malformed JSON, missing field or invalid parameter |
| `unauthenticated` | 401 | No valid cookie, bearer token or ticket |
| `invalid_credentials` | 401 | Wrong email/password |
| `forbidden` | 403 | Authenticated but not allowed |
| `device_forbidden` | 403 | Supplied realtime-ticket device does not belong to the account |
| `device_revoked` | 403 | Supplied realtime-ticket device has been revoked |
| `not_found` | 404 | Resource missing or not visible to this account |
| `session_not_found` | 404 | Session missing or not owned by this account |
| `host_not_found` | 404 | Host missing or not owned by this account |
| `host_offline` | 503 | The Host has no live Connector socket |
| `rate_limited` | 429 | Request or WebSocket frame exceeded a fixed-window limit |
| `internal` | 500 | Unexpected server failure; retryable where marked |
| `db_unavailable` | 503 | `/readyz` cannot reach PostgreSQL |
| `asset_not_found` | 404 | Attachment missing |
| `asset_signature_invalid` | 403 | Signed content URL expired or tampered with |
| `asset_in_use` | 409 | Attachment still referenced by a queued prompt |
| `asset_storage_unavailable` | 503 | Asset storage is not configured or writable |
| `file_download_failed` | 502 | No online Host could stream the requested file |
| `host_metrics_unavailable` | 503 | Connector offline or too old for host details |
| `host_metrics_timeout` | 504 | Connector did not answer the details request in time |
| `host_metrics_failed` | 502 | Host details collection failed for another reason |

Queue-specific codes are documented in [Durable send queue](queue.md).
