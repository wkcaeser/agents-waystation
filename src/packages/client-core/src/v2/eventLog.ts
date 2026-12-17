// EventLogStore: the bounded, contiguous per-session log of v2 conversation
// events.
//
// The store is pure data: no React, no DSH, no transport. It enforces the core
// protocol invariants that the client can check (INV-2 contiguous seq, INV-3
// event_id idempotency, INV-4 timestamps) and reports gaps loudly instead of
// reordering or silently dropping events. Callers (SessionSyncController) turn
// a gap into a resync request.

import type { ConversationEvent } from "@waystation/protocol-bindings/v2/conversation";
import type { Coverage } from "@waystation/protocol-bindings/v2/sync";
import { EventGap, EventValidationError } from "./errors";
import { EVENT_TYPES, expectedBodyCase, isKnownEventType } from "./types";

/** Default cap for the recent (live) window kept in memory for one open session. */
export const DEFAULT_MAX_EVENTS = 2000;
/**
 * The fetched "earlier" region is **unlimited by default**, matching DSH Web:
 * every event the user explicitly loads through `Load earlier` stays in memory,
 * so the window can walk back to the native start of an arbitrarily long
 * session. Memory therefore grows with the history the user asked for; the
 * recent live tail is still bounded by `maxEvents`.
 *
 * Deployments that need a hard ceiling can pass
 * `EventLogLimits.maxEarlierEvents` (a finite number of events); they can also
 * observe `EventLogStore.windowStats` and the one-time large-window warning to
 * choose one. `limitReached` in `PrependEventsResult` is only ever true when
 * such an explicit finite cap is configured.
 */
export const UNLIMITED_EARLIER_EVENTS = Number.POSITIVE_INFINITY;

export interface EventLogLimits {
  /** Cap on retained recent-window events (excludes the earlier region). */
  maxEvents?: number;
  /**
   * Optional cap on events that may precede the initial window start. Omit (or
   * pass a non-finite value) for the default unlimited earlier region.
   */
  maxEarlierEvents?: number;
}

/** Approximate retained-window size, for debug hooks and large-session warnings. */
export interface EventLogWindowStats {
  events: number;
  earlierEvents: number;
  approxBytes: number;
}

export interface EventLogStoreOptions {
  sessionId?: string;
  limits?: EventLogLimits;
  /** Validate every event before it enters the log. Default true. */
  validate?: boolean;
  /** Invoked synchronously when appendEvents detects a seq hole. */
  onGap?: (gap: EventGap) => void;
  /**
   * Cursor for a fresh, empty store (subscribe `after_seq` resume). Appended
   * events must start at `baseSeq + 1`.
   */
  baseSeq?: bigint | number;
}

export interface AppendEventsResult {
  /** Number of events actually inserted. */
  applied: number;
  /** Inserted events in ascending seq order (for optimistic echo resolution). */
  appliedEvents: ConversationEvent[];
  /** Replayed events ignored because their seq was already present. */
  duplicate: number;
  /** Non-null when a hole stopped the append; the prefix before it was kept. */
  gap: EventGap | null;
}

export interface PrependEventsResult {
  applied: number;
  duplicate: number;
  /**
   * True when the earlier-region budget (`maxEarlierEvents`) was reached and the
   * just-prepended page had to be evicted again. Callers must stop offering
   * "load earlier" at this point: the fetch succeeded but the window cannot grow
   * (`hasOlder` is cleared), instead of leaving a button that silently no-ops.
   */
  limitReached: boolean;
}

function toBigInt(value: bigint | number | string | null | undefined): bigint {
  if (typeof value === "bigint") return value;
  if (typeof value === "number" && Number.isFinite(value)) return BigInt(Math.trunc(value));
  if (typeof value === "string" && value.trim() !== "") {
    try {
      return BigInt(value);
    } catch {
      return 0n;
    }
  }
  return 0n;
}

/** Cheap retained-memory approximation for one event (debug/metrics only). */
function approximateEventBytes(event: ConversationEvent): number {
  // BigInt seq values are not JSON-serializable; stringify them losslessly.
  const json = JSON.stringify(event, (_key, value) => (typeof value === "bigint" ? value.toString() : value));
  return event.eventId.length + event.type.length + json.length;
}

