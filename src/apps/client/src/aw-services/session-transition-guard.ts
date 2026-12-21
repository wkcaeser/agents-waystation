import { t } from '../i18n'

/**
 * DSH session creation and session switching are asynchronous React commits.
 * Unmounting a large conversation can block the main thread for hundreds of
 * milliseconds (longer on slower WebViews). While that work runs, the previous
 * conversation stays visible and hit-testable, so a quick second tap aimed at
 * the incoming page can activate a link (for example a file download) on the
 * outgoing page at the same coordinates.
 *
 * Intercept known new-session and session-switch controls, paint a blocking
 * transition guard first, then replay the original click on a later frame.
 * Taps during the switch hit the guard instead of the outgoing DOM; the guard
 * clears as soon as the active conversation changes (or on a bounded fallback).
 */

/** Normalize a button label and recognize the known new-session controls. */
export function isNewSessionControlLabel(label: string): boolean {
  const normalized = label.replace(/\s+/g, ' ').trim()
  if (normalized === '') return false
  return (
    /^(?:在.+中)?新建会话$/.test(normalized) ||
    normalized === '新会话' ||
    /^new (?:chat|session|conversation)(?: in .+)?$/i.test(normalized)
  )
}

/** Extract the session id from a sidebar session row's `data-row-key`. */
export function sessionIdFromRowKey(rowKey: string | null): string {
  if (rowKey === null || !rowKey.startsWith('session:')) return ''
  return rowKey.slice('session:'.length).trim()
}

type TransitionKind = 'new-session' | 'session-switch'

interface TransitionTarget {
  element: HTMLElement
  kind: TransitionKind
  /** Known destination for sidebar session rows; empty for search results. */
  targetSession: string
}

export let sessionTransitionGuardInstalled = false
let clearActiveGuard: (() => void) | undefined

