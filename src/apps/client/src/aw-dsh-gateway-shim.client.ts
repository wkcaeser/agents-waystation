/**
 * Minimal `@deepseek-ai/dsh-api-gateway` browser module for the fused client.
 *
 * `dsh-client-ui-session-status` imports `RemoteSnapshotStream` from the
 * gateway client, but the real package's apply plugin provides a second
 * `remote` service and injects the host-mounted gateway/typert stack. AW
 * already owns `remote` (WTP v2), so the build serves this module under the
 * gateway id with only the snapshot-stream helper and a no-op plugin face.
 *
 * The class mirrors the upstream baseline/delta consumer (MIT, DeepSeek
 * Harness): one opening snapshot per stream generation followed by deltas,
 * publishing a failure only while the consumer is not disposed.
 */

export interface SnapshotStreamItem<T> {
  readonly generation: number
  readonly value: T
  readonly signal?: AbortSignal
  accept?(): void
}

export interface SnapshotStreamSource<T> extends AsyncIterable<SnapshotStreamItem<T>> {
  restart?(): void
  dispose?(): Promise<void>
}

export interface RemoteSnapshotStreamOptions<Snapshot, Delta> {
  readonly name: string
  readonly isSnapshot: (value: Snapshot | Delta) => value is Snapshot
  readonly replace: (snapshot: Snapshot) => void
  readonly update: (delta: Delta) => void
  readonly failed: (error: unknown) => void
}

export class RemoteSnapshotStream<Snapshot, Delta> {
  private started = false
  private disposed = false
  private done: Promise<void> | undefined

  constructor(
    private readonly stream: SnapshotStreamSource<Snapshot | Delta>,
    private readonly options: RemoteSnapshotStreamOptions<Snapshot, Delta>,
  ) {}

  start(): void {
    if (this.started) return
    this.started = true
    this.done = this.consume()
  }

  restart(): void {
    this.stream.restart?.()
  }

  async dispose(): Promise<void> {
    this.disposed = true
    await this.stream.dispose?.()
    await this.done
  }

  private async consume(): Promise<void> {
    let generation = 0
    let snapshotSeen = false
    try {
      for await (const item of this.stream) {
        if (item.generation !== generation) {
          generation = item.generation
          snapshotSeen = false
        }
        if (this.options.isSnapshot(item.value)) {
          if (snapshotSeen) throw new Error(`${this.options.name} emitted more than one opening snapshot`)
          this.options.replace(item.value)
          snapshotSeen = true
          item.accept?.()
          continue
        }
        if (!snapshotSeen) throw new Error(`${this.options.name} emitted an update before its opening snapshot`)
        this.options.update(item.value)
      }
    } catch (error) {
      if (!this.disposed) this.options.failed(error)
    }
  }
}

export function apply(): void {}

export const inject: string[] = []
