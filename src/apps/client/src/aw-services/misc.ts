export const noopDisposer = (): (() => void) => () => {}
export const emptyRpc = { list: async () => ({ ok: true, value: { items: [] } }) }

export function createDirectoryPicker() {
  const unavailable = async () => ({
    ok: false as const,
    error: { message: 'directory picking is provided after the data layer lands' },
  })
  return {
    select: unavailable,
    open: unavailable,
    pick: unavailable,
    list: unavailable,
    createDirectory: unavailable,
  }
}

/** One pending question notice rendered by the AW question sheet. */
