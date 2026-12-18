import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import ProfileEditor from '@/views/ProfileEditor.vue'
import ProfileCreateDialog from '@/components/profiles/ProfileCreateDialog.vue'
import api from '@/services/api'
import { ALL_SERVERS, FEATURE_ALL_SERVERS, isAllServers, withRequires } from '@/utils/policyRules'
import { makeProfile } from './fixtures/profiles108i'
import type { PolicyDocument } from '@/types/policy'

// Issue #2315: an "All servers" choice beside the server list writes
// servers: ["*"] and, in a policy document, lists the all_servers feature.

vi.mock('@/services/api', () => ({
  default: {
    hasAPIKey: vi.fn(() => true),
    getProfile: vi.fn(),
    getProfiles: vi.fn(),
    getProfileEffectiveTools: vi.fn(),
    updateProfile: vi.fn(),
    createProfile: vi.fn(),
    tryProfile: vi.fn(),
    getServers: vi.fn(),
    getClients: vi.fn(),
    getPolicy: vi.fn(),
    validatePolicy: vi.fn(),
    diffPolicy: vi.fn(),
    putPolicy: vi.fn(),
  },
}))

describe('all-servers helpers', () => {
  it('isAllServers is exactly ["*"]', () => {
    expect(isAllServers(['*'])).toBe(true)
    expect(isAllServers(['*', 'github'])).toBe(false)
    expect(isAllServers([])).toBe(false)
    expect(isAllServers(undefined)).toBe(false)
  })
  it('withRequires lists all_servers once, and never removes an entry', () => {
    const doc: PolicyDocument = { version: 'mcpproxy.policy/v1', profiles: { ro: { servers: [ALL_SERVERS] } } }
    expect(withRequires(doc).requires).toEqual([FEATURE_ALL_SERVERS])
    expect(withRequires({ ...doc, requires: ['cel', FEATURE_ALL_SERVERS] }).requires).toEqual(['cel', FEATURE_ALL_SERVERS])
    const named: PolicyDocument = { version: 'mcpproxy.policy/v1', requires: [FEATURE_ALL_SERVERS], profiles: { ro: { servers: ['github'] } } }
    expect(withRequires(named).requires).toEqual([FEATURE_ALL_SERVERS])
    expect(withRequires({ version: 'mcpproxy.policy/v1', profiles: { ro: { servers: ['github'] } } }).requires).toBeUndefined()
  })
})

async function mountEditor(path = '/profiles/work-ro') {
  const stub = { template: '<div />' }
  const router = createRouter({ history: createMemoryHistory(), routes: [
    { path: '/profiles', name: 'profiles', component: stub },
    { path: '/profiles/:name', name: 'profile-editor', component: ProfileEditor, props: true },
  ] })
  await router.push(path)
  await router.isReady()
  const wrapper = mount(ProfileEditor, { props: { name: 'work-ro' }, global: { plugins: [router] }, attachTo: document.body })
  await flushPromises()
  return wrapper
}

function baseMocks(view: ReturnType<typeof makeProfile>) {
  ;(api.hasAPIKey as any).mockReturnValue(true)
  ;(api.getProfile as any).mockResolvedValue(view)
  ;(api.getProfiles as any).mockResolvedValue({ profiles: [view] })
  ;(api.getProfileEffectiveTools as any).mockResolvedValue({ profile: 'work-ro', tools: [], counts: { visible: 0, hidden: 0 } })
  ;(api.getServers as any).mockResolvedValue({ success: true, data: { servers: [{ name: 'github' }, { name: 'notion' }] } })
  ;(api.getClients as any).mockResolvedValue({ success: true, data: { clients: [], warnings: [] } })
  ;(api.updateProfile as any).mockImplementation(async (_n: string, cfg: any) => ({ profile: { ...view, ...cfg }, warnings: [] }))
}

describe('profile editor: All servers (Spec 108 doors)', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    ;(api.getPolicy as any).mockResolvedValue({ revision: 0 })
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('writes ["*"], hides the list, and turning it off brings the list back', async () => {
    baseMocks(makeProfile('work-ro', { servers: ['github'], effective_servers: ['github'], max_tier: 'read' }))
    const wrapper = await mountEditor()
    const all = wrapper.get('[data-test="profile-servers-all"]')
    expect((all.element as HTMLInputElement).checked).toBe(false)
    expect(wrapper.find('[data-test="profile-server-github"]').exists()).toBe(true)

    await all.setValue(true)
    expect(wrapper.find('[data-test="profile-server-github"]').exists()).toBe(false)
    expect(wrapper.find('[data-test="profile-servers-all-note"]').text()).toContain('Quarantine')
    await all.setValue(false)
    expect((wrapper.get('[data-test="profile-server-github"]').element as HTMLInputElement).checked).toBe(true)

    await all.setValue(true)
    await wrapper.get('[data-test="profile-form"]').trigger('submit')
    await flushPromises()
    const calls = (api.updateProfile as any).mock.calls
    expect(calls[calls.length - 1][1].servers).toEqual(['*'])
  })

  it('offers no "Add *" for a focus link on a server literally named "*"', async () => {
    baseMocks(makeProfile('work-ro', { servers: ['github'], effective_servers: ['github'], max_tier: 'read' }))
    const wrapper = await mountEditor('/profiles/work-ro?focus=' + encodeURIComponent('*:list'))
    expect(wrapper.find('[data-test="profile-focus-add-server"]').exists()).toBe(false)
    const other = await mountEditor('/profiles/work-ro?focus=notion:list')
    expect(other.find('[data-test="profile-focus-add-server"]').exists()).toBe(true)
  })

  it('shows a stored ["*"] profile as All servers, with no "*" server choice', async () => {
    baseMocks(makeProfile('work-ro', { servers: ['*'], effective_servers: ['github', 'notion'], max_tier: 'read' }))
    const wrapper = await mountEditor()
    expect((wrapper.get('[data-test="profile-servers-all"]').element as HTMLInputElement).checked).toBe(true)
    expect(wrapper.find('[data-test="profile-server-*"]').exists()).toBe(false)
    expect(wrapper.get('[data-test="profile-editor-save"]').attributes('disabled')).toBeDefined()
  })
})

