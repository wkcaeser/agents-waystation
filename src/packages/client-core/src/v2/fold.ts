// foldSession: pure reducer from immutable ConversationEvents to a
// SessionViewModel.
//
// Rules (design 0045 §4.2 / FR-D2, INV-5/7):
//   * assistant/delta chunks stream into a message keyed by message_id;
//     assistant/message settles that same message_id and wins over deltas;
//   * tool/call and tool/result pair by call_id; `is_error` is copied, never
//     guessed;
//   * notice_created / notice_resolved merge by notice_id + monotonic revision;
//   * turn/end reason is retained verbatim (aborted/interrupted/error/...);
//   * unknown non-ignorable events are reported in `unsupported` (never
//     silently dropped); unknown ignorable events are skipped;
//   * timestamps stay epoch milliseconds; no localization happens here.
//
// The function is deterministic and order-independent (events are sorted by
// seq, event_id duplicates are ignored), so live append and full replay fold
// to the same view.

import type {
  AssistantDelta,
  AssistantMessage,
  ConversationEvent,
  ContentBlock,
  ContentDelta,
  NoticeCreated,
  NoticeResolved,
  TokenUsage,
  ToolResult,
  UserMessage,
} from "@waystation/protocol-bindings/v2/conversation";
import { UnsupportedEvent } from "./errors";
import {
  contentBlocksText,
  emptySessionMeta,
  emptySessionRuntime,
  emptySessionViewModel,
  expectedBodyCase,
  isKnownEventType,
  toRuntimeStateName,
  type MessageRole,
  type MessageStatus,
  type SessionAttempt,
  type SessionContentBlock,
  type SessionMessage,
  type SessionMetaView,
  type SessionNotice,
  type SessionNoticeOption,
  type SessionQueue,
  type SessionRuntime,
  type SessionStep,
  type SessionToolCall,
  type SessionToolError,
  type SessionTurn,
  type SessionViewModel,
  type TokenUsageView,
  type ToolCallStatus,
  type TurnStatus,
  type UnsupportedSessionEvent,
} from "./types";

export interface FoldOptions {
  sessionId?: string;
  /** Protocol-provided `snapshot.has_older` / fetch terminator state. */
  hasOlder?: boolean;
  /** Authoritative runtime frame; used when it is newer than runtime_state events. */
  runtime?: SessionRuntime | null;
  /** Snapshot-frame queue seed used when the window does not contain the latest queue_state event. */
  queue?: SessionQueue | null;
  /** Throw UnsupportedEvent instead of only listing it. */
  strictUnsupported?: boolean;
}

interface StepAcc {
  stepId: string;
  index: number;
  indexKnown: boolean;
  status: "running" | "ended";
  startSeq: number;
  endSeq: number | null;
  startedAt: number;
  endedAt: number | null;
}

interface MessageAcc {
  messageId: string;
  role: MessageRole;
  turn: TurnAcc;
  stepId: string;
  settlementContent: SessionContentBlock[] | null;
  deltaBlocks: Map<number, SessionContentBlock>;
  status: MessageStatus;
  interrupted: boolean;
  stopReason: string;
  usage: TokenUsageView | null;
  rpcId: string;
  clientMessageId: string;
  /** Local-only echo minted by sync.ts before the durable user/message arrives. */
  optimistic: boolean;
  tsUnixMs: number;
  seq: number;
}

interface ToolAcc {
  callId: string;
  turn: TurnAcc;
  stepId: string;
  name: string;
  argumentsJson: string;
  title: string;
  status: ToolCallStatus;
  isError: boolean;
  orphan: boolean;
  result: SessionToolCall["result"];
  tsUnixMs: number;
  seq: number;
}

interface NoticeAcc {
  noticeId: string;
  revision: number;
  kind: string;
  title: string;
  body: string;
  options: SessionNoticeOption[];
  detailsJson: string;
  expiresAtUnixMs: number;
  status: SessionNotice["status"];
  resolution: string;
  resolvedOptionId: string;
  resolvedRevision: number;
  tsUnixMs: number;
  seq: number;
  resolvedTsUnixMs: number;
  turnId: string;
}

interface AttemptAcc {
  attemptId: string;
  turn: TurnAcc | null;
  stepId: string;
  outcome: string;
  errorMessage: string;
  tsUnixMs: number;
  seq: number;
}

interface TurnAcc {
  turnId: string;
  index: number;
  indexKnown: boolean;
  status: TurnStatus;
  reason: string;
  errorMessage: string;
  startSeq: number;
  endSeq: number | null;
  startedAt: number;
  endedAt: number | null;
  steps: StepAcc[];
  stepByKey: Map<string, StepAcc>;
  messages: MessageAcc[];
  messageById: Map<string, MessageAcc>;
  toolCalls: ToolAcc[];
  attempts: AttemptAcc[];
}

function asNumber(value: bigint | number | null | undefined): number {
  if (typeof value === "number") return Number.isFinite(value) ? value : 0;
  if (typeof value === "bigint") {
    const converted = Number(value);
    return Number.isFinite(converted) ? converted : 0;
  }
  return 0;
}

/**
 * Local optimistic echoes are minted by sync.ts with event id
 * `optimistic:<clientMessageId>`; they only paint a bubble until the durable
 * user/message arrives. INV-6: at most one durable message and at most one
 * echo may represent the same send, and the durable event is authoritative.
 */
