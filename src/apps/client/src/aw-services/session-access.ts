/**
 * Inline session-access controls for the composer dock.
 *
 * Any existing session can be held by a local Connector task or another
 * writer. The Server exposes that state through the durable `session_access`
 * command:
 *   - empty `takeoverToken`  -> read the current owner status;
 *   - non-empty token        -> confirmed stop/takeover of that exact owner.
 * The status result is what changes the UI; a local click never flips the
 * state optimistically. A stale token is refreshed through a status read and
 * the user has to confirm again. Nothing here polls in the background, retries
 * a prompt, or retries a failed queue item: the stock queue's own Retry action
 * stays the only replay path.
 */
import {
  createElement,
  useEffect,
  useMemo,
  useRef,
  useSyncExternalStore,
  type CSSProperties,
  type ReactNode,
} from 'react'
import { t } from '../i18n'
import { getActiveSession, subscribeActiveSession } from '../session-selection'
import type { AwSessionsService, ObservableSnapshot } from '../services/aw-sessions-contract'
import type { AwV2SessionAccess } from '../services/aw-v2-client'

export type SessionAccessState =
  | 'idle'
  | 'checking'
  | 'available'
  | 'occupied'
  | 'unknown'
  | 'unsupported'
  | 'error'

export type SessionAccessNotice =
  | 'none'
  | 'takeover_stale'
  | 'takeover_failed'
  | 'still_occupied'
  | 'release_pending'

export type SessionAccessOwner = 'local' | 'external'

export interface SessionAccessSnapshot {
  readonly sessionId: string
  readonly state: SessionAccessState
  /** A status check or confirmed takeover is in flight. */
  readonly busy: boolean
  /** The inline confirmation step is open; no command has been sent yet. */
  readonly confirming: boolean
  /** A confirmed stop/takeover succeeded, not a plain status read. */
  readonly verified: boolean
  /** A verified local stop ended with `unknown` + `released: true`. */
  readonly released: boolean
  /** Verified owner of the current lock; empty when the Server did not say. */
  readonly owner: SessionAccessOwner | ''
  /** Capability token returned by the latest status read; empty means no takeover. */
  readonly takeoverToken: string
  readonly notice: SessionAccessNotice
  readonly errorCode: string
}

export const SESSION_ACCESS_INITIAL: SessionAccessSnapshot = {
  sessionId: '',
  state: 'idle',
  busy: false,
  confirming: false,
  verified: false,
  released: false,
  owner: '',
  takeoverToken: '',
  notice: 'none',
  errorCode: '',
}

/** State shown while a selected session's first status read is starting. */
export function pendingSessionAccessSnapshot(sessionId: string): SessionAccessSnapshot {
  return {
    sessionId,
    state: 'checking',
    busy: true,
    confirming: false,
    verified: false,
    released: false,
    owner: '',
    takeoverToken: '',
    notice: 'none',
    errorCode: '',
  }
}

export interface SessionAccessClient {
  sessionAccess(
    sessionId: string,
    options?: { takeoverToken?: string; timeoutMs?: number },
  ): Promise<AwV2SessionAccess>
}

export interface SessionAccessRowLike {
  readonly blank?: boolean
  readonly projectionValues?: Record<string, unknown>
}

/**
 * Resolve the real Server session id, or null when this is a new draft that
 * has not materialised yet. A materialised draft is an existing session and
 * uses its stable route id only for reading the catalog row.
 */
export function sessionAccessServerId(
  sessionId: string | null | undefined,
  materializedTarget: string | null | undefined,
): string | null {
  if (typeof sessionId !== 'string' || sessionId === '') return null
  if (!sessionId.startsWith('draft:')) return sessionId
  const target = typeof materializedTarget === 'string' ? materializedTarget.trim() : ''
  return target !== '' ? target : null
}

/** Every existing, non-blank session row gets the access controls. */
export function isSessionAccessRow(row: SessionAccessRowLike | undefined | null): boolean {
  return row !== undefined && row !== null && row.blank !== true
}

function sameSnapshot(left: SessionAccessSnapshot, right: SessionAccessSnapshot): boolean {
  return (
    left.sessionId === right.sessionId &&
    left.state === right.state &&
    left.busy === right.busy &&
    left.confirming === right.confirming &&
    left.verified === right.verified &&
    left.released === right.released &&
    left.owner === right.owner &&
    left.takeoverToken === right.takeoverToken &&
    left.notice === right.notice &&
    left.errorCode === right.errorCode
  )
}

