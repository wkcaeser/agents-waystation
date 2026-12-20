export type HostFilter = { id: string; name: string } | null
export let hostFilter: HostFilter = null
export const hostFilterListeners = new Set<() => void>()

export function setHostFilter(next: HostFilter): void {
  hostFilter = next
  for (const listener of hostFilterListeners) listener()
}

export function subscribeHostFilter(listener: () => void): () => void {
  hostFilterListeners.add(listener)
  return () => {
    hostFilterListeners.delete(listener)
  }
}

export function getHostFilter(): HostFilter {
  return hostFilter
}
