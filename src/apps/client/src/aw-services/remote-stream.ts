import { record } from './core'

export interface RemoteStreamItem<T> {
  /** Monotone physical generation number within this logical stream. */
  readonly generation: number
  /** Decoded item yielded by the opener. */
  readonly value: T
  /** Cancellation lifetime of the generation that delivered this item. */
  readonly signal: AbortSignal
  /** Mark this generation's opening baseline or cursor as accepted. */
  accept(): void
}

export interface RemoteStreamOptions<T> {
  /** Diagnostic owner name used for cancellation failures. */
  readonly name: string
  /** Open one physical generation of the logical stream. */
  readonly open: (signal: AbortSignal) => AsyncIterable<T>
  /**
   * Classify a normal generation end after/before its opening item was
   * accepted. A returned error with code `gateway/carrier-lost` reopens the
   * stream; every other error ends it terminally.
   */
  readonly ended: (accepted: boolean) => Error
  /** Observe a retryable carrier loss before the supervisor waits and reopens. */
  readonly carrierFailed?: (error: Error & { code?: string }) => void
}

export interface RemoteStream<T> extends AsyncIterable<RemoteStreamItem<T>> {
  /** Cancellation lifetime shared by the stream and its generations. */
  readonly signal: AbortSignal
  /** Interrupt the current generation and immediately request a replacement. */
  restart(): void
  /** Permanently stop this stream and wait for its iterator to close. */
  dispose(): Promise<void>
}

export const REMOTE_STREAM_CARRIER_LOST = 'gateway/carrier-lost'

/**
 * Minimal, transport-independent implementation of the 0.3 `RemoteStream`
 * contract (`dsh-api-gateway/src/client/remote-stream.ts`). AW has no gateway
 * carrier, so there is no connection-generation source to wait for; a carrier
 * loss retries with a bounded exponential delay and `restart()`/`dispose()`
 * still cancel the active generation immediately.
 *
 * The consumer receives fresh `{generation, value, signal, accept}` items on
 * every generation. The opener's signal aborts when that generation ends, so
 * `sessionStatus.follow(signal)` and `toolResults.watch(..., signal)` release
 * their subscriptions even if the consumer abandons the stream.
 */
export function createRemoteStream<T>(options: RemoteStreamOptions<T>): RemoteStream<T> {
  const lifetime = new AbortController()
  let generationAbort: AbortController | undefined
  let iterator: AsyncGenerator<RemoteStreamItem<T>> | undefined
  let closing: Promise<void> | undefined
  let revision = 0
  let taken = false
  const generationEnded = (): Error => new Error(`${options.name} generation ended`)
  const disposedError = (): Error => new Error(`${options.name} disposed`)

  const isCarrierLost = (error: unknown): error is Error & { code?: string } =>
    error instanceof Error && (error as { code?: unknown }).code === REMOTE_STREAM_CARRIER_LOST
  const asError = (error: unknown): Error =>
    error instanceof Error ? error : new Error(error === undefined ? 'remote stream failed' : String(error))

  const stream: RemoteStream<T> = {
    get signal() {
      return lifetime.signal
    },
    restart() {
      if (lifetime.signal.aborted) return
      revision += 1
      generationAbort?.abort(new Error(`${options.name} generation restarted`))
    },
    dispose() {
      if (closing !== undefined) return closing
      if (!lifetime.signal.aborted) {
        const reason = disposedError()
        lifetime.abort(reason)
        generationAbort?.abort(reason)
      }
      const current = iterator
      if (current === undefined) return Promise.resolve()
      closing = (async () => {
        try {
          await current.return(undefined)
        } catch {
          // The disposed logical stream has no remaining consumer.
        }
      })()
      return closing
    },
    [Symbol.asyncIterator]() {
      if (taken) throw new Error(`${options.name} already has a consumer`)
      taken = true
      const created = read()
      iterator = created
      return created
    },
  }

  async function* read(): AsyncGenerator<RemoteStreamItem<T>> {
    let attempt = 0
    let generation = 0
    let observedRevision = revision
    try {
      while (!lifetime.signal.aborted) {
        if (observedRevision !== revision) {
          observedRevision = revision
          attempt = 0
        }
        const currentRevision = revision
        const generationController = new AbortController()
        generationAbort = generationController
        const signal = AbortSignal.any([lifetime.signal, generationController.signal])
        const generationId = ++generation
        let accepted = false
        try {
          for await (const value of options.open(signal)) {
            if (lifetime.signal.aborted) return
            if (currentRevision !== revision) break
            yield {
              generation: generationId,
              value,
              signal,
              accept: () => {
                if (generationAbort !== generationController || currentRevision !== revision) return
                accepted = true
                attempt = 0
              },
            }
          }
          if (lifetime.signal.aborted) return
          if (currentRevision !== revision) continue
          throw asError(options.ended(accepted))
        } catch (error) {
          if (lifetime.signal.aborted) return
          if (currentRevision !== revision) continue
          if (!isCarrierLost(error)) throw asError(error)
          try {
            options.carrierFailed?.(error)
          } catch (carrierError) {
            record(`${options.name}/carrierFailed`, carrierError)
          }
          if (currentRevision !== revision) continue
          attempt += 1
          generationController.abort(generationEnded())
          const retryController = new AbortController()
          generationAbort = retryController
          try {
            await waitForRemoteStreamRetry(
              AbortSignal.any([lifetime.signal, retryController.signal]),
              Math.min(1_000 * 2 ** Math.min(attempt - 1, 4), 10_000),
            )
          } catch (retryError) {
            if (lifetime.signal.aborted) return
            if (currentRevision !== revision) continue
            throw asError(retryError)
          }
        } finally {
          if (generationAbort === generationController) generationAbort = undefined
          if (!generationController.signal.aborted) generationController.abort(generationEnded())
        }
      }
    } finally {
      if (!lifetime.signal.aborted) lifetime.abort(new Error(`${options.name} consumer closed`))
      generationAbort?.abort(lifetime.signal.reason)
      generationAbort = undefined
    }
  }

  return stream
}

export function waitForRemoteStreamRetry(signal: AbortSignal, delayMs: number): Promise<void> {
  return new Promise((resolve, reject) => {
    const reason = (): Error =>
      signal.reason instanceof Error ? signal.reason : new Error('remote stream retry aborted')
    if (signal.aborted) {
      reject(reason())
      return
    }
    const cleanup = (): void => {
      signal.removeEventListener('abort', onAbort)
    }
    const onAbort = (): void => {
      clearTimeout(timer)
      cleanup()
      reject(reason())
    }
    const timer = setTimeout(() => {
      cleanup()
      resolve()
    }, delayMs)
    signal.addEventListener('abort', onAbort, { once: true })
    if (signal.aborted) onAbort()
  })
}

/** Browser-safe structural copy of DSH 0.3 `SessionReadState`. */