function errorCodeOf(error: unknown): string {
  if (error !== null && typeof error === 'object') {
    const code = (error as { code?: unknown }).code
    if (typeof code === 'string' && code.trim() !== '') return code.trim()
  }
  return 'command_failed'
}

/** Takeover is offered from token presence, not from one specific status. */
export function canTakeoverSessionAccess(snapshot: SessionAccessSnapshot): boolean {
  if (snapshot.busy || snapshot.confirming) return false
  if (snapshot.state === 'idle' || snapshot.state === 'checking' || snapshot.state === 'available' || snapshot.state === 'error') {
    return false
  }
  return snapshot.takeoverToken.trim() !== ''
}

export function sessionAccessStatusLabel(snapshot: SessionAccessSnapshot): string {
  if (snapshot.busy && snapshot.state !== 'checking') {
    return snapshot.owner === 'local'
      ? t('正在停止当前任务…', 'Stopping the current task…')
      : t('正在接管会话…', 'Taking over the session…')
  }
  if (snapshot.state === 'unknown' && snapshot.released) {
    return t(
      '已停止当前任务，但无法确认是否仍有外部占用。',
      'Stop current task — external activity could not be confirmed.',
    )
  }
  switch (snapshot.state) {
    case 'checking':
      return t('正在检查会话占用…', 'Checking session lock…')
    case 'available':
      if (snapshot.verified) {
        return snapshot.owner === 'local'
          ? t('已停止当前任务：会话已解锁', 'Stop current task — session unlocked')
          : t('已接管会话：会话已解锁', 'Take over verified — session unlocked')
      }
      return t('未被占用：会话可用', 'Not occupied — session is available')
    case 'occupied':
      if (snapshot.owner === 'local') return t('Connector 正在运行任务', 'Connector task is running')
      if (snapshot.owner === 'external') return t('会话被其他客户端占用', 'Session in use by another client')
      return t('会话有活动，归属未确认', 'Session active; owner unconfirmed')
    case 'unknown':
      return t(
        '占用状态未知：无法确认是否被占用',
        'Lock status unknown — could not confirm whether the session is occupied',
      )
    case 'unsupported':
      return t('当前环境不支持检查会话占用', 'Session lock checks are not supported here')
    case 'error':
      return t('检查会话占用失败', 'Could not check the session lock')
    default:
      return ''
  }
}

export function sessionAccessNoticeLabel(snapshot: SessionAccessSnapshot): string | null {
  switch (snapshot.notice) {
    case 'takeover_stale':
      if (snapshot.state === 'error') {
        return t(
          '会话占用已变化，状态刷新失败，请重新检查。',
          'The session lock changed and the status refresh failed. Check again.',
        )
      }
      if (snapshot.state === 'available') {
        return t(
          '会话占用已变化，已刷新状态：当前未被占用。',
          'The session lock changed and status was refreshed: the session is not occupied now.',
        )
      }
      if (snapshot.takeoverToken.trim() === '') {
        return t(
          '会话占用已变化，状态已刷新；请查看当前状态。',
          'The session lock changed and status was refreshed. Review the current status.',
        )
      }
      return snapshot.owner === 'local'
        ? t(
            '会话占用已变化，状态已刷新；请重新确认停止。',
            'The session lock changed. Status was refreshed — confirm the stop again.',
          )
        : t(
            '会话占用已变化，状态已刷新；请重新确认接管。',
            'The session lock changed. Status was refreshed — confirm takeover again.',
          )
    case 'still_occupied':
      return snapshot.owner === 'local'
        ? t(
            '停止当前任务后会话仍被占用。',
            'The session is still occupied after stopping the current task.',
          )
        : t('接管后会话仍被占用。', 'The session is still occupied after takeover.')
    case 'release_pending':
      return t(
        '等待释放超时，会话仍被占用；请重新检查状态后再试。',
        'The session was not released in time. Check the status again before retrying.',
      )
    case 'takeover_failed':
      return snapshot.owner === 'local'
        ? t(
            '停止当前任务失败，请重新检查状态后再试。',
            'Could not stop the current task. Check the status again before retrying.',
          )
        : t('接管失败，请重新检查状态后再试。', 'Takeover failed. Check the status again before retrying.')
    default:
      return null
  }
}

