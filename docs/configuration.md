# Configuration

The server is configured entirely through environment variables. It validates
them at startup and exits with a `configuration error` on invalid values.
`WAYSTATION_DB_URL` and `WAYSTATION_SECRET` are required; everything else has a
default, including `WAYSTATION_PUBLIC_URL` (`http://127.0.0.1:8080`).

Start from [`.env.example`](../.env.example): copy it to `.env` and set at least
the secret. Docker Compose passes `.env` into the container with
`env_file` and may override a few infrastructure values.

## Server environment

### Core

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_ENV` | `development` | `development` skips WebSocket origin verification and allows anonymous `/metrics`; set `production` for any real deployment |
| `WAYSTATION_PUBLIC_URL` | `http://127.0.0.1:8080` | Browser-visible origin; must include scheme and host. Drives `Secure` cookies, signed attachment URLs, email links and app boot links, so it must match what users type |
| `WAYSTATION_HOST` | `127.0.0.1` | Listen address; containers use `0.0.0.0` |
| `WAYSTATION_PORT` | `8080` | Listen port inside the process |
| `WAYSTATION_DB_URL` | — **required** | PostgreSQL DSN, e.g. `postgresql://waystation:password@127.0.0.1:5432/waystation?sslmode=disable` |
| `WAYSTATION_REDIS_URL` | empty | Optional. Used for presence, rate-limit counters and short-lived cache; losing Redis loses no durable data |
| `WAYSTATION_SECRET` | — **required** | At least 32 characters. Signs access tokens and attachment URLs; the example value `change-me-to-a-random-32-char-secret` is rejected |
| `WAYSTATION_WEB_DIR` | `src/apps/client/dist` | Built web client directory (container: `/app/web`) |
| `WAYSTATION_ASSET_DIR` | `./.local-dev/assets` | Local attachment directory (container: `/data/assets`) |

Generate a secret with `openssl rand -hex 32`. Changing it invalidates already
issued access tokens (clients refresh or sign in again) and previously issued
signed attachment URLs. Refresh tokens are opaque and unaffected by the secret.

### Token lifetimes

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_ACCESS_TTL` | `15m` | Access JWT lifetime, stored in the `HttpOnly`, same-site `ws_session` cookie |
| `WAYSTATION_REFRESH_TTL` | `720h` | Refresh-token lifetime (30 days); rotation is per family with a grace window |
| `WAYSTATION_REFRESH_GRACE` | `30s` | Window in which a just-rotated token still works, so two tabs do not log each other out; `0` disables the grace window, so reuse of a rotated token is treated as replay |
| `WAYSTATION_REFRESH_RETENTION` | `720h` | Rows that expired longer ago than this are deleted (revoked rows are always kept at least the grace window); `0` disables cleanup |

### Session history and retention

PostgreSQL stores only the newest complete turns of a session plus any open
turn. Older pages are relayed from the Connector's native agent session on
demand and are never persisted. A session that stays idle long enough drops its
stored log and is re-materialized from the host the next time it is opened.

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_EVENT_RETAIN_TURNS` | `2` | Complete turns kept per session; `0` disables turn eviction |
| `WAYSTATION_EVENT_IDLE_RETENTION` | `72h` | A session with no events, opens, reads or queue activity for this long loses its log; `0` disables |
| `WAYSTATION_EVENT_GLOBAL_BYTES` | `536870912` | Total retained event-payload budget (512 MiB); exceeding it reclaims the oldest unsubscribed sessions; `0` disables |
| `WAYSTATION_EVENT_GC_TICK` | `10m` | Idle/budget GC interval (must be positive) |
| `WAYSTATION_ATTACHMENT_RETENTION` | `720h` | Unreferenced attachment bytes older than this are deleted (metadata + object); `0` disables |
| `WAYSTATION_COMMAND_RETENTION` | `720h` | Finished (succeeded/failed/expired) command rows are pruned; `0` disables |
| `WAYSTATION_QUEUE_RETENTION` | `168h` | Terminal send-queue rows older than this are pruned; `0` disables |

