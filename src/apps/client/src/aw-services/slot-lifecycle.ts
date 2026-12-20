/**
 * Slot registration lifecycle helper.
 *
 * The stock slots service exposes `slots.inject(name, factory)`: it subscribes
 * to a slot's declaration and runs the factory when the slot is (re)declared,
 * disposing the previous registration on undeclare and on plugin teardown.
 * That is the canonical readiness/effect API (all vendored UI packages use
 * it), so prefer it when available. In stripped-down test/runtime harnesses
 * without `inject`, fall back to a bounded short retry that stops when the
 * teardown disposer runs and records one clear boot error if the slot never
 * appears.
 *
 * Old AW code retried 900 × 200 ms (3 minutes of timers) per slot with no
 * cleanup and no teardown; this helper bounds the wait and always exposes a
 * disposer.
 */
import type { PluginContext } from './types'

export interface SlotLifecycleOptions {
  /** Diagnostics scope passed to `onError`, e.g. `slots/accountFooter`. */
  scope: string
  /**
   * Maximum wait before reporting a slow/undeclared slot once. The canonical
   * `slots.inject` subscription stays alive for a late declaration. Default 15s.
   */
  timeoutMs?: number
  /** Retry interval when `slots.inject` is unavailable. Default 100ms. */
  intervalMs?: number
  /** Dependency-injection seams (tests). */
  now?: () => number
  setTimeout?: (handler: () => void, ms: number) => unknown
  clearTimeout?: (handle: unknown) => void
  onError?: (scope: string, error: unknown) => void
}

export interface SlotRegistrationHandle {
  /** Stop waiting, remove the registration and clear all timers. Idempotent. */
  dispose(): void
  /** Whether the registration is currently live. */
  isRegistered(): boolean
  /** Whether the handle was disposed or registration failed hard. */
  isClosed(): boolean
  /** Number of registration attempts (1 for the inject path until declared). */
  attempts(): number
}

const DEFAULT_TIMEOUT_MS = 15_000
const DEFAULT_INTERVAL_MS = 100

function slotMissingError(name: string, timeoutMs: number, lastError?: unknown): Error {
  const suffix = lastError === undefined ? '' : `; last registration error: ${String(lastError)}`
  return new Error(`slot "${name}" was not declared within ${timeoutMs}ms${suffix}`)
}

/**
 * Register a slot component once its slot declaration exists.
 * @param ctx - plugin context providing `slots`.
 * @param options - slot registration options (name, id/key/order/priority...).
 * @param component - slot component.
 * @param lifecycle - diagnostics + timing options.
 * @returns handle exposing the live state and a teardown disposer.
 */
