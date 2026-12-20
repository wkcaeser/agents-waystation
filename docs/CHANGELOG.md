# Agents Waystation changelog

[简体中文](CHANGELOG.zh-CN.md)

This is the repository's chronological record of feature changes and their
reasons. Add a dated entry under **Unreleased**, newest first, then group entries
under the released AW version when shipped. In the same change, update the
[current project feature architecture](architecture.md#current-feature-map)
or its relevant feature detail. Use the [release notes](releases/v0.1.1.md)
for version-specific downloads and installation instructions.

## Unreleased

### 2026-12-20 — Review follow-up hardening

An adversarial review of the control-plane refactor found edge cases left by
the changes above. These follow-ups close them without changing the WTP v2
wire shape:

- **Server trust, authentication and resource limits.** With
  `WAYSTATION_TRUST_PROXY=true`, the Server now uses only the rightmost
  validated `X-Forwarded-For` hop (the single trusted proxy's peer address), so
  a client-supplied prefix cannot spoof rate-limit or audit IPs; the deployment
  example overwrites `X-Forwarded-For` with `$remote_addr`. API and portal
  logout routes are per-IP rate-limited (30/min), anonymous logout writes no
  audit row, and `WAYSTATION_AUDIT_RETENTION` (default `720h`) prunes old audit
  rows on the periodic GC. Push endpoint validation is repeated before every
  delivery and invalid stored rows are dropped. Open WebSocket v2 connections
  revalidate token expiry and device revocation on a 30-second ticker, on
  non-command frames (throttled) and on every command. Blocking `ws.Close`
  handshakes run asynchronously outside hub/session locks; runtime-frame
  broadcasts serialize with window writes; missing `/assets`, `/plugins` and
  `/shell` files return 404 instead of SPA HTML; `isTauriOrigin` matches the
  portal's strict Tauri origins.
- **Connector provenance and delivery correctness.** `Pair()` persists the
  explicit `serverUrl`; a stored token is refused when the resolved server does
  not match its provenance, and `doctor` reports the same mismatch. Stop
  requests are command-sequence scoped so a Stop no longer pre-cancels a later
  `session.send`. Outbox retry/queued heads block all later batches for the
  same session (including already-queued retried heads), live frames persist as
  a session backlog during retry backoff, and stale retry entries are pruned.
  DSH Bridge pending runs persist their platform/native IDs in the local index
  so Stop still calls `interruptSession` after a Connector restart; bridge
  settlement/timeout clear `pendingReply` and metadata-only file updates no
  longer settle a turn. Materialization chunks carry `Final=true` only on the
  last chunk. ACP streaming publishes growing assistant text only as transient
  deltas and emits one final stable split-part settlement; live/replay ACP user
  turns adopt the same `messageId`, mid-stream IDs rekey the active item, and
  step IDs are turn-scoped. Scanner missing detection is scoped to failed
  paths/directories rather than freezing globally; child environment filtering
  is case-insensitive for `WAYSTATION_*`; stale DSH Bridge doctor messages were
  corrected.
- **Server ingest/window repair.** Identity conflicts on split-message families
  no longer accept a tail while dropping `part0`: conflicting parts are
  rejected together and `session_event_coverage.needs_repair` (migration
  `026_session_window_repair.sql`) drives the existing reset/re-materialization
  repair path. Shifted stable-identity full replays are detected across
  `turn_id`/`step_id`/`message_id`/`call_id` and request repair instead of
  appending a duplicate newest turn. Repair detection also catches an open turn
  older than newer complete turns. Tail materialization failures send a
  refreshed non-pending snapshot; multi-chunk materialization only ends priming
  on the `Final` batch.
- **Read-cursor acknowledgements.** `MarkSessionRead` now casts the submitted
  `seq` to `bigint` explicitly. The previous `GREATEST($3, 0)` let PostgreSQL
  infer `int4`, so every read acknowledgement for a session using the
  `1,000,000,000,000` sequence base failed parameter encoding and returned
  500; the handler now accepts and clamps full-width sequences.
- **Web client reliability and deep links.** Auth recovery now distinguishes
  real 401/auth failures from network errors and 5xx: transient failures keep
  the session and schedule the normal reconnect backoff instead of redirecting
  to login. Legacy `turnId:""` orphan ends no longer overwrite the previous
  turn; failed optimistic commands invalidate the cached view; empty snapshot
  application bumps the event-log revision and clears the prepend-limit flag;
  reconnecting sockets close/detach old sockets and ignore stale frames; the
  slot watchdog reports a slow declaration once without permanently closing
  the canonical `slots.inject` subscription; user selection wins over an
  in-flight deep-link canonicalization; push notification clicks validate
  same-origin targets and translate legacy `/?session=<id>` URLs to `/s/<id>`;
  the Connect page ignores `?server=`, stores `SERVER_KEY` on registration,
  calls the local-only `remember_resume_server` resume grant, and refuses to
  navigate if shell authorization is rejected. `index.html` no longer claims
  to hide Tauri's non-configurable `__TAURI_INTERNALS__`; the scoped remote ACL
  is documented as the security boundary.
- **Desktop and Android shell trust.** Connector token reuse now requires both
  the shell pairing record and `state.json`'s token `serverUrl` to match the
  configured origin; a pairing record is synced only after that provenance
  exists, so a failed re-pair cannot present the old server's token to a new
  server. The navigation guard runs as a Tauri plugin for all webviews
  (including Android's config-created main WebView), and
  `authorize_navigation`/`remember_server`/`remember_resume_server` are
  local-page-only under Tauri's ACL and accept only shell-known origins;
  they avoid `Webview::url()` because Android's UI-thread event loop can
  deadlock on the main-pipe wait. Logout revokes the session on
  whichever configured/authorized origin the content WebView is actually on.
  The shell rejects non-loopback plain HTTP (loopback `localhost`/`127.0.0.1`
  only, matching Android and the Connect page), clears legacy LAN HTTP
  settings, and uses the WebKit origin for macOS/iOS local pages.
- **Documentation consistency.** Architecture, security, configuration,
  operations, desktop, Android, API, README and changelog now agree on shared
  HTTPS/loopback policy, `base-uri 'self'` for deep links, ACL-based remote
  sandboxing, Unix-0600 vs Windows ACL file protection, rightmost trusted proxy
  IP handling, push send-time validation, audit retention and the Android
  navigation guard.

### 2026-12-20

A control-plane hardening refactor tightened delivery truthfulness, concurrency,
authentication and client reliability without changing the WTP v2 wire shape.

- **Realtime delivery and ordering.** Browser subscriptions now buffer live
  broadcasts in a bounded pending queue (256 frames or 2 MiB) while the initial
  snapshot or replay is sent, activate atomically, and flush the buffered frames
  in order after the snapshot/runtime/queue frames; an overflow closes the
  socket so the client reconnects and resyncs instead of silently missing
  events. Event frames are split to a byte budget. Session-log writers take a
  per-session write lock from a reference-counted registry instead of sharing a
  fixed stripe table, hold it across commit and broadcast, and window reads run
  in one repeatable-read transaction; reset and drop take the same lock, the
  ingest worker's idle-retirement race is closed, and server state events are
  ordered with ingest. Noisy fetch logging moved to debug.
- **Truthful command delivery.** A Connector writer that cannot accept a frame
  now reports failure, so commands are not marked dispatched and queue rows
  revert to queued instead of disappearing. Command results are applied only
  for the reporting Connector's Host and user; host-file stat waiters are
  always cleaned up; a failed subscribe releases priming.
- **Boundary migration safety.** A connector identity-scheme replay can
  introduce new-id start events that conflict with retained rows while a
  closing boundary moves to a fresh source ordinal. The Server now drops
  events belonging to a rejected turn/step start and rejects orphan
  `step/end`/`turn/end` boundaries whose start is absent; the client fold
  ignores stray terminal events instead of synthesizing an empty completed
  turn, and orphan-end windows are marked damaged and re-materialized from the
  native session.
- **Authentication, rate limits and transport hardening.** Portal login and
  registration form posts now share the API's per-IP rate-limit scopes, the
  Connector WebSocket accepts only `Authorization: Bearer` (the legacy
  `?token=` query form is gone), and access JWTs are rejected once their claimed
  device is revoked on both REST and WebSocket paths. Redis rate-limit calls
  time out after 200 ms and open a 5-second circuit breaker that falls back to
  the bounded in-memory limiter. Static responses send `X-Content-Type-Options:
  nosniff`, a `Referrer-Policy`, and a non-script CSP (`frame-ancestors`,
  `object-src` `'none'`; `base-uri 'self'` so the client's `<base href="/">`
  resolves `plugins/` and `shell/` from the origin root on `/s/<id>` deep
  links, while portal and Google pages keep `base-uri 'none'`). Push
  subscriptions validate that the endpoint is an https URL on an allowlisted
  push-service host (configurable with
  `WAYSTATION_PUSH_ALLOWED_ENDPOINT_HOSTS`); follow-up delivery revalidates
  stored endpoints. The queue-depth metric is one
  unlabeled gauge instead of a per-session series.
- **Migrations.** `Migrate` now holds a PostgreSQL advisory lock, records a
  SHA-256 checksum for every applied migration in `schema_migrations`, backfills
  legacy rows, and refuses to start when an applied migration's checksum no
  longer matches the embedded file. Migration scripts are split by a
  PostgreSQL-aware splitter that respects quoted strings/identifiers, comments
  and dollar-quoted bodies.
- **Sessions API.** `GET /api/v1/sessions` accepts `query` (alias `q`), `limit`
  (default 100, maximum 200) and an opaque `cursor`, returns
  `{sessions, nextCursor?}` with keyset pagination, and searches titles, working
  directories, native session ids and harness/host metadata. Archived sessions
  and disabled harnesses stay excluded; transcripts are not searched.
- **Audit log.** Migration `025_audit_events.sql` adds `audit_events`, and the
  Server writes best-effort audit rows for authentication, pairing, Host, queue,
  asset, file download, push, session archive and WebSocket command actions.
  `GET /api/v1/audit` lists only the signed-in user's events, optionally
  filtered by exact action, newest first with a cursor. There is no retention
  job in this change (follow-up retention uses `WAYSTATION_AUDIT_RETENTION`);
  failed-login rows carry a null user id and are not exposed by the user-scoped
  API.
- **Connector DSH and delivery correctness.** DSH Web ownership is persisted
  before a prompt and a Web-owned session now fails closed instead of falling
  back to the headless CLI or Desktop Bridge when Web is temporarily
  unavailable. The Desktop Bridge 2.x `interruptSession` RPC backs Stop for
  bridge-owned turns with the platform and native session ids: success
  releases the pending run, while failure leaves the pending turn/timer
  intact and returns a mapped error. An accepted bridge turn stays pending
  until the native session settles or a 30-minute timeout. Non-UUID DSH Web
  request ids map deterministically to UUIDv5, the Bridge prefers the stable
  client message id, and the outbox retries retryable rejections with bounded
  exponential backoff while preserving per-session order. Child agent
  processes inherit a filtered environment with every `WAYSTATION_*` variable
  removed.
- **Stable event identity for Claude Code and ACP.** Claude user turns anchor
  to transcript item ids and assistant/tool steps anchor to native `message.id`
  values; ACP uses optional `messageId`/`message_id` on session updates,
  `toolCallId` for tools and content-addressed raw item ids. Agents that omit
  message ids keep the session-scoped positional fallback. Source ordinals and
  numeric turn/step indexes are unchanged. The Server ignores a replayed
  native event whose `(type, source_ordinal)` already exists under a different
  `event_id`, so a connector identity-scheme migration does not append
  duplicate boundaries or messages into an existing retained window.
- **Connector files, lifecycle and caching.** Host file open/stat go through
  `os.OpenRoot` containment, so symlink and traversal escapes are rejected;
  the batch stat uses workspace roots only because its protocol request carries
  no session id (downloads still honor the session working directory). Session
  snapshots are copy-on-write, publication locks are per session, `Close`
  cancels active runs and stops ACP, notices and tracked background work, the
  DSH watcher recognizes `session.vN.jsonl(.zstd)`, scan errors no longer
  fabricate missing sessions, unsupported DSH versions are reported by
  `doctor`, and DSH event ids use native turn/item identity. The local SQLite
  cache is pruned hourly, `status.json` (0600) records connection, scan,
  watcher and outbox health, `doctor` checks DSH Web/Bridge/ACP/watcher/outbox,
  and an optional `--notice-max-wait` / `WAYSTATION_NOTICE_MAX_WAIT` caps
  no-TTL approval/question notices. Capability routing preserves the native
  capability set for Claude/Codex/DSH ACP fallbacks. Published-event pruning
  can cause a later replay, which the Server deduplicates by event id.
- **Web client.** `aw-services.client.ts` was split into a small entry module
  and focused modules under `src/apps/client/src/aw-services/`; slot
  registration uses the stock `slots.inject` lifecycle with a bounded watchdog
  and teardown instead of long retry timers. The browser push enable/disable
  control is now reachable from the account settings dialog, active sessions
  synchronize with `/s/<id>` (`pushState`/`replaceState`/`popstate`, including
  alias canonicalization), dialogs trap focus and restore it on Escape, file
  paths and host rows are keyboard operable, and session search uses the new
  REST search endpoint with abort handling and a short page cache. Fatal auth
  and protocol errors stop reconnect loops, single-flight refresh handles one
  401 cycle, terminal unauthorized redirects to login, and a protocol mismatch
  is terminal; transient 1008 closes still reconnect. Streaming work caches
  folded view models, coalesces transient deltas to 33 ms, hashes entry
  signatures instead of stringifying whole windows, and bounds retained earlier
  history at 50,000 events by default (`UNLIMITED_EARLIER_EVENTS` opts out);
  service-layer user strings are bilingual, and `?bootAudit=1` waits for the
  `aw.services` context.
- **Native shells and Android.** The desktop content WebView guards top-level
  navigation to the configured/authorized server origin or local pages, and the
  remote Tauri capability is reduced to the scoped `opener:allow-open-url` grant
  plus only the notification permission-check/request/notify commands needed
  by Tauri's injected Notification shim (`core:default` and the rest of
  `notification:default` are removed). Connector
  auto-start/pairing requires the content origin to match the configured server
  and uses a shell-owned `connector-pairing.json` (0600) record so a stored
  token is reused only for the server that issued it; changing the server stops
  the Connector and requires an explicit reconnect or re-pair, and
  settings/pairing files are written 0600. Android rejects
  cleartext by default through a generated `network_security_config` that
  permits `http://` only for `localhost`/`127.0.0.1` servers and the app-local
  `tauri.localhost` asset origin (bundled pages), and sets
  `usesCleartextTraffic=false`; the Connect screen rejects non-loopback
  `http://`, requires HTTPS for LAN servers and defaults bare LAN hosts to
  https. LAN `http://` deployments must move to TLS or a tunnel.
- **Build, vendor integrity and CI.** Production client builds exit non-zero
  when first-screen gzip exceeds 2 MB unless `--allow-budget-overrun` is
  passed; `--dev` only warns. The vendored DSH final tree is recorded in
  `vendor/dsh/INTEGRITY.json` and verified offline before every build by
  `scripts/check-vendor-integrity.mjs` (and `make check-vendor`), while
  `make check-vendor-replay` re-mirrors npm and replays patches into a temporary
  directory. The Makefile adds `test-race`, `check-vendor`,
  `check-vendor-replay` and `check-boot`; `make check` includes vendor
  integrity and budget-gate tests. CI adds race tests (PostgreSQL), a
  desktop/phone Playwright boot audit and the vendor replay job; the new
  `e2e.yml` runs the full Playwright suite only on manual dispatch on the
  self-hosted `waystation-e2e` runner.

## 0.1.1 preview — 2026-12-20 refresh

### 2026-12-20

- Fixed the active reasoning indicator in the embedded DSH Web client to show
  the Agents Waystation glyph while keeping the stock running status, timer,
  and holding behavior. The chat component renders this glyph separately from
  the sidebar and hero brand slots; the build fails if the upstream render site
  changes, so a future vendor upgrade cannot restore the whale unnoticed.
- Added a living inventory of embedded DSH Web changes and client features,
  an architecture diagram, and a feature-by-feature upgrade checklist. This
  makes DSH compatibility changes visible and checkable even when the new
  upstream bundles build and boot successfully. The architecture, client
  inventory, upgrade checklist, and Change Log have English and Simplified
  Chinese editions.

## 0.1.1 preview — 2026-12-19

The first release recorded in this repository's history is [`v0.1.1`](https://github.com/wkcaeser/agents-waystation/releases/tag/v0.1.1).

- Shipped the self-hosted Server and Connector with WTP v2 session streaming,
  synchronization and durable queued sends for Codex CLI, Claude Code, DeepSeek
  Harness and ACP agents. Native session files remain authoritative; the Server
  mirrors events and can rebuild damaged windows.
- Embedded DSH Web `0.3.0-rc.3` with a reproducible package/shell mirror,
  replayable changes for direct chunk URLs, failed queue rows and steering
  gates, and AW's own protocol/session, workspace and branding adapters.
- Added Host-backed harness/model selection, including live Codex catalogs,
  provider grouping/search and a phone picker sheet. Kept Stop available while
  running even for harnesses that cannot steer.
- Supported bounded history with anchored older-turn loading, attachments and
  historical images, in-app Markdown file previews, authenticated Host file
  downloads and OS-browser links in the native shells.
- Included account registration and verification, Host pairing, browser push
  and Host monitoring, plus Windows/macOS desktop shell support and an Android
  preview shell. Android includes a browser OAuth deep link and system save-as
  downloads. See the [0.1.1 release notes](releases/v0.1.1.md) for asset
  availability and preview limitations.