export function sessionAccessQueueHint(snapshot: SessionAccessSnapshot, hasFailedQueueItems: boolean): string | null {
  if (!hasFailedQueueItems) return null
  if (snapshot.state === 'occupied' && !snapshot.busy) {
    return t(
      '解锁后请在队列中手动重试失败消息，不会自动重发。',
      'After unlocking, retry failed queued messages manually — they are never replayed automatically.',
    )
  }
  if (snapshot.state === 'available' && snapshot.verified) {
    return t(
      '已解锁：请在队列中手动重试失败消息，不会自动重发。',
      'Unlocked: retry failed queued messages manually — they are never replayed automatically.',
    )
  }
  return null
}

/**
 * Without a takeover token the Server cannot release this owner from here.
 * Say explicitly where the user has to release it before checking again.
 */
export function sessionAccessReleaseHint(snapshot: SessionAccessSnapshot): string | null {
  if (snapshot.busy || snapshot.state !== 'occupied' || snapshot.takeoverToken.trim() !== '') return null
  if (snapshot.owner === 'local') {
    return t(
      '当前无法在此直接停止该任务：请等待任务结束，或稍后点击“检查”。',
      'The current task cannot be stopped from here: wait for it to finish or press Check again.',
    )
  }
  if (snapshot.owner === 'external') {
    return t(
      '当前无法在此直接接管：请先在原客户端释放该会话，然后点击“检查”。',
      'Takeover is not available here: release the session in its original client, then press Check.',
    )
  }
  return t('请等待任务结束或在原客户端核实，再点击“检查”。', 'Wait for the task to finish or check the original client, then press Check.')
}

/** Running alone can come from native history. The access check must identify the Connector. */
export function hasNormalSessionStop(snapshot: SessionAccessSnapshot, running: boolean): boolean {
  return running && snapshot.state === 'occupied' && snapshot.owner === 'local' && !snapshot.busy
}

const emptySubscription = (): (() => void) => () => undefined
const getFalse = (): boolean => false

/** QueueDock and the access hint read the same durable inbox. */
export function hasFailedSessionQueueItems(inbox: unknown): boolean {
  if (inbox === null || typeof inbox !== 'object') return false
  const rows = (inbox as { readonly 'next-turn'?: unknown })['next-turn']
  return Array.isArray(rows) && rows.some((row: unknown) =>
    row !== null && typeof row === 'object' && (row as { readonly state?: unknown }).state === 'failed',
  )
}

export function sessionAccessActionLabel(snapshot: SessionAccessSnapshot): string {
  return snapshot.owner === 'local'
    ? t('停止当前任务', 'Stop current task')
    : t('接管会话', 'Take over')
}

export function sessionAccessConfirmActionLabel(snapshot: SessionAccessSnapshot): string {
  return snapshot.owner === 'local' ? t('确认停止', 'Confirm stop') : t('确认接管', 'Confirm takeover')
}

export function sessionAccessConfirmLabel(snapshot: SessionAccessSnapshot): string {
  if (snapshot.owner === 'local') {
    return t(
      '停止当前任务会中断正在运行的工作。确认停止？',
      'Stop current task will interrupt active work. Confirm stop?',
    )
  }
  return t(
    '接管会中断当前占用方正在进行的工作。确认接管？',
    'Taking over will interrupt active work by the current owner. Confirm takeover?',
  )
}

export function sessionAccessCheckLabel(snapshot: SessionAccessSnapshot): string {
  return snapshot.busy && snapshot.state === 'checking'
    ? t('检查中…', 'Checking…')
    : t('检查', 'Check')
}

export interface SessionAccessController {
  getSnapshot(): SessionAccessSnapshot
  subscribe(listener: () => void): () => void
  /** A lifecycle change can replace a stale read, never an in-flight mutation. */
  check(sessionId: string, refresh?: boolean): Promise<void>
  /** Open the explicit confirmation step; sends no command. */
  requestTakeover(): void
  /** Close the confirmation step; sends no command. */
  cancelTakeover(): void
  /** Send the stored token once, after the user confirmed. */
  confirmTakeover(): Promise<void>
  /** Leave the session access surface (selection is gone). */
  reset(): void
}

/**
 * Per-dock session access controller. It issues at most one in-flight command
 * for a session and ignores responses from an older selection.
 */
