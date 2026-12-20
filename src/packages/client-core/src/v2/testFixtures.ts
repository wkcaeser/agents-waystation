// Shared test fixtures for the v2 client-core tests.
//
// Builders create real generated protobuf messages (no hand-written DTOs), and
// FakeTransport implements the abstract transport contract so the sync
// controller is exercised end to end without a DOM/WebSocket.

import { create } from "@bufbuild/protobuf";
import {
  AssistantDeltaSchema,
  AssistantMessageSchema,
  AssistantAttemptSchema,
  ContentBlockSchema,
  ContentDeltaSchema,
  ConversationEventSchema,
  EventBodySchema,
  NoticeCreatedSchema,
  NoticeResolvedSchema,
  NoticeOptionSchema,
  QueueItemSchema,
  QueueSnapshotSchema,
  QueueStateSchema,
  RuntimeStateSchema,
  SessionMetaSchema,
  StepEndSchema,
  StepStartSchema,
  TextBlockSchema,
  TextDeltaSchema,
  ReasoningDeltaSchema,
  ToolArgsDeltaSchema,
  TokenUsageSchema,
  ToolCallSchema,
  ToolErrorSchema,
  ToolResultSchema,
  TurnEndSchema,
  TurnStartSchema,
  UnknownNativeSchema,
  UserMessageSchema,
  type ConversationEvent,
  type EventBody,
} from "@waystation/protocol-bindings/v2/conversation";
import {
  CommandResultFrameSchema,
  ErrorFrameSchema,
  RuntimeStatusFrameSchema,
  type RuntimeStatusFrame,
} from "@waystation/protocol-bindings/v2/common";
import {
  SnapshotFrameSchema,
  QueueSnapshotFrameSchema,
  EventsFrameSchema,
  FetchResultFrameSchema,
  ResyncFrameSchema,
  HelloFrameSchema,
  TransientDeltaFrameSchema,
  ServerFrameSchema,
  type CommandFrame,
  type ServerFrame,
} from "@waystation/protocol-bindings/v2/sync";
import type { V2ConnectionState, V2FrameHandler, V2StateHandler, V2Transport } from "./sync";

export const TEST_SESSION_ID = "session-1";
/** Stable base so every fixture ts is > 0 (INV-4). */
export const TEST_TS_BASE = 1_700_000_000_000;

export interface EventOptions {
  eventId?: string;
  ts?: number;
  turnId?: string;
  stepId?: string;
  messageId?: string;
  attemptId?: string;
  callId?: string;
  clientMessageId?: string;
  sourceOrdinal?: string;
  synthetic?: boolean;
  ignorable?: boolean;
}

function defaultEventId(type: string, seq: number): string {
  return `${type}#${seq}`;
}

function makeEvent(
  seq: number,
  type: string,
  body: EventBody | undefined,
  options: EventOptions = {},
): ConversationEvent {
  return create(ConversationEventSchema, {
    eventId: options.eventId ?? defaultEventId(type, seq),
    seq: BigInt(seq),
    tsUnixMs: BigInt(options.ts ?? TEST_TS_BASE + seq),
    type,
    ...(body ? { body } : {}),
    turnId: options.turnId ?? "",
    stepId: options.stepId ?? "",
    messageId: options.messageId ?? "",
    attemptId: options.attemptId ?? "",
    callId: options.callId ?? "",
    clientMessageId: options.clientMessageId ?? "",
    sourceOrdinal: options.sourceOrdinal ?? "",
    synthetic: options.synthetic ?? false,
    ignorable: options.ignorable ?? false,
  });
}

export function turnStartEvent(seq: number, turnIndex: number, options: EventOptions = {}): ConversationEvent {
  return makeEvent(seq, "turn/start", create(EventBodySchema, {
    event: { case: "turnStart", value: create(TurnStartSchema, { turnIndex }) },
  }), options);
}

export function turnEndEvent(
  seq: number,
  turnIndex: number,
  reason: string,
  options: EventOptions & { errorMessage?: string } = {},
): ConversationEvent {
  return makeEvent(seq, "turn/end", create(EventBodySchema, {
    event: {
      case: "turnEnd",
      value: create(TurnEndSchema, { turnIndex, reason, errorMessage: options.errorMessage ?? "" }),
    },
  }), options);
}