function isOptimisticEcho(event: ConversationEvent): boolean {
  return event.eventId.startsWith("optimistic:");
}

/** Map wire ContentBlock to the display-only block union. */
export function toSessionContentBlocks(blocks: readonly ContentBlock[] | undefined): SessionContentBlock[] {
  if (!blocks || blocks.length === 0) return [];
  const out: SessionContentBlock[] = [];
  for (const block of blocks) {
    switch (block.block.case) {
      case "text":
        out.push({ type: "text", text: block.block.value.text });
        break;
      case "reasoning":
        out.push({
          type: "reasoning",
          text: block.block.value.text,
          summary: block.block.value.summary,
        });
        break;
      case "image": {
        const asset = block.block.value.asset;
        if (asset) {
          out.push({
            type: "image",
            asset: {
              assetId: asset.assetId,
              mime: asset.mime,
              name: asset.name,
              size: asNumber(asset.size),
              width: asset.width,
              height: asset.height,
              sha256: asset.sha256,
              url: asset.url,
            },
            alt: block.block.value.alt,
          });
        }
        break;
      }
      case "file": {
        const asset = block.block.value.asset;
        if (asset) {
          out.push({
            type: "file",
            asset: {
              assetId: asset.assetId,
              mime: asset.mime,
              name: asset.name,
              size: asNumber(asset.size),
              width: asset.width,
              height: asset.height,
              sha256: asset.sha256,
              url: asset.url,
            },
          });
        }
        break;
      }
      case "json":
        out.push({ type: "json", json: block.block.value.json });
        break;
      default:
        break;
    }
  }
  return out;
}

function toUsage(usage: TokenUsage | undefined): TokenUsageView | null {
  if (!usage) return null;
  return {
    inputTokens: asNumber(usage.inputTokens),
    outputTokens: asNumber(usage.outputTokens),
    cachedInputTokens: asNumber(usage.cachedInputTokens),
    reasoningTokens: asNumber(usage.reasoningTokens),
  };
}

function turnStatusFromReason(reason: string): TurnStatus {
  switch (reason) {
    case "completed":
      return "completed";
    case "aborted":
      return "aborted";
    case "interrupted":
      return "interrupted";
    case "error":
      return "error";
    case "max_tokens":
      return "max_tokens";
    case "":
      // A turn/end without a reason can only mean the turn finished normally.
      return "completed";
    default:
      return "unknown";
  }
}

function turnIndexHint(event: ConversationEvent): number | null {
  const body = event.body?.event;
  if (!body) return null;
  switch (body.case) {
    case "turnStart":
    case "turnEnd":
      return body.value.turnIndex;
    case "stepStart":
    case "stepEnd":
      return body.value.turnIndex;
    default:
      return null;
  }
}

function stepIndexHint(event: ConversationEvent): number | null {
  const body = event.body?.event;
  if (!body) return null;
  switch (body.case) {
    case "stepStart":
    case "stepEnd":
      return body.value.stepIndex;
    default:
      return null;
  }
}