function compareEvents(a: ConversationEvent, b: ConversationEvent): number {
  if (a.seq < b.seq) return -1;
  if (a.seq > b.seq) return 1;
  return 0;
}

/**
 * Validate one ConversationEvent against the shared event invariants
 * (FR-A4 / INV-2/3/4/6/7). Throws EventValidationError with code `event_invalid`.
 */
export function validateConversationEvent(event: ConversationEvent | null | undefined): void {
  if (!event) throw new EventValidationError("event is missing");
  const eventId = typeof event.eventId === "string" ? event.eventId : "";
  if (!eventId) throw new EventValidationError("event_id is required");
  if (typeof event.seq !== "bigint" || event.seq <= 0n) {
    throw new EventValidationError(`seq must be > 0 (got ${String(event.seq)})`, eventId);
  }
  if (typeof event.tsUnixMs !== "bigint" || event.tsUnixMs <= 0n) {
    throw new EventValidationError(`ts_unix_ms must be > 0 (got ${String(event.tsUnixMs)})`, eventId);
  }
  if (!event.type) throw new EventValidationError("type is required", eventId);

  const expected = expectedBodyCase(event.type);
  if (expected !== undefined) {
    const actual = event.body?.event.case;
    if (!actual) throw new EventValidationError(`known event type "${event.type}" has no body`, eventId);
    if (actual !== expected) {
      throw new EventValidationError(
        `event type "${event.type}" expects body case "${expected}", got "${actual}"`,
        eventId,
      );
    }
    if (event.type === EVENT_TYPES.userMessage) {
      const rpcId = event.body?.event.case === "userMessage" ? event.body.event.value.rpcId : "";
      if (!rpcId && !event.clientMessageId) {
        throw new EventValidationError("user/message requires rpc_id or client_message_id", eventId);
      }
    }
    if (event.type === EVENT_TYPES.assistantDelta || event.type === EVENT_TYPES.assistantMessage) {
      if (!event.messageId) throw new EventValidationError(`${event.type} requires message_id`, eventId);
    }
    if (event.type === EVENT_TYPES.toolCall || event.type === EVENT_TYPES.toolResult) {
      if (!event.callId) throw new EventValidationError(`${event.type} requires call_id`, eventId);
    }
  }

  const surface = event.surface;
  const surfaceOp = surface?.op;
  if (surfaceOp && surfaceOp.case === "replace") {
    const replace = surfaceOp.value;
    if (replace.startSeq <= 0n || replace.endSeq < replace.startSeq) {
      throw new EventValidationError(
        `replace surface range is invalid (${replace.startSeq.toString()}..${replace.endSeq.toString()})`,
        eventId,
      );
    }
  }
}

/**
 * A contiguous window of one session's event log.
 *
 * Invariants:
 *   * `getWindow()` is sorted by seq and contiguous (no holes);
 *   * replaying the same events is a no-op (event_id/seq idempotency);
 *   * the recent (live) tail is bounded by `maxEvents`; the earlier region
 *     loaded through fetch(prepend) is unlimited by default (DSH-Web-like), so
 *     memory grows with the history the user explicitly loads. A deployment may
 *     set a finite `EventLogLimits.maxEarlierEvents`; only then can a prepend
 *     report `limitReached` and clear `hasOlder`.
 *   * dropping the earliest retained live-tail event flips `hasOlder` to true
 *     so the UI can refetch it.
 */
export class EventLogStore {
  private events: ConversationEvent[] = [];
  private seqToEventId = new Map<bigint, string>();
  private baseSeq: bigint;
  private older = false;
  private coverageValue: Coverage | undefined;
  /** First seq of the "recent window"; events before it are fetchable history. */
  private windowStartSeq = 0n;
  /** Whether the last prepend hit the earlier-region budget (see prependEvents). */
  private lastPrependLimitReached = false;

  private readonly maxEvents: number;
  private readonly maxEarlierEvents: number;
  private approxBytes = 0;
  private readonly validateEvents: boolean;
  private readonly gapHandler: ((gap: EventGap) => void) | undefined;
  readonly sessionId: string;

