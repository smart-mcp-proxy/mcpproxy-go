import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import RevisionHistory from '@/components/policy/RevisionHistory.vue'
import ProposalsPanel from '@/components/policy/ProposalsPanel.vue'
import api from '@/services/api'
import type { PolicyDocument } from '@/types/policy'

// Spec 149 T121, review round 1 (#2274): a rollback and an approval carry the
// revision the administrator reviewed, not whatever the head became since.

vi.mock('@/services/api', () => ({
  default: {
    listPolicyRevisions: vi.fn(),
    getPolicyRevision: vi.fn(),
    getPolicyRevisionDiff: vi.fn(),
    getPolicy: vi.fn(),
    diffPolicy: vi.fn(),
    rollbackPolicy: vi.fn(),
    listPolicyProposals: vi.fn(),
    getPolicyProposal: vi.fn(),
    approvePolicyProposal: vi.fn(),
  },
}))

const DOC: PolicyDocument = { version: 'mcpproxy.policy/v1', profiles: { a: { servers: ['x'] } } }
const OLD: PolicyDocument = { version: 'mcpproxy.policy/v1', profiles: { a: { servers: ['x', 'y'] } } }

describe('rollback and approval bases', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    ;(api.listPolicyRevisions as any).mockResolvedValue({ revisions: [{ id: 7, source: 'rest', created: '2026-12-16T00:00:00Z' }, { id: 6, source: 'rest', created: '2026-12-15T00:00:00Z' }] })
    ;(api.getPolicyRevision as any).mockResolvedValue({ revision: { id: 6 }, document: OLD })
    ;(api.diffPolicy as any).mockResolvedValue({ base_revision: 7, valid: true, errors: [], warnings: [], label: 'widening', changes: [{ op: 'change', kind: 'profile_field', profile: 'a', field: 'servers', path: '/profiles/a/servers' }] })
    ;(api.rollbackPolicy as any).mockRejectedValue(Object.assign(new Error('changed'), { status: 409, code: 'revision_conflict', current_revision: 8 }))
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('a rollback confirmed after the head moved sends the revision its diff was made against', async () => {
    const w = mount(RevisionHistory, { props: { head: 7, headDocument: DOC }, attachTo: document.body })
    await flushPromises()
    await w.get('[data-test="policy-revision-rollback-6"]').trigger('click')
    await flushPromises()
    await w.setProps({ head: 8 })
    await flushPromises()
    ;(document.querySelector('[data-test="policy-diff-confirm"]') as HTMLButtonElement).click()
    await flushPromises()
    expect(api.rollbackPolicy).toHaveBeenCalledWith(6, 7)
  })

  it('approve sends the base of the proposal as reviewed', async () => {
    const p = { id: 'pp-1', state: 'pending', base: 7, door: 'rest', summary: {}, created: '2026-12-16T00:00:00Z', ops: [] }
    ;(api.listPolicyProposals as any).mockResolvedValue({ proposals: [p] })
    ;(api.getPolicyProposal as any).mockResolvedValue(p)
    ;(api.approvePolicyProposal as any).mockResolvedValue({ status: 200, revision: { id: 8 } })
    const w = mount(ProposalsPanel, { props: { head: 9 }, attachTo: document.body })
    await flushPromises()
    await w.get('[data-test="policy-proposal-review-pp-1"]').trigger('click')
    await flushPromises()
    await w.get('[data-test="policy-proposal-approve-pp-1"]').trigger('click')
    await flushPromises()
    expect(api.approvePolicyProposal).toHaveBeenCalledWith('pp-1', 7)
  })
})

// Spec 149 T124 / FR-046: a policy_change row links to /profiles?revision=N
// (the diff of its new revision) or /profiles?proposal=<id> (its review).
describe('opened from an activity link', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    ;(api.listPolicyRevisions as any).mockResolvedValue({ revisions: [{ id: 7, source: 'rest', time: '2026-12-16T00:00:00Z', actor: { kind: 'admin' } }, { id: 6, source: 'rest', time: '2026-12-15T00:00:00Z', actor: { kind: 'admin' } }] })
    ;(api.getPolicyRevisionDiff as any).mockResolvedValue({ revision: 6, base: 5, base_kept: true, changes: [{ op: 'add', kind: 'rule', path: '/profiles/a/rules/0' }] })
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('opens the diff of the linked revision', async () => {
    const w = mount(RevisionHistory, { props: { head: 7, headDocument: DOC, openRevision: 6 }, attachTo: document.body })
    await flushPromises()
    expect(api.getPolicyRevisionDiff).toHaveBeenCalledWith(6)
    expect(w.find('[data-test="policy-revision-diff-body-6"]').exists()).toBe(true)
  })

  it('says when the linked revision is no longer kept', async () => {
    const w = mount(RevisionHistory, { props: { head: 7, headDocument: DOC, openRevision: 2 }, attachTo: document.body })
    await flushPromises()
    expect(w.get('[data-test="policy-revision-link-missing"]').text()).toContain('2')
  })

  it('opens the linked revision after Refresh recovers from a failed first load', async () => {
    ;(api.listPolicyRevisions as any).mockRejectedValueOnce(new Error('down'))
    const w = mount(RevisionHistory, { props: { head: 7, headDocument: DOC, openRevision: 6 }, attachTo: document.body })
    await flushPromises()
    expect(api.getPolicyRevisionDiff).not.toHaveBeenCalled()
    await w.get('[data-test="policy-history-refresh"]').trigger('click')
    await flushPromises()
    expect(w.find('[data-test="policy-revision-diff-body-6"]').exists()).toBe(true)
  })

  it('opens the linked proposal, closed ones included', async () => {
    const p = { id: 'pp-2', state: 'approved', base: 7, door: 'mcp', summary: {}, created: '2026-12-16T00:00:00Z', ops: [] }
    ;(api.listPolicyProposals as any).mockResolvedValue({ proposals: [p] })
    ;(api.getPolicyProposal as any).mockResolvedValue(p)
    const w = mount(ProposalsPanel, { props: { head: 9, openProposal: 'pp-2' }, attachTo: document.body })
    await flushPromises()
    expect(w.find('[data-test="policy-proposal-body-pp-2"]').exists()).toBe(true)
  })

  it('says when the linked proposal is not listed', async () => {
    ;(api.listPolicyProposals as any).mockResolvedValue({ proposals: [] })
    const w = mount(ProposalsPanel, { props: { head: 9, openProposal: 'pp-x' }, attachTo: document.body })
    await flushPromises()
    expect(w.get('[data-test="policy-proposal-link-missing"]').text()).toContain('pp-x')
  })
})
