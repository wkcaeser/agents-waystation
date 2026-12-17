/**
 * `aw.services` — the Waystation client service layer.
 *
 * One Cordis plugin bundle that replaces the host-fed client services with AW
 * implementations. It deliberately owns no session rendering and no transport:
 * the `sessions` controller comes from the session data layer
 * (`src/services/dsh-sessions.ts`) and the HTTP/WS client from
 * `src/services/aw-client.ts`. Until `dsh-sessions` lands, the build aliases
 * that module to `aw-sessions.fallback.ts`, which reads the real session list
 * so the sidebar is never empty by construction.
 *
 * Services provided: sessions, workspaces, remote, remote.directoryPicker,
 * configForms, remoteAccess. `contextMenus` is deliberately NOT provided: the
 * vendored ui-context-menu package owns that service, and a second provider
 * makes its entry fail the boot audit. The `main`/`conversation` slot is also
 * left to the conversation layer; registering it here races ui-layout's
 * declaration.
 */
import { createElement, useEffect, useId, useRef, useState, useSyncExternalStore, type ReactNode } from 'react'
import { createRoot } from 'react-dom/client'
import { createPortal } from 'react-dom'
import { AW_LOCALES, getAwLocale, normalizeAwLocale, setAwLocale, t } from './i18n'
import { createSnapshotStore } from '@deepseek-ai/dsh-client-store'
import { createAwClient } from './services/aw-client'
import type { AwCatalogOption, AwClient, AwHostDetails, AwHarnessCatalog, AwHostMetricsSummary, AwSessionFile } from './services/aw-client'
import { createAwSessionsV2 } from './services/aw-v2-sessions'
import { createAwV2Client, type AwV2Client } from './services/aw-v2-client'
import { noticeFromAwClient } from './services/aw-approvals'
import {
  askAnswersComplete,
  buildAskAnswerJson,
  parseAskQuestions,
  type AwAskQuestion,
  type AwAskSelection,
  type AwAskSelections,
} from './services/aw-questions'
import { createVerificationController, type VerificationController } from './services/aw-verification'
import { getActiveSession, setActiveSession, subscribeActiveSession } from './session-selection'
import type {
  AwSessionsService,
  SessionBinding,
  SessionListState,
  SessionRetainInfo,
  SessionSummaryRow,
} from './services/aw-sessions-contract'
import { buildWorkspaceGroups } from './workspace-groups'
import { modelPickerGroups, modelPickerLabel } from './model-picker'

/* ------------------------------------------------------------------ */
/* Minimal structural types for the Cordis/slots surfaces we touch.   */
/* ------------------------------------------------------------------ */

interface SnapshotStore<T> {
  getSnapshot(): T;
  subscribe(listener: () => void): () => void;
  set(next: T): void;
}

interface SlotsService {
  inject(name: string, factory: () => () => void): void;
  register(options: Record<string, unknown>, component: (props: never) => unknown): () => void;
  provideRoot(value: Record<string, unknown>): () => void;
}

interface PluginContext {
  slots: SlotsService;
  reflect: { provide(name: string, value: unknown): () => void };
  effect?(body: () => unknown, label?: string): unknown;
  get?(name: string): unknown;
  on?(event: string, listener: (...args: unknown[]) => unknown): () => void;
  inject?(names: string[], callback: (scope: PluginContext) => unknown): unknown;
}

interface AwRoute {
  path: string;
  sessionId: string | null;
}

/* ------------------------------------------------------------------ */
/* Diagnostics and auth                                                */
/* ------------------------------------------------------------------ */

function record(scope: string, error: unknown): void {
  const bucket = ((globalThis as Record<string, unknown>).__AW_BOOT_ERRORS__ ??= []) as unknown[]
  bucket.push({ scope, error: String(error) })
  // Keep the browser console useful without printing account data.
  console.error(`[aw.services] ${scope}:`, error)
}

function showFatal(title: string, message: string): void {
  const show = (globalThis as Record<string, unknown>).__AW_SHOW_FATAL__
  if (typeof show === 'function') {
    ;(show as (t: string, m: string) => void)(title, message)
  }
}

function isUnauthorized(error: unknown): boolean {
  if (typeof error !== 'object' || error === null) return false
  const candidate = error as { status?: unknown; code?: unknown; message?: unknown }
  return (
    candidate.status === 401 ||
    candidate.code === 401 ||
    candidate.code === 'unauthorized' ||
    /401|unauthorized/i.test(String(candidate.message ?? ''))
  )
}

function redirectToLogin(): void {
  const global = globalThis as Record<string, unknown>
  if (global.__AW_REDIRECTING__ === true) return
  global.__AW_REDIRECTING__ = true
  const next = location.pathname + location.search
  location.replace('/login?next=' + encodeURIComponent(next))
}

async function checkSession(client: AwClient): Promise<boolean> {
  try {
    const me = await client.me()
    ;(globalThis as Record<string, unknown>).__AW_ME__ = me
    return true
  } catch (error) {
    if (isUnauthorized(error)) {
      redirectToLogin()
      return false
    }
    // The HTML auth gate already rejects 401 before boot; any other failure is
    // logged but must not blank the UI.
    record('auth/me', error)
    return true
  }
}

/* ------------------------------------------------------------------ */
/* Routes                                                              */
/* ------------------------------------------------------------------ */

const routeStore = createSnapshotStore<AwRoute>({
  path: location.pathname,
  sessionId: parseSessionId(location.pathname),
})

function parseSessionId(pathname: string): string | null {
  const match = /^\/s\/([^/]+)\/?$/.exec(pathname)
  if (match === null) return null
  try {
    return decodeURIComponent(match[1])
  } catch {
    return match[1]
  }
}

function publishRoute(): void {
  const route: AwRoute = {
    path: location.pathname,
    sessionId: parseSessionId(location.pathname),
  }
  routeStore.set(route)
  // Deep link `/s/<id>` selects the session immediately; the conversation host
  // opens it from the active-session store.
  setActiveSession(route.sessionId)
  const hook = (globalThis as Record<string, unknown>).__AW_ROUTE__
  if (typeof hook === 'function') {
    try {
      ;(hook as (value: AwRoute) => void)(route)
    } catch (error) {
      record('route hook', error)
    }
    return
  }
  // The real router attaches later; expose the pending decision instead.
  ;(globalThis as Record<string, unknown>).__AW_PENDING_ROUTE__ = route
}

/* ------------------------------------------------------------------ */
/* Service faces                                                       */
/* ------------------------------------------------------------------ */

const noopDisposer = (): (() => void) => () => {}
const emptyRpc = { list: async () => ({ ok: true, value: { items: [] } }) }

function createDirectoryPicker() {
  const unavailable = async () => ({
    ok: false as const,
    error: { message: 'directory picking is provided after the data layer lands' },
  })
  return {
    select: unavailable,
    open: unavailable,
    pick: unavailable,
    list: unavailable,
    createDirectory: unavailable,
  }
}

/** One pending question notice rendered by the AW question sheet. */
interface AwQuestionNoticeView {
  readonly sessionId: string
  readonly noticeId: string
  readonly revision: number
  readonly title: string
  readonly questions: readonly AwAskQuestion[]
}

/** Pending question notices, oldest first; the sheet shows the newest. */
interface AwQuestionSheetState {
  readonly entries: readonly AwQuestionNoticeView[]
}

/**
 * Tiny module-scope store for answerable question notices (no new framework).
 * Notices are keyed by `noticeId`; `remove` also drops older revisions, so a
 * decision sent for revision N never removes a re-raised revision N+1.
 */
interface AwQuestionSheetStore {
  getSnapshot(): AwQuestionSheetState
  subscribe(listener: () => void): () => void
  /** Offer a raw notice; true when it is an answerable `kind=question` notice. */
  offer(raw: unknown): boolean
  /** Drop the sheet for a notice (decided locally or resolved server-side). */
  remove(sessionId: string, noticeId: string, revision?: number): void
}

interface RemoteApprovalOptions {
  /** Protocol-v2 decision path (respond_notice over WTP v2). */
  decideNotice(noticeId: string, optionId: string, revision: number, responseJson?: string): Promise<void>;
  /** Answerable DSH question notices are rendered by the AW sheet here. */
  questionSheets?: AwQuestionSheetStore;
  /** AW asset store upload for the stock attachment surface. */
  uploadAsset(file: File): Promise<{ assetId: string; url: string }>;
  sessions: {
    scope(sessionId: string): Record<string, unknown> | undefined;
    scopeForNotice?(sessionId: string): Record<string, unknown> | undefined;
    abortDraft?(sessionId: string): void;
    stopSession?(sessionId: string): Promise<void>;
  };
}

/**
 * Map the stock outcome (`allowed-once` / `rejected`) onto the adapter's
 * actual option id: AW notices are adapter-defined (`allow/deny`,
 * `accept/decline`, ...), so labels and ids are both consulted.
 */
function chooseNoticeOption(notice: { options: ReadonlyArray<{ id: string; label: string }> }, outcome: string): string {
  const allow = outcome.startsWith('allow');
  const patterns = allow
    ? [/allow/i, /accept/i, /approve/i, /允许/i, /同意/i]
    : [/deny/i, /reject/i, /decline/i, /refuse/i, /拒绝/i];
  for (const pattern of patterns) {
    const match = notice.options.find((option) => pattern.test(option.id) || pattern.test(option.label));
    if (match !== undefined) return match.id;
  }
  const fallback = allow ? notice.options[0] : notice.options[notice.options.length - 1];
  return fallback?.id ?? '';
}

interface RemoteApprovalListener {
  (request: Record<string, unknown>, next: () => Promise<unknown>): Promise<unknown> | unknown;
}

const CONVERSATION_SETTINGS_NS = 'ui-conversation'
const BUSY_ENTER_STORAGE = 'waystation.settings.ui-conversation'
const CHAT_SETTINGS_NS = 'ui-chat'
const CHAT_SETTINGS_STORAGE = 'waystation.settings.ui-chat'
// Serialized schemastery union used by the stock settings form.
const BUSY_ENTER_SCHEMA = {
  uid: 6,
  refs: {
    '2': { type: 'const', meta: { required: true }, value: 'queue' },
    '4': { type: 'const', meta: { required: true }, value: 'steer' },
    '6': {
      type: 'union',
      meta: {
        default: 'queue',
        description: { zh: '繁忙时的发送行为', en: 'Send behavior while busy' },
      },
      list: [2, 4],
    },
  },
} as const

type BusyEnter = 'queue' | 'steer'
type FoldedReplies = 'all' | 'final'
type CollapseTiming = 'completion' | 'next-input'
type TranscriptViewMode = 'compact' | 'standard' | 'detailed' | 'verbose'
type PerformanceUsage = 'compact' | 'detailed'
type LinkOpening = 'sidebar' | 'new-tab'

interface ChatSettingsState {
  foldedReplies: FoldedReplies
  collapseTiming: CollapseTiming
  transcriptView: TranscriptViewMode
  performanceUsage: PerformanceUsage
  linkOpening: LinkOpening
  revision: number
}

const CHAT_SETTINGS_DEFAULTS = {
  foldedReplies: 'final',
  collapseTiming: 'completion',
  transcriptView: 'standard',
  performanceUsage: 'detailed',
  linkOpening: 'sidebar',
} as const satisfies Omit<ChatSettingsState, 'revision'>

// Serialized schemastery object for the stock DSH ui-chat preferences. The
// fused Waystation client has no DSH Host settings document, so it serves this
// namespace itself. Defaulting foldedReplies to "final" matches the DSH Web
// host config and keeps intermediate progress messages inside the folded work
// details instead of rendering a single assistant turn as two separate replies.
const CHAT_SETTINGS_SCHEMA = {
  uid: 40,
  refs: {
    '2': { type: 'const', meta: { required: true }, value: 'compact' },
    '3': { type: 'const', meta: { required: true }, value: 'standard' },
    '4': { type: 'const', meta: { required: true }, value: 'detailed' },
    '5': { type: 'const', meta: { required: true }, value: 'verbose' },
    '6': {
      type: 'union',
      meta: { default: 'standard', description: { zh: '对话显示模式', en: 'Transcript view' } },
      list: [2, 3, 4, 5],
    },
    '7': { type: 'const', meta: { required: true }, value: 'completion' },
    '8': { type: 'const', meta: { required: true }, value: 'next-input' },
    '9': {
      type: 'union',
      meta: { default: 'completion', description: { zh: '折叠时机', en: 'Collapse timing' } },
      list: [7, 8],
    },
    '10': { type: 'const', meta: { required: true }, value: 'all' },
    '11': { type: 'const', meta: { required: true }, value: 'final' },
    '12': {
      type: 'union',
      meta: { default: 'final', description: { zh: '收起后显示的回复', en: 'Replies after collapse' } },
      list: [10, 11],
    },
    '13': { type: 'const', meta: { required: true }, value: 'compact' },
    '14': { type: 'const', meta: { required: true }, value: 'detailed' },
    '15': {
      type: 'union',
      meta: { default: 'detailed', description: { zh: '用量显示', en: 'Performance usage' } },
      list: [13, 14],
    },
    '16': { type: 'const', meta: { required: true }, value: 'sidebar' },
    '17': { type: 'const', meta: { required: true }, value: 'new-tab' },
    '18': {
      type: 'union',
      meta: { default: 'sidebar', description: { zh: '链接打开方式', en: 'Link opening' } },
      list: [16, 17],
    },
    '40': {
      type: 'object',
      meta: { default: {} },
      dict: {
        transcriptView: 6,
        collapseTiming: 9,
        foldedReplies: 12,
        performanceUsage: 15,
        linkOpening: 18,
      },
    },
  },
} as const

function readConversationSettings(): { busyEnter: BusyEnter; revision: number } {
  try {
    const raw = localStorage.getItem(BUSY_ENTER_STORAGE)
    if (raw === null) return { busyEnter: 'queue', revision: 1 }
    const parsed = JSON.parse(raw) as { busyEnter?: unknown; revision?: unknown }
    return {
      busyEnter: parsed.busyEnter === 'steer' ? 'steer' : 'queue',
      revision: typeof parsed.revision === 'number' && parsed.revision > 0 ? parsed.revision : 1,
    }
  } catch {
    return { busyEnter: 'queue', revision: 1 }
  }
}

function conversationSettingsView(): Record<string, unknown> {
  const current = readConversationSettings()
  return {
    ns: CONVERSATION_SETTINGS_NS,
    autoGenerate: false,
    schema: BUSY_ENTER_SCHEMA,
    value: { busyEnter: current.busyEnter },
    base: { busyEnter: 'queue' },
    user: { busyEnter: current.busyEnter },
    applies: 'live',
    secrets: [],
    revision: current.revision,
  }
}

function readChatSettings(): ChatSettingsState {
  const defaults: ChatSettingsState = { ...CHAT_SETTINGS_DEFAULTS, revision: 1 }
  try {
    const raw = localStorage.getItem(CHAT_SETTINGS_STORAGE)
    if (raw === null) return defaults
    const parsed = JSON.parse(raw) as Record<string, unknown>
    const pick = <T extends string>(value: unknown, allowed: readonly T[], fallback: T): T =>
      typeof value === 'string' && (allowed as readonly string[]).includes(value) ? (value as T) : fallback
    return {
      foldedReplies: pick(parsed.foldedReplies, ['all', 'final'] as const, defaults.foldedReplies),
      collapseTiming: pick(parsed.collapseTiming, ['completion', 'next-input'] as const, defaults.collapseTiming),
      transcriptView: pick(
        parsed.transcriptView,
        ['compact', 'standard', 'detailed', 'verbose'] as const,
        defaults.transcriptView,
      ),
      performanceUsage: pick(
        parsed.performanceUsage,
        ['compact', 'detailed'] as const,
        defaults.performanceUsage,
      ),
      linkOpening: pick(parsed.linkOpening, ['sidebar', 'new-tab'] as const, defaults.linkOpening),
      revision: typeof parsed.revision === 'number' && parsed.revision > 0 ? parsed.revision : 1,
    }
  } catch {
    return defaults
  }
}

function chatSettingsView(): Record<string, unknown> {
  const current = readChatSettings()
  const value = {
    foldedReplies: current.foldedReplies,
    collapseTiming: current.collapseTiming,
    transcriptView: current.transcriptView,
    performanceUsage: current.performanceUsage,
    linkOpening: current.linkOpening,
  }
  return {
    ns: CHAT_SETTINGS_NS,
    autoGenerate: false,
    schema: CHAT_SETTINGS_SCHEMA,
    value,
    base: { ...CHAT_SETTINGS_DEFAULTS },
    user: value,
    applies: 'live',
    secrets: [],
    revision: current.revision,
  }
}

function saveChatSettings(next: ChatSettingsState): void {
  try {
    localStorage.setItem(CHAT_SETTINGS_STORAGE, JSON.stringify(next))
  } catch {
    // The in-memory response still carries the accepted value for this page.
  }
}

let awPluginCtx: PluginContext | undefined
let stockConversationForm: { set?(field: string, value: unknown): unknown } | undefined

function setBusyEnterSetting(value: BusyEnter): void {
  const current = readConversationSettings()
  localStorage.setItem(BUSY_ENTER_STORAGE, JSON.stringify({ busyEnter: value, revision: current.revision + 1 }))
  try {
    const form = stockConversationForm ?? (awPluginCtx?.get?.('configForms') as {
      get?(ns: string): { set?(field: string, value: unknown): unknown }
    } | undefined)?.get?.(CONVERSATION_SETTINGS_NS)
    if (form !== undefined && typeof form.set === 'function') {
      stockConversationForm = form as { set?(field: string, value: unknown): unknown }
      void form.set('busyEnter', value)
    }
  } catch {
    // The stock settings service may not be composed yet; the local value still
    // drives the AW submission fallback.
  }
  window.dispatchEvent(new Event('waystation-busy-enter'))
}

function createConversationSettings() {
  const rejected = (message: string) => ({
    ok: false as const,
    error: { code: 'settings/rejected', message, details: {} },
  })
  return {
    describe: async () => ({
      ok: true as const,
      value: {
        namespaces: [conversationSettingsView(), chatSettingsView()],
        writable: true,
        hasDocument: false,
      },
    }),
    mutate: async (namespace: string, ops: unknown, expectedRevision?: number) => {
      if (namespace === CHAT_SETTINGS_NS) {
        const current = readChatSettings()
        const next: ChatSettingsState = { ...current }
        void expectedRevision
        if (Array.isArray(ops)) {
          for (const raw of ops) {
            const op = raw as { op?: unknown; path?: unknown; value?: unknown }
            if (!Array.isArray(op.path) || op.path.length === 0) continue
            const field = String(op.path[0])
            const setting = op.op === 'unset' ? CHAT_SETTINGS_DEFAULTS[field as keyof typeof CHAT_SETTINGS_DEFAULTS] : op.value
            if (op.op !== 'set' && op.op !== 'unset') continue
            switch (field) {
              case 'foldedReplies':
                if (setting === 'all' || setting === 'final') next.foldedReplies = setting
                else return rejected('invalid folded replies setting')
                break
              case 'collapseTiming':
                if (setting === 'completion' || setting === 'next-input') next.collapseTiming = setting
                else return rejected('invalid collapse timing setting')
                break
              case 'transcriptView':
                if (setting === 'compact' || setting === 'standard' || setting === 'detailed' || setting === 'verbose') {
                  next.transcriptView = setting
                } else return rejected('invalid transcript view setting')
                break
              case 'performanceUsage':
                if (setting === 'compact' || setting === 'detailed') next.performanceUsage = setting
                else return rejected('invalid performance usage setting')
                break
              case 'linkOpening':
                if (setting === 'sidebar' || setting === 'new-tab') next.linkOpening = setting
                else return rejected('invalid link opening setting')
                break
              default:
                return rejected('unknown chat setting')
            }
          }
        }
        next.revision = current.revision + 1
        saveChatSettings(next)
        return { ok: true as const, value: chatSettingsView() }
      }
      if (namespace !== CONVERSATION_SETTINGS_NS) {
        return rejected('unknown settings namespace')
      }
      const current = readConversationSettings()
      // The local setting is authoritative and single-writer; accepting any
      // expected revision lets the stock settings row and the account menu both
      // edit it without a stale-revision conflict.
      void expectedRevision
      let busyEnter = current.busyEnter
      if (Array.isArray(ops)) {
        for (const raw of ops) {
          const op = raw as { op?: unknown; path?: unknown; value?: unknown }
          if (op.op !== 'set' || !Array.isArray(op.path) || op.path[0] !== 'busyEnter') continue
          if (op.value !== 'queue' && op.value !== 'steer') {
            return rejected('invalid busy-enter behavior')
          }
          busyEnter = op.value
        }
      }
      const next = { busyEnter, revision: current.revision + 1 }
      localStorage.setItem(BUSY_ENTER_STORAGE, JSON.stringify(next))
      return { ok: true as const, value: conversationSettingsView() }
    },
    $on: (_event: string, _listener: (...args: unknown[]) => void) => noopDisposer(),
  }
}

/* ------------------------------------------------------------------ */
/* Remote stream / session-status / session-event adapters            */
/* ------------------------------------------------------------------ */

interface RemoteStreamItem<T> {
  /** Monotone physical generation number within this logical stream. */
  readonly generation: number
  /** Decoded item yielded by the opener. */
  readonly value: T
  /** Cancellation lifetime of the generation that delivered this item. */
  readonly signal: AbortSignal
  /** Mark this generation's opening baseline or cursor as accepted. */
  accept(): void
}

interface RemoteStreamOptions<T> {
  /** Diagnostic owner name used for cancellation failures. */
  readonly name: string
  /** Open one physical generation of the logical stream. */
  readonly open: (signal: AbortSignal) => AsyncIterable<T>
  /**
   * Classify a normal generation end after/before its opening item was
   * accepted. A returned error with code `gateway/carrier-lost` reopens the
   * stream; every other error ends it terminally.
   */
  readonly ended: (accepted: boolean) => Error
  /** Observe a retryable carrier loss before the supervisor waits and reopens. */
  readonly carrierFailed?: (error: Error & { code?: string }) => void
}

interface RemoteStream<T> extends AsyncIterable<RemoteStreamItem<T>> {
  /** Cancellation lifetime shared by the stream and its generations. */
  readonly signal: AbortSignal
  /** Interrupt the current generation and immediately request a replacement. */
  restart(): void
  /** Permanently stop this stream and wait for its iterator to close. */
  dispose(): Promise<void>
}

const REMOTE_STREAM_CARRIER_LOST = 'gateway/carrier-lost'

/**
 * Minimal, transport-independent implementation of the 0.3 `RemoteStream`
 * contract (`dsh-api-gateway/src/client/remote-stream.ts`). AW has no gateway
 * carrier, so there is no connection-generation source to wait for; a carrier
 * loss retries with a bounded exponential delay and `restart()`/`dispose()`
 * still cancel the active generation immediately.
 *
 * The consumer receives fresh `{generation, value, signal, accept}` items on
 * every generation. The opener's signal aborts when that generation ends, so
 * `sessionStatus.follow(signal)` and `toolResults.watch(..., signal)` release
 * their subscriptions even if the consumer abandons the stream.
 */
function createRemoteStream<T>(options: RemoteStreamOptions<T>): RemoteStream<T> {
  const lifetime = new AbortController()
  let generationAbort: AbortController | undefined
  let iterator: AsyncGenerator<RemoteStreamItem<T>> | undefined
  let closing: Promise<void> | undefined
  let revision = 0
  let taken = false
  const generationEnded = (): Error => new Error(`${options.name} generation ended`)
  const disposedError = (): Error => new Error(`${options.name} disposed`)

  const isCarrierLost = (error: unknown): error is Error & { code?: string } =>
    error instanceof Error && (error as { code?: unknown }).code === REMOTE_STREAM_CARRIER_LOST
  const asError = (error: unknown): Error =>
    error instanceof Error ? error : new Error(error === undefined ? 'remote stream failed' : String(error))

  const stream: RemoteStream<T> = {
    get signal() {
      return lifetime.signal
    },
    restart() {
      if (lifetime.signal.aborted) return
      revision += 1
      generationAbort?.abort(new Error(`${options.name} generation restarted`))
    },
    dispose() {
      if (closing !== undefined) return closing
      if (!lifetime.signal.aborted) {
        const reason = disposedError()
        lifetime.abort(reason)
        generationAbort?.abort(reason)
      }
      const current = iterator
      if (current === undefined) return Promise.resolve()
      closing = (async () => {
        try {
          await current.return(undefined)
        } catch {
          // The disposed logical stream has no remaining consumer.
        }
      })()
      return closing
    },
    [Symbol.asyncIterator]() {
      if (taken) throw new Error(`${options.name} already has a consumer`)
      taken = true
      const created = read()
      iterator = created
      return created
    },
  }

  async function* read(): AsyncGenerator<RemoteStreamItem<T>> {
    let attempt = 0
    let generation = 0
    let observedRevision = revision
    try {
      while (!lifetime.signal.aborted) {
        if (observedRevision !== revision) {
          observedRevision = revision
          attempt = 0
        }
        const currentRevision = revision
        const generationController = new AbortController()
        generationAbort = generationController
        const signal = AbortSignal.any([lifetime.signal, generationController.signal])
        const generationId = ++generation
        let accepted = false
        try {
          for await (const value of options.open(signal)) {
            if (lifetime.signal.aborted) return
            if (currentRevision !== revision) break
            yield {
              generation: generationId,
              value,
              signal,
              accept: () => {
                if (generationAbort !== generationController || currentRevision !== revision) return
                accepted = true
                attempt = 0
              },
            }
          }
          if (lifetime.signal.aborted) return
          if (currentRevision !== revision) continue
          throw asError(options.ended(accepted))
        } catch (error) {
          if (lifetime.signal.aborted) return
          if (currentRevision !== revision) continue
          if (!isCarrierLost(error)) throw asError(error)
          try {
            options.carrierFailed?.(error)
          } catch (carrierError) {
            record(`${options.name}/carrierFailed`, carrierError)
          }
          if (currentRevision !== revision) continue
          attempt += 1
          generationController.abort(generationEnded())
          const retryController = new AbortController()
          generationAbort = retryController
          try {
            await waitForRemoteStreamRetry(
              AbortSignal.any([lifetime.signal, retryController.signal]),
              Math.min(1_000 * 2 ** Math.min(attempt - 1, 4), 10_000),
            )
          } catch (retryError) {
            if (lifetime.signal.aborted) return
            if (currentRevision !== revision) continue
            throw asError(retryError)
          }
        } finally {
          if (generationAbort === generationController) generationAbort = undefined
          if (!generationController.signal.aborted) generationController.abort(generationEnded())
        }
      }
    } finally {
      if (!lifetime.signal.aborted) lifetime.abort(new Error(`${options.name} consumer closed`))
      generationAbort?.abort(lifetime.signal.reason)
      generationAbort = undefined
    }
  }

  return stream
}

function waitForRemoteStreamRetry(signal: AbortSignal, delayMs: number): Promise<void> {
  return new Promise((resolve, reject) => {
    const reason = (): Error =>
      signal.reason instanceof Error ? signal.reason : new Error('remote stream retry aborted')
    if (signal.aborted) {
      reject(reason())
      return
    }
    const cleanup = (): void => {
      signal.removeEventListener('abort', onAbort)
    }
    const onAbort = (): void => {
      clearTimeout(timer)
      cleanup()
      reject(reason())
    }
    const timer = setTimeout(() => {
      cleanup()
      resolve()
    }, delayMs)
    signal.addEventListener('abort', onAbort, { once: true })
    if (signal.aborted) onAbort()
  })
}

/** Browser-safe structural copy of DSH 0.3 `SessionReadState`. */
interface SessionStatusReadState {
  readonly sessionId: string
  readonly completedTurn: number
  readonly failed: boolean
  readonly readTurn: number
  readonly manualUnread: boolean
}

type SessionStatusReadFrame =
  | { readonly type: 'baseline'; readonly items: readonly SessionStatusReadState[] }
  | { readonly type: 'changed'; readonly state: SessionStatusReadState }

type SessionStatusReadAction =
  | { readonly type: 'unread' }
  | { readonly type: 'read' | 'acknowledge'; readonly throughTurn: number }

interface RemoteFailureResult {
  readonly ok: false
  readonly error: {
    readonly code: string
    readonly message: string
    readonly details: Record<string, unknown>
    readonly isDSHRemoteError: true
  }
}

function remoteFailureResult(
  code: string,
  message: string,
  details: Record<string, unknown> = {},
): RemoteFailureResult {
  return { ok: false, error: { code, message, details, isDSHRemoteError: true } }
}

function errorMessageOf(error: unknown): string {
  return error instanceof Error && error.message !== '' ? error.message : String(error)
}

function finiteNumber(value: unknown): number | undefined {
  const parsed = typeof value === 'number'
    ? value
    : typeof value === 'string' && value.trim() !== ''
      ? Number(value)
      : Number.NaN
  return Number.isFinite(parsed) ? parsed : undefined
}

/** Read `AbortSignal.aborted` without TypeScript control-flow narrowing it. */
function isAbortedSignal(signal: AbortSignal | undefined): boolean {
  return signal?.aborted === true
}

