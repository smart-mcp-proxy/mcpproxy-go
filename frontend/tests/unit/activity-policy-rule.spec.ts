import { describe, it, expect, beforeEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createRouter, createWebHistory } from 'vue-router'

// Spec 149 T123 / T124 (FR-045, FR-046): the Activity detail drawer names the
// rule that refused a call, links to it and offers Fix this; a scoped reader's
// row without the rule reference shows none of that. A policy_change row shows
// its outcome and links to the revision diff or the proposal.

const RULE_ROW = {
  id: 'act_rule',
  type: 'policy_decision',
  status: 'blocked',
  timestamp: '2026-12-16T10:00:00Z',
  server_name: 'github',
  tool_name: 'create_issue',
  block_reason: 'policy_require',
  policy_rule: { profile: 'dev', rule_id: 'issues-in-one-repo', effect: 'require', step: 'policy', reason: 'requirement_failed', revision: 4, arg_path: 'repo', matcher_kind: 'one_of', args_complete: true, door: 'call_tool' },
}
const HIDDEN_ROW = {
  id: 'act_hidden',
  type: 'policy_decision',
  status: 'blocked',
  timestamp: '2026-12-16T10:01:00Z',
  server_name: 'github',
  tool_name: 'delete_repo',
  block_reason: 'blocked_by_policy',
  metadata: { reason: 'blocked_by_policy' },
}
const CHANGE_APPLIED = {
  id: 'act_chg1',
  type: 'policy_change',
  status: 'success',
  timestamp: '2026-12-16T10:02:00Z',
  policy_change: { door: 'ui', outcome: 'applied', actor_kind: 'admin', base: 4, revision: 5, label: 'widening', summary: { rules_changed: ['dev/issues-in-one-repo'] } },
}
const CHANGE_PROPOSED = {
  id: 'act_chg2',
  type: 'policy_change',
  status: 'success',
  timestamp: '2026-12-16T10:03:00Z',
  policy_change: { door: 'mcp', outcome: 'proposed', actor_kind: 'token', actor_name: 'bot', base: 5, label: 'widening', proposal_id: 'pp-7' },
}
const CHANGE_REJECTED = {
  id: 'act_chg3',
  type: 'policy_change',
  status: 'error',
  timestamp: '2026-12-16T10:04:00Z',
  policy_change: { door: 'rest', outcome: 'rejected', base: 5, error: 'policy_invalid: /profiles/dev/rules/0/when: undeclared reference' },
}
// Spec 149 FR-050: the rows an ask rule writes when it asks and when a person
// approves. Neither is a refusal, so neither offers Fix this.
const ASK_ROW = {
  id: 'act_ask',
  type: 'policy_decision',
  status: 'approval_requested',
  timestamp: '2026-12-16T10:05:00Z',
  server_name: 'github',
  tool_name: 'merge_pull_request',
  policy_rule: { profile: 'dev', rule_id: 'merge-needs-a-human', effect: 'ask', step: 'ask', reason: 'approval_requested', revision: 4, args_complete: false, door: 'call_tool' },
}
const APPROVED_ROW = { ...ASK_ROW, id: 'act_ok', status: 'approved', tool_name: 'close_issue', timestamp: '2026-12-16T10:06:00Z', policy_rule: { ...ASK_ROW.policy_rule, reason: 'approved' } }
// Spec 149 FR-045a: a call the policy let through.
const ALLOWED_ROW = {
  id: 'act_allowed',
  type: 'tool_call',
  status: 'success',
  timestamp: '2026-12-16T10:07:00Z',
  server_name: 'github',
  tool_name: 'list_issues',
  profile: 'dev',
  policy_admission: { profile: 'dev', rule_id: 'read-issues', effect: 'allow', step: 'admission', reason: 'allowed_by_rule', revision: 4, tier: 'read', max_tier: 'write' },
}
const ALL = [ALLOWED_ROW, RULE_ROW, HIDDEN_ROW, CHANGE_APPLIED, CHANGE_PROPOSED, CHANGE_REJECTED, ASK_ROW, APPROVED_ROW]

vi.mock('@/services/api', () => {
  const ok = (data: unknown) => Promise.resolve({ success: true, data })
  return {
    default: {
      getActivities: vi.fn(() => ok({ activities: ALL, total: ALL.length, limit: 200, offset: 0 })),
      getActivitySummary: vi.fn(() => ok({ period: '24h', total_count: 5, success_count: 2, error_count: 1, blocked_count: 2, rejected_count: 0 })),
      getSessions: vi.fn(() => ok({ sessions: [] })),
      getActivityExportUrl: vi.fn(() => 'http://localhost/api/v1/activity/export?format=json'),
      getPolicyRule: vi.fn(() => Promise.resolve({ rule: { id: 'issues-in-one-repo', effect: 'require' }, yaml: '- id: issues-in-one-repo\n', lines: { start: 9, end: 9 }, revision: 4, current: false })),
      suggestPolicy: vi.fn(() => Promise.resolve({ decision_id: 'act_rule', base: 4, candidates: [] })),
    },
  }
})

