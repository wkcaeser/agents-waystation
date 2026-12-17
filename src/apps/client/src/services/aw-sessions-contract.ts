// Shared DSH `sessions` contract types for the fused client (protocol v2).
//
// These structural types mirror the vendored DSH client contracts
// (ISessions / SessionFace / SessionEventSource). They used to live in the v1
// `dsh-sessions.ts` implementation; the v1 implementation is deleted and only
// the contract remains, shared by `aw-v2-sessions.ts` and the Cordis wiring in
// `aw-services.client.ts`.
//
// Keep this module dependency-free apart from the AW REST/notice types: it is
// the boundary between the AW data layer and the stock DSH UI.

import type { AwNotice } from "./aw-client";

/* ------------------------------------------------------------------ */
/* Structural contracts (mirrors the vendored DSH client types)        */
/* ------------------------------------------------------------------ */

/** Minimal observable snapshot source (matches `@deepseek-ai/dsh-client-store`). */
export interface ObservableSnapshot<T> {
  getSnapshot(): T;
  subscribe(listener: () => void): () => void;
}

export type OpenState = "cold" | "loading" | "open" | "error";

export interface RemoteFailure {
  readonly code: string;
  readonly message: string;
  readonly details: Record<string, unknown>;
  readonly isDSHRemoteError: true;
}

export type RemoteResult<T> = { readonly ok: true; readonly value: T } | { readonly ok: false; readonly error: RemoteFailure };

/** Durable attachment reference surfaced by a local submission echo. */
export interface PendingSubmissionAttachmentRef {
  readonly attachmentId: string;
  readonly mediaType: string;
  readonly name?: string;
  readonly size?: number;
  readonly sha256?: string;
  readonly width?: number;
  readonly height?: number;
}

export interface PendingSubmissionImage {
  readonly previewUrl: string;
  readonly name?: string;
  readonly width?: number;
  readonly height?: number;
}

/** One attachment displayed by a local submission echo, in prompt order (DSH 0.3 shape). */
export type PendingSubmissionAttachment =
  | { readonly type: "image"; readonly value: PendingSubmissionImage }
  | { readonly type: "file"; readonly value: PendingSubmissionAttachmentRef };

/** Why a local submission echo left the snapshot. */
export type PendingSubmissionRetirement =
  | { readonly reason: "observed"; readonly attachments: readonly PendingSubmissionAttachmentRef[] }
  | { readonly reason: "failed" };

/** Input registering one local submission echo ahead of its prompt call. */
export interface BeginSubmissionInput {
  readonly mode: "queue" | "steer";
  readonly text: string;
  readonly attachments: readonly PendingSubmissionAttachment[];
  readonly onAccept?: () => void;
  readonly onRetire?: (retirement: PendingSubmissionRetirement) => void;
}

export interface SubmissionHandle {
  readonly requestId: string;
  abandon(): void;
}

export interface SessionSnapshot {
  readonly sessionId: string;
  readonly pendingSubmissions: readonly PendingSubmission[];
  readonly running: boolean;
  /** AW serves no subagent sessions; the field keeps the DSH 0.3 union shape. */
  readonly subagent: { readonly address: { readonly childSessionId: string; readonly mode: string } } | null;
  readonly removed: boolean;
  readonly openState: OpenState;
  readonly openError: RemoteFailure | null;
  readonly hasMore: boolean;
  /** Whether this client session has ever exposed an incomplete history window. */
  readonly historyWasPartial: boolean;
  readonly loadingOlder: boolean;
  /** History request lifecycle consumed by the stock Chat navigation controller. */
  readonly historyLoadStatus: "idle" | "loading" | "pendingConsumption" | "error";
  readonly promptError: PromptError | null;
  readonly blank: boolean;
  readonly lastAgentError: string | null;
  readonly promptAttempted: boolean;
  readonly awaitingFirstTurn: boolean;
  /** Harness descriptor advertises native turn steering. */
  readonly steeringAvailable: boolean;
  /** Harness-native selection (selection.update). */
  readonly model: string;
  readonly reasoningEffort: string;
  readonly permissionMode: string;
  readonly selectionAvailable: boolean;
}

