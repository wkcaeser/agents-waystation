import { describe, expect, it } from 'vitest'
import { AW_LOCALES, getAwLocale, normalizeAwLocale, setAwLocale, t } from './i18n'

describe('AW locale', () => {
  it('normalizes the supported language tags', () => {
    expect(normalizeAwLocale('zh-CN')).toBe('zh')
    expect(normalizeAwLocale('zh-Hans')).toBe('zh')
    expect(normalizeAwLocale('en-US')).toBe('en')
    expect(normalizeAwLocale('EN')).toBe('en')
    expect(normalizeAwLocale('fr')).toBeUndefined()
  })

  it('switches the custom UI dictionary and document language', () => {
    const previous = getAwLocale()
    setAwLocale('zh')
    expect(getAwLocale()).toBe('zh')
    expect(t('中文', 'English')).toBe('中文')
    setAwLocale('en')
    expect(getAwLocale()).toBe('en')
    expect(t('中文', 'English')).toBe('English')
    expect(AW_LOCALES.map((entry) => entry.id)).toEqual(['zh', 'en'])
    setAwLocale(previous)
  })
})
