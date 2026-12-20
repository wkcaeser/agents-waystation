import { useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { createElement, type ReactNode } from 'react'
import { AW_LOCALES, getAwLocale, t } from '../i18n'
import type { createAwClient } from '../services/aw-client'
import type { VerificationController } from '../services/aw-verification'
import { readConversationSettings, setBusyEnterSetting } from './conversation-settings'
import type { BusyEnter } from './conversation-settings'
import type { createConnectionStore } from './connection'
import { installDialogFocus } from './accessibility'
import { createPushSettings } from './push-settings'
import { verificationGhostButtonStyle } from './verification'

export function createAccountFooter(client: ReturnType<typeof createAwClient>, connectionStore: ReturnType<typeof createConnectionStore>, onChangeLocale: (locale: 'zh' | 'en') => Promise<void>, verification: VerificationController) {
  const PushSettings = createPushSettings()
  return function AccountFooter(props?: { wide?: boolean }): unknown {
    const [me, setMe] = useState<{ id: string; email?: string; displayName?: string; locale?: string } | null>(null)
    const [accountError, setAccountError] = useState<string | null>(null)
    const [open, setOpen] = useState(false)
    const [connection, setConnection] = useState(() => connectionStore.getSnapshot())
    const [busyEnter, setBusyEnterState] = useState<BusyEnter>(() => readConversationSettings().busyEnter)
    const verifyState = useSyncExternalStore(verification.subscribe, verification.getSnapshot)
    const modalRef = useRef<HTMLDivElement | null>(null)
    // Modal focus lifecycle: initial focus inside the dialog, Tab trapped,
    // Escape closes and focus returns to the account button that opened it.
    useEffect(() => {
      if (!open) return
      const modal = modalRef.current
      if (modal === null) return
      return installDialogFocus(modal, { onEscape: () => setOpen(false) })
    }, [open])
    useEffect(() => {
      let alive = true
      void client
        .me()
        .then((account) => {
          if (alive) setMe(account)
        })
        .catch((error: unknown) => {
          if (alive) setAccountError(error instanceof Error ? error.message : String(error))
        })
      setConnection(connectionStore.getSnapshot())
      const unsubscribe = connectionStore.subscribe(() => setConnection(connectionStore.getSnapshot()))
      return () => {
        alive = false
        unsubscribe()
      }
    }, [])
    const connected = connection === 'connected' || connection === 'online'
    const label = me?.displayName || me?.email || (accountError === null ? t('账户', 'Account') : t('未登录', 'Signed out'))
    const initial = (me?.displayName || me?.email || '?').trim().slice(0, 1).toUpperCase() || '?'
    const statusLabel = connected ? t('已连接', 'Connected') : connection === 'connecting' ? t('连接中', 'Connecting') : connection === 'unauthorized' ? t('未登录', 'Signed out') : t('离线', 'Offline')
    const modal = !open
      ? null
      : createElement(
          'div',
          {
            style: {
              position: 'fixed', inset: 0, zIndex: 110, background: 'rgba(0,0,0,.32)',
              display: 'flex', alignItems: 'center', justifyContent: 'center', padding: '16px',
            },
            onClick: () => setOpen(false),
          },
          createElement(
            'div',
            {
              ref: modalRef,
              role: 'dialog',
              'aria-modal': 'true',
              'aria-label': 'Account',
              tabIndex: -1,
              onClick: (event: { stopPropagation: () => void }) => event.stopPropagation(),
              style: {
                width: 'min(420px, 100%)', boxSizing: 'border-box', padding: '18px', borderRadius: '14px',
                background: 'var(--dsw-alias-bg-layer-1, #fff)', color: 'var(--dsw-alias-label-primary, #1d1d1f)',
                boxShadow: '0 18px 60px rgba(0,0,0,.28)', border: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.08))',
              },
            },
            createElement(
              'div',
              { style: { display: 'flex', alignItems: 'center', gap: '10px', marginBottom: '12px' } },
              createElement(
                'span',
                {
                  style: {
                    width: '36px', height: '36px', borderRadius: '18px', display: 'inline-flex',
                    alignItems: 'center', justifyContent: 'center', flex: 'none', color: '#fff',
                    background: 'var(--dsw-alias-state-business-primary, #2f6fed)', fontSize: '16px', fontWeight: 600,
                  },
                },
                initial,
              ),
              createElement(
                'span',
                { style: { minWidth: 0, flex: 1 } },
                createElement('div', { style: { fontSize: '15px', fontWeight: 600, overflow: 'hidden', textOverflow: 'ellipsis' } }, label),
                createElement('div', { style: { fontSize: '12px', opacity: 0.65, marginTop: '2px' } }, me?.email ?? t('未获取到账户信息', 'No account details')),
                createElement(
                  'div',
                  { style: { display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: '8px', marginTop: '4px', fontSize: '12px' } },
                  verifyState.status === 'verified'
                    ? t('邮箱已验证', 'Email verified')
                    : verifyState.status === 'unverified'
                      ? t('邮箱未验证', 'Email not verified')
                      : '',
                  verifyState.status === 'unverified'
                    ? createElement(
                        'button',
                        {
                          type: 'button',
                          'data-aw-verification-resend': 'true',
                          disabled: verifyState.sending,
                          onClick: () => {
                            void verification.resend()
                          },
                          style: { ...verificationGhostButtonStyle, height: '24px', padding: '0 9px', fontSize: '11.5px' },
                        },
                        verifyState.sending ? t('发送中…', 'Sending…') : t('重发验证邮件', 'Resend email'),
                      )
                    : null,
                ),
              ),
              createElement('span', { style: { fontSize: '11px', opacity: 0.7 } }, statusLabel),
            ),
            createElement('div', { style: { fontSize: '11px', opacity: 0.55, marginBottom: '4px' } }, t('用户 ID', 'User ID')),
            createElement('div', { style: { fontSize: '12px', overflowWrap: 'anywhere', marginBottom: '10px' } }, me?.id ?? '—'),
            createElement('div', { style: { fontSize: '11px', opacity: 0.55, marginBottom: '4px' } }, t('连接状态', 'Connection')),
            createElement('div', { style: { fontSize: '12px', marginBottom: '14px' } }, `${statusLabel}（${connection}）`),
            createElement('div', { style: { fontSize: '13px', fontWeight: 600, margin: '4px 0 10px' } }, t('设置', 'Settings')),
            createElement('div', { style: { fontSize: '11px', opacity: 0.55, marginBottom: '6px' } }, t('繁忙时的发送', 'While the agent is busy')),
            createElement(
              'div',
              { style: { display: 'flex', gap: '6px', marginBottom: '16px' } },
              ...[
                { id: 'queue' as const, label: t('排队发送', 'Queue') },
                { id: 'steer' as const, label: t('插话发送', 'Steer') },
              ].map((option) =>
                createElement(
                  'button',
                  {
                    key: option.id,
                    type: 'button',
                    'data-aw-busy-enter': option.id,
                    'aria-pressed': busyEnter === option.id,
                    onClick: () => {
                      setBusyEnterState(option.id)
                      setBusyEnterSetting(option.id)
                    },
                    style: {
                      display: 'inline-flex', alignItems: 'center', height: '30px', padding: '0 10px',
                      borderRadius: '999px', border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.14))',
                      cursor: 'pointer', font: 'inherit', fontSize: '12px',
                      background: busyEnter === option.id ? 'var(--dsw-alias-state-business-primary, #2f6fed)' : 'transparent',
                      color: busyEnter === option.id ? '#fff' : 'var(--dsw-alias-label-primary, #1d1d1f)',
                    },
                  },
                  option.label,
                ),
              ),
            ),
            createElement('div', { style: { fontSize: '11px', opacity: 0.55, marginBottom: '6px' } }, t('语言', 'Language')),
            createElement(
              'div',
              { style: { display: 'flex', gap: '6px', marginBottom: '16px' } },
              ...AW_LOCALES.map((option) =>
                createElement(
                  'button',
                  {
                    key: option.id,
                    type: 'button',
                    'data-aw-language': option.id,
                    'aria-pressed': getAwLocale() === option.id,
                    onClick: () => { void onChangeLocale(option.id) },
                    style: {
                      display: 'inline-flex', alignItems: 'center', height: '30px', padding: '0 10px',
                      borderRadius: '999px', border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.14))',
                      cursor: 'pointer', font: 'inherit', fontSize: '12px',
                      background: getAwLocale() === option.id ? 'var(--dsw-alias-state-business-primary, #2f6fed)' : 'transparent',
                      color: getAwLocale() === option.id ? '#fff' : 'var(--dsw-alias-label-primary, #1d1d1f)',
                    },
                  },
                  option.label,
                ),
              ),
            ),
            createElement(PushSettings as never),
            createElement(
              'div',
              { style: { display: 'flex', justifyContent: 'flex-end', gap: '8px' } },
              createElement(
                'button',
                {
                  type: 'button',
                  onClick: () => setOpen(false),
                  style: {
                    display: 'inline-flex', alignItems: 'center', height: '30px', padding: '0 10px',
                    borderRadius: '999px', border: '0', cursor: 'pointer', font: 'inherit',
                    background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.08))',
                    color: 'var(--dsw-alias-label-primary, #1d1d1f)',
                  },
                },
                t('关闭', 'Close'),
              ),
              accountError === null
                ? createElement(
                    'button',
                    {
                      type: 'button',
                      onClick: () => {
                        void (async () => {
                          try {
                            await fetch('/api/v1/auth/logout', { method: 'POST', credentials: 'include' })
                          } catch {
                            // The local cookie is still cleared by the redirect.
                          }
                          location.href = '/'
                        })()
                      },
                      style: {
                        display: 'inline-flex', alignItems: 'center', height: '30px', padding: '0 10px',
                        borderRadius: '999px', border: '0', cursor: 'pointer', font: 'inherit',
                        background: 'var(--dsw-alias-state-error-primary, #c0392b)', color: '#fff',
                      },
                    },
                    t('退出登录', 'Sign out'),
                  )
                : createElement(
                    'button',
                    {
                      type: 'button',
                      onClick: () => { location.href = '/' },
                      style: {
                        display: 'inline-flex', alignItems: 'center', height: '30px', padding: '0 10px',
                        borderRadius: '999px', border: '0', cursor: 'pointer', font: 'inherit',
                        background: 'var(--dsw-alias-state-business-primary, #2f6fed)', color: '#fff',
                      },
                    },
                    t('登录', 'Sign in'),
                  ),
            ),
          ),
        )
    return createElement(
      'div',
      { style: { width: '100%', minWidth: 0 }, 'data-aw-account': me?.id ?? 'unknown' },
      createElement(
        'button',
        {
          type: 'button',
          title: `${label}${me?.email === undefined ? '' : ` · ${me.email}`}`,
          onClick: () => setOpen(true),
          style: {
            width: '100%', display: 'flex', alignItems: 'center', gap: '8px', padding: '6px 8px',
            border: '0', borderRadius: '8px', cursor: 'pointer', font: 'inherit', textAlign: 'left',
            background: 'transparent', color: 'var(--dsw-alias-label-primary, #1d1d1f)', minWidth: 0,
          },
        },
        createElement(
          'span',
          {
            style: {
              width: '26px', height: '26px', borderRadius: '13px', display: 'inline-flex',
              alignItems: 'center', justifyContent: 'center', flex: 'none', color: '#fff',
              background: 'var(--dsw-alias-state-business-primary, #2f6fed)', fontSize: '12px', fontWeight: 600,
            },
          },
          initial,
        ),
        props?.wide === false
          ? null
          : createElement(
              'span',
              { style: { minWidth: 0, flex: 1 } },
              createElement('div', { style: { fontSize: '12px', fontWeight: 600, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } }, label),
              createElement('div', { style: { fontSize: '10px', opacity: 0.6, display: 'flex', alignItems: 'center', gap: '4px', minWidth: 0 } },
                createElement('span', { style: { width: '5px', height: '5px', borderRadius: '3px', flex: 'none', background: connected ? 'var(--dsw-alias-state-success-primary, #1f8f4e)' : 'var(--dsw-alias-state-idle-primary, #c4c4c8)' } }),
                createElement('span', { style: { overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } }, me?.email ?? statusLabel),
              ),
            ),
      ),
      modal,
    )
  }
}
