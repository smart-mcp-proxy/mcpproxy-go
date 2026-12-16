import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import ProfileTryPanel from '@/components/profiles/ProfileTryPanel.vue'
import api from '@/services/api'

// Spec 149 T122 / FR-023, FR-043: "Try it" checks one tool with sample
// arguments; the answer names the deciding rule. Empty field = a listing
// decision (no arguments sent); `{}` = a call with no arguments.

vi.mock('@/services/api', () => ({ default: { explainPolicy: vi.fn(), tryProfile: vi.fn() } }))

const DOC = { version: 'mcpproxy.policy/v1', profiles: { dev: { servers: ['gh'] } } }

function mountPanel() {
  return mount(ProfileTryPanel, { props: { draft: () => ({ name: 'dev' } as any), dirty: false, profileName: 'dev', candidate: () => DOC as any }, attachTo: document.body })
}

describe('Try it with sample arguments (T122)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    ;(api.explainPolicy as any).mockResolvedValue({ verdict: 'blocked', tool: 'gh:create_issue', steps: [], decision: 'refuse', step: 'policy', reason: 'requirement_failed', rule: { id: 'issues-in-one-repo', effect: 'require', argument: 'repo', matcher: 'one_of' }, other_matching_rules: ['deny-x'], revision: 4 })
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('sends the sample arguments and shows the deciding rule', async () => {
    const w = mountPanel()
    await w.get('[data-test="profile-try-tool"]').setValue('gh:create_issue')
    await w.get('[data-test="profile-try-args"]').setValue('{"repo": "acme/api"}')
    await w.get('[data-test="profile-try-check"]').trigger('submit')
    await flushPromises()
    expect(api.explainPolicy).toHaveBeenCalledWith({ subject: 'profile:dev', tool: 'gh:create_issue', arguments: { repo: 'acme/api' }, document: undefined })
    expect(w.get('[data-test="profile-try-rule"]').text()).toContain('issues-in-one-repo')
    expect(w.get('[data-test="profile-try-rule"]').text()).toContain('repo')
    expect(w.get('[data-test="profile-try-decision"]').text()).toMatch(/requirement/i)
    expect(w.get('[data-test="profile-try-others"]').text()).toContain('deny-x')
  })

  it('sends no arguments when the field is empty, and {} when it says {}', async () => {
    const w = mountPanel()
    await w.get('[data-test="profile-try-tool"]').setValue('gh:create_issue')
    await w.get('[data-test="profile-try-check"]').trigger('submit')
    await flushPromises()
    expect((api.explainPolicy as any).mock.calls[0][0]).not.toHaveProperty('arguments')
    await w.get('[data-test="profile-try-args"]').setValue('{}')
    await w.get('[data-test="profile-try-check"]').trigger('submit')
    await flushPromises()
    expect((api.explainPolicy as any).mock.calls[1][0].arguments).toEqual({})
  })

  it('shows the call decision for the sample arguments apart from the listing verdict', async () => {
    ;(api.explainPolicy as any).mockResolvedValue({ verdict: 'allowed', tool: 'gh:push', steps: [], decision: 'refused', step: 'policy', reason: 'denied_by_rule', rule: { id: 'no-main', effect: 'deny' }, other_matching_rules: [], revision: 4 })
    const w = mountPanel()
    await w.get('[data-test="profile-try-tool"]').setValue('gh:push')
    await w.get('[data-test="profile-try-args"]').setValue('{"branch": "main"}')
    await w.get('[data-test="profile-try-check"]').trigger('submit')
    await flushPromises()
    expect(w.get('[data-test="profile-try-call-decision"]').text()).toMatch(/refused/i)
    expect(w.get('[data-test="profile-try-verdict"]').element.parentElement!.textContent).not.toMatch(/sample arguments/)
  })

  it('refuses sample arguments holding an integer the browser would round', async () => {
    const w = mountPanel()
    await w.get('[data-test="profile-try-tool"]').setValue('gh:create_issue')
    await w.get('[data-test="profile-try-args"]').setValue('{"n": 9007199254740993}')
    await w.get('[data-test="profile-try-check"]').trigger('submit')
    await flushPromises()
    expect(api.explainPolicy).not.toHaveBeenCalled()
    expect(w.get('[data-test="profile-try-args-error"]').text()).toContain('/n')
  })

  it('refuses sample arguments holding a number too large to be a number (1e309)', async () => {
    const w = mountPanel()
    await w.get('[data-test="profile-try-tool"]').setValue('gh:create_issue')
    await w.get('[data-test="profile-try-args"]').setValue('{"id": 1e309}')
    await w.get('[data-test="profile-try-check"]').trigger('submit')
    await flushPromises()
    expect(api.explainPolicy).not.toHaveBeenCalled()
    expect(w.get('[data-test="profile-try-args-error"]').text()).toContain('/id')
  })

  it('refuses arguments that are not a JSON object, before sending', async () => {
    const w = mountPanel()
    await w.get('[data-test="profile-try-tool"]').setValue('gh:create_issue')
    await w.get('[data-test="profile-try-args"]').setValue('[1, 2]')
    await w.get('[data-test="profile-try-check"]').trigger('submit')
    await flushPromises()
    expect(api.explainPolicy).not.toHaveBeenCalled()
    expect(w.get('[data-test="profile-try-args-error"]').text()).toMatch(/object/i)
  })
})
