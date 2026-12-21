// SessionSyncController: transport-agnostic sync loop for one open session.
//
// Responsibilities (FR-D3/D4/D5, WTP v2):
//   * open a session with replay-or-snapshot and a bounded timeout;
//   * append live frames, detect seq gaps and resync instead of guessing;
//   * fetch older pages with the explicit `has_more` terminator;
//   * throttle read-cursor ack frames;
//   * command outbox: stable command_id retries, terminal-state settlement;
//   * optimistic user messages resolved by rpc_id/client_message_id (never by
//     text matching).
//
// The transport is an abstract interface (subscribe/fetch/ack/sendCommand/
// onEvents) so DOM/WebSocket implementations and fakes can both drive it. All
// waits are bounded and surface typed errors (see ./errors).

import { create } from "@bufbuild/protobuf";
import {
  CommandFrameSchema,
  InterruptSessionSchema,
  RespondNoticeSchema,
  SendMessageSchema,
  type CommandFrame,
  type FetchResultFrame,
  type HelloFrame,
  type ResyncFrame,
  type ServerFrame,
  type SnapshotFrame,
  type TransientDeltaFrame,
} from "@waystation/protocol-bindings/v2/sync";
import type { CommandResultFrame, ErrorFrame, RuntimeStatusFrame } from "@waystation/protocol-bindings/v2/common";
import {
  AssetRefSchema,
  ContentBlockSchema,
  ConversationEventSchema,
  EventBodySchema,
  FileBlockSchema,
  ImageBlockSchema,
  JsonBlockSchema,
  ReasoningBlockSchema,
  TextBlockSchema,
  UserMessageSchema,
  type ConversationEvent,
  type QueueSnapshot,
} from "@waystation/protocol-bindings/v2/conversation";
import { EventLogStore, type EventLogLimits } from "./eventLog";
import {
  ClientCoreError,
  EventGap,
  NoOpenSessionError,
  ProtocolMismatch,
  RemoteProtocolError,
  SyncTimeoutError,
  asClientCoreError,
  errorFromFrame,
  isWtpErrorCode,
} from "./errors";
import { foldSession } from "./fold";
import {
  WTP_V2_PROTOCOL_VERSION,
  emptySessionViewModel,
  toRuntimeStateName,
  type SessionContentBlock,
  type SessionQueue,
  type SessionRuntime,
  type SessionViewModel,
} from "./types";

/* -------------------------------------------------------------------------- */
/* Transport contract                                                          */
/* -------------------------------------------------------------------------- */

export type V2ConnectionState = "offline" | "connecting" | "online" | "error";

export type V2FrameHandler = (frame: ServerFrame) => void;
export type V2StateHandler = (state: V2ConnectionState, detail?: string) => void;

/**
 * Minimal transport surface the sync controller needs. Implementations own
 * framing/WebSocket concerns; the controller only sees semantic operations.
 */
export interface V2Transport {
  /** Establish (and authenticate) the connection. Rejects on fatal failure. */
  connect(): Promise<void>;
  /** Tear down the connection. */
  disconnect(): void;
  isOpen(): boolean;
  subscribe(sessionId: string, afterSeq: bigint): void;
  unsubscribe(sessionId: string): void;
  fetch(sessionId: string, beforeSeq: bigint, limit: number, cursor?: string): void;
  ack(sessionId: string, seq: bigint): void;
  sendCommand(command: CommandFrame): void;
  /**
   * Register the inbound ServerFrame handler. Despite the historical name it
   * carries every ServerFrame the controller must react to (events, snapshot,
   * fetch_result, command_result, runtime, resync, error, hello).
   */
  onEvents(handler: V2FrameHandler): () => void;
  /** Optional reconnect signal; used to flush the command outbox and resync. */
  onState?(handler: V2StateHandler): () => void;
}

/* -------------------------------------------------------------------------- */
/* Controller options / state                                                  */
/* -------------------------------------------------------------------------- */

export interface SessionSyncTimeouts {
  connectMs?: number;
  openMs?: number;
  fetchMs?: number;
  /** Bounded wait for a resync replay/snapshot; mobile networks get more room. */
  resyncMs?: number;
  commandMs?: number;
}

export interface SessionSyncOptions {
  transport: V2Transport;
  limits?: EventLogLimits;
  timeouts?: SessionSyncTimeouts;
  /** Minimum interval between ack frames; 0 sends on the next macrotask. */
  ackThrottleMs?: number;
  /**
   * Coalescing interval for transient live deltas (assistant chunks) before an
   * emission reaches view subscribers. Durable frames, resync and teardown
   * flush immediately. Default 33ms (~30fps).
   */
  transientEmitMs?: number;
  /** Advance the read cursor automatically when live events land. */
  autoAck?: boolean;
  fetchLimit?: number;
  maxOutbox?: number;
  maxResyncAttempts?: number;
  now?: () => number;
  commandIdFactory?: () => string;
  clientMessageIdFactory?: () => string;
  /** Injectable timer hooks for deterministic tests. */
  setTimeoutFn?: (callback: () => void, ms: number) => ReturnType<typeof setTimeout>;
  clearTimeoutFn?: (timer: ReturnType<typeof setTimeout>) => void;
}

export type SyncPhase = "idle" | "connecting" | "opening" | "open" | "resyncing" | "error" | "closed";

export type OutboxCommandState =
  | "queued"
  | "sent"
  | "uncertain"
  | "accepted"
  | "running"
  | "succeeded"
  | "failed"
  | "expired"
  | "result_unknown";

const TERMINAL_COMMAND_STATES: readonly OutboxCommandState[] = ["succeeded", "failed", "expired"];
const KNOWN_COMMAND_STATES: readonly OutboxCommandState[] = [
  "queued",
  "sent",
  "uncertain",
  "accepted",
  "running",
  "succeeded",
  "failed",
  "expired",
  "result_unknown",
];

export interface OutboxEntry {
  commandId: string;
  sessionId: string;
  clientMessageId: string;
  state: OutboxCommandState;
  attempts: number;
  createdAt: number;
  lastSentAt: number;
  lastUpdatedAt: number;
  errorCode: string;
  errorMessage: string;
  resultJson: string;
  /** Original frame, so retries reuse the exact same command_id. */
  frame: CommandFrame;
}

export interface SessionSyncState {
  sessionId: string | null;
  phase: SyncPhase;
  transportState: V2ConnectionState;
  hasOlder: boolean;
  earliestSeq: bigint;
  lastSeq: bigint;
  resyncCount: number;
  pendingCommands: number;
  optimisticMessages: number;
  lastError: ClientCoreError | null;
}

export interface OpenSessionOptions {
  /** Resume cursor (0 = cold open: the Server answers with a window snapshot). */
  afterSeq?: bigint | number;
  timeoutMs?: number;
}

export interface OlderPageResult {
  loaded: number;
  hasOlder: boolean;
  /** True when the earlier-region memory budget is full (window cannot grow). */
  limitReached: boolean;
}

export interface LoadOlderOptions {
  limit?: number;
  timeoutMs?: number;
}

