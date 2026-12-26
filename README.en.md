# Agents Waystation

**Run coding agents on the machines that own your code — and review, approve, and steer them from anywhere.**

[![CI](https://github.com/wkcaeser/agents-waystation/actions/workflows/ci.yml/badge.svg)](https://github.com/wkcaeser/agents-waystation/actions/workflows/ci.yml)
[![Release: v0.1.3](https://img.shields.io/badge/release-v0.1.3-blue.svg)](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.3)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

[简体中文](README.md) | [English](README.en.md)

**Version:** `0.1.3` preview (protocol v2) · **Download:** [Windows installer](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.3/waystation-0.1.3-x64-windows-setup.exe) ·
[Android APK](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.3/waystation-0.1.3-arm64-android.apk) ·
[Server / Connector and checksums](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.3). The client packages default to the hosted instance.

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
  execution drivers bound to that one Harness, and capabilities are the union of
  the available drivers. See [Architecture](docs/architecture.md#harness-model-native-stores-and-drivers)
  for details.
- **Access comes from anywhere.** One account, one session list, and one approval
  flow across every paired machine and every device you sign in from.

## Features

- **One account, every machine.** Pair as many Hosts as you need and see every
  session in one list, regardless of which harness produced it.
- **Session search and audit log.** The server paginates sessions and searches
  titles, working directories, native session ids, and harness/host metadata —
  never transcripts; archived sessions are excluded. User actions go to a
  per-user audit log, and rows older than `WAYSTATION_AUDIT_RETENTION` (default
  30 days; `0` disables cleanup) are pruned. See [Security](docs/security.md#audit-log).
- **Cross-host workspaces.** Sessions are grouped by their canonical working
  directory, so the same directory reported by different harnesses stays in
  one workspace. Workspace titles name the reporting host, and list every host
  when a path is shared, so identically named directories stay distinct.
- **Live conversations with tool calls.** Stream assistant output, reasoning, and
  tool calls; older history is loaded from the native session when you scroll
  back. DSH 0.3 sessions show history, pending attachments, live status, and
  tool results.
- **Approvals and interrupts.** Answer permission prompts and stop a running turn
  from any device. Codex and Claude Code expose approval flows; DSH can answer
  questions and approval requests when the DSH Web remote-event bridge is
  configured.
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
  roots. See [Files and attachments](docs/files.md).
- **How external links open.** External http(s) links are handed to the system
  browser: a new browser tab/window in the **web client**, or the Tauri opener
  plugin in the **desktop and Android shells**. Same-origin links stay inside
  the app. See [Security](docs/security.md#packaged-shells-and-external-links)
  for the shell navigation limits and remote capability boundary.
- **Host monitoring.** CPU, memory, load, disks, network, NVIDIA GPUs, Ascend
  NPUs, and DCU accelerators, plus on-demand processes and read-only Docker.
- **Accounts that fit the deployment.** Email/password and Google sign-in, open
  or invite-only registration, and an active-user cap. Android Google sign-in
  runs in the system browser and returns through a PKCE deep link
  (`waystation://oauth/callback`). Access tokens and realtime connections are
  bound to a device and stop working when it is revoked; transient network/5xx
  failures keep the session and retry. See [Security](docs/security.md).
- **Web push.** Optional browser push notifications for subscribed devices when
  something needs your attention, enabled or disabled from the account settings
  dialog.
- **Web, desktop, and Android clients.** The server serves the React web client
  from the same origin; Windows/macOS desktop shells bundle a Connector sidecar;
  Android is a viewer/controller with no sidecar that loads the server's web
  client. See [Clients](#clients).
- **Embedded DeepSeek Harness Web.** The web client embeds the vendored
  DeepSeek Harness Web `0.3.0-rc.3` tree while keeping AW's own session
  transport, model/Harness picker, and branding slots. See the
  [embedded DSH Web feature inventory](docs/DSH_WEB_FEATURES.md).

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
`0.3.0-rc.3` client under Waystation's sessions, hosts, account, and picker
surfaces. Windows/macOS desktop shells bundle a Connector sidecar; the Android
shell has no sidecar and, after sign-in, loads the same server-provided web
client.

> **Updating clients.** The server serves the web client at its own origin, so a
> server update only needs a refresh or app restart; no browser client or Android
> APK reinstall is needed. The desktop package bundles a Connector sidecar;
> reinstall it only when that sidecar or the native shell changes. Remote external
> links require a current shell package that includes the opener plugin and its
> remote capability.

> **Preview packaging.** Desktop installers are unsigned. The CI Android APK is
> a preview build signed with the project preview (debug) key and is for
> preview/testing only. The v0.1.3 APK is intended to be signed with the
> project's retained preview (debug) key, which differs from the key that signed
> the published v0.1.2 GitHub APK; the signing certificate will be verified
> before release. Installing the v0.1.3 APK over v0.1.2 therefore requires
> uninstalling v0.1.2 first; that clears local app data, including the saved
> server address and sign-in, while server-side account and session data stay
> put. If you only need hosted AW web updates, you can keep the existing app and
> refresh. Install only from a source you trust, and expect version/source
> warnings.

Platform details are in [Desktop](docs/desktop.md) and [Android](docs/android.md).

### Screens

![Web client: new session](docs/images/web-overview.png)

*The desktop browser experience: Hosts and Workspaces on the left, the composer and harness picker in the center.*

![Mobile web session](docs/images/web-mobile-session.png)

*The same session on a phone; the layout adapts to a narrow screen without a separate mobile app.*

![Connect screen](docs/images/connect-desktop.png)

*The first-run Connect screen rendered by the desktop and Android shells. Official packages pre-fill the hosted instance; enter any other server URL. Only `localhost`/`127.0.0.1` may use `http://` (not `::1`); LAN and public origins must use HTTPS in both shells.*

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
embedded DSH Web sources live under `src/apps/client/vendor/dsh`; see
[Development](docs/development.md) for re-mirroring, builds, and boot audits.

## How it fits together

- **Server** (`src/services/server`) is the Go control plane: REST API, WTP v2
  realtime protocol, accounts and pairing, session event mirroring, and
  attachments. PostgreSQL is the durable source of truth; Redis is optional.
  Each deployment runs one server instance.
- **Connector** (`src/services/connector`) runs on each working machine, scans
  the native stores of Codex, Claude Code, DSH, and ACP agents, and executes
  commands on demand. It dials out to the server and opens no inbound port. For
  DSH, the DSH Web bridge, when available, supplies the model catalog, live
  stream, approvals and questions, and steering.
- **Web client** (`src/apps/client`) is the React/TypeScript UI served by the
  server at the origin root; the desktop and Android shells reuse it. See
  [Architecture](docs/architecture.md) and [Development](docs/development.md) for
  the embedded DSH Web adaptation, vendoring, and build gates.

See [Architecture](docs/architecture.md) for the component diagram, protocol,
and data model; [Configuration](docs/configuration.md) for server variables and
Connector flags; [API](docs/api.md) for the realtime and REST surfaces;
[Security](docs/security.md) for the trust model; and [Operations](docs/operations.md)
for deployment, backups, and upgrades.

## Requirements and status

**Agents Waystation 0.1.3 is a preview using protocol v2.** Interfaces and
schemas may change. The server, web client, and Linux/macOS Connector are the
supported path.

| Area | Status |
| --- | --- |
| Server + web client | Works. PostgreSQL is required; Redis is optional. |
| Linux / macOS Connector | Works, including the systemd unit and LaunchAgent installers. |
| Windows Connector | Preview. Runs from a per-user startup entry; a native Windows service is not implemented. |
| Desktop app | Windows/macOS preview with a bundled Connector sidecar. Installers are **unsigned**. |
| Android app | Arm64 preview APK from CI is signed with the project preview (debug) key. The v0.1.3 APK is intended to use the project's retained preview key (signing certificate to be verified before release), which differs from the published v0.1.2 GitHub APK key, so installing it over v0.1.2 requires uninstalling v0.1.2 first (local app data is cleared). It is a viewer/controller with no sidecar and loads the server's web client. |
| Hosted instance | [aw.wkcaeser.top](https://aw.wkcaeser.top) — best-effort preview, open registration; use it to try the product, self-host for anything private. |
| iOS | Not supported. |
| Scaling | Single server instance; multi-replica deployment is not supported. |
| Language | The UI is Chinese-first with an English locale available (coverage still improving); the README is bilingual and the detailed guides are mostly English. |

## Documentation

The complete documentation index is [docs/README.md](docs/README.md). Common
entry points, grouped by task:

**Get started**

- [Getting started](docs/getting-started.md) — Docker, first user, Connector, clients.
- [0.1.3 release notes](docs/releases/v0.1.3.md) — full current behavior and upgrade notes.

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

- Run `make check` before pushing; `make test-race` runs the Go race suite. The
  full `e2e/v2` suite needs the isolated stack and runs through the manual
  `e2e.yml` workflow or locally; see [Development](docs/development.md) for
  commands and the stack.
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
