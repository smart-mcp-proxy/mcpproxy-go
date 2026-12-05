import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import SessionTimeline from '@/components/activity/SessionTimeline.vue'
import { setAvailableFeatures } from '@/composables/useScopeQuery'
import { callToolCarrier, callToolResponseAdds, hasTimelineRow, isCallToolMirror, timelineCallName } from '@/utils/workSessions'
import { WS_FAILED, timelinePage } from './fixtures/workSessions124'

// An agent calls an upstream tool through call_tool_read / _write /
// _destructive. MCPProxy stores the upstream tool_call row and a call_tool_*
// row for the same dispatch. The timeline shows the call once, by its
// server:tool name; its details say which call_tool_* variant carried it and
// how long that call took end to end.

const door = vi.hoisted(() => ({ page: null as Record<string, unknown> | null, bodies: null as Record<string, unknown> | null }))

vi.mock('@/services/api', () => ({
  default: {
    getWorkSessionTimeline: vi.fn((_id: string, params: { include_bodies?: boolean } = {}) =>
      Promise.resolve(params.include_bodies ? door.bodies : door.page)),
  },
}))

const stub = { template: '<div />' }

async function mountTimeline() {
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/activity', name: 'activity', component: stub },
      { path: '/clients', name: 'clients', component: stub },
      { path: '/tokens', name: 'tokens', component: stub },
      { path: '/profiles/:name', name: 'profile-editor', component: stub },
    ],
  })
  await router.push(`/activity?view=sessions&ws=${WS_FAILED.id}&at=failure:2`)
  await router.isReady()
  const wrapper = mount(SessionTimeline, { global: { plugins: [router] }, attachTo: document.body })
  await flushPromises()
  return wrapper
}

const rowAt = (wrapper: any, index: number) => wrapper.get(`[data-test="timeline-row"][data-index="${index}"]`)

const mirror = {
  id: 'm1',
  type: 'internal_tool_call',
  status: 'error',
  timestamp: '2026-11-26T22:40:00.251Z',
  server_name: 'tickets',
  tool_name: 'call_tool_write',
  duration_ms: 385,
  metadata: { target_server: 'tickets', target_tool: 'export_report', tool_variant: 'call_tool_write' },
}

describe('call_tool_* calls on the timeline', () => {
  it('knows a call_tool_* row from every other row', () => {
    expect(isCallToolMirror(mirror as any)).toBe(true)
    expect(isCallToolMirror({ type: 'internal_tool_call', tool_name: 'retrieve_tools' } as any)).toBe(false)
    expect(isCallToolMirror({ type: 'internal_tool_call', tool_name: 'code_execution' } as any)).toBe(false)
    // An upstream tool may have any name.
    expect(isCallToolMirror({ type: 'tool_call', tool_name: 'call_tool_read' } as any)).toBe(false)
    expect(isCallToolMirror(undefined)).toBe(false)
  })

  it('names a call server:tool, and a call_tool_* row by the tool it called', () => {
    expect(timelineCallName('call', { type: 'tool_call', server_name: 'tickets', tool_name: 'export_report' } as any)).toBe('tickets:export_report')
    expect(timelineCallName('internal_call', mirror as any)).toBe('tickets:export_report')
    // Other built-ins keep their own name: the server is the one they were asked about.
    expect(timelineCallName('internal_call', { type: 'internal_tool_call', server_name: 'github', tool_name: 'retrieve_tools' } as any)).toBe('retrieve_tools')
    expect(timelineCallName('internal_call', { type: 'internal_tool_call', tool_name: 'code_execution' } as any)).toBe('code_execution')
    // A call_tool_* row that names no tool (an old row) keeps its own name.
    expect(timelineCallName('internal_call', { type: 'internal_tool_call', server_name: 'tickets', tool_name: 'call_tool_read' } as any)).toBe('call_tool_read')
  })

  it('reads the variant and its end-to-end time from the call row', () => {
    expect(callToolCarrier({ type: 'tool_call', metadata: { tool_variant: 'call_tool_write', variant_duration_ms: 385, variant_duration_us: 385400 } } as any))
      .toEqual({ variant: 'call_tool_write', endToEndMs: 385.4 })
    // Under a millisecond: only the microseconds say it.
    expect(callToolCarrier({ type: 'tool_call', metadata: { tool_variant: 'call_tool_read', variant_duration_us: 300 } } as any))
      .toEqual({ variant: 'call_tool_read', endToEndMs: 0.3 })
    // tool_variant alone: a direct-surface call records the recommended
    // variant too, so it says nothing about what carried the call.
    expect(callToolCarrier({ type: 'tool_call', metadata: { tool_variant: 'call_tool_read' } } as any)).toBeNull()
    // A call_tool_* row is the variant itself; its own duration is end to end.
    expect(callToolCarrier(mirror as any)).toEqual({ variant: 'call_tool_write' })
    // REST, code_execution sub-calls: no variant.
    expect(callToolCarrier({ type: 'tool_call', metadata: {} } as any)).toBeNull()
    expect(callToolCarrier({ type: 'internal_tool_call', tool_name: 'retrieve_tools' } as any)).toBeNull()
  })

  it('reads the variant and its time from the folded call_tool_* row, also on an old call row', () => {
    // A row written before variant_duration was recorded: the folded row has the time.
    expect(callToolCarrier({ type: 'tool_call', metadata: {} } as any, mirror as any)).toEqual({ variant: 'call_tool_write', endToEndMs: 385 })
    // The call row's own end-to-end time wins when it has one.
    expect(callToolCarrier({ type: 'tool_call', metadata: { tool_variant: 'call_tool_write', variant_duration_us: 380000 } } as any, mirror as any))
      .toEqual({ variant: 'call_tool_write', endToEndMs: 380 })
  })

  it('every call row opens in its timeline; a folded call_tool_* row opens at its call', () => {
    expect(hasTimelineRow({ work_session_id: 'ws', type: 'tool_call' })).toBe(true)
    expect(hasTimelineRow({ work_session_id: 'ws', type: 'internal_tool_call' })).toBe(true)
  })
})

