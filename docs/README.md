# Agents Waystation documentation

English | [简体中文](README.zh-CN.md)

Agents Waystation is a self-hosted control plane for coding agents. A Go server
owns accounts, sessions and conversation history in PostgreSQL; a Connector
process on each machine you own runs Codex CLI, Claude Code, DeepSeek Harness
(DSH) or ACP agents; the web client is served by the server at its origin root,
with optional desktop and Android shells.

**Status: 0.1.3 preview, protocol v2.** Interfaces and deployment details can
still change, and the source tree is the authoritative reference when a document
drifts.

The [0.1.3 release notes](releases/v0.1.3.md) describe the current release; the
[changelog](CHANGELOG.md) records released and unreleased changes. The root
[README](../README.md) and [README.en.md](../README.en.md) are concise quick
starts. This directory is the long-form reference set, grouped below by the
task you are trying to finish.

## What this preview covers

- **Clients and distribution.** The server serves the web client at its origin
  root. Windows/macOS desktop shells bundle a Connector sidecar; the Android
  shell has no sidecar and loads the server's web client. Official packages
  default to the hosted instance at <https://aw.wkcaeser.top> and can be
  repointed on the Connect screen. Desktop installers are unsigned; the Android
  APK is a preview build signed with the project preview (debug) key. The v0.1.3
  APK is intended to be signed with the project's retained preview (debug) key
  (signing certificate to be verified before release), which differs from the
  published v0.1.2 GitHub APK key, so installing it over v0.1.2 requires
  uninstalling v0.1.2 first (local app data is cleared). If you only need hosted
  AW web updates, you can keep the existing app and refresh. See
  [Desktop](desktop.md) and [Android](android.md).
- **Server, Connector, and sessions.** Native agent session stores stay
  authoritative; the Connector discovers them and relays commands and older
  history on demand. PostgreSQL is required, Redis is optional, attachments use
  local disk, and one server process serves one deployment. See
  [Architecture](architecture.md) and [Operations](operations.md).
- **Accounts, security, and audit.** Access tokens and realtime connections are
  bound to a device and stop working when it is revoked. The server records a
  best-effort, user-scoped audit log, pruned by `WAYSTATION_AUDIT_RETENTION`;
  there is no administrator-wide view, and failed-login rows are not listable.
  Session search covers metadata only. See [Security](security.md).
- **Web client and embedded DSH Web.** The web client embeds the vendored
  DeepSeek Harness Web `0.3.0-rc.3` tree and adds browser push settings, session
  search, `/s/<id>` URL sync, and the AW-owned model/Harness picker. See the
  [embedded DSH Web feature inventory](DSH_WEB_FEATURES.md) and
  [Development](development.md) for builds and vendoring.
- **Build and checks.** `make check` covers repository checks, the vendored DSH
  integrity manifest, the first-screen budget gate, version and protocol drift,
  Go tests/vet and TypeScript tests; `make test-race` runs the Go race suite.
  The full Playwright suite is manual on the self-hosted `waystation-e2e`
  runner. See [Development](development.md).

## Start here

| I want to… | Read |
| --- | --- |
| Try the product without installing anything | [Hosted instance](https://aw.wkcaeser.top) (best-effort preview) — then [Getting started](getting-started.md) |
| Install and run a server in a few minutes | [Getting started](getting-started.md) |
| Pair a machine and run an agent on it | [Getting started](getting-started.md) |
| Build or use the desktop app | [Desktop app](desktop.md) |
| Build or use the Android app | [Android app](android.md) |
| Find downloads and upgrade instructions | [0.1.3 release notes](releases/v0.1.3.md) |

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
- Desktop installers are unsigned. The Android APK produced by CI is a preview
  build signed with the project preview (debug) key; it is for preview/testing
  only, not a production-signed release. The v0.1.3 APK is intended to use the
  project's retained preview key (signing certificate to be verified before
  release), which differs from the published v0.1.2 GitHub APK key, so
  installing it over v0.1.2 requires uninstalling v0.1.2 first; local app data
  is cleared. There is no iOS build.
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
  failed-login rows are not visible through the API, and session search covers
  metadata only, not transcript content.

## Project policies

- Security reports and supported versions: [SECURITY.md](../SECURITY.md).
- Contribution workflow and code of conduct: [CONTRIBUTING.md](../CONTRIBUTING.md).
- License: [MIT](../LICENSE); third-party notices:
  [THIRD_PARTY_NOTICES.md](../THIRD_PARTY_NOTICES.md).
