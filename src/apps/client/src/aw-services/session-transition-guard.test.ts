import { describe, expect, it } from 'vitest'
import { isNewSessionControlLabel, sessionIdFromRowKey } from './session-transition-guard'

describe('session transition guard', () => {
  it('matches every known new-session control label', () => {
    expect(isNewSessionControlLabel('新建会话')).toBe(true)
    expect(isNewSessionControlLabel('新会话')).toBe(true)
    expect(isNewSessionControlLabel('在“projects · wk-2c2g-gg”中新建会话')).toBe(true)
    expect(isNewSessionControlLabel('New session')).toBe(true)
    expect(isNewSessionControlLabel('New session in “projects · wk-2c2g-gg”')).toBe(true)
    expect(isNewSessionControlLabel('New conversation')).toBe(true)
    expect(isNewSessionControlLabel('  New   Chat  ')).toBe(true)
  })

  it('does not intercept unrelated controls', () => {
    expect(isNewSessionControlLabel('')).toBe(false)
    expect(isNewSessionControlLabel('打开侧边栏')).toBe(false)
    expect(isNewSessionControlLabel('搜索会话')).toBe(false)
    expect(isNewSessionControlLabel('新建会话并发送')).toBe(false)
    expect(isNewSessionControlLabel('New session settings')).toBe(false)
  })

  it('extracts the destination session id from sidebar row keys', () => {
    expect(sessionIdFromRowKey('session:5b3bf255-e48a-55ed-b8d0-79150da6998f')).toBe(
      '5b3bf255-e48a-55ed-b8d0-79150da6998f',
    )
    expect(sessionIdFromRowKey('workspace:aw:/home/ubuntu/projects')).toBe('')
    expect(sessionIdFromRowKey(null)).toBe('')
    expect(sessionIdFromRowKey('session:')).toBe('')
  })
})
