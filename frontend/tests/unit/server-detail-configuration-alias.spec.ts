// The Configuration tab's label is a common deep-link spelling. Accepting it
// as an alias for `config` keeps such links on the tab they name instead of
// silently falling back to Tools.
import { describe, it, expect, beforeEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createRouter, createWebHistory } from 'vue-router'

const state = { server: {} as Record<string, unknown> }

vi.mock('@/services/api', () => {
  const ok = (data: unknown = {}) => Promise.resolve({ success: true, data })
  return {
    default: {
      getServers: vi.fn(() => ok({ servers: [state.server] })),
      getServerTools: vi.fn(() => ok({ tools: [] })),
      getToolApprovals: vi.fn(() => ok({ tools: [], count: 0 })),
      getToolDiff: vi.fn(() => ok({})),
      getSecurityOverview: vi.fn(() => ok({})),
      listScanners: vi.fn(() => ok({ scanners: [] })),
      getScanReport: vi.fn(() => ok({})),
      getServerLogs: vi.fn(() => ok({ logs: [] })),
      discoverServerTools: vi.fn(() => ok({})),
    },
  }
})

async function mountDetail(path: string) {
  state.server = {
    name: 'probe', protocol: 'http', enabled: true, connected: false,
    quarantined: false, tool_count: 0,
  }
  const ServerDetail = (await import('@/views/ServerDetail.vue')).default
  const router = createRouter({
    history: createWebHistory(),
    routes: [{ path: '/servers/:serverName', component: { template: '<div/>' } }],
  })
  await router.push(path)
  await router.isReady()
  const wrapper = mount(ServerDetail, {
    props: { serverName: 'probe' },
    global: { plugins: [createPinia(), router] },
  })
  await flushPromises()
  await flushPromises()
  return { wrapper, router }
}

describe('ServerDetail ?tab=configuration alias', () => {
  beforeEach(() => setActivePinia(createPinia()))

  it('opens the Configuration tab and canonicalises the URL to ?tab=config', async () => {
    const { wrapper, router } = await mountDetail('/servers/probe?tab=configuration')
    const configTab = wrapper.findAll('[role="tab"]').find(tab => tab.text() === 'Configuration')
    expect(configTab).toBeTruthy()
    expect(configTab!.classes()).toContain('tab-active')
    expect(router.currentRoute.value.query.tab).toBe('config')
  })
})