export function stepStartEvent(seq: number, turnIndex: number, stepIndex: number, options: EventOptions = {}): ConversationEvent {
  return makeEvent(seq, "step/start", create(EventBodySchema, {
    event: { case: "stepStart", value: create(StepStartSchema, { turnIndex, stepIndex }) },
  }), options);
}

export function stepEndEvent(seq: number, turnIndex: number, stepIndex: number, options: EventOptions = {}): ConversationEvent {
  return makeEvent(seq, "step/end", create(EventBodySchema, {
    event: { case: "stepEnd", value: create(StepEndSchema, { turnIndex, stepIndex }) },
  }), options);
}

export function userMessageEvent(
  seq: number,
  text: string,
  options: EventOptions & { rpcId?: string } = {},
): ConversationEvent {
  return makeEvent(seq, "user/message", create(EventBodySchema, {
    event: {
      case: "userMessage",
      value: create(UserMessageSchema, {
        content: [create(ContentBlockSchema, {
          block: { case: "text", value: create(TextBlockSchema, { text }) },
        })],
        rpcId: options.rpcId ?? options.clientMessageId ?? "",
      }),
    },
  }), options);
}

export function assistantDeltaEvent(
  seq: number,
  text: string,
  options: EventOptions & { blockIndex?: number; kind?: "text" | "reasoning" | "toolArgs" } = {},
): ConversationEvent {
  return makeEvent(seq, "assistant/delta", create(EventBodySchema, {
    event: {
      case: "assistantDelta",
      value: create(AssistantDeltaSchema, {
        blockIndex: options.blockIndex ?? 0,
        chunk: createContentDelta(text, options.kind ?? "text"),
      }),
    },
  }), options);
}

function createContentDelta(text: string, kind: "text" | "reasoning" | "toolArgs") {
  return create(ContentDeltaSchema, {
    chunk:
      kind === "text"
        ? { case: "text", value: create(TextDeltaSchema, { text }) }
        : kind === "reasoning"
          ? { case: "reasoning", value: create(ReasoningDeltaSchema, { text }) }
          : { case: "toolArgs", value: create(ToolArgsDeltaSchema, { text }) },
  });
}

export function assistantMessageEvent(
  seq: number,
  text: string,
  options: EventOptions & { interrupted?: boolean; stopReason?: string; usage?: boolean } = {},
): ConversationEvent {
  return makeEvent(seq, "assistant/message", create(EventBodySchema, {
    event: {
      case: "assistantMessage",
      value: create(AssistantMessageSchema, {
        content: text === ""
          ? []
          : [create(ContentBlockSchema, {
              block: { case: "text", value: create(TextBlockSchema, { text }) },
            })],
        usage: options.usage
          ? create(TokenUsageSchema, { inputTokens: 10n, outputTokens: 20n })
          : undefined,
        interrupted: options.interrupted ?? false,
        stopReason: options.stopReason ?? "stop",
      }),
    },
  }), options);
}

export function assistantAttemptEvent(
  seq: number,
  outcome: string,
  options: EventOptions & { errorMessage?: string } = {},
): ConversationEvent {
  return makeEvent(seq, "assistant/attempt", create(EventBodySchema, {
    event: {
      case: "assistantAttempt",
      value: create(AssistantAttemptSchema, { outcome, errorMessage: options.errorMessage ?? "" }),
    },
  }), options);
}

export function toolCallEvent(
  seq: number,
  callId: string,
  name: string,
  options: EventOptions & { argumentsJson?: string; title?: string } = {},
): ConversationEvent {
  return makeEvent(seq, "tool/call", create(EventBodySchema, {
    event: {
      case: "toolCall",
      value: create(ToolCallSchema, {
        name,
        argumentsJson: options.argumentsJson ?? "{}",
        title: options.title ?? "",
      }),
    },
  }), { ...options, callId });
}

