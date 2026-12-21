import { t } from '../i18n'
import type { AwSessionsService } from '../services/aw-sessions-contract'
import { record } from './core'
import type { SessionBinding, SessionSummaryRow } from '../services/aw-sessions-contract'

export interface SessionStatusReadState {
  readonly sessionId: string
  readonly completedTurn: number
  readonly failed: boolean
  readonly readTurn: number
  readonly manualUnread: boolean
}

export type SessionStatusReadFrame =
  | { readonly type: 'baseline'; readonly items: readonly SessionStatusReadState[] }
  | { readonly type: 'changed'; readonly state: SessionStatusReadState }

export type SessionStatusReadAction =
  | { readonly type: 'unread' }
  | { readonly type: 'read' | 'acknowledge'; readonly throughTurn: number }

export interface RemoteFailureResult {
  readonly ok: false
  readonly error: {
    readonly code: string
    readonly message: string
    readonly details: Record<string, unknown>
    readonly isDSHRemoteError: true
  }
}

export function remoteFailureResult(
  code: string,
  message: string,
  details: Record<string, unknown> = {},
): RemoteFailureResult {
  return { ok: false, error: { code, message, details, isDSHRemoteError: true } }
}

export function errorMessageOf(error: unknown): string {
  return error instanceof Error && error.message !== '' ? error.message : String(error)
}

export function finiteNumber(value: unknown): number | undefined {
  const parsed = typeof value === 'number'
    ? value
    : typeof value === 'string' && value.trim() !== ''
      ? Number(value)
      : Number.NaN
  return Number.isFinite(parsed) ? parsed : undefined
}

/** Read `AbortSignal.aborted` without TypeScript control-flow narrowing it. */
export function isAbortedSignal(signal: AbortSignal | undefined): boolean {
  return signal?.aborted === true
}

export function sameSessionReadState(left: SessionStatusReadState, right: SessionStatusReadState): boolean {
  return left.sessionId === right.sessionId
    && left.completedTurn === right.completedTurn
    && left.failed === right.failed
    && left.readTurn === right.readTurn
    && left.manualUnread === right.manualUnread
}

/**
 * `remote.sessionStatus`: adapt AW's seq-based read cursor to DSH's turn-based
 * reading table.
 *
 * ## seq <-> turn mapping (chosen once, documented here)
 * DSH counts completed turns; AW's catalog only knows durable event seqs
 * (`latestSeq` / `lastReadSeq`) and an `unread` message count. There is no
 * turn counter in the AW REST row, so we use the durable event seq as the
 * synthetic "turn" number: it is monotone, survives reloads, and a cursor
 * comparison (`completedTurn > readTurn`) is all the stock UI needs.
 *
 * - `completedTurn` = `latestSeq` from the AW row (or the highest seq in an
 *   already-open session's event window when the catalog does not expose it).
 * - `readTurn` = `lastReadSeq` from the AW row, clamped to `completedTurn`; a
 *   row with `unread === 0` counts as read through `completedTurn` because the
 *   Server's unread projection is authoritative for that boolean.
 * - When no seq is exposed at all but `unread > 0`, the pair is synthesized as
 *   `{completedTurn: 1, readTurn: 0}`; only the stock unread indicator is
 *   derived from it, and the read action still advances AW's real read cursor.
 * - `failed` reflects an already-open session face's `lastAgentError` (the
 *   catalog has no per-row error field); the stock UI only uses it to style an
 *   unread failure, so `false` while the session has not been opened is safe.
 * - `manualUnread` is always `false`: AW Server has no mark-unread endpoint and
 *   we deliberately do not pretend locally (see `mark` below).
 *
 * Reading state is recomputed from the sessions list on every change; the
 * first frame is always a complete baseline, so reconnects replace stale
 * entries exactly like the Host stream.
 */