export function registerSlotWhenReady(
  ctx: Pick<PluginContext, 'slots'>,
  options: Record<string, unknown>,
  component: (props: never) => unknown,
  lifecycle: SlotLifecycleOptions,
): SlotRegistrationHandle {
  const name = typeof options.name === 'string' ? options.name : '(unnamed)'
  const timeoutMs = lifecycle.timeoutMs ?? DEFAULT_TIMEOUT_MS
  const intervalMs = lifecycle.intervalMs ?? DEFAULT_INTERVAL_MS
  const now = lifecycle.now ?? (() => Date.now())
  const setTimer =
    lifecycle.setTimeout ?? ((handler: () => void, ms: number) => globalThis.setTimeout(handler, ms) as unknown)
  const clearTimer =
    lifecycle.clearTimeout ??
    ((handle: unknown) => {
      globalThis.clearTimeout(handle as ReturnType<typeof setTimeout>)
    })
  const onError = lifecycle.onError

  const slots = ctx.slots
  let disposed = false
  let closed = false
  let reportedMissing = false
  let reportedRegistrationFailure = false
  let registered = false
  let attempts = 0
  let registrationDispose: (() => void) | undefined
  let closeInject: (() => void) | undefined
  let retryTimer: unknown
  let watchdogTimer: unknown
  let lastError: unknown

  const clearTimers = (): void => {
    if (retryTimer !== undefined) {
      clearTimer(retryTimer)
      retryTimer = undefined
    }
    if (watchdogTimer !== undefined) {
      clearTimer(watchdogTimer)
      watchdogTimer = undefined
    }
  }

  const close = (): void => {
    disposed = true
    clearTimers()
    const injectClose = closeInject
    closeInject = undefined
    try {
      injectClose?.()
    } catch {
      // The slots service may already be disposed with the plugin.
    }
    const unregister = registrationDispose
    registrationDispose = undefined
    if (registered && unregister !== undefined) {
      registered = false
      try {
        unregister()
      } catch {
        // Idempotent best effort on teardown.
      }
    }
  }

  const reportMissing = (): void => {
    if (registered || closed || reportedMissing) return
    reportedMissing = true
    onError?.(lifecycle.scope, slotMissingError(name, timeoutMs, lastError))
  }

  const armWatchdog = (): void => {
    if (watchdogTimer !== undefined) return
    watchdogTimer = setTimer(() => {
      watchdogTimer = undefined
      // The canonical inject subscription stays alive: a slow or lazy plugin
      // may still declare the slot after the watchdog window, and closing the
      // subscription here would drop the AW registration permanently. Record
      // the slow boot once and keep waiting for the declaration.
      reportMissing()
    }, timeoutMs)
  }

  const handle: SlotRegistrationHandle = {
    dispose: close,
    isRegistered: () => registered,
    isClosed: () => closed || disposed,
    attempts: () => attempts,
  }

  const tryRegister = (): boolean => {
    attempts += 1
    try {
      const dispose = slots.register(options, component)
      if (disposed || closed) {
        // Registration arrived after teardown/timeout; do not keep it.
        try {
          dispose()
        } catch {
          // Best effort.
        }
        return false
      }
      registrationDispose = typeof dispose === 'function' ? (dispose as () => void) : undefined
      registered = true
      lastError = undefined
      if (retryTimer !== undefined) {
        clearTimer(retryTimer)
        retryTimer = undefined
      }
      if (watchdogTimer !== undefined) {
        clearTimer(watchdogTimer)
        watchdogTimer = undefined
      }
      return true
    } catch (error) {
      lastError = error
      return false
    }
  }

  if (typeof slots.inject === 'function') {
    // Canonical path: the slots service subscribes to the declaration, runs
    // this factory when the slot exists, and disposes the returned registration
    // on undeclare or teardown. The watchdog bounds an unavailable slot and
    // records one boot error instead of waiting forever.
    armWatchdog()
    try {
      const controllerClose = slots.inject(name, () => {
        if (disposed || closed) return () => {}
        if (tryRegister()) {
          // The slots service disposes this effect on undeclare/teardown; the
          // returned cleanup releases our registration once.
          return () => {
            const dispose = registrationDispose
            registrationDispose = undefined
            registered = false
            try {
              dispose?.()
            } catch {
              // Best effort; the service may already have released the entry.
            }
          }
        }
        // The slot is declared but registration itself failed (duplicate id,
        // undeclared child...). Record it now instead of waiting for the
        // watchdog, and stop scheduling further work.
        closed = true
        clearTimers()
        if (!reportedRegistrationFailure) {
          reportedRegistrationFailure = true
          onError?.(lifecycle.scope, new Error(`slot "${name}" registration failed: ${String(lastError)}`))
        }
        return () => {}
      })
      if (typeof controllerClose === 'function') closeInject = controllerClose as () => void
    } catch (error) {
      lastError = error
      // If injection itself failed, fall through to the bounded retry below.
      clearTimers()
      closeInject = undefined
      reportFallback()
    }
  } else {
    reportFallback()
  }

  function reportFallback(): void {
    const startedAt = now()
    const attempt = (): void => {
      retryTimer = undefined
      if (disposed || closed) return
      if (tryRegister()) return
      const elapsed = now() - startedAt
      if (elapsed >= timeoutMs) {
        // Without the canonical `inject` readiness API there is no late
        // registration path; report once and stop the retry timer.
        reportMissing()
        closed = true
        clearTimers()
        return
      }
      const remaining = Math.max(0, timeoutMs - elapsed)
      retryTimer = setTimer(attempt, Math.min(intervalMs, remaining))
    }
    attempt()
  }

  return handle
}
