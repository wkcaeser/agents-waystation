import { createSnapshotStore } from '@deepseek-ai/dsh-client-store'
import { setActiveSession } from '../session-selection'
import { record } from './core'
import { isRoutableSessionId, parseSessionId, planSessionRoute, sessionPath, sessionRouteUrl } from './route-helpers'
import type { RouteHistoryMethod, SessionRoutePlan } from './route-helpers'
import { startRouteSync as startRouteSyncCore } from './route-sync'
import type {
  RouteSyncHandle,
  RouteSyncOptions,
  RouteWorkspaceLike,
  RouteWorkspaceSelection,
} from './route-sync'
import type { AwRoute } from './types'

export { isRoutableSessionId, parseSessionId, planSessionRoute, sessionPath, sessionRouteUrl }
export type { RouteHistoryMethod, RouteSyncHandle, RouteSyncOptions, RouteWorkspaceLike, RouteWorkspaceSelection, SessionRoutePlan }

/* ------------------------------------------------------------------ */
/* Route store                                                         */
/* ------------------------------------------------------------------ */

function initialPathname(): string {
  try {
    return typeof location !== 'undefined' ? location.pathname : '/'
  } catch {
    return '/'
  }
}

export const routeStore = createSnapshotStore<AwRoute>({
  path: initialPathname(),
  sessionId: parseSessionId(initialPathname()),
})

/**
 * Publish the route parsed from the current URL to the AW active-session store
 * and the optional shell route hook. Kept synchronous; history failures never
 * reach here.
 */
export function publishRoute(): void {
  const path = initialPathname()
  const route: AwRoute = {
    path,
    sessionId: parseSessionId(path),
  }
  routeStore.set(route)
  // Deep link `/s/<id>` selects the session immediately; the conversation host
  // opens it from the active-session store.
  setActiveSession(route.sessionId)
  const hook = (globalThis as Record<string, unknown>).__AW_ROUTE__
  if (typeof hook === 'function') {
    try {
      ;(hook as (value: AwRoute) => void)(route)
    } catch (error) {
      record('route hook', error)
    }
    return
  }
  // The real router attaches later; expose the pending decision instead.
  ;(globalThis as Record<string, unknown>).__AW_PENDING_ROUTE__ = route
}


/* ------------------------------------------------------------------ */
/* Active-session ↔ URL sync                                           */
/* ------------------------------------------------------------------ */

/** Production entry point: the sync publishes through this module's store. */
export function startRouteSync(options: RouteSyncOptions): RouteSyncHandle {
  return startRouteSyncCore({ publish: publishRoute, ...options })
}
