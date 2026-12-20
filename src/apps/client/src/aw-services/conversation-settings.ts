import type { PluginContext } from './types'
import { noopDisposer } from './misc'

export const CONVERSATION_SETTINGS_NS = 'ui-conversation'
export const BUSY_ENTER_STORAGE = 'waystation.settings.ui-conversation'
export const CHAT_SETTINGS_NS = 'ui-chat'
export const CHAT_SETTINGS_STORAGE = 'waystation.settings.ui-chat'
// Serialized schemastery union used by the stock settings form.
export const BUSY_ENTER_SCHEMA = {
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

export type BusyEnter = 'queue' | 'steer'
export type FoldedReplies = 'all' | 'final'
export type CollapseTiming = 'completion' | 'next-input'
export type TranscriptViewMode = 'compact' | 'standard' | 'detailed' | 'verbose'
export type PerformanceUsage = 'compact' | 'detailed'
export type LinkOpening = 'sidebar' | 'new-tab'

export interface ChatSettingsState {
  foldedReplies: FoldedReplies
  collapseTiming: CollapseTiming
  transcriptView: TranscriptViewMode
  performanceUsage: PerformanceUsage
  linkOpening: LinkOpening
  revision: number
}

export const CHAT_SETTINGS_DEFAULTS = {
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
export const CHAT_SETTINGS_SCHEMA = {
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

export function readConversationSettings(): { busyEnter: BusyEnter; revision: number } {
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

export function conversationSettingsView(): Record<string, unknown> {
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

export function readChatSettings(): ChatSettingsState {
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

export function chatSettingsView(): Record<string, unknown> {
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

export function saveChatSettings(next: ChatSettingsState): void {
  try {
    localStorage.setItem(CHAT_SETTINGS_STORAGE, JSON.stringify(next))
  } catch {
    // The in-memory response still carries the accepted value for this page.
  }
}

export let awPluginCtx: PluginContext | undefined
export let stockConversationForm: { set?(field: string, value: unknown): unknown } | undefined

/** Bind the plugin context used to reach stock configForms lazily. */
export function setAwPluginContext(ctx: PluginContext): void {
  awPluginCtx = ctx
}

export function setBusyEnterSetting(value: BusyEnter): void {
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

export function createConversationSettings() {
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