export function createSessionAccessController(client: SessionAccessClient): SessionAccessController {
  let snapshot: SessionAccessSnapshot = SESSION_ACCESS_INITIAL
  let generation = 0
  let inflight: Promise<void> | null = null
  const listeners = new Set<() => void>()

  const publish = (next: SessionAccessSnapshot): void => {
    if (sameSnapshot(snapshot, next)) return
    snapshot = next
    for (const listener of [...listeners]) listener()
  }

  const nextGeneration = (): number => {
    generation += 1
    return generation
  }

  const track = (run: Promise<void>): Promise<void> => {
    let tracked: Promise<void>
    tracked = run.finally(() => {
      if (inflight === tracked) inflight = null
    })
    inflight = tracked
    return tracked
  }

  const request = (
    sessionId: string,
    takeoverToken: string,
  ): Promise<AwV2SessionAccess> => {
    try {
      return Promise.resolve(client.sessionAccess(sessionId, { takeoverToken }))
    } catch (error) {
      return Promise.reject(error)
    }
  }

  const readStatus = (sessionId: string, gen: number, stale: boolean): Promise<void> => {
    const requestPromise = request(sessionId, '')
    const run = requestPromise.then(
      (result) => {
        if (gen !== generation) return
        publish({
          sessionId,
          state: result.status,
          busy: false,
          confirming: false,
          verified: false,
          released: false,
          owner: result.owner ?? '',
          takeoverToken: result.status === 'available' ? '' : (result.takeoverToken ?? ''),
          notice: stale ? 'takeover_stale' : 'none',
          errorCode: '',
        })
      },
      (error: unknown) => {
        if (gen !== generation) return
        publish({
          sessionId,
          state: 'error',
          busy: false,
          confirming: false,
          verified: false,
          released: false,
          owner: '',
          takeoverToken: '',
          notice: stale ? 'takeover_stale' : 'none',
          errorCode: errorCodeOf(error),
        })
      },
    )
    return track(run)
  }

  const check = (sessionId: string, refresh = false): Promise<void> => {
    const target = sessionId.trim()
    if (target === '') return Promise.resolve()
    if (snapshot.busy && snapshot.sessionId === target && inflight !== null &&
        (!refresh || snapshot.state !== 'checking')) return inflight
    const gen = nextGeneration()
    publish(pendingSessionAccessSnapshot(target))
    return readStatus(target, gen, false)
  }

  const requestTakeover = (): void => {
    if (!canTakeoverSessionAccess(snapshot)) return
    publish({ ...snapshot, confirming: true })
  }

  const cancelTakeover = (): void => {
    if (!snapshot.confirming) return
    publish({ ...snapshot, confirming: false })
  }

  const confirmTakeover = (): Promise<void> => {
    if (snapshot.busy || !snapshot.confirming || !canTakeoverSessionAccess({ ...snapshot, confirming: false })) {
      return Promise.resolve()
    }
    const target = snapshot.sessionId
    const token = snapshot.takeoverToken
    const owner = snapshot.owner
    const gen = generation
    publish({
      ...snapshot,
      busy: true,
      confirming: false,
      verified: false,
      released: false,
      notice: 'none',
      errorCode: '',
    })
    const requestPromise = request(target, token)
    const run = requestPromise.then(
      (result) => {
        if (gen !== generation) return
        if (result.status === 'available') {
          publish({
            sessionId: target,
            state: 'available',
          busy: false,
          confirming: false,
          verified: true,
          released: false,
          owner: result.owner ?? owner,
          takeoverToken: '',
          notice: 'none',
          errorCode: '',
        })
        return
      }
      const resultOwner = result.owner ?? owner
      if (result.status === 'unknown' && result.released === true && (owner === 'local' || resultOwner === 'local')) {
        // A confirmed local stop ended the Connector task, but external
        // activity could not be verified. Report the stop without claiming
        // the session is available.
        publish({
          sessionId: target,
          state: 'unknown',
          busy: false,
          confirming: false,
          verified: true,
          released: true,
          owner: 'local',
          takeoverToken: result.takeoverToken ?? '',
          notice: 'none',
          errorCode: '',
        })
        return
      }
      publish({
        sessionId: target,
        state: result.status,
        busy: false,
        confirming: false,
        verified: false,
        released: false,
        owner: resultOwner,
        takeoverToken: result.takeoverToken ?? '',
        notice: result.status === 'occupied' ? 'still_occupied' : 'takeover_failed',
        errorCode: '',
        })
      },
      (error: unknown) => {
        if (gen !== generation) return
        const code = errorCodeOf(error)
        if (code.trim().toLowerCase() === 'session_access_stale') {
          // The owner changed between the status read and the confirmation.
          // Refresh the status so the next confirmation uses a fresh token;
          // never resubmit a token without asking the user again.
          publish({
            sessionId: target,
            state: 'checking',
            busy: true,
            confirming: false,
            verified: false,
            released: false,
            owner: '',
            takeoverToken: '',
            notice: 'none',
            errorCode: '',
          })
          return readStatus(target, gen, true)
        }
        publish({
          ...snapshot,
          busy: false,
          confirming: false,
          verified: false,
          released: false,
          notice: code.trim().toLowerCase() === 'session_access_pending' ? 'release_pending' : 'takeover_failed',
          errorCode: code,
        })
      },
    )
    return track(run)
  }

  const reset = (): void => {
    generation += 1
    inflight = null
    publish(SESSION_ACCESS_INITIAL)
  }

  return {
    getSnapshot: () => snapshot,
    subscribe: (listener) => {
      listeners.add(listener)
      return () => {
        listeners.delete(listener)
      }
    },
    check,
    requestTakeover,
    cancelTakeover,
    confirmTakeover,
    reset,
  }
}