export function toolResultEvent(
  seq: number,
  callId: string,
  options: EventOptions & { text?: string; isError?: boolean; errorCode?: string; metaJson?: string } = {},
): ConversationEvent {
  return makeEvent(seq, "tool/result", create(EventBodySchema, {
    event: {
      case: "toolResult",
      value: create(ToolResultSchema, {
        content: options.text
          ? [create(ContentBlockSchema, {
              block: { case: "text", value: create(TextBlockSchema, { text: options.text }) },
            })]
          : [],
        isError: options.isError ?? false,
        error: options.isError
          ? create(ToolErrorSchema, { name: "tool_error", code: options.errorCode ?? "failed", reason: "boom" })
          : undefined,
        metaJson: options.metaJson ?? "",
      }),
    },
  }), { ...options, callId });
}

export function noticeCreatedEvent(
  seq: number,
  noticeId: string,
  revision: number,
  options: EventOptions & {
    kind?: string;
    title?: string;
    body?: string;
    options?: Array<{ optionId: string; label: string; kind: string }>;
  } = {},
): ConversationEvent {
  return makeEvent(seq, "notice_created", create(EventBodySchema, {
    event: {
      case: "noticeCreated",
      value: create(NoticeCreatedSchema, {
        noticeId,
        revision: BigInt(revision),
        kind: options.kind ?? "approval",
        title: options.title ?? "Approve?",
        body: options.body ?? "",
        options: (options.options ?? [{ optionId: "allow", label: "Allow", kind: "allow" }]).map((option) =>
          create(NoticeOptionSchema, option),
        ),
        detailsJson: "{}",
        expiresAtUnixMs: 0n,
      }),
    },
  }), options);
}

export function noticeResolvedEvent(
  seq: number,
  noticeId: string,
  revision: number,
  resolution: string,
  options: EventOptions & { optionId?: string } = {},
): ConversationEvent {
  return makeEvent(seq, "notice_resolved", create(EventBodySchema, {
    event: {
      case: "noticeResolved",
      value: create(NoticeResolvedSchema, {
        noticeId,
        revision: BigInt(revision),
        optionId: options.optionId ?? "allow",
        resolution,
      }),
    },
  }), { ...options, turnId: options.turnId ?? "" });
}

export function runtimeStateEvent(
  seq: number,
  state: string,
  options: EventOptions & { reason?: string } = {},
): ConversationEvent {
  return makeEvent(seq, "runtime_state", create(EventBodySchema, {
    event: {
      case: "runtimeState",
      value: create(RuntimeStateSchema, { state, reason: options.reason ?? "" }),
    },
  }), options);
}

export function sessionMetaEvent(
  seq: number,
  options: EventOptions & {
    title?: string;
    cwd?: string;
    model?: string;
    reasoningEffort?: string;
    permissionMode?: string;
    archived?: boolean;
  } = {},
): ConversationEvent {
  return makeEvent(seq, "session_meta", create(EventBodySchema, {
    event: {
      case: "sessionMeta",
      value: create(SessionMetaSchema, {
        title: options.title ?? "",
        cwd: options.cwd ?? "",
        model: options.model ?? "",
        reasoningEffort: options.reasoningEffort ?? "",
        permissionMode: options.permissionMode ?? "",
        archived: options.archived ?? false,
      }),
    },
  }), options);
}

export function queueStateEvent(
  seq: number,
  revision: number,
  options: EventOptions & { cause?: string; itemIds?: string[] } = {},
): ConversationEvent {
  return makeEvent(seq, "queue_state", create(EventBodySchema, {
    event: {
      case: "queueState",
      value: create(QueueStateSchema, {
        revision: BigInt(revision),
        cause: options.cause ?? "enqueue",
        items: (options.itemIds ?? ["q1"]).map((itemId, index) =>
          create(QueueItemSchema, {
            itemId,
            placement: "next-turn",
            position: BigInt(index),
            revision: BigInt(revision),
            clientItemId: itemId,
            contentJson: "{}",
            createdAtUnixMs: BigInt(TEST_TS_BASE + seq),
            state: "queued",
            lastErrorJson: "",
          }),
        ),
      }),
    },
  }), options);
}

