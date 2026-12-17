#!/usr/bin/env node
// Deterministic mock LLM for the integration test stack.
//
// Serves the three provider wire formats the three harnesses speak:
//   POST /v1/messages         Anthropic Messages (DSH llm-deepseek, Claude Code)
//   POST /v1/chat/completions OpenAI Chat Completions (Codex `wire_api = "chat"`)
//   POST /v1/responses        OpenAI Responses      (Codex default wire api)
//   GET  /v1/models           catalog
//   GET  /healthz             liveness + request counter
//
// The reply is derived from the last user message so every test can use a
// unique nonce. Scenario keywords (case-insensitive, anywhere in the request):
//   [tool] / APPROVE  -> one tool call instead of text
//   [slow]            -> more chunks and a longer delay (stop / stream tests)
//   [error]           -> SSE error event / HTTP 500
//
// Usage:
//   node e2e/mock-llm/server.mjs --port 18090 --chunks 8 --delay-ms 120 \
//     --log /path/mock-llm.jsonl
//
// The server is deliberately single-threaded and stateless: it is a test
// double for the MODEL only. Harness processes, Connector, Server and DSH stay
// real, so a green matrix cell cannot be carried by this file alone.

import http from 'node:http'
import { appendFileSync } from 'node:fs'

const argv = process.argv.slice(2)
function arg(name, fallback) {
  const i = argv.indexOf(`--${name}`)
  return i >= 0 && argv[i + 1] !== undefined ? argv[i + 1] : fallback
}
const PORT = Number(arg('port', '18090'))
const HOST = arg('host', '127.0.0.1')
const CHUNKS = Math.max(1, Number(arg('chunks', '8')))
const DELAY_MS = Math.max(1, Number(arg('delay-ms', '120')))
const LOG = arg('log', '')
const TOOL_NAME_OVERRIDE = arg('tool-name', process.env.MOCK_TOOL_NAME || '')
const MODEL = arg('model', 'waystation-mock')

const startedAt = Date.now()
let requests = 0

function log(entry) {
  if (!LOG) return
  try {
    appendFileSync(LOG, `${JSON.stringify({ ts: new Date().toISOString(), ...entry })}\n`)
  } catch {
    // Logging must never break the double.
  }
}

function readBody(req) {
  return new Promise((resolve, reject) => {
    const chunks = []
    let size = 0
    req.on('data', (chunk) => {
      size += chunk.length
      if (size > 32 * 1024 * 1024) {
        reject(new Error('body too large'))
        req.destroy()
        return
      }
      chunks.push(chunk)
    })
    req.on('end', () => resolve(Buffer.concat(chunks).toString('utf8')))
    req.on('error', reject)
  })
}

function parseJson(raw) {
  try {
    return JSON.parse(raw || '{}')
  } catch {
    return {}
  }
}

/** All text fragments of the conversation, newest last. */
function conversationText(body) {
  const out = []
  const push = (value) => {
    if (typeof value === 'string') out.push(value)
    else if (Array.isArray(value)) value.forEach(push)
    else if (value && typeof value === 'object') {
      if (typeof value.text === 'string') out.push(value.text)
      if (typeof value.content === 'string') out.push(value.content)
      if (Array.isArray(value.content)) push(value.content)
    }
  }
  for (const message of Array.isArray(body.messages) ? body.messages : []) {
    push(message.content)
    if (typeof message.input === 'object') push(JSON.stringify(message.input))
  }
  push(body.input)
  push(body.instructions)
  push(body.prompt)
  return out.join('\n')
}

function lastUserText(body) {
  const messages = Array.isArray(body.messages) ? body.messages : []
  for (let i = messages.length - 1; i >= 0; i -= 1) {
    const message = messages[i]
    if (message && (message.role === 'user' || message.role === 'tool')) {
      const parts = []
      if (typeof message.content === 'string') parts.push(message.content)
      else if (Array.isArray(message.content)) {
        for (const part of message.content) {
          if (typeof part?.text === 'string') parts.push(part.text)
          if (typeof part?.content === 'string') parts.push(part.content)
        }
      }
      if (parts.length > 0) return parts.join('\n')
    }
  }
  const input = body.input
  if (typeof input === 'string') return input
  if (Array.isArray(input)) {
    return input
      .flatMap((item) => (Array.isArray(item?.content) ? item.content.map((c) => c?.text ?? '') : []))
      .filter(Boolean)
      .join('\n')
  }
  return ''
}

function nonceOf(text) {
  const matches = text.match(/QA-[A-Za-z0-9][A-Za-z0-9-]{2,}/g)
  return matches && matches.length > 0 ? matches[matches.length - 1] : 'QA-nonce'
}