/* -------------------------------------------------------------------------- */
/* View                                                                       */
/* -------------------------------------------------------------------------- */

const ROOT_STYLE: CSSProperties = {
  display: 'inline-flex',
  flexDirection: 'column',
  gap: '4px',
  minWidth: 'min-content',
  maxWidth: '100%',
  color: 'var(--dsw-alias-label-tertiary, #8a8f98)',
  fontSize: '11px',
  lineHeight: '18px',
}

// Keep the Check control beside its status even when the stock dock also
// contains a long Harness name or the context meter. Only the text can shrink.
const CONTROL_ROW_STYLE: CSSProperties = {
  display: 'grid',
  gridTemplateColumns: 'minmax(0, max-content)',
  gridAutoColumns: 'max-content',
  gridAutoFlow: 'column',
  alignItems: 'center',
  gap: '6px',
  minWidth: 0,
}

const STATUS_STYLE: CSSProperties = {
  minWidth: 0,
  overflow: 'hidden',
  textOverflow: 'ellipsis',
  whiteSpace: 'nowrap',
}

const NOTICE_STYLE: CSSProperties = {
  color: 'var(--dsw-alias-label-secondary, #61666b)',
  whiteSpace: 'normal',
  overflowWrap: 'anywhere',
}

function actionButtonStyle(disabled: boolean, danger = false): CSSProperties {
  return {
    flex: 'none',
    height: '22px',
    padding: '0 9px',
    borderRadius: '999px',
    border: `1px solid ${
      danger
        ? 'var(--dsw-alias-state-error-primary, #c44747)'
        : 'var(--dsw-alias-border-l3, rgba(127,127,127,.35))'
    }`,
    background: 'transparent',
    color: danger
      ? 'var(--dsw-alias-state-error-primary, #c44747)'
      : 'var(--dsw-alias-label-secondary, #61666b)',
    fontFamily: 'inherit',
    fontSize: '11px',
    lineHeight: '18px',
    whiteSpace: 'nowrap',
    cursor: disabled ? 'default' : 'pointer',
    opacity: disabled ? 0.5 : 1,
  }
}

const CONFIRM_BUTTON_STYLE: CSSProperties = {
  flex: 'none',
  height: '22px',
  padding: '0 9px',
  borderRadius: '999px',
  border: '1px solid transparent',
  background: 'var(--dsw-alias-state-error-primary, #c44747)',
  color: '#fff',
  fontFamily: 'inherit',
  fontSize: '11px',
  lineHeight: '18px',
  whiteSpace: 'nowrap',
  cursor: 'pointer',
}

const HINT_STYLE: CSSProperties = {
  ...NOTICE_STYLE,
  color: 'inherit',
}

export interface SessionAccessViewProps {
  readonly snapshot: SessionAccessSnapshot
  readonly hasFailedQueueItems: boolean
  readonly onCheck: () => void
  readonly onTakeover: () => void
  readonly onConfirm: () => void
  readonly onCancel: () => void
}

