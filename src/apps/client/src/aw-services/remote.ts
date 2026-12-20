import type { AwSessionsService } from '../services/aw-sessions-contract'
import { record } from './core'
import { createConversationSettings } from './conversation-settings'
import { createDirectoryPicker, emptyRpc, noopDisposer } from './misc'
import type { RemoteApprovalListener, RemoteApprovalOptions } from './question-types'
import { chooseNoticeOption } from './question-types'
import { hideApprovalStop, showApprovalStop } from './approval-stop'
import { createSessionEvents, createSessionStatus, createToolResultsWatch } from './session-status'
import type { RemoteStreamOptions } from './remote-stream'
import { createRemoteStream } from './remote-stream'
import type { PluginContext } from './types'
import { noticeFromAwClient } from '../services/aw-approvals'

export function createRemote(
  directoryPicker: ReturnType<typeof createDirectoryPicker>,
  approval?: RemoteApprovalOptions,
  sessionsService?: AwSessionsService,
) {
  const approvalListeners = new Set<RemoteApprovalListener>();
  const emittedApprovals = new Set<string>();
  const sessionStatus = createSessionStatus(sessionsService);
  const sessionEvents = createSessionEvents(sessionsService);
  const watchToolResults = createToolResultsWatch(sessionsService);
  // AW runtime transitions are derived from the catalog rows (the v2 sessions
  // service already calls `syncListRunning` on live runtime frames). The
  // subscription is created only while at least one listener is attached and
  // torn down with the last one.
  const statusListeners = new Set<(sessionId: string, running: boolean) => void>();
  let runningState: Map<string, boolean> | undefined;
  let disposeRunning: (() => void) | undefined;
  const collectRunning = (): Map<string, boolean> => {
    const next = new Map<string, boolean>();
    const snapshot = sessionsService?.list.getSnapshot();
    if (snapshot === undefined) return next;
    for (const id of snapshot.ids) {
      const row = snapshot.byId[id];
      if (row !== undefined) next.set(id, row.running === true);
    }
    return next;
  };
  const stopRunningWatch = (): void => {
    disposeRunning?.();
    disposeRunning = undefined;
    runningState = undefined;
  };
  const dispatchRunning = (sessionId: string, running: boolean): void => {
    for (const listener of [...statusListeners]) {
      try {
        listener(sessionId, running);
      } catch (error) {
        record('remote.$on(api-session/status)', error);
      }
    }
  };
  const ensureRunningWatch = (): void => {
    if (sessionsService === undefined || disposeRunning !== undefined) return;
    runningState = collectRunning();
    disposeRunning = sessionsService.list.subscribe(() => {
      const previous = runningState ?? new Map<string, boolean>();
      const next = collectRunning();
      runningState = next;
      for (const [id, running] of next) {
        if (previous.get(id) === running) continue;
        dispatchRunning(id, running);
      }
    });
  };
  // The composer's busy-Enter preference is a real AW-owned setting. Serving
  // the `ui-conversation` namespace makes the stock Settings row writable and
  // keeps the client-core submission policy in sync with the chosen behavior.
  const settings = createConversationSettings();
  const session = {
    ...emptyRpc,
    openWorkspacePath: async () => unavailableResult('openWorkspacePath'),
    workspacePathApplications: async () => unavailableResult('workspacePathApplications'),
    canOpenWorkspacePath: async () => unavailableResult('canOpenWorkspacePath'),
    modelCatalog: async () => unavailableResult('modelCatalog'),
    initializeDefaultModel: async () => unavailableResult('initializeDefaultModel'),
    control: () => createIdleStream(),
    follow: () => createIdleStream(),
    events: sessionEvents,
  }
  const toolResults = {
    watch: watchToolResults,
  }
  return {
    $host: {
      home: '',
      isLoopback: location.hostname === '127.0.0.1' || location.hostname === 'localhost',
      platform: 'web',
    },
    $on: (event: string, listener: (...args: unknown[]) => unknown) => {
      if (event === 'api-session/status') {
        const registered = listener as unknown as (sessionId: string, running: boolean) => void;
        statusListeners.add(registered);
        ensureRunningWatch();
        return () => {
          statusListeners.delete(registered);
          if (statusListeners.size === 0) stopRunningWatch();
        };
      }
      if (event === 'approval/request' && approval !== undefined) {
        const registered = listener as unknown as RemoteApprovalListener;
        approvalListeners.add(registered);
        return () => {
          approvalListeners.delete(registered);
        };
      }
      return noopDisposer();
    },
    $stream: <Item,>(options: RemoteStreamOptions<Item>) => createRemoteStream(options),
    /**
     * Deliver one AW Notice to the stock approval waterfall. The listener runs
     * with the session's Agent scope as `this` (ui-approval resolves the
     * session through `sessions.scopeOf(owner)`), returns `allowed-once` /
     * `rejected`, and we translate that into the WTP `respond_notice` command.
     */
    emitApproval: async (raw: unknown): Promise<void> => {
      if (approval === undefined) return;
      const notice = noticeFromAwClient(raw as never);
      if (notice.status !== 'open') return;
      // A DSH `ask_user_question` notice is answered through the AW question
      // sheet, never the stock approve/reject card: the card has no free-form
      // answer path and would decide the notice with an unrelated option.
      // An unparseable question payload is intentionally left unanswered here
      // so the session's waiting_input reminder stays the fallback.
      if (notice.kind.trim().toLowerCase() === 'question') {
        approval.questionSheets?.offer(raw);
        return;
      }
      const sessionId = notice.sessionId ?? '';
      const scope =
        (sessionId !== '' ? approval.sessions.scope(sessionId) : undefined) ??
        approval.sessions.scopeForNotice?.(sessionId) ??
        approval.sessions.scopeForNotice?.('');
      if (scope === undefined) return;
      const effectiveSessionId = sessionId || String((scope as { sessionId?: unknown }).sessionId ?? '');
      const key = `${notice.noticeId}:${notice.revision}`;
      if (emittedApprovals.has(key)) return;
      emittedApprovals.add(key);
      const decideNotice = approval.decideNotice;
      const details = (notice.details ?? {}) as Record<string, unknown>;
      const request: Record<string, unknown> = {
        kind: 'approval/request',
        sessionId: effectiveSessionId,
        requestKey: key,
        toolName: String(details.toolName ?? details.name ?? notice.kind ?? 'approval'),
        reason: notice.body || notice.title,
        notice,
        answer: async (outcome: string) => {
          const optionId = chooseNoticeOption(notice, outcome);
          if (optionId !== '') await decideNotice(notice.noticeId, optionId, notice.revision)
          return { kind: 'decided', notice, attempts: 1 };
        },
      };
      showApprovalStop(async () => {
        // The stock approval card owns the pending waterfall. Clicking its
        // Reject resolves that waterfall (`rejected` below), which denies the
        // notice and cancels the create run. Only fall back to an explicit
        // deny + interrupt when the card is not in the DOM.
        const card = document.querySelector('[data-approval-key]')
        const reject = card === null
          ? undefined
          : [...card.querySelectorAll('button')].find((candidate) => /reject|deny|拒绝/i.test(candidate.textContent ?? ''))
        if (reject !== undefined) {
          reject.click()
          approval.sessions.abortDraft?.(effectiveSessionId)
          await approval.sessions.stopSession?.(effectiveSessionId)
          return
        }
        const deny = chooseNoticeOption(notice, 'rejected')
        if (deny !== '') await decideNotice(notice.noticeId, deny, notice.revision)
        await approval.sessions.stopSession?.(effectiveSessionId)
      });
      const listeners = [...approvalListeners];
      const invoke = async (index: number): Promise<unknown> => {
        const listener = listeners[index];
        if (listener === undefined) return undefined;
        return listener.call(scope, request, () => invoke(index + 1));
      };
      try {
        const outcome = await invoke(0);
        if (typeof outcome !== 'string') return;
        const optionId = chooseNoticeOption(notice, outcome);
        if (optionId === '') return;
        await decideNotice(notice.noticeId, optionId, notice.revision);
        if (outcome === 'rejected') {
          approval.sessions.abortDraft?.(effectiveSessionId);
          await approval.sessions.stopSession?.(effectiveSessionId);
        }
      } catch (error) {
        record('approval/request', error);
      } finally {
        hideApprovalStop();
      }
    },
    directoryPicker,
    session,
    settings,
    sessionStatus,
    toolResults,
    fileUploads: {
      /**
       * DSH uploads generic files through `remote.fileUploads.upload`; AW has
       * one asset store, so the receipt id is the AW asset id used by
       * `sendMessage(assetIds)`.
       */
      upload: async (_sessionId: string, payload: { data: string; name?: string }, _signal?: AbortSignal) => {
        if (approval === undefined) throw new Error('file upload is unavailable');
        const binary = globalThis.atob(payload.data);
        const bytes = new Uint8Array(binary.length);
        for (let index = 0; index < binary.length; index += 1) bytes[index] = binary.charCodeAt(index);
        const name = payload.name ?? 'file';
        const asset = await approval.uploadAsset(new File([bytes], name));
        return {
          receiptId: asset.assetId,
          file: { attachmentId: asset.assetId, name, bytes: bytes.length },
        };
      },
    },
    commands: emptyRpc,
    subagents: emptyRpc,
    workspace: emptyRpc,
  }
}

