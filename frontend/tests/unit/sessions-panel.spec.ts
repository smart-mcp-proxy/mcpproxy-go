import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import SessionsPanel from '@/components/activity/SessionsPanel.vue'
import { setAvailableFeatures } from '@/composables/useScopeQuery'
import { useAuthStore } from '@/stores/auth'
import { useClientsStore } from '@/stores/clients'
import { useSystemStore } from '@/stores/system'
import { useProfilesStore } from '@/stores/profiles'
import { makeClient, makeProfile } from './fixtures/profiles108i'
import { formatDateTime, formatDateTimeMillis } from '@/utils/datetime'
import { WS_FAILED, WS_OK, WS_SCOPED, timelinePage } from './fixtures/workSessions124'

// Spec 124 PR-3 (T110; FR-060, FR-061, FR-065): Activity -> Sessions lists work
// sessions from GET /api/v1/work-sessions, one row each.

const list = vi.hoisted(() => ({
  rows: [] as Record<string, unknown>[],
  total: undefined as number | undefined,
  fail: null as Error | null,
}))

vi.mock('@/services/api', () => ({
  default: {
    getProfiles: vi.fn(),
    getClients: vi.fn(),
    getStatus: vi.fn(() => Promise.resolve({ success: true, data: { features: { scope_filters: ['profile', 'client', 'token'] } } })),
    getWorkSessions: vi.fn((params: { limit?: number; offset?: number } = {}) =>
      list.fail
        ? Promise.reject(list.fail)
        : Promise.resolve({
            sessions: list.rows,
            total: list.total ?? list.rows.length,
            limit: params.limit ?? 25,
            offset: params.offset ?? 0,
          })),
    getWorkSessionTimeline: vi.fn(() => Promise.resolve(timelinePage())),
  },
}))

const stub = { template: '<div />' }

async function mountPanel(path = '/activity?view=sessions', connections: unknown[] = [], attach = false) {
  const api = (await import('@/services/api')).default as any
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/activity', name: 'activity', component: stub },
      { path: '/tools', name: 'tools', component: stub },
      { path: '/clients', name: 'clients', component: stub },
      { path: '/tokens', name: 'tokens', component: stub },
      { path: '/my/tokens', name: 'user-tokens', component: stub },
      { path: '/profiles/:name', name: 'profile-editor', component: stub },
    ],
  })
  await router.push(path)
  await router.isReady()
  useProfilesStore().profiles = [makeProfile('work-readonly', { title: 'Work' })] as any
  useClientsStore().clients = [makeClient('cursor')] as any
  const wrapper = mount(SessionsPanel, {
    props: { sessions: connections as any },
    global: { plugins: [router] },
    ...(attach ? { attachTo: document.body } : {}),
  })
  await flushPromises()
  return { wrapper, router, api }
}

const lastListParams = (api: any) => api.getWorkSessions.mock.calls.at(-1)[0]