export function installSessionTransitionGuard(): void {
  if (typeof document === 'undefined' || sessionTransitionGuardInstalled) return
  sessionTransitionGuardInstalled = true
  if (document.getElementById('aw-session-transition-guard-styles') === null) {
    const style = document.createElement('style')
    style.id = 'aw-session-transition-guard-styles'
    style.textContent = `
.aw-session-transition-guard {
  position: fixed;
  inset: 0;
  z-index: 2147483640;
  display: flex;
  align-items: center;
  justify-content: center;
  background: rgba(0, 0, 0, 0.06);
  pointer-events: auto;
  touch-action: none;
  -webkit-tap-highlight-color: transparent;
}
.aw-session-transition-guard-card {
  display: inline-flex;
  align-items: center;
  gap: 10px;
  padding: 10px 14px;
  border: 1px solid var(--dsw-alias-border-l1, rgba(0, 0, 0, 0.08));
  border-radius: 999px;
  background: var(--dsw-alias-bg-layer-1, #fff);
  color: var(--dsw-alias-label-primary, #1d1d1f);
  box-shadow: 0 10px 32px rgba(0, 0, 0, 0.18);
  font: 500 13px/18px -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
  pointer-events: none;
}
.aw-session-transition-guard-spinner {
  width: 14px;
  height: 14px;
  flex: none;
  border: 2px solid rgba(47, 111, 237, 0.25);
  border-top-color: var(--dsw-alias-state-business-primary, #2f6fed);
  border-radius: 50%;
  animation: aw-session-transition-spin 0.8s linear infinite;
}
@keyframes aw-session-transition-spin { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) {
  .aw-session-transition-guard-spinner { animation: none; }
}
`
    document.head.append(style)
  }

  let guard: HTMLDivElement | null = null
  let replaying = false
  let observer: MutationObserver | null = null
  let timeout = 0
  let frame = 0
  let activeKind: TransitionKind = 'new-session'

  const currentConversation = (): string => {
    const el = document.querySelector('[data-conversation-session]')
    return el?.getAttribute('data-conversation-session') ?? ''
  }

  const clearGuard = (): void => {
    if (frame !== 0) {
      cancelAnimationFrame(frame)
      frame = 0
    }
    if (timeout !== 0) {
      clearTimeout(timeout)
      timeout = 0
    }
    observer?.disconnect()
    observer = null
    guard?.remove()
    guard = null
  }
  clearActiveGuard = clearGuard

  const showGuard = (kind: TransitionKind): HTMLDivElement => {
    activeKind = kind
    if (guard !== null) return guard
    const overlay = document.createElement('div')
    overlay.className = 'aw-session-transition-guard'
    overlay.setAttribute('data-aw-session-transition-guard', kind)
    overlay.setAttribute('role', 'status')
    overlay.setAttribute('aria-live', 'polite')
    const card = document.createElement('span')
    card.className = 'aw-session-transition-guard-card'
    const spinner = document.createElement('span')
    spinner.className = 'aw-session-transition-guard-spinner'
    spinner.setAttribute('aria-hidden', 'true')
    const text = document.createElement('span')
    text.textContent =
      kind === 'new-session'
        ? t('正在打开新会话…', 'Opening a new session…')
        : t('正在切换会话…', 'Switching session…')
    card.append(spinner, text)
    overlay.append(card)
    // Blur first so an IME/keyboard attached to the outgoing composer cannot
    // survive the switch. The overlay is committed on the next frame.
    const active = document.activeElement
    if (active instanceof HTMLElement && active !== document.body) {
      active.blur()
    }
    document.body.append(overlay)
    guard = overlay
    return overlay
  }

  const isDisabledControl = (element: HTMLElement): boolean =>
    element.getAttribute('aria-disabled') === 'true' ||
    (element instanceof HTMLButtonElement && element.disabled)

  const controlLabel = (element: HTMLElement): string =>
    element.getAttribute('aria-label') ??
    element.getAttribute('title') ??
    (element.textContent ?? '')

  const findInnerControl = (target: Element, row: Element): Element | null => {
    const control = target.closest(
      'button, a, input, select, textarea, [role="button"], [role="menuitem"], [role="checkbox"], [role="switch"]',
    )
    if (control === null || control === row) return null
    return row.contains(control) ? control : null
  }

  const findTransitionTarget = (target: EventTarget | null): TransitionTarget | null => {
    if (!(target instanceof Element)) return null

    // New-session controls are buttons (top brand, sidebar row and per-workspace +).
    const button = target.closest('button, [role="button"], [role="menuitem"]')
    if (button instanceof HTMLElement && !isDisabledControl(button)) {
      if (isNewSessionControlLabel(controlLabel(button))) {
        return { element: button, kind: 'new-session', targetSession: '' }
      }
    }

    // Sidebar session-tree rows. Ignore clicks on controls inside a row (for
    // example the per-session action menu) and on the already-selected row.
    const sessionRow = target.closest('[data-row-key^="session:"]')
    if (sessionRow instanceof HTMLElement) {
      if (findInnerControl(target, sessionRow) !== null) return null
      const targetSession = sessionIdFromRowKey(sessionRow.getAttribute('data-row-key'))
      if (targetSession === '') return null
      if (sessionRow.getAttribute('aria-selected') === 'true') return null
      if (targetSession === currentConversation()) return null
      return { element: sessionRow, kind: 'session-switch', targetSession }
    }

    // Search results are treeitems without a row key; the destination id is
    // private to the stock closure, so the guard clears on conversation change
    // or when the search row/list is removed.
    const treeitem = target.closest('[role="treeitem"]')
    if (treeitem instanceof HTMLElement) {
      const className = typeof treeitem.className === 'string' ? treeitem.className : ''
      if (
        !treeitem.hasAttribute('data-row-key') &&
        !treeitem.hasAttribute('aria-expanded') &&
        className.includes('searchResult') &&
        !isDisabledControl(treeitem) &&
        findInnerControl(target, treeitem) === null
      ) {
        return { element: treeitem, kind: 'session-switch', targetSession: '' }
      }
    }

    return null
  }

  document.addEventListener(
    'click',
    (event) => {
      if (replaying || event.defaultPrevented || event.button !== 0) return
      if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
      const found = findTransitionTarget(event.target)
      if (found === null) return
      event.preventDefault()
      event.stopImmediatePropagation()
      if (guard !== null) return

      const before = currentConversation()
      showGuard(found.kind)
      const element = found.element
      const knownTarget = found.targetSession

      const run = (): void => {
        frame = 0
        if (guard === null) return
        if (!element.isConnected) {
          clearGuard()
          return
        }
        observer = new MutationObserver(() => {
          const current = currentConversation()
          if (current !== before) {
            clearGuard()
            return
          }
          // Search results have no exposed destination id; selecting the
          // current session simply closes the search UI. Clear once that row
          // has been removed after the commit.
          if (activeKind === 'session-switch' && knownTarget === '' && !element.isConnected) {
            clearGuard()
          }
        })
        observer.observe(document.documentElement, {
          childList: true,
          subtree: true,
          attributes: true,
          attributeFilter: ['data-conversation-session', 'data-phase', 'aria-selected'],
        })
        timeout = window.setTimeout(clearGuard, knownTarget === '' ? 1500 : 4000)
        replaying = true
        try {
          element.click()
        } finally {
          replaying = false
        }
        const current = currentConversation()
        if (current !== before) {
          clearGuard()
          return
        }
        if (activeKind === 'session-switch' && knownTarget === '' && !element.isConnected) {
          clearGuard()
        }
      }

      // Two animation frames: the first lets the browser paint the guard on
      // top of the outgoing conversation; the second runs the stock action only
      // after that commit, so taps during the heavy transition hit the guard.
      frame = requestAnimationFrame(() => {
        frame = requestAnimationFrame(run)
      })
    },
    true,
  )
}

/** Test seam: remove an in-flight guard and its observers. */
export function clearSessionTransitionGuardForTests(): void {
  clearActiveGuard?.()
}
