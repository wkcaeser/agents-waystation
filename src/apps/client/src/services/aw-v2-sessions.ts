// DSH `sessions` service backed by the WTP v2 conversation event protocol.
//
// Pipeline position (protocol v2):
//
//   REST /api/v1/sessions  -> session list projection (same row shape as v1)
//   WTP v2 snapshot/events -> client-core SessionSyncController -> fold
//     -> dsh-mapping toDshEventWindow -> stock DSH SessionEventSource
//
// This module implements the same structural `AwSessionsService` contract as
// `dsh-sessions.ts` so `aw-services.client.ts` can swap the implementation
// without touching the stock DSH UI. It deliberately reuses:
//
//   * the single `AwClient` instance for REST (list/hosts/queue/markRead/...);
//   * `client-core`'s `SessionSyncController` for snapshot/replay/fetch/ack,
//     gap detection, resync and the command outbox;
//   * `dsh-mapping`'s `toDshEventWindow` for the DSH event grammar.
//
// No v1 timeline heuristics are copied: the DSH window is always rebuilt from
// the folded `SessionViewModel`, and `hasMore` comes from the protocol's
// `has_older` instead of a message-count guess. M1 publishes whole-window
// `replace` changes (deduped by a content signature); append/prepend
// optimisation is a follow-up, not a semantics change.
//
// Honest degradation (M1): image/file attachment send, attachment reading,
// rename and slash commands are not implemented on v2 and return
// `unsupported_capability` instead of pretending. Draft sessions exist only in
// memory; the first prompt creates the real WTP session with `initial_text`.

import { create } from "@bufbuild/protobuf";
import { t } from "../i18n";
import { getActiveSession, subscribeActiveSession } from "../session-selection";
import {
  CommandFrameSchema,
  InterruptSessionSchema,
  UpdateSelectionSchema,
} from "@waystation/protocol-bindings/v2/sync";
import type {
  SessionMessage,
  SessionNotice,
  SessionSyncController,
  SessionSyncState,
  SessionViewModel,
} from "@waystation/client-core";
import { toDshEventWindow, type DshSessionEventWindow } from "../dsh-mapping";
import { readBusyEnter } from "./aw-settings";
import type { AwQueueContentBlock, AwSessionFile } from "./aw-client";
import {
  MutableEventWindow,
  type AwSessionsOptions,
  type AwSessionsService,
  type BeginSubmissionInput,
  type ObservableSnapshot,
  type PendingSubmission,
  type PendingSubmissionAttachmentRef,
  type PendingSubmissionRetirement,
  type PromptContentPart,
  type RemoteFailure,
  type RemoteResult,
  type SessionBinding,
  type SessionEventEntry,
  type SessionFace,
  type SessionForkOptions,
  type SessionListState,
  type SessionReference,
  type SessionReferenceOptions,
  type SessionRetainInfo,
  type SessionSnapshot,
  type SessionSummaryRow,
  type SubmissionHandle,
} from "./aw-sessions-contract";
import type { AwClient, AwNotice, AwSessionRow } from "./aw-client";
import { createAwV2Client, type AwV2Client } from "./aw-v2-client";
import { hasAnswerableQuestions, parseNoticeDetails } from "./aw-questions";

/* -------------------------------------------------------------------------- */
/* Constants                                                                  */
/* -------------------------------------------------------------------------- */

const DRAFT_PREFIX = "draft:";
const MAX_DRAFTS = 5;
const DEFAULT_READ_THROTTLE_MS = 5000;
const SELECTION_TIMEOUT_MS = 15_000;
const INTERRUPT_TIMEOUT_MS = 15_000;
/**
 * Bounds one "Load earlier" click. A streaming turn can hold thousands of
 * assistant/delta events while one server page holds at most 500, so a click may
 * need several pages to reach the next turn/start boundary.
 */
const LOAD_OLDER_MAX_PAGES = 10;
/** Delay before retrying a fetch that returned an empty page while history remains. */
const LOAD_OLDER_EMPTY_RETRY_MS = 400;
/** Warn once when an explicitly loaded history grows beyond this many events. */
const LARGE_WINDOW_WARN_EVENTS = 50_000;
/** Cache completed search pages briefly so debounce/backtracking does not re-hit REST. */
const SEARCH_CACHE_TTL_MS = 10_000;
const SEARCH_CACHE_MAX_ENTRIES = 20;

