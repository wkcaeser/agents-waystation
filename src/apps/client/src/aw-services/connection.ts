import { createSnapshotStore } from '@deepseek-ai/dsh-client-store'
import type { AwV2Client } from '../services/aw-v2-client'

export function connectionLabel(state: string): string {
  return state === 'online' ? 'connected' : state === 'connecting' ? 'connecting' : state === 'error' ? 'offline' : 'disconnected'
}

/** Shared connection-state store fed by the single v2 realtime socket. */
export function createConnectionStore(v2: AwV2Client) {
  const store = createSnapshotStore<string>(connectionLabel(v2.connectionState()))
  v2.onState((state, detail) => {
    const next = detail === 'unauthorized' ? 'unauthorized' : connectionLabel(state)
    if (store.getSnapshot() !== next) store.set(next)
  })
  return store
}

export function createConnection(store: ReturnType<typeof createConnectionStore>) {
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
