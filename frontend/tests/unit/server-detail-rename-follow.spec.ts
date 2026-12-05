import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createRouter, createWebHistory } from 'vue-router'

// A rename's servers.changed can reach the store before the POST answers: the
// old name then leaves the list while the dialog is still waiting. The page
// must still follow the server to its new address.

let resolveRename: (v: unknown) => void = () => {}

vi.mock('@/services/api', () => {
  const ok = (data: unknown = {}) => Promise.resolve({ success: true, data })
  return {
    default: {
      getServers: vi.fn(() => ok({ servers: [{ name: 'gh', protocol: 'stdio', enabled: true, connected: true, quarantined: false, tool_count: 0, incarnation: 1 }] })),
      getServerTools: vi.fn(() => ok({ tools: [], incarnation: 1 })),
      getToolApprovals: vi.fn(() => ok({ tools: [], count: 0, incarnation: 1 })),
      getServerLogs: vi.fn(() => ok({ logs: [] })),
      getSecurityOverview: vi.fn(() => ok({ scanners_enabled: 0, docker_available: true })),
      listScanners: vi.fn(() => ok([])),
      getScanReport: vi.fn(() => ok({})),
      getScanStatus: vi.fn(() => ok({})),
      getToolDiff: vi.fn(() => ok({})),
      renameServer: vi.fn(() => new Promise(r => { resolveRename = r })),
    },
  }
})

let pinia: ReturnType<typeof createPinia>
let wrapper: ReturnType<typeof mount> | null = null

beforeEach(() => {
  pinia = createPinia()
  setActivePinia(pinia)
  vi.clearAllMocks()
})

afterEach(async () => {
  wrapper?.unmount()
  wrapper = null
  const { useServersStore } = await import('@/stores/servers')
  useServersStore(pinia).cleanupEventListeners()
})

describe('ServerDetail — rename', () => {
  it('follows the server when the old name leaves the list before the rename answers', async () => {
    const ServerDetail = (await import('@/views/ServerDetail.vue')).default
    const router = createRouter({
      history: createWebHistory(),
      routes: [
        { path: '/servers', component: { template: '<div/>' } },
        { path: '/servers/:serverName', component: { template: '<div/>' } },
      ],
    })
    await router.push('/servers/gh')
    await router.isReady()
    wrapper = mount(ServerDetail, {
      props: { serverName: 'gh' },
      global: { plugins: [pinia, router], stubs: { BaseDialog: { template: '<div><slot /></div>' } } },
    })
    await flushPromises()
    ;(wrapper.vm as any).openRename()
    await flushPromises()
    await wrapper.get('[data-test="server-rename-input"]').setValue('github')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    // servers.changed arrives first: the old name is gone from the store.
    const { useServersStore } = await import('@/stores/servers')
    useServersStore(pinia).servers = []
    await flushPromises()

    resolveRename({ from: 'gh', to: 'github', moved: {}, purged: {}, profiles: [] })
    await flushPromises()
    await flushPromises()
    expect(router.currentRoute.value.path).toBe('/servers/github')
  })
})
