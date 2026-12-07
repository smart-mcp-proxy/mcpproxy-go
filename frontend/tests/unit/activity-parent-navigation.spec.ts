import { describe, it, expect, beforeEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createRouter, createWebHistory } from 'vue-router'

// Activity transparency: one `code_execution` run must be navigable in BOTH
// directions from the Activity Log —
//   parent -> children  GET /api/v1/activity?parent_id=<parent request_id>
//   child  -> parent    GET /api/v1/activity?request_id=<child parent_id>
// The sub-call view is a real filter (server-side too, so children beyond the
// loaded page are included) and clearing it restores the normal list.

const PARENT = {
  id: 'act-parent',
  type: 'internal_tool_call',
  status: 'success',
  timestamp: '2026-08-21T10:00:00Z',
  tool_name: 'code_execution',
  request_id: 'req-parent-abcdefgh',
  duration_ms: 900,
  metadata: { internal_tool_name: 'code_execution' },
}

const CHILD_A = {
  id: 'act-child-a',
  type: 'tool_call',
  status: 'success',
  timestamp: '2026-08-21T10:00:01Z',
  server_name: 'github',
  tool_name: 'create_issue',
  request_id: 'req-child-a',
  parent_id: 'req-parent-abcdefgh',
  duration_ms: 120,
}

const CHILD_B = {
  id: 'act-child-b',
  type: 'tool_call',
  status: 'error',
  timestamp: '2026-08-21T10:00:02Z',
  server_name: 'slack',
  tool_name: 'post_message',
  request_id: 'req-child-b',
  parent_id: 'req-parent-abcdefgh',
  duration_ms: 80,
}

const UNRELATED = {
  id: 'act-plain',
  type: 'tool_call',
  status: 'success',
  timestamp: '2026-08-21T09:59:00Z',
  server_name: 'github',
  tool_name: 'list_repos',
  request_id: 'req-plain',
  duration_ms: 40,
}

// A sub-call whose parent is NOT on the loaded page, and a newer REST row whose
// caller sent the parent's attempt id as its X-Request-Id: `?request_id=`
// matches a row's request_id and its transport_request_id, so the lookup can
// return the unrelated row first.
const OFFPAGE_PARENT = {
  id: 'act-offpage-parent',
  type: 'internal_tool_call',
  status: 'success',
  timestamp: '2026-08-21T08:00:00Z',
  tool_name: 'code_execution',
  request_id: 'req-offpage-parent',
  duration_ms: 500,
  metadata: { internal_tool_name: 'code_execution' },
}

const ORPHAN_CHILD = {
  id: 'act-orphan-child',
  type: 'tool_call',
  status: 'success',
  timestamp: '2026-08-21T10:00:03Z',
  server_name: 'github',
  tool_name: 'get_issue',
  request_id: 'req-orphan-child',
  parent_id: 'req-offpage-parent',
  duration_ms: 30,
}

const HEADER_COLLIDER = {
  id: 'act-header-collider',
  type: 'tool_call',
  status: 'success',
  timestamp: '2026-08-21T10:00:04Z',
  server_name: 'slack',
  tool_name: 'list_channels',
  request_id: 'req-collider-attempt',
  transport_request_id: 'req-offpage-parent',
  duration_ms: 20,
}

// A newer row whose OWN request_id is the parent's attempt id (a REST preflight
// stores its caller's X-Request-Id there), and a page and a half of newer REST
// code_execution runs that sent the parent's attempt id as their X-Request-Id:
// the lookup must check type and tool, and page past them.
const OWN_ID_COLLIDER = {
  id: 'act-own-id-collider',
  type: 'tool_call',
  status: 'success',
  timestamp: '2026-08-21T10:00:05Z',
  server_name: 'jira',
  tool_name: 'preflight_probe',
  request_id: 'req-offpage-parent',
  duration_ms: 10,
}
const runCollider = (i: number) => ({
  id: `act-run-collider-${i}`,
  type: 'internal_tool_call',
  status: 'success',
  timestamp: '2026-08-21T09:30:00Z',
  tool_name: 'code_execution',
  request_id: `req-run-collider-${i}`,
  transport_request_id: 'req-offpage-parent',
  duration_ms: 5,
  metadata: { internal_tool_name: 'code_execution' },
})
const RUN_COLLIDERS = Array.from({ length: 150 }, (_, i) => runCollider(i))
// Enough newer runs that a third lookup page exists.
const MORE_RUN_COLLIDERS = Array.from({ length: 100 }, (_, i) => runCollider(150 + i))

