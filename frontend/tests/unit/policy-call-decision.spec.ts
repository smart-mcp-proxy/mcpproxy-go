import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import CallPolicy from '@/components/policy/CallPolicy.vue'
import SessionTimeline from '@/components/activity/SessionTimeline.vue'
import api from '@/services/api'
import { setAvailableFeatures } from '@/composables/useScopeQuery'
import { callPolicyChip, callPolicyRef, tierAdmissionText } from '@/utils/policyActivity'
import { groupActivityRuns } from '@/utils/activity'
import { WS_FAILED, timelinePage } from './fixtures/workSessions124'

// Spec 149 FR-045a / Spec 124 FR-062a: the call detail and the session timeline
// say which policy rule allowed or refused a call.

const door = vi.hoisted(() => ({ page: null as any }))
vi.mock('@/services/api', async () => {
  const actual = await vi.importActual<typeof import('@/services/api')>('@/services/api')
  return {
    ApiError: actual.ApiError,
    default: {
      getPolicyRule: vi.fn(),
      getWorkSessionTimeline: vi.fn(() => Promise.resolve(door.page)),
    },
  }
})

const allowed = { profile: 'dev', rule_id: 'read-issues', effect: 'allow', step: 'admission', reason: 'allowed_by_rule', revision: 4, tier: 'read', max_tier: 'write', door: 'call_tool' }
const approved = { ...allowed, rule_id: 'merge-needs-a-human', effect: 'ask', step: 'ask', reason: 'approved' }
const byTier = { profile: 'dev', step: 'admission', reason: 'within_max_tier', revision: 4, tier: 'read', max_tier: 'write', door: 'call_tool' }
const refused = { profile: 'dev', rule_id: 'no-deletes', effect: 'deny', step: 'policy', reason: 'denied_by_rule', revision: 4, args_complete: true }
const call = (extra: Record<string, unknown> = {}) => ({ id: 'a1', type: 'tool_call', status: 'success', timestamp: '2026-12-22T10:00:00Z', server_name: 'github', tool_name: 'list_issues', profile: 'dev', ...extra }) as any
const refusal = (status = 'blocked', rule: Record<string, unknown> = refused) => call({ type: 'policy_decision', status, policy_rule: rule })

function router() {
  const stub = { template: '<div />' }
  return createRouter({ history: createMemoryHistory(), routes: [
    { path: '/activity', name: 'activity', component: stub },
    { path: '/clients', name: 'clients', component: stub },
    { path: '/tokens', name: 'tokens', component: stub },
    { path: '/profiles', name: 'profiles', component: stub },
    { path: '/profiles/:name', name: 'profile-editor', component: stub },
  ] })
}

beforeEach(() => {
  setActivePinia(createPinia())
  vi.clearAllMocks()
  setAvailableFeatures([])
  vi.mocked(api.getPolicyRule).mockResolvedValue({ rule: { id: 'read-issues', effect: 'allow' }, yaml: '- id: read-issues\n', lines: { start: 9, end: 9 }, revision: 4, current: true } as any)
})
afterEach(() => { document.body.innerHTML = '' })

describe('callPolicyChip', () => {
  it('names the rule that allowed, approved or refused the call', () => {
    expect(callPolicyChip(call({ policy_admission: allowed }))).toMatchObject({ text: 'allowed by read-issues', tone: 'off' })
    expect(callPolicyChip(call({ policy_admission: approved }))).toMatchObject({ text: 'approved, asked by merge-needs-a-human', tone: 'off' })
    expect(callPolicyChip(refusal())).toMatchObject({ text: 'refused by no-deletes', tone: 'review' })
    expect(callPolicyChip(refusal('approval_requested'))).toMatchObject({ text: 'approval asked by no-deletes', tone: 'off' })
    expect(callPolicyChip(refusal('approved'))).toMatchObject({ text: 'approved, asked by no-deletes', tone: 'off' })
  })
  it('says the tier decided when no rule did', () => {
    expect(callPolicyChip(call({ policy_admission: byTier }))).toMatchObject({ text: 'allowed by tier: read', tone: 'off' })
    expect(callPolicyChip(call({ policy_admission: { ...byTier, tier: undefined } }))).toMatchObject({ text: 'allowed by tier' })
  })
  it('a row without a decision has no chip', () => {
    expect(callPolicyChip(call())).toBeNull()
    expect(callPolicyChip(undefined)).toBeNull()
    expect(callPolicyChip(call({ status: 'blocked', block_reason: 'blocked_by_policy' }))).toBeNull()
  })
})

describe('callPolicyRef and tierAdmissionText', () => {
  it('gives the rule reference of either kind of row', () => {
    expect(callPolicyRef(call({ policy_admission: allowed }))).toMatchObject({ profile: 'dev', rule_id: 'read-issues', revision: 4, reason: 'allowed_by_rule' })
    expect(callPolicyRef(refusal())).toMatchObject({ rule_id: 'no-deletes' })
    expect(callPolicyRef(call({ policy_admission: byTier }))).toBeNull()
  })
  it('explains the tier, with and without a cap', () => {
    expect(tierAdmissionText(byTier)).toBe('No allow rule decided this call. The tool is read tier, and the profile allows up to write.')
    expect(tierAdmissionText({ ...byTier, max_tier: undefined })).toBe('No allow rule decided this call. The tool is read tier, and the profile sets no tier limit.')
  })
})