If a Connector is too old to advertise the history relay capability, the server
logs a warning and "load earlier" cannot page below the retained window.

### Audit retention

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_AUDIT_RETENTION` | `720h` | Audit rows older than this are pruned by the periodic cleanup (30 days); `0` disables cleanup |

Anonymous logout requests are rate-limited per IP and do not write audit rows;
authenticated logout still records `auth.logout`.

### Email

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_SMTP_URL` | empty | Empty disables email delivery. `smtp://user:pass@host:587` uses STARTTLS when the server advertises it; `smtps://user:pass@host:465` uses implicit TLS. Percent-encode `@` in the username (`user%40example.com`) |
| `WAYSTATION_EMAIL_FROM` | `waystation@example.com` | From address |
| `WAYSTATION_REQUIRE_EMAIL_VERIFICATION` | `true` when `SMTP_URL` is set, otherwise `false` | When true, a new account must consume the emailed link before it can create a Host. An empty value falls back to the SMTP-derived default; any Go boolean spelling (`true`/`false`, `1`/`0`) is accepted |

Verification links are valid for **24 hours**; resending has a **60-second**
cooldown. Without SMTP, registrations are auto-verified. The quick start writes
`WAYSTATION_REQUIRE_EMAIL_VERIFICATION=false`, so set it to `true` yourself when
you add SMTP to a publicly reachable instance.

### Registration policy

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_REGISTRATION_MODE` | `open` | `open`: anyone can sign up with email or Google. `invite`: only a server-issued registration code (Google account creation is also disabled) |
| `WAYSTATION_MAX_USERS` | `0` | Cap on active accounts; `0` is unlimited. Reaching the cap rejects new sign-ups with `registration_closed` |

Create and inspect invite codes with the server binary, in the same environment
that runs the server (it reads `WAYSTATION_DB_URL`/`WAYSTATION_SECRET` and
applies migrations):

```bash
waystation-server registration-code create --count 5 --ttl 168h --note "batch 1"
waystation-server registration-code list
```

- Codes look like `ABCD-EFGH-JKLM-NPQR`; hyphens, spaces and case are ignored
  when a user types one.
- `create` prints each code **once**; only hashes are stored, so a lost code
  cannot be recovered. `--count` accepts 1–500 (default 1), `--ttl` defaults to
  `168h` and `0` means the code never expires.
- `list` shows id, state (`unused` / `used <timestamp>`), expiry, creation time
  and note; `--limit` defaults to 100.
- Each code is single-use. API clients send it as `inviteCode` in
  `POST /api/v1/auth/register`.

For the Docker quick start:

```bash
docker compose -f deploy/compose.yml --env-file .env exec -T waystation \
  waystation-server registration-code create --count 1 --ttl 168h
```

### Google sign-in

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_GOOGLE_CLIENT_ID` | empty | Web OAuth client ID; empty disables Google sign-in |
| `WAYSTATION_GOOGLE_CLIENT_SECRET` | empty | Required together with the redirect URL when a client ID is set |
| `WAYSTATION_GOOGLE_REDIRECT_URL` | empty | Registered callback, e.g. `https://your-server.example/api/v1/auth/google/callback` |
| `WAYSTATION_GOOGLE_ISSUER` | `https://accounts.google.com` | OIDC issuer; must be an absolute `http(s)` URL. Keep the default for Google |
| `WAYSTATION_GOOGLE_DESKTOP_CLIENT_ID` | empty | Audience for the desktop app's native sign-in (an installed-app OAuth client). Empty disables only the native desktop entry; the browser flow still works. Android's optional Credential Manager path uses the Web client ID as its `serverClientId` |

The browser flow uses `state`, PKCE (`S256`) and a nonce, and requires a verified
email (`email_verified`). Android's default sign-in opens the system browser
with a PKCE challenge and returns through `waystation://oauth/callback`; the
Connect page exchanges the one-time code at `POST /api/v1/auth/app/token` and
lands on the normal boot URL. This path needs no Android OAuth client.

