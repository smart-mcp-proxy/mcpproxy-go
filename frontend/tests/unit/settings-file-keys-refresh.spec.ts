import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createRouter, createMemoryHistory } from 'vue-router'

// A hand edit of the config file reloads the core (config.reloaded); the open
// Settings page re-reads which settings the file sets, without reloading the form.

const getConfig = vi.hoisted(() => vi.fn())

vi.mock('@/services/api', () => ({
  default: {
    getConfig,
    getStatus: vi.fn().mockResolvedValue({ success: true, data: {} }),
    validateConfig: vi.fn(),
    applyConfig: vi.fn(),
  },
}))

import Settings from '@/views/Settings.vue'

describe('Settings: file keys follow an external edit', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    getConfig.mockReset()
    getConfig.mockResolvedValue({ success: true, data: { config: { server_edition: { enabled: false } }, file_keys: ['listen'] } })
  })

  it('re-reads file_keys on mcpproxy:config-reloaded, and stops after unmount', async () => {
    const router = createRouter({
      history: createMemoryHistory(),
      routes: [{ path: '/settings', name: 'settings', component: Settings, meta: { title: 'Settings' } }],
    })
    router.push('/settings')
    await router.isReady()
    const wrapper = mount(Settings, { global: { plugins: [router], stubs: { VueMonacoEditor: true } } })
    await flushPromises()
    const initial = getConfig.mock.calls.length

    window.dispatchEvent(new CustomEvent('mcpproxy:config-reloaded'))
    await flushPromises()
    expect(getConfig.mock.calls.length).toBe(initial + 1)

    wrapper.unmount()
    window.dispatchEvent(new CustomEvent('mcpproxy:config-reloaded'))
    await flushPromises()
    expect(getConfig.mock.calls.length).toBe(initial + 1)
  })
})
