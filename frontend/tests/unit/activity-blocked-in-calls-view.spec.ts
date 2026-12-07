import { describe, it, expect, beforeEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createRouter, createMemoryHistory } from 'vue-router'

// Spec 109 FR-070 / US6-6 (T168): a refused attempt is stored as a
// `policy_decision` row (status `blocked`). The Tool calls view lists one row
// per call attempt, so with no filter it shows refused attempts beside the
// calls that ran (REST `attempts=true`): "N blocked" in the header matches rows
// in the same view without a click. A companion decision (its tool_call row is
// the attempt) and an allow verdict are not attempts and stay out.

const CALL = {
  id: 'c1',
  type: 'tool_call',
  status: 'success',
  timestamp: '2026-09-20T10:04:00Z',
  server_name: 'fixture',
  tool_name: 'read',
  request_id: 'r1',
  duration_ms: 10,
}
const REFUSAL = {
  id: 'p1',
  type: 'policy_decision',
  status: 'blocked',
  timestamp: '2026-09-20T10:06:00Z',
  server_name: 'fixture',
  tool_name: 'write',
  request_id: 'r2',
  metadata: { block_reason: 'profile refused' },
}

const COMPANION = {
  id: 'p2',
  type: 'policy_decision',
  status: 'blocked',
  companion: true,
  timestamp: '2026-09-20T10:05:01Z',
  server_name: 'fixture',
  tool_name: 'flaky',
  request_id: 'r3',
}
const ALLOW = {
  id: 'p3',
  type: 'policy_decision',
  status: 'allow',
  timestamp: '2026-09-20T10:05:30Z',
  server_name: 'fixture',
  tool_name: 'read',
  request_id: 'r4',
}

const mockState = vi.hoisted(() => ({
  rows: [] as unknown[],
  summary: {} as Record<string, unknown>,
  serverIgnoresAttempts: false,
}))

vi.mock('@/services/api', () => {
  const ok = (data: unknown) => Promise.resolve({ success: true, data })
  return {
    default: {
      getActivities: vi.fn((params?: { type?: string; status?: string; attempts?: boolean }) => {
        const types = params?.type ? params.type.split(',') : null
        let rows = mockState.rows as Array<{ type: string; status: string; companion?: boolean }>
        if (types) rows = rows.filter(a => types.includes(a.type))
        // The server's attempts selection is deliberately NOT emulated when
        // mockState.serverIgnoresAttempts is set, to pin the client-side guard.
        if (params?.attempts && !mockState.serverIgnoresAttempts) {
          rows = rows.filter(a => a.type !== 'policy_decision' || (a.status === 'blocked' && !a.companion))
        }
        if (params?.status) rows = rows.filter(a => a.status === params.status)
        return ok({ activities: rows, total: rows.length, limit: 200, offset: 0 })
      }),
      getActivitySummary: vi.fn(() => ok(mockState.summary)),
      getSessions: vi.fn(() => ok({ sessions: [] })),
      getActivityExportUrl: vi.fn(() => 'http://localhost/api/v1/activity/export?format=json'),
    },
  }
})

async function mountActivityAt(path: string) {
  const api = (await import('@/services/api')).default as unknown as { getActivities: ReturnType<typeof vi.fn> }
  const Activity = (await import('@/views/Activity.vue')).default
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/activity', component: Activity },
      { path: '/servers/:serverName', component: { template: '<div/>' } },
    ],
  })
  await router.push(path)
  await router.isReady()
  const wrapper = mount(Activity, { global: { plugins: [createPinia(), router] } })
  await flushPromises()
  await flushPromises()
  return { wrapper, router, api }
}