export interface OptimisticUserMessage {
  sessionId: string;
  clientMessageId: string;
  text: string;
  content: SessionContentBlock[];
  commandId: string;
  tsUnixMs: number;
}

export interface AddOptimisticUserMessageInput {
  clientMessageId?: string;
  text: string;
  content?: SessionContentBlock[];
  commandId?: string;
  tsUnixMs?: number;
}

export interface SendMessageInput {
  text: string;
  /** queue (default) or steer. */
  mode?: "queue" | "steer";
  attachmentIds?: string[];
  hostId?: string;
  harnessId?: string;
  clientMessageId?: string;
  commandId?: string;
  timeoutMs?: number;
  /** Set false to skip the local optimistic echo. */
  optimistic?: boolean;
}

export interface CommandOptions {
  timeoutMs?: number;
}

interface FrameWaiter {
  predicate: (frame: ServerFrame) => boolean;
  promise: Promise<ServerFrame>;
  resolve: (frame: ServerFrame) => void;
  reject: (error: unknown) => void;
  timer: ReturnType<typeof setTimeout>;
}

interface CommandWaiter {
  resolve: (frame: CommandResultFrame) => void;
  reject: (error: unknown) => void;
  timer: ReturnType<typeof setTimeout>;
}

const DEFAULT_TIMEOUTS: Required<SessionSyncTimeouts> = {
  connectMs: 10_000,
  openMs: 15_000,
  fetchMs: 15_000,
  resyncMs: 30_000,
  commandMs: 30_000,
};
const DEFAULT_ACK_THROTTLE_MS = 5000;
const DEFAULT_TRANSIENT_EMIT_MS = 33;
const DEFAULT_FETCH_LIMIT = 500;
const DEFAULT_MAX_OUTBOX = 100;
const DEFAULT_MAX_RESYNC_ATTEMPTS = 5;

function positiveInt(value: number | undefined, fallback: number, minimum = 1): number {
  if (value === undefined || !Number.isFinite(value)) return fallback;
  return Math.max(minimum, Math.floor(value));
}

function asNumber(value: bigint | number | null | undefined): number {
  if (typeof value === "number") return Number.isFinite(value) ? value : 0;
  if (typeof value === "bigint") {
    const converted = Number(value);
    return Number.isFinite(converted) ? converted : 0;
  }
  return 0;
}

function asBigInt(value: bigint | number | null | undefined): bigint {
  if (typeof value === "bigint") return value;
  if (typeof value === "number" && Number.isFinite(value)) return BigInt(Math.trunc(value));
  return 0n;
}

function isTerminalCommandState(state: OutboxCommandState): boolean {
  return TERMINAL_COMMAND_STATES.includes(state);
}

function normalizeCommandState(value: string): OutboxCommandState {
  return (KNOWN_COMMAND_STATES as readonly string[]).includes(value)
    ? (value as OutboxCommandState)
    : "sent";
}

function runtimeFromFrame(frame: RuntimeStatusFrame): SessionRuntime {
  return {
    state: toRuntimeStateName(frame.state),
    rawState: frame.state,
    reason: frame.reason,
    turnId: frame.turnId,
    updatedAtUnixMs: asNumber(frame.updatedAtUnixMs),
    source: "frame",
  };
}

/** Convert display blocks back to wire ContentBlock messages (optimistic echo). */
function sessionBlocksToProto(blocks: readonly SessionContentBlock[]) {
  return blocks.map((block) => {
    switch (block.type) {
      case "text":
        return create(ContentBlockSchema, {
          block: { case: "text", value: create(TextBlockSchema, { text: block.text }) },
        });
      case "reasoning":
        return create(ContentBlockSchema, {
          block: {
            case: "reasoning",
            value: create(ReasoningBlockSchema, { text: block.text, summary: block.summary }),
          },
        });
      case "image":
        return create(ContentBlockSchema, {
          block: {
            case: "image",
            value: create(ImageBlockSchema, {
              asset: create(AssetRefSchema, {
                assetId: block.asset.assetId,
                mime: block.asset.mime,
                name: block.asset.name,
                size: BigInt(Math.trunc(block.asset.size)),
                width: block.asset.width,
                height: block.asset.height,
                sha256: block.asset.sha256,
                url: block.asset.url,
              }),
              alt: block.alt,
            }),
          },
        });
      case "file":
        return create(ContentBlockSchema, {
          block: {
            case: "file",
            value: create(FileBlockSchema, {
              asset: create(AssetRefSchema, {
                assetId: block.asset.assetId,
                mime: block.asset.mime,
                name: block.asset.name,
                size: BigInt(Math.trunc(block.asset.size)),
                width: block.asset.width,
                height: block.asset.height,
                sha256: block.asset.sha256,
                url: block.asset.url,
              }),
            }),
          },
        });
      case "json":
        return create(ContentBlockSchema, {
          block: { case: "json", value: create(JsonBlockSchema, { json: block.json }) },
        });
      default:
        return create(ContentBlockSchema, {});
    }
  });
}

function emptyOptimisticContent(text: string): SessionContentBlock[] {
  return text === "" ? [] : [{ type: "text", text }];
}

/* -------------------------------------------------------------------------- */
/* Controller                                                                  */
/* -------------------------------------------------------------------------- */

// queueFromSnapshot converts the WTP snapshot-frame mailbox into the folded view
// shape, used only when the event window does not include the latest queue_state
// event (for example a queue changed before the snapshot window's first turn).
function queueFromSnapshot(snapshot: QueueSnapshot): SessionQueue {
  return {
    revision: Number(snapshot.revision),
    cause: "subscribe",
    items: snapshot.items.map((item) => ({
      itemId: item.itemId,
      placement: item.placement,
      position: Number(item.position),
      revision: Number(item.revision),
      clientItemId: item.clientItemId,
      contentJson: item.contentJson,
      createdAtUnixMs: Number(item.createdAtUnixMs),
      state: item.state,
      lastErrorJson: item.lastErrorJson,
    })),
  };
}

export class SessionSyncController {
  private readonly transport: V2Transport;
  private readonly limits: EventLogLimits | undefined;
  private readonly timeouts: Required<SessionSyncTimeouts>;
  private readonly ackThrottleMs: number;
  private readonly transientEmitMs: number;
  private readonly autoAck: boolean;
  private readonly fetchLimit: number;
  private readonly maxOutbox: number;
  private readonly maxResyncAttempts: number;
  private readonly now: () => number;
  private readonly commandIdFactory: (() => string) | undefined;
  private readonly clientMessageIdFactory: (() => string) | undefined;
  private readonly setTimeoutFn: (callback: () => void, ms: number) => ReturnType<typeof setTimeout>;
  private readonly clearTimeoutFn: (timer: ReturnType<typeof setTimeout>) => void;

  private sessionIdValue: string | null = null;
  private store: EventLogStore | null = null;
  private syncPhase: SyncPhase = "idle";
  private transportStateValue: V2ConnectionState = "offline";
  private lastErrorValue: ClientCoreError | null = null;
  private protocolMismatchValue: ProtocolMismatch | null = null;

  private readonly listeners = new Set<(view: SessionViewModel, state: SessionSyncState) => void>();
  private readonly waiters: FrameWaiter[] = [];

