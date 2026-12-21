import { describe, expect, it } from 'vitest'
import { isNewSessionControlLabel } from './new-session-guard'

describe('new session transition guard', () => {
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
})
