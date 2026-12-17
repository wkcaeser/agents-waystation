# Architecture

English | [简体中文](architecture.zh-CN.md)

Agents Waystation is a self-hosted control plane for coding agents. The agents
keep running on the machines that own the repository, credentials and toolchain;
the Server relays commands and conversation events between those machines and
the devices you use to review and steer them.

This page describes the components, the event model and the storage boundaries.
For request-by-request details see the [API and realtime protocol](api.md).

## Current feature map

This map describes the implementation in the current tree. Update the affected
branch and its linked design when behavior changes. Record the migration or
reason in the [Change Log](CHANGELOG.md).

```mermaid
flowchart TD
    AW[Agents Waystation]
    AW --> Identity[Account and access]
    AW --> Hosts[Hosts and Harnesses]
    AW --> Sessions[Sessions and transcript]
    AW --> Work[Agent commands and collaboration]
    AW --> Files[Assets and host files]
    AW --> Clients[Web and native clients]
    AW --> Runtime[Deployment and operations]
    Identity --> Pairing[Sign-in, verification, pairing, and access isolation]
    Hosts --> Discovery[Native stores, drivers, catalogs, and telemetry]
    Sessions --> Events[Discovery, bounded event history, and synchronization]
    Work --> Queue[Composer, queue, steering, approvals, and Stop]
    Files --> Transfer[Attachments, preview, and downloads]
    Clients --> Render[Embedded DSH Web, AW UI, and Tauri handoffs]
    Runtime --> Storage[Single Server, PostgreSQL, optional Redis, and rollback]
```

| Feature | Current design and limits |
| --- | --- |
| Account and access | Sign-in and verification, account-owned Host pairing, and owner-scoped session, command and file access. See [security](security.md) and the [API](api.md). |
| Hosts and Harnesses | Native stores and bound execution drivers report merged capabilities and per-Host model catalogs. Host details expose resource telemetry where the Connector can collect it. See [Harness model](#harness-model-native-stores-and-drivers) and [monitoring](monitoring.md). |
| Sessions and transcript | Connectors discover native sessions; the Server owns the shared ordered event window and read state; clients synchronize over WTP v2. See the components below and the [API](api.md). |
| Agent commands and collaboration | The host runs admitted prompts, handles approvals/questions, and supports steering where advertised. The Server holds the durable queue and dispatches to the owning Connector. See [queue behavior](queue.md). |
| Assets and host files | Attachments are stored by the Server; host file requests are relayed to the Connector within authorized paths. The client previews and downloads supported resources. See [files](files.md). |
| Web and native clients | The hosted Web build adapts DSH rendering to AW services; desktop and Android load the hosted client through their shells. See the [client feature inventory](DSH_WEB_FEATURES.md) and [DSH Web upgrade checklist](DSH_WEB_UPGRADE_CHECKLIST.md). |
| Deployment and operations | Each deployment runs one Server, PostgreSQL, optional Redis, and any number of paired Connectors. See [configuration](configuration.md) and [operations](operations.md). |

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
                                  Codex Native Store        Claude Native Store        DSH Native Store
                                  (~/.codex)                (~/.claude)                (~/.dsh)
                                        │                          │                          │
                                  drivers: codex CLI/       drivers: Claude CLI/       drivers: DSH CLI,
                                  app-server, ACP           ACP wrapper                DSH Web, optional
                                                                                        DSH Desktop bridge, ACP
                                        │                          │                          │
                                        └──────────── one canonical Harness per Native Store ┘
                                                       (standalone ACP-only agents → ACP Harness)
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
  event window, read state, queue rows, commands, attachment metadata, the
  session file index and the latest host metrics snapshot. Redis is optional and
  never owns durable facts.
- Assigns a per-session contiguous `seq`, validates and persists connector
  events, fans them out to subscribers, materializes an empty window on open,
  and detects and re-materializes damaged windows from the native session.
- Dispatches commands (`session.create`, `session.send` in queue or steer mode,
  `session.interrupt`, `notice.respond` and `selection.update`) to the Connector
  that owns the host, including durable queue dispatch.
- Serves the static client from `WAYSTATION_WEB_DIR`; no separate web server is
  required for a single-node deployment.

### Connector (`src/services/connector`)

- Go process installed once per machine (or bundled as the desktop sidecar) and
  paired with one Server.
- Scans the native session stores of Codex, Claude Code, DSH and configured ACP
  agents, watches changed session files, and converts native records into
  canonical conversation events. A Native Store is the file-backed source of
  truth for one family; only ACP-only agents without a native file store use a
  standalone ACP store.
- Resolves bound drivers (native CLI/app-server, ACP wrapper, DSH Web and the
  optional DSH Desktop bridge) into one canonical Harness per Native Store,
  merges its capabilities, and routes commands to the driver that can execute
  them (with safe pre-delivery ACP fallback).
- Projects native turns and errors into the canonical event model. DSH
  `turn/start`/`turn/end` records become canonical turn boundaries with their
  `completed`/`aborted`/`interrupted`/`error`/`max_tokens` outcome and readable
  error reason; synthetic continuation turns without a human user message open
  their own turn. The DSH Web driver speaks the DSH Web 0.3 Typert Remote API
  (`models/catalog` with a legacy `session/modelCatalog` fallback, session
  create, prompt/steer and event-stream answer waterfalls), and the local DSH
  cache rebuild keeps freshly assigned item ordinals so turn boundaries sort
  before the events they delimit.
- Executes commands and reports command results, runtime state and notices.
- Keeps a local SQLite index for incremental scanning and a durable outbox for
  offline resilience. The Server remains the only writer of the shared timeline;
  the native session on the Host remains the system of record.
- Samples host resources and serves on-demand file chunks over the same
  authenticated WebSocket; no inbound port is opened on the controlled machine.

### Web client (`src/apps/client`)

- React/TypeScript fused client built around the vendored DeepSeek Harness Web
  `0.3.0-rc.3` shell: 28 browser packages plus the single Vite shell. The build
  serves each package from `plugins/<id>/` with package-local chunks and the
  shell from `shell/`; there is no Vite step and no Node runtime in the product.
- `aw.services` plugs Waystation capabilities into the stock shell and
  implements the DSH 0.3 client contracts: sessions, history load state and
  deferred "Load earlier" consumption, pending-submission attachments, session
  status and reading, streaming remote events, session-scoped Cordis contexts,
  hosts, approvals, queue, attachments, account, model/permission selection and
  host monitoring.
- The client opens `dsh-resource://file/...` resources, file-mention buttons and
  inline file paths in its own authenticated file preview backed by
  `/api/file`, resolving relative paths against the session workspace and
  offering Download. External http(s) links are intercepted and handed to the
  Tauri opener plugin's `open_url` command in the desktop/Android shells (the
  remote capability is scoped to `http://` and `https://`), or opened in a new
  browser tab in the web client.
