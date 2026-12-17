// Typed error surface for the v2 client core.
//
// Wire error codes follow `docs/api.md` so a Server ErrorFrame and a
// local client-core failure are distinguishable by the same `code` value. The
// classes add client-only context (which event, seq, operation) that the
// transport layer needs to decide between retry, resync and an upgrade prompt.

import type { ErrorFrame } from "@waystation/protocol-bindings/v2/common";

/** Error codes documented in docs/api.md §错误码（WTP）. */
export type WtpErrorCode =
  | "invalid_frame"
  | "auth_required"
  | "unauthorized"
  | "protocol_mismatch"
  | "session_not_found"
  | "session_archived"
  | "event_too_large"
  | "event_invalid"
  | "host_offline"
  | "command_id_conflict"
  | "queue_revision_conflict"
  | "protocol_error"
  // Documented in docs/architecture.md §9 (honest capability) rather than the
  // WTP table: an unknown non-ignorable event needs an upgrade, not a retry.
  | "unsupported_capability";

export const WTP_ERROR_CODES: readonly WtpErrorCode[] = [
  "invalid_frame",
  "auth_required",
  "unauthorized",
  "protocol_mismatch",
  "session_not_found",
  "session_archived",
  "event_too_large",
  "event_invalid",
  "host_offline",
  "command_id_conflict",
  "queue_revision_conflict",
  "protocol_error",
  "unsupported_capability",
];

export function isWtpErrorCode(value: string): value is WtpErrorCode {
  return (WTP_ERROR_CODES as readonly string[]).includes(value);
}

export interface ClientCoreErrorOptions {
  code: WtpErrorCode;
  retryable?: boolean;
  details?: unknown;
  cause?: unknown;
}

/** Base class for every client-core error; keeps a stable wire-compatible code. */
export class ClientCoreError extends Error {
  readonly code: WtpErrorCode;
  readonly retryable: boolean;
  readonly details: unknown;

  constructor(message: string, options: ClientCoreErrorOptions) {
    super(message);
    this.name = "ClientCoreError";
    this.code = options.code;
    this.retryable = options.retryable ?? false;
    this.details = options.details;
    if (options.cause !== undefined) (this as { cause?: unknown }).cause = options.cause;
  }
}

/** Server rejected the negotiated protocol major version. */
export class ProtocolMismatch extends ClientCoreError {
  readonly expected: string;
  readonly received: string;

  constructor(expected: string, received: string, detail = "") {
    super(
      detail || `protocol mismatch: expected ${expected}, received ${received || "<empty>"}`,
      { code: "protocol_mismatch", retryable: false, details: { expected, received } },
    );
    this.name = "ProtocolMismatch";
    this.expected = expected;
    this.received = received;
  }
}

/**
 * A contiguous seq range could not be stitched together. The caller must
 * resync (re-subscribe / snapshot) instead of dropping or reordering events.
 * WTP has no dedicated gap code, so this uses `protocol_error` and marks
 * itself retryable (a resync can recover it).
 */
export class EventGap extends ClientCoreError {
  readonly expectedSeq: bigint;
  readonly receivedSeq: bigint;

  constructor(expectedSeq: bigint, receivedSeq: bigint, detail = "") {
    super(
      detail || `event gap: expected seq ${expectedSeq.toString()}, received ${receivedSeq.toString()}`,
      {
        code: "protocol_error",
        retryable: true,
        details: { expectedSeq, receivedSeq },
      },
    );
    this.name = "EventGap";
    this.expectedSeq = expectedSeq;
    this.receivedSeq = receivedSeq;
  }
}

/** One event failed the shared protocol invariants (INV-2/3/4/6/7). */
export class EventValidationError extends ClientCoreError {
  readonly eventId: string;
  readonly reason: string;

  constructor(reason: string, eventId = "") {
    super(`invalid event${eventId ? ` ${eventId}` : ""}: ${reason}`, {
      code: "event_invalid",
      retryable: false,
      details: { eventId, reason },
    });
    this.name = "EventValidationError";
    this.eventId = eventId;
    this.reason = reason;
  }
}

/** A non-ignorable event type this client does not understand. */
export class UnsupportedEvent extends ClientCoreError {
  readonly type: string;
  readonly eventId: string;
  readonly seq: bigint;

  constructor(type: string, eventId: string, seq: bigint) {
    super(`unsupported non-ignorable event type "${type}" (event ${eventId || "?"})`, {
      code: "unsupported_capability",
      retryable: false,
      details: { type, eventId, seq },
    });
    this.name = "UnsupportedEvent";
    this.type = type;
    this.eventId = eventId;
    this.seq = seq;
  }
}

/** A Server ErrorFrame that is not a protocol mismatch. */
export class RemoteProtocolError extends ClientCoreError {
  readonly requestId: string;

  constructor(message: string, code: WtpErrorCode, retryable: boolean, requestId = "", details?: unknown) {
    super(message || code, { code, retryable, details, });
    this.name = "RemoteProtocolError";
    this.requestId = requestId;
  }
}

/** A bounded wait (connect/open/fetch/command) exceeded its deadline. */
export class SyncTimeoutError extends ClientCoreError {
  readonly operation: string;
  readonly timeoutMs: number;

  constructor(operation: string, timeoutMs: number) {
    super(`${operation} timed out after ${timeoutMs}ms`, {
      code: "protocol_error",
      retryable: true,
      details: { operation, timeoutMs },
    });
    this.name = "SyncTimeoutError";
    this.operation = operation;
    this.timeoutMs = timeoutMs;
  }
}

/** An operation that needs an open session was called without one. */
export class NoOpenSessionError extends ClientCoreError {
  constructor(message = "no open session") {
    super(message, { code: "protocol_error", retryable: true });
    this.name = "NoOpenSessionError";
  }
}

/** Convert an inbound Server ErrorFrame into a typed error. */
export function errorFromFrame(frame: ErrorFrame): ClientCoreError {
  const code = frame.code || "protocol_error";
  let details: unknown;
  if (frame.detailsJson) {
    try {
      details = JSON.parse(frame.detailsJson);
    } catch {
      details = frame.detailsJson;
    }
  }
  const typed: WtpErrorCode = isWtpErrorCode(code) ? code : "protocol_error";
  if (typed === "protocol_mismatch") {
    return new ProtocolMismatch("v2", "", frame.message || "server rejected the protocol version");
  }
  return new RemoteProtocolError(frame.message || typed, typed, frame.retryable, frame.requestId, details);
}

/** Best-effort normalization of arbitrary thrown values into ClientCoreError. */
export function asClientCoreError(error: unknown, fallbackCode: WtpErrorCode = "protocol_error"): ClientCoreError {
  if (error instanceof ClientCoreError) return error;
  const message = error instanceof Error ? error.message : String(error);
  return new ClientCoreError(message || fallbackCode, {
    code: fallbackCode,
    retryable: true,
    cause: error,
  });
}