function sameSessionReadState(left: SessionStatusReadState, right: SessionStatusReadState): boolean {
  return left.sessionId === right.sessionId
    && left.completedTurn === right.completedTurn
    && left.failed === right.failed
    && left.readTurn === right.readTurn
    && left.manualUnread === right.manualUnread
}

/**
 * `remote.sessionStatus`: adapt AW's seq-based read cursor to DSH's turn-based
 * reading table.
 *
 * ## seq <-> turn mapping (chosen once, documented here)
 * DSH counts completed turns; AW's catalog only knows durable event seqs
 * (`latestSeq` / `lastReadSeq`) and an `unread` message count. There is no
 * turn counter in the AW REST row, so we use the durable event seq as the
 * synthetic "turn" number: it is monotone, survives reloads, and a cursor
 * comparison (`completedTurn > readTurn`) is all the stock UI needs.
 *
 * - `completedTurn` = `latestSeq` from the AW row (or the highest seq in an
 *   already-open session's event window when the catalog does not expose it).
 * - `readTurn` = `lastReadSeq` from the AW row, clamped to `completedTurn`; a
 *   row with `unread === 0` counts as read through `completedTurn` because the
 *   Server's unread projection is authoritative for that boolean.
 * - When no seq is exposed at all but `unread > 0`, the pair is synthesized as
 *   `{completedTurn: 1, readTurn: 0}`; only the stock unread indicator is
 *   derived from it, and the read action still advances AW's real read cursor.
 * - `failed` reflects an already-open session face's `lastAgentError` (the
 *   catalog has no per-row error field); the stock UI only uses it to style an
 *   unread failure, so `false` while the session has not been opened is safe.
 * - `manualUnread` is always `false`: AW Server has no mark-unread endpoint and
 *   we deliberately do not pretend locally (see `mark` below).
 *
 * Reading state is recomputed from the sessions list on every change; the
 * first frame is always a complete baseline, so reconnects replace stale
 * entries exactly like the Host stream.
 */
function createSessionStatus(sessionsService?: AwSessionsService) {
  const localReadTurn = new Map<string, number>()
  const statusListeners = new Set<() => void>()

  const notify = (): void => {
    for (const listener of [...statusListeners]) {
      try {
        listener()
      } catch (error) {
        record('remote.sessionStatus listener', error)
      }
    }
  }

  const eventSeqOf = (binding: SessionBinding | undefined): number | undefined => {
    const entries = binding?.eventSource.getSnapshot().entries
    if (entries === undefined || entries.length === 0) return undefined
    let max = 0
    for (const entry of entries) {
      const seq = finiteNumber(entry.event.seq)
      if (seq !== undefined && seq > max) max = seq
    }
    return max > 0 ? max : undefined
  }

  const stateFor = (
    sessionId: string,
    row: SessionSummaryRow,
    binding: SessionBinding | undefined,
  ): SessionStatusReadState => {
    const projection = (row.projectionValues ?? {}) as Record<string, unknown>
    const rowRecord = row as unknown as Record<string, unknown>
    const latest = finiteNumber(rowRecord.latestSeq ?? projection.latestSeq) ?? eventSeqOf(binding) ?? 0
    const serverRead = finiteNumber(rowRecord.lastReadSeq ?? projection.lastReadSeq) ?? 0
    const unread = finiteNumber(projection.unread) ?? 0
    const local = localReadTurn.get(sessionId)
    let completedTurn = Math.max(0, Math.floor(latest))
    let readTurn = Math.max(0, Math.floor(serverRead))
    if (completedTurn === 0) {
      if (unread > 0) {
        // A local read mark only covered the synthetic position it observed;
        // server-side unread means newer content, so keep one turn beyond it.
        completedTurn = Math.max(readTurn + 1, (local ?? 0) + 1, 1)
      }
      else if (local !== undefined && local > readTurn) completedTurn = Math.floor(local)
      else completedTurn = readTurn
    }
    if (local !== undefined) readTurn = Math.max(readTurn, Math.min(completedTurn, Math.floor(local)))
    // The Server says something is unread but the effective cursor reached
    // the known end: keep one synthetic completed turn beyond the cursor.
    if (unread > 0 && completedTurn <= readTurn) completedTurn = readTurn + 1
    if (unread === 0) readTurn = Math.max(readTurn, completedTurn)
    readTurn = Math.min(readTurn, completedTurn)
    const failed = binding?.session.getSnapshot().lastAgentError != null
    return { sessionId, completedTurn, failed, readTurn, manualUnread: false }
  }

  const computeAll = (): SessionStatusReadState[] => {
    const snapshot = sessionsService?.list.getSnapshot()
    if (snapshot === undefined) return []
    const states: SessionStatusReadState[] = []
    for (const id of snapshot.ids) {
      const row = snapshot.byId[id]
      if (row === undefined) continue
      states.push(stateFor(id, row, sessionsService?.binding(id)))
    }
    return states
  }

  async function* follow(signal?: AbortSignal): AsyncIterable<SessionStatusReadFrame> {
    if (isAbortedSignal(signal)) return
    const delivered = new Map<string, SessionStatusReadState>()
    const initial = computeAll()
    for (const state of initial) delivered.set(state.sessionId, state)
    const pending: SessionStatusReadFrame[] = []
    let started = false
    let closed = false
    let wakeWaiter: (() => void) | undefined
    const wake = (): void => {
      const waiter = wakeWaiter
      wakeWaiter = undefined
      waiter?.()
    }
    const refresh = (): void => {
      if (closed || !started) return
      for (const state of computeAll()) {
        const previous = delivered.get(state.sessionId)
        if (previous !== undefined && sameSessionReadState(previous, state)) continue
        delivered.set(state.sessionId, state)
        pending.push({ type: 'changed', state })
      }
      if (pending.length > 0) wake()
    }
    const unsubscribeList = sessionsService?.list.subscribe(refresh)
    statusListeners.add(refresh)
    const onAbort = (): void => {
      closed = true
      wake()
    }
    signal?.addEventListener('abort', onAbort, { once: true })
    try {
      started = true
      yield { type: 'baseline', items: initial }
      while (!closed && !isAbortedSignal(signal)) {
        while (pending.length > 0 && !closed && !isAbortedSignal(signal)) {
          const frame = pending.shift()
          if (frame !== undefined) yield frame
        }
        if (closed || isAbortedSignal(signal)) break
        await new Promise<void>((resolve) => {
          wakeWaiter = resolve
        })
      }
    } finally {
      closed = true
      signal?.removeEventListener('abort', onAbort)
      unsubscribeList?.()
      statusListeners.delete(refresh)
    }
  }

  /**
   * `read`/`acknowledge` advance AW's server read cursor to the latest known
   * seq through `AwSessionsService.markRead(sessionId)`. AW's Server has no
   * "read through seq N" partial acknowledgement surface (and the stock UI
   * only ever acknowledges our reported `completedTurn`), so `throughTurn` is
   * validated as a number but the latest cursor is authoritative.
   * `unread` is unsupported by the Server and returns a controlled
   * `session-status/unavailable` result instead of throwing or faking local
   * state. Every failure path returns the generated-Remote result shape.
   */
  const mark = async (sessionId: string, action: SessionStatusReadAction) => {
    try {
      if (typeof sessionId !== 'string' || sessionId.trim() === '') {
        return remoteFailureResult('session-status/not-found', '会话不存在。', { sessionId })
      }
      if (action === null || typeof action !== 'object') {
        return remoteFailureResult('session-status/unavailable', '无效的已读操作。', { sessionId })
      }
      if (action.type === 'unread') {
        return remoteFailureResult(
          'session-status/unavailable',
          'AW Server 不支持将会话重新标记为未读。',
          { sessionId, action: 'unread' },
        )
      }
      if (action.type !== 'read' && action.type !== 'acknowledge') {
        return remoteFailureResult('session-status/unavailable', '不支持的已读操作。', {
          sessionId,
          action: String((action as { type?: unknown }).type),
        })
      }
      const snapshot = sessionsService?.list.getSnapshot()
      const row = snapshot?.byId[sessionId]
      const binding = sessionsService?.binding(sessionId)
      if (row === undefined && binding === undefined) {
        return remoteFailureResult('session-status/not-found', '会话不存在。', { sessionId })
      }
      // Draft ids are client-local until the first prompt creates the Host
      // session. A still-blank draft has no server read cursor to advance.
      if (sessionId.startsWith('draft:')) {
        const target = (
          sessionsService as unknown as {
            sessionTargetId?(id: string): string | null
          } | undefined
        )?.sessionTargetId?.(sessionId)
        if (target === null || target === undefined) return { ok: true as const }
      }
      if (sessionsService === undefined || typeof sessionsService.markRead !== 'function') {
        return remoteFailureResult('session-status/unavailable', '当前会话服务不支持更新已读位置。', {
          sessionId,
        })
      }
      await sessionsService.markRead(sessionId)
      const current = row === undefined ? undefined : stateFor(sessionId, row, binding)
      const through = current?.completedTurn ?? Math.max(0, Math.floor(finiteNumber(action.throughTurn) ?? 0))
      if (through > 0) {
        localReadTurn.set(sessionId, Math.max(localReadTurn.get(sessionId) ?? 0, through))
      }
      notify()
      return { ok: true as const }
    } catch (error) {
      return remoteFailureResult('session-status/unavailable', errorMessageOf(error), { sessionId })
    }
  }

  return {
    follow,
    mark,
    /** Test/diagnostic seam: the currently derived reading table. */
    snapshot: (): readonly SessionStatusReadState[] => computeAll(),
  }
}

/**
 * `remote.session.events`: read records from an already-open session's event
 * window. This is the surface `ui-chat` uses for a compaction-summary
 * preview. When the requested cut is older than the retained window we ask
 * the session face to page history through it (`loadThrough`), mirroring the
 * stock Host history-page behavior without a controller RPC.
 */
function createSessionEvents(sessionsService?: AwSessionsService) {
  return async (
    request: unknown,
    signal?: AbortSignal,
  ): Promise<
    | { readonly ok: true; readonly value: { readonly records: readonly unknown[]; readonly hasMore: boolean; readonly cursor: number } }
    | RemoteFailureResult
  > => {
    try {
      if (isAbortedSignal(signal)) {
        return remoteFailureResult('session/aborted', '读取已取消。')
      }
      const req = (request ?? {}) as {
        address?: { kind?: unknown; sessionId?: unknown }
        throughSeq?: unknown
        maxMessages?: unknown
      }
      const address = req.address
      if (
        address === null
        || typeof address !== 'object'
        || address.kind !== 'session'
        || typeof address.sessionId !== 'string'
        || address.sessionId === ''
      ) {
        return remoteFailureResult('session/invalid-address', '不支持的会话地址。')
      }
      if (sessionsService === undefined) {
        return remoteFailureResult('session/unavailable', '会话服务不可用。')
      }
      const sessionId = address.sessionId
      const binding = sessionsService.binding(sessionId)
      if (binding === undefined) {
        return remoteFailureResult('session/not-open', '会话尚未打开，无法读取事件。', { sessionId })
      }
      const throughSeq = finiteNumber(req.throughSeq)
      const maxMessages = finiteNumber(req.maxMessages)
      let snapshot = binding.eventSource.getSnapshot()
      if (
        throughSeq !== undefined
        && !snapshot.entries.some((entry) => entry.event.seq === throughSeq)
        && typeof binding.session.loadThrough === 'function'
      ) {
        try {
          await binding.session.loadThrough(throughSeq)
        } catch (error) {
          return remoteFailureResult('session/history-unavailable', errorMessageOf(error), {
            sessionId,
            throughSeq,
          })
        }
        if (isAbortedSignal(signal)) {
          return remoteFailureResult('session/aborted', '读取已取消。')
        }
        snapshot = binding.eventSource.getSnapshot()
      }
      let records = snapshot.entries.filter(
        (entry) => throughSeq === undefined || entry.event.seq <= throughSeq,
      )
      if (maxMessages !== undefined && maxMessages > 0 && records.length > maxMessages) {
        let tail = records.slice(-Math.floor(maxMessages))
        // The caller may be looking for the record at the cut itself; never
        // drop it while applying the message budget.
        if (throughSeq !== undefined && !tail.some((entry) => entry.event.seq === throughSeq)) {
          const target = records.find((entry) => entry.event.seq === throughSeq)
          if (target !== undefined) tail = [...tail, target]
        }
        records = tail.sort((left, right) => left.event.seq - right.event.seq)
      }
      const cursor = throughSeq
        ?? (records.length > 0
          ? records[records.length - 1]!.event.seq
          : snapshot.entries[snapshot.entries.length - 1]?.event.seq ?? 0)
      return { ok: true as const, value: { records, hasMore: snapshot.hasMore, cursor } }
    } catch (error) {
      return remoteFailureResult('session/events-failed', errorMessageOf(error))
    }
  }
}

interface SessionToolResultFrame {
  readonly available: boolean
  readonly value?: unknown
}

function waitForAbort(signal?: AbortSignal): Promise<void> {
  if (isAbortedSignal(signal)) return Promise.resolve()
  return new Promise<void>((resolve) => {
    signal?.addEventListener('abort', () => resolve(), { once: true })
  })
}

function waitForObservableChange(
  source: { subscribe(listener: () => void): () => void },
  signal?: AbortSignal,
): Promise<boolean> {
  return new Promise<boolean>((resolve) => {
    if (isAbortedSignal(signal)) {
      resolve(false)
      return
    }
    let settled = false
    let unsubscribe: (() => void) | undefined
    const finish = (changed: boolean): void => {
      if (settled) return
      settled = true
      unsubscribe?.()
      signal?.removeEventListener('abort', onAbort)
      resolve(changed)
    }
    const onAbort = (): void => finish(false)
    unsubscribe = source.subscribe(() => finish(true))
    if (settled) {
      unsubscribe()
      return
    }
    signal?.addEventListener('abort', onAbort, { once: true })
    if (isAbortedSignal(signal)) onAbort()
  })
}

/**
 * `remote.toolResults.watch`: expose the tool-result record already present in
 * an open session's event window. The Host's live inspector keeps raw tool
 * values in memory; AW's durable event carries the mapped `tool/result`
 * content blocks instead, so that is the value published for the trajectory
 * "raw result" panel. Without an open session the stream stays unavailable
 * (one `{available:false}` frame, then idle until the opener aborts).
 */
function createToolResultsWatch(sessionsService?: AwSessionsService) {
  return function watch(request: unknown, signal?: AbortSignal): AsyncIterable<SessionToolResultFrame> {
    const req = (request ?? {}) as { sessionId?: unknown; seq?: unknown }
    const sessionId = typeof req.sessionId === 'string' ? req.sessionId : ''
    const seq = finiteNumber(req.seq)
    return (async function* () {
      const binding = sessionId !== '' && sessionsService !== undefined
        ? sessionsService.binding(sessionId)
        : undefined
      if (binding === undefined || seq === undefined) {
        yield { available: false }
        await waitForAbort(signal)
        return
      }
      let signature: string | undefined
      const emit = (): SessionToolResultFrame | undefined => {
        const entry = binding.eventSource.getSnapshot().entries.find(
          (candidate) => candidate.event.seq === seq,
        )
        let frame: SessionToolResultFrame = { available: false }
        if (entry !== undefined && entry.event.type === 'tool/result') {
          const data = (entry.event.data ?? {}) as Record<string, unknown>
          const message = (data.message ?? {}) as Record<string, unknown>
          const content = message.content
          if (content !== undefined) {
            frame = {
              available: true,
              value: message.isError === true ? { isError: true, content } : content,
            }
          }
        }
        let key: string
        try {
          key = JSON.stringify(frame)
        } catch {
          key = String(frame.available)
        }
        if (key === signature) return undefined
        signature = key
        return frame
      }
      const initial = emit()
      if (initial !== undefined) yield initial
      while (!isAbortedSignal(signal)) {
        const changed = await waitForObservableChange(binding.eventSource, signal)
        if (!changed) break
        const next = emit()
        if (next !== undefined) yield next
      }
    })()
  }
}

function createRemote(
  directoryPicker: ReturnType<typeof createDirectoryPicker>,
  approval?: RemoteApprovalOptions,
  sessionsService?: AwSessionsService,
) {
  const approvalListeners = new Set<RemoteApprovalListener>();
  const emittedApprovals = new Set<string>();
  const sessionStatus = createSessionStatus(sessionsService);
  const sessionEvents = createSessionEvents(sessionsService);
  const watchToolResults = createToolResultsWatch(sessionsService);
  // AW runtime transitions are derived from the catalog rows (the v2 sessions
  // service already calls `syncListRunning` on live runtime frames). The
  // subscription is created only while at least one listener is attached and
  // torn down with the last one.
  const statusListeners = new Set<(sessionId: string, running: boolean) => void>();
  let runningState: Map<string, boolean> | undefined;
  let disposeRunning: (() => void) | undefined;
  const collectRunning = (): Map<string, boolean> => {
    const next = new Map<string, boolean>();
    const snapshot = sessionsService?.list.getSnapshot();
    if (snapshot === undefined) return next;
    for (const id of snapshot.ids) {
      const row = snapshot.byId[id];
      if (row !== undefined) next.set(id, row.running === true);
    }
    return next;
  };
  const stopRunningWatch = (): void => {
    disposeRunning?.();
    disposeRunning = undefined;
    runningState = undefined;
  };
  const dispatchRunning = (sessionId: string, running: boolean): void => {
    for (const listener of [...statusListeners]) {
      try {
        listener(sessionId, running);
      } catch (error) {
        record('remote.$on(api-session/status)', error);
      }
    }
  };
  const ensureRunningWatch = (): void => {
    if (sessionsService === undefined || disposeRunning !== undefined) return;
    runningState = collectRunning();
    disposeRunning = sessionsService.list.subscribe(() => {
      const previous = runningState ?? new Map<string, boolean>();
      const next = collectRunning();
      runningState = next;
      for (const [id, running] of next) {
        if (previous.get(id) === running) continue;
        dispatchRunning(id, running);
      }
    });
  };
  // The composer's busy-Enter preference is a real AW-owned setting. Serving
  // the `ui-conversation` namespace makes the stock Settings row writable and
  // keeps the client-core submission policy in sync with the chosen behavior.
  const settings = createConversationSettings();
  const session = {
    ...emptyRpc,
    openWorkspacePath: async () => unavailableResult('openWorkspacePath'),
    workspacePathApplications: async () => unavailableResult('workspacePathApplications'),
    canOpenWorkspacePath: async () => unavailableResult('canOpenWorkspacePath'),
    modelCatalog: async () => unavailableResult('modelCatalog'),
    initializeDefaultModel: async () => unavailableResult('initializeDefaultModel'),
    control: () => createIdleStream(),
    follow: () => createIdleStream(),
    events: sessionEvents,
  }
  const toolResults = {
    watch: watchToolResults,
  }
  return {
    $host: {
      home: '',
      isLoopback: location.hostname === '127.0.0.1' || location.hostname === 'localhost',
      platform: 'web',
    },
    $on: (event: string, listener: (...args: unknown[]) => unknown) => {
      if (event === 'api-session/status') {
        const registered = listener as unknown as (sessionId: string, running: boolean) => void;
        statusListeners.add(registered);
        ensureRunningWatch();
        return () => {
          statusListeners.delete(registered);
          if (statusListeners.size === 0) stopRunningWatch();
        };
      }
      if (event === 'approval/request' && approval !== undefined) {
        const registered = listener as unknown as RemoteApprovalListener;
        approvalListeners.add(registered);
        return () => {
          approvalListeners.delete(registered);
        };
      }
      return noopDisposer();
    },
    $stream: <Item,>(options: RemoteStreamOptions<Item>) => createRemoteStream(options),
    /**
     * Deliver one AW Notice to the stock approval waterfall. The listener runs
     * with the session's Agent scope as `this` (ui-approval resolves the
     * session through `sessions.scopeOf(owner)`), returns `allowed-once` /
     * `rejected`, and we translate that into the WTP `respond_notice` command.
     */
    emitApproval: async (raw: unknown): Promise<void> => {
      if (approval === undefined) return;
      const notice = noticeFromAwClient(raw as never);
      if (notice.status !== 'open') return;
      // A DSH `ask_user_question` notice is answered through the AW question
      // sheet, never the stock approve/reject card: the card has no free-form
      // answer path and would decide the notice with an unrelated option.
      // An unparseable question payload is intentionally left unanswered here
      // so the session's waiting_input reminder stays the fallback.
      if (notice.kind.trim().toLowerCase() === 'question') {
        approval.questionSheets?.offer(raw);
        return;
      }
      const sessionId = notice.sessionId ?? '';
      const scope =
        (sessionId !== '' ? approval.sessions.scope(sessionId) : undefined) ??
        approval.sessions.scopeForNotice?.(sessionId) ??
        approval.sessions.scopeForNotice?.('');
      if (scope === undefined) return;
      const effectiveSessionId = sessionId || String((scope as { sessionId?: unknown }).sessionId ?? '');
      const key = `${notice.noticeId}:${notice.revision}`;
      if (emittedApprovals.has(key)) return;
      emittedApprovals.add(key);
      const decideNotice = approval.decideNotice;
      const details = (notice.details ?? {}) as Record<string, unknown>;
      const request: Record<string, unknown> = {
        kind: 'approval/request',
        sessionId: effectiveSessionId,
        requestKey: key,
        toolName: String(details.toolName ?? details.name ?? notice.kind ?? 'approval'),
        reason: notice.body || notice.title,
        notice,
        answer: async (outcome: string) => {
          const optionId = chooseNoticeOption(notice, outcome);
          if (optionId !== '') await decideNotice(notice.noticeId, optionId, notice.revision)
          return { kind: 'decided', notice, attempts: 1 };
        },
      };
      showApprovalStop(async () => {
        // The stock approval card owns the pending waterfall. Clicking its
        // Reject resolves that waterfall (`rejected` below), which denies the
        // notice and cancels the create run. Only fall back to an explicit
        // deny + interrupt when the card is not in the DOM.
        const card = document.querySelector('[data-approval-key]')
        const reject = card === null
          ? undefined
          : [...card.querySelectorAll('button')].find((candidate) => /reject|deny|拒绝/i.test(candidate.textContent ?? ''))
        if (reject !== undefined) {
          reject.click()
          approval.sessions.abortDraft?.(effectiveSessionId)
          await approval.sessions.stopSession?.(effectiveSessionId)
          return
        }
        const deny = chooseNoticeOption(notice, 'rejected')
        if (deny !== '') await decideNotice(notice.noticeId, deny, notice.revision)
        await approval.sessions.stopSession?.(effectiveSessionId)
      });
      const listeners = [...approvalListeners];
      const invoke = async (index: number): Promise<unknown> => {
        const listener = listeners[index];
        if (listener === undefined) return undefined;
        return listener.call(scope, request, () => invoke(index + 1));
      };
      try {
        const outcome = await invoke(0);
        if (typeof outcome !== 'string') return;
        const optionId = chooseNoticeOption(notice, outcome);
        if (optionId === '') return;
        await decideNotice(notice.noticeId, optionId, notice.revision);
        if (outcome === 'rejected') {
          approval.sessions.abortDraft?.(effectiveSessionId);
          await approval.sessions.stopSession?.(effectiveSessionId);
        }
      } catch (error) {
        record('approval/request', error);
      } finally {
        hideApprovalStop();
      }
    },
    directoryPicker,
    session,
    settings,
    sessionStatus,
    toolResults,
    fileUploads: {
      /**
       * DSH uploads generic files through `remote.fileUploads.upload`; AW has
       * one asset store, so the receipt id is the AW asset id used by
       * `sendMessage(assetIds)`.
       */
      upload: async (_sessionId: string, payload: { data: string; name?: string }, _signal?: AbortSignal) => {
        if (approval === undefined) throw new Error('file upload is unavailable');
        const binary = globalThis.atob(payload.data);
        const bytes = new Uint8Array(binary.length);
        for (let index = 0; index < binary.length; index += 1) bytes[index] = binary.charCodeAt(index);
        const name = payload.name ?? 'file';
        const asset = await approval.uploadAsset(new File([bytes], name));
        return {
          receiptId: asset.assetId,
          file: { attachmentId: asset.assetId, name, bytes: bytes.length },
        };
      },
    },
    commands: emptyRpc,
    subagents: emptyRpc,
    workspace: emptyRpc,
  }
}

function unavailableResult(action: string) {
  return {
    ok: false as const,
    error: {
      code: 'not_implemented',
      message: `AW remote.${action} is not implemented yet`,
      details: {},
    },
  }
}

function createIdleStream() {
  return {
    [Symbol.asyncIterator]() {
      return { next: () => new Promise<never>(() => {}) }
    },
    close() {},
    cancel() {},
    dispose: async () => {},
  }
}

function createAgentScope(ctx: PluginContext, sessionId: string): Record<string, unknown> {
  const effect = (body: () => unknown, label?: string): (() => void) => {
    if (typeof ctx.effect === "function") {
      const dispose = ctx.effect(body, label);
      return typeof dispose === "function" ? (dispose as () => void) : () => {};
    }
    const dispose = body();
    return () => {
      if (typeof dispose === "function") (dispose as () => void)();
    };
  };
  /**
   * Resolve a service without the Cordis inject gate. The AW plugin only
   * declares `slots` in its own `inject` list, while session-scoped services
   * (ui-conversation and friends) read `this.ctx.fileUpload`,
   * `this.ctx.get('sessions')`, etc. A real Cordis Agent scope would have the
   * providing fibers' inject declarations; AW's synthetic scope must resolve
   * those services explicitly or Cordis 4.2 throws "cannot get property
   * \"fileUpload\" without inject".
   */
  const rootGet = (name: string): unknown => {
    if (typeof ctx.get === "function") return ctx.get(name);
    try {
      return (ctx as unknown as Record<string, unknown>)[name];
    } catch {
      return undefined;
    }
  };
  // ui-conversation registers one root `conversation` service and resolves a
  // session through `sessions.scope(id).get('conversation')`. Its methods read
  // `this.ctx` via `scopeOf`, so the Agent scope needs a per-session view of
  // the service whose `ctx` is this scope. Without it Stop throws
  // "requires a session scope" and the click is silently swallowed.
  let conversation: Record<string, unknown> | null = null;
  function serviceFor(name: string): unknown {
    if (name !== 'conversation') return rootGet(name);
    if (conversation === null) {
      const root = rootGet('conversation');
      if (root === undefined || root === null || typeof root !== 'object') return undefined;
      const view = Object.create(Object.getPrototypeOf(root)) as Record<string, unknown>;
      Object.assign(view, root as Record<string, unknown>);
      view.ctx = scoped;
      conversation = view;
    }
    return conversation;
  }
  const base: Record<string, unknown> = {
    sessionId,
    effect,
    on: (event: string, listener: (...args: unknown[]) => unknown) => ctx.on?.(event, listener) ?? noopDisposer(),
    inject: (names: string[], callback: (scope: PluginContext) => unknown) => ctx.inject?.(names, callback),
    reflect: ctx.reflect,
    slots: ctx.slots,
    get: serviceFor,
  };
  const scoped = new Proxy(base, {
    get(target, prop, receiver) {
      if (prop in target) return Reflect.get(target, prop, receiver);
      if (typeof prop !== "string") return undefined;
      if (prop === "then" || prop === "toJSON") return undefined;
      const service = rootGet(prop);
      if (service !== undefined) return service;
      // Cordis core members (`emit`, `parallel`, `waterfall`, `logger`, ...)
      // and properties inherited from the plugin context: read them from the
      // root and bind functions to it so `this` stays a real Context.
      try {
        const value = (ctx as unknown as Record<string, unknown>)[prop];
        return typeof value === "function" ? value.bind(ctx) : value;
      } catch {
        return undefined;
      }
    },
    has(target, prop) {
      if (prop in target) return true;
      return typeof prop === "string" && rootGet(prop) !== undefined;
    },
  });
  return scoped;
}

function connectionLabel(state: string): string {
  return state === 'online' ? 'connected' : state === 'connecting' ? 'connecting' : state === 'error' ? 'offline' : 'disconnected'
}

/** Shared connection-state store fed by the single v2 realtime socket. */
function createConnectionStore(v2: AwV2Client) {
  const store = createSnapshotStore<string>(connectionLabel(v2.connectionState()))
  v2.onState((state, detail) => {
    const next = detail === 'unauthorized' ? 'unauthorized' : connectionLabel(state)
    if (store.getSnapshot() !== next) store.set(next)
  })
  return store
}

function createConnection(store: ReturnType<typeof createConnectionStore>) {
  return {
    state: {
      getSnapshot: () => store.getSnapshot(),
      subscribe: store.subscribe,
    },
  }
}

/* BEGIN aw-access-effect */
/**
 * Run one access-gated effect callback and collect its disposers.
 *
 * The callback may return a single disposer function or a (generator)
 * iterable of disposers. Iteration is driven synchronously here so a
 * `function*` callback actually executes its body; yielded disposers are
 * collected and released in reverse order by the returned idempotent
 * disposer. A throwing setup releases already-collected disposers and
 * rethrows, and a callback returning nothing installs nothing.
 */
