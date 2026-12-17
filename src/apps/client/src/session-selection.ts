/** Shared "currently opened AW session" selection for the fused client. */
type Listener = () => void

let current: string | null = null
const listeners = new Set<Listener>()

export function setActiveSession(sessionId: string | null): void {
  if (current === sessionId) return
  current = sessionId
  for (const listener of listeners) listener()
}

export function getActiveSession(): string | null {
  return current
}

export function subscribeActiveSession(listener: Listener): () => void {
  listeners.add(listener)
  return () => {
    listeners.delete(listener)
  }
}
