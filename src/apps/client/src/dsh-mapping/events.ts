// Canonical `SessionViewModel` -> vendored DSH `SessionEventWindow` mapping.
//
// This is the only client module that knows the DSH Session event grammar
// (INV-12). It is a *pure* projection: no fetching, no subscribing, no mutation
// of the ViewModel, no `Date.now()`, and no DSH runtime import. The fused client
// wraps the returned plain-object window in a `SessionEventSource`.
//
// Grammar produced for one closed turn (see `dsh-client-ui-chat` match helpers):
//
//   turn/start
//   user/message*                      (turn-level, no step coordinates in DSH)
//   step/start
//   assistant/message | tool/call [+ tool/result]*   (in canonical seq order)
//   step/end
//   turn/end
//
// A running turn keeps its trailing step open (no `step/end`) and has no
// `turn/end`; that is exactly how DSH represents a live turn. A result whose
// call never arrived (`tool.orphan`) is emitted without a preceding `tool/call`
// instead of inventing a call name.
//
// Seq algebra: item events keep their canonical `seq`; boundary events use the
// quarter-step offsets also used by the v1 mapper (`turn/start` -0.25,
// `step/start` -0.15, `step/end` +0.15, `turn/end` +0.25) and the allocator
// below guarantees a strictly increasing, duplicate-free sequence even when a
// ViewModel is hand-built or a turn is missing boundary seqs.

import type { AssetView, SessionMessage, SessionStep, SessionToolCall, SessionTurn, SessionViewModel } from "@waystation/client-core";
import {
  DSH_SUPPORTED_CANONICAL_TYPES,
  DSH_VENDOR_VERSION,
  type DshAssistantContentBlock,
  type DshAssistantMessageEvent,
  type DshMappingCoverage,
  type DshSessionEvent,
  type DshSessionEventEntry,
  type DshSessionEventWindow,
  type DshStepEndEvent,
  type DshStepStartEvent,
  type DshToolCallEvent,
  type DshToolContentBlock,
  type DshToolError,
  type DshToolResultEvent,
  type DshTurnEndEvent,
  type DshTurnEndReason,
  type DshTurnStartEvent,
  type DshAttachmentRef,
  type DshUserContentBlock,
  type DshUserMessageEvent,
} from "./types";

/**
 * Version stamp for the DSH mapping + golden fixtures pair. Bump whenever the
 * emitted event grammar or payload shapes change so upgrade checks notice.
 */
export const DSH_MAPPING_REVISION = 1;

/** Fractional anchor offsets for ViewModel-derived boundary events. */
export const DSH_BOUNDARY_SEQ_OFFSETS = {
  turnStart: -0.25,
  stepStart: -0.15,
  stepEnd: 0.15,
  turnEnd: 0.25,
} as const;

/** Smallest stable seq nudge used when a desired seq would not be increasing. */
const SEQ_MIN_STEP = 1e-6;

/** Fallback epoch-ms for events whose ViewModel timestamp is missing/zero. */
const FALLBACK_TIME_MS = 1;

/** Options for {@link toDshEventWindow}. */
export interface ToDshEventWindowOptions {
  /** Window has older history behind it; defaults to the ViewModel's `hasOlder`. */
  readonly hasMore?: boolean;
  /** Window revision; defaults to the highest canonical seq represented. */
  readonly revision?: number;
}

/* -------------------------------------------------------------------------- */
/* Coverage                                                                   */
/* -------------------------------------------------------------------------- */

// `assistant/delta` is folded into the assistant message's accumulated content,
// which is then emitted as one `assistant/message` settlement per message.
const FOLDED_INTO_VIEW_MODEL: readonly string[] = ["assistant/delta"];

// Types that produce no conversation entry: attempts/notices/runtime/meta/queue
// live on other DSH channels (or have no stock presentation), and unknown
// native events are debug-only (INV-9/INV-11).
const NOT_RENDERED: readonly string[] = [
  "assistant/attempt",
  "notice_created",
  "notice_resolved",
  "runtime_state",
  "session_meta",
  "queue_state",
  "unknown_native",
];

/**
 * Report which canonical event types this mapping revision turns into DSH
 * events. Deterministic and side-effect free; used by golden/upgrade checks
 * instead of reading source strings.
 */
export function mappingCoverage(): DshMappingCoverage {
  return {
    dshMappingRevision: DSH_MAPPING_REVISION,
    dshVendorVersion: DSH_VENDOR_VERSION,
    supported: [...DSH_SUPPORTED_CANONICAL_TYPES],
    foldedIntoViewModel: [...FOLDED_INTO_VIEW_MODEL],
    notRendered: [...NOT_RENDERED],
  };
}