function scenarioOf(text) {
  if (/\[error\]|MOCK_ERROR/i.test(text)) return 'error'
  if (/\[tool\]|\[approve\]|APPROVAL_TOOL/i.test(text)) return 'tool'
  if (/\[slow\]/i.test(text)) return 'slow'
  return 'text'
}

/** Choose a plausible tool from the provider request so the harness accepts it as native. */
function pickTool(body) {
  const tools = Array.isArray(body.tools) ? body.tools : []
  const names = tools
    .map((tool) => tool?.name ?? tool?.function?.name ?? (tool?.type === 'function' ? tool?.name : undefined))
    .filter((name) => typeof name === 'string')
  const preferred = TOOL_NAME_OVERRIDE || names.find((name) => /bash|shell|exec|command|terminal/i.test(name)) || names[0]
  return preferred || 'shell'
}

function toolInput(name) {
  if (/patch|apply/i.test(name)) return { input: '*** Begin Patch\n*** End Patch' }
  if (/bash|shell|exec|command|terminal|run/i.test(name)) return { command: 'echo MOCK-APPROVAL', timeout: 10000 }
  return { query: 'MOCK-APPROVAL' }
}

function textFor(nonce, scenario) {
  const count = scenario === 'slow' ? Math.max(CHUNKS, 16) : CHUNKS
  return Array.from({ length: count }, (_, i) => `MOCK_${nonce}_CHUNK_${i + 1}_OF_${count}`)
}

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))

async function streamChunks(res, emit, chunks, delay) {
  for (let i = 0; i < chunks.length; i += 1) {
    if (res.destroyed) return false
    emit(chunks[i], i)
    if (i < chunks.length - 1) await sleep(delay)
  }
  return true
}

function sseHeaders(res, extra = {}) {
  res.writeHead(200, {
    'content-type': 'text/event-stream; charset=utf-8',
    'cache-control': 'no-cache',
    connection: 'keep-alive',
    'x-mock-llm': '1',
    ...extra,
  })
}

