import { describe, expect, it } from 'vitest'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { setAwLocale } from '../i18n'
import {
  canDisablePush,
  canEnablePush,
  createPushSettings,
  derivePushStatus,
  PUSH_SETTING_INITIAL,
  pushStatusLabel,
  pushToggleLabel,
  statusAfterEnableResult,
} from './push-settings'

describe('push settings: pure state derivation', () => {
  it('reports unsupported before consulting server/permission state', () => {
    expect(
      derivePushStatus({ supported: false, configEnabled: true, subscribed: true, permission: 'granted' }),
    ).toBe('unsupported')
  })

  it('reports server_disabled when the server has no VAPID configuration', () => {
    expect(
      derivePushStatus({ supported: true, configEnabled: false, subscribed: false, permission: 'default' }),
    ).toBe('server_disabled')
  })

  it('reports denied when notification permission is denied', () => {
    expect(
      derivePushStatus({ supported: true, configEnabled: true, subscribed: true, permission: 'denied' }),
    ).toBe('denied')
  })

  it('reports enabled only when subscribed and granted', () => {
    expect(
      derivePushStatus({ supported: true, configEnabled: true, subscribed: true, permission: 'granted' }),
    ).toBe('enabled')
    expect(
      derivePushStatus({ supported: true, configEnabled: true, subscribed: true, permission: 'default' }),
    ).toBe('disabled')
    expect(
      derivePushStatus({ supported: true, configEnabled: true, subscribed: false, permission: 'granted' }),
    ).toBe('disabled')
    expect(
      derivePushStatus({ supported: true, configEnabled: true, subscribed: false, permission: 'default' }),
    ).toBe('disabled')
  })

  it('maps enableWebPush outcomes onto statuses', () => {
    expect(statusAfterEnableResult('enabled')).toBe('enabled')
    expect(statusAfterEnableResult('unsupported')).toBe('unsupported')
    expect(statusAfterEnableResult('denied')).toBe('denied')
    expect(statusAfterEnableResult('server_disabled')).toBe('server_disabled')
  })

  it('only offers Enable for disabled/denied/error and Disable for enabled', () => {
    expect(canEnablePush('disabled')).toBe(true)
    expect(canEnablePush('denied')).toBe(true)
    expect(canEnablePush('error')).toBe(true)
    expect(canEnablePush('enabled')).toBe(false)
    expect(canEnablePush('loading')).toBe(false)
    expect(canEnablePush('unsupported')).toBe(false)
    expect(canEnablePush('server_disabled')).toBe(false)
    expect(canDisablePush('enabled')).toBe(true)
    expect(canDisablePush('disabled')).toBe(false)
    expect(canDisablePush('denied')).toBe(false)
  })

  it('returns non-empty bilingual status and action labels for every status', () => {
    const statuses = ['loading', 'unsupported', 'server_disabled', 'denied', 'enabled', 'disabled', 'error'] as const
    for (const locale of ['en', 'zh'] as const) {
      setAwLocale(locale)
      for (const status of statuses) {
        expect(pushStatusLabel(status).length).toBeGreaterThan(0)
        expect(pushToggleLabel(status).length).toBeGreaterThan(0)
      }
    }
    setAwLocale('en')
    expect(pushStatusLabel('unsupported')).toContain('support')
    expect(pushStatusLabel('server_disabled')).toContain('VAPID')
    setAwLocale('zh')
    expect(pushStatusLabel('unsupported')).toContain('不支持')
    expect(pushToggleLabel('enabled')).toContain('停用')
    expect(pushToggleLabel('disabled')).toContain('启用')
    setAwLocale('en')
  })
})

describe('push settings: component initial render', () => {
  it('renders an accessible loading section without touching browser push APIs', () => {
    const PushSettings = createPushSettings()
    const html = renderToStaticMarkup(createElement(PushSettings as never))
    expect(html).toContain('data-aw-push-settings="true"')
    expect(html).toContain('data-aw-push-status="loading"')
    expect(html).toContain('role="status"')
    expect(html).toContain('aria-live="polite"')
    expect(html).toContain('aria-labelledby')
    expect(PUSH_SETTING_INITIAL).toEqual({ status: 'loading', busy: false, error: null })
  })
})