/** Pure presentation of one session-access snapshot (also rendered in tests). */
export function SessionAccessView(props: SessionAccessViewProps): ReactNode {
  const { snapshot } = props
  if (snapshot.state === 'idle') return null
  const statusLabel = sessionAccessStatusLabel(snapshot)
  const shortStatus = snapshot.state === 'unknown' && !snapshot.busy && !snapshot.released
    ? t('占用状态未知', 'Lock status unknown')
    : statusLabel
  const noticeLabel = sessionAccessNoticeLabel(snapshot)
  const hint = sessionAccessQueueHint(snapshot, props.hasFailedQueueItems)
  const releaseHint = sessionAccessReleaseHint(snapshot)
  const takeover = canTakeoverSessionAccess(snapshot)
  const checkLabel = sessionAccessCheckLabel(snapshot)
  const controls: ReactNode[] = [
    createElement(
      'span',
      {
        key: 'status',
        'data-aw-session-status': snapshot.state,
        role: 'status',
        'aria-live': 'polite',
        title: statusLabel,
        style: STATUS_STYLE,
      },
      shortStatus,
    ),
    createElement(
      'button',
      {
        key: 'check',
        type: 'button',
        'data-aw-session-action': 'check',
        disabled: snapshot.busy,
        onClick: props.onCheck,
        style: actionButtonStyle(snapshot.busy),
        title: t('立即检查会话占用状态', 'Check the session lock status now'),
      },
      checkLabel,
    ),
  ]
  if (takeover) {
    controls.push(
      createElement(
        'button',
        {
          key: 'takeover',
          type: 'button',
          'data-aw-session-action': 'takeover',
          disabled: snapshot.busy,
          onClick: props.onTakeover,
          style: actionButtonStyle(snapshot.busy, true),
          title:
            snapshot.owner === 'local'
              ? t(
                  '确认后停止当前任务，可能中断正在进行的工作',
                  'Stop the current task after confirmation; this may interrupt active work',
                )
              : t(
                  '确认后接管会话，可能中断当前占用方正在进行的工作',
                  'Take over the session after confirmation; this may interrupt active work by the current owner',
                ),
        },
        sessionAccessActionLabel(snapshot),
      ),
    )
  }
  const children: ReactNode[] = [
    createElement(
      'div',
      { key: 'controls', 'data-aw-session-access-controls': '', style: CONTROL_ROW_STYLE },
      ...controls,
    ),
  ]
  if (snapshot.confirming) {
    children.push(
      createElement(
        'span',
        { key: 'confirm-text', 'data-aw-session-confirm-text': 'true', style: NOTICE_STYLE },
        sessionAccessConfirmLabel(snapshot),
      ),
      createElement(
        'div',
        { key: 'confirm-actions', style: { display: 'flex', flexWrap: 'wrap', gap: '6px' } },
        createElement(
          'button',
          {
            type: 'button',
            'data-aw-session-action': 'confirm',
            disabled: snapshot.busy,
            onClick: props.onConfirm,
            style: CONFIRM_BUTTON_STYLE,
          },
          sessionAccessConfirmActionLabel(snapshot),
        ),
        createElement(
          'button',
          {
            type: 'button',
            'data-aw-session-action': 'cancel',
            disabled: snapshot.busy,
            onClick: props.onCancel,
            style: actionButtonStyle(snapshot.busy),
          },
          t('取消', 'Cancel'),
        ),
      ),
    )
  }
  if (noticeLabel !== null) {
    children.push(
      createElement(
        'span',
        { key: 'notice', 'data-aw-session-notice': snapshot.notice, style: NOTICE_STYLE },
        noticeLabel,
      ),
    )
  }
  if (hint !== null) {
    children.push(
      createElement('span', { key: 'hint', 'data-aw-session-hint': 'manual-retry', style: HINT_STYLE }, hint),
    )
  }
  if (releaseHint !== null) {
    children.push(
      createElement(
        'span',
        { key: 'release-hint', 'data-aw-session-hint': 'release-original', style: HINT_STYLE },
        releaseHint,
      ),
    )
  }
  return createElement(
    'div',
    {
      'data-aw-session-access': snapshot.state,
      'data-aw-session-access-session': snapshot.sessionId,
      'data-aw-session-access-busy': snapshot.busy ? 'true' : 'false',
      'data-aw-session-access-confirming': snapshot.confirming ? 'true' : 'false',
      'data-aw-session-access-verified': snapshot.verified ? 'true' : 'false',
      'data-aw-session-access-released': snapshot.released ? 'true' : 'false',
      'data-aw-session-access-owner': snapshot.owner,
      'data-aw-session-access-notice': snapshot.notice,
      role: 'group',
      'aria-label': t('会话占用状态', 'Session access'),
      'aria-busy': snapshot.busy ? 'true' : undefined,
      style: ROOT_STYLE,
    },
    ...children,
  )
}