function delay(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

/** Runtime states that keep a turn active (approval/input waits included). */
const ACTIVE_RUNTIME_STATES: ReadonlySet<string> = new Set([
  "running",
  "waiting_approval",
  "waiting_input",
]);

/**
 * A controller released because the user switched away rejects in-flight
 * commands with client-core's "session was reset" (protocol_error). That is a
 * lifecycle event, not a send failure: surfacing it in the composer produced a
 * spurious "session was reset (protocol_error)" toast whenever a running
 * session was left while a command was still being observed.
 */
function isSessionResetFailure(error: { code?: string; message?: string } | null | undefined): boolean {
  if (error === null || error === undefined) return false;
  if (error.code !== "protocol_error") return false;
  return /session was reset/i.test(error.message ?? "");
}

const ATTACHMENT_UNSUPPORTED_MESSAGE: readonly [string, string] = [
  "当前 v2 客户端暂不支持图片或文件附件发送；请改用文字发送。",
  "Sending image or file attachments is not supported by this v2 client yet; please send text instead.",
];
const ATTACHMENT_READ_UNSUPPORTED_MESSAGE: readonly [string, string] = [
  "v2 客户端暂不支持读取附件内容。",
  "Reading attachment content is not supported by this v2 client yet.",
];

/* -------------------------------------------------------------------------- */
/* Local helpers                                                              */
/* -------------------------------------------------------------------------- */

function asRecord(value: unknown): Record<string, unknown> | null {
  if (value === null || typeof value !== "object" || Array.isArray(value)) return null;
  return value as Record<string, unknown>;
}

function asString(value: unknown): string {
  return typeof value === "string" ? value : "";
}

function randomId(): string {
  const cryptoRef = globalThis.crypto as Crypto | undefined;
  if (cryptoRef && typeof cryptoRef.randomUUID === "function") return cryptoRef.randomUUID();
  return `req_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 8)}`;
}

function isDraftId(value: string): boolean {
  return value.startsWith(DRAFT_PREFIX);
}

function resolveTarget(target: unknown): string {
  if (typeof target === "string") return target.trim();
  const record = asRecord(target);
  if (!record) return "";
  // `childSessionId` mirrors the 0.3 SubagentAddress (`retain` takes a target).
  return asString(record.sessionId ?? record.childSessionId ?? record.id ?? record.agentId).trim();
}

/** User-facing copy for queue rejections; the toast also shows the raw code. */
function queueFailureForToast(failure: RemoteFailure): RemoteFailure {
  switch (failure.code) {
    case "queue_full":
      return {
        ...failure,
        message: t(
          "队列已满（最多 20 条），等回合结束后再发送或先删除一条。",
          "The queue is full (up to 20 items). Wait for the turn to finish or remove an item first.",
        ),
      };
    case "queue_payload_too_large":
      return {
        ...failure,
        message: t("队列消息太长，请缩短后再发送。", "The queued message is too long. Shorten it and try again."),
      };
    case "queue_payload_invalid":
      return {
        ...failure,
        message: t("队列消息内容无效，请调整后再发送。", "The queued message content is invalid. Adjust it and try again."),
      };
    case "codex_writer_conflict":
      return {
        ...failure,
        message: t(
          "会话当前被占用。请先在会话底部检查占用状态，解锁后再到队列手动重试失败消息。",
          "The session is currently occupied. Check its lock state below, unlock it, then retry the failed queued message manually.",
        ),
      };
    case "session_busy":
      return {
        ...failure,
        message: t(
          "会话仍在处理上一条消息，请稍后再试。",
          "The session is still processing the previous message. Try again shortly.",
        ),
      };
    default:
      return failure;
  }
}

function remoteFailure(error: unknown, fallbackCode = "gateway/internal"): RemoteFailure {
  const record = error && typeof error === "object" ? (error as Record<string, unknown>) : {};
  const code = typeof record.code === "string" && record.code !== "" ? record.code : fallbackCode;
  const message =
    error instanceof Error && error.message !== ""
      ? error.message
      : typeof record.message === "string"
        ? record.message
        : String(error);
  return { code, message, details: {}, isDSHRemoteError: true };
}

function failed<T>(error: unknown, code = "gateway/internal"): RemoteResult<T> {
  return { ok: false, error: remoteFailure(error, code) };
}

function isAbortLikeError(error: unknown): boolean {
  if (error === null || typeof error !== "object") return false;
  const record = error as { code?: unknown; name?: unknown };
  return record.code === "aborted" || record.name === "AbortError";
}

/** Read abort state without letting TS narrow the signal across awaits. */
function isAborted(signal: AbortSignal | undefined): boolean {
  return signal?.aborted === true;
}

function searchAbortFailure(): RemoteFailure {
  return {
    code: "aborted",
    message: t("搜索已取消。", "Search cancelled."),
    details: {},
    isDSHRemoteError: true,
  };
}

function accepted(): RemoteResult<{ accepted: true }> {
  return { ok: true, value: { accepted: true } };
}

/** Reject a reference's readiness with the consumer's abort reason. */
function waitForReferenceReady(ready: Promise<void>, signal?: AbortSignal): Promise<void> {
  if (signal === undefined) return ready;
  if (signal.aborted) return Promise.reject(signal.reason ?? new Error("retain() aborted"));
  return new Promise<void>((resolve, reject) => {
    const onAbort = (): void => {
      cleanup();
      reject(signal.reason ?? new Error("retain() aborted"));
    };
    const cleanup = (): void => signal.removeEventListener("abort", onAbort);
    signal.addEventListener("abort", onAbort, { once: true });
    ready.then(
      () => {
        cleanup();
        if (signal.aborted) reject(signal.reason ?? new Error("retain() aborted"));
        else resolve();
      },
      (error: unknown) => {
        cleanup();
        reject(error);
      },
    );
  });
}

function unsupported<T>(message: string, code = "unsupported_capability"): Promise<RemoteResult<T>> {
  return Promise.resolve({ ok: false, error: remoteFailure(new Error(message), code) });
}

function promptText(content: readonly PromptContentPart[]): string {
  return content
    .filter((part) => part.type === "text")
    .map((part) => asString(part.text))
    .join("\n\n")
    .trim();
}

interface PromptAttachmentRef {
  assetId: string;
  mime: string;
  name: string;
}

/**
 * Resolve one image/file content part to its AW asset id. The stock composer
 * has several shapes depending on whether the attachment was uploaded:
 * uploaded images/files arrive as `{type:"file", receiptId}` from
 * `remote.fileUploads`, inline images carry base64 data with no asset id, and
 * older/fused surfaces put the id under `attachment`/`asset`/`file`. Both the
 * direct send and the durable queue path must accept every uploaded shape.
 */
function promptAttachmentFromPart(part: PromptContentPart): PromptAttachmentRef | undefined {
  if (part.type !== "image" && part.type !== "file") return undefined;
  const record = asRecord(part);
  if (record === undefined || record === null) return undefined;
  const nested =
    asRecord(record.attachment) ??
    asRecord(record.asset) ??
    asRecord(record.file) ??
    record;
  const assetId =
    asString(nested?.attachmentId) ||
    asString(nested?.receiptId) ||
    asString(nested?.assetId) ||
    asString(asRecord(nested?.file)?.attachmentId) ||
    asString(record.receiptId) ||
    asString(record.assetId) ||
    asString(asRecord(record.attachment)?.attachmentId) ||
    asString(asRecord(record.asset)?.assetId);
  if (assetId === "") return undefined;
  const mime =
    asString(record.mime) ||
    asString(record.mediaType) ||
    asString(nested?.mime) ||
    asString(nested?.mediaType) ||
    "";
  const name =
    asString(record.name) ||
    asString(nested?.name) ||
    asString(asRecord(record.file)?.name) ||
    "";
  return { assetId, mime, name };
}

/**
 * Collect the AW asset ids carried by the DSH prompt content parts. The stock
 * composer sends uploaded files as `{type:"image"|"file", attachment:{attachmentId}}`
 * where `attachmentId` is the AW asset id returned by `remote.fileUploads`.
 * Returns `unsupported` when an attachment has no resolvable id, so the send
 * fails honestly instead of dropping the image.
 */
function attachmentIdsFromPrompt(content: readonly PromptContentPart[]): { ids: string[]; unsupported: boolean } {
  const ids: string[] = [];
  let unsupported = false;
  for (const part of content) {
    if (part.type !== "image" && part.type !== "file") continue;
    const attachment = promptAttachmentFromPart(part);
    if (attachment === undefined) {
      unsupported = true;
      continue;
    }
    if (!ids.includes(attachment.assetId)) ids.push(attachment.assetId);
  }
  return { ids, unsupported };
}

/**
 * Command ids derive from the accepted submission identity so a UI retry with
 * the same request id re-dispatches the same `command_id` (Server-side
 * idempotency) instead of creating a second user message.
 */
function commandIdForSubmission(requestId: string): string {
  return `cmd_${requestId}`;
}

function randomCommandId(): string {
  return `cmd_${randomId()}`;
}

/** One observable snapshot store (the DSH client-store surface this module needs). */
class SnapshotStore<T> implements ObservableSnapshot<T> {
  private value: T;
  private readonly listeners = new Set<() => void>();

  constructor(initial: T) {
    this.value = initial;
  }

  getSnapshot(): T {
    return this.value;
  }

  subscribe(listener: () => void): () => void {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  }

  publish(next: T): void {
    this.value = next;
    for (const listener of [...this.listeners]) listener();
  }
}

class ListStore extends SnapshotStore<SessionListState> {
  constructor() {
    super({ ids: [], byId: {}, phase: "pending", projectionsBySession: {} });
  }

  set(next: SessionListState): void {
    this.publish(next);
  }
}

class RetainInfoStore extends SnapshotStore<SessionRetainInfo> {
  constructor() {
    super({ referenceCount: 0, retainedBy: {} });
  }

  set(next: SessionRetainInfo): void {
    this.publish(next);
  }
}

/* -------------------------------------------------------------------------- */
/* Service options                                                            */
/* -------------------------------------------------------------------------- */

/**
 * A notice forwarded to the UI. The folded v2 row carries the adapter payload
 * as `details_json` text; it is parsed and attached here so the client can
 * render question cards (the aw-client `AwNotice` shape has no details field).
 */
export type AwForwardedNotice = AwNotice & { readonly details?: Record<string, unknown> };

/** A previously forwarded notice that is no longer pending. */
export interface AwForwardedNoticeClosed {
  readonly sessionId: string;
  readonly noticeId: string;
  readonly revision: number;
}

export interface AwV2SessionsOptions extends AwSessionsOptions {
  /** Test seam: inject the shared v2 client (fake transport, deterministic ids). */
  v2Client?: AwV2Client;
  /** Override the shared-connection factory (defaults to `createAwV2Client`). */
  v2ClientFactory?: (client: AwClient) => AwV2Client;
  /** Debounce for the REST read cursor. Default 800ms. */
  readThrottleMs?: number;
  /**
   * A previously forwarded notice left `pendingApprovals` (resolved, cancelled
   * or expired). Lets the UI close a card/sheet it opened for that revision
   * without waiting for a timer.
   */
  onNoticeResolved?(notice: AwForwardedNoticeClosed): void;
}

/* -------------------------------------------------------------------------- */
/* Draft sessions                                                             */
/* -------------------------------------------------------------------------- */

/**
 * A draft is a client-only session row; the WTP `create_session` command needs
 * a first message, so the real session is created by the first prompt. Drafts
 * are in-memory only in M1 (documented risk: a reload loses unsent drafts).
 */
interface DraftSession {
  readonly id: string;
  readonly cwd: string;
  readonly createdAt: number;
  realId?: string;
}

/* -------------------------------------------------------------------------- */
/* Entry bookkeeping                                                          */
/* -------------------------------------------------------------------------- */

interface SubmissionEntry {
  pending: PendingSubmission;
  onAccept?: () => void;
  onRetire?: (retirement: PendingSubmissionRetirement) => void;
  /** Retire when the first durable user message of a just-created turn lands. */
  retireOnFirstUserMessage: boolean;
  /** The durable queue row for this client item has been observed. */
  queueSeen: boolean;
  /** The durable queue row left the visible queue via dispatch/steer. */
  queueDispatched: boolean;
}

/**
 * Attachment references returned by a durable user message, in prompt order.
 * DSH 0.3 retires an observed submission echo with the admitted refs so the
 * conversation can seed image previews and release browser draft attachments.
 */
function attachmentRefsOfMessage(message: SessionMessage): PendingSubmissionAttachmentRef[] {
  const refs: PendingSubmissionAttachmentRef[] = [];
  for (const block of message.content) {
    if (block.type !== "image" && block.type !== "file") continue;
    const asset = block.asset;
    refs.push({
      attachmentId: asset.assetId,
      mediaType: asset.mime === "" ? "application/octet-stream" : asset.mime,
      ...(asset.name !== "" ? { name: asset.name } : {}),
      ...(asset.size > 0 ? { size: asset.size } : {}),
      ...(asset.sha256 !== "" ? { sha256: asset.sha256 } : {}),
      ...(asset.width > 0 ? { width: asset.width } : {}),
      ...(asset.height > 0 ? { height: asset.height } : {}),
    });
  }
  return refs;
}

function prefixSignaturesEqual(previous: readonly string[], next: readonly string[]): boolean {
  if (previous.length > next.length) return false;
  for (let index = 0; index < previous.length; index += 1) {
    if (previous[index] !== next[index]) return false;
  }
  return true;
}

function suffixSignaturesEqual(previous: readonly string[], next: readonly string[]): boolean {
  if (previous.length > next.length) return false;
  const offset = next.length - previous.length;
  for (let index = 0; index < previous.length; index += 1) {
    if (previous[index] !== next[offset + index]) return false;
  }
  return true;
}

/**
 * Per-entry content signature cache keyed by the mapped entry object. Entries
 * that survive a staged/held window reuse their signature without re-hashing;
 * the signature itself is a compact 64-bit content hash instead of a full
 * `JSON.stringify` copy of every entry on every publish.
 */
const mappedEntrySignatures = new WeakMap<object, string>();

interface SignatureHasher {
  a: number;
  b: number;
}

function hashToken(state: SignatureHasher, tag: string, value: string): void {
  // Two independent 32-bit FNV-1a style lanes; tags/lengths delimit fields so
  // structured values of equal concatenated text do not collide.
  state.a = Math.imul(state.a ^ 0x9e, 0x01000193) >>> 0;
  state.b = Math.imul(state.b ^ 0x85, 0x5bd1e995) >>> 0;
  const length = value.length;
  state.a = (Math.imul(state.a ^ length, 0x01000193) ^ tag.charCodeAt(0)) >>> 0;
  state.b = (Math.imul(state.b ^ length, 0x5bd1e995) ^ tag.charCodeAt(0)) >>> 0;
  for (let index = 0; index < length; index += 1) {
    const code = value.charCodeAt(index);
    state.a = Math.imul(state.a ^ code, 0x01000193) >>> 0;
    state.b = Math.imul(state.b ^ code, 0x5bd1e995) >>> 0;
    // Rotate the second lane so equal character runs at different positions
    // still move both lanes.
    state.b = ((state.b << 13) | (state.b >>> 19)) >>> 0;
  }
}

function hashValue(state: SignatureHasher, value: unknown): void {
  if (value === null) {
    hashToken(state, "z", "");
    return;
  }
  switch (typeof value) {
    case "string":
      hashToken(state, "s", value);
      return;
    case "number":
      hashToken(state, "n", Object.is(value, -0) ? "-0" : String(value));
      return;
    case "bigint":
      hashToken(state, "i", value.toString());
      return;
    case "boolean":
      hashToken(state, "b", value ? "1" : "0");
      return;
    case "undefined":
      hashToken(state, "u", "");
      return;
    case "object": {
      if (Array.isArray(value)) {
        hashToken(state, "[", String(value.length));
        for (const item of value) hashValue(state, item);
        hashToken(state, "]", "");
        return;
      }
      const record = value as Record<string, unknown>;
      const keys = Object.keys(record);
      hashToken(state, "{", String(keys.length));
      for (const key of keys) {
        const nested = record[key];
        if (nested === undefined) continue;
        hashToken(state, "k", key);
        hashValue(state, nested);
      }
      hashToken(state, "}", "");
      return;
    }
    default:
      hashToken(state, "?", typeof value);
      return;
  }
}

function mappedEntrySignature(entry: SessionEventEntry): string {
  const cacheKey = entry as unknown as object;
  const cached = mappedEntrySignatures.get(cacheKey);
  if (cached !== undefined) return cached;
  const state: SignatureHasher = { a: 0x811c9dc5, b: 0x9747b28c };
  hashValue(state, entry);
  const signature = `${state.a.toString(36)}.${state.b.toString(36)}`;
  mappedEntrySignatures.set(cacheKey, signature);
  return signature;
}

function windowSignatures(entries: readonly SessionEventEntry[] | readonly unknown[]): string[] {
  return (entries as readonly SessionEventEntry[]).map((entry) => mappedEntrySignature(entry));
}

/** Whether a staged full window still hides entries older than the visible tail. */
function hasHeldOlderPrefix(
  pendingEntries: readonly SessionEventEntry[],
  visibleEntries: readonly SessionEventEntry[],
): boolean {
  if (pendingEntries.length === 0) return false;
  const firstVisibleSeq = visibleEntries[0]?.event.seq;
  if (firstVisibleSeq === undefined) return true;
  return pendingEntries.some((candidate) => candidate.event.seq < firstVisibleSeq);
}

/** Prepend older entries while keeping the visible conversation anchored. */
function anchoredPrepend(source: MutableEventWindow, added: readonly SessionEventEntry[], hasMore: boolean): void {
  if (typeof document === "undefined") {
    source.prepend(added, hasMore);
    return;
  }
  const scroller = document.querySelector<HTMLElement>("[data-conversation-scroll]");
  if (scroller === null) {
    source.prepend(added, hasMore);
    return;
  }
  // Anchor on a content node that is already visible: growing the DOM above the
  // viewport would otherwise push the reader's place down by the added height.
  const frame = scroller.getBoundingClientRect();
  const bubbles = [...scroller.querySelectorAll<HTMLElement>("[data-message-bubble]")];
  const anchor = bubbles.find((bubble) => {
    const rect = bubble.getBoundingClientRect();
    return rect.top >= frame.top && rect.bottom <= frame.bottom;
  });
  const anchorTop = anchor?.getBoundingClientRect().top;
  const anchorText = (anchor?.textContent ?? "").trim().slice(0, 60);
  source.prepend(added, hasMore);
  if (anchor === undefined || anchorTop === undefined || anchorText === "") return;

  // The stock assembler publishes the prepend over several animation frames and
  // may run its own scroll handling afterwards, so keep correcting the anchor
  // for a short window instead of a single measurement.
  const findAnchor = (): HTMLElement | null => {
    if (anchor.isConnected) return anchor;
    const candidates = [...scroller.querySelectorAll<HTMLElement>("[data-message-bubble]")];
    return candidates.find((bubble) => (bubble.textContent ?? "").trim().startsWith(anchorText)) ?? null;
  };
  let stable = 0;
  let attempts = 0;
  const correct = (): void => {
    attempts += 1;
    const current = findAnchor();
    if (current === null) {
      if (attempts > 40) clearInterval(timer);
      return;
    }
    const delta = current.getBoundingClientRect().top - anchorTop;
    if (Math.abs(delta) > 0.5) {
      scroller.scrollTop += delta;
      stable = 0;
    } else {
      stable += 1;
      if (stable >= 4) clearInterval(timer);
    }
    if (attempts > 40) clearInterval(timer);
  };
  correct();
  const timer = setInterval(correct, 60);
  setTimeout(() => clearInterval(timer), 2_000);
}

interface V2Entry {
  readonly id: string;
  readonly face: AwV2SessionFace;
  readonly eventSource: MutableEventWindow;
  readonly binding: SessionBinding;
  row: AwSessionRow | undefined;
  readonly ready: Promise<void>;
  readonly references: Map<string, number>;
  controller: SessionSyncController | null;
  controllerUnsub: (() => void) | null;
  openPromise: Promise<SessionSyncController> | null;
  lastWindowSignature: string;
  lastWindowSignatures: string[] | null;
  lastWindowHasMore: boolean;
  /** Occupied when unretained: release the controller once it goes idle. */
  closeWhenIdle: boolean;
  /**
   * `noticeId:revision` keys already forwarded to the UI. The value identity is
   * kept so a notice that leaves `pendingApprovals` can be reported with the
   * revision that was actually shown.
   */
  readonly forwardedNotices: Map<string, AwForwardedNoticeClosed>;
  readTimer: ReturnType<typeof setTimeout> | null;
  pendingReadSeq: number;
  lastReadSeq: number;
  lastVm: SessionViewModel | null;
}

interface AwSessionSearchItem {
  readonly sessionId: string;
  readonly snippet?: string;
}

interface AwSessionSearchValue {
  readonly items: AwSessionSearchItem[];
  readonly hasMore: boolean;
}

/* -------------------------------------------------------------------------- */
/* Session face                                                               */
/* -------------------------------------------------------------------------- */

/**
 * One session's DSH face: snapshot store, local submission echoes, prompt /
 * cancel / selection / queue verbs. It is bound to a real WTP session id once
 * a draft materialises; before that `targetId` stays null.
 */
class AwV2SessionFace implements SessionFace {
  readonly sessionId: string;
  readonly projections: { faceOf(key: string): ObservableSnapshot<unknown> };
  private readonly store: SnapshotStore<SessionSnapshot>;
  private readonly projectionFaces = new Map<string, ObservableSnapshot<unknown>>();
  /** Host-style inbox projection consumed by the stock QueueDock. */
  private readonly inbox = new SnapshotStore<Record<string, unknown>>({ "next-turn": [], "next-step": [] });
  /** Durable inbox rows currently queued for the next turn. */
  private queuedInboxCount = 0;
  /** True while a deferred Load-earlier page must publish on consumeOlder(). */
  private deferOlder = false;
  /** Prepared older page held until the Chat view asks to consume it. */
  private pendingOlder: { window: DshSessionEventWindow; signatures: string[] } | null = null;
  /** Incremented by every Load-earlier request; stale completions are ignored. */
  private olderGeneration = 0;
  /** In-flight Load-earlier completion shared by concurrent callers. */
  private olderPromise: Promise<void> | null = null;
  /** One-time warning latch for a very large explicitly-loaded history. */
  private warnedLargeWindow = false;
  private readonly submissions = new Map<string, SubmissionEntry>();
  private serverId: string | null;
  private materializeAbort: AbortController | null = null;
  /** A prompt was written and is waiting for the Host to admit it. */
  private pendingSend = false;
  /** A draft is materialising: the create command is in flight and no Host turn
   * exists yet. This is *not* the running state; exposing it as running made the
   * stock composer paint its Stop control and its submit spinner at once. */
  private materializing = false;
  /** The Host turn is paused on an input prompt (question/approval) that only a
   * DSH client can answer; the composer shows a reminder while this is true. */
  private awaitingInput = false;
  /** The Host accepted the prompt; only then may a send look like a running
   * turn. Exposing `running` while the prompt is still being admitted made the
   * stock composer paint its Stop control and its sending spinner together. */
  private admittedSend = false;

  /** Incremented by cancel(); a prompt that was in flight before a stop must not
   * re-arm the running/pending state after the stop settled. */
  private stopEpoch = 0;
  private catalogRevision = "";
  /** Host/Harness of this session, captured from the REST row for catalog lookups. */
  private hostId = "";
  private harnessId = "";
  /** `model|effort|permission` signature of the last row applied. */
  private rowSelectionSignature = "";
  private supportsSteer = false;
  constructor(
    private readonly client: AwClient,
    private readonly v2: AwV2Client,
    sessionId: string,
    private readonly eventSource: MutableEventWindow,
    row: AwSessionRow | undefined,
    draft: DraftSession | undefined,
    /** Open/reuse the service-owned controller for this entry. */
    private readonly controllerFor: () => Promise<SessionSyncController>,
    /** Materialise a draft into a real session id (service owns the command). */
    private readonly materializeDraft:
      | ((text: string, requestId: string, attachmentIds: readonly string[], signal?: AbortSignal) => Promise<string>)
      | undefined,
    /** Refresh the REST catalog after a command settles (unread/runtime). */
    private readonly onCatalogChange?: () => void,
    /** Publish one prepared older page (service owns window signatures). */
    private readonly consumeOlderFor: () => boolean = () => false,
    /** Settle one successful older-page request (service owns the window). */
    private readonly finishOlderFor: (defer: boolean, hasMore: boolean) => void = () => undefined,
  ) {
    this.sessionId = sessionId;
    this.serverId = draft !== undefined ? (draft.realId ?? null) : sessionId;
    this.supportsSteer = row?.capabilities?.steer === true;
    this.catalogRevision = row?.catalogRevision ?? "";
    this.hostId = row?.hostId ?? "";
    this.harnessId = row?.harnessId ?? "";
    this.rowSelectionSignature = row === undefined ? "" : rowSelectionSignatureOf(row);
    this.store = new SnapshotStore<SessionSnapshot>({
      sessionId,
      pendingSubmissions: [],
      running: row?.running ?? false,
      subagent: null,
      removed: false,
      openState: "cold",
      openError: null,
      hasMore: false,
      historyWasPartial: false,
      loadingOlder: false,
      historyLoadStatus: "idle",
      promptError: null,
      blank: this.serverId === null,
      lastAgentError: null,
      promptAttempted: false,
      awaitingFirstTurn: false,
      steeringAvailable: row?.capabilities?.steer === true,
      model: row?.model ?? "",
      reasoningEffort: row?.reasoningEffort ?? "",
      permissionMode: row?.permissionMode ?? "",
      selectionAvailable: row?.capabilities?.selection === true,
    });
    this.projections = {
      faceOf: (key: string): ObservableSnapshot<unknown> => {
        if (key === "inbox") return this.inbox;
        let store = this.projectionFaces.get(key);
        if (store === undefined) {
          store = new SnapshotStore<unknown>(undefined);
          this.projectionFaces.set(key, store);
        }
        return store;
      },
    };
  }

  /* ------------------------------ observables ---------------------------- */

  getSnapshot(): SessionSnapshot {
    return this.store.getSnapshot();
  }

  subscribe(listener: () => void): () => void {
    return this.store.subscribe(listener);
  }

  get targetId(): string | null {
    return this.serverId;
  }

  isBlank(): boolean {
    return this.serverId === null;
  }

  retarget(realId: string): void {
    this.serverId = realId;
    this.update({ blank: false });
  }

  /** Queued/background work depth used by the memory-hygiene release guard. */
  get queuedInboxDepth(): number {
    return this.queuedInboxCount;
  }

  /**
   * Drop the retained DSH-shaped event window of an unretained, idle session so
   * a large Load-earlier history does not leak after the user switches away.
   * The face snapshot (running/queued/unread projections) is kept; the next open
   * re-opens the sync controller and replaces this empty window with a cold
   * snapshot, so the conversation shows loading and then a coherent window.
   */
  releaseMappedWindow(): void {
    this.olderGeneration += 1;
    this.olderPromise = null;
    this.deferOlder = false;
    this.pendingOlder = null;
    this.update({ hasMore: false, loadingOlder: false, historyLoadStatus: "idle" });
  }

  /** A deferred load is in flight or its prepared page awaits consumeOlder(). */
  isHoldingOlder(): boolean {
    return this.deferOlder || this.getSnapshot().historyLoadStatus === "pendingConsumption";
  }

  /** Remember the latest prepared full window while older entries are held. */
  stagePendingOlder(window: DshSessionEventWindow, signatures: string[]): void {
    this.pendingOlder = { window, signatures };
  }

  peekPendingOlder(): { window: DshSessionEventWindow; signatures: string[] } | null {
    return this.pendingOlder;
  }

  takePendingOlder(): { window: DshSessionEventWindow; signatures: string[] } | null {
    const pending = this.pendingOlder;
    this.pendingOlder = null;
    return pending;
  }

  /** Finish a deferred load that actually holds older entries for consumption. */
  markOlderPendingConsumption(): void {
    this.deferOlder = false;
    this.update({ loadingOlder: false, historyLoadStatus: "pendingConsumption" });
  }

  /** Drop the held-page state after a load with no older page to publish. */
  clearOlderHeld(): void {
    this.deferOlder = false;
    this.pendingOlder = null;
  }

  finishOlderConsume(hasMore?: boolean): void {
    this.deferOlder = false;
    this.pendingOlder = null;
    this.update({
      loadingOlder: false,
      historyLoadStatus: "idle",
      ...(hasMore === undefined ? {} : { hasMore, historyWasPartial: this.getSnapshot().historyWasPartial || hasMore }),
    });
  }

  /** Record one published event-window hasMore value (kept in sync with the window). */
  noteWindowPublished(hasMore: boolean): void {
    this.update({
      hasMore,
      historyWasPartial: this.getSnapshot().historyWasPartial || hasMore,
    });
  }

  beginOlderLoad(defer: boolean): number {
    this.olderGeneration += 1;
    this.deferOlder = defer;
    this.pendingOlder = null;
    this.update({ loadingOlder: true, historyLoadStatus: "loading" });
    return this.olderGeneration;
  }

  isCurrentOlderLoad(generation: number): boolean {
    return generation === this.olderGeneration;
  }

  markOlderError(_error: unknown): void {
    this.deferOlder = false;
    this.pendingOlder = null;
    this.update({ loadingOlder: false, historyLoadStatus: "error" });
  }

  private update(changes: Partial<SessionSnapshot>): void {
    const current = this.store.getSnapshot();
    const next: SessionSnapshot = { ...current, ...changes };
    if (sameSnapshot(current, next)) return;
    this.store.publish(next);
  }

  /* --------------------------- service callbacks ------------------------- */

  markLoading(): void {
    this.update({ openState: "loading" });
  }

  markOpen(hasMore: boolean): void {
    this.update({
      openState: "open",
      openError: null,
      hasMore,
      historyWasPartial: this.getSnapshot().historyWasPartial || hasMore,
    });
  }

  markOpenError(error: unknown): void {
    this.update({ openState: "error", openError: remoteFailure(error) });
  }

  /** Surface a controller-level failure that is not an open failure. */
  surfaceError(error: unknown): void {
    this.update({ lastAgentError: remoteFailure(error).message });
  }

  applyRow(row: AwSessionRow): void {
    this.supportsSteer = row.capabilities?.steer === true;
    this.hostId = row.hostId ?? this.hostId;
    this.harnessId = row.harnessId ?? this.harnessId;
    // A stale REST row is re-applied on every list refresh (for example after
    // the read cursor advances). Only adopt its selection when the row itself
    // changed, so a freshly applied local selection is not rolled back by a
    // snapshot taken before the Host confirmed it.
    const signature = rowSelectionSignatureOf(row);
    const selectionChanged = signature !== this.rowSelectionSignature;
    this.rowSelectionSignature = signature;
    // REST `running` is a polled view of the Host runtime and can lag the event
    // stream by one poll: a frame/event that already settled the turn would be
    // undone by a stale `running=true` row and the composer stays in Stop. Once
    // the session window is open the fold + runtime frames are authoritative, so
    // only adopt the catalog flag for a not-yet-opened session.
    const snapshot = this.getSnapshot();
    this.update({
      // While a draft materialises, the polled row for the just-created session
      // can already say running; adopting it would arm the composer's Stop
      // control before its sending state settles. Once the window is open the
      // folded events are authoritative again.
      running:
        this.pendingSend ||
        (snapshot.openState === "open" ? snapshot.running : this.materializing ? false : row.running),
      steeringAvailable: this.supportsSteer,
      ...(selectionChanged && row.model !== undefined ? { model: row.model } : {}),
      ...(selectionChanged && row.reasoningEffort !== undefined
        ? { reasoningEffort: row.reasoningEffort }
        : {}),
      ...(selectionChanged && row.permissionMode !== undefined
        ? { permissionMode: row.permissionMode }
        : {}),
      selectionAvailable: row.capabilities?.selection === true,
    });
    this.catalogRevision = row.catalogRevision ?? this.catalogRevision;
  }

  /**
   * Project one folded ViewModel into the face: runtime/running, metadata,
   * optimistic-echo retirement, queue inbox and pending approvals are all
   * derived from durable events (never from text matching).
   */
  applyViewModel(vm: SessionViewModel): void {
    const runtime = vm.runtime.state;
    const runtimeActive = ACTIVE_RUNTIME_STATES.has(runtime);
    // The open durable Turn is authoritative activity: a runtime frame that was
    // lost across a reconnect must not hide the running clock mid-turn.
    const durableActive = vm.turns.some((turn) => turn.status === "running");
    const durableIds = new Set<string>();
    const durableMessages = new Map<string, SessionMessage>();
    let userMessages = 0;
    for (const turn of vm.turns) {
      for (const message of turn.messages) {
        if (message.role !== "user") continue;
        userMessages += 1;
        if (message.clientMessageId !== "") {
          durableIds.add(message.clientMessageId);
          durableMessages.set(message.clientMessageId, message);
        }
        if (message.rpcId !== "") {
          durableIds.add(message.rpcId);
          durableMessages.set(message.rpcId, message);
        }
      }
    }
    if (runtime !== "unknown" && (runtimeActive || userMessages > 0)) {
      this.pendingSend = false;
      this.admittedSend = false;
    }
    this.noteAwaitingInput(runtime, userMessages > 0, vm);
    const awaitingFirstTurn = this.getSnapshot().awaitingFirstTurn && userMessages === 0;
    const latestTurn = vm.turns[vm.turns.length - 1];
    const latestUserTs =
      latestTurn !== undefined && latestTurn.userMessages.length > 0
        ? latestTurn.userMessages[latestTurn.userMessages.length - 1]!.tsUnixMs
        : 0;
    const latestTurnUsers = latestTurn?.userMessages ?? [];
    const latestUserTexts = new Set(
      latestTurnUsers.map((message) => message.text.trim()).filter((text) => text !== ""),
    );
    const findLatestUserMessage = (text: string): SessionMessage | undefined => {
      for (let index = latestTurnUsers.length - 1; index >= 0; index -= 1) {
        const candidate = latestTurnUsers[index]!;
        if (candidate.text.trim() === text) return candidate;
      }
      return latestTurnUsers[latestTurnUsers.length - 1];
    };
    // A queued placeholder and its durable queue row share the client item id,
    // and the stock QueueDock already hides the placeholder while the row is
    // visible. Keep the placeholder until the durable user message lands: the
    // queue row leaves the inbox as soon as the item is dispatched, and a Host
    // (DSH Web) that is still finishing its previous turn can hold that prompt
    // natively for minutes. Retiring on the row's arrival made the message
    // invisible for exactly that wait.
    const queueItems = vm.queue?.items ?? [];
    const queueCause = vm.queue?.cause ?? "";
    const queuedClientIds = new Set(
      queueItems.map((item) => item.clientItemId).filter((id) => id !== ""),
    );
    let retired = false;
    const retirements: Array<{
      callback: ((retirement: PendingSubmissionRetirement) => void) | undefined;
      retirement: PendingSubmissionRetirement;
    }> = [];
    const retire = (submission: SubmissionEntry, retirement: PendingSubmissionRetirement): void => {
      retirements.push({ callback: submission.onRetire, retirement });
    };
    for (const [requestId, submission] of [...this.submissions]) {
      if (queuedClientIds.has(requestId)) {
        submission.queueSeen = true;
        submission.queueDispatched = false;
      } else if (submission.queueSeen) {
        if (!submission.queueDispatched) {
          if (queueCause === "steer") {
            // A successful steer is consumed by the active turn; there is no
            // separate next-turn user message to wait for. Retire the local
            // placeholder as soon as the row leaves the mailbox for steering.
            this.submissions.delete(requestId);
            retired = true;
            retire(submission, { reason: "observed", attachments: [] });
            continue;
          }
          if (queueCause === "dispatch") {
            // The row left the inbox for delivery; the pending placeholder now
            // carries the "sending" state until the durable user message
            // arrives.
            submission.queueDispatched = true;
          } else {
            // Removed, abandoned or otherwise cancelled before delivery.
            this.submissions.delete(requestId);
            retired = true;
            retire(submission, { reason: "failed" });
            continue;
          }
        }
      }
      const matched = durableIds.has(requestId);
      // A durable user message for this send can arrive with a different id
      // shape than the local requestId. Retire the optimistic transcript bubble
      // as soon as a fresh durable user message exists, otherwise the stock
      // composer keeps rendering it after the assistant's streaming output and
      // the reply looks like it is before the user's message.
      // Match the durable user message to THIS send by text first, then by a
      // narrow clock window. A wide time window (or simply "any user message
      // exists") could retire a new optimistic bubble because of a previous
      // turn, making the just-sent input disappear while the assistant streams.
      const freshText = latestUserTexts.has(submission.pending.text.trim());
      const freshTime = latestUserTs >= submission.pending.time - 2_000;
      const freshlyDurable = latestTurn !== undefined && latestTurn.userMessages.length > 0 && (freshText || freshTime);
      const queuedPlaceholder = submission.pending.placement === "queued";
      if (
        matched ||
        (!queuedPlaceholder && freshlyDurable) ||
        (freshText && (queuedPlaceholder || submission.retireOnFirstUserMessage))
      ) {
        this.submissions.delete(requestId);
        retired = true;
        const observedMessage =
          (matched ? durableMessages.get(requestId) : undefined) ??
          findLatestUserMessage(submission.pending.text.trim());
        retire(submission, {
          reason: "observed",
          attachments: observedMessage === undefined ? [] : attachmentRefsOfMessage(observedMessage),
        });
      }
    }
    if (retired) this.publishSubmissions();
    for (const { callback, retirement } of retirements) callback?.(retirement);
    this.update({
      running: runtimeActive || durableActive || (this.pendingSend && this.admittedSend),
      awaitingFirstTurn,
      ...(vm.meta.model !== "" ? { model: vm.meta.model } : {}),
      ...(vm.meta.reasoningEffort !== "" ? { reasoningEffort: vm.meta.reasoningEffort } : {}),
      ...(vm.meta.permissionMode !== "" ? { permissionMode: vm.meta.permissionMode } : {}),
    });
    this.publishSubmissions();
    this.publishInboxFromViewModel(vm);
  }

  /**
   * Surface a Host turn that is paused on an input prompt. The stock composer
   * can only show its running state, so a turn waiting for a question answer
   * otherwise looks like an endless "thinking". The turn itself keeps running
   * server-side; an answerable DSH question is rendered by the AW question
   * sheet, so the reminder toast is only a fallback for prompts the fused
   * client cannot show a sheet for (unparseable payload, or an approval owned
   * by another DSH client).
   */
  private noteAwaitingInput(runtime: string, hasUserMessages: boolean, vm: SessionViewModel): void {
    const waiting = hasUserMessages && (runtime === "waiting_input" || runtime === "waiting_approval");
    const reminder = waiting && !this.hasAnswerableQuestionNotice(vm);
    if (reminder !== this.awaitingInput) {
      this.awaitingInput = reminder;
      if (reminder) {
        this.update({
          promptError: {
            op: "send",
            error: remoteFailure(
              new Error(
                t(
                  "会话正在等待你的确认：请在 DSH Web 打开本会话选择答案，或直接发送文字说明。",
                  "This session is waiting for your confirmation. Open it in DSH Web to choose an answer, or send a text message explaining your reply.",
                ),
              ),
              "waiting_input",
            ),
          },
        });
        return;
      }
    }
    if (!reminder && this.getSnapshot().promptError?.error.code === "waiting_input") this.update({ promptError: null });
  }

  /**
   * @param vm - folded session view model.
   * @returns whether `pendingApprovals` holds a question the AW sheet renders.
   */
  private hasAnswerableQuestionNotice(vm: SessionViewModel): boolean {
    return vm.pendingApprovals.some((notice) => {
      if (notice.kind.trim().toLowerCase() !== "question") return false;
      return hasAnswerableQuestions(parseNoticeDetails(notice.detailsJson));
    });
  }

  private publishInboxFromViewModel(vm: SessionViewModel): void {
    const items = vm.queue?.items ?? [];
    const nextTurn = items
      .filter((item) => item.state === "queued" || item.state === "failed")
      .map((item) => ({
        id: item.itemId,
        placement: "queued",
        state: item.state,
        revision: item.revision,
        clientItemId: item.clientItemId,
        ...(item.lastErrorJson !== ""
          ? { lastError: queueInboxLastError(item.lastErrorJson) }
          : {}),
        source: { kind: "user", rpcId: item.clientItemId },
        content: contentFromJson(item.contentJson),
      }));
    this.queuedInboxCount = nextTurn.length;
    this.inbox.publish({ "next-turn": nextTurn, "next-step": [] });
  }

  /* ------------------------------- ISession ------------------------------ */

  beginSubmission(input: BeginSubmissionInput): SubmissionHandle {
    const requestId = randomId();
    const pending: PendingSubmission = {
      requestId,
      placement:
        input.mode === "steer"
          ? "steering"
          : this.getSnapshot().running || this.queuedInboxCount > 0
            ? "queued"
            : "transcript",
      time: Date.now(),
      text: input.text,
      attachments: input.attachments ? [...input.attachments] : [],
    };
    this.submissions.set(requestId, {
      pending,
      ...(input.onAccept ? { onAccept: input.onAccept } : {}),
      ...(input.onRetire ? { onRetire: input.onRetire } : {}),
      retireOnFirstUserMessage: false,
      queueSeen: false,
      queueDispatched: false,
    });
    this.publishSubmissions();
    return {
      requestId,
      abandon: () => {
        const entry = this.submissions.get(requestId);
        if (entry === undefined) return;
        this.submissions.delete(requestId);
        this.publishSubmissions();
        entry.onRetire?.({ reason: "failed" });
      },
    };
  }

  async prompt(
    content: readonly PromptContentPart[],
    mode: "queue" | "steer",
    signal?: AbortSignal,
    requestId?: string,
  ): Promise<RemoteResult<{ accepted: true }>> {
    const text = promptText(content);
    const attachments = attachmentIdsFromPrompt(content);
    if (attachments.unsupported) {
      const error = remoteFailure(
        new Error(t(ATTACHMENT_UNSUPPORTED_MESSAGE[0], ATTACHMENT_UNSUPPORTED_MESSAGE[1])),
        "unsupported_capability",
      );
      this.update({ promptError: { op: "send", error } });
      return { ok: false, error };
    }
    if (text === "") {
      const error = remoteFailure(new Error(t("消息内容为空。", "The message is empty.")), "gateway/bad-request");
      this.update({ promptError: { op: "send", error } });
      return { ok: false, error };
    }
    if (signal?.aborted === true) {
      const error = remoteFailure(new Error(t("发送已取消。", "Sending was cancelled.")), "gateway/bad-request");
      this.update({ promptError: { op: "send", error } });
      return { ok: false, error };
    }
    const submissionId = requestId ?? randomId();
    const epoch = this.stopEpoch;
    this.update({ promptAttempted: true, promptError: null });

    // First prompt of a draft: the create command carries the text, so there is
    // no second send (and no way to lose half of the message).
    if (this.serverId === null) {
      const materialize = this.materializeDraft;
      if (materialize === undefined) {
        return failed(
          new Error(t("会话尚未创建，发送接口不可用。", "The session has not been created yet, so sending is unavailable.")),
        );
      }
      const submitted = this.submissions.get(submissionId);
      if (submitted !== undefined) submitted.retireOnFirstUserMessage = true;
      this.materializeAbort = new AbortController();
      // No Host turn exists yet, so running stays false and the composer's own
      // sending state is the only busy affordance. The submission is accepted as
      // soon as the create command admits the message (materializeDraft), which
      // settles that sending state before the turn events can arm `running`.
      this.materializing = true;
      this.update({ awaitingFirstTurn: true });
      try {
        const realId = await materialize(text, submissionId, attachments.ids, this.materializeAbort.signal);
        this.serverId = realId;
        if (this.stopEpoch !== epoch) {
          this.materializing = false;
          this.pendingSend = false;
          this.retireSubmission(submissionId);
          this.update({ running: false, awaitingFirstTurn: false });
          return failed(new Error(t("发送已取消。", "Sending was cancelled.")), "gateway/bad-request");
        }
        this.acceptSubmission(submissionId);
        return accepted();
      } catch (error) {
        const failure = remoteFailure(error);
        this.materializing = false;
        this.pendingSend = false;
        this.retireSubmission(submissionId);
        this.update({ running: false, awaitingFirstTurn: false, promptError: { op: "send", error: failure } });
        return { ok: false, error: failure };
      } finally {
        this.materializing = false;
        this.materializeAbort = null;
      }
    }

    const current = this.getSnapshot();
    // The composer's busy-Enter preference is AW-owned and can change after
    // the stock 0.3 InputBar rendered its submit mode. Resolve the effective
    // mode once, before the durable-queue branch, so a steer choice is never
    // misrouted into the queue.
    let effectiveMode = mode;
    if (current.running) {
      const preferred = readBusyEnter();
      effectiveMode = preferred === "steer" && current.steeringAvailable ? "steer" : "queue";
    }
    // A queue-mode send while the Session is running belongs in the durable
    // Server queue, not in a second session.send (which the Connector rejects as
    // session_busy and the message vanishes). The Server queue event then feeds
    // the stock QueueDock.
    if (effectiveMode === "queue" && (current.running || this.queuedInboxCount > 0) && this.serverId !== null &&
        this.client.supports("queue.v2") && typeof this.client.queueAdd === "function") {
      const queueContent: Array<{ type: string; text?: string; assetId?: string; mime?: string; name?: string }> = [];
      for (const part of content) {
        const type = asString(part.type);
        if (type === "text") {
          const value = asString(part.text);
          if (value !== "") queueContent.push({ type: "text", text: value });
          continue;
        }
        if (type === "image" || type === "file") {
          const attachment = promptAttachmentFromPart(part);
          if (attachment === undefined) continue;
          queueContent.push({
            type,
            assetId: attachment.assetId,
            ...(attachment.mime !== "" ? { mime: attachment.mime } : {}),
            ...(attachment.name !== "" ? { name: attachment.name } : {}),
          });
        }
      }
      try {
        await this.client.queueAdd.call(this.client, this.serverId, {
          clientItemId: submissionId,
          content: queueContent.length > 0 ? queueContent : [{ type: "text", text }],
        });
        // Keep the placeholder until the durable queue row (or the dispatched
        // user message) retires it: the composer queue dock then shows
        // "sending" without a gap before the Host mailbox row arrives.
        this.update({ promptError: null, running: current.running });
        return accepted();
      } catch (error) {
        const failure = remoteFailure(error);
        if (failure.code !== "host_queue_disabled") {
          this.retireSubmission(submissionId);
          this.update({ promptError: { op: "send", error: queueFailureForToast(failure) } });
          return { ok: false, error: failure };
        }
        // The Server advertises queue.v2 but was deployed with the durable
        // queue disabled; fall through to the harness-native queue path instead
        // of dropping the message.
      }
    }
    const commandId = commandIdForSubmission(submissionId);
    this.pendingSend = true;
    this.admittedSend = false;
    // The composer's own sending state is the only busy affordance until the
    // Host admits the prompt; arming `running` now painted Stop + spinner.
    this.update({ awaitingFirstTurn: true });
    this.publishSubmissions();
    let controller: SessionSyncController;
    try {
      controller = await this.controllerFor();
      if (this.stopEpoch !== epoch) {
        // The user stopped while the command was being prepared; do not arm the
        // running state again (this used to leave the composer stuck in Stop).
        this.pendingSend = false;
        this.admittedSend = false;
        this.retireSubmission(submissionId);
        this.update({ running: false, awaitingFirstTurn: false });
        return failed(new Error(t("发送已取消。", "Sending was cancelled.")), "gateway/bad-request");
      }
    } catch (error) {
      this.pendingSend = false;
      this.retireSubmission(submissionId);
      const failure = remoteFailure(error);
      // A release while switching sessions is not a send failure.
      if (isSessionResetFailure(failure)) {
        this.update({ running: false, awaitingFirstTurn: false });
        return { ok: false, error: failure };
      }
      this.update({ running: false, awaitingFirstTurn: false, promptError: { op: "send", error: failure } });
      return { ok: false, error: failure };
    }
    // The controller outbox retries with this exact command id; acceptance is
    // observed on the shared connection so `prompt()` can resolve as soon as
    // the Host admits the message instead of blocking for the whole turn.
    const terminal = controller.sendMessage({
      text,
      mode: effectiveMode,
      clientMessageId: submissionId,
      commandId,
      attachmentIds: attachments.ids,
      optimistic: false,
    });
    terminal.catch(() => undefined);
    try {
      await this.v2.observeCommand(commandId);
    } catch (error) {
      this.pendingSend = false;
      this.admittedSend = false;
      this.retireSubmission(submissionId);
      const failure = remoteFailure(error);
      if (isSessionResetFailure(failure)) {
        // Switching sessions released the controller while the command was
        // being observed; the Server still owns the command.
        this.update({ running: false, awaitingFirstTurn: false });
        return { ok: false, error: failure };
      }
      this.update({ running: false, awaitingFirstTurn: false, promptError: { op: "send", error: failure } });
      return { ok: false, error: failure };
    }
    this.acceptSubmission(submissionId);
    // Command results change the catalog row (runtime/unread); refresh it the
    // same way the deleted v1 command path did.
    this.onCatalogChange?.();
    // A late terminal failure (after acceptance) is surfaced on the face; the
    // turn itself is observed through the runtime event stream.
    terminal.then(
      (result) => {
        this.pendingSend = false;
        this.admittedSend = false;
        this.update({ running: ACTIVE_RUNTIME_STATES.has(result.state) });
      },
      (error: unknown) => {
        this.pendingSend = false;
        this.admittedSend = false;
        const failure = remoteFailure(error);
        if (isSessionResetFailure(failure)) {
          this.update({ running: false });
          return;
        }
        this.update({ promptError: { op: "send", error: failure }, running: false });
      },
    );
    return accepted();
  }

  async cancel(): Promise<RemoteResult<{ accepted: true }>> {
    this.stopEpoch += 1;
    try {
      if (this.serverId === null) {
        this.abortMaterialize();
        return accepted();
      }
      const controller = await this.controllerFor();
      const commandId = randomCommandId();
      const frame = create(CommandFrameSchema, {
        commandId,
        sessionId: this.serverId,
        command: { case: "interruptSession", value: create(InterruptSessionSchema, {}) },
      });
      const terminal = controller.sendCommand(frame, { timeoutMs: INTERRUPT_TIMEOUT_MS });
      terminal.catch(() => undefined);
      try {
        await this.v2.observeCommand(commandId, { timeoutMs: INTERRUPT_TIMEOUT_MS });
      } catch (error) {
        const failure = remoteFailure(error);
        this.update({ promptError: { op: "stop", error: failure } });
        return { ok: false, error: failure };
      }
      this.pendingSend = false;
      this.admittedSend = false;
      // A stopped turn may never echo its user message (the harness can abort
      // before publishing it), so retire local submissions here instead of
      // leaving the stock composer stuck in a pending state.
      for (const entry of this.submissions.values()) entry.onRetire?.({ reason: "failed" });
      this.submissions.clear();
      this.publishSubmissions();
      this.update({ running: false });
      this.onCatalogChange?.();
      return accepted();
    } catch (error) {
      const failure = remoteFailure(error);
      this.update({ promptError: { op: "stop", error: failure } });
      return { ok: false, error: failure };
    }
  }

  async loadOlder(options?: { deferConsumption?: boolean }): Promise<void> {
    if (this.serverId === null) return;
    const defer = options?.deferConsumption === true;
    const snapshot = this.getSnapshot();
    if (snapshot.historyLoadStatus === "pendingConsumption") {
      // A prepared page that is still awaiting consumption is not re-fetched.
      // `loadOlder()` without `deferConsumption` publishes it, matching the DSH
      // 0.3 contract; a deferring re-entry is a no-op.
      if (!defer) this.consumeOlderFor();
      return;
    }
    if (this.olderPromise !== null) {
      // Concurrent callers share the single in-flight page request. A
      // non-deferring caller consumes the page once it finishes.
      await this.olderPromise;
      if (!defer && this.getSnapshot().historyLoadStatus === "pendingConsumption") this.consumeOlderFor();
      return;
    }
    if (snapshot.loadingOlder) return;
    const run = this.runLoadOlder(defer);
    this.olderPromise = run;
    const clear = (): void => {
      if (this.olderPromise === run) this.olderPromise = null;
    };
    run.then(clear, clear);
    await run;
  }

  private async runLoadOlder(defer: boolean): Promise<void> {
    if (this.serverId === null) return;
    const generation = this.beginOlderLoad(defer);
    try {
      const controller = await this.controllerFor();
      if (!this.isCurrentOlderLoad(generation)) return;
      let result = await controller.loadOlder();
      if (!this.isCurrentOlderLoad(generation)) return;
      let totalLoaded = result.loaded;
      let pages = 1;
      if (result.loaded === 0 && result.hasOlder && !result.limitReached) {
        // The fetch/backfill refresh race can return an empty page while the
        // server still has older history. Retry once instead of no-oping.
        await delay(LOAD_OLDER_EMPTY_RETRY_MS);
        if (!this.isCurrentOlderLoad(generation)) return;
        result = await controller.loadOlder();
        if (!this.isCurrentOlderLoad(generation)) return;
        totalLoaded += result.loaded;
        pages += 1;
      }
      // A page may start mid-turn (streaming turns are far larger than the
      // 500-event fetch page), which renders an answer without its prompt. Keep
      // paging until the window's oldest event is a turn/start so one click adds
      // at least one complete turn; loadingOlder stays true for the whole loop.
      while (
        result.loaded > 0 &&
        result.hasOlder &&
        !result.limitReached &&
        pages < LOAD_OLDER_MAX_PAGES &&
        !this.oldestWindowStartsAtTurn(controller)
      ) {
        if (!this.isCurrentOlderLoad(generation)) return;
        result = await controller.loadOlder();
        if (!this.isCurrentOlderLoad(generation)) return;
        totalLoaded += result.loaded;
        pages += 1;
      }
      if (!this.isCurrentOlderLoad(generation)) return;
      const stats = controller.eventStore?.windowStats;
      if (stats !== undefined && stats.events >= LARGE_WINDOW_WARN_EVENTS && !this.warnedLargeWindow) {
        this.warnedLargeWindow = true;
        // Memory grows with the history the user explicitly loads (DSH-Web-like).
        // Surface it once so deployments can observe and optionally set
        // EventLogLimits.maxEarlierEvents as a byte/event ceiling.
        console.warn(
          `[aw-v2] session ${this.serverId ?? ""} retains ${stats.events} events ` +
            `(~${Math.round(stats.approxBytes / 1024)} KiB) after Load earlier; ` +
            "memory grows with explicitly loaded history (configure ClientCore EventLogLimits.maxEarlierEvents for a ceiling).",
        );
      }
      if (totalLoaded === 0 && result.hasOlder) {
        // No progress with history still claimed: DSH 0.3 reports this as a
        // history error so the Chat navigation stops auto-requesting pages.
        this.markOlderError(new Error("loadOlder made no progress."));
        return;
      }
      this.finishOlderFor(defer, result.hasOlder);
    } catch (error) {
      if (this.isCurrentOlderLoad(generation)) this.markOlderError(error);
    }
  }

  consumeOlder(): boolean {
    return this.consumeOlderFor();
  }

  /**
   * True when the retained window begins at a complete-turn boundary. Inspect
   * the controller's event store, not the mapped DSH entries: the DSH mapping
   * synthesizes a turn/start entry for any turn, including a window that starts
   * mid-turn, so the mapped entry can never tell us whether the real turn/start
   * event is retained.
   */
  private oldestWindowStartsAtTurn(controller: SessionSyncController): boolean {
    const oldest = controller.eventStore?.getWindow()[0];
    return oldest === undefined || oldest.type === "turn/start";
  }

  async loadThrough(seq: number): Promise<void> {
    let guard = 0;
    while (guard < 20) {
      const first = this.eventSource.getSnapshot().entries[0]?.event.seq ?? 0;
      if (first > 0 && first <= seq) return;
      if (!this.eventSource.getSnapshot().hasMore) return;
      const before = this.eventSource.getSnapshot().entries.length;
      await this.loadOlder();
      if (this.eventSource.getSnapshot().entries.length === before) return;
      guard += 1;
    }
  }

  selectionSnapshot(): { model: string; reasoningEffort: string; permissionMode: string; available: boolean } {
    const snapshot = this.getSnapshot();
    return {
      model: snapshot.model,
      reasoningEffort: snapshot.reasoningEffort,
      permissionMode: snapshot.permissionMode,
      available: snapshot.selectionAvailable,
    };
  }

  async setSelection(selection: {
    model?: string;
    reasoningEffort?: string;
    permissionMode?: string;
  }): Promise<RemoteResult<{ accepted: true }>> {
    const current = this.getSnapshot();
    const next = {
      model: selection.model ?? current.model,
      reasoningEffort: selection.reasoningEffort ?? current.reasoningEffort,
      permissionMode: selection.permissionMode ?? current.permissionMode,
    };
    if (this.serverId === null) {
      // Draft: the local snapshot carries the choice into `create_session`.
      this.update(next);
      return accepted();
    }
    if (!current.selectionAvailable) {
      return unsupported(
        t(
          "当前 Harness 不支持在线切换模型/推理强度。",
          "The current Harness does not support switching model or reasoning effort while the session is open.",
        ),
        "unsupported_capability",
      );
    }
    const previous = {
      model: current.model,
      reasoningEffort: current.reasoningEffort,
      permissionMode: current.permissionMode,
    };
    this.update(next);
    try {
      const controller = await this.controllerFor();
      const catalogRevision = await this.resolveCatalogRevision();
      const commandId = randomCommandId();
      const frame = create(CommandFrameSchema, {
        commandId,
        sessionId: this.serverId,
        command: {
          case: "updateSelection",
          value: create(UpdateSelectionSchema, {
            catalogRevision,
            selectionJson: JSON.stringify({
              ...(next.model !== "" ? { model: next.model } : {}),
              ...(next.reasoningEffort !== "" ? { reasoningEffort: next.reasoningEffort } : {}),
              ...(next.permissionMode !== "" ? { permissionMode: next.permissionMode } : {}),
            }),
          }),
        },
      });
      const result = await controller.sendCommand(frame, { timeoutMs: SELECTION_TIMEOUT_MS });
      if (result.state === "failed" || result.state === "expired") {
        this.update(previous);
        return failed(
          Object.assign(new Error(result.errorMessage || "selection was rejected"), {
            code: result.errorCode || "unsupported_capability",
          }),
        );
      }
      this.catalogRevision = catalogRevision;
      return accepted();
    } catch (error) {
      this.update(previous);
      return failed(error);
    }
  }

  async updateQueue(itemId: unknown, action: unknown): Promise<RemoteResult<{ accepted: true }>> {
    const target = this.serverId;
    if (target === null) return failed(new Error(t("会话尚未创建。", "The session has not been created yet.")), "session_not_found");
    const id = asString(itemId);
    const kind = asString(asRecord(action)?.kind);
    const list = this.client.queueList;
    if (typeof list !== "function") {
      return unsupported(
        t("当前服务端未声明 queue.v2，无法操作服务端队列。", "The server does not advertise queue.v2, so the server queue cannot be used."),
      );
    }
    try {
      const snapshot = await list.call(this.client, target);
      const item = snapshot.items.find((candidate) => candidate.id === id);
      if (item === undefined) {
        return failed(new Error(t("队列项不存在或已派发。", "The queued item does not exist or has already been dispatched.")), "gateway/bad-request");
      }
      if (kind === "remove") {
        if (typeof this.client.queueRemove !== "function") {
          return unsupported(t("队列删除接口不可用。", "The queue removal API is unavailable."));
        }
        await this.client.queueRemove.call(this.client, target, id, item.revision);
        if (item.clientItemId !== "") {
          const removed = this.submissions.get(item.clientItemId);
          if (removed !== undefined) {
            this.submissions.delete(item.clientItemId);
            this.publishSubmissions();
            removed.onRetire?.({ reason: "failed" });
          }
        }
        return accepted();
      }
      if (kind === "edit") {
        if (typeof this.client.queueEdit !== "function") {
          return unsupported(t("队列编辑接口不可用。", "The queue edit API is unavailable."));
        }
        const content = asRecord(action)?.content;
        const text = Array.isArray(content)
          ? content.map((part) => asString(asRecord(part)?.text)).join("").trim()
          : "";
        if (text === "") {
          return failed(new Error(t("队列消息不能为空。", "The queued message cannot be empty.")), "gateway/bad-request");
        }
        // The stock inline editor edits only the text. Keep the uploaded image
        // and file blocks attached to the queue row instead of rewriting the
        // message as text-only on save.
        const attachmentOf = (raw: unknown): AwQueueContentBlock | undefined => {
          const record = asRecord(raw);
          if (record === null) return undefined;
          const type = asString(record.type);
          if (type !== "image" && type !== "file") return undefined;
          const assetId =
            asString(record.assetId) ||
            asString(asRecord(record.attachment)?.attachmentId) ||
            asString(record.receiptId);
          if (assetId === "") return undefined;
          const mime = asString(record.mime) || asString(asRecord(record.attachment)?.mediaType);
          const name = asString(record.name) || asString(asRecord(record.attachment)?.name);
          return {
            type,
            assetId,
            ...(mime !== "" ? { mime } : {}),
            ...(name !== "" ? { name } : {}),
          };
        };
        const incomingAttachments = Array.isArray(content)
          ? content.map(attachmentOf).filter((part): part is AwQueueContentBlock => part !== undefined)
          : [];
        const existingAttachments = item.content
          .map(attachmentOf)
          .filter((part): part is AwQueueContentBlock => part !== undefined);
        const attachments = incomingAttachments.length > 0 ? incomingAttachments : existingAttachments;
        await this.client.queueEdit.call(this.client, target, id, {
          revision: item.revision,
          content: [{ type: "text", text }, ...attachments],
        });
        if (item.clientItemId !== "") {
          const entry = this.submissions.get(item.clientItemId);
          if (entry !== undefined && entry.pending.text !== text) {
            entry.pending = { ...entry.pending, text };
            this.publishSubmissions();
          }
        }
        return accepted();
      }
      if (kind === "retry") {
        if (typeof this.client.queueRetry !== "function") {
          return unsupported(t("队列重试接口不可用。", "The queue retry API is unavailable."));
        }
        await this.client.queueRetry.call(this.client, target, id, item.revision);
        return accepted();
      }
      if (kind === "steer") {
        if (this.getSnapshot().running) {
          if (!this.supportsSteer) {
            return failed(
              new Error(t("当前 Harness 不支持插话发送。", "The current Harness does not support steering sends.")),
              "session/steer-unavailable",
            );
          }
          if (typeof this.client.queueSteer !== "function") {
            return unsupported(t("队列插话接口不可用。", "The queue steer API is unavailable."));
          }
          try {
            await this.client.queueSteer.call(this.client, target, id, item.revision);
          } catch (error) {
            const steerFailure = remoteFailure(error);
            if (steerFailure.code === "session/not-running") {
              // The turn ended between the click and the request: the item is
              // still queued and the dispatcher will run it as the next turn,
              // so this is not a user-facing failure.
              await list.call(this.client, target).catch(() => undefined);
              return accepted();
            }
            throw error;
          }
          return accepted();
        }
        // Idle: the dispatcher will send it as the next turn; no steer needed.
        return accepted();
      }
      return failed(new Error(t("未知队列操作。", "Unknown queue action.")), "gateway/bad-request");
    } catch (error) {
      const failure = remoteFailure(error);
      if (failure.code === "queue_revision_conflict") {
        await this.client.queueList?.call(this.client, target).catch(() => undefined);
      }
      return { ok: false, error: failure };
    }
  }

  async readAttachment(attachment: unknown): Promise<RemoteResult<{ attachment: unknown; data: Uint8Array }>> {
    const record = asRecord(attachment);
    const assetId = asString(record?.attachmentId) || asString(record?.assetId) || asString(record?.receiptId);
    if (assetId === "") {
      return unsupported(
        t(ATTACHMENT_READ_UNSUPPORTED_MESSAGE[0], ATTACHMENT_READ_UNSUPPORTED_MESSAGE[1]),
        "gateway/bad-request",
      ) as Promise<
        RemoteResult<{ attachment: unknown; data: Uint8Array }>
      >;
    }
    const readAsset = this.client.readAsset;
    if (typeof readAsset !== "function") {
      return unsupported(t(ATTACHMENT_READ_UNSUPPORTED_MESSAGE[0], ATTACHMENT_READ_UNSUPPORTED_MESSAGE[1]));
    }
    try {
      const asset = await readAsset.call(this.client, assetId);
      return { ok: true, value: { attachment, data: asset.bytes } };
    } catch (error) {
      return { ok: false, error: remoteFailure(error) };
    }
  }

  rename(title: string): Promise<RemoteResult<{ title: string; seq: number }>> {
    void title;
    return unsupported(t("v2 暂不支持重命名会话。", "Renaming sessions is not supported by v2 yet."));
  }

  command(line: string): Promise<RemoteResult<{ matched: boolean }>> {
    void line;
    return unsupported(t("v2 暂不支持斜杠命令。", "Slash commands are not supported by v2 yet."));
  }

  /* ------------------------------- internals ----------------------------- */

  /** A create was rejected/cancelled: stop showing the in-flight Stop state. */
  abortMaterialize(): void {
    this.pendingSend = false;
    this.materializing = false;
    this.materializeAbort?.abort();
    this.materializeAbort = null;
    for (const entry of this.submissions.values()) entry.onRetire?.({ reason: "failed" });
    this.submissions.clear();
    this.publishSubmissions();
    this.update({ running: false, awaitingFirstTurn: false });
  }

  private retireSubmission(requestId: string): void {
    const entry = this.submissions.get(requestId);
    if (entry === undefined) return;
    this.submissions.delete(requestId);
    this.publishSubmissions();
    entry.onRetire?.({ reason: "failed" });
  }

  private acceptSubmission(requestId: string): void {
    const entry = this.submissions.get(requestId);
    if (entry?.onAccept === undefined) return;
    this.admittedSend = true;
    const accept = entry.onAccept;
    entry.onAccept = undefined;
    accept();
  }

  /**
   * Settle the composer's sending state once the Host has admitted the first
   * message of a draft. Called by the service as soon as the create command
   * returns, before the window opens: opening first lets observed turn events arm
   * `running` while the composer still thinks it is sending.
   */
  admitSubmission(requestId: string): void {
    this.acceptSubmission(requestId);
  }

  private publishSubmissions(): void {
    // Publish every in-flight submission with its placement. The stock chat
    // filters `queued` placeholders out of the transcript and renders them in
    // the composer's QueueDock instead (the same strip DSH Web shows above the
    // input). Hiding queued submissions here made a queue-mode send invisible
    // until the Host admitted it, and a send that raced the running flag looked
    // like a plain interjection in the transcript.
    this.update({
      pendingSubmissions: [...this.submissions.values()].map((entry) => entry.pending),
    });
  }

  private async resolveCatalogRevision(): Promise<string> {
    try {
      const hosts = (await this.client.hosts?.()) ?? [];
      // Use THIS session's host+harness catalog revision; another harness's
      // revision is a guaranteed catalog_revision_conflict on selection.update.
      for (const host of hosts) {
        if (this.hostId !== "" && host.id !== this.hostId) continue;
        for (const harness of host.harnesses) {
          if (this.harnessId !== "" && harness.id !== this.harnessId) continue;
          const revision = asRecord(harness.catalog)?.revision;
          if (typeof revision === "string" && revision !== "") return revision;
        }
      }
    } catch {
      // Fall back to the row projection when /hosts is unavailable.
    }
    return this.catalogRevision;
  }

}

/* -------------------------------------------------------------------------- */
/* Service                                                                    */
/* -------------------------------------------------------------------------- */

class AwV2Sessions implements AwSessionsService {
  readonly list = new ListStore();
  readonly searchResultLimit = 20;

  private readonly client: AwClient;
  private readonly v2: AwV2Client;
  private readonly readThrottleMs: number;
  private readonly scopeFactory: ((sessionId: string) => Record<string, unknown>) | undefined;
  private readonly onNotice: ((notice: AwForwardedNotice) => void) | undefined;
  private readonly onNoticeResolved: ((notice: AwForwardedNoticeClosed) => void) | undefined;
  private readonly entries = new Map<string, V2Entry>();
  private readonly drafts = new Map<string, DraftSession>();
  private readonly realToDraft = new Map<string, string>();
  private readonly references = new Map<string, Map<string, number>>();
  private readonly referenceFacets = new Map<string, Map<string, number>>();
  private readonly connectionCounts = new Map<string, number>();
  private readonly retainInfos = new Map<string, RetainInfoStore>();
  private readonly scopeIds = new WeakMap<object, string>();
  private readonly unsubscribeV2State: () => void;
  private readonly unsubscribeActiveSession: () => void;
  private readonly unsubscribeResumeHooks: () => void;
  private rows: AwSessionRow[] = [];
  private readonly searchCache = new Map<string, { expiresAt: number; value: AwSessionSearchValue }>();
  private disposed = false;

  constructor(client: AwClient, options: AwV2SessionsOptions = {}) {
    this.client = client;
    this.scopeFactory = options.scope;
    this.onNotice = options.onNotice;
    this.onNoticeResolved = options.onNoticeResolved;
    this.readThrottleMs = Math.max(0, options.readThrottleMs ?? DEFAULT_READ_THROTTLE_MS);
    this.v2 =
      options.v2Client ??
      (options.v2ClientFactory ?? ((inner: AwClient): AwV2Client => createAwV2Client(inner)))(client);
    // The v2 socket is the only realtime channel now that the v1 socket is
    // deleted: refresh the REST catalog whenever it (re)connects so rows
    // created by another device converge instead of going stale.
    this.unsubscribeV2State = this.v2.onState((state) => {
      if (state === "online") void this.refresh();
    });
    this.unsubscribeActiveSession = subscribeActiveSession(() => this.markActiveSessionRead());
    this.unsubscribeResumeHooks = this.installResumeHooks();
    void this.refresh();
  }

  /** Detach client subscriptions, timers and the v2 connection (teardown). */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    this.unsubscribeV2State();
    this.unsubscribeActiveSession();
    this.unsubscribeResumeHooks();
    for (const entry of this.entries.values()) {
      if (entry.readTimer !== null) clearTimeout(entry.readTimer);
      entry.readTimer = null;
      entry.controllerUnsub?.();
      entry.controllerUnsub = null;
      entry.controller = null;
    }
    this.entries.clear();
    this.searchCache.clear();
    this.v2.dispose();
  }

  /**
   * Refresh the REST catalog when the page resumes or comes back online so
   * sessions created elsewhere appear without a manual reload. Socket wake /
   * reconnect policy has a single owner in `aw-services.client.ts`
   * (`resume-policy`); this layer must not call `v2.wake` itself.
   */
  private installResumeHooks(): () => void {
    if (typeof document === "undefined" || typeof window === "undefined") return () => undefined;
    const onVisibility = (): void => {
      if (document.visibilityState !== "visible") return;
      void this.refresh();
    };
    const onActive = (event: Event): void => {
      if (event.type === "pageshow" && !(event as PageTransitionEvent).persisted) return;
      void this.refresh();
    };
    document.addEventListener("visibilitychange", onVisibility);
    window.addEventListener("pageshow", onActive);
    window.addEventListener("online", onActive);
    return () => {
      document.removeEventListener("visibilitychange", onVisibility);
      window.removeEventListener("pageshow", onActive);
      window.removeEventListener("online", onActive);
    };
  }

  /* ------------------------------- catalog ------------------------------- */

  async refresh(): Promise<void> {
    this.searchCache.clear();
    try {
      // REST rows derive harness capabilities (selection/steer/attachments) from
      // the host cache. A boot that lists sessions before /hosts resolves would
      // otherwise project every row with an empty capability map and hide the
      // model/permission control until a reconnect; warm the cache first.
      try {
        await this.client.hosts?.();
      } catch {
        // Host discovery failure must not block the catalog; rows stay usable
        // with the capabilities known at boot.
      }
      const rows = await (this.client.refreshSessions?.() ?? this.client.listSessions());
      this.applyRows(rows);
    } catch (error) {
      // Keep the last good snapshot; the boot error panel reads __AW_BOOT_ERRORS__.
      this.record("refresh", error);
    }
  }

  forgetDraft(realSessionId: string): void {
    for (const [draftId, draft] of this.drafts) {
      if (draft.realId !== realSessionId) continue;
      this.drafts.delete(draftId);
      this.realToDraft.delete(realSessionId);
      const entry = this.entries.get(draftId);
      if (entry !== undefined) {
        entry.controllerUnsub?.();
        entry.controllerUnsub = null;
        if (entry.face.targetId !== null) this.v2.closeSession(entry.face.targetId);
        entry.controller = null;
        this.entries.delete(draftId);
      }
      this.applyRows(this.rows);
      return;
    }
  }

  async refreshProjections(_sessionId: string): Promise<void> {
    // Unread/host/harness live on the REST list row; there is no separate
    // projection read until v2 projection frames land.
    return Promise.resolve();
  }

  /**
   * Search sessions through the Server search endpoint (`GET /api/v1/sessions
   * ?query=&limit=`), mapping rows to the stock SearchResults item shape
   * (`{ sessionId, snippet? }`). Empty queries never hit the network; aborted
   * requests resolve as an `aborted` failure without poisoning the cache; only
   * the first page is requested (no unbounded pagination).
   */
  async search(
    query: string,
    signal?: AbortSignal,
  ): Promise<RemoteResult<{ items: unknown[]; hasMore: boolean }>> {
    const term = query.trim();
    if (term === "") return { ok: true, value: { items: [], hasMore: false } };
    if (isAborted(signal)) return { ok: false, error: searchAbortFailure() };
    const cacheKey = `${this.searchResultLimit}:${term.toLowerCase()}`;
    const cached = this.searchCache.get(cacheKey);
    if (cached !== undefined) {
      if (cached.expiresAt > Date.now()) {
        return {
          ok: true,
          value: {
            items: cached.value.items.map((item) => ({ ...item })),
            hasMore: cached.value.hasMore,
          },
        };
      }
      this.searchCache.delete(cacheKey);
    }
    try {
      let value: AwSessionSearchValue;
      const searchSessions = this.client.searchSessions;
      if (typeof searchSessions === "function") {
        const page = await searchSessions.call(this.client, term, {
          limit: this.searchResultLimit,
          ...(signal !== undefined ? { signal } : {}),
        });
        if (isAborted(signal)) return { ok: false, error: searchAbortFailure() };
        value = {
          items: page.rows.map((row) => ({
            sessionId: row.id,
            ...(row.snippet !== undefined && row.snippet !== "" ? { snippet: row.snippet } : {}),
          })),
          hasMore: page.hasMore,
        };
      } else {
        value = await this.searchRowsLocally(term);
        if (isAborted(signal)) return { ok: false, error: searchAbortFailure() };
      }
      this.rememberSearch(cacheKey, value);
      return {
        ok: true,
        value: { items: value.items.map((item) => ({ ...item })), hasMore: value.hasMore },
      };
    } catch (error) {
      if (isAborted(signal) || isAbortLikeError(error)) {
        return { ok: false, error: searchAbortFailure() };
      }
      return { ok: false, error: remoteFailure(error, "gateway/internal") };
    }
  }

  /** Compatibility fallback for clients without the search endpoint. */
  private async searchRowsLocally(term: string): Promise<AwSessionSearchValue> {
    const rows = (await this.client.listSessions?.()) ?? [];
    const needle = term.toLowerCase();
    const matches = rows.filter(
      (row) =>
        row.archived !== true &&
        (row.title.toLowerCase().includes(needle) || row.cwd.toLowerCase().includes(needle)),
    );
    const limit = Math.max(1, this.searchResultLimit);
    const items = matches.slice(0, limit).map((row) => ({ sessionId: row.id }));
    return { items, hasMore: matches.length > items.length };
  }

  private rememberSearch(key: string, value: AwSessionSearchValue): void {
    if (this.searchCache.size >= SEARCH_CACHE_MAX_ENTRIES) {
      const oldest = this.searchCache.keys().next();
      if (oldest.done !== true) this.searchCache.delete(oldest.value);
    }
    this.searchCache.set(key, {
      expiresAt: Date.now() + SEARCH_CACHE_TTL_MS,
      value: { items: value.items.map((item) => ({ ...item })), hasMore: value.hasMore },
    });
  }

  async create(request?: { workspaceId?: string; cwd?: string; sessionId?: string; agentPreset?: string }): Promise<string> {
    const requested = request?.sessionId;
    if (requested !== undefined && isDraftId(requested) && this.drafts.has(requested)) {
      return requested;
    }
    const workspacePath =
      request?.workspaceId !== undefined && request.workspaceId.startsWith("aw:")
        ? request.workspaceId.slice("aw:".length)
        : undefined;
    const draft: DraftSession = {
      id: `${DRAFT_PREFIX}${randomId()}`,
      cwd: request?.cwd ?? workspacePath ?? "",
      createdAt: Date.now(),
    };
    this.drafts.set(draft.id, draft);
    while (this.drafts.size > MAX_DRAFTS) {
      const oldest = [...this.drafts.values()].sort((left, right) => left.createdAt - right.createdAt)[0];
      if (oldest === undefined || oldest.id === draft.id) break;
      this.drafts.delete(oldest.id);
      if (oldest.realId !== undefined) this.realToDraft.delete(oldest.realId);
    }
    this.applyRows(this.rows);
    return draft.id;
  }

  fork(request: SessionForkOptions): Promise<string> {
    // 0.3 callers inspect `SessionForkError` + `rpcError.code`; returning a
    // structured business failure keeps the workspace toast readable instead of
    // a generic TypeError/unhandled rejection.
    const rpcError = remoteFailure(
      new Error(t("AW 暂不支持 Fork 会话。", "Waystation does not support forking sessions yet.")),
      "session/fork-unavailable",
    );
    const error = Object.assign(new Error(`session fork failed: ${rpcError.code}: ${rpcError.message}`), {
      name: "SessionForkError",
      rpcError,
      sourceSessionId: typeof request?.sessionId === "string" ? request.sessionId : "",
    });
    return Promise.reject(error);
  }

  subagentAddress(_sessionId: string): undefined {
    return undefined;
  }

  /* ------------------------------ retention ------------------------------ */

  retain(target: unknown, options?: SessionReferenceOptions): SessionReference {
    const sessionId = resolveTarget(target);
    if (sessionId === "") throw new Error(t("retain() 需要一个会话 id。", "retain() requires a session id."));
    const signal = options?.signal;
    if (signal?.aborted === true) throw signal.reason ?? new Error("retain() aborted");
    const connection = options?.connection !== false;
    const facets = options?.facets ?? {};
    const entry = this.faceFor(sessionId, connection);
    const source = options?.source ?? "unknown";
    this.addReference(entry.id, source, facets, connection);
    let released = false;
    const ready = waitForReferenceReady(entry.ready, signal).then(() => entry.binding);
    // A consumer that only inspects `binding` must not get an unhandled
    // rejection when a signal-owning caller cancels its acquisition.
    void ready.catch(() => undefined);
    return {
      sessionId: entry.id,
      binding: entry.binding,
      ready,
      release: () => {
        if (released) return;
        released = true;
        this.removeReference(entry.id, source, facets, connection);
      },
    };
  }

  async using<T>(
    target: unknown,
    options: SessionReferenceOptions | undefined,
    operation: (reference: SessionReference) => T | Promise<T>,
  ): Promise<T> {
    const reference = this.retain(target, options);
    try {
      await reference.ready;
      return await operation(reference);
    } finally {
      reference.release();
    }
  }

  retainInfo(sessionId: string): ObservableSnapshot<SessionRetainInfo> {
    let store = this.retainInfos.get(sessionId);
    if (store === undefined) {
      store = new RetainInfoStore();
      this.retainInfos.set(sessionId, store);
    }
    return store;
  }

  binding(sessionId: string): SessionBinding | undefined {
    return this.entries.get(this.realToDraft.get(sessionId) ?? sessionId)?.binding;
  }

  scope(sessionId: string): Record<string, unknown> | undefined {
    return this.entries.get(this.realToDraft.get(sessionId) ?? sessionId)?.binding.ctx;
  }

  scopeForNotice(sessionId: string): Record<string, unknown> | undefined {
    const direct = this.scope(sessionId);
    if (direct !== undefined) return direct;
    const drafts = [...this.drafts.values()].filter((draft) => draft.realId === undefined).reverse();
    for (const draft of drafts) {
      const ctx = this.entries.get(draft.id)?.binding.ctx;
      if (ctx !== undefined) return ctx;
    }
    return undefined;
  }

  scopeOf(owner: unknown): string | undefined {
    if (owner === null || (typeof owner !== "object" && typeof owner !== "function")) return undefined;
    return this.scopeIds.get(owner as object);
  }

  sessionOf(owner: unknown): SessionFace | undefined {
    if (owner !== null && (typeof owner === "object" || typeof owner === "function")) {
      const scopedId = this.scopeIds.get(owner as object);
      if (scopedId !== undefined) {
        return this.entries.get(this.realToDraft.get(scopedId) ?? scopedId)?.face;
      }
    }
    const sessionId = resolveTarget(owner);
    if (sessionId === "") return undefined;
    return this.entries.get(this.realToDraft.get(sessionId) ?? sessionId)?.face;
  }

  selectionFor(sessionId: string): { model: string; reasoningEffort: string; permissionMode: string; available: boolean } | undefined {
    return this.entries.get(this.realToDraft.get(sessionId) ?? sessionId)?.face.selectionSnapshot();
  }

  /**
   * Real Host session id once a draft materialised via create_session; null for
   * a draft that has not been created yet. The composer keeps the stable draft
   * id as its route, so this is how UI decides "new session" vs "session".
   */
  sessionTargetId(sessionId: string): string | null {
    const entry = this.entries.get(this.realToDraft.get(sessionId) ?? sessionId);
    return entry === undefined ? null : entry.face.targetId;
  }

  async setSelection(
    sessionId: string,
    selection: { model?: string; reasoningEffort?: string; permissionMode?: string },
  ): Promise<RemoteResult<{ accepted: true }>> {
    const entry = this.entries.get(this.realToDraft.get(sessionId) ?? sessionId);
    if (entry === undefined) return failed(new Error(t("会话尚未打开。", "The session is not open.")), "session_not_found");
    return entry.face.setSelection(selection);
  }

  /** AW extension: advance the server read cursor for one session. */
  async markRead(sessionId: string, targetSeq?: number): Promise<void> {
    const key = this.realToDraft.get(sessionId) ?? sessionId;
    const entry = this.entries.get(key);
    const realId = entry?.face.targetId ?? sessionId;
    const row = this.rows.find((candidate) => candidate.id === realId);
    const explicit = typeof targetSeq === "number" && Number.isFinite(targetSeq) && targetSeq > 0 ? targetSeq : 0;
    const seq = explicit > 0 ? explicit : Number(entry?.lastVm?.latestSeq ?? row?.latestSeq ?? 0);
    if (!Number.isFinite(seq) || seq <= 0) return;
    // The REST row's cursor can be ahead of an unopened entry's local counter
    // (another client read it); both are authoritative read progress.
    const knownRead = Math.max(entry?.lastReadSeq ?? 0, Number(row?.lastReadSeq ?? 0));
    if (seq <= knownRead) return;
    await this.client.markRead(realId, seq);
    if (entry !== undefined) {
      entry.lastReadSeq = Math.max(entry.lastReadSeq, seq);
      entry.pendingReadSeq = Math.max(entry.pendingReadSeq, seq);
    }
    this.markRowRead(realId, seq);
  }

  /** Clear the in-flight create state after a rejected approval. */
  abortDraft(sessionId: string): void {
    const entry = this.entries.get(this.realToDraft.get(sessionId) ?? sessionId);
    entry?.face.abortMaterialize();
  }

  /**
   * Decide an approval through the owning session's v2 controller. The notice
   * may belong to a session that is not the active one, so look it up in the
   * folded view models instead of assuming the current selection.
   *
   * `responseJson` carries adapter-defined answer payloads (a DSH question
   * notice submits `{ "<question id>": label | [labels], "custom:<id>"? }` here);
   * approvals omit it and keep deciding by option id alone.
   */
  async decideNotice(
    noticeId: string,
    optionId: string,
    revision: number,
    responseJson?: string,
  ): Promise<void> {
    for (const entry of this.entries.values()) {
      const notice = entry.lastVm?.pendingApprovals.find((candidate) => candidate.noticeId === noticeId);
      if (notice === undefined) continue;
      const controller = entry.controller ?? (await this.ensureController(entry));
      await controller.respondNotice({
        noticeId,
        optionId,
        revision: revision > 0 ? revision : notice.revision,
        ...(responseJson !== undefined && responseJson !== "" ? { responseJson } : {}),
      });
      return;
    }
    throw new Error(t("没有已打开的会话包含该审批。", "No open session contains this approval."));
  }

  /** Interrupt a draft (by draft id or real id) through its materialised target. */
  async stopSession(sessionId: string): Promise<void> {
    const entry = this.entries.get(this.realToDraft.get(sessionId) ?? sessionId);
    if (entry === undefined) return;
    entry.face.abortMaterialize();
    if (entry.face.targetId !== null) await entry.face.cancel();
  }

  /* ------------------------------- internals ----------------------------- */

  private faceFor(sessionId: string, openConnection = true): V2Entry {
    const existing = this.entries.get(sessionId);
    if (existing !== undefined) {
      // A released session keeps its face/event window but drops the
      // controller; re-open on the next retain so a remounted stock
      // conversation does not stay blank until the next prompt.
      if (openConnection && existing.controller === null && existing.openPromise === null && !existing.face.isBlank()) {
        void this.openEntry(existing);
      }
      return existing;
    }
    const draft = this.drafts.get(sessionId);
    const row = this.rows.find((candidate) => candidate.id === sessionId);
    const eventSource = new MutableEventWindow();
    let entry!: V2Entry;
    const face = new AwV2SessionFace(
      this.client,
      this.v2,
      sessionId,
      eventSource,
      row,
      draft,
      () => this.ensureController(entry),
      (text, requestId, attachmentIds, signal) => this.materializeDraft(entry, text, requestId, attachmentIds, signal),
      () => void this.refresh(),
      () => this.consumeOlderFor(entry),
      (defer, hasMore) => this.finishOlderLoad(entry, defer, hasMore),
    );
    const binding: SessionBinding = {
      sessionId,
      session: face,
      eventSource,
      ctx: this.buildScope(sessionId),
    };
    let markReady = (): void => undefined;
    const ready = new Promise<void>((resolve) => {
      markReady = resolve;
    });
    entry = {
      id: sessionId,
      face,
      eventSource,
      binding,
      row,
      ready,
      references: new Map(),
      controller: null,
      controllerUnsub: null,
      openPromise: null,
      lastWindowSignature: "",
      lastWindowSignatures: null,
      lastWindowHasMore: false,
      closeWhenIdle: false,
      forwardedNotices: new Map(),
      readTimer: null,
      pendingReadSeq: 0,
      lastReadSeq: 0,
      lastVm: null,
    };
    this.entries.set(sessionId, entry);
    if (face.isBlank()) {
      face.markOpen(false);
      markReady();
    } else if (openConnection) {
      void this.openEntry(entry).finally(markReady);
    } else {
      markReady();
    }
    return entry;
  }

  private buildScope(sessionId: string): Record<string, unknown> {
    const scoped = this.scopeFactory?.(sessionId);
    if (scoped !== undefined) {
      this.scopeIds.set(scoped, sessionId);
      return scoped;
    }
    const fallback: Record<string, unknown> = {
      sessionId,
      effect: (body: () => unknown) => {
        const dispose = body();
        return () => {
          if (typeof dispose === "function") (dispose as () => void)();
        };
      },
    };
    this.scopeIds.set(fallback, sessionId);
    return fallback;
  }

  /**
   * Open (or reuse) the sync controller for one entry. The single-flight guard
   * matters: `retain()` opens eagerly and a prompt can arrive while that open
   * is still waiting for the first snapshot.
   */
  private ensureController(entry: V2Entry): Promise<SessionSyncController> {
    if (entry.openPromise !== null) return entry.openPromise;
    const run = this.openController(entry);
    entry.openPromise = run;
    const clear = (): void => {
      if (entry.openPromise === run) entry.openPromise = null;
    };
    run.then(clear, clear);
    return run;
  }

  private async openController(entry: V2Entry): Promise<SessionSyncController> {
    const target = entry.face.targetId;
    if (target === null) throw new Error(t("草稿会话尚未创建，无法打开。", "The draft session has not been created yet and cannot be opened."));
    const handle = this.v2.ensureSession(target);
    if (entry.controller !== handle.controller || entry.controllerUnsub === null) {
      entry.controllerUnsub?.();
      entry.controller = handle.controller;
      entry.controllerUnsub = handle.controller.subscribe((vm, state) => this.applyVm(entry, vm, state));
    }
    if (handle.controller.phase !== "open") {
      entry.face.markLoading();
      await handle.controller.openSession(target, { afterSeq: 0 });
    }
    return handle.controller;
  }

  private async openEntry(entry: V2Entry): Promise<void> {
    if (entry.face.isBlank()) {
      entry.face.markOpen(false);
      return;
    }
    try {
      const controller = await this.ensureController(entry);
      const vm = controller.viewModel();
      // An empty window is being materialized from the Host; keep the loading
      // state until the pushed snapshot arrives instead of showing "empty".
      if (vm.pendingHistory === true) {
        entry.face.markLoading();
      } else {
        entry.face.markOpen(vm.hasOlder);
      }
      this.applyVm(entry, vm, controller.getState());
    } catch (error) {
      entry.face.markOpenError(error);
      this.record(`open:${entry.id}`, error);
    }
  }

  /** Fold one controller publication into the DSH face and event window. */
  private applyVm(entry: V2Entry, vm: SessionViewModel, state: SessionSyncState): void {
    if (this.entries.get(entry.id) !== entry) return;
    entry.lastVm = vm;
    if (vm.pendingHistory === true) {
      entry.face.markLoading();
      return;
    }
    // The initial open may have observed a pending (empty) window and marked the
    // face loading. The pushed materialization snapshot clears pendingHistory,
    // and without this transition the stock chat keeps rendering
    // "chat.loadingHistory" forever — even when the Host has no history at all.
    if (state.phase === "open" && entry.face.getSnapshot().openState === "loading") {
      entry.face.markOpen(vm.hasOlder);
    }
    entry.face.applyViewModel(vm);
    this.syncListRunning(entry.id, entry.face.getSnapshot().running);
    // Incremental window publish: a live turn only appends, Load earlier only
    // prepends, and streaming updates replace in place. Sending the smallest
    // window change keeps stock view identities stable (and lets the prepend path
    // anchor the scroll position) instead of re-rendering the whole window.
    this.publishEventWindow(entry, vm);
    this.forwardNotices(entry, vm);
    this.scheduleRead(entry, vm);
    if (
      entry.closeWhenIdle &&
      !this.references.has(entry.id) &&
      !this.controllerBusy(entry) &&
      state.pendingCommands === 0
    ) {
      this.releaseController(entry);
    }
    if (state.phase === "error" && state.lastError !== null) {
      if (entry.face.getSnapshot().openState === "loading") entry.face.markOpenError(state.lastError);
      else entry.face.surfaceError(state.lastError);
    }
  }

  private syncListRunning(sessionId: string, running: boolean): void {
    const state = this.list.getSnapshot();
    const row = state.byId[sessionId];
    if (row === undefined || row.running === running) return;
    this.list.set({ ...state, byId: { ...state.byId, [sessionId]: { ...row, running } } });
  }

  private publishEventWindow(entry: V2Entry, vm: SessionViewModel): void {
    const window = toDshEventWindow(vm, { hasMore: vm.hasOlder });
    this.publishMappedWindow(entry, window);
  }

  private publishMappedWindow(entry: V2Entry, window: DshSessionEventWindow): void {
    const entries = window.entries as unknown as SessionEventEntry[];
    const signatures = windowSignatures(entries);
    if (entry.face.isHoldingOlder()) {
      // A deferred Load-earlier page is held until consumeOlder(); live events
      // landing in the meantime stay visible while the prepared full window is
      // kept aside for the eventual prepend.
      this.publishHeldOlder(entry, window, entries, signatures);
      return;
    }
    this.applyMappedWindow(entry, window, signatures);
  }

  /**
   * Split a full window while an older page is deferred/pending: entries at or
   * after the visible first seq are published immediately (live events and
   * streaming updates), entries before it stay in the staged full window.
   */
  private publishHeldOlder(
    entry: V2Entry,
    window: DshSessionEventWindow,
    entries: readonly SessionEventEntry[],
    signatures: string[],
  ): void {
    entry.face.stagePendingOlder(window, signatures);
    const current = entry.eventSource.getSnapshot();
    const visibleEntries = current.entries as unknown as SessionEventEntry[];
    if (visibleEntries.length === 0) return;
    const firstSeq = visibleEntries[0]!.event.seq;
    let visibleStart = 0;
    while (visibleStart < entries.length && entries[visibleStart]!.event.seq < firstSeq) visibleStart += 1;
    if (visibleStart >= entries.length) return;
    const visibleWindow: DshSessionEventWindow = {
      ...window,
      entries: entries.slice(visibleStart) as unknown as DshSessionEventWindow["entries"],
      hasMore: current.hasMore,
    };
    this.applyMappedWindow(entry, visibleWindow, signatures.slice(visibleStart));
  }

  /** Settle one successful Load-earlier request (deferred or immediate). */
  private finishOlderLoad(entry: V2Entry, defer: boolean, hasMore: boolean): void {
    const face = entry.face;
    if (!defer) {
      face.finishOlderConsume(entry.eventSource.getSnapshot().hasMore);
      return;
    }
    const pending = face.peekPendingOlder();
    const visibleEntries = entry.eventSource.getSnapshot().entries as unknown as SessionEventEntry[];
    const held =
      pending !== null &&
      hasHeldOlderPrefix(pending.window.entries as unknown as SessionEventEntry[], visibleEntries);
    if (held) {
      face.markOlderPendingConsumption();
      return;
    }
    const taken = face.takePendingOlder();
    face.clearOlderHeld();
    if (taken !== null) {
      face.finishOlderConsume(taken.window.hasMore);
      this.applyMappedWindow(entry, taken.window, taken.signatures);
      return;
    }
    // A terminal page without any staged window: still publish the final
    // hasMore (e.g. an empty history tail) so the snapshot and event window agree.
    face.finishOlderConsume(hasMore);
    if (entry.eventSource.getSnapshot().hasMore !== hasMore) {
      const entries = entry.eventSource.getSnapshot().entries as unknown as SessionEventEntry[];
      const window = {
        entries,
        hasMore,
        revision: 0,
        change: { kind: "replace", entries },
      } as unknown as DshSessionEventWindow;
      this.applyMappedWindow(entry, window, windowSignatures(entries));
    }
  }

  private applyMappedWindow(entry: V2Entry, window: DshSessionEventWindow, signatures: string[]): void {
    const entries = window.entries as unknown as SessionEventEntry[];
    const previous = entry.lastWindowSignatures;
    const same =
      previous !== null &&
      previous.length === signatures.length &&
      previous.every((signature, index) => signature === signatures[index]);
    if (same && entry.lastWindowHasMore === window.hasMore) {
      entry.face.noteWindowPublished(window.hasMore);
      return;
    }
    const previousLength = previous?.length ?? 0;
    if (previous !== null && signatures.length > previousLength && prefixSignaturesEqual(previous, signatures)) {
      entry.lastWindowSignatures = signatures;
      if (entry.lastWindowHasMore === window.hasMore) {
        entry.eventSource.appendMany(entries.slice(previousLength));
      } else {
        entry.eventSource.replace(entries, window.hasMore);
        entry.lastWindowHasMore = window.hasMore;
      }
      entry.face.noteWindowPublished(window.hasMore);
      return;
    }
    if (previous !== null && signatures.length > previousLength && suffixSignaturesEqual(previous, signatures)) {
      const added = entries.slice(0, signatures.length - previousLength);
      entry.lastWindowSignatures = signatures;
      entry.lastWindowHasMore = window.hasMore;
      anchoredPrepend(entry.eventSource, added, window.hasMore);
      entry.face.noteWindowPublished(window.hasMore);
      return;
    }
    entry.lastWindowSignatures = signatures;
    entry.lastWindowHasMore = window.hasMore;
    entry.eventSource.replace(entries, window.hasMore);
    entry.face.noteWindowPublished(window.hasMore);
  }

  /** Publish one prepared older page and settle the deferred load state. */
  private consumeOlderFor(entry: V2Entry): boolean {
    if (entry.face.getSnapshot().historyLoadStatus !== "pendingConsumption") return false;
    const pending = entry.face.takePendingOlder();
    if (pending !== null) this.applyMappedWindow(entry, pending.window, pending.signatures);
    entry.face.finishOlderConsume(pending?.window.hasMore);
    return true;
  }

  /**
   * Forward newly pending notices to the UI and report notices that stopped
   * pending. The folded row carries the adapter payload as `details_json`
   * text; it is parsed here so the UI can render question cards (and the stock
   * approval bridge can read `toolName`/`reason`).
   */
  private forwardNotices(entry: V2Entry, vm: SessionViewModel): void {
    const onNotice = this.onNotice;
    const onNoticeResolved = this.onNoticeResolved;
    if (onNotice === undefined && onNoticeResolved === undefined) return;
    const sessionId = entry.face.targetId ?? entry.id;
    const pending = new Map<string, { notice: SessionNotice; details: Record<string, unknown> }>();
    for (const notice of vm.pendingApprovals) {
      pending.set(`${notice.noticeId}:${notice.revision}`, {
        notice,
        details: parseNoticeDetails(notice.detailsJson),
      });
    }
    for (const [key, item] of pending) {
      if (entry.forwardedNotices.has(key)) continue;
      const identity: AwForwardedNoticeClosed = {
        sessionId,
        noticeId: item.notice.noticeId,
        revision: item.notice.revision,
      };
      entry.forwardedNotices.set(key, identity);
      if (onNotice === undefined) continue;
      const forwarded: AwForwardedNotice = {
        noticeId: item.notice.noticeId,
        sessionId,
        revision: item.notice.revision,
        kind: item.notice.kind,
        title: item.notice.title,
        body: item.notice.body,
        options: item.notice.options.map((option) => ({
          id: option.optionId,
          label: option.label || option.optionId,
          ...(option.kind !== "" ? { kind: option.kind } : {}),
        })),
        ...(item.notice.expiresAtUnixMs > 0 ? { expiresAt: item.notice.expiresAtUnixMs } : {}),
        ...(item.notice.tsUnixMs > 0 ? { createdAt: item.notice.tsUnixMs } : {}),
        status: "open",
        details: item.details,
        ...(item.notice.seq > 0 ? { seq: Number(item.notice.seq) } : {}),
      };
      onNotice(forwarded);
    }
    // A notice that left `pendingApprovals` was resolved/cancelled/expired (or
    // superseded by a newer revision): it can no longer be answered, so close
    // any card the UI opened for the revision that was actually shown.
    for (const [key, identity] of [...entry.forwardedNotices]) {
      if (pending.has(key)) continue;
      entry.forwardedNotices.delete(key);
      onNoticeResolved?.(identity);
    }
  }

  /**
   * Advance the read cursor only for the session the user is actually looking
   * at. Background sessions keep their unread marker until they are opened;
   * the active session flushes immediately on activation.
   */
  private markActiveSessionRead(): void {
    const active = getActiveSession();
    if (active === null) return;
    for (const entry of this.entries.values()) {
      const target = entry.face.targetId;
      if (target === null || target !== active) continue;
      if (entry.lastVm !== null) this.scheduleRead(entry, entry.lastVm);
    }
  }

  private scheduleRead(entry: V2Entry, vm: SessionViewModel): void {
    const target = entry.face.targetId;
    if (target === null) return;
    if (getActiveSession() !== target) return;
    if (typeof document !== "undefined" && document.visibilityState === "hidden") return;
    const seq = Number(vm.latestSeq);
    if (!Number.isFinite(seq) || seq <= entry.pendingReadSeq) return;
    entry.pendingReadSeq = seq;
    if (entry.readTimer !== null) clearTimeout(entry.readTimer);
    entry.readTimer = setTimeout(() => {
      entry.readTimer = null;
      void this.flushRead(entry);
    }, this.readThrottleMs);
  }

  private async flushRead(entry: V2Entry): Promise<void> {
    const target = entry.face.targetId;
    if (target === null) return;
    const seq = entry.pendingReadSeq;
    if (seq <= entry.lastReadSeq) return;
    const markRead = this.client.markRead;
    if (typeof markRead !== "function") return;
    try {
      await markRead.call(this.client, target, seq);
      entry.lastReadSeq = seq;
      this.markRowRead(target, seq);
    } catch (error) {
      this.record(`read:${target}`, error);
    }
  }

  private markRowRead(sessionId: string, seq: number): void {
    if (!this.rows.some((row) => row.id === sessionId)) return;
    this.rows = this.rows.map((row) =>
      row.id === sessionId ? { ...row, unread: 0, lastReadSeq: Math.max(row.lastReadSeq ?? 0, seq) } : row,
    );
    this.applyRows(this.rows);
  }

  /**
   * Materialise a draft: add its first message via the `create_session`
   * command, then bind the face and open the real session window.
   */
  private async materializeDraft(
    entry: V2Entry,
    text: string,
    requestId: string,
    attachmentIds: readonly string[],
    signal?: AbortSignal,
  ): Promise<string> {
    const draft = this.drafts.get(entry.id);
    if (draft === undefined) throw new Error(t("草稿会话已失效，请新建会话。", "The draft session has expired. Create a new session."));
    const selection = entry.face.selectionSnapshot();
    // The composer's Harness picker writes the create target through
    // client.selectHost(); a draft must create the session on that
    // Host/Harness instead of falling back to the first create-capable one,
    // which would materialise the draft on an unrelated harness.
    const target = this.client.selectedHost?.();
    const created = await this.v2.createSession({
      initialText: text,
      ...(draft.cwd !== "" ? { cwd: draft.cwd } : {}),
      ...(target?.hostId !== undefined && target.hostId !== "" ? { hostId: target.hostId } : {}),
      ...(target?.harnessId !== undefined && target.harnessId !== ""
        ? { harnessId: target.harnessId }
        : {}),
      ...(selection.model !== "" ? { model: selection.model } : {}),
      ...(selection.reasoningEffort !== "" ? { reasoningEffort: selection.reasoningEffort } : {}),
      ...(selection.permissionMode !== "" ? { permissionMode: selection.permissionMode } : {}),
      clientMessageId: requestId,
      ...(attachmentIds.length > 0 ? { attachmentIds: [...attachmentIds] } : {}),
      knownSessionIds: this.rows.map((row) => row.id),
    });
    if (signal?.aborted === true) {
      // The command is already on the wire; the session exists, so bind it and
      // let the UI surface the cancelled submission instead of orphaning it.
      this.record(`draft:${entry.id}`, "create completed after caller aborted");
    }
    // The create admitted the first message: settle the composer now, before
    // refresh/openEntry fold the new turn. Otherwise the composer keeps its
    // sending spinner while the turn sets `running`, and the stock composer
    // renders the Stop control and the submit spinner side by side.
    entry.face.admitSubmission(requestId);
    draft.realId = created.sessionId;
    this.realToDraft.set(created.sessionId, entry.id);
    entry.face.retarget(created.sessionId);
    await this.refresh();
    await this.openEntry(entry);
    this.applyRows(this.rows);
    return created.sessionId;
  }

  private addReference(
    sessionId: string,
    source: string,
    facets: Readonly<Record<string, boolean>> = {},
    connection = true,
  ): void {
    let sources = this.references.get(sessionId);
    if (sources === undefined) {
      sources = new Map();
      this.references.set(sessionId, sources);
    }
    sources.set(source, (sources.get(source) ?? 0) + 1);
    if (connection) this.connectionCounts.set(sessionId, (this.connectionCounts.get(sessionId) ?? 0) + 1);
    let facetCounts = this.referenceFacets.get(sessionId);
    for (const [facet, enabled] of Object.entries(facets)) {
      if (enabled !== true) continue;
      if (facetCounts === undefined) {
        facetCounts = new Map();
        this.referenceFacets.set(sessionId, facetCounts);
      }
      facetCounts.set(facet, (facetCounts.get(facet) ?? 0) + 1);
    }
    const entry = this.entries.get(sessionId);
    if (entry !== undefined) {
      if (connection) entry.closeWhenIdle = false;
      for (const [name, count] of sources) entry.references.set(name, count);
    }
    this.publishRetain(sessionId);
    this.refreshRows(sessionId);
  }

  private removeReference(
    sessionId: string,
    source: string,
    facets: Readonly<Record<string, boolean>> = {},
    connection = true,
  ): void {
    const sources = this.references.get(sessionId);
    if (sources === undefined) return;
    const next = (sources.get(source) ?? 0) - 1;
    if (next > 0) sources.set(source, next);
    else sources.delete(source);
    if (sources.size === 0) this.references.delete(sessionId);
    if (connection) {
      const count = (this.connectionCounts.get(sessionId) ?? 0) - 1;
      if (count > 0) this.connectionCounts.set(sessionId, count);
      else this.connectionCounts.delete(sessionId);
    }
    const facetCounts = this.referenceFacets.get(sessionId);
    if (facetCounts !== undefined) {
      for (const [facet, enabled] of Object.entries(facets)) {
        if (enabled !== true) continue;
        const count = (facetCounts.get(facet) ?? 0) - 1;
        if (count > 0) facetCounts.set(facet, count);
        else facetCounts.delete(facet);
      }
      if (facetCounts.size === 0) this.referenceFacets.delete(sessionId);
    }
    const entry = this.entries.get(sessionId);
    if (entry !== undefined) {
      entry.references.clear();
      for (const [name, count] of this.references.get(sessionId) ?? []) entry.references.set(name, count);
    }
    this.publishRetain(sessionId);
    this.refreshRows(sessionId);
    const noReferences = !this.references.has(sessionId);
    const connectionDropped = connection && !this.connectionCounts.has(sessionId);
    if (noReferences || connectionDropped) this.releaseController(entry);
  }

  /**
   * Drop the controller when nobody retains the session; the face survives.
   *
   * A running session (or one with commands still being observed) is kept open
   * and released once it goes idle: closing it here rejected those in-flight
   * commands with "session was reset", and the composer showed that as a send
   * error after switching between concurrently running sessions.
   */
  private releaseController(entry: V2Entry | undefined): void {
    if (entry === undefined) return;
    if (this.controllerBusy(entry)) {
      entry.closeWhenIdle = true;
      return;
    }
    entry.closeWhenIdle = false;
    entry.controllerUnsub?.();
    entry.controllerUnsub = null;
    entry.controller = null;
    const target = entry.face.targetId;
    if (target !== null) this.v2.closeSession(target);
    this.releaseMappedWindow(entry);
  }

  /**
   * Free the AW-side mapped event window (the DSH-shaped `entry.eventSource`
   * entries plus the last fold VM) of an unretained, idle session. The raw event
   * store is owned by the sync controller and is dropped by closeSession; the
   * mapped window used to live for the whole app lifetime, which leaked a
   * large Load-earlier history after the user switched away. Re-opening the
   * session re-subscribes (cold open) and republishes a fresh window.
   */
  private releaseMappedWindow(entry: V2Entry): void {
    const snapshot = entry.eventSource.getSnapshot();
    if (snapshot.entries.length === 0 && snapshot.hasMore === false && entry.lastWindowSignatures === null) return;
    entry.eventSource.replace([], false);
    entry.lastWindowSignatures = null;
    entry.lastWindowHasMore = false;
    entry.lastVm = null;
    entry.face.releaseMappedWindow();
  }

  /** Whether the session still has work whose rejection a release would surface. */
  private controllerBusy(entry: V2Entry): boolean {
    const snapshot = entry.face.getSnapshot();
    if (snapshot.running || snapshot.pendingSubmissions.length > 0 || snapshot.awaitingFirstTurn) return true;
    // A background turn waiting for input/approval reports running above; keep
    // queued inbox rows alive too so the dispatcher's live state is not dropped
    // while the user is away from the session.
    if (entry.face.queuedInboxDepth > 0) return true;
    const state = entry.controller?.getState();
    return state !== undefined && state.pendingCommands > 0;
  }

  private publishRetain(sessionId: string): void {
    const sources = this.references.get(sessionId);
    const retainedBy = sources ? Object.fromEntries(sources) : {};
    const referenceCount = Object.values(retainedBy).reduce((sum, count) => sum + count, 0);
    const facetCounts = this.referenceFacets.get(sessionId);
    const retainedFacets = facetCounts !== undefined && facetCounts.size > 0 ? Object.fromEntries(facetCounts) : undefined;
    const connectionCount = this.connectionCounts.get(sessionId) ?? 0;
    let store = this.retainInfos.get(sessionId);
    if (store === undefined) {
      store = new RetainInfoStore();
      this.retainInfos.set(sessionId, store);
    }
    store.set({
      referenceCount,
      retainedBy,
      ...(retainedFacets === undefined ? {} : { retainedFacets }),
      ...(connectionCount > 0 ? { connectionCount } : {}),
    });
  }

  private refreshRows(sessionId: string): void {
    const state = this.list.getSnapshot();
    const row = state.byId[sessionId];
    if (row === undefined) return;
    const sources = this.references.get(sessionId);
    const retainedBy = sources ? Object.fromEntries(sources) : {};
    this.list.set({ ...state, byId: { ...state.byId, [sessionId]: { ...row, retainedBy } } });
  }

  private applyRows(rows: AwSessionRow[]): void {
    // Archived sessions are tombstoned by the Server: never project them into
    // the catalog, or the sidebar resurrects them after a refresh.
    const visible = rows.filter((row) => row.archived !== true);
    this.rows = visible;
    const byId: Record<string, SessionSummaryRow> = {};
    const ids: string[] = [];
    const add = (id: string, source: Partial<SessionSummaryRow>): void => {
      if (byId[id] !== undefined) return;
      const sources = this.references.get(id);
      ids.push(id);
      byId[id] = {
        id,
        title: source.title ?? "New session",
        displayTitle: source.displayTitle ?? source.title ?? "New session",
        cwd: source.cwd ?? "",
        running: source.running ?? false,
        // WTP rows are real Host sessions; only client drafts are blank.
        blank: source.blank ?? false,
        updatedAt: source.updatedAt ?? Date.now(),
        retainedBy: source.retainedBy ?? (sources ? Object.fromEntries(sources) : {}),
        latestSeq: source.latestSeq ?? 0,
        lastReadSeq: source.lastReadSeq ?? 0,
        projectionValues: source.projectionValues ?? {
          harness: "",
          host: "",
          unread: 0,
          latestSeq: 0,
          lastReadSeq: 0,
          hostId: "",
          harnessId: "",
          cwd: source.cwd ?? "",
          nativeId: "",
          capabilities: [],
        },
      };
    };
    for (const row of visible) {
      const draftId = this.realToDraft.get(row.id);
      const id = draftId ?? row.id;
      const entry = this.entries.get(id);
      // Once a session is open the folded event stream/runtime frames own
      // `running`; a REST row polled before the turn settled must not roll the
      // list row back (ui-session-status reads row.running as its fallback).
      const running =
        entry !== undefined && entry.face.getSnapshot().openState === "open"
          ? entry.face.getSnapshot().running
          : row.running;
      add(id, {
        id,
        title: row.title,
        displayTitle: row.title,
        cwd: row.cwd,
        running,
        blank: false,
        updatedAt: row.updatedAt,
        latestSeq: row.latestSeq ?? 0,
        lastReadSeq: row.lastReadSeq ?? 0,
        projectionValues: {
          harness: row.harness,
          host: row.hostName ?? row.host,
          unread: row.unread,
          latestSeq: row.latestSeq ?? 0,
          lastReadSeq: row.lastReadSeq ?? 0,
          model: row.model ?? "",
          reasoningEffort: row.reasoningEffort ?? "",
          permissionMode: row.permissionMode ?? "",
          hostId: row.host,
          harnessId: row.harnessId ?? row.harness,
          cwd: row.cwd,
          nativeId: row.nativeId ?? "",
          capabilities: row.capabilities,
        },
      });
      if (entry !== undefined) {
        if (draftId === undefined) entry.row = row;
        entry.face.applyRow(row);
      }
    }
    // Drafts are not in the WTP catalog until their first prompt; keep their
    // stable ids in the list so the stock workspace can select/restore them.
    for (const draft of this.drafts.values()) {
      add(draft.id, { id: draft.id, cwd: draft.cwd, blank: draft.realId === undefined });
    }
    this.list.set({ ids, byId, phase: "ready", projectionsBySession: {} });
  }

  private record(scope: string, error: unknown): void {
    const bucket = ((globalThis as Record<string, unknown>).__AW_BOOT_ERRORS__ ??= []) as unknown[];
    bucket.push({ scope: `aw.sessions.v2.${scope}`, error: String(error) });
  }
}

