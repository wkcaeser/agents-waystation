// Pure view-model types for the AW conversation event pipeline (protocol v2).
//
// This module is deliberately free of React, DSH and transport implementations:
// `foldSession` builds these values from immutable `ConversationEvent` records
// and UI adapters (dsh-mapping) consume them. All timestamps are plain epoch
// milliseconds (bigint wire values are converted once at the fold boundary) and
// no localization/timezone formatting happens here.
//
// Wire types live in `@waystation/protocol-bindings/v2/*` and stay the single
// source of truth for the protocol. These are display/aggregation shapes only.

/** Wire protocol major version negotiated in HelloFrame / AuthFrame. */
export const WTP_V2_PROTOCOL_VERSION = "v2";

/**
 * Canonical event type vocabulary. Keep in sync with
 * `waystation/v2/conversation.proto`; unknown types are handled through
 * `ignorable` and the `unsupported` view-model list.
 */
export const EVENT_TYPES = {
  turnStart: "turn/start",
  turnEnd: "turn/end",
  stepStart: "step/start",
  stepEnd: "step/end",
  userMessage: "user/message",
  assistantDelta: "assistant/delta",
  assistantMessage: "assistant/message",
  assistantAttempt: "assistant/attempt",
  toolCall: "tool/call",
  toolResult: "tool/result",
  noticeCreated: "notice_created",
  noticeResolved: "notice_resolved",
  runtimeState: "runtime_state",
  sessionMeta: "session_meta",
  queueState: "queue_state",
  unknownNative: "unknown_native",
} as const;

export type KnownEventType = (typeof EVENT_TYPES)[keyof typeof EVENT_TYPES];

export const KNOWN_EVENT_TYPES: readonly KnownEventType[] = Object.values(EVENT_TYPES);

const BODY_CASE_BY_TYPE: Readonly<Record<KnownEventType, string>> = {
  [EVENT_TYPES.turnStart]: "turnStart",
  [EVENT_TYPES.turnEnd]: "turnEnd",
  [EVENT_TYPES.stepStart]: "stepStart",
  [EVENT_TYPES.stepEnd]: "stepEnd",
  [EVENT_TYPES.userMessage]: "userMessage",
  [EVENT_TYPES.assistantDelta]: "assistantDelta",
  [EVENT_TYPES.assistantMessage]: "assistantMessage",
  [EVENT_TYPES.assistantAttempt]: "assistantAttempt",
  [EVENT_TYPES.toolCall]: "toolCall",
  [EVENT_TYPES.toolResult]: "toolResult",
  [EVENT_TYPES.noticeCreated]: "noticeCreated",
  [EVENT_TYPES.noticeResolved]: "noticeResolved",
  [EVENT_TYPES.runtimeState]: "runtimeState",
  [EVENT_TYPES.sessionMeta]: "sessionMeta",
  [EVENT_TYPES.queueState]: "queueState",
  [EVENT_TYPES.unknownNative]: "unknownNative",
};

export function isKnownEventType(type: string): type is KnownEventType {
  return Object.prototype.hasOwnProperty.call(BODY_CASE_BY_TYPE, type);
}

/** Expected `EventBody.event.case` for a known event type, if any. */
export function expectedBodyCase(type: string): string | undefined {
  return isKnownEventType(type) ? BODY_CASE_BY_TYPE[type] : undefined;
}

/* -------------------------------------------------------------------------- */
/* Message content                                                             */
/* -------------------------------------------------------------------------- */

export interface AssetView {
  assetId: string;
  mime: string;
  name: string;
  size: number;
  width: number;
  height: number;
  sha256: string;
  /** Server-decorated URL; never persisted back into an event. */
  url: string;
}

export type SessionContentBlock =
  | { type: "text"; text: string }
  | { type: "reasoning"; text: string; summary: boolean }
  | { type: "image"; asset: AssetView; alt: string }
  | { type: "file"; asset: AssetView }
  | { type: "json"; json: string };

