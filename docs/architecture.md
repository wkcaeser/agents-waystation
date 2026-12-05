# Architecture

Agents Waystation is a self-hosted control plane for coding agents. The agents
keep running on the machines that own the repository, credentials and toolchain;
the Server relays commands and conversation events between those machines and
the devices you use to review and steer them.

This page describes the components, the event model and the storage boundaries.
For request-by-request details see the [API and realtime protocol](api.md).

## Components

```text
Browser / phone ─┐
Desktop app ─────┼── REST + WTP v2 WebSocket (HTTPS/WSS) ──▶ Go Server
Android app ─────┘                                            │
                                                              ├── PostgreSQL   durable state
                                                              ├── Redis        optional presence/rate limits
                                                              └── asset dir    attachments
                                                                   ▲
                                                                   │ outbound WSS
                                                                   │ (the Connector dials out)
                                                          Go Connector (one per machine)
                                                                   │
                                        ┌──────────────────────────┼──────────────────────────┐
                                        ▼                          ▼                          ▼
                                     Codex CLI                Claude Code             DSH (headless/Web)
                                                                                           ACP agents
```

The desktop app also bundles a Connector sidecar, so a Windows or macOS desktop
can control its own machine without a separate install. The Android app is a
viewer/controller only.

### Server (`src/services/server`)

- Go HTTP service. JSON API under `/api/v1`, a server-rendered login,
  registration and account portal, and the built web client at the origin root.
- One multiplexed WTP v2 WebSocket at `/api/v1/realtime` for browsers and
  `/api/v1/connector/ws` for Connectors, both using the `waystation.v2`
  subprotocol.
- PostgreSQL is the source of truth for accounts, hosts, sessions, the retained
  event window, read state, queue rows, commands, attachment metadata and the
  latest host metrics snapshot. Redis is optional and never owns durable
  facts.
- Assigns a per-session contiguous `seq`, validates and persists connector
  events, fans them out to subscribers and materializes a session window when a
  client opens a conversation.
- Dispatches commands (create/send/interrupt/notice/selection and queue
  dispatch) to the Connector that owns the host.
- Serves the static client from `WAYSTATION_WEB_DIR`; no separate web server is
  required for a single-node deployment.

### Connector (`src/services/connector`)

- Go process installed once per machine (or bundled as the desktop sidecar) and
  paired with one Server.
- Scans the native session stores of Codex, Claude Code, DSH and configured ACP
  agents, watches changed session files, and converts native records into
  canonical conversation events.
- Executes commands against the native harness (CLI, app-server, DSH Web or ACP)
  and reports command results, runtime state and notices.
- Keeps a local SQLite index for incremental scanning and a durable outbox for
  offline resilience. The Server remains the only writer of the shared timeline;
  the native session on the Host remains the system of record.
- Samples host resources and serves on-demand file chunks over the same
  authenticated WebSocket; no inbound port is opened on the controlled machine.

### Web client (`src/apps/client`)

- React/TypeScript UI built around a vendored DeepSeek Harness web shell.
- `aw.services` plugs Waystation capabilities into the stock shell: sessions,
  hosts, approvals, queue, attachments, account, model/permission selection and
  host monitoring.
- `src/packages/client-core` contains the transport, resume and event-fold logic
  without React.
- The client is served from the Server's origin, so API, WebSocket, login and
  asset URLs are same-origin.

### Shells

- `src/apps/shell-desktop` is a Tauri 2 project used for the Windows/macOS
  desktop app. Its bundle declares the Go Connector as an `externalBin` sidecar,
  and the Rust host starts and supervises it (`start_connector` in
  `src-tauri/src/lib.rs`). The local settings page has a **本机 Connector** pane
  for status and reconnects; the sidecar can start after login and keeps running
  while the app is minimized to the tray.
- The Android build uses the same Tauri project but sets `externalBin` to an
  empty list: it has no Connector sidecar and is a viewer/controller. It starts
  on a local Connect screen and then loads the configured Server's web client.
- Both shells are optional. A browser is a complete client.

## Realtime protocol (WTP v2)

Browser clients connect to `GET /api/v1/realtime` with the `waystation.v2`
subprotocol and authenticate with the first frame (`auth`), using the session
cookie or a ticket/access token. Connectors connect to
`GET /api/v1/connector/ws` with their paired token.

Client frames: `auth`, `subscribe`, `unsubscribe`, `ack`, `fetch`, `command`,
`ping`.

Server frames: `hello`, `snapshot`, `events`, `transient_delta`, `fetch_result`,
`command_result`, `runtime`, `queue`, `resync`, `error`, `pong`.

Commands are `create_session`, `send_message` (mode `queue` or `steer`),
`interrupt_session`, `respond_notice` and `update_selection`. Every command
carries a client-supplied `command_id`, which makes delivery idempotent.

The Server advertises protocol capabilities in `hello`, and the full list in
`GET /api/v1/meta`: `host.desktop`, `connector.wss`, `events.v2`,
`snapshot.v2`, `fetch.v2`, `ack.v2`, `runtime.v2`, `backfill.v2`, `command.v2`,
`session.selection`, `notice.v2`, and `queue.v2` + `steer` while the durable
queue is enabled.

A Connector advertises its own capabilities in `hello`: `steer`,
`conversation.v2`, `history.relay.v1`, `uninstall.v1`, `host.file.v1`,
`host.metrics.v1` and `host.metrics.details.v1`, plus the optional section
capabilities `host.metrics.docker`, `host.metrics.gpu.nvidia`,
`host.metrics.gpu.ascend` and `host.metrics.gpu.dcu`.