When a native client identifier is built in, the desktop app (and an Android
device where the native Google path succeeds) can instead obtain a Google ID
token and post it to `POST /api/v1/auth/google/native`, receiving a one-time boot
URL that sets the normal cookies inside the app window. The desktop path uses
`WAYSTATION_GOOGLE_DESKTOP_CLIENT_ID` as its audience; Android's optional
Credential Manager path uses the Web client ID as `serverClientId`. The shells'
own OAuth client identifiers (including the installed-app client secret) are
build-time client configuration in `client-config.js`, not server variables and
not secrets for the server.

### Attachments

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_ASSET_IMAGE_MAX_BYTES` | `20971520` (20 MiB) | Cap for images |
| `WAYSTATION_ASSET_MAX_BYTES` | `104857600` (100 MiB) | Cap for any other allowed type |
| `WAYSTATION_ASSET_URL_TTL` | `10m` | Lifetime of a signed content URL |
| `WAYSTATION_ASSET_ALLOWED_MIME` | `image/png,image/jpeg,image/gif,image/webp,application/pdf,text/plain,application/zip` | Allow-list; the uploaded bytes are sniffed and the detected type must be listed. Invalid or empty entries abort startup |
| `WAYSTATION_S3_ENDPOINT`, `WAYSTATION_S3_BUCKET`, `WAYSTATION_S3_ACCESS_KEY`, `WAYSTATION_S3_SECRET_KEY` | empty | Object storage is **not implemented**. Any non-empty value aborts startup instead of silently writing to local disk |

Image files use the image cap, other files the generic cap (the image cap may
not exceed it). The image cap must be positive, and `ASSET_URL_TTL` positive.

### Origins, proxy and rate limits

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_ALLOWED_ORIGINS` | empty (development: `http://localhost:5173`, `http://127.0.0.1:5173` and the Tauri origins) | Comma-separated origins for a separately hosted client. CORS matches them exactly; the realtime WebSocket allows their hosts. The web client served by the server is same-origin and needs no entry. The three Tauri origins are always allowed by CORS for the local Connect screen's native sign-in |
| `WAYSTATION_TRUST_PROXY` | `false` | When true, the rightmost validated `X-Forwarded-For` hop supplies the client IP used by rate limits and audit rows (safe when one trusted reverse proxy appends the peer address). Enable only behind a reverse proxy you control; otherwise clients keep the proxy's address |
| `WAYSTATION_RATE_LIMIT_ENABLED` | `true` | Fixed-window limits for login, registration, refresh, email verification, pairing, asset upload, WebSocket connects/commands and queue operations; Redis or in-memory |

Rate-limit highlights (per client IP or user, fixed window): login 10/min,
registration 5/10 min, refresh 60/min, logout 30/min, app OAuth token exchange 30/min, email
verification 20/min, email resend 3/10 min, pairing-code creation 5/min,
connector pairing 10/min, asset upload 30/min, WebSocket connect 30/min,
WebSocket commands 120/min per user, and queue operations 30/min per session
and 60/min per user.

The portal's login and registration form posts share the API scopes above. When
Redis is configured, each rate-limit call has a 200 ms timeout; a failure opens
a 5-second circuit breaker and uses the bounded in-memory counter instead of
stalling requests.

Push endpoint validation is enforced when a subscription is created **and**
again before every delivery: stored rows whose endpoint no longer passes the
allowlist are skipped and deleted instead of being sent.

### Logs, metrics and frames

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error`; unknown values fall back to `info`. Logs go to stdout |
| `WAYSTATION_METRICS_TOKEN` | empty | Bearer token required by `GET /metrics`. Without a token the endpoint is anonymous only when `WAYSTATION_ENV=development`; otherwise it returns 404 |
| `WAYSTATION_MAX_FRAME_BYTES` | `262144` | WebSocket read limit and outbound page budget. Raise it if very large turns fail to stream |

### Send queue

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_HOST_QUEUE` | `true` | Durable, server-owned mailbox per session. `false` removes the `queue.v2` capability, the queue routes and the dispatcher |
| `WAYSTATION_QUEUE_RETENTION` | `168h` | How long terminal rows are kept; `0` disables cleanup |