  private readonly optimistic = new Map<string, OptimisticUserMessage>();
  private readonly outbox = new Map<string, OutboxEntry>();
  private readonly commandWaiters = new Map<string, CommandWaiter>();

  private runtimeFrame: RuntimeStatusFrame | null = null;
  private queueFrame: QueueSnapshot | null = null;
  private coverageValue: SnapshotFrame["coverage"] | undefined;
  private helloValue: HelloFrame | null = null;
  private lastGap: EventGap | null = null;
  // Windowed log (design 0051): the opaque history anchor, whether older native
  // history is reachable, whether the host is online, and whether the server is
  // materializing an empty window.
  private historyCursorValue: string | null = null;
  private historyAvailableValue = false;
  private hostOnlineValue = false;
  private pendingHistoryValue = false;
  private fetchParts: { pageId: string; events: ConversationEvent[]; hasMore: boolean; nextCursor: string } | null = null;
  // Transient live deltas (design 0051 §7.3): rendered but never persisted and
  // never acked. Synthetic seqs sit above the durable head so the fold applies
  // them after the window; any durable assistant checkpoint clears the overlay.
  private transientEvents: ConversationEvent[] = [];
  private transientSeq = 0n;

  private ackedSeq = 0n;
  private pendingAckSeq = 0n;
  private ackTimer: ReturnType<typeof setTimeout> | null = null;
  private transientEmitTimer: ReturnType<typeof setTimeout> | null = null;

  private fetchInFlight: Promise<OlderPageResult> | null = null;
  private resyncRequested = false;
  /** One automatic retry after a slow replay, then surface the timeout. */
  private resyncTimedOut = false;
  private resyncAttempts = 0;
  private resyncCount = 0;
  private resyncTimer: ReturnType<typeof setTimeout> | null = null;

  private unregisterEvents: (() => void) | null = null;
  private unregisterState: (() => void) | null = null;
  private disposed = false;
  private idCounter = 0;

  /** Revisions that invalidate the folded-view cache (cheap identity checks). */
  private optimisticRevision = 0;
  private transientRevision = 0;
  private viewCache: {
    readonly view: SessionViewModel;
    readonly sessionId: string | null;
    readonly store: EventLogStore | null;
    readonly storeRevision: number;
    readonly optimisticRevision: number;
    readonly transientRevision: number;
    readonly runtimeFrame: RuntimeStatusFrame | null;
    readonly queueFrame: QueueSnapshot | null;
    readonly historyAvailable: boolean;
    readonly hostOnline: boolean;
    readonly pendingHistory: boolean;
  } | null = null;

  constructor(options: SessionSyncOptions) {
    this.transport = options.transport;
    this.limits = options.limits;
    const timeouts = options.timeouts ?? {};
    this.timeouts = {
      connectMs: positiveInt(timeouts.connectMs, DEFAULT_TIMEOUTS.connectMs),
      openMs: positiveInt(timeouts.openMs, DEFAULT_TIMEOUTS.openMs),
      fetchMs: positiveInt(timeouts.fetchMs, DEFAULT_TIMEOUTS.fetchMs),
      resyncMs: positiveInt(timeouts.resyncMs, DEFAULT_TIMEOUTS.resyncMs),
      commandMs: positiveInt(timeouts.commandMs, DEFAULT_TIMEOUTS.commandMs),
    };
    this.ackThrottleMs = options.ackThrottleMs ?? DEFAULT_ACK_THROTTLE_MS;
    const transientEmitMs = options.transientEmitMs ?? DEFAULT_TRANSIENT_EMIT_MS;
    this.transientEmitMs = Number.isFinite(transientEmitMs) ? Math.max(0, Math.floor(transientEmitMs)) : DEFAULT_TRANSIENT_EMIT_MS;
    this.autoAck = options.autoAck ?? true;
    this.fetchLimit = positiveInt(options.fetchLimit, DEFAULT_FETCH_LIMIT);
    this.maxOutbox = positiveInt(options.maxOutbox, DEFAULT_MAX_OUTBOX);
    this.maxResyncAttempts = positiveInt(options.maxResyncAttempts, DEFAULT_MAX_RESYNC_ATTEMPTS);
    this.now = options.now ?? (() => Date.now());
    this.commandIdFactory = options.commandIdFactory;
    this.clientMessageIdFactory = options.clientMessageIdFactory;
    this.setTimeoutFn = options.setTimeoutFn ?? ((callback, ms) => setTimeout(callback, ms));
    this.clearTimeoutFn = options.clearTimeoutFn ?? ((timer) => clearTimeout(timer));

    this.unregisterEvents = this.transport.onEvents(this.handleFrame);
    if (this.transport.onState) {
      this.unregisterState = this.transport.onState(this.handleTransportState);
    }
  }

  /* ------------------------------ accessors ------------------------------ */

  get phase(): SyncPhase {
    return this.syncPhase;
  }

  get sessionId(): string | null {
    return this.sessionIdValue;
  }

  get lastError(): ClientCoreError | null {
    return this.lastErrorValue;
  }

  get eventStore(): EventLogStore | null {
    return this.store;
  }

  get hello(): HelloFrame | null {
    return this.helloValue;
  }

  get coverage(): SnapshotFrame["coverage"] | undefined {
    return this.coverageValue;
  }

  getState(): SessionSyncState {
    return {
      sessionId: this.sessionIdValue,
      phase: this.syncPhase,
      transportState: this.transportStateValue,
      hasOlder: this.store?.hasOlder ?? false,
      earliestSeq: this.store?.earliestSeq ?? 0n,
      lastSeq: this.store?.lastSeq ?? 0n,
      resyncCount: this.resyncCount,
      pendingCommands: [...this.outbox.values()].filter((entry) => !isTerminalCommandState(entry.state)).length,
      optimisticMessages: this.optimistic.size,
      lastError: this.lastErrorValue,
    };
  }

