# Durable send queue

The durable send queue is one Server-owned mailbox per session. It is where a
message waits when it cannot start a turn immediately: the Server stores the
message, orders it, and dispatches it as a normal `send_message` command when the
session's harness is ready. It is not a per-harness feature, so the composer
behaves the same for Codex, Claude Code, DSH and ACP agents — including ACP
drivers folded into a native Harness, whose capabilities are the union of the
bound drivers.

The queue is enabled by default and advertised as the `queue.v2` capability;
`steer` is advertised alongside it while the durable queue is enabled. Set
`WAYSTATION_HOST_QUEUE=0` to disable the feature: the capability and the
dispatcher disappear and the queue routes answer `404 host_queue_disabled`.

## What it guarantees

- **The Server owns the queue.** A row is a database row, not an in-memory
  prompt. Switching sessions, restarting the app, reconnecting the Connector or
  restarting the Server does not lose it.
- **One turn at a time.** The Server dispatches only the mailbox head and only
  when the runtime is dispatchable (`idle`, `error` or `interrupted`) and the
  durable event log has no open turn, so the queue never starts a second queued
  turn while one is active.
- **Durable, replayable state.** Every mutation is appended to the session log as
  a `queue_state` event and broadcast as a `queue` frame, so a late-joining
  device rebuilds the same inbox from the same stream it uses for the transcript.
- **Idempotent delivery.** A row keeps the composer's `clientItemId`, which
  becomes the dispatched message's `client_message_id`; the dispatch command id
  is itself the delivery idempotency key. The Connector preserves the native
  user-message identity so the Server can prove delivery from the durable event
  log even when a command result is lost. DSH Web receives the stable client
  message id as its prompt `requestId`: UUID ids are kept verbatim and other
  stable ids are mapped to a deterministic UUIDv5, so a redelivery cannot start
  a second turn. The DSH Desktop Bridge uses the stable client message id as
  its dedupe key where available.
- **Truthful dispatch.** The Server marks a row `dispatched` only after the
  owning Connector's writer queue accepts the command frame. If the socket is
  closed or its buffer is full, the command is not marked dispatched, the row
  reverts to `queued` and the dispatch is reported as `host_offline` instead of
  the row disappearing. Connector command results are accepted only for the
  reporting Host and user.

## Queue states

| State | Visible in the inbox | Meaning |
| --- | --- | --- |
| `queued` | Yes | Waiting for the session to become idle |
| `dispatching` | No | A command has been claimed and sent; the lease is active |
| `dispatched` | No | The Connector accepted the command; the turn is starting |
| `done` | No | The turn finished or the message was steered into an active turn |
| `failed` | Yes | Dispatch or the turn failed; editable, retryable or removable |
| `cancelled` | No | Removed by the user or abandoned; terminal |

```text
queued ──dispatch──▶ dispatching ──accepted──▶ dispatched ──turn done──▶ done
   ▲                     │                          │
   │ busy/race retry     │ rejected                 │ turn failed
   └─────────────────────┴────────────▶ failed ──retry──▶ queued
```

Only `queued` and `failed` rows appear in `GET /api/v1/sessions/{id}/queue`.
`done` and `cancelled` rows are retained for a while and then deleted; they are
not part of the inbox.

## Limits

| Limit | Value |
| --- | --- |
| Rows per session (`queued` + `failed`) | 20 |
| Content blocks per row | 20 |
| Attachments per row | 8 |
| Text per row | 32 KiB |
| Serialized content per row | 64 KiB |
| Terminal-row retention | 7 days (`WAYSTATION_QUEUE_RETENTION`) |

A content block is `{type:"text", text}` or
`{type:"image"|"file", assetId, mime?, name?}`. A row may be attachment-only at
the queue layer, but whether the target harness accepts an attachment-only
message is harness-native: the DSH Web transport accepts an empty prompt with
images, while the Codex, Claude, ACP and headless DSH send paths reject empty
text and surface an `invalid_payload` failure that can be edited.

## Dispatch behavior

- A sweep runs every second and also runs on enqueue, edit, removal, retry,
  host reconnect, idle runtime/event updates and command results. A session
  with no runtime status or `unknown` runtime never dispatches; `error` runtime
  is dispatchable so one failed turn does not stall the mailbox, provided the
  durable log has no open turn. `interrupted` (for example a runtime downgraded
  when the Connector disconnected) is likewise dispatchable once the log has no
  open turn, so a disconnect cannot leave the queue permanently blocked.
