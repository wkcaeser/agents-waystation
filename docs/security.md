# Security

Agents Waystation is a self-hosted, single-tenant control plane. This page
describes the trust model, the controls that are implemented, their limits, and
a hardening checklist for the 0.1.1 preview (WTP v2). It is a preview release:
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
| Access token | Signed JWT (HS256) in the `HttpOnly` `ws_session` cookie | Not stored | 15 min (`WAYSTATION_ACCESS_TTL`) |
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
- Logout revokes the refresh family and clears both cookies.
- Pairing codes are one-time, expire after 10 minutes, are bound to the account
  that minted them, and require a verified email. They are hashed at rest, so a
  lost code is re-minted rather than recovered.
- Connector tokens are sent in the `Authorization` header by the Connector and
  are never accepted for user API routes. The Connector WebSocket still accepts
  a legacy `?token=` query fallback, so protect proxy access logs for
  `/api/v1/connector/ws` and never paste a Connector URL containing a token into
  an issue or chat.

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
  directory); the check is lexical and follows symlinks when opening the file.
  Downloads are read-only and capped at 256 MiB.
- There is no administrator account, impersonation or cross-account read path.
  Restoring, migrating or deleting accounts is a database/CLI operation.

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
60/min per user). Redis is used when configured; otherwise the counters live in
memory per process.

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
  that overwrites the header, otherwise clients could spoof their address.
- The `Host` header must be preserved by the proxy; login and origin checks
  compare it.

### Packaged shells and external links

- The desktop and Android shells load the server's web client into a content
  WebView. That remote page gets the minimal shell capability (`core:default`,
  `notification:default`, and `opener:allow-open-url`), with the opener scope
  limited to `http://*` and `https://*` URLs. Before boot, the client hides the
  Tauri IPC globals after retaining a private invoke reference. The installed
  shell package must include that remote capability and the opener plugin.
- The remote client opens external links with the opener plugin's `open_url`
  command; `open_url` is the only external-link command the remote ACL permits,
  and the remote page does not use the `open_external` app command. Neither path
  navigates the content WebView to the external page, so a third-party page is
  not rendered inside the app shell. Local shell pages such as the Connect
  screen still use `open_external` for browser hand-offs such as Google sign-in,
  and that command validates the http(s) scheme. In a plain browser, external
  `http(s)` links open in a new tab or window.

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
  [Host files](files.md). The containment check is lexical after path cleaning:
  a symlink inside an allowed root is followed when the file is opened, so
  workspace roots and the directories beneath them must not contain links that
  escape the intended tree.

## Connector-host security

- The state directory (default `~/.waystation/connector`, or
  `/var/lib/waystation-connector` for a Linux system unit) contains
  `state.json` with the bearer token. It is created `0600` inside a `0700`
  directory; protect it like any credential and run the Connector as a
  dedicated, least-privileged user.
- The Connector executes agent commands as **argv arrays**, never through a
  shell. Working directories and file access are constrained to
  `--workspace-root` values; ACP agent configs are also rejected if their `cwd`
  escapes those roots.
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
  passes its environment to those CLIs, so treat the Connector's environment as
  sensitive.

## Web Push

- Push subscriptions are stored server-side per account. Notifications are
  produced only when the account has no online browser and include a session
  title plus command status, so the browser push service (and the phone's lock
  screen) can reveal limited session metadata.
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

## Known limitations

- No admin role, no per-user permissions, no sharing, no MFA and no audit log.
  Server logs are operational (startup, auth failures, Connector lifecycle,
  queue/GC warnings); they are not a security audit trail.
- Single server instance only; no HA or multi-replica support.
- Host file path containment is lexical rather than symlink-resolved; a symlink
  inside an allowed workspace root can point outside it. Keep workspace roots
  narrow and free of such links.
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
9. Enable `WAYSTATION_TRUST_PROXY` only behind a proxy that overwrites
   `X-Forwarded-For`.
10. Back up the database, assets and secret; test a restore.
11. Run the Connector as a dedicated user with minimal `--workspace-root`s;
    protect its state directory, keep those roots free of links escaping them,
    and review approvals.
12. Mount the Docker socket for a containerized Connector only when you need
    self-uninstall; otherwise refuse it with
    `WAYSTATION_CONNECTOR_SELF_UNINSTALL=0` (and consider not mounting the
    socket at all for a custom deployment).
13. Keep host disks encrypted if session content or repository data is
    sensitive.

## Reporting a vulnerability

See [SECURITY.md](../SECURITY.md). Report privately and do not disclose tokens,
credentials, private session content or full production logs in a public issue.