function installAccessEffect(callback: () => unknown): () => void {
  const disposers: Array<() => unknown> = [];
  let iterator: Iterator<unknown> | undefined;
  let disposed = false;
  const release = (): void => {
    for (const disposer of disposers.splice(0).reverse()) {
      try {
        const result = disposer();
        if (
          result !== null
          && result !== undefined
          && typeof (result as PromiseLike<unknown>).then === 'function'
        ) {
          void Promise.resolve(result).catch((error: unknown) => {
            record('remoteAccess/dispose', error);
          });
        }
      } catch (error) {
        record('remoteAccess/dispose', error);
      }
    }
    const pending = iterator;
    iterator = undefined;
    try {
      pending?.return?.();
    } catch (error) {
      record('remoteAccess/dispose', error);
    }
  };
  const result = callback();
  if (typeof result === 'function') {
    disposers.push(result as () => unknown);
  } else if (
    result !== null
    && result !== undefined
    && typeof (result as { [Symbol.iterator]?: unknown })[Symbol.iterator] === 'function'
  ) {
    iterator = (result as Iterable<unknown>)[Symbol.iterator]();
    try {
      for (;;) {
        const step = iterator.next();
        if (step.done === true) {
          iterator = undefined;
          break;
        }
        if (typeof step.value === 'function') disposers.push(step.value as () => unknown);
      }
    } catch (error) {
      release();
      throw error;
    }
  }
  return () => {
    if (disposed) return;
    disposed = true;
    release();
  };
}
/* END aw-access-effect */

// AW has no Host workspace registry for renaming/deleting/reordering rows,
// so those workspace actions are denied up front; the UI then hides the
// rename/delete menus and drag handles instead of invoking methods that can
// only reject. Session archive/unarchive/create, archive-all, pin and rename
// remain allowed.
const UNSUPPORTED_REMOTE_ACTIONS: ReadonlySet<string> = new Set([
  'workspace/rename',
  'workspace/delete',
  'workspace/insertBefore',
  'workspace/insertSessionBefore',
]);

function isRemoteActionAllowed(action: string | undefined): boolean {
  return action === undefined || !UNSUPPORTED_REMOTE_ACTIONS.has(action);
}

function createRemoteAccess(ctx?: PluginContext) {
  const trueSnapshot = {
    getSnapshot: () => true,
    subscribe: () => noopDisposer(),
  };
  const falseSnapshot = {
    getSnapshot: () => false,
    subscribe: () => noopDisposer(),
  };
  const accessSnapshot = trueSnapshot;
  const whenAllowed = (label: string, callback: () => unknown): (() => void) => {
    let dispose: (() => void) | undefined;
    if (typeof ctx?.effect === 'function') {
      // Cordis 4.2's effect runner natively consumes functions, iterables
      // (including generator functions' iterators) and async iterables,
      // collects every yielded disposer and releases them in reverse order
      // when the returned disposer runs or the plugin fiber unloads. Wrap
      // void-returning callbacks so an effect that installs nothing is valid.
      const effect = (ctx.effect as (body: () => unknown, label?: string) => unknown)(
        () => {
          const result = callback();
          return result === undefined || result === null ? noopDisposer() : result;
        },
        label,
      );
      if (typeof effect === 'function') {
        dispose = () => {
          try {
            const result = (effect as () => unknown)();
            if (
              result !== null
              && result !== undefined
              && typeof (result as PromiseLike<unknown>).then === 'function'
            ) {
              void Promise.resolve(result).catch((error: unknown) => {
                record(`${label}/dispose`, error);
              });
            }
          } catch (error) {
            record(`${label}/dispose`, error);
          }
        };
      }
    } else {
      dispose = installAccessEffect(callback);
    }
    let released = false;
    return () => {
      if (released) return;
      released = true;
      dispose?.();
    };
  };
  return {
    accessSnapshot,
    service: {
      source: (kind?: string, _id?: string, action?: string) => {
        void kind;
        return isRemoteActionAllowed(action) ? trueSnapshot : falseSnapshot;
      },
      whenAccess: (action: string, callback: () => unknown) => {
        if (!isRemoteActionAllowed(action)) return noopDisposer();
        return whenAllowed(`remoteAccess.whenAccess(${JSON.stringify(action)})`, callback);
      },
      whenResourceAccess: (kind: string, id: string, action: string, callback: () => unknown) => {
        if (!isRemoteActionAllowed(action)) return noopDisposer();
        return whenAllowed(
          `remoteAccess.whenResourceAccess(${JSON.stringify(kind)}, ${JSON.stringify(id)}, ${JSON.stringify(action)})`,
          callback,
        );
      },
      register: noopDisposer(),
      links: createSnapshotStore<unknown[]>([]),
    },
  };
}

// Workspace paths from the latest session projection; the empty-state starter
// uses the first one as the new session cwd.
let knownWorkspacePaths: string[] = []

function createWorkspaces(sessionsService: AwSessionsService, client: ReturnType<typeof createAwClient>) {
  // AW has no Host workspace registry; the browser keeps pins for this page
  // session only (a reload forgets them). Pin order is most-recently-pinned
  // first, matching the Host's `pinnedSessionIds` contract used by the stock
  // workspace rows.
  let pinnedSessionIds: string[] = [];
  const list = createSnapshotStore({
    items: [] as Array<{
      workspaceId: string
      path: string
      title: string
      displayTitle: string
      createdAt: string
      updatedAt: string
      sessionIds: string[]
      view: string
    }>,
    state: 'idle',
    phase: 'pending',
    archivedSessionIds: [] as string[],
    pinnedSessionIds: [] as string[],
    error: null as { code: string; message: string } | null,
  })

  const rebuild = (): void => {
    const snapshot = sessionsService.list.getSnapshot()
    const filter = getHostFilter()
    const refs: Array<{ id: string; cwd: string; host: string }> = []
    for (const id of snapshot.ids) {
      const row = snapshot.byId[id]
      if (row === undefined) continue
      const projection = (row as { projectionValues?: Record<string, unknown> }).projectionValues ?? {}
      if (filter !== null) {
        const hostValue = typeof projection.host === 'string' ? projection.host : ''
        if (hostValue !== filter.id && hostValue !== filter.name) continue
      }
      refs.push({
        id,
        cwd: row.cwd || '(unknown)',
        host: typeof projection.host === 'string' ? projection.host : '',
      })
    }
    const items = buildWorkspaceGroups(refs)
      .map((group) => {
        // DSH's WorkspaceView uses `title`/`createdAt`; `displayTitle` stays for
        // the sidebar row fallback and older projections.
        const createdAt = new Date(
          Math.min(
            ...group.sessionIds.map(
              (id) => (sessionsService.list.getSnapshot().byId[id]?.updatedAt ?? Date.now()),
            ),
          ),
        ).toISOString()
        return {
          workspaceId: `aw:${group.path}`,
          path: group.path,
          title: group.title,
          displayTitle: group.displayTitle,
          createdAt,
          updatedAt: createdAt,
          sessionIds: group.sessionIds,
          view: 'default',
        }
      })
    knownWorkspacePaths = items.map((item) => item.path)
    list.set({
      items,
      state: 'idle',
      phase: snapshot.phase === 'ready' ? 'ready' : 'pending',
      archivedSessionIds: [],
      pinnedSessionIds: pinnedSessionIds.filter((id) => snapshot.byId[id] !== undefined),
      error: null,
    })
  }

  sessionsService.list.subscribe(rebuild)
  subscribeHostFilter(rebuild)
  rebuild()

  const publishPinned = (): void => {
    const current = list.getSnapshot()
    const snapshot = sessionsService.list.getSnapshot()
    list.set({
      ...current,
      pinnedSessionIds: pinnedSessionIds.filter((id) => snapshot.byId[id] !== undefined),
    })
  }

  // Explicit, readable failures for workspace-registry operations AW cannot
  // back with its Server. `remoteAccess.source` already denies these actions,
  // so the stock UI hides their affordances; direct callers still get an
  // Error instead of an undefined TypeError.
  const unsupported = (action: string) => async (..._args: unknown[]): Promise<never> => {
    const error = new Error(
      `AW workspaces.${action} 不可用：AW Server 不提供工作区注册表，工作区按会话目录自动分组。`,
    ) as Error & { code?: string };
    error.code = 'workspace/unsupported';
    throw error;
  }

  const archiveOne = async (sessionId: string): Promise<void> => {
    if (sessionId.startsWith('draft:')) {
      sessionsService.forgetDraft?.(sessionId);
      return;
    }
    await client.archiveSession(sessionId, true);
    sessionsService.forgetDraft?.(sessionId);
  }

  return {
    list,
    initializeDefault: async () => undefined,
    create: unsupported('create'),
    rename: unsupported('rename'),
    delete: unsupported('delete'),
    insertBefore: unsupported('insertBefore'),
    insertSessionBefore: unsupported('insertSessionBefore'),
    archiveSession: async (
      sessionId: string,
      options?: { readonly stopActivity?: boolean },
    ) => {
      if (options?.stopActivity === true) {
        const stop = (
          sessionsService as unknown as { stopSession?(id: string): Promise<void> }
        ).stopSession;
        if (typeof stop === 'function') await stop.call(sessionsService, sessionId);
      }
      await archiveOne(sessionId);
      await sessionsService.refresh();
    },
    archiveAllSessions: async (workspaceId: string): Promise<readonly string[]> => {
      const workspace = list
        .getSnapshot()
        .items.find((item) => item.workspaceId === workspaceId || item.path === workspaceId);
      if (workspace === undefined) {
        const error = new Error(`unknown workspace ${workspaceId}`) as Error & {
          code?: string;
          rpcError?: Record<string, unknown>;
        };
        error.code = 'workspace/not-found';
        error.name = 'WorkspaceArchiveError';
        error.rpcError = {
          code: 'workspace/not-found',
          message: error.message,
          details: { workspaceId },
        };
        throw error;
      }
      const snapshot = sessionsService.list.getSnapshot();
      const running = workspace.sessionIds.filter(
        (id) => snapshot.byId[id]?.running === true,
      );
      if (running.length > 0) {
        // Mirror the Host's refusal shape so the stock UI can explain that
        // running work must be stopped first and archiving nothing.
        const error = new Error(
          `workspace has ${running.length} running session(s): ${running.join(', ')}`,
        ) as Error & { name: string; rpcError?: Record<string, unknown> };
        error.name = 'WorkspaceArchiveError';
        error.rpcError = {
          code: 'workspace/sessions-active',
          message: error.message,
          details: { sessions: running },
        };
        throw error;
      }
      const archived: string[] = [];
      for (const id of workspace.sessionIds) {
        if (id.startsWith('draft:')) {
          sessionsService.forgetDraft?.(id);
          continue;
        }
        await archiveOne(id);
        archived.push(id);
      }
      await sessionsService.refresh();
      return archived;
    },
    unarchiveSession: async (sessionId: string) => {
      await client.archiveSession(sessionId, false)
      await sessionsService.refresh()
    },
    pinSession: async (sessionId: string) => {
      if (typeof sessionId !== 'string' || sessionId === '') return;
      pinnedSessionIds = [sessionId, ...pinnedSessionIds.filter((id) => id !== sessionId)];
      publishPinned();
    },
    unpinSession: async (sessionId: string) => {
      pinnedSessionIds = pinnedSessionIds.filter((id) => id !== sessionId);
      publishPinned();
    },
  }
}

function createEmptySessions(): AwSessionsService {
  const list = createSnapshotStore<SessionListState>({
    ids: [],
    byId: {},
    phase: 'ready',
    projectionsBySession: {},
  })
  const fail = (action: string) => () => {
    throw new Error(`AW sessions.${action} is unavailable because the sessions controller failed to load`)
  }
  return {
    list,
    searchResultLimit: 20,
    retain: fail('retain'),
    using: async () => fail('using')(),
    retainInfo: () => createSnapshotStore<SessionRetainInfo>({ referenceCount: 0, retainedBy: {} }),
    refresh: async () => {},
    search: async () => ({ ok: true, value: { items: [], hasMore: false } }),
    create: async () => fail('create')(),
    refreshProjections: async () => {},
    selectionFor: () => undefined,
    setSelection: async () => ({ ok: false, error: { code: 'unsupported_capability', message: 'sessions are unavailable', details: {}, isDSHRemoteError: true } }),
    binding: () => undefined,
    scope: () => undefined,
    scopeOf: () => undefined,
    sessionOf: () => undefined,
  }
}

/* ------------------------------------------------------------------ */
/* Conversation panel (conversation model + AwClient transport)       */
/* ------------------------------------------------------------------ */

const hostNames: Record<string, string> = {}

/** Ambient session-row decoration: harness badge, host, unread count. */
function createRowBadges() {
  return (props: {
    sessionId?: string
    useSessions?: (selector: (state: unknown) => unknown) => unknown
  }): unknown => {
    const snapshot = typeof props.useSessions === 'function' ? (props.useSessions((state: unknown) => state) as {
      byId?: Record<string, { running?: boolean; projectionValues?: Record<string, unknown> }>
    }) : null
    const row = props.sessionId === undefined ? undefined : snapshot?.byId?.[props.sessionId]
    const projection = row?.projectionValues ?? {}
    const running = row?.running === true
    const harness = typeof projection.harness === 'string' ? projection.harness : ''
    const hostId = typeof projection.host === 'string' ? projection.host : ''
    // The projection may carry either a host name or a host id. Keep names
    // intact; shorten only UUID-shaped ids (full names disambiguate hosts).
    const hostIsUUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(hostId)
    const host = hostNames[hostId] ?? (hostIsUUID ? hostId.slice(0, 8) : hostId)
    const unread = Number(projection.unread ?? 0)
    if (harness === '' && host === '' && !(unread > 0)) return null
    const chip = (text: string, color: string): unknown =>
      createElement(
        'span',
        {
          style: {
            display: 'inline-block',
            padding: '0 4px',
            marginLeft: '4px',
            borderRadius: '4px',
            background: color,
            color: '#0b0b0e',
            fontSize: '9px',
            lineHeight: '14px',
            verticalAlign: 'middle',
          },
        },
        text,
      )
    return createElement('span', { style: { display: 'inline-flex', alignItems: 'center', marginLeft: '4px' } }, [
      running
        ? createElement('span', {
            style: {
              width: '6px',
              height: '6px',
              borderRadius: '3px',
              marginLeft: '4px',
              display: 'inline-block',
              background: '#7ee787',
            },
            title: 'running',
            'aria-label': 'running',
          })
        : null,
      harness === '' ? null : chip(HARNESS_LABELS[harness] ?? harness, 'rgba(158,203,255,0.75)'),
      host === ''
        ? null
        : createElement(
            'span',
            { style: { fontSize: '9px', opacity: 0.55, marginLeft: '4px' }, title: host },
            host,
          ),
      unread > 0
        ? createElement(
            'span',
            {
              style: { fontSize: '12px', lineHeight: '12px', color: '#4da3ff', marginLeft: '4px' },
              title: t(`${unread} 条未读`, `${unread} unread`),
            },
            '•',
          )
        : null,
    ] as never)
  }
}

const BRAND_VERSION = '0.1.1'

/** Create-capable Host/Harness targets offered by the stock hero composer. */
/** Harnesses whose sessions are already reachable by a native adapter. */
type HarnessWithIdentity = {
  kind: string
  displayName?: string
  capabilities?: string[]
  enabled?: boolean
}
function harnessBaseName(harness: HarnessWithIdentity): string {
  return (harness.displayName || harness.kind).replace(/\s*\(ACP\)\s*$/i, '').trim().toLowerCase()
}

/**
 * The ACP adapter is a protocol wrapper around the same agent CLI (for example
 * Claude Code). When the host also exposes a native adapter for that agent and
 * it can discover/create sessions, showing both modes duplicates the same
 * sessions and confuses the Harness picker. Hide the ACP duplicate; ACP-only
 * agents (no native equivalent) stay visible.
 */
function dedupeNativeAcpHarnesses<T extends HarnessWithIdentity>(harnesses: readonly T[]): T[] {
  const native = harnesses.filter((harness) => harness.kind !== 'acp')
  return harnesses.filter((harness) => {
    if (harness.kind !== 'acp') return true
    const base = harnessBaseName(harness)
    const capabilities = harness.capabilities ?? []
    return !native.some(
      (candidate) =>
        harnessBaseName(candidate) === base &&
        (candidate.capabilities ?? []).includes('discover') &&
        (candidate.capabilities ?? []).includes('create'),
    )
  })
}

const harnessTargets = createSnapshotStore<{
  selected: string
  options: Array<{
    key: string
    hostId: string
    harnessId: string
    label: string
    hostLabel: string
    harnessLabel: string
    capabilities: string[]
    catalog?: AwHarnessCatalog
  }>
}>({ selected: '', options: [] })

/**
 * Defaults for the NEXT new session, recorded locally so a new session starts
 * with the Harness and model configuration used last time. The target is one
 * `hostId:harnessId` key; selections are stored per target because catalogs
 * differ between harnesses.
 */
interface AwNewSessionPrefs {
  readonly target?: string
  readonly selections?: Record<string, AwStoredSelection>
}
interface AwStoredSelection {
  readonly model?: string
  readonly reasoningEffort?: string
  readonly permissionMode?: string
}
const NEW_SESSION_PREFS_KEY = 'waystation.newSessionPrefs'
function readNewSessionPrefs(): AwNewSessionPrefs {
  if (typeof localStorage === 'undefined') return {}
  try {
    const raw: unknown = JSON.parse(localStorage.getItem(NEW_SESSION_PREFS_KEY) ?? '{}')
    if (raw === null || typeof raw !== 'object' || Array.isArray(raw)) return {}
    const record = raw as Record<string, unknown>
    const selections = record.selections
    const parsedSelections: Record<string, AwStoredSelection> = {}
    if (selections !== null && typeof selections === 'object' && !Array.isArray(selections)) {
      for (const [key, value] of Object.entries(selections as Record<string, unknown>)) {
        if (value === null || typeof value !== 'object' || Array.isArray(value)) continue
        const entry = value as Record<string, unknown>
        parsedSelections[key] = {
          ...(typeof entry.model === 'string' && entry.model !== '' ? { model: entry.model } : {}),
          ...(typeof entry.reasoningEffort === 'string' && entry.reasoningEffort !== ''
            ? { reasoningEffort: entry.reasoningEffort }
            : {}),
          ...(typeof entry.permissionMode === 'string' && entry.permissionMode !== ''
            ? { permissionMode: entry.permissionMode }
            : {}),
        }
      }
    }
    return {
      ...(typeof record.target === 'string' && record.target !== '' ? { target: record.target } : {}),
      selections: parsedSelections,
    }
  } catch {
    return {}
  }
}
function writeNewSessionPrefs(next: AwNewSessionPrefs): void {
  if (typeof localStorage === 'undefined') return
  try {
    localStorage.setItem(NEW_SESSION_PREFS_KEY, JSON.stringify(next))
  } catch {
    // Storage may be unavailable (private mode); defaults then stay in memory.
  }
}
/** Remember the Harness target (host + harness) chosen for the next new session. */
function rememberNewSessionTarget(target: string): void {
  if (target === '') return
  writeNewSessionPrefs({ ...readNewSessionPrefs(), target })
}
/** Saved model/effort/permission for one Harness target, or an empty object. */
function savedNewSessionSelection(target: string): AwStoredSelection {
  if (target === '') return {}
  return readNewSessionPrefs().selections?.[target] ?? {}
}
/** Remember the model configuration chosen for one Harness target. */
function rememberNewSessionSelection(target: string, selection: AwStoredSelection): void {
  if (target === '') return
  const prefs = readNewSessionPrefs()
  writeNewSessionPrefs({
    ...prefs,
    selections: { ...(prefs.selections ?? {}), [target]: { ...selection } },
  })
}

async function loadHarnessTargets(client: ReturnType<typeof createAwClient>): Promise<void> {
  try {
    const hosts = (await client.hosts?.()) ?? []
    const options: Array<{
      key: string
      hostId: string
      harnessId: string
      label: string
      hostLabel: string
      harnessLabel: string
      capabilities: string[]
      catalog?: AwHarnessCatalog
    }> = []
    for (const host of hosts) {
      if (!host.online) continue
      for (const harness of dedupeNativeAcpHarnesses(host.harnesses)) {
        if (harness.enabled === false || !harness.capabilities.includes('create')) continue
        const harnessLabel = harness.displayName || harness.kind
        options.push({
          key: `${host.id}:${harness.id}`,
          hostId: host.id,
          harnessId: harness.id,
          label: `${host.name} · ${harnessLabel}`,
          hostLabel: host.name,
          harnessLabel,
          capabilities: harness.capabilities,
          ...(harness.catalog ? { catalog: harness.catalog } : {}),
        })
      }
    }
    const current = harnessTargets.getSnapshot()
    const remembered = readNewSessionPrefs().target ?? ''
    const selected = options.some((option) => option.key === current.selected)
      ? current.selected
      : remembered !== '' && options.some((option) => option.key === remembered)
        ? remembered
        : options[0]?.key ?? ''
    harnessTargets.set({ selected, options })
    if (selected !== '') {
      const option = options.find((candidate) => candidate.key === selected)
      if (option !== undefined) {
        client.selectHost?.(option.hostId, option.harnessId)
        rememberNewSessionTarget(selected)
      }
    }
  } catch (error) {
    record('harnessTargets', error)
  }
}

async function refreshHarnessCatalogs(client: AwClient, refresh = false): Promise<void> {
  try {
    const hosts = await client.hosts({ refresh })
    const current = harnessTargets.getSnapshot()
    // Refresh the catalogs already in use without changing the draft's target
    // or removing its settings if the host momentarily goes offline.
    const options = current.options.map((option) => {
      const host = hosts.find((candidate) => candidate.id === option.hostId)
      const catalog = host?.harnesses.find((harness) => harness.id === option.harnessId)?.catalog
      return catalog === undefined || catalog === option.catalog ? option : { ...option, catalog }
    })
    if (options.some((option, index) => option !== current.options[index])) {
      harnessTargets.set({ ...current, options })
    }
  } catch {
    // A transient refresh failure should not block use of the cached catalog.
  }
}

let approvalStopButton: HTMLButtonElement | null = null
let approvalStopRetry: ReturnType<typeof setInterval> | null = null

/**
 * Approval cards take over the composer; keep an explicit Stop reachable.
 *
 * It used to float at the bottom-right corner, which covered the card's own
 * Allow button on a phone (and looked stray when the approval belonged to a
 * session that was not on screen). The control now lives only in the card's
 * top strip (the "waiting" row), right-aligned; if no card mounts there is no
 * global Stop to confuse the screen.
 */
function showApprovalStop(onStop: () => Promise<void>): void {
  if (typeof document === 'undefined') return
  hideApprovalStop()
  const button = document.createElement('button')
  button.type = 'button'
  button.dataset.awApprovalStop = 'true'
  button.textContent = t('停止运行', 'Stop run')
  Object.assign(button.style, approvalStopInlineStyle())
  button.addEventListener('click', () => {
    button.disabled = true
    button.textContent = t('停止中…', 'Stopping…')
    void (async () => {
      try {
        await onStop()
      } catch (error) {
        record('approval/stop', error)
      } finally {
        hideApprovalStop()
      }
    })()
  })
  approvalStopButton = button
  let attempts = 0
  const tryAttach = (): boolean => {
    const root = document.querySelector('[data-approval-key]')
    const strip = root?.firstElementChild?.firstElementChild
    if (!(strip instanceof HTMLElement)) return false
    Object.assign(button.style, approvalStopInlineStyle())
    if (button.parentElement !== strip) strip.appendChild(button)
    if (approvalStopRetry !== null) {
      clearInterval(approvalStopRetry)
      approvalStopRetry = null
    }
    return true
  }
  if (!tryAttach()) {
    // The stock card mounts after the approval listener resolves; retry for a
    // few seconds. A card that never mounts belongs to another session, so
    // leave the current screen alone.
    approvalStopRetry = setInterval(() => {
      attempts += 1
      if (tryAttach()) return
      if (attempts >= 30) hideApprovalStop()
    }, 100)
  }
}

function approvalStopInlineStyle(): Record<string, string> {
  return {
    position: 'static',
    marginLeft: 'auto',
    flex: 'none',
    height: '22px',
    padding: '0 8px',
    borderRadius: '999px',
    border: '1px solid rgba(192,57,43,.28)',
    background: 'transparent',
    color: 'var(--dsw-alias-state-error-primary, #c0392b)',
    font: 'inherit',
    fontSize: '12px',
    lineHeight: '20px',
    whiteSpace: 'nowrap',
    cursor: 'pointer',
    zIndex: '1',
  }
}

function hideApprovalStop(): void {
  if (approvalStopRetry !== null) {
    clearInterval(approvalStopRetry)
    approvalStopRetry = null
  }
  approvalStopButton?.remove()
  approvalStopButton = null
}

let approvalLayoutInstalled = false

/**
 * The stock approval takeover is a desktop card: its header strip can be
 * pushed out of view (or clipped against the composer edge) when the phone
 * keyboard shrinks the viewport, and its action row can overflow a narrow
 * screen. Pin the header, keep every box shrinkable, and give the actions room
 * to wrap. Selectors use the stable data attributes, not the hashed module
 * classes.
 */
function installApprovalLayoutStyles(): void {
  if (typeof document === 'undefined' || approvalLayoutInstalled) return
  approvalLayoutInstalled = true
  if (document.getElementById('aw-approval-layout') !== null) return
  const style = document.createElement('style')
  style.id = 'aw-approval-layout'
  style.textContent = `
[data-approval-key], [data-approval-key] > div { min-width: 0; text-align: left; }
[data-approval-key] {
  width: 100%;
  box-sizing: border-box;
  max-height: calc(100vh - 120px);
  max-height: calc(100dvh - 120px);
  overflow-y: auto;
  overscroll-behavior: contain;
}
[data-approval-key] > div:first-child { width: 100%; box-sizing: border-box; }
[data-approval-key] > div:first-child > div:first-child {
  position: sticky;
  top: 0;
  z-index: 2;
  justify-content: flex-start;
  flex-wrap: wrap;
  row-gap: 2px;
}
[data-approval-key] > div:first-child > div:first-child span { min-width: 0; }
[data-approval-key] [data-approval-scroll] { overscroll-behavior: contain; }
@media (max-width: 720px) {
  [data-approval-key] { padding-inline: 8px !important; }
  [data-approval-key] > div:first-child > div:first-child { padding-inline: 12px !important; }
  [data-approval-key] [class*="actionRow"] { flex-wrap: wrap; }
}
`
  document.head.appendChild(style)
}

type SelectionView = 'main' | 'model' | 'harness'

let selectionStylesInstalled = false

