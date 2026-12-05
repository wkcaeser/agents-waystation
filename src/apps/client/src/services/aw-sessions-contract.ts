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

export interface SessionSnapshot {
  readonly sessionId: string;
  readonly pendingSubmissions: readonly PendingSubmission[];
  readonly running: boolean;
  readonly subagent: null;
  readonly removed: boolean;
  readonly openState: OpenState;
  readonly openError: RemoteFailure | null;
  readonly hasMore: boolean;
  readonly loadingOlder: boolean;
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
  readonly attachments: readonly unknown[];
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
export type SessionEventChange =
  | { readonly kind: "replace"; readonly entries: readonly SessionEventEntry[] }
  | { readonly kind: "prepend"; readonly entries: readonly SessionEventEntry[] }
  | { readonly kind: "append"; readonly entries: readonly SessionEventEntry[] };

export interface SessionEventWindow {
  readonly entries: readonly SessionEventEntry[];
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
  projectionValues: Record<string, unknown> & { harness: string; host: string; unread: number };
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
}

export interface SessionReferenceOptions {
  readonly source?: string;
  readonly signal?: AbortSignal;
}

export interface PromptContentPart {
  readonly type: string;
  [key: string]: unknown;
}

export interface SessionEventSource extends ObservableSnapshot<SessionEventWindow> {
  replace(entries: readonly SessionEventEntry[], hasMore: boolean): void;
  prepend(entries: readonly SessionEventEntry[], hasMore: boolean): void;
  append(entry: SessionEventEntry): void;
}

export interface SessionFace extends ObservableSnapshot<SessionSnapshot> {
  readonly sessionId: string;
  readonly projections: { faceOf(key: string): ObservableSnapshot<unknown> };
  beginSubmission(input: {
    mode?: "queue" | "steer";
    text: string;
    attachments?: readonly unknown[];
    onAccept?: () => void;
    onRetire?: (retirement: unknown) => void;
  }): { requestId: string; abandon(): void };
  prompt(content: readonly PromptContentPart[], mode: "queue" | "steer", signal?: AbortSignal, requestId?: string): Promise<RemoteResult<{ accepted: true }>>;
  readAttachment(attachment: unknown): Promise<RemoteResult<{ attachment: unknown; data: Uint8Array }>>;
  updateQueue(itemId: unknown, action: unknown): Promise<RemoteResult<{ accepted: true }>>;
  /** Current harness-native selection for this face. */
  selectionSnapshot(): { model: string; reasoningEffort: string; permissionMode: string; available: boolean };
  /** Apply a model/effort/permission selection (draft locally, real session via selection.update). */
  setSelection(selection: { model?: string; reasoningEffort?: string; permissionMode?: string }): Promise<RemoteResult<{ accepted: true }>>;
  cancel(): Promise<RemoteResult<{ accepted: true }>>;
  rename(title: string): Promise<RemoteResult<{ title: string; seq: number }>>;
  loadOlder(): Promise<void>;
  loadThrough(seq: number): Promise<void>;
  command(line: string): Promise<RemoteResult<{ matched: boolean }>>;
}

export interface AwSessionSelection {
  readonly model: string;
  readonly reasoningEffort: string;
  readonly permissionMode: string;
  readonly available: boolean;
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
  retain(target: unknown, options?: SessionReferenceOptions): SessionReference;
  using<T>(target: unknown, options: SessionReferenceOptions | undefined, operation: (reference: SessionReference) => T | Promise<T>): Promise<T>;
  retainInfo(sessionId: string): ObservableSnapshot<SessionRetainInfo>;
  refresh(): Promise<void>;
  forgetDraft?(realSessionId: string): void;
  search(query: string, signal?: AbortSignal): Promise<RemoteResult<{ items: unknown[]; hasMore: boolean }>>;
  /** v2 services decide approvals through the WTP v2 respond_notice command. */
  decideNotice?(noticeId: string, optionId: string, revision: number): Promise<void>;
  create(request?: { workspaceId?: string; cwd?: string; sessionId?: string; agentPreset?: string }): Promise<string>;
  fork?(request: unknown): Promise<string>;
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

  replace(entries: readonly SessionEventEntry[], hasMore: boolean): void {
    this.publish({ entries, hasMore, revision: this.getSnapshot().revision + 1, change: { kind: "replace", entries } });
  }

  prepend(entries: readonly SessionEventEntry[], hasMore: boolean): void {
    if (entries.length === 0 && this.getSnapshot().hasMore === hasMore) return;
    const merged = [...entries, ...this.getSnapshot().entries];
    this.publish({ entries: merged, hasMore, revision: this.getSnapshot().revision + 1, change: { kind: "prepend", entries } });
  }

  append(entry: SessionEventEntry): void {
    this.publish({ entries: [...this.getSnapshot().entries, entry], hasMore: this.getSnapshot().hasMore, revision: this.getSnapshot().revision + 1, change: { kind: "append", entries: [entry] } });
  }

  /** Append a contiguous live tail with one publish (one revision). */
  appendMany(entries: readonly SessionEventEntry[]): void {
    if (entries.length === 0) return;
    this.publish({ entries: [...this.getSnapshot().entries, ...entries], hasMore: this.getSnapshot().hasMore, revision: this.getSnapshot().revision + 1, change: { kind: "append", entries } });
  }
}