  /** Current folded view (durable events + local optimistic echoes). */
  viewModel(): SessionViewModel {
    const storeRevision = this.store === null ? -1 : this.store.revision;
    const cached = this.viewCache;
    if (
      cached !== null &&
      cached.sessionId === this.sessionIdValue &&
      cached.store === this.store &&
      cached.storeRevision === storeRevision &&
      cached.optimisticRevision === this.optimisticRevision &&
      cached.transientRevision === this.transientRevision &&
      cached.runtimeFrame === this.runtimeFrame &&
      cached.queueFrame === this.queueFrame &&
      cached.historyAvailable === this.historyAvailableValue &&
      cached.hostOnline === this.hostOnlineValue &&
      cached.pendingHistory === this.pendingHistoryValue
    ) {
      return cached.view;
    }
    if (!this.store || !this.sessionIdValue) {
      const empty = emptySessionViewModel({
        sessionId: this.sessionIdValue ?? "",
        hasOlder: this.store?.hasOlder ?? false,
      });
      this.viewCache = {
        view: empty,
        sessionId: this.sessionIdValue,
        store: this.store,
        storeRevision,
        optimisticRevision: this.optimisticRevision,
        transientRevision: this.transientRevision,
        runtimeFrame: this.runtimeFrame,
        queueFrame: this.queueFrame,
        historyAvailable: this.historyAvailableValue,
        hostOnline: this.hostOnlineValue,
        pendingHistory: this.pendingHistoryValue,
      };
      return empty;
    }
    const optimisticEvents = this.optimisticEvents();
    const events = [
      ...this.store.getWindow(),
      ...optimisticEvents,
      ...this.transientEvents,
    ];
    const vm = foldSession(events, {
      sessionId: this.sessionIdValue,
      hasOlder: this.store.hasOlder,
      queue: this.queueFrame ? queueFromSnapshot(this.queueFrame) : null,
    });
    vm.historyAvailable = this.historyAvailableValue;
    vm.hostOnline = this.hostOnlineValue;
    vm.pendingHistory = this.pendingHistoryValue;
    // Transient events carry synthetic seqs for ordering only; the read cursor
    // must never advance past the durable head.
    vm.latestSeq = Number(this.store.lastSeq);
    if (this.runtimeFrame) {
      const frameRuntime = runtimeFromFrame(this.runtimeFrame);
      const current = vm.runtime;
      if (
        frameRuntime.state !== "unknown" &&
        (current.state === "unknown" || frameRuntime.updatedAtUnixMs >= current.updatedAtUnixMs)
      ) {
        vm.runtime = frameRuntime;
      }
    }
    this.viewCache = {
      view: vm,
      sessionId: this.sessionIdValue,
      store: this.store,
      storeRevision,
      optimisticRevision: this.optimisticRevision,
      transientRevision: this.transientRevision,
      runtimeFrame: this.runtimeFrame,
      queueFrame: this.queueFrame,
      historyAvailable: this.historyAvailableValue,
      hostOnline: this.hostOnlineValue,
      pendingHistory: this.pendingHistoryValue,
    };
    return vm;
  }

  subscribe(listener: (view: SessionViewModel, state: SessionSyncState) => void): () => void {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  }

  /* ------------------------------- open/close --------------------------- */

  async openSession(sessionId: string, options: OpenSessionOptions = {}): Promise<SessionViewModel> {
    if (!sessionId) {
      throw new ClientCoreError("session_id is required", { code: "event_invalid", retryable: false });
    }
    if (this.protocolMismatchValue) throw this.protocolMismatchValue;
    if (this.sessionIdValue === sessionId && this.syncPhase === "open") return this.viewModel();

    this.resetSession();
    this.sessionIdValue = sessionId;
    this.store = new EventLogStore({
      sessionId,
      limits: this.limits,
      baseSeq: options.afterSeq ?? 0n,
      onGap: (gap) => this.onGap(gap),
    });
    this.syncPhase = "connecting";
    this.transportStateValue = this.transport.isOpen() ? "online" : "connecting";
    this.emit();

    try {
      await this.ensureConnected(this.timeouts.connectMs);
    } catch (error) {
      const failure = asClientCoreError(error);
      this.fail(failure);
      throw failure;
    }
    if (this.protocolMismatchValue) {
      this.fail(this.protocolMismatchValue);
      throw this.protocolMismatchValue;
    }

    this.syncPhase = "opening";
    this.emit();
    const waiter = this.waitForFrame(
      (frame) =>
        this.frameSessionId(frame) === sessionId &&
        (frame.body.case === "snapshot" || frame.body.case === "events"),
      options.timeoutMs ?? this.timeouts.openMs,
      "open session",
    );
    try {
      this.transport.subscribe(sessionId, asBigInt(options.afterSeq ?? 0n));
    } catch (error) {
      const failure = asClientCoreError(error);
      this.cancelWaiter(waiter, failure);
      this.fail(failure);
      throw failure;
    }
    try {
      await waiter.promise;
    } catch (error) {
      const failure = asClientCoreError(error);
      this.fail(failure);
      throw failure;
    }

    this.syncPhase = "open";
    this.resyncRequested = false;
    this.resyncAttempts = 0;
    this.emit();
    if (this.autoAck) this.markRead();
    return this.viewModel();
  }

  /** Close the open session, release its log and stop timers. */
  closeSession(): void {
    if (this.sessionIdValue) {
      try {
        this.transport.unsubscribe(this.sessionIdValue);
      } catch {
        // The transport may already be closed; local cleanup still applies.
      }
    }
    this.resetSession();
    this.syncPhase = "idle";
    this.emit();
  }

  dispose(): void {
    this.closeSession();
    this.disposed = true;
    this.syncPhase = "closed";
    this.cancelTransientEmit();
    this.unregisterEvents?.();
    this.unregisterEvents = null;
    this.unregisterState?.();
    this.unregisterState = null;
    this.listeners.clear();
  }

  private resetSession(): void {
    this.cancelAckTimer();
    this.cancelTransientEmit();
    this.clearResyncTimeout();
    this.rejectWaiters(new NoOpenSessionError("session was reset"));
    this.rejectCommandWaiters(new NoOpenSessionError("session was reset"));
    this.outbox.clear();
    this.optimistic.clear();
    this.runtimeFrame = null;
    this.queueFrame = null;
    this.coverageValue = undefined;
    this.lastGap = null;
    this.fetchInFlight = null;
    this.resyncRequested = false;
    this.resyncAttempts = 0;
    this.ackedSeq = 0n;
    this.pendingAckSeq = 0n;
    this.historyCursorValue = null;
    this.historyAvailableValue = false;
    this.hostOnlineValue = false;
    this.pendingHistoryValue = false;
    this.fetchParts = null;
    this.transientEvents = [];
    this.transientSeq = 0n;
    this.transientRevision += 1;
    this.optimisticRevision += 1;
    this.store = null;
    this.sessionIdValue = null;
    this.lastErrorValue = null;
    this.viewCache = null;
  }

  /* ------------------------------- transport ---------------------------- */

  private async ensureConnected(timeoutMs: number): Promise<void> {
    if (this.transport.isOpen()) {
      this.transportStateValue = "online";
      return;
    }
    const connecting = Promise.resolve(this.transport.connect());
    await this.withTimeout(connecting, timeoutMs, "connect");
    this.transportStateValue = "online";
  }

  private handleTransportState = (state: V2ConnectionState, detail?: string): void => {
    this.transportStateValue = state;
    if (state === "online") {
      if (
        this.sessionIdValue &&
        this.store &&
        (this.syncPhase === "open" || this.syncPhase === "resyncing")
      ) {
        // A reconnect can only be trusted after a replay/snapshot from the
        // last applied seq, so request a resync instead of guessing.
        this.requestResync("reconnect");
      }
      this.flushOutbox();
    }
    void detail;
    this.emit();
  };

  /* ------------------------------- inbound ------------------------------ */