describe('Session timeline: a call made through call_tool_*', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    setAvailableFeatures([])
  })

  it('shows the variant and the end-to-end time in the details of the call row', async () => {
    const page = timelinePage()
    const failed = (page.rows[4] as any)
    failed.activity.metadata = { tool_variant: 'call_tool_write', variant_duration_ms: 385, variant_duration_us: 385000 }
    door.page = page
    door.bodies = { ...page, rows: [failed] }
    const wrapper = await mountTimeline()
    const row = rowAt(wrapper, 14)
    expect(row.get('[data-test="timeline-tool"]').text()).toBe('github:list_issues')
    expect(row.text()).not.toContain('built-in tool')
    expect(row.get('[data-test="timeline-duration"]').text()).toBe('42ms')
    await wrapper.get('[data-test="timeline-expand-14"]').trigger('click')
    await flushPromises()
    const detail = wrapper.get('[data-test="timeline-detail-14"]').text()
    expect(detail).toContain('Duration: 42ms')
    expect(detail).toContain('Called through: call_tool_write')
    expect(detail).toContain('End to end: 385ms')
  })

  it('a call_tool_* row, if one is served, is named by the tool it called and not as a built-in', async () => {
    const page = timelinePage()
    ;(page.rows[1] as any).kind = 'internal_call'
    ;(page.rows[1] as any).activity = mirror
    door.page = page
    door.bodies = { ...page, rows: [page.rows[1]] }
    const wrapper = await mountTimeline()
    const row = rowAt(wrapper, 11)
    expect(row.get('[data-test="timeline-tool"]').text()).toBe('tickets:export_report')
    expect(row.text()).not.toContain('built-in tool')
    await wrapper.get('[data-test="timeline-expand-11"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-test="timeline-detail-11"]').text()).toContain('Called through: call_tool_write')
  })
})

