import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import ProfileEditor from '@/views/ProfileEditor.vue'
import AssignClientDialog from '@/components/profiles/AssignClientDialog.vue'
import api from '@/services/api'
import { makeProfile } from './fixtures/profiles108i'
import type { PolicyDocument } from '@/types/policy'

// Spec 149 T114 / FR-041: Save shows the diff and the backup notice before
// anything is sent, sends the base revision the editor loaded, reports a
// conflict with a Reload offer, and says when a write became a proposal.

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
  },
}))

const DOC: PolicyDocument = {
  version: 'mcpproxy.policy/v1',
  requires: ['args', 'cel'],
  profiles: {
    'work-ro': {
      title: 'Work Read-only',
      servers: ['github'],
      max_tier: 'read',
      rules: [
        { id: 'deny-1', effect: 'deny', tools: ['github:*secret*'] },
        { id: 'branch', effect: 'deny', tools: ['github:push'], when: "args.branch == 'main'" },
        { id: 'future', effect: 'deny', tools: ['github:x'], args: { a: { not_a_kind_yet: 1 } } },
      ],
    },
    other: { servers: ['notion'] },
  },
  bindings: [{ subject: { client: 'cursor' }, profile: 'work-ro', mode: 'locked' }],
}
const VIEW = makeProfile('work-ro', { title: 'Work Read-only', servers: ['github'], max_tier: 'read', tools: { deny: ['github:*secret*'] } })
const DIFF = { base_revision: 7, valid: true, errors: [], warnings: [], label: 'narrowing', changes: [{ op: 'change', kind: 'profile_field', profile: 'work-ro', field: 'title', path: '/profiles/work-ro/title' }] }

async function mountEditor() {
  const stub = { template: '<div />' }
  const router = createRouter({ history: createMemoryHistory(), routes: [
    { path: '/profiles', name: 'profiles', component: stub },
    { path: '/profiles/:name', name: 'profile-editor', component: ProfileEditor, props: true },
  ] })
  await router.push('/profiles/work-ro')
  await router.isReady()
  const wrapper = mount(ProfileEditor, { props: { name: 'work-ro' }, global: { plugins: [router] }, attachTo: document.body })
  await flushPromises()
  return wrapper
}

async function editTitleAndSave(wrapper: Awaited<ReturnType<typeof mountEditor>>) {
  await wrapper.get('[data-test="profile-title"]').setValue('Work RO 2')
  await wrapper.get('[data-test="profile-form"]').trigger('submit')
  await flushPromises()
}

function dialog() {
  return document.querySelector('[data-test="policy-diff-dialog"]') as HTMLElement
}
function confirmButton() {
  return document.querySelector('[data-test="policy-diff-confirm"]') as HTMLButtonElement
}