export function unknownNativeEvent(seq: number, options: EventOptions = {}): ConversationEvent {
  return makeEvent(seq, "unknown_native", create(EventBodySchema, {
    event: {
      case: "unknownNative",
      value: create(UnknownNativeSchema, { nativeType: "debug/event", rawJson: "{}" }),
    },
  }), { ...options, ignorable: true });
}

/** An event type this client does not know; visible when non-ignorable. */
export function futureEvent(seq: number, ignorable: boolean, options: EventOptions = {}): ConversationEvent {
  return makeEvent(seq, "future/new_event", undefined, { ...options, ignorable });
}

/* -------------------------------------------------------------------------- */
/* Server frames                                                              */
/* -------------------------------------------------------------------------- */

export function serverFrame(body: ServerFrame["body"]): ServerFrame {
  return create(ServerFrameSchema, { requestId: "req-1", body });
}

export function helloFrame(protocolVersion = "v2"): ServerFrame {
  return serverFrame({
    case: "hello",
    value: create(HelloFrameSchema, {
      protocolVersion,
      eventSchemaVersion: "1",
      capabilities: ["events"],
    }),
  });
}

export function snapshotFrame(
  sessionId: string,
  events: readonly ConversationEvent[],
  options: {
    fromSeq?: bigint;
    toSeq?: bigint;
    hasOlder?: boolean;
    pending?: boolean;
    runtime?: RuntimeStatusFrame;
    queue?: ReturnType<typeof queueSnapshot>;
  } = {},
): ServerFrame {
  const fromSeq = options.fromSeq ?? (events.length > 0 ? events[0]!.seq : 0n);
  const toSeq = options.toSeq ?? (events.length > 0 ? events[events.length - 1]!.seq : 0n);
  return serverFrame({
    case: "snapshot",
    value: create(SnapshotFrameSchema, {
      sessionId,
      fromSeq,
      toSeq,
      events: [...events],
      hasOlder: options.hasOlder ?? false,
      pending: options.pending ?? false,
      runtime: options.runtime,
      queue: options.queue,
    }),
  });
}

/** Build a queue snapshot message for snapshot-frame/queue-frame fixtures. */
export function queueSnapshot(
  sessionId: string,
  revision: number,
  itemIds: string[] = ["q1"],
  cause = "enqueue",
): ReturnType<typeof create<typeof QueueSnapshotSchema>> {
  return create(QueueSnapshotSchema, {
    sessionId,
    revision: BigInt(revision),
    items: itemIds.map((itemId, index) =>
      create(QueueItemSchema, {
        itemId,
        placement: "next-turn",
        position: BigInt(index),
        revision: BigInt(revision),
        clientItemId: itemId,
        contentJson: "{}",
        createdAtUnixMs: BigInt(TEST_TS_BASE + index),
        state: "queued",
        lastErrorJson: "",
      }),
    ),
    ...(cause === "" ? {} : {}),
  });
}

export function queueSnapshotFrame(sessionId: string, queue: ReturnType<typeof queueSnapshot>, cause = "enqueue"): ServerFrame {
  return serverFrame({
    case: "queue",
    value: create(QueueSnapshotFrameSchema, { queue, cause }),
  });
}

export function eventsFrame(sessionId: string, events: readonly ConversationEvent[]): ServerFrame {
  return serverFrame({
    case: "events",
    value: create(EventsFrameSchema, { sessionId, events: [...events] }),
  });
}

export function transientDeltaFrame(sessionId: string, events: readonly ConversationEvent[]): ServerFrame {
  return serverFrame({
    case: "transientDelta",
    value: create(TransientDeltaFrameSchema, { sessionId, events: [...events] }),
  });
}

export function fetchResultFrame(
  sessionId: string,
  events: readonly ConversationEvent[],
  hasMore: boolean,
  options: { pageId?: string; done?: boolean; nextCursor?: string } = {},
): ServerFrame {
  return serverFrame({
    case: "fetchResult",
    value: create(FetchResultFrameSchema, {
      sessionId,
      events: [...events],
      hasMore,
      pageId: options.pageId ?? "",
      done: options.done ?? false,
      nextCursor: options.nextCursor ?? "",
    }),
  });
}

