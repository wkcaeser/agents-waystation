import { createSnapshotStore } from '@deepseek-ai/dsh-client-store'
import type { AwSessionsService, SessionListState, SessionRetainInfo } from '../services/aw-sessions-contract'

export function createEmptySessions(): AwSessionsService {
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
