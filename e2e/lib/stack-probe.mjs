#!/usr/bin/env node
// Shell-side probe for the isolated V1 stack: waits for the host, prints a
// compact status. Uses E2E_STATE_FILE (0600) for credentials; never prints
// the access token.

import { readFileSync } from 'node:fs'

const argv = process.argv.slice(2)
function arg(name, fallback) {
  const i = argv.indexOf(`--${name}`)
  return i >= 0 && argv[i + 1] !== undefined ? argv[i + 1] : fallback
}
const command = argv[0] || 'status'
const stateFile = process.env.E2E_STATE_FILE || arg('state', '')
const base = process.env.E2E_BASE_URL || arg('base', 'http://127.0.0.1:18082')
const state = stateFile ? JSON.parse(readFileSync(stateFile, 'utf8')) : {}
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))

async function api(pathname, { method = 'GET', token, body } = {}) {
  const headers = {}
  if (token) headers.Authorization = `Bearer ${token}`
  if (body) headers['Content-Type'] = 'application/json'
  const response = await fetch(`${base}${pathname}`, { method, headers, body: body ? JSON.stringify(body) : undefined })
  return { status: response.status, data: await response.json().catch(() => ({})) }
}

async function login() {
  if (!state.email) throw new Error(`no credentials in ${stateFile}; run scripts/e2e-stack.sh up`)
  const response = await api('/api/v1/auth/login', {
    method: 'POST',
    body: {
      email: state.email,
      password: state.password,
      deviceId: state.deviceId || 'qa-stack-probe',
      deviceName: 'Integration test stack',
      platform: 'web',
    },
  })
  if (response.status !== 200 || !response.data.accessToken) {
    throw new Error(`login failed: ${response.status} ${JSON.stringify(response.data)}`)
  }
  return response.data.accessToken
}

async function hosts(token) {
  const response = await api('/api/v1/hosts', { token })
  if (response.status !== 200) throw new Error(`hosts: ${response.status}`)
  return response.data.hosts || []
}

if (command === 'wait-host') {
  const timeout = Number(arg('timeout', '150'))
  const wanted = (arg('kinds', 'codex,claude,dsh')).split(',').map((s) => s.trim()).filter(Boolean)
  const token = await login()
  const deadline = Date.now() + timeout * 1000
  let last = []
  while (Date.now() < deadline) {
    last = await hosts(token)
    const online = last.filter((host) => host.online)
    for (const host of online) {
      const kinds = new Set((host.harnesses || []).map((h) => h.kind))
      if (wanted.every((kind) => kinds.has(kind))) {
        console.log(JSON.stringify({
          ok: true,
          hostId: host.id,
          hostName: host.name,
          harnesses: (host.harnesses || []).map((h) => ({ kind: h.kind, version: h.version, capabilities: h.capabilities })),
        }))
        process.exit(0)
      }
    }
    await sleep(1000)
  }
  console.error(JSON.stringify({ ok: false, wanted, hosts: last.map((h) => ({ id: h.id, online: h.online, harnesses: (h.harnesses || []).map((x) => x.kind) })) }))
  process.exit(1)
}

const token = await login()
const list = await hosts(token)
const sessions = await api('/api/v1/sessions', { token })
const perHarness = {}
for (const session of sessions.data.sessions || []) {
  perHarness[session.harnessKind] = (perHarness[session.harnessKind] || 0) + 1
}
console.log(JSON.stringify({
  base,
  hosts: list.map((host) => ({
    id: host.id,
    name: host.name,
    online: host.online,
    lastSeenAt: host.lastSeenAt,
    harnesses: (host.harnesses || []).map((h) => ({ kind: h.kind, version: h.version, capabilities: h.capabilities })),
  })),
  sessions: { total: (sessions.data.sessions || []).length, perHarness },
}))
