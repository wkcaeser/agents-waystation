// AW Notice (approval / question) -> DSH approval presentation.
//
// Transport ruling: the decision is submitted over WTP
// `CommandFrame{ RespondNotice: { notice_id, notice_revision, option_id,
// response_json } }` — the shipped protocol, Server and Connector path. An
// earlier design sketched `POST /api/v1/notices/{id}/decide`, but that route
// does not exist in the current Server and will not be added this round, so
// this module NEVER fetches: the submit call is injected (`DecideNotice`,
// normally the `AwClient` `decideNotice` method) and the latest notice is
// re-read through an injected `refresh` (the timeline/WTP snapshot).
//
// Responsibilities kept here:
//   1. Notice payload -> card model (tolerant: unknown fields never throw);
//   2. revision conflict -> refresh the latest revision -> retry exactly once;
//   3. cross-device convergence: a newer revision wins, a resolved/expired/
//      cancelled notice never reopens from a stale `open` copy;
//   4. explicit expired/cancelled/unsupported presentation (no silent vanish);
//   5. Notice -> DSH `approval/request` bridge payload for the remote bus.

import { t } from "../i18n";

/** Lifecycle of one notice as presented to the client. */
export type AwNoticeStatus = 'open' | 'resolved' | 'expired' | 'cancelled' | 'unknown';

/** One adapter-defined answer offered by a notice. */
export interface AwNoticeOption {
  readonly id: string;
  readonly label: string;
  readonly style?: string;
}

/** Client-side notice model (approval card input). */
export interface AwNotice {
  readonly noticeId: string;
  readonly revision: number;
  readonly status: AwNoticeStatus;
  readonly statusRaw: string;
  readonly kind: string;
  readonly title: string;
  readonly body: string;
  readonly options: readonly AwNoticeOption[];
  readonly details: Record<string, unknown>;
  readonly createdAt: string;
  readonly expiresAt: string;
  readonly resolvedOptionId: string;
  readonly resolvedAt: string;
  readonly resolvedByDeviceId: string;
  /** Session the notice belongs to, when it arrived through a timeline row. */
  readonly sessionId?: string;
}

/** Result of parsing one untrusted notice payload. */
export type AwNoticeParse =
  | { readonly ok: true; readonly notice: AwNotice; readonly raw: Record<string, unknown> }
  | { readonly ok: false; readonly reason: string; readonly raw: unknown };

/** Error codes a notice decision can surface, mapped from WTP command failures. */
export type AwNoticeErrorCode =
  | 'revision_conflict'
  | 'not_open'
  | 'not_found'
  | 'invalid_option'
  | 'unsupported_capability'
  | 'expired'
  | 'cancelled'
  | 'result_unknown'
  | 'connection_closed'
  | 'host_offline'
  | 'unknown';

/** Normalized decision failure with user-facing copy. */
export interface AwNoticeError {
  readonly code: AwNoticeErrorCode;
  readonly message: string;
  readonly retryable: boolean;
  readonly requiresRefresh: boolean;
  readonly readonly: boolean;
  readonly detail?: string;
}

/** Injected submit path (`AwClient.decideNotice`, WTP RespondNotice). */
export type DecideNotice = (
  noticeId: string,
  optionId: string,
  revision: number,
  responseJson?: string,
) => Promise<void>;

/** Injected re-read of the latest notice state. */
export type RefreshNotice = (noticeId: string) => Promise<AwNotice | null>;

/** Injected approval event bus (DSH `remote` event emitter). */
export type ApprovalEventBus = (name: 'approval/request', payload: AwApprovalRequest) => void;

/** DSH-shaped approval request payload for the remote event bus. */
export interface AwApprovalRequest {
  readonly kind: 'approval/request';
  readonly sessionId: string;
  /** Stable identity of one notice revision; a change remounts the card. */
  readonly requestKey: string;
  readonly toolName: string;
  readonly callId?: string;
  readonly reason?: string;
  readonly displayReason?: { readonly en: string; readonly [locale: string]: string };
  readonly notice: AwNotice;
  readonly answer: (optionId: string, responseJson?: string) => Promise<DecideNoticeOutcome>;
}

