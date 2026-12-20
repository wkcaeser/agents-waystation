# Agents Waystation documentation

English | [简体中文](README.zh-CN.md)

Agents Waystation is a self-hosted control plane for coding agents. A Go server
owns accounts, sessions and conversation history in PostgreSQL; a Connector
process on each machine you own runs Codex CLI, Claude Code, DeepSeek Harness
(DSH) or ACP agents; the web client is served by the server at its origin root,
with optional desktop and Android shells.

**Status: 0.1.1 preview, protocol v2.** Interfaces and deployment details can
still change, and the source tree is the authoritative reference when a document
drifts.

The [0.1.1 release notes](releases/v0.1.1.md) describe the current release; the
[changelog](CHANGELOG.md) records released and unreleased changes. The root
[README](../README.md) and [README.en.md](../README.en.md) are concise quick
starts. This directory is the long-form reference set, grouped below by the
task you are trying to finish.

## What the preview currently implements

- **Clients and distribution.** The server serves the web client at its origin
  root. Windows/macOS desktop shells bundle a Connector sidecar; the Android
  shell has no sidecar and loads the server's web client. Official packages
  default to the hosted instance at <https://aw.wkcaeser.top> and can be
  repointed on the Connect screen. Android Google sign-in returns to the app
  through a PKCE deep link (`waystation://oauth/callback`), and Android file
  downloads use the system save-as picker. An early Android OAuth callback is
  persisted with a 10-minute pending TTL, a bounded set of up to 8 SHA-256
  consumed fingerprints kept for 24 hours, a per-handoff delivery token with a
  2-second watchdog and 1.5-second probe fallback,
  exact `http://tauri.localhost/connect.html` (port 80) or
  `tauri://localhost/connect.html` matching, and clears only after the page
  confirms `ok`/`reload`. Every OAuth callback (valid, invalid or cancelled)
  supersedes a previous callback/exchange and pending navigation; register,
  Google and login async chains re-check the navigation sequence after every
  await, and native Google sign-in is single-flight across `remember_server`,
  `sign_in` and token exchange with the browser fallback used only for the
  current attempt.
- **Security and audit.** Access tokens stop working when their device is
  revoked, and a v2 realtime socket is bound to the device claimed by its
  access token or ticket (a differing client device id is ignored and the
  credential device is authoritative; a missing claimed device is rejected; a
  ticket is a single-use 60-second handoff whose expiry is checked only when
  consumed at WebSocket authentication and does not close the established
  socket; ticket issuance validates or creates the supplied viewer device or
   derives the access-token device; idle
  sockets revalidate at `min(30s, access-token expiry)`, with
  transient store errors keeping the socket open). The portal's
  login/registration forms share the API rate limits;
  Connector WebSockets accept only an Authorization bearer token; push
  endpoints must be https on an allowlisted push-service host. The Server
  records best-effort, user-scoped audit events (pruned by
  `WAYSTATION_AUDIT_RETENTION`; no admin-wide view, and failed-login rows are
  not listable). The desktop content WebView
  is navigation-guarded and its remote Tauri capability is the scoped
  `opener:allow-open-url` grant plus only the notification permission
  check/request/notify commands needed by Tauri's injected Notification shim;
  committed disallowed navigations are replaced with the local Connect page,
  though a request can begin or briefly commit before replacement (wry does
  not expose every redirect, notably POST 307/308), so the guard is defense in
  depth and the ACL is the boundary. Android disables cleartext except for
  `localhost`/`127.0.0.1` (not `::1`) and its app-local `tauri.localhost`
  asset origin.