function installSelectionStyles(): void {
  if (typeof document === 'undefined' || selectionStylesInstalled) return
  selectionStylesInstalled = true
  if (document.getElementById('aw-selection-styles') !== null) return
  const style = document.createElement('style')
  style.id = 'aw-selection-styles'
  style.textContent = `
.aw-picker-overlay {
  position: fixed;
  inset: 0;
  z-index: 260;
  display: flex;
  align-items: flex-end;
  justify-content: center;
  background: rgba(0, 0, 0, 0.38);
  -webkit-tap-highlight-color: transparent;
  animation: aw-picker-fade 0.16s ease-out;
}
.aw-picker {
  position: relative;
  display: flex;
  flex-direction: column;
  width: 100%;
  max-width: 100%;
  max-height: 86vh;
  max-height: min(88dvh, 760px);
  box-sizing: border-box;
  border: 1px solid var(--dsw-alias-border-l1, rgba(0, 0, 0, 0.08));
  border-bottom: 0;
  border-radius: 20px 20px 0 0;
  background: var(--dsw-alias-bg-layer-1, #fcfdff);
  color: var(--dsw-alias-label-primary, #1d1d1f);
  box-shadow: 0 -12px 40px rgba(0, 0, 0, 0.24);
  overflow: hidden;
  outline: none;
  padding-bottom: env(safe-area-inset-bottom, 0px);
  animation: aw-picker-sheet-in 0.2s cubic-bezier(0.2, 0.8, 0.2, 1);
}
.aw-picker *,
.aw-picker *::before,
.aw-picker *::after { box-sizing: border-box; }
.aw-picker-header {
  flex: none;
  display: grid;
  grid-template-columns: minmax(64px, 1fr) auto minmax(64px, 1fr);
  align-items: center;
  gap: 8px;
  min-height: 48px;
  padding: 8px 10px 6px 8px;
  border-bottom: 1px solid var(--dsw-alias-border-l1, rgba(0, 0, 0, 0.06));
}
.aw-picker-back {
  justify-self: start;
  display: inline-flex;
  align-items: center;
  gap: 2px;
  height: 36px;
  padding: 0 8px 0 2px;
  border: 0;
  border-radius: 10px;
  background: transparent;
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font: inherit;
  font-size: 14px;
  font-weight: 500;
  line-height: 20px;
  cursor: pointer;
  -webkit-tap-highlight-color: transparent;
}
.aw-picker-back:hover { background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.06)); }
.aw-picker-back:active { background: var(--dsw-alias-interactive-bg-active, rgba(38, 49, 72, 0.1)); }
.aw-picker-back:disabled { opacity: 0.45; cursor: default; }
.aw-picker-back-icon {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 20px;
  height: 20px;
}
.aw-picker-title {
  grid-column: 2;
  margin: 0;
  max-width: min(58vw, 320px);
  overflow: hidden;
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font-size: 15px;
  font-weight: 650;
  line-height: 20px;
  letter-spacing: -0.01em;
  text-align: center;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.aw-picker-body {
  display: flex;
  flex: 1 1 auto;
  flex-direction: column;
  min-height: 0;
  overflow: hidden;
}
.aw-picker-main {
  display: flex;
  flex: 1 1 auto;
  flex-direction: column;
  gap: 18px;
  min-height: 0;
  padding: 16px 16px 20px;
  overflow-y: auto;
  overscroll-behavior: contain;
  -webkit-overflow-scrolling: touch;
}
.aw-picker-section { display: flex; flex-direction: column; gap: 8px; min-width: 0; }
.aw-picker-section-label {
  padding: 0 2px;
  color: var(--dsw-alias-label-secondary, #61666b);
  font-size: 12px;
  font-weight: 600;
  line-height: 16px;
  letter-spacing: 0.02em;
}
.aw-picker-field {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  align-items: center;
  gap: 10px;
  width: 100%;
  min-height: 48px;
  padding: 11px 12px 11px 14px;
  border: 1px solid var(--dsw-alias-border-l2, rgba(0, 0, 0, 0.1));
  border-radius: 12px;
  background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.05));
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font: inherit;
  text-align: left;
  cursor: pointer;
  transition: background-color 0.12s ease, border-color 0.12s ease;
  -webkit-tap-highlight-color: transparent;
}
.aw-picker-field:hover { border-color: var(--dsw-alias-border-l3, rgba(0, 0, 0, 0.14)); }
.aw-picker-field:active { background: var(--dsw-alias-interactive-bg-active, rgba(38, 49, 72, 0.1)); }
.aw-picker-field:disabled { opacity: 0.55; cursor: default; }
.aw-picker-field-value {
  min-width: 0;
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font-size: 14px;
  font-weight: 600;
  line-height: 20px;
  overflow-wrap: anywhere;
}
.aw-picker-field-value[data-empty="true"] {
  color: var(--dsw-alias-label-tertiary, #8a8f98);
  font-weight: 500;
}
.aw-picker-field-chevron {
  display: inline-flex;
  flex: none;
  color: var(--dsw-alias-label-tertiary, #8a8f98);
}
.aw-picker-input {
  width: 100%;
  height: 44px;
  padding: 0 12px;
  border: 1px solid var(--dsw-alias-border-l3, rgba(0, 0, 0, 0.14));
  border-radius: 12px;
  background: var(--dsw-alias-bg-layer-1, #fff);
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font: inherit;
  font-size: 14px;
  outline: none;
  -webkit-appearance: none;
  appearance: none;
}
.aw-picker-input::placeholder { color: var(--dsw-alias-label-tertiary, #8a8f98); }
.aw-picker-input:focus {
  border-color: var(--dsw-alias-state-business-primary, #2f6fed);
  box-shadow: 0 0 0 3px rgba(47, 111, 237, 0.16);
}
.aw-picker-chips { display: flex; flex-wrap: wrap; gap: 8px; }
.aw-picker-chip {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-height: 36px;
  padding: 0 14px;
  border: 1px solid var(--dsw-alias-border-l2, rgba(0, 0, 0, 0.12));
  border-radius: 999px;
  background: transparent;
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font: inherit;
  font-size: 13px;
  font-weight: 500;
  line-height: 18px;
  cursor: pointer;
  transition: background-color 0.12s ease, border-color 0.12s ease, color 0.12s ease;
  -webkit-tap-highlight-color: transparent;
}
.aw-picker-chip:hover { background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.06)); }
.aw-picker-chip[aria-checked="true"] {
  border-color: var(--dsw-alias-state-business-primary, #2f6fed);
  background: var(--dsw-alias-state-business-tertiary, #e4edfd);
  color: var(--dsw-alias-state-business-primary, #2f6fed);
  font-weight: 600;
}
.aw-picker-chip:disabled { opacity: 0.5; cursor: default; }
.aw-picker-options { display: flex; flex-direction: column; gap: 8px; }
.aw-picker-radio {
  display: inline-flex;
  flex: none;
  align-items: center;
  justify-content: center;
  width: 18px;
  height: 18px;
  border: 1.5px solid var(--dsw-alias-border-l4, rgba(0, 0, 0, 0.24));
  border-radius: 50%;
  color: var(--dsw-alias-label-primary-inverted, #fff);
  transition: background-color 0.12s ease, border-color 0.12s ease;
}
[aria-checked="true"] > .aw-picker-radio {
  border-color: var(--dsw-alias-state-business-primary, #2f6fed);
  background: var(--dsw-alias-state-business-primary, #2f6fed);
}
.aw-picker-card-option {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  width: 100%;
  padding: 11px 12px;
  border: 1px solid var(--dsw-alias-border-l2, rgba(0, 0, 0, 0.1));
  border-radius: 12px;
  background: transparent;
  color: inherit;
  font: inherit;
  text-align: left;
  cursor: pointer;
  transition: background-color 0.12s ease, border-color 0.12s ease;
  -webkit-tap-highlight-color: transparent;
}
.aw-picker-card-option:hover { background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.05)); }
.aw-picker-card-option[aria-checked="true"] {
  border-color: var(--dsw-alias-state-business-primary, #2f6fed);
  background: var(--dsw-alias-state-business-tertiary, #e4edfd);
}
.aw-picker-card-option:disabled { opacity: 0.55; cursor: default; }
.aw-picker-option-body { display: flex; flex: 1 1 auto; flex-direction: column; gap: 2px; min-width: 0; }
.aw-picker-option-label {
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font-size: 13px;
  font-weight: 600;
  line-height: 18px;
  overflow-wrap: anywhere;
}
.aw-picker-option-desc {
  color: var(--dsw-alias-label-secondary, #61666b);
  font-size: 12px;
  line-height: 17px;
  overflow-wrap: anywhere;
}
.aw-picker-inline-empty {
  padding: 2px 2px 0;
  color: var(--dsw-alias-label-tertiary, #8a8f98);
  font-size: 12px;
  line-height: 18px;
}
.aw-picker-pane {
  display: flex;
  flex: 1 1 auto;
  flex-direction: column;
  min-height: 0;
}
.aw-picker-searchbar { flex: none; padding: 10px 16px 6px; }
.aw-picker-search { position: relative; display: flex; align-items: center; }
.aw-picker-search-icon {
  position: absolute;
  left: 11px;
  display: inline-flex;
  color: var(--dsw-alias-label-tertiary, #8a8f98);
  pointer-events: none;
}
.aw-picker-search-input {
  width: 100%;
  height: 40px;
  padding: 0 38px 0 34px;
  border: 1px solid transparent;
  border-radius: 10px;
  background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.06));
  color: var(--dsw-alias-label-primary, #1d1d1f);
  font: inherit;
  font-size: 14px;
  outline: none;
  -webkit-appearance: none;
  appearance: none;
}
.aw-picker-search-input::placeholder { color: var(--dsw-alias-label-tertiary, #8a8f98); }
.aw-picker-search-input:focus {
  border-color: var(--dsw-alias-state-business-primary, #2f6fed);
  background: var(--dsw-alias-bg-layer-1, #fff);
  box-shadow: 0 0 0 3px rgba(47, 111, 237, 0.16);
}
.aw-picker-search-clear {
  position: absolute;
  right: 5px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 30px;
  height: 30px;
  border: 0;
  border-radius: 50%;
  background: transparent;
  color: var(--dsw-alias-label-secondary, #61666b);
  cursor: pointer;
}
.aw-picker-search-clear:hover { background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.08)); }
.aw-picker-list {
  flex: 1 1 auto;
  min-height: 0;
  padding: 0 8px 10px;
  overflow-y: auto;
  overscroll-behavior: contain;
  -webkit-overflow-scrolling: touch;
}
.aw-picker-list[data-empty="true"] { display: flex; align-items: flex-start; justify-content: center; }
.aw-picker-group + .aw-picker-group { margin-top: 2px; }
.aw-picker-group-title {
  position: sticky;
  top: 0;
  z-index: 1;
  margin: 0;
  padding: 9px 10px 5px;
  background: var(--dsw-alias-bg-layer-1, #fcfdff);
  color: var(--dsw-alias-label-secondary, #61666b);
  font-size: 11px;
  font-weight: 650;
  line-height: 15px;
  letter-spacing: 0.03em;
}
.aw-picker-option {
  display: flex;
  align-items: flex-start;
  gap: 10px;
  width: 100%;
  min-height: 48px;
  padding: 12px 10px;
  border: 0;
  border-radius: 10px;
  background: transparent;
  color: inherit;
  font: inherit;
  text-align: left;
  cursor: pointer;
  transition: background-color 0.12s ease;
  -webkit-tap-highlight-color: transparent;
}
.aw-picker-option:hover { background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.06)); }
.aw-picker-option:active { background: var(--dsw-alias-interactive-bg-active, rgba(38, 49, 72, 0.1)); }
.aw-picker-option[aria-checked="true"] { background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.06)); }
.aw-picker-option .aw-picker-option-label { font-weight: 500; }
.aw-picker-option[aria-checked="true"] .aw-picker-option-label {
  color: var(--dsw-alias-state-business-primary, #2f6fed);
  font-weight: 650;
}
.aw-picker-empty {
  padding: 30px 16px;
  color: var(--dsw-alias-label-tertiary, #8a8f98);
  font-size: 13px;
  line-height: 20px;
  text-align: center;
}
.aw-picker-error {
  flex: none;
  margin: 0 16px 10px;
  padding: 9px 12px;
  border-radius: 10px;
  background: var(--dsw-alias-interactive-bg-hover-danger, rgba(236, 19, 19, 0.06));
  color: var(--dsw-alias-state-error-primary, #d33);
  font-size: 12px;
  line-height: 17px;
  overflow-wrap: anywhere;
}
.aw-picker-footer {
  flex: none;
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 10px 16px 12px;
  border-top: 1px solid var(--dsw-alias-border-l1, rgba(0, 0, 0, 0.06));
  background: var(--dsw-alias-bg-layer-1, #fcfdff);
}
.aw-picker-button {
  display: inline-flex;
  flex: 1 1 0;
  align-items: center;
  justify-content: center;
  height: 42px;
  border: 0;
  border-radius: 999px;
  font: inherit;
  font-size: 14px;
  font-weight: 600;
  line-height: 20px;
  cursor: pointer;
  transition: background-color 0.12s ease, opacity 0.12s ease;
  -webkit-tap-highlight-color: transparent;
}
.aw-picker-button--ghost {
  background: var(--dsw-alias-interactive-bg-hover, rgba(38, 49, 72, 0.06));
  color: var(--dsw-alias-label-primary, #1d1d1f);
}
.aw-picker-button--ghost:hover { background: var(--dsw-alias-interactive-bg-active, rgba(38, 49, 72, 0.1)); }
.aw-picker-button--primary {
  background: var(--dsw-alias-state-business-primary, #2f6fed);
  color: var(--dsw-alias-label-primary-inverted, #fff);
}
.aw-picker-button--primary:hover { filter: brightness(1.04); }
.aw-picker-button:disabled { opacity: 0.5; cursor: default; filter: none; }
.aw-picker button:focus-visible,
.aw-picker input:focus-visible {
  outline: 2px solid var(--dsw-alias-state-business-primary, #2f6fed);
  outline-offset: 2px;
}
.aw-picker-input:focus-visible,
.aw-picker-search-input:focus-visible { outline: none; }
@media (min-width: 641px) {
  .aw-picker-overlay { align-items: center; padding: 24px; }
  .aw-picker {
    width: min(440px, 100%);
    max-height: min(86dvh, 720px);
    padding-bottom: 0;
    border-bottom: 1px solid var(--dsw-alias-border-l1, rgba(0, 0, 0, 0.08));
    border-radius: 18px;
    box-shadow: 0 24px 70px rgba(0, 0, 0, 0.28);
    animation: aw-picker-dialog-in 0.18s ease-out;
  }
  .aw-picker-title { max-width: 280px; }
}
@media (pointer: coarse) {
  .aw-picker-input,
  .aw-picker-search-input { font-size: 16px; }
}
@media (prefers-reduced-motion: reduce) {
  .aw-picker-overlay,
  .aw-picker { animation: none; }
  .aw-picker button,
  .aw-picker .aw-picker-field { transition: none; }
}
@keyframes aw-picker-fade { from { opacity: 0; } to { opacity: 1; } }
@keyframes aw-picker-sheet-in { from { opacity: 0.5; transform: translateY(24px); } to { opacity: 1; transform: translateY(0); } }
@keyframes aw-picker-dialog-in { from { opacity: 0; transform: translateY(8px) scale(0.985); } to { opacity: 1; transform: translateY(0) scale(1); } }
`
  document.head.appendChild(style)
}

function selectionIcon(path: string, size = 18): ReactNode {
  return createElement(
    'svg',
    {
      width: size,
      height: size,
      viewBox: '0 0 24 24',
      fill: 'none',
      stroke: 'currentColor',
      strokeWidth: 1.8,
      strokeLinecap: 'round',
      strokeLinejoin: 'round',
      'aria-hidden': 'true',
    },
    createElement('path', { d: path }),
  )
}