/** Fold a contiguous event window into a render-ready view model. */
export function foldSession(
  events: readonly ConversationEvent[],
  options: FoldOptions = {},
): SessionViewModel {
  const ordered = [...events].sort((a, b) => {
    if (a.seq < b.seq) return -1;
    if (a.seq > b.seq) return 1;
    return a.eventId < b.eventId ? -1 : a.eventId > b.eventId ? 1 : 0;
  });

  const turns: TurnAcc[] = [];
  const turnByKey = new Map<string, TurnAcc>();
  const assistantByKey = new Map<string, MessageAcc>();
  const userByRpcId = new Map<string, MessageAcc>();
  const toolByCallId = new Map<string, ToolAcc>();
  const notices = new Map<string, NoticeAcc>();
  const unsupported: UnsupportedSessionEvent[] = [];
  const seenEventIds = new Set<string>();
  let runtimeEvent: SessionRuntime | null = null;
  let meta: SessionMetaView = emptySessionMeta();
  let queue: SessionQueue | null = null;
  let latestTs = 0;
  let latestSeq = 0;
  let eventCount = 0;
  // Held in an object so control-flow analysis does not narrow it to null
  // after the initializer (assignments happen inside closures).
  const lastTurnRef: { current: TurnAcc | null } = { current: null };

  const recordUnsupported = (event: ConversationEvent): void => {
    if (options.strictUnsupported) throw new UnsupportedEvent(event.type, event.eventId, event.seq);
    unsupported.push({
      eventId: event.eventId,
      seq: asNumber(event.seq),
      type: event.type,
      tsUnixMs: asNumber(event.tsUnixMs),
    });
  };

  const createTurn = (key: string, hint: number | null, event: ConversationEvent): TurnAcc => {
    const turn: TurnAcc = {
      turnId: key,
      index: hint ?? turns.length,
      indexKnown: hint !== null,
      status: "running",
      reason: "",
      errorMessage: "",
      startSeq: asNumber(event.seq),
      endSeq: null,
      startedAt: asNumber(event.tsUnixMs),
      endedAt: null,
      steps: [],
      stepByKey: new Map(),
      messages: [],
      messageById: new Map(),
      toolCalls: [],
      attempts: [],
    };
    turns.push(turn);
    turnByKey.set(key, turn);
    lastTurnRef.current = turn;
    return turn;
  };

  const ensureTurn = (event: ConversationEvent): TurnAcc => {
    const hint = turnIndexHint(event);
    const key = event.turnId
      ? event.turnId
      : hint !== null
        ? `__turn_index_${hint}`
        : lastTurnRef.current?.turnId ?? "__implicit";
    let turn = turnByKey.get(key);
    if (!turn) turn = createTurn(key, hint, event);
    else {
      lastTurnRef.current = turn;
      if (hint !== null && !turn.indexKnown) {
        turn.index = hint;
        turn.indexKnown = true;
      }
    }
    return turn;
  };

  const ensureStep = (turn: TurnAcc, event: ConversationEvent): StepAcc | null => {
    const hint = stepIndexHint(event);
    const naturalId = event.stepId;
    if (!naturalId && hint === null) return null;
    const key = naturalId || `__step_index_${hint}`;
    let step = turn.stepByKey.get(key);
    if (!step) {
      step = {
        stepId: naturalId || key,
        index: hint ?? turn.steps.length,
        indexKnown: hint !== null,
        status: "running",
        startSeq: asNumber(event.seq),
        endSeq: null,
        startedAt: asNumber(event.tsUnixMs),
        endedAt: null,
      };
      turn.steps.push(step);
      turn.stepByKey.set(key, step);
    }
    if (hint !== null && !step.indexKnown) {
      step.index = hint;
      step.indexKnown = true;
    }
    return step;
  };

  /**
   * Find the existing turn a terminal event belongs to. Terminal events never
   * create a turn: a stray `turn/end`/`step/end` without a matching start is
   * left over from an identity-scheme replay and must not become an empty
   * completed turn in the transcript. Legacy events without a turn id match by
   * ordinal hint; an unmatched hint is an orphan end and is ignored rather
   * than closing whichever turn happened to be most recent.
   */
  const existingTurnForEnd = (event: ConversationEvent): TurnAcc | null => {
    if (event.turnId) return turnByKey.get(event.turnId) ?? null;
    const hint = turnIndexHint(event);
    if (hint !== null) {
      for (const candidate of turns) {
        if (candidate.index === hint) return candidate;
      }
      // The event carries an explicit ordinal but no retained turn has that
      // ordinal: it is an orphan end (for example from a replayed identity
      // migration). Ignoring it is safer than closing whichever turn happened
      // to be most recent, which would overwrite that turn's status and end
      // time with another turn's boundary.
      return null;
    }
    return lastTurnRef.current;
  };

  /** Find the existing step a terminal event belongs to without creating one. */
  const existingStepForEnd = (turn: TurnAcc, event: ConversationEvent): StepAcc | null => {
    const naturalId = event.stepId;
    if (naturalId) return turn.stepByKey.get(naturalId) ?? null;
    const hint = stepIndexHint(event);
    if (hint === null) return null;
    for (const candidate of turn.steps) {
      if (candidate.index === hint) return candidate;
    }
    return null;
  };

  /**
   * A live-streamed DSH attempt publishes deltas under the provisional id
   * `stream:<turnId>:<stepId>`; the durable assistant/message settlement then
   * carries the log's real message id. Adopt the provisional message into the
   * settlement identity instead of appending a second bubble, and keep the
   * provisional key aliased so late deltas cannot resurrect it.
   */
  const removeImplicitTurnIfEmpty = (turn: TurnAcc): void => {
    if (turn.turnId !== "__implicit") return;
    if (
      turn.messages.length > 0 ||
      turn.steps.length > 0 ||
      turn.toolCalls.length > 0 ||
      turn.attempts.length > 0
    ) {
      return;
    }
    for (const notice of notices.values()) {
      if (notice.turnId === turn.turnId) return;
    }
    const index = turns.indexOf(turn);
    if (index >= 0) turns.splice(index, 1);
    if (turnByKey.get(turn.turnId) === turn) turnByKey.delete(turn.turnId);
    if (lastTurnRef.current === turn) lastTurnRef.current = null;
  };

  /**
   * Move a message to the durable turn that owns it. Deltas without turn
   * coordinates can be anchored at the previous turn (or an implicit
   * placeholder) before `turn/start` arrives; the durable settlement then
   * names the real turn and must carry the streamed parts/identity with it.
   */
  const moveMessageToTurn = (message: MessageAcc, turn: TurnAcc): void => {
    if (message.turn === turn) return;
    const previous = message.turn;
    const oldIndex = previous.messages.indexOf(message);
    if (oldIndex >= 0) previous.messages.splice(oldIndex, 1);
    for (const [key, value] of [...previous.messageById]) {
      if (value === message) previous.messageById.delete(key);
    }
    message.turn = turn;
    if (!turn.messages.includes(message)) turn.messages.push(message);
    for (const [key, value] of assistantByKey) {
      if (value === message) turn.messageById.set(key, message);
    }
    // An implicit placeholder may still hold only step/attempt scaffolding
    // created before the durable settlement named the real turn. The settled
    // turn already created its step from the settlement event, so drop the
    // placeholder steps and carry attempt diagnostics over instead of letting
    // them keep the phantom turn alive.
    if (
      previous.turnId === "__implicit" &&
      previous.messages.length === 0 &&
      previous.toolCalls.length === 0
    ) {
      previous.steps.length = 0;
      previous.stepByKey.clear();
      for (const attempt of previous.attempts) {
        attempt.turn = turn;
        turn.attempts.push(attempt);
      }
      previous.attempts.length = 0;
    }
    if (lastTurnRef.current === previous) lastTurnRef.current = turn;
    removeImplicitTurnIfEmpty(previous);
  };

  /**
   * Durable settlement identity adoption for an existing streamed message:
   * move it to the settled turn when the delta was anchored elsewhere, and
   * let the settlement's step coordinate win.
   */
  const adoptSettlementMessage = (
    message: MessageAcc,
    turn: TurnAcc,
    event: ConversationEvent,
  ): void => {
    const moving = message.turn !== turn;
    if (event.stepId !== "") {
      if (message.stepId !== event.stepId) message.stepId = event.stepId;
    } else if (moving && message.stepId !== "") {
      // The old step id belongs to the previous turn and would not match any
      // step in the settled turn.
      message.stepId = "";
    }
    if (moving) moveMessageToTurn(message, turn);
  };

  const adoptStreamedMessage = (event: ConversationEvent, turn: TurnAcc, step: StepAcc | null): MessageAcc | null => {
    if (event.type !== "assistant/message" || event.messageId === "" || step === null) return null;
    const provisionalKey = `stream:${turn.turnId}:${step.stepId}`;
    const provisional = assistantByKey.get(provisionalKey);
    if (
      provisional === undefined ||
      // A provisional message can be adopted at most once. Later split
      // settlement parts must become their own parts instead of re-keying and
      // overwriting part0's content.
      provisional.settlementContent !== null ||
      provisional.messageId !== provisionalKey ||
      provisional.messageId === event.messageId
    ) {
      return null;
    }
    const previousId = provisional.messageId;
    assistantByKey.set(event.messageId, provisional);
    if (provisional.turn === turn) turn.messageById.delete(previousId);
    provisional.messageId = event.messageId;
    if (provisional.turn !== turn) moveMessageToTurn(provisional, turn);
    turn.messageById.set(event.messageId, provisional);
    return provisional;
  };

  const assistantMessage = (event: ConversationEvent, turn: TurnAcc, step: StepAcc | null): MessageAcc => {
    const adopted = adoptStreamedMessage(event, turn, step);
    if (adopted !== null) {
      // The provisional id already named this turn's step; keep any existing
      // step identity unless the settlement names a different one.
      if (event.type === "assistant/message" && event.stepId !== "" && adopted.stepId !== event.stepId) {
        adopted.stepId = event.stepId;
      }
      return adopted;
    }
    const key = event.messageId || `${turn.turnId}|${event.stepId || "0"}|assistant`;
    let message = assistantByKey.get(key);
    if (message) {
      if (event.type === "assistant/message") adoptSettlementMessage(message, turn, event);
      return message;
    }
    message = {
      messageId: event.messageId || key,
      role: "assistant",
      turn,
      stepId: step?.stepId ?? event.stepId,
      settlementContent: null,
      deltaBlocks: new Map(),
      status: "streaming",
      interrupted: false,
      stopReason: "",
      usage: null,
      rpcId: "",
      clientMessageId: "",
      optimistic: false,
      tsUnixMs: asNumber(event.tsUnixMs),
      seq: asNumber(event.seq),
    };
    assistantByKey.set(key, message);
    turn.messageById.set(key, message);
    turn.messages.push(message);
    return message;
  };

  const appendDeltaBlock = (
    message: MessageAcc,
    blockIndex: number,
    chunk: ContentDelta,
  ): void => {
    const index = Number.isFinite(blockIndex) ? blockIndex : 0;
    const existing = message.deltaBlocks.get(index);
    switch (chunk.chunk.case) {
      case "text": {
        const text = chunk.chunk.value.text;
        if (existing?.type === "text") existing.text += text;
        else message.deltaBlocks.set(index, { type: "text", text });
        break;
      }
      case "reasoning": {
        const text = chunk.chunk.value.text;
        if (existing?.type === "reasoning") {
          existing.text += text;
          existing.summary = existing.summary || chunk.chunk.value.summary;
        } else {
          message.deltaBlocks.set(index, {
            type: "reasoning",
            text,
            summary: chunk.chunk.value.summary,
          });
        }
        break;
      }
      case "toolArgs": {
        const text = chunk.chunk.value.text;
        // Streaming tool-argument fragments are kept as a json block until the
        // settlement replaces the whole message content.
        if (existing?.type === "json") existing.json += text;
        else message.deltaBlocks.set(index, { type: "json", json: text });
        break;
      }
      default:
        break;
    }
  };

  const userMessage = (event: ConversationEvent, value: UserMessage): void => {
    if (event.ignorable) return;
    const turn = ensureTurn(event);
    const step = ensureStep(turn, event);
    const rpcId = value.rpcId || event.clientMessageId;
    const optimistic = isOptimisticEcho(event);
    let durableCollision = false;

    if (rpcId) {
      const existing = userByRpcId.get(rpcId);
      if (existing) {
        // INV-6: a local echo and the durable user/message describe the same
        // send, so only the durable one may survive. The durable event wins even
        // when the echo has the lower seq (a replay can place them either way).
        if (optimistic) return;
        if (existing.optimistic) {
          removeMessage(existing);
        } else {
          // Two durable user/message events sharing one rpc id are distinct real
          // messages (connector rpc-id collisions exist in already-stored
          // sessions), so both are kept instead of silently dropping one.
          durableCollision = true;
        }
      }
    }

    const fallbackId = event.messageId || (rpcId ? `user:${rpcId}` : `user:${turn.turnId}:${asNumber(event.seq)}`);
    // Distinct durable messages need distinct ids: DSH keys input-message
    // contexts by `data.id`, so a shared id would merge the two questions into
    // one rendered bubble again. Only collision occurrences are disambiguated, so
    // the normal id format stays stable.
    const messageId = durableCollision
      ? `${fallbackId}:${event.eventId || String(asNumber(event.seq))}`
      : fallbackId;

    const content = toSessionContentBlocks(value.content);
    const message: MessageAcc = {
      messageId,
      role: "user",
      turn,
      stepId: step?.stepId ?? event.stepId,
      settlementContent: content,
      deltaBlocks: new Map(),
      status: "settled",
      interrupted: false,
      stopReason: "",
      usage: null,
      rpcId,
      clientMessageId: event.clientMessageId || rpcId,
      optimistic,
      tsUnixMs: asNumber(event.tsUnixMs),
      seq: asNumber(event.seq),
    };
    turn.messages.push(message);
    turn.messageById.set(messageId, message);
    // Keep the map on the earliest durable occurrence so a later optimistic echo
    // is always dropped; only fall back to an echo when nothing durable exists.
    if (rpcId && !userByRpcId.has(rpcId)) userByRpcId.set(rpcId, message);
  };

  function removeMessage(message: MessageAcc): void {
    const list = message.turn.messages;
    const index = list.indexOf(message);
    if (index >= 0) list.splice(index, 1);
    if (message.turn.messageById.get(message.messageId) === message) {
      message.turn.messageById.delete(message.messageId);
    }
    for (const [key, value] of assistantByKey) {
      if (value === message) assistantByKey.delete(key);
    }
    for (const [key, value] of userByRpcId) {
      if (value === message) userByRpcId.delete(key);
    }
  }

  for (const event of ordered) {
    if (event.eventId) {
      if (seenEventIds.has(event.eventId)) continue;
      seenEventIds.add(event.eventId);
    }
    eventCount += 1;
    const ts = asNumber(event.tsUnixMs);
    if (ts > latestTs) latestTs = ts;
    if (asNumber(event.seq) > latestSeq) latestSeq = asNumber(event.seq);

    if (!isKnownEventType(event.type)) {
      if (!event.ignorable) recordUnsupported(event);
      continue;
    }
    const expected = expectedBodyCase(event.type);
    const body = event.body;
    if (!body || !body.event.case || body.event.case !== expected) {
      if (!event.ignorable) recordUnsupported(event);
      continue;
    }

    switch (body.event.case) {
      case "turnStart": {
        const turn = ensureTurn(event);
        turn.index = body.event.value.turnIndex;
        turn.indexKnown = true;
        turn.status = "running";
        if (turn.startSeq === 0 || asNumber(event.seq) < turn.startSeq) {
          turn.startSeq = asNumber(event.seq);
          turn.startedAt = ts;
        }
        break;
      }
      case "turnEnd": {
        const turn = existingTurnForEnd(event);
        if (turn === null) break;
        turn.index = body.event.value.turnIndex;
        turn.indexKnown = true;
        turn.status = turnStatusFromReason(body.event.value.reason);
        turn.reason = body.event.value.reason;
        turn.errorMessage = body.event.value.errorMessage;
        turn.endSeq = asNumber(event.seq);
        turn.endedAt = ts;
        break;
      }
      case "stepStart": {
        const turn = ensureTurn(event);
        const step = ensureStep(turn, event);
        if (step) {
          step.status = "running";
          step.index = body.event.value.stepIndex;
          step.indexKnown = true;
          step.startSeq = asNumber(event.seq);
          step.startedAt = ts;
        }
        break;
      }
      case "stepEnd": {
        const turn = existingTurnForEnd(event);
        if (turn === null) break;
        const step = existingStepForEnd(turn, event);
        if (step) {
          step.status = "ended";
          step.index = body.event.value.stepIndex;
          step.indexKnown = true;
          step.endSeq = asNumber(event.seq);
          step.endedAt = ts;
        }
        break;
      }
      case "userMessage":
        userMessage(event, body.event.value);
        break;
      case "assistantDelta": {
        const turn = ensureTurn(event);
        const step = ensureStep(turn, event);
        const message = assistantMessage(event, turn, step);
        if (message.settlementContent) break;
        const delta: AssistantDelta = body.event.value;
        if (delta.chunk) appendDeltaBlock(message, delta.blockIndex, delta.chunk);
        break;
      }
      case "assistantMessage": {
        const turn = ensureTurn(event);
        const step = ensureStep(turn, event);
        const message = assistantMessage(event, turn, step);
        // A message first seen through deltas has no coordinates of its own
        // (the wire deltas carry neither turn_id nor step_id) and is anchored at
        // its first chunk; the durable settlement names the step and is the
        // message's real position. Adopt both, otherwise the message keeps a
        // stale anchor and lands inside a tool step, which hides the turn's
        // reply from the completed-turn fold (the answer step must own it).
        if (message.status === "streaming") {
          if (message.stepId === "" && event.stepId !== "") message.stepId = event.stepId;
          const settledSeq = asNumber(event.seq);
          if (settledSeq > message.seq) message.seq = settledSeq;
          const settledTs = asNumber(event.tsUnixMs);
          if (settledTs > 0) message.tsUnixMs = settledTs;
        }
        const settlement: AssistantMessage = body.event.value;
        message.settlementContent = toSessionContentBlocks(settlement.content);
        message.status = settlement.interrupted ? "interrupted" : "settled";
        message.interrupted = settlement.interrupted;
        message.stopReason = settlement.stopReason;
        message.usage = toUsage(settlement.usage);
        break;
      }
      case "assistantAttempt": {
        const turn = turnByKey.get(
          event.turnId
            ? event.turnId
            : turnIndexHint(event) !== null
              ? `__turn_index_${turnIndexHint(event)}`
              : lastTurnRef.current?.turnId ?? "",
        ) ?? null;
        const attempt: AttemptAcc = {
          attemptId: event.attemptId,
          turn,
          stepId: event.stepId,
          outcome: body.event.value.outcome,
          errorMessage: body.event.value.errorMessage,
          tsUnixMs: ts,
          seq: asNumber(event.seq),
        };
        if (turn) turn.attempts.push(attempt);
        break;
      }
      case "toolCall": {
        const turn = ensureTurn(event);
        const step = ensureStep(turn, event);
        const callId = event.callId || `tool:${event.eventId}`;
        if (!toolByCallId.has(callId)) {
          const tool: ToolAcc = {
            callId,
            turn,
            stepId: step?.stepId ?? event.stepId,
            name: body.event.value.name,
            argumentsJson: body.event.value.argumentsJson,
            title: body.event.value.title,
            status: "running",
            isError: false,
            orphan: false,
            result: null,
            tsUnixMs: ts,
            seq: asNumber(event.seq),
          };
          toolByCallId.set(callId, tool);
          turn.toolCalls.push(tool);
        }
        break;
      }
      case "toolResult": {
        const turn = ensureTurn(event);
        const step = ensureStep(turn, event);
        const callId = event.callId || `tool:${event.eventId}`;
        let tool = toolByCallId.get(callId);
        if (!tool) {
          tool = {
            callId,
            turn,
            stepId: step?.stepId ?? event.stepId,
            name: "",
            argumentsJson: "",
            title: "",
            status: "running",
            isError: false,
            orphan: true,
            result: null,
            tsUnixMs: ts,
            seq: asNumber(event.seq),
          };
          toolByCallId.set(callId, tool);
          turn.toolCalls.push(tool);
        }
        const result: ToolResult = body.event.value;
        const error: SessionToolError | null = result.error
          ? { name: result.error.name, code: result.error.code, reason: result.error.reason }
          : null;
        tool.result = {
          content: toSessionContentBlocks(result.content),
          isError: result.isError,
          error,
          metaJson: result.metaJson,
          tsUnixMs: ts,
          seq: asNumber(event.seq),
        };
        tool.isError = result.isError;
        tool.status = result.isError ? "failed" : "succeeded";
        break;
      }
      case "noticeCreated": {
        const value: NoticeCreated = body.event.value;
        if (!value.noticeId) {
          if (!event.ignorable) recordUnsupported(event);
          break;
        }
        const existing = notices.get(value.noticeId);
        const revision = asNumber(value.revision);
        if (existing && revision <= existing.revision) break;
        notices.set(value.noticeId, {
          noticeId: value.noticeId,
          revision,
          kind: value.kind,
          title: value.title,
          body: value.body,
          options: value.options.map((option) => ({
            optionId: option.optionId,
            label: option.label,
            kind: option.kind,
          })),
          detailsJson: value.detailsJson,
          expiresAtUnixMs: asNumber(value.expiresAtUnixMs),
          status: "pending",
          resolution: "",
          resolvedOptionId: "",
          resolvedRevision: 0,
          tsUnixMs: ts,
          seq: asNumber(event.seq),
          resolvedTsUnixMs: 0,
          turnId: event.turnId,
        });
        break;
      }
      case "noticeResolved": {
        const value: NoticeResolved = body.event.value;
        if (!value.noticeId) {
          if (!event.ignorable) recordUnsupported(event);
          break;
        }
        const revision = asNumber(value.revision);
        const existing = notices.get(value.noticeId);
        if (existing && revision < existing.revision) break;
        const base: NoticeAcc = existing ?? {
          noticeId: value.noticeId,
          revision,
          kind: "",
          title: "",
          body: "",
          options: [],
          detailsJson: "",
          expiresAtUnixMs: 0,
          status: "pending",
          resolution: "",
          resolvedOptionId: "",
          resolvedRevision: 0,
          tsUnixMs: ts,
          seq: asNumber(event.seq),
          resolvedTsUnixMs: 0,
          turnId: event.turnId,
        };
        base.status = value.resolution === "expired" ? "expired" : "resolved";
        base.resolution = value.resolution;
        base.resolvedOptionId = value.optionId;
        base.resolvedRevision = revision;
        base.resolvedTsUnixMs = ts;
        base.revision = Math.max(base.revision, revision);
        notices.set(value.noticeId, base);
        break;
      }
      case "runtimeState": {
        const state = body.event.value.state;
        const runtime: SessionRuntime = {
          state: toRuntimeStateName(state),
          rawState: state,
          reason: body.event.value.reason,
          turnId: event.turnId,
          updatedAtUnixMs: ts,
          source: "event",
        };
        if (!runtimeEvent || runtime.updatedAtUnixMs >= runtimeEvent.updatedAtUnixMs) {
          runtimeEvent = runtime;
        }
        break;
      }
      case "sessionMeta": {
        const value = body.event.value;
        const next: SessionMetaView = { ...meta };
        if (value.title) next.title = value.title;
        if (value.cwd) next.cwd = value.cwd;
        if (value.model) next.model = value.model;
        if (value.reasoningEffort) next.reasoningEffort = value.reasoningEffort;
        if (value.permissionMode) next.permissionMode = value.permissionMode;
        next.archived = value.archived;
        meta = next;
        break;
      }
      case "queueState": {
        const value = body.event.value;
        const revision = asNumber(value.revision);
        if (queue && revision < queue.revision) break;
        queue = {
          revision,
          cause: value.cause,
          items: value.items.map((item) => ({
            itemId: item.itemId,
            placement: item.placement,
            position: asNumber(item.position),
            revision: asNumber(item.revision),
            clientItemId: item.clientItemId,
            contentJson: item.contentJson,
            createdAtUnixMs: asNumber(item.createdAtUnixMs),
            state: item.state,
            lastErrorJson: item.lastErrorJson,
          })),
        };
        break;
      }
      case "unknownNative":
        // Always ignorable, never rendered as conversation content.
        break;
      default:
        if (!event.ignorable) recordUnsupported(event);
        break;
    }
  }

  const vmTurns = turns.map((turn) => finalizeTurn(turn, notices));
  const vmNotices = [...notices.values()]
    .sort((a, b) => a.seq - b.seq)
    .map(finalizeNotice);
  const pendingApprovals = vmNotices.filter((notice) => notice.status === "pending");

  let runtime: SessionRuntime;
  if (runtimeEvent) {
    runtime = runtimeEvent;
  } else {
    runtime = deriveRuntime(vmTurns, pendingApprovals, latestTs);
  }
  if (options.runtime && options.runtime.updatedAtUnixMs >= (runtimeEvent?.updatedAtUnixMs ?? 0)) {
    runtime = options.runtime;
  }
  // Runtime status is transient (frames and runtime_state events are not the
  // durable log), so after a suspend/reconnect it can still say idle while a
  // Turn is open in the durable window. The open Turn is the stronger evidence:
  // without this, resuming the app mid-turn hid the running clock while tool
  // rows kept reporting progress.
  const openTurn = vmTurns.some((turn) => turn.status === "running");
  if (openTurn && !ACTIVE_RUNTIME_STATE_NAMES.has(runtime.state)) {
    runtime = deriveRuntime(vmTurns, pendingApprovals, latestTs);
  }

  const vm = emptySessionViewModel({
    sessionId: options.sessionId ?? "",
    hasOlder: options.hasOlder ?? false,
  });
  vm.turns = vmTurns;
  vm.notices = vmNotices;
  vm.pendingApprovals = pendingApprovals;
  vm.attempts = vmTurns.flatMap((turn) => turn.attempts);
  vm.runtime = runtime;
  vm.meta = meta;
  vm.queue = queue;
  // A snapshot frame carries the authoritative mailbox even when the queue_state
  // event predates the window; only a newer event-derived revision wins.
  if (options.queue && (!vm.queue || options.queue.revision >= vm.queue.revision)) {
    vm.queue = options.queue;
  }
  vm.unsupported = unsupported.sort((a, b) => a.seq - b.seq);
  vm.hasOlder = options.hasOlder ?? false;
  vm.latestTs = latestTs;
  vm.latestSeq = latestSeq;
  vm.eventCount = eventCount;
  return vm;
}

