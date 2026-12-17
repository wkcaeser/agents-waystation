/**
 * Local declarations for the vendored DSH platform modules and the local
 * service modules that may not exist yet. The build resolves the same
 * specifiers to vendor/web-shell platform words or to the local fallbacks;
 * these declarations exist only so `tsc --noEmit` does not depend on a
 * node_modules mirror of the vendored packages.
 */

declare module '@deepseek-ai/dsh-client-store' {
  export interface SnapshotStore<T> {
    getSnapshot(): T;
    subscribe(listener: () => void): () => void;
    update(mutator: (draft: T) => void): void;
    set(next: T): void;
  }
  export function createSnapshotStore<T>(
    init: T,
    opts?: { flush?: 'raf' | 'sync'; persist?: { name: string } },
  ): SnapshotStore<T>
}