- Workspaces group sessions by canonical working directory across harnesses
  (Windows extended-length `\\?\` paths normalize to their ordinary form) and
  title each workspace with its reporting host, listing every host when a path
  is shared.
- `src/packages/client-core` contains the WTP v2 event log, fold, sync
  controller and socket, plus the platform capability contract shared with the
  desktop shell, without React.
- The client is served from the Server's origin, so API, WebSocket, login and
  asset URLs are same-origin.

### Shells

- `src/apps/shell-desktop` is a Tauri 2 project used for the Windows/macOS
  desktop app. Its bundle declares the Go Connector as an `externalBin` sidecar,
  and the Rust host starts and supervises it (`start_connector` in
  `src-tauri/src/lib.rs`). A monitor thread starts the Connector once the
  content WebView is on a signed-in server and stops it on sign-out; closing the
  window to the tray keeps it running. The local settings page has a
  **本机 Connector** pane for status and reconnects.
- The Android build uses the same Tauri project but sets `externalBin` to an
  empty list: it has no Connector sidecar and is a viewer/controller. It starts
  on a local Connect screen and then loads the configured Server's web client.
- Both shells are optional. A browser is a complete client.

## Harness model: Native Stores and drivers

The words *Harness* and *driver* describe different layers:

- A **Native Store** is the directory or database that actually owns an agent's
  sessions: `~/.claude` for Claude Code, `~/.codex` for Codex, `~/.dsh` for
  DeepSeek Harness. The Store's file parser is authoritative for session
  identity, titles, working directory, ordered history and event conversion.
- A **Harness** is the single public identity for one Native Store. It is what
  appears in a Host's Harness list, owns session IDs and carries the merged
  capability list.
- A **driver** is an execution transport bound to that Harness: a native CLI or
  app-server, an ACP wrapper, DSH Web or the DSH Desktop bridge. Drivers do not
  publish their own Harness or session rows.

```text
Claude Native Store (~/.claude)
  ├── native Claude CLI/app-server driver ── history, create, send, selection,
  │                                             approvals, attachments, resume
  └── Claude ACP driver (name maps to "claude") ─ create, send, approve,
                                                    attachments, resume
        ↓ resolved by Connector Harness Resolver
  Claude Code Harness (capabilities = union of bound drivers)
```

The Connector applies these rules before publishing a scan snapshot:

1. **Harness resolution — one Harness per Native Store.** An ACP agent whose
   configured name maps to a native family (`claude`, `codex`, `dsh`, plus
   common aliases) is bound to that family's native Harness. Its separate ACP
   descriptor is removed from the host catalog and its capabilities are merged
   into the native descriptor (set union, stable config revision). An ACP agent
   with no native file-backed Harness (for example a standalone Gemini ACP
   agent) remains a visible ACP Harness.
2. **Session resolution — one row per native session.** The native file parser
   owns session discovery for a bound family; ACP session listings for that
   family are dropped from the scan, and live ACP snapshots are canonicalized
   onto the native Harness and native session id with dialect `acp`. The
   ordered native file projection replaces that dialect when it is available, so
   no second ACP session id reaches the Server.
3. **Capability union.** The Harness descriptor advertises every capability any
   bound driver provides (`discover`, `read`, `tail`, `create`, `send`,
   `interrupt`, `approve`, `catalog`, `selection`, `attachments`, `resume`,
   `steer`, and `desktop_host` for a desktop-hosted Codex driver). Capabilities
   are not guessed from names; each driver's descriptor comes from its
   probe/handshake.
4. **Driver routing.** Commands are dispatched by capability and session state:
   - creation uses the native driver. Claude creation can fall back to a bound
     ACP driver only for pre-delivery unavailable/unsupported failures, and not
     when the request carries a model/reasoning/permission selection the ACP
     driver cannot honor. DSH creation uses the DSH Web controller when the
     request carries selection or attachments (or headless control is
     unavailable), otherwise the native CLI;
   - history and event projection prefer the native file parser;
   - a session whose dialect is `acp`, a session with an ACP-owned active
     prompt, or a Claude session whose native control path is unavailable routes
     sends and interrupts to the ACP driver; an active ACP turn also owns its
     interrupt and approval handling;
   - ACP permission notices and results are rewritten to the canonical session
     id;
   - failures after a possible side effect (`session_busy`, protocol errors,
     timeouts) never trigger fallback, avoiding duplicate prompts.
5. **Server convergence.** A full Harness snapshot disables any Harness on that
   Host not present in the effective set, so an old ACP wrapper descriptor
   disappears from pickers after upgrade.

### Native event projection

The Native Store parser decides the canonical event stream; execution drivers
only run turns and report control state. Parsers derive deterministic event ids
from stable native row identities, preserve the native turn order and synthesize
canonical `turn/start`/`turn/end` boundaries where the native log omits them
(for example Codex and ACP). DSH v4 records turn/start and turn/end explicitly:
the converter maps DSH's `TurnEndReason` union onto the canonical
`completed`/`aborted`/`interrupted`/`error`/`max_tokens` reasons, keeps the
readable error message for a failed model turn (for example `429 RATE_LIMIT`),
and opens a new turn for a synthetic continuation that has no human user
message. An actively running native turn stays open across a scan.

The Connector's SQLite cache stores each parsed item with its content hash,
revision and ordinal. When a full DSH cache rebuild encounters unchanged items,
it carries over the old revision but never the old ordinal: freshly assigned
ordinals remain in place so newly inserted turn boundaries and generated items
sort ahead of the events they delimit instead of folding a continuation turn
into the previous turn.

DSH Web is the optional loopback driver for the DSH Native Store. It exchanges
the DSH Web launch token from `web.log` for an API cookie, reads the model
catalog from the 0.3 `models/catalog` Remote (falling back to the legacy
`session/modelCatalog` endpoint for older hosts), and uses the DSH Web session
controller for prompts, steering (`session/prompt` with `mode=steer`),
attachments and session creation when the request needs a model/effort
selection or attachments (or headless control is unavailable), and answers the
event-stream waterfalls that surface approval and question notices. A stable
client message id is passed as the prompt `requestId`, DSH Web's native dedupe
key, so a redelivered queue prompt does not start a second turn. When configured, the opt-in DSH Desktop bridge owns DSH prompts instead
of the CLI; a configured bridge that fails does not silently fall back to a
second writer.

Session identity is the canonical Harness id plus the native session id, and is
deterministic. There is no per-session owner race table or duplicate sidebar
window. The same resolver also covers the CLI/Web relationship: a CLI- or
file-backed Harness remains the single Harness while ACP/Web transports become
drivers that contribute capabilities and take over execution when needed.

### Migrating existing ACP Claude sessions

A deployment that previously exposed both `Claude Code` and `Claude Code (ACP)`
had history under the ACP session id. Migration is additive and explicit:

- migration `024_session_aliases.sql` adds `session_aliases(old_session_id,
  user_id, canonical_session_id)`;
- when the canonical native session arrives, the Server moves the legacy ACP
  row's queue rows, attachments, commands, files and selection metadata onto the
  canonical row, archives the ACP row, and records the old id as an alias;
- legacy transcript rows are **not** copied. Their event/turn/message ids were
  derived from the retired ACP session identity and would collide with the
  canonical ids on replay. The canonical log window is reset and the Connector
  re-materializes the transcript from the native file when the session is
  opened; queue and attachment metadata flows through the alias/migration
  unchanged;
- the legacy ACP Harness is disabled by Harness convergence;
- REST, realtime, queue and command entry points resolve aliases, and the web
  client follows an alias on `/s/<legacy-id>` deep links and rewrites the URL
  to the canonical id;
- `session_aliases` keeps old bookmarks and open tabs usable without keeping a
  duplicate row in the session list.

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
carries a client-supplied `command_id`, which makes delivery idempotent. The
command frame also carries `session_id`, `host_id`, `harness_id` and
`client_message_id`; the durable queue uses the client message id to correlate a
prompt with its optimistic UI row.

The Server advertises protocol capabilities in `hello`: `events.v2`,
`snapshot.v2`, `fetch.v2`, `ack.v2`, `runtime.v2`, `backfill.v2`, `command.v2`,
`session.selection`, `notice.v2`, and `queue.v2` + `steer` while the durable
queue is enabled. `GET /api/v1/meta` returns that same list together with the
transport markers `host.desktop` and `connector.wss`.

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
| `ts_unix_ms` | Event timestamp |
| `type` | One of the documented event types below |
| `body` | JSON (protobuf on the wire) payload |
| `turn_id`, `step_id`, `message_id`, `attempt_id`, `call_id`, `client_message_id` | Conversation identity carried across layers |
| `source_ordinal` | Native ordering anchor for adapter reconciliation and rescan de-duplication |
| `synthetic`, `ignorable` | Adapter-synthesized marker and forward-compatibility flag |
| `surface` | Append or replacement placement for a surface event |

Event types: `turn/start`, `turn/end`, `step/start`, `step/end`,
`user/message`, `assistant/delta`, `assistant/message`, `assistant/attempt`,
`tool/call`, `tool/result`, `notice_created`, `notice_resolved`,
`runtime_state`, `session_meta`, `queue_state` and `unknown_native` (an
ignorable placeholder for native records the adapter cannot map).

- `turn/end` carries one reason from the closed vocabulary `completed`,
  `aborted`, `interrupted`, `error` and `max_tokens`, plus an optional readable
  failure message that never contains prompt text.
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
- An empty window opened while the Host is online starts tail materialization:
  the Server holds live ingest for that session, asks the Connector for the
  newest complete turns plus the open turn, and sends a pending snapshot that
  is replaced by the materialized window when the batch lands. An older
  Connector without `history.relay.v1` receives a full backfill request instead.
- A window is damaged when events exist without turn metadata, when an event
  references an evicted turn, when a closed turn still receives events after its
  `turn/end`, or when the open turn's newest retained complete predecessor is
  missing. The Server resets and re-materializes such a window from the native
  session when the Host Connector comes online or a client subscribes;
  `latest_seq` never moves backwards.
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
  never persisted. The periodic durable checkpoint (every 5 seconds while a
  step streams) carries the same text as an `assistant/delta` event, so a
  reconnect does not lose the message.

The durable queue stores one Server-owned mailbox per session and appends a
`queue_state` event for every mutation. See [Durable send queue](queue.md).

## Persistence

PostgreSQL tables created by the embedded migrations:

| Area | Tables |
| --- | --- |
| Accounts and auth | `users`, `devices`, `auth_refresh_tokens`, `email_verifications`, `oauth_identities`, `oauth_link_challenges`, `registration_codes` |
| Hosts and pairing | `connectors`, `pairing_codes`, `harnesses` |
| Sessions and events | `agent_sessions`, `session_events`, `session_turn_index`, `session_event_coverage`, `session_runtime`, `session_view_sync`, `session_files`, `session_aliases` |
| Queue | `session_queue`, `session_queue_assets` |
| Command and attachments | `commands`, `attachments` |
| Push and monitoring | `push_subscriptions`, `host_metrics_latest` |

Redis is used only for presence TTLs and rate-limit counters. Losing Redis never
loses user data; the Server falls back to its bounded in-memory rate limiter and
remains ready.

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
- Object storage for attachments (local disk only).
- Multi-replica Server deployments.

## Related documentation

- [API and realtime protocol](api.md)
- [Durable send queue](queue.md)
- [Host monitoring](monitoring.md)
- [Host files](files.md)
- [Configuration](configuration.md)
- [Operations](operations.md)
- [Security](security.md)
