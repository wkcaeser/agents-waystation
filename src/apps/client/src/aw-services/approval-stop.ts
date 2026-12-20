import { t } from '../i18n'
import { record } from './core'

export let approvalStopButton: HTMLButtonElement | null = null
export let approvalStopRetry: ReturnType<typeof setInterval> | null = null

/**
 * Approval cards take over the composer; keep an explicit Stop reachable.
 *
 * It used to float at the bottom-right corner, which covered the card's own
 * Allow button on a phone (and looked stray when the approval belonged to a
 * session that was not on screen). The control now lives only in the card's
 * top strip (the "waiting" row), right-aligned; if no card mounts there is no
 * global Stop to confuse the screen.
 */
export function showApprovalStop(onStop: () => Promise<void>): void {
  if (typeof document === 'undefined') return
  hideApprovalStop()
  const button = document.createElement('button')
  button.type = 'button'
  button.dataset.awApprovalStop = 'true'
  button.textContent = t('停止运行', 'Stop run')
  Object.assign(button.style, approvalStopInlineStyle())
  button.addEventListener('click', () => {
    button.disabled = true
    button.textContent = t('停止中…', 'Stopping…')
    void (async () => {
      try {
        await onStop()
      } catch (error) {
        record('approval/stop', error)
      } finally {
        hideApprovalStop()
      }
    })()
  })
  approvalStopButton = button
  let attempts = 0
  const tryAttach = (): boolean => {
    const root = document.querySelector('[data-approval-key]')
    const strip = root?.firstElementChild?.firstElementChild
    if (!(strip instanceof HTMLElement)) return false
    Object.assign(button.style, approvalStopInlineStyle())
    if (button.parentElement !== strip) strip.appendChild(button)
    if (approvalStopRetry !== null) {
      clearInterval(approvalStopRetry)
      approvalStopRetry = null
    }
    return true
  }
  if (!tryAttach()) {
    // The stock card mounts after the approval listener resolves; retry for a
    // few seconds. A card that never mounts belongs to another session, so
    // leave the current screen alone.
    approvalStopRetry = setInterval(() => {
      attempts += 1
      if (tryAttach()) return
      if (attempts >= 30) hideApprovalStop()
    }, 100)
  }
}

export function approvalStopInlineStyle(): Record<string, string> {
  return {
    position: 'static',
    marginLeft: 'auto',
    flex: 'none',
    height: '22px',
    padding: '0 8px',
    borderRadius: '999px',
    border: '1px solid rgba(192,57,43,.28)',
    background: 'transparent',
    color: 'var(--dsw-alias-state-error-primary, #c0392b)',
    font: 'inherit',
    fontSize: '12px',
    lineHeight: '20px',
    whiteSpace: 'nowrap',
    cursor: 'pointer',
    zIndex: '1',
  }
}

export function hideApprovalStop(): void {
  if (approvalStopRetry !== null) {
    clearInterval(approvalStopRetry)
    approvalStopRetry = null
  }
  approvalStopButton?.remove()
  approvalStopButton = null
}

export let approvalLayoutInstalled = false

/**
 * The stock approval takeover is a desktop card: its header strip can be
 * pushed out of view (or clipped against the composer edge) when the phone
 * keyboard shrinks the viewport, and its action row can overflow a narrow
 * screen. Pin the header, keep every box shrinkable, and give the actions room
 * to wrap. Selectors use the stable data attributes, not the hashed module
 * classes.
 */
export function installApprovalLayoutStyles(): void {
  if (typeof document === 'undefined' || approvalLayoutInstalled) return
  approvalLayoutInstalled = true
  if (document.getElementById('aw-approval-layout') !== null) return
  const style = document.createElement('style')
  style.id = 'aw-approval-layout'
  style.textContent = `
[data-approval-key], [data-approval-key] > div { min-width: 0; text-align: left; }
[data-approval-key] {
  width: 100%;
  box-sizing: border-box;
  max-height: calc(100vh - 120px);
  max-height: calc(100dvh - 120px);
  overflow-y: auto;
  overscroll-behavior: contain;
}
[data-approval-key] > div:first-child { width: 100%; box-sizing: border-box; }
[data-approval-key] > div:first-child > div:first-child {
  position: sticky;
  top: 0;
  z-index: 2;
  justify-content: flex-start;
  flex-wrap: wrap;
  row-gap: 2px;
}
[data-approval-key] > div:first-child > div:first-child span { min-width: 0; }
[data-approval-key] [data-approval-scroll] { overscroll-behavior: contain; }
@media (max-width: 720px) {
  [data-approval-key] { padding-inline: 8px !important; }
  [data-approval-key] > div:first-child > div:first-child { padding-inline: 12px !important; }
  [data-approval-key] [class*="actionRow"] { flex-wrap: wrap; }
}
`
  document.head.appendChild(style)
}
