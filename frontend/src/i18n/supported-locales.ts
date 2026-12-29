// Supported UI locales: the single source for the locale union, the switcher
// lists, detection and the catalog guard.
//
// Adding a locale: create `src/locales/<code>/` with one JSON file per
// namespace and append one entry here - nothing else is hard-wired.

export type AppLocale = 'en' | 'ru'

export interface LocaleMeta {
  code: AppLocale
  /** The language's own name, shown in the switcher. */
  nativeName: string
  englishName: string
}

export const SUPPORTED_LOCALES: LocaleMeta[] = [
  { code: 'en', nativeName: 'English', englishName: 'English' },
  { code: 'ru', nativeName: 'Русский', englishName: 'Russian' },
]

export const DEFAULT_LOCALE: AppLocale = 'en'

const localeCodes = new Set<string>(SUPPORTED_LOCALES.map(({ code }) => code))

export function isAppLocale(value: string): value is AppLocale {
  return localeCodes.has(value)
}

/**
 * Map a BCP 47 preference (`navigator.languages`, a stored value) to a
 * supported locale: exact tag first, then the primary language subtag.
 * `zh` and `zh-TW` both resolve to `zh-CN`, `pt` to `pt-BR`, `ru-RU` to `ru`;
 * the longest match wins.
 */
export function matchLocale(preference: string): AppLocale | null {
  const tag = preference.trim().toLowerCase()
  if (!tag) return null
  let best: { code: AppLocale; length: number } | null = null
  for (const { code } of SUPPORTED_LOCALES) {
    const candidate = code.toLowerCase()
    const language = candidate.split('-')[0]
    const length =
      tag === candidate || tag.startsWith(`${candidate}-`)
        ? candidate.length
        : tag === language || tag.startsWith(`${language}-`)
          ? language.length
          : 0
    if (length > 0 && length > (best?.length ?? 0)) best = { code, length }
  }
  return best?.code ?? null
}