export interface PendingSubmission {
  readonly requestId: string;
  readonly placement: "transcript" | "queued" | "steering";
  readonly time: number;
  readonly text: string;
  readonly attachments: readonly PendingSubmissionAttachment[];
}

export interface PromptError {
  readonly op: "send" | "stop";
  readonly error: RemoteFailure;
}

/** One durable event entry retained by the client history window (the DSH shape). */
export interface AwSessionEvent {
  readonly type: string;
  readonly seq: number;
  readonly time: number;
  readonly data: Record<string, unknown>;
}
export type SessionEventEntry = { readonly type: "event"; readonly event: AwSessionEvent };
/**
 * Client-only live chunk presentation (DSH 0.3 transient entry). AW folds
 * `assistant/delta` into the durable ViewModel and emits settled
 * `assistant/message` updates, so this mirror exists for contract fidelity and
 * the stock consumer; AW does not currently produce transient entries.
 */
export interface AwAssistantLiveChunkEvent {
  readonly type: "assistant/live-chunk";
  readonly seq: number;
  readonly time: number;
  readonly data: {
    readonly attemptId: string;
    readonly turn: number;
    readonly step: number;
    readonly chunk: unknown;
  };
}
export type SessionTransientEventEntry = { readonly type: "transient"; readonly event: AwAssistantLiveChunkEvent };
export type SessionEventLikeEntry = SessionEventEntry | SessionTransientEventEntry;
export type SessionEventChange =
  | { readonly kind: "replace"; readonly entries: readonly SessionEventLikeEntry[] }
  | { readonly kind: "prepend"; readonly entries: readonly SessionEventLikeEntry[] }
  | { readonly kind: "append"; readonly entries: readonly SessionEventLikeEntry[] }
  | { readonly kind: "settle-assistant"; readonly attemptId: string; readonly entry?: SessionEventEntry };

export interface SessionEventWindow {
  readonly entries: readonly SessionEventLikeEntry[];
  readonly hasMore: boolean;
  readonly revision: number;
  readonly change: SessionEventChange;
}

export interface SessionSummaryRow {
  id: string;
  title: string;
  displayTitle: string;
  cwd: string;
  running: boolean;
  blank: boolean;
  updatedAt: number;
  retainedBy: Record<string, number>;
  /**
   * Durable event seqs mirrored from the AW REST row. The fused session-status
   * adapter uses them as its seq-based read cursor (DSH turn fields are
   * synthetic seqs); they are also exposed through `projectionValues` for the
   * stock projection readers.
   */
  latestSeq: number;
  lastReadSeq: number;
  projectionValues: Record<string, unknown> & {
    harness: string;
    host: string;
    unread: number;
    latestSeq: number;
    lastReadSeq: number;
  };
}

export interface SessionListState {
  ids: string[];
  byId: Record<string, SessionSummaryRow>;
  phase: "pending" | "ready";
  projectionsBySession: Record<string, unknown>;
}

export interface SessionBinding {
  readonly sessionId: string;
  readonly session: SessionFace;
  readonly eventSource: SessionEventSource;
  readonly ctx: Record<string, unknown>;
}

export interface SessionReference {
  readonly sessionId: string;
  readonly binding: SessionBinding;
  readonly ready: Promise<SessionBinding>;
  release(): void;
}

export interface SessionRetainInfo {
  readonly referenceCount: number;
  readonly retainedBy: Record<string, number>;
  /** Positive counts of references retaining each derived facet. */
  readonly retainedFacets?: Readonly<Record<string, number>>;
  /** Positive count of references keeping the Session event connection. */
  readonly connectionCount?: number;
}

export interface SessionReferenceOptions {
  readonly source?: string;
  /** False keeps only the Session object/local state; no event connection. */
  readonly connection?: boolean;
  /** Owner-declared derived facets, for example `{ conversation: true }`. */
  readonly facets?: Readonly<Record<string, boolean>>;
  /** Optional consumer cancellation. */
  readonly signal?: AbortSignal;
}