/* -------------------------------------------------------------------------- */
/* Factory                                                                    */
/* -------------------------------------------------------------------------- */

/**
 * Create the protocol-v2 `sessions` service. Structurally interchangeable with
 * `createAwSessions()` from `dsh-sessions.ts`.
 */
export function createAwSessionsV2(client: AwClient, options: AwV2SessionsOptions = {}): AwSessionsService {
  const sessions = new AwV2Sessions(client, options);
  // Projection helpers the stock/feature surfaces call through casts today;
  // keep them reachable on the returned object without widening the interface.
  return sessions as unknown as AwSessionsService;
}

/* -------------------------------------------------------------------------- */
/* Small projection helpers (queue content surfacing)                         */
/* -------------------------------------------------------------------------- */

function contentFromJson(contentJson: string): Array<Record<string, unknown>> {
  if (!contentJson) return [];
  try {
    const parsed = JSON.parse(contentJson) as unknown;
    if (!Array.isArray(parsed)) return [];
    const blocks: Array<Record<string, unknown>> = [];
    for (const raw of parsed) {
      const record = asRecord(raw);
      if (record === null) continue;
      const type = asString(record.type);
      if (type === "text") {
        const text = asString(record.text);
        if (text !== "") blocks.push({ type: "text", text });
        continue;
      }
      if (type !== "image" && type !== "file") continue;
      const assetId = asString(record.assetId) || asString(asRecord(record.attachment)?.attachmentId);
      if (assetId === "") continue;
      blocks.push({
        type,
        attachment: {
          attachmentId: assetId,
          mediaType: asString(record.mime) || (type === "image" ? "image/png" : "application/octet-stream"),
          name: asString(record.name) || type,
        },
      });
    }
    return blocks;
  } catch {
    return [];
  }
}

