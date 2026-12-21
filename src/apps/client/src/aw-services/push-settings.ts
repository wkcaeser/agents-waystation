/**
 * Web Push settings surface (account/settings dialog).
 *
 * `services/aw-notifications.ts` already implements the server protocol, but
 * nothing rendered it before. This module keeps the state derivation and
 * labels pure/testable and wraps them in one accessible React section:
 * loading / unsupported / denied / server-disabled / enabled / disabled plus
 * an inline alert for errors. Unsupported platforms never throw.
 */
import { useEffect, useId, useState, type ReactNode } from 'react'
import { createElement } from 'react'
import { t } from '../i18n'
import {
  disableWebPush,
  enableWebPush,
  fetchPushConfig,
  hasWebPushSubscription,
  notificationPermission,
  webPushSupported,
  type AwPushDeps,
  type AwPushEnableResult,
} from '../services/aw-notifications'

export type PushSettingStatus =
  | 'loading'
  | 'unsupported'
  | 'server_disabled'
  | 'denied'
  | 'enabled'
  | 'disabled'
  | 'error'

export interface PushSettingState {
  readonly status: PushSettingStatus
  readonly busy: boolean
  readonly error: string | null
}

export const PUSH_SETTING_INITIAL: PushSettingState = { status: 'loading', busy: false, error: null }

/** Combine browser capability, server config, local subscription and permission. */
export function derivePushStatus(input: {
  supported: boolean
  configEnabled: boolean
  subscribed: boolean
  permission: NotificationPermission
}): PushSettingStatus {
  if (!input.supported) return 'unsupported'
  if (!input.configEnabled) return 'server_disabled'
  if (input.permission === 'denied') return 'denied'
  if (input.subscribed && input.permission === 'granted') return 'enabled'
  return 'disabled'
}

/** Map an `enableWebPush` outcome onto the displayed status. */
export function statusAfterEnableResult(result: AwPushEnableResult): PushSettingStatus {
  switch (result) {
    case 'enabled':
      return 'enabled'
    case 'unsupported':
      return 'unsupported'
    case 'denied':
      return 'denied'
    case 'server_disabled':
      return 'server_disabled'
  }
}

export function canEnablePush(status: PushSettingStatus): boolean {
  return status === 'disabled' || status === 'denied' || status === 'error'
}

export function canDisablePush(status: PushSettingStatus): boolean {
  return status === 'enabled'
}

/** Localized explanation for one push setting state. */
export function pushStatusLabel(status: PushSettingStatus): string {
  switch (status) {
    case 'loading':
      return t('正在检查通知状态…', 'Checking notification status…')
    case 'unsupported':
      return t('当前浏览器不支持 Web Push 通知。', 'This browser does not support web push notifications.')
    case 'server_disabled':
      return t('服务端未启用推送（缺少 VAPID 密钥）。', 'Push is disabled on the server (no VAPID key configured).')
    case 'denied':
      return t(
        '通知权限已被拒绝，请在浏览器站点设置中允许通知后重试。',
        'Notification permission is denied. Allow notifications in your browser site settings and try again.',
      )
    case 'enabled':
      return t('已启用浏览器通知。', 'Browser notifications are enabled.')
    case 'disabled':
      return t('浏览器通知未启用。', 'Browser notifications are off.')
    case 'error':
      return t('读取通知状态失败。', 'Could not read notification status.')
  }
}

/** Localized action button text for the current state (enable unless enabled). */
export function pushToggleLabel(status: PushSettingStatus): string {
  // Avoid "关闭" here: the account dialog's Close button is matched by
  // existing tests/labels as /关闭|Close/.
  return status === 'enabled' ? t('停用通知', 'Disable notifications') : t('启用通知', 'Enable notifications')
}

function errorText(error: unknown): string {
  return error instanceof Error ? error.message : String(error)
}

export interface PushSettingsProps {
  /** Optional observer for tests/hosts that want the settled status. */
  onStatusChange?: (status: PushSettingStatus) => void
}

/**
 * Create the push settings component with optional platform seams.
 * @param deps - injected fetch/serviceWorker/Notification/pushManager for tests.
 */