Queued rows survive restarts (dispatch leases are recovered on startup);
disabling the feature keeps existing rows but stops dispatching them. Behavior,
limits and error codes are documented in [Durable send queue](queue.md).

### Web Push

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_VAPID_PUBLIC_KEY` / `WAYSTATION_VAPID_PRIVATE_KEY` | empty | VAPID key pair for browser push. If either is unset, the server generates **ephemeral** keys at startup and warns; existing subscriptions stop working after a restart |
| `WAYSTATION_VAPID_SUBJECT` | `mailto:admin@example.com` | Subject claim sent with pushes |
| `WAYSTATION_PUSH_ALLOWED_ENDPOINT_HOSTS` | empty | Comma-separated extra host patterns appended to the built-in push-service allowlist (`fcm.googleapis.com`, `updates.push.services.mozilla.com`, `*.push.services.mozilla.com`, `web.push.apple.com`, `*.push.apple.com`, `*.notify.windows.com`). A leading `*.` matches subdomains only. Endpoints must be `https://`; IP literals, credentials and local/private names are rejected |

### Locale

The interface locale is per account (`zh` or `en`) and shared by every client.
It is not a server environment variable: a new account's default comes from an
edge-provided country header (`X-Geo-Country` or `CF-IPCountry`: `CN` → Chinese,
any other country → English), then `Accept-Language`, and finally English.

### Example: local instance on 127.0.0.1

```dotenv
WAYSTATION_ENV=production
WAYSTATION_PUBLIC_URL=http://127.0.0.1:18081
WAYSTATION_HOST=127.0.0.1
WAYSTATION_PORT=18081
WAYSTATION_SECRET=paste-the-output-of-openssl-rand-hex-32
WAYSTATION_DB_URL=postgresql://waystation:password@127.0.0.1:5432/waystation
```

Keep every other value at its default. `WAYSTATION_PUBLIC_URL` must match the
address the browser uses, or cookies, attachment URLs and email links point at
the wrong origin.

## Connector

`waystation-connector` with no subcommand (or with bare flags) runs the
Connector. Its commands:

| Command | Purpose |
| --- | --- |
| `run` (default) | Scan, stream sessions, execute commands and stay connected |
| `pair --pair-code <code>` | Pair this machine; `--force` replaces an existing pairing, `--device-name` sets the displayed name |
| `doctor [--offline]` | Check state directory, token, server reachability, harnesses, DSH Web/Bridge configuration, ACP config, watcher health, outbox age/quarantined rows (read-only checks also support a pre-quarantine index.db schema) and unsupported DSH session formats |
| `status [--online]` | Show local status; `--online` adds a read-only server check |
| `harness list` | List detected harnesses and their capabilities |
| `session list [--limit N]` | List sessions found in local agent stores |
| `service install` / `service uninstall` | systemd unit management (Linux only; `--dry-run`, `--now`, `--system`) |
| `self-uninstall [--dry-run] [--yes]` | Remove this Connector, its service and its state |
| `dsh-bridge release` | Hand the DSH Desktop bridge rendezvous back to its previous owner |

Finite commands accept `--json` for a machine-readable envelope. `--json` is not
available on the long-running `run` command.

### Flags

Flags are shared by the commands that can use them; `service install` embeds the
resolved executable, server URL, state directory and host kind in the unit.
Where noted, an environment variable is used when the flag is omitted.