const ACTIVE_RUNTIME_STATE_NAMES: ReadonlySet<string> = new Set([
  "running",
  "waiting_approval",
  "waiting_input",
]);

function deriveRuntime(
  turns: readonly SessionTurn[],
  pendingApprovals: readonly SessionNotice[],
  latestTs: number,
): SessionRuntime {
  const running = turns.find((turn) => turn.status === "running");
  const lastTurn = turns[turns.length - 1];
  if (running) {
    return {
      state: "running",
      rawState: "running",
      reason: "",
      turnId: running.turnId,
      updatedAtUnixMs: latestTs,
      source: "derived",
    };
  }
  if (pendingApprovals.length > 0) {
    return {
      state: "waiting_approval",
      rawState: "waiting_approval",
      reason: "",
      turnId: lastTurn?.turnId ?? "",
      updatedAtUnixMs: latestTs,
      source: "derived",
    };
  }
  if (!lastTurn) return emptySessionRuntime();
  if (lastTurn.status === "interrupted") {
    return {
      state: "interrupted",
      rawState: "interrupted",
      reason: lastTurn.reason,
      turnId: lastTurn.turnId,
      updatedAtUnixMs: lastTurn.endedAt ?? latestTs,
      source: "derived",
    };
  }
  if (lastTurn.status === "error") {
    return {
      state: "error",
      rawState: "error",
      reason: lastTurn.errorMessage || lastTurn.reason,
      turnId: lastTurn.turnId,
      updatedAtUnixMs: lastTurn.endedAt ?? latestTs,
      source: "derived",
    };
  }
  return {
    state: "idle",
    rawState: "idle",
    reason: lastTurn.reason,
    turnId: lastTurn.turnId,
    updatedAtUnixMs: lastTurn.endedAt ?? latestTs,
    source: "derived",
  };
}

