# Agents Waystation documentation

Agents Waystation is a self-hosted control plane for coding agents. A Go server
owns accounts, sessions and conversation history in PostgreSQL; a Connector
process on each machine you own runs Codex CLI, Claude Code, DeepSeek Harness
(DSH) or ACP agents; the web client is served by the server at its origin root,
with optional desktop and Android shells.

**Status: 0.1.2 preview.** Interfaces and deployment details can still change,
and the source tree is the authoritative reference when a document drifts.

## Find the document for your goal

| I want to… | Read |
| --- | --- |
| Try the product without installing anything | [Hosted instance](https://aw.wkcaeser.top) (best-effort preview) — then [Getting started](getting-started.md) |
| Install and run a server in a few minutes | [Getting started](getting-started.md) |
| Pair a machine and run an agent on it | [Getting started](getting-started.md) |
| Look up a server variable or Connector flag | [Configuration](configuration.md) |
| Run it in production, back it up, upgrade it, put a proxy in front | [Operations](operations.md) |
| Review the security model or harden a deployment | [Security](security.md) |
| Understand components, protocols and storage | [Architecture](architecture.md) |
| Build an integration against REST or the realtime protocol | [API](api.md) |
| Understand queued messages and steering | [Durable send queue](queue.md) |
| Watch host CPU, memory, processes and Docker | [Host monitoring](monitoring.md) |
| Download a file from a connected host | [Host file downloads](files.md) |
| Build or use the desktop app | [Desktop app](desktop.md) |
| Build or use the Android app | [Android app](android.md) |
| Build from source, run tests, contribute | [Development](development.md) |
| See what changed in this release | [0.1.2 release notes](releases/v0.1.2.md) · [Changelog](../CHANGELOG.md) |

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
- The web client is Chinese-first (zh-CN) and also ships English strings; these
  documents are written in English.
- Desktop installers are unsigned. The Android APK produced by CI is
  debug-signed and is not meant for distribution. There is no iOS build.
- Attachments use local disk only; object storage is not implemented.
- One server process per deployment; realtime state, hand-off codes and push
  delivery are in-process.

## Project policies

- Security reports and supported versions: [SECURITY.md](../SECURITY.md).
- Contribution workflow and code of conduct: [CONTRIBUTING.md](../CONTRIBUTING.md).
- License: [MIT](../LICENSE); third-party notices:
  [THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md).
