# Security

Agents Waystation is a self-hosted, single-tenant control plane. This page
describes the trust model, the controls that are implemented, their limits, and
a hardening checklist for the 0.1.2 preview (WTP v2). It is a preview release:
review the source before exposing an instance to the public internet.

## Trust model

- The **operator** of the server is trusted. There is no admin role or privilege
  hierarchy: every account on an instance is equivalent, and operator-only
  actions are environment variables and server CLI commands.
- The **server never executes agents**. It stores accounts, sessions, commands,
  retained conversation events and attachments.
- Each machine runs a **Connector** with the permissions of its operating-system
  user. It discovers native sessions, executes prompts/approvals/stops and
  reports events; native agent credentials and the repositories stay on that
  machine.
- The deployment is **one server instance** per database. Realtime state,
  hand-off codes and push delivery are in-process; see
  [Operations](operations.md#single-instance).

## Authentication and tokens

| Credential | Form | Server-side storage | Lifetime |
| --- | --- | --- | --- |
| Password | Argon2id hash, minimum 8 characters | Argon2id hash only | Until changed |
| Access token | Signed JWT (HS256) in the `HttpOnly` `ws_session` cookie or `Authorization: Bearer` | Not stored; device revocation is checked on each use | 15 min (`WAYSTATION_ACCESS_TTL`) |
| Refresh token | Opaque 256-bit random value in the `HttpOnly` `ws_refresh` cookie | SHA-256 hash, grouped in a rotation family | 30 days (`WAYSTATION_REFRESH_TTL`) |
| Connector token | Opaque 256-bit random bearer value | SHA-256 hash in `connectors.token_hash` | Until re-pairing or Host removal |
| Pairing code | 8 characters from an unambiguous alphabet | SHA-256 hash, single use | 10 minutes |
| Email verification link | Opaque random token in the URL | SHA-256 hash, single use | 24 hours |
| Android PKCE authorization code | Opaque one-time value bound to its PKCE challenge | In-memory hash | 5 minutes |
| Realtime ticket / app boot hand-off | Opaque single-use value | In-memory hash | 60 seconds / 2 minutes |

Details:

- Only **access tokens are signed JWTs**. Refresh tokens and Connector tokens are
  opaque random strings; the server stores a SHA-256 hash of each and the
  metrics bearer token is compared in constant time.
- The access cookie is `Secure` when `WAYSTATION_PUBLIC_URL` starts with
  `https://`, and is always `HttpOnly`. It is `SameSite=Lax` for normal web
  requests; for requests from the packaged shells' own origin it is
  `SameSite=None; Secure`, because that origin is cross-site to the server.
- Refresh tokens **rotate**. Reusing a just-rotated token inside a 30-second
  grace window is treated as a concurrent tab; reuse outside it, or without an
  active family member, is treated as replay and revokes the whole token family.
  `WAYSTATION_REFRESH_GRACE=0` disables the grace window, so reuse of a
  just-rotated token is treated as replay.
- Every access token carries the device id it was issued for. REST requests and
  the realtime WebSocket reject a token whose device row is missing or revoked;
  tokens without a device claim (legacy tokens) remain accepted.
- The v2 realtime socket is bound to the device claimed by its access token or
  realtime ticket: the credential device is authoritative, so a differing client
  `auth.device_id` is ignored and no client device is provisioned; a claimed
  device that does not exist is rejected (unclaimed legacy credentials keep the
  old viewer-provisioning behavior). A realtime ticket is valid for 60 seconds
  for consumption only; ticket expiry is checked at WebSocket authentication and
  does not close the established socket. `POST /api/v1/realtime/ticket`
  validates or creates the supplied viewer device (rejecting another account's
  or revoked device) or derives the access-token device when `deviceId` is
  omitted. Idle sockets revalidate at `min(30s, access-token expiry)`; transient
  store lookup errors keep the socket open, while a revoked or expired
  credential closes it.
- The web client distinguishes confirmed credential rejection from a transient
  failure: only a 401/403 from the refresh endpoint (or a missing refresh
  credential) is an auth rejection and can terminate the session with a login
  redirect. Network failures, timeouts, 5xx and 429 stay unverified
  (`auth_unverified`) and retry instead of redirecting to login.
  Auth HTTP probes and refresh each time out after 8 seconds, and recovery
  verification (`ensureAuth` + `me`) has one 8-second total deadline; connect
  preparation has one 20-second deadline and failed initial connects retry from
  1 to 30 seconds. One refresh POST per 401 cycle is reused for 1 second; a
  concurrent connect joining a transient recovery is rejected as retryable
  `reconnect_pending` unless explicitly retried (user-initiated session
  creation passes `retryNow`). A failed recovery reconnect or socket connect
  timeout closes the stale socket and arms transient backoff. Boot auth (15 seconds) and
  script loading (20 seconds) show the fatal/retry panel.
- Logout revokes the refresh family and clears both cookies.
- Pairing codes are one-time, expire after 10 minutes, are bound to the account
  that minted them, and require a verified email. They are hashed at rest, so a
  lost code is re-minted rather than recovered.
- Connector tokens are sent in the `Authorization` header by the Connector and
  are never accepted for user API routes. The Connector WebSocket accepts only
  `Authorization: Bearer`; the legacy `?token=` query fallback was removed, so
  proxy access logs no longer record the token from that path. Never paste a
  Connector URL containing a token into an issue or chat.
- A stored Connector token is bound to the `serverUrl` recorded beside it in
  `state.json`. When the server is configured explicitly (`--server` or
  `WAYSTATION_SERVER_URL`, even when naming the built-in default), an
  origin-less or mismatched stored token is refused unless `--token` or
  `--pair-code` is supplied. An unpinned run may use an origin-less token only
  with the built-in default and does not rewrite `state.json`; `doctor` reports
  `token_origin_mismatch`.

### Google sign-in

- The browser flow uses `state` (bound to a cookie), PKCE (`S256`) and a nonce,
  verifies the ID token signature, issuer, audience and expiry through OIDC
  discovery, and requires `email_verified`.
- Android's system-browser sign-in is a PKCE flow as well: the Connect page
  keeps the verifier locally, sends the `S256` challenge with the request, and
  receives a one-time code through `waystation://oauth/callback`. The code is
  bound to the challenge, platform and redirect URI, stored only as a hash, and
  burned on redemption; the app exchanges it at `POST /api/v1/auth/app/token`
  for a one-time boot hand-off that sets the normal cookies. Another app that
  accepts the custom scheme cannot redeem the code without the verifier.
- An existing account with the same email must confirm linking; a new account
  goes through the same registration policy as email sign-up (`invite` mode and
  `MAX_USERS` apply).
- When a native Google client is built in, the desktop app (and an Android
  device where the native path succeeds) gets a Google ID token and posts it to
  `POST /api/v1/auth/google/native`, receiving a one-time boot URL that sets
  normal cookies inside the app WebView. The desktop audience is
  `WAYSTATION_GOOGLE_DESKTOP_CLIENT_ID`; Android's optional Credential Manager
  path uses the Web client ID as `serverClientId`. The installed-app client
  secret used by the desktop build is a public OAuth client value, compiled into
  `client-config.js`, not a server secret.

## Authorization

- Every host, session, queue, attachment-management and file request is checked
  against the authenticated account; accounts cannot see or act on each other's
  Hosts. Downloaded attachment bytes are authorized by a short-lived signed URL
  instead of a cookie, so treat a copied link as a temporary capability.
- A Connector authenticates with its own token and can only write data for its
  own Host.
- `/api/file` and `/api/v1/files` require an authenticated account, accept only
  absolute paths, and use only Hosts or sessions owned by that account.
  Session file listings and downloads likewise select a Host from the
  authenticated account. The Connector serves a file only when the cleaned path
  is inside a configured workspace root (or the selected session's working
  directory), and opens it through `os.OpenRoot` containment so symlinks that
  resolve outside the root and traversal escapes are rejected. Downloads are
  read-only and capped at 256 MiB.
- There is no administrator account, impersonation or cross-account read path.
  Restoring, migrating or deleting accounts is a database/CLI operation.
- `GET /api/v1/audit` is scoped to the signed-in account: it can only return
  that user's rows, never failed/unauthenticated rows (null user) and never
  another user's timeline. There is no administrator-wide view.

## Registration and abuse limits

Registration is enforced, not just hidden in the UI:

| Setting | Effect |
| --- | --- |
| `WAYSTATION_REGISTRATION_MODE=open` | Anyone may register with email or Google |
| `WAYSTATION_REGISTRATION_MODE=invite` | Registration requires a server-issued, single-use code; Google account creation is disabled |
| `WAYSTATION_MAX_USERS=N` | Rejects new sign-ups with `registration_closed` once N active accounts exist (`0` = unlimited) |

Without SMTP, registrations are auto-verified so a self-hosted instance is
immediately usable; the quick start also writes
`WAYSTATION_REQUIRE_EMAIL_VERIFICATION=false`. For anything reachable beyond
loopback, configure SMTP, enable verification and prefer `invite` mode or a
`MAX_USERS` cap.

Fixed-window rate limits protect login (10/min per IP), registration
(5/10 min), refresh (60/min), app OAuth token exchange (30/min), email
verification (20/min), email resend (3/10 min), pairing-code creation (5/min),
Connector pairing (10/min), asset upload (30/min), WebSocket connect (30/min)
and commands (120/min per user), plus queue operations (30/min per session and
60/min per user). The server-rendered portal's `POST /portal/login` and
`POST /portal/register` share the same per-IP scopes and counters as the JSON
auth routes, so the portal cannot multiply the guessing budget. Redis is used
when configured; each Redis rate-limit call is bounded to 200 ms, and a failure
opens a 5-second circuit breaker that falls back to the bounded in-memory
counter. Otherwise the counters live in memory per process.

## Transport and origin checks

- Use TLS for any deployment that is not loopback. TLS terminates at your
  reverse proxy; the server itself serves plain HTTP on its listen address.
- Set `WAYSTATION_PUBLIC_URL` to the public `https://` origin so cookies are
  `Secure` and generated links point at the right host.
- CORS is an **exact-match** allow-list from `WAYSTATION_ALLOWED_ORIGINS`. The
  three packaged-shell origins (`tauri://localhost`, `http://tauri.localhost`,
  `https://tauri.localhost`) are always allowed for the local Connect screen's
  native sign-in; they cannot be presented by a normal web page.
- The realtime WebSocket accepts the request's own host and cross-origin hosts
  from `WAYSTATION_ALLOWED_ORIGINS`. Development mode skips the WebSocket origin
  check for local tooling; never run an exposed instance with
  `WAYSTATION_ENV=development`.
- `WAYSTATION_TRUST_PROXY` is `false` by default: `X-Forwarded-For` is ignored
  and rate limits key off the TCP peer. Enable it only behind a proxy you control
  that overwrites the header with the peer address; when enabled, the Server
  uses only the rightmost validated `X-Forwarded-For` hop, so a client-supplied
  prefix cannot spoof the rate-limit or audit address.
- The `Host` header must be preserved by the proxy; login and origin checks
  compare it.
- Static client responses carry `X-Content-Type-Options: nosniff`,
  `Referrer-Policy: strict-origin-when-cross-origin` and a non-script
  `Content-Security-Policy` (`frame-ancestors 'none'; base-uri 'self';
  object-src 'none'`). The CSP deliberately does not set `script-src`, because
  the boot HTML uses an inline bootstrap and bundled scripts. `base-uri 'self'`
  is required for the parser-visible `<base href="/">` in the client HTML,
  which keeps document-relative `plugins/` and `shell/` bundle URLs on the
  origin root when a deep link such as `/s/<id>` is reloaded; portal and Google
  OAuth HTML pages still send `base-uri 'none'`. Asset content responses use a
  separate sandboxed `default-src 'none'; sandbox` policy.

### Packaged shells and external links

- The desktop and Android shells load the server's web client into a content
  WebView. That remote page gets the scoped `opener:allow-open-url` capability
  for `http://*` and `https://*` URLs plus only the `notification` permission
  check, permission request and notify commands required by the Notification
  shim Tauri's notification plugin injects into every webview; `core:default`
  and the rest of `notification:default` are not granted to remote pages.
  Tauri still injects `window.__TAURI_INTERNALS__` into the remote page and its
  binding is not configurable by page scripts, so the security boundary is the
  remote capability and Tauri's ACL, which reject custom app commands and core
  IPC from non-local origins. The installed shell package must include that
  remote capability and the opener plugin.
- The remote client opens external links with the opener plugin's `open_url`
  command; `open_url` is the only external-link command the remote ACL permits,
  and the remote page does not use the `open_external` app command. External
  links are handed to the opener plugin or a new browser tab rather than loaded
  into the WebView. Local shell pages such as the Connect screen still use
  `open_external` for browser hand-offs such as Google sign-in,
  and that command validates the http(s) scheme. In a plain browser, external
  `http(s)` links open in a new tab or window.
- Both the desktop and Android shells guard the content WebView's top-level
  navigation: http(s) targets must match the configured server origin or an
  origin the local Connect screen explicitly authorized for the current
  hand-off. Bundled local pages and `about:blank` stay reachable; other schemes
  are refused as top-level navigations. Both shells also inspect committed page
  loads and replace a disallowed top-level page with the local Connect page.
  Because wry does not expose every navigation before commit (notably POST
  307/308 redirects), a disallowed request can begin or briefly commit before
  replacement; the guard is defense in depth, not a guarantee that no
  disallowed document is ever loaded. The remote capability and Tauri ACL
  remain the security boundary.
- Android OAuth callbacks are persisted in app-private `SharedPreferences` with
  synchronous `commit()`: a 10-minute pending TTL, cleared launch-Intent data,
  and a bounded set of up to 8 consumed callback SHA-256 fingerprints kept for
  24 hours so the same receipt cannot replay. Delivery uses a per-handoff token,
  an independent 2-second watchdog and a 1.5-second probe fallback, waits for
  the loaded local Connect
  page, matches only `http://tauri.localhost/connect.html` (port 80) or
  `tauri://localhost/connect.html`, and clears the pending receipt only after
  the page confirms `ok` or `reload`. A late callback therefore cannot replay
  against a different local page. Every OAuth callback (valid, invalid or
  cancelled) supersedes a previous callback/exchange and pending navigation;
  async register, Google and login chains re-check the navigation sequence
  after every await, and native Google sign-in is single-flight across
  `remember_server`, `sign_in` and token exchange with the browser fallback
  used only for the current attempt.
- The desktop shell starts the Connector only while the content WebView sits on
  the configured server origin. A stored token is reused only when the
  shell-owned `connector-pairing.json` record names the same server and the
  Connector state records a token for that origin; a fresh machine with no
  token or record may pair automatically on that origin. A token without a
  matching record/server, or a record for another server, blocks auto-start
  and requires an explicit reconnect/re-pair. Changing the server stops the
  Connector. On Unix-like hosts settings and the pairing file are written mode
  0600; on Windows they live under the per-user app config directory ACL. The
  Connector state/status files are mode 0600 on Unix-like hosts as well.
- The Android build disables cleartext traffic by default
  (`android:usesCleartextTraffic="false"` plus a generated
  `network_security_config` whose cleartext allowance is limited to `localhost`,
  `127.0.0.1` and the app-local virtual asset origin `tauri.localhost` that
  serves the bundled Connect/settings pages). The Connect screen accepts
  `http://` server addresses only for `localhost` and `127.0.0.1` (not `::1` or
  other loopback aliases), requires HTTPS for LAN servers and defaults bare LAN
  hostnames to https. Legacy LAN `http://` deployments must move to TLS or a
  tunnel. Its automatic resume falls back to the credential form after 12
  seconds even if an IPC step stalls.

## Attachments and file access

- Uploads are size-capped (20 MiB for images, 100 MiB for other allowed types)
  and the **detected** content type must be in `WAYSTATION_ASSET_ALLOWED_MIME`;
  the client-declared type is not trusted.
- Attachment bytes are content-addressed on local disk under
  `WAYSTATION_ASSET_DIR`; downloads go through short-lived signed URLs
  (HMAC with `WAYSTATION_SECRET`, default 10 minutes) and are served with
  `X-Content-Type-Options: nosniff`.
- File previews are fetched with the account's session cookie by the same
  `/api/file` proxy. The preview panel renders text as text and images as image
  blobs only; it never injects file content as HTML, and other types are offered
  as a download instead.
- The container image runs the server as a non-root user (`waystation`, UID
  10001) and the asset directory is writable only by that user.
- Attachments are not encrypted at rest by the application. Use encrypted disks
  or an encrypted volume if that is a requirement; backups contain the raw
  bytes.
- Host file downloads are read-only and bounded to the Connector's workspace
  roots (or the requested session's working directory), as described in
  [Host files](files.md). Open and stat use `os.Root` containment, so a symlink
  inside an allowed root that resolves outside it is rejected. The batch stat
  request carries no session id, so it is bounded to workspace roots only;
  downloads honor the selected session's working directory.

## Connector-host security

- The state directory (default `~/.waystation/connector`, or
  `/var/lib/waystation-connector` for a Linux system unit) contains
  `state.json` with the bearer token and `status.json` with runtime health. Both
  are atomic `0600` files inside a `0700` directory on Unix-like hosts; Windows
  relies on the per-user state directory ACL. Protect them like credentials and
  run the Connector as a dedicated, least-privileged user.
- The Connector executes agent commands as **argv arrays**, never through a
  shell. Working directories and file access are constrained to
  `--workspace-root` values; ACP agent configs are also rejected if their `cwd`
  escapes those roots.
- Spawned agent and ACP processes get a filtered environment with every
  `WAYSTATION_*` variable removed, so the Connector token, pairing code and
  other control-plane settings are not readable by prompts or tools.
- DSH session ownership is single-writer. Once DSH Web owns a session, a Web
  outage fails the send closed instead of falling back to the CLI or Desktop
  Bridge. Stop for a bridge-owned DSH turn calls the protocol-2.x
  `interruptSession` RPC with the platform and native session ids; a failed
  interrupt leaves the pending turn intact and returns a mapped error, and an
  accepted bridge turn stays pending until the native session settles or a
  30-minute timeout. Bridge Stop is command-sequence scoped so it does not
  pre-cancel a later independent send, and the Bridge baseline is refreshed
  from the native session before `StartTurn`; a Stop arriving during
  `StartTurn` waits for startup to settle and interrupts only an accepted turn;
  a pre-acceptance Stop cancels staging so no turn launches.
- The desktop Connector monitor retries failed starts with capped exponential
  backoff (12 seconds to 120 seconds), checks that the bundled sidecar is
  available before minting a pairing code, and bounds the pairing-code HTTP
  request at 15 seconds total / 10 seconds connect. Start attempts are
  serialized across the monitor, manual reconnect and start so two
  pairing-code mints or sidecar spawns cannot overlap; the monitor skips
  contention and a manual retry while another attempt is in progress receives
  an already-in-progress error. Exit-time server persistence requires a
  configured server URL and ignores login/registration/portal, API/auth, asset,
  service-worker and local pages, so a signed-out page is never persisted as the
  saved server. Exit-time server
  persistence is desktop-only; Android records trusted origins through the
  Connect page and avoids `Webview::url()` during Exit.
- Approvals arrive from the server and are answered by a signed-in user; review
  them before allowing tool execution, especially for a Host or device you do
  not recognize.
- Removing a Host asks its online Connector to uninstall itself: stop/delete the
  service, delete local state (including the token) and, in a container, remove
  its own container. The containerized Connector therefore needs a **writable**
  Docker socket, which is a root-equivalent privilege on the host. Only run
  Connectors you trust; set `WAYSTATION_CONNECTOR_SELF_UNINSTALL=0` to refuse
  remote uninstall.
- Native agent credentials (`~/.codex`, `~/.claude`, `~/.dsh`, Anthropic/DeepSeek
  API keys) are read by the agent CLIs, not stored by the server. The Connector
  passes a filtered environment (all `WAYSTATION_*` removed) to those CLIs, but
  still treat the Connector's remaining environment as sensitive.

## Web Push

- Push subscriptions are stored server-side per account. Notifications are
  produced only when the account has no online browser and include a session
  title plus command status, so the browser push service (and the phone's lock
  screen) can reveal limited session metadata.
- `POST /api/v1/push/subscriptions` accepts only an `https://` endpoint on an
  allowlisted public push-service host. The defaults are `fcm.googleapis.com`,
  `updates.push.services.mozilla.com`, `*.push.services.mozilla.com`,
  `web.push.apple.com`, `*.push.apple.com` and `*.notify.windows.com`;
  `WAYSTATION_PUSH_ALLOWED_ENDPOINT_HOSTS` appends comma-separated host or
  `*.suffix` patterns. URLs with credentials, IP literals, `localhost`/`.local`/
  `.internal` names and unknown hosts are rejected with `400 invalid_request`,
  which prevents using a subscription as an SSRF probe.
- Delivery revalidates every stored endpoint before sending and drops invalid
  rows, so subscriptions created before this server's allowlist existed cannot
  become an SSRF primitive after an upgrade.
- The browser UI can enable and disable push from the account settings dialog
  and reports unsupported, permission-denied, server-disabled, enabled,
  disabled and error states.
- When `WAYSTATION_VAPID_PUBLIC_KEY`/`PRIVATE_KEY` are unset, the server
  generates ephemeral keys and logs a warning; existing subscriptions stop
  working after a restart. Pin a key pair for a long-lived instance.
- `WAYSTATION_VAPID_SUBJECT` defaults to `mailto:admin@example.com`; set a real
  contact for a public service.

## Data storage and backups

- PostgreSQL is the only durable source of truth; Redis is optional, rebuildable
  state (presence, counters, cache).
- The database stores password hashes, token hashes, conversation events,
  commands (which can contain prompt text), session metadata and attachments
  metadata. It is not encrypted by the application.
- Back up PostgreSQL, the attachment volume and the env file together; the
  secret is required to validate existing access tokens and attachment URLs.
  Protect backups as sensitive data.

## Audit log

- `audit_events` is an append-only table written best-effort for authentication,
  registration/pairing, Host rename/delete, queue mutations and steering, asset
  upload/delete, Host file downloads, push subscribe/unsubscribe, session
  archive/unarchive and newly accepted realtime commands. A failed audit write is
  logged and does not change the business response.
- Anonymous logout calls are rate-limited per IP and do not write audit rows.
  Rows older than `WAYSTATION_AUDIT_RETENTION` (default `720h`/30 days; `0`
  disables) are pruned by the periodic cleanup.
- Rows store the action, a small resource reference, a sanitized metadata object
  (identifiers, counts and safe names), the client IP and user agent, and the
  timestamp. Prompt text, message content, passwords, tokens, pairing codes,
  email addresses, file paths and push endpoints/keys are never written.
- `GET /api/v1/audit` returns only the signed-in user's rows, newest first,
  optionally filtered by exact action, with cursor pagination. Rows without a
  user id (for example failed password logins) are stored but are not returned
  by this API. There is no administrator-wide view or export.

## Known limitations

- No admin role, no per-user permissions, no sharing and no MFA. The audit log
  is best-effort and user-scoped: it has no export, no
  administrator-wide view, and failed-login rows are not listable through the
  API. Server logs remain operational, not a complete security audit trail.
- Single server instance only; no HA or multi-replica support.
- Session search covers session metadata only (title, working directory, native
  session id and harness/host metadata), not transcript content.
- The DSH Desktop Bridge interrupt uses the protocol-2.x `interruptSession` RPC;
  turn completion still relies on the native session scan or the 30-minute
  pending timeout because the bridge has no completion stream. ACP agents that
  omit message ids retain session-scoped positional event ids.
- The WebView navigation guard cannot stop every request from beginning or
  briefly committing before the committed-page replacement (some platform
  redirects, such as POST 307/308, are not exposed before commit); the remote
  capability and Tauri ACL remain the security boundary.
- Google is the only external identity provider.
- No encryption at rest beyond what the host provides; attachments are local
  disk only, and object storage is not implemented.
- Development mode weakens origin checks; anonymous `/metrics` is possible only
  in development.
- Desktop installers are unsigned (verify checksums from the release), and the
  CI Android APK is signed with the shared preview (debug) keystore — not for
  distribution. There is no iOS build.
- The web client is Chinese-first; English strings are included and the account
  locale is shared by all clients.
- The Connector runs with the privileges of its OS user by design; sandboxing
  agents is the responsibility of that user and the OS.

## Hardening checklist

1. Terminate TLS and set `WAYSTATION_PUBLIC_URL` to the exact `https://` origin.
2. Keep `WAYSTATION_ENV=production`; never expose a development instance.
3. Use a random `WAYSTATION_SECRET` (≥32 characters) and a strong database
   password; keep env files mode `600`.
4. On a reachable instance, configure SMTP with verification, and restrict
   sign-ups with `WAYSTATION_REGISTRATION_MODE=invite` or `WAYSTATION_MAX_USERS`.
5. Set `WAYSTATION_METRICS_TOKEN` before enabling scraping; without it
   `/metrics` is 404 outside development.
6. Pin `WAYSTATION_VAPID_*` keys if push is used.
7. Expose only the reverse proxy; keep PostgreSQL and Redis on a private
   network. Bind the server to loopback (the production Compose default).
8. Run the server non-root with `no-new-privileges`; keep the image current.
9. Enable `WAYSTATION_TRUST_PROXY` only behind a proxy you control; overwrite
   `X-Forwarded-For` with `$remote_addr` (the Server reads only the rightmost
   validated hop if a proxy appends instead).
10. Back up the database, assets and secret; test a restore.
11. Run the Connector as a dedicated user with minimal `--workspace-root`s;
    protect its state directory and review approvals.
12. Mount the Docker socket for a containerized Connector only when you need
    self-uninstall; otherwise refuse it with
    `WAYSTATION_CONNECTOR_SELF_UNINSTALL=0` (and consider not mounting the
    socket at all for a custom deployment).
13. Keep host disks encrypted if session content or repository data is
    sensitive.
14. Set `WAYSTATION_PUSH_ALLOWED_ENDPOINT_HOSTS` only for additional push
    services you operate; keep TLS on any non-loopback deployment, including
    Android LAN servers.

## Reporting a vulnerability

See [SECURITY.md](../SECURITY.md). Report privately and do not disclose tokens,
credentials, private session content or full production logs in a public issue.