/** Terminal/observable outcome of one decision attempt. */
export type DecideNoticeOutcome =
  | { readonly kind: 'decided'; readonly notice: AwNotice; readonly attempts: number }
  | { readonly kind: 'conflict'; readonly notice: AwNotice; readonly attempts: number; readonly message: string }
  | { readonly kind: 'not-actionable'; readonly notice: AwNotice; readonly message: string }
  | { readonly kind: 'error'; readonly notice: AwNotice; readonly error: AwNoticeError; readonly attempts: number };

export interface DecideNoticeInput {
  readonly notice: AwNotice;
  readonly optionId: string;
  readonly responseJson?: string;
  readonly decide: DecideNotice;
  readonly refresh: RefreshNotice;
  /** Clock override for expiry checks (tests). */
  readonly now?: number;
  /** Observes the conflict/retry transition (logging, UI notice). */
  readonly onRetry?: (info: { readonly fromRevision: number; readonly toRevision: number }) => void;
}

/** Capability gate input: the project's harness capability record. */
export interface ApprovalCapabilities {
  readonly approve?: boolean;
  readonly approvals?: boolean;
  readonly permission?: boolean;
  readonly permissions?: boolean;
  readonly question?: boolean;
  readonly questions?: boolean;
}

/** Question field used by `kind=question` notices (form rendering). */
export interface AwNoticeQuestionField {
  readonly name: string;
  readonly label: string;
  readonly type: 'input' | 'textarea' | 'select';
  readonly required: boolean;
  readonly options: readonly string[];
}

const KNOWN_STATUSES: ReadonlySet<string> = new Set(['open', 'resolved', 'expired', 'cancelled']);
const QUESTION_SUBMIT_OPTION_ID = 'submit';

function asRecord(value: unknown): Record<string, unknown> | null {
  if (value === null || typeof value !== 'object' || Array.isArray(value)) return null;
  return value as Record<string, unknown>;
}

function str(value: unknown): string {
  if (typeof value === 'string') return value;
  if (typeof value === 'number' && Number.isFinite(value)) return String(value);
  if (typeof value === 'boolean') return value ? 'true' : 'false';
  return '';
}

function trim(value: unknown): string {
  return str(value).trim();
}

function nonNegativeInteger(value: unknown, fallback: number): number {
  const raw = typeof value === 'bigint' ? Number(value) : typeof value === 'number' ? value : typeof value === 'string' ? Number(value) : NaN;
  if (Number.isSafeInteger(raw) && raw >= 0) return raw;
  return Number.isSafeInteger(fallback) && fallback >= 0 ? fallback : 0;
}

/**
 * Parse one notice option list, dropping entries without an id.
 * @param value - untrusted options payload.
 * @returns options in source order.
 */
export function parseNoticeOptions(value: unknown): AwNoticeOption[] {
  if (!Array.isArray(value)) return [];
  const seen = new Set<string>();
  const options: AwNoticeOption[] = [];
  for (const entry of value) {
    const record = asRecord(entry);
    if (record === null) continue;
    const id = trim(record.id);
    if (id === '' || seen.has(id)) continue;
    seen.add(id);
    const label = trim(record.label) || id;
    const style = trim(record.style);
    options.push({ id, label, ...(style !== '' ? { style } : {}) });
  }
  return options;
}

/**
 * Parse question fields from a notice's `details`, tolerantly.
 * @param details - notice details object.
 * @returns normalized fields (empty for non-question notices).
 */