  private handleFrame = (frame: ServerFrame): void => {
    if (this.disposed) return;
    try {
      switch (frame.body.case) {
        case "hello":
          this.onHello(frame.body.value);
          break;
        case "snapshot":
          if (frame.body.value.sessionId === this.sessionIdValue) {
            this.applySnapshotFrame(frame.body.value);
          }
          break;
        case "events":
          if (frame.body.value.sessionId === this.sessionIdValue) {
            this.applyEventsFrame(frame.body.value.events);
          }
          break;
        case "transientDelta":
          if (frame.body.value.sessionId === this.sessionIdValue) {
            this.applyTransientDelta(frame.body.value);
          }
          break;
        case "fetchResult":
          if (frame.body.value.sessionId === this.sessionIdValue) {
            this.applyFetchResultFrame(frame.body.value);
          }
          break;
        case "commandResult":
          this.applyCommandResult(frame.body.value);
          break;
        case "runtime":
          if (
            !frame.body.value.sessionId ||
            !this.sessionIdValue ||
            frame.body.value.sessionId === this.sessionIdValue
          ) {
            this.runtimeFrame = frame.body.value;
            this.emit();
          }
          break;
        case "queue":
          // Queue state is eventized (queue_state); the frame remains a
          // compatibility fallback for windows that do not contain the event.
          if (
            frame.body.value.queue &&
            (!this.queueFrame || frame.body.value.queue.revision >= this.queueFrame.revision)
          ) {
            this.queueFrame = frame.body.value.queue;
            this.emit();
          }
          break;
        case "resync":
          this.onResyncFrame(frame.body.value);
          break;
        case "error":
          this.onErrorFrame(frame.body.value);
          break;
        case "pong":
        default:
          break;
      }
      this.resolveWaiters(frame);
    } catch (error) {
      const failure = asClientCoreError(error);
      this.lastErrorValue = failure;
      if (this.syncPhase === "opening" || this.syncPhase === "resyncing") {
        this.syncPhase = "error";
      }
      if (failure instanceof EventGap) this.requestResync("event_gap");
      this.rejectWaiters(failure);
      this.emit();
    }
  };

  private onHello(hello: HelloFrame): void {
    this.helloValue = hello;
    if (hello.protocolVersion && hello.protocolVersion !== WTP_V2_PROTOCOL_VERSION) {
      const mismatch = new ProtocolMismatch(WTP_V2_PROTOCOL_VERSION, hello.protocolVersion);
      this.protocolMismatchValue = mismatch;
      this.fail(mismatch);
    }
  }

  private applySnapshotFrame(frame: SnapshotFrame): void {
    const store = this.requireStore();
    this.clearTransientDeltas();
    store.applySnapshot(frame.fromSeq, frame.toSeq, frame.events, frame.hasOlder, frame.coverage);
    this.historyCursorValue = frame.historyCursor ? frame.historyCursor : null;
    this.historyAvailableValue = frame.historyAvailable === true;
    this.hostOnlineValue = frame.hostOnline === true;
    this.pendingHistoryValue = frame.pending === true;
    this.fetchParts = null;
    if (frame.coverage) this.coverageValue = frame.coverage;
    if (frame.runtime) this.runtimeFrame = frame.runtime;
    if (frame.queue) this.queueFrame = frame.queue;
    this.resolveOptimistic(frame.events);
    this.completeResync();
    if (this.autoAck) this.markRead();
    this.emit();
  }

  private applyEventsFrame(events: readonly ConversationEvent[]): void {
    const store = this.requireStore();
    const result = store.appendEvents(events);
    if (result.appliedEvents.length > 0) {
      if (result.appliedEvents.some((event) => event.type === "assistant/delta" || event.type === "assistant/message")) {
        // The durable checkpoint (or settlement) contains the streamed text.
        this.clearTransientDeltas();
      }
      this.resolveOptimistic(result.appliedEvents);
      if (this.autoAck) this.markRead();
    }
    if (result.gap === null) this.completeResync();
    if (result.appliedEvents.length > 0 || result.gap === null) this.emit();
  }

  private applyTransientDelta(frame: TransientDeltaFrame): void {
    if (!this.store) return;
    const base = this.store.lastSeq;
    for (const event of frame.events) {
      this.transientSeq += 1n;
      this.transientEvents.push({ ...event, seq: base + this.transientSeq } as ConversationEvent);
    }
    if (this.transientEvents.length > 4000) {
      this.transientEvents.splice(0, this.transientEvents.length - 4000);
    }
    this.transientRevision += 1;
    // Streaming chunks arrive many times per second; coalesce them into one
    // view emission per frame budget instead of folding + notifying every
    // delta. A durable frame/resync/dispose below flushes immediately.
    this.scheduleTransientEmit();
  }

  private clearTransientDeltas(): void {
    if (this.transientEvents.length > 0 || this.transientSeq !== 0n) this.transientRevision += 1;
    this.transientEvents = [];
    this.transientSeq = 0n;
  }

  private scheduleTransientEmit(): void {
    if (this.disposed || this.transientEmitTimer !== null) return;
    this.transientEmitTimer = this.setTimeoutFn(() => {
      this.transientEmitTimer = null;
      if (this.disposed) return;
      this.emit();
    }, this.transientEmitMs);
  }

  private cancelTransientEmit(): void {
    if (this.transientEmitTimer !== null) {
      this.clearTimeoutFn(this.transientEmitTimer);
      this.transientEmitTimer = null;
    }
  }

  private applyFetchResultFrame(frame: FetchResultFrame): void {
    const store = this.requireStore();
    const pageId = frame.pageId ?? "";
    if (pageId) {
      if (this.fetchParts === null || this.fetchParts.pageId !== pageId) {
        this.fetchParts = { pageId, events: [], hasMore: false, nextCursor: "" };
      }
      this.fetchParts.events.push(...frame.events);
      if (frame.hasMore) this.fetchParts.hasMore = true;
      if (frame.nextCursor) this.fetchParts.nextCursor = frame.nextCursor;
      if (!frame.done) return;
      const page = this.fetchParts;
      this.fetchParts = null;
      store.prependEvents(page.events, page.hasMore);
      if (page.nextCursor) this.historyCursorValue = page.nextCursor;
      this.emit();
      return;
    }
    // Older servers answer with a single frame.
    store.prependEvents(frame.events, frame.hasMore);
    if (frame.nextCursor) this.historyCursorValue = frame.nextCursor;
    this.emit();
  }

  private applyCommandResult(frame: CommandResultFrame): void {
    const entry = this.outbox.get(frame.commandId);
    const state = normalizeCommandState(frame.state);
    if (entry) {
      entry.state = state;
      entry.errorCode = frame.errorCode;
      entry.errorMessage = frame.errorMessage;
      entry.resultJson = frame.resultJson;
      entry.lastUpdatedAt = this.now();
    }
    const waiter = this.commandWaiters.get(frame.commandId);
    if (!waiter) return;
    if (state === "succeeded" || state === "result_unknown") {
      this.settleCommandWaiter(frame.commandId, "resolve", frame);
      return;
    }
    if (state === "failed" || state === "expired") {
      this.settleCommandWaiter(
        frame.commandId,
        "reject",
        new RemoteProtocolError(
          frame.errorMessage || `command ${state}`,
          isWtpErrorCode(frame.errorCode) ? frame.errorCode : "protocol_error",
          false,
          "",
          { state, commandId: frame.commandId },
        ),
      );
      const clientMessageId = entry?.clientMessageId || frame.clientMessageId;
      if (clientMessageId && this.optimistic.delete(clientMessageId)) {
        // Dropping the local echo changes the fold input even though no
        // durable event arrived; invalidate the cached view.
        this.optimisticRevision += 1;
      }
      this.emit();
      return;
    }
    // accepted / running: keep waiting for the terminal state.
  }

