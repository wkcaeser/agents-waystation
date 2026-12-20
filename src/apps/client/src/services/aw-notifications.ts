// Browser notifications for the Waystation client.
//
// Ported from the earlier standalone push module onto injected platform seams
// so it runs unchanged inside the DSH client plugin graph and in vitest without
// a DOM:
//   * same-origin `GET /api/v1/push/config` -> `{ enabled, vapidPublicKey }`;
//   * `POST /api/v1/push/subscriptions` / `DELETE` with the subscription JSON;
//   * `/sw.js` service worker registered at scope `/`.
// No token, endpoint, or key is ever logged. When the platform lacks Push or
// Notification the helpers report the reason instead of throwing.

import { t } from '../i18n'

/** Result of trying to enable web push. */
export type AwPushEnableResult = 'enabled' | 'unsupported' | 'denied' | 'server_disabled';

/** Server push configuration. */
export interface AwPushConfig {
  readonly enabled: boolean;
  readonly vapidPublicKey: string;
}

/** Injected platform seams (defaults read the real globals at call time). */
export interface AwPushDeps {
  readonly fetchImpl?: typeof fetch;
  readonly baseUrl?: string;
  readonly serviceWorker?: ServiceWorkerContainer;
  readonly notification?: typeof Notification;
  readonly requestPermission?: () => Promise<NotificationPermission>;
  readonly subscribeTimeoutMs?: number;
  /** Override for `typeof PushManager !== 'undefined'` (tests, shell webviews). */
  readonly pushManager?: boolean;
}

interface PushSubscriptionJson {
  endpoint?: string;
  keys?: { p256dh?: string; auth?: string };
}

function currentFetch(deps: AwPushDeps): typeof fetch | undefined {
  if (deps.fetchImpl !== undefined) return deps.fetchImpl;
  return typeof fetch === 'function' ? fetch : undefined;
}

function currentServiceWorker(deps: AwPushDeps): ServiceWorkerContainer | undefined {
  if (deps.serviceWorker !== undefined) return deps.serviceWorker;
  if (typeof navigator !== 'undefined' && 'serviceWorker' in navigator) return navigator.serviceWorker;
  return undefined;
}

function currentNotification(deps: AwPushDeps): typeof Notification | undefined {
  if (deps.notification !== undefined) return deps.notification;
  if (typeof Notification !== 'undefined') return Notification;
  return undefined;
}

/**
 * @param deps - injected platform seams.
 * @returns whether this browser can register web push at all.
 */
export function webPushSupported(deps: AwPushDeps = {}): boolean {
  const pushManager = deps.pushManager ?? typeof PushManager !== 'undefined';
  return currentServiceWorker(deps) !== undefined && currentNotification(deps) !== undefined && pushManager;
}

function decodeBase64Url(value: string): Uint8Array {
  const padded = value.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - (value.length % 4)) % 4);
  const raw = atob(padded);
  const bytes = new Uint8Array(raw.length);
  for (let index = 0; index < raw.length; index += 1) bytes[index] = raw.charCodeAt(index);
  return bytes;
}

async function withTimeout<T>(promise: Promise<T>, milliseconds: number, message: string): Promise<T> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  const timeout = new Promise<T>((_, reject) => {
    timer = setTimeout(() => reject(new Error(message)), milliseconds);
  });
  try {
    return await Promise.race([promise, timeout]);
  } finally {
    if (timer !== undefined) clearTimeout(timer);
  }
}

async function apiJson<T>(deps: AwPushDeps, path: string, init: RequestInit = {}): Promise<T> {
  const fetchImpl = currentFetch(deps);
  if (fetchImpl === undefined) {
    throw new Error(t('当前环境没有 fetch，无法访问推送配置', 'fetch is unavailable in this environment, so push configuration cannot be loaded'))
  }
  const base = (deps.baseUrl ?? '').replace(/\/+$/, '');
  const headers: Record<string, string> = { ...(init.headers as Record<string, string> | undefined) };
  if (init.body !== undefined && headers['Content-Type'] === undefined) headers['Content-Type'] = 'application/json';
  const response = await fetchImpl(`${base}${path}`, { credentials: 'include', ...init, headers });
  const body = (await response.json().catch(() => ({}))) as { error?: { message?: string }; message?: string };
  if (!response.ok) {
    throw new Error(
      body?.error?.message ??
        body?.message ??
        t(`请求失败（HTTP ${response.status}）`, `Request failed (HTTP ${response.status})`),
    )
  }
  return body as T;
}

/**
 * Read the Server push configuration.
 * @param deps - injected seams.
 * @returns the config (`enabled` false when the Server has no VAPID pair).
 */
