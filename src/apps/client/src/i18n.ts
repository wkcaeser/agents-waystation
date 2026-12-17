/**
 * AW-side locale helper. The stock DSH UI owns its own locale dictionaries;
 * this module covers the custom Waystation surfaces (Hosts, account, composer
 * picker, fallback panel) and keeps the browser document language in sync.
 *
 * The account preference is authoritative after login. Before login we use the
 * browser/timezone as a best-effort region signal; the Server still computes
 * the durable default from the edge country header.
 */
export type AwLocale = 'zh' | 'en'

export const AW_LOCALES: ReadonlyArray<{ id: AwLocale; label: string }> = [
  { id: 'zh', label: '简体中文' },
  { id: 'en', label: 'English' },
]

export function normalizeAwLocale(value: unknown): AwLocale | undefined {
  if (typeof value !== 'string') return undefined
  const normalized = value.trim().toLowerCase()
  if (normalized === 'zh' || normalized === 'zh-cn' || normalized === 'zh-hans' || normalized.startsWith('zh-')) return 'zh'
  if (normalized === 'en' || normalized === 'en-us' || normalized.startsWith('en-')) return 'en'
  return undefined
}

function detectFromBrowser(): AwLocale {
  try {
    const language = navigator.language?.toLowerCase() ?? ''
    if (language.startsWith('zh')) return 'zh'
    const timeZone = Intl.DateTimeFormat().resolvedOptions().timeZone
    if (timeZone === 'Asia/Shanghai' || timeZone === 'Asia/Chongqing' || timeZone === 'Asia/Harbin' || timeZone === 'Asia/Urumqi') return 'zh'
  } catch {
    // Fall through to English.
  }
  return 'en'
}

let current: AwLocale = detectFromBrowser()

export function getAwLocale(): AwLocale {
  return current
}

export function setAwLocale(locale: AwLocale): void {
  current = locale
  try {
    document.documentElement.lang = locale === 'zh' ? 'zh-CN' : 'en'
  } catch {
    // Server-side/tests have no document.
  }
}

/** Pick the current locale's string. Both arguments are required. */
export function t(zh: string, en: string): string {
  return current === 'zh' ? zh : en
}
