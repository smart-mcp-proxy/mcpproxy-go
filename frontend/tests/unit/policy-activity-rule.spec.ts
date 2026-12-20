import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'
import RuleReference from '@/components/policy/RuleReference.vue'
import FixFromRefusalDialog from '@/components/policy/FixFromRefusalDialog.vue'
import api, { ApiError } from '@/services/api'
import { policyChangeLinks, refusalReasonText, ruleLinkFor } from '@/utils/policyActivity'
import type { ActivityPolicyRule } from '@/types/api'

// Spec 149 T115 (US7, FR-045 / FR-046): a refused call names its rule, links
// to it, says when the policy has moved on, and offers a checked fix.

vi.mock('@/services/api', async () => {
  const actual = await vi.importActual<typeof import('@/services/api')>('@/services/api')
  return {
    ApiError: actual.ApiError,
    default: {
      getPolicyRule: vi.fn(),
      suggestPolicy: vi.fn(),
      diffPolicy: vi.fn(),
      patchPolicyRules: vi.fn(),
    },
  }
})

const REF: ActivityPolicyRule = {
  profile: 'dev',
  rule_id: 'issues-in-one-repo',
  effect: 'require',
  step: 'policy',
  reason: 'requirement_failed',
  revision: 4,
  arg_path: 'repo',
  matcher_kind: 'one_of',
  args_complete: true,
  door: 'call_tool',
}

const RULE_YAML = '      - id: issues-in-one-repo\n        effect: require\n        args:\n          repo:\n            one_of: [acme/web]\n'

function router() {
  return createRouter({ history: createMemoryHistory(), routes: [
    { path: '/', component: { template: '<div />' } },
    { path: '/profiles', name: 'profiles', component: { template: '<div />' } },
    { path: '/profiles/:name', name: 'profile-editor', component: { template: '<div />' } },
  ] })
}

async function mountRef(props: Record<string, unknown> = {}) {
  const r = router()
  await r.push('/')
  const w = mount(RuleReference, { props: { refusal: REF, decisionId: 'act_1', ...props }, global: { plugins: [r] }, attachTo: document.body })
  await flushPromises()
  return w
}

describe('policy activity helpers', () => {
  it('words every refusal reason', () => {
    expect(refusalReasonText('requirement_failed')).toMatch(/requirement/i)
    expect(refusalReasonText('denied_by_rule')).toMatch(/denied/i)
    expect(refusalReasonText('allow_conditions_failed')).toMatch(/allow/i)
    expect(refusalReasonText('rate_limited')).toMatch(/limit/i)
    expect(refusalReasonText('something_new')).toBe('something_new')
  })

  it('links a rule to the profile editor at that rule and revision', () => {
    expect(ruleLinkFor(REF)).toEqual({ name: 'profile-editor', params: { name: 'dev' }, query: { rule: 'issues-in-one-repo', revision: '4' } })
  })

  it('links an applied change to its revision diff, a proposal to its review, a rejected write to nothing', () => {
    expect(policyChangeLinks({ door: 'rest', outcome: 'applied', revision: 9 })).toEqual({ revision: { name: 'profiles', query: { revision: '9' } } })
    expect(policyChangeLinks({ door: 'mcp', outcome: 'proposed', proposal_id: 'pp-1' })).toEqual({ proposal: { name: 'profiles', query: { proposal: 'pp-1' } } })
    expect(policyChangeLinks({ door: 'rest', outcome: 'rejected', error: 'policy_invalid' })).toEqual({})
  })
})