  constructor(options: EventLogStoreOptions = {}) {
    const maxEvents = Math.max(1, Math.floor(options.limits?.maxEvents ?? DEFAULT_MAX_EVENTS));
    this.maxEvents = maxEvents;
    // The earlier region has its own budget (it may exceed the recent-window
    // cap): a streaming session needs far more fetched history than live tail
    // events, and clamping it to maxEvents was what dead-ended Load earlier.
    // Undefined (or non-finite) means "Load earlier is unlimited" (DSH-Web-like);
    // only an explicit finite budget enables the limitReached signal.
    const earlierLimit = options.limits?.maxEarlierEvents;
    this.maxEarlierEvents =
      earlierLimit === undefined || !Number.isFinite(earlierLimit)
        ? UNLIMITED_EARLIER_EVENTS
        : Math.max(0, Math.floor(earlierLimit));
    this.validateEvents = options.validate ?? true;
    this.gapHandler = options.onGap;
    this.sessionId = options.sessionId ?? "";
    this.baseSeq = toBigInt(options.baseSeq ?? 0n);
    // Resuming after an existing cursor without a cached window means older
    // content exists on the Server and can be fetched.
    this.older = this.baseSeq > 1n;
  }

  /** Highest applied seq; 0 for an empty fresh store. */
  get lastSeq(): bigint {
    return this.events.length > 0 ? this.events[this.events.length - 1]!.seq : this.baseSeq;
  }

  /** Lowest retained seq; 0 when the store has no events. */
  get earliestSeq(): bigint {
    return this.events.length > 0 ? this.events[0]!.seq : 0n;
  }

  /** True when the Server holds events before the earliest retained seq. */
  get hasOlder(): boolean {
    return this.older;
  }

  get size(): number {
    return this.events.length;
  }

  get coverage(): Coverage | undefined {
    return this.coverageValue;
  }

  /** True when the last prepend could not grow the window because the earlier budget is full. */
  get prependLimitReached(): boolean {
    return this.lastPrependLimitReached;
  }

  /**
   * Retained-window size for debug hooks and large-history warnings. Byte figures
   * are an approximation (JSON length of each retained event) maintained
   * incrementally, so reading this stays cheap.
   */
  get windowStats(): EventLogWindowStats {
    return { events: this.events.length, earlierEvents: this.countEarlier(), approxBytes: this.approxBytes };
  }

  /** A copy of the contiguous window in ascending seq order. */
  getWindow(): ConversationEvent[] {
    return this.events.slice();
  }

  /** Replace the log with a snapshot window (idempotent). */
  applySnapshot(
    fromSeq: bigint | number,
    toSeq: bigint | number,
    events: readonly ConversationEvent[],
    hasOlder: boolean,
    coverage?: Coverage,
  ): void {
    const from = toBigInt(fromSeq);
    const to = toBigInt(toSeq);
    const list = [...events].sort(compareEvents);
    if (this.validateEvents) for (const event of list) validateConversationEvent(event);

    if (list.length === 0) {
      if (to !== 0n) {
        throw new EventValidationError(`empty snapshot must have to_seq 0 (got ${to.toString()})`, "");
      }
      this.replaceAll([], 0n, 0n);
      this.older = hasOlder;
      this.coverageValue = coverage;
      return;
    }

    if (from <= 0n) throw new EventValidationError(`snapshot from_seq must be > 0 (got ${from.toString()})`, "");
    if (list[0]!.seq !== from) {
      throw new EventValidationError(
        `snapshot first seq ${list[0]!.seq.toString()} does not match from_seq ${from.toString()}`,
        list[0]!.eventId,
      );
    }
    if (list[list.length - 1]!.seq !== to) {
      throw new EventValidationError(
        `snapshot last seq ${list[list.length - 1]!.seq.toString()} does not match to_seq ${to.toString()}`,
        list[list.length - 1]!.eventId,
      );
    }
    for (let i = 1; i < list.length; i += 1) {
      if (list[i]!.seq !== list[i - 1]!.seq + 1n) {
        throw new EventValidationError(
          `snapshot window is not contiguous at seq ${list[i]!.seq.toString()}`,
          list[i]!.eventId,
        );
      }
    }

    this.replaceAll(list, to, from);
    this.older = hasOlder;
    this.coverageValue = coverage;
    this.trimWindow();
  }

