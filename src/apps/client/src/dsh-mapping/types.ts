// Structural mirror of the vendored DSH session contract.
//
// `dsh-mapping` is the only client module allowed to know DSH event shapes
// (`docs/architecture.md` (honest capabilities)). The declarations below are *structural*
// copies of the subset the mapping emits, verified against the vendored
// tarballs under `vendor/dsh/`:
//
//   * `packages/dsh-api-session-controller/lib/types/client/contract/events.d.ts`
//     (`SessionEventLike`, `SessionEventLikeEntry`, `SessionEventChange`,
//     `SessionEventWindow`), and
//   * the event/data grammar consumed by `packages/dsh-client-ui-chat/lib/client.js`
//     (`turn/start`, `step/start`, `step/end`, `turn/end`, `user/message`,
//     `assistant/message`, `tool/call`, `tool/result`).
//
// Nothing here imports the DSH runtime: the fused app passes these plain
// objects across its `SessionEventSource` boundary.
//
// Upgrading DSH means re-verifying this file plus the golden test in
// `events.test.ts` (`DSH_MAPPING_REVISION` is the version stamp for that pair).

/** Vendored `@deepseek-ai/dsh-*` release these shapes were verified against. */
export const DSH_VENDOR_VERSION = "0.2.2-rc.1";

/**
 * Canonical AW v2 event types this module maps into the DSH window.
 *
 * Keep in sync with `dsConversationEvent.type` in the v2 proto and with
 * `mappingCoverage()`; the golden test asserts every emitted DSH type comes
 * from this list.
 */
export const DSH_SUPPORTED_CANONICAL_TYPES: readonly string[] = [
  "turn/start",
  "turn/end",
  "step/start",
  "step/end",
  "user/message",
  "assistant/message",
  "tool/call",
  "tool/result",
];

/* -------------------------------------------------------------------------- */
/* Content blocks                                                             */
/* -------------------------------------------------------------------------- */

// DSH core content blocks are discriminated by `type`; `dsh-client-ui-chat`'s
// `toAssistantBlock`/`contentParts` switch on it. The mapping only emits text
// and reasoning blocks (see `events.ts` for why images/files are labelled).
export interface DshTextContentBlock {
  readonly type: "text";
  readonly text: string;
}

export interface DshReasoningContentBlock {
  readonly type: "reasoning";
  readonly text: string;
  readonly summary?: boolean;
}

// Durable attachment reference the DSH attachment surface mints from an AW
// asset. `attachmentId` is the AW asset id, so the fused client can resolve the
// bytes through `AwClient.readAsset` (and re-sign an expired URL server-side).
export interface DshAttachmentRef {
  readonly attachmentId: string;
  readonly mediaType: string;
  readonly name?: string;
  readonly size?: number;
  readonly sha256?: string;
  readonly width?: number;
  readonly height?: number;
}

export interface DshImageContentBlock {
  readonly type: "image";
  readonly attachment: DshAttachmentRef;
}

export interface DshFileContentBlock {
  readonly type: "file";
  readonly attachment: DshAttachmentRef;
}

export type DshMessageContentBlock =
  | DshTextContentBlock
  | DshReasoningContentBlock
  | DshImageContentBlock
  | DshFileContentBlock;

/** User bubbles accept the same core blocks. */
export type DshUserContentBlock = DshMessageContentBlock;

/** Tool cards render core blocks from `tool/result.data.message.content`. */
export type DshToolContentBlock = DshMessageContentBlock;

/** Assistant settlement blocks consumed by `assistant-step` / `turn-tail`. */
export type DshAssistantContentBlock = DshMessageContentBlock;

/* -------------------------------------------------------------------------- */
/* Event payloads                                                             */
/* -------------------------------------------------------------------------- */

/** `user/message.source`; `rpcId` is the optimistic-echo identity (INV-6). */
export interface DshUserMessageSource {
  readonly kind: "user";
  readonly rpcId?: string;
}

/**
 * `assistant/message.message.source`; the stock token meter destructures it, so
 * it must exist even when the canonical event carries no provider metadata.
 */
export interface DshAssistantMessageSource {
  readonly provider: string;
  readonly model: string;
}

export interface DshToolMessageSource {
  readonly kind: "tool";
  readonly callId: string;
}

/** Durable failure stored on `turn/end.data.reason` for `error` turns. */
export interface DshTurnFailure {
  readonly code?: string;
  readonly message: string;
}

/** `turn/end.data.reason` union accepted by `dsh-client-ui-chat`. */
export type DshTurnEndReason =
  | { readonly kind: "completed" }
  | { readonly kind: "aborted"; readonly reason: { readonly kind: "user" } }
  | { readonly kind: "interrupted" }
  | { readonly kind: "error"; readonly error: DshTurnFailure }
  | { readonly kind: "max-tokens" };

