import { describe, expect, it, vi } from 'vitest'
import { registerSlotWhenReady } from './slot-lifecycle'

type Timer = { at: number; fn: () => void }

function fakeClock() {
  let now = 0
  let seq = 0
  const timers = new Map<number, Timer>()
  return {
    now: () => now,
    setTimeout: (fn: () => void, ms: number) => {
      const id = ++seq
      timers.set(id, { at: now + ms, fn })
      return id
    },
    clearTimeout: (handle: unknown) => {
      timers.delete(handle as number)
    },
    advance: (ms: number) => {
      const target = now + ms
      for (;;) {
        let nextId = -1
        let next: Timer | undefined
        for (const [id, timer] of timers) {
          if (timer.at <= target && (next === undefined || timer.at < next.at)) {
            next = timer
            nextId = id
          }
        }
        if (next === undefined) break
        timers.delete(nextId)
        now = next.at
        next.fn()
      }
      now = target
    },
    pending: () => timers.size,
  }
}

function fakeSlots(overrides: Record<string, unknown> = {}) {
  const unregister = vi.fn()
  const slots = {
    register: vi.fn(() => unregister),
    provideRoot: vi.fn(() => () => {}),
    ...overrides,
  }
  return { slots: slots as unknown as Parameters<typeof registerSlotWhenReady>[0]['slots'], raw: slots, unregister }
}