export interface PromptContentPart {
  readonly type: string;
  [key: string]: unknown;
}

export interface SessionEventSource extends ObservableSnapshot<SessionEventWindow> {
  replace(entries: readonly SessionEventLikeEntry[], hasMore: boolean): void;
  prepend(entries: readonly SessionEventLikeEntry[], hasMore: boolean): void;
  append(entry: SessionEventLikeEntry): void;
  settleAssistant(attemptId: string, entry?: SessionEventEntry): void;
}

export interface SessionFace extends ObservableSnapshot<SessionSnapshot> {
  readonly sessionId: string;
  readonly projections: { faceOf(key: string): ObservableSnapshot<unknown> };
  beginSubmission(input: BeginSubmissionInput): SubmissionHandle;
  prompt(content: readonly PromptContentPart[], mode: "queue" | "steer", signal?: AbortSignal, requestId?: string): Promise<RemoteResult<{ accepted: true }>>;
  readAttachment(attachment: unknown): Promise<RemoteResult<{ attachment: unknown; data: Uint8Array }>>;
  updateQueue(itemId: unknown, action: unknown): Promise<RemoteResult<{ accepted: true }>>;
  /** Current harness-native selection for this face. */
  selectionSnapshot(): { model: string; reasoningEffort: string; permissionMode: string; available: boolean };
  /** Apply a model/effort/permission selection (draft locally, real session via selection.update). */
  setSelection(selection: { model?: string; reasoningEffort?: string; permissionMode?: string }): Promise<RemoteResult<{ accepted: true }>>;
  cancel(): Promise<RemoteResult<{ accepted: true }>>;
  rename(title: string): Promise<RemoteResult<{ title: string; seq: number }>>;
  loadOlder(options?: { deferConsumption?: boolean }): Promise<void>;
  /** Publish a prepared older page synchronously; false while loading, absent, or invalidated. */
  consumeOlder(): boolean;
  loadThrough(seq: number): Promise<void>;
  command(line: string): Promise<RemoteResult<{ matched: boolean }>>;
}

export interface AwSessionSelection {
  readonly model: string;
  readonly reasoningEffort: string;
  readonly permissionMode: string;
  readonly available: boolean;
}

/** Options accepted by the 0.3 `ISessions.fork` call site. */
export interface SessionForkOptions {
  readonly sessionId: string;
  readonly atSeq?: number;
  readonly increaseTitle?: boolean;
  readonly onCreated?: (childId: string) => void;
  readonly allowMigration?: boolean;
  readonly origin?: "side";
}

export interface AwSessionsService {
  /**
   * AW extension (not part of the vendored DSH ISessions contract): current
   * harness-native selection for one session, consumed by the composer picker.
   */
  selectionFor(sessionId: string): AwSessionSelection | undefined;
  /** AW extension: apply one model/effort/permission selection. */
  setSelection(
    sessionId: string,
    selection: { model?: string; reasoningEffort?: string; permissionMode?: string },
  ): Promise<RemoteResult<{ accepted: true }>>;
  readonly list: ObservableSnapshot<SessionListState>;
  readonly searchResultLimit: number;
  /**
   * AW extension: advance the server read cursor for one session. Without an
   * explicit target seq the latest known event seq is used.
   */
  markRead?(sessionId: string, seq?: number): Promise<void>;
  retain(target: unknown, options?: SessionReferenceOptions): SessionReference;
  using<T>(target: unknown, options: SessionReferenceOptions | undefined, operation: (reference: SessionReference) => T | Promise<T>): Promise<T>;
  retainInfo(sessionId: string): ObservableSnapshot<SessionRetainInfo>;
  refresh(): Promise<void>;
  forgetDraft?(realSessionId: string): void;
  search(query: string, signal?: AbortSignal): Promise<RemoteResult<{ items: unknown[]; hasMore: boolean }>>;
  /** v2 services decide approvals through the WTP v2 respond_notice command. */
  decideNotice?(noticeId: string, optionId: string, revision: number): Promise<void>;
  create(request?: { workspaceId?: string; cwd?: string; sessionId?: string; agentPreset?: string }): Promise<string>;
  fork?(request: SessionForkOptions): Promise<string>;
  /** AW has no subagent sessions: always undefined (a plain session address). */
  subagentAddress?(sessionId: string): undefined;
  refreshProjections(sessionId: string): Promise<void>;
  binding(sessionId: string): SessionBinding | undefined;
  scope(sessionId: string): Record<string, unknown> | undefined;
  scopeOf(owner: unknown): string | undefined;
  sessionOf(owner: unknown): SessionFace | undefined;
}