| Flag | Environment | Default | Notes |
| --- | --- | --- | --- |
| `--server` | `WAYSTATION_SERVER_URL` | `http://127.0.0.1:8080` | Server URL; an explicit flag/env wins over the URL saved by pairing |
| `--token` | `WAYSTATION_CONNECTOR_TOKEN` | — | Existing Connector token |
| `--pair-code` | `WAYSTATION_PAIR_CODE` | — | One-time pairing code |
| `--state-dir` | `WAYSTATION_STATE_DIR` | `~/.waystation/connector` | `state.json`, local index, lock and outbox |
| `--codex-home` | `CODEX_HOME` | `~/.codex` | Codex session root |
| `--claude-home` | `CLAUDE_CONFIG_DIR` | `~/.claude` | Claude Code config/session root |
| `--dsh-home` | `DSH_HOME` | `~/.dsh` | DeepSeek Harness root |
| `--dsh-web-url` | `WAYSTATION_DSH_WEB_URL` | `http://127.0.0.1:3080` | Loopback DSH Web for model selection/live streaming; uses DSH 0.3's `models/catalog` namespace with the legacy `session/modelCatalog` fallback; empty disables |
| `--dsh-web-token-log` | `WAYSTATION_DSH_WEB_TOKEN_LOG` | `$DSH_HOME/web.log` | DSH Web log the Connector reads to obtain the loopback launch token |
| `--acp-config` | `WAYSTATION_ACP_CONFIG` | — | JSON file describing ACP agents |
| `--host-kind` | `WAYSTATION_HOST_KIND` | `server` on Linux, `desktop` on Windows/macOS | Host class reported to the server |
| `--workspace-root` | — | the user's home | Repeatable; bounds working directories and file access |
| `--interval` | — | `30` | Reconcile interval in seconds |
| `--mock-harness` | `WAYSTATION_MOCK_HARNESS` | `false` | Deterministic harness for development only |
| `--metrics-interval` | `WAYSTATION_METRICS_INTERVAL` | `5s` | Host resource sampling interval (clamped to 1s–1m) |
| `--metrics-disabled` | `WAYSTATION_METRICS_DISABLED` | `false` | Opt out of host monitoring |
| `--attachment-max-bytes` | `WAYSTATION_CONNECTOR_ATTACHMENT_MAX_BYTES` | `104857600` | Outbound attachment cap |
| `--attachment-image-max-bytes` | `WAYSTATION_CONNECTOR_ATTACHMENT_IMAGE_MAX_BYTES` | `20971520` | Outbound image cap |
| `--attachment-allowed-mime` | `WAYSTATION_CONNECTOR_ATTACHMENT_ALLOWED_MIME` | same list as the server | Outbound MIME allow-list |
| `--outbox-max-rows` | — | `10000` | Active pending frames kept while offline; quarantined rows are excluded and capped at 1,000, and `status`/`doctor` report them as `outboxQuarantined` |
| `--outbox-max-bytes` | `WAYSTATION_CONNECTOR_OUTBOX_MAX_BYTES` | `134217728` (128 MiB) | Pending payload budget |
| `--host-root` | `WAYSTATION_HOST_ROOT` | — | Read-only host filesystem root (e.g. `/host`) for disk monitoring in Docker |
| `--notice-max-wait` | `WAYSTATION_NOTICE_MAX_WAIT` | `0` (wait until answered) | Optional cap on how long a no-TTL approval/question notice stays open; when set, an unanswered notice expires with a reason and the harness responder is notified of the timeout |

Additional environment-only settings:

| Variable | Default | Notes |
| --- | --- | --- |
| `WAYSTATION_CONNECTOR_SELF_UNINSTALL` | `true` | `0` refuses server-initiated removal; the Host is still deleted server-side |
| `WAYSTATION_DSH_STREAMING` | `true` | Mirror DSH Web output as live assistant deltas; `0` falls back to settlement-only output |
| `WAYSTATION_CLAUDE_MODEL` | empty | Default model reported for Claude Code sessions |
| `WAYSTATION_LOG_LEVEL` | `info` | Connector log level |

### DSH Desktop bridge (optional)

The Connector can also attach a locally running DSH Desktop plugin through a
MeshCall bridge. The bridge is **off by default**; no rendezvous file is read
unless an explicit flag enables it.

