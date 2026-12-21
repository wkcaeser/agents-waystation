/**
 * Small accessibility helpers shared by AW's React dialogs and DOM panels.
 * The pure key/focus-index logic is unit-tested under Node; the DOM install
 * helpers run only in the browser.
 */

/** True for the keys that activate a button/row when focused. */
export function isActivationKey(key: string): boolean {
  return key === 'Enter' || key === ' ' || key === 'Spacebar'
}

/**
 * Keyboard activation for role="button"/treeitem rows: Enter and Space run the
 * action, while key repeat is ignored so holding the key does not re-trigger.
 */
export function activationKeyIntent(event: {
  key: string
  repeat?: boolean
  preventDefault?: () => void
}): boolean {
  if (event.repeat === true || !isActivationKey(event.key)) return false
  event.preventDefault?.()
  return true
}

/**
 * Next focus index when Tab/Shift+Tab wraps inside a list of `count` items.
 * `currentIndex` may be -1 when focus is outside the list.
 */
export function focusTrapIndex(currentIndex: number, count: number, shift: boolean): number {
  if (count <= 0) return -1
  if (currentIndex < 0 || currentIndex >= count) return shift ? count - 1 : 0
  return (currentIndex + (shift ? -1 : 1) + count) % count
}

export const FOCUSABLE_SELECTOR = [
  'a[href]',
  'button:not([disabled])',
  'input:not([disabled]):not([type="hidden"])',
  'select:not([disabled])',
  'textarea:not([disabled])',
  '[tabindex]:not([tabindex="-1"])',
].join(', ')

/** Focusable descendants of a dialog/panel in DOM order. */
export function focusableElements(root: ParentNode): HTMLElement[] {
  const nodes = root.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR)
  const list: HTMLElement[] = []
  for (const node of nodes) {
    if (node.hasAttribute('disabled') || node.getAttribute('aria-hidden') === 'true') continue
    list.push(node)
  }
  return list
}

export interface DialogFocusOptions {
  /** Called for Escape (before focus restoration). */
  onEscape: () => void
  /** Initial element to focus; defaults to the first focusable descendant or the panel. */
  initialFocus?: HTMLElement | null
  /** Element to restore focus to on teardown; defaults to the active element at install time. */
  returnFocus?: HTMLElement | null
  /** Set false to skip focus restoration. Default true. */
  restoreFocus?: boolean
}

/**
 * Give a dialog/panel Escape-to-close, an initial focus target, a Tab focus
 * trap and focus restoration to the trigger when the returned disposer runs.
 * The panel should carry `role="dialog"`, `aria-modal="true"` and
 * `tabindex="-1"` so it can receive focus when it has no focusable children.
 */
export function installDialogFocus(panel: HTMLElement, options: DialogFocusOptions): () => void {
  const previous =
    options.returnFocus !== undefined
      ? options.returnFocus
      : typeof document !== 'undefined' && typeof HTMLElement !== 'undefined' && document.activeElement instanceof HTMLElement
        ? document.activeElement
        : null
  const initial = options.initialFocus ?? focusableElements(panel)[0] ?? panel
  try {
    initial.focus({ preventScroll: true })
  } catch {
    // Focus is best effort (detached/hidden panel).
  }

  const onKeyDown = (event: KeyboardEvent): void => {
    if (event.key === 'Escape') {
      if (event.defaultPrevented) return
      event.preventDefault()
      event.stopPropagation()
      options.onEscape()
      return
    }
    if (event.key !== 'Tab') return
    const focusables = focusableElements(panel)
    if (focusables.length === 0) {
      event.preventDefault()
      try {
        panel.focus({ preventScroll: true })
      } catch {
        // ignore
      }
      return
    }
    const active = typeof document !== 'undefined' ? document.activeElement : null
    const currentIndex = focusables.indexOf(active as HTMLElement)
    const nextIndex = focusTrapIndex(currentIndex, focusables.length, event.shiftKey)
    if (nextIndex < 0) return
    event.preventDefault()
    try {
      focusables[nextIndex]!.focus({ preventScroll: true })
    } catch {
      // ignore
    }
  }
  panel.addEventListener('keydown', onKeyDown)
  // Catch Escape when focus somehow escaped the panel (e.g. body).
  const onDocumentKeyDown = (event: KeyboardEvent): void => {
    if (event.key !== 'Escape' || event.defaultPrevented) return
    if (!panel.isConnected) return
    if (panel.contains(event.target as Node | null)) return
    event.preventDefault()
    event.stopPropagation()
    options.onEscape()
  }
  if (typeof document !== 'undefined') document.addEventListener('keydown', onDocumentKeyDown, true)

  let disposed = false
  return () => {
    if (disposed) return
    disposed = true
    panel.removeEventListener('keydown', onKeyDown)
    if (typeof document !== 'undefined') document.removeEventListener('keydown', onDocumentKeyDown, true)
    if (options.restoreFocus === false) return
    if (previous !== null && previous.isConnected) {
      try {
        previous.focus({ preventScroll: true })
      } catch {
        // ignore
      }
    }
  }
}