function materializeContent(message: MessageAcc): SessionContentBlock[] {
  // The settlement wins when it carries content. An interrupted settlement may
  // arrive without content; in that case keep the streamed deltas instead of
  // rendering an empty assistant turn.
  if (message.settlementContent && message.settlementContent.length > 0) {
    return message.settlementContent;
  }
  if (message.deltaBlocks.size === 0) return message.settlementContent ?? [];
  const indices = [...message.deltaBlocks.keys()].sort((a, b) => a - b);
  const blocks: SessionContentBlock[] = [];
  for (const index of indices) {
    const block = message.deltaBlocks.get(index);
    if (block) blocks.push(block);
  }
  return blocks;
}

function finalizeMessage(message: MessageAcc): SessionMessage {
  const content = materializeContent(message);
  return {
    messageId: message.messageId,
    role: message.role,
    turnId: message.turn.turnId,
    stepId: message.stepId,
    content,
    text: contentBlocksText(content),
    status: message.status,
    interrupted: message.interrupted,
    stopReason: message.stopReason,
    usage: message.usage,
    rpcId: message.rpcId,
    clientMessageId: message.clientMessageId,
    tsUnixMs: message.tsUnixMs,
    seq: message.seq,
  };
}

function finalizeTool(tool: ToolAcc): SessionToolCall {
  return {
    callId: tool.callId,
    turnId: tool.turn.turnId,
    stepId: tool.stepId,
    name: tool.name,
    argumentsJson: tool.argumentsJson,
    title: tool.title,
    status: tool.status,
    isError: tool.isError,
    orphan: tool.orphan,
    result: tool.result,
    tsUnixMs: tool.tsUnixMs,
    seq: tool.seq,
  };
}

