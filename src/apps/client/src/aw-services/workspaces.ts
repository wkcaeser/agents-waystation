import { createSnapshotStore } from '@deepseek-ai/dsh-client-store'
import { t } from '../i18n'
import type { AwClient } from '../services/aw-client'
import type { SessionSummaryRow, AwSessionsService } from '../services/aw-sessions-contract'
import { buildWorkspaceGroups } from '../workspace-groups'
import { getHostFilter, subscribeHostFilter } from './host-filter'
import type { createAwClient } from '../services/aw-client'

export let knownWorkspacePaths: string[] = []

export function createWorkspaces(sessionsService: AwSessionsService, client: ReturnType<typeof createAwClient>) {
  // AW has no Host workspace registry; the browser keeps pins for this page
  // session only (a reload forgets them). Pin order is most-recently-pinned
  // first, matching the Host's `pinnedSessionIds` contract used by the stock
  // workspace rows.
  let pinnedSessionIds: string[] = [];
  const list = createSnapshotStore({
    items: [] as Array<{
      workspaceId: string
      path: string
      title: string
      displayTitle: string
      createdAt: string
      updatedAt: string
      sessionIds: string[]
      view: string
    }>,
    state: 'idle',
    phase: 'pending',
    archivedSessionIds: [] as string[],
    pinnedSessionIds: [] as string[],
    error: null as { code: string; message: string } | null,
  })

  const rebuild = (): void => {
    const snapshot = sessionsService.list.getSnapshot()
    const filter = getHostFilter()
    const refs: Array<{ id: string; cwd: string; host: string }> = []
    for (const id of snapshot.ids) {
      const row = snapshot.byId[id]
      if (row === undefined) continue
      const projection = (row as { projectionValues?: Record<string, unknown> }).projectionValues ?? {}
      if (filter !== null) {
        const hostValue = typeof projection.host === 'string' ? projection.host : ''
        if (hostValue !== filter.id && hostValue !== filter.name) continue
      }
      refs.push({
        id,
        cwd: row.cwd || '(unknown)',
        host: typeof projection.host === 'string' ? projection.host : '',
      })
    }
    const items = buildWorkspaceGroups(refs)
      .map((group) => {
        // DSH's WorkspaceView uses `title`/`createdAt`; `displayTitle` stays for
        // the sidebar row fallback and older projections.
        const createdAt = new Date(
          Math.min(
            ...group.sessionIds.map(
              (id) => (sessionsService.list.getSnapshot().byId[id]?.updatedAt ?? Date.now()),
            ),
          ),
        ).toISOString()
        return {
          workspaceId: `aw:${group.path}`,
          path: group.path,
          title: group.title,
          displayTitle: group.displayTitle,
          createdAt,
          updatedAt: createdAt,
          sessionIds: group.sessionIds,
          view: 'default',
        }
      })
    knownWorkspacePaths = items.map((item) => item.path)
    list.set({
      items,
      state: 'idle',
      phase: snapshot.phase === 'ready' ? 'ready' : 'pending',
      archivedSessionIds: [],
      pinnedSessionIds: pinnedSessionIds.filter((id) => snapshot.byId[id] !== undefined),
      error: null,
    })
  }

  sessionsService.list.subscribe(rebuild)
  subscribeHostFilter(rebuild)
  rebuild()

  const publishPinned = (): void => {
    const current = list.getSnapshot()
    const snapshot = sessionsService.list.getSnapshot()
    list.set({
      ...current,
      pinnedSessionIds: pinnedSessionIds.filter((id) => snapshot.byId[id] !== undefined),
    })
  }

  // Explicit, readable failures for workspace-registry operations AW cannot
  // back with its Server. `remoteAccess.source` already denies these actions,
  // so the stock UI hides their affordances; direct callers still get an
  // Error instead of an undefined TypeError.
  const unsupported = (action: string) => async (..._args: unknown[]): Promise<never> => {
    const error = new Error(
      t(
        `AW Server 不提供工作区注册表，无法执行 ${action}；工作区按会话目录自动分组。`,
        `The AW Server has no workspace registry, so ${action} is unavailable; workspaces are grouped by session directory.`,
      ),
    ) as Error & { code?: string };
    error.code = 'workspace/unsupported';
    throw error;
  }

  const archiveOne = async (sessionId: string): Promise<void> => {
    if (sessionId.startsWith('draft:')) {
      sessionsService.forgetDraft?.(sessionId);
      return;
    }
    await client.archiveSession(sessionId, true);
    sessionsService.forgetDraft?.(sessionId);
  }

  return {
    list,
    initializeDefault: async () => undefined,
    create: unsupported('create'),
    rename: unsupported('rename'),
    delete: unsupported('delete'),
    insertBefore: unsupported('insertBefore'),
    insertSessionBefore: unsupported('insertSessionBefore'),
    archiveSession: async (
      sessionId: string,
      options?: { readonly stopActivity?: boolean },
    ) => {
      if (options?.stopActivity === true) {
        const stop = (
          sessionsService as unknown as { stopSession?(id: string): Promise<void> }
        ).stopSession;
        if (typeof stop === 'function') await stop.call(sessionsService, sessionId);
      }
      await archiveOne(sessionId);
      await sessionsService.refresh();
    },
    archiveAllSessions: async (workspaceId: string): Promise<readonly string[]> => {
      const workspace = list
        .getSnapshot()
        .items.find((item) => item.workspaceId === workspaceId || item.path === workspaceId);
      if (workspace === undefined) {
        const error = new Error(`unknown workspace ${workspaceId}`) as Error & {
          code?: string;
          rpcError?: Record<string, unknown>;
        };
        error.code = 'workspace/not-found';
        error.name = 'WorkspaceArchiveError';
        error.rpcError = {
          code: 'workspace/not-found',
          message: error.message,
          details: { workspaceId },
        };
        throw error;
      }
      const snapshot = sessionsService.list.getSnapshot();
      const running = workspace.sessionIds.filter(
        (id) => snapshot.byId[id]?.running === true,
      );
      if (running.length > 0) {
        // Mirror the Host's refusal shape so the stock UI can explain that
        // running work must be stopped first and archiving nothing.
        const error = new Error(
          `workspace has ${running.length} running session(s): ${running.join(', ')}`,
        ) as Error & { name: string; rpcError?: Record<string, unknown> };
        error.name = 'WorkspaceArchiveError';
        error.rpcError = {
          code: 'workspace/sessions-active',
          message: error.message,
          details: { sessions: running },
        };
        throw error;
      }
      const archived: string[] = [];
      for (const id of workspace.sessionIds) {
        if (id.startsWith('draft:')) {
          sessionsService.forgetDraft?.(id);
          continue;
        }
        await archiveOne(id);
        archived.push(id);
      }
      await sessionsService.refresh();
      return archived;
    },
    unarchiveSession: async (sessionId: string) => {
      await client.archiveSession(sessionId, false)
      await sessionsService.refresh()
    },
    pinSession: async (sessionId: string) => {
      if (typeof sessionId !== 'string' || sessionId === '') return;
      pinnedSessionIds = [sessionId, ...pinnedSessionIds.filter((id) => id !== sessionId)];
      publishPinned();
    },
    unpinSession: async (sessionId: string) => {
      pinnedSessionIds = pinnedSessionIds.filter((id) => id !== sessionId);
      publishPinned();
    },
  }
}
