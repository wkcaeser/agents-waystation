import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from 'vitest'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { getAwLocale, setAwLocale } from '../i18n'
import type { AwSessionsService } from '../services/aw-sessions-contract'
import type { AwV2SessionAccess } from '../services/aw-v2-client'
import {
  SESSION_ACCESS_INITIAL,
  SessionAccessView,
  canTakeoverSessionAccess,
  sessionAccessActionLabel,
  sessionAccessCheckLabel,
  sessionAccessConfirmActionLabel,
  sessionAccessConfirmLabel,
  sessionAccessNoticeLabel,
  sessionAccessQueueHint,
  sessionAccessReleaseHint,
  sessionAccessServerId,
  sessionAccessStatusLabel,
  createSessionAccessController,
  createSessionAccess,
  isSessionAccessRow,
  hasFailedSessionQueueItems,
  hasNormalSessionStop,
  pendingSessionAccessSnapshot,
  type SessionAccessClient,
  type SessionAccessRowLike,
  type SessionAccessSnapshot,
} from './session-access'

let previousLocale: 'zh' | 'en'

beforeAll(() => {
  previousLocale = getAwLocale()
  setAwLocale('en')
})

afterEach(() => {
  setAwLocale('en')
})

afterAll(() => {
  setAwLocale(previousLocale)
})

function snap(overrides: Partial<SessionAccessSnapshot> = {}): SessionAccessSnapshot {
  return {
    sessionId: 'sess-1',
    state: 'occupied',
    busy: false,
    confirming: false,
    verified: false,
    released: false,
    owner: '',
    takeoverToken: 'tok-1',
    notice: 'none',
    errorCode: '',
    ...overrides,
  }
}