export interface TokenUsageView {
  inputTokens: number;
  outputTokens: number;
  cachedInputTokens: number;
  reasoningTokens: number;
}

/** Concatenated text of the text blocks, used as a rendering shortcut. */
export function contentBlocksText(blocks: readonly SessionContentBlock[]): string {
  return blocks
    .filter((block): block is Extract<SessionContentBlock, { type: "text" }> => block.type === "text")
    .map((block) => block.text)
    .join("\n\n");
}

/* -------------------------------------------------------------------------- */
/* Messages / tools / notices                                                  */
/* -------------------------------------------------------------------------- */

export type MessageRole = "user" | "assistant";

/**
 * `streaming`: only assistant/delta chunks arrived so far.
 * `settled`: assistant/message (or a user message) is authoritative.
 * `interrupted`: a settlement marked the message as interrupted.
 */
export type MessageStatus = "streaming" | "settled" | "interrupted";

export interface SessionMessage {
  messageId: string;
  role: MessageRole;
  turnId: string;
  stepId: string;
  content: SessionContentBlock[];
  text: string;
  status: MessageStatus;
  interrupted: boolean;
  stopReason: string;
  usage: TokenUsageView | null;
  /** `user/message.rpc_id`; the optimistic-echo identity (INV-6). */
  rpcId: string;
  /** Envelope `client_message_id`; duplicated from rpc_id when present. */
  clientMessageId: string;
  tsUnixMs: number;
  seq: number;
}

export type ToolCallStatus = "running" | "succeeded" | "failed";

export interface SessionToolError {
  name: string;
  code: string;
  reason: string;
}

export interface SessionToolResult {
  content: SessionContentBlock[];
  isError: boolean;
  error: SessionToolError | null;
  metaJson: string;
  tsUnixMs: number;
  seq: number;
}

export interface SessionToolCall {
  callId: string;
  turnId: string;
  stepId: string;
  name: string;
  argumentsJson: string;
  title: string;
  status: ToolCallStatus;
  /** Derived from `tool_result.is_error` exactly; never guessed (INV-7). */
  isError: boolean;
  /** True when a result arrived without a matching tool/call. */
  orphan: boolean;
  result: SessionToolResult | null;
  tsUnixMs: number;
  seq: number;
}

export type NoticeStatus = "pending" | "resolved" | "expired";

export interface SessionNoticeOption {
  optionId: string;
  label: string;
  kind: string;
}

export interface SessionNotice {
  noticeId: string;
  revision: number;
  kind: string;
  title: string;
  body: string;
  options: SessionNoticeOption[];
  detailsJson: string;
  expiresAtUnixMs: number;
  status: NoticeStatus;
  /** `notice_resolved.resolution`; empty while pending. */
  resolution: string;
  resolvedOptionId: string;
  resolvedRevision: number;
  tsUnixMs: number;
  seq: number;
  resolvedTsUnixMs: number;
}

export interface SessionAttempt {
  attemptId: string;
  turnId: string;
  stepId: string;
  outcome: string;
  errorMessage: string;
  tsUnixMs: number;
  seq: number;
}

/* -------------------------------------------------------------------------- */
/* Turns / steps                                                               */
/* -------------------------------------------------------------------------- */

export type TurnStatus =
  | "running"
  | "completed"
  | "aborted"
  | "interrupted"
  | "error"
  | "max_tokens"
  | "unknown";

export interface SessionStep {
  stepId: string;
  index: number;
  status: "running" | "ended";
  startSeq: number;
  endSeq: number | null;
  startedAt: number;
  endedAt: number | null;
  messageIds: string[];
  toolCallIds: string[];
}

export interface SessionTurn {
  turnId: string;
  index: number;
  status: TurnStatus;
  /** Raw `turn/end.reason`, retained verbatim (`aborted/interrupted/error`). */
  reason: string;
  errorMessage: string;
  startSeq: number;
  endSeq: number | null;
  startedAt: number;
  endedAt: number | null;
  steps: SessionStep[];
  /** User + assistant messages in seq order. */
  messages: SessionMessage[];
  userMessages: SessionMessage[];
  assistantMessages: SessionMessage[];
  toolCalls: SessionToolCall[];
  notices: SessionNotice[];
  attempts: SessionAttempt[];
}