  private onResyncFrame(frame: ResyncFrame): void {
    if (frame.sessionId && frame.sessionId !== this.sessionIdValue) return;
    this.resyncCount += 1;
    if (this.resyncAttempts + 1 > this.maxResyncAttempts) {
      this.fail(this.lastGap ?? new EventGap(asBigInt(frame.requiredFromSeq), asBigInt(frame.requiredFromSeq), "resync rejected by server"));
      return;
    }
    if (!this.sessionIdValue) return;
    this.resyncAttempts += 1;
    this.resyncRequested = true;
    this.syncPhase = "resyncing";
    try {
      // after_seq=0 asks the Server for a fresh window snapshot.
      this.transport.subscribe(this.sessionIdValue, 0n);
    } catch (error) {
      this.fail(asClientCoreError(error));
      return;
    }
    this.armResyncTimeout();
    this.emit();
  }

  private onErrorFrame(frame: ErrorFrame): void {
    const error = errorFromFrame(frame);
    this.lastErrorValue = error;
    if (error instanceof ProtocolMismatch) {
      this.protocolMismatchValue = error;
      this.fail(error);
      return;
    }
    if (this.syncPhase === "opening" || this.syncPhase === "resyncing") {
      this.syncPhase = "error";
    }
    this.rejectWaiters(error);
    this.emit();
  }

  /* -------------------------------- resync ------------------------------ */

  private onGap(gap: EventGap): void {
    this.lastGap = gap;
    this.resyncCount += 1;
    this.requestResync("seq_gap");
  }

  private requestResync(reason: string): void {
    if (!this.sessionIdValue || !this.store) return;
    if (this.disposed || this.syncPhase === "closed" || this.syncPhase === "idle") return;
    if (this.resyncRequested) return;
    if (this.resyncAttempts + 1 > this.maxResyncAttempts) {
      this.fail(
        this.lastGap ??
          new EventGap(this.store.lastSeq + 1n, this.store.lastSeq + 1n, `resync failed: ${reason}`),
      );
      return;
    }
    this.resyncRequested = true;
    this.resyncAttempts += 1;
    // Important: keep the applied prefix; the Server replays after lastSeq and
    // the gap is filled before anything is folded.
    const anchor = this.store.lastSeq;
    this.syncPhase = "resyncing";
    try {
      this.transport.subscribe(this.sessionIdValue, anchor);
    } catch (error) {
      this.fail(
        this.lastGap ?? new EventGap(anchor + 1n, anchor + 1n, `resync failed: ${reason}`),
      );
      return;
    }
    this.armResyncTimeout();
    this.emit();
  }

  private completeResync(): void {
    this.clearResyncTimeout();
    this.resyncRequested = false;
    this.resyncTimedOut = false;
    this.resyncAttempts = 0;
    if (this.syncPhase === "resyncing") this.syncPhase = "open";
  }

  /**
   * A resync reply (replay or snapshot) is a bounded wait too: if it never
   * arrives the session must surface an error instead of spinning forever.
   */
  private armResyncTimeout(): void {
    if (this.resyncTimer !== null) return;
    const timeoutMs = this.timeouts.resyncMs;
    this.resyncTimer = this.setTimeoutFn(() => {
      this.resyncTimer = null;
      if (this.syncPhase !== "resyncing") return;
      if (!this.resyncTimedOut) {
        this.resyncTimedOut = true;
        this.resyncRequested = false;
        this.requestResync("resync_timeout");
        return;
      }
      this.fail(new SyncTimeoutError("resync replay", timeoutMs));
    }, timeoutMs);
  }

  private clearResyncTimeout(): void {
    if (this.resyncTimer !== null) {
      this.clearTimeoutFn(this.resyncTimer);
      this.resyncTimer = null;
    }
  }

  /* ------------------------------ older pages --------------------------- */

  async loadOlder(options: LoadOlderOptions = {}): Promise<OlderPageResult> {
    const sessionId = this.requireSessionId();
    const store = this.requireStore();
    if (!store.hasOlder || store.size === 0) {
      return { loaded: 0, hasOlder: store.hasOlder, limitReached: false };
    }
    if (this.fetchInFlight) return this.fetchInFlight;

    const before = store.earliestSeq;
    const beforeSize = store.size;
    const limit = positiveInt(options.limit, this.fetchLimit);
    const timeoutMs = positiveInt(options.timeoutMs, this.timeouts.fetchMs);

    const run = (async (): Promise<OlderPageResult> => {
      // A page may be split into several fetch_result parts sharing one
      // page_id. Wait for the terminator: resolving on the first part made
      // Load earlier report zero new events and retry forever.
      const waiter = this.waitForFrame(
        (frame) =>
          frame.body.case === "fetchResult" &&
          frame.body.value.sessionId === sessionId &&
          (frame.body.value.done === true || !frame.body.value.pageId),
        timeoutMs,
        "fetch older events",
      );
      try {
        this.transport.fetch(sessionId, before, limit, this.historyCursorValue ?? "");
      } catch (error) {
        const failure = asClientCoreError(error);
        this.cancelWaiter(waiter, failure);
        throw failure;
      }
      await waiter.promise;
      const current = this.requireStore();
      return { loaded: current.size - beforeSize, hasOlder: current.hasOlder, limitReached: current.prependLimitReached };
    })();

    this.fetchInFlight = run;
    void run
      .finally(() => {
        if (this.fetchInFlight === run) this.fetchInFlight = null;
      })
      .catch(() => {
        // The original promise is returned to the caller; this only clears
        // the single-flight slot on rejection.
      });
    return run;
  }

  /* --------------------------------- ack -------------------------------- */

  /** Record read progress; the wire ack is throttled by ackThrottleMs. */
  markRead(seq?: bigint | number): void {
    if (!this.store || !this.sessionIdValue) return;
    const target = seq === undefined ? this.store.lastSeq : asBigInt(seq);
    const clamped = target > this.store.lastSeq ? this.store.lastSeq : target;
    if (clamped > this.pendingAckSeq) this.pendingAckSeq = clamped;
    this.scheduleAck();
  }

  /** Send the pending ack immediately (visibility change / session close). */
  flushAck(): void {
    this.cancelAckTimer();
    if (!this.sessionIdValue) return;
    if (this.pendingAckSeq <= this.ackedSeq) return;
    const seq = this.pendingAckSeq;
    try {
      this.transport.ack(this.sessionIdValue, seq);
      this.ackedSeq = seq;
    } catch (error) {
      this.lastErrorValue = asClientCoreError(error);
    }
  }

  private scheduleAck(): void {
    if (this.ackTimer !== null) return;
    if (this.pendingAckSeq <= this.ackedSeq) return;
    this.ackTimer = this.setTimeoutFn(() => {
      this.ackTimer = null;
      this.flushAck();
    }, this.ackThrottleMs);
  }