describe('RuleReference', () => {
  beforeEach(() => { vi.clearAllMocks() })
  afterEach(() => { document.body.innerHTML = '' })

  it('shows the reason, rule id, revision, source and a link to the rule', async () => {
    ;(api.getPolicyRule as any).mockResolvedValue({ rule: { id: 'issues-in-one-repo', effect: 'require' }, yaml: RULE_YAML, lines: { start: 12, end: 16 }, revision: 4, current: true })
    const w = await mountRef()
    expect(api.getPolicyRule).toHaveBeenCalledWith('dev', 'issues-in-one-repo', { revision: 4 })
    expect(w.get('[data-test="rule-ref-reason"]').text()).toMatch(/requirement/i)
    expect(w.get('[data-test="rule-ref-id"]').text()).toBe('issues-in-one-repo')
    expect(w.get('[data-test="rule-ref-revision"]').text()).toContain('4')
    expect(w.get('[data-test="rule-ref-argument"]').text()).toContain('repo')
    expect(w.get('[data-test="rule-ref-source"]').text()).toContain('one_of: [acme/web]')
    expect(w.get('[data-test="rule-ref-source"]').text()).toContain('12')
    expect(w.get('[data-test="rule-ref-link"]').attributes('href')).toBe('/profiles/dev?rule=issues-in-one-repo&revision=4')
    expect(w.find('[data-test="rule-ref-differs"]').exists()).toBe(false)
  })

  it('says the current policy differs when the rule changed since', async () => {
    ;(api.getPolicyRule as any).mockResolvedValue({ rule: { id: 'issues-in-one-repo', effect: 'require' }, yaml: RULE_YAML, lines: { start: 12, end: 16 }, revision: 4, current: false })
    const w = await mountRef()
    expect(w.get('[data-test="rule-ref-differs"]').text()).toMatch(/current policy differs/i)
    // The rule as it was is still shown.
    expect(w.get('[data-test="rule-ref-source"]').text()).toContain('one_of: [acme/web]')
  })

  it('says the revision is no longer stored', async () => {
    ;(api.getPolicyRule as any).mockRejectedValue(new ApiError(404, { error: 'revision 4 is no longer kept', code: 'revision_not_kept' }, 'x'))
    const w = await mountRef()
    expect(w.get('[data-test="rule-ref-not-kept"]').text()).toMatch(/no longer stored/i)
    expect(w.find('[data-test="rule-ref-source"]').exists()).toBe(false)
    // The id, revision and link stay.
    expect(w.get('[data-test="rule-ref-id"]').text()).toBe('issues-in-one-repo')
    expect(w.find('[data-test="rule-ref-link"]').exists()).toBe(true)
  })

  it('says the rule is gone when the revision no longer holds it', async () => {
    ;(api.getPolicyRule as any).mockRejectedValue(new ApiError(404, { error: 'rule not found' }, 'x'))
    const w = await mountRef()
    expect(w.get('[data-test="rule-ref-not-kept"]').text()).toMatch(/cannot be shown/i)
    // A 404 also answers a rule the reader may not see: the text does not claim it was absent.
    expect(w.get('[data-test="rule-ref-not-kept"]').text()).not.toMatch(/it is not in revision/i)
  })

  it('offers Fix this only when the caller may change the policy', async () => {
    ;(api.getPolicyRule as any).mockResolvedValue({ rule: { id: 'issues-in-one-repo', effect: 'require' }, yaml: RULE_YAML, lines: { start: 1, end: 5 }, revision: 4, current: true })
    expect((await mountRef({ canFix: false })).find('[data-test="rule-ref-fix"]').exists()).toBe(false)
    expect((await mountRef({ canFix: true })).find('[data-test="rule-ref-fix"]').exists()).toBe(true)
  })
})

const CANDIDATE = {
  ops: [{ op: 'replace', profile: 'dev', id: 'issues-in-one-repo', rule: { id: 'issues-in-one-repo', effect: 'require', args: { repo: { one_of: ['acme/web', 'acme/api'] } } } }],
  label: 'widening',
  description: 'add acme/api to the allowed values of repo',
}