| Flag | Environment | Default | Notes |
| --- | --- | --- | --- |
| `--dsh-bridge-auto` | — | `false` | Probe the local DSH Desktop vendor bridge rendezvous; only when set |
| `--dsh-bridge-own-router` | — | `false` | Host the MeshCall Router for the DSH Desktop plugin and take over its rendezvous; requires a separately installed `meshcall-router` |
| `--dsh-bridge-router-binary` | `MESHCALL_ROUTER_BINARY` | PATH lookup | `meshcall-router` executable for `--dsh-bridge-own-router` |
| `--dsh-bridge-rendezvous` | `WAYSTATION_DSH_BRIDGE_RENDEZVOUS` | empty | Explicit MeshCall rendezvous JSON, an absolute path |
| `--dsh-bridge-url` | `WAYSTATION_DSH_BRIDGE_URL` | empty | Explicit MeshCall endpoint (`ws://`, `wss://`, `unix://` or `pipe://`); cannot be combined with `--dsh-bridge-rendezvous` |
| `--dsh-bridge-token-file` | `WAYSTATION_DSH_BRIDGE_TOKEN_FILE` | empty | `0600` file containing the bridge token for `--dsh-bridge-url` |
| `--dsh-bridge-staging-dir` | `WAYSTATION_DSH_BRIDGE_STAGING_DIR` | empty | Plugin attachment staging directory for `--dsh-bridge-url` (needed for image attachments) |
| `--dsh-bridge-request-timeout` | — | `30s` | Bounded timeout for one bridge start/create RPC (at most `5m`) |

`waystation-connector dsh-bridge release` hands the DSH Desktop rendezvous back
to its previous owner. The bridge supports Stop through the protocol-2.x
`interruptSession` RPC, so the Harness advertises `interrupt` when the probed
bridge does; an accepted bridge turn stays active until the native session
settles or a 30-minute timeout expires, and a failed interrupt returns a
mapped error without clearing the pending turn. DSH Web-owned sessions persist
their ownership and fail closed when DSH Web is unavailable instead of falling
back to the CLI or bridge.

### Server URL precedence

1. `--server` or `WAYSTATION_SERVER_URL`;
2. the `serverUrl` saved in `<state-dir>/state.json` by pairing;
3. `http://127.0.0.1:8080`.

Pairing persists the URL, so a paired machine only needs
`waystation-connector run`. To move it to another server, pair again with
`--server` and `--force`. `http://` connects over `ws://`, `https://` over
`wss://`; TLS uses the system trust store.

The stored token is bound to the `serverUrl` recorded beside it in
`state.json`:

- when the server is explicit (`--server` or `WAYSTATION_SERVER_URL`, even when
  it names the built-in default), a `state.json` that contains a token but no
  `serverUrl` is refused with an origin-unknown error unless `--token` or
  `--pair-code` supplies a replacement;
- a token whose recorded `serverUrl` differs from the resolved server is refused
  rather than presented to that server;
- an unpinned run (no explicit server) may still use an origin-less legacy token
  with the built-in default, but does not rewrite `state.json` to claim an
  origin;
- pairing itself persists the explicit `serverUrl`; loading before a pairing
  attempt does not rewrite the old token's origin, and `doctor` reports
  `token_origin_mismatch` for the same conditions.

### Services

- Linux: `waystation-connector service install [--now]` writes a systemd **user**
  unit that embeds the resolved server URL and state directory; `--system` (root)
  writes a system unit. `deploy/install-connector.sh` does this for you.
- macOS: `deploy/install-connector.sh` writes a user LaunchAgent under
  `~/Library/LaunchAgents`.
- Windows: `deploy/install-connector.ps1` writes a hidden per-user startup VBS
  entry. A native Windows service is **not implemented**; use your own
  supervisor on unattended servers, or run the Docker Connector.

### Harness credentials

| Harness | To start turns |
| --- | --- |
| Codex | `codex` on `PATH` (the Connector talks to `codex app-server` for turns and approvals) |
| Claude Code | a logged-in Claude Code CLI, or `ANTHROPIC_BASE_URL` plus `ANTHROPIC_AUTH_TOKEN` or `ANTHROPIC_API_KEY` |
| DSH | `dsh` on `PATH` and `DEEPSEEK_API_KEY`, `OPENCODE_API_KEY` or `OPENCODE_GO_API_KEY`; without a key the CLI reports sessions but every turn fails, so the Connector advertises them read-only |
| ACP | the configured agent command, run with the configured `env` |

The Connector never stores these credentials; it passes its process environment
to the agent CLIs after removing every `WAYSTATION_*` control-plane variable.

### ACP configuration

`--acp-config` points at a JSON file:

