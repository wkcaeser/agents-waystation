import type { AwAskQuestion } from '../services/aw-questions'

export interface AwQuestionNoticeView {
  readonly sessionId: string
  readonly noticeId: string
  readonly revision: number
  readonly title: string
  readonly questions: readonly AwAskQuestion[]
}

/** Pending question notices, oldest first; the sheet shows the newest. */
export interface AwQuestionSheetState {
  readonly entries: readonly AwQuestionNoticeView[]
}

/**
 * Tiny module-scope store for answerable question notices (no new framework).
 * Notices are keyed by `noticeId`; `remove` also drops older revisions, so a
 * decision sent for revision N never removes a re-raised revision N+1.
 */
export interface AwQuestionSheetStore {
  getSnapshot(): AwQuestionSheetState
  subscribe(listener: () => void): () => void
  /** Offer a raw notice; true when it is an answerable `kind=question` notice. */
  offer(raw: unknown): boolean
  /** Drop the sheet for a notice (decided locally or resolved server-side). */
  remove(sessionId: string, noticeId: string, revision?: number): void
}

export interface RemoteApprovalOptions {
  /** Protocol-v2 decision path (respond_notice over WTP v2). */
  decideNotice(noticeId: string, optionId: string, revision: number, responseJson?: string): Promise<void>;
  /** Answerable DSH question notices are rendered by the AW sheet here. */
  questionSheets?: AwQuestionSheetStore;
  /** AW asset store upload for the stock attachment surface. */
  uploadAsset(file: File): Promise<{ assetId: string; url: string }>;
  sessions: {
    scope(sessionId: string): Record<string, unknown> | undefined;
    scopeForNotice?(sessionId: string): Record<string, unknown> | undefined;
    abortDraft?(sessionId: string): void;
    stopSession?(sessionId: string): Promise<void>;
  };
}

/**
 * Map the stock outcome (`allowed-once` / `rejected`) onto the adapter's
 * actual option id: AW notices are adapter-defined (`allow/deny`,
 * `accept/decline`, ...), so labels and ids are both consulted.
 */
export function chooseNoticeOption(notice: { options: ReadonlyArray<{ id: string; label: string }> }, outcome: string): string {
  const allow = outcome.startsWith('allow');
  const patterns = allow
    ? [/allow/i, /accept/i, /approve/i, /允许/i, /同意/i]
    : [/deny/i, /reject/i, /decline/i, /refuse/i, /拒绝/i];
  for (const pattern of patterns) {
    const match = notice.options.find((option) => pattern.test(option.id) || pattern.test(option.label));
    if (match !== undefined) return match.id;
  }
  const fallback = allow ? notice.options[0] : notice.options[notice.options.length - 1];
  return fallback?.id ?? '';
}

export interface RemoteApprovalListener {
  (request: Record<string, unknown>, next: () => Promise<unknown>): Promise<unknown> | unknown;
}
