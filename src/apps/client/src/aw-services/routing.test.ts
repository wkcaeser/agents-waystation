import { afterEach, describe, expect, it, vi } from 'vitest'
import { getActiveSession, setActiveSession } from '../session-selection'
import {
  isRoutableSessionId,
  parseSessionId,
  planSessionRoute,
  sessionPath,
  sessionRouteUrl,
} from './route-helpers'
import {
  activatePickerHistoryGuard,
  armPickerHistoryRewind,
  resetPickerHistoryGuardForTests,
} from './picker-history'
import { startRouteSync } from './route-sync'

function publishActive(): () => void {
  return () => {
    setActiveSession(parseSessionId(location.pathname))
  }
}

async function flush(): Promise<void> {
  for (let index = 0; index < 12; index += 1) await Promise.resolve()
}

function fakeSelection(initial: string | undefined) {
  let snapshot: { sessionId?: string } = initial === undefined ? {} : { sessionId: initial }
  const listeners = new Set<() => void>()
  return {
    getSnapshot: () => snapshot,
    subscribe: (listener: () => void) => {
      listeners.add(listener)
      return () => {
        listeners.delete(listener)
      }
    },
    set(sessionId?: string) {
      snapshot = sessionId === undefined || sessionId === '' ? {} : { sessionId }
      for (const listener of [...listeners]) listener()
    },
  }
}

function fakeBrowser(initialUrl: string) {
  const parse = (url: string) => {
    const parsed = new URL(url, 'http://localhost')
    return { pathname: parsed.pathname, search: parsed.search, hash: parsed.hash }
  }
  const start = parse(initialUrl)
  const location = { ...start }
  let entries: Array<{ url: string; state: unknown }> = [
    { url: start.pathname + start.search + start.hash, state: null },
  ]
  let index = 0
  const apply = (entry: { url: string }): void => {
    const parsed = parse(entry.url)
    location.pathname = parsed.pathname
    location.search = parsed.search
    location.hash = parsed.hash
  }
  const history = {
    get state() {
      return entries[index]!.state
    },
    pushState(state: unknown, _title: string, url: string) {
      const parsed = parse(url)
      const nextUrl = parsed.pathname + parsed.search + parsed.hash
      entries = entries.slice(0, index + 1)
      entries.push({ url: nextUrl, state })
      index = entries.length - 1
      apply(entries[index]!)
    },
    replaceState(state: unknown, _title: string, url: string) {
      const parsed = parse(url)
      entries[index] = { url: parsed.pathname + parsed.search + parsed.hash, state }
      apply(entries[index]!)
    },
  }
  const listeners = new Map<string, Set<(...args: unknown[]) => void>>()
  const window = {
    history,
    addEventListener(type: string, listener: (...args: unknown[]) => void) {
      let set = listeners.get(type)
      if (set === undefined) {
        set = new Set()
        listeners.set(type, set)
      }
      set.add(listener)
    },
    removeEventListener(type: string, listener: (...args: unknown[]) => void) {
      listeners.get(type)?.delete(listener)
    },
    dispatch(type: string, event?: unknown) {
      for (const listener of [...(listeners.get(type) ?? [])]) listener(event)
    },
  }
  return {
    window,
    location,
    history,
    entries: () => entries,
    index: () => index,
    dispatchPopState: () => window.dispatch('popstate'),
    back() {
      if (index <= 0) return
      index -= 1
      apply(entries[index]!)
      window.dispatch('popstate')
    },
    forward() {
      if (index + 1 >= entries.length) return
      index += 1
      apply(entries[index]!)
      window.dispatch('popstate')
    },
  }
}

function intentTarget(marks: { sidebar?: boolean; control?: boolean; input?: boolean } = {}) {
  const target = {
    tagName: marks.input === true ? 'INPUT' : 'DIV',
    closest(selector: string) {
      if (selector.includes('sidebar') || selector.includes('aside')) return marks.sidebar === true ? target : null
      if (selector.includes('contenteditable')) return null
      if (
        selector.includes('data-row-key') ||
        selector.includes('treeitem') ||
        selector.includes('button') ||
        selector.includes('option') ||
        selector.includes('a[href]')
      ) {
        return marks.control === true ? target : null
      }
      return null
    },
  }
  return target
}

