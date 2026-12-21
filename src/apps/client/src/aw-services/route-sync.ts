/**
 * Browser-only active-session ↔ URL synchroniser. Kept free of runtime
 * vendor imports (`@deepseek-ai/dsh-client-store`) so it can be exercised with
 * fake window/history objects in Vitest; `routing.ts` wires the real
 * `publishRoute` callback in production.
 */
import { parseSessionId, planSessionRoute, sessionPath, sessionRouteUrl } from './route-helpers'
import { isPickerHistoryNavigationGuarded } from './picker-history'

/* ------------------------------------------------------------------ */
/* Active-session ↔ URL sync                                           */
/* ------------------------------------------------------------------ */

/** Structural view of the stock `uiWorkspace` service internals we sync with. */
export interface RouteWorkspaceSelection {
  getSnapshot(): unknown
  subscribe(listener: () => void): () => void
}

export interface RouteWorkspaceLike {
  selection?: RouteWorkspaceSelection
  openSession?: (sessionId: string) => void
  /** Private runtime hook used by the stock sidebar to return home. */
  clearMain?: () => void
}

export interface RouteSyncOptions {
  /** Resolve the stock workspace service (undefined until it activates). */
  getWorkspace: () => RouteWorkspaceLike | undefined
  onError?: (scope: string, error: unknown) => void
  /** Poll interval while waiting for `uiWorkspace`. Default 100ms. */
  intervalMs?: number
  /** Max wait for `uiWorkspace` before recording an error. Default 15s. */
  timeoutMs?: number
  /** Legacy-alias canonicalisation; defaults to `GET /api/v1/sessions/<id>`. */
  fetchCanonical?: (sessionId: string) => Promise<string | null>
  /** Publish the route after every URL change (the real router updates its store). */
  publish?: () => void
}

export interface RouteSyncHandle {
  dispose(): void
}

/** A selection change only counts as a user choice while it follows a gesture. */
const USER_INTENT_WINDOW_MS = 2_000

async function defaultFetchCanonical(sessionId: string): Promise<string | null> {
  if (typeof fetch !== 'function') return null
  const response = await fetch(`/api/v1/sessions/${encodeURIComponent(sessionId)}`, {
    credentials: 'include',
    headers: { Accept: 'application/json' },
  })
  if (!response.ok) return null
  const body = (await response.json().catch(() => null)) as { id?: unknown } | null
  const id = typeof body?.id === 'string' ? body.id.trim() : ''
  return id === '' ? null : id
}

function readSelectionId(workspace: RouteWorkspaceLike | undefined): string | null {
  try {
    const snapshot = workspace?.selection?.getSnapshot?.()
    if (snapshot === null || typeof snapshot !== 'object') return null
    const id = (snapshot as { sessionId?: unknown }).sessionId
    return typeof id === 'string' && id !== '' ? id : null
  } catch {
    return null
  }
}

/**
 * Single active-session/route synchroniser:
 *
 * - the stock workspace selection (sidebar clicks, deep links, new sessions)
 *   drives `/s/<id>` through `history.pushState` (or `replaceState` for the
 *   initial page load) while preserving the current query/hash;
 * - `popstate` / back-forward publishes the route, opens the session selected
 *   by the URL and canonicalises legacy aliases with `replaceState`;
 * - history failures are swallowed when the History API is unavailable;
 * - everything is torn down by the returned disposer.
 *
 * Safe to call only in a browser (the application calls it from `apply`).
 */
