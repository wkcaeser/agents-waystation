import { useEffect, useRef, useState } from 'react'
import { createElement, type ReactNode } from 'react'
import { createPortal } from 'react-dom'
import { t } from '../i18n'
import { installDialogFocus } from './accessibility'
import type { AwClient, AwHostDetails } from '../services/aw-client'
import { dedupeNativeAcpHarnesses } from './brand'
import { fmtBytes, fmtNum, fmtPct, fmtRate, fmtUptime, HostMetricsLine, metricTone, metricsStaleAge } from './host-metrics'
import type { HostsPanelHost } from './host-metrics'
import type { createAwClient } from '../services/aw-client'

export type HostDetailTab = 'overview' | 'processes' | 'accelerators' | 'docker' | 'files' | 'info'

export const hostDialogButtonStyle = {
  display: 'inline-flex', alignItems: 'center', height: '30px', padding: '0 10px',
  borderRadius: '999px', border: '0', cursor: 'pointer', font: 'inherit',
  background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.08))',
  color: 'var(--dsw-alias-label-primary, #1d1d1f)',
} as const

export function HostDetailCard({ label, value, hint, tone }: { label: string; value: string; hint?: string; tone?: string }): ReactNode {
  return createElement('div', {
    style: {
      flex: '1 1 120px', minWidth: '110px', padding: '10px 12px', borderRadius: '10px',
      background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.05))',
    },
  },
  createElement('div', { style: { fontSize: '10px', opacity: 0.65, textTransform: 'uppercase', letterSpacing: '0.06em' } }, label),
  createElement('div', { style: { fontSize: '18px', fontWeight: 650, marginTop: '2px', color: tone ?? 'inherit' } }, value),
  hint === undefined ? null : createElement('div', { style: { fontSize: '10px', opacity: 0.6, marginTop: '1px' } }, hint))
}

