import { createSnapshotStore } from '@deepseek-ai/dsh-client-store'
import type { AwClient, AwHarnessCatalog } from '../services/aw-client'
import { dedupeNativeAcpHarnesses } from './brand'
import { record } from './core'
import type { createAwClient } from '../services/aw-client'

export const harnessTargets = createSnapshotStore<{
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
export interface AwNewSessionPrefs {
  readonly target?: string
  readonly selections?: Record<string, AwStoredSelection>
}
export interface AwStoredSelection {
  readonly model?: string
  readonly reasoningEffort?: string
  readonly permissionMode?: string
}
export const NEW_SESSION_PREFS_KEY = 'waystation.newSessionPrefs'
export function readNewSessionPrefs(): AwNewSessionPrefs {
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
export function writeNewSessionPrefs(next: AwNewSessionPrefs): void {
  if (typeof localStorage === 'undefined') return
  try {
    localStorage.setItem(NEW_SESSION_PREFS_KEY, JSON.stringify(next))
  } catch {
    // Storage may be unavailable (private mode); defaults then stay in memory.
  }
}
/** Remember the Harness target (host + harness) chosen for the next new session. */
export function rememberNewSessionTarget(target: string): void {
  if (target === '') return
  writeNewSessionPrefs({ ...readNewSessionPrefs(), target })
}
/** Saved model/effort/permission for one Harness target, or an empty object. */
export function savedNewSessionSelection(target: string): AwStoredSelection {
  if (target === '') return {}
  return readNewSessionPrefs().selections?.[target] ?? {}
}
/** Remember the model configuration chosen for one Harness target. */
export function rememberNewSessionSelection(target: string, selection: AwStoredSelection): void {
  if (target === '') return
  const prefs = readNewSessionPrefs()
  writeNewSessionPrefs({
    ...prefs,
    selections: { ...(prefs.selections ?? {}), [target]: { ...selection } },
  })
}

export async function loadHarnessTargets(client: ReturnType<typeof createAwClient>): Promise<void> {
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

export async function refreshHarnessCatalogs(client: AwClient, refresh = false): Promise<void> {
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