- After a Connector hello, pending commands (including queued dispatch) wait
  for its first complete non-delta session snapshot (`Complete=true`) with a
  10-second fallback, so a send does not race the initial scan.
- Dispatch claims the head row with a 60-second lease and sends one command.
  The next row is dispatched only after the previous turn settles (no active
  dispatch row and no open turn).
- If the Host goes offline before the command is written to its socket, the row
  returns to `queued` and the command is failed as `host_offline`.
- If the Connector rejects the command as busy or a race (`session_busy`,
  `command_race`), the row returns to `queued` and is retried, up to five
  attempts.
- If a lease expires or the Connector reports an unknown/uncertain outcome, the
  Server checks for a durable `user/message` from the dispatch using the row's
  client item id (and the legacy synthetic ids). A delivered prompt is marked
  `done`; without delivery evidence the row returns to `queued` while attempts
  remain. Once the retry budget is exhausted the row enters `failed` with
  `needs_attention`, and the compensation pass resolves it: delivered rows
  become `done`, recent rows with attempts left are re-queued, and unproven rows
  are cancelled with `needs_attention_abandoned` instead of leaving a permanent
  sending-failed strip.
- A failed row can be retried with its original `revision`; retry resets the
  attempt budget. Editing a failed row is also an explicit retry.
- DSH Web receives the stable client message id as the prompt `requestId` (its
  native dedupe key), and the Connector preserves the native user-message
  `rpcId`, so a reconnect cannot deliver the same queued prompt as a duplicate
  turn. Non-UUID stable ids become a deterministic UUIDv5. DSH Web ownership is
  persisted before a prompt; a Web-owned session fails closed when DSH Web is
  temporarily unavailable instead of falling back to the CLI or Bridge.
  DSH `turn/start`/`turn/end` records become canonical turn boundaries: a
  failed turn keeps its error reason, and a synthetic continuation turn without
  a human user message starts its own turn. The dispatcher's open-turn check
  therefore sees the real turn state instead of a failed turn still blocking or
  a continuation folding into a closed turn.
- **DSH Desktop Bridge interrupts through `interruptSession`.** While a Bridge
  is configured, DSH advertises `interrupt` when the protocol-2.x bridge
  reports it. Stop calls `interruptSession` with the platform and native
  session ids; success releases the pending run and reports `interrupted`,
  while failure leaves the pending turn and timer intact and returns a mapped
  error. An accepted Bridge turn stays pending until the native session
  settles or a 30-minute timeout; completion still relies on the native scan
  because the bridge has no completion stream. Stop is command-sequence scoped:
  it cancels sends received before the Stop and does not pre-cancel a later
  independent send; the baseline is refreshed from the native session before
  `StartTurn`. A Stop arriving during `StartTurn` waits for startup to settle
  and interrupts only an accepted turn; a pre-acceptance Stop cancels staging
  and prevents the turn from launching without sending an interrupt. `steer`
  stays unavailable while the
  Bridge owns prompts.

### Connector outbox acknowledgements

The Connector's durable v2 outbox is separate from the Server mailbox but
shares the same delivery contract:

- `accepted` deletes the durable row. Empty and unknown ack states are not
  treated as delivery; the row stays for replay after reconnect.
- A `rejected` ack with a retryable code (`server_busy`, `retryable`,
  `internal`, `upsert_failed`, `unavailable`, `overloaded`, `timeout`,
  `deadline_exceeded`)
  keeps the row and retries it after exponential backoff (500 ms base,
  30-second cap), reusing the original batch id so the Server deduplicates.
  Later batches for that session wait behind the retried head, so per-session
  order is preserved.
- At most one unacked durable event batch is in flight per session (transient
  delta frames are excluded from this barrier). Later event batches stay
  durable until the head is acknowledged. Pending/in-flight markers are set
  before the frame is handed to the writer, acknowledgements clear them and
  wake the flush loop immediately, and orphan markers left by a fast
  acknowledgement are pruned. A stale frame from an old peer marks the session
  backlog so later frames do not overtake it; a completion from a closed prior
  connection is not marked in flight on the new connection.
- Metadata `upsert_failed` rejections retry with backoff rather than
  quarantining. Harness/session metadata snapshots are globally ordered per
  kind while an older snapshot is in flight or awaiting retry.