export function parseNoticeQuestionFields(details: Record<string, unknown>): AwNoticeQuestionField[] {
  const raw = details.fields ?? details.questions;
  const fields: AwNoticeQuestionField[] = [];
  const seen = new Set<string>();
  const push = (field: AwNoticeQuestionField) => {
    if (field.name === '' || seen.has(field.name)) return;
    seen.add(field.name);
    fields.push(field);
  };
  const fromRecord = (nameHint: string, value: unknown, requiredHint = false): AwNoticeQuestionField | null => {
    const record = asRecord(value);
    if (record === null) return null;
    const name = trim(record.name) || trim(record.id) || trim(record.key) || nameHint.trim();
    if (name === '') return null;
    const rawOptions = record.options ?? record.choices ?? record.enum;
    const options = Array.isArray(rawOptions)
      ? rawOptions
          .map((option) => (typeof option === 'string' ? option.trim() : trim(asRecord(option)?.value ?? asRecord(option)?.id) || trim(asRecord(option)?.label)))
          .filter((option): option is string => option !== '')
      : [];
    const declared = trim(record.type).toLowerCase();
    const declaredFormat = trim(record.format).toLowerCase();
    const type = declared === 'textarea' || declared === 'multiline' || declared === 'long_text' || declaredFormat === 'textarea' || declaredFormat === 'multiline'
      ? 'textarea'
      : options.length > 0 || declared === 'select' || declared === 'enum' || record.choices !== undefined || record.enum !== undefined
        ? 'select'
        : 'input';
    return {
      name,
      label: trim(record.label) || trim(record.title) || trim(record.question) || name,
      type: type as AwNoticeQuestionField['type'],
      required: record.required === true || requiredHint,
      options,
    };
  };

  if (Array.isArray(raw)) {
    for (const entry of raw) {
      if (typeof entry === 'string') {
        push({ name: entry.trim(), label: entry.trim(), type: 'input', required: false, options: [] });
        continue;
      }
      const field = fromRecord('', entry);
      if (field !== null) push(field);
    }
    return fields;
  }

  const map = asRecord(raw);
  if (map === null) return fields;
  if (trim(map.type).toLowerCase() === 'object') {
    const properties = asRecord(map.properties);
    if (properties === null) return fields;
    const required = Array.isArray(map.required) ? map.required.filter((entry): entry is string => typeof entry === 'string') : [];
    for (const [name, property] of Object.entries(properties)) {
      const field = fromRecord(name, property, required.includes(name));
      if (field !== null) push(field);
    }
    return fields;
  }
  for (const [name, property] of Object.entries(map)) {
    const field = fromRecord(name, property);
    if (field !== null) push(field);
  }
  return fields;
}

/**
 * Parse one untrusted notice payload into the card model.
 * @param payload - object payload, or its JSON text.
 * @param fallbackRevision - revision to use when the payload omits one (the timeline row's revision).
 * @returns parse result; malformed payloads return a readable reason instead of throwing.
 */
export function parseAwNotice(payload: unknown, fallbackRevision = 0): AwNoticeParse {
  let value = payload;
  if (typeof value === 'string') {
    if (value.trim() === '') return { ok: false, reason: 'notice payload is empty', raw: value };
    try {
      value = JSON.parse(value);
    } catch {
      return { ok: false, reason: 'notice payload is not valid JSON', raw: value };
    }
  }
  const root = asRecord(value);
  if (root === null) return { ok: false, reason: 'notice payload is not an object', raw: value };
  // Timeline notice rows may nest the server snapshot under `notice`.
  const record = asRecord(root.notice) ?? root;
  const noticeId = trim(record.noticeId) || trim(root.noticeId);
  if (noticeId === '') return { ok: false, reason: 'noticeId is missing', raw: root };

  const statusRaw = trim(record.status).toLowerCase();
  const status: AwNoticeStatus = KNOWN_STATUSES.has(statusRaw) ? (statusRaw as AwNoticeStatus) : 'unknown';
  const details = asRecord(record.details) ?? {};
  const notice: AwNotice = {
    noticeId,
    revision: nonNegativeInteger(record.revision ?? root.revision, fallbackRevision),
    status,
    statusRaw,
    kind: trim(record.kind).toLowerCase() || 'unknown',
    title: str(record.title),
    body: str(record.body),
    options: parseNoticeOptions(record.options),
    details,
    createdAt: trim(record.createdAt),
    expiresAt: trim(record.expiresAt),
    resolvedOptionId: trim(record.resolvedOptionId),
    resolvedAt: trim(record.resolvedAt),
    resolvedByDeviceId: trim(record.resolvedByDeviceId),
    ...(trim(root.sessionId) !== '' ? { sessionId: trim(root.sessionId) } : {}),
  };
  return { ok: true, notice, raw: record };
}

/**
 * Parse a timeline `notice` item into the card model.
 * @param item - `{ payloadJson, revision, sessionId? }` structural item.
 * @returns parse result.
 */
export function parseAwNoticeItem(item: {
  payloadJson?: string;
  revision?: bigint | number | string;
  sessionId?: string;
}): AwNoticeParse {
  const fallback = typeof item.revision === 'bigint' ? Number(item.revision) : typeof item.revision === 'number' ? item.revision : Number(item.revision ?? 0);
  const parsed = parseAwNotice(item.payloadJson ?? '', Number.isFinite(fallback) ? fallback : 0);
  if (!parsed.ok || item.sessionId === undefined || item.sessionId === '') return parsed;
  return { ok: true, notice: { ...parsed.notice, sessionId: item.sessionId }, raw: parsed.raw };
}