/**
 * How much failure text the stock composer strip can show on a phone-width row
 * without pushing its retry/remove actions out of the panel (the row clips its
 * overflow, so an overlong reason made those buttons untappable). Known codes
 * get an explicit short label; any other server message is truncated.
 */
const QUEUE_FAILURE_LABELS: Record<string, [string, string]> = {
  needs_attention: ["发送失败：连接器重启", "Failed: connector restarted"],
  needs_attention_abandoned: ["发送失败：重试已用尽", "Failed: retries exhausted"],
  command_expired: ["发送失败：命令已过期", "Failed: command expired"],
  dispatch_failed: ["发送失败：未被接受", "Failed: not accepted"],
  command_failed: ["发送失败：连接器拒绝", "Failed: connector rejected"],
  codex_writer_conflict: ["发送失败：Codex 被占用", "Failed: Codex is occupied"],
  session_busy: ["发送失败：会话正忙", "Failed: session is busy"],
};
const QUEUE_FAILURE_REASON_MAX = 24;

function queueInboxLastError(lastErrorJson: string): Record<string, unknown> {
  const parsed = parseLastError(lastErrorJson);
  const code = typeof parsed.code === "string" ? parsed.code : "";
  const rawMessage = typeof parsed.message === "string" ? parsed.message.trim() : "";
  // Historical Codex lock errors predate the structured code; the canonical
  // raw text still means the same writer conflict.
  const writerConflict =
    code === "codex_writer_conflict" || /already has an active writer/i.test(rawMessage);
  const label = writerConflict ? QUEUE_FAILURE_LABELS.codex_writer_conflict : QUEUE_FAILURE_LABELS[code];
  if (label !== undefined) {
    return {
      ...parsed,
      ...(writerConflict ? { code: "codex_writer_conflict" } : {}),
      message: t(label[0], label[1]),
    };
  }
  return {
    ...parsed,
    message:
      rawMessage.length > QUEUE_FAILURE_REASON_MAX ? `${rawMessage.slice(0, QUEUE_FAILURE_REASON_MAX - 1)}…` : rawMessage,
  };
}