describe('registerSlotWhenReady: inject path', () => {
  it('registers through slots.inject, returns a disposer and unregisters once', () => {
    const clock = fakeClock()
    let factory: (() => () => void) | undefined
    const close = vi.fn(() => {
      cleanup?.()
    })
    let cleanup: (() => void) | undefined
    const inject = vi.fn((_name: string, callback: () => () => void) => {
      factory = callback
      return close
    })
    const { slots, raw, unregister } = fakeSlots({ inject })
    const handle = registerSlotWhenReady(
      { slots },
      { name: 'sidebar.brand.mark' },
      () => null,
      {
        scope: 'slots/test',
        timeoutMs: 1000,
        now: clock.now,
        setTimeout: clock.setTimeout,
        clearTimeout: clock.clearTimeout,
      },
    )
    expect(inject).toHaveBeenCalledTimes(1)
    expect(inject.mock.calls[0]?.[0]).toBe('sidebar.brand.mark')
    expect(raw.register).not.toHaveBeenCalled()
    expect(handle.isRegistered()).toBe(false)
    expect(handle.attempts()).toBe(0)

    cleanup = factory?.()
    expect(raw.register).toHaveBeenCalledTimes(1)
    expect(handle.isRegistered()).toBe(true)
    expect(handle.attempts()).toBe(1)

    handle.dispose()
    handle.dispose()
    expect(close).toHaveBeenCalledTimes(1)
    expect(unregister).toHaveBeenCalledTimes(1)
    expect(handle.isRegistered()).toBe(false)
    expect(handle.isClosed()).toBe(true)
    expect(clock.pending()).toBe(0)
  })

  it('reports one clear boot error when the slot is slow but keeps the inject subscription alive', () => {
    const clock = fakeClock()
    const onError = vi.fn()
    const close = vi.fn()
    let factory: (() => () => void) | undefined
    const inject = vi.fn((_name: string, callback: () => () => void) => {
      factory = callback
      return close
    })
    const { slots, raw, unregister } = fakeSlots({ inject })
    const handle = registerSlotWhenReady(
      { slots },
      { name: 'sidebar.footer.action', id: 'aw.account' },
      () => null,
      {
        scope: 'slots/accountFooter',
        timeoutMs: 500,
        now: clock.now,
        setTimeout: clock.setTimeout,
        clearTimeout: clock.clearTimeout,
        onError,
      },
    )
    clock.advance(499)
    expect(onError).not.toHaveBeenCalled()
    clock.advance(1)
    expect(onError).toHaveBeenCalledTimes(1)
    const [scope, error] = onError.mock.calls[0] as [string, Error]
    expect(scope).toBe('slots/accountFooter')
    expect(String(error.message)).toContain('sidebar.footer.action')
    expect(String(error.message)).toContain('500ms')
    // The timeout is a slow-boot report, not a hard stop: the canonical
    // inject subscription stays open so a later declaration still registers.
    expect(handle.isClosed()).toBe(false)
    expect(close).not.toHaveBeenCalled()
    expect(clock.pending()).toBe(0)

    // A late declaration after the timeout registers without another error.
    const cleanup = factory?.()
    expect(raw.register).toHaveBeenCalledTimes(1)
    expect(handle.isRegistered()).toBe(true)
    expect(handle.attempts()).toBe(1)
    expect(onError).toHaveBeenCalledTimes(1)
    clock.advance(5000)
    expect(onError).toHaveBeenCalledTimes(1)

    cleanup?.()
    expect(unregister).toHaveBeenCalledTimes(1)
    handle.dispose()
    expect(close).toHaveBeenCalledTimes(1)
    expect(handle.isClosed()).toBe(true)
  })

  it('teardown before declaration clears timers and records no error', () => {
    const clock = fakeClock()
    const onError = vi.fn()
    const close = vi.fn()
    const inject = vi.fn(() => close)
    const { slots } = fakeSlots({ inject })
    const handle = registerSlotWhenReady(
      { slots },
      { name: 'shell.bottom', id: 'aw.verification' },
      () => null,
      {
        scope: 'slots/verificationBanner',
        timeoutMs: 100,
        now: clock.now,
        setTimeout: clock.setTimeout,
        clearTimeout: clock.clearTimeout,
        onError,
      },
    )
    handle.dispose()
    clock.advance(10_000)
    expect(onError).not.toHaveBeenCalled()
    expect(close).toHaveBeenCalledTimes(1)
    expect(clock.pending()).toBe(0)
  })

  it('records an immediate error when the slot exists but registration fails', () => {
    const clock = fakeClock()
    const onError = vi.fn()
    const unregister = vi.fn()
    const { slots } = fakeSlots({
      inject: (_name: string, callback: () => () => void) => {
        callback()
        return () => {}
      },
      register: vi.fn(() => {
        throw new Error('single slot "x" already has a registration')
      }),
    })
    const handle = registerSlotWhenReady(
      { slots },
      { name: 'x' },
      () => null,
      {
        scope: 'slots/x',
        timeoutMs: 1000,
        now: clock.now,
        setTimeout: clock.setTimeout,
        clearTimeout: clock.clearTimeout,
        onError,
      },
    )
    expect(onError).toHaveBeenCalledTimes(1)
    expect(String((onError.mock.calls[0] as [string, Error])[1].message)).toContain('already has a registration')
    expect(handle.isClosed()).toBe(true)
    expect(unregister).not.toHaveBeenCalled()
    expect(clock.pending()).toBe(0)
  })

  it('records a late registration failure after the slow-boot timeout report', () => {
    const clock = fakeClock()
    const onError = vi.fn()
    let factory: (() => () => void) | undefined
    const inject = vi.fn((_name: string, callback: () => () => void) => {
      factory = callback
      return () => {}
    })
    const { slots } = fakeSlots({
      inject,
      register: vi.fn(() => {
        throw new Error('single slot "late" already has a registration')
      }),
    })
    const handle = registerSlotWhenReady(
      { slots },
      { name: 'late' },
      () => null,
      {
        scope: 'slots/late',
        timeoutMs: 500,
        now: clock.now,
        setTimeout: clock.setTimeout,
        clearTimeout: clock.clearTimeout,
        onError,
      },
    )
    clock.advance(500)
    expect(onError).toHaveBeenCalledTimes(1)
    expect(String((onError.mock.calls[0] as [string, Error])[1].message)).toContain('late')

    factory?.()
    expect(onError).toHaveBeenCalledTimes(2)
    expect(String((onError.mock.calls[1] as [string, Error])[1].message)).toContain('registration failed')
    expect(String((onError.mock.calls[1] as [string, Error])[1].message)).toContain('already has a registration')
    expect(handle.isClosed()).toBe(true)
    expect(clock.pending()).toBe(0)
    handle.dispose()
  })

  it('falls back to bounded retry when slots.inject itself throws', () => {
    const clock = fakeClock()
    const onError = vi.fn()
    let failures = 1
    const unregister = vi.fn()
    const register = vi.fn(() => {
      if (failures-- > 0) throw new Error('slot "y" is not declared')
      return unregister
    })
    const { slots } = fakeSlots({
      inject: vi.fn(() => {
        throw new Error('inject unavailable')
      }),
      register,
    })
    const handle = registerSlotWhenReady(
      { slots },
      { name: 'y' },
      () => null,
      {
        scope: 'slots/y',
        timeoutMs: 500,
        intervalMs: 100,
        now: clock.now,
        setTimeout: clock.setTimeout,
        clearTimeout: clock.clearTimeout,
        onError,
      },
    )
    expect(register).toHaveBeenCalledTimes(1)
    clock.advance(100)
    expect(register).toHaveBeenCalledTimes(2)
    expect(handle.isRegistered()).toBe(true)
    expect(onError).not.toHaveBeenCalled()
    handle.dispose()
    expect(unregister).toHaveBeenCalledTimes(1)
  })
})

