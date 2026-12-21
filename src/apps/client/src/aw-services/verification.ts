import { useState, useSyncExternalStore } from 'react'
import { createElement, type ReactNode } from 'react'
import { t } from '../i18n'
import type { VerificationController } from '../services/aw-verification'
import { useEffect } from 'react'

export const verificationBannerStyle = {
  display: 'flex', flexWrap: 'wrap' as const, alignItems: 'center', gap: '10px',
  boxSizing: 'border-box' as const, width: '100%', padding: '8px 14px',
  background: 'var(--dsw-alias-bg-layer-2, #f6f6f7)',
  borderTop: '1px solid var(--dsw-alias-border-l2, rgba(0,0,0,.1))',
  color: 'var(--dsw-alias-label-primary, #1d1d1f)',
  fontSize: '12.5px', lineHeight: '17px',
} as const

export const verificationDialogStyle = {
  display: 'flex', flexWrap: 'wrap' as const, alignItems: 'center', gap: '10px',
  boxSizing: 'border-box' as const, width: '100%', padding: '10px 12px', marginBottom: '12px',
  border: '1px solid var(--dsw-alias-border-l2, rgba(0,0,0,.12))', borderRadius: '10px',
  background: 'var(--dsw-alias-bg-layer-2, rgba(38,49,72,.05))',
  color: 'var(--dsw-alias-label-primary, #1d1d1f)',
  fontSize: '12.5px', lineHeight: '17px',
} as const

export const verificationButtonStyle = {
  display: 'inline-flex', alignItems: 'center', height: '28px', padding: '0 11px',
  borderRadius: '999px', border: 0, cursor: 'pointer', font: 'inherit', fontSize: '12px', fontWeight: 600,
  background: 'var(--dsw-alias-state-business-primary, #2f6fed)', color: '#fff',
} as const

export const verificationGhostButtonStyle = {
  ...verificationButtonStyle,
  background: 'transparent', color: 'var(--dsw-alias-label-secondary, #4b5563)',
  border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.16))', fontWeight: 500,
} as const

/** Shared "email not verified" reminder plus an in-place resend control. */
export function createVerificationNotice(controller: VerificationController, variant: 'banner' | 'dialog') {
  return function VerificationNotice(): unknown {
    const state = useSyncExternalStore(controller.subscribe, controller.getSnapshot)
    const [, setTick] = useState(0)
    useEffect(() => {
      if (state.status !== 'unverified') return
      // Re-render every second so the cooldown label counts down.
      const timer = setInterval(() => setTick((value) => value + 1), 1000)
      return () => clearInterval(timer)
    }, [state.status])
    if (state.status !== 'unverified') return null
    const remaining = Math.max(0, Math.ceil((state.cooldownUntil - Date.now()) / 1000))
    const busy = state.sending || remaining > 0
    const label = state.sending
      ? t('发送中…', 'Sending…')
      : remaining > 0
        ? t(`${remaining} 秒后可重发`, `Resend in ${remaining}s`)
        : t('重新发送验证邮件', 'Resend email')
    const email = state.email
      ? t(
          `验证邮件已发送到 ${state.email}；完成验证后才能连接机器。`,
          `We sent a link to ${state.email}. Verify it before connecting a machine.`,
        )
      : t('请查收验证邮件；完成验证后才能连接机器。', 'Check your verification email before connecting a machine.')
    const feedback = state.notice === 'sent'
      ? t('已重新发送，请查收（含垃圾邮件箱）。', 'Sent again — check your inbox and spam folder.')
      : state.notice === 'rate_limited'
        ? t('发送太频繁，请稍后再试。', 'Too many requests — try again shortly.')
        : state.notice === 'delivery_failed'
          ? t('邮件发送失败，请稍后重试。', 'Delivery failed — try again later.')
          : state.notice === 'error'
            ? t('发送失败，请稍后重试。', 'Send failed — try again later.')
            : state.notice === 'unsupported'
              ? t('当前服务端不支持重发，请检查配置。', 'This server cannot resend the email.')
              : ''
    const textStyle = { fontSize: '12px', opacity: 0.8, marginTop: '2px', overflowWrap: 'anywhere' as const }
    return createElement(
      'div',
      {
        'data-aw-verification': variant,
        role: 'status',
        'aria-live': 'polite',
        style: variant === 'banner' ? verificationBannerStyle : verificationDialogStyle,
      },
      createElement(
        'div',
        { style: { flex: '1 1 220px', minWidth: 0 } },
        createElement('div', { style: { fontWeight: 600 } }, t('邮箱未验证', 'Email not verified')),
        createElement('div', { style: textStyle }, email),
        feedback === '' ? null : createElement('div', { style: { ...textStyle, opacity: 0.9 } }, feedback),
      ),
      createElement(
        'div',
        { style: { display: 'flex', gap: '8px', flexWrap: 'wrap' } },
        createElement(
          'button',
          {
            type: 'button',
            'data-aw-verification-resend': 'true',
            disabled: busy,
            onClick: () => {
              void controller.resend()
            },
            style: { ...verificationButtonStyle, opacity: busy ? 0.55 : 1, cursor: busy ? 'default' : 'pointer' },
          },
          label,
        ),
        createElement(
          'button',
          {
            type: 'button',
            onClick: () => {
              void controller.refresh()
            },
            style: verificationGhostButtonStyle,
          },
          t('我已完成验证', 'I have verified'),
        ),
      ),
    )
  }
}