/**
 * @param notice - notice model.
 * @param now - epoch ms.
 * @returns whether the wall-clock expiry has passed for an open notice.
 */
export function noticeIsExpired(notice: AwNotice, now = Date.now()): boolean {
  if (notice.status === 'expired') return true;
  if (notice.status !== 'open' || notice.expiresAt === '') return false;
  const expires = Date.parse(notice.expiresAt);
  return Number.isFinite(expires) && expires <= now;
}

/**
 * @param notice - notice model.
 * @param now - epoch ms.
 * @returns the status the user should see (expiry applied to `open`).
 */
export function noticeEffectiveStatus(notice: AwNotice, now = Date.now()): AwNoticeStatus {
  if (notice.status !== 'open') return notice.status;
  return noticeIsExpired(notice, now) ? 'expired' : 'open';
}

/**
 * Options that the card renders (question notices hide the synthetic submit option).
 * @param notice - notice model.
 * @returns renderable options.
 */
export function noticeDisplayOptions(notice: AwNotice): AwNoticeOption[] {
  if (notice.kind === 'question') return notice.options.filter((option) => option.id !== QUESTION_SUBMIT_OPTION_ID);
  return [...notice.options];
}

/**
 * @param notice - notice model.
 * @param pending - whether a decision is in flight.
 * @param now - epoch ms.
 * @returns whether options must be disabled (never offered as actionable).
 */
export function noticeOptionsDisabled(notice: AwNotice, pending: boolean, now = Date.now()): boolean {
  return pending || noticeEffectiveStatus(notice, now) !== 'open';
}

/**
 * @param notice - notice model.
 * @param capabilities - harness capability record, when known.
 * @param pending - decision in flight.
 * @param now - epoch ms.
 * @returns whether the card may accept an answer.
 */
export function noticeIsActionable(
  notice: AwNotice,
  capabilities: ApprovalCapabilities | null | undefined,
  pending = false,
  now = Date.now(),
): boolean {
  if (pending || noticeEffectiveStatus(notice, now) !== 'open') return false;
  if (!approvalCapabilityEnabled(capabilities)) return false;
  if (notice.options.length > 0) return true;
  return parseNoticeQuestionFields(notice.details).length > 0;
}

/**
 * @param capabilities - harness capability record.
 * @returns whether this harness can answer approvals at all.
 */
export function approvalCapabilityEnabled(capabilities: ApprovalCapabilities | null | undefined): boolean {
  if (capabilities === null || capabilities === undefined) return false;
  return capabilities.approve === true || capabilities.approvals === true || capabilities.permission === true || capabilities.permissions === true;
}

/**
 * @param capabilities - harness capability record.
 * @returns whether this harness can answer question notices.
 */
export function questionCapabilityEnabled(capabilities: ApprovalCapabilities | null | undefined): boolean {
  if (capabilities === null || capabilities === undefined) return false;
  return capabilities.question === true || capabilities.questions === true;
}

/**
 * @param style - adapter option style.
 * @returns a CSS class hint for the option button.
 */
export function noticeOptionTone(style: string | undefined): 'primary' | 'danger' | 'secondary' | 'neutral' {
  const normalized = (style ?? '').trim().toLowerCase();
  if (normalized === 'primary' || normalized === 'danger' || normalized === 'secondary') return normalized;
  return 'neutral';
}

/** Allow/deny roles distilled from a notice's options (stock approval card input). */
export interface AwNoticeDecisionRoles {
  readonly allow?: string;
  readonly deny?: string;
  readonly always?: string;
  readonly others: readonly string[];
}

const ALLOW_TOKENS = ['accept', 'allow', 'approve', 'yes', 'ok'];
const DENY_TOKENS = ['deny', 'decline', 'reject', 'no', 'cancel'];

function looksLike(option: AwNoticeOption, tokens: readonly string[]): boolean {
  const id = option.id.toLowerCase();
  return tokens.some((token) => id === token || id.startsWith(`${token}-`) || id.startsWith(token));
}

