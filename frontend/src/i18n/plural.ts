// CLDR pluralization for vue-i18n, driven by Intl.PluralRules.
//
// The Composition API `pluralRules` option is a locale map of functions
// `(choice, choicesLength) => number`, not an Intl.PluralRules instance: the
// return value is the zero-based index of the message form. A message must
// provide one form per CLDR category of its locale, in the canonical order
// below - the catalog guard enforces that count.

const CATEGORY_ORDER = ['zero', 'one', 'two', 'few', 'many', 'other'] as const

/** CLDR categories of a locale, sorted in canonical message-form order. */
export function pluralCategories(locale: string): string[] {
  const categories = new Intl.PluralRules(locale).resolvedOptions().pluralCategories
  const rank = (category: string): number => {
    const index = (CATEGORY_ORDER as readonly string[]).indexOf(category)
    return index === -1 ? CATEGORY_ORDER.length : index
  }
  return [...categories].sort((a, b) => rank(a) - rank(b))
}

/** vue-i18n plural rule: maps a count to the index of its form. */
export function pluralRuleFor(locale: string): (choice: number) => number {
  const selector = new Intl.PluralRules(locale)
  const categories = pluralCategories(locale)
  return (choice: number): number => {
    const index = categories.indexOf(selector.select(choice))
    // Never point past the forms the locale defines.
    return index === -1 ? categories.length - 1 : index
  }
}
