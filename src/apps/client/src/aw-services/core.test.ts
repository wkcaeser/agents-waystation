import { afterEach, describe, expect, it, vi } from 'vitest'
import type { AwClient } from '../services/aw-client'
import { AW_AUTH_UNVERIFIED_CODE } from '../services/aw-client'
import { checkSession, isUnauthorized } from './core'

const globals = globalThis as Record<string, unknown>
const originalRedirecting = globals.__AW_REDIRECTING__
const originalLocation = globals.location

afterEach(() => {
  if (originalRedirecting === undefined) delete globals.__AW_REDIRECTING__
  else globals.__AW_REDIRECTING__ = originalRedirecting
  if (originalLocation === undefined) delete globals.location
  else globals.location = originalLocation
  vi.restoreAllMocks()
})

describe('auth failure classification', () => {
  it('treats only confirmed auth errors as unauthorized', () => {
    expect(
      isUnauthorized({ status: 401, code: AW_AUTH_UNVERIFIED_CODE, message: 'Could not verify your session.' }),
    ).toBe(false)
    expect(isUnauthorized({ status: 401, code: 'unauthenticated', message: 'authentication required' })).toBe(true)
  })

  it('keeps boot alive when the session cannot be verified transiently', async () => {
    globals.__AW_REDIRECTING__ = false
    const replace = vi.fn()
    globals.location = { pathname: '/', search: '', replace }
    const client = {
      me: async () => {
        throw Object.assign(new Error('Could not verify your session. Please try again.'), {
          status: 401,
          code: AW_AUTH_UNVERIFIED_CODE,
        })
      },
    } as unknown as AwClient
    await expect(checkSession(client)).resolves.toBe(true)
    expect(replace).not.toHaveBeenCalled()
    expect(globals.__AW_REDIRECTING__).toBe(false)
  })

  it('redirects to login when the session is confirmed unauthorized at boot', async () => {
    globals.__AW_REDIRECTING__ = false
    const replace = vi.fn()
    globals.location = { pathname: '/s/x', search: '?a=1', replace }
    const client = {
      me: async () => {
        throw Object.assign(new Error('Your session has expired'), { status: 401, code: 'unauthenticated' })
      },
    } as unknown as AwClient
    await expect(checkSession(client)).resolves.toBe(false)
    expect(replace).toHaveBeenCalledWith('/login?next=%2Fs%2Fx%3Fa%3D1')
    expect(globals.__AW_REDIRECTING__).toBe(true)
  })
})
