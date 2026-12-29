import { createApp } from 'vue'
import { createPinia } from 'pinia'

import { i18n, loadLocaleMessages } from './i18n'
import { applyDocumentLang, type AppLocale } from './i18n/locale'
import { DEFAULT_LOCALE } from './i18n/supported-locales'
import './assets/main.css'
import './assets/z-index.css'

async function bootstrap() {
  // Resolve the detected/stored locale before mounting so the first paint is
  // already translated: no EN flash and no <html lang> race (FR-008). A failed
  // chunk load falls back to English silently instead of blocking the app.
  const initialLocale = i18n.global.locale.value as AppLocale
  if (initialLocale !== DEFAULT_LOCALE) {
    try {
      await loadLocaleMessages(initialLocale)
    } catch {
      i18n.global.locale.value = DEFAULT_LOCALE
    }
  }
  applyDocumentLang(i18n.global.locale.value as AppLocale)

  // Import the app graph only after the locale is loaded: modules evaluate
  // top-level `t(...)` constants (settings fields, review presentation, the
  // datetime hint) at import time, and with RU messages still lazy those would
  // resolve against an empty catalog and stay frozen in the wrong language.
  const [{ default: App }, { default: router }] = await Promise.all([
    import('./App.vue'),
    import('./router'),
  ])

  const app = createApp(App)

  app.use(createPinia())
  app.use(i18n)
  app.use(router)

  app.mount('#app')
}

void bootstrap()
