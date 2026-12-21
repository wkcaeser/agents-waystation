import { createElement, type ReactNode } from 'react'
import { t } from '../i18n'
import type { AwHostMetricsSummary } from '../services/aw-client'
import type { AwHarnessCatalog } from '../services/aw-client'

export type HostsPanelHost = {
  id: string
  name: string
  hostname?: string
  online: boolean
  platform?: string
  role?: string
  hostKind?: string
  lastSeen?: string
  metrics?: AwHostMetricsSummary
  harnesses: Array<{
    kind: string
    displayName?: string
    version?: string
    enabled: boolean
    capabilities?: string[]
    catalog?: AwHarnessCatalog
  }>
}

/* ------------------------------------------------------------------ */
/* Host resource monitoring UI                                        */
/* ------------------------------------------------------------------ */

export function metricTone(pct: number | undefined): string {
  if (pct === undefined || !Number.isFinite(pct)) return 'var(--dsw-alias-label-secondary, #61666b)'
  if (pct >= 90) return 'var(--dsw-alias-state-error-primary, #d33)'
  if (pct >= 70) return 'var(--dsw-alias-state-warning-primary, #d97706)'
  return 'var(--dsw-alias-label-secondary, #61666b)'
}

export function fmtBytes(value: number | undefined): string {
  if (value === undefined || !Number.isFinite(value) || value < 0) return '—'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let n = value
  let i = 0
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i += 1 }
  return `${n >= 100 ? n.toFixed(0) : n >= 10 ? n.toFixed(1) : n.toFixed(2)} ${units[i]}`
}

export function fmtRate(value: number | undefined): string {
  return value === undefined ? '—' : `${fmtBytes(value)}/s`
}

export function fmtPct(value: number | undefined): string {
  return value === undefined || !Number.isFinite(value) ? '—' : `${value.toFixed(value >= 10 ? 0 : 1)}%`
}

export function fmtNum(value: number | undefined, digits = 2): string {
  return value === undefined || !Number.isFinite(value) ? '—' : value.toFixed(digits)
}

export function fmtUptime(seconds: number | undefined): string {
  if (seconds === undefined || seconds <= 0) return '—'
  const days = Math.floor(seconds / 86400)
  const hours = Math.floor((seconds % 86400) / 3600)
  const mins = Math.floor((seconds % 3600) / 60)
  if (days > 0) return `${days}d ${hours}h`
  if (hours > 0) return `${hours}h ${mins}m`
  return `${mins}m`
}

export function metricsStaleAge(summary: AwHostMetricsSummary | undefined, online: boolean): number {
  if (summary === undefined) return Number.POSITIVE_INFINITY
  return Math.max(0, Date.now() - summary.sampledAtUnixMs)
}

/** Compact two-line summary rendered under a Host row. */
export function HostMetricsLine({ host }: { host: HostsPanelHost }): ReactNode {
  const summary = host.metrics
  if (summary === undefined) {
    return createElement('div', { style: { paddingLeft: '13px', fontSize: '10px', color: 'var(--dsw-alias-label-tertiary, #8a8a92)' } },
      t('监控数据等待中…', 'Waiting for metrics…'))
  }
  const cpu = summary.cpu?.usagePct
  const mem = summary.memory?.usedPct
  const worstDisk = summary.disks?.reduce((max, disk) => Math.max(max, disk.usedPct ?? 0), 0)
  const load = summary.cpu?.load1
  const net = summary.network
  const gpu = summary.accelerators?.[0]?.utilPct
  const age = metricsStaleAge(summary, host.online)
  const stale = age > Math.max(15_000, (summary.intervalMs ?? 5000) * 3)
  const hidden = typeof window !== 'undefined' && window.innerWidth < 600
  const parts: ReactNode[] = [
    createElement('span', { key: 'cpu', style: { color: metricTone(cpu) } }, `CPU ${fmtPct(cpu)}`),
    createElement('span', { key: 'mem', style: { color: metricTone(mem) } }, `MEM ${fmtPct(mem)}`),
    createElement('span', { key: 'load' }, `LOAD ${fmtNum(load)}`),
    createElement('span', { key: 'disk', style: { color: metricTone(worstDisk) } }, `DISK ${fmtPct(worstDisk)}`),
  ]
  if (!hidden) {
    parts.push(createElement('span', { key: 'net' }, `↓${fmtRate(net?.rxBps)} ↑${fmtRate(net?.txBps)}`))
    if (gpu !== undefined) parts.push(createElement('span', { key: 'gpu', style: { color: metricTone(gpu) } }, `GPU ${fmtPct(gpu)}`))
  }
  if (stale || !host.online) {
    parts.push(createElement('span', { key: 'stale', style: { opacity: 0.55 } },
      Number.isFinite(age) ? t(`· ${Math.round(age / 1000)}s 前`, `· ${Math.round(age / 1000)}s ago`) : '· stale'))
  }
  return createElement('div', {
    style: {
      display: 'flex', flexWrap: 'wrap', gap: '9px', padding: '1px 0 0 13px',
      fontSize: '10px', lineHeight: '15px', whiteSpace: 'nowrap',
      color: 'var(--dsw-alias-label-secondary, #61666b)',
    },
  }, ...parts)
}