/* -------------------------------------------------------------------------- */
/* Runtime / meta / queue                                                      */
/* -------------------------------------------------------------------------- */

export const RUNTIME_STATE_NAMES = [
  "running",
  "waiting_approval",
  "waiting_input",
  "idle",
  "error",
  "interrupted",
  "unknown",
] as const;

export type RuntimeStateName = (typeof RUNTIME_STATE_NAMES)[number];

export function toRuntimeStateName(value: string): RuntimeStateName {
  return (RUNTIME_STATE_NAMES as readonly string[]).includes(value)
    ? (value as RuntimeStateName)
    : "unknown";
}

export interface SessionRuntime {
  state: RuntimeStateName;
  /** Unmodified wire value, retained so unknown states are not hidden. */
  rawState: string;
  reason: string;
  turnId: string;
  updatedAtUnixMs: number;
  source: "event" | "frame" | "derived";
}

export interface SessionMetaView {
  title: string;
  cwd: string;
  model: string;
  reasoningEffort: string;
  permissionMode: string;
  archived: boolean;
}

export interface QueueItemView {
  itemId: string;
  placement: string;
  position: number;
  revision: number;
  clientItemId: string;
  contentJson: string;
  createdAtUnixMs: number;
  state: string;
  lastErrorJson: string;
}

export interface SessionQueue {
  revision: number;
  cause: string;
  items: QueueItemView[];
}

/* -------------------------------------------------------------------------- */
/* View model                                                                  */
/* -------------------------------------------------------------------------- */

/**
 * A non-ignorable event this client does not understand. It must stay visible
 * (never silently dropped) so the UI can prompt an upgrade (WTP v2 §compat).
 */
export interface UnsupportedSessionEvent {
  eventId: string;
  seq: number;
  type: string;
  tsUnixMs: number;
}

export interface SessionViewModel {
  sessionId: string;
  turns: SessionTurn[];
  notices: SessionNotice[];
  /** Unresolved notices (approval/question/plan) in creation order. */
  pendingApprovals: SessionNotice[];
  /** Aggregate list of assistant attempts across all turns. */
  attempts: SessionAttempt[];
  runtime: SessionRuntime;
  meta: SessionMetaView;
  /** Latest queue_state snapshot, when the session log contains one. */
  queue: SessionQueue | null;
  unsupported: UnsupportedSessionEvent[];
  hasOlder: boolean;
  /** Older native history is reachable through the Host (design 0051). */
  historyAvailable?: boolean;
  hostOnline?: boolean;
  /** The server is materializing this session's window from the Host. */
  pendingHistory?: boolean;
  /** Largest `ts_unix_ms` in the folded events (0 when empty). */
  latestTs: number;
  /** Largest `seq` in the folded events (0 when empty). */
  latestSeq: number;
  /** Number of unique events folded (after event_id dedupe). */
  eventCount: number;
}

export function emptySessionMeta(): SessionMetaView {
  return {
    title: "",
    cwd: "",
    model: "",
    reasoningEffort: "",
    permissionMode: "",
    archived: false,
  };
}

export function emptySessionRuntime(): SessionRuntime {
  return {
    state: "unknown",
    rawState: "",
    reason: "",
    turnId: "",
    updatedAtUnixMs: 0,
    source: "derived",
  };
}

export function emptySessionViewModel(options: { sessionId?: string; hasOlder?: boolean } = {}): SessionViewModel {
  return {
    sessionId: options.sessionId ?? "",
    turns: [],
    notices: [],
    pendingApprovals: [],
    attempts: [],
    runtime: emptySessionRuntime(),
    meta: emptySessionMeta(),
    queue: null,
    unsupported: [],
    hasOlder: options.hasOlder ?? false,
    latestTs: 0,
    latestSeq: 0,
    eventCount: 0,
  };
}