  private cancelAckTimer(): void {
    if (this.ackTimer !== null) {
      this.clearTimeoutFn(this.ackTimer);
      this.ackTimer = null;
    }
  }

  /* ----------------------------- optimistic ----------------------------- */

  addOptimisticUserMessage(
    sessionId: string,
    input: AddOptimisticUserMessageInput,
  ): OptimisticUserMessage {
    if (this.sessionIdValue !== sessionId) {
      throw new NoOpenSessionError(`session ${sessionId} is not open`);
    }
    const clientMessageId = input.clientMessageId ?? this.newClientMessageId();
    const record: OptimisticUserMessage = {
      sessionId,
      clientMessageId,
      text: input.text,
      content: input.content ?? emptyOptimisticContent(input.text),
      commandId: input.commandId ?? "",
      tsUnixMs: input.tsUnixMs ?? this.now(),
    };
    this.optimistic.set(clientMessageId, record);
    this.optimisticRevision += 1;
    this.emit();
    return record;
  }

  removeOptimisticUserMessage(clientMessageId: string): boolean {
    const removed = this.optimistic.delete(clientMessageId);
    if (removed) {
      this.optimisticRevision += 1;
      this.emit();
    }
    return removed;
  }

  optimisticMessages(): OptimisticUserMessage[] {
    return [...this.optimistic.values()];
  }

  private optimisticEvents(): ConversationEvent[] {
    if (this.optimistic.size === 0) return [];
    const base = this.store?.lastSeq ?? 0n;
    const events: ConversationEvent[] = [];
    let offset = 1n;
    for (const record of this.optimistic.values()) {
      events.push(
        create(ConversationEventSchema, {
          eventId: `optimistic:${record.clientMessageId}`,
          seq: base + offset,
          tsUnixMs: BigInt(Math.max(1, Math.trunc(record.tsUnixMs))),
          type: "user/message",
          clientMessageId: record.clientMessageId,
          body: create(EventBodySchema, {
            event: {
              case: "userMessage",
              value: create(UserMessageSchema, {
                rpcId: record.clientMessageId,
                content: sessionBlocksToProto(record.content),
              }),
            },
          }),
        }),
      );
      offset += 1n;
    }
    return events;
  }

  /** Drop optimistic echoes whose durable rpc_id/client_message_id arrived. */
  private resolveOptimistic(events: readonly ConversationEvent[]): void {
    if (this.optimistic.size === 0) return;
    let changed = false;
    for (const event of events) {
      if (event.type !== "user/message") continue;
      const body = event.body?.event;
      const rpcId = body?.case === "userMessage" ? body.value.rpcId : "";
      const durableId = rpcId || event.clientMessageId;
      if (durableId && this.optimistic.delete(durableId)) changed = true;
    }
    if (changed) {
      this.optimisticRevision += 1;
      this.emit();
    }
  }

  /* ------------------------------- commands ----------------------------- */

  async sendMessage(input: SendMessageInput): Promise<CommandResultFrame> {
    const sessionId = this.requireSessionId();
    const clientMessageId = input.clientMessageId ?? this.newClientMessageId();
    const commandId = input.commandId ?? this.newCommandId();
    if (input.optimistic !== false) {
      this.addOptimisticUserMessage(sessionId, {
        clientMessageId,
        text: input.text,
        commandId,
      });
    }
    const command = create(CommandFrameSchema, {
      commandId,
      sessionId,
      hostId: input.hostId ?? "",
      harnessId: input.harnessId ?? "",
      clientMessageId,
      command: {
        case: "sendMessage",
        value: create(SendMessageSchema, {
          text: input.text,
          attachmentIds: input.attachmentIds ?? [],
          mode: input.mode ?? "queue",
        }),
      },
    });
    return this.sendCommand(command, { timeoutMs: input.timeoutMs });
  }

  /** Decide one approval/notice through the durable command outbox. */
  async respondNotice(
    input: { noticeId: string; optionId: string; revision: number; responseJson?: string },
    options: CommandOptions = {},
  ): Promise<CommandResultFrame> {
    const sessionId = this.requireSessionId();
    const command = create(CommandFrameSchema, {
      commandId: this.newCommandId(),
      sessionId,
      command: {
        case: "respondNotice",
        value: create(RespondNoticeSchema, {
          noticeId: input.noticeId,
          noticeRevision: BigInt(Math.max(0, Math.trunc(input.revision))),
          optionId: input.optionId,
          responseJson: input.responseJson ?? "",
        }),
      },
    });
    return this.sendCommand(command, options);
  }

  async interrupt(options: CommandOptions = {}): Promise<CommandResultFrame> {
    const sessionId = this.requireSessionId();
    const command = create(CommandFrameSchema, {
      commandId: this.newCommandId(),
      sessionId,
      command: { case: "interruptSession", value: create(InterruptSessionSchema, {}) },
    });
    return this.sendCommand(command, options);
  }

  /**
   * Send a command through the durable outbox. Re-sending the same
   * `command_id` is the retry mechanism (idempotent on the Server).
   */
  async sendCommand(command: CommandFrame, options: CommandOptions = {}): Promise<CommandResultFrame> {
    const sessionId = this.requireSessionId();
    if (!command.commandId) {
      throw new ClientCoreError("command_id is required", { code: "protocol_error", retryable: false });
    }
    if (command.sessionId && command.sessionId !== sessionId) {
      throw new ClientCoreError("command belongs to a different session", {
        code: "protocol_error",
        retryable: false,
      });
    }
    const timeoutMs = positiveInt(options.timeoutMs, this.timeouts.commandMs);
    const existing = this.outbox.get(command.commandId);
    if (existing && !isTerminalCommandState(existing.state)) {
      const wait = this.waitForCommandResult(existing.commandId, timeoutMs);
      this.dispatchCommand(existing);
      return wait;
    }

    const entry: OutboxEntry = {
      commandId: command.commandId,
      sessionId: command.sessionId || sessionId,
      clientMessageId: command.clientMessageId,
      state: "queued",
      attempts: 0,
      createdAt: this.now(),
      lastSentAt: 0,
      lastUpdatedAt: this.now(),
      errorCode: "",
      errorMessage: "",
      resultJson: "",
      frame: command,
    };
    this.outbox.set(entry.commandId, entry);
    this.evictOutbox();
    const wait = this.waitForCommandResult(entry.commandId, timeoutMs);
    this.dispatchCommand(entry);
    return wait;
  }

  /** Retry an unsettled command with the exact same command_id. */
  retryCommand(commandId: string): boolean {
    const entry = this.outbox.get(commandId);
    if (!entry) return false;
    if (isTerminalCommandState(entry.state)) return false;
    this.dispatchCommand(entry);
    return true;
  }

  listOutbox(): OutboxEntry[] {
    return [...this.outbox.values()];
  }

  getOutboxEntry(commandId: string): OutboxEntry | undefined {
    return this.outbox.get(commandId);
  }

