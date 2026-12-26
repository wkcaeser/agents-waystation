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
 *
 * This file is the thin plugin entry: the implementation now lives in the
 * cohesive `./aw-services/*` modules (routing, slot lifecycle, services,
 * harness picker, hosts monitoring, file preview, account/push settings).
 */
import { createElement } from 'react'
import { getAwLocale, normalizeAwLocale, setAwLocale, t } from './i18n'
import { createAwClient } from './services/aw-client'
import { createAwSessionsV2 } from './services/aw-v2-sessions'
import { createAwV2Client, type AwV2Client } from './services/aw-v2-client'
import { createVerificationController } from './services/aw-verification'
import type { AwSessionsService } from './services/aw-sessions-contract'
import { createAccountFooter } from './aw-services/account-footer'
import { installApprovalLayoutStyles } from './aw-services/approval-stop'
import { createBrandMark, createBrandName } from './aw-services/brand'
import { createConnection, createConnectionStore } from './aw-services/connection'
import {
  createSessionAccess,
  type SessionAccessClient,
} from './aw-services/session-access'
import { setAwPluginContext } from './aw-services/conversation-settings'
import { checkSession, record, showFatal } from './aw-services/core'
import { createEmptySessions } from './aw-services/empty-sessions'
import { installFilePreviewLinks, installSidebarRightFileBridge, setActiveSessionsService } from './aw-services/file-preview'
import { createHarnessFooter, createHarnessPicker } from './aw-services/harness-picker'
import { mountHostsPanel } from './aw-services/hosts-panel'
import { createDirectoryPicker } from './aw-services/misc'
import { installSessionTransitionGuard } from './aw-services/session-transition-guard'
import type { PluginContext } from './aw-services/types'
import { createQuestionSheetStore, mountQuestionSheet } from './aw-services/question-sheet'
import type { AwQuestionNoticeView } from './aw-services/question-types'
import { createRemoteAccess } from './aw-services/remote-access'
import { createAgentScope, createRemote } from './aw-services/remote'
import {
  initialHiddenAt,
  planOnlineResume,
  planPageShowResume,
  planVisibilityResume,
} from './aw-services/resume-policy'
import { rememberHostName, createRowBadges } from './aw-services/row-badges'
import { startRouteSync } from './aw-services/routing'
import type { RouteWorkspaceLike } from './aw-services/routing'
import { installSelectionStyles } from './aw-services/selection'
import { installComposerLayoutStyles, installHostMonitorStyles } from './aw-services/styles'
import { registerSlotWhenReady } from './aw-services/slot-lifecycle'
import type { SlotRegistrationHandle } from './aw-services/slot-lifecycle'
import { createVerificationNotice } from './aw-services/verification'
import { createWorkspaces } from './aw-services/workspaces'