  /**
   * Append a replay or live batch. Idempotent for already applied events;
   * stops at the first seq hole, keeps the contiguous prefix and reports the
   * gap (also via the constructor `onGap` callback).
   */
  appendEvents(
    events: readonly ConversationEvent[],
    onGap?: (gap: EventGap) => void,
  ): AppendEventsResult {
    if (events.length === 0) return { applied: 0, appliedEvents: [], duplicate: 0, gap: null };
    const list = [...events].sort(compareEvents);
    if (this.validateEvents) for (const event of list) validateConversationEvent(event);

    const appliedEvents: ConversationEvent[] = [];
    let duplicate = 0;
    let gap: EventGap | null = null;
    const wasEmpty = this.events.length === 0;

    for (const event of list) {
      const seq = event.seq;
      const expected = this.lastSeq + 1n;
      if (seq <= this.lastSeq) {
        const knownId = this.seqToEventId.get(seq);
        if (knownId !== undefined && knownId !== event.eventId) {
          throw new EventValidationError(
            `seq ${seq.toString()} already holds event ${knownId}, refusing ${event.eventId}`,
            event.eventId,
          );
        }
        duplicate += 1;
        continue;
      }
      if (seq !== expected) {
        gap = new EventGap(expected, seq);
        break;
      }
      this.events.push(event);
      this.addEventBytes(event);
      this.seqToEventId.set(seq, event.eventId);
      appliedEvents.push(event);
    }

    if (appliedEvents.length > 0) {
      if (wasEmpty) this.windowStartSeq = appliedEvents[0]!.seq;
      this.trimWindow();
    }
    if (gap) {
      onGap?.(gap);
      this.gapHandler?.(gap);
    }
    return { applied: appliedEvents.length, appliedEvents, duplicate, gap };
  }

  /**
   * Prepend an older page returned by fetch(before_seq). The page must end
   * exactly at `earliestSeq - 1`; otherwise an EventGap is thrown because the
   * window would no longer be renderable as one contiguous log.
   *
   * `hasMore` is the explicit fetch terminator: when it is false and nothing
   * was trimmed, hasOlder becomes false.
   */
  prependEvents(events: readonly ConversationEvent[], hasMore: boolean): PrependEventsResult {
    const list = [...events].sort(compareEvents);
    if (this.validateEvents) for (const event of list) validateConversationEvent(event);

    if (this.events.length === 0) {
      const result = this.appendEvents(list);
      if (result.gap) throw result.gap;
      this.older = hasMore || this.older;
      this.lastPrependLimitReached = false;
      return { applied: result.applied, duplicate: result.duplicate, limitReached: false };
    }

    const earliest = this.earliestSeq;
    const fresh: ConversationEvent[] = [];
    let duplicate = 0;
    for (const event of list) {
      if (event.seq >= earliest) {
        const knownId = this.seqToEventId.get(event.seq);
        if (knownId !== undefined && knownId !== event.eventId) {
          throw new EventValidationError(
            `seq ${event.seq.toString()} already holds event ${knownId}, refusing ${event.eventId}`,
            event.eventId,
          );
        }
        duplicate += 1;
        continue;
      }
      fresh.push(event);
    }

    if (fresh.length > 0) {
      for (let i = 1; i < fresh.length; i += 1) {
        if (fresh[i]!.seq !== fresh[i - 1]!.seq + 1n) {
          throw new EventValidationError(
            `prepended page is not contiguous at seq ${fresh[i]!.seq.toString()}`,
            fresh[i]!.eventId,
          );
        }
      }
      const connectionSeq = fresh[fresh.length - 1]!.seq + 1n;
      if (connectionSeq !== earliest) {
        throw new EventGap(connectionSeq, earliest);
      }
      this.events = [...fresh, ...this.events];
      for (const event of fresh) {
        this.seqToEventId.set(event.seq, event.eventId);
        this.addEventBytes(event);
      }
    }

    const trim = this.trimWindow();
    const limitReached = trim.earlierEvicted;
    // When the earlier budget evicted the page we just prepended, the window
    // cannot grow any further: stop advertising has_older instead of leaving a
    // button whose clicks silently do nothing.
    this.older = limitReached ? false : hasMore;
    this.lastPrependLimitReached = limitReached;
    return { applied: fresh.length, duplicate, limitReached };
  }

