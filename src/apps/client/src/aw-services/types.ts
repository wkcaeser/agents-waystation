export interface SnapshotStore<T> {
  getSnapshot(): T;
  subscribe(listener: () => void): () => void;
  set(next: T): void;
}

export interface SlotsService {
  /**
   * Declarative readiness API exposed by the stock slots service: runs the
   * factory when `name` is declared (re-running on redeclare) and disposes the
   * returned registration on undeclare or plugin teardown. Optional only so
   * lightweight test harnesses can omit it; production always provides it.
   */
  inject?(name: string, factory: () => () => void): (() => void) | void;
  register(options: Record<string, unknown>, component: (props: never) => unknown): () => void;
  provideRoot(value: Record<string, unknown>): () => void;
}

export interface PluginContext {
  slots: SlotsService;
  reflect: { provide(name: string, value: unknown): () => void };
  effect?(body: () => unknown, label?: string): unknown;
  get?(name: string): unknown;
  on?(event: string, listener: (...args: unknown[]) => unknown): () => void;
  inject?(names: string[], callback: (scope: PluginContext) => unknown): unknown;
}

export interface AwRoute {
  path: string;
  sessionId: string | null;
}

/* ------------------------------------------------------------------ */
/* Diagnostics and auth                                                */
/* ------------------------------------------------------------------ */