async function apply(ctx: PluginContext): Promise<void> {
  try {
    setAwPluginContext(ctx)
    installComposerLayoutStyles()
    installHostMonitorStyles()
    installSelectionStyles()
    installSessionTransitionGuard()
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
        for (const host of hosts) rememberHostName(host.id, host.name)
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
    let sessionAccessClient: SessionAccessClient | undefined
    try {
      // One shared WTP v2 connection for every session plus the connection
      // badge. The v1 realtime socket is deleted; this is the only channel.
      const v2Client = createAwV2Client(client, {
        // A mobile WebView can resume after the 15-minute access cookie expired
        // while the 30-day refresh cookie is still valid. Rotate the access
        // cookie before every socket open and wake the socket on resume.
        beforeConnect: () => client.ensureAuth?.() ?? Promise.resolve(),
      })
      sessionAccessClient = v2Client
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
      // Resume/visibility handling: a healthy socket is left alone on short
      // background spells; only an offline socket or a long hidden period
      // (possible half-open socket) triggers a wake, and only bfcache page
      // restores force-replace the connection. The recovery timer owns the
      // reconnect while an auth-recovery backoff is pending.
      let hiddenAt: number | null = initialHiddenAt(
        typeof document === "undefined" ? undefined : document.visibilityState,
      )
      const resumeAfterAuth = (force: boolean, requireVisible = true): void => {
        void (async () => {
          await client.ensureAuth?.().catch(() => undefined)
          if (requireVisible && typeof document !== "undefined" && document.visibilityState !== "visible") return
          v2Client.wake(force)
        })()
      }
      const onVisibilityChange = (): void => {
        if (typeof document === "undefined") return
        if (document.visibilityState === "hidden") {
          hiddenAt = Date.now()
          return
        }
        if (document.visibilityState !== "visible") return
        const hiddenForMs = hiddenAt === null ? 0 : Date.now() - hiddenAt
        hiddenAt = null
        const action = planVisibilityResume({ hiddenForMs, online: v2Client.isOnline() })
        if (action === "none") return
        resumeAfterAuth(action === "force-wake")
      }
      const onPageShow = (event: PageTransitionEvent): void => {
        const action = planPageShowResume(event.persisted === true)
        if (action === "none") return
        if (typeof document !== "undefined" && document.visibilityState !== "visible") return
        resumeAfterAuth(action === "force-wake")
      }
      const onOnline = (): void => {
        const action = planOnlineResume(v2Client.isOnline())
        if (action === "none") return
        resumeAfterAuth(action === "force-wake", false)
      }
      window.addEventListener("pageshow", onPageShow)
      window.addEventListener("online", onOnline)
      document.addEventListener("visibilitychange", onVisibilityChange)
    } catch (error) {
      record('createAwSessions', error)
      sessionsService = createEmptySessions()
      connectionStore = createConnectionStore({ connectionState: () => 'offline', onState: () => () => undefined } as unknown as AwV2Client)
    }

    ctx.reflect.provide('sessions', sessionsService)
    setActiveSessionsService(sessionsService)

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
            throw new Error(t('审批决策接口不可用', 'The approval decision API is unavailable'))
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

    // Slot registrations use the stock readiness API (`slots.inject`) where
    // available: the slots service runs each registration when its declaration
    // exists and disposes it on undeclare/plugin teardown. A bounded fallback
    // keeps stripped-down harnesses working and records one clear boot error
    // when a slot never appears (previously 900 × 200ms timers per slot).
    const slotHandles: SlotRegistrationHandle[] = []
    const registerSlot = (
      options: Record<string, unknown>,
      component: (props: never) => unknown,
      scope: string,
    ): void => {
      slotHandles.push(
        registerSlotWhenReady(ctx, options, component, {
          scope,
          onError: (scopeName, error) => record(scopeName, error),
        }),
      )
    }

    // Ambient row badges (harness / host / unread).
    registerSlot(
      { name: 'sidebar.session.row.trailing', id: 'aw.badges', order: 0, priority: 0 },
      createRowBadges() as never,
      'slots/sessionRowBadges',
    )

    // Product branding: replace the vendored "DSH Local Build" badge and fish
    // mark through the sidebar brand slots (no vendor patch needed).
    registerSlot({ name: 'sidebar.brand.mark' }, createBrandMark() as never, 'slots/brandMark')
    registerSlot({ name: 'sidebar.brand.name' }, createBrandName() as never, 'slots/brandName')
    registerSlot(
      { name: 'sidebar.footer.action', id: 'aw.account', order: 0 },
      createAccountFooter(client, connectionStore, changeLocale, verification) as never,
      'slots/accountFooter',
    )

    // The frame-wide bottom row is empty by default; seat the verification
    // reminder there so every client (browser, desktop shell, Android WebView)
    // shows it until the account is verified.
    const VerificationBanner = createVerificationNotice(verification, 'banner')
    registerSlot(
      { name: 'shell.bottom', id: 'aw.verification', order: 0 },
      VerificationBanner as never,
      'slots/verificationBanner',
    )

    // The stock hero paints a DSH fish through this slot; use the AW mark.
    const HeroBrandMark = (): unknown => createElement(createBrandMark() as never, { size: 34 } as never)
    registerSlot({ name: 'conversation.hero.brand.mark' }, HeroBrandMark as never, 'slots/heroBrandMark')

    // Stock hero/composer harness picker. DSH has one agent per Host; AW can
    // target a different Harness, so the choice lives in the composer's left
    // slot for a new session and feeds `client.selectHost` for the next create.
    // Existing sessions show only the model control there; their Harness name
    // is rendered in the composer dock footer next to the turn/step counter.
    const HarnessPicker = createHarnessPicker(client, sessionsService)
    registerSlot(
      {
        name: 'conversation.input.left',
        id: 'aw.harness',
        order: 0,
        priority: 0,
        inject: (sessionId?: string) => ({ sessionId }),
      },
      HarnessPicker as never,
      'slots/harnessPicker',
    )

    const HarnessFooter = createHarnessFooter(sessionsService)
    registerSlot(
      {
        name: 'conversation.composer.dock',
        id: 'aw.harness-footer',
        order: 0,
        priority: 0,
        inject: (sessionId?: string) => ({ sessionId }),
      },
      HarnessFooter as never,
      'slots/harnessFooter',
    )

    // Session access in the composer dock, separate from the stock Stop. The
    // fallback is unreachable while the sessions service is empty, but keeps
    // the slot component type-safe when the v2 transport failed to start.
    const SessionAccess = createSessionAccess(
      sessionAccessClient ?? {
        sessionAccess: () =>
          Promise.reject(
            Object.assign(
              new Error(t('实时连接尚未建立，请稍后重试。', 'The realtime connection is not ready yet. Try again.')),
              { code: 'offline' },
            ),
          ),
      },
      sessionsService,
      connectionStore,
    )
    registerSlot(
      {
        name: 'conversation.composer.dock',
        id: 'aw.session-access',
        order: 1,
        priority: 0,
        inject: (sessionId?: string) => ({ sessionId }),
      },
      SessionAccess as never,
      'slots/sessionAccess',
    )

    // One teardown for every AW slot registration: the Cordis effect owns the
    // cleanup and removes every registration/timer when the plugin unloads.
    const disposeSlots = (): void => {
      for (const handle of slotHandles.splice(0)) {
        try {
          handle.dispose()
        } catch (error) {
          record('slots/dispose', error)
        }
      }
    }
    if (typeof ctx.effect === 'function') {
      try {
        ctx.effect(() => disposeSlots, 'aw.services: slot registrations')
      } catch (error) {
        record('slots/effect', error)
      }
    } else {
      ctx.on?.('dispose', disposeSlots)
    }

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

    // Single active-session ↔ URL sync: the stock workspace selection drives
    // `/s/<id>` (pushState/replaceState preserving query/hash), popstate opens
    // the URL's session, legacy aliases are canonicalised, and teardown stops
    // every listener/poll. See aw-services/routing.ts.
    const routeSync = startRouteSync({
      getWorkspace: () => ctx.get?.('uiWorkspace') as RouteWorkspaceLike | undefined,
      onError: (scope, error) => record(scope, error),
    })
    const disposeRouteSync = (): void => {
      try {
        routeSync.dispose()
      } catch (error) {
        record('route/dispose', error)
      }
    }
    if (typeof ctx.effect === 'function') {
      try {
        ctx.effect(() => disposeRouteSync, 'aw.services: route sync')
      } catch (error) {
        record('route/effect', error)
      }
    } else {
      ctx.on?.('dispose', disposeRouteSync)
    }

    if (!signedIn) return
  } catch (error) {
    record('apply', error)
    showFatal(t('Waystation 客户端服务启动失败', 'Waystation client services failed to start'), String(error))
    throw error
  }
}

const plugin = { apply, inject: ['slots'] }

export { apply }
export const inject = ['slots']
export default plugin