- A permanent rejection (for example `event_too_large`) quarantines the row via
  the additive `outbox.quarantined` column: it remains stored for diagnostics
  (bounded to 1,000 rows, excluded from the active queue and trim budget) but
  leaves the active ordering rotation so later frames for that session can
  proceed. It is not retried automatically. A permanently rejected event batch
  records an `outbox_resync` marker and triggers an immediate coalesced
  full-window materialization resync; later session event frames are held
  until that resync is accepted. The resync uses `Materialization=true` and
  `Final`; the durable marker clears only when a complete replay pass has all
  replay materialization batches acknowledged. A fast permanent rejection or
  trim during a pass aborts it, discards partial replay rows and keeps/rebuilds
  the durable marker, so rejected, partial or trimmed replay chunks cannot be
  mistaken for acceptance. Each connection rebuilds in-memory resync state
  from durable markers and rows, trimmed replay rows are replayed again, and
  resync replay stays ahead of later event rows across restart.
  `status` and `doctor` report the quarantined count as `outboxQuarantined`
  and can read an index.db schema from before the quarantine column existed.

## Editing, removing and steering

- `PATCH` and `DELETE` work on `queued` and `failed` rows and use the row
  `revision` as a compare-and-set. A stale revision returns
  `409 queue_revision_conflict`; refresh the snapshot and retry.
- Removing a row cancels it. Removing an already terminal row is an idempotent
  no-op; removing a row that is currently dispatching or dispatched returns
  `404 queue_item_not_found`.
- Deleting or completing a row releases its attachments immediately. A failed
  row keeps its attachments so a retry does not lose them.
- **Steer** injects a queued row into the turn that is running now instead of
  waiting for the next turn. It is available only when the session is active
  (running runtime or a durable open turn) **and** the session Harness, the Host
  Connector and the Server all advertise `steer`. Codex app-server, DSH (when
  DSH Web owns the active turn) and the mock test harness currently provide
  steering; Claude Code (including a bound ACP driver) and standalone ACP agents
  do not advertise it. A folded Harness uses the union of its drivers'
  capabilities rather than any one transport's list.
- Steering sends the row's text and attachments to the harness. DSH Web
  forwards images into the active turn; harnesses that cannot accept steer
  attachments reject the command with `session/steer-unavailable`, and the row
  falls back to `queued` for normal dispatch. Steering does not consume the
  FIFO "next turn" slot.
- The client gates the primary Steer mode, the queue dock's Steer action and
  the keyboard steer gesture by the session's `steeringAvailable` (its Harness
  `steer` capability); failed rows keep their failure reason and Retry action.
  Stop/cancel stays available for every running session. A missing steer
  control means "not supported", not "temporarily broken".
- When a turn ends between the click and the request, the API returns
  `409 session/not-running`; the client treats that as benign, refreshes, and
  the row remains queued for normal dispatch. If the active turn changed, the
  API returns `409 session/steer-stale` and the row also returns to `queued`.

## HTTP API

All routes are authenticated as the session owner. They return
`404 host_queue_disabled` while `WAYSTATION_HOST_QUEUE=0`. See
[API](api.md) for the shared conventions.

| Method | Path | Body / query | Result |
| --- | --- | --- | --- |
| GET | `/api/v1/sessions/{id}/queue` | — | `{sessionId, revision, items[]}` |
| POST | `/api/v1/sessions/{id}/queue` | `{clientItemId, content[], prepend?}` | 201 `{item, revision}`; 200 for an idempotent replay |
| PATCH | `/api/v1/sessions/{id}/queue/{itemId}` | `{revision, content[]}` | 200 `{item, revision}` |
| DELETE | `/api/v1/sessions/{id}/queue/{itemId}` | `?revision=` | 200 `{revision}` |
| DELETE | `/api/v1/sessions/{id}/queue` | `?all=true` | 200 `{revision}` |
| POST | `/api/v1/sessions/{id}/queue/{itemId}/retry` | `{revision}` | 200 `{item, revision}` |
| POST | `/api/v1/sessions/{id}/queue/{itemId}/steer` | `{revision}` | 202 `{commandId, itemId}` |

`prepend` places the row at the head of the mailbox. `clientItemId` is required
and at most 200 characters; an `Idempotency-Key` header is accepted as a
fallback. Replaying the same `clientItemId` returns the existing row and does not
change the queue revision.

An item looks like:

```json
{
  "id": "uuid",
  "sessionId": "uuid",
  "position": 1,
  "placement": "next-turn",
  "state": "queued",
  "revision": 3,
  "clientItemId": "composer-...",
  "content": [{"type": "text", "text": "run the tests"}],
  "createdAt": "2026-01-01T00:00:00Z",
  "updatedAt": "2026-01-01T00:00:00Z",
  "lastError": null
}
```

`lastError` is `null` unless a dispatch failed, in which case it is
`{code, message}` and never contains prompt text.