export async function fetchPushConfig(deps: AwPushDeps = {}): Promise<AwPushConfig> {
  const config = await apiJson<{ enabled?: boolean; vapidPublicKey?: string }>(deps, '/api/v1/push/config');
  return { enabled: config.enabled === true, vapidPublicKey: typeof config.vapidPublicKey === 'string' ? config.vapidPublicKey : '' };
}

/**
 * @param deps - injected seams.
 * @returns whether this browser already holds a push subscription.
 */
export async function hasWebPushSubscription(deps: AwPushDeps = {}): Promise<boolean> {
  const serviceWorker = currentServiceWorker(deps);
  if (serviceWorker === undefined) return false;
  const registration = await serviceWorker.getRegistration('/');
  if (!registration) return false;
  return Boolean(await registration.pushManager.getSubscription());
}

/**
 * @param deps - injected seams.
 * @returns the current Notification permission ('denied' when unsupported).
 */
export function notificationPermission(deps: AwPushDeps = {}): NotificationPermission {
  const notification = currentNotification(deps);
  if (notification === undefined) return 'denied';
  return notification.permission;
}

/**
 * Enable web push: read config, ask permission, register the service worker,
 * subscribe, then register the subscription with the Server.
 * @param deps - injected seams.
 * @returns the outcome; every failure mode is a value, not a throw.
 */
export async function enableWebPush(deps: AwPushDeps = {}): Promise<AwPushEnableResult> {
  if (!webPushSupported(deps)) return 'unsupported';
  const serviceWorker = currentServiceWorker(deps)!;
  const notification = currentNotification(deps)!;
  const timeoutMs = deps.subscribeTimeoutMs ?? 15000;

  const config = await fetchPushConfig(deps);
  if (!config.enabled || config.vapidPublicKey === '') return 'server_disabled';

  if (notification.permission !== 'granted') {
    const requestPermission = deps.requestPermission ?? (() => notification.requestPermission());
    const permission = await requestPermission();
    if (permission !== 'granted') return 'denied';
  }

  const registration = await withTimeout(
    serviceWorker.register('/sw.js', { scope: '/', updateViaCache: 'none' }),
    timeoutMs,
    t(
      '后台推送服务注册超时；当前浏览器或网络可能不支持 Web Push',
      'Background push service registration timed out; this browser or network may not support Web Push',
    ),
  );
  // pushManager.subscribe() throws when the worker is not active yet.
  await withTimeout(
    serviceWorker.ready,
    timeoutMs,
    t('后台推送 Service Worker 激活超时', 'Background push Service Worker activation timed out'),
  );

  const existing = await withTimeout(
    registration.pushManager.getSubscription(),
    timeoutMs,
    t('读取后台推送订阅超时', 'Reading the background push subscription timed out'),
  );
  const subscription =
    existing ??
    (await withTimeout(
      registration.pushManager.subscribe({
        userVisibleOnly: true,
        applicationServerKey: decodeBase64Url(config.vapidPublicKey) as BufferSource,
      }),
      timeoutMs,
      t(
        '后台推送订阅超时；当前浏览器或系统通知服务可能不可用',
        'Background push subscription timed out; this browser or system notification service may be unavailable',
      ),
    ));

  const json = subscription.toJSON() as PushSubscriptionJson;
  await apiJson(deps, '/api/v1/push/subscriptions', {
    method: 'POST',
    body: JSON.stringify({ endpoint: json.endpoint, keys: json.keys }),
  });
  return 'enabled';
}

/**
 * Remove the local push subscription and tell the Server.
 * @param deps - injected seams.
 * @returns whether a subscription was removed.
 */
export async function disableWebPush(deps: AwPushDeps = {}): Promise<boolean> {
  const serviceWorker = currentServiceWorker(deps);
  if (serviceWorker === undefined) return false;
  const registration = await serviceWorker.getRegistration('/');
  const subscription = await registration?.pushManager.getSubscription();
  if (!subscription) return false;
  await apiJson(deps, '/api/v1/push/subscriptions', {
    method: 'DELETE',
    body: JSON.stringify({ endpoint: subscription.endpoint }),
  }).catch(() => undefined);
  await subscription.unsubscribe();
  return true;
}

/**
 * Foreground notification (used when the tab is visible but a session needs
 * attention). Silently does nothing without permission/platform support.
 * @param input - title/body/tag.
 * @param deps - injected seams.
 * @returns whether a notification was shown.
 */
export function notifyLocally(input: { title: string; body?: string; tag?: string }, deps: AwPushDeps = {}): boolean {
  const notification = currentNotification(deps);
  if (notification === undefined || notification.permission !== 'granted') return false;
  try {
    new notification(input.title, { body: input.body ?? '', ...(input.tag !== undefined ? { tag: input.tag } : {}) });
    return true;
  } catch {
    return false;
  }
}