## Conversation event model

A session's retained window is an append-only event log in PostgreSQL. Each
event carries:

| Field | Meaning |
| --- | --- |
| `seq` | Per-session contiguous sequence, assigned by the Server |
| `event_id` | Idempotent identity supplied by the Connector |
| `ts` | Event timestamp |
| `type` | One of the documented event types below |
| `body` | JSON (protobuf on the wire) payload |

Event types: `turn/start`, `turn/end`, `step/start`, `step/end`,
`user/message`, `assistant/delta`, `assistant/message`, `assistant/attempt`,
`tool/call`, `tool/result`, `notice_created`, `notice_resolved`,
`runtime_state`, `session_meta`, `queue_state` and `unknown_native` (an
ignorable placeholder for native records the adapter cannot map).

- The Connector publishes events in batches. The Server validates ordering and
  ids, assigns `seq`, persists and fans out. A reconnecting client resumes from
  its last applied `seq`; a cursor outside the retained window gets a fresh
  snapshot, and a `resync` frame asks the client to re-subscribe when a replay
  finds a hole in the log.
- `session_event_coverage` tracks the retained range, whether the native start
  has been backfilled and the native history anchor. `session_turn_index`
  indexes complete turns so snapshot and "load earlier" pages align to whole
  turns.
- PostgreSQL keeps the newest two complete turns plus the open turn
  (`WAYSTATION_EVENT_RETAIN_TURNS`). Turn retention runs inside the `turn/end`
  ingest transaction.
- A session with no activity for 72 hours loses its whole log and is
  re-materialized from the Host the next time it is opened. A global budget
  (512 MiB by default) reclaims the oldest non-subscribed logs; the maintenance
  pass runs every 10 minutes.
- Older history is relayed from the Connector's native session on demand
  (`history.relay.v1`) and is never persisted by the Server. A `fetch` below the
  window is numbered below the live seq space and streamed through; it is not a
  database write.
- New sessions start at seq `1,000,000,000,000`, leaving room for older relayed
  pages below the live window.
- State that is not transcript content (`queue_state`, `session_meta`,
  `runtime_state`) is stored as durable events too, so late-joining devices
  converge through the same stream.
- Live assistant text is also sent as `transient_delta`: never sequenced and
  never persisted. The periodic durable checkpoint carries the same text as an
  `assistant/delta` event, so a reconnect does not lose the message.
- Migration 021 is destructive by design: it clears pre-window event tables and
  resets sequence state. Back up PostgreSQL before upgrading a deployment that
  predates the windowed log.

The durable queue stores one Server-owned mailbox per session and appends a
`queue_state` event for every mutation. See [Durable send queue](queue.md).

## Persistence

PostgreSQL tables created by the embedded migrations:

| Area | Tables |
| --- | --- |
| Accounts and auth | `users`, `devices`, `auth_refresh_tokens`, `email_verifications`, `oauth_identities`, `oauth_link_challenges`, `registration_codes` |
| Hosts and pairing | `connectors`, `pairing_codes`, `harnesses` |
| Sessions and events | `agent_sessions`, `session_events`, `session_turn_index`, `session_event_coverage`, `session_runtime`, `session_view_sync`, `session_files` |
| Queue | `session_queue`, `session_queue_assets` |
| Command and attachments | `commands`, `attachments` |
| Push and monitoring | `push_subscriptions`, `host_metrics_latest` |

Redis is used only for presence TTLs, rate-limit counters and a short-lived
cache. Losing Redis never loses user data; the Server falls back to its bounded
in-memory rate limiter and remains ready.

Attachments are stored on local disk under `WAYSTATION_ASSET_DIR` with
content-addressed keys and signed URLs. A shared volume would be required if the
Server were scaled horizontally, but horizontal scaling is not supported.

## Single-instance deployment

The realtime hub, WebSocket tickets, app sign-in hand-off codes and push
de-duplication are in-process. The Server therefore assumes a single instance:

- clients and Connectors of the same deployment must reach the same process;
- a second Server replica does not share live subscriptions, tickets or
  hand-off state and is not a supported configuration;
- Redis does not make the realtime layer distributed.

Back up PostgreSQL and the asset directory together. See
[Operations](operations.md) for backup, upgrade and reverse-proxy guidance.

## Security boundaries

- The Server never runs agent processes; the Connector does, with the
  permissions of its OS user.
- Connector file access is limited to configured workspace roots and the
  selected session's working directory.
- Browser sessions use HttpOnly cookies; access and refresh tokens are signed,
  and refresh/connector tokens are stored hashed.
- The Connector's state directory contains its bearer token (`state.json`, mode
  0600) and must be protected like any credential.
- The login portal and the client are same-origin. A separately hosted client
  must be added to `WAYSTATION_ALLOWED_ORIGINS`.
- The production Docker deployment mounts the Docker socket **writable** into
  the in-stack Connector so it can remove its own container during host removal.
  That is a root-equivalent privilege on the host; see
  [Host monitoring](monitoring.md) and [Security](security.md) before enabling
  it. `WAYSTATION_CONNECTOR_SELF_UNINSTALL=0` refuses remote uninstall.

## Not in scope

- Cloud-hosted agents or a central multi-tenant control plane.
- Unifying the native session formats of different harnesses.
- Object storage for attachments (local disk only in this version).
- Multi-replica Server deployments.

## Related documentation

- [API and realtime protocol](api.md)
- [Durable send queue](queue.md)
- [Host monitoring](monitoring.md)
- [Host files](files.md)
- [Configuration](configuration.md)
- [Operations](operations.md)
- [Security](security.md)