```json
{
  "agents": [
    {
      "name": "my-agent",
      "displayName": "My Agent",
      "command": ["/usr/local/bin/my-agent", "--acp"],
      "cwd": "/home/me/code",
      "env": { "MY_AGENT_TOKEN": "..." },
      "enabled": true
    }
  ]
}
```

- `name` is required. For a standalone ACP agent it becomes the harness id
  (`acp-<name>`); when it maps to a native family (`claude`, `codex`, `dsh`) it
  binds that family's driver and is hidden from the public Harness list;
- `command` is an argv array and is executed without a shell;
- `cwd` must resolve inside a configured workspace root;
- `env` adds variables; loader-injection names such as `LD_PRELOAD`,
  `DYLD_INSERT_LIBRARIES` and `NODE_OPTIONS` are rejected;
- up to 32 agents; a structurally invalid file prevents the Connector from
  starting rather than silently dropping agents.

### Harness resolution and ACP drivers

The Connector resolves one public Harness per native session store. A Native
Store is the file-backed source of truth for one family (`claude` for
`~/.claude`, `codex` for `~/.codex`, `dsh` for `~/.dsh`). CLI/app-server, ACP,
and DSH Web transports are *drivers* bound to that Harness:

- an ACP agent named `claude` (or an alias such as `claude-code`) binds to the
  native Claude Harness; the same applies to `codex` and `dsh`;
- the bound ACP driver does not expose a separate Harness row, and its
  capabilities are unioned with the native driver's (so e.g. attachments or
  resume stay available even when the native driver lacks them);
- commands prefer the native driver and fall back to a bound ACP driver only
  when the native operation cannot start (never after a possible side effect);
- ACP agents whose name has no native family (for example `gemini`) remain
  standalone ACP Harnesses with their own ACP sessions.

Upgrading from an older two-Harness layout migrates existing ACP Claude rows
onto the canonical Claude session and records `session_aliases`; old session
URLs continue to resolve. The old ACP Claude Harness is disabled automatically
when the connector reports the canonical Harness snapshot. See
[Architecture](architecture.md#harness-model-native-stores-and-drivers).

## Client shells

The desktop and Android shells are built from the same web client. Their Google
client identifiers are compiled into `client-config.js` at build time from
`WAYSTATION_GOOGLE_ANDROID_CLIENT_ID`, `WAYSTATION_GOOGLE_DESKTOP_CLIENT_ID` and
`WAYSTATION_GOOGLE_DESKTOP_CLIENT_SECRET`; empty values make a build fall back to
the server's browser Google flow. The desktop client secret belongs to an
installed-app OAuth client (not confidential) and is never committed.

The first-run server URL is also build-time configuration
(`WAYSTATION_DEFAULT_SERVER_URL`, default `https://aw.wkcaeser.top`). Official
packages point at the hosted instance; a fork sets the variable to its own
server, and the value is never a secret. Users can override it at any time on
the Connect screen (**Change server**), and the choice is stored in the
WebView's local storage. The Android build rejects cleartext traffic by default
except for `localhost`/`127.0.0.1` servers and the app-local `tauri.localhost`
asset origin (not `::1` or other loopback aliases); the Connect screen accepts
`http://` only for `localhost`/`127.0.0.1` and requires `https://` for every
other server (bare LAN hosts default to https). See
[Desktop app](desktop.md) and [Android app](android.md).

## While the agent is busy

The composer can either queue the next message for a new turn or steer it into
the running turn. The default is **queue**, stored durably by the server. Change
it in the client's Settings under **Send behavior while busy**. Steering is
delivered through the harness's native path where supported (Codex and DSH);
harnesses without it fall back to queue.

## Pairing and registration errors

| Code | Meaning |
| --- | --- |
| `email_verification_required` | The account must verify its email before minting a pairing code |
| `invalid_pairing_code` | Pairing code is invalid, expired or already used; mint a new one |
| `registration_invite_required` | Instance is invite-only and no code was supplied |
| `registration_code_invalid` | Invite code is invalid, expired or already used |
| `registration_closed` | `WAYSTATION_MAX_USERS` has been reached |