export interface AwSessionsOptions {
  /** Build the Agent-scoped Cordis context carried by `SessionBinding.ctx`. */
  scope?(sessionId: string): Record<string, unknown>;
  /** Surface notices returned by a session open (create-time approvals). */
  onNotice?(notice: AwNotice): void;
  /**
   * Bounded retries for a transient open failure (Connector restart, Host
   * briefly offline). A non-retryable failure (for example 401) surfaces
   * immediately instead of spinning (FR-D8). Default 8.
   */
  openRetries?: number;
  /** Delay between open retries in ms. Default 2500. */
  openRetryDelayMs?: number;
}

/* ------------------------------------------------------------------ */
/* Observables                                                        */
/* ------------------------------------------------------------------ */

class SnapshotSource<T> implements ObservableSnapshot<T> {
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

  /** Publish a new snapshot to every listener (subclasses and the session face write through this). */
  publish(next: T): void {
    this.value = next;
    for (const listener of this.listeners) listener();
  }
}/** Mutable contiguous event window: replace / prepend / append, one publish each. */
export class MutableEventWindow extends SnapshotSource<SessionEventWindow> implements SessionEventSource {
  constructor() {
    super({ entries: [], hasMore: false, revision: 0, change: { kind: "replace", entries: [] } });
  }

  replace(entries: readonly SessionEventLikeEntry[], hasMore: boolean): void {
    this.publish({ entries, hasMore, revision: this.getSnapshot().revision + 1, change: { kind: "replace", entries } });
  }

  prepend(entries: readonly SessionEventLikeEntry[], hasMore: boolean): void {
    if (entries.length === 0 && this.getSnapshot().hasMore === hasMore) return;
    const merged = [...entries, ...this.getSnapshot().entries];
    this.publish({ entries: merged, hasMore, revision: this.getSnapshot().revision + 1, change: { kind: "prepend", entries } });
  }

  append(entry: SessionEventLikeEntry): void {
    this.publish({ entries: [...this.getSnapshot().entries, entry], hasMore: this.getSnapshot().hasMore, revision: this.getSnapshot().revision + 1, change: { kind: "append", entries: [entry] } });
  }

  /** Append a contiguous live tail with one publish (one revision). */
  appendMany(entries: readonly SessionEventLikeEntry[]): void {
    if (entries.length === 0) return;
    this.publish({ entries: [...this.getSnapshot().entries, ...entries], hasMore: this.getSnapshot().hasMore, revision: this.getSnapshot().revision + 1, change: { kind: "append", entries } });
  }

  /**
   * Replace one attempt's transient rows with its durable settlement
   * (DSH 0.3 `settleAssistant`): drops transient entries for the attempt and
   * inserts the durable entry in seq order.
   */
  settleAssistant(attemptId: string, entry?: SessionEventEntry): void {
    const current = this.getSnapshot();
    const entries = current.entries.filter(
      (candidate) => candidate.type !== "transient" || candidate.event.data.attemptId !== attemptId,
    );
    if (entry !== undefined && !entries.some((candidate) => candidate.event.seq === entry.event.seq)) {
      const index = entries.findIndex((candidate) => candidate.event.seq > entry.event.seq);
      if (index < 0) entries.push(entry);
      else entries.splice(index, 0, entry);
    }
    this.publish({
      entries,
      hasMore: current.hasMore,
      revision: current.revision + 1,
      change: { kind: "settle-assistant", attemptId, ...(entry === undefined ? {} : { entry }) },
    });
  }
}