function finalizeNotice(notice: NoticeAcc): SessionNotice {
  return {
    noticeId: notice.noticeId,
    revision: notice.revision,
    kind: notice.kind,
    title: notice.title,
    body: notice.body,
    options: notice.options,
    detailsJson: notice.detailsJson,
    expiresAtUnixMs: notice.expiresAtUnixMs,
    status: notice.status,
    resolution: notice.resolution,
    resolvedOptionId: notice.resolvedOptionId,
    resolvedRevision: notice.resolvedRevision,
    tsUnixMs: notice.tsUnixMs,
    seq: notice.seq,
    resolvedTsUnixMs: notice.resolvedTsUnixMs,
  };
}

function finalizeAttempt(attempt: AttemptAcc, turnId: string): SessionAttempt {
  return {
    attemptId: attempt.attemptId,
    turnId,
    stepId: attempt.stepId,
    outcome: attempt.outcome,
    errorMessage: attempt.errorMessage,
    tsUnixMs: attempt.tsUnixMs,
    seq: attempt.seq,
  };
}

function finalizeTurn(turn: TurnAcc, notices: Map<string, NoticeAcc>): SessionTurn {
  const messages = turn.messages.slice().sort((a, b) => a.seq - b.seq).map(finalizeMessage);
  const steps: SessionStep[] = turn.steps
    .slice()
    .sort((a, b) => a.startSeq - b.startSeq)
    .map((step) => ({
      stepId: step.stepId,
      index: step.index,
      status: step.status,
      startSeq: step.startSeq,
      endSeq: step.endSeq,
      startedAt: step.startedAt,
      endedAt: step.endedAt,
      messageIds: messages.filter((message) => message.stepId !== "" && message.stepId === step.stepId).map((message) => message.messageId),
      toolCallIds: turn.toolCalls
        .filter((tool) => tool.stepId !== "" && tool.stepId === step.stepId)
        .map((tool) => tool.callId),
    }));
  const toolCalls = turn.toolCalls.slice().sort((a, b) => a.seq - b.seq).map(finalizeTool);
  const turnNotices = [...notices.values()]
    .filter((notice) => notice.turnId !== "" && notice.turnId === turn.turnId)
    .sort((a, b) => a.seq - b.seq)
    .map(finalizeNotice);
  return {
    turnId: turn.turnId,
    index: turn.index,
    status: turn.status,
    reason: turn.reason,
    errorMessage: turn.errorMessage,
    startSeq: turn.startSeq,
    endSeq: turn.endSeq,
    startedAt: turn.startedAt,
    endedAt: turn.endedAt,
    steps,
    messages,
    userMessages: messages.filter((message) => message.role === "user"),
    assistantMessages: messages.filter((message) => message.role === "assistant"),
    toolCalls,
    notices: turnNotices,
    attempts: turn.attempts.map((attempt) => finalizeAttempt(attempt, turn.turnId)),
  };
}
