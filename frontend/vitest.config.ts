import { defineConfig } from 'vitest/config'
import vue from '@vitejs/plugin-vue'
import VueI18nPlugin from '@intlify/unplugin-vue-i18n'
import { resolve } from 'path'

export default defineConfig({
  plugins: [
    vue(),
    // Mirror the Vite i18n plugin so tests see the same precompiled messages.
    VueI18nPlugin.vite({
      include: resolve(__dirname, 'src/locales/**/*.json'),
      runtimeOnly: true,
    }),
  ],
  test: {
    globals: true,
    environment: 'jsdom',
    include: ['tests/**/*.spec.ts'],
    setupFiles: ['tests/setup.ts'],
    coverage: {
      provider: 'v8',
      reporter: ['text', 'json', 'html'],
      exclude: [
        'node_modules/',
        'dist/',
        '**/*.d.ts',
        'coverage/**',
        'vitest.config.ts',
        'vite.config.ts'
      ]
    }
  },
  resolve: {
    alias: {
      '@': resolve(__dirname, 'src')
    }
  }
})
