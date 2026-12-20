import type { AwClient } from '../services/aw-client'
import { AW_AUTH_UNVERIFIED_CODE } from '../services/aw-client'

export function record(scope: string, error: unknown): void {
  const bucket = ((globalThis as Record<string, unknown>).__AW_BOOT_ERRORS__ ??= []) as unknown[]
  bucket.push({ scope, error: String(error) })
  // Keep the browser console useful without printing account data.
  console.error(`[aw.services] ${scope}:`, error)
}

export function showFatal(title: string, message: string): void {
  const show = (globalThis as Record<string, unknown>).__AW_SHOW_FATAL__
  if (typeof show === 'function') {
    ;(show as (t: string, m: string) => void)(title, message)
  }
}

export function isUnauthorized(error: unknown): boolean {
  if (typeof error !== 'object' || error === null) return false
  const candidate = error as { status?: unknown; code?: unknown; message?: unknown }
  // The refresh endpoint could not be reached / failed transiently: the
  // session is unverified, not known-expired. Keep retrying instead of
  // redirecting to login.
  if (candidate.code === AW_AUTH_UNVERIFIED_CODE) return false
  return (
    candidate.status === 401 ||
    candidate.code === 401 ||
    candidate.code === 'unauthorized' ||
    /401|unauthorized/i.test(String(candidate.message ?? ''))
  )
}

export function redirectToLogin(): void {
  const global = globalThis as Record<string, unknown>
  if (global.__AW_REDIRECTING__ === true) return
  global.__AW_REDIRECTING__ = true
  const next = location.pathname + location.search
  location.replace('/login?next=' + encodeURIComponent(next))
}

export async function checkSession(client: AwClient): Promise<boolean> {
  try {
    const me = await client.me()
    ;(globalThis as Record<string, unknown>).__AW_ME__ = me
    return true
  } catch (error) {
    if (isUnauthorized(error)) {
      redirectToLogin()
      return false
    }
    // The HTML auth gate already rejects 401 before boot; any other failure is
    // logged but must not blank the UI.
    record('auth/me', error)
    return true
  }
}

/* ------------------------------------------------------------------ */
/* Routes                                                              */
/* ------------------------------------------------------------------ */
