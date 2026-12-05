# Durable send queue

The durable send queue is one Server-owned mailbox per session. It is where a
message waits when it cannot start a turn immediately: the Server stores the
message, orders it, and dispatches it as a normal `send_message` command when the
session's harness is ready. It is not a per-harness feature, so the composer
behaves the same for Codex, Claude Code, DSH and ACP agents.

The queue is enabled by default and advertised as the `queue.v2` capability;
`steer` is advertised alongside it. Set `WAYSTATION_HOST_QUEUE=0` to disable the
feature; the capability, the HTTP routes and the dispatcher disappear together.

## What it guarantees

- **The Server owns the queue.** A row is a database row, not an in-memory
  prompt. Switching sessions, restarting the app, reconnecting the Connector or
  restarting the Server does not lose it.
- **One turn at a time.** The Server dispatches only the mailbox head and only
  when the session runtime is idle (or ended in `error`), so the queue never
  starts a second queued turn while one is active.
- **Durable, replayable state.** Every mutation is appended to the session log as
  a `queue_state` event and broadcast as a `queue` frame, so a late-joining
  device rebuilds the same inbox from the same stream it uses for the transcript.
- **Idempotent delivery.** A row keeps the composer's `clientItemId`, which
  becomes the dispatched message's `client_message_id`; the dispatch command id
  is itself the delivery idempotency key.

## Queue states

| State | Visible in the inbox | Meaning |
| --- | --- | --- |
| `queued` | Yes | Waiting for the session to become idle |
| `dispatching` | No | A command has been claimed and sent; the lease is active |
| `dispatched` | No | The Connector accepted the command; the turn is starting |
| `done` | No | The turn finished or the message was steered into an active turn |
| `failed` | Yes | Dispatch or the turn failed; editable, retryable or removable |
| `cancelled` | No | Removed by the user; terminal |

```text
queued ──dispatch──▶ dispatching ──accepted──▶ dispatched ──turn done──▶ done
   ▲                     │                          │
   │ lease retry (60s)   │ rejected / busy          │ turn failed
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
images, while the Codex, Claude and ACP send paths reject empty text and surface
a retryable `invalid_payload` failure that can be edited.

## Dispatch behavior

- A sweep runs every second and also runs on enqueue, edit, retry, reconnect and
  command results. `unknown` runtime never dispatches; `error` runtime is
  dispatchable so one failed turn does not stall the mailbox.
- Dispatch claims the head row with a 60-second lease and sends one command.
  The next row is dispatched only after the previous turn settles.
- If the Connector rejects the command as busy or a race, the row returns to
  `queued` and is retried, up to five attempts.
- If a lease expires, the Server checks for a durable `user/message` from the
  dispatch. A delivered prompt is marked `done`; without delivery evidence the
  row returns to `queued` while attempts remain, and a row that has exhausted
  its retry budget moves to `failed` with `needs_attention` instead of being
  re-sent.
- A failed row can be retried with its original `revision`; retry resets the
  attempt budget. Editing a failed row is also an explicit retry.

## Editing, removing and steering

- `PATCH` and `DELETE` work on `queued` and `failed` rows and use the row
  `revision` as a compare-and-set. A stale revision returns
  `409 queue_revision_conflict`; refresh the snapshot and retry.
- Removing a row cancels it. Removing an already terminal row is an idempotent
  no-op; removing a row that is currently dispatching returns
  `404 queue_item_not_found`.
- Deleting or completing a row releases its attachments immediately. A failed
  row keeps its attachments so a retry does not lose them.
- **Steer** injects a queued row into the turn that is running now instead of
  waiting for the next turn. It is available only when the session is running
  **and** both the Server and the harness advertise `steer`. Steering is
  text-only: a row with attachments must be edited or left to normal dispatch.
  The Codex app-server, DSH Web and the mock test harness currently advertise
  native steering; Claude Code and ACP agents do not, so their client control
  stays disabled.
- The client derives steer availability from the session's
  `capabilities.steer` plus the Server's `steer` capability, so a missing control
  means "not supported", not "temporarily broken".
- Steering does not consume the FIFO "next turn" slot. When a turn ends between
  the click and the request, the API returns `409 session/not-running`; the
  client treats that as benign, refreshes, and the row remains queued for normal
  dispatch. If the active turn changed, the API returns
  `409 session/steer-stale`.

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
| Connector restarts mid-dispatch | The lease expires after 60s. A delivered prompt is marked `done`; without delivery evidence the row is requeued while attempts remain, then fails with `needs_attention` once the budget is exhausted. |
| Server restarts | The startup sweep recovers stale leases and resumes dispatch. The command id prevents a double send. |
| Turn fails | The `error` runtime still counts as dispatchable, so the next row is not stuck. |
| Stale client revision | `409 queue_revision_conflict`; the client refreshes the snapshot. |
| Turn ends before a steer request | `409 session/not-running`; benign, the row stays queued. |
| Connector rejects an attachment-only prompt | A harness that requires text returns `invalid_payload`; the row becomes `failed`, so edit it to add text or remove it. |

## Configuration and observability

| Setting | Default | Purpose |
| --- | --- | --- |
| `WAYSTATION_HOST_QUEUE` | `1` | Enable the durable queue, `queue.v2` + `steer` capabilities and the routes; `0` disables them |
| `WAYSTATION_QUEUE_RETENTION` | `168h` | How long terminal rows are kept before cleanup; `0` disables cleanup |

Disabling the queue does not delete existing rows: they remain in the database
and stop dispatching until the feature is re-enabled.

Metrics:

- `waystation_queue_depth{session_id}` — inbox-visible rows per session.
- `waystation_queue_dispatch_total{result}` — dispatch attempts by result.
- `waystation_queue_wait_seconds` — time from enqueue to dispatch.
- `waystation_queue_conflict_total` — revision conflicts returned.
- `waystation_steer_total{harness,result}` — steer attempts.

Logs include `queue dispatched` with the session, item, command and revision,
and warnings for lease recovery and dispatch failures. Prompt content and
attachment contents are never logged.

For a quick check, call `GET /api/v1/sessions/{id}/queue` while signed in, or
inspect `session_events` rows with `type = 'queue_state'`.
