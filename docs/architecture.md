# Architecture

English | [简体中文](architecture.zh-CN.md)

Agents Waystation is a self-hosted control plane for coding agents. The agents
keep running on the machines that own the repository, credentials and toolchain;
the Server relays commands and conversation events between those machines and
the devices you use to review and steer them.

This page describes the components, the event model and the storage boundaries.
For request-by-request details see the [API and realtime protocol](api.md).

## Contents

- [Current feature map](#current-feature-map)
- [Components](#components)
- [Harness model: Native Stores and drivers](#harness-model-native-stores-and-drivers)
- [Realtime protocol (WTP v2)](#realtime-protocol-wtp-v2)
- [Conversation event model](#conversation-event-model)
- [Persistence](#persistence)
- [Single-instance deployment](#single-instance-deployment)
- [Security boundaries](#security-boundaries)
- [Not in scope](#not-in-scope)
- [Related documentation](#related-documentation)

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
| Account and access | Sign-in and verification, account-owned Host pairing, owner-scoped session, command and file access, and a best-effort user-scoped audit trail. A zero refresh reuse grace period means no grace. See [security](security.md) and the [API](api.md). |
| Hosts and Harnesses | Native stores and bound execution drivers report merged capabilities and per-Host model catalogs. Host details expose resource telemetry where the Connector can collect it. See [Harness model](#harness-model-native-stores-and-drivers) and [monitoring](monitoring.md). |
| Sessions and transcript | Connectors discover native sessions; the Server owns the shared ordered event window and read state, lists them with keyset pagination, and searches metadata only. Confirmed blank DSH drafts without retained conversation or queued work stay out of the catalog without losing their identity. Clients synchronize over WTP v2. See the components below and the [API](api.md). |
| Agent commands and collaboration | The host runs admitted prompts, handles approvals/questions, and supports steering where advertised. The Server holds the durable queue and dispatches to the owning Connector with truthful failure reporting. Existing built-in Codex, Claude Code, DSH and ACP sessions share a session access check. A running composer with verified Connector ownership uses its normal Stop; the footer separately reports external contention, unconfirmed ownership, and other access states. If the composer is not running, a footer Stop requires a token for the exact active run and a driver that can stop it safely. A driver that cannot verify external activity reports a probable native open turn or unknown, never available; DSH Web uses its native read-only wait/status API for available/occupied when it owns the session and can stop remotely only a tracked run. There is no generic cross-client unlock: external takeover is limited to the previously verified dedicated Linux Codex writer, and shared or unverified writers must be released by their original client. Failed prompts stay queued for manual retry. See [queue behavior](queue.md). |
| Assets and host files | Attachments are stored by the Server; host file requests are relayed to the Connector within authorized paths, with symlink-safe root containment. The client previews and downloads supported resources. See [files](files.md). |
| Web and native clients | The hosted Web build adapts DSH rendering to AW services; desktop and Android load the hosted client through guarded shells. In the composer footer, long Harness and session access labels can truncate while the Check action stays aligned; confirmations and hints wrap below. Browser push, session search, `/s/<id>` URL sync and the AW-owned settings live in the client. See the [client feature inventory](DSH_WEB_FEATURES.md) and [DSH Web upgrade checklist](DSH_WEB_UPGRADE_CHECKLIST.md). |
| Deployment and operations | Each deployment runs one Server, PostgreSQL, optional Redis, and any number of paired Connectors. Migrations are checksummed, and the build verifies the vendored DSH tree. See [configuration](configuration.md) and [operations](operations.md). |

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
  subprotocol. Browser requests authenticate with the cookie or a ticket/access
  token; Connectors send their paired token only as `Authorization: Bearer`
  (query-string tokens are rejected). Access tokens are rejected after their
  device is revoked. A browser socket is bound to the device claimed by its
  access token or realtime ticket: the credential device is authoritative, so
  a differing client auth-frame device is ignored and no client device is
  provisioned; a claimed device missing from `devices` is rejected (legacy
  credentials without a device claim keep viewer provisioning). A realtime
  ticket is single-use and must be consumed within 60 seconds; that expiry is
  checked at WebSocket authentication and does not bound the established
  socket. Issuing a ticket validates or creates the supplied viewer device
  (rejecting another account's or revoked device) or derives the access-token
  device when `deviceId` is omitted. Idle connections revalidate at
  `min(30s, access-token expiry)`, and transient store errors during
  revalidation leave the socket open.
- PostgreSQL is the source of truth for accounts, hosts, sessions, the retained
  event window, read state, queue rows, commands, attachment metadata, the
  session file index, the append-only audit log and the latest host metrics
  snapshot. Redis is optional and never owns durable facts.
- Assigns a per-session contiguous `seq`, validates and persists connector
  events, fans them out to subscribers without blocking ingest, materializes an
  empty window on open, and detects and re-materializes damaged windows from the
  native session. A subscription buffers live broadcasts while its initial
  snapshot/replay is in flight and closes on overflow so the client resyncs.
  Buffered snapshots older than the delivered event head are discarded;
  same-head snapshots can still complete materialization or repair. A native
  start is complete only if its boundary is retained (or the native window is
  empty). Continuation chunks do not erase a retained start, and replaying an
  evicted first turn does not close off access to older history. Session-log
  writes for one session are ordered by a per-session lock held across commit
  and broadcast. Tail materialization is gated by per-subscriber claims.
  Connectors advertise `events.materialization.final`: those complete
  priming only on `EventBatch.Final` (a 10-second initial/escape timeout
  extended on chunks, with an in-flight watchdog). If the watchdog expires
  while a chunk is still in flight, the Server removes the priming gate
  immediately without DB I/O, records an in-memory repair obligation and
  epoch, and a bounded-retry persistence worker marks `needs_repair`; no
  unlocked fallback snapshot is broadcast. While the pre-watchdog multi-chunk
  stream is still open, reset/rebuild and creation of a new gate are deferred
  until that stream ends: `Final` for Final-capable Connectors, idle/quiescence
  for legacy Connectors, or Connector loss. Old-stream chunks and `Final` are
  drained without closing or clearing the new repair gate; once the stream
  ends, repair resets/materializes the window and publishes a `Final` snapshot.
  Connector loss ends the old stream and schedules repair. A successful
  `Final` clears speculative `needs_repair` only while the gate still exists,
  the repair epoch is unchanged and no watchdog repair is owed. Legacy
  Connectors without the capability complete via a 2-second chunk-idle timer
  after the last chunk. The no-relay fallback and the last failed subscriber
  publish a non-pending snapshot. An accepted materialization request re-arms
  the initial timeout and generation. Connector reconnect resumes subscribed sessions
  (re-arming materialization for empty windows and tail-reconciling healthy
  ones), and an identity conflict immediately resets/re-materializes active
  subscribers.
- Dispatches commands (`session.create`, `session.send` in queue or steer mode,
  `session.interrupt`, `notice.respond` and `selection.update`) to the Connector
  that owns the host, including durable queue dispatch. A command is marked
  dispatched only after the frame is accepted by the Connector writer; otherwise
  the queue row reverts and the result is reported truthfully.
- After a Connector hello, redispatches pending commands only once the Connector
  publishes its first complete non-delta session snapshot (`Complete=true`),
  with a 10-second fallback so queued sends and interrupts do not race the
  initial scan.
- Serves `GET /api/v1/sessions` with keyset pagination (`limit` default 100,
  maximum 200, opaque `cursor`) and metadata-only search (`query`, alias `q`),
  and `GET /api/v1/audit` with a user-scoped, action-filterable audit timeline.
  An unchanged Connector rescan does not refresh the session update timestamp
  used to break ties, so it cannot push rows past an outstanding page cursor.
- Applies embedded migrations under a PostgreSQL advisory lock, verifying a
  SHA-256 checksum for every already-applied migration and refusing to start on
  a mismatch.
- Serves the static client from `WAYSTATION_WEB_DIR`; no separate web server is
  required for a single-node deployment. Static responses carry
  `X-Content-Type-Options`, `Referrer-Policy` and a non-script CSP pinning
  framing, base and object sources.

### Connector (`src/services/connector`)

- Go process installed once per machine (or bundled as the desktop sidecar) and
  paired with one Server. The stored token is bound to the server origin in
  `state.json`: an origin-less token is refused when the server is configured
  explicitly (`--server` or `WAYSTATION_SERVER_URL`, including the built-in
  default) unless a new `--token` or `--pair-code` is supplied; an unpinned run
  may still use it with the built-in default and leaves the file untouched.
  `doctor` reports `token_origin_mismatch`.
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
  their own turn. Codex rollout or SQLite `thread_turns` markers become
  explicit native turn boundaries with interrupted/aborted and failed
  outcomes, while an in-progress running turn stays open. The DSH Web driver
  speaks the DSH Web 0.3 Typert Remote API
  (`models/catalog` with a legacy `session/modelCatalog` fallback, session
  create, prompt/steer and event-stream answer waterfalls), and the local DSH
  cache rebuild keeps freshly assigned item ordinals so turn boundaries sort
  before the events they delimit.
- Executes commands and reports command results, runtime state and notices.
- Keeps a local SQLite index for incremental scanning and a durable outbox for
  offline resilience. The Server remains the only writer of the shared timeline;
  the native session on the Host remains the system of record. The index is
  pruned hourly (old terminal command results, notice revisions, published-event
  dedupe rows and missing-session caches); dropping published-event rows can
  cause a later replay, which the Server deduplicates by event id.
- The Connector completes its initial scan before dialing the Server and sends
  fresh metadata immediately after hello; it scans again on reconnect. The
  outbox records pending/in-flight markers before enqueueing (pruning orphan
  markers) and keeps at most one unacked durable event batch in flight per
  session (transient-delta frames are excluded); later batches stay durable
  behind that head and acknowledgements wake the flush loop. `internal` and
  `upsert_failed` rejections retry with backoff, while permanent rejections are
  quarantined via the additive `outbox.quarantined` column (bounded to 1,000
  rows, excluded from active trim and reported as `outboxQuarantined`).
  Harness/session metadata snapshots are globally ordered per kind while an
  older snapshot is in flight or awaiting retry. A permanent event-batch
  rejection triggers an immediate coalesced full-window materialization resync
  and holds later session event frames until the resync is accepted. The
  durable `outbox_resync` marker tracks a replay generation using the final batch
  ID. Reconnect resumes a generation only if its final batch was persisted;
  incomplete or invalidated generations are rebuilt from native history. Ordinary
  window requests neither complete nor overtake a replay. Permanent rejection
  or eviction of a replay chunk or newly queued events can invalidate the
  generation. Acceptance of all chunks, including the final one, clears the
  current generation's marker atomically with deletion of its acknowledged
  final row. A stale frame from an old peer marks the session backlog so later
  frames do not overtake it; a completion from a closed prior connection is not
  marked in flight on the new connection. Read-only `status`/`doctor` inspect
  an index.db schema from before the quarantine column was added without
  requiring a write.
- Samples host resources and serves on-demand file chunks over the same
  authenticated WebSocket; no inbound port is opened on the controlled machine.
- File access goes through `os.OpenRoot` containment: workspace roots and a
  download's session working directory are roots, and symlink or traversal
  escapes are rejected. The batch file stat protocol request carries no session
  id, so it is bounded to workspace roots only.
- Spawned agent and ACP processes receive a filtered environment with every
  `WAYSTATION_*` variable removed, so control-plane tokens and pairing codes are
  not visible to agents.
- Writes a runtime-owned `status.json` (mode 0600) with connection, scan,
  watcher and outbox health (including the quarantined outbox count) for
  `status` and `doctor`. `doctor` also checks DSH Web, the Desktop Bridge, ACP
  configuration, watcher health, outbox age/quarantined rows and
  known-but-unsupported DSH session formats; read-only checks also understand
  an index.db schema created before outbox quarantine existed.
- DSH uses one writer at a time. Once DSH Web owns a session, that ownership is
  persisted and a Web outage fails the send closed instead of falling back to
  the CLI or Desktop Bridge. The Desktop Bridge 2.x `interruptSession` RPC backs
  Stop for bridge-owned turns; an accepted bridge turn stays pending until the
  native session settles or a successful Stop, with a 30-minute timeout
  fallback, and a failed interrupt is reported truthfully without clearing the
  pending turn. Bridge Stop is command-sequence scoped, so it cancels sends
  received before the Stop and does not pre-cancel a later independent send;
  the Bridge baseline is refreshed from the native session before `StartTurn`,
  and a Stop arriving during `StartTurn` waits for startup to settle and
  interrupts only an accepted turn; a pre-acceptance Stop cancels staging so
  no turn launches.
- ACP materialization marks its backfill batch with `Materialization=true`; an
  ACP session with no events still sends a final empty batch through the
  durable outbox so the Server's priming gate is released.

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
  host monitoring. The entry module is a small composition layer; the service
  implementation lives in focused modules under
  `src/apps/client/src/aw-services/`, and slot registration prefers the stock
  `slots.inject` lifecycle (with a bounded retry fallback, a 15-second watchdog
  and teardown) instead of long retry timers; a late slot-registration failure
  is reported separately from a missing-slot timeout.
- The account settings dialog hosts the Web Push enable/disable control
  (unsupported, denied, server-disabled, enabled, disabled and error states).
  Session search calls `GET /api/v1/sessions` with abort handling and a short
  page cache; the active session synchronizes with `/s/<id>` through
  `pushState`/`replaceState`/`popstate` and canonicalizes legacy aliases. Real
  history navigation supersedes an older lookup, even if the destination is
  already selected. A selection change supersedes a pending deep link only
  after a user gesture on a sidebar session/workspace control within a 2-second
  intent window. A user-started draft cancels the open route and clears
  `/s/<id>`; a cleared selection is handled without writing a session URL.
  Dialogs trap focus, close on Escape and restore focus; file paths and host
  rows are keyboard operable.
- Route sync replaces a stale `/s/<previous-session>` URL with `/` whenever an
  ephemeral draft is selected, and a popstate to `/` with a draft selected keeps
  the draft instead of calling `clearMain`. The harness/model picker
  coordinates its same-URL history entry and a short (1.5-second) rewind window
  around `history.back()` through `picker-history.ts`; route sync ignores
  popstate while that picker entry is active or being rewound, and the picker
  releases the entry guard on UI close, Back, route change or unmount and clears
  the rewind after the suppressed popstate. This keeps closing the picker
  (including Apply/Cancel) from reopening the previous session behind a
  new-session draft.
- The session transition guard (`src/apps/client/src/aw-services/session-transition-guard.ts`,
  installed via `installSessionTransitionGuard`) intercepts known new-session
  controls (`新建会话`, `新会话`, `new session`/`chat`/`conversation`, including
  workspace-row variants), sidebar session-tree rows
  (`[data-row-key^="session:"]`, skipping already-selected rows and clicks on
  inner controls such as action menus or buttons, using the row key as the
  known destination id), and search-result session rows (`role="treeitem"`
  with a `searchResult` class and no row key, which expose no destination id).
  It paints a full-screen click-blocking guard with a subtle hint
  (`正在打开新会话… / Opening a new session…` for new sessions,
  `正在切换会话… / Switching session…` for switches), blurs the outgoing
  composer/IME focus, and replays the original click after two animation
  frames. The guard blocks taps from reaching the still-visible outgoing page
  (including file download cards) while the synchronous React/DOM switch is
  pending and clears when the active `[data-conversation-session]` changes.
  New-session and sidebar targets fall back after 4 seconds; search-result
  switches also clear when the result row disappears (for example selecting
  the current session closes search) or after 1.5 seconds. This timing/race is
  not Android-only but is much easier to hit on slower Android WebViews.
- Auth recovery is tri-state: only a confirmed 401/403 (or missing credential)
  is an auth rejection; network failure, timeout, 5xx and 429 leave the session
  unverified with the retryable `auth_unverified` code and never redirect to
  login. Auth HTTP probes and refresh are bounded at 8 seconds each, and
  auth-recovery verification (`ensureAuth` + `me`) has one 8-second total
  deadline; connect
  preparation (`beforeConnect` and device identity) has one 20-second deadline,
  and failed initial/pre-socket connects retry from 1 second up to 30 seconds.
  One refresh POST per 401 cycle is reused for 1 second; a concurrent
  `connect()` joining a transient recovery rejects with a retryable
  `reconnect_pending` unless the caller passes `retryNow` (user-initiated
  `createSession` does). A failed recovery reconnect or socket connect timeout
  closes the stale socket and arms the transient retry backoff. Boot auth (15
  seconds) and boot
  script/module loading (20 seconds) show the fatal/retry panel on timeout.
  Fatal authentication and protocol errors stop the reconnect loop; one
  single-flight auth refresh runs per 401 cycle, a
  terminal unauthorized response redirects to login, and a protocol mismatch is
  terminal. Transient 1008 closes (rate limits, slow consumers) still reconnect
  with backoff. `aw.services` owns socket wake while `aw-v2-sessions` only
  refreshes the REST catalog: short visibility hides leave a healthy socket
  alone, hiding for at least 60 seconds may force a replace, an `online` event
  wakes only an offline socket, and bfcache `pageshow` restores force a wake;
  a page first opened in a hidden tab seeds the hidden timestamp.
- The streaming pipeline caches folded view models, coalesces transient deltas
  to 33 ms, and identifies entries by content hash instead of stringifying the
  whole window. The fold reparents a streamed delta message to its durable
  settlement turn, adopts a split `part0` only while the provisional stream id
  is unsettled, creates a separate part for `part1`, moves attempts and drops
  empty implicit scaffolding turns. Earlier history is
  bounded to 50,000 retained events by default
  (`UNLIMITED_EARLIER_EVENTS` opts out), and service-layer user strings have
  Chinese and English variants.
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
  `src-tauri/src/lib.rs`). The content WebView's top-level navigation is guarded
  to the configured server origin, an origin explicitly authorized by the
  packaged Connect screen, or local app pages; external http(s) links go through
  the opener plugin. Both shells also check committed page loads and replace a
  disallowed top-level page with the local Connect page. Because wry does not
  expose every navigation before commit (notably POST 307/308 redirects), a
  disallowed request can begin or briefly commit before that replacement; the
  guard is defense in depth, while the remote capability's ACL remains the
  security boundary. A monitor thread starts the Connector only when
  the content WebView is on the configured server's signed-in workspace. A
  stored token is reused only when the shell-owned pairing record
  (`connector-pairing.json`, written mode 0600 on Unix-like hosts) names that
  server and the Connector state records the token for that origin; a fresh machine may
  pair automatically on that origin, while a token without a matching record
  or a record for another server blocks auto-start until an explicit
  reconnect/re-pair. The monitor retries failed starts with capped exponential
  backoff (12 seconds to 120 seconds), checks that the sidecar is available
  before minting a pairing code, and its pairing-code HTTP request has a
  15-second total/10-second connect timeout. Monitor retries, start and manual
  reconnect share a serialized attempt guard, so attempts cannot mint duplicate
  pairing codes or spawn two sidecars (the monitor skips contention and a
  manual retry receives an already-in-progress error). Exit-time server
  persistence requires a configured server URL and ignores login, register,
  portal, `/api/`, `/auth/`, asset, `/sw` and local pages, so a signed-out
  page is never repromoted as the saved server. It stops the Connector on sign-out;
  changing the
  server stops the Connector and requires an explicit reconnect/re-pair. The local settings page
  has a **本机 Connector** pane for status and reconnects; on Unix-like hosts
  settings and pairing files are written 0600, while Windows stores them under
  the per-user app config directory ACL.
- The Android build uses the same Tauri project but sets `externalBin` to an
  empty list: it has no Connector sidecar and is a viewer/controller. It starts
  on a local Connect screen and then loads the configured Server's web client.
  The Tauri navigation plugin hook enforces the same top-level navigation
  allowlist on Android as on desktop (configured/authorized server origins and
  bundled local pages only), and the committed-page fallback above applies.
  Android OAuth callbacks are persisted in app-private `SharedPreferences` with
  a 10-minute pending TTL, synchronous `commit()`, cleared launch-Intent data
  and a bounded set of up to 8 consumed SHA-256 fingerprints kept for 24 hours.
  Delivery uses a per-handoff token, a 2-second independent watchdog and a
  1.5-second probe fallback, waits for the loaded local Connect page, matches
  only
  `http://tauri.localhost/connect.html` (port 80) or
  `tauri://localhost/connect.html`, and clears the pending receipt only after
  the page confirms `ok`/`reload`. Every OAuth callback (valid, invalid or
  cancelled) supersedes any previous callback/exchange and pending navigation;
  register, Google and login async chains re-check the navigation sequence
  after every await. Native Google sign-in is single-flight across
  `remember_server`, `sign_in` and token exchange, with the browser fallback
  used only for the current attempt. Exit-time server persistence runs only on
  desktop (Android
  avoids `Webview::url()` on Exit and records trusted origins from the Connect
  page instead).
  Android's generated manifest and network security config disable cleartext
  traffic by default, allowing `http://` only for `localhost`, `127.0.0.1`
  (not `::1` or other loopback aliases) and the app-local `tauri.localhost`
  asset origin that serves the bundled pages; the Connect screen accepts
  `http://` only for `localhost`/`127.0.0.1`, requires HTTPS for LAN servers and
  defaults bare LAN hosts to https.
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
     driver cannot honor. Codex and DSH creation can fall back to a bound ACP
     driver under the same pre-delivery rule, preserving the native capability
     set for fallback decisions. DSH creation uses the DSH Web controller when
     the request carries selection or attachments (or headless control is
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
(for example legacy Codex logs and ACP). DSH v4 records turn/start and turn/end explicitly:
the converter maps DSH's `TurnEndReason` union onto the canonical
`completed`/`aborted`/`interrupted`/`error`/`max_tokens` reasons, keeps the
readable error message for a failed model turn (for example `429 RATE_LIMIT`),
and opens a new turn for a synthetic continuation that has no human user
message. An actively running native turn stays open across a scan.

DSH live streaming derives provisional `assistant/delta` step ids from the
durable turn key: `native-turn:<n>` when the turn was opened by a `turn_start`
boundary with a native turn, otherwise the positional `turn:<n>` fallback.
Transient deltas therefore match the durable `step/start` and assistant
settlement ids, avoiding phantom steps and hidden final answers in
completed-turn folding; existing affected DSH windows are rematerialized and
stale transient deltas dropped.

For Codex, rollout `event_msg` `task_started`, `task_complete` and
`turn_aborted` markers (with `turn_id` and started/completed timestamps) plus
per-item `turn_id` are authoritative; the SQLite history fallback reads
`thread_turns` and `thread_items.turn_id`. The converter emits explicit
`turn/start`/`turn/end` per native turn, maps interrupted/aborted outcomes to
`aborted` and failed outcomes to `error`, keeps an in-progress running turn
open, and emits steer input recorded within that turn as additional user input
without opening a new turn. It falls back to the legacy positional fold only
when turn metadata is absent. Interrupted user turns stay separate from later
automation or heartbeat runs instead of merging into one long turn.

Top-level rollout `response_item` user messages beginning with
`<external_automation_run` or `<heartbeat` are captured as `automation_input`
items carrying only automation name/ID metadata (`Automation:`,
`Automation ID:` or `<automation_id>`); raw instructions are not stored or
rendered. The converter emits a user/message input bubble labeled
`自动化任务：<clean thread name>` before assistant/tool events, falling back
through `automationName`, `automationId`, then `自动化任务`, and skips it when
the turn also has a real `UserMessage`.

Codex display normalization removes every complete
`<heartbeat>...</heartbeat>` block anywhere in assistant text (leading,
trailing, embedded or multiple, case-insensitive), keeping the surrounding
report text without appending the embedded message a second time. When only
heartbeat blocks remain it extracts their `<message>` text (dropping the item
when none remains); literal or unclosed `<heartbeat` text is left untouched.
Balanced `::inbox-item{...}` remark directives are stripped afterward with
quoted-string awareness, and synthetic user prompts (`<external_automation_run>`, `<heartbeat>`,
`<turn_aborted>`, and environment/skills/permissions blocks) in both rollout
and SQLite paths. A leading Codex attachment preamble and a standalone
`## My request:` line are required before trimming to the request text (LF or CRLF);
ordinary Markdown containing that heading is preserved. Automation threads
remain visible as conversations with clean titles, the labeled automation
input and cleaned message text rather than merging into user chat. Scan summaries,
SQLite discovery and SQLite history use `state_5.sqlite` `threads.name` (or a
non-synthetic `first_user_message`) when the raw title is empty, a
heartbeat/automation prompt or a generic `Codex session …` fallback, while
normal titles are preserved.

The Connector's SQLite cache stores each parsed item with its content hash,
revision and ordinal. When a full DSH cache rebuild encounters unchanged items,
it carries over the old revision but never the old ordinal: freshly assigned
ordinals remain in place so newly inserted turn boundaries and generated items
sort ahead of the events they delimit instead of folding a continuation turn
into the previous turn. For Codex the cache also persists session
`native_turns_json` and item `turn_id`; the one-time
`native-turns-titles-automation-v2` normalization clears cached Codex
offsets/items so existing sessions (including automation inputs) are
re-parsed and refreshed or rematerialized as needed.

DSH can persist an ordinary session before its first prompt. The Connector
reports `dsh_blank` when a supported, readable native log contains only known
initialization or selection records. An inbox entry, command, turn, explicit
title, or unknown record keeps the session visible; a missing or unreadable log
is not evidence that a session was blank. The Server omits classified drafts
from list and metadata search before pagination unless AW retains conversation
events or active/retryable queued work. It neither deletes nor archives the row;
its direct address is unchanged. On the first scan by an upgraded Connector,
existing native drafts are reclassified; the same row becomes visible after
the next scan that finds real activity. Untitled DSH conversations use the
first prompt where available, otherwise a short ID without the `session-` prefix.

DSH Web is the optional loopback driver for the DSH Native Store. It exchanges
the DSH Web launch token from `web.log` for an API cookie, reads the model
catalog from the 0.3 `models/catalog` Remote (falling back to the legacy
`session/modelCatalog` endpoint for older hosts), and uses the DSH Web session
controller for prompts, steering (`session/prompt` with `mode=steer`),
attachments and session creation when the request needs a model/effort
selection or attachments (or headless control is unavailable), and answers the
event-stream waterfalls that surface approval and question notices. A stable
client message id is passed as the prompt `requestId`, DSH Web's native dedupe
key, so a redelivered queue prompt does not start a second turn. UUID request
ids are kept verbatim; other stable ids (for example queue `req_...` ids) map
to a deterministic UUIDv5 instead of a fresh random UUID. DSH Web ownership is
persisted before the prompt is sent, and a Web-owned session fails closed when
DSH Web is temporarily unavailable instead of falling back to the CLI or
bridge. When configured, the opt-in DSH Desktop bridge owns DSH prompts for
sessions not already owned by DSH Web instead of the CLI; a configured bridge
that fails does not silently fall back to a second writer. The bridge uses the
stable client message id as the dedupe key where available, supports Stop
through the protocol-2.x `interruptSession` RPC with the platform and native
session identities, and keeps an accepted turn pending until the native
session settles or a 30-minute timeout expires.

DSH event ids derive from the native turn and item identity, so a rescan or a
reordered cache does not change the identity of an already-published event.
Claude Code uses the same approach: user turns anchor to transcript item ids,
and steps anchor to native `message.id` values; ACP uses optional `messageId`
values on session updates, `toolCallId` for tools and content-addressed raw
item ids. ACP agents that omit message ids keep the session-scoped positional
fallback. A split assistant settlement gives `:part0` its own event id while its
`MessageId` stays the logical streamed message identity (later parts use their
part ids), so the first part settles the live bubble in place. ACP durable
events are enqueued before streaming deltas. A chunk carrying a native
`messageId` can adopt/rekey the current positional message or a positional
segment suspended by a tool call into one identity-locked item; id-less chunks
emitted after a tool boundary start a fresh positional item after the tool,
preserving event order, instead of merging back into the pre-tool item. Only
identity-locked assistant messages stream deltas, so a later `messageId` can
begin streaming without leaving duplicate partial bubbles. The ACP
completion's `LastMessage` is computed from the active prompt's current user
item after any such rekey. While a prompt is running, a non-identity-locked
ACP assistant settlement is withheld across tool-call boundaries (live tool
events still flow) and finalized only at an identity/turn boundary, so
suspended positional segments can be rekeyed without truncating or splitting
the message. Source ordinals and
numeric turn/step indexes are unchanged. When a connector changes its identity
scheme, the Server ignores a replayed event
whose `(type, source_ordinal)` already exists under a different `event_id`, so
the retained row stays authoritative instead of appending duplicate
boundaries or messages; genuinely new native positions still append.
The scanner recognizes `session.vN.jsonl` and `session.vN.jsonl.zstd`; known
versions it cannot parse (for example a future v5) are reported by `doctor`
instead of being treated as missing, and scan/walk errors keep the previous
session state rather than fabricating missing rows.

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
`GET /api/v1/connector/ws` with their paired token in the `Authorization:
Bearer` header; query-string tokens are not accepted.

The browser socket is bound to the device claimed by its access token or
realtime ticket: the credential device is authoritative, so a differing client
`auth.device_id` is ignored and no client device is provisioned; a claimed
device that does not exist is rejected (legacy credentials without a device
claim keep the old viewer-provisioning fallback). A realtime ticket is valid for
60 seconds for consumption only, and its expiry is checked at WebSocket
authentication; the established ticket-authenticated socket is not closed at
that ticket lifetime. The idle auth watcher revalidates at
`min(30s, access-token expiry)`, and transient store errors during revalidation
keep the socket open rather than reporting it as expired.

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
`host.metrics.v1`, `host.metrics.details.v1` and `events.materialization.final`,
plus the optional section
capabilities `host.metrics.docker`, `host.metrics.gpu.nvidia`,
`host.metrics.gpu.ascend` and `host.metrics.gpu.dcu`.

### Subscribe ordering and backpressure

- A subscription is registered inactive while its initial snapshot or replay is
  read and sent. Live broadcasts append to a bounded pending buffer (256 frames
  or 2 MiB) without waiting on the socket, so a slow subscriber cannot stall
  ingest; an overflow closes that socket with a policy-violation status so the
  client reconnects and resyncs rather than silently skipping events.
- The subscribe handler sends the snapshot/replay and its non-timeline
  `runtime`/`queue` frames first, then atomically activates the subscription and
  flushes pending frames in order. Events at or below the snapshot/replay
  watermark are filtered, so a live broadcast cannot duplicate or overtake
  initial content.
- Outbound event frames are chunked to both the event-count chunk and the
  byte budget derived from `WAYSTATION_MAX_FRAME_BYTES`.
- Tail materialization is guarded by a priming gate with per-subscriber claims.
  A Connector advertising `events.materialization.final` completes only on
  `EventBatch.Final`, with a 10-second initial/escape timeout extended on chunks
  and an in-flight watchdog. On watchdog expiry with a stuck chunk the gate is
  removed immediately without DB I/O, a repair obligation/epoch is recorded in
  memory and a bounded-retry worker persists `needs_repair`; no unlocked
  fallback snapshot is broadcast. Reset/rebuild and a new gate are deferred
  while the old multi-chunk stream is still open, until its `Final`
  (Final-capable), idle/quiescence (legacy) or Connector loss ends it; old
  chunks and `Final` never close or clear the repair gate, after which repair
  resets/materializes with a `Final` snapshot. A successful `Final` clears
  speculative `needs_repair` only while the gate still exists, the repair epoch
  is unchanged and no watchdog repair is owed. An accepted materialization
  request re-arms the initial timeout/generation. A legacy Connector without that capability
  completes once the last chunk has been idle for about two seconds. The
  no-relay full-backfill fallback and the last failed
  subscriber publish a non-pending snapshot; releasing one subscriber's claim
  does not open another subscriber's gate. On Connector reconnect the Server
  resumes subscribed sessions: empty windows are re-armed for materialization
  and healthy windows get a tail reconcile.
- When ingest or materialization reports an identity conflict (including an open
  step re-described under a new scoped id), the Server marks
  `session_event_coverage.needs_repair`, resets the window and requests
  materialization immediately for active subscribers. Replay and identity
  checks only run against retained events, so materializing an empty window is
  not mistaken for a replay.
- Every session-log writer (Connector ingest, server state events, window
  reset/repair and GC drop) takes a per-session lock from a reference-counted
  registry; the lock is held across commit and broadcast so subscribers observe
  strictly increasing seq. `WindowForClient` reads the session, coverage, turn
  index and events in one repeatable-read transaction, and the ingest worker
  cannot retire a queue while a producer is enqueueing into it.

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

- Connector synthesis ranks `step/end` after `tool/call`, `tool/result` and
  `unknown_native` items and before `turn/end`, preserving tool ordering when a
  tool is the last item in a turn.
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
- `session_event_coverage.needs_repair` also records identity/replay conflicts
  detected during ingest; repair is single-flight per session, and if the
  materialization request cannot be delivered the flag remains set for the
  next reconnect or subscribe. On Connector disconnect, the Host's busy session
  runtimes are unconditionally downgraded to `interrupted` under the
  per-session write lock while the Host is offline, stamped with server time
  and source `server` (migration `028_session_runtime_source.sql` adds
  `session_runtime.source`). A connector-authored runtime update overwrites a
  server-sourced interrupted row regardless of clock skew; `interrupted` is
  dispatchable for the queue once the log has no open turn.
- Terminal `turn/end` and `step/end` events must reference a start retained in
  the log or accepted earlier in the same batch. The ingest guard drops a
  terminal boundary whose start is missing (and drops events belonging to a
  turn/step start that it rejected as an identity-scheme conflict), the client
  fold ignores stray terminal events instead of synthesizing an empty turn,
  and a retained window containing an orphan end is treated as damaged and
  re-materialized from the native session.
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
| Audit | `audit_events` (append-only, user-scoped reads; pruned by `WAYSTATION_AUDIT_RETENTION`) |
| Hosts and pairing | `connectors`, `pairing_codes`, `harnesses` |
| Sessions and events | `agent_sessions`, `session_events`, `session_turn_index`, `session_event_coverage`, `session_runtime`, `session_view_sync`, `session_files`, `session_aliases` |
| Queue | `session_queue`, `session_queue_assets` |
| Command and attachments | `commands`, `attachments` |
| Push and monitoring | `push_subscriptions`, `host_metrics_latest` |

Redis is used only for presence TTLs and rate-limit counters. Losing Redis never
loses user data; the Server falls back to its bounded in-memory rate limiter and
remains ready. Redis rate-limit calls time out after 200 ms and a 5-second
circuit breaker sends traffic to the in-memory fallback after a failure.

Applied migrations are recorded in `schema_migrations` with a SHA-256 checksum
of the embedded SQL. Startup takes a PostgreSQL advisory lock, backfills
legacy rows without checksums, and refuses to start if an applied migration's
checksum no longer matches the embedded file. Migration scripts are split with
a PostgreSQL-aware splitter (quoted strings/identifiers, comments and
dollar-quoted bodies). Migration `027_session_event_identity_indexes.sql` adds
composite `session_events` indexes for retained identity lookups by turn, step,
message and call id; `029_session_event_source_ordinal_index.sql` adds the
`(session_id, type, source_ordinal)` index;
`026_session_window_repair.sql` adds the
`session_event_coverage.needs_repair` recovery flag, and
`028_session_runtime_source.sql` adds `session_runtime.source` (default
`connector`, legacy interrupted disconnect rows marked `server`).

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
The audit log is stored in PostgreSQL and included in database backups.
The Server prunes it using `WAYSTATION_AUDIT_RETENTION` (default `720h`, `0`
disables pruning). There is no separate audit export job.

## Security boundaries

- The Server never runs agent processes; the Connector does, with the
  permissions of its OS user.
- The Server serves regular static files through the configured web root,
  without following symlinks outside it. Verification emails encode the body
  separately from the headers and use the SMTP envelope for the recipient.
- Host downloads grow the response only from bytes read within the chunk limit.
- Connector file access is limited to configured workspace roots and the
  selected session's working directory, enforced with symlink-safe `os.Root`
  containment. The batch file stat request has no session id and uses workspace
  roots only.
- Browser sessions use HttpOnly cookies; access tokens are signed JWTs, and
  refresh/connector tokens are stored hashed. Access tokens are rejected after
  their device is revoked, and v2 WebSocket authentication is bound to the
  device claimed by the token or ticket: the credential device is authoritative,
  a differing client auth-frame device is ignored without provisioning, and a
  missing claimed device is rejected. Ticket expiry is checked only when the
  ticket is consumed at authentication. A signed-out or login/portal/API/asset
  content URL is never persisted as the saved server.
- Portal login/registration share the API rate limits, and rate limiting never
  lets a slow or down Redis stall requests: calls are bounded to 200 ms and fall
  back to memory after a failure.
- Connector WebSockets authenticate only with `Authorization: Bearer`; push
  subscription endpoints must be https on an allowlisted push-service host and
  are revalidated before every delivery (invalid stored rows are dropped);
  static responses carry `nosniff`, a referrer policy and a non-script CSP.
- The desktop content WebView is navigated only within the configured (or
  Connect-authorized) server origin and local pages, its remote Tauri capability
  grants only scoped `opener:allow-open-url` plus the Notification permission
  check/request/notify commands injected by Tauri's notification plugin, and the
  shell only starts the Connector when the content origin matches the
  configured server; a stored token is reused only when the shell-owned pairing
  record names the same server and the Connector state records a token for that
  origin. Committed disallowed navigations are replaced with the local Connect
  page, but a request can briefly begin or commit before replacement (for
  example a wry POST 307/308 redirect), so the navigation guard is defense in
  depth; the capability/ACL is the boundary. The Connector's own token check
  also refuses an origin-less or mismatched `state.json` token for an explicit
  server. On Unix-like hosts settings and pairing files are 0600; Windows relies
  on the per-user app config directory ACL.
- The Android build disables cleartext traffic except for `localhost`,
  `127.0.0.1` (no `::1` or other loopback aliases) and its app-local
  `tauri.localhost` asset origin, and the Connect screen requires HTTPS for every
  other server. The Connect screen's automatic resume falls back to the
  credential form after 12 seconds even if an IPC step stalls.
- Child agent and ACP processes get a filtered environment without
  `WAYSTATION_*` variables, so control-plane credentials are not exposed to
  prompts or tools.
- The Connector's state directory contains its bearer token (`state.json`, mode
  0600 on Unix-like hosts), its runtime status (`status.json`, same mode) and
  its local index; Windows relies on the per-user state directory ACL. They
  must be protected like any credential.
- The login portal and the client are same-origin. A separately hosted client
  must be added to `WAYSTATION_ALLOWED_ORIGINS`.
- A best-effort audit log records authentication, pairing, Host, queue, asset,
  file-download, push, session-archive and WebSocket-command actions with
  user-scoped reads, anonymous logout is rate-limited and not audited, and rows
  older than the configured audit retention (`WAYSTATION_AUDIT_RETENTION`,
  default 720h) are pruned. It is not complete security telemetry, has no
  admin-wide API, and failed-login rows (null user) are not listable.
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
- Full-text transcript search: session search covers titles, working
  directories, native session ids and harness/host metadata only.
- Audit-log export or an administrator-wide audit view.
- A completion/status subscription RPC for the DSH Desktop Bridge; Stop calls
  `interruptSession`, while turn completion still relies on the native session
  scan or the 30-minute pending timeout.
- Native message identities for ACP session updates that omit message ids;
  those items keep session-scoped positional ids.
- A session-scoped working directory on the host-file batch stat request; the
  request carries no session id and stays bounded to workspace roots (downloads
  still honor the selected session's working directory).

## Related documentation

- [Documentation index](README.md)
- [Getting started](getting-started.md)
- [API and realtime protocol](api.md)
- [Development](development.md)
- [Contributing](../CONTRIBUTING.md)
- [Durable send queue](queue.md)
- [Host monitoring](monitoring.md)
- [Host files](files.md)
- [Configuration](configuration.md)
- [Operations](operations.md)
- [Security](security.md)
- [Changelog](CHANGELOG.md)