/* -------------------------------------------------------------------------- */
/* Internal draft model                                                       */
/* -------------------------------------------------------------------------- */

interface DraftEvent {
  /** Build the concrete event once seq/time are allocated. */
  readonly build: (seq: number, time: number) => DshSessionEvent;
  /** Canonical-anchored seq before strict-increase normalization. */
  readonly desiredSeq: number;
  /** ViewModel-derived epoch ms, or 0 when unknown. */
  readonly desiredTime: number;
  /** Canonical seq this entry represents (for the window revision). */
  readonly sourceSeq: number;
}

type StepItem =
  | { readonly kind: "assistant"; readonly seq: number; readonly message: SessionMessage }
  | { readonly kind: "tool"; readonly seq: number; readonly tool: SessionToolCall };

/* -------------------------------------------------------------------------- */
/* Small helpers                                                              */
/* -------------------------------------------------------------------------- */

function isPositiveNumber(value: number | null | undefined): value is number {
  return typeof value === "number" && Number.isFinite(value) && value > 0;
}

function seqOr(value: number | null | undefined, fallback: number): number {
  return isPositiveNumber(value) ? value : fallback;
}

function timeOr(value: number | null | undefined, fallback: number): number {
  return isPositiveNumber(value) ? value : fallback;
}

/** First canonical seq in a turn, used when a hand-built turn lacks startSeq. */
function firstTurnSeq(turn: SessionTurn): number {
  let first = Infinity;
  const consider = (value: number | null | undefined): void => {
    if (isPositiveNumber(value) && value < first) first = value;
  };
  consider(turn.startSeq);
  consider(turn.endSeq);
  for (const step of turn.steps) {
    consider(step.startSeq);
    consider(step.endSeq);
  }
  for (const message of turn.messages) consider(message.seq);
  for (const tool of turn.toolCalls) {
    consider(tool.seq);
    consider(tool.result?.seq);
  }
  return Number.isFinite(first) ? first : 1;
}

function compareStrings(left: string, right: string): number {
  if (left < right) return -1;
  if (left > right) return 1;
  return 0;
}

function sortTurns(turns: readonly SessionTurn[]): SessionTurn[] {
  return [...turns].sort(
    (left, right) => left.index - right.index || left.startSeq - right.startSeq || compareStrings(left.turnId, right.turnId),
  );
}

function sortSteps(steps: readonly SessionStep[]): SessionStep[] {
  return [...steps].sort(
    (left, right) => left.index - right.index || left.startSeq - right.startSeq || compareStrings(left.stepId, right.stepId),
  );
}

function sortMessages(messages: readonly SessionMessage[]): SessionMessage[] {
  return [...messages].sort((left, right) => left.seq - right.seq || compareStrings(left.messageId, right.messageId));
}

function sortTools(tools: readonly SessionToolCall[]): SessionToolCall[] {
  return [...tools].sort((left, right) => left.seq - right.seq || compareStrings(left.callId, right.callId));
}

/**
 * DSH expects 1-based, strictly increasing turn/step ordinals. Canonical
 * adapters already carry the native ordinal (usually 1-based); zero-based or
 * colliding inputs are normalized to the next free number deterministically.
 */
function nextOrdinal(index: number, previous: number): number {
  return Number.isSafeInteger(index) && index > previous && index > 0 ? index : previous + 1;
}

/**
 * Resolve the step that owns an item: explicit `step_id` first, then seq
 * containment (covers hand-built ViewModels whose messages carry no step id).
 */
function resolveStep(
  steps: readonly SessionStep[],
  explicitStepId: string,
  seq: number,
): SessionStep | null {
  if (explicitStepId !== "") {
    const byId = steps.find((step) => step.stepId === explicitStepId);
    if (byId !== undefined) return byId;
  }
  for (const step of steps) {
    const start = step.startSeq;
    const end = step.endSeq;
    if (seq >= start && (end === null || seq <= end)) return step;
  }
  return null;
}

/** @param value - candidate offset. @returns the next representable seq above it. */
function nextAfter(value: number): number {
  return value + Math.max(SEQ_MIN_STEP, Math.abs(value) * Number.EPSILON * 4);
}

