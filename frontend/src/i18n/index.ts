// Global i18n instance.
//
// Components use `useI18n()` / `$t`. Modules that have no component setup
// (utils, stores, router, services) must not call `useI18n()`: import this
// instance and use `i18n.global.t(...)` - or accept an explicit `t` parameter
// when the caller may want a different locale (D16).

import { createI18n } from 'vue-i18n'
import { enMessages, loadLocale, type MessageTree } from '@/locales'
import { readStoredLocalePreference, resolveLocale, type AppLocale } from './locale'
import { pluralRuleFor } from './plural'
import { DEFAULT_LOCALE, SUPPORTED_LOCALES } from './supported-locales'

export { detectLocale } from './locale'
export type { AppLocale, LocalePreference } from './locale'

export interface I18nIssue {
  key: string
  locale: string
  kind: 'missing' | 'fallback'
}

declare global {
  interface Window {
    __i18nIssues?: I18nIssue[]
  }
}

// Recorded in every build (not only dev): production strips console
// warnings, so the E2E sweep needs an assertable channel (D17, FR-009).
export function recordI18nIssue(issue: I18nIssue): void {
  if (typeof window === 'undefined') return
  const issues = window.__i18nIssues ?? (window.__i18nIssues = [])
  issues.push(issue)
}

const isTestEnvironment = import.meta.env.MODE === 'test'

function hasMessage(tree: MessageTree, key: string): boolean {
  let node: unknown = tree
  for (const part of key.split('.')) {
    if (!node || typeof node !== 'object') return false
    node = (node as Record<string, unknown>)[part]
  }
  return typeof node === 'string'
}

export const i18n = createI18n({
  legacy: false,
  locale: resolveLocale(readStoredLocalePreference()),
  fallbackLocale: 'en',
  // Every supported locale is declared; EN is eager, the rest are filled
  // lazily by loadLocaleMessages.
  messages: Object.fromEntries(
    SUPPORTED_LOCALES.map(({ code }) => [code, code === DEFAULT_LOCALE ? enMessages : {}]),
  ),
  pluralRules: Object.fromEntries(
    SUPPORTED_LOCALES.map(({ code }) => [code, pluralRuleFor(code)]),
  ),
  missing: (locale: string, key: string) => {
    // vue-i18n 11 has no separate `fallback` option (verified in its d.ts):
    // a key absent from the active locale but present in EN is a fallback
    // event, anything else is a true miss.
    const kind = locale !== 'en' && hasMessage(enMessages, key) ? 'fallback' : 'missing'
    recordI18nIssue({ key, locale, kind })
    // Tests must never silently render a key: a missing message is a bug.
    if (isTestEnvironment) throw new Error(`[i18n] missing message "${key}" for locale "${locale}"`)
    return key
  },
})

const loadedLocales = new Set<AppLocale>(['en'])
const pendingLocales = new Map<AppLocale, Promise<void>>()

export function isLocaleLoaded(locale: AppLocale): boolean {
  return loadedLocales.has(locale)
}

/**
 * Load a locale's fragments into the instance.
 *
 * Memoized: a loaded locale resolves without refetching and a concurrent
 * call reuses the in-flight promise (FR-005).
 */
export function loadLocaleMessages(locale: AppLocale): Promise<void> {
  if (loadedLocales.has(locale)) return Promise.resolve()
  const pending = pendingLocales.get(locale)
  if (pending) return pending
  const job = loadLocale(locale)
    .then((messages) => {
      i18n.global.setLocaleMessage(locale, messages)
      loadedLocales.add(locale)
    })
    .finally(() => {
      pendingLocales.delete(locale)
    })
  pendingLocales.set(locale, job)
  return job
}