function createHarnessPicker(
  client: ReturnType<typeof createAwClient>,
  sessionsService: AwSessionsService,
) {
  const pillStyle = {
    display: 'inline-flex',
    alignItems: 'center',
    gap: '4px',
    height: '28px',
    minWidth: '0',
    padding: '0 8px',
    borderRadius: '999px',
    background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))',
    color: 'var(--dsw-alias-label-secondary, #61666b)',
    fontSize: '12px',
    whiteSpace: 'nowrap',
    overflow: 'hidden',
  } as const
  const labelStyle = { minWidth: '0', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } as const
  return function HarnessPicker(props?: { sessionId?: string }): unknown {
    const state = useSyncExternalStore(harnessTargets.subscribe, harnessTargets.getSnapshot)
    const routeSession = useSyncExternalStore(subscribeActiveSession, getActiveSession)
    const sessionId =
      props !== undefined && typeof props.sessionId === 'string' && props.sessionId !== ''
        ? props.sessionId
        : routeSession
    const readSessionList = (): unknown => sessionsService.list.getSnapshot()
    const sessionList = useSyncExternalStore(
      (onChange: () => void) => sessionsService.list.subscribe(onChange),
      readSessionList,
      readSessionList,
    ) as unknown as {
      byId: Record<
        string,
        {
          blank?: boolean
          projectionValues?: Record<string, unknown>
        }
      >
    }
    const [selectionOpen, setSelectionOpen] = useState(false)
    const [selectionView, setSelectionView] = useState<SelectionView>('main')
    const [modelQuery, setModelQuery] = useState('')
    const [manualModel, setManualModel] = useState(false)
    const [pendingModel, setPendingModel] = useState('')
    const [pendingEffort, setPendingEffort] = useState('')
    const [pendingPermission, setPendingPermission] = useState('')
    const [selectionError, setSelectionError] = useState<string | null>(null)
    const [pendingApply, setPendingApply] = useState(false)
    const [selectionVersion, setSelectionVersion] = useState(0)
    const titleId = useId()
    const triggerRef = useRef<HTMLButtonElement | null>(null)
    const dialogRef = useRef<HTMLDivElement | null>(null)
    const returnFocusRef = useRef<'model' | 'manual-model' | 'harness' | null>(null)
    const wasOpenRef = useRef(false)
    const sessionIdRef = useRef(sessionId)
    const selectionOpenRef = useRef(false)
    const historyGuardRef = useRef(false)
    const suppressPopstateRef = useRef(false)
    const suppressTimerRef = useRef<number | null>(null)
    const pickerUrlRef = useRef('')
    selectionOpenRef.current = selectionOpen
    const releaseHistoryGuard = (): void => {
      if (!historyGuardRef.current || typeof window === 'undefined') return
      historyGuardRef.current = false
      suppressPopstateRef.current = true
      try {
        window.history.back()
      } catch {
        suppressPopstateRef.current = false
        return
      }
      if (suppressTimerRef.current !== null) window.clearTimeout(suppressTimerRef.current)
      suppressTimerRef.current = window.setTimeout(() => {
        suppressPopstateRef.current = false
        suppressTimerRef.current = null
      }, 1200)
    }
    const row = sessionId === null ? undefined : sessionList.byId[sessionId]
    const projection = row?.projectionValues ?? {}
    const sessionHarnessId = typeof projection.harnessId === 'string' ? projection.harnessId : ''
    const sessionHostId = typeof projection.hostId === 'string' ? projection.hostId : ''
    const sessionHarnessKind = typeof projection.harness === 'string' ? projection.harness : ''
    // A draft stops being a draft once its create_session materialised. The
    // route keeps the stable draft id, so the face's real Host target decides:
    // otherwise the new-session Harness control stays squeezed into the composer
    // of a session that is already running.
    const targetIdOf = (
      sessionsService as unknown as { sessionTargetId?: (id: string) => string | null }
    ).sessionTargetId
    const materializedTarget =
      sessionId !== null && typeof targetIdOf === 'function' ? targetIdOf.call(sessionsService, sessionId) : null
    const isDraft = sessionId !== null && sessionId.startsWith('draft:') && materializedTarget === null
    const isRealSession = sessionId !== null && !sessionId.startsWith('draft:')
    // All hooks must run before any early return: the target list arrives
    // asynchronously, and conditional hooks crashed the composer slot with
    // React's "Rendered more hooks than during the previous render".
    useEffect(() => {
      if (state.options.length === 0) void loadHarnessTargets(client)
    }, [state.options.length])
    useEffect(() => {
      if (!isDraft || sessionId === null) return
      const remembered = savedNewSessionSelection(state.selected)
      const face = sessionsService.selectionFor(sessionId)
      if (face === undefined) return
      const seed = {
        ...(remembered.model !== undefined && face.model === '' ? { model: remembered.model } : {}),
        ...(remembered.reasoningEffort !== undefined && face.reasoningEffort === ''
          ? { reasoningEffort: remembered.reasoningEffort }
          : {}),
        ...(remembered.permissionMode !== undefined && face.permissionMode === ''
          ? { permissionMode: remembered.permissionMode }
          : {}),
      }
      if (Object.keys(seed).length === 0) return
      void sessionsService.setSelection(sessionId, seed)
    }, [isDraft, sessionId, state.selected, state.options.length])
    // Closing the picker through a route change must not leave a modal covering
    // the next session.
    useEffect(() => {
      if (sessionIdRef.current === sessionId) return
      sessionIdRef.current = sessionId
      historyGuardRef.current = false
      setSelectionOpen(false)
      setSelectionView('main')
      setModelQuery('')
      setSelectionError(null)
      setPendingApply(false)
    }, [sessionId])
    // Keep Android/browser Back from leaving the app while the selection sheet
    // is open. One same-URL history entry is pushed on open; a popstate (the
    // system Back gesture) dismisses the sheet, and closing through the UI
    // removes that entry again.
    useEffect(() => {
      if (typeof window === 'undefined') return
      const onPopState = (event: PopStateEvent): void => {
        if (suppressPopstateRef.current) {
          suppressPopstateRef.current = false
          if (suppressTimerRef.current !== null) {
            window.clearTimeout(suppressTimerRef.current)
            suppressTimerRef.current = null
          }
          event.stopImmediatePropagation()
          return
        }
        if (!historyGuardRef.current) return
        const currentUrl = window.location.pathname + window.location.search + window.location.hash
        if (currentUrl !== pickerUrlRef.current) {
          historyGuardRef.current = false
          return
        }
        historyGuardRef.current = false
        if (!selectionOpenRef.current) return
        event.stopImmediatePropagation()
        setSelectionOpen(false)
        setSelectionView('main')
        setModelQuery('')
        setSelectionError(null)
        setPendingApply(false)
      }
      window.addEventListener('popstate', onPopState, true)
      return () => {
        window.removeEventListener('popstate', onPopState, true)
        if (suppressTimerRef.current !== null) {
          window.clearTimeout(suppressTimerRef.current)
          suppressTimerRef.current = null
        }
      }
    }, [])
    useEffect(() => {
      if (selectionOpen) {
        wasOpenRef.current = true
        return
      }
      if (!wasOpenRef.current) return
      wasOpenRef.current = false
      triggerRef.current?.focus({ preventScroll: true })
    }, [selectionOpen])
    useEffect(() => {
      if (!selectionOpen || typeof document === 'undefined') return
      const previous = document.body.style.overflow
      document.body.style.overflow = 'hidden'
      return () => {
        document.body.style.overflow = previous
      }
    }, [selectionOpen])
    useEffect(() => {
      if (!selectionOpen) {
        returnFocusRef.current = null
        return
      }
      const timer = window.setTimeout(() => {
        const dialog = dialogRef.current
        if (dialog === null) return
        if (selectionView === 'main' && returnFocusRef.current !== null) {
          const field = returnFocusRef.current
          returnFocusRef.current = null
          const target = dialog.querySelector<HTMLElement>(`[data-aw-picker-field="${field}"]`)
          if (target !== null) {
            target.focus()
            return
          }
        }
        dialog.focus()
      }, 0)
      return () => window.clearTimeout(timer)
    }, [selectionOpen, selectionView])
    useEffect(() => {
      if (!selectionOpen || typeof document === 'undefined') return
      const onKeyDown = (event: KeyboardEvent): void => {
        if (event.key === 'Escape') {
          event.preventDefault()
          event.stopPropagation()
          if (pendingApply) return
          if (selectionView === 'main') {
            releaseHistoryGuard()
            setSelectionOpen(false)
            setSelectionError(null)
            return
          }
          returnFocusRef.current = selectionView === 'model' ? 'model' : 'harness'
          setSelectionView('main')
          setModelQuery('')
          return
        }
        if (event.key !== 'Tab') return
        const dialog = dialogRef.current
        if (dialog === null) return
        const focusable = Array.from(
          dialog.querySelectorAll<HTMLElement>(
            'button:not([disabled]), input:not([disabled]), textarea:not([disabled]), select:not([disabled]), a[href], [tabindex]:not([tabindex="-1"])',
          ),
        ).filter((element) => element.getClientRects().length > 0)
        if (focusable.length === 0) {
          event.preventDefault()
          dialog.focus()
          return
        }
        const first = focusable[0]!
        const last = focusable[focusable.length - 1]!
        const active = document.activeElement
        if (event.shiftKey) {
          if (active === first || !dialog.contains(active) || active === dialog) {
            event.preventDefault()
            last.focus()
          }
        } else if (active === last || !dialog.contains(active)) {
          event.preventDefault()
          first.focus()
        }
      }
      document.addEventListener('keydown', onKeyDown, true)
      return () => document.removeEventListener('keydown', onKeyDown, true)
    }, [selectionOpen, selectionView, pendingApply])
    if (state.options.length === 0) return null
    if (isRealSession && (row === undefined || (row.blank !== true && sessionHarnessId === ''))) {
      return null
    }
    const isExistingSession =
      !isDraft &&
      (isRealSession
        ? row !== undefined && row.blank !== true && sessionHarnessId !== ''
        : materializedTarget !== null)
    // A real but unused Session (blank from the Host) still has to pick its
    // model before the first message, so it keeps the combined settings chip.
    const isConfigurable = isDraft || (isRealSession && row?.blank === true)
    const selectedOption = state.options.find((candidate) => candidate.key === state.selected)
    const rowOption = isExistingSession
      ? state.options.find((candidate) => candidate.harnessId === sessionHarnessId && candidate.hostId === sessionHostId)
      : undefined
    // A just-materialised draft may not have its REST row projections yet; fall
    // back to the target the user actually chose so the model pill still works.
    const activeOption = isDraft ? selectedOption : (rowOption ?? (materializedTarget !== null ? selectedOption : undefined))
    const catalog = activeOption?.catalog
    const modelField = catalog?.fields?.model
    const effortField = catalog?.fields?.reasoningEffort
    const permissionField = catalog?.fields?.permissionMode
    const permissionOptions = permissionField?.options ?? []
    const modelOptions = modelField?.options ?? []
    const modelIsText = (modelField?.type ?? '') === 'text'
    const rawProjectionCapabilities = projection.capabilities
    const projectionCapabilities = Array.isArray(rawProjectionCapabilities)
      ? (rawProjectionCapabilities as unknown[]).filter((value): value is string => typeof value === 'string')
      : rawProjectionCapabilities !== null && typeof rawProjectionCapabilities === 'object'
        ? Object.entries(rawProjectionCapabilities as Record<string, unknown>)
            .filter(([, enabled]) => enabled === true)
            .map(([name]) => name)
        : []
    const serverSelection = client.supports?.('session.selection') === true
    const selectionAvailable = isExistingSession
      ? serverSelection && projectionCapabilities.includes('selection')
      : activeOption?.capabilities.includes('selection') === true
    const faceSelection = sessionId === null ? undefined : sessionsService.selectionFor(sessionId)
    const defaults = catalog?.defaults ?? {}
    // The remembered model configuration of this Harness target seeds a fresh
    // draft, so a new session starts with the same model/effort/permissions.
    const rememberedSelection = isDraft ? savedNewSessionSelection(state.selected) : {}
    // A successful selection.update commits to the session face before the row
    // projection catches up (the REST row only refreshes on the next catalog
    // poll), so the face is the fresher value for an open session. Keep the
    // projected row as the fallback for a session the client has not opened.
    const projectedModel = isExistingSession && typeof projection.model === 'string' ? projection.model : ''
    const projectedEffort =
      isExistingSession && typeof projection.reasoningEffort === 'string' ? projection.reasoningEffort : ''
    const projectedPermission =
      isExistingSession && typeof projection.permissionMode === 'string' ? projection.permissionMode : ''
    const currentModel =
      faceSelection?.model ||
      projectedModel ||
      rememberedSelection.model ||
      (typeof defaults.model === 'string' ? defaults.model : '') ||
      modelOptions[0]?.value ||
      ''
    const currentEffort =
      faceSelection?.reasoningEffort ||
      projectedEffort ||
      rememberedSelection.reasoningEffort ||
      (typeof defaults.reasoningEffort === 'string' ? defaults.reasoningEffort : '')
    const selectedModelOption = modelOptions.find((option) => option.value === currentModel)
    const effortOptions =
      selectedModelOption?.reasoningEfforts?.map((value) => ({
        value,
        label: effortField?.options?.find((option) => option.value === value)?.label ?? value,
      })) ??
      effortField?.options ??
      []
    const currentPermission =
      faceSelection?.permissionMode ||
      projectedPermission ||
      rememberedSelection.permissionMode ||
      (typeof defaults.permissionMode === 'string' ? defaults.permissionMode : '') ||
      permissionOptions[0]?.value ||
      ''
    const modelLabel = selectedModelOption ? modelPickerLabel(selectedModelOption) : currentModel
    const effortLabel = effortOptions.find((option) => option.value === currentEffort)?.label || currentEffort
    const permissionLabel =
      permissionOptions.find((option) => option.value === currentPermission)?.label || currentPermission
    const hasSelection = Boolean(modelField !== undefined || effortField !== undefined || permissionField !== undefined)
    // Drafts may choose every catalog field (including permission-only DSH);
    // open sessions require the harness to implement selection.update.
    const showSelection = hasSelection && (isDraft || selectionAvailable)
    const selectionPrefix = modelField !== undefined || effortField !== undefined ? t('模型', 'Model') : t('权限', 'Permissions')
    void selectionVersion

    // Existing sessions cannot switch Harness; the name moves to the composer
    // dock footer so the composer row only carries the model/selection control.
    // Drafts choose the Harness inside the settings dialog (one readable chip),
    // never as a squeezed second select in the composer row.
    const harnessControl = null

    const modelEffortLabel =
      modelField !== undefined || effortField !== undefined
        ? [modelLabel, effortLabel].filter((value) => value !== '').join(' · ')
        : ''
    const selectionLabel = modelEffortLabel || permissionLabel
    const selectionDescription = [
      modelEffortLabel === '' ? '' : modelEffortLabel,
      permissionField === undefined ? '' : `${t('权限', 'Permissions')} ${permissionLabel}`,
    ].filter((value) => value !== '').join(' · ')
    const draftChipLabel = [
      activeOption?.harnessLabel ?? 'Harness',
      selectionLabel,
    ]
      .filter((value) => value !== '')
      .join(' · ')

    const closeSelection = (): void => {
      if (pendingApply) return
      releaseHistoryGuard()
      setSelectionOpen(false)
      setSelectionView('main')
      setModelQuery('')
      setSelectionError(null)
    }

    const openSelection = (): void => {
      void refreshHarnessCatalogs(client, true)
      if (typeof window !== 'undefined' && !historyGuardRef.current) {
        try {
          const previous = window.history.state
          window.history.pushState(
            {
              ...(typeof previous === 'object' && previous !== null ? (previous as Record<string, unknown>) : {}),
              awPicker: true,
            },
            '',
            window.location.href,
          )
          pickerUrlRef.current = window.location.pathname + window.location.search + window.location.hash
          historyGuardRef.current = true
        } catch {
          historyGuardRef.current = false
        }
      }
      setPendingModel(currentModel)
      setManualModel(false)
      setPendingEffort(currentEffort)
      setPendingPermission(currentPermission)
      setSelectionError(null)
      setModelQuery('')
      setSelectionView('main')
      setPendingApply(false)
      returnFocusRef.current = null
      setSelectionOpen(true)
    }

    const showSubview = (next: 'model' | 'harness'): void => {
      if (pendingApply) return
      if (next === 'model') void refreshHarnessCatalogs(client)
      setModelQuery('')
      setSelectionError(null)
      setSelectionView(next)
    }

    const goBack = (): void => {
      if (pendingApply) return
      if (selectionView === 'main') {
        closeSelection()
        return
      }
      returnFocusRef.current = selectionView === 'model' ? 'model' : 'harness'
      setModelQuery('')
      setSelectionError(null)
      setSelectionView('main')
    }

    // The pending model, not the committed one, drives the effort choices: a
    // newly picked model can advertise a different set than the old one.
    const pendingModelOption = modelOptions.find((option) => option.value === pendingModel)
    const pendingModelLabel = pendingModelOption ? modelPickerLabel(pendingModelOption) : pendingModel
    const pendingEffortOptions =
      pendingModelOption?.reasoningEfforts?.map((value) => {
        const matched = effortField?.options?.find((option) => option.value === value)
        return {
          value,
          label: matched?.label ?? value,
          description: matched?.description ?? '',
        }
      }) ??
      (effortField?.options ?? []).map((option) => ({
        value: option.value,
        label: option.label,
        description: option.description ?? '',
      }))
    const effortChoices =
      pendingEffortOptions.length === 0
        ? []
        : pendingEffortOptions.some((option) => option.value === pendingEffort)
          ? pendingEffortOptions
          : [
              ...(pendingEffort === '' ? [] : [{ value: pendingEffort, label: pendingEffort, description: '' }]),
              { value: '', label: t('默认', 'Default'), description: '' },
              ...pendingEffortOptions,
            ]

    const chooseModel = (option: AwCatalogOption): void => {
      if (pendingApply) return
      if (option.value !== pendingModel) {
        setPendingModel(option.value)
        const fallbackEffort = option.defaultReasoningEffort ?? option.reasoningEfforts?.[0] ?? ''
        setPendingEffort(fallbackEffort)
      }
      setManualModel(false)
      setSelectionError(null)
      setModelQuery('')
      returnFocusRef.current = 'model'
      setSelectionView('main')
    }

    const chooseHarness = (key: string): void => {
      if (pendingApply) return
      const option = state.options.find((candidate) => candidate.key === key)
      if (option === undefined) return
      if (key !== state.selected) {
        harnessTargets.set({ ...state, selected: key })
        rememberNewSessionTarget(key)
        client.selectHost?.(option.hostId, option.harnessId)
        const stored = savedNewSessionSelection(key)
        const nextDefaults = option.catalog?.defaults ?? {}
        const next = {
          model: stored.model ?? (typeof nextDefaults.model === 'string' ? nextDefaults.model : ''),
          reasoningEffort:
            stored.reasoningEffort ??
            (typeof nextDefaults.reasoningEffort === 'string' ? nextDefaults.reasoningEffort : ''),
          permissionMode:
            stored.permissionMode ??
            (typeof nextDefaults.permissionMode === 'string' ? nextDefaults.permissionMode : ''),
        }
        setPendingModel(next.model)
        setManualModel(false)
        setPendingEffort(next.reasoningEffort)
        setPendingPermission(next.permissionMode)
        setSelectionError(null)
        rememberNewSessionSelection(key, next)
        if (sessionId !== null) void sessionsService.setSelection(sessionId, next)
      }
      setModelQuery('')
      returnFocusRef.current = 'harness'
      setSelectionView('main')
    }

    const applySelection = async (): Promise<void> => {
      if (sessionId === null || pendingApply) return
      setPendingApply(true)
      setSelectionError(null)
      try {
        const result = await sessionsService.setSelection(sessionId, {
          model: pendingModel,
          reasoningEffort: pendingEffort,
          permissionMode: pendingPermission,
        })
        if (!result.ok) {
          setSelectionError(`${result.error.code}: ${result.error.message}`)
          return
        }
        if (isDraft && state.selected !== '') {
          rememberNewSessionSelection(state.selected, {
            model: pendingModel,
            reasoningEffort: pendingEffort,
            permissionMode: pendingPermission,
          })
        }
        setSelectionVersion((value) => value + 1)
        releaseHistoryGuard()
        setSelectionOpen(false)
        setSelectionView('main')
        setModelQuery('')
      } catch (error) {
        const message = error instanceof Error && error.message !== '' ? error.message : String(error)
        setSelectionError(message || t('应用失败，请重试。', 'Could not apply; please try again.'))
      } finally {
        setPendingApply(false)
      }
    }

    const moveListFocus = (event: { key: string; preventDefault: () => void }): void => {
      if (event.key !== 'ArrowDown' && event.key !== 'ArrowUp' && event.key !== 'Home' && event.key !== 'End') return
      const dialog = dialogRef.current
      if (dialog === null) return
      const options = Array.from(dialog.querySelectorAll<HTMLElement>('[data-aw-picker-option]')).filter(
        (element) => element.getClientRects().length > 0,
      )
      if (options.length === 0) return
      const active = document.activeElement
      let index = active instanceof HTMLElement ? options.indexOf(active) : -1
      if (index < 0) {
        const checked = options.findIndex((option) => option.getAttribute('aria-checked') === 'true')
        if (event.key === 'ArrowUp' || event.key === 'End') index = options.length - 1
        else if (event.key === 'Home') index = 0
        else index = checked >= 0 ? checked : 0
      } else if (event.key === 'ArrowDown') {
        index = (index + 1) % options.length
      } else if (event.key === 'ArrowUp') {
        index = (index - 1 + options.length) % options.length
      } else if (event.key === 'Home') {
        index = 0
      } else {
        index = options.length - 1
      }
      event.preventDefault()
      options[index]?.focus()
    }

    const handleSearchKeyDown = (event: { key: string; preventDefault: () => void }): void => {
      if (event.key !== 'ArrowDown' && event.key !== 'ArrowUp') return
      moveListFocus(event)
    }

    const mainSections: ReactNode[] = []
    if (isDraft) {
      mainSections.push(
        createElement(
          'div',
          { key: 'harness', className: 'aw-picker-section' },
          createElement('div', { className: 'aw-picker-section-label' }, 'Harness'),
          createElement(
            'button',
            {
              type: 'button',
              className: 'aw-picker-field',
              'data-aw-picker-field': 'harness',
              disabled: pendingApply,
              onClick: () => showSubview('harness'),
            },
            createElement(
              'span',
              { className: 'aw-picker-field-value', 'data-empty': activeOption?.label === undefined ? 'true' : undefined },
              activeOption?.label || t('选择 Harness', 'Choose a Harness'),
            ),
            createElement(
              'span',
              { className: 'aw-picker-field-chevron', 'aria-hidden': 'true' },
              selectionIcon('M9 18l6-6-6-6', 16),
            ),
          ),
        ),
      )
    }
    if (modelField !== undefined) {
      mainSections.push(
        createElement(
          'div',
          { key: 'model', className: 'aw-picker-section' },
          createElement('div', { className: 'aw-picker-section-label' }, t('模型', 'Model')),
          modelIsText && modelOptions.length === 0
            ? null
            : createElement(
                'button',
                {
                  type: 'button',
                  className: 'aw-picker-field',
                  'data-aw-picker-field': 'model',
                  disabled: pendingApply || modelOptions.length === 0,
                  onClick: () => showSubview('model'),
                },
                createElement(
                  'span',
                  {
                    className: 'aw-picker-field-value',
                    'data-empty': pendingModelLabel === '' ? 'true' : undefined,
                  },
                  modelOptions.length === 0
                    ? t('暂无可用模型', 'No models available')
                    : pendingModelLabel || t('选择模型', 'Choose a model'),
                ),
                createElement(
                  'span',
                  { className: 'aw-picker-field-chevron', 'aria-hidden': 'true' },
                  selectionIcon('M9 18l6-6-6-6', 16),
                ),
              ),
          modelIsText && (modelOptions.length === 0 || manualModel)
            ? createElement('input', {
                type: 'text',
                className: 'aw-picker-input',
                value: pendingModel,
                placeholder: modelField.placeholder || t('模型 ID', 'Model ID'),
                'aria-label': t('模型 ID', 'Model ID'),
                'data-aw-picker-field': 'manual-model',
                'data-aw-picker-model-input': 'true',
                autoComplete: 'off',
                spellCheck: false,
                disabled: pendingApply,
                onChange: (event: { currentTarget: { value: string } }) => {
                  setPendingModel(event.currentTarget.value)
                  setManualModel(true)
                  setSelectionError(null)
                },
              })
            : null,
        ),
      )
    }
    if (effortField !== undefined && effortChoices.length > 0) {
      const effortLabelId = `${titleId}-effort`
      mainSections.push(
        createElement(
          'div',
          { key: 'effort', className: 'aw-picker-section' },
          createElement('div', { id: effortLabelId, className: 'aw-picker-section-label' }, t('推理强度', 'Reasoning effort')),
          createElement(
            'div',
            { className: 'aw-picker-chips', role: 'radiogroup', 'aria-labelledby': effortLabelId },
            ...effortChoices.map((option) =>
              createElement(
                'button',
                {
                  key: `effort:${option.value}`,
                  type: 'button',
                  role: 'radio',
                  className: 'aw-picker-chip',
                  'aria-checked': option.value === pendingEffort,
                  'data-aw-picker-effort': option.value,
                  disabled: pendingApply,
                  title: option.description === '' ? undefined : option.description,
                  onClick: () => {
                    setPendingEffort(option.value)
                    setSelectionError(null)
                  },
                },
                option.label,
              ),
            ),
          ),
        ),
      )
    }
    if (permissionField !== undefined) {
      const permissionLabelId = `${titleId}-permission`
      mainSections.push(
        createElement(
          'div',
          { key: 'permission', className: 'aw-picker-section' },
          createElement('div', { id: permissionLabelId, className: 'aw-picker-section-label' }, t('权限', 'Permissions')),
          permissionOptions.length === 0
            ? createElement(
                'div',
                { className: 'aw-picker-inline-empty' },
                t('该 Harness 未提供可选权限', 'This Harness offers no permission choices'),
              )
            : createElement(
                'div',
                { className: 'aw-picker-options', role: 'radiogroup', 'aria-labelledby': permissionLabelId },
                ...permissionOptions.map((option) => {
                  const checked = option.value === pendingPermission
                  return createElement(
                    'button',
                    {
                      key: `permission:${option.value}`,
                      type: 'button',
                      role: 'radio',
                      className: 'aw-picker-card-option',
                      'aria-checked': checked,
                      'data-aw-picker-permission': option.value,
                      disabled: pendingApply,
                      onClick: () => {
                        setPendingPermission(option.value)
                        setSelectionError(null)
                      },
                    },
                    createElement(
                      'span',
                      { className: 'aw-picker-radio', 'aria-hidden': 'true' },
                      checked ? selectionIcon('M20 6L9 17l-5-5', 12) : null,
                    ),
                    createElement(
                      'span',
                      { className: 'aw-picker-option-body' },
                      createElement('span', { className: 'aw-picker-option-label' }, option.label),
                      option.description === undefined || option.description === ''
                        ? null
                        : createElement('span', { className: 'aw-picker-option-desc' }, option.description),
                    ),
                  )
                }),
              ),
        ),
      )
    }

    const mainBody = createElement(
      'div',
      { className: 'aw-picker-body' },
      createElement('div', { className: 'aw-picker-main' }, ...mainSections),
    )

    const modelGroups = selectionView === 'model' ? modelPickerGroups(modelOptions, modelQuery) : []
    const renderModelOption = (option: AwCatalogOption): ReactNode => {
      const checked = option.value === pendingModel
      return createElement(
        'button',
        {
          key: `model:${option.value}`,
          type: 'button',
          role: 'radio',
          className: 'aw-picker-option',
          'aria-checked': checked,
          'data-aw-picker-option': option.value,
          title: option.value,
          onClick: () => chooseModel(option),
        },
        createElement(
          'span',
          { className: 'aw-picker-radio', 'aria-hidden': 'true' },
          checked ? selectionIcon('M20 6L9 17l-5-5', 12) : null,
        ),
        createElement(
          'span',
          { className: 'aw-picker-option-body' },
          createElement('span', { className: 'aw-picker-option-label' }, modelPickerLabel(option)),
          option.description === undefined || option.description === ''
            ? null
            : createElement('span', { className: 'aw-picker-option-desc' }, option.description),
        ),
      )
    }
    const modelSearch = modelOptions.length > 0
      ? createElement(
          'div',
          { className: 'aw-picker-searchbar' },
          createElement(
            'div',
            { className: 'aw-picker-search' },
            createElement(
              'span',
              { className: 'aw-picker-search-icon', 'aria-hidden': 'true' },
              selectionIcon('M11 19a8 8 0 1 0 0-16 8 8 0 0 0 0 16zM21 21l-4.35-4.35', 16),
            ),
            createElement('input', {
              type: 'text',
              className: 'aw-picker-search-input',
              value: modelQuery,
              placeholder: t('搜索模型', 'Search models'),
              'aria-label': t('搜索模型', 'Search models'),
              'data-aw-picker-search': 'true',
              autoComplete: 'off',
              spellCheck: false,
              enterKeyHint: 'search',
              onKeyDown: handleSearchKeyDown,
              onChange: (event: { currentTarget: { value: string } }) => setModelQuery(event.currentTarget.value),
            }),
            modelQuery === ''
              ? null
              : createElement(
                  'button',
                  {
                    type: 'button',
                    className: 'aw-picker-search-clear',
                    'aria-label': t('清除搜索', 'Clear search'),
                    onClick: () => {
                      setModelQuery('')
                      dialogRef.current?.querySelector<HTMLInputElement>('[data-aw-picker-search]')?.focus()
                    },
                  },
                  selectionIcon('M18 6L6 18M6 6l12 12', 14),
                ),
          ),
        )
      : null
    const modelList =
      modelGroups.length === 0
        ? createElement(
            'div',
            { className: 'aw-picker-list', 'data-empty': 'true' },
            createElement(
              'div',
              { className: 'aw-picker-empty' },
              modelOptions.length === 0
                ? t('暂无可用模型', 'No models available')
                : t('没有匹配的模型', 'No matching models'),
            ),
          )
        : createElement(
            'div',
            {
              className: 'aw-picker-list',
              role: 'radiogroup',
              'aria-label': t('模型', 'Model'),
              onKeyDown: moveListFocus,
            },
            ...modelGroups.map((group, index) => {
              const groupId = `${titleId}-model-group-${index}`
              return createElement(
                'div',
                {
                  key: `model-group:${group.title}`,
                  className: 'aw-picker-group',
                  ...(group.title === '' ? {} : { role: 'group', 'aria-labelledby': groupId }),
                },
                group.title === ''
                  ? null
                  : createElement('div', { id: groupId, className: 'aw-picker-group-title' }, group.title),
                ...group.options.map(renderModelOption),
              )
            }),
          )
    const modelPane = createElement('div', { className: 'aw-picker-pane' }, modelSearch, modelList)

    const harnessGroups: Array<{ title: string; options: Array<(typeof state.options)[number]> }> = []
    for (const option of state.options) {
      const title = option.hostLabel || t('主机', 'Host')
      const lastGroup = harnessGroups[harnessGroups.length - 1]
      if (lastGroup !== undefined && lastGroup.title === title) lastGroup.options.push(option)
      else harnessGroups.push({ title, options: [option] })
    }
    const harnessList = createElement(
      'div',
      {
        className: 'aw-picker-list',
        role: 'radiogroup',
        'aria-label': 'Harness',
        onKeyDown: moveListFocus,
      },
      ...harnessGroups.map((group, index) => {
        const groupId = `${titleId}-harness-group-${index}`
        return createElement(
          'div',
          {
            key: `harness-group:${group.title}:${index}`,
            className: 'aw-picker-group',
            role: 'group',
            'aria-labelledby': groupId,
          },
          createElement('div', { id: groupId, className: 'aw-picker-group-title' }, group.title),
          ...group.options.map((option) => {
            const checked = option.key === state.selected
            return createElement(
              'button',
              {
                key: `harness:${option.key}`,
                type: 'button',
                role: 'radio',
                className: 'aw-picker-option',
                'aria-checked': checked,
                'data-aw-picker-option': option.key,
                onClick: () => chooseHarness(option.key),
              },
              createElement(
                'span',
                { className: 'aw-picker-radio', 'aria-hidden': 'true' },
                checked ? selectionIcon('M20 6L9 17l-5-5', 12) : null,
              ),
              createElement(
                'span',
                { className: 'aw-picker-option-body' },
                createElement('span', { className: 'aw-picker-option-label' }, option.harnessLabel || option.label),
              ),
            )
          }),
        )
      }),
    )

    const dialogTitle =
      selectionView === 'harness'
        ? t('选择 Harness', 'Choose a Harness')
        : selectionView === 'model'
          ? t('选择模型', 'Choose a model')
          : isDraft
            ? t('Harness 与模型选项', 'Harness & model options')
            : t('模型与选项', 'Model & options')

    const header = createElement(
      'div',
      { className: 'aw-picker-header' },
      createElement(
        'button',
        {
          type: 'button',
          className: 'aw-picker-back',
          'data-aw-picker-back': selectionView,
          disabled: pendingApply,
          onClick: goBack,
        },
        createElement(
          'span',
          { className: 'aw-picker-back-icon', 'aria-hidden': 'true' },
          selectionIcon('M15 18l-6-6 6-6', 20),
        ),
        createElement('span', {}, t('返回', 'Back')),
      ),
      createElement('h2', { id: titleId, className: 'aw-picker-title' }, dialogTitle),
    )

    const body =
      selectionView === 'model'
        ? createElement('div', { className: 'aw-picker-body' }, modelPane)
        : selectionView === 'harness'
          ? createElement('div', { className: 'aw-picker-body' }, harnessList)
          : mainBody

    const errorBanner =
      selectionError === null || selectionView !== 'main'
        ? null
        : createElement('div', { role: 'alert', className: 'aw-picker-error' }, selectionError)

    const footer =
      selectionView === 'main'
        ? createElement(
            'div',
            { className: 'aw-picker-footer' },
            createElement(
              'button',
              {
                type: 'button',
                className: 'aw-picker-button aw-picker-button--ghost',
                'data-aw-picker-cancel': 'true',
                disabled: pendingApply,
                onClick: closeSelection,
              },
              t('取消', 'Cancel'),
            ),
            createElement(
              'button',
              {
                type: 'button',
                className: 'aw-picker-button aw-picker-button--primary',
                'data-aw-picker-apply': 'true',
                disabled: pendingApply,
                onClick: () => {
                  void applySelection()
                },
              },
              pendingApply ? t('应用中…', 'Applying…') : t('应用', 'Apply'),
            ),
          )
        : selectionView === 'model' && modelIsText
          ? createElement(
              'div',
              { className: 'aw-picker-footer' },
              createElement(
                'button',
                {
                  type: 'button',
                  className: 'aw-picker-button aw-picker-button--ghost',
                  'data-aw-picker-manual-model': 'true',
                  onClick: () => {
                    setManualModel(true)
                    setModelQuery('')
                    returnFocusRef.current = 'manual-model'
                    setSelectionView('main')
                  },
                },
                t('手动输入模型 ID', 'Enter model ID manually'),
              ),
            )
          : null

    const selectionOverlay =
      !selectionOpen || typeof document === 'undefined'
        ? null
        : createPortal(
            createElement(
              'div',
              {
                className: 'aw-picker-overlay',
                'data-aw-selection-overlay': 'true',
                onClick: (event: { target: EventTarget; currentTarget: EventTarget }) => {
                  if (event.target === event.currentTarget) closeSelection()
                },
              },
              createElement(
                'div',
                {
                  ref: dialogRef,
                  role: 'dialog',
                  'aria-modal': 'true',
                  'aria-labelledby': titleId,
                  'aria-busy': pendingApply ? 'true' : undefined,
                  'data-aw-selection-dialog': 'true',
                  'data-aw-selection-view': selectionView,
                  tabIndex: -1,
                  className: 'aw-picker',
                  onClick: (event: { stopPropagation: () => void }) => event.stopPropagation(),
                },
                header,
                body,
                errorBanner,
                footer,
              ),
            ),
            document.body,
          )

    const selectionControl = isConfigurable
      ? // A new session shows ONE chip: the remembered Harness and model
        // configuration. Tapping it opens the dialog, which also switches the
        // Harness and records the choice for the next new session.
        createElement(
          'button',
          {
            ref: triggerRef,
            type: 'button',
            'aria-label': 'Harness and model options',
            'aria-haspopup': 'dialog',
            'aria-expanded': selectionOpen,
            'data-aw-selection': 'draft',
            title: `${draftChipLabel} · ${t('（点击选择 Harness、模型、推理强度与权限）', ' (choose harness, model, effort and permissions)')}`,
            onClick: () => {
              if (selectionOpen) {
                closeSelection()
                return
              }
              openSelection()
            },
            style: {
              ...pillStyle,
              maxWidth: 'min(72vw, 340px)',
              minWidth: 0,
              flex: '0 1 auto',
              border: '0',
              cursor: 'pointer',
              fontFamily: 'inherit',
              fontSize: '12px',
              lineHeight: '20px',
              padding: '0 6px 0 8px',
            },
          },
          createElement('span', { style: { ...labelStyle, fontWeight: 600 } }, draftChipLabel),
          createElement(
            'span',
            {
              'aria-hidden': 'true',
              style: { display: 'inline-flex', alignItems: 'center', flex: 'none', opacity: 0.6, marginLeft: '1px' },
            },
            selectionIcon('M6 9l6 6 6-6', 12),
          ),
        )
      : !hasSelection
        ? null
        : showSelection
          ? createElement(
              'button',
              {
                ref: triggerRef,
                type: 'button',
                'aria-label': 'Model and options',
                'aria-haspopup': 'dialog',
                'aria-expanded': selectionOpen,
                'data-aw-selection': 'true',
                title: `${selectionDescription || t('默认', 'Default')}${t('（点击选择模型、推理强度与权限）', ' (choose model, effort and permissions)')}`,
                onClick: () => {
                  if (selectionOpen) {
                    closeSelection()
                    return
                  }
                  openSelection()
                },
                style: {
                  ...pillStyle,
                  maxWidth: 'min(62vw, 300px)',
                  minWidth: 0,
                  flex: '0 1 auto',
                  border: '0',
                  cursor: 'pointer',
                  fontFamily: 'inherit',
                  fontSize: '12px',
                  lineHeight: '20px',
                  padding: '0 6px',
                },
              },
              createElement('span', { style: { opacity: 0.7, flex: 'none' } }, selectionPrefix),
              createElement('span', { style: { ...labelStyle, fontWeight: 600 } }, selectionLabel || t('默认', 'Default')),
              createElement(
                'span',
                {
                  'aria-hidden': 'true',
                  style: { display: 'inline-flex', alignItems: 'center', flex: 'none', opacity: 0.6, marginLeft: '1px' },
                },
                selectionIcon('M6 9l6 6 6-6', 12),
              ),
            )
          : createElement(
              'span',
              {
                title: `${selectionDescription || t('默认', 'Default')}${t('（该 Harness 不支持在线切换）', ' (this Harness does not support online selection)')}`,
                style: { ...pillStyle, maxWidth: 'min(62vw, 300px)', minWidth: 0, flex: '0 1 auto', padding: '0 6px', opacity: 0.75 },
              },
              createElement('span', { style: { opacity: 0.7, flex: 'none' } }, selectionPrefix),
              createElement('span', { style: labelStyle }, selectionLabel || t('默认', 'Default')),
            )

    return createElement(
      'span',
      { style: { display: 'inline-flex', alignItems: 'center', gap: '6px', minWidth: '0', position: 'relative' } },
      harnessControl,
      selectionControl,
      selectionOverlay,
    )
  }
}

/** Read-only Harness name for the composer dock footer (turn/step row). */
function createHarnessFooter(
  sessionsService: AwSessionsService,
) {
  return function HarnessFooter(props?: { sessionId?: string }): unknown {
    const state = useSyncExternalStore(harnessTargets.subscribe, harnessTargets.getSnapshot)
    const routeSession = useSyncExternalStore(subscribeActiveSession, getActiveSession)
    const sessionId =
      props !== undefined && typeof props.sessionId === 'string' && props.sessionId !== ''
        ? props.sessionId
        : routeSession
    const readSessionList = (): unknown => sessionsService.list.getSnapshot()
    const sessionList = useSyncExternalStore(
      (onChange: () => void) => sessionsService.list.subscribe(onChange),
      readSessionList,
      readSessionList,
    ) as unknown as {
      byId: Record<string, { blank?: boolean; projectionValues?: Record<string, unknown> }>
    }
    if (sessionId === null || sessionId === undefined) return null
    // A draft keeps its stable id after create_session materialised; the footer
    // still has to show the Harness of the now-real session (old sessions do).
    const targetIdOf = (
      sessionsService as unknown as { sessionTargetId?: (id: string) => string | null }
    ).sessionTargetId
    const isDraftId = sessionId.startsWith('draft:')
    const materializedTarget =
      isDraftId && typeof targetIdOf === 'function' ? targetIdOf.call(sessionsService, sessionId) : null
    if (isDraftId && materializedTarget === null) return null
    const row = sessionList.byId[materializedTarget ?? sessionId] ?? (isDraftId ? sessionList.byId[sessionId] : undefined)
    if (row !== undefined && row.blank === true) return null
    const projection = row?.projectionValues ?? {}
    const harnessId = typeof projection.harnessId === 'string' ? projection.harnessId : ''
    const hostId = typeof projection.hostId === 'string' ? projection.hostId : ''
    const harnessKind = typeof projection.harness === 'string' ? projection.harness : ''
    const selectedOption = state.options.find((candidate) => candidate.key === state.selected)
    const option =
      state.options.find((candidate) => candidate.harnessId === harnessId && candidate.hostId === hostId) ??
      (materializedTarget !== null ? selectedOption : undefined)
    const label =
      option?.harnessLabel ??
      (harnessKind === 'acp' ? 'Claude ACP' : (HARNESS_LABELS[harnessKind] ?? harnessKind))
    if (label === '') return null
    return createElement(
      'span',
      {
        'data-aw-harness-footer': harnessId !== '' ? harnessId : harnessKind,
        title: `${option?.hostLabel ?? ''}${option?.hostLabel ? ' · ' : ''}${label}（本会话的 Harness）`,
        style: {
          display: 'inline-flex',
          alignItems: 'center',
          gap: '4px',
          minWidth: '0',
          maxWidth: '45vw',
          color: 'var(--dsw-alias-label-tertiary, #8a8f98)',
          fontSize: '11px',
          lineHeight: '20px',
          whiteSpace: 'nowrap',
          overflow: 'hidden',
          textOverflow: 'ellipsis',
        },
      },
      createElement('span', { style: { opacity: 0.65, flex: 'none' } }, 'Harness'),
      createElement('span', { style: { overflow: 'hidden', textOverflow: 'ellipsis' } }, label),
    )
  }
}

type HostFilter = { id: string; name: string } | null
let hostFilter: HostFilter = null
const hostFilterListeners = new Set<() => void>()

function setHostFilter(next: HostFilter): void {
  hostFilter = next
  for (const listener of hostFilterListeners) listener()
}

function subscribeHostFilter(listener: () => void): () => void {
  hostFilterListeners.add(listener)
  return () => {
    hostFilterListeners.delete(listener)
  }
}

function getHostFilter(): HostFilter {
  return hostFilter
}
const HARNESS_LABELS: Record<string, string> = {
  codex: 'Codex',
  claude: 'Claude',
  acp: 'ACP',
  dsh: 'DeepSeek',
}

/** Sidebar brand mark: our own square badge, not the vendored fish logo. */
function createBrandMark() {
  return (props: { size?: number }): unknown => {
    const size = typeof props.size === 'number' && props.size > 0 ? props.size : 24
    return createElement(
      'span',
      {
        style: {
          width: `${size}px`,
          height: `${size}px`,
          borderRadius: `${Math.max(6, Math.round(size * 0.28))}px`,
          background: '#9ecbff',
          color: '#0b0b0e',
          display: 'inline-flex',
          alignItems: 'center',
          justifyContent: 'center',
          fontSize: `${Math.round(size * 0.42)}px`,
          fontWeight: 700,
          letterSpacing: '-0.04em',
          userSelect: 'none',
        },
        title: 'Agents Waystation',
        'aria-label': 'Agents Waystation',
      },
      'AW',
    )
  }
}

/** Sidebar brand name: product name + client version, replacing "DSH Local Build". */
function createBrandName() {
  return (): unknown =>
    createElement(
      'span',
      { style: { display: 'inline-flex', alignItems: 'baseline', gap: '8px', minWidth: 0 } },
      createElement(
        'span',
        { style: { fontSize: '15px', fontWeight: 600, letterSpacing: '0.02em', whiteSpace: 'nowrap' } },
        'Agents Waystation',
      ),
      createElement('span', { style: { fontSize: '10px', opacity: 0.55, whiteSpace: 'nowrap' } }, BRAND_VERSION),
    )
}


