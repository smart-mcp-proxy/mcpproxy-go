import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import api from '@/services/api'
import ToolIcon from '@/components/tools/ToolIcon.vue'
import ToolListingBadges from '@/components/tools/ToolListingBadges.vue'
import { toolDisplayName, toolIconChoice } from '@/utils/toolListing'
import { useServersStore } from '@/stores/servers'
import { mountTools, tool } from './helpers/toolsPage'

// Spec 137 FR-021 / FR-031: display names, icons and listing badges.
vi.mock('@/services/api', () => ({
  default: { getGlobalTools: vi.fn(), setToolEnabled: vi.fn(), approveTools: vi.fn(), blockTools: vi.fn() },
}))

const PNG = 'data:image/png;base64,iVBORw0KGgo='
const HTTPS = 'https://icons.example.com/a.png'

describe('toolDisplayName', () => {
  it('prefers the title, then annotations.title, then the raw name', () => {
    expect(toolDisplayName({ name: 'x', title: 'Top', annotations: { title: 'Ann' } })).toBe('Top')
    expect(toolDisplayName({ name: 'x', annotations: { title: 'Ann' } })).toBe('Ann')
    expect(toolDisplayName({ name: 'x' })).toBe('x')
  })
})

describe('toolIconChoice', () => {
  it('uses an embedded image when there is one and never another scheme', () => {
    expect(toolIconChoice([{ src: HTTPS }, { src: PNG }])).toEqual({ kind: 'data', src: PNG })
    expect(toolIconChoice([{ src: HTTPS }])).toEqual({ kind: 'remote', src: HTTPS, host: 'icons.example.com' })
    for (const src of ['javascript:alert(1)', 'http://a/b.png', 'data:text/html,<b>', 'https://', '/x.png']) expect(toolIconChoice([{ src }])).toBeNull()
    expect(toolIconChoice(undefined)).toBeNull()
  })
  it('prefers the icon for the page theme, then the size nearest 32px, then the listed order', () => {
    const icon = (n: string, extra = {}) => ({ src: `${PNG}#${n}`, ...extra })
    const pick = (icons: any[], dark = false) => toolIconChoice(icons, dark)?.src.split('#')[1]
    expect(pick([icon('dark', { theme: 'dark' }), icon('light', { theme: 'light' })])).toBe('light')
    expect(pick([icon('light', { theme: 'light' }), icon('dark', { theme: 'dark' })], true)).toBe('dark')
    expect(pick([icon('big', { sizes: ['512x512'] }), icon('fit', { sizes: ['16x16', '48x48'] }), icon('tiny', { sizes: ['8x8'] })])).toBe('fit')
    expect(pick([icon('big', { sizes: ['512x512'] }), icon('svg', { sizes: ['any'] })])).toBe('svg')
    expect(pick([icon('a'), icon('b')])).toBe('a')
  })
})

describe('ToolIcon', () => {
  beforeEach(() => { setActivePinia(createPinia()) })
  it('renders a data: icon only as an image element, SVG markup included', () => {
    const svg = `data:image/svg+xml,${encodeURIComponent('<svg xmlns="http://www.w3.org/2000/svg" onload="x()"/>')}`
    const w = mount(ToolIcon, { props: { icons: [{ src: svg }], name: 'x', remoteAllowed: true } })
    expect(w.get('img').attributes('src')).toBe(svg)
    expect(w.find('svg').exists()).toBe(false)
  })
  it('requests an https icon only after the click, as an image without a referrer, and never links to it', async () => {
    const w = mount(ToolIcon, { props: { icons: [{ src: HTTPS }], name: 'x', remoteAllowed: true } })
    expect(w.find('img').exists()).toBe(false)
    expect(w.html()).not.toContain(HTTPS)
    expect(w.get('button').text()).toContain('icons.example.com')
    await w.get('button').trigger('click')
    expect(w.get('img').attributes()).toMatchObject({ src: HTTPS, referrerpolicy: 'no-referrer' })
    expect(w.find('a').exists()).toBe(false)
    await w.get('img').trigger('error')
    expect(w.find('img').exists()).toBe(false)
    expect(w.text()).toContain('could not be loaded')
  })
  it('forgets the consent when the icon changes, and offers nothing without permission', async () => {
    const w = mount(ToolIcon, { props: { icons: [{ src: HTTPS }], name: 'x', remoteAllowed: true } })
    await w.get('button').trigger('click')
    await w.setProps({ icons: [{ src: 'https://other.example.com/b.png' }] })
    expect(w.find('img').exists()).toBe(false)
    await w.setProps({ remoteAllowed: false })
    expect(w.find('button').exists()).toBe(false)
  })
})

describe('ToolListingBadges', () => {
  const text = (t: Record<string, unknown>) => mount(ToolListingBadges, { props: { tool: { name: 'x', ...t } } }).text()
  it('marks deferred loading, task support and a waiting title', () => {
    expect(text({})).toBe('')
    expect(text({ defer_loading: true })).toContain('Loads on demand')
    expect(text({ task_support: 'optional' })).toContain('Tasks optional')
    expect(text({ task_support: 'forbidden' })).toBe('')
    expect(text({ task_support: 'required' })).toContain('Not callable yet: needs tasks')
    expect(text({ title_pending: true })).toContain('Title waiting for review')
  })
})