function parseLastError(lastErrorJson: string): Record<string, unknown> {
  try {
    const parsed = JSON.parse(lastErrorJson) as unknown;
    return asRecord(parsed) ?? { message: lastErrorJson };
  } catch {
    return { message: lastErrorJson };
  }
}

function rowSelectionSignatureOf(row: AwSessionRow): string {
  return `${row.model ?? ""}|${row.reasoningEffort ?? ""}|${row.permissionMode ?? ""}`;
}

function sameSnapshot(left: SessionSnapshot, right: SessionSnapshot): boolean {
  return (
    left.running === right.running &&
    left.openState === right.openState &&
    left.openError === right.openError &&
    left.hasMore === right.hasMore &&
    left.historyWasPartial === right.historyWasPartial &&
    left.loadingOlder === right.loadingOlder &&
    left.historyLoadStatus === right.historyLoadStatus &&
    left.promptError === right.promptError &&
    left.promptAttempted === right.promptAttempted &&
    left.awaitingFirstTurn === right.awaitingFirstTurn &&
    left.steeringAvailable === right.steeringAvailable &&
    left.model === right.model &&
    left.reasoningEffort === right.reasoningEffort &&
    left.permissionMode === right.permissionMode &&
    left.selectionAvailable === right.selectionAvailable &&
    left.blank === right.blank &&
    left.lastAgentError === right.lastAgentError &&
    left.pendingSubmissions === right.pendingSubmissions
  );
}