- **Web client.** It embeds vendored DeepSeek Harness Web `0.3.0-rc.3` (28
  browser packages plus the single Vite shell) under `src/apps/client/vendor/dsh`.
  `scripts/vendor-dsh.mjs` re-mirrors that tree, applies the recorded patches
  and writes `vendor/dsh/INTEGRITY.json`; every build verifies that manifest
  offline, and the production build fails when the first-screen gzip total
  exceeds 2 MB unless `--allow-budget-overrun` is passed.
  `scripts/aw-boot-audit.mjs` checks a built client's boot entries and mounts.
  The entry module `aw-services.client.ts` composes focused modules under
  `src/apps/client/src/aw-services/`, and slot registration prefers the stock
  lifecycle with a bounded watchdog, teardown and separate reporting of a late
  registration failure. The client provides browser
  push settings in the account dialog, session search over REST, `/s/<id>` URL
  sync with alias canonicalization, keyboard-accessible dialogs and rows, and
  auth/protocol handling where only a confirmed rejection is terminal: transient
  refresh/probe failures stay unverified (`auth_unverified`) and retry, auth
  probes and refresh time out after 8 seconds each, connect preparation has one
  20-second deadline, recovery verification (`ensureAuth` + `me`) has one
  8-second deadline, and failed initial connects retry from 1 to 30 seconds.
  A failed recovery reconnect or socket connect timeout closes the stale
  socket and arms transient backoff.
  One refresh POST per 401 cycle is reused for 1 second; a concurrent connect
  joining a transient recovery returns retryable `reconnect_pending` unless
  explicitly retried (user-initiated session creation passes `retryNow`). Boot
  auth/script loading after 15/20 seconds show the retry panel. `aw.services`
  owns socket wake while `aw-v2-sessions` only refreshes the REST catalog: a
  hidden initial tab seeds its hidden timestamp, a short hide leaves a healthy
  socket alone, a
  hide of at least 60 seconds may force a replace, `online` wakes only an
  offline socket, and bfcache `pageshow` restores force a wake. Route sync
  counts only gestures on session/workspace controls inside the sidebar
  container within its 2-second intent window, and the fold reparents streamed
  delta messages to their settlement turn (adopting split `part0` only while
  the provisional stream id is unsettled, giving `part1` its own part, and
  dropping emptied implicit scaffolding turns). A pending deep link is superseded
  only by that user gesture (a user-started draft clears `/s/<id>`). AW adapts the DSH 0.3 session contract
  (history loading and deferred `consumeOlder`, retain facets, pending-submission
  attachments, `remote.$stream`/`sessionStatus`, `toolResults`, session events
  and Cordis 4.2 session scope) and keeps its own searchable model picker, with
  provider groups and a bottom sheet on phones. Codex choices come from the
  selected Host's local CLI. AW brands the sidebar and new-session hero through
  stock slots; a guarded chat build overlay supplies the AW glyph during
  active reasoning while retaining the stock status and timer. See the
  [feature inventory](DSH_WEB_FEATURES.md).
