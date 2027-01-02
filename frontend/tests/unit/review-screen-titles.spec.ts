import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ReviewScreen from '@/components/ReviewScreen.vue'
import api from '@/services/api'
import type { ReviewTool } from '@/types'
import { reviewQueueRowSubtitle } from '@/utils/reviewQueue'

// Spec 137 FR-021 (title review view), FR-012 (explicit title intent).
vi.mock('@/services/api', () => ({ default: {
  getServerReview: vi.fn(), securityApprove: vi.fn(), securityReject: vi.fn(),
  approveTools: vi.fn(), blockTools: vi.fn(), discoverServerTools: vi.fn(), listScanHistory: vi.fn(), scanAll: vi.fn(), getQueueProgress: vi.fn(), cancelAllScans: vi.fn(), startScan: vi.fn(), quarantineServer: vi.fn(),
} }))

const tool = (name: string, extra: Partial<ReviewTool> = {}): ReviewTool => ({
  name, description: name, tier: 'read', approval_status: 'approved', disabled: false, scan_verdict: 'clean', default_allowed: true, current_hash: `rv3-${name}`, ...extra,
})
const titled = (name: string, extra: Partial<ReviewTool> = {}) => tool(name, { title_pending: true, title_approvable: true, approved_title: 'Old', pending_title: `New ${name}`, ...extra })
const review = (tools: ReviewTool[], server: Record<string, unknown> = {}) => ({ success: true, data: {
  server: { name: 'notes', transport: 'stdio', quarantined: false, definitions_captured: true, incarnation: 7, ...server }, tools,
} })
const open = async (tools: ReviewTool[], server = {}) => {
  ;(api.getServerReview as any).mockResolvedValue(review(tools, server))
  const w = mount(ReviewScreen, { props: { serverName: 'notes' }, global: { stubs: { RouterLink: { template: '<a><slot /></a>' } } } })
  await flushPromises(); return w
}
const card = (w: any, name: string) => w.get(`[data-test="review-tool-${name}"]`)