export function createSessionStatus(sessionsService?: AwSessionsService) {
  const localReadTurn = new Map<string, number>()
  const statusListeners = new Set<() => void>()

  const notify = (): void => {
    for (const listener of [...statusListeners]) {
      try {
        listener()
      } catch (error) {
        record('remote.sessionStatus listener', error)
      }
    }
  }

  const eventSeqOf = (binding: SessionBinding | undefined): number | undefined => {
    const entries = binding?.eventSource.getSnapshot().entries
    if (entries === undefined || entries.length === 0) return undefined
    let max = 0
    for (const entry of entries) {
      const seq = finiteNumber(entry.event.seq)
      if (seq !== undefined && seq > max) max = seq
    }
    return max > 0 ? max : undefined
  }

  const stateFor = (
    sessionId: string,
    row: SessionSummaryRow,
    binding: SessionBinding | undefined,
  ): SessionStatusReadState => {
    const projection = (row.projectionValues ?? {}) as Record<string, unknown>
    const rowRecord = row as unknown as Record<string, unknown>
    const latest = finiteNumber(rowRecord.latestSeq ?? projection.latestSeq) ?? eventSeqOf(binding) ?? 0
    const serverRead = finiteNumber(rowRecord.lastReadSeq ?? projection.lastReadSeq) ?? 0
    const unread = finiteNumber(projection.unread) ?? 0
    const local = localReadTurn.get(sessionId)
    let completedTurn = Math.max(0, Math.floor(latest))
    let readTurn = Math.max(0, Math.floor(serverRead))
    if (completedTurn === 0) {
      if (unread > 0) {
        // A local read mark only covered the synthetic position it observed;
        // server-side unread means newer content, so keep one turn beyond it.
        completedTurn = Math.max(readTurn + 1, (local ?? 0) + 1, 1)
      }
      else if (local !== undefined && local > readTurn) completedTurn = Math.floor(local)
      else completedTurn = readTurn
    }
    if (local !== undefined) readTurn = Math.max(readTurn, Math.min(completedTurn, Math.floor(local)))
    // The Server says something is unread but the effective cursor reached
    // the known end: keep one synthetic completed turn beyond the cursor.
    if (unread > 0 && completedTurn <= readTurn) completedTurn = readTurn + 1
    if (unread === 0) readTurn = Math.max(readTurn, completedTurn)
    readTurn = Math.min(readTurn, completedTurn)
    const failed = binding?.session.getSnapshot().lastAgentError != null
    return { sessionId, completedTurn, failed, readTurn, manualUnread: false }
  }

  const computeAll = (): SessionStatusReadState[] => {
    const snapshot = sessionsService?.list.getSnapshot()
    if (snapshot === undefined) return []
    const states: SessionStatusReadState[] = []
    for (const id of snapshot.ids) {
      const row = snapshot.byId[id]
      if (row === undefined) continue
      states.push(stateFor(id, row, sessionsService?.binding(id)))
    }
    return states
  }

  async function* follow(signal?: AbortSignal): AsyncIterable<SessionStatusReadFrame> {
    if (isAbortedSignal(signal)) return
    const delivered = new Map<string, SessionStatusReadState>()
    const initial = computeAll()
    for (const state of initial) delivered.set(state.sessionId, state)
    const pending: SessionStatusReadFrame[] = []
    let started = false
    let closed = false
    let wakeWaiter: (() => void) | undefined
    const wake = (): void => {
      const waiter = wakeWaiter
      wakeWaiter = undefined
      waiter?.()
    }
    const refresh = (): void => {
      if (closed || !started) return
      for (const state of computeAll()) {
        const previous = delivered.get(state.sessionId)
        if (previous !== undefined && sameSessionReadState(previous, state)) continue
        delivered.set(state.sessionId, state)
        pending.push({ type: 'changed', state })
      }
      if (pending.length > 0) wake()
    }
    const unsubscribeList = sessionsService?.list.subscribe(refresh)
    statusListeners.add(refresh)
    const onAbort = (): void => {
      closed = true
      wake()
    }
    signal?.addEventListener('abort', onAbort, { once: true })
    try {
      started = true
      yield { type: 'baseline', items: initial }
      while (!closed && !isAbortedSignal(signal)) {
        while (pending.length > 0 && !closed && !isAbortedSignal(signal)) {
          const frame = pending.shift()
          if (frame !== undefined) yield frame
        }
        if (closed || isAbortedSignal(signal)) break
        await new Promise<void>((resolve) => {
          wakeWaiter = resolve
        })
      }
    } finally {
      closed = true
      signal?.removeEventListener('abort', onAbort)
      unsubscribeList?.()
      statusListeners.delete(refresh)
    }
  }

  /**
   * `read`/`acknowledge` advance AW's server read cursor to the latest known
   * seq through `AwSessionsService.markRead(sessionId)`. AW's Server has no
   * "read through seq N" partial acknowledgement surface (and the stock UI
   * only ever acknowledges our reported `completedTurn`), so `throughTurn` is
   * validated as a number but the latest cursor is authoritative.
   * `unread` is unsupported by the Server and returns a controlled
   * `session-status/unavailable` result instead of throwing or faking local
   * state. Every failure path returns the generated-Remote result shape.
   */
  const mark = async (sessionId: string, action: SessionStatusReadAction) => {
    try {
      if (typeof sessionId !== 'string' || sessionId.trim() === '') {
        return remoteFailureResult('session-status/not-found', t('会话不存在。', 'Session not found.'), { sessionId })
      }
      if (action === null || typeof action !== 'object') {
        return remoteFailureResult('session-status/unavailable', t('无效的已读操作。', 'Invalid read action.'), { sessionId })
      }
      if (action.type === 'unread') {
        return remoteFailureResult(
          'session-status/unavailable',
          t('AW Server 不支持将会话重新标记为未读。', 'The AW Server does not support marking a session unread again.'),
          { sessionId, action: 'unread' },
        )
      }
      if (action.type !== 'read' && action.type !== 'acknowledge') {
        return remoteFailureResult('session-status/unavailable', t('不支持的已读操作。', 'Unsupported read action.'), {
          sessionId,
          action: String((action as { type?: unknown }).type),
        })
      }
      const snapshot = sessionsService?.list.getSnapshot()
      const row = snapshot?.byId[sessionId]
      const binding = sessionsService?.binding(sessionId)
      if (row === undefined && binding === undefined) {
        return remoteFailureResult('session-status/not-found', t('会话不存在。', 'Session not found.'), { sessionId })
      }
      // Draft ids are client-local until the first prompt creates the Host
      // session. A still-blank draft has no server read cursor to advance.
      if (sessionId.startsWith('draft:')) {
        const target = (
          sessionsService as unknown as {
            sessionTargetId?(id: string): string | null
          } | undefined
        )?.sessionTargetId?.(sessionId)
        if (target === null || target === undefined) return { ok: true as const }
      }
      if (sessionsService === undefined || typeof sessionsService.markRead !== 'function') {
        return remoteFailureResult('session-status/unavailable', t('当前会话服务不支持更新已读位置。', 'The current sessions service cannot update the read position.'), {
          sessionId,
        })
      }
      await sessionsService.markRead(sessionId)
      const current = row === undefined ? undefined : stateFor(sessionId, row, binding)
      const through = current?.completedTurn ?? Math.max(0, Math.floor(finiteNumber(action.throughTurn) ?? 0))
      if (through > 0) {
        localReadTurn.set(sessionId, Math.max(localReadTurn.get(sessionId) ?? 0, through))
      }
      notify()
      return { ok: true as const }
    } catch (error) {
      return remoteFailureResult('session-status/unavailable', errorMessageOf(error), { sessionId })
    }
  }

  return {
    follow,
    mark,
    /** Test/diagnostic seam: the currently derived reading table. */
    snapshot: (): readonly SessionStatusReadState[] => computeAll(),
  }
}