/* ------------------------------------------------------------------ */
/* Plugin entry                                                        */
/* ------------------------------------------------------------------ */

type HostsPanelHost = {
  id: string
  name: string
  hostname?: string
  online: boolean
  platform?: string
  role?: string
  hostKind?: string
  lastSeen?: string
  metrics?: AwHostMetricsSummary
  harnesses: Array<{
    kind: string
    displayName?: string
    version?: string
    enabled: boolean
    capabilities?: string[]
    catalog?: AwHarnessCatalog
  }>
}

/* ------------------------------------------------------------------ */
/* Host resource monitoring UI                                        */
/* ------------------------------------------------------------------ */

function metricTone(pct: number | undefined): string {
  if (pct === undefined || !Number.isFinite(pct)) return 'var(--dsw-alias-label-secondary, #61666b)'
  if (pct >= 90) return 'var(--dsw-alias-state-error-primary, #d33)'
  if (pct >= 70) return 'var(--dsw-alias-state-warning-primary, #d97706)'
  return 'var(--dsw-alias-label-secondary, #61666b)'
}

function fmtBytes(value: number | undefined): string {
  if (value === undefined || !Number.isFinite(value) || value < 0) return '—'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB']
  let n = value
  let i = 0
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i += 1 }
  return `${n >= 100 ? n.toFixed(0) : n >= 10 ? n.toFixed(1) : n.toFixed(2)} ${units[i]}`
}

function fmtRate(value: number | undefined): string {
  return value === undefined ? '—' : `${fmtBytes(value)}/s`
}

function fmtPct(value: number | undefined): string {
  return value === undefined || !Number.isFinite(value) ? '—' : `${value.toFixed(value >= 10 ? 0 : 1)}%`
}

function fmtNum(value: number | undefined, digits = 2): string {
  return value === undefined || !Number.isFinite(value) ? '—' : value.toFixed(digits)
}

function fmtUptime(seconds: number | undefined): string {
  if (seconds === undefined || seconds <= 0) return '—'
  const days = Math.floor(seconds / 86400)
  const hours = Math.floor((seconds % 86400) / 3600)
  const mins = Math.floor((seconds % 3600) / 60)
  if (days > 0) return `${days}d ${hours}h`
  if (hours > 0) return `${hours}h ${mins}m`
  return `${mins}m`
}

function metricsStaleAge(summary: AwHostMetricsSummary | undefined, online: boolean): number {
  if (summary === undefined) return Number.POSITIVE_INFINITY
  return Math.max(0, Date.now() - summary.sampledAtUnixMs)
}

/** Compact two-line summary rendered under a Host row. */
function HostMetricsLine({ host }: { host: HostsPanelHost }): ReactNode {
  const summary = host.metrics
  if (summary === undefined) {
    return createElement('div', { style: { paddingLeft: '13px', fontSize: '10px', color: 'var(--dsw-alias-label-tertiary, #8a8a92)' } },
      t('监控数据等待中…', 'Waiting for metrics…'))
  }
  const cpu = summary.cpu?.usagePct
  const mem = summary.memory?.usedPct
  const worstDisk = summary.disks?.reduce((max, disk) => Math.max(max, disk.usedPct ?? 0), 0)
  const load = summary.cpu?.load1
  const net = summary.network
  const gpu = summary.accelerators?.[0]?.utilPct
  const age = metricsStaleAge(summary, host.online)
  const stale = age > Math.max(15_000, (summary.intervalMs ?? 5000) * 3)
  const hidden = typeof window !== 'undefined' && window.innerWidth < 600
  const parts: ReactNode[] = [
    createElement('span', { key: 'cpu', style: { color: metricTone(cpu) } }, `CPU ${fmtPct(cpu)}`),
    createElement('span', { key: 'mem', style: { color: metricTone(mem) } }, `MEM ${fmtPct(mem)}`),
    createElement('span', { key: 'load' }, `LOAD ${fmtNum(load)}`),
    createElement('span', { key: 'disk', style: { color: metricTone(worstDisk) } }, `DISK ${fmtPct(worstDisk)}`),
  ]
  if (!hidden) {
    parts.push(createElement('span', { key: 'net' }, `↓${fmtRate(net?.rxBps)} ↑${fmtRate(net?.txBps)}`))
    if (gpu !== undefined) parts.push(createElement('span', { key: 'gpu', style: { color: metricTone(gpu) } }, `GPU ${fmtPct(gpu)}`))
  }
  if (stale || !host.online) {
    parts.push(createElement('span', { key: 'stale', style: { opacity: 0.55 } },
      Number.isFinite(age) ? t(`· ${Math.round(age / 1000)}s 前`, `· ${Math.round(age / 1000)}s ago`) : '· stale'))
  }
  return createElement('div', {
    style: {
      display: 'flex', flexWrap: 'wrap', gap: '9px', padding: '1px 0 0 13px',
      fontSize: '10px', lineHeight: '15px', whiteSpace: 'nowrap',
      color: 'var(--dsw-alias-label-secondary, #61666b)',
    },
  }, ...parts)
}

type HostDetailTab = 'overview' | 'processes' | 'accelerators' | 'docker' | 'files' | 'info'

const hostDialogButtonStyle = {
  display: 'inline-flex', alignItems: 'center', height: '30px', padding: '0 10px',
  borderRadius: '999px', border: '0', cursor: 'pointer', font: 'inherit',
  background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.08))',
  color: 'var(--dsw-alias-label-primary, #1d1d1f)',
} as const

function HostDetailCard({ label, value, hint, tone }: { label: string; value: string; hint?: string; tone?: string }): ReactNode {
  return createElement('div', {
    style: {
      flex: '1 1 120px', minWidth: '110px', padding: '10px 12px', borderRadius: '10px',
      background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.05))',
    },
  },
  createElement('div', { style: { fontSize: '10px', opacity: 0.65, textTransform: 'uppercase', letterSpacing: '0.06em' } }, label),
  createElement('div', { style: { fontSize: '18px', fontWeight: 650, marginTop: '2px', color: tone ?? 'inherit' } }, value),
  hint === undefined ? null : createElement('div', { style: { fontSize: '10px', opacity: 0.6, marginTop: '1px' } }, hint))
}

function HostDetailsDialog({ client, host, selected, onClose, onFilter, onChanged }: {
  client: ReturnType<typeof createAwClient>
  host: HostsPanelHost
  selected: boolean
  onClose: () => void
  onFilter: () => void
  onChanged?: () => void
}): ReactNode {
  const [tab, setTab] = useState<HostDetailTab>('overview')
  const [details, setDetails] = useState<AwHostDetails | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [loading, setLoading] = useState(true)
  const [processSearch, setProcessSearch] = useState('')
  const [processSort, setProcessSort] = useState<'cpu' | 'memory' | 'pid' | 'name'>('cpu')
  const [filePath, setFilePath] = useState('')
  const [fileError, setFileError] = useState<string | null>(null)
  const [renameValue, setRenameValue] = useState(host.name)
  const [renameBusy, setRenameBusy] = useState(false)
  const [removeArmed, setRemoveArmed] = useState(false)
  const [removeBusy, setRemoveBusy] = useState(false)
  const [manageError, setManageError] = useState<string | null>(null)

  useEffect(() => {
    let alive = true
    let timer: ReturnType<typeof setInterval> | null = null
    setDetails(null)
    setError(null)
    setLoading(true)
    const load = (): void => {
      const service = client.hostDetails
      if (service === undefined) {
        if (alive) { setError(t('当前客户端不支持主机监控详情', 'This client does not support host details')); setLoading(false) }
        return
      }
      void service.call(client, host.id)
        .then((next) => { if (alive) { setDetails(next); setError(null) } })
        .catch((next: unknown) => { if (alive) setError(next instanceof Error ? next.message : String(next)) })
        .finally(() => { if (alive) setLoading(false) })
    }
    load()
    if (host.online) timer = setInterval(load, 5_000)
    return () => { alive = false; if (timer !== null) clearInterval(timer) }
  }, [client, host.id, host.online])

  const summary = details?.summary ?? host.metrics
  const staleAge = metricsStaleAge(summary, host.online)
  const stale = staleAge > Math.max(15_000, (summary?.intervalMs ?? 5000) * 3)
  const docker = details?.docker
  const accelerators = details?.accelerators ?? summary?.accelerators ?? []
  const processes = [...(details?.processes ?? [])]
    .filter((process) => {
      const needle = processSearch.trim().toLowerCase()
      if (needle === '') return true
      return [process.name, process.cmdline, process.user, String(process.pid)].some((value) => (value ?? '').toLowerCase().includes(needle))
    })
    .sort((a, b) => {
      if (processSort === 'memory') return (b.memoryRssBytes ?? 0) - (a.memoryRssBytes ?? 0)
      if (processSort === 'pid') return a.pid - b.pid
      if (processSort === 'name') return (a.name ?? '').localeCompare(b.name ?? '')
      return (b.cpuPct ?? 0) - (a.cpuPct ?? 0)
    })

  const hasNpu = accelerators.some((card) =>
    (card.type ?? '').toLowerCase() === 'npu' || /ascend|huawei/i.test(card.vendor ?? ''))
  const acceleratorTabLabel = accelerators.length === 0
    ? t('GPU / 加速器', 'GPU / Accelerators')
    : hasNpu
      ? t('GPU / NPU', 'GPU / NPU')
      : t('GPU', 'GPU')
  const tabs: Array<{ id: HostDetailTab; label: string }> = [
    { id: 'overview', label: t('概览', 'Overview') },
    { id: 'processes', label: t('进程', 'Processes') },
    { id: 'accelerators', label: acceleratorTabLabel },
    { id: 'docker', label: t('Docker', 'Docker') },
    { id: 'files', label: t('文件下载', 'Files') },
    { id: 'info', label: t('主机信息', 'Host info') },
  ]

  const overview = createElement('div', {},
    createElement('div', { style: { display: 'flex', flexWrap: 'wrap', gap: '8px', marginBottom: '10px' } },
      createElement(HostDetailCard, { label: 'CPU', value: fmtPct(summary?.cpu?.usagePct), hint: summary?.cpu?.cores === undefined ? undefined : t(`${summary.cpu.cores} 核`, `${summary.cpu.cores} cores`), ...(summary?.cpu?.usagePct === undefined ? {} : { tone: metricTone(summary.cpu.usagePct) }) }),
      createElement(HostDetailCard, { label: 'Memory', value: fmtPct(summary?.memory?.usedPct), hint: summary?.memory === undefined ? undefined : `${fmtBytes(summary.memory.usedBytes)} / ${fmtBytes(summary.memory.totalBytes)}`, ...(summary?.memory?.usedPct === undefined ? {} : { tone: metricTone(summary.memory.usedPct) }) }),
      createElement(HostDetailCard, { label: 'Load', value: `${fmtNum(summary?.cpu?.load1)} / ${fmtNum(summary?.cpu?.load5)} / ${fmtNum(summary?.cpu?.load15)}`, hint: t('1 / 5 / 15 分钟', '1 / 5 / 15 min') }),
      createElement(HostDetailCard, { label: 'Network', value: `↓${fmtRate(summary?.network?.rxBps)}`, hint: `↑${fmtRate(summary?.network?.txBps)}` }),
      createElement(HostDetailCard, { label: 'Swap', value: fmtPct(summary?.memory?.swapUsedPct), hint: summary?.memory?.swapTotalBytes === undefined ? undefined : `${fmtBytes(summary.memory.swapUsedBytes)} / ${fmtBytes(summary.memory.swapTotalBytes)}` }),
      createElement(HostDetailCard, { label: 'Uptime', value: fmtUptime(summary?.system?.uptimeSec) }),
    ),
    createElement('div', { style: { fontSize: '11px', fontWeight: 600, margin: '12px 0 4px' } }, t('磁盘', 'Disks')),
    (summary?.disks ?? []).length === 0
      ? createElement('div', { style: { fontSize: '11px', opacity: 0.6 } }, t('无磁盘数据', 'No disk data'))
      : createElement('div', { style: { display: 'flex', flexDirection: 'column', gap: '4px' } },
          ...(summary?.disks ?? []).map((disk) => createElement('div', { key: disk.mount, style: { display: 'flex', gap: '8px', alignItems: 'baseline', fontSize: '11px' } },
            createElement('span', { style: { flex: 1, minWidth: 0, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } }, disk.mount),
            createElement('span', { style: { color: metricTone(disk.usedPct) } }, fmtPct(disk.usedPct)),
            createElement('span', { style: { opacity: 0.6 } }, `${fmtBytes(disk.usedBytes)} / ${fmtBytes(disk.totalBytes)}`),
          ))),
    summary?.system === undefined ? null : createElement('div', { style: { fontSize: '11px', opacity: 0.65, marginTop: '10px' } },
      [summary.system.os, summary.system.kernel, summary.system.arch].filter(Boolean).join(' · ')),
  )

  const processRows = createElement('div', {},
    createElement('div', { style: { display: 'flex', gap: '6px', marginBottom: '8px' } },
      createElement('input', {
        value: processSearch, placeholder: t('搜索进程…', 'Search processes…'),
        onInput: (event: { currentTarget: { value: string } }) => setProcessSearch(event.currentTarget.value),
        style: { flex: 1, minWidth: 0, fontSize: '11px', padding: '6px 8px', borderRadius: '6px', border: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.12))', background: 'transparent', color: 'inherit' },
      }),
      createElement('select', {
        value: processSort,
        onChange: (event: { currentTarget: { value: string } }) => setProcessSort(event.currentTarget.value as typeof processSort),
        style: { fontSize: '11px', borderRadius: '6px', border: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.12))', background: 'transparent', color: 'inherit' },
      },
      createElement('option', { value: 'cpu' }, t('按 CPU', 'By CPU')),
      createElement('option', { value: 'memory' }, t('按内存', 'By memory')),
      createElement('option', { value: 'pid' }, t('按 PID', 'By PID')),
      createElement('option', { value: 'name' }, t('按名称', 'By name'))),
    ),
    processes.length === 0
      ? createElement('div', { style: { fontSize: '11px', opacity: 0.6 } }, loading ? t('采样中…', 'Sampling…') : t('无进程数据', 'No process data'))
      : createElement('div', { style: { maxHeight: '46vh', overflow: 'auto', fontSize: '11px' } },
          createElement('div', { style: { display: 'grid', gridTemplateColumns: '54px 58px 74px 1fr', gap: '4px', fontWeight: 600, opacity: 0.65, padding: '3px 0', position: 'sticky', top: 0, background: 'var(--dsw-alias-bg-layer-1, #fff)' } },
            createElement('span', {}, 'PID'), createElement('span', {}, 'CPU'), createElement('span', {}, 'MEM'), createElement('span', {}, t('命令', 'Command'))),
          ...processes.map((process) => createElement('div', { key: process.pid, style: { display: 'grid', gridTemplateColumns: '54px 58px 74px 1fr', gap: '4px', padding: '3px 0', borderTop: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.05))' } },
            createElement('span', {}, String(process.pid)),
            createElement('span', { style: { color: metricTone(process.cpuPct) } }, fmtPct(process.cpuPct)),
            createElement('span', {}, fmtBytes(process.memoryRssBytes)),
            createElement('span', { title: process.cmdline ?? process.name ?? '', style: { minWidth: 0, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } }, process.name ?? process.cmdline ?? '—'),
          ))),
  )

  const acceleratorsView = accelerators.length === 0
    ? createElement('div', { style: { fontSize: '11px', opacity: 0.6 } }, t('未检测到 GPU/NPU/DCU', 'No GPU/NPU/DCU detected'))
    : createElement('div', {},
        createElement('div', { style: { display: 'flex', flexWrap: 'wrap', gap: '8px' } },
          ...accelerators.map((card) => createElement('div', { key: `${card.vendor}:${String(card.index)}`, style: { flex: '1 1 220px', padding: '10px', borderRadius: '10px', background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.05))' } },
            createElement('div', { style: { display: 'flex', gap: '6px', alignItems: 'baseline' } },
              createElement('span', { style: { fontWeight: 600, fontSize: '12px' } }, card.name ?? card.vendor),
              createElement('span', { style: { fontSize: '10px', opacity: 0.6 } }, `${card.vendor} #${String(card.index ?? 0)}`)),
            createElement('div', { style: { display: 'flex', gap: '10px', fontSize: '11px', marginTop: '4px' } },
              createElement('span', { style: { color: metricTone(card.utilPct) } }, `UTIL ${fmtPct(card.utilPct)}`),
              createElement('span', {}, `MEM ${fmtPct(card.memoryPct)} ${fmtBytes(card.memoryUsedBytes)} / ${fmtBytes(card.memoryTotalBytes)}`),
              card.temperatureC === undefined ? null : createElement('span', {}, `${fmtNum(card.temperatureC, 0)}°C`),
              card.powerW === undefined ? null : createElement('span', {}, `${fmtNum(card.powerW, 0)}W`)),
          ))),
        (details?.acceleratorProcesses ?? []).length === 0 ? null : createElement('div', { style: { marginTop: '10px', fontSize: '11px' } },
          createElement('div', { style: { fontWeight: 600, marginBottom: '4px' } }, t('显存进程', 'Accelerator processes')),
          ...(details?.acceleratorProcesses ?? []).map((process, index) => createElement('div', { key: `${process.pid}:${String(index)}`, style: { display: 'flex', gap: '8px', padding: '2px 0' } },
            createElement('span', {}, String(process.pid)),
            createElement('span', { style: { flex: 1 } }, process.name ?? '—'),
            createElement('span', { style: { opacity: 0.65 } }, fmtBytes(process.memoryUsedBytes))))),
      )

  const dockerView = docker === undefined || docker.available === false
    ? createElement('div', { style: { fontSize: '11px', opacity: 0.75 } },
        createElement('div', { style: { fontWeight: 600, marginBottom: '2px' } }, t('Docker 不可用', 'Docker unavailable')),
        docker?.error === undefined || docker.error === ''
          ? t('未检测到 Docker', 'Docker not detected')
          : docker.error)
    : createElement('div', {},
        createElement('div', { style: { fontSize: '11px', fontWeight: 600, marginBottom: '4px' } },
          t(`容器 · ${String(docker.containers?.length ?? 0)}`, `Containers · ${String(docker.containers?.length ?? 0)}`)),
        ...(docker.containers ?? []).map((container) => createElement('div', { key: container.id, style: { padding: '6px 0', borderTop: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.06))', fontSize: '11px' } },
          createElement('div', { style: { display: 'flex', gap: '6px', alignItems: 'baseline' } },
            createElement('span', { style: { fontWeight: 600 } }, container.name ?? container.id.slice(0, 12)),
            createElement('span', { style: { opacity: 0.6 } }, container.image ?? ''),
            createElement('span', { style: { flex: 1 } }),
            createElement('span', { style: { opacity: 0.75 } }, container.state ?? '')),
          createElement('div', { style: { display: 'flex', gap: '10px', opacity: 0.7, marginTop: '2px' } },
            createElement('span', {}, `CPU ${fmtPct(container.cpuPct)}`),
            createElement('span', {}, `MEM ${container.memoryUsed ?? fmtPct(container.memoryPct)}`),
            container.ports === undefined || container.ports === '' ? null : createElement('span', { style: { overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } }, container.ports)))),
        createElement('div', { style: { fontSize: '11px', fontWeight: 600, margin: '10px 0 4px' } },
          t(`镜像 · ${String(docker.images?.length ?? 0)}`, `Images · ${String(docker.images?.length ?? 0)}`)),
        ...(docker.images ?? []).slice(0, 50).map((image) => createElement('div', { key: image.id, style: { display: 'flex', gap: '8px', padding: '2px 0', fontSize: '11px' } },
          createElement('span', { style: { flex: 1, minWidth: 0, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } }, `${image.repository ?? ''}${image.tag === undefined || image.tag === '<none>' ? '' : `:${image.tag}`}`),
          createElement('span', { style: { opacity: 0.65 } }, image.size ?? ''))),
      )

  const renameHost = (): void => {
    const service = client.renameHost
    if (service === undefined) {
      setManageError(t('当前客户端不支持重命名 Host', 'This client cannot rename hosts'))
      return
    }
    const value = renameValue.trim()
    if (value === '') {
      setManageError(t('请输入 Host 名称', 'Enter a host name'))
      return
    }
    setRenameBusy(true)
    setManageError(null)
    void service.call(client, host.id, value)
      .then(() => {
        onChanged?.()
        onClose()
      })
      .catch((error: unknown) => setManageError(error instanceof Error ? error.message : String(error)))
      .finally(() => setRenameBusy(false))
  }

  const removeHost = (): void => {
    if (!removeArmed) {
      setRemoveArmed(true)
      return
    }
    const service = client.deleteHost
    if (service === undefined) {
      setManageError(t('当前客户端不支持移除 Host', 'This client cannot remove hosts'))
      return
    }
    setRemoveBusy(true)
    setManageError(null)
    void service.call(client, host.id)
      .then((result) => {
        onChanged?.()
        if (result.uninstalled === false) {
          window.alert(t(
            'Host 已移除，但它当时不在线，采集器未卸载。请在该机器上手动停止并删除采集器。',
            'The host was removed, but it was offline so the Connector was not uninstalled. Stop and remove it on that machine manually.',
          ))
        }
        onClose()
      })
      .catch((error: unknown) => {
        setRemoveArmed(false)
        setManageError(error instanceof Error ? error.message : String(error))
      })
      .finally(() => setRemoveBusy(false))
  }

  const infoView = createElement('div', {},
    detailRowRaw(t('Host ID', 'Host ID'), host.id),
    detailRowRaw(t('主机名', 'Hostname'), host.hostname ?? summary?.system?.hostname ?? ''),
    detailRowRaw(t('平台', 'Platform'), host.platform ?? summary?.system?.platform ?? ''),
    detailRowRaw(t('类型', 'Kind'), host.hostKind ?? ''),
    detailRowRaw(t('角色', 'Role'), host.role ?? ''),
    detailRowRaw(t('最后在线', 'Last seen'), host.lastSeen ?? ''),
    detailRowRaw(t('内核', 'Kernel'), summary?.system?.kernel ?? ''),
    detailRowRaw(t('架构', 'Arch'), summary?.system?.arch ?? ''),
    detailRowRaw(t('采样', 'Sampled'), summary === undefined ? '—' : new Date(summary.sampledAtUnixMs).toLocaleTimeString()),
    createElement('div', { style: { fontSize: '11px', fontWeight: 600, margin: '12px 0 4px' } }, t('Harness', 'Harness')),
    ...dedupeNativeAcpHarnesses(host.harnesses).map((harness) =>
      createElement('div', {
        key: harness.kind,
        style: { padding: '7px 9px', marginBottom: '5px', borderRadius: '8px', background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.05))' },
      },
      createElement('div', { style: { display: 'flex', gap: '6px', alignItems: 'baseline' } },
        createElement('span', { style: { fontWeight: 600, fontSize: '12px' } }, harness.displayName ?? harness.kind),
        harness.version === undefined ? null : createElement('span', { style: { fontSize: '10px', opacity: 0.6 } }, harness.version),
        createElement('span', { style: { flex: 1 } }),
        createElement('span', { style: { fontSize: '10px', opacity: 0.65 } }, harness.enabled ? t('启用', 'Enabled') : t('禁用', 'Disabled')),
      ),
      createElement('div', { style: { fontSize: '10px', opacity: 0.65, marginTop: '2px', overflowWrap: 'anywhere' } }, (harness.capabilities ?? []).join(' · ')),
      )),
    createElement('div', { style: { fontSize: '11px', fontWeight: 600, margin: '14px 0 6px' } }, t('主机管理', 'Host management')),
    createElement('div', { style: { display: 'flex', gap: '6px', alignItems: 'center' } },
      createElement('input', {
        type: 'text', value: renameValue, spellCheck: false, maxLength: 64,
        'data-aw-host-rename': host.id,
        onChange: (event: { target: { value: string } }) => { setRenameValue(event.target.value); setManageError(null) },
        style: { flex: 1, minWidth: 0, height: '30px', boxSizing: 'border-box', padding: '0 9px', borderRadius: '8px', border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.16))', background: 'transparent', color: 'inherit', font: 'inherit', fontSize: '12px' },
      }),
      createElement('button', {
        type: 'button', 'data-aw-host-rename-save': host.id, disabled: renameBusy,
        onClick: renameHost,
        style: { ...hostDialogButtonStyle, flex: 'none', background: 'var(--dsw-alias-state-business-primary, #2f6fed)', color: '#fff', opacity: renameBusy ? 0.6 : 1 },
      }, renameBusy ? t('保存中…', 'Saving…') : t('重命名', 'Rename')),
    ),
    createElement('div', { style: { fontSize: '10px', opacity: 0.55, marginTop: '5px' } },
      t('重命名只影响显示名称，不会改变配对、会话或采集器。', 'Renaming changes the display name only; pairing, sessions and the Connector are untouched.')),
    removeArmed
      ? createElement('div', { style: { marginTop: '10px', padding: '9px 10px', borderRadius: '8px', background: 'var(--dsw-alias-state-error-bg, rgba(211,51,51,.08))' } },
          createElement('div', { style: { fontSize: '11px', color: 'var(--dsw-alias-state-error-primary, #d33)', marginBottom: '7px' } },
            t('确认移除？该 Host 上的所有会话、事件与队列会一并删除，无法恢复；在线时还会让机器上的采集器卸载自身（停止服务、删除本地凭证；容器部署会删除容器）。', 'Remove this host? Every session, event and queue item is deleted permanently. When the Connector is online it also uninstalls itself from the machine (stops its service, deletes local credentials, and removes its container in Docker deployments).')),
          createElement('div', { style: { display: 'flex', gap: '6px' } },
            createElement('button', {
              type: 'button', 'data-aw-host-remove-confirm': host.id, disabled: removeBusy,
              onClick: removeHost, style: { ...hostDialogButtonStyle, flex: 'none', background: 'var(--dsw-alias-state-error-primary, #d33)', color: '#fff', opacity: removeBusy ? 0.6 : 1 },
            }, removeBusy ? t('移除中…', 'Removing…') : t('确认移除', 'Remove host')),
            createElement('button', { type: 'button', onClick: () => setRemoveArmed(false), style: hostDialogButtonStyle }, t('取消', 'Cancel')),
          ))
      : createElement('button', {
          type: 'button', 'data-aw-host-remove': host.id,
          onClick: () => setRemoveArmed(true),
          style: { ...hostDialogButtonStyle, marginTop: '10px', flex: 'none', color: 'var(--dsw-alias-state-error-primary, #d33)', background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))' },
        }, t('移除 Host…', 'Remove host…')),
    manageError === null ? null : createElement('div', { role: 'alert', style: { fontSize: '11px', color: 'var(--dsw-alias-state-error-primary, #d33)', marginTop: '8px' } }, manageError),
  )

  const filesView = createElement('div', {},
    createElement('div', { style: { fontSize: '12px', opacity: 0.7, lineHeight: '18px', marginBottom: '10px' } },
      t('下载采集机器上的文件。请输入绝对路径（需位于该 Connector 配置的工作区目录内）。', 'Download a file from this host. Enter an absolute path inside one of the Connector workspace roots.')),
    createElement('div', { style: { display: 'flex', gap: '8px', alignItems: 'center' } },
      createElement('input', {
        type: 'text', value: filePath, spellCheck: false, placeholder: '/home/user/projects/report.pdf',
        'data-aw-host-file-path': 'true',
        onChange: (event: { target: { value: string } }) => { setFilePath(event.target.value); setFileError(null) },
        style: { flex: 1, minWidth: 0, height: '32px', boxSizing: 'border-box', padding: '0 10px', borderRadius: '8px', border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.16))', background: 'transparent', color: 'inherit', font: 'inherit', fontSize: '12px' },
      }),
      createElement('button', {
        type: 'button',
        'data-aw-host-file-download': 'true',
        onClick: () => {
          const value = filePath.trim()
          if (!value.startsWith('/') && !/^[A-Za-z]:[\/]/.test(value)) {
            setFileError(t('请输入绝对路径', 'Enter an absolute path'))
            return
          }
          setFileError(null)
          const url = `/api/file?path=${encodeURIComponent(value)}&hostId=${encodeURIComponent(host.id)}`
          const anchor = document.createElement('a')
          anchor.href = url
          anchor.download = value.split(/[\\/]/).pop() ?? 'download'
          document.body.append(anchor)
          anchor.click()
          anchor.remove()
        },
        style: { ...hostDialogButtonStyle, background: 'var(--dsw-alias-state-business-primary, #2f6fed)', color: '#fff', flex: 'none' },
      }, t('下载到本机', 'Download')),
    ),
    fileError === null ? null : createElement('div', { role: 'alert', style: { fontSize: '11px', color: 'var(--dsw-alias-state-error-primary, #d33)', marginTop: '8px' } }, fileError),
    createElement('div', { style: { fontSize: '11px', opacity: 0.55, marginTop: '10px' } }, t('大文件会分块流式传输；下载位置由浏览器/Android 下载管理器决定。', 'Large files stream in chunks; the browser or Android download manager chooses the destination.')),
  )

  const tabContent = tab === 'overview' ? overview
    : tab === 'processes' ? processRows
    : tab === 'accelerators' ? acceleratorsView
    : tab === 'docker' ? dockerView
    : tab === 'files' ? filesView
    : infoView

  const overlay = createElement('div', {
    'data-aw-host-monitor-overlay': 'true',
    style: { position: 'fixed', inset: 0, zIndex: 200, background: 'rgba(0,0,0,.32)', display: 'flex', alignItems: 'center', justifyContent: 'center', padding: '16px' },
    onClick: onClose,
  },
  createElement('div', {
    role: 'dialog', 'aria-label': 'Host details', 'data-aw-host-details': host.id,
    'data-aw-host-monitor-dialog': 'true',
    onClick: (event: { stopPropagation: () => void }) => event.stopPropagation(),
    style: {
      width: 'min(760px, 100%)', maxHeight: '88vh', display: 'flex', flexDirection: 'column',
      boxSizing: 'border-box', borderRadius: '14px', background: 'var(--dsw-alias-bg-layer-1, #fff)',
      color: 'var(--dsw-alias-label-primary, #1d1d1f)', boxShadow: '0 18px 60px rgba(0,0,0,.28)',
      border: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.08))',
    },
  },
  createElement('div', { style: { display: 'flex', alignItems: 'center', gap: '8px', padding: '16px 18px 8px' } },
    createElement('span', { style: { width: '7px', height: '7px', borderRadius: '4px', background: host.online ? 'var(--dsw-alias-state-success-primary, #1f8f4e)' : 'var(--dsw-alias-state-idle-primary, #c4c4c8)' } }),
    createElement('span', { style: { fontSize: '16px', fontWeight: 650, flex: 1 } }, host.name),
    createElement('span', { style: { fontSize: '11px', opacity: 0.65 } },
      stale || !host.online ? t(`最后更新 ${Number.isFinite(staleAge) ? `${Math.round(staleAge / 1000)}s 前` : '未知'}`, `updated ${Number.isFinite(staleAge) ? `${Math.round(staleAge / 1000)}s ago` : 'unknown'}`) : t('在线', 'Online')),
    createElement('span', { style: { fontSize: '11px', opacity: 0.55 } }, loading ? t('刷新中…', 'Refreshing…') : '')),
  createElement('div', { style: { display: 'flex', gap: '4px', padding: '0 18px 8px', overflowX: 'auto' } },
    ...tabs.map((item) => createElement('button', {
      key: item.id, type: 'button', onClick: () => setTab(item.id),
      'data-aw-monitor-tab': item.id,
      style: { ...hostDialogButtonStyle, height: '26px', padding: '0 9px', fontSize: '11px', flex: 'none', background: tab === item.id ? 'var(--dsw-alias-state-business-primary, #2f6fed)' : 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))', color: tab === item.id ? '#fff' : 'inherit' },
    }, item.label))),
  error !== null
    ? createElement('div', { style: { padding: '0 18px 8px', fontSize: '11px', color: 'var(--dsw-alias-state-error-primary, #d33)' } }, error)
    : null,
  createElement('div', { style: { padding: '4px 18px 12px', overflowY: 'auto', flex: 1, minHeight: 0 } }, tabContent),
  createElement('div', { style: { display: 'flex', justifyContent: 'flex-end', gap: '8px', padding: '10px 18px 16px', borderTop: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.06))' } },
    createElement('button', { type: 'button', onClick: onFilter, style: hostDialogButtonStyle }, selected ? t('取消筛选', 'Clear filter') : t('只看此 Host', 'Filter to this Host')),
    createElement('button', { type: 'button', onClick: onClose, style: { ...hostDialogButtonStyle, background: 'var(--dsw-alias-state-business-primary, #2f6fed)', color: '#fff' } }, t('关闭', 'Close'))),
  ))

  return typeof document === 'undefined' ? overlay : createPortal(overlay, document.body)
}