/**
 * Slot component for `conversation.composer.dock`.
 *
 * Recheck on selection, run transitions, a writer conflict or reconnect. No
 * polling, and no lock report is used across those lifecycle boundaries.
 */
export function createSessionAccess(
  client: SessionAccessClient,
  sessionsService: AwSessionsService,
  connection: ObservableSnapshot<string>,
) {
  return function SessionAccess(props?: { sessionId?: string }): unknown {
    const routeSession = useSyncExternalStore(subscribeActiveSession, getActiveSession, getActiveSession)
    const propSession =
      props !== undefined && typeof props.sessionId === 'string' && props.sessionId !== ''
        ? props.sessionId
        : routeSession
    const readSessionList = (): unknown => sessionsService.list.getSnapshot()
    const sessionList = useSyncExternalStore(
      (onChange: () => void) => sessionsService.list.subscribe(onChange),
      readSessionList,
      readSessionList,
    ) as unknown as { byId: Record<string, SessionAccessRowLike> }
    const targetIdOf = (sessionsService as unknown as { sessionTargetId?: (id: string) => string | null })
      .sessionTargetId
    const materializedTarget =
      propSession !== null && propSession.startsWith('draft:') && typeof targetIdOf === 'function'
        ? targetIdOf.call(sessionsService, propSession)
        : null
    const serverId = sessionAccessServerId(propSession, materializedTarget)
    const row = propSession !== null && propSession !== '' ? sessionList.byId[propSession] : undefined
    const active = serverId !== null && isSessionAccessRow(row)
    const face = active && propSession !== null ? sessionsService.binding(propSession)?.session : undefined
    const faceSnapshot = useSyncExternalStore(
      face === undefined ? emptySubscription : (notify) => face.subscribe(notify),
      () => face?.getSnapshot(),
      () => face?.getSnapshot(),
    )
    const running = faceSnapshot?.running ?? false
    const sendError = faceSnapshot?.promptError
    const conflict = sendError?.op === 'send' && sendError.error.code === 'codex_writer_conflict'
      ? sendError : null
    const inbox = face?.projections.faceOf('inbox')
    const hasFailedQueueItems = useSyncExternalStore(
      inbox === undefined ? emptySubscription : (notify) => inbox.subscribe(notify),
      inbox === undefined ? getFalse : () => hasFailedSessionQueueItems(inbox.getSnapshot()),
      getFalse,
    )
    const online = useSyncExternalStore(
      (notify) => connection.subscribe(notify),
      () => connection.getSnapshot() === 'connected',
      () => connection.getSnapshot() === 'connected',
    )
    const lifecycle = useMemo(() => ({ active, serverId, online, running, conflict }), [active, serverId, online, running, conflict])
    const checkedLifecycle = useRef<typeof lifecycle | null>(null)
    const controllerRef = useRef<SessionAccessController | null>(null)
    if (controllerRef.current === null) controllerRef.current = createSessionAccessController(client)
    const controller = controllerRef.current
    const snapshot = useSyncExternalStore(
      controller.subscribe,
      controller.getSnapshot,
      controller.getSnapshot,
    )
    useEffect(() => {
      checkedLifecycle.current = lifecycle
      if (!lifecycle.active || lifecycle.serverId === null || !lifecycle.online) {
        controller.reset()
        return
      }
      void controller.check(lifecycle.serverId, true)
    }, [controller, lifecycle])
    if (!active || serverId === null) return null
    const current = checkedLifecycle.current === lifecycle && snapshot.sessionId === serverId
    const viewSnapshot: SessionAccessSnapshot = !online
      ? { ...SESSION_ACCESS_INITIAL, sessionId: serverId, state: 'error', errorCode: 'offline' }
      : current ? snapshot : pendingSessionAccessSnapshot(serverId)
    if (hasNormalSessionStop(viewSnapshot, running)) return null
    return createElement(SessionAccessView, {
      snapshot: viewSnapshot,
      hasFailedQueueItems,
      onCheck: () => {
        void controller.check(serverId)
      },
      onTakeover: () => controller.requestTakeover(),
      onConfirm: () => {
        void controller.confirmTakeover()
      },
      onCancel: () => controller.cancelTakeover(),
    })
  }
}