describe('FixFromRefusalDialog', () => {
  beforeEach(() => { vi.clearAllMocks() })
  afterEach(() => { document.body.innerHTML = '' })

  async function mountFix() {
    const w = mount(FixFromRefusalDialog, { props: { open: true, decisionId: 'act_1' }, attachTo: document.body })
    await flushPromises()
    return w
  }
  const q = (sel: string) => document.querySelector<HTMLElement>(sel)

  it('with no candidate says why', async () => {
    ;(api.suggestPolicy as any).mockResolvedValue({ decision_id: 'act_1', base: 4, candidates: [], note: 'the stored arguments are not complete' })
    await mountFix()
    expect(api.suggestPolicy).toHaveBeenCalledWith('act_1')
    expect(q('[data-test="fix-none"]')?.textContent).toContain('the stored arguments are not complete')
    expect(q('[data-test="fix-candidate-0"]')).toBeNull()
  })

  it('says a refusal no longer has a fix when suggest answers not found', async () => {
    ;(api.suggestPolicy as any).mockRejectedValue(new ApiError(404, { error: 'decision not found' }, 'x'))
    await mountFix()
    expect(q('[data-test="fix-none"]')?.textContent).toMatch(/no fix/i)
  })

  it('lists several candidates with their label and description', async () => {
    const remove = { ops: [{ op: 'remove', profile: 'dev', id: 'issues-in-one-repo' }], label: 'widening', description: 'remove the rule issues-in-one-repo' }
    ;(api.suggestPolicy as any).mockResolvedValue({ decision_id: 'act_1', base: 4, candidates: [CANDIDATE, remove], note: 'one candidate needed a masked value and was left out' })
    await mountFix()
    expect(q('[data-test="fix-candidate-0"]')?.textContent).toContain('add acme/api')
    expect(q('[data-test="fix-candidate-1"]')?.textContent).toContain('remove the rule')
    expect(q('[data-test="fix-candidate-0"]')?.textContent).toMatch(/widen/i)
    expect(q('[data-test="fix-note"]')?.textContent).toContain('masked value')
  })

  it('opens the chosen candidate in the rule form, shows the diff, then saves with the base revision and decision id', async () => {
    ;(api.suggestPolicy as any).mockResolvedValue({ decision_id: 'act_1', base: 4, candidates: [CANDIDATE] })
    ;(api.diffPolicy as any).mockResolvedValue({ base_revision: 4, valid: true, errors: [], warnings: [], label: 'widening', changes: [{ op: 'change', kind: 'rule', profile: 'dev', rule_id: 'issues-in-one-repo', path: '/profiles/dev/rules/0' }] })
    ;(api.patchPolicyRules as any).mockResolvedValue({ status: 200, revision: { id: 5 }, label: 'widening' })
    await mountFix()
    q('[data-test="fix-choose-0"]')!.click()
    await flushPromises()
    // The rule form is filled in with the candidate's rule.
    expect((q('[data-test="fix-rule-0-id"]') as HTMLInputElement | null)?.value).toBe('issues-in-one-repo')
    expect(document.body.textContent).toContain('acme/api')
    q('[data-test="fix-review"]')!.click()
    await flushPromises()
    expect(api.diffPolicy).toHaveBeenCalledWith({ ops: CANDIDATE.ops })
    expect(q('[data-test="policy-diff-backup"]')).not.toBeNull()
    expect(api.patchPolicyRules).not.toHaveBeenCalled()
    q('[data-test="policy-diff-confirm"]')!.click()
    await flushPromises()
    expect(api.patchPolicyRules).toHaveBeenCalledWith(CANDIDATE.ops, 4, { decision_id: 'act_1' })
    expect(q('[data-test="fix-result"]')?.textContent).toMatch(/revision 5/)
  })

  it('a widening change that becomes a proposal says it waits for approval', async () => {
    ;(api.suggestPolicy as any).mockResolvedValue({ decision_id: 'act_1', base: 4, candidates: [CANDIDATE] })
    ;(api.diffPolicy as any).mockResolvedValue({ base_revision: 4, valid: true, errors: [], warnings: [], label: 'widening', changes: [{ op: 'change', kind: 'rule', path: '/profiles/dev/rules/0' }] })
    ;(api.patchPolicyRules as any).mockResolvedValue({ status: 202, proposal: { id: 'pp-9', state: 'pending', base: 4, door: 'ui', summary: {}, created: '' } })
    await mountFix()
    q('[data-test="fix-choose-0"]')!.click()
    await flushPromises()
    q('[data-test="fix-review"]')!.click()
    await flushPromises()
    q('[data-test="policy-diff-confirm"]')!.click()
    await flushPromises()
    expect(q('[data-test="fix-result"]')?.textContent).toMatch(/proposal pp-9/i)
  })
})

