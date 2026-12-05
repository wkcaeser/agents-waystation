# Agents Waystation

**Run coding agents on the machines that own your code — and review, approve, and steer them from anywhere.**

[![CI](https://github.com/wkcaeser/agents-waystation/actions/workflows/ci.yml/badge.svg)](https://github.com/wkcaeser/agents-waystation/actions/workflows/ci.yml)
[![Release: v0.1.2](https://img.shields.io/badge/release-v0.1.2-blue.svg)](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.2)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

[English](README.md) | [简体中文](README.zh-CN.md)

**Download:** [Windows installer](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.2/waystation-0.1.2-x64-windows-setup.exe) ·
[macOS (Apple silicon)](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.2/waystation-0.1.2-arm64-macos.dmg) ·
[Android APK](https://github.com/wkcaeser/agents-waystation/releases/download/v0.1.2/waystation-0.1.2-arm64-android.apk) ·
[all releases](https://github.com/wkcaeser/agents-waystation/releases). Packages default to the hosted instance.

![Agents Waystation conversation view](docs/images/web-session.png)

*The web client: live tool calls, model selection, and the native Codex session staying on the working machine.*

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

- **Execution stays on your machines.** The server is a relay and control plane,
  not an agent runtime.
- **Native sessions stay authoritative.** The Connector reads each harness's own
  session store and mirrors it on demand; the server never invents a second
  history.
- **Access comes from anywhere.** One account, one session list, and one approval
  flow across every paired machine and every device you sign in from.

## Features

- **One account, every machine.** Pair as many Hosts as you need and see every
  session in one list, regardless of which harness produced it.
- **Live conversations with tool calls.** Stream assistant output, reasoning, and
  tool calls; older history is loaded from the native session when you scroll back.
- **Approvals and interrupts.** Answer permission prompts and stop a running turn
  from any device. Codex and Claude Code expose approval flows; DSH does not.
- **Queued follow-ups and steering.** Keep typing while a turn runs. Every harness
  can queue through the server; Codex and DSH sessions can also be steered.
- **Model and permission selection.** Pick from the models and permission modes
  the harness reports, without leaving the conversation.
- **Host monitoring.** CPU, memory, load, disks, network, NVIDIA GPUs, Ascend
  NPUs, and DCU accelerators, plus on-demand processes and read-only Docker.
- **Files and attachments.** Add images and files to a prompt, and download files
  a session produced. Access is bounded by the Connector's workspace roots.
- **Accounts that fit the deployment.** Email/password and Google sign-in, open
  or invite-only registration, and an active-user cap.
- **Web push.** Optional browser push notifications for subscribed devices when
  something needs your attention.
- **Web, desktop, and Android clients.** The server serves the React client;
  Tauri desktops target Windows/macOS; Android is a viewer/controller.

| Harness | Approvals | Mid-turn steer | Queue |
| --- | --- | --- | --- |
| Codex CLI | Yes | Yes | Yes |
| Claude Code | Yes | — | Yes |
| DeepSeek Harness (DSH) | — | Yes | Yes |
| ACP agents | When the agent advertises permission requests | — | Yes |

## Clients

![Web client: new session](docs/images/web-overview.png)

*The desktop browser experience: Hosts and Workspaces on the left, the composer and harness picker in the center.*

![Mobile web session](docs/images/web-mobile-session.png)

*The same session on a phone; the layout adapts to a narrow screen without a separate mobile app.*

![Connect screen](docs/images/connect-desktop.png)

*The first-run Connect screen rendered by the desktop and Android shells. Official packages pre-fill the hosted instance; enter any other server URL, including a LAN or TLS origin.*

> **Preview packaging.** Desktop installers are unsigned, and the CI Android APK
> is debug-signed. A fresh install defaults to the hosted instance and can be
> repointed with **Change server**. Install only from a source you trust, and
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
`make build-client` (`pnpm --filter @waystation/client build`) for you.

## Architecture

```text
Web browser ─┐
Desktop app ─┼──▶ Go Server ──▶ PostgreSQL   durable facts: accounts, sessions,
Android app ─┘      │           events, commands, queue, attachments
                    │           Redis        optional presence and rate limits
                    │
                    │ outbound WSS (the Connector dials the server; no inbound port)
                    ▼
             Go Connector on the working machine
                    ├── Codex CLI
                    ├── Claude Code
                    └── DeepSeek Harness (DSH) / ACP agents
```

The desktop app bundles a Connector sidecar; Android is a viewer/controller and
never runs agents. PostgreSQL owns the timeline, Redis is optional, and WTP v2
carries session events, commands, queue state, and host metrics over one WebSocket.

## Components

| Component | Path | Role |
| --- | --- | --- |
| Server | `src/services/server` | Go HTTP API, WTP v2 realtime, auth, PostgreSQL migrations, attachments, login portal |
| Connector | `src/services/connector` | Go agent host with Codex, Claude Code, DSH, and ACP adapters |
| Web client | `src/apps/client` | React/TypeScript UI served by the server at the origin root |
| Client core | `src/packages/client-core` | Transport and event-fold logic without React |
| Protocol | `src/packages/protocol` | Protobuf definitions and generated Go/TypeScript bindings |
| Desktop shell | `src/apps/shell-desktop` | Tauri 2 desktop app for Windows/macOS with a Connector sidecar |
| Android shell | `src/apps/shell-android` | Android build notes and manifest patches; viewer/controller |
| Deployment | `deploy/` | Dockerfiles, Compose files, quickstart, and Connector installers |
| Documentation | `docs/` | Self-hosting, operations, API, security, and development guides |

## Configuration

See [Configuration](docs/configuration.md) for every server variable and
Connector flag. The settings most deployments touch first:

| Variable | Default | Purpose |
| --- | --- | --- |
| `WAYSTATION_PUBLIC_URL` | `http://127.0.0.1:8080` | Browser-visible origin; drives cookies, assets, email links, and OAuth callbacks |
| `WAYSTATION_SECRET` | — | Required random secret of at least 32 characters |
| `WAYSTATION_DB_URL` | — | PostgreSQL DSN (required) |
| `WAYSTATION_REDIS_URL` | empty | Optional Redis DSN; presence and rate limits only |
| `WAYSTATION_SMTP_URL` | empty | Optional `smtp://` (STARTTLS) or `smtps://` (implicit TLS) mail delivery |
| `WAYSTATION_REGISTRATION_MODE` | `open` | `open` for public sign-up, `invite` for server-issued registration codes |

## Requirements and status

**Agents Waystation 0.1.2 is a preview.** Interfaces and schemas may change. The
server, web client, and Linux/macOS Connector are the supported path.

| Area | Status |
| --- | --- |
| Server + web client | Works. PostgreSQL is required; Redis is optional. |
| Linux / macOS Connector | Works, including the systemd unit and LaunchAgent installers. |
| Windows Connector | Preview. Runs from a per-user startup entry; a native Windows service is not implemented. |
| Desktop app | Windows/macOS preview. Installers are **unsigned**. |
| Android app | Arm64 preview APK from CI is **debug-signed**. It is a viewer/controller. |
| Hosted instance | [aw.wkcaeser.top](https://aw.wkcaeser.top) — best-effort preview, open registration; use it to try the product, self-host for anything private. |
| iOS | Not supported. |
| Scaling | Single server instance; multi-replica deployment is not supported. |
| Language | The UI is currently Simplified Chinese; documentation is English. |

## Documentation

- [Getting started](docs/getting-started.md) — Docker, first user, Connector, clients.
- [Configuration](docs/configuration.md) — server environment and Connector flags.
- [Architecture](docs/architecture.md) — components, protocols, and data model.
- [API](docs/api.md) — REST endpoints and WTP v2 overview.
- [Operations](docs/operations.md) — backup, upgrade, reverse proxy, and systemd.
- [Security](docs/security.md) — trust model and hardening.
- [Host monitoring](docs/monitoring.md) — resource metrics, processes, and Docker.
- [Files and attachments](docs/files.md) — host file downloads and session files.
- [Durable send queue](docs/queue.md) — queued follow-ups and dispatch.
- [Desktop](docs/desktop.md) — Windows/macOS app, sidecar, and signing status.
- [Android](docs/android.md) — APK build, Connect screen, and limitations.
- [Development](docs/development.md) — build, tests, and repository layout.
- [0.1.2 release notes](docs/releases/v0.1.2.md) — what changed in this release.
- [Changelog](CHANGELOG.md) — what changed in each release.

## Contributing

Read [CONTRIBUTING.md](CONTRIBUTING.md) and [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md)
first. Report security issues through [SECURITY.md](SECURITY.md), not publicly.

- Run `make check` before pushing: repository checks, Go tests and vet,
  TypeScript type checks, and client tests.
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

This is an early public release; no dates are promised. Near-term work:

- signed desktop installers and a repeatable Android preview release;
- a Windows service wrapper for the Connector;
- broader device and platform testing for the shells;
- more harness coverage and clearer capability reporting;
- operational polish for upgrades, storage, and multi-user deployments.

The roadmap follows real usage. If something is missing for your setup, open an
issue with the workflow you are trying to run.