export function createPushSettings(deps: AwPushDeps = {}) {
  return function PushSettings(props?: PushSettingsProps): ReactNode {
    const [state, setState] = useState<PushSettingState>(PUSH_SETTING_INITIAL)
    const headingId = useId()
    const statusId = useId()
    const onStatusChange = props?.onStatusChange

    useEffect(() => {
      onStatusChange?.(state.status)
    }, [onStatusChange, state.status])

    useEffect(() => {
      let alive = true
      const settle = (next: PushSettingState): void => {
        if (alive) setState(next)
      }
      const load = async (): Promise<void> => {
        if (!webPushSupported(deps)) {
          settle({ status: 'unsupported', busy: false, error: null })
          return
        }
        try {
          const [config, subscribed] = await Promise.all([
            fetchPushConfig(deps),
            hasWebPushSubscription(deps).catch(() => false),
          ])
          settle({
            status: derivePushStatus({
              supported: true,
              configEnabled: config.enabled && config.vapidPublicKey !== '',
              subscribed,
              permission: notificationPermission(deps),
            }),
            busy: false,
            error: null,
          })
        } catch (error) {
          settle({ status: 'error', busy: false, error: errorText(error) })
        }
      }
      void load()
      return () => {
        alive = false
      }
      // The component is created once per settings dialog; platform seams are
      // stable for its lifetime.
      // eslint-disable-next-line react-hooks/exhaustive-deps
    }, [])

    const enable = (): void => {
      if (state.busy) return
      setState((previous) => ({ ...previous, busy: true, error: null }))
      void enableWebPush(deps)
        .then((result) => {
          setState({ status: statusAfterEnableResult(result), busy: false, error: null })
        })
        .catch((error: unknown) => {
          setState((previous) => ({ ...previous, busy: false, error: errorText(error) }))
        })
    }
    const disable = (): void => {
      if (state.busy) return
      setState((previous) => ({ ...previous, busy: true, error: null }))
      void disableWebPush(deps)
        .then(() => {
          setState({
            status: notificationPermission(deps) === 'denied' ? 'denied' : 'disabled',
            busy: false,
            error: null,
          })
        })
        .catch((error: unknown) => {
          setState((previous) => ({ ...previous, busy: false, error: errorText(error) }))
        })
    }

    const showEnable = canEnablePush(state.status)
    const showDisable = canDisablePush(state.status)
    const statusText = state.busy
      ? t('处理中…', 'Working…')
      : pushStatusLabel(state.status)

    return createElement(
      'section',
      {
        'data-aw-push-settings': 'true',
        'data-aw-push-status': state.status,
        'aria-labelledby': headingId,
        style: { marginBottom: '16px' },
      },
      createElement(
        'div',
        { id: headingId, style: { fontSize: '11px', opacity: 0.55, marginBottom: '6px' } },
        t('浏览器通知', 'Browser notifications'),
      ),
      createElement(
        'div',
        { style: { fontSize: '12px', lineHeight: '18px', marginBottom: '6px' } },
        t(
          '会话需要审批或回答时，即使页面在后台也通过系统通知提醒。',
          'Get OS notifications when a session needs approval or input, even while the page is in the background.',
        ),
      ),
      createElement(
        'div',
        {
          id: statusId,
          role: 'status',
          'aria-live': 'polite',
          'data-aw-push-status-text': state.status,
          style: { fontSize: '11px', opacity: 0.7, marginBottom: '6px' },
        },
        statusText,
      ),
      state.error === null
        ? null
        : createElement(
            'div',
            {
              role: 'alert',
              'data-aw-push-error': 'true',
              style: { fontSize: '11px', color: 'var(--dsw-alias-state-error-primary, #d33)', marginBottom: '6px' },
            },
            `${t('通知设置失败', 'Notification settings failed')}: ${state.error}`,
          ),
      showEnable || showDisable
        ? createElement(
            'button',
            {
              type: 'button',
              disabled: state.busy,
              'aria-describedby': statusId,
              ...(showDisable
                ? { 'data-aw-push-disable': 'true', onClick: disable }
                : { 'data-aw-push-enable': 'true', onClick: enable }),
              style: {
                display: 'inline-flex', alignItems: 'center', height: '30px', padding: '0 10px',
                borderRadius: '999px', border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.14))',
                cursor: state.busy ? 'default' : 'pointer', font: 'inherit', fontSize: '12px',
                background: 'transparent', color: 'var(--dsw-alias-label-primary, #1d1d1f)',
                opacity: state.busy ? 0.6 : 1,
              },
            },
            showDisable
              ? state.busy ? t('停用中…', 'Disabling…') : pushToggleLabel(state.status)
              : state.busy ? t('启用中…', 'Enabling…') : pushToggleLabel(state.status),
          )
        : null,
    )
  }
}