/** Make desired seqs strictly increasing and duplicate-free, preserving order. */
function allocateSeqs(desiredSeqs: readonly number[]): number[] {
  const out: number[] = [];
  let last = 0;
  for (const desired of desiredSeqs) {
    let seq = Number.isFinite(desired) && desired > last ? desired : nextAfter(last);
    if (!(seq > last)) seq = nextAfter(last);
    out.push(seq);
    last = seq;
  }
  return out;
}

/** Fill missing timestamps from the nearest neighbor so no event is epoch 0. */
function fillTimes(desiredTimes: readonly number[]): number[] {
  const out = desiredTimes.map((time) => (isPositiveNumber(time) ? time : 0));
  let previous = 0;
  for (let index = 0; index < out.length; index += 1) {
    const time = out[index]!;
    if (time > 0) previous = time;
    else if (previous > 0) out[index] = previous;
  }
  let next = 0;
  for (let index = out.length - 1; index >= 0; index -= 1) {
    const time = out[index]!;
    if (time > 0) next = time;
    else if (next > 0) out[index] = next;
  }
  for (let index = 0; index < out.length; index += 1) {
    if (!(out[index]! > 0)) out[index] = FALLBACK_TIME_MS;
  }
  return out;
}

/* -------------------------------------------------------------------------- */
/* Content blocks                                                             */
/* -------------------------------------------------------------------------- */

// DSH image/file blocks must carry an `attachment` object minted by the DSH
// attachment service; mapping cannot fabricate one from an AW asset id yet.
// Until that bridge exists the mapping keeps the information visible in the
// transcript as an honest label instead of dropping it silently.
/** Mint the DSH attachment reference for one server-decorated AW asset. */
function attachmentRef(asset: AssetView): DshAttachmentRef {
  // The stock image renderer sizes a lone image from these dimensions. Waystation
  // attachments uploaded before the Connector learned to probe images (and any
  // asset whose header is not decodable server-side) carry 0/0; feeding that to
  // the renderer produced NaN width/height, so the image fell back to its natural
  // (full-screen) size. A bounded 240x240 box is the renderer's own fallback for
  // a preview with unknown dimensions.
  const width = asset.width > 0 ? asset.width : 240;
  const height = asset.height > 0 ? asset.height : 240;
  return {
    attachmentId: asset.assetId,
    mediaType: asset.mime === "" ? "application/octet-stream" : asset.mime,
    ...(asset.name !== "" ? { name: asset.name } : {}),
    ...(asset.size > 0 ? { size: asset.size } : {}),
    ...(asset.sha256 !== "" ? { sha256: asset.sha256 } : {}),
    width,
    height,
  };
}

function assistantContentBlocks(message: SessionMessage): DshAssistantContentBlock[] {
  const blocks: DshAssistantContentBlock[] = [];
  for (const block of message.content) {
    if (block.type === "text") blocks.push({ type: "text", text: block.text });
    else if (block.type === "reasoning") blocks.push({ type: "reasoning", text: block.text });
    else if (block.type === "image") blocks.push({ type: "image", attachment: attachmentRef(block.asset) });
    else if (block.type === "file") blocks.push({ type: "file", attachment: attachmentRef(block.asset) });
  }
  if (blocks.length === 0 && message.text !== "") blocks.push({ type: "text", text: message.text });
  return blocks;
}

function userContentBlocks(message: SessionMessage): DshUserContentBlock[] {
  const blocks: DshUserContentBlock[] = [];
  for (const block of message.content) {
    switch (block.type) {
      case "text":
        if (block.text !== "") blocks.push({ type: "text", text: block.text });
        break;
      case "reasoning":
        blocks.push({ type: "text", text: block.text });
        break;
      case "json":
        if (block.json !== "") blocks.push({ type: "text", text: block.json });
        break;
      case "image":
        blocks.push({ type: "image", attachment: attachmentRef(block.asset) });
        break;
      case "file":
        blocks.push({ type: "file", attachment: attachmentRef(block.asset) });
        break;
      default:
        break;
    }
  }
  if (blocks.length === 0 && message.text !== "") blocks.push({ type: "text", text: message.text });
  if (blocks.length === 0) blocks.push({ type: "text", text: "" });
  return blocks;
}

function toolContentBlocks(tool: SessionToolCall): DshToolContentBlock[] {
  const blocks: DshToolContentBlock[] = [];
  for (const block of tool.result?.content ?? []) {
    switch (block.type) {
      case "text":
        if (block.text !== "") blocks.push({ type: "text", text: block.text });
        break;
      case "reasoning":
        blocks.push({ type: "reasoning", text: block.text });
        break;
      case "json":
        if (block.json !== "") blocks.push({ type: "text", text: block.json });
        break;
      case "image":
        blocks.push({ type: "image", attachment: attachmentRef(block.asset) });
        break;
      case "file":
        blocks.push({ type: "file", attachment: attachmentRef(block.asset) });
        break;
      default:
        break;
    }
  }
  return blocks;
}

