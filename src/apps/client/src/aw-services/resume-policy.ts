/**
 * Pure decision helper for resuming the realtime socket after the page or app
 * becomes visible again. A healthy socket must not be force-replaced on every
 * short background/foreground cycle; only a long hidden period (possible
 * half-open socket) or an offline socket justifies a wake/force-wake.
 */

/** Hidden durations at or above this threshold may have a half-open socket. */
export const RESUME_FORCE_WAKE_MS = 60_000

export type ResumeWake = 'none' | 'wake' | 'force-wake'

/** Initial hidden timestamp when the page is already hidden at install time. */
export function initialHiddenAt(visibilityState: string | undefined, now = Date.now()): number | null {
  return visibilityState === 'hidden' ? now : null
}

/** Plan for a `visibilitychange` to visible. */
export function planVisibilityResume(input: { hiddenForMs: number; online: boolean }): ResumeWake {
  const longHidden = input.hiddenForMs >= RESUME_FORCE_WAKE_MS
  if (input.online && !longHidden) return 'none'
  return longHidden ? 'force-wake' : 'wake'
}

/**
 * Plan for a `pageshow`. Only a back/forward-cache restore needs a resume; the
 * initial boot fires `pageshow` with persisted=false and must not replace the
 * connection that just started.
 */
export function planPageShowResume(persisted: boolean): ResumeWake {
  return persisted ? 'force-wake' : 'none'
}

/** Plan for the browser's `online` event: only wake when we are offline. */
export function planOnlineResume(online: boolean): ResumeWake {
  return online ? 'none' : 'wake'
}
