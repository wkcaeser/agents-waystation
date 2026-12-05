# Changelog

All notable user-visible changes are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project uses
[Semantic Versioning](https://semver.org/). Agents Waystation 0.1.2 is the
current public release.

## [Unreleased]

No changes yet.

## [0.1.2] - 2026-12-05

### Changed

- **Packaged clients default to the hosted instance.** The Windows/macOS desktop
  app and the Android app now open the Connect screen pointed at
  `https://aw.wkcaeser.top`, so a fresh download can sign in without typing a
  server address. Choose **Change server** to point at your own deployment.
  Fork builds can override the default with
  `WAYSTATION_DEFAULT_SERVER_URL` at build time.
- Desktop and Android release assets are attached to the GitHub release so the
  download page contains installable packages, not only Go binaries.

### Added

- A "try the hosted instance" path in the README and getting-started guide,
  including registration and data-retention expectations.
- Release notes for 0.1.2 and hosted-instance documentation for the desktop and
  Android clients.

## [0.1.1] - 2026-12-05

### Added

- **Self-hosted control plane.** A Go server with PostgreSQL durable state and
  optional Redis, plus a Go Connector that runs on the machines that own the
  code. Agents are never executed by the server.
- **One account across machines and harnesses.** Pair any number of Hosts and
  browse Codex, Claude Code, DeepSeek Harness (DSH), and ACP sessions in one
  list, with native sessions remaining authoritative.
- **Live conversations.** Streamed assistant output, reasoning, tool calls, and
  tool results, with older history loaded from the native session on demand.
- **Review and control.** Approvals and interrupts where the harness supports
  them (Codex and Claude Code approvals; DSH has no approve capability), plus a
  harness-agnostic server queue for follow-ups and mid-turn steering for Codex
  and DSH.
- **Model and permission selection.** Pick the models and permission modes each
  harness reports without leaving the conversation.
- **Host monitoring.** CPU, memory, load, disks, network, NVIDIA GPUs, Ascend
  NPUs, and DCU accelerators, on-demand processes, and read-only Docker details.
  Snapshots are current-only; no metric history is retained.
- **Files and attachments.** Attach images and files to prompts, download files a
  session produced, and browse session files. Access is bounded by Connector
  workspace roots.
- **Authentication and registration policy.** Email/password and Google sign-in,
  open or invite-only registration with server-issued registration codes, and an
  active-user cap.
- **Hardened defaults.** Argon2id password hashing, hashed refresh and Connector
  tokens, HttpOnly cookies, exact-origin CORS/WebSocket allowlists, rate limits,
  and content-addressed attachments served through signed URLs.
- **Web push.** Optional VAPID-backed browser notifications for subscribed
  devices.
- **Clients.** A React web client served by the server, Tauri desktop shells for
  Windows and macOS, and an Android viewer/controller.
- **Deployment and onboarding.** Docker Compose quick start with a generated
  secret, one-command Connector installers for Linux/macOS and Windows, and
  self-hosted documentation.

### Changed

- **Bounded session storage with full history on demand.** PostgreSQL now keeps
  only the newest complete turns of each session; earlier turns are relayed from
  the Connector's native session when requested and are never stored. The UI can
  still walk back to the native start of a long session.
- **Busy-send behavior is configurable.** Sending while a turn runs can queue the
  message (the default, available for every harness) or steer the active turn
  (Codex and DSH).
- **Mail delivery supports implicit TLS.** `WAYSTATION_SMTP_URL` accepts
  `smtps://` on port 465 in addition to `smtp://` with STARTTLS, covering
  providers that only offer SSL on 465.
- **Host lifecycle.** Hosts can be renamed or removed. Removing an online Host
  also asks its Connector to uninstall its service and local state; an offline
  Host is removed server-side and must be cleaned up manually.
- **Native Google sign-in in the shells.** Desktop and Android use Google's
  native flows and fall back to the browser sign-in flow. Accounts with an
  existing Google email confirm the link inside the app.

### Fixed

- Loading earlier history no longer duplicates a turn when the retained window
  and the native relay overlap; a turn's steps and answer messages stay in one
  piece.
- Earlier turns in a reopened session show their answer again instead of
  collapsing to a completion line.
- Codex turns are no longer reported as completed while they are still running,
  including the first turn of a session created from a phone.
- Codex **Full access** no longer asks for approval on every command; approval
  policy now follows the selected permission mode.
- Answering one approval no longer marks the session idle while the turn
  continues.
- Long-running turns refresh their runtime state, so the busy-state timeout no
  longer turns a live turn into "Completed".
- Image attachments without probed dimensions are bounded correctly, and the
  Connector records real dimensions so tall screenshots keep their aspect ratio.
- A DSH Web `session/wait` interrupted by EOF is retried for up to two minutes
  instead of failing the turn immediately.
- The mobile approval card keeps its waiting strip visible on narrow screens,
  with a compact stop control instead of a floating button that covered Allow.
- External links opened by the agent from the desktop or Android shell now open
  in the system browser instead of crashing the app; this requires the 0.1.1
  desktop/app installer.

### Notes

- This is a preview release. Interfaces, schemas, and deployment details may
  change, and there is no earlier public release to upgrade from.
- Desktop installers for Windows and macOS are **unsigned**. The Android APK
  produced by CI is **debug-signed**. The Android app is a viewer/controller;
  iOS is not supported.
- The Windows Connector runs from a per-user startup entry; a native Windows
  service is not implemented.
- Single server instance only. Multi-replica deployment is not supported.
- Attachments use local disk; object storage is not implemented.
- Single-tenant operation with no admin roles or per-user permission model.
- The UI is currently Simplified Chinese; documentation is English.
- No cloud-hosted agents: the server relays commands and mirrors history, but
  never runs an agent.

[Unreleased]: https://github.com/wkcaeser/agents-waystation/compare/v0.1.2...HEAD
[0.1.2]: https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.2
[0.1.1]: https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.1