const state = vi.hoisted(() => ({
  withOrphan: false,
  withColliders: false,
  colliderLoaded: false,
  metadataOnlyParent: false,
  metadataOnlyOffpage: false,
  // The off-page parent has aged out: the lookup ends in "not found".
  offpageMissing: false,
  moreColliders: false,
  // When set, the second page of the typed parent lookup waits on this.
  holdPageTwo: null as null | Promise<void>,
}))

vi.mock('@/services/api', () => {
  const ok = (data: unknown) => Promise.resolve({ success: true, data })
  return {
    default: {
      // The mock behaves like the contract: parent_id narrows to sub-calls,
      // request_id resolves one record by correlation id.
      getActivities: vi.fn(async (params?: {
        parent_id?: string; request_id?: string; limit?: number; offset?: number; type?: string; tool?: string
      }) => {
        const parentRow: Record<string, unknown> = state.metadataOnlyParent ? { ...PARENT, tool_name: undefined } : PARENT
        const listed: Array<Record<string, unknown>> = [parentRow, CHILD_A, CHILD_B, UNRELATED]
        if (state.withOrphan) listed.push(ORPHAN_CHILD)
        // The newer preflight sharing the parent's id is on the loaded page.
        if (state.colliderLoaded) listed.unshift(OWN_ID_COLLIDER)
        // Newest first, as the server orders them: the colliders precede the parent.
        const colliders = state.withColliders
          ? [...(state.colliderLoaded ? [] : [OWN_ID_COLLIDER]), ...RUN_COLLIDERS, ...(state.moreColliders ? MORE_RUN_COLLIDERS : [])]
          : []
        const offpage: Record<string, unknown> = state.metadataOnlyOffpage ? { ...OFFPAGE_PARENT, tool_name: undefined } : OFFPAGE_PARENT
        const stored = state.withOrphan
          ? [HEADER_COLLIDER, ...colliders, ...listed, ...(state.offpageMissing ? [] : [offpage])]
          : listed
        let activities = listed
        if (params?.parent_id) {
          activities = stored.filter(a => a.parent_id === params.parent_id)
        } else if (params?.request_id) {
          activities = stored.filter(
            a => a.request_id === params.request_id || a.transport_request_id === params.request_id
          )
        }
        if (params?.type) {
          const types = params.type.split(',')
          activities = activities.filter(a => types.includes(a.type as string))
        }
        if (params?.tool) activities = activities.filter(a => a.tool_name === params.tool)
        if (state.holdPageTwo && params?.offset === 100) await state.holdPageTwo
        const total = activities.length
        const offset = params?.offset ?? 0
        if (params?.limit) activities = activities.slice(offset, offset + params.limit)
        return ok({ activities, total, limit: params?.limit ?? 200, offset })
      }),
      getActivitySummary: vi.fn(() =>
        ok({
          period: '24h',
          total_count: 4,
          success_count: 3,
          error_count: 1,
          blocked_count: 0,
          rejected_count: 0,
        })
      ),
      getSessions: vi.fn(() => ok({ sessions: [] })),
      getActivityExportUrl: vi.fn(() => 'http://localhost/api/v1/activity/export?format=json'),
    },
  }
})

async function mountActivity(path = '/activity') {
  const api = (await import('@/services/api')).default
  const Activity = (await import('@/views/Activity.vue')).default
  const router = createRouter({
    history: createWebHistory(),
    routes: [
      { path: '/activity', component: { template: '<div/>' } },
      { path: '/servers/:serverName', component: { template: '<div/>' } },
    ],
  })
  await router.push(path)
  await router.isReady()
  const wrapper = mount(Activity, { global: { plugins: [createPinia(), router] } })
  await flushPromises()
  return { wrapper, router, api: api as unknown as { getActivities: ReturnType<typeof vi.fn> } }
}

