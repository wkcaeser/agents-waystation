export function installHostMonitorStyles(): void {
  if (document.querySelector('style[data-aw-host-monitor-layout]') !== null) return
  const style = document.createElement('style')
  style.dataset.awHostMonitorLayout = 'true'
  style.textContent = `
    [data-aw-host-monitor-overlay] { position: fixed !important; inset: 0 !important; z-index: 200 !important; padding: 16px !important; }
    /* Stock model/command dialogs use a 70%-transparent surface, which lets the
       transcript bleed through and look unreadable on phones. Force the stock
       layer color and a readable shadow; custom AW dialogs keep their own look. */
    [role="dialog"] {
      background-color: var(--dsw-alias-bg-layer-1, #fcfdff) !important;
      box-shadow: 0 20px 70px rgba(0, 0, 0, .28) !important;
      backdrop-filter: blur(18px) saturate(1.2);
    }
    @media (max-width: 640px) {
      [data-aw-host-monitor-overlay] { padding: 0 !important; }
      [data-aw-host-monitor-dialog] {
        width: 100vw !important;
        max-width: 100vw !important;
        height: 100dvh !important;
        max-height: 100dvh !important;
        border-radius: 0 !important;
        border: 0 !important;
        padding-top: env(safe-area-inset-top) !important;
        padding-bottom: env(safe-area-inset-bottom) !important;
      }
    }
  `
  document.head.appendChild(style)
}

/**
 * The stock composer row wraps its trailing send button onto a second line as
 * soon as the left tools area (add button + our model chip) gets wide, which
 * made the model chip look misaligned only after a conversation loaded. Keep
 * the row on one line and let the tools area shrink; the model label then
 * ellipsizes adaptively instead of pushing the send button down.
 *
 * 0.3.0-rc.3 still emits the CSS-module names `uV2eYG_row` / `uV2eYG_tools`,
 * but those hashes are build artifacts. Anchor on the stable
 * `[data-composer-card]` surface and on our own `conversation.input.left`
 * slot output instead: the row is the child of the card that contains the
 * tools div, and the tools div is the parent of the slot anchor. These
 * selectors are scoped to the composer and only change flex behaviour, not
 * the stock visuals.
 */
export function installComposerLayoutStyles(): void {
  if (document.querySelector('style[data-aw-composer-layout]') !== null) return
  const style = document.createElement('style')
  style.dataset.awComposerLayout = 'true'
  style.textContent = `
    [data-slot="conversation.composer"] [data-composer-card] > div:has(> div > [data-slot="conversation.input.left"]) { flex-wrap: nowrap !important; }
    [data-slot="conversation.composer"] [data-composer-card] > div > div:has(> [data-slot="conversation.input.left"]) { min-width: 0 !important; flex: 1 1 auto !important; }
    [data-slot="conversation.composer"] [data-composer-card] > div > div:has(> [data-slot="conversation.input.left"]) > * { min-width: 0; }
    [data-slot="conversation.composer"] button[data-aw-selection] { min-width: 0 !important; flex: 0 1 auto !important; }
    /* The stock composer footer shows a "N 轮 M 步" activity pill derived from
       the mapped window; its counts are meaningless here (remote event windows
       are windowed, not whole sessions), so hide that one pill and keep the
       token-usage pill. */
    [data-composer-stat="activity"] { display: none !important; }
  `
  document.head.appendChild(style)
}