describe('Activity - refused attempts in the Tool calls view (T168)', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    window.localStorage.clear()
    mockState.rows = [CALL, REFUSAL]
    mockState.serverIgnoresAttempts = false
    mockState.summary = { period: '24h', total_count: 3, call_count: 2, success_count: 1, blocked_count: 1 }
  })

  it('lists refused attempts with no filter, one row per attempt, newest first', async () => {
    mockState.rows = [CALL, COMPANION, ALLOW, REFUSAL]
    const { wrapper, api } = await mountActivityAt('/activity')

    expect(api.getActivities).toHaveBeenCalledWith(
      expect.objectContaining({ type: 'tool_call,internal_tool_call,policy_decision', attempts: true })
    )
    const rows = wrapper.findAll('[data-test="activity-row"]')
    expect(rows).toHaveLength(2)
    expect(rows[0].text()).toContain('write')
    expect(rows[1].text()).toContain('read')
    expect(wrapper.find('[data-test="activity-active-filters-empty"]').text()).toBe('No filters applied')
    // The header's "1 blocked" is the refused row already on screen.
    expect(wrapper.find('[data-test="activity-compact-blocked"]').text()).toBe('1 blocked')
  })

  it('keeps companions and allow verdicts out even when the server sends them (tenant path)', async () => {
    mockState.rows = [CALL, COMPANION, ALLOW, REFUSAL]
    mockState.serverIgnoresAttempts = true
    const { wrapper } = await mountActivityAt('/activity')
    const rows = wrapper.findAll('[data-test="activity-row"]')
    expect(rows).toHaveLength(2)
    expect(wrapper.text()).not.toContain('flaky')
  })

  it('the "1 blocked" chip names refused calls and narrows to the blocked rows', async () => {
    const { wrapper, router, api } = await mountActivityAt('/activity')
    expect(wrapper.findAll('[data-test="activity-row"]')).toHaveLength(2)

    const chip = wrapper.find('[data-test="activity-compact-blocked"]')
    expect(chip.attributes('title')).toContain('refused')

    api.getActivities.mockClear()
    await chip.trigger('click')
    await flushPromises()
    await flushPromises()

    expect(api.getActivities).toHaveBeenCalledTimes(1)
    expect(api.getActivities).toHaveBeenCalledWith(
      expect.objectContaining({ type: 'tool_call,internal_tool_call,policy_decision', status: 'blocked', attempts: true })
    )
    expect(router.currentRoute.value.query.status).toBe('blocked')
    expect(wrapper.findAll('[data-test="activity-row"]')).toHaveLength(1)
    expect(wrapper.findAll('[data-test="activity-row"]')[0].text()).toContain('write')
  })

  it('?status=blocked deep links list the refused attempts', async () => {
    const { wrapper } = await mountActivityAt('/activity?view=calls&status=blocked')
    expect(wrapper.findAll('[data-test="activity-row"]')).toHaveLength(1)
    expect(wrapper.findAll('[data-test="activity-row"]')[0].text()).toContain('write')
  })

  it('a Tool calls table holding only refused attempts shows them, with no offer', async () => {
    mockState.rows = [REFUSAL]
    mockState.summary = { period: '24h', total_count: 1, call_count: 1, blocked_count: 1 }
    const { wrapper } = await mountActivityAt('/activity?view=calls')
    expect(wrapper.findAll('[data-test="activity-row"]')).toHaveLength(1)
    expect(wrapper.find('[data-test="activity-empty-show-blocked"]').exists()).toBe(false)
  })

  it('an explicit type filter overrides the attempts selection', async () => {
    const { api } = await mountActivityAt('/activity?view=calls&type=tool_call')
    const params = api.getActivities.mock.calls.at(-1)?.[0] as Record<string, unknown>
    expect(params.type).toBe('tool_call')
    expect(params.attempts).toBeUndefined()
  })

  it('the offer still lists refusals when an explicit type filter excludes policy_decision (#1466)', async () => {
    mockState.rows = [REFUSAL]
    mockState.summary = { period: '24h', total_count: 1, call_count: 1, blocked_count: 1 }
    mockState.rows = [REFUSAL, COMPANION]
    const { wrapper, router, api } = await mountActivityAt('/activity?view=calls&type=tool_call')

    const button = wrapper.find('[data-test="activity-empty-show-blocked"]')
    expect(button.exists()).toBe(true)
    expect(button.text()).toBe('Show 1 blocked attempt')
    await button.trigger('click')
    await flushPromises()
    await flushPromises()
    // The type override is dropped, so the attempts selection applies again:
    // the companion decision is not a second blocked attempt.
    expect(router.currentRoute.value.query.type).toBeUndefined()
    expect(router.currentRoute.value.query.status).toBe('blocked')
    expect(api.getActivities).toHaveBeenLastCalledWith(expect.objectContaining({ attempts: true, status: 'blocked' }))
    expect(wrapper.findAll('[data-test="activity-row"]')).toHaveLength(1)
    expect(wrapper.findAll('[data-test="activity-row"]')[0].text()).toContain('write')
  })

  it('pluralises the offer for several blocked attempts', async () => {
    mockState.rows = []
    mockState.summary = { period: '24h', total_count: 2, call_count: 2, blocked_count: 2 }
    const { wrapper } = await mountActivityAt('/activity?view=calls&type=tool_call')
    expect(wrapper.find('[data-test="activity-empty-show-blocked"]').text()).toBe('Show 2 blocked attempts')
  })

  it('offers nothing on the All view, which already lists refusals', async () => {
    mockState.rows = [REFUSAL]
    const { wrapper, api } = await mountActivityAt('/activity?view=all')
    expect(wrapper.findAll('[data-test="activity-row"]')).toHaveLength(1)
    expect(wrapper.find('[data-test="activity-empty-show-blocked"]').exists()).toBe(false)
    const params = api.getActivities.mock.calls.at(-1)?.[0] as Record<string, unknown>
    expect(params.attempts).toBeUndefined()
  })

  it('the export of the Tool calls view asks for the same attempts', async () => {
    const { wrapper } = await mountActivityAt('/activity')
    const api = (await import('@/services/api')).default as unknown as { getActivityExportUrl: ReturnType<typeof vi.fn> }
    const exportButtons = wrapper.findAll('button').filter(b => /json/i.test(b.text()))
    if (exportButtons.length > 0) {
      await exportButtons[0].trigger('click')
      expect(api.getActivityExportUrl).toHaveBeenCalledWith(expect.objectContaining({ attempts: true }))
    } else {
      // The export control lives behind a menu; call the view's export directly.
      ;(wrapper.vm as unknown as { exportActivities: (f: string) => void }).exportActivities('json')
      expect(api.getActivityExportUrl).toHaveBeenCalledWith(expect.objectContaining({ attempts: true }))
    }
  })

  it('says "1 call", not "1 calls", on the Events tile', async () => {
    window.localStorage.setItem('mcpproxy.activity.filtersExpanded', 'true')
    mockState.summary = { period: '24h', total_count: 3, call_count: 1, success_count: 1, blocked_count: 1 }
    const one = await mountActivityAt('/activity')
    expect(one.wrapper.find('[data-test="kpi-card-total"] .stat-desc').text()).toBe('1 call')

    mockState.summary = { period: '24h', total_count: 3, call_count: 2, success_count: 2, blocked_count: 1 }
    const two = await mountActivityAt('/activity')
    expect(two.wrapper.find('[data-test="kpi-card-total"] .stat-desc').text()).toBe('2 calls')
  })
})
