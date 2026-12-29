// Catalog invariants (Spec 147 FR-012, FR-017, FR-031, D9, D15).
//
// Runs without the guard script so CI catches the same problems for every
// registered locale: EN parity, placeholder sets, CLDR plural form counts,
// empty values, message hygiene and per-message compilation. Locale detection
// and persistence are covered against jsdom.

import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import ts from 'typescript'
import { readFileSync, readdirSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { i18n, loadLocaleMessages } from '@/i18n'
import { LOCALE_STORAGE_KEY, detectLocale, resolveLocale } from '@/i18n/locale'
import { pluralCategories, pluralRuleFor } from '@/i18n/plural'
import { SUPPORTED_LOCALES, matchLocale } from '@/i18n/supported-locales'
import { loadLocale } from '@/locales'
import { useSystemStore } from '@/stores/system'

const LOCALES_DIR = join(dirname(fileURLToPath(import.meta.url)), '..', '..', 'src', 'locales')

type CatalogTree = Record<string, Record<string, unknown>>

function readCatalog(locale: string): CatalogTree | null {
  const dir = join(LOCALES_DIR, locale)
  let files: string[]
  try {
    files = readdirSync(dir).filter((name) => name.endsWith('.json')).sort()
  } catch {
    return null
  }
  const catalog: CatalogTree = {}
  for (const file of files) {
    catalog[file.slice(0, -'.json'.length)] = JSON.parse(readFileSync(join(dir, file), 'utf8'))
  }
  return catalog
}

function flatten(node: Record<string, unknown>, prefix = '', out = new Map<string, string>()): Map<string, string> {
  for (const [key, value] of Object.entries(node)) {
    const full = prefix ? `${prefix}.${key}` : key
    if (value && typeof value === 'object' && !Array.isArray(value)) {
      flatten(value as Record<string, unknown>, full, out)
    } else {
      out.set(full, String(value))
    }
  }
  return out
}

function placeholders(value: string): string[] {
  return [...value.matchAll(/\{([a-zA-Z0-9_]+)\}/g)].map((match) => match[1]).sort()
}

const forms = (value: string) => value.split(/(?<!\\)\|/)

const EN_CATALOG = readCatalog('en') as CatalogTree
const EN = flatten(EN_CATALOG)
const EN_NAMESPACES = Object.keys(EN_CATALOG).sort()

interface LocaleCatalog {
  code: string
  namespaces: string[]
  flat: Map<string, string>
}

// Only locales with a catalog directory participate: a registered locale is
// translated in its own run, and until then there is nothing to compare.
const LOCALE_CATALOGS: LocaleCatalog[] = SUPPORTED_LOCALES.flatMap(({ code }) => {
  if (code === 'en') return []
  const catalog = readCatalog(code)
  if (!catalog) return []
  return [{ code, namespaces: Object.keys(catalog).sort(), flat: flatten(catalog) }]
})

describe('catalog invariants', () => {
  it('keeps every locale at namespace and key parity with en', () => {
    const problems: string[] = []
    for (const { code, namespaces, flat } of LOCALE_CATALOGS) {
      for (const namespace of EN_NAMESPACES) {
        if (!namespaces.includes(namespace)) problems.push(`${code}: missing namespace ${namespace}`)
      }
      for (const namespace of namespaces) {
        if (!EN_NAMESPACES.includes(namespace)) problems.push(`${code}: unexpected namespace ${namespace}`)
      }
      for (const key of EN.keys()) if (!flat.has(key)) problems.push(`${code}: missing key ${key}`)
      for (const key of flat.keys()) if (!EN.has(key)) problems.push(`${code}: key not in EN ${key}`)
    }
    expect(problems).toEqual([])
  })

  it('keeps placeholder multisets consistent per key', () => {
    const problems: string[] = []
    for (const { code, flat } of LOCALE_CATALOGS) {
      for (const [key, enValue] of EN) {
        const value = flat.get(key)
        if (value === undefined) continue
        // The form count differs per language, so compare the placeholders
        // every form carries against the EN reference form.
        const reference = placeholders(forms(enValue)[0] ?? '')
        for (const form of forms(value)) {
          if (placeholders(form).join(',') !== reference.join(',')) {
            problems.push(`${key}: ${code} form {${placeholders(form)}} != {${reference}}`)
          }
        }
      }
    }
    expect(problems).toEqual([])
  })

  it('uses one form per CLDR category for every plural message', () => {
    const offenders: string[] = []
    for (const { code, flat } of LOCALE_CATALOGS) {
      const expected = pluralCategories(code).length
      for (const [key, enValue] of EN) {
        const value = flat.get(key)
        if (value === undefined) continue
        // A key is plural when any locale provides several forms: EN may
        // legitimately stay single-form when its wording does not inflect.
        if (forms(enValue).length === 1 && forms(value).length === 1) continue
        if (forms(value).length !== expected) offenders.push(`${code}:${key}: ${forms(value).length} != ${expected}`)
      }
    }
    expect(offenders).toEqual([])
  })

  it('keeps catalog values non-empty and free of HTML entities', () => {
    const empty: string[] = []
    const entities: string[] = []
    for (const [key, value] of EN) {
      if (value.trim() === '') empty.push(`en:${key}`)
      if (/&[a-z]+;/i.test(value)) entities.push(`en:${key}`)
    }
    for (const { code, flat } of LOCALE_CATALOGS) {
      for (const [key, value] of flat) {
        if (value.trim() === '') empty.push(`${code}:${key}`)
        if (/&[a-z]+;/i.test(value)) entities.push(`${code}:${key}`)
      }
    }
    expect({ empty, entities }).toEqual({ empty: [], entities: [] })
  })
})

describe('plural rules', () => {
  const categoryOf = (locale: string, count: number) => pluralCategories(locale)[pluralRuleFor(locale)(count)]

  it.each([
    [1, 'one'],
    [2, 'few'],
    [5, 'many'],
    [1.5, 'other'],
    [11, 'many'],
    [21, 'one'],
    [22, 'few'],
    [25, 'many'],
  ] as const)('maps ru count %s to %s', (count, category) => {
    expect(categoryOf('ru', count)).toBe(category)
  })

  it('orders ru categories one | few | many | other', () => {
    expect(pluralCategories('ru')).toEqual(['one', 'few', 'many', 'other'])
  })

  it('keeps en on one | other and ru on one | few | many | other', () => {
    expect(pluralCategories('en')).toEqual(['one', 'other'])
    expect(pluralRuleFor('en')(1)).toBe(0)
    expect(pluralRuleFor('en')(5)).toBe(1)
  })

  it('distinguishes ru few from many', () => {
    expect(categoryOf('ru', 2)).toBe('few')
    expect(categoryOf('ru', 5)).toBe('many')
    expect(pluralRuleFor('ru')(2)).not.toBe(pluralRuleFor('ru')(5))
  })

  it('maps ru 21 to one', () => {
    expect(categoryOf('ru', 21)).toBe('one')
  })
})

describe('locale detection', () => {
  const originalLanguages = navigator.languages

  function setLanguages(languages: string[]) {
    Object.defineProperty(navigator, 'languages', { value: languages, configurable: true })
  }

  afterEach(() => {
    Object.defineProperty(navigator, 'languages', { value: originalLanguages, configurable: true })
  })

  it('matches language tags to supported locales', () => {
    expect(matchLocale('zh-TW')).toBeNull()
    expect(matchLocale('zh')).toBeNull()
    expect(matchLocale('pt')).toBeNull()
    expect(matchLocale('ru-RU')).toBe('ru')
    expect(matchLocale('es-419')).toBeNull()
    expect(matchLocale('xx-YY')).toBeNull()
  })

  it('selects the first supported navigator language', () => {
    setLanguages(['ru-RU', 'de-DE'])
    expect(detectLocale()).toBe('ru')
    expect(resolveLocale('auto')).toBe('ru')

    setLanguages(['zh-TW', 'ru-RU'])
    expect(detectLocale()).toBe('ru')
  })

  it('falls back to en for unsupported languages', () => {
    setLanguages(['sv-SE', 'en-US'])
    expect(detectLocale()).toBe('en')
  })

  it('honours an explicit preference over detection', () => {
    setLanguages(['ru-RU'])
    expect(resolveLocale('en')).toBe('en')
    expect(resolveLocale('ru')).toBe('ru')
  })
})

describe('locale persistence', () => {
  beforeEach(() => {
    localStorage.clear()
    setActivePinia(createPinia())
  })

  afterEach(() => {
    localStorage.clear()
    i18n.global.locale.value = 'en'
    document.documentElement.lang = 'en'
  })

  it('persists the choice and applies it immediately', async () => {
    const store = useSystemStore()
    expect(store.locale).toBe('auto')

    await store.setLocale('ru')
    await nextTick()
    expect(localStorage.getItem(LOCALE_STORAGE_KEY)).toBe('ru')
    expect(store.locale).toBe('ru')
    expect(store.resolvedLocale).toBe('ru')
    expect(i18n.global.locale.value).toBe('ru')
    expect(document.documentElement.lang).toBe('ru')

    await store.setLocale('en')
    await nextTick()
    expect(localStorage.getItem(LOCALE_STORAGE_KEY)).toBe('en')
    expect(i18n.global.locale.value).toBe('en')
    expect(document.documentElement.lang).toBe('en')
  })

  it('restores a stored preference on store creation', async () => {
    localStorage.setItem(LOCALE_STORAGE_KEY, 'ru')
    const store = useSystemStore()
    expect(store.locale).toBe('ru')
    expect(store.resolvedLocale).toBe('ru')
    // Let the pending RU application settle, then reset for the next test.
    await store.setLocale('en')
  })

  it('ignores an invalid stored value', () => {
    localStorage.setItem(LOCALE_STORAGE_KEY, 'klingon')
    const store = useSystemStore()
    expect(store.locale).toBe('auto')
  })
})

describe('message loading', () => {
  it('returns only the requested locale fragments', async () => {
    const ru = await loadLocale('ru')
    expect(Object.keys(ru).sort()).toEqual(EN_NAMESPACES)
  })
})

describe('message rendering', () => {
  it('throws on a missing key in tests and records the issue', () => {
    expect(() => i18n.global.t('common.no.such.key')).toThrow(/missing message/)
    const issues = window.__i18nIssues ?? []
    expect(issues.some((issue) => issue.key === 'common.no.such.key' && issue.kind === 'missing')).toBe(true)
    window.__i18nIssues = []
  })

  it('compiles every en and ru message with sample params', async () => {
    await loadLocaleMessages('ru')
    const problems: string[] = []
    for (const [locale, catalog] of [
      ['en', EN],
      ['ru', flatten(readCatalog('ru') as CatalogTree)],
    ] as const) {
      for (const [key, value] of catalog) {
        const params = Object.fromEntries(
          placeholders(value).map((name) => [name, name === 'count' ? 3 : 'Sample']),
        )
        const rendered = i18n.global.t(key, params, { locale })
        if (rendered === key) problems.push(`${locale}:${key}: unresolved key`)
        if (/\{[a-zA-Z0-9_]+\}/.test(rendered)) problems.push(`${locale}:${key}: residual placeholder (${rendered})`)
        if (rendered.includes('|')) problems.push(`${locale}:${key}: residual plural separator (${rendered})`)
      }
    }
    expect(problems).toEqual([])
  })

  it('records no i18n issues during the suite', () => {
    expect(window.__i18nIssues ?? []).toEqual([])
  })
})

// ---------------------------------------------------------------------------
// Helper return literals (guard extension, Spec 147 R1).
//
// scripts/i18n-check.mjs sees template text and addToast/property literals but
// NOT the strings a .ts helper RETURNS — exactly how English copy survived in
// utils/telemetryState.ts and utils/reviewQueue.ts after their surfaces were
// extracted (found by RU OCR 2026-12: the strings rendered inside the localized
// UI). Files listed here have their helper copy in the catalog: every
// copy-looking string literal reachable from a return statement or arrow body
// must be a catalog key. Add a file here when its helper copy moves into a
// catalog; mark an intentional data literal with `// i18n-ignore`.
// ---------------------------------------------------------------------------

const HELPER_FILES = [
  'src/utils/telemetryState.ts',
  'src/utils/reviewQueue.ts',
  'src/utils/health.ts',
  'src/utils/healthTone.ts',
]

const hasLetters = (value: string) => /\p{L}/u.test(value)
const looksLikeCopy = (value: string) => {
  if (!hasLetters(value)) return false
  return /\s/.test(value.trim()) || (/^[A-Z]/.test(value) && /[a-z]/.test(value))
}

function helperReturnLiteralFindings(relPath: string, sourceOverride?: string): string[] {
  const source = sourceOverride ?? readFileSync(join(dirname(fileURLToPath(import.meta.url)), '..', '..', relPath), 'utf8')
  const sf = ts.createSourceFile(relPath, source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS)
  const lines = source.split('\n')
  const ignored = (node: ts.Node) => {
    const { line } = sf.getLineAndCharacterOfPosition(node.getStart(sf))
    return (lines[line] ?? '').includes('i18n-ignore')
  }
  const report = (node: ts.Node, text: string): void => {
    if (!looksLikeCopy(text) || ignored(node)) return
    const { line } = sf.getLineAndCharacterOfPosition(node.getStart(sf))
    findings.push(`${relPath}:${line + 1} "${text.trim().slice(0, 80)}"`)
  }
  const findings: string[] = []
  // Walk once; template expressions flag their literal parts and recurse into
  // the interpolations, so nested object properties and conditionals inside a
  // returned value are covered too.
  const visit = (node: ts.Node): void => {
    if (ts.isTemplateExpression(node)) {
      for (const piece of [node.head, ...node.templateSpans.map((span) => span.literal)]) report(piece, piece.text)
      for (const span of node.templateSpans) visit(span.expression)
      return
    }
    if (ts.isStringLiteral(node) || ts.isNoSubstitutionTemplateLiteral(node)) {
      report(node, node.text)
      return
    }
    if (ts.isParenthesizedExpression(node)) {
      visit(node.expression)
      return
    }
    ts.forEachChild(node, visit)
  }
  const scanBody = (node: ts.ReturnStatement | ts.ArrowFunction): void => {
    const body = ts.isReturnStatement(node) ? node.expression : node.body && !ts.isBlock(node.body) ? node.body : undefined
    if (body) visit(body)
  }
  const walk = (node: ts.Node): void => {
    if (ts.isReturnStatement(node) || ts.isArrowFunction(node)) scanBody(node)
    ts.forEachChild(node, walk)
  }
  walk(sf)
  return findings
}

describe('extracted helper files keep UI copy in the catalog', () => {
  it('returns no copy-looking literals from helper functions', () => {
    expect(HELPER_FILES.flatMap((relPath) => helperReturnLiteralFindings(relPath))).toEqual([])
  })

  it('catches a re-introduced helper literal (self-test of the guard)', () => {
    const seeded = 'export const f = (s: string): string => `Hello ${s} world`\n'
    expect(helperReturnLiteralFindings('probe.ts', seeded)).toEqual(['probe.ts:1 "Hello"'])
    const ignored = 'export const f = (): string => "Only data" // i18n-ignore\n'
    expect(helperReturnLiteralFindings('probe.ts', ignored)).toEqual([])
  })
})