function detailRowRaw(label: string, value: string): ReactNode {
  return createElement('div', { style: { display: 'flex', gap: '10px', padding: '5px 0', alignItems: 'baseline' } },
    createElement('span', { style: { fontSize: '11px', color: 'var(--dsw-alias-label-tertiary, #8a8a92)', minWidth: '74px' } }, label),
    createElement('span', { style: { fontSize: '12px', overflowWrap: 'anywhere' } }, value || '—'))
}


/** Download one Host file through the authenticated /api/file proxy. */
function downloadHostFile(path: string, sessionId?: string): void {
  const params = new URLSearchParams({ path })
  if (sessionId !== undefined && sessionId !== '') params.set('sessionId', sessionId)
  const anchor = document.createElement('a')
  anchor.href = `/api/file?${params.toString()}`
  anchor.download = path.split(/[\\/]/).pop() ?? 'download'
  anchor.setAttribute('data-aw-direct-download', 'true')
  document.body.append(anchor)
  anchor.click()
  anchor.remove()
}

const sessionFileCache = new Map<string, { at: number; files: AwSessionFile[]; promise?: Promise<AwSessionFile[]> }>()

/** Shared session file fetch so every turn-tail does not issue its own RPC. */
function sessionFilesFor(client: ReturnType<typeof createAwClient>, sessionId: string): Promise<AwSessionFile[]> {
  const cached = sessionFileCache.get(sessionId)
  if (cached !== undefined && Date.now() - cached.at < 5_000) return Promise.resolve(cached.files)
  if (cached?.promise !== undefined) return cached.promise
  const promise = (client.sessionFiles?.(sessionId) ?? Promise.resolve([]))
    .then((files) => {
      sessionFileCache.set(sessionId, { at: Date.now(), files })
      return files
    })
    .catch(() => cached?.files ?? [])
  sessionFileCache.set(sessionId, { at: cached?.at ?? 0, files: cached?.files ?? [], promise })
  return promise
}

/** Inline file chips at the end of each conversation turn. */
function createSessionTurnFilesAction(client: ReturnType<typeof createAwClient>) {
  return function SessionTurnFiles({ sessionId, turn }: {
    sessionId?: string
    turn?: { turn: number; start?: { data?: { turnId?: string } } }
  }): unknown {
    const [files, setFiles] = useState<AwSessionFile[]>([])
    useEffect(() => {
      if (sessionId === undefined || sessionId === '') { setFiles([]); return }
      let alive = true
      const load = (): void => {
        void sessionFilesFor(client, sessionId).then((next) => { if (alive) setFiles(next) })
      }
      load()
      const timer = setInterval(load, 8_000)
      return () => { alive = false; clearInterval(timer) }
    }, [client, sessionId])
    const turnId = turn?.start?.data?.turnId ?? ''
    const turnIndex = turn?.turn ?? 0
    const ownFiles = files.filter((file) =>
      (turnId !== '' && file.turnId === turnId) ||
      (file.turnIndex !== undefined && file.turnIndex === turnIndex))
    const shown = ownFiles
    if (shown.length === 0) return null
    return createElement('div', {
      'data-aw-turn-files': turnId,
      style: { display: 'flex', flexWrap: 'wrap', gap: '6px', margin: '8px 0 2px', alignItems: 'center' },
    },
    createElement('span', { style: { fontSize: '11px', opacity: 0.55 } }, t('本回合文件', 'Turn files')),
    ...shown.map((file) => createElement('button', {
      key: file.path,
      type: 'button',
      'data-aw-turn-file-download': file.path,
      title: file.path,
      onClick: () => downloadHostFile(file.path, sessionId),
      style: {
        display: 'inline-flex', alignItems: 'center', gap: '5px', maxWidth: '240px',
        height: '26px', padding: '0 9px', borderRadius: '999px', border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.14))',
        background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))',
        color: 'inherit', font: 'inherit', fontSize: '11px', cursor: 'pointer',
      },
    },
    createElement('span', { style: { overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' } }, file.name),
    createElement('span', { style: { opacity: 0.65 } }, '↓'))))
  }
}

/** Per-session file list contributed to the conversation header. */
function createSessionFilesAction(client: ReturnType<typeof createAwClient>) {
  return function SessionFilesAction({ sessionId }: { sessionId?: string }): unknown {
    const [files, setFiles] = useState<Array<{ path: string; name: string }>>([])
    const [open, setOpen] = useState(false)
    useEffect(() => {
      if (sessionId === undefined || sessionId === '') { setFiles([]); return }
      let alive = true
      const load = (): void => {
        if (client.sessionFiles === undefined) return
        void client.sessionFiles(sessionId)
          .then((next) => { if (alive) setFiles(next) })
          .catch(() => undefined)
      }
      load()
      const timer = setInterval(load, 8_000)
      return () => { alive = false; clearInterval(timer) }
    }, [client, sessionId])
    if (files.length === 0) return null
    const dialog = !open ? null : createPortal(createElement('div', {
      'data-aw-session-files-dialog': 'true',
      style: { position: 'fixed', inset: 0, zIndex: 210, background: 'rgba(0,0,0,.32)', display: 'flex', alignItems: 'center', justifyContent: 'center', padding: '16px' },
      onClick: () => setOpen(false),
    }, createElement('div', {
      role: 'dialog', 'aria-label': t('会话文件', 'Session files'),
      onClick: (event: { stopPropagation: () => void }) => event.stopPropagation(),
      style: { width: 'min(520px, 100%)', maxHeight: '78vh', display: 'flex', flexDirection: 'column', borderRadius: '14px', background: 'var(--dsw-alias-bg-layer-1, #fff)', color: 'var(--dsw-alias-label-primary, #1d1d1f)', border: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.08))', boxShadow: '0 18px 60px rgba(0,0,0,.28)' },
    },
    createElement('div', { style: { display: 'flex', alignItems: 'center', padding: '14px 16px 8px' } },
      createElement('span', { style: { fontSize: '15px', fontWeight: 650, flex: 1 } }, t(`会话文件（${files.length}）`, `Session files (${files.length})`)),
      createElement('button', { type: 'button', onClick: () => setOpen(false), style: hostDialogButtonStyle }, t('关闭', 'Close'))),
    createElement('div', { style: { overflowY: 'auto', padding: '4px 12px 14px' } },
      ...files.map((file) => createElement('div', {
        key: file.path,
        style: { display: 'flex', alignItems: 'center', gap: '8px', padding: '7px 8px', borderRadius: '8px' },
      },
      createElement('span', { style: { flex: 1, minWidth: 0, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', fontSize: '12px' }, title: file.path }, file.name),
      createElement('button', {
        type: 'button',
        'data-aw-session-file-download': file.path,
        onClick: () => downloadHostFile(file.path, sessionId),
        style: { ...hostDialogButtonStyle, flex: 'none', background: 'var(--dsw-alias-state-business-primary, #2f6fed)', color: '#fff' },
      }, t('下载', 'Download')),)))),
    ), document.body)
    return createElement('span', { style: { display: 'inline-flex' } },
      createElement('button', {
        type: 'button',
        'data-aw-session-files': 'true',
        title: t('下载本会话产生的文件', 'Download files produced in this session'),
        onClick: () => setOpen(true),
        style: { ...hostDialogButtonStyle, height: '26px', padding: '0 9px', fontSize: '11px', background: 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))' },
      }, t(`文件 ${files.length}`, `Files ${files.length}`)),
      dialog)
  }
}

/* ------------------------------------------------------------------ */
/* DSH question sheet                                                  */
/* ------------------------------------------------------------------ */

/**
 * Tiny store of answerable `kind=question` notices, keyed per session.
 *
 * The connector's DSH adapter opens a question notice for every forwarded
 * `user-questions/request` waterfall; the stock approval card cannot answer
 * those (it only knows allow/deny), so the fused client renders this sheet
 * instead. Notices arrive through the normal approval forwarder; a decision
 * (or the notice leaving `pendingApprovals`) removes the entry. If several
 * notices are open only the newest of the active session is shown, the older
 * ones stay queued in `entries`.
 */
function createQuestionSheetStore(): AwQuestionSheetStore {
  const store = createSnapshotStore<AwQuestionSheetState>({ entries: [] })
  const publish = (entries: readonly AwQuestionNoticeView[]): void => {
    store.set({ entries })
  }
  return {
    getSnapshot: () => store.getSnapshot(),
    subscribe: store.subscribe,
    offer(raw: unknown): boolean {
      const notice = noticeFromAwClient(raw as never)
      if (notice.kind.trim().toLowerCase() !== 'question') return false
      const sessionId = notice.sessionId ?? ''
      if (sessionId === '') return false
      const questions = parseAskQuestions(notice.details)
      if (questions.length === 0) return false
      const title =
        notice.title.trim() ||
        questions[0]?.header ||
        questions[0]?.question ||
        t('需要你的确认', 'Your confirmation is needed')
      const entries = store.getSnapshot().entries.filter((entry) => entry.noticeId !== notice.noticeId)
      publish([...entries, { sessionId, noticeId: notice.noticeId, revision: notice.revision, title, questions }])
      return true
    },
    remove(sessionId: string, noticeId: string, revision?: number): void {
      const current = store.getSnapshot().entries
      const entries = current.filter(
        (entry) =>
          entry.sessionId !== sessionId ||
          entry.noticeId !== noticeId ||
          (revision !== undefined && entry.revision > revision),
      )
      if (entries.length !== current.length) publish(entries)
    },
  }
}

/** Bottom sheet that answers one pending question notice at a time. */
function mountQuestionSheet(
  sheets: AwQuestionSheetStore,
  submit: (notice: AwQuestionNoticeView, responseJson: string) => Promise<void>,
): void {
  if (typeof document === 'undefined') return
  if (document.getElementById('aw-question-sheet') !== null) return
  const container = document.createElement('div')
  container.id = 'aw-question-sheet'
  document.body.appendChild(container)

  const fieldStyle = {
    width: '100%',
    boxSizing: 'border-box',
    marginTop: '6px',
    minHeight: '30px',
    padding: '5px 9px',
    borderRadius: '8px',
    border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.14))',
    background: 'transparent',
    color: 'inherit',
    font: 'inherit',
    fontSize: '12px',
  } as const

  function QuestionSheet(): ReactNode {
    const state = useSyncExternalStore(sheets.subscribe, sheets.getSnapshot)
    const activeSession = useSyncExternalStore(subscribeActiveSession, getActiveSession)
    // One card at a time: the newest question notice of the active session.
    // Older notices stay queued in the store and surface after this one closes.
    const entry = state.entries.filter((candidate) => candidate.sessionId === activeSession).at(-1)
    const noticeKey = entry === undefined ? '' : `${entry.noticeId}:${entry.revision}`
    const [selections, setSelections] = useState<AwAskSelections>({})
    const [error, setError] = useState<string | null>(null)
    const [pending, setPending] = useState(false)
    useEffect(() => {
      setSelections({})
      setError(null)
      setPending(false)
    }, [noticeKey])
    if (entry === undefined) return null

    const update = (questionId: string, next: AwAskSelection): void => {
      setSelections((current) => ({ ...current, [questionId]: next }))
    }

    const renderQuestion = (question: AwAskQuestion): ReactNode => {
      const selection = selections[question.id] ?? { selected: [], custom: '' }
      const toggle = (label: string): void => {
        if (pending) return
        if (question.multiSelect) {
          const selected = selection.selected.includes(label)
            ? selection.selected.filter((value) => value !== label)
            : [...selection.selected, label]
          update(question.id, { ...selection, selected })
          return
        }
        update(question.id, { ...selection, selected: selection.selected.includes(label) ? [] : [label] })
      }
      const rows: ReactNode[] = [
        question.header === ''
          ? null
          : createElement(
              'div',
              {
                'data-aw-question-header': question.id,
                style: {
                  fontSize: '10px',
                  letterSpacing: '0.06em',
                  textTransform: 'uppercase',
                  opacity: 0.6,
                  marginBottom: '2px',
                },
              },
              question.header,
            ),
        createElement('div', { style: { fontSize: '13px', fontWeight: 600, lineHeight: '18px' } }, question.question),
        question.detail === ''
          ? null
          : createElement(
              'div',
              { style: { fontSize: '11px', opacity: 0.65, lineHeight: '16px', marginTop: '2px' } },
              question.detail,
            ),
      ]
      for (const option of question.options) {
        const checked = selection.selected.includes(option.label)
        rows.push(
          createElement(
            'label',
            {
              key: option.label,
              'data-aw-question-option': option.label,
              style: {
                display: 'flex',
                alignItems: 'flex-start',
                gap: '8px',
                marginTop: '6px',
                padding: '6px 9px',
                borderRadius: '9px',
                cursor: pending ? 'default' : 'pointer',
                border: `1px solid ${
                  checked
                    ? 'var(--dsw-alias-state-business-primary, #2f6fed)'
                    : 'var(--dsw-alias-border-l1, rgba(0,0,0,.10))'
                }`,
                background: checked ? 'var(--dsw-alias-interactive-bg-hover, rgba(47,111,237,.10))' : 'transparent',
              },
            },
            createElement('input', {
              type: question.multiSelect ? 'checkbox' : 'radio',
              name: `aw-question-${entry.noticeId}-${question.id}`,
              checked,
              disabled: pending,
              onChange: () => toggle(option.label),
              style: { marginTop: '2px', flex: 'none' },
            }),
            createElement(
              'span',
              { style: { minWidth: 0 } },
              createElement('span', { style: { display: 'block', fontSize: '12px' } }, option.label),
              option.description === ''
                ? null
                : createElement('span', { style: { display: 'block', fontSize: '11px', opacity: 0.6 } }, option.description),
            ),
          ),
        )
      }
      const wantsCustom = question.options.length === 0 || question.origin === 'dsh'
      if (wantsCustom) {
        const common = {
          value: selection.custom,
          disabled: pending,
          placeholder: question.options.length === 0
            ? t('输入答案', 'Type your answer')
            : t('其他（可选）', 'Other (optional)'),
          'data-aw-question-custom': question.id,
          style: fieldStyle,
        }
        rows.push(
          question.multiline
            ? createElement('textarea', {
                ...common,
                rows: 2,
                onChange: (event: { target: { value: string } }) =>
                  update(question.id, { ...selection, custom: event.target.value }),
              })
            : createElement('input', {
                ...common,
                type: 'text',
                onChange: (event: { target: { value: string } }) =>
                  update(question.id, { ...selection, custom: event.target.value }),
              }),
        )
      }
      return createElement(
        'div',
        { key: question.id, 'data-aw-question': question.id, style: { padding: '10px 0 4px' } },
        ...rows,
      )
    }

    const complete = askAnswersComplete(entry.questions, selections)
    const submitNow = (): void => {
      if (pending) return
      setPending(true)
      setError(null)
      void submit(entry, buildAskAnswerJson(entry.questions, selections))
        .then(() => {
          // The decision is on the wire; queue the next notice immediately and
          // let the notice_resolved event clean up a duplicate id if it comes.
          sheets.remove(entry.sessionId, entry.noticeId, entry.revision)
        })
        .catch((cause: unknown) => {
          const message = cause instanceof Error && cause.message !== '' ? cause.message : String(cause)
          setError(message || t('提交失败，请重试。', 'Could not submit; please try again.'))
        })
        .finally(() => setPending(false))
    }

    const sheet = createElement(
      'div',
      {
        'data-aw-question-sheet-overlay': 'true',
        style: {
          position: 'fixed',
          left: 0,
          right: 0,
          bottom: 0,
          zIndex: 200,
          display: 'flex',
          justifyContent: 'center',
          pointerEvents: 'none',
        },
      },
      createElement(
        'div',
        {
          role: 'dialog',
          'aria-label': entry.title,
          'data-aw-question-sheet': entry.noticeId,
          style: {
            pointerEvents: 'auto',
            width: '100%',
            maxWidth: '560px',
            maxHeight: 'min(72vh, 560px)',
            boxSizing: 'border-box',
            display: 'flex',
            flexDirection: 'column',
            borderRadius: '16px 16px 0 0',
            background: 'var(--dsw-alias-bg-layer-1, #fff)',
            color: 'var(--dsw-alias-label-primary, #1d1d1f)',
            border: '1px solid var(--dsw-alias-border-l1, rgba(0,0,0,.08))',
            borderBottom: '0',
            boxShadow: '0 -12px 40px rgba(0,0,0,.22)',
            paddingBottom: 'env(safe-area-inset-bottom)',
          },
        },
        createElement(
          'div',
          { style: { display: 'flex', alignItems: 'center', gap: '8px', padding: '12px 16px 4px' } },
          createElement(
            'span',
            { style: { width: '7px', height: '7px', borderRadius: '4px', flex: 'none', background: 'var(--dsw-alias-state-business-primary, #2f6fed)' } },
          ),
          createElement('span', { style: { fontSize: '14px', fontWeight: 650, flex: 1, minWidth: 0 } }, entry.title),
        ),
        createElement(
          'div',
          { style: { overflowY: 'auto', flex: 1, minHeight: 0, padding: '0 16px 4px' } },
          ...entry.questions.map((question) => renderQuestion(question)),
        ),
        error === null
          ? null
          : createElement(
              'div',
              {
                role: 'alert',
                'data-aw-question-error': 'true',
                style: { padding: '4px 16px', fontSize: '11px', color: 'var(--dsw-alias-state-error-primary, #d33)' },
              },
              error,
            ),
        complete
          ? null
          : createElement(
              'div',
              { style: { padding: '4px 16px 0', fontSize: '11px', opacity: 0.6 } },
              t('请回答每个问题后再提交。', 'Answer every question to submit.'),
            ),
        createElement(
          'div',
          { style: { display: 'flex', justifyContent: 'flex-end', gap: '8px', padding: '8px 16px 14px' } },
          createElement(
            'button',
            {
              type: 'button',
              'data-aw-question-submit': 'true',
              disabled: pending || !complete,
              onClick: submitNow,
              style: {
                ...hostDialogButtonStyle,
                height: '32px',
                padding: '0 16px',
                fontSize: '13px',
                background:
                  complete && !pending
                    ? 'var(--dsw-alias-state-business-primary, #2f6fed)'
                    : 'var(--dsw-alias-interactive-bg-hover, rgba(38,49,72,.06))',
                color: complete && !pending ? '#fff' : 'inherit',
                opacity: pending ? 0.7 : 1,
              },
            },
            pending ? t('提交中…', 'Submitting…') : t('提交', 'Submit'),
          ),
        ),
      ),
    )
    return createPortal(sheet, document.body)
  }

  createRoot(container).render(createElement(QuestionSheet as never))
}

