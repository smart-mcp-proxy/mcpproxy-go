// Spec 146 PR-2: the Instructions tab of ServerDetail is offered to an
// administrator once the core reports an instructions_status other than
// `none`, marks a held text, follows ?tab=instructions (the attention fix
// target), and is never offered to a tenant principal.
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createRouter, createWebHistory } from 'vue-router'
import { useAuthStore } from '@/stores/auth'
import api from '@/services/api'

const ok = <T,>(data: T) => Promise.resolve({ success: true, data })
let instructionsStatus: string | undefined = 'changed'

vi.mock('@/services/api', () => {
  const server = (name: string) => ({
    name, protocol: 'stdio', enabled: true, connected: true, quarantined: false, tool_count: 0, trust_mode: 'manual', incarnation: 3,
    ...(instructionsStatus ? { instructions_status: instructionsStatus } : {}),
    security_scan: { status: 'clean', risk_score: 0, last_scan_at: '2026-07-28T10:00:00Z', scanners_run: 1, scanners_failed: 0, scanners_total: 1 },
  })
  return { default: {
    hasAPIKey: vi.fn(() => true),
    getServers: vi.fn(() => ok({ servers: [server('alpha')] })),
    getToolApprovals: vi.fn(() => ok({ tools: [], count: 0 })),
    getServerTools: vi.fn(() => ok({ tools: [] })),
    getSecurityOverview: vi.fn(() => ok({ scanners_enabled: 0, docker_available: true })),
    getScanReport: vi.fn(() => ok({ job_id: 'scan-alpha-1', risk_score: 0, findings: [] })),
    getScanStatus: vi.fn(() => ok({ id: 'scan-alpha-1', status: 'completed', scan_pass: 1 })),
    getServerLogs: vi.fn(() => ok({ logs: [] })),
    discoverServerTools: vi.fn(() => ok({})),
    getConfig: vi.fn(() => ok({ config: { server_edition: {} } })),
    getStatus: vi.fn(() => ok({})),
    getServerSkills: vi.fn(() => ok({ enabled: false, supported: false, skills: [] })),
    getServerInstructions: vi.fn(() => ok({
      server: 'alpha', incarnation: 3, status: 'changed', blocked: false,
      approved: { text: 'old', hash: 'in1-old', approved_by: 'baseline' }, previous_approved: null, approved_history: null,
      current: { text: 'new', hash: 'in1-new', bytes: 3 }, unusable_reason: null, operator_review_required: false,
      scan: null, served_check: null, served: true,
    })),
  } }
})

async function mountServerDetail(path: string, tenant = false) {
  const pinia = createPinia()
  setActivePinia(pinia)
  if (tenant) {
    ;(api.hasAPIKey as any).mockReturnValue(false)
    const auth = useAuthStore()
    auth.isTeamsEdition = true
    auth.user = { role: 'user', email: 'u@example.com' } as any
  } else {
    ;(api.hasAPIKey as any).mockReturnValue(true)
  }
  const ServerDetail = (await import('@/views/ServerDetail.vue')).default
  const router = createRouter({ history: createWebHistory(), routes: [{ path: '/servers/:serverName', component: { template: '<div/>' } }] })
  await router.push(path)
  await router.isReady()
  const wrapper = mount(ServerDetail, { props: { serverName: 'alpha' }, global: { plugins: [pinia, router] } })
  await flushPromises(); await flushPromises()
  return { wrapper, router }
}

beforeEach(() => { vi.clearAllMocks(); instructionsStatus = 'changed' })

describe('ServerDetail Instructions tab (Spec 146)', () => {
  it('shows the tab with a review dot for a held change', async () => {
    const { wrapper } = await mountServerDetail('/servers/alpha')
    expect(wrapper.find('[data-test="instructions-tab"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="instructions-tab-dot"]').exists()).toBe(true)
    expect(api.getServerInstructions).not.toHaveBeenCalled()
  })

  it('hides the tab before the first capture and on an older core', async () => {
    instructionsStatus = 'none'
    expect((await mountServerDetail('/servers/alpha')).wrapper.find('[data-test="instructions-tab"]').exists()).toBe(false)
    instructionsStatus = undefined
    expect((await mountServerDetail('/servers/alpha')).wrapper.find('[data-test="instructions-tab"]').exists()).toBe(false)
  })

  it('opens on ?tab=instructions (the attention fix target) and loads the panel', async () => {
    const { wrapper } = await mountServerDetail('/servers/alpha?tab=instructions')
    expect(wrapper.get('[data-test="instructions-tab"]').classes()).toContain('tab-active')
    expect(wrapper.find('[data-test="instructions-panel"]').exists()).toBe(true)
    expect(api.getServerInstructions).toHaveBeenCalledWith('alpha')
    expect(wrapper.find('[data-test="instructions-approve"]').exists()).toBe(true)
  })

  it('writes ?tab=instructions when the tab is clicked', async () => {
    const { wrapper, router } = await mountServerDetail('/servers/alpha?tab=tools')
    await wrapper.get('[data-test="instructions-tab"]').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.query.tab).toBe('instructions')
  })

  it('follows a query-only link to the tab from the same server page', async () => {
    const { wrapper, router } = await mountServerDetail('/servers/alpha?tab=review')
    await router.push('/servers/alpha?tab=instructions'); await flushPromises()
    expect(wrapper.get('[data-test="instructions-tab"]').classes()).toContain('tab-active')
  })

  it('a move to another server is left to the server watcher', async () => {
    const { wrapper, router } = await mountServerDetail('/servers/alpha?tab=tools')
    await router.push('/servers/beta?tab=instructions'); await flushPromises()
    // props.serverName is still alpha in this harness: the query watcher must not act on another server's URL.
    expect(wrapper.get('[data-test="instructions-tab"]').classes()).not.toContain('tab-active')
  })

  it('refreshes the review dot when this server\'s instructions change', async () => {
    const { wrapper } = await mountServerDetail('/servers/alpha')
    expect(wrapper.find('[data-test="instructions-tab-dot"]').exists()).toBe(true)
    instructionsStatus = 'approved'
    window.dispatchEvent(new CustomEvent('mcpproxy:instructions-changed', { detail: { payload: { server: 'alpha', status: 'approved' } } }))
    await flushPromises(); await flushPromises()
    expect(wrapper.find('[data-test="instructions-tab-dot"]').exists()).toBe(false)
  })

  it('a tenant never gets the tab or the request', async () => {
    const { wrapper } = await mountServerDetail('/servers/alpha?tab=instructions', true)
    expect(wrapper.find('[data-test="instructions-tab"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="instructions-panel"]').exists()).toBe(false)
    expect(api.getServerInstructions).not.toHaveBeenCalled()
  })
})