describe('policy save flow (T114)', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    vi.useFakeTimers({ shouldAdvanceTime: true })
    ;(api.getProfile as any).mockResolvedValue(VIEW)
    ;(api.getProfiles as any).mockResolvedValue({ profiles: [VIEW] })
    ;(api.getProfileEffectiveTools as any).mockResolvedValue({ profile: 'work-ro', tools: [], counts: { visible: 0, hidden: 0 } })
    ;(api.getServers as any).mockResolvedValue({ success: true, data: { servers: [{ name: 'github' }] } })
    ;(api.getClients as any).mockResolvedValue({ success: true, data: { clients: [], warnings: [] } })
    ;(api.getPolicy as any).mockResolvedValue({ revision: 7, document: structuredClone(DOC), yaml: 'version: mcpproxy.policy/v1\n', health: { state: 'ok', revision: 7 } })
    ;(api.validatePolicy as any).mockResolvedValue({ base_revision: 7, valid: true, errors: [], warnings: [] })
    ;(api.diffPolicy as any).mockResolvedValue(DIFF)
  })
  afterEach(() => {
    vi.useRealTimers()
    document.body.innerHTML = ''
  })

  it('shows the rules from the document, the unknown one as source', async () => {
    const wrapper = await mountEditor()
    expect(wrapper.findAll('[data-test^="policy-rule-id-"]').map(w => w.text())).toEqual(['deny-1', 'branch', 'future'])
    expect(wrapper.find('[data-test="policy-rule-readonly-2"]').exists()).toBe(true)
    expect(api.updateProfile).not.toHaveBeenCalled()
  })

  it('shows the diff and the backup notice before sending, then sends the base revision', async () => {
    const wrapper = await mountEditor()
    await editTitleAndSave(wrapper)

    expect(api.diffPolicy).toHaveBeenCalledTimes(1)
    expect(api.putPolicy).not.toHaveBeenCalled()
    const d = dialog()
    expect(d.textContent).toContain('Changes title of profile work-ro')
    expect(d.textContent).toContain('Narrows access')
    const backup = d.querySelector('[data-test="policy-diff-backup"]')!
    expect(backup.textContent).toContain('Revision 7 stays in the history')
    // The notice comes before the confirm button in the dialog.
    expect(backup.compareDocumentPosition(confirmButton()) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    // The line diff shows the title change.
    expect(d.querySelector('[data-test="policy-diff-lines"]')!.textContent).toContain('+   "title": "Work RO 2"')

    ;(api.putPolicy as any).mockResolvedValue({ status: 200, revision: { id: 8 }, label: 'narrowing', warnings: [] })
    ;(api.getPolicy as any).mockResolvedValue({ revision: 8, document: { ...DOC, profiles: { ...DOC.profiles, 'work-ro': { ...DOC.profiles['work-ro'], title: 'Work RO 2' } } }, yaml: '', health: { state: 'ok', revision: 8 } })
    confirmButton().click()
    await flushPromises()

    expect(api.putPolicy).toHaveBeenCalledTimes(1)
    const [doc, base] = (api.putPolicy as any).mock.calls[0]
    expect(base).toBe(7)
    // Only the title changed: the CEL rule, the unknown matcher, the other profile and the bindings are as loaded.
    expect(doc).toEqual({ ...DOC, profiles: { ...DOC.profiles, 'work-ro': { ...DOC.profiles['work-ro'], title: 'Work RO 2' } } })
    expect(wrapper.get('[data-test="profile-save-status"]').text()).toBe('Saved as revision 8')
  })

  it('reports a conflict and offers to reload', async () => {
    const wrapper = await mountEditor()
    await editTitleAndSave(wrapper)
    ;(api.putPolicy as any).mockRejectedValue(Object.assign(new Error('the policy changed'), { status: 409, code: 'revision_conflict', current_revision: 9 }))
    confirmButton().click()
    await flushPromises()

    const conflict = wrapper.get('[data-test="policy-save-conflict"]')
    expect(conflict.text()).toContain('now at revision 9')
    expect(conflict.text()).toContain('Nothing was saved')
    ;(api.getPolicy as any).mockClear()
    await wrapper.get('[data-test="policy-save-reload"]').trigger('click')
    await flushPromises()
    expect(api.getPolicy).toHaveBeenCalledTimes(1)
    expect((wrapper.get('[data-test="profile-title"]').element as HTMLInputElement).value).toBe('Work Read-only')
  })

  it('says when the write became a proposal and keeps the draft', async () => {
    const wrapper = await mountEditor()
    await editTitleAndSave(wrapper)
    ;(api.putPolicy as any).mockResolvedValue({ status: 202, proposal: { id: 'pp-abc', state: 'pending', base: 7, door: 'rest', summary: {}, created: '' } })
    confirmButton().click()
    await flushPromises()

    expect(wrapper.get('[data-test="policy-save-proposal"]').text()).toContain('proposal pp-abc')
    expect(wrapper.get('[data-test="profile-save-status"]').text()).toBe('Unsaved changes')
  })

  it('refuses to send when the head moved since the editor loaded', async () => {
    const wrapper = await mountEditor()
    ;(api.diffPolicy as any).mockResolvedValue({ ...DIFF, base_revision: 9 })
    await editTitleAndSave(wrapper)
    expect(dialog().querySelector('[data-test="policy-diff-stale"]')!.textContent).toContain('it is now at revision 9')
    expect(confirmButton().disabled).toBe(true)
    expect(api.putPolicy).not.toHaveBeenCalled()
  })

  it('shows the server validation message next to the rule field, as is', async () => {
    ;(api.validatePolicy as any).mockResolvedValue({ base_revision: 7, valid: false, errors: [{ path: '/requires/0', code: 'unsupported_feature', message: 'feature "args" is not supported by this build; the document cannot be enforced and is rejected' }], warnings: [] })
    const wrapper = await mountEditor()
    await wrapper.get('[data-test="policy-rule-toggle-0"]').trigger('click')
    await wrapper.get('[data-test="policy-rule-0-arg-add"]').trigger('click')
    await wrapper.get('[data-test="policy-rule-0-arg-path-0"]').setValue('force')
    await wrapper.get('[data-test="policy-rule-0-arg-type-0"]').setValue('boolean')
    await vi.advanceTimersByTimeAsync(500)
    await flushPromises()

    const sent = (api.validatePolicy as any).mock.calls.at(-1)[0].document as PolicyDocument
    expect(sent.requires).toEqual(['args', 'cel'])
    expect(sent.profiles['work-ro'].rules![0]).toEqual({ id: 'deny-1', effect: 'deny', tools: ['github:*secret*'], args: { force: { equals: true } } })
    expect(wrapper.get('[data-test="policy-rule-0-args-error"]').text()).toBe('feature "args" is not supported by this build; the document cannot be enforced and is rejected')
  })

  // Review round 1 (#2274): a reload while the draft is dirty keeps the base.
  it('a reload while editing (an assignment) keeps the loaded revision as the base', async () => {
    const wrapper = await mountEditor()
    await wrapper.get('[data-test="profile-title"]').setValue('Work RO 2')
    const moved = structuredClone(DOC)
    moved.profiles['work-ro'].rules!.push({ id: 'deny-9', effect: 'deny', tools: ['github:delete'] })
    ;(api.getPolicy as any).mockResolvedValue({ revision: 8, document: moved, yaml: '', health: { state: 'ok', revision: 8 } })
    // An assignment made from this page reloads the profile (and the policy).
    wrapper.findComponent(AssignClientDialog).vm.$emit('assigned')
    await flushPromises()
    expect(api.getPolicy).toHaveBeenCalledTimes(2)
    expect(wrapper.find('[data-test="profile-changed-elsewhere"]').exists()).toBe(true)
    await wrapper.get('[data-test="profile-form"]').trigger('submit')
    await flushPromises()
    ;(api.putPolicy as any).mockRejectedValue(Object.assign(new Error('the policy changed'), { status: 409, code: 'revision_conflict', current_revision: 8 }))
    confirmButton().click()
    await flushPromises()
    // The write carried revision 7: the other administrator's rule is not removed unseen.
    expect((api.putPolicy as any).mock.calls[0][1]).toBe(7)
    expect(wrapper.find('[data-test="policy-save-conflict"]').exists()).toBe(true)
  })

  it('a failed policy read blocks saving instead of using the old save path', async () => {
    ;(api.getPolicy as any).mockRejectedValue(Object.assign(new Error('unavailable'), { status: 503 }))
    const wrapper = await mountEditor()
    expect(wrapper.find('[data-test="policy-load-error"]').exists()).toBe(true)
    await editTitleAndSave(wrapper)
    expect(api.updateProfile).not.toHaveBeenCalled()
    expect(api.putPolicy).not.toHaveBeenCalled()
    expect(wrapper.get('[data-test="profile-save-error"]').text()).toContain('Nothing was saved')
  })

  it('a clean form follows a newer revision on reload, rules included', async () => {
    const wrapper = await mountEditor()
    const moved = structuredClone(DOC)
    moved.profiles['work-ro'].rules!.push({ id: 'deny-9', effect: 'deny', tools: ['github:delete'] })
    ;(api.getPolicy as any).mockResolvedValue({ revision: 8, document: moved, yaml: '', health: { state: 'ok', revision: 8 } })
    wrapper.findComponent(AssignClientDialog).vm.$emit('assigned')
    await flushPromises()
    expect(wrapper.findAll('[data-test^="policy-rule-id-"]').map(w => w.text())).toContain('deny-9')
    expect(wrapper.get('[data-test="profile-save-status"]').text()).not.toBe('Unsaved changes')
  })

  it('a later revision seen by the post-save reload does not become the base of kept edits', async () => {
    const wrapper = await mountEditor()
    await editTitleAndSave(wrapper)
    ;(api.putPolicy as any).mockResolvedValue({ status: 200, revision: { id: 8 }, label: 'narrowing', warnings: [] })
    let release!: (v: unknown) => void
    ;(api.getPolicy as any).mockReturnValue(new Promise(r => { release = r }))
    confirmButton().click()
    await flushPromises()
    await wrapper.get('#profile-description').setValue('typed during the reload')
    const later = structuredClone(DOC)
    later.profiles['work-ro'].title = 'Work RO 2'
    later.profiles['work-ro'].rules!.push({ id: 'deny-9', effect: 'deny', tools: ['github:delete'] })
    release({ revision: 9, document: later, yaml: '', health: { state: 'ok', revision: 9 } })
    await flushPromises()
    ;(api.diffPolicy as any).mockResolvedValue({ ...DIFF, base_revision: 9 })
    await wrapper.get('[data-test="profile-form"]').trigger('submit')
    await flushPromises()
    // The dialog compares against revision 8 (what was written): revision 9 is reported, not undone.
    expect(document.querySelector('[data-test="policy-diff-stale"]')).not.toBeNull()
  })

  it('after a failed policy read, a later reload of a clean form loads the rules with the revision', async () => {
    ;(api.getPolicy as any).mockRejectedValueOnce(Object.assign(new Error('unavailable'), { status: 503 }))
    const wrapper = await mountEditor()
    expect(wrapper.find('[data-test="policy-load-error"]').exists()).toBe(true)
    wrapper.findComponent(AssignClientDialog).vm.$emit('assigned')
    await flushPromises()
    expect(wrapper.find('[data-test="policy-load-error"]').exists()).toBe(false)
    expect(wrapper.findAll('[data-test^="policy-rule-id-"]').map(w => w.text())).toEqual(['deny-1', 'branch', 'future'])
    expect(wrapper.get('[data-test="profile-save-status"]').text()).not.toBe('Unsaved changes')
  })

  it('a policy answer without a revision blocks saving', async () => {
    ;(api.getPolicy as any).mockResolvedValue({})
    const wrapper = await mountEditor()
    await editTitleAndSave(wrapper)
    expect(api.updateProfile).not.toHaveBeenCalled()
    expect(wrapper.find('[data-test="policy-load-error"]').exists()).toBe(true)
  })

  it('opening a profile does not report a change made elsewhere', async () => {
    const wrapper = await mountEditor()
    expect(wrapper.find('[data-test="profile-changed-elsewhere"]').exists()).toBe(false)
    expect(wrapper.get('[data-test="profile-save-status"]').text()).not.toBe('Unsaved changes')
    // A policy change seen while the form is clean reloads it, without the banner.
    const moved = structuredClone(DOC)
    moved.profiles['work-ro'].rules!.push({ id: 'deny-9', effect: 'deny', tools: ['github:delete'] })
    ;(api.getPolicy as any).mockResolvedValue({ revision: 8, document: moved, yaml: '', health: { state: 'ok', revision: 8 } })
    window.dispatchEvent(new CustomEvent('mcpproxy:policy.changed'))
    await flushPromises()
    expect(wrapper.find('[data-test="profile-changed-elsewhere"]').exists()).toBe(false)
    expect(wrapper.findAll('[data-test^="policy-rule-id-"]').map(w => w.text())).toContain('deny-9')
  })

  it('unsaved edits survive the first policy revision appearing on a reload', async () => {
    ;(api.getPolicy as any).mockResolvedValue({ revision: 0, document: null, yaml: '', health: { state: 'no_policy' } })
    const wrapper = await mountEditor()
    await wrapper.get('[data-test="profile-title"]').setValue('Typed before the policy appeared')
    ;(api.getPolicy as any).mockResolvedValue({ revision: 1, document: structuredClone(DOC), yaml: '', health: { state: 'ok', revision: 1 } })
    wrapper.findComponent(AssignClientDialog).vm.$emit('assigned')
    await flushPromises()
    expect((wrapper.get('[data-test="profile-title"]').element as HTMLInputElement).value).toBe('Typed before the policy appeared')
    // A later failed read does not make it look as if no policy were in force.
    ;(api.getPolicy as any).mockRejectedValue(Object.assign(new Error('unavailable'), { status: 503 }))
    wrapper.findComponent(AssignClientDialog).vm.$emit('assigned')
    await flushPromises()
    // It is not sent on the Spec 108 path now that a policy is in force.
    await wrapper.get('[data-test="profile-form"]').trigger('submit')
    await flushPromises()
    expect(api.updateProfile).not.toHaveBeenCalled()
    expect(wrapper.get('[data-test="profile-save-error"]').text()).toMatch(/reload/i)
  })

  it('a dirty legacy draft is not sent after a refresh whose policy read failed', async () => {
    ;(api.getPolicy as any).mockResolvedValue({ revision: 0, document: null, yaml: '', health: { state: 'no_policy' } })
    const wrapper = await mountEditor()
    await wrapper.get('[data-test="profile-title"]').setValue('Typed with no policy')
    // A policy may have come into force; this read cannot tell.
    ;(api.getPolicy as any).mockRejectedValue(Object.assign(new Error('unavailable'), { status: 503 }))
    wrapper.findComponent(AssignClientDialog).vm.$emit('assigned')
    await flushPromises()
    await wrapper.get('[data-test="profile-form"]').trigger('submit')
    await flushPromises()
    expect(api.updateProfile).not.toHaveBeenCalled()
    expect(wrapper.get('[data-test="profile-save-error"]').text()).toContain('Nothing was saved')
    expect((wrapper.get('[data-test="profile-title"]').element as HTMLInputElement).value).toBe('Typed with no policy')
    // A later good read with still no policy lifts the block.
    ;(api.getPolicy as any).mockResolvedValue({ revision: 0, document: null, yaml: '', health: { state: 'no_policy' } })
    wrapper.findComponent(AssignClientDialog).vm.$emit('assigned')
    await flushPromises()
    await wrapper.get('[data-test="profile-form"]').trigger('submit')
    await flushPromises()
    expect(api.updateProfile).toHaveBeenCalledTimes(1)
  })

  it('a 404 from the policy route after a revision was seen does not reopen the old save path', async () => {
    ;(api.getPolicy as any).mockResolvedValue({ revision: 0, document: null, yaml: '', health: { state: 'no_policy' } })
    const wrapper = await mountEditor()
    await wrapper.get('[data-test="profile-title"]').setValue('Typed before the policy appeared')
    ;(api.getPolicy as any).mockResolvedValue({ revision: 1, document: structuredClone(DOC), yaml: '', health: { state: 'ok', revision: 1 } })
    wrapper.findComponent(AssignClientDialog).vm.$emit('assigned')
    await flushPromises()
    ;(api.getPolicy as any).mockRejectedValue(Object.assign(new Error('not found'), { status: 404 }))
    wrapper.findComponent(AssignClientDialog).vm.$emit('assigned')
    await flushPromises()
    await wrapper.get('[data-test="profile-form"]').trigger('submit')
    await flushPromises()
    expect(api.updateProfile).not.toHaveBeenCalled()
    expect(wrapper.get('[data-test="profile-save-error"]').text()).toContain('Reload')
  })

  it('Retry after a failed read loads the rules of a clean form', async () => {
    ;(api.getProfile as any).mockResolvedValue(VIEW) // the Spec 108 view lists the deny rule
    ;(api.getPolicy as any).mockRejectedValueOnce(Object.assign(new Error('unavailable'), { status: 503 }))
    const wrapper = await mountEditor()
    await wrapper.get('[data-test="policy-load-error"] button').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-test="profile-changed-elsewhere"]').exists()).toBe(false)
    expect(wrapper.findAll('[data-test^="policy-rule-id-"]').map(w => w.text())).toEqual(['deny-1', 'branch', 'future'])
  })

  it('rules with args and when are kept as loaded when another field is saved', async () => {
    // Every matcher shape main accepts, a two-kind matcher the form cannot show,
    // and a CEL condition, in a profile whose title is the only change.
    const rules = [
      { id: 'args-all', effect: 'deny', tools: ['github:push'], description: 'kept', args: {
        branch: { one_of: ['main', 'release'] },
        force: { equals: true, optional: true },
        'repo.name': { matches: '^acme-.*$' },
        size: { min: 1.5 },
        path: { path_prefix: ['/etc', '/var'] },
        title: { max_length: 80 },
        token: { forbid: true },
      }, when: "args.branch != 'dev' && size(args.path) > 0" },
      { id: 'range', effect: 'deny', tools: ['github:x'], args: { n: { min: 1, max: 5 } } },
    ] as any
    const doc = { ...DOC, profiles: { ...DOC.profiles, 'work-ro': { ...DOC.profiles['work-ro'], rules } } }
    ;(api.getPolicy as any).mockResolvedValue({ revision: 7, document: JSON.parse(JSON.stringify(doc)), yaml: '', health: { state: 'ok', revision: 7 } })
    const wrapper = await mountEditor()
    expect(wrapper.findAll('[data-test^="policy-rule-id-"]').map(w => w.text())).toEqual(['args-all', 'range'])
    // The form cannot show a matcher with two kinds: that rule is read-only source.
    expect(wrapper.find('[data-test="policy-rule-readonly-1"]').exists()).toBe(true)
    expect(wrapper.find('[data-test="policy-rule-readonly-0"]').exists()).toBe(false)
    await editTitleAndSave(wrapper)
    ;(api.putPolicy as any).mockResolvedValue({ status: 200, revision: { id: 8 }, label: 'narrowing', warnings: [] })
    confirmButton().click()
    await flushPromises()
    const [sent] = (api.putPolicy as any).mock.calls[0]
    expect(sent).toEqual({ ...doc, profiles: { ...doc.profiles, 'work-ro': { ...doc.profiles['work-ro'], title: 'Work RO 2' } } })
    expect(JSON.stringify(sent.profiles['work-ro'].rules)).toBe(JSON.stringify(rules))
  })

  it('a number the browser cannot hold exactly blocks Save and names its place', async () => {
    // As the core sends it: JSON text, parsed by the browser (9007199254740993 rounds).
    const text = JSON.stringify({ revision: 7, document: DOC, yaml: '', health: { state: 'ok', revision: 7 } })
      .replace('"other":{"servers":["notion"]}', '"other":{"servers":["notion"],"tool_response_limit":9007199254740993}')
    expect(text).toContain('9007199254740993')
    ;(api.getPolicy as any).mockResolvedValue(JSON.parse(text))
    const wrapper = await mountEditor()
    await editTitleAndSave(wrapper)
    expect(api.diffPolicy).not.toHaveBeenCalled()
    expect(api.putPolicy).not.toHaveBeenCalled()
    const err = wrapper.get('[data-test="profile-save-error"]').text()
    expect(err).toContain('/profiles/other/tool_response_limit')
    expect(err).toContain('mcpproxy policy apply')
  })

  it('edits typed while the post-save reload runs stay in the draft', async () => {
    const wrapper = await mountEditor()
    await editTitleAndSave(wrapper)
    ;(api.putPolicy as any).mockResolvedValue({ status: 200, revision: { id: 8 }, label: 'narrowing', warnings: [] })
    let release!: (v: unknown) => void
    ;(api.getPolicy as any).mockReturnValue(new Promise(r => { release = r }))
    confirmButton().click()
    await flushPromises()
    await wrapper.get('#profile-description').setValue('typed during the reload')
    release({ revision: 8, document: { ...DOC, profiles: { ...DOC.profiles, 'work-ro': { ...DOC.profiles['work-ro'], title: 'Work RO 2' } } }, yaml: '', health: { state: 'ok', revision: 8 } })
    await flushPromises()
    expect((wrapper.get('#profile-description').element as HTMLTextAreaElement).value).toBe('typed during the reload')
    expect(wrapper.get('[data-test="profile-save-status"]').text()).toBe('Unsaved changes')
  })

})