## Errors

| Code | HTTP | Meaning |
| --- | --- | --- |
| `queue_full` | 409 | 20 rows are already queued or failed |
| `queue_revision_conflict` | 409 | The row or queue changed; refresh and retry |
| `queue_item_not_found` | 404 | Row missing, terminal, or currently dispatching |
| `queue_payload_invalid` | 422 | Malformed or empty content, unknown block type, bad asset reference |
| `queue_payload_too_large` | 422 | Text, block count, attachment count or total content exceeds a limit |
| `queue_asset_invalid` | 422 | An attachment does not exist or belongs to another user |
| `session_not_found` | 404 | Session missing or not owned by this account |
| `host_queue_disabled` | 404 | The durable queue is disabled on this Server |
| `session/not-running` | 409 | Steer requested while no turn is active |
| `session/steer-unavailable` | 409 | The harness or Host cannot steer |
| `session/steer-stale` | 409 | The active turn changed before the steer landed |
| `host_offline` | 503 | The Host has no live Connector |
| `internal` | 500 | Unexpected server failure |

## Failure handling

| Situation | Behavior |
| --- | --- |
| Host or Connector offline | Dispatch is deferred; the row stays `queued`. Steer answers `503 host_offline`. |
| Connector writer buffer full or socket closing | The frame was not accepted, so the command is never marked dispatched; the row returns to `queued` and dispatch retries later. |
| Connector restarts mid-dispatch | The lease expires after 60s or the command result is unknown. Durable user-message evidence marks the row `done`; otherwise it is re-queued while attempts remain and finally resolved through the `needs_attention` compensation path. |
| Server restarts | The startup sweep recovers stale leases and resumes dispatch. The command id prevents a double send. |
| Turn fails | The `error` runtime still counts as dispatchable when the log has no open turn, so the next row is not stuck. |
| Connector disconnects mid-turn | While the Host is offline, busy runtimes are unconditionally downgraded to `interrupted` under the session lock with server time and `source='server'`; a connector-authored runtime update later overwrites the server-sourced row regardless of clock skew; `interrupted` is dispatchable when the log has no open turn, so the mailbox resumes instead of stalling. |
| Stale client revision | `409 queue_revision_conflict`; the client refreshes the snapshot. |
| Turn ends before a steer request | `409 session/not-running`; benign, the row stays queued. |
| DSH synthetic continuation turn | It becomes its own turn, and the failed turn before it keeps its error reason, so queue dispatch follows the real turn state. |
| DSH Web temporarily unavailable on a Web-owned session | The send fails closed; it is not retried through the headless CLI or Desktop Bridge. |
| Stop on a DSH Bridge-owned turn | Calls the Bridge 2.x `interruptSession` RPC. Success releases the pending run and reports `interrupted`; failure leaves the pending turn and timer intact and returns a mapped error. |
| Connector rejects an attachment-only prompt | A harness that requires text returns `invalid_payload`; the row becomes `failed`, so edit it to add text or remove it. |

## Configuration and observability

| Setting | Default | Purpose |
| --- | --- | --- |
| `WAYSTATION_HOST_QUEUE` | `1` | Enable the durable queue, `queue.v2` + `steer` capabilities and the dispatcher; `0` disables them and the routes answer 404 |
| `WAYSTATION_QUEUE_RETENTION` | `168h` | How long terminal rows are kept before cleanup; `0` disables cleanup |
| `WAYSTATION_NOTICE_MAX_WAIT` (Connector, also `--notice-max-wait`) | `0` | Caps how long an approval/question notice without a harness TTL stays open; `0` waits until answered. When set, an unanswered notice expires with a reason and the harness responder is notified of the timeout |

Disabling the queue does not delete existing rows: they remain in the database
and stop dispatching until the feature is re-enabled.

Metrics:

- `waystation_queue_depth` — one unlabeled gauge with the total inbox-visible
  queue rows across sessions. Individual per-session counts are aggregated in
  memory so the metric has bounded cardinality.
- `waystation_queue_dispatch_total{result}` — dispatch attempts by result.
- `waystation_queue_wait_seconds` — time from enqueue to dispatch.
- `waystation_queue_conflict_total` — revision conflicts returned.
- `waystation_steer_total{harness,result}` — steer attempts.

Logs include `queue dispatched` with the session, item, command and revision,
and warnings for lease recovery and dispatch failures. Prompt content and
attachment contents are never logged.

For a quick check, call `GET /api/v1/sessions/{id}/queue` while signed in, or
inspect `session_events` rows with `type = 'queue_state'`.
