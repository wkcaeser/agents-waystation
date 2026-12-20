# Agents Waystation

**Run coding agents on the machines that own your code — and review, approve, and steer them from anywhere.**

[![CI](https://github.com/wkcaeser/agents-waystation/actions/workflows/ci.yml/badge.svg)](https://github.com/wkcaeser/agents-waystation/actions/workflows/ci.yml)
[![Release: v0.1.1](https://img.shields.io/badge/release-v0.1.1-blue.svg)](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.1)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

[简体中文](README.md) | [English](README.en.md)

**Version:** `0.1.1` preview (protocol v2) · **Download:** [Windows installer](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.1/waystation-0.1.1-x64-windows-setup.exe) ·
[Android APK](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.1/waystation-0.1.1-arm64-android.apk) ·
[Server / Connector and checksums](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.1). The client packages default to the hosted instance.

![Agents Waystation conversation view](docs/images/web-session.png)

*The web client: live tool calls, file previews, model selection, and the native Codex session staying on the working machine.*

Agents Waystation is a self-hosted control plane for coding agents. Codex CLI,
Claude Code, DeepSeek Harness (DSH), and ACP agents keep running where the
repository, credentials, and toolchain already live. The server relays commands
and mirrors conversation history; it never runs an agent in the cloud.

> **Try the hosted instance:** [https://aw.wkcaeser.top](https://aw.wkcaeser.top)
> — open registration with email verification. The desktop and Android packages
> ship pointed at this server, so a fresh download can sign in immediately.
> **Change server** points an app at your own deployment; self-hosting remains
> the recommended path for private code.

## Why

A coding agent is only as useful as the environment it can touch. Moving it to a
cloud sandbox means copying code, secrets, and toolchains somewhere else.

Waystation takes the opposite path:

- **Execution stays on your machines.** The server is a relay and control plane,
  not an agent runtime.
- **Native sessions stay authoritative.** The Connector reads each harness's own
  session store and mirrors it on demand; the server never invents a second
  history.
- **One Harness per native session store.** The Claude Code, Codex, and DSH
  session files are the source of truth; CLI, ACP, and Web transports are
  execution drivers bound to that one Harness. Capabilities are the union of
  the available drivers, commands route by capability/session state with safe
  pre-delivery fallback, and only an ACP agent with no native file-backed store
  is exposed as its own ACP Harness.
- **Access comes from anywhere.** One account, one session list, and one approval
  flow across every paired machine and every device you sign in from.

## Features

- **One account, every machine.** Pair as many Hosts as you need and see every
  session in one list, regardless of which harness produced it.
- **Session search and audit log.** The server lists sessions with keyset
  pagination and searches titles, working directories, native session ids and
  harness/host metadata (never transcripts; archived sessions are excluded).
  User actions are recorded in a user-scoped audit log; rows older than
  `WAYSTATION_AUDIT_RETENTION` are pruned.
- **Cross-host workspaces.** Sessions are grouped by their canonical working
  directory, so the same directory reported by different harnesses stays in
  one workspace. Workspace titles name the reporting host, and list every host
  when a path is shared, so identically named directories stay distinct.
- **Live conversations with tool calls.** Stream assistant output, reasoning, and
  tool calls; older history is loaded from the native session when you scroll
  back. The client adaptation layer connects DSH 0.3 history, pending
  attachments, live status, and tool results.
- **Approvals and interrupts.** Answer permission prompts and stop a running turn
  from any device. Codex and Claude Code expose approval flows; DSH can answer
  questions and approval requests when the DSH Web remote-event bridge is configured.
- **Queued follow-ups and steering.** Keep typing while a turn runs. Every harness
  can queue through the server; Codex and DSH sessions can also be steered.
  Steering affordances follow the session's capability, while Stop/cancel stays
  available for every running session; failed queue rows show their reason and a
  Retry action.
- **Model and permission selection.** The Connector reads the live Codex model
  catalog from the selected Host's local CLI, including the Host's defaults and
  each model's supported reasoning efforts. The searchable model picker groups
  models by provider when available and uses a bottom sheet on phones. Switch
  models or permission modes without leaving the conversation when the harness
  supports it.
- **Files, previews, and downloads.** Add images and files to a prompt. Clicking
  a Markdown file link — including DSH 0.3 `fileMention`/`fileLink` buttons and
  `dsh-resource://file/...` resources — opens AW's own preview panel, which
  reads text or images through the authenticated `/api/file` endpoint, resolves
  relative paths against the active session's working directory, supports line
  targeting and **Download**, and adapts its width on mobile. Host file
  downloads still stream through `/api/file` and the Connector; Android uses the
  system **save as** picker. Access is bounded by the Connector's workspace
  roots.
- **How external links open.** External http(s) links are handed to the system
  browser: the **web client** opens them in a new browser tab/window; in the
  **desktop and Android shells** the remote client calls the Tauri opener
  plugin's `open_url` command. The remote capability's opener grant covers only
  `http://`/`https://` URL opening. `index.html` intercepts external anchor
  clicks and `window.open` to route them; same-origin links stay inside the
  app. The shells' top-level navigation guard also checks committed page loads
  and replaces a disallowed page with the local Connect page; platform webviews
  do not expose every redirect before commit (for example POST 307/308), so a
  disallowed request may begin or briefly commit before replacement. The guard
  is defense in depth; the remote capability ACL remains the boundary.
- **Host monitoring.** CPU, memory, load, disks, network, NVIDIA GPUs, Ascend
  NPUs, and DCU accelerators, plus on-demand processes and read-only Docker.
- **Accounts that fit the deployment.** Email/password and Google sign-in, open
  or invite-only registration, and an active-user cap. Android Google sign-in
  runs in the system browser and returns through a PKCE deep link
  (`waystation://oauth/callback`). Access tokens and realtime tickets are bound
  to a device and stop working when it is revoked; a ticket is a single-use
  60-second handoff whose expiry is checked when consumed at WebSocket
  authentication and does not close the established socket. Ticket issuance
  validates or creates the supplied viewer device (rejecting another account's
  or revoked device). The web client distinguishes a confirmed auth rejection
  from a transient network/5xx failure, keeping the session and retrying in the
  latter case.
- **Web push.** Optional browser push notifications for subscribed devices when
  something needs your attention, enabled or disabled from the account settings
  dialog.
- **Web, desktop, and Android clients.** The server serves the React web client
  from the same origin; Windows/macOS desktop shells bundle a Connector sidecar;
  Android is a viewer/controller with no sidecar that loads the server's web
  client.
- **DeepSeek Harness Web 0.3.0-rc.3 client integration.** The web client embeds
  vendored DSH Web `0.3.0-rc.3` (28 browser packages plus the single Vite shell)
  and keeps AW's own session transport, model/Harness picker, and branding
  slots. `scripts/vendor-dsh.mjs` re-mirrors the tree, applies patches under
  `src/apps/client/vendor/dsh/patches/` and writes the `vendor/dsh/INTEGRITY.json`
  manifest; every build verifies that manifest offline, and a production build
  fails when the first-screen gzip total exceeds 2 MB unless
  `--allow-budget-overrun` is passed. `scripts/aw-boot-audit.mjs` checks a built
  client's boot entries and mounts.

| Harness | Approvals | Mid-turn steer | Queue |
| --- | --- | --- | --- |
| Codex CLI | Yes | Yes | Yes |
| Claude Code | Yes | — | Yes |
| DeepSeek Harness (DSH) | Yes (with DSH Web bridge) | Yes | Yes |
| Standalone ACP agents (no native file-backed Harness) | When the agent advertises permission requests | — | Yes |

> An ACP driver whose configured name maps to a native family (for example
> Claude Code ACP) is folded into Claude Code / Codex / DeepSeek Harness and its
> capabilities become part of the same Harness; it is not a separate picker
> entry. “ACP” in the table above means an ACP agent without a native file store.

## Clients

The web client is always served by your own server at the same origin, so every
URL is naturally same-origin. It embeds the vendored DeepSeek Harness Web
`0.3.0-rc.3` client (28 browser packages plus the single Vite shell) under
Waystation's sessions, hosts, account, and picker surfaces. Windows/macOS
desktop shells bundle a Connector sidecar; the Android shell has no sidecar and,
after sign-in, loads the same server-provided web client.

> **Updating clients.** The server serves the web client at its own origin, so a
> server update only needs a refresh or app restart; no client reinstall is
> needed. The Android shell has no Connector and does not need a new APK for
> server-side updates; it loads the server's web client. The desktop package
> bundles a Connector sidecar; reinstall it only when that sidecar or the native
> shell changes. Remote external links require a current shell package that
> includes the opener plugin and its remote capability.

The web client also exposes the browser push enable/disable control in the
account settings dialog, synchronizes the active session with `/s/<id>`, offers
session search, makes dialogs and file/host rows keyboard operable, and stops
reconnecting (and redirects to login when needed) on fatal auth or protocol
errors. A short hidden period does not reset a healthy connection; hiding for
60 seconds or more may force a reconnect, and bfcache restores are handled
separately; an `online` event wakes only an offline socket. A pending deep link
is superseded only by a real user gesture on a session/workspace control inside
the sidebar container. Auth
probes and refresh time out after 8 seconds each, recovery verification
(`ensureAuth` + `me`) has one 8-second deadline, connect preparation has one
20-second deadline, and failed initial connects retry from 1 to 30 seconds; a
failed recovery reconnect or socket connect timeout closes the stale socket and
arms transient backoff. One
refresh POST per 401 cycle is reused for 1 second; a concurrent connect joining
a transient recovery returns retryable `reconnect_pending` unless explicitly
retried (user-initiated session creation passes `retryNow`). Route gestures only
count on session/workspace controls inside the sidebar container, and a hidden
initial tab seeds its hidden timestamp. Boot auth after 15 seconds and script
loading after 20 seconds show the
retry panel; the Connect screen's automatic resume returns to the credentials
form after 12 seconds.
On desktop, changing the server stops the bundled Connector; auto-start
requires the content WebView to be on the configured server, a stored token is
reused only when the shell's pairing record names the same server, and
reconnecting or re-pairing after a server change is an explicit action.
Exit-time server persistence requires a configured server URL and rejects
login/API/auth/asset/service-worker/local pages. Every OAuth callback (valid,
invalid or cancelled) supersedes a previous
callback/exchange and pending navigation; register/Google/login async chains
re-check the navigation sequence after every await; native Google sign-in is
single-flight across remember_server/sign_in/token exchange with the browser
fallback used only for the current attempt.

### File preview and downloads

Clicking a file link in session Markdown — DSH 0.3 `fileMention`/`fileLink`
buttons or a `dsh-resource://file/...` resource — opens AW's own preview panel
(AW does not include the stock document-preview sidebar tab). The panel reads
through the authenticated `/api/file` endpoint: text and images preview
directly, relative paths resolve against the active session's working directory,
a requested line number is positioned, and **Download** is available; on narrow
screens and phones the panel width adapts. Other file types direct the user to
Download.

Host file downloads still flow through `/api/file` and stream from the Connector
in chunks, bounded by the Connector's workspace roots. Android uses the system
**save as** picker to choose a destination and reports progress and completion.

### Opening external links

The client routes clicked `a[href]` elements and `window.open` calls (see
`index.html`):

- **Web client:** external http(s) links open in a new browser tab or window.
- **Desktop and Android:** the remote client calls the Tauri opener plugin's
  `open_url` command to open the link in the system default browser. The remote
  capability's opener grant covers only
  `http://`/`https://` URL opening; the local Connect screen still uses the
  `open_external` app command. The top-level navigation guard checks committed
  page loads and replaces a disallowed page, but platform webviews may begin or
  briefly commit some redirects (for example POST 307/308) before replacement;
  the guard is defense in depth and the remote capability ACL is the boundary.
- **Same-origin links:** stay inside the app; non-http(s) links are not touched
  by this routing.

### Android sign-in and downloads

Android Google sign-in runs in the system browser and returns through a PKCE
deep link (`waystation://oauth/callback`); downloads use the system **save as**
picker. Official packages point at the hosted instance by default, and the
Connect screen (below) accepts any other server address.

Android builds disable cleartext traffic by default: the platform policy allows
`http://` only for `localhost`/`127.0.0.1` servers and the app-local
`tauri.localhost` asset origin (bundled pages). The Connect screen accepts
`http://` only for `localhost`/`127.0.0.1` (not `::1` or other loopback aliases),
and a bare LAN hostname is completed to `https://`. Deployments
that used plain LAN `http://` must move to TLS or a tunnel; for local
development use `http://127.0.0.1:8080` (the phone/emulator itself) or an HTTPS
tunnel.

![Web client: new session](docs/images/web-overview.png)

*The desktop browser experience: Hosts and Workspaces on the left, the composer and harness picker in the center.*

![Mobile web session](docs/images/web-mobile-session.png)

*The same session on a phone; the layout adapts to a narrow screen without a separate mobile app.*

![Connect screen](docs/images/connect-desktop.png)

*The first-run Connect screen rendered by the desktop and Android shells. Official packages pre-fill the hosted instance; enter any other server URL. Only `localhost`/`127.0.0.1` may use `http://` (not `::1`); LAN and public origins must use HTTPS in both shells.*

> **Preview packaging.** Desktop installers are unsigned, and the CI Android APK
> is signed with the repository's shared preview (debug) keystore. It is for
> preview/testing only. A fresh install defaults to the hosted instance and can
> be repointed with **Change server**. Install only from a source you trust, and
> expect warnings.

## Quick Start

### Use the hosted instance (fastest)

Open [https://aw.wkcaeser.top](https://aw.wkcaeser.top), register an account
(email verification; Google sign-in when configured), then use **Hosts → +
Connect** to pair a machine. The desktop and Android packages already point at
this server. It is a best-effort preview with no availability or data-retention
guarantee — self-host for private repositories or long-lived use.

### Self-host with Docker Compose (recommended for real use)

You need Docker with Compose v2 and a free local port (default `8080`).

```bash
git clone https://github.com/wkcaeser/agents-waystation.git
cd agents-waystation
./deploy/quickstart.sh
```

The script creates a local `.env` with a random secret, builds the image, starts
PostgreSQL, Redis, and Waystation, and waits for `http://127.0.0.1:8080/readyz`.

1. Open [http://127.0.0.1:8080](http://127.0.0.1:8080) and register the first
   account. With no SMTP configured, the account is verified automatically.
2. Open **Hosts** and click **+ Connect**. A one-time pairing code is shown; it
   is 8 characters and expires after 10 minutes.
3. On the machine that has your code and agents, run the Connector installer
   from a checkout:

Linux/macOS:

```bash
./deploy/install-connector.sh \
  --server http://127.0.0.1:8080 \
  --pair-code <code>
```

Windows (PowerShell):

```powershell
.\deploy\install-connector.ps1 -Server http://127.0.0.1:8080 -PairCode <code>
```

The installer reuses a local binary, builds from source, or downloads the release
asset. It pairs the machine, saves the URL in `~/.waystation/connector`, and
installs a systemd user unit, LaunchAgent, or Windows startup entry. For a remote
machine, use the server's reachable URL; for production, see
[Docker production](docs/operations.md#production-docker-compose).

### Native development

Requirements: **Go 1.27.3**, **Node.js 22+**, **pnpm 10**, and Docker for the
development PostgreSQL and Redis.

```bash
cp .env.example .env   # set WAYSTATION_SECRET to a random 32+ character value
make db-up             # PostgreSQL on :55432, Redis on :56379
make build             # server, connector, and web client
make dev-server        # terminal 1
make dev-connector     # terminal 2
```

There is no separate Vite dev-server step. The server serves the built client
from `src/apps/client/dist` at the origin root, and `make build` runs
`make build-client` (`pnpm --filter @waystation/client build`) for you. The
embedded DSH Web `0.3.0-rc.3` sources live under
`src/apps/client/vendor/dsh`; `node scripts/vendor-dsh.mjs` re-mirrors the tree
and applies the recorded patches, and `node scripts/aw-boot-audit.mjs` audits a
built client's boot entries. See [Development](docs/development.md).

## How it fits together

- **Server** (`src/services/server`) is the Go control plane: REST API, WTP v2
  realtime protocol, accounts and pairing, session event mirroring, and
  attachments. PostgreSQL is the durable source of truth; Redis is optional.
- **Connector** (`src/services/connector`) runs on each working machine, scans
  the native stores of Codex, Claude Code, DSH, and ACP agents, and executes
  commands on demand. It dials out to the Server and opens no inbound port. For
  DSH, the DSH Web bridge, when available, supplies the model catalog, live
  stream, approvals and questions, and steering; `turn/start` and `turn/end` are
  explicit turn boundaries, failed turns keep their error (for example
  `429 RATE_LIMIT`), and synthetic or continuation turns with no human user
  message start their own turn. When events arrive after a closed turn's
  `turn/end`, the Server re-materializes the window from the native session;
  during a DSH cache rebuild the Connector keeps fresh ordinals and carries over
  only old revisions.
- **Web client** (`src/apps/client`) is the React/TypeScript UI served by the
  Server at the origin root; the desktop and Android shells reuse it.
  `aw.services` adapts to the DSH 0.3 session contract: history loading with
  deferred `consumeOlder`, retain facets and connection counts, pending
  submission attachments, `remote.$stream`/`sessionStatus`, `toolResults`,
  session events, and Cordis 4.2 session scope; AW keeps its own model/Harness
  picker. `aw-services.client.ts` is a small entry module; the services live in
  focused modules under `src/apps/client/src/aw-services/`.
  `node scripts/vendor-dsh.mjs` mirrors the vendored tree and applies the
  patches under `src/apps/client/vendor/dsh/patches/`; builds verify
  `vendor/dsh/INTEGRITY.json` offline, the first-screen gzip budget is 2 MB
  (production overruns fail), and `scripts/aw-boot-audit.mjs` checks entry
  activation, boot errors, mounted slots, and root UI rendering.

See [Architecture](docs/architecture.md) for the component diagram, protocol,
and data model; [Configuration](docs/configuration.md) for server variables and
Connector flags; and [API](docs/api.md) for the realtime and REST surfaces.

## Requirements and status

**Agents Waystation 0.1.1 is a preview using protocol v2.** Interfaces and
schemas may change. The server, web client, and Linux/macOS Connector are the
supported path.

| Area | Status |
| --- | --- |
| Server + web client | Works. PostgreSQL is required; Redis is optional. |
| Linux / macOS Connector | Works, including the systemd unit and LaunchAgent installers. |
| Windows Connector | Preview. Runs from a per-user startup entry; a native Windows service is not implemented. |
| Desktop app | Windows/macOS preview with a bundled Connector sidecar. Installers are **unsigned**. |
| Android app | Arm64 preview APK from CI is signed with the shared **preview (debug) keystore**. It is a viewer/controller with no sidecar and loads the server's web client. |
| Hosted instance | [aw.wkcaeser.top](https://aw.wkcaeser.top) — best-effort preview, open registration; use it to try the product, self-host for anything private. |
| iOS | Not supported. |
| Scaling | Single server instance; multi-replica deployment is not supported. |
| Language | The UI is Chinese-first with an English locale available (coverage still improving); the README is bilingual and the detailed guides are English. |

## Documentation

The complete documentation index is [docs/README.md](docs/README.md). Common
entry points, grouped by task:

**Get started**

- [Getting started](docs/getting-started.md) — Docker, first user, Connector, clients.
- [0.1.1 release notes](docs/releases/v0.1.1.md) — full current behavior and upgrade notes.

**Run and operate**

- [Configuration](docs/configuration.md) — server environment and Connector flags.
- [Operations](docs/operations.md) — backup, upgrade, reverse proxy, and systemd.
- [Security](docs/security.md) — trust model and hardening.
- [Host monitoring](docs/monitoring.md) — resource metrics, processes, and Docker.
- [Files and attachments](docs/files.md) — host file previews and downloads, session files, and Android saving.
- [Durable send queue](docs/queue.md) — queued follow-ups and dispatch.

**Reference and development**

- [Architecture](docs/architecture.md) — components, protocols, and data model.
- [API](docs/api.md) — REST endpoints and WTP v2 overview.
- [Desktop](docs/desktop.md) — Windows/macOS app, sidecar, and signing status.
- [Android](docs/android.md) — APK build, Connect screen, and limitations.
- [Development](docs/development.md) — build, tests, version policy, and DSH Web vendoring.
- [Vendored DSH Web client](src/apps/client/vendor/dsh/README.md) — vendor layout, patch policy, and re-mirror steps.

## Contributing

Read [CONTRIBUTING.md](CONTRIBUTING.md) and [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md)
first. Report security issues through [SECURITY.md](SECURITY.md), not publicly.

- Run `make check` before pushing: repository checks, vendor integrity, the
  first-screen budget gate, version and protocol checks, Go tests and vet, and
  TypeScript type checks plus client unit tests. `make test-race` runs the Go
  race suite. The full `e2e/v2` suite needs the isolated stack and runs through
  the manual `e2e.yml` workflow on the self-hosted `waystation-e2e` runner or
  locally; public CI also runs desktop/phone boot audits and the vendor replay
  job. `scripts/e2e-stack.sh` defaults to mock steering and 15-second slow
  turns, and a non-default development database container can be named with
  `E2E_DB_CONTAINER`. See [Development](docs/development.md) for commands and
  the isolated stack.
- Use [Conventional Commits](https://www.conventionalcommits.org/) (`feat:`,
  `fix:`, `docs:`, `refactor:`).
- Keep pull requests focused. One concern per PR is easier to review and revert.
- In the PR description, say **what you verified and what you did not** — real
  harnesses and platforms you could not test are useful information.
- Use the [pull request template](.github/pull_request_template.md) and add a DCO
  sign-off (`git commit -s`) if you want; it is welcome but not required.

## License

MIT — see [LICENSE](LICENSE). Third-party notices are in
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

## Project status and roadmap

This is an early public preview; no dates are promised. Near-term work:

- signed desktop installers and a properly signed Android release;
- a Windows service wrapper for the Connector;
- broader device and platform testing for the shells;
- more harness coverage and clearer capability reporting;
- operational polish for upgrades, storage, and multi-user deployments.

The roadmap follows real usage. If something is missing for your setup, open an
issue with the workflow you are trying to run.