/* -------------------------------------------------------------------------- */
/* Turn-end reason                                                            */
/* -------------------------------------------------------------------------- */

/**
 * Map the canonical `turn/end.reason` to the DSH terminal reason union.
 * Interrupted/aborted/error are preserved; an unrecognized closed turn falls
 * back to `completed` because DSH has no "unknown" terminal reason.
 */
function turnEndReason(turn: SessionTurn): DshTurnEndReason {
  switch (turn.reason) {
    case "completed":
      return { kind: "completed" };
    case "aborted":
      return { kind: "aborted", reason: { kind: "user" } };
    case "interrupted":
      return { kind: "interrupted" };
    case "error":
      return { kind: "error", error: { message: turn.errorMessage !== "" ? turn.errorMessage : "turn failed" } };
    case "max_tokens":
      return { kind: "max-tokens" };
    default:
      return { kind: "completed" };
  }
}

function toolError(result: SessionToolCall["result"]): DshToolError | undefined {
  if (result === null || result.error === null) return undefined;
  const source = result.error;
  return {
    name: source.name,
    code: source.code,
    ...(source.reason !== "" ? { reason: source.reason } : {}),
  };
}

/* -------------------------------------------------------------------------- */
/* Window builder                                                             */
/* -------------------------------------------------------------------------- */

/**
 * Project a folded `SessionViewModel` into the contiguous DSH event window the
 * stock `ui-chat` renderers consume.
 *
 * @param vm - pure view model from `foldSession`; never mutated.
 * @param options - window `hasMore`/`revision` overrides.
 * @returns a replace-style `SessionEventWindow` with strictly increasing seqs.
 */