export function startRouteSync(options: RouteSyncOptions): RouteSyncHandle {
  if (typeof window === 'undefined' || typeof location === 'undefined') {
    return { dispose: () => {} }
  }
  const onError = options.onError ?? (() => {})
  const publish = options.publish ?? (() => {})
  const intervalMs = options.intervalMs ?? 100
  const timeoutMs = options.timeoutMs ?? 15_000
  const fetchCanonical = options.fetchCanonical ?? defaultFetchCanonical
  const history: History | undefined = window.history
  const loc = location
  let disposed = false
  let workspace: RouteWorkspaceLike | undefined
  let unsubscribeSelection: (() => void) | undefined
  let pollTimer: ReturnType<typeof setTimeout> | undefined
  let openToken = 0
  let pendingRoute: string | null = null
  /** Selection observed when the pending route open started (restored/stale). */
  let pendingSelection: string | null = null
  /** Gesture token captured when the pending route open started. */
  let pendingIntentToken = 0
  let userIntentToken = 0
  let lastUserIntentAt = 0
  const markUserIntent = (): void => {
    userIntentToken += 1
    lastUserIntentAt = Date.now()
  }
  /**
   * Only a gesture on a session/workspace control inside the sidebar counts as
   * selection intent. Main-pane file trees, composer anchors/clicks and global
   * keypresses must not cancel an in-flight deep link just because a workspace
   * restore lands within 2s.
   */
  const isSelectionIntentTarget = (event: Event, kind: string): boolean => {
    const target = (event as { target?: unknown } | null | undefined)?.target
    if (target === null || typeof target !== 'object') return false
    const el = target as { closest?: (selector: string) => unknown; tagName?: unknown }
    if (typeof el.closest !== 'function') return false
    try {
      const sidebar = el.closest('[data-slot^="sidebar"], aside')
      if (sidebar === null) return false
      if (kind === 'keydown') {
        const tag = typeof el.tagName === 'string' ? el.tagName.toUpperCase() : ''
        if (tag === 'INPUT' || tag === 'TEXTAREA') return false
        if (el.closest('[contenteditable="true"]') !== null) return false
      }
      return (
        el.closest(
          '[data-row-key^="session:"], [data-row-key^="workspace:"], [role="treeitem"], button, [role="button"], [role="option"], a[href]',
        ) !== null
      )
    } catch {
      return false
    }
  }
  let workspaceWaiters: Array<(workspace: RouteWorkspaceLike | undefined) => void> = []
  const historyWrite = (method: 'push' | 'replace', pathname: string): boolean => {
    if (history === undefined) return false
    try {
      const url = sessionRouteUrl(pathname, loc)
      if (method === 'push') history.pushState(null, '', url)
      else history.replaceState(history.state ?? null, '', url)
    } catch {
      // History may be unavailable (sandboxed webview / privacy mode).
      return false
    }
    publish()
    return true
  }

  const readSelection = (): string | null => readSelectionId(workspace)

  const waitForWorkspace = (): Promise<RouteWorkspaceLike | undefined> => {
    if (workspace !== undefined) return Promise.resolve(workspace)
    if (disposed) return Promise.resolve(undefined)
    return new Promise((resolve) => {
      workspaceWaiters.push(resolve)
    })
  }

  const openRoute = (sessionId: string): void => {
    const token = ++openToken
    pendingRoute = sessionId
    pendingSelection = readSelection()
    pendingIntentToken = userIntentToken
    void (async () => {
      const ws = await waitForWorkspace()
      if (disposed || token !== openToken) return
      if (ws === undefined) {
        pendingRoute = null
        pendingSelection = null
        return
      }
      let canonical: string | null = null
      try {
        canonical = await fetchCanonical(sessionId)
      } catch (error) {
        onError('route/canonical', error)
      }
      if (disposed || token !== openToken) return
      let target = sessionId
      if (canonical !== null && canonical !== '' && canonical !== sessionId) {
        // A migrated session can be addressed by its legacy (ACP) id. Rewrite
        // the address bar to the canonical id before opening it.
        target = canonical
        pendingRoute = canonical
        if (!historyWrite('replace', sessionPath(canonical))) {
          // History unavailable: still select the canonical session, and
          // publish what the URL currently says.
          publish()
        }
      } else {
        publish()
      }
      try {
        ws.openSession?.(target)
      } catch (error) {
        onError('route/openSession', error)
      }
      if (pendingRoute === target) {
        pendingRoute = null
        pendingSelection = null
      }
    })()
  }

  const handleSelection = (initial: boolean): void => {
    if (disposed) return
    const next = readSelection()
    const isDraft = next !== null && next.startsWith('draft:')
    if (pendingRoute !== null) {
      // A deep link / route-driven open is in flight. Its own selection
      // acknowledges it; a restored/stale selection that arrives while the
      // stock workspace initialises must not cancel it. Only an explicit user
      // gesture after the open started may supersede the route.
      if (!isDraft && next === pendingRoute) {
        pendingRoute = null
        pendingSelection = null
        return
      }
      const userChose =
        userIntentToken !== pendingIntentToken && Date.now() - lastUserIntentAt <= USER_INTENT_WINDOW_MS
      if (!userChose) return
      // The user picked a different session (or started a draft) while the
      // route open was still resolving: their choice wins, so cancel the
      // in-flight open. A draft id is never written to the URL; remove a stale
      // /s/<id> address instead so a reload does not reopen the deep link.
      pendingRoute = null
      pendingSelection = null
      openToken += 1
      if (isDraft) {
        if (parseSessionId(loc.pathname) !== null) historyWrite('replace', '/')
        return
      }
    } else if (isDraft) {
      // The picker's history guard and a browser refresh must not revive the
      // session that was open before this ephemeral draft was started.
      if (parseSessionId(loc.pathname) !== null) historyWrite('replace', '/')
      return
    }
    const plan = planSessionRoute(loc.pathname, next)
    if (plan.method === 'none') return
    // A restored selection on first attach replaces '/' instead of adding a
    // back-button entry to the page the user just opened.
    const method = initial && plan.method === 'push' ? 'replace' : plan.method
    historyWrite(method, plan.pathname)
  }

  const onPopState = (): void => {
    if (disposed) return
    // The harness/model picker has its own same-URL history entry. Its Back
    // gesture and its UI-close rewind belong to the picker, not to route
    // navigation; reacting here would reopen the previous session (or clear a
    // new-session draft) behind the sheet.
    if (isPickerHistoryNavigationGuarded()) return
    const id = parseSessionId(loc.pathname)
    if (id === null || id === '') {
      // `/` is the canonical URL for an ephemeral new-session draft. Popstate
      // arriving there (for example a duplicate picker entry or browser
      // Forward) must not clear the active draft.
      const selection = readSelection()
      if (selection !== null && selection.startsWith('draft:')) return
      publish()
      pendingRoute = null
      pendingSelection = null
      openToken += 1
      try {
        workspace?.clearMain?.()
      } catch (error) {
        onError('route/clearMain', error)
      }
      return
    }
    publish()
    if (readSelection() === id) {
      pendingRoute = null
      pendingSelection = null
      return
    }
    openRoute(id)
  }

  const attachWorkspace = (ws: RouteWorkspaceLike): void => {
    workspace = ws
    if (pollTimer !== undefined) {
      clearTimeout(pollTimer)
      pollTimer = undefined
    }
    const waiters = workspaceWaiters.splice(0)
    for (const resolve of waiters) resolve(ws)
    try {
      const selection = ws.selection
      if (selection !== undefined && typeof selection.subscribe === 'function') {
        unsubscribeSelection = selection.subscribe(() => handleSelection(false))
      }
    } catch (error) {
      onError('route/selection', error)
    }
    if (pendingRoute !== null) {
      if (readSelection() === pendingRoute) {
        pendingRoute = null
        pendingSelection = null
      } else {
        openRoute(pendingRoute)
      }
    } else {
      handleSelection(true)
    }
  }

  const startedAt = Date.now()
  const pollWorkspace = (): void => {
    if (disposed) return
    let ws: RouteWorkspaceLike | undefined
    try {
      ws = options.getWorkspace()
    } catch (error) {
      onError('route/workspace', error)
    }
    if (ws !== undefined) {
      attachWorkspace(ws)
      return
    }
    if (Date.now() - startedAt >= timeoutMs) {
      for (const resolve of workspaceWaiters.splice(0)) resolve(undefined)
      onError('route/workspace', new Error(`uiWorkspace service was not available within ${timeoutMs}ms`))
      return
    }
    pollTimer = setTimeout(pollWorkspace, intervalMs)
  }

  // Publish the URL's session immediately for the conversation host, then
  // wait for the stock workspace service to attach selection sync.
  publish()
  const initial = parseSessionId(loc.pathname)
  pendingRoute = initial !== null && initial !== '' ? initial : null
  pollWorkspace()
  window.addEventListener('popstate', onPopState)
  const gestureEvents = ['pointerdown', 'mousedown', 'touchstart', 'keydown', 'click'] as const
  const gestureListeners = gestureEvents.map((type) => {
    const listener = (event: Event): void => {
      if (isSelectionIntentTarget(event, type)) markUserIntent()
    }
    window.addEventListener(type, listener, true)
    return { type, listener }
  })

  return {
    dispose: () => {
      if (disposed) return
      disposed = true
      pendingRoute = null
      pendingSelection = null
      pendingIntentToken = 0
      openToken += 1
      if (pollTimer !== undefined) {
        clearTimeout(pollTimer)
        pollTimer = undefined
      }
      for (const resolve of workspaceWaiters.splice(0)) resolve(undefined)
      window.removeEventListener('popstate', onPopState)
      for (const entry of gestureListeners) window.removeEventListener(entry.type, entry.listener, true)
      try {
        unsubscribeSelection?.()
      } catch (error) {
        onError('route/selection', error)
      }
      unsubscribeSelection = undefined
    },
  }
}
