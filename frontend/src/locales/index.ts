// Namespace fragment assembly.
//
// Each `src/locales/<locale>/<namespace>.json` file is one ownership unit.
// EN fragments are eager (the reference locale, always in the bundle); every
// other locale is a lazy chunk loaded on demand by `loadLocaleMessages`.

import { DEFAULT_LOCALE, type AppLocale } from '@/i18n/supported-locales'

export type MessageTree = { [key: string]: string | MessageTree }

type NamespaceModule = { default: MessageTree }
type NamespaceLoader = () => Promise<NamespaceModule>

const enModules = import.meta.glob('./en/*.json', { eager: true }) as Record<string, NamespaceModule>
const localeModules = import.meta.glob('./*/*.json') as Record<string, NamespaceLoader>

function namespaceOf(path: string): string {
  return path.slice(path.lastIndexOf('/') + 1, -'.json'.length)
}

function assemble(modules: Record<string, NamespaceModule>): MessageTree {
  const tree: MessageTree = {}
  for (const [path, module] of Object.entries(modules)) {
    tree[namespaceOf(path)] = module.default
  }
  return tree
}

export const enMessages: MessageTree = assemble(enModules)

/**
 * Resolve one locale's fragments. EN is already in the bundle; every other
 * locale loads only its own directory from the lazy glob.
 */
export async function loadLocale(locale: AppLocale): Promise<MessageTree> {
  if (locale === DEFAULT_LOCALE) return enMessages
  const prefix = `./${locale}/`
  const entries = await Promise.all(
    Object.entries(localeModules)
      .filter(([path]) => path.startsWith(prefix))
      .map(async ([path, load]) => [namespaceOf(path), (await load()).default] as const),
  )
  return Object.fromEntries(entries)
}
