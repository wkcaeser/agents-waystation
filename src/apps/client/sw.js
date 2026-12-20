// Web Push service worker for Agents Waystation.
// The server sends { title, body, tag, url } (see internal/push.go); clicking a
// notification focuses an open client window or opens the target route.
/* eslint-disable no-undef */
self.addEventListener('push', (event) => {
  let payload = {}
  try {
    payload = event.data ? event.data.json() : {}
  } catch (_) {
    payload = {}
  }
  const title = payload.title || 'Agents Waystation'
  event.waitUntil(
    self.registration.showNotification(title, {
      body: payload.body || '',
      tag: payload.tag || 'waystation',
      icon: '/icon.png',
      badge: '/icon.png',
      data: { url: payload.url || '/' },
    }),
  )
})

/**
 * Resolve the notification's target into a same-origin client path.
 *
 * Push payloads are server-generated, but validate anyway so a malformed or
 * foreign URL can never navigate the client off-origin. The server's payload
 * has historically used `/?session=<id>`; the web client routes sessions at
 * `/s/<id>`, so translate that form instead of landing on the home screen.
 */
function notificationTarget(raw) {
  try {
    const origin = self.location && self.location.origin ? self.location.origin : ''
    const url = new URL(String(raw || '/'), origin || 'http://localhost/')
    if (origin && url.origin !== origin) return '/'
    if (url.pathname === '/' && url.searchParams.has('session')) {
      const sessionId = url.searchParams.get('session') || ''
      url.searchParams.delete('session')
      const query = url.searchParams.toString()
      if (sessionId !== '') {
        return '/s/' + encodeURIComponent(sessionId) + (query ? '?' + query : '') + url.hash
      }
    }
    return url.pathname + url.search + url.hash
  } catch (_) {
    return '/'
  }
}

self.addEventListener('notificationclick', (event) => {
  event.notification.close()
  const target = notificationTarget(event.notification.data && event.notification.data.url)
  event.waitUntil(
    self.clients.matchAll({ type: 'window', includeUncontrolled: true }).then((windows) => {
      for (const client of windows) {
        if ('focus' in client) {
          if ('navigate' in client) client.navigate(target)
          return client.focus()
        }
      }
      return self.clients.openWindow(target)
    }),
  )
})
