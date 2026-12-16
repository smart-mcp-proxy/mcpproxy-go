import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import ProfileEditor from '@/views/ProfileEditor.vue'
import api from '@/services/api'
import { makeProfile } from './fixtures/profiles108i'
import type { PolicyDocument } from '@/types/policy'

// Spec 149 T123 / US7 scenario 2-3: /profiles/:name?rule=<id>&revision=<n>
// opens the editor at that rule (form open, its source lines highlighted); a
// link to an older revision shows the rule as it was and says the current
// policy differs, or that the rule is gone.

vi.mock('@/services/api', () => ({
  default: {
    hasAPIKey: vi.fn(() => true),
    getProfile: vi.fn(),
    getProfiles: vi.fn(),
    getProfileEffectiveTools: vi.fn(),
    updateProfile: vi.fn(),
    tryProfile: vi.fn(),
    getServers: vi.fn(),
    getClients: vi.fn(),
    getPolicy: vi.fn(),
    validatePolicy: vi.fn(),
    diffPolicy: vi.fn(),
    putPolicy: vi.fn(),
    getPolicyRule: vi.fn(),
  },
}))

const DOC: PolicyDocument = {
  version: 'mcpproxy.policy/v1',
  requires: ['cel'],
  profiles: {
    'work-ro': {
      servers: ['github'],
      rules: [
        { id: 'deny-1', effect: 'deny', tools: ['github:*secret*'] },
        { id: 'branch', effect: 'deny', tools: ['github:push'], when: "args.branch == 'main'" },
      ],
    },
  },
}
const YAML = [
  'version: mcpproxy.policy/v1',
  'requires:',
  '  - cel',
  'profiles:',
  '  work-ro:',
  '    servers:',
  '      - github',
  '    rules:',
  '      - id: deny-1',
  '        effect: deny',
  '        tools:',
  "          - 'github:*secret*'",
  '      - id: branch',
  '        effect: deny',
  '        tools:',
  "          - 'github:push'",
  "        when: args.branch == 'main'",
  '',
].join('\n')
const VIEW = makeProfile('work-ro', { servers: ['github'] })

async function mountAt(path: string) {
  const stub = { template: '<div />' }
  const router = createRouter({ history: createMemoryHistory(), routes: [
    { path: '/profiles', name: 'profiles', component: stub },
    { path: '/profiles/:name', name: 'profile-editor', component: ProfileEditor, props: true },
  ] })
  await router.push(path)
  await router.isReady()
  const wrapper = mount(ProfileEditor, { props: { name: 'work-ro' }, global: { plugins: [router] }, attachTo: document.body })
  await flushPromises()
  await flushPromises()
  return wrapper
}

