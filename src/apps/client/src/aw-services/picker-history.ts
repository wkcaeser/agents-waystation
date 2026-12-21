/**
 * Shared coordination between the session/model picker's same-URL history
 * guard and the route synchroniser.
 *
 * The picker pushes one same-URL history entry while open so a browser/Android
 * Back gesture dismisses the sheet instead of leaving the app. While that
 * entry is active — and briefly while it is being rewound with history.back()
 * when the sheet closes through the UI — the route synchroniser must ignore
 * popstate. Otherwise the stale URL of a draft (`/s/<previous-session>`) makes
 * the route reopen the previous session when the picker closes (notably on
 * Apply).
 */

let activePickerGuards = 0
let rewindUntil = 0
const REWIND_GUARD_MS = 1500

/** Mark one pushed picker history entry active; release the returned handle. */
export function activatePickerHistoryGuard(): () => void {
  activePickerGuards += 1
  let released = false
  return () => {
    if (released) return
    released = true
    activePickerGuards = Math.max(0, activePickerGuards - 1)
  }
}

/** Arm the popstate suppression window around `history.back()`. */
export function armPickerHistoryRewind(now = Date.now()): void {
  rewindUntil = now + REWIND_GUARD_MS
}

/** Cancel the rewind window after its popstate was observed. */
export function clearPickerHistoryRewind(): void {
  rewindUntil = 0
}

/** True while a picker history entry is open or being rewound. */
export function isPickerHistoryNavigationGuarded(now = Date.now()): boolean {
  return activePickerGuards > 0 || now < rewindUntil
}

/** Test seam: reset module state between cases. */
export function resetPickerHistoryGuardForTests(): void {
  activePickerGuards = 0
  rewindUntil = 0
}
