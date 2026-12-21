import { afterEach, describe, expect, it } from 'vitest'
import { setActiveSession } from '../session-selection'
import {
  isFilePathText,
  looksLikeAwFilePath,
  parseAwFileAddress,
  parseAwFileLabel,
  resolveAwFilePath,
  setActiveSessionsService,
} from './file-preview'

afterEach(() => {
  setActiveSession(null)
  setActiveSessionsService(undefined)
})

describe('file preview: path parsing helpers', () => {
  it('recognizes absolute renderable file paths', () => {
    expect(isFilePathText('/home/user/project/src/a.ts')).toBe(true)
    expect(isFilePathText('  /a/b.json  ')).toBe(true)
    expect(isFilePathText('src/a.ts')).toBe(false)
    expect(isFilePathText('/home/user/project')).toBe(false)
    expect(isFilePathText('/a/b.ts?x=1')).toBe(false)
  })

  it('splits :line and #Lline suffixes from rendered labels', () => {
    expect(parseAwFileLabel('src/a.ts:12')).toEqual({ path: 'src/a.ts', line: 12 })
    expect(parseAwFileLabel('src/a.ts:12:4')).toEqual({ path: 'src/a.ts', line: 12 })
    expect(parseAwFileLabel('src/a.ts#L12-L14')).toEqual({ path: 'src/a.ts', line: 12 })
    expect(parseAwFileLabel('`src/a.ts:3`')).toEqual({ path: 'src/a.ts', line: 3 })
    expect(parseAwFileLabel('src/a.ts')).toEqual({ path: 'src/a.ts' })
    expect(parseAwFileLabel('src/a.ts:0')).toEqual({ path: 'src/a.ts' })
  })

  it('detects labels that look like file paths', () => {
    expect(looksLikeAwFilePath('src/a.ts')).toBe(true)
    expect(looksLikeAwFilePath('/abs/a.ts')).toBe(true)
    expect(looksLikeAwFilePath('./rel/a.ts')).toBe(true)
    expect(looksLikeAwFilePath('C:\\work\\a.ts')).toBe(true)
    expect(looksLikeAwFilePath('a.ts')).toBe(true)
    expect(looksLikeAwFilePath('not a path')).toBe(false)
    expect(looksLikeAwFilePath('')).toBe(false)
  })

  it('parses dsh-resource file addresses for session and absolute scopes', () => {
    expect(parseAwFileAddress('dsh-resource://file/session/s1/src/a.ts')).toEqual({
      sessionId: 's1',
      path: 'src/a.ts',
    })
    expect(parseAwFileAddress('dsh-resource://file/absolute/home/user/a.ts?line=2')).toEqual({
      path: '/home/user/a.ts',
    })
    expect(parseAwFileAddress('dsh-resource://file/absolute/C:/work/a.ts')).toEqual({
      path: 'C:/work/a.ts',
    })
    expect(parseAwFileAddress('dsh-resource://file/absolute//server/share/a.ts')).toEqual({
      path: '//server/share/a.ts',
    })
    expect(parseAwFileAddress('dsh-resource://file/session/s1')).toBeUndefined()
    expect(parseAwFileAddress('dsh-resource://other/x')).toBeUndefined()
    expect(parseAwFileAddress('https://example.com/a.ts')).toBeUndefined()
  })
})

describe('file preview: workspace-relative resolution', () => {
  function useCwd(cwd: string): void {
    setActiveSession('s1')
    setActiveSessionsService({
      list: {
        getSnapshot: () => ({ byId: { s1: { cwd } } }),
      },
    } as never)
  }

  it('leaves absolute paths alone', () => {
    expect(resolveAwFilePath('/etc/hosts', 's1')).toBe('/etc/hosts')
    expect(resolveAwFilePath('C:\\work\\a.ts', 's1')).toBe('C:\\work\\a.ts')
    expect(resolveAwFilePath('\\\\server\\share\\a.ts', 's1')).toBe('\\\\server\\share\\a.ts')
  })

  it('resolves relative labels against the active session cwd and normalizes ..', () => {
    useCwd('/home/user/project/')
    expect(resolveAwFilePath('src/a.ts')).toBe('/home/user/project/src/a.ts')
    expect(resolveAwFilePath('./src/../docs/a.md')).toBe('/home/user/project/docs/a.md')
    expect(resolveAwFilePath('../../etc/hosts')).toBe('/home/etc/hosts')
    expect(resolveAwFilePath('src/a.ts', 's1')).toBe('/home/user/project/src/a.ts')
    // An explicit unknown session has no cwd, so the label stays raw.
    expect(resolveAwFilePath('src/a.ts', 'other-session')).toBe('src/a.ts')
  })

  it('keeps Windows separators when the session cwd is a Windows path', () => {
    useCwd('C:\\Users\\dev\\project')
    expect(resolveAwFilePath('src\\a.ts')).toBe('C:\\Users\\dev\\project\\src\\a.ts')
    expect(resolveAwFilePath('..\\docs\\a.md')).toBe('C:\\Users\\dev\\docs\\a.md')
  })

  it('returns the raw relative label when no cwd is known', () => {
    setActiveSession(null)
    expect(resolveAwFilePath('src/a.ts')).toBe('src/a.ts')
    useCwd('')
    expect(resolveAwFilePath('src/a.ts')).toBe('src/a.ts')
  })
})