/**
 * Split a notice's options into the allow/deny pair a stock approval card needs.
 * @param notice - notice model.
 * @returns role ids plus any remaining options the card should render verbatim.
 */
export function noticeDecisionRoles(notice: AwNotice): AwNoticeDecisionRoles {
  const options = noticeDisplayOptions(notice);
  let allow: string | undefined;
  let deny: string | undefined;
  let always: string | undefined;
  const others: string[] = [];
  for (const option of options) {
    const tone = noticeOptionTone(option.style);
    const id = option.id.toLowerCase();
    if (always === undefined && (id.includes('session') || id.includes('always') || id.includes('persist'))) {
      always = option.id;
      continue;
    }
    if (allow === undefined && (tone === 'primary' || looksLike(option, ALLOW_TOKENS))) {
      allow = option.id;
      continue;
    }
    if (deny === undefined && (tone === 'danger' || looksLike(option, DENY_TOKENS))) {
      deny = option.id;
      continue;
    }
    others.push(option.id);
  }
  return {
    ...(allow !== undefined ? { allow } : {}),
    ...(deny !== undefined ? { deny } : {}),
    ...(always !== undefined ? { always } : {}),
    others,
  };
}

/**
 * @param notice - notice model.
 * @returns short human label for the notice kind.
 */
export function noticeKindLabel(notice: Pick<AwNotice, 'kind'>): string {
  switch (notice.kind.trim().toLowerCase()) {
    case 'command_approval':
      return t('命令审批', 'Command approval');
    case 'file_change_approval':
      return t('文件修改审批', 'File change approval');
    case 'permissions':
    case 'permission':
      return t('权限请求', 'Permission request');
    case 'question':
      return t('问题', 'Question');
    default:
      return notice.kind.trim() || t('审批', 'Approval');
  }
}

/**
 * @param notice - notice model.
 * @returns the label of the resolved option, or `''`.
 */
export function noticeResolvedLabel(notice: AwNotice): string {
  if (notice.resolvedOptionId === '') return '';
  return notice.options.find((option) => option.id === notice.resolvedOptionId)?.label ?? notice.resolvedOptionId;
}

/**
 * Map an unknown decision failure to the normalized error model.
 * WTP failure codes seen on RespondNotice: `notice_not_open`, `notice_not_found`,
 * `invalid_option`, `command_expired`, `result_unknown`, `connection_closed`,
 * `host_offline`, `unsupported_capability`; a 409/revision_conflict shape is
 * accepted too.
 * @param error - thrown value or failure object.
 * @returns normalized error.
 */
export function classifyNoticeError(error: unknown): AwNoticeError {
  const record = asRecord(error);
  const detail =
    (record !== null ? trim(record.message) || trim(record.detail) : '') ||
    (typeof error === 'string' ? error.trim() : '') ||
    (error instanceof Error ? error.message : '');
  const rawCode = record !== null ? trim(record.code) || trim(record.status) || trim(record.reason) : '';
  const status = record !== null ? Number(record.status) : NaN;
  const code = rawCode.toLowerCase();

  if (status === 409 || code === '409' || code === 'revision_conflict' || code === 'conflict') {
    return { code: 'revision_conflict', message: t('审批已被其他设备更新，正在刷新最新状态…', 'This approval was updated on another device. Refreshing the latest state…'), retryable: true, requiresRefresh: true, readonly: false, ...(detail !== '' ? { detail } : {}) };
  }
  switch (code) {
    case 'notice_not_open':
      return { code: 'not_open', message: t('审批已被处理或状态已变化，请刷新会话确认。', 'This approval was already handled or changed state. Refresh the session to confirm.'), retryable: false, requiresRefresh: true, readonly: false, ...(detail !== '' ? { detail } : {}) };
    case 'notice_not_found':
      return { code: 'not_found', message: t('未找到该审批，可能已被清理。', 'This approval was not found; it may have been cleaned up.'), retryable: false, requiresRefresh: true, readonly: false, ...(detail !== '' ? { detail } : {}) };
    case 'invalid_option':
      return { code: 'invalid_option', message: t('该审批选项无效，请重新选择。', 'That approval option is invalid. Please choose again.'), retryable: true, requiresRefresh: false, readonly: false, ...(detail !== '' ? { detail } : {}) };
    case 'unsupported_capability':
      return { code: 'unsupported_capability', message: t('当前 Harness 不支持审批操作，卡片保持只读。', 'The current Harness does not support approvals; the card stays read-only.'), retryable: false, requiresRefresh: false, readonly: true, ...(detail !== '' ? { detail } : {}) };
    case 'command_expired':
      return { code: 'expired', message: t('审批响应已过期，请重新作答。', 'The approval response expired. Please respond again.'), retryable: true, requiresRefresh: false, readonly: false, ...(detail !== '' ? { detail } : {}) };
    case 'result_unknown':
      return { code: 'result_unknown', message: t('审批结果未知，请刷新确认，避免重复提交。', 'The approval result is unknown. Refresh to confirm and avoid submitting twice.'), retryable: false, requiresRefresh: true, readonly: false, ...(detail !== '' ? { detail } : {}) };
    case 'connection_closed':
      return { code: 'connection_closed', message: t('连接已断开，暂时无法作答；请在重连后重试。', 'The connection is closed, so you cannot respond right now. Try again after reconnecting.'), retryable: true, requiresRefresh: false, readonly: false, ...(detail !== '' ? { detail } : {}) };
    case 'host_offline':
      return { code: 'host_offline', message: t('Host 离线，审批暂时无法送达；恢复后可重新作答。', 'The Host is offline, so the approval cannot be delivered right now. Respond again once it is back.'), retryable: true, requiresRefresh: false, readonly: false, ...(detail !== '' ? { detail } : {}) };
    default:
      return {
        code: 'unknown',
        message: detail !== '' ? detail : t('审批响应失败，请稍后重试。', 'Failed to submit the approval response. Please try again later.'),
        retryable: true,
        requiresRefresh: false,
        readonly: false,
        ...(detail !== '' ? { detail } : {}),
      };
  }
}