/** `tool/result.data.error`; the tool card reads `name`/`code` verbatim. */
export interface DshToolError {
  readonly name: string;
  readonly code: string;
  readonly reason?: string;
}

export interface DshToolMessage {
  readonly role: "tool";
  readonly source: DshToolMessageSource;
  readonly content: readonly DshToolContentBlock[];
  readonly isError: boolean;
}

/* -------------------------------------------------------------------------- */
/* Session events                                                             */
/* -------------------------------------------------------------------------- */

interface DshSessionEventBase {
  /** Ordering key inside the contiguous window; strictly increasing. */
  readonly seq: number;
  /** Epoch milliseconds; always > 0. */
  readonly time: number;
}

export interface DshTurnStartEvent extends DshSessionEventBase {
  readonly type: "turn/start";
  readonly data: { readonly turn: number };
}

export interface DshTurnEndEvent extends DshSessionEventBase {
  readonly type: "turn/end";
  readonly data: { readonly turn: number; readonly reason: DshTurnEndReason };
}

export interface DshStepStartEvent extends DshSessionEventBase {
  readonly type: "step/start";
  readonly data: { readonly turn: number; readonly step: number };
}

export interface DshStepEndEvent extends DshSessionEventBase {
  readonly type: "step/end";
  readonly data: { readonly turn: number; readonly step: number };
}

export interface DshUserMessageEvent extends DshSessionEventBase {
  readonly type: "user/message";
  /** Surface events must mark how they entered the model-visible surface. */
  readonly surfaceOp: "append";
  readonly data: {
    readonly id: string;
    readonly role: "user";
    readonly content: readonly DshUserContentBlock[];
    readonly source: DshUserMessageSource;
  };
}

export interface DshAssistantMessageEvent extends DshSessionEventBase {
  readonly type: "assistant/message";
  readonly surfaceOp: "append";
  readonly data: {
    readonly turn: number;
    readonly step: number;
    readonly message: {
      readonly id: string;
      readonly role: "assistant";
      readonly content: readonly DshAssistantContentBlock[];
      readonly source: DshAssistantMessageSource;
    };
    /** Durable event carries no client-only stream chunks. */
    readonly stream: readonly unknown[];
    readonly interrupted?: boolean;
  };
}

export interface DshToolCallEvent extends DshSessionEventBase {
  readonly type: "tool/call";
  readonly data: {
    readonly turn: number;
    readonly step: number;
    readonly callId: string;
    readonly name: string;
    readonly arguments: string;
  };
}

export interface DshDeliverablesPresentedEvent extends DshSessionEventBase {
  readonly type: "deliverables/presented";
  readonly data: {
    readonly turn: number;
    readonly callId: string;
    readonly files: readonly { readonly path: string; readonly description?: string }[];
  };
}

export interface DshToolResultEvent extends DshSessionEventBase {
  readonly type: "tool/result";
  readonly surfaceOp: "append";
  readonly data: {
    readonly turn: number;
    readonly step: number;
    readonly message: DshToolMessage;
    readonly error?: DshToolError;
  };
}

/** Every durable event this module emits. */
export type DshSessionEvent =
  | DshTurnStartEvent
  | DshTurnEndEvent
  | DshStepStartEvent
  | DshStepEndEvent
  | DshUserMessageEvent
  | DshAssistantMessageEvent
  | DshToolCallEvent
  | DshToolResultEvent
  | DshDeliverablesPresentedEvent;

/* -------------------------------------------------------------------------- */
/* Event window                                                               */
/* -------------------------------------------------------------------------- */

/** `SessionEventLikeEntry` (`event` branch only; no client-only live chunks). */
export interface DshSessionEventEntry {
  readonly type: "event";
  readonly event: DshSessionEvent;
}

/** `SessionEventChange` subset produced by a full window build. */
export interface DshEventWindowReplaceChange {
  readonly kind: "replace";
  readonly entries: readonly DshSessionEventEntry[];
}

/** `SessionEventWindow` shape consumed by the stock `SessionEventSource`. */
export interface DshSessionEventWindow {
  readonly entries: readonly DshSessionEventEntry[];
  readonly hasMore: boolean;
  readonly revision: number;
  readonly change: DshEventWindowReplaceChange;
}

/** One row of `mappingCoverage()`, used by golden/upgrade checks. */
export interface DshMappingCoverage {
  readonly dshMappingRevision: number;
  readonly dshVendorVersion: string;
  /** Canonical event types projected into window entries. */
  readonly supported: readonly string[];
  /** Canonical types folded into a ViewModel field and emitted through another event. */
  readonly foldedIntoViewModel: readonly string[];
  /** Canonical types intentionally absent from the conversation window. */
  readonly notRendered: readonly string[];
}
