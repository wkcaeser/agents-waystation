import { record } from './core'
import { noopDisposer } from './misc'
import type { PluginContext } from './types'
import { createSnapshotStore } from '@deepseek-ai/dsh-client-store'

export function installAccessEffect(callback: () => unknown): () => void {
  const disposers: Array<() => unknown> = [];
  let iterator: Iterator<unknown> | undefined;
  let disposed = false;
  const release = (): void => {
    for (const disposer of disposers.splice(0).reverse()) {
      try {
        const result = disposer();
        if (
          result !== null
          && result !== undefined
          && typeof (result as PromiseLike<unknown>).then === 'function'
        ) {
          void Promise.resolve(result).catch((error: unknown) => {
            record('remoteAccess/dispose', error);
          });
        }
      } catch (error) {
        record('remoteAccess/dispose', error);
      }
    }
    const pending = iterator;
    iterator = undefined;
    try {
      pending?.return?.();
    } catch (error) {
      record('remoteAccess/dispose', error);
    }
  };
  const result = callback();
  if (typeof result === 'function') {
    disposers.push(result as () => unknown);
  } else if (
    result !== null
    && result !== undefined
    && typeof (result as { [Symbol.iterator]?: unknown })[Symbol.iterator] === 'function'
  ) {
    iterator = (result as Iterable<unknown>)[Symbol.iterator]();
    try {
      for (;;) {
        const step = iterator.next();
        if (step.done === true) {
          iterator = undefined;
          break;
        }
        if (typeof step.value === 'function') disposers.push(step.value as () => unknown);
      }
    } catch (error) {
      release();
      throw error;
    }
  }
  return () => {
    if (disposed) return;
    disposed = true;
    release();
  };
}
/* END aw-access-effect */

// AW has no Host workspace registry for renaming/deleting/reordering rows,
// so those workspace actions are denied up front; the UI then hides the
// rename/delete menus and drag handles instead of invoking methods that can
// only reject. Session archive/unarchive/create, archive-all, pin and rename
// remain allowed.
export const UNSUPPORTED_REMOTE_ACTIONS: ReadonlySet<string> = new Set([
  'workspace/rename',
  'workspace/delete',
  'workspace/insertBefore',
  'workspace/insertSessionBefore',
]);

export function isRemoteActionAllowed(action: string | undefined): boolean {
  return action === undefined || !UNSUPPORTED_REMOTE_ACTIONS.has(action);
}

export function createRemoteAccess(ctx?: PluginContext) {
  const trueSnapshot = {
    getSnapshot: () => true,
    subscribe: () => noopDisposer(),
  };
  const falseSnapshot = {
    getSnapshot: () => false,
    subscribe: () => noopDisposer(),
  };
  const accessSnapshot = trueSnapshot;
  const whenAllowed = (label: string, callback: () => unknown): (() => void) => {
    let dispose: (() => void) | undefined;
    if (typeof ctx?.effect === 'function') {
      // Cordis 4.2's effect runner natively consumes functions, iterables
      // (including generator functions' iterators) and async iterables,
      // collects every yielded disposer and releases them in reverse order
      // when the returned disposer runs or the plugin fiber unloads. Wrap
      // void-returning callbacks so an effect that installs nothing is valid.
      const effect = (ctx.effect as (body: () => unknown, label?: string) => unknown)(
        () => {
          const result = callback();
          return result === undefined || result === null ? noopDisposer() : result;
        },
        label,
      );
      if (typeof effect === 'function') {
        dispose = () => {
          try {
            const result = (effect as () => unknown)();
            if (
              result !== null
              && result !== undefined
              && typeof (result as PromiseLike<unknown>).then === 'function'
            ) {
              void Promise.resolve(result).catch((error: unknown) => {
                record(`${label}/dispose`, error);
              });
            }
          } catch (error) {
            record(`${label}/dispose`, error);
          }
        };
      }
    } else {
      dispose = installAccessEffect(callback);
    }
    let released = false;
    return () => {
      if (released) return;
      released = true;
      dispose?.();
    };
  };
  return {
    accessSnapshot,
    service: {
      source: (kind?: string, _id?: string, action?: string) => {
        void kind;
        return isRemoteActionAllowed(action) ? trueSnapshot : falseSnapshot;
      },
      whenAccess: (action: string, callback: () => unknown) => {
        if (!isRemoteActionAllowed(action)) return noopDisposer();
        return whenAllowed(`remoteAccess.whenAccess(${JSON.stringify(action)})`, callback);
      },
      whenResourceAccess: (kind: string, id: string, action: string, callback: () => unknown) => {
        if (!isRemoteActionAllowed(action)) return noopDisposer();
        return whenAllowed(
          `remoteAccess.whenResourceAccess(${JSON.stringify(kind)}, ${JSON.stringify(id)}, ${JSON.stringify(action)})`,
          callback,
        );
      },
      register: noopDisposer(),
      links: createSnapshotStore<unknown[]>([]),
    },
  };
}

// Workspace paths from the latest session projection; the empty-state starter
// uses the first one as the new session cwd.