describe('Tools page', () => {
  beforeEach(() => vi.clearAllMocks())
  const T = tool({ name: 'create_issue', server_name: 'github', title: 'Create an issue', icons: [{ src: HTTPS }], defer_loading: true, task_support: 'required' })

  it.each(['grouped', 'flat'] as const)('%s: a row shows the display name, the raw name and the badges, and requests no icon', async layout => {
    const { wrapper } = await mountTools({ api, tools: [T], layout })
    const row = wrapper.get('[data-test="tool-row"]')
    expect(row.get('[data-test="tool-title"]').text()).toBe('Create an issue')
    expect(row.get('code').text()).toBe('create_issue')
    expect(row.text()).toContain('Not callable yet')
    expect(wrapper.find('img').exists()).toBe(false)
  })

  it('finds a tool by its display name', async () => {
    const { wrapper } = await mountTools({ api, tools: [T, tool({ name: 'other', server_name: 'github' })], layout: 'flat', path: '/tools?q=an%20issue' })
    expect(wrapper.findAll('[data-test="tool-row"]').map(r => r.get('code').text())).toEqual(['create_issue'])
  })

  it('Details shows the raw name, the badges and the icon offer', async () => {
    const { wrapper } = await mountTools({ api, tools: [T], layout: 'flat' })
    await wrapper.get('[data-test="tool-row"]').trigger('click'); await flushPromises()
    const dlg = wrapper.get('[data-test="tool-details-dialog"]')
    expect(dlg.text()).toContain('Create an issue')
    expect(dlg.get('[data-test="tool-details-name"]').text()).toBe('create_issue')
    expect(dlg.find('[data-test="tool-icon-load"]').exists()).toBe(true)
  })

  it('reloads when a server listing revision moves and keeps the page, the selection and Details', async () => {
    const server = { name: 'github', enabled: true, connected: true, tool_count: 1, listing_revision: 5 }
    const { wrapper } = await mountTools({ api, tools: [T], servers: [server], layout: 'flat' })
    await wrapper.get('[data-test="tool-row"]').trigger('click'); await flushPromises()
    const before = (api.getGlobalTools as any).mock.calls.length
    const reload = { success: true, data: { tools: [{ ...T, title: 'File an issue' }], stats: { total: 1, enabled: 1, disabled: 0, pending_approval: 0 } } }
    ;(api.getGlobalTools as any).mockResolvedValue(reload)
    useServersStore().servers = [{ ...server }] as any
    await nextTick(); await flushPromises()
    expect((api.getGlobalTools as any).mock.calls.length).toBe(before)
    useServersStore().servers = [{ ...server, listing_revision: 6 }] as any
    await nextTick(); await flushPromises()
    expect((api.getGlobalTools as any).mock.calls.length).toBe(before + 1)
    expect(wrapper.get('[data-test="tool-row"] [data-test="tool-title"]').text()).toBe('File an issue')
    expect(wrapper.get('[data-test="tool-details-dialog"]').text()).toContain('File an issue')
  })

  it('reloads when a title starts to wait for review, which moves no revision', async () => {
    const { wrapper } = await mountTools({ api, tools: [tool({ name: 'x', server_name: 'github' })], layout: 'flat' })
    ;(api.getGlobalTools as any).mockResolvedValue({ success: true, data: { tools: [tool({ name: 'x', server_name: 'github', title_pending: true })], stats: {} } })
    window.dispatchEvent(new CustomEvent('mcpproxy:review-changed', { detail: { payload: { server: 'github' } } })); await flushPromises()
    expect(wrapper.get('[data-test="tool-row"]').text()).toContain('Title waiting for review')
    wrapper.unmount()
    const calls = (api.getGlobalTools as any).mock.calls.length
    window.dispatchEvent(new CustomEvent('mcpproxy:review-changed', { detail: {} })); await flushPromises()
    expect((api.getGlobalTools as any).mock.calls.length).toBe(calls)
  })

  it('a partial background reload keeps the ticks of a server that did not answer', async () => {
    const a = tool({ name: 'x', server_name: 'github' })
    const { wrapper } = await mountTools({ api, tools: [a], layout: 'flat' })
    await wrapper.get('[data-test="tool-row"] input[type="checkbox"]').setValue(true)
    const answer = async (data: any) => { (api.getGlobalTools as any).mockResolvedValue({ success: true, data: { stats: {}, ...data } }); window.dispatchEvent(new CustomEvent('mcpproxy:review-changed', { detail: {} })); await flushPromises() }
    await answer({ tools: [], partial: true, failed_servers: ['github'] })
    await answer({ tools: [a] })
    expect((wrapper.get('[data-test="tool-row"] input[type="checkbox"]').element as HTMLInputElement).checked).toBe(true)
  })

  it.each(['grouped', 'flat'] as const)('%s: a row shows an embedded icon', async layout => {
    const { wrapper } = await mountTools({ api, tools: [{ ...T, icons: [{ src: PNG }] }], layout })
    expect(wrapper.get('[data-test="tool-row"] img').attributes('src')).toBe(PNG)
  })

  it('a failed background reload keeps the list on screen', async () => {
    const server = { name: 'github', enabled: true, connected: true, listing_revision: 5 }
    const { wrapper } = await mountTools({ api, tools: [T], servers: [server], layout: 'flat' })
    ;(api.getGlobalTools as any).mockResolvedValue({ success: false, error: 'boom' })
    useServersStore().servers = [{ ...server, listing_revision: 6 }] as any
    await nextTick(); await flushPromises()
    expect(wrapper.find('[data-test="tool-row"]').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('boom')
  })
})