describe('policy write requests (T114, T116)', () => {
  afterEach(() => vi.unstubAllGlobals())

  async function realApi() {
    const mod = await vi.importActual<typeof import('@/services/api')>('@/services/api')
    return mod
  }
  function respond(status: number, body: unknown) {
    return vi.fn().mockResolvedValue({ ok: status >= 200 && status < 300, status, statusText: 'x', json: () => Promise.resolve(body) })
  }

  it('PUT /policy carries the base revision in If-Match and reports 202 as a proposal', async () => {
    const { default: real } = await realApi()
    const fetchMock = respond(202, { success: true, data: { proposal: { id: 'pp-1', state: 'pending' } } })
    vi.stubGlobal('fetch', fetchMock)
    const out = await real.putPolicy(DOC, 7)
    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('/api/v1/policy')
    expect(init.method).toBe('PUT')
    expect(init.headers['If-Match']).toBe('"7"')
    expect(JSON.parse(init.body)).toEqual({ document: DOC })
    expect(out).toEqual({ status: 202, proposal: { id: 'pp-1', state: 'pending' } })
  })

  it('a 409 keeps current_revision and a 422 keeps the issues', async () => {
    const { default: real } = await realApi()
    vi.stubGlobal('fetch', respond(409, { error: 'conflict', code: 'revision_conflict', current_revision: 9 }))
    await expect(real.rollbackPolicy(3, 7)).rejects.toMatchObject({ status: 409, code: 'revision_conflict', current_revision: 9 })
    vi.stubGlobal('fetch', respond(422, { error: 'invalid', code: 'policy_invalid', errors: [{ path: '/x', code: 'c', message: 'm' }], warnings: [] }))
    await expect(real.patchPolicyRules([], 7)).rejects.toMatchObject({ status: 422, errors: [{ path: '/x', code: 'c', message: 'm' }] })
  })
})
