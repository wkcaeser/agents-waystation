/** Client-owned settings that are not part of the DSH Host document. */
export type BusyEnterBehavior = 'queue' | 'steer'

export const CONVERSATION_SETTINGS_NS = 'ui-conversation'
export const BUSY_ENTER_STORAGE = 'waystation.settings.ui-conversation'

export function readBusyEnter(): BusyEnterBehavior {
  try {
    const raw = localStorage.getItem(BUSY_ENTER_STORAGE)
    if (raw === null) return 'queue'
    const parsed = JSON.parse(raw) as { busyEnter?: unknown }
    return parsed.busyEnter === 'steer' ? 'steer' : 'queue'
  } catch {
    return 'queue'
  }
}