describe('FixFromRefusalDialog, review round 1', () => {
  beforeEach(() => { vi.clearAllMocks() })
  afterEach(() => { document.body.innerHTML = '' })
  const q = (sel: string) => document.querySelector<HTMLElement>(sel)
  async function mountWith(candidate: unknown) {
    ;(api.suggestPolicy as any).mockResolvedValue({ decision_id: 'act_1', base: 4, candidates: [candidate] })
    ;(api.diffPolicy as any).mockResolvedValue({ base_revision: 4, valid: true, errors: [], warnings: [], label: 'widening', changes: [{ op: 'add', kind: 'rule', path: '/x' }] })
    ;(api.patchPolicyRules as any).mockResolvedValue({ status: 200, revision: { id: 5 } })
    mount(FixFromRefusalDialog, { props: { open: true, decisionId: 'act_1' }, attachTo: document.body })
    await flushPromises()
    q('[data-test="fix-choose-0"]')!.click()
    await flushPromises()
  }

  it('refuses a candidate holding an integer the browser cannot keep exactly', async () => {
    await mountWith({ ops: [{ op: 'replace', profile: 'dev', id: 'r', rule: { id: 'r', effect: 'require', args: { note: { max_length: 9007199254740993 } } } }], label: 'widening', description: 'x' })
    expect(q('[data-test="fix-unsafe"]')?.textContent).toContain('/args/note/max_length')
    expect((q('[data-test="fix-review"]') as HTMLButtonElement).disabled).toBe(true)
    // The CLI takes the candidate's 1-based number.
    expect(q('[data-test="fix-unsafe"]')?.textContent).toContain('--apply 1')
  })

  it('a late answer to an abandoned review does not re-enable the button of the one in flight', async () => {
    await mountWith(CANDIDATE)
    let resolveA: (v: unknown) => void = () => {}
    ;(api.getPolicyRule as any)
      .mockImplementationOnce(() => new Promise(r => { resolveA = r }))
      .mockImplementationOnce(() => new Promise(() => {}))
    q('[data-test="fix-review"]')!.click()
    await flushPromises()
    q('[data-test="fix-back"]')!.click()
    await flushPromises()
    q('[data-test="fix-choose-0"]')!.click()
    await flushPromises()
    q('[data-test="fix-review"]')!.click()
    await flushPromises()
    resolveA({ rule: { id: 'r', effect: 'deny' } })
    await flushPromises()
    expect((q('[data-test="fix-review"]') as HTMLButtonElement).disabled).toBe(true)
  })

  it('an added rule renamed in the form is sent under its new id', async () => {
    await mountWith({ ops: [{ op: 'add', profile: 'dev', id: 'allow-git-read', rule: { id: 'allow-git-read', effect: 'allow', tools: ['gh:read'] } }], label: 'widening', description: 'x' })
    const input = q('[data-test="fix-rule-0-id"]') as HTMLInputElement
    input.value = 'allow-release-read'
    input.dispatchEvent(new Event('input'))
    await flushPromises()
    q('[data-test="fix-review"]')!.click()
    await flushPromises()
    const ops = (api.diffPolicy as any).mock.calls[0][0].ops
    expect(ops[0].id).toBe('allow-release-read')
    expect(ops[0].rule.id).toBe('allow-release-read')
  })

  it('a changed rule cannot be renamed here', async () => {
    await mountWith(CANDIDATE)
    const input = q('[data-test="fix-rule-0-id"]') as HTMLInputElement
    input.value = 'other-id'
    input.dispatchEvent(new Event('input'))
    await flushPromises()
    q('[data-test="fix-review"]')!.click()
    await flushPromises()
    expect(api.diffPolicy).not.toHaveBeenCalled()
    expect(q('[data-test="fix-problems"]')).not.toBeNull()
  })

  it('after a save the form is read only', async () => {
    await mountWith(CANDIDATE)
    q('[data-test="fix-review"]')!.click()
    await flushPromises()
    q('[data-test="policy-diff-confirm"]')!.click()
    await flushPromises()
    expect((q('[data-test="fix-rule-0-id"]') as HTMLInputElement).disabled).toBe(true)
  })
})

describe('folding repeated rows', () => {
  it('never folds refusals by different rules, or different policy changes, into one run', async () => {
    const { groupActivityRuns } = await import('@/utils/activity')
    const base = { type: 'policy_decision', server_name: 'gh', tool_name: 't', status: 'blocked', timestamp: '2026-12-16T10:00:00Z' }
    const rules = groupActivityRuns([
      { ...base, id: 'a', policy_rule: { profile: 'dev', rule_id: 'r1', revision: 4 } },
      { ...base, id: 'b', policy_rule: { profile: 'dev', rule_id: 'r2', revision: 4 } },
    ], true)
    expect(rules).toHaveLength(2)
    const chg = { type: 'policy_change', status: 'success', timestamp: '2026-12-16T10:00:00Z' }
    const changes = groupActivityRuns([
      { ...chg, id: 'c', policy_change: { door: 'ui', outcome: 'applied', base: 4, revision: 5 } },
      { ...chg, id: 'd', policy_change: { door: 'ui', outcome: 'applied', base: 5, revision: 6 } },
    ], true)
    expect(changes).toHaveLength(2)
  })

  it('folds the same rule refusing the same call across revisions (a re-seeded profile)', async () => {
    const { groupActivityRuns } = await import('@/utils/activity')
    const base = { type: 'policy_decision', server_name: 'gh', tool_name: 't', status: 'blocked', timestamp: '2026-12-16T10:00:00Z' }
    const runs = groupActivityRuns([
      { ...base, id: 'a', policy_rule: { profile: 'dev', rule_id: 'deny-1', revision: 4 } },
      { ...base, id: 'b', policy_rule: { profile: 'dev', rule_id: 'deny-1', revision: 7 } },
    ], true)
    expect(runs).toHaveLength(1)
  })
})