/** Host list mounted above the sidebar's Workspaces section. */
function createHostsPanel(client: ReturnType<typeof createAwClient>, verification: VerificationController) {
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
          title: `${host.name}${host.online ? ' · online' : ' · offline'}${t('（点击查看 Host 详情）', ' (click for details)')}`,
          style: { ...rowStyle(selectedId === host.id), flexDirection: 'column', alignItems: 'stretch', gap: '2px' },
          onClick: () => setDetailsHost(host),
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
              style: rowStyle(selectedId === null),
              onClick: () => setHostFilter(null),
              title: 'Show sessions from every host',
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


const verificationBannerStyle = {
  display: 'flex', flexWrap: 'wrap' as const, alignItems: 'center', gap: '10px',
  boxSizing: 'border-box' as const, width: '100%', padding: '8px 14px',
  background: 'var(--dsw-alias-bg-layer-2, #f6f6f7)',
  borderTop: '1px solid var(--dsw-alias-border-l2, rgba(0,0,0,.1))',
  color: 'var(--dsw-alias-label-primary, #1d1d1f)',
  fontSize: '12.5px', lineHeight: '17px',
} as const

const verificationDialogStyle = {
  display: 'flex', flexWrap: 'wrap' as const, alignItems: 'center', gap: '10px',
  boxSizing: 'border-box' as const, width: '100%', padding: '10px 12px', marginBottom: '12px',
  border: '1px solid var(--dsw-alias-border-l2, rgba(0,0,0,.12))', borderRadius: '10px',
  background: 'var(--dsw-alias-bg-layer-2, rgba(38,49,72,.05))',
  color: 'var(--dsw-alias-label-primary, #1d1d1f)',
  fontSize: '12.5px', lineHeight: '17px',
} as const

const verificationButtonStyle = {
  display: 'inline-flex', alignItems: 'center', height: '28px', padding: '0 11px',
  borderRadius: '999px', border: 0, cursor: 'pointer', font: 'inherit', fontSize: '12px', fontWeight: 600,
  background: 'var(--dsw-alias-state-business-primary, #2f6fed)', color: '#fff',
} as const

const verificationGhostButtonStyle = {
  ...verificationButtonStyle,
  background: 'transparent', color: 'var(--dsw-alias-label-secondary, #4b5563)',
  border: '1px solid var(--dsw-alias-border-l3, rgba(0,0,0,.16))', fontWeight: 500,
} as const

/** Shared "email not verified" reminder plus an in-place resend control. */
function createVerificationNotice(controller: VerificationController, variant: 'banner' | 'dialog') {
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

function createAccountFooter(client: ReturnType<typeof createAwClient>, connectionStore: ReturnType<typeof createConnectionStore>, onChangeLocale: (locale: 'zh' | 'en') => Promise<void>, verification: VerificationController) {
  return function AccountFooter(props?: { wide?: boolean }): unknown {
    const [me, setMe] = useState<{ id: string; email?: string; displayName?: string; locale?: string } | null>(null)
    const [accountError, setAccountError] = useState<string | null>(null)
    const [open, setOpen] = useState(false)
    const [connection, setConnection] = useState(() => connectionStore.getSnapshot())
    const [busyEnter, setBusyEnterState] = useState<BusyEnter>(() => readConversationSettings().busyEnter)
    const verifyState = useSyncExternalStore(verification.subscribe, verification.getSnapshot)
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
              role: 'dialog',
              'aria-label': 'Account',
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

function mountHostsPanel(client: ReturnType<typeof createAwClient>, verification: VerificationController): void {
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

const AW_FILE_PATH = /^\/(?:[\w@.+~-]+\/)*[\w@.+~-]+\.[A-Za-z0-9]{1,8}$/
const AW_FILE_ADDRESS_PREFIX = 'dsh-resource://file/'
let filePreviewInstalled = false
let activeSessionsService: AwSessionsService | undefined

function isFilePathText(text: string): boolean {
  return AW_FILE_PATH.test(text.trim())
}

/** Split a rendered path label such as `src/a.ts:12` or `src/a.ts#L12` into path and line. */
function parseAwFileLabel(raw: string): { path: string; line?: number } {
  const text = raw.trim().replace(/^`+|`+$/g, '')
  const match = /^(.*?)(?:#L(\d+)(?:-L\d+)?|:(\d+)(?::\d+)?)$/.exec(text)
  if (match !== null && match[1] !== undefined && match[1] !== '') {
    const line = Number(match[2] ?? match[3])
    return Number.isSafeInteger(line) && line > 0 ? { path: match[1], line } : { path: match[1] }
  }
  return { path: text }
}

function looksLikeAwFilePath(value: string): boolean {
  const path = value.trim()
  if (path === '' || /\s/.test(path)) return false
  return path.startsWith('/') || path.startsWith('./') || path.startsWith('../') ||
    /^[A-Za-z]:[\\/]/.test(path) || /^\\\\/.test(path) ||
    (path.includes('/') && /[^/]\.[A-Za-z0-9]{1,8}$/.test(path)) ||
    /^[^/\\]+\.[A-Za-z0-9]{1,8}$/.test(path)
}

/** Resolve a chat's relative file label against the active session's workspace root. */
function resolveAwFilePath(path: string, sessionId?: string): string {
  const raw = path.trim()
  if (raw === '' || raw.startsWith('/') || /^[A-Za-z]:[\\/]/.test(raw) || raw.startsWith('\\\\')) return raw
  const active = sessionId ?? getActiveSession() ?? ''
  const cwd = active !== '' ? activeSessionsService?.list.getSnapshot().byId[active]?.cwd : undefined
  if (cwd === undefined || cwd === '') return raw
  const windows = /^[A-Za-z]:[\\/]/.test(cwd) || cwd.includes('\\')
  const joined = `${cwd.replace(/\\/g, '/').replace(/\/+$/, '')}/${raw.replace(/\\/g, '/')}`
  const prefix = /^[A-Za-z]:\//.test(joined)
    ? joined.slice(0, 3)
    : joined.startsWith('//')
      ? '//'
      : joined.startsWith('/') ? '/' : ''
  const parts: string[] = []
  for (const segment of joined.slice(prefix.length).split('/')) {
    if (segment === '' || segment === '.') continue
    if (segment === '..') {
      parts.pop()
      continue
    }
    parts.push(segment)
  }
  const normalized = `${prefix}${parts.join('/')}`
  return windows ? normalized.replace(/\//g, '\\') : normalized
}

/** Parse a DSH 0.3 `dsh-resource://file/<scope>/<path>` address into its file and session. */
function parseAwFileAddress(address: string): { path: string; sessionId?: string } | undefined {
  if (!address.startsWith(AW_FILE_ADDRESS_PREFIX)) return undefined
  try {
    const end = address.search(/[?#]/)
    const body = address.slice(AW_FILE_ADDRESS_PREFIX.length, end === -1 ? undefined : end)
    const [scope, ...rest] = body.split('/')
    if (scope === 'session') {
      const [id, ...segments] = rest
      if (id === undefined || id === '' || segments.length === 0) return undefined
      return { sessionId: decodeURIComponent(id), path: segments.map(decodeURIComponent).join('/') }
    }
    if (scope === 'absolute') {
      const unc = rest[0] === '' && rest.length > 1
      const segments = (unc ? rest.slice(1) : rest).map(decodeURIComponent)
      if (segments.length === 0 || segments[0] === '') return undefined
      if (unc) return { path: `//${segments.join('/')}` }
      return { path: /^[A-Za-z]:$/.test(segments[0]) ? segments.join('/') : `/${segments.join('/')}` }
    }
  } catch {
    return undefined
  }
  return undefined
}

function openFilePreview(path: string, options: { sessionId?: string; line?: number } = {}): void {
  const existing = document.querySelector('[data-aw-file-preview]')
  if (existing !== null) existing.remove()
  const sessionId = options.sessionId ?? getActiveSession() ?? ''
  const resolvedPath = resolveAwFilePath(path, sessionId)
  if (resolvedPath === '') return
  const params = new URLSearchParams({ path: resolvedPath })
  if (sessionId !== '') params.set('sessionId', sessionId)
  const panel = document.createElement('div')
  panel.setAttribute('data-aw-file-preview', 'true')
  panel.style.cssText = 'position:fixed;right:12px;top:12px;bottom:12px;width:min(620px,calc(100vw - 24px));z-index:220;background:var(--dsw-alias-bg-layer-1,#fff);color:var(--dsw-alias-label-primary,#1d1d1f);border:1px solid var(--dsw-alias-border-l1,rgba(0,0,0,.1));border-radius:12px;box-shadow:0 18px 60px rgba(0,0,0,.25);display:flex;flex-direction:column;overflow:hidden;font:12px/1.5 ui-sans-serif,system-ui,sans-serif'
  const header = document.createElement('div')
  header.style.cssText = 'display:flex;align-items:center;gap:8px;padding:10px 12px;border-bottom:1px solid var(--dsw-alias-border-l1,rgba(0,0,0,.08))'
  const title = document.createElement('div')
  title.textContent = path
  title.title = resolvedPath
  title.style.cssText = 'flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;font-weight:600'
  const download = document.createElement('button')
  download.type = 'button'
  download.textContent = t('下载', 'Download')
  download.style.cssText = 'border:0;border-radius:999px;height:26px;padding:0 10px;background:var(--dsw-alias-state-business-primary,#2f6fed);color:#fff;cursor:pointer;font:inherit'
  download.addEventListener('click', () => downloadHostFile(resolvedPath, sessionId || undefined))
  const close = document.createElement('button')
  close.type = 'button'
  close.textContent = t('关闭', 'Close')
  close.style.cssText = 'border:1px solid var(--dsw-alias-border-l3,rgba(0,0,0,.16));border-radius:999px;height:26px;padding:0 10px;background:transparent;color:inherit;cursor:pointer;font:inherit'
  close.addEventListener('click', () => panel.remove())
  header.append(title, download, close)
  const body = document.createElement('div')
  body.style.cssText = 'flex:1;min-height:0;overflow:auto;padding:12px'
  body.textContent = t('正在读取…', 'Loading…')
  panel.append(header, body)
  document.body.append(panel)
  void fetch(`/api/file?${params.toString()}`, { credentials: 'include', cache: 'no-store' })
    .then(async (response) => {
      if (!response.ok) throw new Error(`HTTP ${response.status}`)
      const blob = await response.blob()
      const type = blob.type || ''
      const name = resolvedPath.split(/[\\/]/).pop() ?? ''
      const isText = type.startsWith('text/') || type.includes('json') || type.includes('xml') || /\.(ts|tsx|js|jsx|go|py|sh|md|json|yaml|yml|toml|css|html|sql|log|txt)$/i.test(name)
      const isImage = type.startsWith('image/')
      body.textContent = ''
      if (isImage) {
        const img = document.createElement('img')
        img.alt = name
        img.style.cssText = 'max-width:100%;max-height:100%;display:block;margin:auto;object-fit:contain'
        img.src = URL.createObjectURL(blob)
        body.append(img)
      } else if (isText) {
        const pre = document.createElement('pre')
        pre.style.cssText = 'margin:0;white-space:pre-wrap;overflow-wrap:anywhere;font:12px/1.55 ui-monospace,SFMono-Regular,Menlo,monospace'
        pre.textContent = await blob.text()
        body.append(pre)
        if (options.line !== undefined && options.line > 1) {
          requestAnimationFrame(() => {
            body.scrollTop = Math.max(0, (options.line! - 2) * 19)
          })
        }
      } else {
        body.textContent = t('该文件不是文本或图片，请使用“下载”保存。', 'This file is not text or an image; use Download to save it.')
      }
    })
    .catch((error: unknown) => {
      body.textContent = `${t('读取失败', 'Could not read file')}: ${error instanceof Error ? error.message : String(error)}`
    })
}

function filePathFromAwButton(button: Element): { path: string; line?: number } | undefined {
  const title = button.getAttribute('title') ?? ''
  const text = button.textContent ?? ''
  for (const candidate of [title, text]) {
    const parsed = parseAwFileLabel(candidate)
    if (looksLikeAwFilePath(parsed.path)) return parsed
  }
  return undefined
}

/**
 * DSH 0.3 opens Markdown file links through `sidebarRight.openResource` with a
 * `dsh-resource://file/...` address. AW's graph intentionally omits the stock
 * document-preview tab type, so intercept file resources here and reuse AW's
 * authenticated `/api/file` preview instead of letting the resource call fail.
 */
function installSidebarRightFileBridge(ctx: PluginContext): void {
  let patched = false
  let attempts = 0
  const attempt = (): void => {
    if (patched) return
    const service = ctx.get?.('sidebarRight') as {
      openResource?: (address: string, options?: { params?: { line?: unknown } }) => void
      openResourceIn?: (sessionId: string, address: string, options?: { params?: { line?: unknown } }) => void
    } | undefined
    if (service === undefined || typeof service.openResource !== 'function') {
      attempts += 1
      if (attempts < 600) setTimeout(attempt, 100)
      return
    }
    const originalOpen = service.openResource.bind(service)
    const originalOpenIn = typeof service.openResourceIn === 'function' ? service.openResourceIn.bind(service) : undefined
    const openFileResource = (address: string, options?: { params?: { line?: unknown } }, fallbackSessionId?: string): boolean => {
      const file = parseAwFileAddress(address)
      if (file === undefined) return false
      const line = typeof options?.params?.line === 'number' && options.params.line > 0 ? options.params.line : undefined
      openFilePreview(file.path, {
        ...(file.sessionId !== undefined ? { sessionId: file.sessionId } : fallbackSessionId !== undefined ? { sessionId: fallbackSessionId } : {}),
        ...(line !== undefined ? { line } : {}),
      })
      return true
    }
    service.openResource = (address, options) => {
      if (openFileResource(address, options)) return
      originalOpen(address, options)
    }
    if (originalOpenIn !== undefined) {
      service.openResourceIn = (sessionId, address, options) => {
        if (openFileResource(address, options, sessionId)) return
        originalOpenIn(sessionId, address, options)
      }
    }
    patched = true
  }
  attempt()
}

function installFilePreviewLinks(): void {
  if (filePreviewInstalled) return
  filePreviewInstalled = true
  const enhance = (): void => {
    const codes = document.querySelectorAll<HTMLElement>('[data-slot="main.conversation"] code')
    for (const code of codes) {
      const text = (code.textContent ?? '').trim()
      if (!isFilePathText(text) || code.dataset.awFilePath === text) continue
      code.dataset.awFilePath = text
      code.style.color = 'var(--dsw-alias-link, #2f6fed)'
      code.style.cursor = 'pointer'
      code.style.textDecoration = 'underline'
      code.style.textDecorationStyle = 'dotted'
      code.style.textUnderlineOffset = '2px'
    }
  }
  enhance()
  const observer = new MutationObserver(enhance)
  observer.observe(document.body, { childList: true, subtree: true, characterData: true })
  document.addEventListener('click', (event) => {
    const target = event.target
    if (!(target instanceof Element) || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
    // 0.3 file-mention/link buttons carry their target path in `title` (or the
    // visible label); intercept before the stock click opens a missing
    // dsh-resource sidebar tab.
    const button = target.closest('button')
    if (button !== null && button.closest('[data-slot="main.conversation"]') !== null) {
      const className = typeof button.className === 'string' ? button.className : button.getAttribute('class') ?? ''
      if (className.includes('fileMention') || className.includes('fileLink')) {
        const file = filePathFromAwButton(button)
        if (file !== undefined) {
          event.preventDefault()
          event.stopPropagation()
          openFilePreview(file.path, {
            sessionId: getActiveSession() ?? '',
            ...(file.line !== undefined ? { line: file.line } : {}),
          })
          return
        }
      }
    }
    const code = target.closest('code[data-aw-file-path]')
    if (code === null) return
    const path = code.getAttribute('data-aw-file-path') ?? ''
    if (path === '') return
    event.preventDefault()
    event.stopPropagation()
    openFilePreview(path, { sessionId: getActiveSession() ?? '' })
  }, true)
}

function installHostMonitorStyles(): void {
  if (document.querySelector('style[data-aw-host-monitor-layout]') !== null) return
  const style = document.createElement('style')
  style.dataset.awHostMonitorLayout = 'true'
  style.textContent = `
    [data-aw-host-monitor-overlay] { position: fixed !important; inset: 0 !important; z-index: 200 !important; padding: 16px !important; }
    /* Stock model/command dialogs use a 70%-transparent surface, which lets the
       transcript bleed through and look unreadable on phones. Force the stock
       layer color and a readable shadow; custom AW dialogs keep their own look. */
    [role="dialog"] {
      background-color: var(--dsw-alias-bg-layer-1, #fcfdff) !important;
      box-shadow: 0 20px 70px rgba(0, 0, 0, .28) !important;
      backdrop-filter: blur(18px) saturate(1.2);
    }
    @media (max-width: 640px) {
      [data-aw-host-monitor-overlay] { padding: 0 !important; }
      [data-aw-host-monitor-dialog] {
        width: 100vw !important;
        max-width: 100vw !important;
        height: 100dvh !important;
        max-height: 100dvh !important;
        border-radius: 0 !important;
        border: 0 !important;
        padding-top: env(safe-area-inset-top) !important;
        padding-bottom: env(safe-area-inset-bottom) !important;
      }
    }
  `
  document.head.appendChild(style)
}

/**
 * The stock composer row wraps its trailing send button onto a second line as
 * soon as the left tools area (add button + our model chip) gets wide, which
 * made the model chip look misaligned only after a conversation loaded. Keep
 * the row on one line and let the tools area shrink; the model label then
 * ellipsizes adaptively instead of pushing the send button down.
 *
 * 0.3.0-rc.3 still emits the CSS-module names `uV2eYG_row` / `uV2eYG_tools`,
 * but those hashes are build artifacts. Anchor on the stable
 * `[data-composer-card]` surface and on our own `conversation.input.left`
 * slot output instead: the row is the child of the card that contains the
 * tools div, and the tools div is the parent of the slot anchor. These
 * selectors are scoped to the composer and only change flex behaviour, not
 * the stock visuals.
 */
function installComposerLayoutStyles(): void {
  if (document.querySelector('style[data-aw-composer-layout]') !== null) return
  const style = document.createElement('style')
  style.dataset.awComposerLayout = 'true'
  style.textContent = `
    [data-slot="conversation.composer"] [data-composer-card] > div:has(> div > [data-slot="conversation.input.left"]) { flex-wrap: nowrap !important; }
    [data-slot="conversation.composer"] [data-composer-card] > div > div:has(> [data-slot="conversation.input.left"]) { min-width: 0 !important; flex: 1 1 auto !important; }
    [data-slot="conversation.composer"] [data-composer-card] > div > div:has(> [data-slot="conversation.input.left"]) > * { min-width: 0; }
    [data-slot="conversation.composer"] button[data-aw-selection] { min-width: 0 !important; flex: 0 1 auto !important; }
    /* The stock composer footer shows a "N 轮 M 步" activity pill derived from
       the mapped window; its counts are meaningless here (remote event windows
       are windowed, not whole sessions), so hide that one pill and keep the
       token-usage pill. */
    [data-composer-stat="activity"] { display: none !important; }
  `
  document.head.appendChild(style)
}

async function apply(ctx: PluginContext): Promise<void> {
  try {
    awPluginCtx = ctx
    installComposerLayoutStyles()
    installHostMonitorStyles()
    installSelectionStyles()
    installFilePreviewLinks()
    installSidebarRightFileBridge(ctx)
    const client = createAwClient()
    const verification = createVerificationController(client)
    verification.start()
    // Boot audit (`?bootAudit=1`) needs the Cordis root to read per-entry fiber
    // states; normal sessions never expose internal service objects.
    if (new URLSearchParams(location.search).get('bootAudit') === '1') {
      ;(globalThis as Record<string, unknown>).__AW_CTX__ = ctx
    }
    void client
      .hosts?.()
      .then((hosts) => {
        for (const host of hosts) hostNames[host.id] = host.name
      })
      .catch(() => undefined)
    const signedIn = await checkSession(client)
    const me = (globalThis as Record<string, unknown>).__AW_ME__ as { locale?: unknown } | undefined
    const accountLocale = normalizeAwLocale(me?.locale) ?? getAwLocale()
    setAwLocale(accountLocale)
    // `locale` itself depends on remote/configForms, which this plugin
    // provides; injecting it here would deadlock boot. Resolve it lazily once
    // the stock locale entry activates.
    const stockLocale = (): { setLocale(id: string): void } | undefined =>
      ctx.get?.('locale') as { setLocale(id: string): void } | undefined
    const applyStockLocale = (locale: 'zh' | 'en'): boolean => {
      const runtime = stockLocale()
      if (runtime === undefined || typeof runtime.setLocale !== 'function') return false
      try {
        runtime.setLocale(locale)
        return true
      } catch (error) {
        record('locale/set', error)
        return false
      }
    }
    if (!applyStockLocale(accountLocale)) {
      let attempts = 0
      const timer = setInterval(() => {
        attempts += 1
        if (applyStockLocale(accountLocale) || attempts >= 50) clearInterval(timer)
      }, 100)
    }
    mountHostsPanel(client, verification)
    installApprovalLayoutStyles()
    // The stock settings General section also owns a Language row. Keep the
    // account preference authoritative when that surface changes the locale.
    ctx.on?.('locale/change', (snapshot: unknown) => {
      const active = normalizeAwLocale((snapshot as { active?: unknown } | null)?.active)
      if (active === undefined || active === getAwLocale()) return
      setAwLocale(active)
      void (client.setLocale?.(active) ?? Promise.resolve()).catch((error: unknown) => record('locale/persist', error)).finally(() => {
        location.reload()
      })
    })

    const changeLocale = async (next: 'zh' | 'en'): Promise<void> => {
      await client.setLocale?.(next)
      setAwLocale(next)
      applyStockLocale(next)
      // A reload is deliberate: stock and custom surfaces both read the
      // locale at render time, so this avoids a mixed-language frame.
      location.reload()
    }

    // Answerable DSH question notices live in this store; the sheet below is
    // mounted once the sessions service (the decision path) exists.
    const questionSheets = createQuestionSheetStore()
    let remoteRef: { emitApproval(notice: unknown): Promise<void> } | undefined
    const pendingNotices: unknown[] = []
    let sessionsService: AwSessionsService
    let connectionStore: ReturnType<typeof createConnectionStore>
    try {
      // One shared WTP v2 connection for every session plus the connection
      // badge. The v1 realtime socket is deleted; this is the only channel.
      const v2Client = createAwV2Client(client, {
        // A mobile WebView can resume after the 15-minute access cookie expired
        // while the 30-day refresh cookie is still valid. Rotate the access
        // cookie before every socket open and wake the socket on resume.
        beforeConnect: () => client.ensureAuth?.() ?? Promise.resolve(),
      })
      const sessionsOptions = {
        scope: (sessionId: string) => createAgentScope(ctx, sessionId),
        v2Client,
        onNotice: (notice: unknown) => {
          if (remoteRef !== undefined) void remoteRef.emitApproval(notice)
          else pendingNotices.push(notice)
        },
        // A notice that leaves the session's pending list can no longer be
        // answered: close its sheet (a newer revision survives the removal).
        onNoticeResolved: (notice: { sessionId: string; noticeId: string; revision: number }) => {
          questionSheets.remove(notice.sessionId, notice.noticeId, notice.revision)
        },
      }
      sessionsService = createAwSessionsV2(client, sessionsOptions) as unknown as AwSessionsService
      connectionStore = createConnectionStore(v2Client)
      // Open the shared realtime channel at boot (not only on the first session
      // open): the account badge must reflect the real connection state, and live
      // runtime/notice updates can arrive while the sidebar/home screen is shown.
      if (signedIn) void v2Client.connect().catch((error: unknown) => record('v2/connect', error))
      const onResume = (): void => {
        if (typeof document !== "undefined" && document.visibilityState !== "visible") return
        void (async () => {
          await client.ensureAuth?.().catch(() => undefined)
          v2Client.transport.wake(true)
        })()
      }
      window.addEventListener("pageshow", onResume)
      document.addEventListener("visibilitychange", onResume)
    } catch (error) {
      record('createAwSessions', error)
      sessionsService = createEmptySessions()
      connectionStore = createConnectionStore({ connectionState: () => 'offline', onState: () => () => undefined } as unknown as AwV2Client)
    }

    ctx.reflect.provide('sessions', sessionsService)
    activeSessionsService = sessionsService

    const workspacesService = createWorkspaces(sessionsService, client)
    ctx.reflect.provide('workspaces', workspacesService)

    const directoryPicker = createDirectoryPicker()
    // The v2 sessions service also accepts an adapter `responseJson` (question
    // answers); the shared AwSessionsService contract only types the approval
    // decision, hence the structural widening here.
    type NoticeDecision = (
      noticeId: string,
      optionId: string,
      revision: number,
      responseJson?: string,
    ) => Promise<void>
    const v2NoticeDecision = (
      sessionsService as unknown as { decideNotice?: NoticeDecision }
    ).decideNotice
    const decideNotice: NoticeDecision =
      v2NoticeDecision !== undefined
        ? v2NoticeDecision.bind(sessionsService)
        : async () => {
            throw new Error('审批决策接口不可用')
          }
    const remote = createRemote(
      directoryPicker,
      {
        uploadAsset: (file: File) => client.uploadAsset(file),
        decideNotice,
        questionSheets,
        sessions: sessionsService as unknown as {
          scope(sessionId: string): Record<string, unknown> | undefined;
          scopeForNotice?(sessionId: string): Record<string, unknown> | undefined;
          abortDraft?(sessionId: string): void;
          stopSession?(sessionId: string): Promise<void>;
        },
      },
      sessionsService,
    )
    remoteRef = remote as unknown as { emitApproval(notice: unknown): Promise<void> }
    // Notices that arrived before the approval bridge was wired (create-time
    // approvals on a cold boot) are drained here instead of being dropped.
    for (const notice of pendingNotices.splice(0)) void remote.emitApproval(notice)
    // The sheet submits the encoded answer as the `submit` option decision; the
    // connector's DSH adapter validates and answers the waterfall with it.
    const openQuestionSheet = (notice: AwQuestionNoticeView, responseJson: string): Promise<void> =>
      decideNotice(notice.noticeId, 'submit', notice.revision, responseJson)
    mountQuestionSheet(questionSheets, openQuestionSheet)
    ctx.reflect.provide('remote', remote)
    ctx.reflect.provide('remote.directoryPicker', directoryPicker)
    ctx.reflect.provide('remote.settings', remote.settings)
    ctx.reflect.provide('remote.session', remote.session)
    ctx.reflect.provide('remote.toolResults', remote.toolResults)
    ctx.reflect.provide('remote.sessionStatus', remote.sessionStatus)
    // `configForms` is owned by the stock ui-settings entry (it needs
    // `remote.settings` above); do not provide a second, incomplete face here.
    ctx.reflect.provide('connection', createConnection(connectionStore))

    const remoteAccess = createRemoteAccess(ctx)
    ctx.reflect.provide('remoteAccess', remoteAccess.service)
    ctx.slots.provideRoot({
      keyedHooks: { remoteAccess: () => remoteAccess.accessSnapshot },
    })

    // Ambient row badges (harness / host / unread). The row slots are `list`
    // seats declared by the workspace entry; retry until that declaration is
    // live (same early-boot ordering as the main panel).
    let rowAttempts = 0
    const tryRegisterRows = (): void => {
      rowAttempts += 1
      try {
        ctx.slots.register(
          { name: 'sidebar.session.row.trailing', id: 'aw.badges', order: 0, priority: 0 },
          createRowBadges() as never,
        )
      } catch (error) {
        if (rowAttempts < 900) setTimeout(tryRegisterRows, 200)
        else record('slots/sessionRowBadges', error)
      }
    }
    setTimeout(tryRegisterRows, 0)

    // Product branding: replace the vendored "DSH Local Build" badge and fish
    // mark through the sidebar brand slots (no vendor patch needed).
    let brandMarkAttempts = 0
    const tryRegisterBrandMark = (): void => {
      brandMarkAttempts += 1
      try {
        ctx.slots.register({ name: 'sidebar.brand.mark' }, createBrandMark() as never)
      } catch (error) {
        if (brandMarkAttempts < 900) setTimeout(tryRegisterBrandMark, 200)
        else record('slots/brandMark', error)
      }
    }
    setTimeout(tryRegisterBrandMark, 0)
    let brandNameAttempts = 0
    const tryRegisterBrandName = (): void => {
      brandNameAttempts += 1
      try {
        ctx.slots.register({ name: 'sidebar.brand.name' }, createBrandName() as never)
      } catch (error) {
        if (brandNameAttempts < 900) setTimeout(tryRegisterBrandName, 200)
        else record('slots/brandName', error)
      }
    }
    setTimeout(tryRegisterBrandName, 0)
    let accountFooterAttempts = 0
    const tryRegisterAccountFooter = (): void => {
      accountFooterAttempts += 1
      try {
        ctx.slots.register(
          { name: 'sidebar.footer.action', id: 'aw.account', order: 0 },
          createAccountFooter(client, connectionStore, changeLocale, verification) as never,
        )
      } catch (error) {
        if (accountFooterAttempts < 900) setTimeout(tryRegisterAccountFooter, 200)
        else record('slots/accountFooter', error)
      }
    }
    setTimeout(tryRegisterAccountFooter, 0)

    // The frame-wide bottom row is empty by default; seat the verification
    // reminder there so every client (browser, desktop shell, Android WebView)
    // shows it until the account is verified.
    const VerificationBanner = createVerificationNotice(verification, 'banner')
    let verificationAttempts = 0
    const tryRegisterVerificationBanner = (): void => {
      verificationAttempts += 1
      try {
        ctx.slots.register({ name: 'shell.bottom', id: 'aw.verification', order: 0 }, VerificationBanner as never)
      } catch (error) {
        if (verificationAttempts < 900) setTimeout(tryRegisterVerificationBanner, 200)
        else record('slots/verificationBanner', error)
      }
    }
    setTimeout(tryRegisterVerificationBanner, 0)

    // The stock hero paints a DSH fish through this slot; use the AW mark.
    const HeroBrandMark = (): unknown => createElement(createBrandMark() as never, { size: 34 } as never)
    let heroMarkAttempts = 0
    const tryRegisterHeroMark = (): void => {
      heroMarkAttempts += 1
      try {
        ctx.slots.register({ name: 'conversation.hero.brand.mark' }, HeroBrandMark as never)
      } catch (error) {
        if (heroMarkAttempts < 900) setTimeout(tryRegisterHeroMark, 200)
        else record('slots/heroBrandMark', error)
      }
    }
    setTimeout(tryRegisterHeroMark, 0)

    // Stock hero/composer harness picker. DSH has one agent per Host; AW can
    // target a different Harness, so the choice lives in the composer's left
    // slot for a new session and feeds `client.selectHost` for the next create.
    // Existing sessions show only the model control there; their Harness name
    // is rendered in the composer dock footer next to the turn/step counter.
    const HarnessPicker = createHarnessPicker(client, sessionsService)
    let harnessAttempts = 0
    const tryRegisterHarnessPicker = (): void => {
      harnessAttempts += 1
      try {
        ctx.slots.register(
          {
            name: 'conversation.input.left',
            id: 'aw.harness',
            order: 0,
            priority: 0,
            inject: (sessionId?: string) => ({ sessionId }),
          },
          HarnessPicker as never,
        )
      } catch (error) {
        if (harnessAttempts < 900) setTimeout(tryRegisterHarnessPicker, 200)
        else record('slots/harnessPicker', error)
      }
    }
    setTimeout(tryRegisterHarnessPicker, 0)

    const HarnessFooter = createHarnessFooter(sessionsService)
    let harnessFooterAttempts = 0
    const tryRegisterHarnessFooter = (): void => {
      harnessFooterAttempts += 1
      try {
        ctx.slots.register(
          {
            name: 'conversation.composer.dock',
            id: 'aw.harness-footer',
            order: 0,
            priority: 0,
            inject: (sessionId?: string) => ({ sessionId }),
          },
          HarnessFooter as never,
        )
      } catch (error) {
        if (harnessFooterAttempts < 900) setTimeout(tryRegisterHarnessFooter, 200)
        else record('slots/harnessFooter', error)
      }
    }
    setTimeout(tryRegisterHarnessFooter, 0)

    // The stock plus button only toggles the command menu, which AW does not
    // populate. Make it open the stock file input instead so image/file
    // attachments are reachable on phones (the input is what drag/paste uses).
    const openComposerFilePicker = (event: MouseEvent): void => {
      const target = event.target
      if (!(target instanceof Element)) return
      const button = target.closest('button')
      if (button === null) return
      const label = button.getAttribute('aria-label') ?? ''
      if (!label.includes('添加文件') && !/add (a )?files?/i.test(label)) return
      const composer = button.closest('[data-slot="conversation.composer"]')
      const input =
        composer?.querySelector('input[type="file"]') ?? document.querySelector('input[type="file"]')
      if (!(input instanceof HTMLInputElement)) return
      // The Android/iOS picker only allows multiple files when the input
      // carries the attribute; force it here so every platform's chooser opens
      // in multi-select mode (the stock input has it, but a re-render or an
      // older shell may have dropped it).
      input.setAttribute('multiple', '')
      input.multiple = true
      event.preventDefault()
      event.stopPropagation()
      input.click()
    }
    document.addEventListener('click', openComposerFilePicker, true)

    // Deep link `/s/<id>`: stock has no URL router of its own, so drive its
    // workspace service once it activates. The service reads the session list
    // asynchronously, hence the short retry loop instead of a single call.
    const openUiSession = (sessionId: string): void => {
      let attempts = 0
      const attempt = (): void => {
        attempts += 1
        const uiWorkspace = ctx.get?.('uiWorkspace') as { openSession?: (id: string) => void } | undefined
        if (typeof uiWorkspace?.openSession === 'function') {
          const openResolved = (resolvedId: string): void => {
            try {
              uiWorkspace.openSession?.(resolvedId)
            } catch (error) {
              record('route/openSession', error)
            }
          }
          // A migrated session can be addressed by its legacy (ACP) id. The
          // Server follows session aliases in GET /sessions/{id}; rewrite the
          // deep link to the canonical id before the stock workspace looks it up
          // in its session store.
          void fetch(`/api/v1/sessions/${encodeURIComponent(sessionId)}`, {
            credentials: 'include',
            headers: { Accept: 'application/json' },
          })
            .then(async (response) => (response.ok ? ((await response.json()) as { id?: unknown }) : null))
            .then((body) => {
              const canonical = typeof body?.id === 'string' ? body.id.trim() : ''
              if (canonical !== '' && canonical !== sessionId) {
                window.history.replaceState(
                  window.history.state,
                  '',
                  `/s/${encodeURIComponent(canonical)}${window.location.search}${window.location.hash}`,
                )
                publishRoute()
                openResolved(canonical)
                return
              }
              openResolved(sessionId)
            })
            .catch(() => openResolved(sessionId))
          return
        }
        if (attempts < 900) setTimeout(attempt, 200)
      }
      setTimeout(attempt, 0)
    }
    const initialSessionId = parseSessionId(location.pathname)
    if (initialSessionId !== null && initialSessionId !== '') openUiSession(initialSessionId)
    globalThis.addEventListener('popstate', () => {
      const sessionId = parseSessionId(location.pathname)
      if (sessionId !== null && sessionId !== '') openUiSession(sessionId)
    })

    publishRoute()
    globalThis.addEventListener('popstate', publishRoute)

    if (!signedIn) return
  } catch (error) {
    record('apply', error)
    showFatal('Waystation 客户端服务启动失败', String(error))
    throw error
  }
}

const plugin = { apply, inject: ['slots'] }

export { apply }
export const inject = ['slots']
export default plugin