function render(snapshot: SessionAccessSnapshot, hasFailedQueueItems = false): string {
  return renderToStaticMarkup(
    createElement(SessionAccessView, {
      snapshot,
      hasFailedQueueItems,
      onCheck: () => undefined,
      onTakeover: () => undefined,
      onConfirm: () => undefined,
      onCancel: () => undefined,
    }),
  )
}

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (error: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

type Response = AwV2SessionAccess | Error | Promise<AwV2SessionAccess>

function setupController(responses: Response[] = []) {
  const calls: Array<{ sessionId: string; token: string }> = []
  const queue = [...responses]
  const sessionAccess = vi.fn(
    (sessionId: string, options?: { takeoverToken?: string }): Promise<AwV2SessionAccess> => {
      calls.push({ sessionId, token: options?.takeoverToken ?? '' })
      const next = queue.shift()
      if (next === undefined) return Promise.resolve({ status: 'unknown', takeoverToken: '' })
      if (next instanceof Error) return Promise.reject(next)
      return Promise.resolve(next)
    },
  )
  const controller = createSessionAccessController({ sessionAccess } as SessionAccessClient)
  return { controller, calls, sessionAccess }
}

function codedError(code: string, message = code): Error {
  return Object.assign(new Error(message), { code })
}

function fakeSessions(
  byId: Record<string, SessionAccessRowLike>,
  targets: Record<string, string> = {},
): AwSessionsService {
  return {
    list: {
      getSnapshot: () => ({ byId }),
      subscribe: () => () => undefined,
    },
    sessionTargetId: (sessionId: string) => targets[sessionId] ?? null,
    binding: () => undefined,
  } as unknown as AwSessionsService
}

describe('Session access scoping', () => {
  it('resolves existing session ids and hides new drafts until they materialise', () => {
    expect(sessionAccessServerId('sess-1', null)).toBe('sess-1')
    expect(sessionAccessServerId('draft:new', null)).toBeNull()
    expect(sessionAccessServerId('draft:new', '')).toBeNull()
    expect(sessionAccessServerId('draft:new', 'sess-real')).toBe('sess-real')
    expect(sessionAccessServerId(null, 'sess-real')).toBeNull()
    expect(sessionAccessServerId('', null)).toBeNull()
  })

  it('treats every existing non-blank session row as eligible regardless of harness', () => {
    expect(isSessionAccessRow(undefined)).toBe(false)
    expect(isSessionAccessRow(null)).toBe(false)
    expect(isSessionAccessRow({ blank: true, projectionValues: { harness: 'codex' } })).toBe(false)
    expect(isSessionAccessRow({ blank: false, projectionValues: { harness: 'codex' } })).toBe(true)
    expect(isSessionAccessRow({ blank: false, projectionValues: { harness: 'dsh' } })).toBe(true)
    expect(isSessionAccessRow({ blank: false, projectionValues: { harness: 'claude' } })).toBe(true)
    expect(isSessionAccessRow({ blank: false, projectionValues: { harness: 'acp' } })).toBe(true)
    expect(isSessionAccessRow({ blank: false, projectionValues: {} })).toBe(true)
    expect(isSessionAccessRow({ blank: false })).toBe(true)
  })
})

describe('Session access controller', () => {
  it('reads status once per request and schedules no background checks', async () => {
    vi.useFakeTimers()
    try {
      const { controller, calls } = setupController([{ status: 'available', takeoverToken: '' }])
      await controller.check('sess-1')
      expect(calls).toEqual([{ sessionId: 'sess-1', token: '' }])
      expect(controller.getSnapshot()).toEqual({
        sessionId: 'sess-1',
        state: 'available',
        busy: false,
        confirming: false,
        verified: false,
        released: false,
        owner: '',
        takeoverToken: '',
        notice: 'none',
        errorCode: '',
      })
      await vi.advanceTimersByTimeAsync(60_000)
      expect(calls).toHaveLength(1)
      expect(controller.getSnapshot().state).toBe('available')
    } finally {
      vi.useRealTimers()
    }
  })

  it('shows occupied state and sends no takeover token until confirmation', async () => {
    const takeover = deferred<AwV2SessionAccess>()
    const { controller, calls } = setupController([
      { status: 'occupied', takeoverToken: 'tok-1' },
      takeover.promise,
    ])
    await controller.check('sess-1')
    expect(controller.getSnapshot()).toMatchObject({
      state: 'occupied',
      busy: false,
      confirming: false,
      verified: false,
      takeoverToken: 'tok-1',
    })
    expect(sessionAccessStatusLabel(controller.getSnapshot())).toBe('Session active; owner unconfirmed')

    controller.requestTakeover()
    expect(controller.getSnapshot()).toMatchObject({ confirming: true, busy: false })
    // Opening the confirmation step must not write anything to the Server.
    expect(calls).toHaveLength(1)

    const confirming = controller.confirmTakeover()
    expect(calls).toEqual([
      { sessionId: 'sess-1', token: '' },
      { sessionId: 'sess-1', token: 'tok-1' },
    ])
    expect(controller.getSnapshot()).toMatchObject({
      state: 'occupied',
      busy: true,
      confirming: false,
      verified: false,
    })
    expect(sessionAccessStatusLabel(controller.getSnapshot())).toContain('Taking over')

    takeover.resolve({ status: 'available', takeoverToken: '' })
    await confirming
    expect(controller.getSnapshot()).toMatchObject({
      state: 'available',
      busy: false,
      verified: true,
      takeoverToken: '',
      notice: 'none',
    })
    expect(sessionAccessStatusLabel(controller.getSnapshot())).toContain('Take over verified')
    expect(sessionAccessStatusLabel(controller.getSnapshot())).not.toContain('Not occupied')
    expect(sessionAccessQueueHint(controller.getSnapshot(), true)).toContain('manually')
    expect(calls).toHaveLength(2)
  })

  it('offers Stop current task for a confirmed local owner and reports the stop separately', async () => {
    const takeover = deferred<AwV2SessionAccess>()
    const { controller, calls } = setupController([
      { status: 'occupied', owner: 'local', takeoverToken: 'tok-local' },
      takeover.promise,
    ])
    await controller.check('sess-1')
    expect(controller.getSnapshot()).toMatchObject({
      state: 'occupied',
      owner: 'local',
      takeoverToken: 'tok-local',
      released: false,
    })
    expect(sessionAccessActionLabel(controller.getSnapshot())).toBe('Stop current task')
    expect(sessionAccessConfirmActionLabel(controller.getSnapshot())).toBe('Confirm stop')
    expect(sessionAccessStatusLabel(controller.getSnapshot())).not.toContain('Take over')

    controller.requestTakeover()
    expect(sessionAccessConfirmLabel(controller.getSnapshot())).toContain('Stop current task')
    expect(sessionAccessConfirmLabel(controller.getSnapshot())).toContain('interrupt')

    const confirming = controller.confirmTakeover()
    expect(controller.getSnapshot()).toMatchObject({ busy: true, owner: 'local' })
    expect(sessionAccessStatusLabel(controller.getSnapshot())).toContain('Stopping the current task')

    takeover.resolve({ status: 'available', owner: 'local' })
    await confirming
    const snapshot = controller.getSnapshot()
    expect(snapshot).toMatchObject({
      state: 'available',
      busy: false,
      verified: true,
      released: false,
      owner: 'local',
      takeoverToken: '',
      notice: 'none',
    })
    expect(sessionAccessStatusLabel(snapshot)).toContain('Stop current task')
    expect(sessionAccessStatusLabel(snapshot)).not.toContain('Not occupied')
    expect(sessionAccessQueueHint(snapshot, true)).toContain('manually')
    expect(calls).toHaveLength(2)
  })

  it('reports a verified local stop with released:true as stopped without claiming available', async () => {
    const { controller } = setupController([
      { status: 'occupied', owner: 'local', takeoverToken: 'tok-local' },
      { status: 'unknown', owner: 'local', released: true },
    ])
    await controller.check('sess-1')
    controller.requestTakeover()
    await controller.confirmTakeover()
    const snapshot = controller.getSnapshot()
    expect(snapshot).toMatchObject({
      state: 'unknown',
      busy: false,
      verified: true,
      released: true,
      owner: 'local',
      takeoverToken: '',
      notice: 'none',
    })
    const label = sessionAccessStatusLabel(snapshot)
    expect(label).toContain('Stop current task')
    expect(label).toContain('could not be confirmed')
    expect(label).not.toContain('Not occupied')
    expect(label).not.toContain('session unlocked')
    expect(sessionAccessQueueHint(snapshot, true)).toBeNull()
    expect(canTakeoverSessionAccess(snapshot)).toBe(false)
  })

  it('cancels the confirmation without sending a command', async () => {
    const { controller, calls } = setupController([{ status: 'occupied', takeoverToken: 'tok-1' }])
    await controller.check('sess-1')
    controller.requestTakeover()
    expect(controller.getSnapshot().confirming).toBe(true)
    controller.cancelTakeover()
    expect(controller.getSnapshot().confirming).toBe(false)
    expect(calls).toHaveLength(1)
    await controller.confirmTakeover()
    expect(calls).toHaveLength(1)
  })

  it('ignores duplicate checks and confirmation attempts while a request is in flight', async () => {
    const first = deferred<AwV2SessionAccess>()
    const { controller, calls } = setupController([first.promise])
    const check = controller.check('sess-1')
    const duplicate = controller.check('sess-1')
    expect(calls).toHaveLength(1)
    expect(controller.getSnapshot()).toMatchObject({ state: 'checking', busy: true })
    expect(canTakeoverSessionAccess(controller.getSnapshot())).toBe(false)
    await controller.confirmTakeover()
    expect(calls).toHaveLength(1)
    expect(controller.getSnapshot().confirming).toBe(false)

    first.resolve({ status: 'occupied', takeoverToken: 'tok-1' })
    await Promise.all([check, duplicate])
    expect(calls).toHaveLength(1)
    expect(controller.getSnapshot().state).toBe('occupied')
  })

  it('discards a late owner report from before a turn transition', async () => {
    const oldRead = deferred<AwV2SessionAccess>()
    const { controller, calls } = setupController([oldRead.promise, { status: 'unknown' }])
    const before = controller.check('sess-1')
    await controller.check('sess-1', true)
    oldRead.resolve({ status: 'occupied', owner: 'local', takeoverToken: 'expired-run' })
    await before
    expect(calls.map((call) => call.token)).toEqual(['', ''])
    expect(controller.getSnapshot()).toMatchObject({ state: 'unknown', owner: '', takeoverToken: '' })
  })

  it('refreshes status after a stale token and requires a fresh confirmation, never an automatic takeover', async () => {
    const { controller, calls } = setupController([
      { status: 'occupied', owner: 'local', takeoverToken: 'tok-old' },
      codedError('session_access_stale', 'the owner changed'),
      { status: 'occupied', owner: 'local', takeoverToken: 'tok-new' },
      { status: 'available', takeoverToken: '' },
    ])
    await controller.check('sess-1')
    controller.requestTakeover()
    await controller.confirmTakeover()

    expect(calls.map((call) => call.token)).toEqual(['', 'tok-old', ''])
    let snapshot = controller.getSnapshot()
    expect(snapshot).toMatchObject({
      state: 'occupied',
      busy: false,
      confirming: false,
      verified: false,
      owner: 'local',
      takeoverToken: 'tok-new',
      notice: 'takeover_stale',
    })
    expect(sessionAccessNoticeLabel(snapshot)).toContain('confirm the stop again')
    // The fresh token was read but not replayed. A new explicit confirmation
    // is required before the next takeover command.
    expect(calls).toHaveLength(3)
    await controller.confirmTakeover()
    expect(calls).toHaveLength(3)

    controller.requestTakeover()
    expect(controller.getSnapshot().confirming).toBe(true)
    expect(calls).toHaveLength(3)
    await controller.confirmTakeover()
    expect(calls.map((call) => call.token)).toEqual(['', 'tok-old', '', 'tok-new'])
    snapshot = controller.getSnapshot()
    expect(snapshot).toMatchObject({
      state: 'available',
      verified: true,
      busy: false,
      owner: 'local',
      takeoverToken: '',
      notice: 'none',
    })
    expect(sessionAccessStatusLabel(snapshot)).toContain('Stop current task')
  })

  it('reports a failed status refresh after a stale token without claiming release', async () => {
    const { controller, calls } = setupController([
      { status: 'occupied', takeoverToken: 'tok-old' },
      codedError('session_access_stale'),
      codedError('offline', 'network down'),
    ])
    await controller.check('sess-1')
    controller.requestTakeover()
    await controller.confirmTakeover()
    expect(calls.map((call) => call.token)).toEqual(['', 'tok-old', ''])
    const snapshot = controller.getSnapshot()
    expect(snapshot).toMatchObject({
      state: 'error',
      busy: false,
      verified: false,
      takeoverToken: '',
      notice: 'takeover_stale',
      errorCode: 'offline',
    })
    expect(sessionAccessStatusLabel(snapshot)).toContain('Could not check')
    expect(sessionAccessNoticeLabel(snapshot)).toContain('refresh failed')
  })

  it('does not verify a takeover when the session is still occupied', async () => {
    const { controller } = setupController([
      { status: 'occupied', takeoverToken: 'tok-old' },
      { status: 'occupied', takeoverToken: 'tok-next' },
    ])
    await controller.check('sess-1')
    controller.requestTakeover()
    await controller.confirmTakeover()
    const snapshot = controller.getSnapshot()
    expect(snapshot).toMatchObject({
      state: 'occupied',
      busy: false,
      verified: false,
      takeoverToken: 'tok-next',
      notice: 'still_occupied',
    })
    expect(sessionAccessStatusLabel(snapshot)).toBe('Session active; owner unconfirmed')
    expect(sessionAccessNoticeLabel(snapshot)).toContain('still occupied')
  })

  it('keeps the owner visible after a non-stale takeover failure so the user can retry explicitly', async () => {
    const { controller, calls } = setupController([
      { status: 'occupied', takeoverToken: 'tok-1' },
      codedError('gateway/internal', 'boom'),
    ])
    await controller.check('sess-1')
    controller.requestTakeover()
    await controller.confirmTakeover()
    const snapshot = controller.getSnapshot()
    expect(snapshot).toMatchObject({
      state: 'occupied',
      busy: false,
      confirming: false,
      verified: false,
      takeoverToken: 'tok-1',
      notice: 'takeover_failed',
      errorCode: 'gateway/internal',
    })
    expect(sessionAccessNoticeLabel(snapshot)).toContain('Takeover failed')
    expect(canTakeoverSessionAccess(snapshot)).toBe(true)
    expect(calls).toHaveLength(2)
  })

  it('maps session_access_pending to a localized release-timeout notice without dropping the verified token', async () => {
    const { controller, calls } = setupController([
      { status: 'occupied', owner: 'local', takeoverToken: 'tok-1' },
      codedError('session_access_pending', 'still held'),
    ])
    await controller.check('sess-1')
    controller.requestTakeover()
    await controller.confirmTakeover()
    const snapshot = controller.getSnapshot()
    expect(snapshot).toMatchObject({
      state: 'occupied',
      owner: 'local',
      busy: false,
      confirming: false,
      verified: false,
      takeoverToken: 'tok-1',
      notice: 'release_pending',
      errorCode: 'session_access_pending',
    })
    expect(sessionAccessNoticeLabel(snapshot)).toContain('not released in time')
    expect(canTakeoverSessionAccess(snapshot)).toBe(true)
    expect(calls).toHaveLength(2)
  })

  it('shows a check failure and retries only when the user checks again', async () => {
    const { controller, calls } = setupController([
      codedError('offline', 'network down'),
      { status: 'available', takeoverToken: '' },
    ])
    await controller.check('sess-1')
    let snapshot = controller.getSnapshot()
    expect(snapshot).toMatchObject({ state: 'error', busy: false, errorCode: 'offline', takeoverToken: '' })
    expect(sessionAccessStatusLabel(snapshot)).toContain('Could not check')
    expect(sessionAccessCheckLabel(snapshot)).toBe('Check')
    expect(calls).toHaveLength(1)
    await controller.check('sess-1')
    snapshot = controller.getSnapshot()
    expect(snapshot).toMatchObject({ state: 'available', verified: false, busy: false })
    expect(calls).toHaveLength(2)
  })

  it('ignores an older selection response when the selected session changes', async () => {
    const first = deferred<AwV2SessionAccess>()
    const second = deferred<AwV2SessionAccess>()
    const { controller, calls } = setupController([first.promise, second.promise])
    const checkA = controller.check('sess-a')
    const checkB = controller.check('sess-b')
    expect(calls.map((call) => call.sessionId)).toEqual(['sess-a', 'sess-b'])
    expect(controller.getSnapshot()).toMatchObject({
      sessionId: 'sess-b',
      state: 'checking',
      busy: true,
    })
    second.resolve({ status: 'occupied', takeoverToken: 'tok-b' })
    await checkB
    expect(controller.getSnapshot()).toMatchObject({
      sessionId: 'sess-b',
      state: 'occupied',
      takeoverToken: 'tok-b',
    })
    first.resolve({ status: 'available', takeoverToken: '' })
    await checkA
    expect(controller.getSnapshot()).toMatchObject({
      sessionId: 'sess-b',
      state: 'occupied',
      takeoverToken: 'tok-b',
      verified: false,
    })
  })

  it('clears the surface on reset and ignores a response that arrives afterwards', async () => {
    const pending = deferred<AwV2SessionAccess>()
    const { controller } = setupController([pending.promise])
    const check = controller.check('sess-1')
    expect(controller.getSnapshot().busy).toBe(true)
    controller.reset()
    expect(controller.getSnapshot()).toEqual(SESSION_ACCESS_INITIAL)
    pending.resolve({ status: 'available', takeoverToken: '' })
    await check
    expect(controller.getSnapshot()).toEqual(SESSION_ACCESS_INITIAL)
  })

  it('notifies subscribers when the snapshot changes', async () => {
    const { controller } = setupController([{ status: 'available', takeoverToken: '' }])
    const listener = vi.fn()
    const unsubscribe = controller.subscribe(listener)
    await controller.check('sess-1')
    expect(listener).toHaveBeenCalled()
    unsubscribe()
    const callsBefore = listener.mock.calls.length
    controller.reset()
    expect(listener).toHaveBeenCalledTimes(callsBefore)
  })
})

describe('Session access view', () => {
  it('renders occupied state with compact check/takeover actions and a manual-retry hint', () => {
    const html = render(snap({ owner: 'external' }), true)
    expect(html).toContain('data-aw-session-access="occupied"')
    expect(html).toContain('data-aw-session-access-busy="false"')
    expect(html).toContain('data-aw-session-access-confirming="false"')
    expect(html).toContain('data-aw-session-access-verified="false"')
    expect(html).toContain('data-aw-session-access-released="false"')
    expect(html).toContain('Session in use by another client')
    expect(html).not.toContain('Codex')
    expect(html).toContain('data-aw-session-action="check"')
    expect(html).toContain('data-aw-session-action="takeover"')
    expect(html).toContain('data-aw-session-hint="manual-retry"')
    expect(html).not.toContain('data-aw-session-hint="release-original"')
    expect(html).toContain('never replayed automatically')
    expect(html).not.toContain('data-aw-session-action="confirm"')
    expect(html).not.toContain('data-aw-session-confirm-text')
  })

  it('defers to the normal Stop only with a current Connector owner and a running face', () => {
    expect(hasNormalSessionStop(snap({ owner: 'local' }), true)).toBe(true)
    expect(hasNormalSessionStop(snap({ owner: 'local' }), false)).toBe(false)
    expect(hasNormalSessionStop(snap({ owner: 'external' }), true)).toBe(false)
    expect(hasNormalSessionStop(snap({ owner: '', takeoverToken: '' }), true)).toBe(false)
    expect(hasNormalSessionStop(snap({ owner: 'local', state: 'unknown' }), true)).toBe(false)
    expect(hasNormalSessionStop(snap({ owner: 'local', busy: true }), true)).toBe(false)
  })

  it('does not advertise retry until the inbox contains a failed queue item', () => {
    const external = snap({ owner: 'external' })
    for (const inbox of [undefined, { 'next-turn': [] }, { 'next-turn': [{ state: 'queued' }] }]) {
      const failed = hasFailedSessionQueueItems(inbox)
      expect(failed).toBe(false)
      expect(render(external, failed)).not.toContain('manual-retry')
    }
    const failed = hasFailedSessionQueueItems({ 'next-turn': [{ state: 'failed' }] })
    expect(failed).toBe(true)
    expect(render(external, failed)).toContain('manual-retry')
  })

  it('shows the explicit active-work interruption warning only in the confirmation step', () => {
    const html = render(snap({ confirming: true }))
    expect(html).toContain('data-aw-session-access-confirming="true"')
    expect(html).toContain('Taking over will interrupt active work by the current owner.')
    expect(html).not.toContain('Codex')
    expect(html).toContain('data-aw-session-confirm-text="true"')
    expect(html).toContain('data-aw-session-action="confirm"')
    expect(html).toContain('data-aw-session-action="cancel"')
    expect(html).toContain('Confirm takeover')
    expect(html).toContain('Cancel')
    expect(html).not.toContain('data-aw-session-action="takeover"')

    const local = render(snap({ owner: 'local', confirming: true }))
    expect(local).toContain('Stop current task will interrupt active work. Confirm stop?')
    expect(local).toContain('Confirm stop')
    expect(local).not.toContain('Confirm takeover')
    expect(local).not.toContain('data-aw-session-action="takeover"')
  })

  it('labels the token action by verified owner without showing a button when no token exists', () => {
    const local = render(snap({ owner: 'local' }))
    expect(local).toContain('data-aw-session-access-owner="local"')
    expect(local).toContain('data-aw-session-action="takeover"')
    expect(local).toContain('>Stop current task</button>')
    expect(local).not.toContain('>Take over</button>')

    const external = render(snap({ owner: 'external' }))
    expect(external).toContain('data-aw-session-access-owner="external"')
    expect(external).toContain('data-aw-session-action="takeover"')
    expect(external).toContain('>Take over</button>')
    expect(external).not.toContain('>Stop current task</button>')

    const noToken = render(snap({ owner: 'local', takeoverToken: '' }))
    expect(noToken).not.toContain('data-aw-session-action="takeover"')
  })

  it('distinguishes a verified takeover from a plain available status', () => {
    const verified = render(snap({ state: 'available', owner: 'external', verified: true, takeoverToken: '' }), true)
    expect(verified).toContain('data-aw-session-access-verified="true"')
    expect(verified).toContain('Take over verified — session unlocked')
    expect(verified).not.toContain('Not occupied')
    expect(verified).toContain('data-aw-session-hint="manual-retry"')
    expect(verified).toContain('retry failed queued messages manually')
    expect(verified).not.toContain('data-aw-session-action="takeover"')
    expect(verified).toContain('data-aw-session-action="check"')

    const available = render(snap({ state: 'available', verified: false, takeoverToken: '' }))
    expect(available).toContain('data-aw-session-access-verified="false"')
    expect(available).toContain('Not occupied — session is available')
    expect(available).not.toContain('Take over verified')
    expect(available).not.toContain('data-aw-session-hint')
    expect(available).not.toContain('data-aw-session-action="takeover"')
  })

  it('shows a verified local stop separately from available and from released:true unknown', () => {
    const stopped = render(snap({ state: 'available', owner: 'local', verified: true, takeoverToken: '' }))
    expect(stopped).toContain('data-aw-session-access-verified="true"')
    expect(stopped).toContain('Stop current task — session unlocked')
    expect(stopped).not.toContain('Not occupied')
    expect(stopped).not.toContain('Take over verified')
    expect(stopped).not.toContain('data-aw-session-hint="manual-retry"')
    expect(stopped).toContain('data-aw-session-action="check"')
    expect(stopped).not.toContain('data-aw-session-action="takeover"')

    const released = render(
      snap({ state: 'unknown', owner: 'local', verified: true, released: true, takeoverToken: '' }),
    )
    expect(released).toContain('data-aw-session-access="unknown"')
    expect(released).toContain('data-aw-session-access-released="true"')
    expect(released).toContain('Stop current task — external activity could not be confirmed')
    expect(released).not.toContain('Not occupied')
    expect(released).not.toContain('session unlocked')
    expect(released).not.toContain('data-aw-session-hint')
    expect(released).toContain('data-aw-session-action="check"')
    expect(released).not.toContain('data-aw-session-action="takeover"')
  })

  it('offers takeover from token presence for unknown/unsupported statuses but not without a token', () => {
    const unknownNoToken = render(snap({ state: 'unknown', takeoverToken: '' }))
    expect(unknownNoToken).toContain('>Lock status unknown</span>')
    expect(unknownNoToken).toContain('title="Lock status unknown — could not confirm whether the session is occupied"')
    expect(unknownNoToken).not.toContain('data-aw-session-action="takeover"')

    const unknownWithToken = render(snap({ state: 'unknown', takeoverToken: 'tok-unknown' }))
    expect(unknownWithToken).toContain('Lock status unknown')
    expect(unknownWithToken).toContain('data-aw-session-action="takeover"')

    const unsupported = render(snap({ state: 'unsupported', takeoverToken: '' }))
    expect(unsupported).toContain('not supported here')
    expect(unsupported).not.toContain('data-aw-session-action="takeover"')

    const unsupportedWithToken = render(snap({ state: 'unsupported', takeoverToken: 'tok-platform' }))
    expect(unsupportedWithToken).toContain('not supported here')
    expect(unsupportedWithToken).toContain('data-aw-session-action="takeover"')
  })

  it('tells the user to release an occupied session in its original client when there is no takeover token', () => {
    const html = render(snap({ owner: 'external', takeoverToken: '' }))
    expect(html).toContain('data-aw-session-hint="release-original"')
    expect(html).toContain('release the session in its original client, then press Check')
    expect(html).not.toContain('data-aw-session-action="takeover"')
    expect(html).not.toContain('Codex')
    expect(sessionAccessReleaseHint(snap())).toBeNull()
    expect(sessionAccessReleaseHint(snap({ state: 'available', takeoverToken: '' }))).toBeNull()
    expect(sessionAccessReleaseHint(snap({ takeoverToken: '' }))).toContain('original client')

    const local = render(snap({ owner: 'local', takeoverToken: '' }))
    expect(local).toContain('data-aw-session-hint="release-original"')
    expect(local).toContain('wait for it to finish')
    expect(local).not.toContain('original client')
    expect(local).not.toContain('data-aw-session-action="takeover"')
    expect(sessionAccessReleaseHint(snap({ owner: 'local', takeoverToken: '' }))).toContain('wait for it to finish')

    const staleWithoutToken = snap({ takeoverToken: '', notice: 'takeover_stale' })
    expect(sessionAccessNoticeLabel(staleWithoutToken)).toContain('Review the current status')
    expect(sessionAccessNoticeLabel(staleWithoutToken)).not.toContain('confirm takeover again')
  })

  it('disables the visible action while a takeover request is in flight', () => {
    const html = render(snap({ busy: true, takeoverToken: 'tok-1' }))
    expect(html).toContain('data-aw-session-access-busy="true"')
    expect(html).toContain('aria-busy="true"')
    expect(html).toContain('Taking over the session')
    expect(html).toContain('data-aw-session-action="check"')
    expect(html).toContain('disabled=""')
    expect(html).not.toContain('data-aw-session-action="takeover"')
    expect(html).not.toContain('data-aw-session-action="confirm"')

    const local = render(snap({ owner: 'local', busy: true, takeoverToken: 'tok-1' }))
    expect(local).toContain('Stopping the current task')
    expect(local).not.toContain('data-aw-session-action="takeover"')
  })

  it('shows a localized check failure with an enabled manual Check action', () => {
    const html = render(snap({ state: 'error', takeoverToken: '', errorCode: 'offline' }))
    expect(html).toContain('data-aw-session-access="error"')
    expect(html).toContain('Could not check the session lock')
    expect(html).toContain('data-aw-session-action="check"')
    expect(html).not.toContain('disabled=""')
    expect(html).not.toContain('data-aw-session-action="takeover"')
    expect(html).not.toContain('offline')
  })

  it('uses loading copy while the initial selected-session check is pending', () => {
    const html = render(pendingSessionAccessSnapshot('sess-1'))
    expect(html).toContain('data-aw-session-access="checking"')
    expect(html).toContain('Checking session lock')
    expect(html).toContain('disabled=""')
    expect(sessionAccessCheckLabel(pendingSessionAccessSnapshot('sess-1'))).toBe('Checking…')
  })

  it('renders nothing for the idle snapshot', () => {
    expect(render(snap({ state: 'idle', takeoverToken: '' }))).toBe('')
  })

  it('localizes inline status, confirmation and manual-retry hints in Chinese', () => {
    setAwLocale('zh')
    expect(sessionAccessStatusLabel(snap())).toContain('归属未确认')
    expect(sessionAccessConfirmLabel(snap())).toContain('中断')
    expect(sessionAccessConfirmLabel(snap())).toContain('当前占用方')
    expect(sessionAccessActionLabel(snap({ owner: 'external' }))).toBe('接管会话')
    expect(sessionAccessConfirmActionLabel(snap({ owner: 'external' }))).toBe('确认接管')
    expect(sessionAccessActionLabel(snap({ owner: 'local' }))).toBe('停止当前任务')
    expect(sessionAccessConfirmActionLabel(snap({ owner: 'local' }))).toBe('确认停止')
    expect(sessionAccessConfirmLabel(snap({ owner: 'local' }))).toContain('停止当前任务')
    expect(sessionAccessConfirmLabel(snap({ owner: 'local' }))).toContain('中断')
    expect(sessionAccessStatusLabel(snap({ state: 'available', owner: 'local', verified: true }))).toContain(
      '已停止当前任务',
    )
    expect(
      sessionAccessStatusLabel(snap({ state: 'unknown', owner: 'local', verified: true, released: true })),
    ).toContain('已停止当前任务')
    expect(sessionAccessNoticeLabel(snap({ owner: 'local', notice: 'still_occupied' }))).toContain('停止当前任务')
    expect(sessionAccessQueueHint(snap(), true)).toContain('手动重试')
    expect(sessionAccessReleaseHint(snap({ owner: 'external', takeoverToken: '' }))).toContain('原客户端')
    expect(sessionAccessReleaseHint(snap({ owner: 'local', takeoverToken: '' }))).toContain('等待任务结束')
    expect(sessionAccessNoticeLabel(snap({ owner: 'local', notice: 'release_pending' }))).toContain('等待释放超时')

    const html = render(snap({ owner: 'external', confirming: true }), true)
    expect(html).toContain('被其他客户端占用')
    expect(html).toContain('接管会中断当前占用方正在进行的工作')
    expect(html).toContain('确认接管')
    expect(html).toContain('手动重试')
    const localHtml = render(snap({ owner: 'local', confirming: true }))
    expect(localHtml).toContain('停止当前任务会中断正在运行的工作')
    expect(localHtml).toContain('确认停止')
    expect(localHtml).toContain('停止当前任务')
    const localToken = render(snap({ owner: 'local' }))
    expect(localToken).toContain('停止当前任务')
    expect(localToken).not.toContain('接管会话')
    const externalToken = render(snap({ owner: 'external' }))
    expect(externalToken).toContain('接管会话')
    expect(externalToken).not.toContain('停止当前任务')
    for (const state of [
      'checking',
      'available',
      'occupied',
      'unknown',
      'unsupported',
      'error',
    ] as const) {
      expect(sessionAccessStatusLabel(snap({ state, takeoverToken: '' })).length).toBeGreaterThan(0)
    }
  })
})

describe('Session access slot scoping', () => {
  const online = { getSnapshot: () => 'connected', subscribe: () => () => undefined }
  const client: SessionAccessClient = {
    sessionAccess: vi.fn(
      async (): Promise<AwV2SessionAccess> => ({
        status: 'occupied',
        owner: 'local',
        takeoverToken: 'tok-1',
        released: false,
      }),
    ),
  }

  it('renders loading controls for existing sessions of every harness', () => {
    const sessions = fakeSessions({
      'sess-1': { blank: false, projectionValues: { harness: 'codex' } },
      'sess-dsh': { blank: false, projectionValues: { harness: 'dsh' } },
      'sess-claude': { blank: false, projectionValues: { harness: 'claude' } },
      'sess-acp': { blank: false, projectionValues: { harness: 'acp' } },
      'sess-other': { blank: false, projectionValues: {} },
      'sess-no-harness': { blank: false },
    })
    const Panel = createSessionAccess(client, sessions, online)
    for (const sessionId of ['sess-1', 'sess-dsh', 'sess-claude', 'sess-acp', 'sess-other', 'sess-no-harness']) {
      const html = renderToStaticMarkup(createElement(Panel as never, { sessionId }))
      expect(html).toContain('data-aw-session-access="checking"')
      expect(html).toContain(`data-aw-session-access-session="${sessionId}"`)
      expect(html).toContain('data-aw-session-access-busy="true"')
    }
    expect(client.sessionAccess).not.toHaveBeenCalled()

    expect(renderToStaticMarkup(createElement(Panel as never, { sessionId: 'sess-missing' }))).toBe('')
  })

  it('hides new drafts until materialised and renders materialised drafts under their real session id', () => {
    const sessions = fakeSessions(
      {
        'draft:new': { blank: true, projectionValues: { harness: 'codex' } },
        'draft:unmaterialised': { blank: false, projectionValues: { harness: 'claude' } },
        'draft:existing': { blank: false, projectionValues: { harness: 'dsh' } },
      },
      { 'draft:existing': 'sess-real' },
    )
    const Panel = createSessionAccess(client, sessions, online)
    expect(renderToStaticMarkup(createElement(Panel as never, { sessionId: 'draft:new' }))).toBe('')
    expect(renderToStaticMarkup(createElement(Panel as never, { sessionId: 'draft:unmaterialised' }))).toBe('')
    const html = renderToStaticMarkup(createElement(Panel as never, { sessionId: 'draft:existing' }))
    expect(html).toContain('data-aw-session-access-session="sess-real"')
    expect(html).toContain('data-aw-session-access="checking"')
  })
})