export function HostDetailsDialog({ client, host, selected, onClose, onFilter, onChanged }: {
  client: ReturnType<typeof createAwClient>
  host: HostsPanelHost
  selected: boolean
  onClose: () => void
  onFilter: () => void
  onChanged?: () => void
}): ReactNode {
  const [tab, setTab] = useState<HostDetailTab>('overview')
  const [details, setDetails] = useState<AwHostDetails | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [loading, setLoading] = useState(true)
  const [processSearch, setProcessSearch] = useState('')
  const [processSort, setProcessSort] = useState<'cpu' | 'memory' | 'pid' | 'name'>('cpu')
  const [filePath, setFilePath] = useState('')
  const [fileError, setFileError] = useState<string | null>(null)
  const [renameValue, setRenameValue] = useState(host.name)
  const [renameBusy, setRenameBusy] = useState(false)
  const [removeArmed, setRemoveArmed] = useState(false)
  const [removeBusy, setRemoveBusy] = useState(false)
  const [manageError, setManageError] = useState<string | null>(null)
  const dialogRef = useRef<HTMLDivElement | null>(null)
  const closeButtonRef = useRef<HTMLButtonElement | null>(null)
  const onCloseRef = useRef(onClose)
  onCloseRef.current = onClose

  // Modal focus lifecycle: focus the Close button, trap Tab, close on Escape
  // and restore focus to the host row that opened this dialog on unmount.
  useEffect(() => {
    const dialog = dialogRef.current
    if (dialog === null) return
    return installDialogFocus(dialog, {
      onEscape: () => onCloseRef.current(),
      initialFocus: closeButtonRef.current ?? dialog,
    })
  }, [])

  useEffect(() => {
    let alive = true
    let timer: ReturnType<typeof setInterval> | null = null
    setDetails(null)
    setError(null)
    setLoading(true)
    const load = (): void => {
      const service = client.hostDetails
      if (service === undefined) {
        if (alive) { setError(t('当前客户端不支持主机监控详情', 'This client does not support host details')); setLoading(false) }
        return
      }
      void service.call(client, host.id)
        .then((next) => { if (alive) { setDetails(next); setError(null) } })
        .catch((next: unknown) => { if (alive) setError(next instanceof Error ? next.message : String(next)) })
        .finally(() => { if (alive) setLoading(false) })
    }
    load()
    if (host.online) timer = setInterval(load, 5_000)
    return () => { alive = false; if (timer !== null) clearInterval(timer) }
  }, [client, host.id, host.online])

  const summary = details?.summary ?? host.metrics
  const staleAge = metricsStaleAge(summary, host.online)
  const stale = staleAge > Math.max(15_000, (summary?.intervalMs ?? 5000) * 3)
  const docker = details?.docker
  const accelerators = details?.accelerators ?? summary?.accelerators ?? []
  const processes = [...(details?.processes ?? [])]
    .filter((process) => {
      const needle = processSearch.trim().toLowerCase()
      if (needle === '') return true
      return [process.name, process.cmdline, process.user, String(process.pid)].some((value) => (value ?? '').toLowerCase().includes(needle))
    })
    .sort((a, b) => {
      if (processSort === 'memory') return (b.memoryRssBytes ?? 0) - (a.memoryRssBytes ?? 0)
      if (processSort === 'pid') return a.pid - b.pid
      if (processSort === 'name') return (a.name ?? '').localeCompare(b.name ?? '')
      return (b.cpuPct ?? 0) - (a.cpuPct ?? 0)
    })

  const hasNpu = accelerators.some((card) =>
    (card.type ?? '').toLowerCase() === 'npu' || /ascend|huawei/i.test(card.vendor ?? ''))
  const acceleratorTabLabel = accelerators.length === 0
    ? t('GPU / 加速器', 'GPU / Accelerators')
    : hasNpu
      ? t('GPU / NPU', 'GPU / NPU')
      : t('GPU', 'GPU')
  const tabs: Array<{ id: HostDetailTab; label: string }> = [
    { id: 'overview', label: t('概览', 'Overview') },
    { id: 'processes', label: t('进程', 'Processes') },
    { id: 'accelerators', label: acceleratorTabLabel },
    { id: 'docker', label: t('Docker', 'Docker') },
    { id: 'files', label: t('文件下载', 'Files') },
    { id: 'info', label: t('主机信息', 'Host info') },
  ]

  const overview = createElement('div', {},
    createElement('div', { style: { display: 'flex', flexWrap: 'wrap', gap: '8px', marginBottom: '10px' } },
      createElement(HostDetailCard, { label: 'CPU', value: fmtPct(summary?.cpu?.usagePct), hint: summary?.cpu?.cores === undefined ? undefined : t(`${summary.cpu.cores} 核`, `${summary.cpu.cores} cores`), ...(summary?.cpu?.usagePct === undefined ? {} : { tone: metricTone(summary.cpu.usagePct) }) }),
      createElement(HostDetailCard, { label: 'Memory', value: fmtPct(summary?.memory?.usedPct), hint: summary?.memory === undefined ? undefined : `${fmtBytes(summary.memory.usedBytes)} / ${fmtBytes(summary.memory.totalBytes)}`, ...(summary?.memory?.usedPct === undefined ? {} : { tone: metricTone(summary.memory.usedPct) }) }),
      createElement(HostDetailCard, { label: 'Load', value: `${fmtNum(summary?.cpu?.load1)} / ${fmtNum(summary?.cpu?.load5)} / ${fmtNum(summary?.cpu?.load15)}`, hint: t('1 / 5 / 15 分钟', '1 / 5 / 15 min') }),
      createElement(HostDetailCard, { label: 'Network', value: `↓${fmtRate(summary?.network?.rxBps)}`, hint: `↑${fmtRate(summary?.network?.txBps)}` }),
      createElement(HostDetailCard, { label: 'Swap', value: fmtPct(summary?.memory?.swapUsedPct), hint: summary?.memory?.swapTotalBytes === undefined ? undefined : `${fmtBytes(summary.memory.swapUsedBytes)} / ${fmtBytes(summary.memory.swapTotalBytes)}` }),
      createElement(HostDetailCard, { label: 'Uptime', value: fmtUptime(summary?.system?.uptimeSec) }),
    ),
    createElement('div', { style: { fontSize: '11px', fontWeight: 600, margin: '12px 0 4px' } }, t('磁盘', 'Disks')),
    (summary?.disks ?? []).length === 0
      ? createElement('div', { style: { fontSize: '11px', opacity: 0.6 } }, t('无磁盘数据', 'No disk data'))
      : createElement('div', { style: { display: 'flex', flexDirection: 'column', gap: '4px' } },
          ...(summary?.disks ?? []).map((disk) => createElement('div', { key: disk.mount, style: { display: 'flex', gap: '8px', alignItems: 'baseline', fontSize: '11px' } },
            createElement('span', { style: { flex: 1, minWidth: 0, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } }, disk.mount),
            createElement('span', { style: { color: metricTone(disk.usedPct) } }, fmtPct(disk.usedPct)),
            createElement('span', { style: { opacity: 0.6 } }, `${fmtBytes(disk.usedBytes)} / ${fmtBytes(disk.totalBytes)}`),
          ))),
    summary?.system === undefined ? null : createElement('div', { style: { fontSize: '11px', opacity: 0.65, marginTop: '10px' } },
      [summary.system.os, summary.system.kernel, summary.system.arch].filter(Boolean).join(' · ')),
  )

  const processRows = createElement('div', {},
    createElement('div', { style: { display: 'flex', gap: '6px', marginBottom: '8px' } },
      createElement('input', {
        value: processSearch, placeholder: t('搜索进程…', 'Search processes…'),
        onInput: (event: { currentTarget: { value: string } }) => setProcessSearch(event.currentTarget.value),
        style: { flex: 1, minWidth: 0, fontSize: '11px', padding: '6px 8px', borderRadius: '6px', border: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.12))', background: 'transparent', color: 'inherit' },
      }),
      createElement('select', {
        value: processSort,
        onChange: (event: { currentTarget: { value: string } }) => setProcessSort(event.currentTarget.value as typeof processSort),
        style: { fontSize: '11px', borderRadius: '6px', border: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.12))', background: 'transparent', color: 'inherit' },
      },
      createElement('option', { value: 'cpu' }, t('按 CPU', 'By CPU')),
      createElement('option', { value: 'memory' }, t('按内存', 'By memory')),
      createElement('option', { value: 'pid' }, t('按 PID', 'By PID')),
      createElement('option', { value: 'name' }, t('按名称', 'By name'))),
    ),
    processes.length === 0
      ? createElement('div', { style: { fontSize: '11px', opacity: 0.6 } }, loading ? t('采样中…', 'Sampling…') : t('无进程数据', 'No process data'))
      : createElement('div', { style: { maxHeight: '46vh', overflow: 'auto', fontSize: '11px' } },
          createElement('div', { style: { display: 'grid', gridTemplateColumns: '54px 58px 74px 1fr', gap: '4px', fontWeight: 600, opacity: 0.65, padding: '3px 0', position: 'sticky', top: 0, background: 'var(--dsw-alias-bg-layer-1, #fff)' } },
            createElement('span', {}, 'PID'), createElement('span', {}, 'CPU'), createElement('span', {}, 'MEM'), createElement('span', {}, t('命令', 'Command'))),
          ...processes.map((process) => createElement('div', { key: process.pid, style: { display: 'grid', gridTemplateColumns: '54px 58px 74px 1fr', gap: '4px', padding: '3px 0', borderTop: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.05))' } },
            createElement('span', {}, String(process.pid)),
            createElement('span', { style: { color: metricTone(process.cpuPct) } }, fmtPct(process.cpuPct)),
            createElement('span', {}, fmtBytes(process.memoryRssBytes)),
            createElement('span', { title: process.cmdline ?? process.name ?? '', style: { minWidth: 0, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } }, process.name ?? process.cmdline ?? '—'),
          ))),
  )

  const acceleratorsView = accelerators.length === 0
    ? createElement('div', { style: { fontSize: '11px', opacity: 0.6 } }, t('未检测到 GPU/NPU/DCU', 'No GPU/NPU/DCU detected'))
    : createElement('div', {},
        createElement('div', { style: { display: 'flex', flexWrap: 'wrap', gap: '8px' } },
          ...accelerators.map((card) => createElement('div', { key: `${card.vendor}:${String(card.index)}`, style: { flex: '1 1 220px', padding: '10px', borderRadius: '10px', background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.05))' } },
            createElement('div', { style: { display: 'flex', gap: '6px', alignItems: 'baseline' } },
              createElement('span', { style: { fontWeight: 600, fontSize: '12px' } }, card.name ?? card.vendor),
              createElement('span', { style: { fontSize: '10px', opacity: 0.6 } }, `${card.vendor} #${String(card.index ?? 0)}`)),
            createElement('div', { style: { display: 'flex', gap: '10px', fontSize: '11px', marginTop: '4px' } },
              createElement('span', { style: { color: metricTone(card.utilPct) } }, `UTIL ${fmtPct(card.utilPct)}`),
              createElement('span', {}, `MEM ${fmtPct(card.memoryPct)} ${fmtBytes(card.memoryUsedBytes)} / ${fmtBytes(card.memoryTotalBytes)}`),
              card.temperatureC === undefined ? null : createElement('span', {}, `${fmtNum(card.temperatureC, 0)}°C`),
              card.powerW === undefined ? null : createElement('span', {}, `${fmtNum(card.powerW, 0)}W`)),
          ))),
        (details?.acceleratorProcesses ?? []).length === 0 ? null : createElement('div', { style: { marginTop: '10px', fontSize: '11px' } },
          createElement('div', { style: { fontWeight: 600, marginBottom: '4px' } }, t('显存进程', 'Accelerator processes')),
          ...(details?.acceleratorProcesses ?? []).map((process, index) => createElement('div', { key: `${process.pid}:${String(index)}`, style: { display: 'flex', gap: '8px', padding: '2px 0' } },
            createElement('span', {}, String(process.pid)),
            createElement('span', { style: { flex: 1 } }, process.name ?? '—'),
            createElement('span', { style: { opacity: 0.65 } }, fmtBytes(process.memoryUsedBytes))))),
      )

  const dockerView = docker === undefined || docker.available === false
    ? createElement('div', { style: { fontSize: '11px', opacity: 0.75 } },
        createElement('div', { style: { fontWeight: 600, marginBottom: '2px' } }, t('Docker 不可用', 'Docker unavailable')),
        docker?.error === undefined || docker.error === ''
          ? t('未检测到 Docker', 'Docker not detected')
          : docker.error)
    : createElement('div', {},
        createElement('div', { style: { fontSize: '11px', fontWeight: 600, marginBottom: '4px' } },
          t(`容器 · ${String(docker.containers?.length ?? 0)}`, `Containers · ${String(docker.containers?.length ?? 0)}`)),
        ...(docker.containers ?? []).map((container) => createElement('div', { key: container.id, style: { padding: '6px 0', borderTop: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.06))', fontSize: '11px' } },
          createElement('div', { style: { display: 'flex', gap: '6px', alignItems: 'baseline' } },
            createElement('span', { style: { fontWeight: 600 } }, container.name ?? container.id.slice(0, 12)),
            createElement('span', { style: { opacity: 0.6 } }, container.image ?? ''),
            createElement('span', { style: { flex: 1 } }),
            createElement('span', { style: { opacity: 0.75 } }, container.state ?? '')),
          createElement('div', { style: { display: 'flex', gap: '10px', opacity: 0.7, marginTop: '2px' } },
            createElement('span', {}, `CPU ${fmtPct(container.cpuPct)}`),
            createElement('span', {}, `MEM ${container.memoryUsed ?? fmtPct(container.memoryPct)}`),
            container.ports === undefined || container.ports === '' ? null : createElement('span', { style: { overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } }, container.ports)))),
        createElement('div', { style: { fontSize: '11px', fontWeight: 600, margin: '10px 0 4px' } },
          t(`镜像 · ${String(docker.images?.length ?? 0)}`, `Images · ${String(docker.images?.length ?? 0)}`)),
        ...(docker.images ?? []).slice(0, 50).map((image) => createElement('div', { key: image.id, style: { display: 'flex', gap: '8px', padding: '2px 0', fontSize: '11px' } },
          createElement('span', { style: { flex: 1, minWidth: 0, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } }, `${image.repository ?? ''}${image.tag === undefined || image.tag === '<none>' ? '' : `:${image.tag}`}`),
          createElement('span', { style: { opacity: 0.65 } }, image.size ?? ''))),
      )

  const renameHost = (): void => {
    const service = client.renameHost
    if (service === undefined) {
      setManageError(t('当前客户端不支持重命名 Host', 'This client cannot rename hosts'))
      return
    }
    const value = renameValue.trim()
    if (value === '') {
      setManageError(t('请输入 Host 名称', 'Enter a host name'))
      return
    }
    setRenameBusy(true)
    setManageError(null)
    void service.call(client, host.id, value)
      .then(() => {
        onChanged?.()
        onClose()
      })
      .catch((error: unknown) => setManageError(error instanceof Error ? error.message : String(error)))
      .finally(() => setRenameBusy(false))
  }

  const removeHost = (): void => {
    if (!removeArmed) {
      setRemoveArmed(true)
      return
    }
    const service = client.deleteHost
    if (service === undefined) {
      setManageError(t('当前客户端不支持移除 Host', 'This client cannot remove hosts'))
      return
    }
    setRemoveBusy(true)
    setManageError(null)
    void service.call(client, host.id)
      .then((result) => {
        onChanged?.()
        if (result.uninstalled === false) {
          window.alert(t(
            'Host 已移除，但它当时不在线，采集器未卸载。请在该机器上手动停止并删除采集器。',
            'The host was removed, but it was offline so the Connector was not uninstalled. Stop and remove it on that machine manually.',
          ))
        }
        onClose()
      })
      .catch((error: unknown) => {
        setRemoveArmed(false)
        setManageError(error instanceof Error ? error.message : String(error))
      })
      .finally(() => setRemoveBusy(false))
  }

  const infoView = createElement('div', {},
    detailRowRaw(t('Host ID', 'Host ID'), host.id),
    detailRowRaw(t('主机名', 'Hostname'), host.hostname ?? summary?.system?.hostname ?? ''),
    detailRowRaw(t('平台', 'Platform'), host.platform ?? summary?.system?.platform ?? ''),
    detailRowRaw(t('类型', 'Kind'), host.hostKind ?? ''),
    detailRowRaw(t('角色', 'Role'), host.role ?? ''),
    detailRowRaw(t('最后在线', 'Last seen'), host.lastSeen ?? ''),
    detailRowRaw(t('内核', 'Kernel'), summary?.system?.kernel ?? ''),
    detailRowRaw(t('架构', 'Arch'), summary?.system?.arch ?? ''),
    detailRowRaw(t('采样', 'Sampled'), summary === undefined ? '—' : new Date(summary.sampledAtUnixMs).toLocaleTimeString()),
    createElement('div', { style: { fontSize: '11px', fontWeight: 600, margin: '12px 0 4px' } }, t('Harness', 'Harness')),
    ...dedupeNativeAcpHarnesses(host.harnesses).map((harness) =>
      createElement('div', {
        key: harness.kind,
        style: { padding: '7px 9px', marginBottom: '5px', borderRadius: '8px', background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.05))' },
      },
      createElement('div', { style: { display: 'flex', gap: '6px', alignItems: 'baseline' } },
        createElement('span', { style: { fontWeight: 600, fontSize: '12px' } }, harness.displayName ?? harness.kind),
        harness.version === undefined ? null : createElement('span', { style: { fontSize: '10px', opacity: 0.6 } }, harness.version),
        createElement('span', { style: { flex: 1 } }),
        createElement('span', { style: { fontSize: '10px', opacity: 0.65 } }, harness.enabled ? t('启用', 'Enabled') : t('禁用', 'Disabled')),
      ),
      createElement('div', { style: { fontSize: '10px', opacity: 0.65, marginTop: '2px', overflowWrap: 'anywhere' } }, (harness.capabilities ?? []).join(' · ')),
      )),
    createElement('div', { style: { fontSize: '11px', fontWeight: 600, margin: '14px 0 6px' } }, t('主机管理', 'Host management')),
    createElement('div', { style: { display: 'flex', gap: '6px', alignItems: 'center' } },
      createElement('input', {
        type: 'text', value: renameValue, spellCheck: false, maxLength: 64,
        'data-aw-host-rename': host.id,
        onChange: (event: { target: { value: string } }) => { setRenameValue(event.target.value); setManageError(null) },
        style: { flex: 1, minWidth: 0, height: '30px', boxSizing: 'border-box', padding: '0 9px', borderRadius: '8px', border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.16))', background: 'transparent', color: 'inherit', font: 'inherit', fontSize: '12px' },
      }),
      createElement('button', {
        type: 'button', 'data-aw-host-rename-save': host.id, disabled: renameBusy,
        onClick: renameHost,
        style: { ...hostDialogButtonStyle, flex: 'none', background: 'var(--dsw-alias-state-business-primary, #2f6fed)', color: '#fff', opacity: renameBusy ? 0.6 : 1 },
      }, renameBusy ? t('保存中…', 'Saving…') : t('重命名', 'Rename')),
    ),
    createElement('div', { style: { fontSize: '10px', opacity: 0.55, marginTop: '5px' } },
      t('重命名只影响显示名称，不会改变配对、会话或采集器。', 'Renaming changes the display name only; pairing, sessions and the Connector are untouched.')),
    removeArmed
      ? createElement('div', { style: { marginTop: '10px', padding: '9px 10px', borderRadius: '8px', background: 'var(--dsw-alias-state-error-bg, rgba(211,51,51,.08))' } },
          createElement('div', { style: { fontSize: '11px', color: 'var(--dsw-alias-state-error-primary, #d33)', marginBottom: '7px' } },
            t('确认移除？该 Host 上的所有会话、事件与队列会一并删除，无法恢复；在线时还会让机器上的采集器卸载自身（停止服务、删除本地凭证；容器部署会删除容器）。', 'Remove this host? Every session, event and queue item is deleted permanently. When the Connector is online it also uninstalls itself from the machine (stops its service, deletes local credentials, and removes its container in Docker deployments).')),
          createElement('div', { style: { display: 'flex', gap: '6px' } },
            createElement('button', {
              type: 'button', 'data-aw-host-remove-confirm': host.id, disabled: removeBusy,
              onClick: removeHost, style: { ...hostDialogButtonStyle, flex: 'none', background: 'var(--dsw-alias-state-error-primary, #d33)', color: '#fff', opacity: removeBusy ? 0.6 : 1 },
            }, removeBusy ? t('移除中…', 'Removing…') : t('确认移除', 'Remove host')),
            createElement('button', { type: 'button', onClick: () => setRemoveArmed(false), style: hostDialogButtonStyle }, t('取消', 'Cancel')),
          ))
      : createElement('button', {
          type: 'button', 'data-aw-host-remove': host.id,
          onClick: () => setRemoveArmed(true),
          style: { ...hostDialogButtonStyle, marginTop: '10px', flex: 'none', color: 'var(--dsw-alias-state-error-primary, #d33)', background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))' },
        }, t('移除 Host…', 'Remove host…')),
    manageError === null ? null : createElement('div', { role: 'alert', style: { fontSize: '11px', color: 'var(--dsw-alias-state-error-primary, #d33)', marginTop: '8px' } }, manageError),
  )

  const filesView = createElement('div', {},
    createElement('div', { style: { fontSize: '12px', opacity: 0.7, lineHeight: '18px', marginBottom: '10px' } },
      t('下载采集机器上的文件。请输入绝对路径（需位于该 Connector 配置的工作区目录内）。', 'Download a file from this host. Enter an absolute path inside one of the Connector workspace roots.')),
    createElement('div', { style: { display: 'flex', gap: '8px', alignItems: 'center' } },
      createElement('input', {
        type: 'text', value: filePath, spellCheck: false, placeholder: '/home/user/projects/report.pdf',
        'data-aw-host-file-path': 'true',
        onChange: (event: { target: { value: string } }) => { setFilePath(event.target.value); setFileError(null) },
        style: { flex: 1, minWidth: 0, height: '32px', boxSizing: 'border-box', padding: '0 10px', borderRadius: '8px', border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.16))', background: 'transparent', color: 'inherit', font: 'inherit', fontSize: '12px' },
      }),
      createElement('button', {
        type: 'button',
        'data-aw-host-file-download': 'true',
        onClick: () => {
          const value = filePath.trim()
          if (!value.startsWith('/') && !/^[A-Za-z]:[\/]/.test(value)) {
            setFileError(t('请输入绝对路径', 'Enter an absolute path'))
            return
          }
          setFileError(null)
          const url = `/api/file?path=${encodeURIComponent(value)}&hostId=${encodeURIComponent(host.id)}`
          const anchor = document.createElement('a')
          anchor.href = url
          anchor.download = value.split(/[\\/]/).pop() ?? 'download'
          document.body.append(anchor)
          anchor.click()
          anchor.remove()
        },
        style: { ...hostDialogButtonStyle, background: 'var(--dsw-alias-state-business-primary, #2f6fed)', color: '#fff', flex: 'none' },
      }, t('下载到本机', 'Download')),
    ),
    fileError === null ? null : createElement('div', { role: 'alert', style: { fontSize: '11px', color: 'var(--dsw-alias-state-error-primary, #d33)', marginTop: '8px' } }, fileError),
    createElement('div', { style: { fontSize: '11px', opacity: 0.55, marginTop: '10px' } }, t('大文件会分块流式传输；下载位置由浏览器/Android 下载管理器决定。', 'Large files stream in chunks; the browser or Android download manager chooses the destination.')),
  )

  const tabContent = tab === 'overview' ? overview
    : tab === 'processes' ? processRows
    : tab === 'accelerators' ? acceleratorsView
    : tab === 'docker' ? dockerView
    : tab === 'files' ? filesView
    : infoView

  const overlay = createElement('div', {
    'data-aw-host-monitor-overlay': 'true',
    style: { position: 'fixed', inset: 0, zIndex: 200, background: 'rgba(0,0,0,.32)', display: 'flex', alignItems: 'center', justifyContent: 'center', padding: '16px' },
    onClick: onClose,
  },
  createElement('div', {
    ref: dialogRef,
    role: 'dialog', 'aria-modal': 'true', 'aria-label': 'Host details', 'data-aw-host-details': host.id,
    'data-aw-host-monitor-dialog': 'true', tabIndex: -1,
    onClick: (event: { stopPropagation: () => void }) => event.stopPropagation(),
    style: {
      width: 'min(760px, 100%)', maxHeight: '88vh', display: 'flex', flexDirection: 'column',
      boxSizing: 'border-box', borderRadius: '14px', background: 'var(--dsw-alias-bg-layer-1, #fff)',
      color: 'var(--dsw-alias-label-primary, #1d1d1f)', boxShadow: '0 18px 60px rgba(0,0,0,.28)',
      border: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.08))',
    },
  },
  createElement('div', { style: { display: 'flex', alignItems: 'center', gap: '8px', padding: '16px 18px 8px' } },
    createElement('span', { style: { width: '7px', height: '7px', borderRadius: '4px', background: host.online ? 'var(--dsw-alias-state-success-primary, #1f8f4e)' : 'var(--dsw-alias-state-idle-primary, #c4c4c8)' } }),
    createElement('span', { style: { fontSize: '16px', fontWeight: 650, flex: 1 } }, host.name),
    createElement('span', { style: { fontSize: '11px', opacity: 0.65 } },
      stale || !host.online ? t(`最后更新 ${Number.isFinite(staleAge) ? `${Math.round(staleAge / 1000)}s 前` : '未知'}`, `updated ${Number.isFinite(staleAge) ? `${Math.round(staleAge / 1000)}s ago` : 'unknown'}`) : t('在线', 'Online')),
    createElement('span', { style: { fontSize: '11px', opacity: 0.55 } }, loading ? t('刷新中…', 'Refreshing…') : '')),
  createElement('div', { style: { display: 'flex', gap: '4px', padding: '0 18px 8px', overflowX: 'auto' } },
    ...tabs.map((item) => createElement('button', {
      key: item.id, type: 'button', onClick: () => setTab(item.id),
      'data-aw-monitor-tab': item.id,
      style: { ...hostDialogButtonStyle, height: '26px', padding: '0 9px', fontSize: '11px', flex: 'none', background: tab === item.id ? 'var(--dsw-alias-state-business-primary, #2f6fed)' : 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))', color: tab === item.id ? '#fff' : 'inherit' },
    }, item.label))),
  error !== null
    ? createElement('div', { style: { padding: '0 18px 8px', fontSize: '11px', color: 'var(--dsw-alias-state-error-primary, #d33)' } }, error)
    : null,
  createElement('div', { style: { padding: '4px 18px 12px', overflowY: 'auto', flex: 1, minHeight: 0 } }, tabContent),
  createElement('div', { style: { display: 'flex', justifyContent: 'flex-end', gap: '8px', padding: '10px 18px 16px', borderTop: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.06))' } },
    createElement('button', { type: 'button', onClick: onFilter, style: hostDialogButtonStyle }, selected ? t('取消筛选', 'Clear filter') : t('只看此 Host', 'Filter to this Host')),
    createElement('button', { ref: closeButtonRef, type: 'button', onClick: onClose, style: { ...hostDialogButtonStyle, background: 'var(--dsw-alias-state-business-primary, #2f6fed)', color: '#fff' } }, t('关闭', 'Close'))),
  ))

  return typeof document === 'undefined' ? overlay : createPortal(overlay, document.body)
}

export function detailRowRaw(label: string, value: string): ReactNode {
  return createElement('div', { style: { display: 'flex', gap: '10px', padding: '5px 0', alignItems: 'baseline' } },
    createElement('span', { style: { fontSize: '11px', color: 'var(--dsw-alias-label-tertiary, #8a8a92)', minWidth: '74px' } }, label),
    createElement('span', { style: { fontSize: '12px', overflowWrap: 'anywhere' } }, value || '—'))
}


/** Download one Host file through the authenticated /api/file proxy. */
export function downloadHostFile(path: string, sessionId?: string): void {
  const params = new URLSearchParams({ path })
  if (sessionId !== undefined && sessionId !== '') params.set('sessionId', sessionId)
  const anchor = document.createElement('a')
  anchor.href = `/api/file?${params.toString()}`
  anchor.download = path.split(/[\\/]/).pop() ?? 'download'
  anchor.setAttribute('data-aw-direct-download', 'true')
  document.body.append(anchor)
  anchor.click()
  anchor.remove()
}
