import { useEffect, useSyncExternalStore } from 'react'
import { createElement } from 'react'
import type { AwSessionsService } from '../services/aw-sessions-contract'
import { HARNESS_LABELS } from './brand'
import { t } from '../i18n'

export const hostNames: Record<string, string> = {}

/** Remember a Host display name for ambient row badges. */
export function rememberHostName(id: string, name: string): void {
  if (id !== '' && name !== '') hostNames[id] = name
}

/** Ambient session-row decoration: harness badge, host, unread count. */
export function createRowBadges() {
  return (props: {
    sessionId?: string
    useSessions?: (selector: (state: unknown) => unknown) => unknown
  }): unknown => {
    const snapshot = typeof props.useSessions === 'function' ? (props.useSessions((state: unknown) => state) as {
      byId?: Record<string, { running?: boolean; projectionValues?: Record<string, unknown> }>
    }) : null
    const row = props.sessionId === undefined ? undefined : snapshot?.byId?.[props.sessionId]
    const projection = row?.projectionValues ?? {}
    const running = row?.running === true
    const harness = typeof projection.harness === 'string' ? projection.harness : ''
    const hostId = typeof projection.host === 'string' ? projection.host : ''
    // The projection may carry either a host name or a host id. Keep names
    // intact; shorten only UUID-shaped ids (full names disambiguate hosts).
    const hostIsUUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(hostId)
    const host = hostNames[hostId] ?? (hostIsUUID ? hostId.slice(0, 8) : hostId)
    const unread = Number(projection.unread ?? 0)
    if (harness === '' && host === '' && !(unread > 0)) return null
    const chip = (text: string, color: string): unknown =>
      createElement(
        'span',
        {
          style: {
            display: 'inline-block',
            padding: '0 4px',
            marginLeft: '4px',
            borderRadius: '4px',
            background: color,
            color: '#0b0b0e',
            fontSize: '9px',
            lineHeight: '14px',
            verticalAlign: 'middle',
          },
        },
        text,
      )
    return createElement('span', { style: { display: 'inline-flex', alignItems: 'center', marginLeft: '4px' } }, [
      running
        ? createElement('span', {
            style: {
              width: '6px',
              height: '6px',
              borderRadius: '3px',
              marginLeft: '4px',
              display: 'inline-block',
              background: '#7ee787',
            },
            title: 'running',
            'aria-label': 'running',
          })
        : null,
      harness === '' ? null : chip(HARNESS_LABELS[harness] ?? harness, 'rgba(158,203,255,0.75)'),
      host === ''
        ? null
        : createElement(
            'span',
            { style: { fontSize: '9px', opacity: 0.55, marginLeft: '4px' }, title: host },
            host,
          ),
      unread > 0
        ? createElement(
            'span',
            {
              style: { fontSize: '12px', lineHeight: '12px', color: '#4da3ff', marginLeft: '4px' },
              title: t(`${unread} 条未读`, `${unread} unread`),
            },
            '•',
          )
        : null,
    ] as never)
  }
}