export function unavailableResult(action: string) {
  return {
    ok: false as const,
    error: {
      code: 'not_implemented',
      message: `AW remote.${action} is not implemented yet`,
      details: {},
    },
  }
}

export function createIdleStream() {
  return {
    [Symbol.asyncIterator]() {
      return { next: () => new Promise<never>(() => {}) }
    },
    close() {},
    cancel() {},
    dispose: async () => {},
  }
}

export function createAgentScope(ctx: PluginContext, sessionId: string): Record<string, unknown> {
  const effect = (body: () => unknown, label?: string): (() => void) => {
    if (typeof ctx.effect === "function") {
      const dispose = ctx.effect(body, label);
      return typeof dispose === "function" ? (dispose as () => void) : () => {};
    }
    const dispose = body();
    return () => {
      if (typeof dispose === "function") (dispose as () => void)();
    };
  };
  /**
   * Resolve a service without the Cordis inject gate. The AW plugin only
   * declares `slots` in its own `inject` list, while session-scoped services
   * (ui-conversation and friends) read `this.ctx.fileUpload`,
   * `this.ctx.get('sessions')`, etc. A real Cordis Agent scope would have the
   * providing fibers' inject declarations; AW's synthetic scope must resolve
   * those services explicitly or Cordis 4.2 throws "cannot get property
   * \"fileUpload\" without inject".
   */
  const rootGet = (name: string): unknown => {
    if (typeof ctx.get === "function") return ctx.get(name);
    try {
      return (ctx as unknown as Record<string, unknown>)[name];
    } catch {
      return undefined;
    }
  };
  // ui-conversation registers one root `conversation` service and resolves a
  // session through `sessions.scope(id).get('conversation')`. Its methods read
  // `this.ctx` via `scopeOf`, so the Agent scope needs a per-session view of
  // the service whose `ctx` is this scope. Without it Stop throws
  // "requires a session scope" and the click is silently swallowed.
  let conversation: Record<string, unknown> | null = null;
  function serviceFor(name: string): unknown {
    if (name !== 'conversation') return rootGet(name);
    if (conversation === null) {
      const root = rootGet('conversation');
      if (root === undefined || root === null || typeof root !== 'object') return undefined;
      const view = Object.create(Object.getPrototypeOf(root)) as Record<string, unknown>;
      Object.assign(view, root as Record<string, unknown>);
      view.ctx = scoped;
      conversation = view;
    }
    return conversation;
  }
  const base: Record<string, unknown> = {
    sessionId,
    effect,
    on: (event: string, listener: (...args: unknown[]) => unknown) => ctx.on?.(event, listener) ?? noopDisposer(),
    inject: (names: string[], callback: (scope: PluginContext) => unknown) => ctx.inject?.(names, callback),
    reflect: ctx.reflect,
    slots: ctx.slots,
    get: serviceFor,
  };
  const scoped = new Proxy(base, {
    get(target, prop, receiver) {
      if (prop in target) return Reflect.get(target, prop, receiver);
      if (typeof prop !== "string") return undefined;
      if (prop === "then" || prop === "toJSON") return undefined;
      const service = rootGet(prop);
      if (service !== undefined) return service;
      // Cordis core members (`emit`, `parallel`, `waterfall`, `logger`, ...)
      // and properties inherited from the plugin context: read them from the
      // root and bind functions to it so `this` stays a real Context.
      try {
        const value = (ctx as unknown as Record<string, unknown>)[prop];
        return typeof value === "function" ? value.bind(ctx) : value;
      } catch {
        return undefined;
      }
    },
    has(target, prop) {
      if (prop in target) return true;
      return typeof prop === "string" && rootGet(prop) !== undefined;
    },
  });
  return scoped;
}
