import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createMemoryHistory, createRouter } from 'vue-router'
import PolicyMigrationNotice from '@/components/policy/PolicyMigrationNotice.vue'
import api from '@/services/api'
import type { PolicyHealth } from '@/types/policy'

// One-time notice after the Spec 149 first-start migration.

vi.mock('@/services/api', () => ({
  default: {
    getPolicy: vi.fn(),
    dismissPolicyNotice: vi.fn(),
  },
}))

const HEALTH: PolicyHealth = {
  state: 'ok',
  revision: 1,
  path: '/home/u/.mcpproxy/policy.yaml',
  notices: [{ id: 'policy_migration', revision: 1, backup: '/home/u/.mcpproxy/mcp_config.json.pre-policy.x.bak', at: '2026-12-20T10:00:00Z' }],
}

function make(health: PolicyHealth | null | undefined) {
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/profiles', component: { template: '<div />' } }, { path: '/', component: { template: '<div />' } }] })
  return mount(PolicyMigrationNotice, { props: { health }, global: { plugins: [router] } })
}

describe('PolicyMigrationNotice', () => {
  beforeEach(() => vi.clearAllMocks())

  it('shows nothing without a policy_migration notice', () => {
    expect(make(null).find('[data-test="policy-migration-notice"]').exists()).toBe(false)
    expect(make({ state: 'ok', revision: 1 }).find('[data-test="policy-migration-notice"]').exists()).toBe(false)
    expect(make({ ...HEALTH, notices: [{ id: 'other', revision: 1, at: 'x' }] }).find('[data-test="policy-migration-notice"]').exists()).toBe(false)
  })

  it('says what moved, that access is unchanged, and where the backup is', () => {
    const w = make(HEALTH)
    const text = w.get('[data-test="policy-migration-notice"]').text()
    expect(text).toContain('Your profiles now live in policy.yaml.')
    expect(text).toContain('Access is unchanged.')
    expect(text).toContain('A backup of the previous configuration is at /home/u/.mcpproxy/mcp_config.json.pre-policy.x.bak.')
    expect(w.get('[data-test="policy-migration-revision"]').attributes('href')).toBe('/profiles?revision=1')
  })

  it('omits the backup sentence when no backup was written', () => {
    const w = make({ ...HEALTH, notices: [{ id: 'policy_migration', revision: 1, at: 'x' }] })
    expect(w.text()).not.toContain('A backup')
  })

  it('opens the policy file on demand', async () => {
    vi.mocked(api.getPolicy).mockResolvedValue({ revision: 1, yaml: 'version: mcpproxy.policy/v1\n', health: HEALTH })
    const w = make(HEALTH)
    expect(w.find('[data-test="policy-migration-source"]').exists()).toBe(false)
    await w.get('[data-test="policy-migration-view"]').trigger('click')
    await flushPromises()
    expect(api.getPolicy).toHaveBeenCalledWith({ revision: 1 })
    expect(w.get('[data-test="policy-migration-source"]').text()).toContain('mcpproxy.policy/v1')
    await w.get('[data-test="policy-migration-view"]').trigger('click')
    expect(w.find('[data-test="policy-migration-source"]').exists()).toBe(false)
  })

  it('falls back to the current file when the revision is no longer kept', async () => {
    vi.mocked(api.getPolicy)
      .mockRejectedValueOnce(new Error('revision_not_kept'))
      .mockResolvedValueOnce({ revision: 60, yaml: 'version: mcpproxy.policy/v1\n', health: HEALTH })
    const w = make(HEALTH)
    await w.get('[data-test="policy-migration-view"]').trigger('click')
    await flushPromises()
    expect(w.get('[data-test="policy-migration-source"]').text()).toContain('revision 60 (current)')
    expect(w.find('[data-test="policy-migration-error"]').exists()).toBe(false)
  })

  it('dismisses through the API, hides itself and tells the parent', async () => {
    vi.mocked(api.dismissPolicyNotice).mockResolvedValue(undefined)
    const w = make(HEALTH)
    await w.get('[data-test="policy-migration-dismiss"]').trigger('click')
    await flushPromises()
    expect(api.dismissPolicyNotice).toHaveBeenCalledWith('policy_migration')
    expect(w.emitted('dismissed')).toHaveLength(1)
    expect(w.find('[data-test="policy-migration-notice"]').exists()).toBe(false)
  })

  it('keeps the notice and shows the error when dismissing fails', async () => {
    vi.mocked(api.dismissPolicyNotice).mockRejectedValue(new Error('boom'))
    const w = make(HEALTH)
    await w.get('[data-test="policy-migration-dismiss"]').trigger('click')
    await flushPromises()
    expect(w.get('[data-test="policy-migration-notice"]').exists()).toBe(true)
    expect(w.get('[data-test="policy-migration-error"]').text()).toContain('boom')
    expect(w.emitted('dismissed')).toBeUndefined()
  })
})