describe('rule deep link (T123)', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    ;(api.getProfile as any).mockResolvedValue(VIEW)
    ;(api.getProfiles as any).mockResolvedValue({ profiles: [VIEW] })
    ;(api.getProfileEffectiveTools as any).mockResolvedValue({ profile: 'work-ro', tools: [], counts: { visible: 0, hidden: 0 } })
    ;(api.getServers as any).mockResolvedValue({ success: true, data: { servers: [{ name: 'github' }] } })
    ;(api.getClients as any).mockResolvedValue({ success: true, data: { clients: [], warnings: [] } })
    ;(api.getPolicy as any).mockResolvedValue({ revision: 7, document: structuredClone(DOC), yaml: YAML, health: { state: 'ok', revision: 7 } })
    ;(api.validatePolicy as any).mockResolvedValue({ base_revision: 7, valid: true, errors: [], warnings: [] })
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('opens the linked rule and highlights its source lines', async () => {
    const w = await mountAt('/profiles/work-ro?rule=branch&revision=7')
    expect(w.get('[data-test="policy-rule-toggle-1"]').attributes('aria-expanded')).toBe('true')
    expect(w.get('[data-test="policy-rule-toggle-0"]').attributes('aria-expanded')).toBe('false')
    const marked = w.findAll('[data-test="policy-source"] [data-highlight="true"]').map(l => Number(l.attributes('data-line')))
    expect(marked).toEqual([13, 14, 15, 16, 17])
    expect(w.find('[data-test="policy-rule-link-older"]').exists()).toBe(false)
    expect(api.getPolicyRule).not.toHaveBeenCalled()
  })

  it('the source disclosure itself is open on a direct link', async () => {
    const w = await mountAt('/profiles/work-ro?rule=branch&revision=7')
    expect((w.get('[data-test="policy-source-section"]').element as HTMLDetailsElement).open).toBe(true)
  })

  it('a link to a profile no longer in the policy still shows the rule as it was', async () => {
    ;(api.getProfile as any).mockRejectedValue(Object.assign(new Error('not found'), { status: 404 }))
    ;(api.getPolicyRule as any).mockResolvedValue({ rule: { id: 'branch', effect: 'deny' }, yaml: "      - id: branch\n", lines: { start: 10, end: 10 }, revision: 5, current: false })
    const w = await mountAt('/profiles/work-ro?rule=branch&revision=5')
    expect(api.getPolicyRule).toHaveBeenCalledWith('work-ro', 'branch', { revision: 5 })
    expect(w.get('[data-test="policy-rule-link-older"]').text()).toContain('revision 5')
  })

  it('a link to an older revision shows the rule as it was and says the current policy differs', async () => {
    ;(api.getPolicyRule as any).mockResolvedValue({ rule: { id: 'branch', effect: 'deny' }, yaml: "      - id: branch\n        effect: deny\n        when: args.branch == 'dev'\n", lines: { start: 10, end: 12 }, revision: 5, current: false })
    const w = await mountAt('/profiles/work-ro?rule=branch&revision=5')
    expect(api.getPolicyRule).toHaveBeenCalledWith('work-ro', 'branch', { revision: 5 })
    const b = w.get('[data-test="policy-rule-link-older"]')
    expect(b.text()).toContain('revision 5')
    expect(b.text()).toMatch(/current policy differs/i)
    expect(b.get('[data-test="policy-rule-link-older-source"]').text()).toContain("args.branch == 'dev'")
    // The rule as it is now is still opened below.
    expect(w.get('[data-test="policy-rule-toggle-1"]').attributes('aria-expanded')).toBe('true')
  })

  it('a link to an older revision whose rule reads the same says so', async () => {
    ;(api.getPolicyRule as any).mockResolvedValue({ rule: { id: 'branch', effect: 'deny' }, yaml: '      - id: branch\n', lines: { start: 10, end: 10 }, revision: 5, current: true })
    const w = await mountAt('/profiles/work-ro?rule=branch&revision=5')
    expect(w.get('[data-test="policy-rule-link-older"]').text()).toMatch(/reads the same now/i)
  })

  it('a linked rule that is no longer in the profile says so', async () => {
    ;(api.getPolicyRule as any).mockResolvedValue({ rule: { id: 'gone', effect: 'deny' }, yaml: '      - id: gone\n', lines: { start: 3, end: 3 }, revision: 5, current: false })
    const w = await mountAt('/profiles/work-ro?rule=gone&revision=5')
    expect(w.get('[data-test="policy-rule-link-missing"]').text()).toMatch(/not in the current policy/i)
  })

  it('an older revision that is no longer stored says so', async () => {
    const { ApiError } = await vi.importActual<typeof import('@/services/api')>('@/services/api')
    ;(api.getPolicyRule as any).mockRejectedValue(new ApiError(404, { error: 'gone', code: 'revision_not_kept' }, 'x'))
    const w = await mountAt('/profiles/work-ro?rule=branch&revision=2')
    expect(w.get('[data-test="policy-rule-link-older"]').text()).toMatch(/no longer stored/i)
  })
})