describe('ReviewScreen titles', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    ;(api.listScanHistory as any).mockResolvedValue({ success: true, data: { scans: [], total: 0 } })
    ;(api.getQueueProgress as any).mockResolvedValue({ success: true, data: { status: 'idle' } })
    ;(api.approveTools as any).mockResolvedValue({ success: true })
    ;(api.securityApprove as any).mockResolvedValue({ success: true })
  })

  it('shows approved and pending side by side with the findings, as text', async () => {
    const w = await open([titled('a', {
      pending_title: '<img src=x>', title_evidence: { reason: 'scan_findings', verdict: 'dangerous', signals: ['TPA-1'] },
      pending_annotations_title: 'Ann new', annotations_title_evidence: { reason: 'awaiting_review' },
    })])
    const block = card(w, 'a').get('[data-test="review-titles"]')
    expect(block.get('[data-test="review-title-approved"]').text()).toBe('Old')
    expect(block.get('[data-test="review-title-pending"]').text()).toBe('<img src=x>')
    expect(block.find('img').exists()).toBe(false)
    expect(block.text()).toContain('TPA-1')
    expect(block.get('[data-test="review-annotations-title-approved"]').text()).toBe('None')
    expect(block.get('[data-test="review-annotations-title-pending"]').text()).toBe('Ann new')
  })

  it('makes hidden characters of a pending title visible', async () => {
    const w = await open([titled('a', { pending_title: `A${String.fromCodePoint(0x200b)}B` })])
    expect(card(w, 'a').get('[data-test="review-title-pending"]').text()).toMatch(/200B/i)
  })

  it('shows why a title is not used', async () => {
    const w = await open([tool('a', { title_invalid: { reason: 'too_long', preview: 'AAAA' } })])
    const t = card(w, 'a').get('[data-test="review-titles"]').text()
    expect(t).toContain('longer than 256 characters'); expect(t).toContain('AAAA')
  })

  it('approves the title of an approved tool, bound to the review', async () => {
    const w = await open([titled('a'), tool('b')])
    await card(w, 'a').get('[data-test="review-title-approve"]').trigger('click'); await flushPromises()
    expect(api.approveTools).toHaveBeenCalledWith('notes', ['a'], 7, { a: 'rv3-a' }, ['a'])
    expect(card(w, 'b').find('[data-test="review-titles"]').exists()).toBe(false)
  })

  it('a contract approval leaves the title alone unless it is ticked', async () => {
    const w = await open([titled('a', { approval_status: 'pending' })])
    const approve = () => card(w, 'a').findAll('button').find((b: any) => b.text() === 'Approve')!.trigger('click')
    await approve(); await flushPromises()
    expect(api.approveTools).toHaveBeenLastCalledWith('notes', ['a'], 7, { a: 'rv3-a' })
    await card(w, 'a').get('[data-test="review-title-select"]').setValue(true)
    await approve(); await flushPromises()
    expect(api.approveTools).toHaveBeenLastCalledWith('notes', ['a'], 7, { a: 'rv3-a' }, ['a'])
  })

  it('Approve update carries the ticked titles of the changed tools only', async () => {
    const w = await open([titled('a', { approval_status: 'changed' }), titled('b', { approval_status: 'changed' }), titled('c', { approval_status: 'pending' })])
    for (const n of ['a', 'c']) await card(w, n).get('[data-test="review-title-select"]').setValue(true)
    await w.get('[data-test="review-approve-update"]').trigger('click'); await flushPromises()
    expect(api.approveTools).toHaveBeenCalledWith('notes', ['a', 'b'], 7, { a: 'rv3-a', b: 'rv3-b' }, ['a'])
  })

  it('a server approval sends the ticked titles of allowed tools, and the force retry repeats them', async () => {
    const q = { title_approvable: false, title_approvable_with_server: true, approval_status: 'pending' }
    const w = await open([titled('a', q), titled('b', q), titled('c', { ...q, approval_status: 'changed', title_approvable_with_server: false })], { quarantined: true })
    await w.get('[data-test="review-titles-select-page"]').trigger('click')
    expect(card(w, 'c').find('[data-test="review-title-select"]').exists()).toBe(false)
    await w.get('[data-test="review-allow-b"]').setValue(false)
    ;(api.securityApprove as any).mockResolvedValueOnce({ success: false, error: 'dangerous findings' })
    const hashes = { a: 'rv3-a', b: 'rv3-b', c: 'rv3-c' }
    w.findAll('dialog').forEach((d: any) => { d.element.showModal = vi.fn(); d.element.close = vi.fn() })
    await w.get('[data-test="review-approve-server"]').trigger('click'); await flushPromises()
    expect(api.securityApprove).toHaveBeenLastCalledWith('notes', false, ['b'], 7, hashes, undefined, ['a'])
    await w.findAll('button').find((b: any) => b.text() === 'Force approve server')!.trigger('click'); await flushPromises()
    expect(api.securityApprove).toHaveBeenLastCalledWith('notes', true, ['b'], 7, hashes, undefined, ['a'])
  })

  it('drops the tick when the reviewed title changed, and keeps it otherwise', async () => {
    const pending = { approval_status: 'pending' as const }
    const w = await open([titled('a', pending), titled('b', pending)])
    for (const n of ['a', 'b']) await card(w, n).get('[data-test="review-title-select"]').setValue(true)
    ;(api.getServerReview as any).mockResolvedValue(review([titled('a', { ...pending, pending_title: 'Other', current_hash: 'rv3-a2' }), titled('b', pending)]))
    window.dispatchEvent(new CustomEvent('mcpproxy:review-changed', { detail: { payload: { server: 'notes' } } })); await flushPromises()
    expect((card(w, 'a').get('[data-test="review-title-select"]').element as HTMLInputElement).checked).toBe(false)
    expect((card(w, 'b').get('[data-test="review-title-select"]').element as HTMLInputElement).checked).toBe(true)
  })

  it('does not approve a ticked title that a filter hides, and says so', async () => {
    const w = await open([titled('a', { approval_status: 'changed' }), titled('b', { approval_status: 'changed', tier: 'write' })])
    for (const n of ['a', 'b']) await card(w, n).get('[data-test="review-title-select"]').setValue(true)
    await w.get('[data-test="review-filter-tier"]').setValue('write')
    expect(w.get('[data-test="review-titles-banner"]').text()).toContain('1 ticked title is not on screen')
    await w.get('[data-test="review-approve-update"]').trigger('click'); await flushPromises()
    expect(api.approveTools).toHaveBeenCalledWith('notes', ['a', 'b'], 7, { a: 'rv3-a', b: 'rv3-b' }, ['b'])
  })

  it('a tick does not survive a same-name replacement, and does not return when a title is reverted', async () => {
    const pending = { approval_status: 'pending' as const }
    const reload = async (tools: ReviewTool[], server = {}) => { (api.getServerReview as any).mockResolvedValue(review(tools, server)); window.dispatchEvent(new CustomEvent('mcpproxy:review-changed', { detail: { payload: { server: 'notes' } } })); await flushPromises() }
    const w = await open([titled('a', pending)])
    const box = () => card(w, 'a').get('[data-test="review-title-select"]')
    const checked = () => (box().element as HTMLInputElement).checked
    await box().setValue(true)
    await reload([titled('a', pending)], { incarnation: 8 })
    expect(checked()).toBe(false)
    await box().setValue(true)
    await reload([titled('a', { ...pending, pending_title: 'Other', current_hash: 'x' })], { incarnation: 8 })
    await reload([titled('a', pending)], { incarnation: 8 })
    expect(checked()).toBe(false)
  })

  it('a title-only review says so, lists those tools first and can filter on them', async () => {
    const w = await open([tool('a'), titled('b')])
    expect(w.get('[data-test="review-titles-banner"]').text()).toContain('1 tool title')
    expect(w.findAll('article').map((a: any) => a.attributes('data-test'))).toEqual(['review-tool-b', 'review-tool-a'])
    await w.get('[data-test="review-filter-state"]').setValue('title')
    expect(w.findAll('article')).toHaveLength(1)
  })

  it('approves every title on the page with one click', async () => {
    const w = await open([titled('a'), titled('b'), titled('c', { title_approvable: false })])
    await w.get('[data-test="review-titles-approve-page"]').trigger('click'); await flushPromises()
    expect(api.approveTools).toHaveBeenCalledWith('notes', ['a', 'b'], 7, { a: 'rv3-a', b: 'rv3-b' }, ['a', 'b'])
  })
})

describe('review queue row', () => {
  it('names waiting titles', () => {
    expect(reviewQueueRowSubtitle({ server: 's', kind: 'tool_review', quarantined: false, titles_pending: 2 })).toBe('2 tool titles awaiting review')
    expect(reviewQueueRowSubtitle({ server: 's', kind: 'tool_review', quarantined: false, pending: 1, titles_pending: 1 })).toBe('1 new · 0 changed · 1 tool title awaiting review')
  })
})