/**
 * Submit one decision, recovering exactly once from a revision conflict.
 *
 * Flow: submit with the card's revision -> on conflict, re-read the notice ->
 * when the refreshed notice is still open at a newer revision, retry ONCE ->
 * a second conflict is reported to the caller instead of looping.
 * @param input - notice, option, injected submit/refresh, clock.
 * @returns the observable outcome for the UI.
 */
export async function decideNotice(input: DecideNoticeInput): Promise<DecideNoticeOutcome> {
  const now = input.now ?? Date.now();
  const status = noticeEffectiveStatus(input.notice, now);
  if (status !== 'open') {
    return {
      kind: 'not-actionable',
      notice: input.notice,
      message:
        status === 'expired'
          ? t('审批已过期，无法作答。', 'This approval has expired and can no longer be answered.')
          : status === 'cancelled'
            ? t('审批已取消，无法作答。', 'This approval was cancelled and can no longer be answered.')
            : t('审批已处理，无法再次作答。', 'This approval was already handled and can no longer be answered.'),
    };
  }

  const first = await submitOnce(input, input.notice);
  // WTP has no 409: the Connector answers `notice_not_open` for both a stale
  // revision and an already-decided notice, so both are recoverable by
  // re-reading the latest state (and only then retried once).
  const recoverable = first.kind === 'error' && (first.error.code === 'revision_conflict' || first.error.code === 'not_open');
  if (!recoverable) return first;

  // Conflict: refresh, then retry once against the latest revision.
  let latest: AwNotice | null = null;
  try {
    latest = await input.refresh(input.notice.noticeId);
  } catch {
    latest = null;
  }
  const refreshed = latest ?? input.notice;
  if (latest === null) {
    return { kind: 'error', notice: input.notice, error: first.error, attempts: 1 };
  }
  if (noticeEffectiveStatus(latest, now) !== 'open') {
    return {
      kind: 'not-actionable',
      notice: latest,
      message: t('审批已被其他设备处理，卡片已更新为最终状态。', 'Another device handled this approval; the card now shows the final state.'),
    };
  }
  if (latest.revision === input.notice.revision) {
    // The server still reports the same revision: surface the conflict instead
    // of hammering the command channel with an identical payload.
    return {
      kind: 'conflict',
      notice: latest,
      attempts: 1,
      message: t('审批版本冲突，刷新后版本未变化，请稍后重试。', 'The approval revision conflicts and did not change after refresh. Please try again later.'),
    };
  }
  input.onRetry?.({ fromRevision: input.notice.revision, toRevision: latest.revision });
  const second = await submitOnce(input, refreshed);
  if (second.kind === 'error' && second.error.code === 'revision_conflict') {
    return {
      kind: 'conflict',
      notice: refreshed,
      attempts: 2,
      message: t('审批版本再次冲突，请刷新会话后重试。', 'The approval revision conflicted again. Refresh the session and try again.'),
    };
  }
  return { ...second, attempts: 2 } as DecideNoticeOutcome;
}