/**
 * `remote.session.events`: read records from an already-open session's event
 * window. This is the surface `ui-chat` uses for a compaction-summary
 * preview. When the requested cut is older than the retained window we ask
 * the session face to page history through it (`loadThrough`), mirroring the
 * stock Host history-page behavior without a controller RPC.
 */
export function createSessionEvents(sessionsService?: AwSessionsService) {
  return async (
    request: unknown,
    signal?: AbortSignal,
  ): Promise<
    | { readonly ok: true; readonly value: { readonly records: readonly unknown[]; readonly hasMore: boolean; readonly cursor: number } }
    | RemoteFailureResult
  > => {
    try {
      if (isAbortedSignal(signal)) {
        return remoteFailureResult('session/aborted', t('读取已取消。', 'Read cancelled.'))
      }
      const req = (request ?? {}) as {
        address?: { kind?: unknown; sessionId?: unknown }
        throughSeq?: unknown
        maxMessages?: unknown
      }
      const address = req.address
      if (
        address === null
        || typeof address !== 'object'
        || address.kind !== 'session'
        || typeof address.sessionId !== 'string'
        || address.sessionId === ''
      ) {
        return remoteFailureResult('session/invalid-address', t('不支持的会话地址。', 'Unsupported session address.'))
      }
      if (sessionsService === undefined) {
        return remoteFailureResult('session/unavailable', t('会话服务不可用。', 'Sessions service unavailable.'))
      }
      const sessionId = address.sessionId
      const binding = sessionsService.binding(sessionId)
      if (binding === undefined) {
        return remoteFailureResult('session/not-open', t('会话尚未打开，无法读取事件。', 'The session is not open; events cannot be read.'), { sessionId })
      }
      const throughSeq = finiteNumber(req.throughSeq)
      const maxMessages = finiteNumber(req.maxMessages)
      let snapshot = binding.eventSource.getSnapshot()
      if (
        throughSeq !== undefined
        && !snapshot.entries.some((entry) => entry.event.seq === throughSeq)
        && typeof binding.session.loadThrough === 'function'
      ) {
        try {
          await binding.session.loadThrough(throughSeq)
        } catch (error) {
          return remoteFailureResult('session/history-unavailable', errorMessageOf(error), {
            sessionId,
            throughSeq,
          })
        }
        if (isAbortedSignal(signal)) {
          return remoteFailureResult('session/aborted', t('读取已取消。', 'Read cancelled.'))
        }
        snapshot = binding.eventSource.getSnapshot()
      }
      let records = snapshot.entries.filter(
        (entry) => throughSeq === undefined || entry.event.seq <= throughSeq,
      )
      if (maxMessages !== undefined && maxMessages > 0 && records.length > maxMessages) {
        let tail = records.slice(-Math.floor(maxMessages))
        // The caller may be looking for the record at the cut itself; never
        // drop it while applying the message budget.
        if (throughSeq !== undefined && !tail.some((entry) => entry.event.seq === throughSeq)) {
          const target = records.find((entry) => entry.event.seq === throughSeq)
          if (target !== undefined) tail = [...tail, target]
        }
        records = tail.sort((left, right) => left.event.seq - right.event.seq)
      }
      const cursor = throughSeq
        ?? (records.length > 0
          ? records[records.length - 1]!.event.seq
          : snapshot.entries[snapshot.entries.length - 1]?.event.seq ?? 0)
      return { ok: true as const, value: { records, hasMore: snapshot.hasMore, cursor } }
    } catch (error) {
      return remoteFailureResult('session/events-failed', errorMessageOf(error))
    }
  }
}

