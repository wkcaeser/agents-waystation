import { t } from '../i18n'

/**
 * DSH's "new session" action is asynchronous and its React commit can unmount a
 * large conversation synchronously. On slower WebViews (notably Android) the
 * old page stays visible and hit-testable for hundreds of milliseconds after
 * the tap, so a quick second tap aimed at the new composer can activate a link
 * (for example a file download) on the previous conversation instead.
 *
 * Intercept the new-session control, paint a blocking transition guard first,
 * then replay the original click on a later frame. Clicks during the switch
 * hit the guard instead of the old DOM; the guard disappears as soon as the
 * active conversation changes.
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

export let newSessionGuardInstalled = false
let clearActiveGuard: (() => void) | undefined

export function installNewSessionGuard(): void {
  if (typeof document === 'undefined' || newSessionGuardInstalled) return
  newSessionGuardInstalled = true
  if (document.getElementById('aw-new-session-guard-styles') === null) {
    const style = document.createElement('style')
    style.id = 'aw-new-session-guard-styles'
    style.textContent = `
.aw-new-session-guard {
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
.aw-new-session-guard-card {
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
.aw-new-session-guard-spinner {
  width: 14px;
  height: 14px;
  flex: none;
  border: 2px solid rgba(47, 111, 237, 0.25);
  border-top-color: var(--dsw-alias-state-business-primary, #2f6fed);
  border-radius: 50%;
  animation: aw-new-session-spin 0.8s linear infinite;
}
@keyframes aw-new-session-spin { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) {
  .aw-new-session-guard-spinner { animation: none; }
}
`
    document.head.append(style)
  }

  let guard: HTMLDivElement | null = null
  let replaying = false
  let observer: MutationObserver | null = null
  let timeout = 0
  let frame = 0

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

  const showGuard = (): HTMLDivElement => {
    if (guard !== null) return guard
    const overlay = document.createElement('div')
    overlay.className = 'aw-new-session-guard'
    overlay.setAttribute('data-aw-new-session-guard', 'true')
    overlay.setAttribute('role', 'status')
    overlay.setAttribute('aria-live', 'polite')
    const card = document.createElement('span')
    card.className = 'aw-new-session-guard-card'
    const spinner = document.createElement('span')
    spinner.className = 'aw-new-session-guard-spinner'
    spinner.setAttribute('aria-hidden', 'true')
    const text = document.createElement('span')
    text.textContent = t('正在打开新会话…', 'Opening a new session…')
    card.append(spinner, text)
    overlay.append(card)
    // Blur first so an IME/keyboard attached to the old composer cannot survive
    // the switch. The overlay itself is then committed on the next frame.
    const active = document.activeElement
    if (active instanceof HTMLElement && active !== document.body) {
      active.blur()
    }
    document.body.append(overlay)
    guard = overlay
    return overlay
  }

  const findNewSessionButton = (target: EventTarget | null): HTMLButtonElement | null => {
    if (!(target instanceof Element)) return null
    const button = target.closest('button, [role="button"], [role="menuitem"]')
    if (!(button instanceof HTMLButtonElement) && !(button instanceof HTMLElement)) return null
    if (!(button instanceof HTMLButtonElement) && button.getAttribute('aria-disabled') === 'true') return null
    if (button instanceof HTMLButtonElement && button.disabled) return null
    const label =
      button.getAttribute('aria-label') ??
      button.getAttribute('title') ??
      (button.textContent ?? '')
    return isNewSessionControlLabel(label) ? (button as HTMLButtonElement) : null
  }

  document.addEventListener(
    'click',
    (event) => {
      if (replaying || event.defaultPrevented || event.button !== 0) return
      if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
      const button = findNewSessionButton(event.target)
      if (button === null) return
      event.preventDefault()
      event.stopImmediatePropagation()
      if (guard !== null) return

      const before = currentConversation()
      showGuard()

      const run = (): void => {
        frame = 0
        if (guard === null) return
        if (!button.isConnected) {
          clearGuard()
          return
        }
        observer = new MutationObserver(() => {
          if (currentConversation() !== before) clearGuard()
        })
        observer.observe(document.documentElement, {
          childList: true,
          subtree: true,
          attributes: true,
          attributeFilter: ['data-conversation-session', 'data-phase'],
        })
        timeout = window.setTimeout(clearGuard, 4000)
        replaying = true
        try {
          button.click()
        } finally {
          replaying = false
        }
        if (currentConversation() !== before) clearGuard()
      }

      // Two animation frames: the first lets the browser paint the guard on
      // top of the old conversation; the second replays the stock action only
      // after that commit, so taps during the heavy transition hit the guard.
      frame = requestAnimationFrame(() => {
        frame = requestAnimationFrame(run)
      })
    },
    true,
  )
}

/** Test seam: remove an in-flight guard and its observers. */
export function clearNewSessionGuardForTests(): void {
  clearActiveGuard?.()
}