const selectionIntentTarget = intentTarget({ sidebar: true, control: true })
const composerIntentTarget = intentTarget()
const mainPaneIntentTarget = intentTarget({ control: true })
const sidebarSearchInputTarget = intentTarget({ sidebar: true, input: true })

afterEach(() => {
  vi.unstubAllGlobals()
  setActiveSession(null)
  resetPickerHistoryGuardForTests()
})

describe('pure session route helpers', () => {
  it('parses canonical and trailing-slash session paths only', () => {
    expect(parseSessionId('/s/abc')).toBe('abc')
    expect(parseSessionId('/s/abc/')).toBe('abc')
    expect(parseSessionId('/s/a%20b')).toBe('a b')
    expect(parseSessionId('/s/a%2Fb')).toBe('a/b')
    expect(parseSessionId('/s/')).toBeNull()
    expect(parseSessionId('/s/a/b')).toBeNull()
    expect(parseSessionId('/')).toBeNull()
    expect(parseSessionId('/settings')).toBeNull()
    expect(parseSessionId('/s/%E0%A4%A')).toBe('%E0%A4%A')
  })

  it('only treats durable, non-draft ids as routable', () => {
    expect(isRoutableSessionId('abc')).toBe(true)
    expect(isRoutableSessionId(' draft:123 ')).toBe(false)
    expect(isRoutableSessionId('draft:123')).toBe(false)
    expect(isRoutableSessionId('')).toBe(false)
    expect(isRoutableSessionId('   ')).toBe(false)
    expect(isRoutableSessionId(null)).toBe(false)
    expect(isRoutableSessionId(42)).toBe(false)
  })

  it('builds encoded session paths and preserves query/hash', () => {
    expect(sessionPath('abc')).toBe('/s/abc')
    expect(sessionPath('a/b c')).toBe('/s/a%2Fb%20c')
    expect(sessionRouteUrl('/s/x', { search: '?bootAudit=1', hash: '#top' })).toBe('/s/x?bootAudit=1#top')
    expect(sessionRouteUrl('/s/x', null)).toBe('/s/x')
  })

  it('plans push for switching sessions and no-op for the current one', () => {
    expect(planSessionRoute('/', 'abc')).toEqual({ pathname: '/s/abc', method: 'push' })
    expect(planSessionRoute('/s/old', 'new')).toEqual({ pathname: '/s/new', method: 'push' })
    expect(planSessionRoute('/s/abc', 'abc')).toEqual({ pathname: '/s/abc', method: 'none' })
    expect(planSessionRoute('/s/abc/', 'abc')).toEqual({ pathname: '/s/abc/', method: 'none' })
    expect(planSessionRoute('/s/a%2Fb', 'a/b')).toEqual({ pathname: '/s/a%2Fb', method: 'none' })
  })

  it('returns to / only when clearing a session selection away from a session URL', () => {
    expect(planSessionRoute('/s/abc', null)).toEqual({ pathname: '/', method: 'push' })
    expect(planSessionRoute('/s/abc', '')).toEqual({ pathname: '/', method: 'push' })
    expect(planSessionRoute('/s/abc', undefined)).toEqual({ pathname: '/', method: 'push' })
    expect(planSessionRoute('/', null)).toEqual({ pathname: '/', method: 'none' })
    expect(planSessionRoute('/settings', null)).toEqual({ pathname: '/settings', method: 'none' })
  })

  it('never writes ephemeral draft ids into the URL', () => {
    expect(planSessionRoute('/s/abc', 'draft:123')).toEqual({ pathname: '/s/abc', method: 'none' })
    expect(planSessionRoute('/', 'draft:123')).toEqual({ pathname: '/', method: 'none' })
  })
})