describe('Session timeline: the folded call_tool_* row', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    setAvailableFeatures([])
  })

  it('shows the response the call_tool_* row recorded when it says more than the call row', async () => {
    const page = timelinePage()
    const failed = page.rows[4] as any
    failed.call_tool = { ...mirror, id: 'm14' }
    door.page = page
    door.bodies = {
      ...page,
      rows: [{ ...failed, activity: { ...failed.activity, response: 'shortened' }, call_tool: { ...mirror, id: 'm14', response: 'the full upstream response' } }],
    }
    const wrapper = await mountTimeline()
    await wrapper.get('[data-test="timeline-expand-14"]').trigger('click')
    await flushPromises()
    const detail = wrapper.get('[data-test="timeline-detail-14"]').text()
    expect(detail).toContain('Called through: call_tool_write')
    expect(detail).toContain('End to end: 385ms')
    expect(wrapper.get('[data-test="timeline-variant-response-14"]').text()).toContain('Response recorded by call_tool_write')
    expect(detail).toContain('the full upstream response')
  })

  it('does not repeat a response that is the same', async () => {
    const page = timelinePage()
    const failed = page.rows[4] as any
    failed.call_tool = { ...mirror, id: 'm14' }
    door.page = page
    door.bodies = {
      ...page,
      rows: [{ ...failed, activity: { ...failed.activity, response: 'same' }, call_tool: { ...mirror, id: 'm14', response: 'same' } }],
    }
    const wrapper = await mountTimeline()
    await wrapper.get('[data-test="timeline-expand-14"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-test="timeline-variant-response-14"]').exists()).toBe(false)
  })
})

describe('Session timeline: bodies of a call with a folded call_tool_* row', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    setAvailableFeatures([])
  })

  it('shows the arguments the call_tool_* row recorded when the call row has none (a shed call)', async () => {
    const page = timelinePage()
    const failed = page.rows[4] as any
    failed.call_tool = { ...mirror, id: 'm14' }
    door.page = page
    door.bodies = {
      ...page,
      rows: [{ ...failed, activity: { ...failed.activity, arguments: undefined, response: '' }, call_tool: { ...mirror, id: 'm14', arguments: { name: 'tickets:export_report', args_json: '{"q":1}' } } }],
    }
    const wrapper = await mountTimeline()
    await wrapper.get('[data-test="timeline-expand-14"]').trigger('click')
    await flushPromises()
    const detail = wrapper.get('[data-test="timeline-detail-14"]').text()
    expect(detail).not.toContain('No arguments recorded')
    expect(detail).toContain('tickets:export_report')
  })

  it('reads the bodies of the folded row when retention removed the call row\'s own', async () => {
    const page = timelinePage()
    const failed = page.rows[4] as any
    failed.bodies_removed = true
    failed.call_tool = { ...mirror, id: 'm14' }
    door.page = page
    door.bodies = { ...page, rows: [{ ...failed, call_tool: { ...mirror, id: 'm14', response: 'kept by the variant' } }] }
    const wrapper = await mountTimeline()
    await wrapper.get('[data-test="timeline-expand-14"]').trigger('click')
    await flushPromises()
    const detail = wrapper.get('[data-test="timeline-detail-14"]').text()
    expect(detail).toContain('Retention removed this row\'s own arguments and response')
    expect(detail).toContain('kept by the variant')
  })
})

describe('Session timeline: reading the bodies of a call whose own were removed', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    setAvailableFeatures([])
  })

  it('offers Retry when the read fails, not the retention note', async () => {
    const page = timelinePage()
    const failed = page.rows[4] as any
    failed.bodies_removed = true
    failed.call_tool = { ...mirror, id: 'm14' }
    door.page = page
    const api = (await import('@/services/api')).default as any
    api.getWorkSessionTimeline.mockImplementation((_id: string, params: { include_bodies?: boolean } = {}) =>
      params.include_bodies ? Promise.reject(Object.assign(new Error('Server error'), { status: 500 })) : Promise.resolve(door.page))
    const wrapper = await mountTimeline()
    await wrapper.get('[data-test="timeline-expand-14"]').trigger('click')
    await flushPromises()
    const detail = wrapper.get('[data-test="timeline-detail-14"]').text()
    expect(detail).toContain('Retry')
    expect(detail).not.toContain('were removed by retention')
  })
})

describe('Session timeline: a row folded into its call after the page was read', () => {
  beforeEach(async () => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    setAvailableFeatures([])
    const api = (await import('@/services/api')).default as any
    api.getWorkSessionTimeline.mockImplementation((_id: string, params: { include_bodies?: boolean } = {}) =>
      Promise.resolve(params.include_bodies ? door.bodies : door.page))
  })

  it('says so instead of "no longer in this timeline"', async () => {
    const page = timelinePage()
    ;(page.rows[1] as any).kind = 'internal_call'
    ;(page.rows[1] as any).activity = { ...mirror, id: 'm11' }
    door.page = page
    const call = { ...(page.rows[4] as any), call_tool: { ...mirror, id: 'm11' } }
    door.bodies = { ...page, rows: [call] }
    const wrapper = await mountTimeline()
    await wrapper.get('[data-test="timeline-expand-11"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-test="timeline-detail-11"]').text()).toContain('now part of its call\'s row')
  })
})

