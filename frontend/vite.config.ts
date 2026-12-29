import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import VueI18nPlugin from '@intlify/unplugin-vue-i18n'
import { resolve } from 'path'

// https://vitejs.dev/config/
export default defineConfig({
  plugins: [
    vue(),
    // Precompile catalog messages at build time; runtimeOnly drops the
    // message compiler from the bundle.
    VueI18nPlugin.vite({
      include: resolve(__dirname, 'src/locales/**/*.json'),
      runtimeOnly: true,
    }),
  ],
  base: '/ui/',
  resolve: {
    alias: {
      '@': resolve(__dirname, 'src'),
    },
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    rollupOptions: {
      output: {
        manualChunks: undefined,
      },
    },
  },
  server: {
    port: 3000,
    proxy: {
      '/api': {
        target: 'http://localhost:8085',
        changeOrigin: true,
      },
      // Copied MCP endpoints use the page origin, so the dev server must
      // forward MCP traffic to the core as well.
      '/mcp': {
        target: 'http://localhost:8085',
        changeOrigin: true,
      },
      '/events': {
        target: 'http://localhost:8085',
        changeOrigin: true,
        ws: true,
      },
    },
  },
})