async function submitOnce(input: DecideNoticeInput, notice: AwNotice): Promise<DecideNoticeOutcome> {
  try {
    await input.decide(notice.noticeId, input.optionId, notice.revision, input.responseJson);
    return { kind: 'decided', notice, attempts: 1 };
  } catch (error) {
    return { kind: 'error', notice, error: classifyNoticeError(error), attempts: 1 };
  }
}

/**
 * Fold one incoming notice revision into the client's notice map.
 *
 * Convergence rules (cross-device): the higher revision always wins; at the
 * same revision a terminal status (resolved/expired/cancelled) beats `open`, so
 * a decision observed on another device is never reopened by a stale copy.
 * @param current - notice currently held, if any.
 * @param incoming - notice that just arrived.
 * @returns the notice to keep.
 */
export function mergeAwNotice(current: AwNotice | null | undefined, incoming: AwNotice): AwNotice {
  if (current === null || current === undefined) return incoming;
  if (incoming.revision > current.revision) return incoming;
  if (incoming.revision < current.revision) return current;
  if (current.status === 'open' && incoming.status !== 'open') return incoming;
  // Same revision, same terminality: prefer richer resolved metadata.
  if (incoming.resolvedOptionId !== '' && current.resolvedOptionId === '') return incoming;
  return current;
}

/**
 * Upsert a notice into a list, preserving list order.
 * @param notices - current list.
 * @param incoming - notice that just arrived.
 * @returns a new list (or the same reference when nothing changed).
 */
export function upsertAwNotice(notices: readonly AwNotice[], incoming: AwNotice): AwNotice[] {
  const index = notices.findIndex((notice) => notice.noticeId === incoming.noticeId);
  if (index < 0) return [...notices, incoming];
  const merged = mergeAwNotice(notices[index], incoming);
  if (merged === notices[index]) return notices as AwNotice[];
  const next = [...notices];
  next[index] = merged;
  return next;
}

/**
 * @param notice - notice model.
 * @returns whether the notice is still waiting for an answer.
 */
export function noticeIsOpen(notice: AwNotice, now = Date.now()): boolean {
  return noticeEffectiveStatus(notice, now) === 'open';
}

/** Structural view of the `AwClient` notice row (avoids a runtime import). */
export interface AwClientNoticeLike {
  readonly noticeId: string;
  readonly sessionId?: string;
  readonly revision: number;
  readonly kind: string;
  readonly title: string;
  readonly body?: string;
  readonly options?: ReadonlyArray<{ readonly id: string; readonly label: string; readonly kind?: string }>;
  readonly expiresAt?: number;
  readonly createdAt?: number;
  readonly status?: string;
  readonly resolved?: { readonly optionId: string; readonly by?: string };
  /** Adapter-defined payload (a DSH question notice carries `questions` here). */
  readonly details?: Record<string, unknown>;
}

function isoFromEpoch(value: number | undefined): string {
  if (value === undefined || !Number.isFinite(value) || value <= 0) return '';
  return new Date(value).toISOString();
}

/**
 * Adapt the normalized `AwClient` notice row to the card model.
 *
 * The notice row uses epoch numbers and a separate `resolved.optionId`; the card
 * model uses ISO strings and a flat `resolvedOptionId`. Status falls back to
 * resolved → `resolved`, otherwise `open`.
 * @param notice - normalized notice row.
 * @returns card model.
 */