  /** Drop all events and reset the cursor (used when closing a session). */
  clear(): void {
    this.replaceAll([], 0n, 0n);
    this.older = false;
    this.coverageValue = undefined;
  }

  private replaceAll(events: ConversationEvent[], baseSeq: bigint, windowStartSeq: bigint): void {
    this.events = events;
    this.seqToEventId = new Map();
    this.approxBytes = 0;
    for (const event of events) {
      this.seqToEventId.set(event.seq, event.eventId);
      this.addEventBytes(event);
    }
    this.baseSeq = baseSeq;
    this.windowStartSeq = windowStartSeq;
  }

  private dropFront(): void {
    const dropped = this.events.shift();
    if (dropped) {
      this.seqToEventId.delete(dropped.seq);
      this.removeEventBytes(dropped);
    }
  }

  private addEventBytes(event: ConversationEvent): void {
    this.approxBytes += approximateEventBytes(event);
  }

  private removeEventBytes(event: ConversationEvent): void {
    this.approxBytes = Math.max(0, this.approxBytes - approximateEventBytes(event));
  }

  /** Drop one retained event at an arbitrary index (used by the recent-window cap). */
  private dropAt(index: number): void {
    if (index < 0 || index >= this.events.length) return;
    const [dropped] = this.events.splice(index, 1);
    if (dropped) {
      this.seqToEventId.delete(dropped.seq);
      this.removeEventBytes(dropped);
    }
  }

  /**
   * Enforce the bounded-memory invariant: the recent window is capped at
   * `maxEvents` and the fetched earlier region at `maxEarlierEvents`, so total
   * memory is bounded by their sum. Any eviction means older content still
   * exists and `hasOlder` must be true so the UI can refetch it.
   *
   * The two regions are trimmed with their own budgets on purpose. A single
   * "whole log <= maxEvents" cap made `prependEvents` a silent no-op whenever
   * the recent window was already full: the fetched older page was prepended
   * and then immediately dropped from the front in the same call. A live
   * session's first open fills that window because the on-demand backfill
   * appends the native history, which is exactly when "Load earlier" must work.
   */
  private trimWindow(): { trimmed: boolean; earlierEvicted: boolean } {
    let trimmed = false;
    let earlierEvicted = false;

    // Bound the recent window only; the earlier region in front of it is older
    // history the user explicitly fetched and has its own budget below.
    const earlierCount = this.countEarlier();
    let liveCount = this.events.length - earlierCount;
    while (liveCount > this.maxEvents) {
      this.dropAt(earlierCount);
      liveCount -= 1;
      trimmed = true;
    }
    if (trimmed && liveCount > 0) {
      const firstLive = this.events[earlierCount];
      if (firstLive !== undefined) this.windowStartSeq = firstLive.seq;
    }

    let earlierRemaining = this.countEarlier();
    while (Number.isFinite(this.maxEarlierEvents) && earlierRemaining > this.maxEarlierEvents) {
      // Evict the oldest retained earlier event (the front). windowStartSeq is
      // unchanged; the earlier region simply shrank from the far end.
      this.dropFront();
      earlierRemaining -= 1;
      trimmed = true;
      earlierEvicted = true;
    }

    if (this.events.length > 0 && this.events[0]!.seq >= this.windowStartSeq) {
      // The window start is no longer in the log; track the new front.
      this.windowStartSeq = this.events[0]!.seq;
    }

    if (trimmed) this.older = true;
    return { trimmed, earlierEvicted };
  }

  private countEarlier(): number {
    let count = 0;
    for (const event of this.events) {
      if (event.seq >= this.windowStartSeq) break;
      count += 1;
    }
    return count;
  }
}
