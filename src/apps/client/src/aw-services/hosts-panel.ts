import { useEffect, useState } from 'react'
import { createElement, type ReactNode } from 'react'
import { createRoot } from 'react-dom/client'
import { t } from '../i18n'
import type { AwClient } from '../services/aw-client'
import type { VerificationController } from '../services/aw-verification'
import { dedupeNativeAcpHarnesses, HARNESS_LABELS } from './brand'
import { getHostFilter, setHostFilter, subscribeHostFilter } from './host-filter'
import type { HostFilter } from './host-filter'
import { activationKeyIntent } from './accessibility'
import { HostDetailsDialog } from './host-details'
import { HostMetricsLine } from './host-metrics'
import type { HostsPanelHost } from './host-metrics'
import { createVerificationNotice } from './verification'
import type { createAwClient } from '../services/aw-client'

export function createHostsPanel(client: ReturnType<typeof createAwClient>, verification: VerificationController) {
  const VerificationNotice = createVerificationNotice(verification, 'dialog')
  return function HostsPanel(): unknown {
    const [hosts, setHosts] = useState<HostsPanelHost[]>([])
    const [filter, setFilter] = useState<HostFilter>(getHostFilter())
    const [detailsHost, setDetailsHost] = useState<HostsPanelHost | null>(null)
    const [pairing, setPairing] = useState<{ code: string; expiresIn: number; origin: string } | null>(null)
    const [pairingBusy, setPairingBusy] = useState(false)
    const [pairingError, setPairingError] = useState<string | null>(null)
    const [pairingVerification, setPairingVerification] = useState(false)
    const [pairingCopied, setPairingCopied] = useState(false)
    const [pairingPlatform, setPairingPlatform] = useState<'unix' | 'windows'>('unix')

    const reloadHosts = (): void => {
      void client
        .hosts?.()
        .then((next) => setHosts((next ?? []) as HostsPanelHost[]))
        .catch(() => undefined)
    }

    useEffect(() => {
      let alive = true
      const load = (): void => {
        void client
          .hosts?.()
          .then((next) => {
            if (!alive) return
            setHosts((next ?? []) as HostsPanelHost[])
          })
          .catch(() => undefined)
      }
      load()
      const timer = setInterval(load, 5000)
      // A suspended phone tab resumes with a stale host row (offline dot,
      // missing harnesses) until the next poll; refresh immediately on resume.
      const onVisible = (): void => {
        if (document.visibilityState === "visible") load()
      }
      const onOnline = (): void => load()
      document.addEventListener("visibilitychange", onVisible)
      window.addEventListener("online", onOnline)
      const unsubscribe = subscribeHostFilter(() => setFilter(getHostFilter()))
      return () => {
        alive = false
        clearInterval(timer)
        document.removeEventListener("visibilitychange", onVisible)
        window.removeEventListener("online", onOnline)
        unsubscribe()
      }
    }, [])

    const selectedId = filter?.id ?? null
    const labelStyle = {
      fontSize: '11px',
      letterSpacing: '0.08em',
      textTransform: 'uppercase' as const,
      color: 'var(--dsw-alias-label-tertiary, #8a8a92)',
      fontWeight: 600,
    }
    const rowStyle = (selected: boolean) => ({
      display: 'flex',
      alignItems: 'center',
      gap: '7px',
      padding: '6px 8px',
      borderRadius: '6px',
      cursor: 'pointer',
      background: selected ? 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.08))' : 'transparent',
    })
    const dotStyle = (online: boolean) => ({
      width: '6px',
      height: '6px',
      borderRadius: '3px',
      flex: 'none',
      background: online ? 'var(--dsw-alias-state-success-primary, #1f8f4e)' : 'var(--dsw-alias-state-idle-primary, #c4c4c8)',
    })

    const rows = hosts.map((host) =>
      createElement(
        'div',
        {
          key: host.id,
          role: 'treeitem',
          tabIndex: 0,
          'aria-haspopup': 'dialog',
          title: `${host.name}${host.online ? t(' · 在线', ' · online') : t(' · 离线', ' · offline')}${t('（点击查看 Host 详情）', ' (click for details)')}`,
          style: { ...rowStyle(selectedId === host.id), flexDirection: 'column', alignItems: 'stretch', gap: '2px' },
          onClick: () => setDetailsHost(host),
          // Enter/Space open the same host details dialog as a click.
          onKeyDown: (event: { key: string; repeat?: boolean; preventDefault?: () => void }) => {
            if (activationKeyIntent(event)) setDetailsHost(host)
          },
        },
        createElement(
          'div',
          { style: { display: 'flex', alignItems: 'center', gap: '7px', minWidth: 0 } },
          createElement('span', { style: dotStyle(host.online) }),
          createElement(
            'span',
            {
              style: {
                flex: 1,
                minWidth: 0,
                overflow: 'hidden',
                textOverflow: 'ellipsis',
                whiteSpace: 'nowrap',
                fontSize: '13px',
              },
            },
            host.name,
          ),
          createElement(
            'span',
            {
              style: {
                display: 'inline-flex',
                gap: '3px',
                flex: 'none',
                opacity: host.online ? 1 : 0.45,
              },
            },
            dedupeNativeAcpHarnesses(host.harnesses)
              .filter((harness) => harness.enabled)
              .slice(0, 4)
              .map((harness) =>
                createElement(
                  'span',
                  {
                    key: harness.kind,
                    style: {
                      fontSize: '9px',
                      lineHeight: '14px',
                      padding: '0 4px',
                      borderRadius: '4px',
                      background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.08))',
                      color: 'var(--dsw-alias-label-secondary, #61666b)',
                    },
                  },
                  HARNESS_LABELS[harness.kind] ?? harness.kind,
                ),
              ),
          ),
        ),
        createElement(HostMetricsLine, { host }),
      ),
    )

    const buttonStyle = {
      display: 'inline-flex', alignItems: 'center', height: '30px', padding: '0 10px',
      borderRadius: '999px', border: '0', cursor: 'pointer', font: 'inherit',
      background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.08))',
      color: 'var(--dsw-alias-label-primary, #1d1d1f)',
    } as const
    const detailValueStyle = {
      fontSize: '12px',
      color: 'var(--dsw-alias-label-primary, #1d1d1f)',
      overflowWrap: 'anywhere' as const,
    }
    const detailLabelStyle = {
      fontSize: '11px',
      color: 'var(--dsw-alias-label-tertiary, #8a8a92)',
      minWidth: '74px',
    }
    const detailRow = (label: string, value: string): ReactNode =>
      createElement(
        'div',
        { style: { display: 'flex', gap: '10px', padding: '5px 0', alignItems: 'baseline' } },
        createElement('span', { style: detailLabelStyle }, label),
        createElement('span', { style: detailValueStyle }, value || '—'),
      )
    const details = detailsHost === null
      ? null
      : createElement(HostDetailsDialog, {
          client,
          host: detailsHost,
          selected: selectedId === detailsHost.id,
          onClose: () => setDetailsHost(null),
          onFilter: () => {
            setHostFilter(selectedId === detailsHost.id ? null : { id: detailsHost.id, name: detailsHost.name })
            setDetailsHost(null)
          },
          onChanged: reloadHosts,
        })

    const requestPairingCode = (): void => {
      const service = client.createPairingCode
      if (service === undefined) {
        setPairingError(t('当前客户端不支持生成配对码', 'This client cannot create pairing codes'))
        return
      }
      setPairingBusy(true)
      setPairingError(null)
      setPairingVerification(false)
      setPairingCopied(false)
      setPairingPlatform('unix')
      void service
        .call(client)
        .then((result) => {
          setPairing({ code: result.code, expiresIn: result.expiresIn, origin: window.location.origin })
        })
        .catch((error: unknown) => {
          const code = typeof error === 'object' && error !== null ? (error as { code?: unknown }).code : undefined
          const needsVerification = code === 'email_verification_required'
          setPairingVerification(needsVerification)
          setPairingError(
            needsVerification
              ? t('邮箱尚未验证，验证后才能生成配对码。', 'Verify your email before creating a pairing code.')
              : error instanceof Error
                ? error.message
                : String(error),
          )
          if (needsVerification) void verification.refresh()
        })
        .finally(() => setPairingBusy(false))
    }

    const repoURL = 'https://github.com/wkcaeser/agents-waystation.git'
    const unixInstallCommand = pairing === null
      ? ''
      : [
          `git clone ${repoURL}`,
          'cd agents-waystation',
          `./deploy/install-connector.sh --server ${pairing.origin} --pair-code ${pairing.code}`,
        ].join('\n')
    const windowsInstallCommand = pairing === null
      ? ''
      : [
          `git clone ${repoURL}`,
          'cd agents-waystation',
          `.\\deploy\\install-connector.ps1 -Server ${pairing.origin} -PairCode ${pairing.code}`,
        ].join('\n')
    const connectorCommand = pairingPlatform === 'windows' ? windowsInstallCommand : unixInstallCommand
    const closePairing = (): void => {
      setPairing(null)
      setPairingError(null)
      setPairingVerification(false)
    }
    const pairingBody: ReactNode[] = [
      createElement(
        'div',
        { style: { fontSize: '15px', fontWeight: 600, marginBottom: '6px' } },
        t('连接一台机器', 'Connect a machine'),
      ),
    ]
    if (pairing !== null) {
      const current = pairing
      pairingBody.push(
        createElement(
          'div',
          { style: { fontSize: '12px', opacity: 0.7, lineHeight: '19px', marginBottom: '12px' } },
          t(
            '在需要被控制的机器上安装并运行 Connector。配对码 10 分钟内有效，且只能使用一次。',
            'Install and run the Connector on the machine you want to control. The code is valid for 10 minutes and can be used once.',
          ),
        ),
        createElement('div', { style: { fontSize: '11px', opacity: 0.6, marginBottom: '4px' } }, t('配对码', 'Pairing code')),
        createElement(
          'div',
          {
            style: {
              fontFamily: 'ui-monospace, SFMono-Regular, Menlo, monospace', fontSize: '18px', fontWeight: 700,
              letterSpacing: '0.12em', padding: '8px 12px', borderRadius: '8px',
              background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))', marginBottom: '12px',
            },
          },
          current.code,
        ),
        createElement(
          'div',
          { style: { fontSize: '11px', opacity: 0.6, marginBottom: '4px' } },
          t('在目标机器上首次安装并配对', 'Install and pair on the target machine'),
        ),
        createElement(
          'div',
          { style: { display: 'flex', gap: '6px', marginBottom: '8px' } },
          ...[
            { id: 'unix' as const, label: 'Linux / macOS' },
            { id: 'windows' as const, label: 'Windows' },
          ].map((option) =>
            createElement(
              'button',
              {
                key: option.id,
                type: 'button',
                'aria-pressed': pairingPlatform === option.id,
                onClick: () => {
                  setPairingPlatform(option.id)
                  setPairingCopied(false)
                },
                style: {
                  ...buttonStyle,
                  padding: '5px 10px',
                  fontSize: '11px',
                  background: pairingPlatform === option.id
                    ? 'var(--dsw-alias-state-business-primary, #2f6fed)'
                    : 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))',
                  color: pairingPlatform === option.id ? '#fff' : 'inherit',
                },
              },
              option.label,
            ),
          ),
        ),
        createElement('pre', {
          style: {
            margin: '0 0 8px', padding: '10px', borderRadius: '8px', overflowX: 'auto',
            background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))',
            fontSize: '11px', lineHeight: '17px', whiteSpace: 'pre-wrap', wordBreak: 'break-all',
          },
        }, connectorCommand),
        createElement(
          'div',
          { style: { fontSize: '11px', opacity: 0.6, lineHeight: '17px', marginBottom: '10px' } },
          t(
            '脚本会安装/更新 Connector（没有本地 Go 时下载 Release 二进制）并完成配对；目标机器已安装过 Connector 时无需重复执行。',
            'The script installs/updates the Connector (downloading a release binary when Go is not installed) and pairs it; skip this if the machine is already paired.',
          ),
        ),
      )
    }
    if (pairingError !== null) {
      pairingBody.push(
        createElement(
          'div',
          { style: { color: 'var(--dsw-alias-state-error-primary, #d33)', fontSize: '12px', marginBottom: '10px' } },
          pairingError,
        ),
      )
    }
    if (pairingVerification) {
      pairingBody.push(createElement(VerificationNotice as never))
    }
    pairingBody.push(
      createElement(
        'div',
        { style: { display: 'flex', justifyContent: 'flex-end', gap: '8px', flexWrap: 'wrap' } },
        pairing === null
          ? null
          : createElement(
              'button',
              {
                type: 'button',
                onClick: () => {
                  void navigator.clipboard?.writeText(connectorCommand).then(() => setPairingCopied(true)).catch(() => undefined)
                },
                style: buttonStyle,
              },
              pairingCopied ? t('已复制', 'Copied') : t('复制命令', 'Copy command'),
            ),
        pairing === null
          ? createElement(
              'button',
              {
                type: 'button',
                disabled: pairingBusy,
                onClick: requestPairingCode,
                style: { ...buttonStyle, opacity: pairingBusy ? 0.55 : 1 },
              },
              t('重试', 'Try again'),
            )
          : null,
        createElement(
          'button',
          {
            type: 'button',
            onClick: () => {
              closePairing()
              void client.hosts?.().then((next) => setHosts((next ?? []) as HostsPanelHost[])).catch(() => undefined)
            },
            style: { ...buttonStyle, background: 'var(--dsw-alias-state-business-primary, #2f6fed)', color: '#fff' },
          },
          pairing === null ? t('关闭', 'Close') : t('完成', 'Done'),
        ),
      ),
    )
    const pairingDialog = pairing === null && pairingError === null
      ? null
      : createElement(
          'div',
          {
            role: 'dialog',
            'aria-modal': 'true',
            'aria-label': 'Connect a machine',
            style: {
              position: 'fixed', inset: 0, zIndex: 120, background: 'rgba(0,0,0,.32)',
              display: 'flex', alignItems: 'center', justifyContent: 'center', padding: '16px',
            },
            onClick: closePairing,
          },
          createElement(
            'div',
            {
              onClick: (event: { stopPropagation: () => void }) => event.stopPropagation(),
              style: {
                width: 'min(560px, 100%)', boxSizing: 'border-box', padding: '18px', borderRadius: '14px',
                background: 'var(--dsw-alias-bg-layer-1, #fff)', color: 'var(--dsw-alias-label-primary, #1d1d1f)',
                boxShadow: '0 18px 60px rgba(0,0,0,.28)', border: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.08))',
              },
            },
            ...pairingBody,
          ),
        )

    return createElement(
      'div',
      { style: { padding: '10px 8px 4px' }, 'data-aw-host-list': 'true' },
      createElement(
        'div',
        {
          style: {
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'space-between',
            padding: '0 6px 6px',
          },
        },
        createElement('span', { style: labelStyle }, t('主机', 'HOSTS')),
        createElement(
          'span',
          { style: { display: 'inline-flex', alignItems: 'center', gap: '8px' } },
          createElement(
            'button',
            {
              type: 'button',
              'data-aw-connect-host': 'true',
              disabled: pairingBusy,
              onClick: requestPairingCode,
              title: t('生成配对码并在另一台机器安装 Connector', 'Create a pairing code and install the Connector on another machine'),
              style: {
                border: 0, background: 'transparent', cursor: pairingBusy ? 'default' : 'pointer',
                color: 'var(--dsw-alias-state-business-primary, #2f6fed)', fontSize: '11px', fontWeight: 600,
                padding: '1px 4px', opacity: pairingBusy ? 0.5 : 1,
              },
            },
            t('+ 连接机器', '+ Connect'),
          ),
          createElement(
            'span',
            { style: { ...labelStyle, letterSpacing: 0, fontWeight: 400, textTransform: 'none' } },
            String(hosts.filter((host) => host.online).length),
          ),
        ),
      ),
      hosts.length > 1
        ? createElement(
            'div',
            {
              role: 'button',
              tabIndex: 0,
              'aria-pressed': selectedId === null,
              style: rowStyle(selectedId === null),
              onClick: () => setHostFilter(null),
              onKeyDown: (event: { key: string; repeat?: boolean; preventDefault?: () => void }) => {
                if (activationKeyIntent(event)) setHostFilter(null)
              },
              title: t('显示所有 Host 的会话', 'Show sessions from every host'),
            },
            createElement('span', { style: { ...dotStyle(true), visibility: 'hidden' } }),
            createElement('span', { style: { fontSize: '13px' } }, t('全部 Host', 'All hosts')),
          )
        : null,
      ...rows,
      details,
      pairingDialog,
    )
  }
}

export function mountHostsPanel(client: ReturnType<typeof createAwClient>, verification: VerificationController): void {
  const HostsPanel = createHostsPanel(client, verification)
  let mounted = false
  const attempt = (): void => {
    if (mounted) return
    const slot = document.querySelector('[data-slot="sidebar.workspaces"]')
    const parent = slot?.parentElement
    if (slot === null || parent === null || parent === undefined) {
      setTimeout(attempt, 500)
      return
    }
    const container = document.createElement('div')
    container.id = 'aw-hosts-panel'
    parent.insertBefore(container, slot)
    createRoot(container).render(createElement(HostsPanel as never))
    mounted = true
  }
  setTimeout(attempt, 800)
}

/**
 * Protocol switch for the session projection. v2 is opt-in so the stock v1
 * wiring stays the default: `?protocol=v2` on the URL or
 * `window.__AW_PROTOCOL__ = 'v2'` before boot.
 */
/** Full-page host monitor on mobile, centered panel on desktop. */
/* ------------------------------------------------------------------ */
/* Inline file paths: DSH-style blue links + right-side preview       */
/* ------------------------------------------------------------------ */