async function mountActivity() {
  const Activity = (await import('@/views/Activity.vue')).default
  const router = createRouter({
    history: createWebHistory(),
    routes: [
      { path: '/activity', component: Activity },
      { path: '/servers/:serverName', component: { template: '<div/>' } },
      { path: '/profiles', name: 'profiles', component: { template: '<div/>' } },
      { path: '/profiles/:name', name: 'profile-editor', component: { template: '<div/>' } },
    ],
  })
  await router.push('/activity?view=all')
  await router.isReady()
  const wrapper = mount(Activity, { global: { plugins: [createPinia(), router] }, attachTo: document.body })
  await flushPromises()
  await flushPromises()
  return wrapper
}

async function open(wrapper: any, text: string) {
  const row = wrapper.findAll('[data-test="activity-row"]').find((r: any) => r.text().includes(text))
  expect(row, `row ${text}`).toBeTruthy()
  await row.trigger('click')
  await flushPromises()
}

describe('Activity: policy rule refusals and policy changes (Spec 149 US7)', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
  })

  it('a row refused by a rule shows the rule reference, its link and Fix this', async () => {
    const w = await mountActivity()
    await open(w, 'create_issue')
    const ref = w.get('[data-test="rule-ref"]')
    expect(ref.get('[data-test="rule-ref-id"]').text()).toBe('issues-in-one-repo')
    expect(ref.get('[data-test="rule-ref-link"]').attributes('href')).toBe('/profiles/dev?rule=issues-in-one-repo&revision=4')
    expect(ref.find('[data-test="rule-ref-differs"]').exists()).toBe(true)
    expect(ref.find('[data-test="rule-ref-fix"]').exists()).toBe(true)
    w.unmount()
  })

  it('an allowed call shows the rule that let it through, its link and no Fix this', async () => {
    const w = await mountActivity()
    await open(w, 'list_issues')
    const section = w.get('[data-test="activity-call-policy"]')
    expect(section.get('[data-test="rule-ref-id"]').text()).toBe('read-issues')
    expect(section.get('[data-test="rule-ref-link"]').attributes('href')).toBe('/profiles/dev?rule=read-issues&revision=4')
    expect(w.find('[data-test="rule-ref-fix"]').exists()).toBe(false)
    expect(w.find('[data-test="activity-policy-decision"]').exists()).toBe(false)
    w.unmount()
  })

  it('Escape inside the Fix dialog does not close the drawer', async () => {
    const w = await mountActivity()
    await open(w, 'create_issue')
    await w.get('[data-test="rule-ref-fix"]').trigger('click')
    await flushPromises()
    expect(document.querySelector('dialog[open]')).not.toBeNull()
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    await flushPromises()
    expect(w.find('[data-test="rule-ref"]').exists()).toBe(true)
    w.unmount()
  })

  it('an approval request names its ask rule, says what happened and offers no fix', async () => {
    const w = await mountActivity()
    await open(w, 'merge_pull_request')
    const ref = w.get('[data-test="rule-ref"]')
    expect(ref.get('[data-test="rule-ref-id"]').text()).toBe('merge-needs-a-human')
    expect(ref.find('[data-test="rule-ref-fix"]').exists()).toBe(false)
    expect(w.get('[data-test="activity-policy-decision"]').text()).toBe('Approval requested')
    w.unmount()
  })

  it('an approved row says a person approved it and offers no fix', async () => {
    const w = await mountActivity()
    await open(w, 'close_issue')
    expect(w.get('[data-test="activity-policy-decision"]').text()).toBe('Approved by a person')
    expect(w.find('[data-test="rule-ref-fix"]').exists()).toBe(false)
    w.unmount()
  })

  it('a row the reader may not see the rule of names no rule and offers no fix', async () => {
    const w = await mountActivity()
    await open(w, 'delete_repo')
    expect(w.find('[data-test="rule-ref"]').exists()).toBe(false)
    expect(w.find('[data-test="rule-ref-fix"]').exists()).toBe(false)
    expect(w.text()).toContain('blocked_by_policy')
    w.unmount()
  })

  it('an applied policy_change links to its revision diff', async () => {
    const w = await mountActivity()
    await open(w, 'Applied')
    const d = w.get('[data-test="activity-policy-change"]')
    expect(d.text()).toContain('revision 5')
    expect(d.get('[data-test="activity-policy-change-revision-link"]').attributes('href')).toBe('/profiles?revision=5')
    expect(d.find('[data-test="activity-policy-change-proposal-link"]').exists()).toBe(false)
    w.unmount()
  })

  it('a proposal links to the proposal review', async () => {
    const w = await mountActivity()
    await open(w, 'Stored as a proposal')
    const d = w.get('[data-test="activity-policy-change"]')
    expect(d.get('[data-test="activity-policy-change-proposal-link"]').attributes('href')).toBe('/profiles?proposal=pp-7')
    w.unmount()
  })

  it('a rejected write shows the error and no diff link', async () => {
    const w = await mountActivity()
    await open(w, 'Refused')
    const d = w.get('[data-test="activity-policy-change"]')
    expect(d.get('[data-test="activity-policy-change-error"]').text()).toContain('undeclared reference')
    expect(d.find('[data-test="activity-policy-change-revision-link"]').exists()).toBe(false)
    expect(d.find('[data-test="activity-policy-change-proposal-link"]').exists()).toBe(false)
    w.unmount()
  })
})