  private dispatchCommand(entry: OutboxEntry): void {
    if (!this.transport.isOpen()) {
      entry.state = "queued";
      entry.lastUpdatedAt = this.now();
      return;
    }
    try {
      this.transport.sendCommand(entry.frame);
      entry.state = "sent";
      entry.attempts += 1;
      entry.lastSentAt = this.now();
      entry.lastUpdatedAt = entry.lastSentAt;
    } catch (error) {
      entry.state = "queued";
      entry.lastUpdatedAt = this.now();
      this.settleCommandWaiter(entry.commandId, "reject", asClientCoreError(error));
    }
  }

  private flushOutbox(): void {
    if (!this.transport.isOpen()) return;
    for (const entry of this.outbox.values()) {
      if (isTerminalCommandState(entry.state)) continue;
      if (
        entry.state === "queued" ||
        entry.state === "sent" ||
        entry.state === "uncertain" ||
        entry.state === "accepted" ||
        entry.state === "running"
      ) {
        this.dispatchCommand(entry);
      }
    }
  }

  private evictOutbox(): void {
    while (this.outbox.size > this.maxOutbox) {
      const removable = [...this.outbox.values()].find((entry) => isTerminalCommandState(entry.state));
      if (!removable) break;
      this.outbox.delete(removable.commandId);
    }
  }

  private waitForCommandResult(commandId: string, timeoutMs: number): Promise<CommandResultFrame> {
    return new Promise<CommandResultFrame>((resolve, reject) => {
      const timer = this.setTimeoutFn(() => {
        this.commandWaiters.delete(commandId);
        const entry = this.outbox.get(commandId);
        if (entry && !isTerminalCommandState(entry.state)) {
          entry.state = "uncertain";
          entry.lastUpdatedAt = this.now();
        }
        reject(new SyncTimeoutError(`command ${commandId}`, timeoutMs));
      }, timeoutMs);
      this.commandWaiters.set(commandId, { resolve, reject, timer });
    });
  }

  private settleCommandWaiter(
    commandId: string,
    mode: "resolve" | "reject",
    value: CommandResultFrame | unknown,
  ): void {
    const waiter = this.commandWaiters.get(commandId);
    if (!waiter) return;
    this.commandWaiters.delete(commandId);
    this.clearTimeoutFn(waiter.timer);
    if (mode === "resolve") waiter.resolve(value as CommandResultFrame);
    else waiter.reject(value);
  }

  private rejectCommandWaiters(error: unknown): void {
    for (const [commandId, waiter] of [...this.commandWaiters]) {
      this.commandWaiters.delete(commandId);
      this.clearTimeoutFn(waiter.timer);
      waiter.reject(error);
    }
  }

  /* ------------------------------ frame waits --------------------------- */

  private waitForFrame(
    predicate: (frame: ServerFrame) => boolean,
    timeoutMs: number,
    operation: string,
  ): FrameWaiter {
    let resolve!: (frame: ServerFrame) => void;
    let reject!: (error: unknown) => void;
    const promise = new Promise<ServerFrame>((res, rej) => {
      resolve = res;
      reject = rej;
    });
    const waiter: FrameWaiter = {
      predicate,
      promise,
      resolve,
      reject,
      timer: undefined as unknown as ReturnType<typeof setTimeout>,
    };
    waiter.timer = this.setTimeoutFn(() => {
      const index = this.waiters.indexOf(waiter);
      if (index >= 0) this.waiters.splice(index, 1);
      reject(new SyncTimeoutError(operation, timeoutMs));
    }, timeoutMs);
    this.waiters.push(waiter);
    return waiter;
  }

  private resolveWaiters(frame: ServerFrame): void {
    for (const waiter of [...this.waiters]) {
      if (!waiter.predicate(frame)) continue;
      this.settleWaiter(waiter, "resolve", frame);
    }
  }

  private cancelWaiter(waiter: FrameWaiter, error: unknown): void {
    this.settleWaiter(waiter, "reject", error);
  }

  private rejectWaiters(error: unknown): void {
    for (const waiter of [...this.waiters]) this.settleWaiter(waiter, "reject", error);
  }

  private settleWaiter(waiter: FrameWaiter, mode: "resolve" | "reject", value: unknown): void {
    const index = this.waiters.indexOf(waiter);
    if (index < 0) return;
    this.waiters.splice(index, 1);
    this.clearTimeoutFn(waiter.timer);
    if (mode === "resolve") waiter.resolve(value as ServerFrame);
    else waiter.reject(value);
  }

  /* -------------------------------- helpers ----------------------------- */

  private withTimeout<T>(promise: Promise<T>, timeoutMs: number, operation: string): Promise<T> {
    return new Promise<T>((resolve, reject) => {
      let settled = false;
      const timer = this.setTimeoutFn(() => {
        if (settled) return;
        settled = true;
        reject(new SyncTimeoutError(operation, timeoutMs));
      }, timeoutMs);
      promise.then(
        (value) => {
          if (settled) return;
          settled = true;
          this.clearTimeoutFn(timer);
          resolve(value);
        },
        (error) => {
          if (settled) return;
          settled = true;
          this.clearTimeoutFn(timer);
          reject(error);
        },
      );
    });
  }

  private frameSessionId(frame: ServerFrame): string {
    switch (frame.body.case) {
      case "snapshot":
        return frame.body.value.sessionId;
      case "events":
        return frame.body.value.sessionId;
      case "fetchResult":
        return frame.body.value.sessionId;
      case "resync":
        return frame.body.value.sessionId;
      case "runtime":
        return frame.body.value.sessionId;
      default:
        return "";
    }
  }

  private requireSessionId(): string {
    if (!this.sessionIdValue) throw new NoOpenSessionError();
    return this.sessionIdValue;
  }

  private requireStore(): EventLogStore {
    if (!this.store) throw new NoOpenSessionError();
    return this.store;
  }

  private fail(error: ClientCoreError): void {
    this.clearResyncTimeout();
    this.lastErrorValue = error;
    if (this.syncPhase !== "idle" && this.syncPhase !== "closed") this.syncPhase = "error";
    this.rejectWaiters(error);
    this.rejectCommandWaiters(error);
    this.emit();
  }

  private emit(): void {
    // Any durable emit also flushes pending transient state (the view includes
    // the transient overlay), so cancel the coalescing timer to avoid a
    // duplicate follow-up emission.
    this.cancelTransientEmit();
    if (this.listeners.size === 0) return;
    const view = this.viewModel();
    const state = this.getState();
    for (const listener of [...this.listeners]) {
      try {
        listener(view, state);
      } catch {
        // A throwing view listener must not break the sync loop.
      }
    }
  }

  private newCommandId(): string {
    if (this.commandIdFactory) return this.commandIdFactory();
    const randomUUID = globalThis.crypto?.randomUUID;
    if (typeof randomUUID === "function") return `cmd_${randomUUID.call(globalThis.crypto)}`;
    this.idCounter += 1;
    return `cmd_${this.now()}_${this.idCounter}`;
  }

  private newClientMessageId(): string {
    if (this.clientMessageIdFactory) return this.clientMessageIdFactory();
    const randomUUID = globalThis.crypto?.randomUUID;
    if (typeof randomUUID === "function") return `msg_${randomUUID.call(globalThis.crypto)}`;
    this.idCounter += 1;
    return `msg_${this.now()}_${this.idCounter}`;
  }
}