describe('startRouteSync: stock selection ↔ URL', () => {
  it('opens link canonicalisation', async () => {
    // pure route only; kept separate from DOM sync tests below.
    expect(sessionRouteUrl('/s/legacy', { search: '?x=1', hash: '#h' })).toBe('/s/legacy?x=1#h')
  })

  it('canonicalises a legacy deep link and pushes sidebar session switches', async () => {
    const selection = fakeSelection('restored')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
      clearMain: vi.fn(),
    }
    const browser = fakeBrowser('/s/legacy?x=1#h')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    const errors: string[] = []
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: async (id: string) => (id === 'legacy' ? 'canonical' : id),
      onError: (scope, error) => errors.push(`${scope}:${String(error)}`),
    })
    // The deep link selects the alias immediately; canonicalisation follows.
    expect(getActiveSession()).toBe('legacy')
    await flush()
    expect(workspace.openSession).toHaveBeenCalledWith('canonical')
    expect(browser.location.pathname).toBe('/s/canonical')
    expect(browser.location.search).toBe('?x=1')
    expect(browser.location.hash).toBe('#h')
    expect(getActiveSession()).toBe('canonical')
    expect(browser.entries()).toHaveLength(1)

    // Sidebar switch: URL follows with pushState, query/hash preserved.
    selection.set('next')
    expect(browser.location.pathname).toBe('/s/next')
    expect(browser.location.search).toBe('?x=1')
    expect(browser.location.hash).toBe('#h')
    expect(browser.entries()).toHaveLength(2)
    expect(getActiveSession()).toBe('next')

    // Switching to the already-open session adds no history entry.
    selection.set('next')
    expect(browser.entries()).toHaveLength(2)

    // Back button: popstate opens the session named by the URL.
    workspace.openSession.mockClear()
    browser.back()
    expect(browser.location.pathname).toBe('/s/canonical')
    await flush()
    expect(workspace.openSession).toHaveBeenCalledWith('canonical')
    expect(getActiveSession()).toBe('canonical')

    // Clearing the selection leaves the session URL for '/', keeping query/hash.
    selection.set(undefined)
    expect(browser.location.pathname).toBe('/')
    expect(browser.location.search).toBe('?x=1')
    expect(browser.location.hash).toBe('#h')
    expect(getActiveSession()).toBeNull()

    // Back again reopens the canonical session from the URL.
    workspace.openSession.mockClear()
    browser.back()
    await flush()
    expect(workspace.openSession).toHaveBeenCalledWith('canonical')
    expect(getActiveSession()).toBe('canonical')
    expect(errors).toEqual([])
    handle.dispose()
  })

  it('replaces / with a restored selection instead of pushing and follows later switches', async () => {
    const selection = fakeSelection('Y')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
    }
    const browser = fakeBrowser('/?bootAudit=1#tip')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: async (id: string) => id,
    })
    await flush()
    expect(browser.location.pathname).toBe('/s/Y')
    expect(browser.location.search).toBe('?bootAudit=1')
    expect(browser.location.hash).toBe('#tip')
    expect(browser.entries()).toHaveLength(1)
    expect(getActiveSession()).toBe('Y')

    selection.set('Z')
    expect(browser.location.pathname).toBe('/s/Z')
    expect(browser.entries()).toHaveLength(2)
    expect(browser.location.search).toBe('?bootAudit=1')
    expect(getActiveSession()).toBe('Z')
    handle.dispose()
  })

  it('popstate to / publishes no session and clears the stock main view when available', async () => {
    const selection = fakeSelection('A')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
      clearMain: vi.fn(() => selection.set(undefined)),
    }
    const browser = fakeBrowser('/s/A')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: async (id: string) => id,
    })
    await flush()
    expect(browser.entries()).toHaveLength(1)
    browser.location.pathname = '/'
    browser.dispatchPopState()
    await flush()
    expect(workspace.clearMain).toHaveBeenCalledTimes(1)
    expect(getActiveSession()).toBeNull()
    handle.dispose()
  })

  it('lets a user selection supersede a deep-link canonical fetch still in flight', async () => {
    const selection = fakeSelection('restored')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
      clearMain: vi.fn(),
    }
    const browser = fakeBrowser('/s/legacy')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    let resolveCanonical: (id: string | null) => void = () => {}
    const canonical = new Promise<string | null>((resolve) => {
      resolveCanonical = resolve
    })
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: () => canonical,
    })
    await flush()
    // The canonical fetch is still pending; the user picks another session.
    browser.window.dispatch('pointerdown', { target: selectionIntentTarget })
    selection.set('other')
    expect(browser.location.pathname).toBe('/s/other')
    expect(getActiveSession()).toBe('other')

    // The late canonical answer must not reopen the abandoned deep link.
    resolveCanonical('canonical')
    await flush()
    expect(workspace.openSession).not.toHaveBeenCalled()
    expect(browser.location.pathname).toBe('/s/other')
    expect(getActiveSession()).toBe('other')
    handle.dispose()
  })

  it('cancels a slow history open when navigating back to the still-selected session', async () => {
    const selection = fakeSelection('current')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
    }
    const browser = fakeBrowser('/s/legacy')
    browser.history.pushState(null, '', '/s/current')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    let resolveCanonical!: (id: string) => void
    const canonical = new Promise<string>((resolve) => {
      resolveCanonical = resolve
    })
    const fetchCanonical = vi.fn(() => canonical)
    const handle = startRouteSync({ getWorkspace: () => workspace, publish: publishActive(), fetchCanonical })

    browser.back()
    await flush()
    expect(fetchCanonical).toHaveBeenCalledWith('legacy')
    // Forward returns to the same session that is still selected; it does not
    // need a new fetch, but must invalidate the outstanding alias lookup.
    browser.forward()
    resolveCanonical('canonical')
    await flush()

    expect(workspace.openSession).not.toHaveBeenCalled()
    expect(browser.location.pathname).toBe('/s/current')
    expect(getActiveSession()).toBe('current')
    expect(selection.getSnapshot().sessionId).toBe('current')
    handle.dispose()
  })

  it('cancels the pending history open when returning to a draft without clearing it', async () => {
    const selection = fakeSelection('draft:input')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
      clearMain: vi.fn(),
    }
    const browser = fakeBrowser('/')
    browser.history.pushState(null, '', '/s/legacy')
    browser.back()
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    let resolveCanonical!: (id: string) => void
    const canonical = new Promise<string>((resolve) => {
      resolveCanonical = resolve
    })
    const fetchCanonical = vi.fn(() => canonical)
    const handle = startRouteSync({ getWorkspace: () => workspace, publish: publishActive(), fetchCanonical })

    browser.forward()
    await flush()
    expect(fetchCanonical).toHaveBeenCalledWith('legacy')
    browser.back()
    resolveCanonical('canonical')
    await flush()

    expect(workspace.clearMain).not.toHaveBeenCalled()
    expect(workspace.openSession).not.toHaveBeenCalled()
    expect(browser.location.pathname).toBe('/')
    expect(getActiveSession()).toBeNull()
    expect(selection.getSnapshot().sessionId).toBe('draft:input')
    handle.dispose()
  })

  it('ignores a late stock workspace restore that is not backed by a user gesture', async () => {
    const selection = fakeSelection('restored')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
      clearMain: vi.fn(),
    }
    const browser = fakeBrowser('/s/legacy')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    let resolveCanonical: (id: string | null) => void = () => {}
    const canonical = new Promise<string | null>((resolve) => {
      resolveCanonical = resolve
    })
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: () => canonical,
    })
    await flush()
    // The stock workspace's restoreSelection runs after attach and picks a
    // different session without any user interaction; it must not cancel the
    // deep link.
    selection.set('restored-other')
    expect(browser.location.pathname).toBe('/s/legacy')

    resolveCanonical('canonical')
    await flush()
    expect(workspace.openSession).toHaveBeenCalledWith('canonical')
    expect(browser.location.pathname).toBe('/s/canonical')
    expect(getActiveSession()).toBe('canonical')
    handle.dispose()
  })

  it('cancels a pending deep link for a user-started draft and cleans the session URL', async () => {
    const selection = fakeSelection('restored')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
      clearMain: vi.fn(),
    }
    const browser = fakeBrowser('/s/legacy?x=1')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    let resolveCanonical: (id: string | null) => void = () => {}
    const canonical = new Promise<string | null>((resolve) => {
      resolveCanonical = resolve
    })
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: () => canonical,
    })
    await flush()
    browser.window.dispatch('pointerdown', { target: selectionIntentTarget })
    selection.set('draft:123')
    expect(browser.location.pathname).toBe('/')
    expect(browser.location.search).toBe('?x=1')

    resolveCanonical('canonical')
    await flush()
    expect(workspace.openSession).not.toHaveBeenCalled()
    expect(browser.location.pathname).toBe('/')
    expect(getActiveSession()).toBeNull()
    handle.dispose()
  })

  it('clears the previous session URL when a draft is selected without a pending route', async () => {
    const selection = fakeSelection('A')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
      clearMain: vi.fn(),
    }
    const browser = fakeBrowser('/s/A?x=1#h')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: async (id: string) => id,
    })
    await flush()
    expect(browser.location.pathname).toBe('/s/A')
    expect(browser.entries()).toHaveLength(1)

    selection.set('draft:123')
    expect(browser.location.pathname).toBe('/')
    expect(browser.location.search).toBe('?x=1')
    expect(browser.location.hash).toBe('#h')
    expect(browser.entries()).toHaveLength(1)
    expect(getActiveSession()).toBeNull()
    handle.dispose()
  })

  it('ignores the model-picker rewind popstate so Apply cannot revive the previous session', async () => {
    const selection = fakeSelection('A')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
      clearMain: vi.fn(),
    }
    const browser = fakeBrowser('/s/A')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: async (id: string) => id,
    })
    await flush()
    selection.set('draft:123')
    expect(browser.location.pathname).toBe('/')

    // Picker opens: same-URL history entry + route-sync suppression guard.
    const release = activatePickerHistoryGuard()
    browser.window.history.pushState({ awPicker: true }, '', browser.location.pathname + browser.location.search)
    expect(browser.entries()).toHaveLength(2)

    // Picker Apply/Cancel rewinds the pushed entry; route-sync must ignore the
    // resulting popstate while the draft remains selected.
    armPickerHistoryRewind()
    release()
    browser.back()
    await flush()
    expect(workspace.openSession).not.toHaveBeenCalled()
    expect(workspace.clearMain).not.toHaveBeenCalled()
    expect(selection.getSnapshot().sessionId).toBe('draft:123')
    expect(browser.location.pathname).toBe('/')
    handle.dispose()
  })

  it('keeps an active draft when popstate lands on / without a picker guard', async () => {
    const selection = fakeSelection('draft:123')
    const workspace = {
      selection,
      openSession: vi.fn(),
      clearMain: vi.fn(),
    }
    const browser = fakeBrowser('/')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: async (id: string) => id,
    })
    await flush()
    browser.dispatchPopState()
    await flush()
    expect(workspace.clearMain).not.toHaveBeenCalled()
    expect(selection.getSnapshot().sessionId).toBe('draft:123')
    handle.dispose()
  })

  it('does not open a URL session while the picker history entry is active', async () => {
    const selection = fakeSelection('A')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
    }
    const browser = fakeBrowser('/s/A')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: async (id: string) => id,
    })
    await flush()
    workspace.openSession.mockClear()
    const release = activatePickerHistoryGuard()
    browser.location.pathname = '/s/B'
    browser.dispatchPopState()
    await flush()
    expect(workspace.openSession).not.toHaveBeenCalled()
    release()
    browser.dispatchPopState()
    await flush()
    expect(workspace.openSession).toHaveBeenCalledWith('B')
    handle.dispose()
  })

  it('cancels the pending deep link when the user clears the selection', async () => {
    const selection = fakeSelection('restored')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
      clearMain: vi.fn(),
    }
    const browser = fakeBrowser('/s/legacy')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    let resolveCanonical: (id: string | null) => void = () => {}
    const canonical = new Promise<string | null>((resolve) => {
      resolveCanonical = resolve
    })
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: () => canonical,
    })
    await flush()
    browser.window.dispatch('pointerdown', { target: selectionIntentTarget })
    selection.set(undefined)
    expect(browser.location.pathname).toBe('/')
    expect(getActiveSession()).toBeNull()

    resolveCanonical('canonical')
    await flush()
    expect(workspace.openSession).not.toHaveBeenCalled()
    expect(browser.location.pathname).toBe('/')
    handle.dispose()
  })

  it('does not let a composer keypress cancel an in-flight deep link', async () => {
    const selection = fakeSelection('restored')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
      clearMain: vi.fn(),
    }
    const browser = fakeBrowser('/s/legacy')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    let resolveCanonical: (id: string | null) => void = () => {}
    const canonical = new Promise<string | null>((resolve) => {
      resolveCanonical = resolve
    })
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: () => canonical,
    })
    await flush()
    browser.window.dispatch('keydown', { target: composerIntentTarget })
    // A stale/restored selection within the gesture time window must still be
    // ignored because the keypress happened in the composer, not a selector.
    selection.set('restored-other')

    resolveCanonical('canonical')
    await flush()
    expect(workspace.openSession).toHaveBeenCalledWith('canonical')
    expect(browser.location.pathname).toBe('/s/canonical')
    expect(getActiveSession()).toBe('canonical')
    handle.dispose()
  })

  it('ignores main-pane tree/link clicks and sidebar search typing for deep-link intent', async () => {
    const selection = fakeSelection('restored')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
      clearMain: vi.fn(),
    }
    const browser = fakeBrowser('/s/legacy')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    let resolveCanonical: (id: string | null) => void = () => {}
    const canonical = new Promise<string | null>((resolve) => {
      resolveCanonical = resolve
    })
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: () => canonical,
    })
    await flush()
    // Main-pane file tree row / anchor click and a sidebar search keypress are
    // not session-selection intent, so a restored selection stays ignored.
    browser.window.dispatch('click', { target: mainPaneIntentTarget })
    browser.window.dispatch('pointerdown', { target: mainPaneIntentTarget })
    browser.window.dispatch('keydown', { target: sidebarSearchInputTarget })
    selection.set('restored-other')

    resolveCanonical('canonical')
    await flush()
    expect(workspace.openSession).toHaveBeenCalledWith('canonical')
    expect(browser.location.pathname).toBe('/s/canonical')
    handle.dispose()
  })

  it('swallows history failures and stops syncing after dispose', async () => {
    const selection = fakeSelection('A')
    const workspace = {
      selection,
      openSession: vi.fn((id: string) => selection.set(id)),
    }
    const browser = fakeBrowser('/s/A')
    vi.stubGlobal('window', browser.window)
    vi.stubGlobal('location', browser.location)
    const handle = startRouteSync({
      getWorkspace: () => workspace,
      publish: publishActive(),
      fetchCanonical: async (id: string) => id,
    })
    await flush()
    vi.spyOn(browser.history, 'pushState').mockImplementation(() => {
      throw new Error('history unavailable')
    })
    expect(() => selection.set('B')).not.toThrow()
    expect(browser.location.pathname).toBe('/s/A')

    handle.dispose()
    vi.restoreAllMocks()
    selection.set('C')
    expect(browser.location.pathname).toBe('/s/A')
    browser.dispatchPopState()
    await flush()
  })
})