type Wrapper = Awaited<ReturnType<typeof mountActivity>>['wrapper']

const rows = (wrapper: Wrapper) => wrapper.findAll('[data-test="activity-row"]')

/** The one row carrying the code_execution PARENT badge. */
const parentRowOf = (wrapper: Wrapper) =>
  rows(wrapper).find(r => r.find('[data-test="activity-parent-badge"]').exists())!

describe('Activity Log — code_execution parent/sub-call navigation', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    state.withOrphan = false
    state.withColliders = false
    state.colliderLoaded = false
    state.metadataOnlyParent = false
    state.metadataOnlyOffpage = false
    state.holdPageTwo = null
    state.offpageMissing = false
    state.moreColliders = false
  })

  it('badges sub-call rows and the code_execution parent row', async () => {
    const { wrapper } = await mountActivity()

    expect(rows(wrapper)).toHaveLength(4)
    expect(wrapper.findAll('[data-test="activity-child-badge"]')).toHaveLength(2)
    expect(wrapper.find('[data-test="activity-child-badge"]').text()).toContain('via code_execution')
    expect(wrapper.findAll('[data-test="activity-parent-badge"]')).toHaveLength(1)
  })

  it('filters to the sub-calls of a run and refetches with parent_id', async () => {
    const { wrapper, api } = await mountActivity()

    // Open the parent row's drawer. Sub-call rows also mention code_execution
    // (in their "↳ via" badge), so key on the parent badge instead.
    const parentRow = parentRowOf(wrapper)
    await parentRow.trigger('click')
    await flushPromises()

    const viewSubCalls = wrapper.find('[data-test="activity-view-subcalls"]')
    expect(viewSubCalls.exists()).toBe(true)
    expect(viewSubCalls.text()).toContain('(2)')

    await viewSubCalls.trigger('click')
    await flushPromises()

    expect(api.getActivities).toHaveBeenCalledWith(
      expect.objectContaining({ parent_id: 'req-parent-abcdefgh' })
    )
    const visible = rows(wrapper)
    expect(visible).toHaveLength(2)
    expect(visible.map(r => r.text()).join(' ')).not.toContain('list_repos')
    expect(wrapper.find('[data-test="activity-parent-filter-chip"]').exists()).toBe(true)
  })

  it('restores the full list when the sub-call filter chip is cleared', async () => {
    const { wrapper } = await mountActivity()

    const parentRow = parentRowOf(wrapper)
    await parentRow.trigger('click')
    await flushPromises()
    await wrapper.find('[data-test="activity-view-subcalls"]').trigger('click')
    await flushPromises()
    expect(rows(wrapper)).toHaveLength(2)

    await wrapper.find('[data-test="activity-parent-filter-chip"]').trigger('click')
    await flushPromises()

    expect(rows(wrapper)).toHaveLength(4)
    expect(wrapper.find('[data-test="activity-parent-filter-chip"]').exists()).toBe(false)
  })

  it('jumps from a sub-call back to its parent call', async () => {
    const { wrapper } = await mountActivity()

    const childRow = rows(wrapper).find(r => r.text().includes('create_issue'))!
    await childRow.trigger('click')
    await flushPromises()

    const viewParent = wrapper.find('[data-test="activity-view-parent"]')
    expect(viewParent.exists()).toBe(true)

    await viewParent.trigger('click')
    await flushPromises()

    // The drawer now describes the parent run.
    const drawer = wrapper.find('.drawer-side')
    expect(drawer.text()).toContain('req-parent-abcdefgh')
    expect(wrapper.find('[data-test="activity-view-subcalls"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="activity-view-parent"]').exists()).toBe(false)
  })

  it('fetches an off-page parent by its own request_id, not a transport_request_id match', async () => {
    state.withOrphan = true
    const { wrapper, api } = await mountActivity()

    const childRow = rows(wrapper).find(r => r.text().includes('get_issue'))!
    await childRow.trigger('click')
    await flushPromises()
    await wrapper.find('[data-test="activity-view-parent"]').trigger('click')
    await flushPromises()

    expect(api.getActivities).toHaveBeenCalledWith(
      expect.objectContaining({ request_id: 'req-offpage-parent' })
    )
    const drawer = wrapper.find('.drawer-side')
    expect(drawer.text()).toContain('code_execution')
    expect(drawer.text()).not.toContain('list_channels')
  })

  it('finds an off-page parent past newer rows sharing its id, checking type and tool', async () => {
    state.withOrphan = true
    state.withColliders = true
    const { wrapper, api } = await mountActivity()

    const childRow = rows(wrapper).find(r => r.text().includes('get_issue'))!
    await childRow.trigger('click')
    await flushPromises()
    await wrapper.find('[data-test="activity-view-parent"]').trigger('click')
    await flushPromises()

    expect(api.getActivities).toHaveBeenCalledWith(
      expect.objectContaining({ request_id: 'req-offpage-parent', type: 'internal_tool_call', offset: 100 })
    )
    const drawer = wrapper.find('.drawer-side')
    expect(drawer.text()).toContain('code_execution')
    expect(drawer.text()).not.toContain('preflight_probe')
    expect(drawer.text()).not.toContain('req-run-collider')
    state.withColliders = false
  })

  it('skips a loaded newer row whose own request_id is the parent id', async () => {
    state.withOrphan = true
    state.withColliders = true
    state.colliderLoaded = true
    const { wrapper } = await mountActivity()
    expect(rows(wrapper).some(r => r.text().includes('preflight_probe'))).toBe(true)

    const childRow = rows(wrapper).find(r => r.text().includes('get_issue'))!
    await childRow.trigger('click')
    await flushPromises()
    await wrapper.find('[data-test="activity-view-parent"]').trigger('click')
    await flushPromises()

    const drawer = wrapper.find('.drawer-side')
    expect(drawer.text()).toContain('code_execution')
    expect(drawer.text()).toContain('req-offpage-parent')
    expect(drawer.text()).not.toContain('preflight_probe')
  })

  it('jumps to a loaded parent known only by metadata.internal_tool_name', async () => {
    state.metadataOnlyParent = true
    const { wrapper } = await mountActivity()
    expect(rows(wrapper).filter(r => r.find('[data-test="activity-parent-badge"]').exists())).toHaveLength(1)

    await rows(wrapper).find(r => r.text().includes('create_issue'))!.trigger('click')
    await flushPromises()
    await wrapper.find('[data-test="activity-view-parent"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('.drawer-side').text()).toContain('req-parent-abcdefgh')
    expect(wrapper.find('[data-test="activity-view-subcalls"]').exists()).toBe(true)
  })

  it('does not take the selection back when another row was opened while the lookup paged', async () => {
    state.withOrphan = true
    state.withColliders = true
    let release!: () => void
    state.holdPageTwo = new Promise<void>(resolve => { release = resolve })
    const { wrapper } = await mountActivity()

    await rows(wrapper).find(r => r.text().includes('get_issue'))!.trigger('click')
    await flushPromises()
    await wrapper.find('[data-test="activity-view-parent"]').trigger('click')
    await flushPromises()

    // Page two is pending: the user opens another row meanwhile.
    await rows(wrapper).find(r => r.text().includes('list_repos'))!.trigger('click')
    await flushPromises()
    release()
    await flushPromises()

    const drawer = wrapper.find('.drawer-side')
    expect(drawer.text()).toContain('list_repos')
    expect(drawer.text()).not.toContain('req-offpage-parent')
  })

  it('finds an off-page parent known only by metadata.internal_tool_name', async () => {
    state.withOrphan = true
    state.metadataOnlyOffpage = true
    const { wrapper } = await mountActivity()

    await rows(wrapper).find(r => r.text().includes('get_issue'))!.trigger('click')
    await flushPromises()
    await wrapper.find('[data-test="activity-view-parent"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('.drawer-side').text()).toContain('req-offpage-parent')
    expect(wrapper.find('[data-test="activity-view-subcalls"]').exists()).toBe(true)
  })

  it('does not reopen the drawer when it was dismissed while the lookup paged', async () => {
    state.withOrphan = true
    state.withColliders = true
    let release!: () => void
    state.holdPageTwo = new Promise<void>(resolve => { release = resolve })
    const { wrapper } = await mountActivity()

    await rows(wrapper).find(r => r.text().includes('get_issue'))!.trigger('click')
    await flushPromises()
    await wrapper.find('[data-test="activity-view-parent"]').trigger('click')
    await flushPromises()

    // Dismissed through the overlay: only the drawer toggle changes.
    await wrapper.find('#activity-detail-drawer').setValue(false)
    await flushPromises()
    release()
    await flushPromises()

    expect((wrapper.find('#activity-detail-drawer').element as HTMLInputElement).checked).toBe(false)
  })

  it('does not take over a child reopened after the drawer was dismissed mid-lookup', async () => {
    state.withOrphan = true
    state.withColliders = true
    let release!: () => void
    state.holdPageTwo = new Promise<void>(resolve => { release = resolve })
    const { wrapper } = await mountActivity()

    const openChild = async () => {
      await rows(wrapper).find(r => r.text().includes('get_issue'))!.trigger('click')
      await flushPromises()
    }
    await openChild()
    await wrapper.find('[data-test="activity-view-parent"]').trigger('click')
    await flushPromises()

    await wrapper.find('#activity-detail-drawer').setValue(false)
    await flushPromises()
    await openChild()
    release()
    await flushPromises()

    const drawer = wrapper.find('.drawer-side')
    expect(drawer.text()).toContain('get_issue')
    expect(wrapper.find('[data-test="activity-view-parent"]').exists()).toBe(true)
  })

  it('does not select the parent after a move to another view while the lookup paged', async () => {
    state.withOrphan = true
    state.withColliders = true
    let release!: () => void
    state.holdPageTwo = new Promise<void>(resolve => { release = resolve })
    // An explicit type survives the view change, so neither the effective
    // types nor the scope move: only the view does.
    const { wrapper, router } = await mountActivity('/activity?type=tool_call')

    await rows(wrapper).find(r => r.text().includes('get_issue'))!.trigger('click')
    await flushPromises()
    await wrapper.find('[data-test="activity-view-parent"]').trigger('click')
    await flushPromises()

    await router.push('/activity?view=sessions&type=tool_call')
    await flushPromises()
    release()
    await flushPromises()

    // The child stays selected; the parent (act-offpage-parent) never replaces it.
    expect(wrapper.find('.drawer-side').text()).not.toContain('act-offpage-parent')
  })

  it('drops a pending parent lookup when the page is left', async () => {
    state.withOrphan = true
    state.withColliders = true
    state.offpageMissing = true
    state.moreColliders = true
    let release!: () => void
    state.holdPageTwo = new Promise<void>(resolve => { release = resolve })
    const { wrapper, api } = await mountActivity()
    const { useSystemStore } = await import('@/stores/system')
    const system = useSystemStore()

    await rows(wrapper).find(r => r.text().includes('get_issue'))!.trigger('click')
    await flushPromises()
    await wrapper.find('[data-test="activity-view-parent"]').trigger('click')
    await flushPromises()

    // Page two is in flight, and a full page three would follow it.
    expect(api.getActivities).toHaveBeenCalledWith(expect.objectContaining({ request_id: 'req-offpage-parent', offset: 100 }))
    // The user follows a link off the Activity page while page two is pending.
    wrapper.unmount()
    const callsAtUnmount = api.getActivities.mock.calls.length
    release()
    await flushPromises()

    expect(api.getActivities.mock.calls.length).toBe(callsAtUnmount)
    expect(api.getActivities).not.toHaveBeenCalledWith(expect.objectContaining({ offset: 200 }))
    expect(system.toasts.map(t => t.title)).not.toContain('Parent call not found')
  })
})
