import { createElement } from 'react'

export const BRAND_VERSION = '0.1.1'

/** Create-capable Host/Harness targets offered by the stock hero composer. */
/** Harnesses whose sessions are already reachable by a native adapter. */
export type HarnessWithIdentity = {
  kind: string
  displayName?: string
  capabilities?: string[]
  enabled?: boolean
}
export function harnessBaseName(harness: HarnessWithIdentity): string {
  return (harness.displayName || harness.kind).replace(/\s*\(ACP\)\s*$/i, '').trim().toLowerCase()
}

/**
 * The ACP adapter is a protocol wrapper around the same agent CLI (for example
 * Claude Code). When the host also exposes a native adapter for that agent and
 * it can discover/create sessions, showing both modes duplicates the same
 * sessions and confuses the Harness picker. Hide the ACP duplicate; ACP-only
 * agents (no native equivalent) stay visible.
 */
export function dedupeNativeAcpHarnesses<T extends HarnessWithIdentity>(harnesses: readonly T[]): T[] {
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

export const HARNESS_LABELS: Record<string, string> = {
  codex: 'Codex',
  claude: 'Claude',
  acp: 'ACP',
  dsh: 'DeepSeek',
}

/** Sidebar brand mark: our own square badge, not the vendored fish logo. */
export function createBrandMark() {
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
export function createBrandName() {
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