describe('Session timeline: a call_tool_* row that arrives with the body read', () => {
  beforeEach(async () => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    setAvailableFeatures([])
    const api = (await import('@/services/api')).default as any
    api.getWorkSessionTimeline.mockImplementation((_id: string, params: { include_bodies?: boolean } = {}) =>
      Promise.resolve(params.include_bodies ? door.bodies : door.page))
  })

  it('names the variant and its time from it', async () => {
    const page = timelinePage()
    const failed = page.rows[4] as any
    door.page = page
    door.bodies = { ...page, rows: [{ ...failed, call_tool: { ...mirror, id: 'm14' } }] }
    const wrapper = await mountTimeline()
    await wrapper.get('[data-test="timeline-expand-14"]').trigger('click')
    await flushPromises()
    const detail = wrapper.get('[data-test="timeline-detail-14"]').text()
    expect(detail).toContain('Called through: call_tool_write')
    expect(detail).toContain('End to end: 385ms')
  })
})

describe('callToolResponseAdds', () => {
  it('does not repeat a text-only result that is the call row\'s response', () => {
    expect(callToolResponseAdds('{"content":[{"type":"text","text":"hello"}]}', 'hello')).toBe(false)
    expect(callToolResponseAdds('{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}', 'a\nb')).toBe(false)
    expect(callToolResponseAdds('{"content":[{"type":"text","text":"the full text"}]}', 'the full')).toBe(true)
    expect(callToolResponseAdds('{"content":[{"type":"text","text":"hello"}],"structuredContent":{"n":1}}', 'hello')).toBe(true)
    expect(callToolResponseAdds('{"content":[{"type":"text","text":"cut', 'cut')).toBe(true)
    expect(callToolResponseAdds('{"content":[{"type":"text","text":""}]}', '')).toBe(true)
    expect(callToolResponseAdds('{"content":[{"type":"text","text":""}]}', undefined)).toBe(true)
    expect(callToolResponseAdds('{"content":[{"type":"text","text":"hello","annotations":{"audience":["user"]}}]}', 'hello')).toBe(true)
  })
})

describe('Session timeline: the arguments of a shed call removed by retention', () => {
  beforeEach(async () => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    setAvailableFeatures([])
    const api = (await import('@/services/api')).default as any
    api.getWorkSessionTimeline.mockImplementation((_id: string, params: { include_bodies?: boolean } = {}) =>
      Promise.resolve(params.include_bodies ? door.bodies : door.page))
  })

  it('says the call_tool_* row\'s bodies were removed', async () => {
    const page = timelinePage()
    const failed = page.rows[4] as any
    failed.call_tool = { ...mirror, id: 'm14' }
    door.page = page
    door.bodies = { ...page, rows: [{ ...failed, activity: { ...failed.activity, arguments: undefined }, call_tool: { ...mirror, id: 'm14' }, call_tool_bodies_removed: true }] }
    const wrapper = await mountTimeline()
    await wrapper.get('[data-test="timeline-expand-14"]').trigger('click')
    await flushPromises()
    const detail = wrapper.get('[data-test="timeline-detail-14"]').text()
    expect(wrapper.get('[data-test="timeline-variant-removed-14"]').text()).toContain('The arguments and the response call_tool_write recorded were removed by retention')
  })
})

describe('Session timeline: the error the call_tool_* row answered with', () => {
  beforeEach(async () => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    setAvailableFeatures([])
    const api = (await import('@/services/api')).default as any
    api.getWorkSessionTimeline.mockImplementation((_id: string, params: { include_bodies?: boolean } = {}) =>
      Promise.resolve(params.include_bodies ? door.bodies : door.page))
  })

  it('is shown in the details when it differs from the call row\'s', async () => {
    const page = timelinePage()
    const failed = page.rows[4] as any
    failed.call_tool = { ...mirror, id: 'm14', error_message: 'Too many calls; retry in 2s' }
    door.page = page
    door.bodies = { ...page, rows: [failed] }
    const wrapper = await mountTimeline()
    await wrapper.get('[data-test="timeline-expand-14"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-test="timeline-variant-error-14"]').text()).toContain('call_tool_write answered: Too many calls; retry in 2s')
  })
})