export interface SessionToolResultFrame {
  readonly available: boolean
  readonly value?: unknown
}

export function waitForAbort(signal?: AbortSignal): Promise<void> {
  if (isAbortedSignal(signal)) return Promise.resolve()
  return new Promise<void>((resolve) => {
    signal?.addEventListener('abort', () => resolve(), { once: true })
  })
}

export function waitForObservableChange(
  source: { subscribe(listener: () => void): () => void },
  signal?: AbortSignal,
): Promise<boolean> {
  return new Promise<boolean>((resolve) => {
    if (isAbortedSignal(signal)) {
      resolve(false)
      return
    }
    let settled = false
    let unsubscribe: (() => void) | undefined
    const finish = (changed: boolean): void => {
      if (settled) return
      settled = true
      unsubscribe?.()
      signal?.removeEventListener('abort', onAbort)
      resolve(changed)
    }
    const onAbort = (): void => finish(false)
    unsubscribe = source.subscribe(() => finish(true))
    if (settled) {
      unsubscribe()
      return
    }
    signal?.addEventListener('abort', onAbort, { once: true })
    if (isAbortedSignal(signal)) onAbort()
  })
}

/**
 * `remote.toolResults.watch`: expose the tool-result record already present in
 * an open session's event window. The Host's live inspector keeps raw tool
 * values in memory; AW's durable event carries the mapped `tool/result`
 * content blocks instead, so that is the value published for the trajectory
 * "raw result" panel. Without an open session the stream stays unavailable
 * (one `{available:false}` frame, then idle until the opener aborts).
 */
export function createToolResultsWatch(sessionsService?: AwSessionsService) {
  return function watch(request: unknown, signal?: AbortSignal): AsyncIterable<SessionToolResultFrame> {
    const req = (request ?? {}) as { sessionId?: unknown; seq?: unknown }
    const sessionId = typeof req.sessionId === 'string' ? req.sessionId : ''
    const seq = finiteNumber(req.seq)
    return (async function* () {
      const binding = sessionId !== '' && sessionsService !== undefined
        ? sessionsService.binding(sessionId)
        : undefined
      if (binding === undefined || seq === undefined) {
        yield { available: false }
        await waitForAbort(signal)
        return
      }
      let signature: string | undefined
      const emit = (): SessionToolResultFrame | undefined => {
        const entry = binding.eventSource.getSnapshot().entries.find(
          (candidate) => candidate.event.seq === seq,
        )
        let frame: SessionToolResultFrame = { available: false }
        if (entry !== undefined && entry.event.type === 'tool/result') {
          const data = (entry.event.data ?? {}) as Record<string, unknown>
          const message = (data.message ?? {}) as Record<string, unknown>
          const content = message.content
          if (content !== undefined) {
            frame = {
              available: true,
              value: message.isError === true ? { isError: true, content } : content,
            }
          }
        }
        let key: string
        try {
          key = JSON.stringify(frame)
        } catch {
          key = String(frame.available)
        }
        if (key === signature) return undefined
        signature = key
        return frame
      }
      const initial = emit()
      if (initial !== undefined) yield initial
      while (!isAbortedSignal(signal)) {
        const changed = await waitForObservableChange(binding.eventSource, signal)
        if (!changed) break
        const next = emit()
        if (next !== undefined) yield next
      }
    })()
  }
}