describe('Work-session list (Spec 124 FR-060)', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    setAvailableFeatures(['profile', 'client', 'token'])
    vi.clearAllMocks()
    list.rows = [WS_FAILED, WS_OK]
    list.total = undefined
    list.fail = null
    window.history.replaceState(null, '')
  })

  afterEach(() => setAvailableFeatures([]))

  it('shows one row per work session with token, client, project, started, duration, calls, failures, last failure and reason', async () => {
    const { wrapper } = await mountPanel()
    const rows = wrapper.findAll('[data-test="work-sessions-row"]')
    expect(rows).toHaveLength(2)

    const failed = rows[0]
    expect(failed.get('[data-test="ws-token"]').text()).toContain('nightly-bot')
    expect(failed.get('[data-test="ws-client"]').text()).toContain('Cursor')
    expect(failed.get('[data-test="ws-project"]').text()).toBe('payments')
    expect(failed.get('[data-test="ws-started"]').text()).toMatch(/2026-11-2\d \d{2}:\d{2}:\d{2}/)
    // The start of the session, not another of its times.
    expect(failed.get('[data-test="ws-started"]').text()).toBe(formatDateTime(WS_FAILED.started_at))
    expect(failed.get('[data-test="ws-started-narrow"]').text()).toContain(formatDateTime(WS_FAILED.started_at))
    expect(failed.get('[data-test="ws-duration"]').text()).toBe('41m 05s')
    expect(failed.get('[data-test="ws-calls"]').text()).toBe('120')
    expect(failed.get('[data-test="ws-failures"]').text()).toContain('7')
    expect(failed.get('[data-test="ws-failures"]').text()).toContain('2 blocked')
    expect(failed.get('[data-test="ws-last-failure"]').text()).toMatch(/2026-11-2\d \d{2}:\d{2}:\d{2}/)
    expect(failed.get('[data-test="ws-reason"]').text()).toContain('The upstream server needs a login.')
    expect(failed.get('[data-test="ws-reason"]').text()).toContain('github:list_issues')
    // The plain reason first, then the error class and the tool, as the
    // timeline's summary prints them; a reason line wraps, it is never cut.
    const reasonText = failed.get('[data-test="ws-reason-text"]')
    const errorClass = failed.get('[data-test="ws-error-class"]')
    expect(reasonText.text()).toBe('The upstream server needs a login.')
    expect(errorClass.text()).toBe('auth')
    expect(reasonText.element.compareDocumentPosition(errorClass.element) & Node.DOCUMENT_POSITION_FOLLOWING, 'reason first').toBeTruthy()
    expect(failed.get('[data-test="ws-reason-where"]').text()).toBe('auth · github:list_issues')
    for (const hook of ['ws-reason-text', 'ws-reason-where', 'ws-last-failure']) {
      const line = failed.get(`[data-test="${hook}"]`).element
      const classes = `${line.className} ${line.parentElement!.className}`
      expect(classes, `${hook} is not cut`).not.toContain('truncate')
    }
    // The row's action has text of 12 px or more: the small button, not the tiny one.
    const open = failed.get(`[data-test="ws-open-${WS_FAILED.id}"]`)
    expect(open.classes()).toContain('btn-sm')
    expect(open.classes()).not.toContain('btn-xs')
    // Below 640 px the two count columns fold into the first cell, which then
    // has the width for a run name; the count is still the link to the calls.
    const narrowCalls = failed.get(`[data-test="ws-narrow-calls-link-${WS_FAILED.id}"]`)
    expect(narrowCalls.text()).toBe('120 calls')
    expect(narrowCalls.attributes('href')).toBe(failed.get(`[data-test="ws-calls-link-${WS_FAILED.id}"]`).attributes('href'))
    expect(failed.get('[data-test="ws-failures-narrow"]').text()).toBe('7 failures · 2 blocked')
    expect(failed.get('[data-test="ws-counts-narrow"]').classes()).toContain('sm:hidden')
    for (const hook of ['ws-calls', 'ws-failures']) {
      const cell = failed.get(`[data-test="${hook}"]`).element.closest('td')!
      expect(cell.className, `${hook} column`).toContain('hidden sm:table-cell')
    }

    const clean = rows[1]
    expect(clean.get('[data-test="ws-client"]').text()).toContain('rest')
    expect(clean.get('[data-test="ws-client"]').text()).toContain('nightly-2026-11-26')
    expect(clean.get('[data-test="ws-failures"]').text()).toBe('0')
    expect(clean.get('[data-test="ws-last-failure"]').text()).toBe('—')
    expect(clean.find('[data-test="ws-reason"]').exists()).toBe(false)
    // A client that disclosed no project has no project line.
    expect(clean.find('[data-test="ws-project"]').exists()).toBe(false)
    expect(clean.get('[data-test="ws-duration"]').text()).toBe('12s')
  })

  it('reads the list door with the default order and the first page', async () => {
    const { api } = await mountPanel()
    expect(api.getWorkSessions).toHaveBeenCalledTimes(1)
    expect(lastListParams(api)).toEqual({ limit: 25, offset: 0, sort: 'last_activity' })
  })

  it('"Failed only" asks the door for failed sessions and writes the address', async () => {
    const { wrapper, router, api } = await mountPanel()
    expect(wrapper.find('[data-test="work-sessions-include-blocked"]').exists()).toBe(false)
    await wrapper.get('[data-test="work-sessions-failed-toggle"]').setValue(true)
    await flushPromises()
    // Failed sessions read newest failure first (User Story 1), without the
    // order being written to the address.
    expect(lastListParams(api)).toMatchObject({ failed: true, offset: 0, sort: 'last_failure' })
    expect(router.currentRoute.value.query.sort).toBeUndefined()
    expect((wrapper.get('[data-test="work-sessions-sort"]').element as HTMLSelectElement).value).toBe('last_failure')
    expect(lastListParams(api).include_blocked).toBeUndefined()
    expect(router.currentRoute.value.query.failed).toBe('true')

    // "Include blocked" is on by default; switching it off counts real failures only.
    const blocked = wrapper.get('[data-test="work-sessions-include-blocked"]')
    expect((blocked.element as HTMLInputElement).checked).toBe(true)
    await blocked.setValue(false)
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ failed: true, include_blocked: false })
    expect(router.currentRoute.value.query.include_blocked).toBe('false')
  })

  it('sorts by last failure on the server', async () => {
    const { wrapper, router, api } = await mountPanel()
    await wrapper.get('[data-test="work-sessions-sort"]').setValue('last_failure')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ sort: 'last_failure', offset: 0 })
    expect(router.currentRoute.value.query.sort).toBe('last_failure')
  })

  it('keeps an order chosen against the default of the filter', async () => {
    const { wrapper, router, api } = await mountPanel('/activity?view=sessions&failed=true')
    expect(api.getWorkSessions.mock.calls[0][0]).toMatchObject({ failed: true, sort: 'last_failure' })
    await wrapper.get('[data-test="work-sessions-sort"]').setValue('last_activity')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ failed: true, sort: 'last_activity' })
    expect(router.currentRoute.value.query.sort).toBe('last_activity')
    // Choosing the default again takes the order out of the address.
    await wrapper.get('[data-test="work-sessions-sort"]').setValue('last_failure')
    await flushPromises()
    expect(router.currentRoute.value.query.sort).toBeUndefined()
  })

  it('restores the filter and the order from the address', async () => {
    const { wrapper, api } = await mountPanel('/activity?view=sessions&failed=true&include_blocked=false&sort=last_failure')
    expect(api.getWorkSessions.mock.calls[0][0]).toEqual({
      limit: 25, offset: 0, sort: 'last_failure', failed: true, include_blocked: false,
    })
    expect((wrapper.get('[data-test="work-sessions-failed-toggle"]').element as HTMLInputElement).checked).toBe(true)
    expect((wrapper.get('[data-test="work-sessions-sort"]').element as HTMLSelectElement).value).toBe('last_failure')
  })

  it('pages on the server', async () => {
    list.total = 60
    const { wrapper, api } = await mountPanel()
    expect(wrapper.get('[data-test="work-sessions-range"]').text()).toBe('1–2 of 60')
    expect(wrapper.get('[data-test="work-sessions-prev"]').attributes('aria-disabled')).toBe('true')
    await wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ limit: 25, offset: 25 })
    await wrapper.get('[data-test="work-sessions-prev"]').trigger('click')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ offset: 0 })
  })

  it('a paging button keeps the keyboard focus while its page is read', async () => {
    list.total = 60
    const { wrapper, api } = await mountPanel('/activity?view=sessions', [], true)
    let release: (answer: unknown) => void = () => {}
    api.getWorkSessions.mockImplementationOnce(() => new Promise((resolve) => { release = resolve }))
    const next = wrapper.get('[data-test="work-sessions-next"]')
    ;(next.element as HTMLButtonElement).focus()
    await next.trigger('click')
    // Reading: not `disabled`, which would drop the focus; a second press asks for nothing.
    expect((next.element as HTMLButtonElement).disabled).toBe(false)
    expect(next.attributes('aria-disabled')).toBe('true')
    expect(wrapper.get('[data-test="work-sessions-refresh"]').attributes('disabled')).toBeUndefined()
    const calls = api.getWorkSessions.mock.calls.length
    await next.trigger('click')
    await wrapper.get('[data-test="work-sessions-refresh"]').trigger('click')
    expect(api.getWorkSessions.mock.calls.length).toBe(calls)
    release({ sessions: list.rows, total: 60, limit: 25, offset: 25 })
    await flushPromises()
    expect(document.activeElement).toBe(wrapper.get('[data-test="work-sessions-next"]').element)
    expect(wrapper.get('[data-test="work-sessions-next"]').attributes('aria-disabled')).toBeUndefined()
    // Back on the first page there is no previous one. The button that was
    // pressed says so and keeps the focus: `disabled` would drop it.
    const prev = wrapper.get('[data-test="work-sessions-prev"]')
    ;(prev.element as HTMLButtonElement).focus()
    await prev.trigger('click')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ offset: 0 })
    expect((prev.element as HTMLButtonElement).disabled).toBe(false)
    expect(prev.attributes('aria-disabled')).toBe('true')
    expect(document.activeElement).toBe(prev.element)
    const before = api.getWorkSessions.mock.calls.length
    await prev.trigger('click')
    await flushPromises()
    expect(api.getWorkSessions.mock.calls.length).toBe(before)
    wrapper.unmount()
  })

  it('the last page has no next one: Next says so, keeps the focus and asks for nothing', async () => {
    list.total = 27
    const { wrapper, api } = await mountPanel('/activity?view=sessions', [], true)
    const next = wrapper.get('[data-test="work-sessions-next"]')
    ;(next.element as HTMLButtonElement).focus()
    await next.trigger('click')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ offset: 25 })
    expect((next.element as HTMLButtonElement).disabled).toBe(false)
    expect(next.attributes('aria-disabled')).toBe('true')
    expect(document.activeElement).toBe(next.element)
    const before = api.getWorkSessions.mock.calls.length
    await next.trigger('click')
    await flushPromises()
    expect(api.getWorkSessions.mock.calls.length).toBe(before)
    wrapper.unmount()
  })

  it('coming back to the list by the browser history opens the page that was left', async () => {
    list.total = 80
    const first = await mountPanel('/activity?view=sessions&failed=true')
    await first.wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    await first.wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    expect(lastListParams(first.api)).toMatchObject({ offset: 50 })
    // The Calls link leaves the Sessions view: the panel is gone. The history
    // entry of the list keeps its page, and Back mounts the panel again there.
    first.wrapper.unmount()
    const back = await mountPanel('/activity?view=sessions&failed=true')
    expect(lastListParams(back.api)).toMatchObject({ offset: 50 })
    expect(back.wrapper.get('[data-test="work-sessions-range"]').text()).toBe('51–52 of 80')
    back.wrapper.unmount()
    // The same entry with another filter in its address is another list.
    const other = await mountPanel('/activity?view=sessions')
    expect(lastListParams(other.api)).toMatchObject({ offset: 0 })
  })

  it('the status says which page was read, so two full pages are not announced alike', async () => {
    list.total = 60
    const { wrapper } = await mountPanel()
    expect(wrapper.get('[role="status"]').text()).toBe('Showing sessions 1–2 of 60')
    await wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[role="status"]').text()).toBe('Showing sessions 26–27 of 60')
    list.rows = []
    list.total = 0
    await wrapper.get('[data-test="work-sessions-refresh"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[role="status"]').text()).toBe('No sessions to show')
  })

  it('opening a timeline keeps the list page with the timeline entry, so a reload there does not forget it', async () => {
    list.total = 80
    const { wrapper, router, api } = await mountPanel()
    await wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    const listRecord = window.history.state.wsList
    expect(listRecord.o).toBe(25)
    // The timeline is another history entry: it starts with no record.
    window.history.replaceState(null, '')
    await router.push(`/activity?view=sessions&ws=${WS_FAILED.id}`)
    await flushPromises()
    expect(window.history.state.wsList).toEqual(listRecord)
    // Reloaded at the timeline: the panel is new, the entry has the record.
    wrapper.unmount()
    const reloaded = await mountPanel(`/activity?view=sessions&ws=${WS_FAILED.id}`, [], true)
    expect(api.getWorkSessions).toHaveBeenCalledTimes(2)
    await reloaded.router.push('/activity?view=sessions')
    await flushPromises()
    expect(lastListParams(reloaded.api)).toMatchObject({ offset: 25 })
    // Focus goes to the row the timeline belongs to, as without the reload.
    expect(document.activeElement).toBe(reloaded.wrapper.get(`[data-test="ws-open-${WS_FAILED.id}"]`).element)
    reloaded.wrapper.unmount()
  })

  it('Back from a timeline reads the page of the list entry it returns to, not the page of the panel', async () => {
    list.total = 80
    const first = await mountPanel()
    await first.wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    const listRecord = window.history.state
    first.wrapper.unmount()
    // A timeline opened in a new tab, or by a link: its entry knows no page.
    window.history.replaceState(null, '')
    const { wrapper, router, api } = await mountPanel(`/activity?view=sessions&ws=${WS_FAILED.id}`)
    // Back: the browser restores the state of the list entry.
    window.history.replaceState(listRecord, '')
    await router.push('/activity?view=sessions')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ offset: 25 })
    expect(window.history.state.wsList.o).toBe(25)
    wrapper.unmount()
  })

  it('returning to a timeline entry does not replace the list page that entry keeps', async () => {
    list.total = 80
    // The timeline was opened from page two of the unfiltered list.
    const unfiltered = await mountPanel()
    await unfiltered.wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    const timelineEntry = { wsList: { ...window.history.state.wsList } }
    expect(timelineEntry.wsList.o).toBe(25)
    unfiltered.wrapper.unmount()
    // Later, on page three of the failed-only list ...
    window.history.replaceState(null, '')
    const { wrapper, router, api } = await mountPanel('/activity?view=sessions&failed=true')
    await wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ offset: 50, failed: true })
    // ... the browser goes Back to that timeline entry.
    window.history.replaceState(timelineEntry, '')
    await router.push(`/activity?view=sessions&ws=${WS_FAILED.id}`)
    await flushPromises()
    expect(window.history.state.wsList).toEqual(timelineEntry.wsList)
    // Its Sessions link (a new entry) opens the list the timeline came from.
    window.history.replaceState(null, '')
    await router.push('/activity?view=sessions')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ offset: 25 })
    expect(lastListParams(api).failed).toBeUndefined()
    wrapper.unmount()
  })

  it('leaving a timeline for a list with another filter reads that list once', async () => {
    const { wrapper, router, api } = await mountPanel('/activity?view=sessions&client=cursor')
    expect(api.getWorkSessions).toHaveBeenCalledTimes(1)
    // A timeline is opened and the client chip is removed there.
    await router.push(`/activity?view=sessions&ws=${WS_FAILED.id}`)
    await flushPromises()
    expect(api.getWorkSessions).toHaveBeenCalledTimes(1)
    // Back to the list entry: its address has the client filter again. Two
    // things changed at once (the filter, and the timeline closed): one read.
    await router.push('/activity?view=sessions&client=cursor')
    await flushPromises()
    expect(api.getWorkSessions).toHaveBeenCalledTimes(2)
    expect(lastListParams(api)).toMatchObject({ client: 'cursor', offset: 0 })
    wrapper.unmount()
  })

  it('Back from one list entry to another opens the page that entry was left on', async () => {
    list.total = 80
    // Page two of the unfiltered list ...
    const { wrapper, router, api } = await mountPanel()
    await wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    const unfilteredEntry = { wsList: { ...window.history.state.wsList } }
    // ... then another list entry, with Failed only.
    window.history.replaceState(null, '')
    await router.push('/activity?view=sessions&failed=true')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ offset: 0, failed: true })
    // Back: the browser restores the unfiltered entry and its state.
    window.history.replaceState(unfilteredEntry, '')
    await router.push('/activity?view=sessions')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ offset: 25 })
    expect(lastListParams(api).failed).toBeUndefined()
    expect(window.history.state.wsList).toEqual(unfilteredEntry.wsList)
    wrapper.unmount()
  })

  it('tells a signed-in user that the counts are of the servers they can reach', async () => {
    const admin = await mountPanel()
    expect(admin.wrapper.get('[data-test="work-sessions-note"]').text()).toContain('Counts cover the whole session')
    admin.wrapper.unmount()
    const auth = useAuthStore()
    auth.isTeamsEdition = true
    auth.user = { id: 'u1', email: 'u@example.com', role: 'user' } as any
    const { wrapper } = await mountPanel()
    const note = wrapper.get('[data-test="work-sessions-note"]').text()
    // The door counts only the calls to servers in this user's reach.
    expect(note).not.toContain('Counts cover the whole session')
    expect(note).toContain('only the calls to servers you can use')
  })

  it('a filter the list does not apply changes the address, not the list: the page and its record stay', async () => {
    list.total = 80
    const { wrapper, router, api } = await mountPanel()
    await wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    const reads = api.getWorkSessions.mock.calls.length
    // "Unattributed" has no meaning for work sessions: the list is the same one.
    await router.replace('/activity?view=sessions&client=-')
    await flushPromises()
    expect(api.getWorkSessions.mock.calls.length).toBe(reads)
    expect(wrapper.get('[data-test="work-sessions-range"]').text()).toBe('26–27 of 80')
    expect(window.history.state.wsList.o).toBe(25)
    // The record names the address as it is now: a reload of it opens the same page.
    wrapper.unmount()
    const reloaded = await mountPanel('/activity?view=sessions&client=-')
    expect(lastListParams(reloaded.api)).toMatchObject({ offset: 25 })
    expect(lastListParams(reloaded.api).client).toBeUndefined()
    reloaded.wrapper.unmount()
  })

  it('a filter change starts at the first page again', async () => {
    list.total = 80
    const { wrapper, api } = await mountPanel()
    await wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ offset: 25 })
    await wrapper.get('[data-test="work-sessions-failed-toggle"]').setValue(true)
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ offset: 0, failed: true })
  })

  it('shows the last page that exists when the open page is past the end', async () => {
    list.total = 60
    const { wrapper, api } = await mountPanel()
    await wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ offset: 50 })
    // Retention removed sessions: 30 are left, so offset 50 is empty.
    api.getWorkSessions.mockImplementationOnce(() => Promise.resolve({ sessions: [], total: 30, limit: 25, offset: 30 }))
    list.total = 30
    await wrapper.get('[data-test="work-sessions-refresh"]').trigger('click')
    await flushPromises()
    expect(lastListParams(api)).toMatchObject({ offset: 25 })
    expect(wrapper.find('[data-test="work-sessions-empty"]').exists()).toBe(false)
    expect(wrapper.findAll('[data-test="work-sessions-row"]')).toHaveLength(2)
  })

  it('returns from a timeline to the same page of the list', async () => {
    list.total = 60
    const { wrapper, router, api } = await mountPanel()
    await wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    await router.push({ query: { ...router.currentRoute.value.query, ws: WS_FAILED.id } })
    await flushPromises()
    expect(wrapper.find('[data-test="session-timeline"]').exists()).toBe(true)
    const calls = api.getWorkSessions.mock.calls.length
    await router.back()
    await flushPromises()
    await flushPromises()
    expect(wrapper.find('[data-test="work-sessions-table"]').exists()).toBe(true)
    expect(api.getWorkSessions.mock.calls.length).toBe(calls + 1)
    expect(lastListParams(api)).toMatchObject({ offset: 25 })
  })

  it('moves focus into the timeline when one opens, and back to its row on return', async () => {
    const { wrapper, router } = await mountPanel('/activity?view=sessions', [], true)
    // The second row: focus returns to the row that was opened, not to the first one.
    await router.push({ query: { ...router.currentRoute.value.query, ws: WS_OK.id } })
    await flushPromises()
    await flushPromises()
    expect(document.activeElement?.getAttribute('data-test')).toBe('timeline-heading')
    await router.back()
    await flushPromises()
    await flushPromises()
    expect(document.activeElement?.getAttribute('data-test')).toBe(`ws-open-${WS_OK.id}`)
    wrapper.unmount()
  })

  it('marks a session whose counts were rebuilt from the rows still in the log', async () => {
    list.rows = [{ ...WS_FAILED, rebuilt: true }, WS_OK]
    const { wrapper } = await mountPanel()
    const rows = wrapper.findAll('[data-test="work-sessions-row"]')
    expect(rows[0].get('[data-test="ws-rebuilt"]').text()).toContain('Rebuilt')
    expect(rows[1].find('[data-test="ws-rebuilt"]').exists()).toBe(false)
    expect(wrapper.get('[data-test="work-sessions-note"]').text()).toContain('Rebuilt')
  })

  it('says on the row when rows of more than one credential share the session', async () => {
    // FR-014: the token on such a row is one of several; the counts are of all of them.
    list.rows = [{ ...WS_FAILED, ownerless: true }, WS_OK]
    const { wrapper } = await mountPanel()
    const rows = wrapper.findAll('[data-test="work-sessions-row"]')
    expect(rows[0].get('[data-test="ws-ownerless"]').text()).toBe('No single owner')
    expect(rows[1].find('[data-test="ws-ownerless"]').exists()).toBe(false)
  })

  it('the "No single owner" tag does not claim more than the log established', async () => {
    // The flag is also set when a row names no credential or user at all.
    list.rows = [{ ...WS_FAILED, ownerless: true }]
    const { wrapper } = await mountPanel()
    const title = wrapper.get('[data-test="ws-ownerless"]').attributes('title')!
    expect(title).toContain('do not all name one credential')
    expect(title).not.toContain('rows of more than one credential share')
  })

  it('the Tool calls link of a "No single owner" session is not narrowed by the token filter', async () => {
    // Its count is of every credential's calls: the token filter of the page
    // would hide the calls of the others in the Tool calls view.
    list.rows = [{ ...WS_FAILED, ownerless: true }, { ...WS_FAILED, id: 'ws-owned' }]
    const { wrapper } = await mountPanel('/activity?view=sessions&token=nightly-bot&client=cursor')
    const query = (selector: string) => new URL(wrapper.get(selector).attributes('href')!, 'http://x').searchParams
    for (const selector of [`[data-test="ws-calls-link-${WS_FAILED.id}"]`, `[data-test="ws-narrow-calls-link-${WS_FAILED.id}"]`]) {
      expect(query(selector).has('token')).toBe(false)
      expect(query(selector).get('client')).toBe('cursor')
      expect(query(selector).get('session')).toBe(WS_FAILED.id)
    }
    expect(query('[data-test="ws-calls-link-ws-owned"]').get('token')).toBe('nightly-bot')
  })

  it('two runs of one token have links a screen reader can tell apart', async () => {
    list.rows = [
      { ...WS_FAILED, id: 'ws-night-1', run_name: undefined, started_at: '2026-11-25T22:00:00.000Z' },
      { ...WS_FAILED, id: 'ws-night-2', run_name: undefined, started_at: '2026-11-26T22:00:00.000Z' },
    ]
    const { wrapper } = await mountPanel()
    for (const prefix of ['ws-open-', 'ws-calls-link-', 'ws-narrow-calls-link-']) {
      const first = wrapper.get(`[data-test="${prefix}ws-night-1"]`).attributes('aria-label')!
      const second = wrapper.get(`[data-test="${prefix}ws-night-2"]`).attributes('aria-label')!
      expect(first).toContain('nightly-bot')
      expect(first).toContain(formatDateTime('2026-11-25T22:00:00.000Z'))
      expect(first).not.toBe(second)
    }
  })

  it('two runs of one token that started in the same second in two projects have distinct link names', async () => {
    list.rows = [
      { ...WS_FAILED, id: 'ws-par-1', run_name: undefined, project_name: 'payments', started_at: '2026-11-25T22:00:00.100Z' },
      { ...WS_FAILED, id: 'ws-par-2', run_name: undefined, project_name: 'billing', started_at: '2026-11-25T22:00:00.100Z' },
      { ...WS_FAILED, id: 'ws-par-3', run_name: undefined, project_name: 'billing', started_at: '2026-11-25T22:00:00.700Z' },
    ]
    const { wrapper } = await mountPanel()
    for (const prefix of ['ws-open-', 'ws-calls-link-', 'ws-narrow-calls-link-']) {
      const names = ['ws-par-1', 'ws-par-2', 'ws-par-3'].map(id => wrapper.get(`[data-test="${prefix}${id}"]`).attributes('aria-label')!)
      expect(new Set(names).size, names.join(' | ')).toBe(3)
      expect(names[0]).toContain('project payments')
      expect(names[1]).toContain('project billing')
    }
  })

  it('the note under the list names every kind of session whose counts cover surviving rows only', async () => {
    const { wrapper } = await mountPanel()
    const note = wrapper.get('[data-test="work-sessions-note"]').text()
    expect(note).toContain('Rebuilt from rows')
    expect(note).toContain('resumed after it had left this list')
    expect(note).toContain('recorded before the upgrade')
  })

  it('a client name with no known client behind it is marked as reported', async () => {
    list.rows = [{ ...WS_OK, client_name: 'Cursor' }, WS_OK]
    const { wrapper } = await mountPanel()
    const rows = wrapper.findAll('[data-test="work-sessions-row"]')
    expect(rows[0].get('[data-test="ws-client"]').text()).toContain('~Cursor (reported)')
    // No name reported: the surface, which MCPProxy knows itself.
    expect(rows[1].get('[data-test="ws-client"]').text()).toContain('rest')
    expect(rows[1].get('[data-test="ws-client"]').text()).not.toContain('reported')
  })

  it('announces loading, not an empty list, while it waits to learn the filters', async () => {
    setAvailableFeatures([])
    const { wrapper, api } = await mountPanel('/activity?view=sessions&client=cursor')
    expect(api.getWorkSessions).not.toHaveBeenCalled()
    expect(wrapper.get('[role="status"]').text()).toBe('Loading sessions')
    await useSystemStore().fetchScopeFilterFeatures()
    await flushPromises()
    expect(wrapper.get('[role="status"]').text()).toBe('Showing sessions 1–2 of 2')
  })

  it('says so on the row when the start of a session was trimmed (FR-061)', async () => {
    const { wrapper } = await mountPanel()
    const rows = wrapper.findAll('[data-test="work-sessions-row"]')
    expect(rows[0].get('[data-test="ws-truncated"]').text()).toContain('Start trimmed')
    // The rows left the timeline; they may still be stored (Tool calls shows them).
    const title = rows[0].get('[data-test="ws-truncated"]').attributes('title')!
    expect(title).toContain('are no longer in the timeline of this session')
    expect(title).not.toContain('removed')
    expect(rows[1].find('[data-test="ws-truncated"]').exists()).toBe(false)
  })

  it('keeps the link to Tool calls filtered by the session (FR-065)', async () => {
    const { wrapper, router } = await mountPanel()
    const link = wrapper.get(`[data-test="ws-calls-link-${WS_FAILED.id}"]`)
    // The calls count is the link, so it is there at every width.
    expect(link.text()).toBe('120')
    expect(link.attributes('aria-label')).toContain('120 calls')
    // The count is of attempts, and an attempt MCPProxy refused is stored as a
    // decision: the link names the three row types, so a session of refusals
    // only does not open an empty table.
    expect(link.attributes('href')).toBe(
      router.resolve({ name: 'activity', query: { view: 'calls', session: WS_FAILED.id, type: 'tool_call,internal_tool_call,policy_decision' } }).fullPath,
    )
  })

  it('the Tool calls link does not carry a time range the list did not apply', async () => {
    const { wrapper } = await mountPanel('/activity?view=sessions&from=-24h&to=2026-11-27T00:00:00Z&client=cursor')
    const href = wrapper.get(`[data-test="ws-calls-link-${WS_FAILED.id}"]`).attributes('href')!
    // The client filter narrowed the list, so it is kept; the time range is not.
    expect(Object.fromEntries(new URL(href, 'http://x').searchParams)).toEqual({
      view: 'calls', session: WS_FAILED.id, client: 'cursor', type: 'tool_call,internal_tool_call,policy_decision',
    })
  })

  it('the Tool calls link does not narrow the session by the profile filter', async () => {
    // A session has one credential and one client, but its profile can change
    // on the way: the list matches the latest one and counts the whole session.
    const { wrapper } = await mountPanel('/activity?view=sessions&profile=work-readonly&token=nightly-bot')
    const query = new URL(wrapper.get(`[data-test="ws-calls-link-${WS_FAILED.id}"]`).attributes('href')!, 'http://x').searchParams
    expect(query.has('profile')).toBe(false)
    expect(query.get('token')).toBe('nightly-bot')
  })

  it('the token and the client links name their subject only, without the other filters of the page', async () => {
    const { wrapper } = await mountPanel('/activity?view=sessions&profile=work-readonly')
    const row = wrapper.findAll('[data-test="work-sessions-row"]')[0]
    const query = (selector: string) => Object.fromEntries(new URL(row.get(selector).attributes('href')!, 'http://x').searchParams)
    expect(query('[data-test="ws-token"] a')).toEqual({ token: 'nightly-bot' })
    expect(query('[data-test="ws-client"] a')).toEqual({ client: 'cursor' })
  })

  it('a signed-in user gets no link to the client roster, which does not load for them', async () => {
    const auth = useAuthStore()
    auth.isTeamsEdition = true
    auth.user = { id: 'u1', email: 'u@example.com', role: 'user' } as any
    const { wrapper } = await mountPanel()
    const client = wrapper.findAll('[data-test="work-sessions-row"]')[0].get('[data-test="ws-client"]')
    expect(client.find('a').exists()).toBe(false)
    expect(client.text()).toContain('Cursor')
  })

  it('a repeated filter in the address also waits for the build to say what it accepts', async () => {
    setAvailableFeatures([])
    const { api } = await mountPanel('/activity?view=sessions&client=cursor&client=other')
    expect(api.getWorkSessions).not.toHaveBeenCalled()
    await useSystemStore().fetchScopeFilterFeatures()
    await flushPromises()
    expect(api.getWorkSessions).toHaveBeenCalledTimes(1)
    expect(api.getWorkSessions.mock.calls[0][0]).toMatchObject({ client: 'cursor' })
  })

  it("a signed-in user's token link opens their own token page, not the administrator's", async () => {
    const auth = useAuthStore()
    auth.isTeamsEdition = true
    auth.user = { id: 'u1', email: 'u@example.com', role: 'user' } as any
    const { wrapper } = await mountPanel()
    const row = wrapper.findAll('[data-test="work-sessions-row"]')[0]
    expect(row.get('[data-test="ws-token"] a').attributes('href')).toBe('/my/tokens')
    expect(row.get('[data-test="ws-token-narrow"] a').attributes('href')).toBe('/my/tokens')
  })

  it('back from a timeline, focus is not pulled away from where the user has moved it', async () => {
    const { wrapper, router, api } = await mountPanel('/activity?view=sessions', [], true)
    await router.push({ query: { ...router.currentRoute.value.query, ws: WS_FAILED.id } })
    await flushPromises()
    await flushPromises()
    // The list answer is slow; the user tabs on meanwhile.
    let release!: (value: unknown) => void
    api.getWorkSessions.mockImplementationOnce(() => new Promise(resolve => { release = resolve }))
    await router.back()
    await flushPromises()
    const elsewhere = document.createElement('button')
    document.body.appendChild(elsewhere)
    elsewhere.focus()
    release({ sessions: list.rows, total: list.rows.length, limit: 25, offset: 0 })
    await flushPromises()
    await flushPromises()
    expect(document.activeElement).toBe(elsewhere)
    elsewhere.remove()
    wrapper.unmount()
  })

  it('a panel that was left while it waited for the filters asks for nothing', async () => {
    setAvailableFeatures([])
    const { wrapper, api } = await mountPanel('/activity?view=sessions&client=cursor')
    wrapper.unmount()
    await useSystemStore().fetchScopeFilterFeatures()
    await flushPromises()
    expect(api.getWorkSessions).not.toHaveBeenCalled()
  })

  it('a session that never failed opens at its most recent row (US1 scenario 6)', async () => {
    const { wrapper } = await mountPanel()
    const query = new URL(wrapper.get(`[data-test="ws-open-${WS_OK.id}"]`).attributes('href')!, 'http://x').searchParams
    expect(query.get('ws')).toBe(WS_OK.id)
    expect(query.get('at')).toBe('end')
  })

  it('prints the last failure to the millisecond, and keeps it readable below sm', async () => {
    const { wrapper } = await mountPanel()
    const row = wrapper.findAll('[data-test="work-sessions-row"]')[0]
    // Each time is its own: the first failure is not the start of the session.
    expect(formatDateTimeMillis(WS_FAILED.first_failure_at!)).not.toBe(formatDateTimeMillis(WS_FAILED.started_at))
    expect(row.get('[data-test="ws-last-failure"]').text()).toContain(formatDateTimeMillis(WS_FAILED.last_failure!.at))
    expect(row.get('[data-test="ws-first-failure"]').text()).toBe(`first failure ${formatDateTimeMillis(WS_FAILED.first_failure_at!)}`)
    expect(row.get('[data-test="ws-reason-narrow"]').text()).toContain(`first failure ${formatDateTimeMillis(WS_FAILED.first_failure_at!)}`)
    expect(row.get('[data-test="ws-reason-narrow"]').text()).toContain(formatDateTimeMillis(WS_FAILED.last_failure!.at))
    // Started and duration fold into the same cell below md.
    const started = row.get('[data-test="ws-started-narrow"]')
    expect(started.classes()).toContain('md:hidden')
    expect(started.text()).toMatch(/2026-11-2\d \d{2}:\d{2}:00 · 41m 05s · ended/)
    const narrow = row.get('[data-test="ws-reason-narrow"]')
    // The last-failure column needs room: below xl its facts are in this cell.
    expect(narrow.classes()).toContain('xl:hidden')
    expect(row.get('[data-test="ws-reason"]').element.closest('td')!.className).toContain('xl:table-cell')
    // And the token column is a column only where there is room for seven.
    expect(row.get('[data-test="ws-token-narrow"]').classes()).toContain('2xl:hidden')
    expect(row.get('[data-test="ws-token"]').classes()).toContain('2xl:table-cell')
    expect(narrow.text()).toContain('The upstream server needs a login.')
    expect(narrow.text()).toMatch(/\d{2}:\d{2}:00\.250/)
    expect(narrow.text()).toContain('auth · github:list_issues')
    expect(narrow.text()).toMatch(/first failure 2026-11-2\d \d{2}:\d{2}:00\.000/)
    // One failure: nothing to add to the time of the last one.
    list.rows = [{ ...WS_FAILED, failures: 1, policy_blocks: 0, first_failure_at: WS_FAILED.last_failure.at }]
    await wrapper.get('[data-test="work-sessions-refresh"]').trigger('click')
    await flushPromises()
    expect(wrapper.findAll('[data-test="work-sessions-row"]')).toHaveLength(1)
    expect(wrapper.find('[data-test="ws-first-failure"]').exists()).toBe(false)
    // More than one failure at the same instant: there was a first one, and
    // the line says so, as the guide does ("when there was more than one").
    list.rows = [{ ...WS_FAILED, failures: 2, policy_blocks: 0, first_failure_at: WS_FAILED.last_failure.at }]
    await wrapper.get('[data-test="work-sessions-refresh"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-test="ws-first-failure"]').text()).toMatch(/first failure 2026-11-2\d \d{2}:\d{2}:00\.250/)
  })

  it('rows of the previous page cannot be opened while the next one is on its way', async () => {
    list.total = 60
    const { wrapper, api } = await mountPanel()
    let answer!: (value: unknown) => void
    api.getWorkSessions.mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
    await wrapper.get('[data-test="work-sessions-next"]').trigger('click')
    await flushPromises()
    const wrap = wrapper.get('[data-test="work-sessions-table-wrap"]')
    expect(wrap.attributes('inert')).toBeDefined()
    expect(wrap.attributes('aria-busy')).toBe('true')
    // The range still names the rows on screen.
    expect(wrapper.get('[data-test="work-sessions-range"]').text()).toBe('1–2 of 60')
    answer({ sessions: [WS_OK], total: 60, limit: 25, offset: 25 })
    await flushPromises()
    expect(wrapper.get('[data-test="work-sessions-table-wrap"]').attributes('inert')).toBeUndefined()
    expect(wrapper.get('[data-test="work-sessions-range"]').text()).toBe('26–26 of 60')
  })

  it('a row opens the timeline of its session at the default position', async () => {
    const { wrapper } = await mountPanel('/activity?view=sessions&failed=true')
    const href = wrapper.get(`[data-test="ws-open-${WS_FAILED.id}"]`).attributes('href')!
    const query = new URL(href, 'http://x').searchParams
    expect(query.get('view')).toBe('sessions')
    expect(query.get('ws')).toBe(WS_FAILED.id)
    expect(query.has('at')).toBe(false)
    // The list filter stays in the address, so "back" returns to the same list.
    expect(query.get('failed')).toBe('true')
  })

  it('renders a scoped caller\'s row without the administrator-only fields', async () => {
    list.rows = [WS_SCOPED]
    const { wrapper } = await mountPanel()
    const row = wrapper.get('[data-test="work-sessions-row"]')
    expect(row.text()).not.toMatch(/undefined|NaN|null/)
    expect(row.find('[data-test="ws-truncated"]').exists()).toBe(false)
    expect(row.get('[data-test="ws-token"]').text()).toContain('ro-bot')
    expect(row.find('[data-test="ws-project"]').exists()).toBe(false)
    expect(row.get('[data-test="ws-reason"]').text()).toContain('Blocked by MCPProxy')
  })

  it("does not show a client's own credential as an agent token", async () => {
    list.rows = [{ ...WS_FAILED, token_name: 'client-cursor' }]
    const { wrapper } = await mountPanel()
    const row = wrapper.get('[data-test="work-sessions-row"]')
    expect(row.get('[data-test="ws-token"]').text()).toBe('—')
    expect(row.find('[data-test="ws-token-narrow"]').exists()).toBe(false)
    expect(row.get('[data-test="ws-client"]').text()).toContain('Cursor')
  })

  it('sends the profile, client and token filters of the page to the door', async () => {
    const { wrapper, api } = await mountPanel('/activity?view=sessions&profile=work-readonly&client=cursor&token=nightly-bot')
    expect(api.getWorkSessions.mock.calls[0][0]).toMatchObject({ profile: 'work-readonly', client: 'cursor', token: 'nightly-bot' })
    expect(wrapper.find('[data-test="work-sessions-unattributed-note"]').exists()).toBe(false)
  })

  it('never sends a filter the build does not advertise', async () => {
    setAvailableFeatures([])
    useSystemStore().scopeFeaturesKnown = true
    const { api } = await mountPanel('/activity?view=sessions&client=cursor')
    expect(api.getWorkSessions.mock.calls[0][0].client).toBeUndefined()
  })

  it('holds the first request until the build has said which filters it accepts (rule 1)', async () => {
    setAvailableFeatures([])
    const { api } = await mountPanel('/activity?view=sessions&client=cursor')
    // Not known yet: nothing is asked, so nothing unfiltered is listed.
    expect(api.getWorkSessions).not.toHaveBeenCalled()
    await useSystemStore().fetchScopeFilterFeatures()
    await flushPromises()
    expect(api.getWorkSessions).toHaveBeenCalledTimes(1)
    expect(api.getWorkSessions.mock.calls[0][0]).toMatchObject({ client: 'cursor' })
  })

  it('does not send a profile filter for a signed-in user, and says so', async () => {
    const auth = useAuthStore()
    auth.isTeamsEdition = true
    auth.user = { id: 'u1', email: 'u@example.com', role: 'user' } as any
    expect(auth.principalKind).toBe('tenant')
    const { wrapper, api } = await mountPanel('/activity?view=sessions&profile=work-readonly&client=cursor')
    expect(api.getWorkSessions.mock.calls[0][0].profile).toBeUndefined()
    expect(api.getWorkSessions.mock.calls[0][0]).toMatchObject({ client: 'cursor' })
    expect(wrapper.get('[data-test="work-sessions-unattributed-note"]').text()).toContain('Not applied to work sessions: Profile: Work')
  })

  it('does not send the unattributed filter, and says so', async () => {
    const { wrapper, api } = await mountPanel('/activity?view=sessions&client=-&token=nightly-bot')
    expect(api.getWorkSessions.mock.calls[0][0].client).toBeUndefined()
    expect(wrapper.get('[data-test="work-sessions-unattributed-note"]').text()).toContain('Client: unattributed')
    // The Calls link does not carry the filter the list did not apply; it keeps the one it did.
    const calls = new URL(wrapper.get(`[data-test="ws-calls-link-${WS_FAILED.id}"]`).attributes('href')!, 'http://x').searchParams
    expect(calls.has('client')).toBe(false)
    expect(calls.get('token')).toBe('nightly-bot')
    expect(calls.get('session')).toBe(WS_FAILED.id)
  })

  it('the empty state describes the answer on screen, not a filter still on its way', async () => {
    const rows = list.rows
    list.rows = []
    const { wrapper, router, api } = await mountPanel('/activity?view=sessions&failed=true')
    expect(wrapper.get('[data-test="work-sessions-empty"]').text()).toContain('No failed sessions')
    let release: (answer: unknown) => void = () => {}
    api.getWorkSessions.mockImplementationOnce(() => new Promise((resolve) => { release = resolve }))
    await router.push({ query: { view: 'sessions' } })
    await flushPromises()
    // "Failed only" is off and its answer has not arrived: nothing says yet
    // that there are no sessions at all.
    expect(wrapper.get('[data-test="work-sessions-empty"]').text()).toContain('No failed sessions')
    expect(wrapper.get('[data-test="work-sessions-empty"]').text()).not.toContain('No work sessions yet')
    release({ sessions: rows, total: rows.length, limit: 25, offset: 0 })
    await flushPromises()
    expect(wrapper.find('[data-test="work-sessions-empty"]').exists()).toBe(false)
    expect(wrapper.findAll('[data-test="work-sessions-row"]').length).toBe(rows.length)
  })

  it('a long run or project name wraps: no part of it is behind a hover', async () => {
    const { wrapper } = await mountPanel()
    const project = wrapper.get('[data-test="ws-project"]').element.parentElement!
    expect(project.className).toContain('break-words')
    expect(project.className).not.toContain('truncate')
    const note = wrapper.findAll('[data-test="ws-client"] div').find(d => d.text().includes('run:'))
    expect(note, 'a row with a run name').toBeTruthy()
    expect(note!.classes()).toContain('break-words')
    expect(note!.classes()).not.toContain('truncate')
  })

  it('the note under the list keeps a readable line length', async () => {
    const { wrapper } = await mountPanel()
    expect(wrapper.get('[data-test="work-sessions-note"]').classes()).toContain('max-w-[68ch]')
  })

  it('the folded Tool calls link resets the filters like the one in the column', async () => {
    const { wrapper } = await mountPanel()
    await wrapper.get(`[data-test="ws-narrow-calls-link-${WS_FAILED.id}"]`).trigger('click')
    expect(wrapper.emitted('open-calls')?.at(-1)).toEqual([WS_FAILED.id])
  })

  it('names the reason when the list is empty', async () => {
    list.rows = []
    const plain = await mountPanel()
    expect(plain.wrapper.get('[data-test="work-sessions-empty"]').text()).toContain('No work sessions yet')
    const failed = await mountPanel('/activity?view=sessions&failed=true')
    expect(failed.wrapper.get('[data-test="work-sessions-empty"]').text()).toContain('No failed sessions')
    const scoped = await mountPanel('/activity?view=sessions&client=cursor')
    expect(scoped.wrapper.get('[data-test="work-sessions-empty"]').text()).toContain('No sessions for Client: Cursor')
  })

  it('with a page filter and "Failed only" both on, the empty state names both', async () => {
    list.rows = []
    const { wrapper } = await mountPanel('/activity?view=sessions&client=cursor&failed=true')
    const empty = wrapper.get('[data-test="work-sessions-empty"]').text()
    expect(empty).toContain('No failed sessions for Client: Cursor')
    // Cursor may have sessions that did not fail: the switch is named before the chip.
    expect(empty).toContain('Switch off "Failed only"')
    const noBlocked = await mountPanel('/activity?view=sessions&client=cursor&failed=true&include_blocked=false')
    expect(noBlocked.wrapper.get('[data-test="work-sessions-empty"]').text()).toContain('Switch on "Include blocked"')
  })

  it('shows the error and retries', async () => {
    list.fail = new Error('core said no')
    const { wrapper, api } = await mountPanel()
    expect(wrapper.get('[data-test="work-sessions-error"]').text()).toContain('core said no')
    expect(wrapper.get('[role="status"]').text()).toBe('Could not load the sessions: core said no')
    list.fail = null
    await wrapper.get('[data-test="work-sessions-retry"]').trigger('click')
    await flushPromises()
    expect(api.getWorkSessions).toHaveBeenCalledTimes(2)
    expect(wrapper.findAll('[data-test="work-sessions-row"]')).toHaveLength(2)
  })

  it('Retry reads once: a second press while it is read asks for nothing, and the status says it is loading', async () => {
    list.fail = new Error('core said no')
    const { wrapper, api } = await mountPanel('/activity?view=sessions', [], true)
    list.fail = null
    let release: (answer: unknown) => void = () => {}
    api.getWorkSessions.mockImplementationOnce(() => new Promise((resolve) => { release = resolve }))
    const retry = wrapper.get('[data-test="work-sessions-retry"]')
    ;(retry.element as HTMLButtonElement).focus()
    await retry.trigger('click')
    await retry.trigger('click')
    expect(api.getWorkSessions).toHaveBeenCalledTimes(2)
    // Not `disabled`, which would drop the focus; it says it is busy instead.
    expect((retry.element as HTMLButtonElement).disabled).toBe(false)
    expect(retry.attributes('aria-disabled')).toBe('true')
    expect(document.activeElement).toBe(retry.element)
    // The error of the attempt before is not announced as if it were this one's.
    expect(wrapper.get('[role="status"]').text()).toBe('Loading sessions')
    release({ sessions: list.rows, total: 2, limit: 25, offset: 0 })
    await flushPromises()
    expect(wrapper.findAll('[data-test="work-sessions-row"]')).toHaveLength(2)
    // Retry went away with the error: Refresh, which does the same, takes the focus.
    expect(document.activeElement).toBe(wrapper.get('[data-test="work-sessions-refresh"]').element)
    wrapper.unmount()
  })

  it('with a session in the address it shows that timeline, not the list', async () => {
    const { wrapper, api } = await mountPanel(`/activity?view=sessions&ws=${WS_FAILED.id}&at=failure:2`)
    expect(api.getWorkSessions).not.toHaveBeenCalled()
    expect(api.getWorkSessionTimeline).toHaveBeenCalledWith(WS_FAILED.id, expect.objectContaining({ at: 'failure:2' }))
    expect(wrapper.find('[data-test="work-sessions-table"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="session-timeline"]').exists()).toBe(true)
  })

  it('keeps the client connections table one level down', async () => {
    const connection = {
      id: 'conn-1', client_id: 'cursor', client_name: 'Cursor', status: 'active',
      start_time: '2026-11-27T08:00:00Z', last_activity: '2026-11-27T08:01:00Z',
      tool_call_count: 3, total_tokens: 1200, has_roots: true, work_session_id: 'ws-aaa111',
    }
    const { wrapper } = await mountPanel('/activity?view=sessions', [connection])
    const section = wrapper.get('[data-test="sessions-connections"]')
    expect(section.element.tagName).toBe('DETAILS')
    expect(section.get('summary').text()).toContain('Client connections (1)')
    expect(section.findAll('[data-test="sessions-row"]')).toHaveLength(1)
    expect(section.find('[data-test="sessions-tools-it-sees-conn-1"]').exists()).toBe(true)
    expect(section.find('[data-test="session-view-activity"]').exists()).toBe(true)
  })
})