export function commandResultFrame(
  commandId: string,
  state: string,
  options: { clientMessageId?: string; errorCode?: string; errorMessage?: string; resultJson?: string } = {},
): ServerFrame {
  return serverFrame({
    case: "commandResult",
    value: create(CommandResultFrameSchema, {
      commandId,
      state,
      errorCode: options.errorCode ?? "",
      errorMessage: options.errorMessage ?? "",
      resultJson: options.resultJson ?? "",
      clientMessageId: options.clientMessageId ?? "",
    }),
  });
}

export function runtimeFrame(
  sessionId: string,
  state: string,
  options: { turnId?: string; reason?: string; updatedAtUnixMs?: bigint } = {},
): ServerFrame {
  return serverFrame({
    case: "runtime",
    value: create(RuntimeStatusFrameSchema, {
      sessionId,
      turnId: options.turnId ?? "",
      state,
      reason: options.reason ?? "",
      updatedAtUnixMs: options.updatedAtUnixMs ?? BigInt(TEST_TS_BASE),
      source: "connector",
    }),
  });
}

export function resyncFrame(sessionId: string, requiredFromSeq = 0n, reason = "cursor_unusable"): ServerFrame {
  return serverFrame({
    case: "resync",
    value: create(ResyncFrameSchema, { sessionId, reason, requiredFromSeq }),
  });
}

export function errorFrame(code: string, message = "error", retryable = false): ServerFrame {
  return serverFrame({
    case: "error",
    value: create(ErrorFrameSchema, { code, message, retryable, requestId: "req-1" }),
  });
}

/* -------------------------------------------------------------------------- */
/* Fake transport                                                             */
/* -------------------------------------------------------------------------- */

export class FakeTransport implements V2Transport {
  open = false;
  connectError: Error | null = null;
  readonly subscribers: Array<{ sessionId: string; afterSeq: bigint }> = [];
  readonly unsubscribes: string[] = [];
  readonly fetches: Array<{ sessionId: string; beforeSeq: bigint; limit: number; cursor: string }> = [];
  readonly acks: Array<{ sessionId: string; seq: bigint }> = [];
  readonly commands: CommandFrame[] = [];

  private frameHandlers = new Set<V2FrameHandler>();
  private stateHandlers = new Set<V2StateHandler>();

  async connect(): Promise<void> {
    if (this.connectError) throw this.connectError;
    this.open = true;
    this.emitState("online");
  }

  disconnect(): void {
    this.open = false;
    this.emitState("offline");
  }

  isOpen(): boolean {
    return this.open;
  }

  subscribe(sessionId: string, afterSeq: bigint): void {
    this.subscribers.push({ sessionId, afterSeq });
  }

  unsubscribe(sessionId: string): void {
    this.unsubscribes.push(sessionId);
  }

  fetch(sessionId: string, beforeSeq: bigint, limit: number, cursor = ""): void {
    this.fetches.push({ sessionId, beforeSeq, limit, cursor });
  }

  ack(sessionId: string, seq: bigint): void {
    this.acks.push({ sessionId, seq });
  }

  sendCommand(command: CommandFrame): void {
    if (!this.open) throw new Error("transport is not open");
    this.commands.push(command);
  }

  onEvents(handler: V2FrameHandler): () => void {
    this.frameHandlers.add(handler);
    return () => {
      this.frameHandlers.delete(handler);
    };
  }

  onState(handler: V2StateHandler): () => void {
    this.stateHandlers.add(handler);
    return () => {
      this.stateHandlers.delete(handler);
    };
  }

  deliver(frame: ServerFrame): void {
    for (const handler of [...this.frameHandlers]) handler(frame);
  }

  deliverAll(frames: readonly ServerFrame[]): void {
    for (const frame of frames) this.deliver(frame);
  }

  emitState(state: V2ConnectionState, detail?: string): void {
    for (const handler of [...this.stateHandlers]) handler(state, detail);
  }
}