- **Files and links.** Markdown file links (`fileMention`/`fileLink` buttons and
  `dsh-resource://file/...` resources) open AW's preview panel backed by
  `/api/file`: text or images, relative paths resolved from the session working
  directory, line targeting, Download, and mobile-responsive width. Host file
  downloads stream through `/api/file` and the Connector; Android uses its
  save-as picker. External http(s) links open a new browser tab/window in the
  web client and, on desktop and Android, go through the Tauri opener plugin's
  `open_url` command to the system default browser (remote capability scoped to
  the `opener:allow-open-url` grant for `http://`/`https://` plus the injected
  Notification shim's permission/notify commands). Both shells restrict
  top-level navigation to the configured/authorized server origin and local
  pages and replace a committed disallowed page with the local Connect page;
  wry may begin or briefly commit some redirects (notably POST 307/308) before
  replacement, so the guard is defense in depth. Android requires HTTPS for
  every server except `localhost`/`127.0.0.1` (no `::1` or other loopback
  aliases), which may use `http://` for local testing.
- **DSH bridge.** `turn/start` and `turn/end` are explicit turn boundaries;
  failed turns retain their error (for example `429 RATE_LIMIT`), and synthetic
  or continuation turns without a human user message start their own turn. The
  Server re-materializes a window that receives events after a closed turn's
  `turn/end`, and the Connector keeps fresh item ordinals while carrying over
  old revisions during a DSH cache rebuild.
- **Build and checks.** `make check` covers repository checks, the vendored DSH
  integrity manifest, the 2 MB first-screen budget gate, version and protocol
  drift, Go tests/vet and TypeScript tests; `make test-race` runs the Go race
  suite. Public CI also runs the race, boot-audit and vendor-replay jobs, while
  the full Playwright suite is manual on the self-hosted `waystation-e2e`
  runner. See [Development](development.md).

## Start here

| I want to… | Read |
| --- | --- |
| Try the product without installing anything | [Hosted instance](https://aw.wkcaeser.top) (best-effort preview) — then [Getting started](getting-started.md) |
| Install and run a server in a few minutes | [Getting started](getting-started.md) |
| Pair a machine and run an agent on it | [Getting started](getting-started.md) |
| Build or use the desktop app | [Desktop app](desktop.md) |
| Build or use the Android app | [Android app](android.md) |
| Find downloads and upgrade instructions | [0.1.1 release notes](releases/v0.1.1.md) |

## Run and operate

| I want to… | Read |
| --- | --- |
| Look up a server variable or Connector flag | [Configuration](configuration.md) |
| Run it in production, back it up, upgrade it, put a proxy in front | [Operations](operations.md) |
| Review the security model or harden a deployment | [Security](security.md) |
| Understand queued messages and steering | [Durable send queue](queue.md) |
| Watch host CPU, memory, processes and Docker | [Host monitoring](monitoring.md) |
| Preview or download a file from a connected host | [Host files](files.md) |

## Understand and extend

| I want to… | Read |
| --- | --- |
| See the current project by feature, components, protocols, and storage | [Project feature architecture](architecture.md#current-feature-map) |
| Build an integration against REST or the realtime protocol | [API](api.md) |
| Build from source, run tests, contribute | [Development](development.md) |
| Understand the embedded DSH Web architecture, modifications and client features | [Embedded DSH Web feature inventory](DSH_WEB_FEATURES.md) |
| Validate a DSH Web upgrade feature by feature | [DSH Web upgrade checklist](DSH_WEB_UPGRADE_CHECKLIST.md) |
| Re-mirror or patch the vendored DSH Web client | [Vendored DSH Web client](../src/apps/client/vendor/dsh/README.md) |
| See released and unreleased changes over time | [Changelog](CHANGELOG.md) |

## Deployment shapes

| Shape | Use it for | Start with |
| --- | --- | --- |
| Docker Compose quick start | A first instance on one machine, evaluation, small teams | [Getting started](getting-started.md) |
| Production Docker Compose | A long-lived single-host deployment with its own PostgreSQL/Redis, optional in-stack Connector and a reverse proxy | [Operations](operations.md#production-docker-compose) |
| Native binaries + systemd | Existing service-management setups and advanced operators | [Operations](operations.md#native-systemd) |

Every shape runs **one server instance** against one PostgreSQL database. There
is no cluster mode: see [Operations](operations.md#single-instance).

## Scope and expectations for this preview

- Self-hosted and single-tenant: the operator is trusted, and there is no admin
  role in the product. Operator-only actions are environment variables and
  server CLI commands.
- The web client is Chinese-first (zh-CN) with an English locale available.
  The project architecture, client feature inventory, upgrade checklist, and
  Change Log are maintained in both languages.
- Desktop installers are unsigned. The Android APK produced by CI is signed
  with the repository's shared preview (debug) keystore; it is for
  preview/testing only, not a production-signed release. There is no iOS build.
- The server serves the web client at its origin, so server/web updates need no
  client reinstall. The desktop package bundles a Connector sidecar and needs
  reinstalling only when that sidecar or the native shell changes; the Android
  shell has no sidecar and loads the server's web client.
- The browser client ships the vendored DSH Web `0.3.0-rc.3` tree; it does not
  read the locally installed DSH. Rebuild or re-mirror the client as described
  in [Development](development.md).
- Attachments use local disk only; object storage is not implemented.
- One server process per deployment; realtime state, hand-off codes and push
  delivery are in-process.
- The audit log lives in PostgreSQL and is included in database backups; it has
  no export job, rows older than `WAYSTATION_AUDIT_RETENTION` are pruned,
  failed-login rows are not visible through the API,
  and session search covers metadata only, not transcript content.

## Project policies

- Security reports and supported versions: [SECURITY.md](../SECURITY.md).
- Contribution workflow and code of conduct: [CONTRIBUTING.md](../CONTRIBUTING.md).
- License: [MIT](../LICENSE); third-party notices:
  [THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md).
