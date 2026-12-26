# Agents Waystation changelog

[简体中文](CHANGELOG.zh-CN.md)

This is the repository's chronological record of feature changes and their
reasons. Add a dated entry under **Unreleased**, newest first, then group entries
under the released AW version when shipped. In the same change, update the
[current project feature architecture](architecture.md#current-feature-map)
or its relevant feature detail. Use the [release notes](releases/v0.1.3.md)
for version-specific downloads and installation instructions.

## Unreleased

No unreleased entries yet.

## 0.1.3 preview — 2026-12-26

[Downloads, upgrade instructions and known limitations](releases/v0.1.3.md)

### 2026-12-26 — Separate active runs from session conflicts

- An active run verified as Connector-owned now uses the composer's normal
  Stop without a second stop or lock warning in the footer. Recheck ownership
  on run transitions, a Codex writer conflict, or reconnect. Show manual-retry
  guidance only when the durable queue actually contains a failed item.

### 2026-12-26 — Keep composer status and actions aligned on phones

- Keep the Harness label, session access status and Check action aligned on
  the first footer line when space is tight. Shorten the visible unknown label
  and truncate long labels before moving action buttons; confirmations and
  hints have their own space below the status.

### 2026-12-25 — Check session access from the composer

- Add a shared session access check to the composer dock for existing built-in
  Codex, Claude Code, DSH and ACP sessions. A check reports Connector-managed
  activity and offers Stop only for the exact Connector-owned active run it
  observed, when that driver can stop it safely. Drivers that cannot verify
  external activity report a probable native open turn or unknown instead of
  available. DSH Web uses its native read-only wait/status API for
  available/occupied when it owns the session and can stop remotely only a
  tracked run.
- There is no generic cross-client unlock. External takeover is limited to the
  previously verified dedicated Linux Codex writer, after explicit
  confirmation; shared or unverified writers must be released in their
  original client. Checking or stopping never retries a failed prompt, which
  stays queued for manual retry.

## 0.1.2 preview — 2026-12-21

[Downloads, upgrade instructions and known limitations](releases/v0.1.2.md)

### 2026-12-21 — File serving and verification mail

- The Server confines static file access to the web root even when resolving
  symlinks. The Connector bounds download reads without reserving memory from a
  request's declared size.
- Verification mail keeps the recipient in the SMTP envelope and encodes the
  text body separately from its headers.

### 2026-12-21 — Keep newer conversation state during navigation and reconnect

- **Connector recovery.** Restarting between history replay chunks no longer
  turns a partial replay into a completed repair. A durable generation separates
  repair chunks from ordinary window requests; only a fully accepted current
  generation clears the repair marker.
- **Realtime subscriptions.** A buffered snapshot from an older event head can
  no longer replace the newer initial window. Same-head snapshots still reach
  the client when, for example, an empty materialization finishes.
- **Older history.** Replaying native turns that were already evicted no longer
  hides “Load earlier”. Continuation chunks keep a proven native start unless
  the retained window actually loses it.
- **Session pagination.** An unchanged Connector catalog scan no longer moves
  sessions past an existing page cursor when native timestamps are tied.
- **Browser history.** Back/Forward cancels any older alias lookup, even when
  landing on the already-selected session or returning to a draft at `/`.
  A late response can no longer reopen the abandoned conversation.
- **Codex text.** Strip `## My request:` only as part of a Codex attachment
  wrapper, so normal Markdown no longer loses the text before the heading.
- **Codex turns.** A steer recorded in an active native turn remains a second
  input in that turn; the native stop/error outcome stays with its own turn.
- **Refresh sessions.** A zero refresh grace period now disables reuse grace
  explicitly, independently of database timestamp ties.

### 2026-12-21 — Keep unstarted DSH drafts out of conversation history

- DSH can write a session log before any prompt. The Connector now distinguishes
  these initialization-only drafts from actual conversations. An upgraded Server
  hides them from the session list and metadata search without deleting or
  archiving them. Existing drafts are corrected on the next upgraded Connector
  scan; queued work, retained history, and direct addresses are preserved, and
  a draft enters history under the same ID once it has activity.
- DSH fallback titles no longer reduce every Web-created ID to `session-`.
  The first real text prompt can replace an old automatic fallback title.

### 2026-12-21 — Draft URL cleanup and picker history guard

- **Draft URL cleanup and popstate.** Route sync now replaces a stale
  `/s/<previous-session>` URL with `/` whenever an ephemeral draft is selected,
  not only while a pending deep link is being cancelled. A popstate to `/` while
  a draft is active keeps the draft and no longer calls `clearMain`.
- **Harness/model picker history guard.** Shared
  `picker-history.ts` coordination tracks the picker's same-URL history entry
  and a short 1.5-second rewind window around `history.back()` used by
  Apply/Cancel close. Route sync ignores popstates while either is active,
  preventing its earlier-registered window `popstate` listener from seeing the
  stale `/s/<old-session>` URL and reopening the previous session behind the
  draft. The picker releases the entry guard on UI close, Back, route change or
  unmount, and clears the rewind after the suppressed popstate or timeout.
  Regression tests cover draft URL cleanup, picker Apply/Cancel rewind, draft
  retention on `/` popstate, and ignoring popstate while a picker entry is
  active.

### 2026-12-21 — Session transition guard

- The new-session guard is generalized to session switching in
  `session-transition-guard.ts` (installed via
  `installSessionTransitionGuard`): besides known new-session controls
  (`新建会话`, `新会话`, `new session`/`chat`/`conversation`, including
  workspace-row variants), it intercepts sidebar session-tree rows
  (`[data-row-key^="session:"]`) except already-selected rows and clicks on
  inner controls (action menus, buttons), using the row key as the known
  destination id. It also intercepts search-result session rows
  (`role="treeitem"` with a `searchResult` class and no row key), which expose
  no destination id.
- Every intercepted flow paints a full-screen click-blocking transition guard
  before the stock action, blurs the outgoing composer/IME focus, and replays
  the original click after two animation frames. New-session actions show
  `正在打开新会话… / Opening a new session…`; session switches show
  `正在切换会话… / Switching session…`. The guard blocks taps from reaching
  the still-visible outgoing page (including file download cards) during the
  synchronous React/DOM switch and clears when the active
  `[data-conversation-session]` changes. Known-destination flows (new-session
  and sidebar rows) fall back after 4 seconds; search-result switches clear
  when the conversation changes, the result row disappears (for example
  selecting the current session closes search), or after 1.5 seconds. This
  timing/race is not Android-only but is much easier to hit on slower Android
  WebViews.

### 2026-12-21 — Codex automation input and DSH live step alignment

- **Codex automation trigger input.** Top-level rollout `response_item` user
  messages starting with `<external_automation_run` or `<heartbeat` are
  captured as `automation_input` items carrying only automation name/ID
  metadata (`Automation:`, `Automation ID:`, `<automation_id>`); raw
  instructions are not stored or rendered. The converter emits a user/message
  input bubble labeled `自动化任务：<clean thread name>` (falling back through
  `automationName`, `automationId`, then `自动化任务`) before assistant/tool
  events, and skips it when the turn has a real `UserMessage`. Codex cache
  normalization bumps to `native-turns-titles-automation-v2` so existing
  sessions are re-parsed and refreshed.
- **DSH live stream step identity.** `dshStreamDurableTurnKey` derives the
  streaming turn key from the durable conversion: `native-turn:<n>` when a
  `turn_start` carries a native turn, otherwise the positional `turn:<n>`
  fallback. Provisional `assistant/delta` step ids now match the durable
  `step/start` and assistant settlement ids, preventing phantom steps and
  hidden final answers in DSH completed-turn folding. Existing affected DSH
  windows are rematerialized and stale deltas dropped.

### 2026-12-21 — Codex native turns and automation display

- **Native turn boundaries.** The Codex rollout parser captures `event_msg`
  `task_started`, `task_complete` and `turn_aborted` markers (turn id and
  started/completed timestamps) plus per-item `turn_id`; the SQLite history
  fallback reads `thread_turns` and `thread_items.turn_id`. The converter emits
  explicit `turn/start`/`turn/end` per native turn, maps interrupted/aborted
  outcomes to `aborted` and failed outcomes to `error`, and keeps an
  in-progress running turn open. Interrupted user turns no longer merge with
  later automation/heartbeat runs into one long turn, while logs without turn
  metadata keep the legacy positional fold.
- **Automation and heartbeat display sanitization.** Assistant
  `<heartbeat>...</heartbeat>` blocks are removed wherever they appear (leading,
  trailing, embedded or multiple, case-insensitive) while surrounding report
  text is kept; if only heartbeat blocks remain, their `<message>` text is
  extracted (and the item is dropped when no message remains). Literal or
  unclosed `<heartbeat` text is left untouched. `::inbox-item{...}` remark
  directives are stripped afterward with balanced-brace and quoted-string
  awareness; synthetic user prompts (`<external_automation_run>`, `<heartbeat>`, `<turn_aborted>`,
  environment/skills/permissions blocks) are filtered in both rollout and
  SQLite paths. User messages carrying an attachment preamble with a
  `## My request:` marker are reduced to the trimmed request text (LF or CRLF);
  normal user text is left untouched. Automation threads remain visible as conversations with clean
  titles and message text instead of being merged into user chat.
- **Titles and cache refresh.** Scan summaries, SQLite discovery and SQLite
  history prefer `state_5.sqlite` `threads.name` (or a non-synthetic
  `first_user_message`) when the raw title is empty, a heartbeat/automation
  prompt or a generic `Codex session …` fallback, while preserving normal
  titles. The Connector index persists `native_turns_json` and item `turn_id`
  and runs the `native-turns-titles-v1` cache normalization once so existing
  Codex sessions are re-parsed and refreshed/rematerialized as needed.

### 2026-12-21 — Handoff, priming, streaming and shell follow-ups

Follow-up implementation tightened ticket handoff, priming/scan coordination,
Connector outbox/ACP/Bridge ordering, client recovery and Android OAuth trust.

- **Realtime ticket handoff.** Ticket expiry now applies only when a realtime
  ticket is consumed at WebSocket authentication; the established
  ticket-authenticated socket is not closed at the 60-second ticket lifetime.
  `POST /api/v1/realtime/ticket` validates or upserts a supplied viewer device
  (rejecting another account's or revoked device) and derives the access-token
  device when `deviceId` is omitted; the ticket's device remains authoritative
  and a differing client `auth.device_id` is ignored.
- **Priming and scan coordination.** Connectors advertise
  `events.materialization.final`. Final-capable Connectors complete priming only
  on `EventBatch.Final` (with a 10-second initial/escape timeout extended on
  chunks and an in-flight watchdog). When the watchdog expires while a chunk is
  still in flight, the Server removes the priming gate immediately without DB
  I/O, records an in-memory repair obligation/epoch and a bounded-retry worker
  persists `needs_repair`; no unlocked fallback snapshot is broadcast. When the
  pre-watchdog multi-chunk stream is still open, reset/rebuild and a new gate
  are deferred until that stream ends: `Final` for Final-capable Connectors,
  idle/quiescence for legacy Connectors, or Connector loss. Old-stream chunks
  and `Final` never close or clear the new repair gate; Connector loss ends the
  old stream and schedules repair. Once the stream ends, repair
  resets/materializes and publishes a `Final` snapshot. A successful `Final`
  clears speculative `needs_repair` only while
  the gate exists, the repair epoch is unchanged and no watchdog repair is owed.
  Legacy Connectors without the capability still complete behind the 2-second
  chunk-idle fallback. After Connector hello the Server waits for the first
  complete non-delta session snapshot (`Complete=true`) with a 10-second
  fallback before redispatching commands. Connectors complete their initial
  scan before dialing and send fresh metadata immediately after hello (the
  async dial-before-scan experiment was reverted). Migration
  `028_session_runtime_source.sql` adds `session_runtime.source`; disconnect
  downgrades unconditionally interrupt busy runtimes under the session lock
  while the Host is offline (server time, source `server`), and
  connector-authored runtime updates overwrite server rows regardless of clock
  skew. Migration 027 adds the four identity lookup indexes; migration
  `029_session_event_source_ordinal_index.sql` adds the
  `(session_id, type, source_ordinal)` index.
- **ACP, outbox and Bridge.** ACP durable events are published before streaming
  deltas; a `messageId`-bearing chunk can adopt/rekey the current positional
  message or a tool-suspended pre-tool segment into one identity-locked item,
  while id-less chunks after a tool boundary start a fresh positional item
  after the tool (preserving order) instead of merging into the pre-tool item,
  and only identity-locked assistant messages stream deltas. A running
  non-locked assistant settlement is withheld across tool-call boundaries (live
  tool events still flow) and finalized at an identity/turn boundary, and split
  settlements keep `part0` on the streamed message identity. Connector synthesis
  ranks `step/end` after tool call/result/unknown items and before `turn/end`.
  Outbox pending/in-flight markers are recorded before enqueueing, orphan
  markers from fast acknowledgements are pruned, and permanently rejected event
  batches are quarantined (bounded to 1,000 rows, excluded from active trim and
  counted by `status`/`doctor` as `outboxQuarantined`; `status`/`doctor` also
  read a pre-quarantine index.db schema). Harness/session metadata snapshots
  are globally ordered per kind while an older snapshot is in flight or
  retrying, and `upsert_failed` metadata rejections retry instead of
  quarantining. Permanently rejected event batches trigger an immediate
  coalesced full-window materialization resync and hold later session event
  frames until it is accepted; the durable `outbox_resync` marker clears only
  when a complete replay pass has every replay materialization batch (using
  Materialization and Final) acknowledged; a fast permanent rejection or trim
  during a pass aborts it, discards partial replay rows and keeps/re-marks the
  durable marker, so rejected, partial or trimmed replay chunks cannot be
  mistaken for acceptance. Each connection rebuilds in-memory resync state from
  durable markers and rows, trimmed replay rows are replayed again, and resync
  replay stays ahead of later event rows across restart. A stale frame from an
  old peer marks the session backlog so later frames do not overtake it; a
  Bridge Stop arriving during `StartTurn` waits for startup to settle and only
  an accepted turn is interrupted; a pre-acceptance Stop cancels staging so no
  turn launches.
- **Web client.** One resume-wake owner: `aw.services` owns socket wake
  (`visibilitychange`, `online` only when offline, bfcache `pageshow` forces a
  wake; a hidden initial tab seeds its hidden timestamp) while `aw-v2-sessions`
  only refreshes the REST catalog. Auth HTTP probes and refresh remain 8 seconds
  each, recovery verification (`ensureAuth` + `me`) has one 8-second deadline,
  connect preparation has one 20-second deadline, and failed initial/pre-socket
  connects retry from 1 second up to 30 seconds. A failed recovery reconnect or
  socket connect timeout closes the stale socket and arms transient backoff. One
  refresh POST per 401 cycle is reused for 1 second; a concurrent `connect()`
  joining a transient recovery rejects with retryable `reconnect_pending` unless
  called with `retryNow` (user-initiated `createSession` passes it). The fold
  reparents a streamed delta message to its durable settlement turn, adopts a
  split `part0` only while the provisional stream id is unsettled, creates a
  separate part for `part1`, and moves attempts/drops emptied implicit
  scaffolding turns; route sync only counts gestures on session/workspace
  controls inside the sidebar container within its 2-second intent window and
  handles a cleared selection.
- **Shells and Android.** Android OAuth receipts keep a bounded set of up to 8
  consumed SHA-256 fingerprints for 24 hours, clear launch-Intent data, persist
  with synchronous `commit()`, and clear only after the page confirms
  `ok`/`reload`; delivery uses a per-handoff token plus an independent 2-second
  watchdog and 1.5-second probe fallback, waits for the loaded local Connect
  page, and only `http://tauri.localhost/connect.html` (port 80) or
  `tauri://localhost/connect.html` match. Every OAuth callback (valid, invalid
  or cancelled) supersedes a previous callback/exchange and pending navigation;
  register, Google and login async chains re-check the navigation sequence
  after every await, native Google sign-in is single-flight across
  `remember_server`, `sign_in` and token exchange, and the browser fallback
  runs only for the current attempt. Connector start attempts are serialized
  across the monitor, manual reconnect and start so two pairing-code mints or
  sidecar spawns cannot overlap; a manual retry during another attempt returns
  an already-in-progress error (the monitor skips contention). Exit-time server
  persistence requires a configured server URL and rejects
  login/register/portal/API/auth/asset/sw/local URLs so signed-out pages are
  never repromoted. Android patch markers (`AW_SAFE_AREA`,
  `AW_DOWNLOAD_BRIDGE`) fail loudly when expected anchors are missing. The
  Connect screen's 12-second auto-resume watchdog and cancellation guards are
  covered by tests.

### 2026-12-20 — Credential binding, recovery and delivery follow-ups

A second follow-up pass closed remaining authentication, window-repair, outbox
ordering, client-recovery and native-shell edge cases without changing the WTP
v2 wire shape.

- **WebSocket credential binding and expiry.** A v2 `auth` frame is bound to the
  device claimed by its access token or realtime ticket: the credential device
  is authoritative, so a differing `AuthFrame.device_id` is ignored and no
  client device is provisioned; a claimed device missing from `devices` is
  rejected (legacy credentials without a device claim keep their
  viewer-provisioning behavior). A realtime ticket is single-use and its
  60-second expiry is checked only when consumed at authentication; idle
  revalidation arms at `min(30s, access-token expiry)` instead of only the 30-second
  ticker. Transient store lookup errors during revalidation keep the socket open
  instead of reporting the credential as expired. The cookie token is re-parsed
  for its device claim, and an expired or rotated credential is rejected rather
  than downgrading to an unbound AuthFrame device.
- **Subscribe priming, repair and reconnect.** Priming now tracks per-subscriber
  claims with an initial 10-second timeout and a 2-second chunk-idle quiescence
  timer: Connectors that set `EventBatch.Final` complete immediately on the last
  materialization chunk, while older Connectors that omit `Final` complete about
  two seconds after the last chunk. The no-relay full-backfill fallback publishes
  a non-pending snapshot. Releasing one failed subscriber's claim no longer opens
  another subscriber's gate, and only the last unrequested claim publishes a
  refreshed non-pending snapshot. On Connector reconnect the Server resumes
  already-subscribed sessions by re-arming materialization for empty windows and
  tail-reconciling healthy ones. Identity conflicts, including an open step
  re-described under a scoped id, set `session_event_coverage.needs_repair` and
  immediately reset/re-materialize active subscribers; replay and identity checks
  only run against retained events, and migration
  `027_session_event_identity_indexes.sql` adds the composite identity lookup
  indexes, while migration `029_session_event_source_ordinal_index.sql` adds
  the `(session_id, type, source_ordinal)` index. Runtime disconnect
  downgrades unconditionally interrupt busy sessions under the session write
  lock while the Host is offline (server timestamp and `source='server'`;
  migration `028_session_runtime_source.sql` adds `session_runtime.source`),
  and connector-authored runtime updates overwrite server-sourced rows
  regardless of clock skew; an `interrupted` runtime is dispatchable when the
  durable log has no open turn.
- **Connector provenance, outbox and ACP/Bridge ordering.** An origin-less
  `state.json` token is refused when the server is explicit (`--server` or
  `WAYSTATION_SERVER_URL`, even when naming the built-in default) unless a fresh
  `--token` or `--pair-code` is supplied; an unpinned run may still use the token
  with the default and does not rewrite `state.json`. `doctor` reports
  `token_origin_mismatch`. A pre-pair load no longer rewrites the stored origin.
  The outbox allows one unacked durable event batch per session (transient-delta
  frames excluded); later batches stay durable until that head is acknowledged,
  and acknowledgements wake the flush loop immediately. `internal` and
  `upsert_failed` rejections are retryable, and permanent rejections are
  quarantined through the additive `outbox.quarantined` column. A permanently
  rejected event batch triggers an immediate coalesced materialization resync
  and holds later session event frames until it is accepted; the resync marker
  stays durable until all replay Materialization/Final batches are acknowledged
  (per-connection state rebuilds from markers/rows; trimmed replay rows replay
  again and replay stays ahead of later event rows across restart). Metadata
  snapshots are ordered per kind while older snapshots are in flight or
  retrying. A completion from
  a closed previous connection is not marked in flight on the new connection.
  ACP split settlements keep `part0` on the streamed message identity, and a
  `messageId`-bearing chunk adopts/rekeys a current or tool-suspended pre-tool
  positional segment into one identity-locked item while id-less chunks after a
  tool boundary start a fresh positional item after the tool (preserving order);
  a running non-locked assistant settlement is withheld across tool boundaries
  and finalized at an identity/turn boundary, `step/end` ranks after tool
  call/result/unknown and before `turn/end`, and `LastMessage` starts after the
  active prompt's current user item.
  DSH Bridge Stop is command-sequence scoped so it cannot pre-cancel a later
  send, and its baseline refreshes from the native session immediately before
  `StartTurn`. The Connector completes its initial scan before dialing and sends
  fresh metadata immediately after hello. ACP materialization carries
  `Materialization=true` and sends a final empty marker through the durable
  outbox when no events exist.
- **Web client auth recovery, resume and deep links.** Refresh is tri-state
  (`refreshed`/`rejected`/`failed`): only a confirmed 401/403 (or missing
  credential) is an auth rejection, while network failure, timeout, 5xx and 429
  leave the session unverified with the retryable `auth_unverified` code and no
  login redirect. Auth probes/refresh and connect preparation (`beforeConnect`
  and device identity) are bounded (8 seconds per probe and a 20-second
  preparation deadline); boot auth (15 seconds) and
  module/script loading (20 seconds) show the fatal/retry panel. Short hidden
  periods leave a healthy socket alone, hiding for at least 60 seconds may force
  a replace, and bfcache `pageshow` restores resume separately. The Connect
  screen's 12-second auto-resume watchdog returns to the credential form even
  when an IPC step stalls. A pending deep link is superseded only by a real user
  gesture within a 2-second intent window, and a user-started draft cancels the
  open route and clears `/s/<id>`. A late slot-registration failure is reported
  separately from a missing-slot timeout.
- **Native shells and Android.** Android OAuth callbacks are persisted in
  app-private `SharedPreferences` (10-minute pending TTL, synchronous commit,
  bounded set of up to 8 consumed SHA-256 fingerprints for 24 hours) and
  delivered only to the loaded exact local Connect page; both shells also check
  committed page
  loads and replace a disallowed top-level page with the local Connect page;
  because wry does not expose every navigation before commit (notably POST
  307/308 redirects), a disallowed request can begin or briefly commit before
  replacement, so the guard is defense in depth rather than a promise that no
  disallowed document is ever loaded. The desktop Connector monitor uses capped
  exponential backoff (12 seconds to 120 seconds) and checks the sidecar is
  available before minting a pairing code; pairing-code requests use a
  15-second total and 10-second connect timeout. Exit-time server persistence
  is desktop-only (Android avoids `Webview::url()` on Exit), and the loopback
  cleartext allowance is exactly `localhost`/`127.0.0.1` (not `::1`).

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