describe('repeat folding', () => {
  it('calls let through by different rules are not one repeated row; the same rule is', () => {
    const rows = [call({ id: '1', policy_admission: allowed }), call({ id: '2', policy_admission: { ...allowed, rule_id: 'other' } }), call({ id: '3', policy_admission: { ...allowed, rule_id: 'other', revision: 5 } }), call({ id: '4', policy_admission: byTier })]
    expect(groupActivityRuns(rows, true).map(r => r.count)).toEqual([1, 2, 1])
  })
})

describe('CallPolicy', () => {
  async function mountPolicy(activity: any) {
    const r = router()
    await r.push('/activity')
    const w = mount(CallPolicy, { props: { activity }, global: { plugins: [r] }, attachTo: document.body })
    await flushPromises()
    return w
  }
  it('an allowed call shows its rule, revision, source and link, and no fix', async () => {
    const w = await mountPolicy(call({ policy_admission: allowed }))
    expect(w.get('[data-test="rule-ref-reason"]').text()).toBe('An allow rule matched the call, so it was allowed.')
    expect(w.get('[data-test="rule-ref-id"]').text()).toBe('read-issues')
    expect(w.get('[data-test="rule-ref-revision"]').text()).toContain('4')
    expect(w.text()).toContain('- id: read-issues')
    expect(w.get('[data-test="rule-ref-link"]').attributes('href')).toBe('/profiles/dev?rule=read-issues&revision=4')
    expect(w.find('[data-test="rule-ref-fix"]').exists()).toBe(false)
  })
  it('a call the tier let through says so, links to the profile and reads no rule', async () => {
    const w = await mountPolicy(call({ policy_admission: byTier }))
    expect(w.get('[data-test="call-policy-tier"]').text()).toContain('No allow rule decided this call.')
    expect(w.get('[data-test="call-policy-revision"]').text()).toBe('Policy revision 4')
    expect(w.get('[data-test="call-policy-profile"]').attributes('href')).toBe('/profiles/dev')
    expect(api.getPolicyRule).not.toHaveBeenCalled()
  })
  it('a call without a decision says why there may be none, and names no rule', async () => {
    expect((await mountPolicy(call())).get('[data-test="call-policy-none"]').text()).toContain('No policy decision is recorded')
    expect((await mountPolicy(call({ profile: undefined }))).get('[data-test="call-policy-none"]').text()).toContain('No profile is recorded')
  })
})

describe('Session timeline: the policy decision of a call', () => {
  async function mountTimeline() {
    const page = timelinePage() as any
    page.rows[1].activity.policy_admission = allowed
    page.rows[5].activity.policy_rule = refused
    door.page = page
    const r = router()
    await r.push(`/activity?view=sessions&ws=${WS_FAILED.id}&at=failure:2`)
    await r.isReady()
    const w = mount(SessionTimeline, { global: { plugins: [r] }, attachTo: document.body })
    await flushPromises()
    return w
  }
  const row = (w: any, i: number) => w.get(`[data-test="timeline-row"][data-index="${i}"]`)

  it('has one chip on a row with a decision, coloured only for the refusal', async () => {
    const w = await mountTimeline()
    expect(row(w, 11).get('[data-test="timeline-policy"]').text()).toBe('allowed by read-issues')
    expect(row(w, 11).get('[data-test="timeline-policy"]').attributes('data-tone')).toBe('off')
    expect(row(w, 15).get('[data-test="timeline-policy"]').text()).toBe('refused by no-deletes')
    expect(row(w, 15).get('[data-test="timeline-policy"]').attributes('data-tone')).toBe('review')
    expect(row(w, 12).find('[data-test="timeline-policy"]').exists()).toBe(false)
    expect(api.getPolicyRule).not.toHaveBeenCalled()
  })
  it('shows the full rule in the details, read only when the row is opened', async () => {
    const w = await mountTimeline()
    await w.get('[data-test="timeline-expand-11"]').trigger('click')
    await flushPromises()
    const detail = w.get('[data-test="timeline-policy-detail-11"]')
    expect(detail.get('[data-test="rule-ref-link"]').attributes('href')).toBe('/profiles/dev?rule=read-issues&revision=4')
    expect(api.getPolicyRule).toHaveBeenCalledTimes(1)
    await w.get('[data-test="timeline-expand-15"]').trigger('click')
    await flushPromises()
    expect(w.get('[data-test="timeline-policy-detail-15"]').text()).toContain('no-deletes')
    await w.get('[data-test="timeline-expand-12"]').trigger('click')
    await flushPromises()
    expect(w.find('[data-test="timeline-policy-detail-12"]').exists()).toBe(false)
  })
})
