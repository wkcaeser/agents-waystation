/**
 * Pure `/s/<id>` route helpers shared by the client router and Vitest.
 * No DOM, store or vendor-module imports so it runs under Node.
 */

/* ------------------------------------------------------------------ */
/* Pure route helpers (shared by the client and Vitest)                */
/* ------------------------------------------------------------------ */

/** Parse the session id out of `/s/<id>` (tolerating a trailing slash). */
export function parseSessionId(pathname: string): string | null {
  const match = /^\/s\/([^/]+)\/?$/.exec(pathname)
  if (match === null) return null
  try {
    return decodeURIComponent(match[1])
  } catch {
    return match[1]
  }
}

/** A durable, URL-addressable session id. Drafts (`draft:*`) are ephemeral. */
export function isRoutableSessionId(sessionId: unknown): boolean {
  if (typeof sessionId !== 'string') return false
  const trimmed = sessionId.trim()
  return trimmed !== '' && !trimmed.startsWith('draft:')
}

/** Canonical session path for one id. */
export function sessionPath(sessionId: string): string {
  return `/s/${encodeURIComponent(sessionId)}`
}

/** Append the current query/hash conventions to a pathname. */
export function sessionRouteUrl(
  pathname: string,
  locationLike: { search?: string; hash?: string } | null | undefined,
): string {
  return `${pathname}${locationLike?.search ?? ''}${locationLike?.hash ?? ''}`
}

export type RouteHistoryMethod = 'none' | 'push' | 'replace'

export interface SessionRoutePlan {
  readonly pathname: string
  readonly method: RouteHistoryMethod
}

/**
 * Decide how the URL should follow a stock session selection.
 *
 * - a real session id that differs from `/s/<current>` is pushed;
 * - clearing the selection leaves a stale `/s/<id>` for `/`;
 * - drafts and non-session routes are left alone.
 * Canonicalisation of legacy aliases uses `replace` elsewhere.
 */
export function planSessionRoute(
  currentPathname: string,
  sessionId: string | null | undefined,
): SessionRoutePlan {
  const current = parseSessionId(currentPathname)
  if (typeof sessionId === 'string' && isRoutableSessionId(sessionId)) {
    if (current === sessionId) return { pathname: currentPathname, method: 'none' }
    return { pathname: sessionPath(sessionId), method: 'push' }
  }
  // An ephemeral draft never becomes a URL.
  if (typeof sessionId === 'string' && sessionId.trim().startsWith('draft:')) {
    return { pathname: currentPathname, method: 'none' }
  }
  if (current !== null) return { pathname: '/', method: 'push' }
  return { pathname: currentPathname, method: 'none' }
}

