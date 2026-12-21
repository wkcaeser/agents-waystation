import { describe, expect, it } from 'vitest'
import {
  RESUME_FORCE_WAKE_MS,
  initialHiddenAt,
  planOnlineResume,
  planPageShowResume,
  planVisibilityResume,
} from './resume-policy'

describe('resume wake policy', () => {
  it('leaves a healthy socket alone after a short background spell', () => {
    expect(planVisibilityResume({ hiddenForMs: 1_000, online: true })).toBe('none')
    expect(planVisibilityResume({ hiddenForMs: 0, online: true })).toBe('none')
  })

  it('force-replaces after a long hidden period that may have half-open sockets', () => {
    expect(planVisibilityResume({ hiddenForMs: RESUME_FORCE_WAKE_MS, online: true })).toBe('force-wake')
    expect(planVisibilityResume({ hiddenForMs: RESUME_FORCE_WAKE_MS + 1, online: true })).toBe('force-wake')
  })

  it('uses a non-forced wake when the socket is already offline', () => {
    expect(planVisibilityResume({ hiddenForMs: 250, online: false })).toBe('wake')
  })

  it('resumes only bfcache pageshow restores, never the initial boot', () => {
    expect(planPageShowResume(false)).toBe('none')
    expect(planPageShowResume(true)).toBe('force-wake')
  })

  it('wakes non-forced when the browser reports the network is back', () => {
    expect(planOnlineResume(true)).toBe('none')
    expect(planOnlineResume(false)).toBe('wake')
  })

  it('seeds the hidden timestamp when the page is opened hidden (background tab)', () => {
    expect(initialHiddenAt('hidden', 1234)).toBe(1234)
    expect(initialHiddenAt('visible', 1234)).toBeNull()
    expect(initialHiddenAt(undefined, 1234)).toBeNull()
    // A background-opened tab becoming visible after the long-hidden threshold
    // must force-replace the socket even though no earlier hidden event fired.
    const hiddenAt = initialHiddenAt('hidden', 1_000)
    const hiddenForMs = hiddenAt === null ? 0 : 90_000 - hiddenAt
    expect(planVisibilityResume({ hiddenForMs, online: true })).toBe('force-wake')
  })
})
