import { createElement, type ReactNode } from 'react'
import { t } from '../i18n'
import type { AwClient, AwSessionFile } from '../services/aw-client'
import type { AwSessionsService } from '../services/aw-sessions-contract'
import { downloadHostFile, hostDialogButtonStyle } from './host-details'
import { useEffect, useState } from 'react'
import { createPortal } from 'react-dom'
import type { createAwClient } from '../services/aw-client'

export const sessionFileCache = new Map<string, { at: number; files: AwSessionFile[]; promise?: Promise<AwSessionFile[]> }>()

/** Shared session file fetch so every turn-tail does not issue its own RPC. */
export function sessionFilesFor(client: ReturnType<typeof createAwClient>, sessionId: string): Promise<AwSessionFile[]> {
  const cached = sessionFileCache.get(sessionId)
  if (cached !== undefined && Date.now() - cached.at < 5_000) return Promise.resolve(cached.files)
  if (cached?.promise !== undefined) return cached.promise
  const promise = (client.sessionFiles?.(sessionId) ?? Promise.resolve([]))
    .then((files) => {
      sessionFileCache.set(sessionId, { at: Date.now(), files })
      return files
    })
    .catch(() => cached?.files ?? [])
  sessionFileCache.set(sessionId, { at: cached?.at ?? 0, files: cached?.files ?? [], promise })
  return promise
}

/** Inline file chips at the end of each conversation turn. */
export function createSessionTurnFilesAction(client: ReturnType<typeof createAwClient>) {
  return function SessionTurnFiles({ sessionId, turn }: {
    sessionId?: string
    turn?: { turn: number; start?: { data?: { turnId?: string } } }
  }): unknown {
    const [files, setFiles] = useState<AwSessionFile[]>([])
    useEffect(() => {
      if (sessionId === undefined || sessionId === '') { setFiles([]); return }
      let alive = true
      const load = (): void => {
        void sessionFilesFor(client, sessionId).then((next) => { if (alive) setFiles(next) })
      }
      load()
      const timer = setInterval(load, 8_000)
      return () => { alive = false; clearInterval(timer) }
    }, [client, sessionId])
    const turnId = turn?.start?.data?.turnId ?? ''
    const turnIndex = turn?.turn ?? 0
    const ownFiles = files.filter((file) =>
      (turnId !== '' && file.turnId === turnId) ||
      (file.turnIndex !== undefined && file.turnIndex === turnIndex))
    const shown = ownFiles
    if (shown.length === 0) return null
    return createElement('div', {
      'data-aw-turn-files': turnId,
      style: { display: 'flex', flexWrap: 'wrap', gap: '6px', margin: '8px 0 2px', alignItems: 'center' },
    },
    createElement('span', { style: { fontSize: '11px', opacity: 0.55 } }, t('本回合文件', 'Turn files')),
    ...shown.map((file) => createElement('button', {
      key: file.path,
      type: 'button',
      'data-aw-turn-file-download': file.path,
      title: file.path,
      onClick: () => downloadHostFile(file.path, sessionId),
      style: {
        display: 'inline-flex', alignItems: 'center', gap: '5px', maxWidth: '240px',
        height: '26px', padding: '0 9px', borderRadius: '999px', border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.14))',
        background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))',
        color: 'inherit', font: 'inherit', fontSize: '11px', cursor: 'pointer',
      },
    },
    createElement('span', { style: { overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } }, file.name),
    createElement('span', { style: { opacity: 0.65 } }, '↓'))))
  }
}

/** Per-session file list contributed to the conversation header. */
export function createSessionFilesAction(client: ReturnType<typeof createAwClient>) {
  return function SessionFilesAction({ sessionId }: { sessionId?: string }): unknown {
    const [files, setFiles] = useState<Array<{ path: string; name: string }>>([])
    const [open, setOpen] = useState(false)
    useEffect(() => {
      if (sessionId === undefined || sessionId === '') { setFiles([]); return }
      let alive = true
      const load = (): void => {
        if (client.sessionFiles === undefined) return
        void client.sessionFiles(sessionId)
          .then((next) => { if (alive) setFiles(next) })
          .catch(() => undefined)
      }
      load()
      const timer = setInterval(load, 8_000)
      return () => { alive = false; clearInterval(timer) }
    }, [client, sessionId])
    if (files.length === 0) return null
    const dialog = !open ? null : createPortal(createElement('div', {
      'data-aw-session-files-dialog': 'true',
      style: { position: 'fixed', inset: 0, zIndex: 210, background: 'rgba(0,0,0,.32)', display: 'flex', alignItems: 'center', justifyContent: 'center', padding: '16px' },
      onClick: () => setOpen(false),
    }, createElement('div', {
      role: 'dialog', 'aria-label': t('会话文件', 'Session files'),
      onClick: (event: { stopPropagation: () => void }) => event.stopPropagation(),
      style: { width: 'min(520px, 100%)', maxHeight: '78vh', display: 'flex', flexDirection: 'column', borderRadius: '14px', background: 'var(--dsw-alias-bg-layer-1, #fff)', color: 'var(--dsw-alias-label-primary, #1d1d1f)', border: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.08))', boxShadow: '0 18px 60px rgba(0,0,0,.28)' },
    },
    createElement('div', { style: { display: 'flex', alignItems: 'center', padding: '14px 16px 8px' } },
      createElement('span', { style: { fontSize: '15px', fontWeight: 650, flex: 1 } }, t(`会话文件（${files.length}）`, `Session files (${files.length})`)),
      createElement('button', { type: 'button', onClick: () => setOpen(false), style: hostDialogButtonStyle }, t('关闭', 'Close'))),
    createElement('div', { style: { overflowY: 'auto', padding: '4px 12px 14px' } },
      ...files.map((file) => createElement('div', {
        key: file.path,
        style: { display: 'flex', alignItems: 'center', gap: '8px', padding: '7px 8px', borderRadius: '8px' },
      },
      createElement('span', { style: { flex: 1, minWidth: 0, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', fontSize: '12px' }, title: file.path }, file.name),
      createElement('button', {
        type: 'button',
        'data-aw-session-file-download': file.path,
        onClick: () => downloadHostFile(file.path, sessionId),
        style: { ...hostDialogButtonStyle, flex: 'none', background: 'var(--dsw-alias-state-business-primary, #2f6fed)', color: '#fff' },
      }, t('下载', 'Download')),)))),
    ), document.body)
    return createElement('span', { style: { display: 'inline-flex' } },
      createElement('button', {
        type: 'button',
        'data-aw-session-files': 'true',
        title: t('下载本会话产生的文件', 'Download files produced in this session'),
        onClick: () => setOpen(true),
        style: { ...hostDialogButtonStyle, height: '26px', padding: '0 9px', fontSize: '11px', background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))' },
      }, t(`文件 ${files.length}`, `Files ${files.length}`)),
      dialog)
  }
}

/* ------------------------------------------------------------------ */
/* DSH question sheet                                                  */
/* ------------------------------------------------------------------ */

/**
 * Tiny store of answerable `kind=question` notices, keyed per session.
 *
 * The connector's DSH adapter opens a question notice for every forwarded
 * `user-questions/request` waterfall; the stock approval card cannot answer
 * those (it only knows allow/deny), so the fused client renders this sheet
 * instead. Notices arrive through the normal approval forwarder; a decision
 * (or the notice leaving `pendingApprovals`) removes the entry. If several
 * notices are open only the newest of the active session is shown, the older
 * ones stay queued in `entries`.
 */