/* -------------------------------------------------------------------------- */
/* Deterministic PRNG + random logs (property tests)                          */
/* -------------------------------------------------------------------------- */

export function mulberry32(seed: number): () => number {
  let state = seed >>> 0;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let value = state;
    value = Math.imul(value ^ (value >>> 15), value | 1);
    value ^= value + Math.imul(value ^ (value >>> 7), value | 61);
    return ((value ^ (value >>> 14)) >>> 0) / 4294967296;
  };
}

export function randomInt(rng: () => number, min: number, max: number): number {
  return min + Math.floor(rng() * (max - min + 1));
}

export function pick<T>(rng: () => number, values: readonly T[]): T {
  return values[Math.floor(rng() * values.length)]!;
}

/**
 * Generate a valid contiguous event log mixing turns, steps, deltas,
 * settlements, tools, notices, runtime, meta and unknown events.
 */
export function randomEventLog(rng: () => number, turnCount = randomInt(rng, 1, 3)): ConversationEvent[] {
  const events: ConversationEvent[] = [];
  let seq = 1;
  for (let turn = 0; turn < turnCount; turn += 1) {
    const turnId = `turn-${turn}`;
    const turnIndex = turn;
    const steps = randomInt(rng, 1, 3);
    events.push(turnStartEvent(seq, turnIndex, { turnId }));
    seq += 1;
    events.push(userMessageEvent(seq, `hello ${turn}`, { turnId, rpcId: `rpc-${turn}` }));
    seq += 1;
    for (let step = 0; step < steps; step += 1) {
      const stepId = `${turnId}-step-${step}`;
      events.push(stepStartEvent(seq, turnIndex, step, { turnId, stepId }));
      seq += 1;
      const messageId = `${turnId}-msg-${step}`;
      const deltaCount = randomInt(rng, 0, 4);
      for (let d = 0; d < deltaCount; d += 1) {
        events.push(assistantDeltaEvent(seq, `chunk${d}`, { turnId, stepId, messageId }));
        seq += 1;
      }
      if (rng() < 0.75) {
        events.push(assistantMessageEvent(seq, `answer ${turn}/${step}`, {
          turnId,
          stepId,
          messageId,
          interrupted: rng() < 0.1,
          usage: rng() < 0.5,
        }));
        seq += 1;
      }
      if (rng() < 0.5) {
        const callId = `${turnId}-call-${step}`;
        events.push(toolCallEvent(seq, callId, "read_file", { turnId, stepId }));
        seq += 1;
        if (rng() < 0.8) {
          events.push(toolResultEvent(seq, callId, {
            turnId,
            stepId,
            text: "ok",
            isError: rng() < 0.25,
          }));
          seq += 1;
        }
      }
      events.push(stepEndEvent(seq, turnIndex, step, { turnId, stepId }));
      seq += 1;
    }
    if (rng() < 0.5) {
      const noticeId = `notice-${turn}`;
      const revision = randomInt(rng, 1, 3);
      events.push(noticeCreatedEvent(seq, noticeId, revision, { turnId }));
      seq += 1;
      if (rng() < 0.6) {
        events.push(noticeResolvedEvent(seq, noticeId, revision, rng() < 0.2 ? "expired" : "allowed_once", {
          turnId,
        }));
        seq += 1;
      }
    }
    if (rng() < 0.4) {
      events.push(runtimeStateEvent(seq, pick(rng, ["running", "waiting_approval", "idle"]), { turnId }));
      seq += 1;
    }
    if (rng() < 0.3) {
      events.push(unknownNativeEvent(seq));
      seq += 1;
    }
    if (rng() < 0.15) {
      events.push(futureEvent(seq, rng() < 0.5));
      seq += 1;
    }
    if (rng() < 0.4) {
      events.push(sessionMetaEvent(seq, { title: `Session ${turn}` }));
      seq += 1;
    }
    events.push(turnEndEvent(seq, turnIndex, pick(rng, ["completed", "completed", "aborted", "interrupted", "error"]), { turnId }));
    seq += 1;
  }
  return events;
}

export type { ConversationEvent, ServerFrame };