function frame(res, event, data) {
  res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`)
}

async function messagesRoute(req, res, body, meta) {
  const text = conversationText(body)
  const nonce = nonceOf(text)
  const scenario = scenarioOf(text)
  const stream = body.stream !== false
  const tool = scenario === 'tool'
  const chunks = textFor(nonce, scenario)
  const input = tool ? toolInput(pickTool(body)) : {}

  log({ ...meta, route: 'messages', scenario, nonce, stream, chunks: chunks.length, model: body.model })

  if (scenario === 'error') {
    res.writeHead(500, { 'content-type': 'application/json' })
    res.end(JSON.stringify({ type: 'error', error: { type: 'mock_error', message: 'mock LLM asked to fail' } }))
    return
  }

  if (!stream) {
    res.writeHead(200, { 'content-type': 'application/json' })
    res.end(JSON.stringify({
      id: `msg_mock_${nonce}`,
      type: 'message',
      role: 'assistant',
      model: body.model || MODEL,
      content: tool
        ? [{ type: 'tool_use', id: `toolu_mock_${nonce}`, name: pickTool(body), input }]
        : [{ type: 'text', text: chunks.join(' ') }],
      stop_reason: tool ? 'tool_use' : 'end_turn',
      stop_sequence: null,
      usage: { input_tokens: 12, output_tokens: chunks.length * 4 },
    }))
    return
  }

  sseHeaders(res)
  frame(res, 'message_start', {
    type: 'message_start',
    message: {
      id: `msg_mock_${nonce}`,
      type: 'message',
      role: 'assistant',
      model: body.model || MODEL,
      content: [],
      stop_reason: null,
      stop_sequence: null,
      usage: { input_tokens: 12, output_tokens: 0 },
    },
  })
  const block = tool
    ? { type: 'tool_use', id: `toolu_mock_${nonce}`, name: pickTool(body), input: {} }
    : { type: 'text', text: '' }
  frame(res, 'content_block_start', { type: 'content_block_start', index: 0, content_block: block })
  if (tool) {
    const payload = JSON.stringify(input)
    for (const part of payload.match(/.{1,24}/g) ?? []) {
      if (res.destroyed) return
      frame(res, 'content_block_delta', {
        type: 'content_block_delta',
        index: 0,
        delta: { type: 'input_json_delta', partial_json: part },
      })
      await sleep(Math.min(DELAY_MS, 40))
    }
  } else {
    await streamChunks(res, (chunk) => {
      frame(res, 'content_block_delta', { type: 'content_block_delta', index: 0, delta: { type: 'text_delta', text: `${chunk} ` } })
    }, chunks, DELAY_MS)
  }
  if (res.destroyed) return
  frame(res, 'content_block_stop', { type: 'content_block_stop', index: 0 })
  frame(res, 'message_delta', {
    type: 'message_delta',
    delta: { stop_reason: tool ? 'tool_use' : 'end_turn', stop_sequence: null },
    usage: { output_tokens: chunks.length * 4 },
  })
  frame(res, 'message_stop', { type: 'message_stop' })
  res.end()
}

async function chatRoute(req, res, body, meta) {
  const text = conversationText(body)
  const nonce = nonceOf(text)
  const scenario = scenarioOf(text)
  const stream = body.stream !== false
  const tool = scenario === 'tool'
  const chunks = textFor(nonce, scenario)
  log({ ...meta, route: 'chat', scenario, nonce, stream, chunks: chunks.length, model: body.model })

  if (scenario === 'error') {
    res.writeHead(500, { 'content-type': 'application/json' })
    res.end(JSON.stringify({ error: { message: 'mock LLM asked to fail', type: 'mock_error' } }))
    return
  }

  const id = `chatcmpl-mock-${nonce}`
  if (!stream) {
    res.writeHead(200, { 'content-type': 'application/json' })
    res.end(JSON.stringify({
      id,
      object: 'chat.completion',
      created: Math.floor(Date.now() / 1000),
      model: body.model || MODEL,
      choices: [{
        index: 0,
        message: tool
          ? { role: 'assistant', content: null, tool_calls: [{ id: `call_mock_${nonce}`, type: 'function', function: { name: pickTool(body), arguments: JSON.stringify(toolInput(pickTool(body))) } }] }
          : { role: 'assistant', content: chunks.join(' ') },
        finish_reason: tool ? 'tool_calls' : 'stop',
      }],
      usage: { prompt_tokens: 12, completion_tokens: chunks.length * 4, total_tokens: 12 + chunks.length * 4 },
    }))
    return
  }

  sseHeaders(res)
  const send = (delta, finish = null) => {
    res.write(`data: ${JSON.stringify({
      id,
      object: 'chat.completion.chunk',
      created: Math.floor(Date.now() / 1000),
      model: body.model || MODEL,
      choices: [{ index: 0, delta, finish_reason: finish }],
    })}\n\n`)
  }
  send({ role: 'assistant', content: '' })
  if (tool) {
    const name = pickTool(body)
    send({ tool_calls: [{ index: 0, id: `call_mock_${nonce}`, type: 'function', function: { name, arguments: '' } }] })
    const payload = JSON.stringify(toolInput(name))
    for (const part of payload.match(/.{1,20}/g) ?? []) {
      if (res.destroyed) return
      send({ tool_calls: [{ index: 0, function: { arguments: part } }] })
      await sleep(Math.min(DELAY_MS, 40))
    }
    send({}, 'tool_calls')
  } else {
    await streamChunks(res, (chunk) => send({ content: `${chunk} ` }), chunks, DELAY_MS)
    send({}, 'stop')
  }
  if (res.destroyed) return
  if (body.stream_options?.include_usage) {
    res.write(`data: ${JSON.stringify({ id, object: 'chat.completion.chunk', created: Math.floor(Date.now() / 1000), model: body.model || MODEL, choices: [], usage: { prompt_tokens: 12, completion_tokens: chunks.length * 4, total_tokens: 12 + chunks.length * 4 } })}\n\n`)
  }
  res.write('data: [DONE]\n\n')
  res.end()
}

async function responsesRoute(req, res, body, meta) {
  const text = conversationText(body)
  const nonce = nonceOf(text)
  const scenario = scenarioOf(text)
  const stream = body.stream !== false
  const tool = scenario === 'tool'
  const chunks = textFor(nonce, scenario)
  const id = `resp_mock_${nonce}`
  log({ ...meta, route: 'responses', scenario, nonce, stream, chunks: chunks.length, model: body.model })

  if (scenario === 'error') {
    res.writeHead(500, { 'content-type': 'application/json' })
    res.end(JSON.stringify({ error: { message: 'mock LLM asked to fail', type: 'mock_error' } }))
    return
  }

  const messageItem = {
    id: `msg_mock_${nonce}`,
    type: 'message',
    status: 'in_progress',
    role: 'assistant',
    content: [],
  }
  const toolName = pickTool(body)
  const functionItem = {
    id: `fc_mock_${nonce}`,
    type: 'function_call',
    status: 'in_progress',
    call_id: `call_mock_${nonce}`,
    name: toolName,
    arguments: '',
  }
  const response = (status, output, usage) => ({
    id,
    object: 'response',
    created_at: Math.floor(Date.now() / 1000),
    status,
    model: body.model || MODEL,
    output,
    usage,
  })
  const usage = { input_tokens: 12, output_tokens: chunks.length * 4, total_tokens: 12 + chunks.length * 4 }

  if (!stream) {
    res.writeHead(200, { 'content-type': 'application/json' })
    const output = tool
      ? [{ ...functionItem, status: 'completed', arguments: JSON.stringify(toolInput(toolName)) }]
      : [{ ...messageItem, status: 'completed', content: [{ type: 'output_text', text: chunks.join(' '), annotations: [] }] }]
    res.end(JSON.stringify(response('completed', output, usage)))
    return
  }

  sseHeaders(res)
  const send = (type, data) => frame(res, type, { type, ...data })
  send('response.created', { response: response('in_progress', [], null) })
  if (tool) {
    send('response.output_item.added', { output_index: 0, item: functionItem })
    const payload = JSON.stringify(toolInput(toolName))
    for (const part of payload.match(/.{1,20}/g) ?? []) {
      if (res.destroyed) return
      send('response.function_call_arguments.delta', { item_id: functionItem.id, output_index: 0, delta: part })
      await sleep(Math.min(DELAY_MS, 40))
    }
    send('response.function_call_arguments.done', { item_id: functionItem.id, output_index: 0, arguments: payload })
    send('response.output_item.done', { output_index: 0, item: { ...functionItem, status: 'completed', arguments: payload } })
    send('response.completed', {
      response: response('completed', [{ ...functionItem, status: 'completed', arguments: payload }], usage),
    })
    res.end()
    return
  }

  send('response.output_item.added', { output_index: 0, item: messageItem })
  send('response.content_part.added', { item_id: messageItem.id, output_index: 0, content_index: 0, part: { type: 'output_text', text: '', annotations: [] } })
  await streamChunks(res, (chunk) => {
    send('response.output_text.delta', { item_id: messageItem.id, output_index: 0, content_index: 0, delta: `${chunk} ` })
  }, chunks, DELAY_MS)
  if (res.destroyed) return
  const full = chunks.map((c) => `${c} `).join('')
  send('response.output_text.done', { item_id: messageItem.id, output_index: 0, content_index: 0, text: full })
  send('response.content_part.done', { item_id: messageItem.id, output_index: 0, content_index: 0, part: { type: 'output_text', text: full, annotations: [] } })
  const completed = { ...messageItem, status: 'completed', content: [{ type: 'output_text', text: full, annotations: [] }] }
  send('response.output_item.done', { output_index: 0, item: completed })
  send('response.completed', { response: response('completed', [completed], usage) })
  res.end()
}

const server = http.createServer(async (req, res) => {
  const url = new URL(req.url, `http://${req.headers.host || '127.0.0.1'}`)
  const path = url.pathname
  requests += 1
  res.setHeader('access-control-allow-origin', '*')
  res.setHeader('access-control-allow-headers', '*')

  if (req.method === 'OPTIONS') {
    res.writeHead(204)
    res.end()
    return
  }
  if (path === '/healthz') {
    res.writeHead(200, { 'content-type': 'application/json' })
    res.end(JSON.stringify({ ok: true, requests, uptimeMs: Date.now() - startedAt, chunks: CHUNKS, delayMs: DELAY_MS }))
    return
  }
  if (path === '/v1/models' || path === '/models') {
    res.writeHead(200, { 'content-type': 'application/json' })
    res.end(JSON.stringify({ object: 'list', data: [{ id: MODEL, object: 'model', owned_by: 'waystation-qa' }] }))
    return
  }
  if (path === '/v1/messages/count_tokens') {
    res.writeHead(200, { 'content-type': 'application/json' })
    res.end(JSON.stringify({ input_tokens: 12 }))
    return
  }

  const raw = await readBody(req).catch(() => '')
  const body = parseJson(raw)
  const meta = { method: req.method, path, auth: req.headers.authorization ? 'present' : req.headers['x-api-key'] ? 'x-api-key' : 'none' }
  try {
    if (req.method === 'POST' && path === '/v1/messages') return await messagesRoute(req, res, body, meta)
    if (req.method === 'POST' && path === '/v1/chat/completions') return await chatRoute(req, res, body, meta)
    if (req.method === 'POST' && path === '/v1/responses') return await responsesRoute(req, res, body, meta)
    res.writeHead(404, { 'content-type': 'application/json' })
    res.end(JSON.stringify({ error: { message: `mock LLM has no route ${req.method} ${path}`, type: 'not_found' } }))
  } catch (error) {
    log({ ...meta, route: 'error', message: String(error) })
    if (!res.headersSent) res.writeHead(500, { 'content-type': 'application/json' })
    res.end(JSON.stringify({ error: { message: String(error), type: 'mock_internal' } }))
  }
})

server.listen(PORT, HOST, () => {
  console.log(`mock-llm listening on http://${HOST}:${PORT} chunks=${CHUNKS} delay=${DELAY_MS}ms${LOG ? ` log=${LOG}` : ''}`)
})

for (const signal of ['SIGINT', 'SIGTERM']) {
  process.on(signal, () => server.close(() => process.exit(0)))
}