export function noticeFromAwClient(notice: AwClientNoticeLike): AwNotice {
  const statusRaw = (notice.status ?? (notice.resolved !== undefined ? 'resolved' : 'open')).trim().toLowerCase();
  const status: AwNoticeStatus = KNOWN_STATUSES.has(statusRaw) ? (statusRaw as AwNoticeStatus) : 'unknown';
  return {
    noticeId: notice.noticeId,
    revision: nonNegativeInteger(notice.revision, 0),
    status,
    statusRaw,
    kind: (notice.kind ?? '').trim().toLowerCase() || 'unknown',
    title: notice.title ?? '',
    body: notice.body ?? '',
    options: (notice.options ?? []).map((option) => ({
      id: option.id,
      label: option.label || option.id,
      ...(option.kind !== undefined && option.kind !== '' ? { style: option.kind } : {}),
    })),
    details: notice.details ?? {},
    createdAt: isoFromEpoch(notice.createdAt),
    expiresAt: isoFromEpoch(notice.expiresAt),
    resolvedOptionId: notice.resolved?.optionId ?? '',
    resolvedAt: '',
    resolvedByDeviceId: notice.resolved?.by ?? '',
    ...(notice.sessionId !== undefined && notice.sessionId !== '' ? { sessionId: notice.sessionId } : {}),
  };
}

/**
 * Build the DSH approval request payload for one notice.
 * @param notice - notice model.
 * @param answer - callback performing the decision (usually `decideNotice` bound to this notice).
 * @param sessionId - owning session id; defaults to the notice's own session.
 * @returns the payload handed to the remote event bus.
 */
export function toApprovalRequest(notice: AwNotice, answer: AwApprovalRequest['answer'], sessionId?: string): AwApprovalRequest {
  const request: AwApprovalRequest = {
    kind: 'approval/request',
    sessionId: sessionId ?? notice.sessionId ?? '',
    requestKey: `${notice.noticeId}:${notice.revision}`,
    toolName: noticeKindLabel(notice),
    reason: notice.body || notice.title,
    notice,
    answer,
  };
  const callId = trim(notice.details.callId) || trim(notice.details.toolCallId);
  if (callId !== '') return { ...request, callId };
  return request;
}

/**
 * Emit `approval/request` for every actionable notice of a session.
 * @param bus - remote event emitter.
 * @param notices - current notices.
 * @param answer - per-notice answer callback factory.
 * @param capabilities - harness capability record; a harness without approval support stays silent.
 * @param now - epoch ms.
 * @returns the requests emitted.
 */
export function dispatchApprovalRequests(
  bus: ApprovalEventBus,
  notices: readonly AwNotice[],
  answer: (notice: AwNotice) => AwApprovalRequest['answer'],
  capabilities: ApprovalCapabilities | null | undefined,
  now = Date.now(),
): AwApprovalRequest[] {
  if (!approvalCapabilityEnabled(capabilities)) return [];
  const emitted: AwApprovalRequest[] = [];
  for (const notice of notices) {
    if (!noticeIsOpen(notice, now)) continue;
    const request = toApprovalRequest(notice, answer(notice));
    bus('approval/request', request);
    emitted.push(request);
  }
  return emitted;
}

/** Presentation state of one notice card. */
export type AwApprovalCardState = 'open' | 'pending' | 'resolved' | 'expired' | 'cancelled' | 'readonly' | 'unknown';

/**
 * @param notice - notice model.
 * @param options - pending flag, capability record, clock.
 * @returns the state the card renders (greyed-out for terminal states).
 */
export function approvalCardState(
  notice: AwNotice,
  options: { readonly pending?: boolean; readonly capabilities?: ApprovalCapabilities | null; readonly now?: number } = {},
): AwApprovalCardState {
  const status = noticeEffectiveStatus(notice, options.now ?? Date.now());
  if (options.pending === true && status === 'open') return 'pending';
  if (status === 'resolved') return 'resolved';
  if (status === 'expired') return 'expired';
  if (status === 'cancelled') return 'cancelled';
  if (status === 'open' && !approvalCapabilityEnabled(options.capabilities)) return 'readonly';
  if (status === 'open') return 'open';
  return 'unknown';
}

/**
 * User-facing explanation for a terminal card state.
 * @param state - card state.
 * @returns one line of copy (empty for actionable states).
 */
export function approvalStateMessage(state: AwApprovalCardState): string {
  switch (state) {
    case 'resolved':
      return t('该审批已处理', 'This approval has been handled');
    case 'expired':
      return t('该审批已过期', 'This approval has expired');
    case 'cancelled':
      return t('该审批已取消', 'This approval has been cancelled');
    case 'readonly':
      return t('当前 Harness 不支持审批操作（只读）', 'The current Harness does not support approvals (read-only)');
    case 'pending':
      return t('正在提交…', 'Submitting…');
    default:
      return '';
  }
}