const DOC: PolicyDocument = {
  version: 'mcpproxy.policy/v1',
  requires: ['cel'],
  profiles: { 'work-ro': { servers: ['github'], max_tier: 'read' }, other: { servers: ['notion'] } },
}

describe('profile editor: All servers (policy document)', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    vi.useFakeTimers({ shouldAdvanceTime: true })
    baseMocks(makeProfile('work-ro', { servers: ['github'], max_tier: 'read' }))
    ;(api.getPolicy as any).mockResolvedValue({ revision: 7, document: structuredClone(DOC), yaml: 'version: mcpproxy.policy/v1\n', health: { state: 'ok', revision: 7 } })
    ;(api.validatePolicy as any).mockResolvedValue({ base_revision: 7, valid: true, errors: [], warnings: [] })
    ;(api.diffPolicy as any).mockResolvedValue({ base_revision: 7, valid: true, errors: [], warnings: [], label: 'widening', changes: [{ op: 'change', kind: 'profile_field', profile: 'work-ro', field: 'servers', path: '/profiles/work-ro/servers' }] })
    ;(api.putPolicy as any).mockResolvedValue({ status: 200, revision: { id: 8 }, label: 'widening', warnings: [] })
  })
  afterEach(() => {
    vi.useRealTimers()
    document.body.innerHTML = ''
  })

  it('sends servers ["*"] and adds all_servers to requires', async () => {
    const wrapper = await mountEditor()
    await wrapper.get('[data-test="profile-servers-all"]').setValue(true)
    await wrapper.get('[data-test="profile-form"]').trigger('submit')
    await flushPromises()
    ;(document.querySelector('[data-test="policy-diff-confirm"]') as HTMLButtonElement).click()
    await flushPromises()
    expect(api.putPolicy).toHaveBeenCalledTimes(1)
    const [doc] = (api.putPolicy as any).mock.calls[0]
    expect(doc.profiles['work-ro'].servers).toEqual(['*'])
    expect(doc.requires).toEqual(['cel', 'all_servers'])
    expect(doc.profiles.other).toEqual(DOC.profiles.other)
  })
})

describe('create dialog: All servers', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    ;(api.getServers as any).mockResolvedValue({ success: true, data: { servers: [{ name: 'github' }] } })
    ;(api.createProfile as any).mockImplementation(async (cfg: any) => ({ profile: { ...cfg } }))
  })
  afterEach(() => { document.body.innerHTML = '' })

  it('creates the profile on ["*"]', async () => {
    const wrapper = mount(ProfileCreateDialog, { props: { open: false }, attachTo: document.body })
    await wrapper.setProps({ open: true })
    await flushPromises()
    const root = document.body
    const name = root.querySelector('[data-test="profile-create-name"]') as HTMLInputElement
    name.value = 'everything-ro'
    name.dispatchEvent(new Event('input'))
    const all = root.querySelector('[data-test="profile-create-servers-all"]') as HTMLInputElement
    all.click()
    await flushPromises()
    expect(root.querySelector('[data-test="profile-create-servers"]')).toBeNull()
    ;(root.querySelector('[data-test="profile-create-submit"]') as HTMLButtonElement).click()
    await flushPromises()
    expect(api.createProfile).toHaveBeenCalledWith({ name: 'everything-ro', servers: ['*'], max_tier: 'read' })
  })

  it('offers no choice for a server literally named "*": only All servers covers it', async () => {
    ;(api.getServers as any).mockResolvedValue({ success: true, data: { servers: [{ name: 'github' }, { name: '*' }] } })
    const wrapper = mount(ProfileCreateDialog, { props: { open: false }, attachTo: document.body })
    await wrapper.setProps({ open: true })
    await flushPromises()
    expect(document.body.querySelector('[data-test="profile-create-server-github"]')).not.toBeNull()
    expect(document.body.querySelector('[data-test="profile-create-server-*"]')).toBeNull()
  })
})
