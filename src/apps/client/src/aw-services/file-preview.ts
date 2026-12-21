import { t } from '../i18n'
import { activationKeyIntent, installDialogFocus } from './accessibility'
import { getActiveSession } from '../session-selection'
import type { AwSessionsService } from '../services/aw-sessions-contract'
import { downloadHostFile } from './host-details'
import type { PluginContext } from './types'

export const AW_FILE_PATH = /^\/(?:[\w@.+~-]+\/)*[\w@.+~-]+\.[A-Za-z0-9]{1,8}$/
export const AW_FILE_ADDRESS_PREFIX = 'dsh-resource://file/'
export let filePreviewInstalled = false
export let activeSessionsService: AwSessionsService | undefined

/** Sessions source used to resolve relative file paths against the session cwd. */
export function setActiveSessionsService(service: AwSessionsService | undefined): void {
  activeSessionsService = service
}

export function isFilePathText(text: string): boolean {
  return AW_FILE_PATH.test(text.trim())
}

/** Split a rendered path label such as `src/a.ts:12` or `src/a.ts#L12` into path and line. */
export function parseAwFileLabel(raw: string): { path: string; line?: number } {
  const text = raw.trim().replace(/^`+|`+$/g, '')
  const match = /^(.*?)(?:#L(\d+)(?:-L\d+)?|:(\d+)(?::\d+)?)$/.exec(text)
  if (match !== null && match[1] !== undefined && match[1] !== '') {
    const line = Number(match[2] ?? match[3])
    return Number.isSafeInteger(line) && line > 0 ? { path: match[1], line } : { path: match[1] }
  }
  return { path: text }
}

export function looksLikeAwFilePath(value: string): boolean {
  const path = value.trim()
  if (path === '' || /\s/.test(path)) return false
  return path.startsWith('/') || path.startsWith('./') || path.startsWith('../') ||
    /^[A-Za-z]:[\\/]/.test(path) || /^\\\\/.test(path) ||
    (path.includes('/') && /[^/]\.[A-Za-z0-9]{1,8}$/.test(path)) ||
    /^[^/\\]+\.[A-Za-z0-9]{1,8}$/.test(path)
}

/** Resolve a chat's relative file label against the active session's workspace root. */
export function resolveAwFilePath(path: string, sessionId?: string): string {
  const raw = path.trim()
  if (raw === '' || raw.startsWith('/') || /^[A-Za-z]:[\\/]/.test(raw) || raw.startsWith('\\\\')) return raw
  const active = sessionId ?? getActiveSession() ?? ''
  const cwd = active !== '' ? activeSessionsService?.list.getSnapshot().byId[active]?.cwd : undefined
  if (cwd === undefined || cwd === '') return raw
  const windows = /^[A-Za-z]:[\\/]/.test(cwd) || cwd.includes('\\')
  const joined = `${cwd.replace(/\\/g, '/').replace(/\/+$/, '')}/${raw.replace(/\\/g, '/')}`
  const prefix = /^[A-Za-z]:\//.test(joined)
    ? joined.slice(0, 3)
    : joined.startsWith('//')
      ? '//'
      : joined.startsWith('/') ? '/' : ''
  const parts: string[] = []
  for (const segment of joined.slice(prefix.length).split('/')) {
    if (segment === '' || segment === '.') continue
    if (segment === '..') {
      parts.pop()
      continue
    }
    parts.push(segment)
  }
  const normalized = `${prefix}${parts.join('/')}`
  return windows ? normalized.replace(/\//g, '\\') : normalized
}

/** Parse a DSH 0.3 `dsh-resource://file/<scope>/<path>` address into its file and session. */
export function parseAwFileAddress(address: string): { path: string; sessionId?: string } | undefined {
  if (!address.startsWith(AW_FILE_ADDRESS_PREFIX)) return undefined
  try {
    const end = address.search(/[?#]/)
    const body = address.slice(AW_FILE_ADDRESS_PREFIX.length, end === -1 ? undefined : end)
    const [scope, ...rest] = body.split('/')
    if (scope === 'session') {
      const [id, ...segments] = rest
      if (id === undefined || id === '' || segments.length === 0) return undefined
      return { sessionId: decodeURIComponent(id), path: segments.map(decodeURIComponent).join('/') }
    }
    if (scope === 'absolute') {
      const unc = rest[0] === '' && rest.length > 1
      const segments = (unc ? rest.slice(1) : rest).map(decodeURIComponent)
      if (segments.length === 0 || segments[0] === '') return undefined
      if (unc) return { path: `//${segments.join('/')}` }
      return { path: /^[A-Za-z]:$/.test(segments[0]) ? segments.join('/') : `/${segments.join('/')}` }
    }
  } catch {
    return undefined
  }
  return undefined
}

/** Close whatever preview panel is currently open (if any). */
let activePreviewClose: (() => void) | null = null

export function openFilePreview(path: string, options: { sessionId?: string; line?: number } = {}): void {
  // Capture the trigger before replacing an existing panel so focus returns to
  // the element that opened this preview, not the previous panel.
  const returnFocus = typeof document !== 'undefined' && document.activeElement instanceof HTMLElement
    ? document.activeElement
    : null
  if (activePreviewClose !== null) {
    const previousClose = activePreviewClose
    activePreviewClose = null
    previousClose()
  }
  const existing = document.querySelector('[data-aw-file-preview]')
  if (existing !== null) existing.remove()
  const sessionId = options.sessionId ?? getActiveSession() ?? ''
  const resolvedPath = resolveAwFilePath(path, sessionId)
  if (resolvedPath === '') return
  const params = new URLSearchParams({ path: resolvedPath })
  if (sessionId !== '') params.set('sessionId', sessionId)
  const panel = document.createElement('div')
  panel.setAttribute('data-aw-file-preview', 'true')
  panel.setAttribute('role', 'dialog')
  panel.setAttribute('aria-modal', 'true')
  panel.setAttribute('aria-labelledby', 'aw-file-preview-title')
  panel.tabIndex = -1
  panel.style.cssText = 'position:fixed;right:12px;top:12px;bottom:12px;width:min(620px,calc(100vw - 24px));z-index:220;background:var(--dsw-alias-bg-layer-1,#fff);color:var(--dsw-alias-label-primary,#1d1d1f);border:1px solid var(--dsw-alias-border-l1,rgba(0,0,0,.1));border-radius:12px;box-shadow:0 18px 60px rgba(0,0,0,.25);display:flex;flex-direction:column;overflow:hidden;font:12px/1.5 ui-sans-serif,system-ui,sans-serif'
  const header = document.createElement('div')
  header.style.cssText = 'display:flex;align-items:center;gap:8px;padding:10px 12px;border-bottom:1px solid var(--dsw-alias-border-l1,rgba(0,0,0,.08))'
  const title = document.createElement('div')
  title.id = 'aw-file-preview-title'
  title.textContent = path
  title.title = resolvedPath
  title.style.cssText = 'flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;font-weight:600'
  const download = document.createElement('button')
  download.type = 'button'
  download.textContent = t('下载', 'Download')
  download.style.cssText = 'border:0;border-radius:999px;height:26px;padding:0 10px;background:var(--dsw-alias-state-business-primary,#2f6fed);color:#fff;cursor:pointer;font:inherit'
  download.addEventListener('click', () => downloadHostFile(resolvedPath, sessionId || undefined))
  const close = document.createElement('button')
  close.type = 'button'
  close.textContent = t('关闭', 'Close')
  close.style.cssText = 'border:1px solid var(--dsw-alias-border-l3,rgba(0,0,0,.16));border-radius:999px;height:26px;padding:0 10px;background:transparent;color:inherit;cursor:pointer;font:inherit'
  let closed = false
  let objectUrl: string | undefined
  let disposeFocus: (() => void) | null = null
  const closePanel = (): void => {
    if (closed) return
    closed = true
    if (activePreviewClose === closePanel) activePreviewClose = null
    if (objectUrl !== undefined) {
      try {
        URL.revokeObjectURL(objectUrl)
      } catch {
        // ignore
      }
      objectUrl = undefined
    }
    panel.remove()
    const dispose = disposeFocus
    disposeFocus = null
    try {
      dispose?.()
    } catch {
      // Focus restoration is best effort.
    }
  }
  close.addEventListener('click', closePanel)
  header.append(title, download, close)
  const body = document.createElement('div')
  body.style.cssText = 'flex:1;min-height:0;overflow:auto;padding:12px'
  body.textContent = t('正在读取…', 'Loading…')
  panel.append(header, body)
  document.body.append(panel)
  // role=dialog + aria-modal + labelled title, initial focus on Close, Escape
  // closes, Tab stays inside, and focus returns to the opening file link.
  disposeFocus = installDialogFocus(panel, {
    onEscape: closePanel,
    initialFocus: close,
    returnFocus,
  })
  activePreviewClose = closePanel
  void fetch(`/api/file?${params.toString()}`, { credentials: 'include', cache: 'no-store' })
    .then(async (response) => {
      if (!response.ok) throw new Error(`HTTP ${response.status}`)
      const blob = await response.blob()
      if (closed) return
      const type = blob.type || ''
      const name = resolvedPath.split(/[\\/]/).pop() ?? ''
      const isText = type.startsWith('text/') || type.includes('json') || type.includes('xml') || /\.(ts|tsx|js|jsx|go|py|sh|md|json|yaml|yml|toml|css|html|sql|log|txt)$/i.test(name)
      const isImage = type.startsWith('image/')
      body.textContent = ''
      if (isImage) {
        const img = document.createElement('img')
        img.alt = name
        img.style.cssText = 'max-width:100%;max-height:100%;display:block;margin:auto;object-fit:contain'
        objectUrl = URL.createObjectURL(blob)
        img.src = objectUrl
        body.append(img)
      } else if (isText) {
        const pre = document.createElement('pre')
        pre.style.cssText = 'margin:0;white-space:pre-wrap;overflow-wrap:anywhere;font:12px/1.55 ui-monospace,SFMono-Regular,Menlo,monospace'
        pre.textContent = await blob.text()
        if (closed) return
        body.append(pre)
        if (options.line !== undefined && options.line > 1) {
          requestAnimationFrame(() => {
            body.scrollTop = Math.max(0, (options.line! - 2) * 19)
          })
        }
      } else {
        body.textContent = t('该文件不是文本或图片，请使用“下载”保存。', 'This file is not text or an image; use Download to save it.')
      }
    })
    .catch((error: unknown) => {
      if (closed) return
      body.textContent = `${t('读取失败', 'Could not read file')}: ${error instanceof Error ? error.message : String(error)}`
    })
}

export function filePathFromAwButton(button: Element): { path: string; line?: number } | undefined {
  const title = button.getAttribute('title') ?? ''
  const text = button.textContent ?? ''
  for (const candidate of [title, text]) {
    const parsed = parseAwFileLabel(candidate)
    if (looksLikeAwFilePath(parsed.path)) return parsed
  }
  return undefined
}

/**
 * DSH 0.3 opens Markdown file links through `sidebarRight.openResource` with a
 * `dsh-resource://file/...` address. AW's graph intentionally omits the stock
 * document-preview tab type, so intercept file resources here and reuse AW's
 * authenticated `/api/file` preview instead of letting the resource call fail.
 */
export function installSidebarRightFileBridge(ctx: PluginContext): void {
  let patched = false
  let attempts = 0
  const attempt = (): void => {
    if (patched) return
    const service = ctx.get?.('sidebarRight') as {
      openResource?: (address: string, options?: { params?: { line?: unknown } }) => void
      openResourceIn?: (sessionId: string, address: string, options?: { params?: { line?: unknown } }) => void
    } | undefined
    if (service === undefined || typeof service.openResource !== 'function') {
      attempts += 1
      if (attempts < 600) setTimeout(attempt, 100)
      return
    }
    const originalOpen = service.openResource.bind(service)
    const originalOpenIn = typeof service.openResourceIn === 'function' ? service.openResourceIn.bind(service) : undefined
    const openFileResource = (address: string, options?: { params?: { line?: unknown } }, fallbackSessionId?: string): boolean => {
      const file = parseAwFileAddress(address)
      if (file === undefined) return false
      const line = typeof options?.params?.line === 'number' && options.params.line > 0 ? options.params.line : undefined
      openFilePreview(file.path, {
        ...(file.sessionId !== undefined ? { sessionId: file.sessionId } : fallbackSessionId !== undefined ? { sessionId: fallbackSessionId } : {}),
        ...(line !== undefined ? { line } : {}),
      })
      return true
    }
    service.openResource = (address, options) => {
      if (openFileResource(address, options)) return
      originalOpen(address, options)
    }
    if (originalOpenIn !== undefined) {
      service.openResourceIn = (sessionId, address, options) => {
        if (openFileResource(address, options, sessionId)) return
        originalOpenIn(sessionId, address, options)
      }
    }
    patched = true
  }
  attempt()
}

export function installFilePreviewLinks(): void {
  if (filePreviewInstalled) return
  filePreviewInstalled = true
  const enhance = (): void => {
    const codes = document.querySelectorAll<HTMLElement>('[data-slot="main.conversation"] code')
    for (const code of codes) {
      const text = (code.textContent ?? '').trim()
      if (!isFilePathText(text) || code.dataset.awFilePath === text) continue
      code.dataset.awFilePath = text
      // Keyboard parity with the click handler: expose button semantics so
      // Enter/Space activate the preview from focus order.
      if (!code.hasAttribute('role')) code.setAttribute('role', 'button')
      if (!code.hasAttribute('tabindex')) code.tabIndex = 0
      if (!code.hasAttribute('aria-label')) code.setAttribute('aria-label', t(`预览文件 ${text}`, `Preview file ${text}`))
      code.style.color = 'var(--dsw-alias-link, #2f6fed)'
      code.style.cursor = 'pointer'
      code.style.textDecoration = 'underline'
      code.style.textDecorationStyle = 'dotted'
      code.style.textUnderlineOffset = '2px'
    }
  }
  enhance()
  const observer = new MutationObserver(enhance)
  observer.observe(document.body, { childList: true, subtree: true, characterData: true })
  document.addEventListener('click', (event) => {
    const target = event.target
    if (!(target instanceof Element) || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
    // 0.3 file-mention/link buttons carry their target path in `title` (or the
    // visible label); intercept before the stock click opens a missing
    // dsh-resource sidebar tab.
    const button = target.closest('button')
    if (button !== null && button.closest('[data-slot="main.conversation"]') !== null) {
      const className = typeof button.className === 'string' ? button.className : button.getAttribute('class') ?? ''
      if (className.includes('fileMention') || className.includes('fileLink')) {
        const file = filePathFromAwButton(button)
        if (file !== undefined) {
          event.preventDefault()
          event.stopPropagation()
          openFilePreview(file.path, {
            sessionId: getActiveSession() ?? '',
            ...(file.line !== undefined ? { line: file.line } : {}),
          })
          return
        }
      }
    }
    const code = target.closest('code[data-aw-file-path]')
    if (code === null) return
    const path = code.getAttribute('data-aw-file-path') ?? ''
    if (path === '') return
    event.preventDefault()
    event.stopPropagation()
    openFilePreview(path, { sessionId: getActiveSession() ?? '' })
  }, true)
  // Enter/Space on a focused file path code element opens the same preview.
  document.addEventListener('keydown', (event) => {
    if (event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return
    const target = event.target
    if (!(target instanceof Element)) return
    const code = target.closest('code[data-aw-file-path]')
    if (code === null) return
    if (!activationKeyIntent(event)) return
    const path = code.getAttribute('data-aw-file-path') ?? ''
    if (path === '') return
    event.stopPropagation()
    openFilePreview(path, { sessionId: getActiveSession() ?? '' })
  }, true)
}