export function toDshEventWindow(
  vm: SessionViewModel,
  options: ToDshEventWindowOptions = {},
): DshSessionEventWindow {
  const drafts: DraftEvent[] = [];
  // The revision tracks canonical seqs only (never fractional boundary offsets)
  // and starts from `latestSeq` so notices/unsupported events still bump it.
  let maxSourceSeq = isPositiveNumber(vm.latestSeq) ? vm.latestSeq : 0;
  let lastDesiredTime = 0;

  const push = (
    desiredSeq: number,
    desiredTime: number | null | undefined,
    sourceSeq: number,
    build: (seq: number, time: number) => DshSessionEvent,
  ): void => {
    const time = isPositiveNumber(desiredTime) ? desiredTime : 0;
    drafts.push({ build, desiredSeq, desiredTime: time, sourceSeq });
    if (isPositiveNumber(sourceSeq) && sourceSeq > maxSourceSeq) maxSourceSeq = sourceSeq;
    if (time > lastDesiredTime) lastDesiredTime = time;
  };

  const model = vm.meta.model;

  const pushStepItems = (
    items: readonly StepItem[],
    turnNumber: number,
    stepNumber: number,
    callIdFallback: (tool: SessionToolCall) => string,
  ): number => {
    let lastSeq = 0;
    for (const item of items) {
      if (item.kind === "assistant") {
        const message = item.message;
        const messageId = message.messageId !== "" ? message.messageId : `assistant:${turnNumber}:${stepNumber}:${item.seq}`;
        const event: DshAssistantMessageEvent = {
          type: "assistant/message",
          seq: 0,
          time: 0,
          surfaceOp: "append",
          data: {
            turn: turnNumber,
            step: stepNumber,
            message: {
              id: messageId,
              role: "assistant",
              content: assistantContentBlocks(message),
              // Stock token meter destructures `source`, so keep it well-formed.
              source: { provider: "", model },
            },
            stream: [],
            ...(message.interrupted ? { interrupted: true } : {}),
          },
        };
        push(item.seq, message.tsUnixMs, item.seq, (seq, time) => ({ ...event, seq, time }));
        lastSeq = Math.max(lastSeq, item.seq);
        continue;
      }

      const tool = item.tool;
      const callId = tool.callId !== "" ? tool.callId : callIdFallback(tool);
      // `tool.orphan` means only the result is durable; do not invent a call.
      if (!tool.orphan) {
        const callEvent: DshToolCallEvent = {
          type: "tool/call",
          seq: 0,
          time: 0,
          data: {
            turn: turnNumber,
            step: stepNumber,
            callId,
            name: tool.name !== "" ? tool.name : "tool",
            arguments: tool.argumentsJson !== "" ? tool.argumentsJson : "{}",
          },
        };
        push(tool.seq, tool.tsUnixMs, tool.seq, (seq, time) => ({ ...callEvent, seq, time }));
        lastSeq = Math.max(lastSeq, tool.seq);
      }
      if (tool.result !== null) {
        const result = tool.result;
        const error = toolError(result);
        const resultEvent: DshToolResultEvent = {
          type: "tool/result",
          seq: 0,
          time: 0,
          surfaceOp: "append",
          data: {
            turn: turnNumber,
            step: stepNumber,
            message: {
              role: "tool",
              source: { kind: "tool", callId },
              content: toolContentBlocks(tool),
              isError: result.isError,
            },
            ...(error !== undefined ? { error } : {}),
          },
        };
        push(result.seq, result.tsUnixMs, result.seq, (seq, time) => ({ ...resultEvent, seq, time }));
        lastSeq = Math.max(lastSeq, result.seq);
      }
    }
    return lastSeq;
  };

  const turns = sortTurns(vm.turns);
  let lastTurnNumber = 0;

  for (const turn of turns) {
    const turnNumber = nextOrdinal(turn.index, lastTurnNumber);
    lastTurnNumber = turnNumber;
    let turnLastSourceSeq = firstTurnSeq(turn);

    const turnStartSeq = seqOr(turn.startSeq, turnLastSourceSeq);
    const turnStartEvent: DshTurnStartEvent = {
      type: "turn/start",
      seq: 0,
      time: 0,
      data: { turn: turnNumber },
    };
    push(turnStartSeq + DSH_BOUNDARY_SEQ_OFFSETS.turnStart, turn.startedAt, turnStartSeq, (seq, time) => ({
      ...turnStartEvent,
      seq,
      time,
    }));
    turnLastSourceSeq = Math.max(turnLastSourceSeq, turnStartSeq);

    // Turn-level user messages come before any step, matching the canonical
    // order produced by the adapters (user/message precedes step/start).
    for (const message of sortMessages(turn.userMessages)) {
      const seq = seqOr(message.seq, turnLastSourceSeq);
      const messageId = message.messageId !== "" ? message.messageId : `user:${turnNumber}:${seq}`;
      const userEvent: DshUserMessageEvent = {
        type: "user/message",
        seq: 0,
        time: 0,
        surfaceOp: "append",
        data: {
          id: messageId,
          role: "user",
          content: userContentBlocks(message),
          // Never fabricate/guess rpcId: omit it when the ViewModel has none.
          source: message.rpcId !== "" ? { kind: "user", rpcId: message.rpcId } : { kind: "user" },
        },
      };
      push(seq, message.tsUnixMs, seq, (allocated, time) => ({ ...userEvent, seq: allocated, time }));
      turnLastSourceSeq = Math.max(turnLastSourceSeq, seq);
    }

    const steps = sortSteps(turn.steps);
    const assistantAssignments = turn.assistantMessages.map((message) => ({
      message,
      step: resolveStep(steps, message.stepId, message.seq),
    }));
    const toolAssignments = turn.toolCalls.map((tool) => ({
      tool,
      step: resolveStep(steps, tool.stepId, tool.seq),
    }));

    let lastStepNumber = 0;

    const pushStep = (stepNumber: number, items: readonly StepItem[], stepStartAnchor: number, stepStartTime: number): void => {
      const stepStartEvent: DshStepStartEvent = {
        type: "step/start",
        seq: 0,
        time: 0,
        data: { turn: turnNumber, step: stepNumber },
      };
      push(stepStartAnchor + DSH_BOUNDARY_SEQ_OFFSETS.stepStart, stepStartTime, stepStartAnchor, (seq, time) => ({
        ...stepStartEvent,
        seq,
        time,
      }));
      const lastItemSeq = pushStepItems(items, turnNumber, stepNumber, (tool) => `tool:${turnNumber}:${stepNumber}:${tool.seq}`);
      turnLastSourceSeq = Math.max(turnLastSourceSeq, stepStartAnchor, lastItemSeq);
    };

    for (const step of steps) {
      const stepNumber = nextOrdinal(step.index, lastStepNumber);
      lastStepNumber = stepNumber;
      const stepStartAnchor = seqOr(step.startSeq, turnLastSourceSeq);
      const stepStartTime = timeOr(step.startedAt, lastDesiredTime);

      const items: StepItem[] = [
        ...assistantAssignments
          .filter((assignment) => assignment.step === step)
          .map((assignment) => ({ kind: "assistant" as const, seq: assignment.message.seq, message: assignment.message })),
        ...toolAssignments
          .filter((assignment) => assignment.step === step)
          .map((assignment) => ({ kind: "tool" as const, seq: assignment.tool.seq, tool: assignment.tool })),
      ].sort((left, right) => left.seq - right.seq || (left.kind === "assistant" ? -1 : 1));

      pushStep(stepNumber, items, stepStartAnchor, stepStartTime);

      // A running step stays open; only a closed step gets its end boundary.
      if (step.status === "ended") {
        const endAnchor = seqOr(step.endSeq, Math.max(stepStartAnchor, ...items.map((item) => item.seq)));
        const endTime = timeOr(step.endedAt, lastDesiredTime);
        const stepEndEvent: DshStepEndEvent = {
          type: "step/end",
          seq: 0,
          time: 0,
          data: { turn: turnNumber, step: stepNumber },
        };
        push(endAnchor + DSH_BOUNDARY_SEQ_OFFSETS.stepEnd, endTime, endAnchor, (seq, time) => ({
          ...stepEndEvent,
          seq,
          time,
        }));
        turnLastSourceSeq = Math.max(turnLastSourceSeq, endAnchor);
      }
    }

    // Hand-built / partially folded ViewModels can carry assistant messages or
    // tools with no step boundary. Render them through a synthetic step instead
    // of dropping visible content.
    const leftoverItems: StepItem[] = [
      ...assistantAssignments
        .filter((assignment) => assignment.step === null)
        .map((assignment) => ({ kind: "assistant" as const, seq: assignment.message.seq, message: assignment.message })),
      ...toolAssignments
        .filter((assignment) => assignment.step === null)
        .map((assignment) => ({ kind: "tool" as const, seq: assignment.tool.seq, tool: assignment.tool })),
    ].sort((left, right) => left.seq - right.seq || (left.kind === "assistant" ? -1 : 1));

    if (leftoverItems.length > 0) {
      const fallbackStepNumber = lastStepNumber + 1;
      lastStepNumber = fallbackStepNumber;
      const firstLeftoverSeq = Math.min(...leftoverItems.map((item) => item.seq));
      const anchor = seqOr(firstLeftoverSeq, turnLastSourceSeq);
      pushStep(fallbackStepNumber, leftoverItems, anchor, lastDesiredTime);
      if (turn.status !== "running") {
        const endAnchor = seqOr(turn.endSeq, Math.max(anchor, ...leftoverItems.map((item) => item.seq)));
        const stepEndEvent: DshStepEndEvent = {
          type: "step/end",
          seq: 0,
          time: 0,
          data: { turn: turnNumber, step: fallbackStepNumber },
        };
        push(endAnchor + DSH_BOUNDARY_SEQ_OFFSETS.stepEnd, turn.endedAt, endAnchor, (seq, time) => ({
          ...stepEndEvent,
          seq,
          time,
        }));
        turnLastSourceSeq = Math.max(turnLastSourceSeq, endAnchor);
      }
    }

    // Closed turns terminate with turn/end; running turns stay live (no end).
    if (turn.status !== "running") {
      const endAnchor = seqOr(turn.endSeq, turnLastSourceSeq);
      const turnEndEvent: DshTurnEndEvent = {
        type: "turn/end",
        seq: 0,
        time: 0,
        data: { turn: turnNumber, reason: turnEndReason(turn) },
      };
      push(
        endAnchor + DSH_BOUNDARY_SEQ_OFFSETS.turnEnd,
        timeOr(turn.endedAt, lastDesiredTime),
        endAnchor,
        (seq, time) => ({ ...turnEndEvent, seq, time }),
      );
      turnLastSourceSeq = Math.max(turnLastSourceSeq, endAnchor);
    }
  }

  const seqs = allocateSeqs(drafts.map((draft) => draft.desiredSeq));
  const times = fillTimes(drafts.map((draft) => draft.desiredTime));
  const entries: DshSessionEventEntry[] = drafts.map((draft, index) => ({
    type: "event",
    event: draft.build(seqs[index]!, times[index]!),
  }));

  const revision = options.revision !== undefined ? options.revision : maxSourceSeq;
  const hasMore = options.hasMore !== undefined ? options.hasMore : vm.hasOlder;
  return { entries, hasMore, revision, change: { kind: "replace", entries } };
}
