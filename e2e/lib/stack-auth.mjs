#!/usr/bin/env node
// Register/login the isolated stack user and mint a connector pairing code.
//
// Writes the credentials to a 0600 JSON file (never to stdout or logs). The
// caller passes that file to the QA harness through E2E_STATE_FILE.
//
// Usage:
//   node e2e/lib/stack-auth.mjs --base http://127.0.0.1:18082 \
//     --log /path/server.log --out /path/state/account.json

import { chmodSync, readFileSync, writeFileSync, mkdirSync } from 'node:fs'
import { dirname } from 'node:path'

const argv = process.argv.slice(2)
function arg(name, fallback) {
  const i = argv.indexOf(`--${name}`)
  return i >= 0 && argv[i + 1] !== undefined ? argv[i + 1] : fallback
}

const base = arg('base', process.env.E2E_BASE_URL || 'http://127.0.0.1:18082')
const logPath = arg('log', process.env.E2E_SERVER_LOG || '')
const out = arg('out', process.env.E2E_STATE_FILE || '')
const password = process.env.E2E_PASSWORD || 'password123'
const email = process.env.E2E_EMAIL || `v1-qa-${Date.now()}@example.com`
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))
const deviceId = process.env.E2E_DEVICE_ID || `qa-stack-${Date.now()}-${Math.random().toString(36).slice(2, 6)}`

async function api(pathname, { method = 'GET', token, body } = {}) {
  const headers = {}
  if (token) headers.Authorization = `Bearer ${token}`
  if (body !== undefined) headers['Content-Type'] = 'application/json'
  const response = await fetch(`${base}${pathname}`, {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  const text = await response.text()
  let data = {}
  try {
    data = text ? JSON.parse(text) : {}
  } catch {
    data = { raw: text }
  }
  return { status: response.status, data }
}

async function verificationLink() {
  if (!logPath) return ''
  for (let i = 0; i < 60; i += 1) {
    const text = readFileSync(logPath, 'utf8')
    const matches = [...text.matchAll(/link="([^"]+)"/g)]
    if (matches.length > 0) return matches[matches.length - 1][1]
    await sleep(250)
  }
  return ''
}

let registered = await api('/api/v1/auth/register', {
  method: 'POST',
  body: {
    email,
    password,
    displayName: 'V1 QA',
    deviceId,
    deviceName: 'Integration test stack',
    platform: 'web',
  },
})
let accountEmail = email
if (registered.status === 409) {
  accountEmail = email
} else if (registered.status >= 300) {
  throw new Error(`register failed: ${registered.status} ${JSON.stringify(registered.data)}`)
}

const link = await verificationLink()
if (!link) throw new Error('email verification link not found in server log')
const verify = await fetch(link, { redirect: 'manual' })
if (verify.status !== 302 && verify.status !== 200) throw new Error(`verify returned ${verify.status}`)

const login = await api('/api/v1/auth/login', {
  method: 'POST',
  body: {
    email: accountEmail,
    password,
    deviceId,
    deviceName: 'Integration test stack',
    platform: 'web',
  },
})
if (login.status !== 200 || !login.data.accessToken) {
  throw new Error(`login failed: ${login.status} ${JSON.stringify(login.data)}`)
}

const pairing = await api('/api/v1/devices/pairing-code', { method: 'POST', token: login.data.accessToken })
if ((pairing.status !== 200 && pairing.status !== 201) || !pairing.data.code) {
  throw new Error(`pairing code failed: ${pairing.status} ${JSON.stringify(pairing.data)}`)
}

const state = {
  base,
  email: accountEmail,
  password,
  token: login.data.accessToken,
  userId: login.data.user?.id,
  deviceId: login.data.device?.id || deviceId,
  pairingCode: pairing.data.code,
  createdAt: new Date().toISOString(),
}
if (out) {
  mkdirSync(dirname(out), { recursive: true })
  writeFileSync(out, `${JSON.stringify(state, null, 2)}\n`, { mode: 0o600 })
  chmodSync(out, 0o600)
}
console.log(JSON.stringify({ ok: true, email: state.email, userId: state.userId, stateFile: out || null }))