describe('registerSlotWhenReady: bounded retry fallback', () => {
  it('retries until the slot is declared and stops once registered', () => {
    const clock = fakeClock()
    const onError = vi.fn()
    let failures = 2
    const unregister = vi.fn()
    const register = vi.fn(() => {
      if (failures-- > 0) throw new Error('slot "z" is not declared')
      return unregister
    })
    const { slots, raw } = fakeSlots({ register })
    const handle = registerSlotWhenReady(
      { slots },
      { name: 'z' },
      () => null,
      {
        scope: 'slots/z',
        timeoutMs: 1000,
        intervalMs: 100,
        now: clock.now,
        setTimeout: clock.setTimeout,
        clearTimeout: clock.clearTimeout,
        onError,
      },
    )
    expect(raw.register).toHaveBeenCalledTimes(1)
    clock.advance(50)
    expect(raw.register).toHaveBeenCalledTimes(1)
    clock.advance(50)
    expect(raw.register).toHaveBeenCalledTimes(2)
    clock.advance(100)
    expect(raw.register).toHaveBeenCalledTimes(3)
    expect(handle.isRegistered()).toBe(true)
    expect(handle.attempts()).toBe(3)
    clock.advance(5000)
    expect(raw.register).toHaveBeenCalledTimes(3)
    expect(onError).not.toHaveBeenCalled()
    handle.dispose()
    expect(unregister).toHaveBeenCalledTimes(1)
    expect(clock.pending()).toBe(0)
  })

  it('bounds the wait, reports the last registration error once and stops retrying', () => {
    const clock = fakeClock()
    const onError = vi.fn()
    const register = vi.fn(() => {
      throw new Error('slot "never" is not declared')
    })
    const { slots } = fakeSlots({ register })
    const handle = registerSlotWhenReady(
      { slots },
      { name: 'never' },
      () => null,
      {
        scope: 'slots/never',
        timeoutMs: 250,
        intervalMs: 100,
        now: clock.now,
        setTimeout: clock.setTimeout,
        clearTimeout: clock.clearTimeout,
        onError,
      },
    )
    clock.advance(250)
    expect(onError).toHaveBeenCalledTimes(1)
    const [scope, error] = onError.mock.calls[0] as [string, Error]
    expect(scope).toBe('slots/never')
    expect(String(error.message)).toContain('never')
    expect(String(error.message)).toContain('last registration error')
    expect(handle.isClosed()).toBe(true)
    const attempts = register.mock.calls.length
    clock.advance(10_000)
    expect(register.mock.calls.length).toBe(attempts)
    expect(onError).toHaveBeenCalledTimes(1)
    expect(clock.pending()).toBe(0)
  })

  it('stops retrying when disposed before the timeout', () => {
    const clock = fakeClock()
    const onError = vi.fn()
    const register = vi.fn(() => {
      throw new Error('not declared')
    })
    const { slots } = fakeSlots({ register })
    const handle = registerSlotWhenReady(
      { slots },
      { name: 'early' },
      () => null,
      {
        scope: 'slots/early',
        timeoutMs: 1000,
        intervalMs: 100,
        now: clock.now,
        setTimeout: clock.setTimeout,
        clearTimeout: clock.clearTimeout,
        onError,
      },
    )
    expect(register).toHaveBeenCalledTimes(1)
    handle.dispose()
    clock.advance(5000)
    expect(register).toHaveBeenCalledTimes(1)
    expect(onError).not.toHaveBeenCalled()
    expect(clock.pending()).toBe(0)
  })
})
