import { describe, expect, it, vi, beforeEach } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

vi.mock('@/services/api', () => ({ default: { renameServer: vi.fn() } }))

import api from '@/services/api'
import RenameServerDialog from '@/components/RenameServerDialog.vue'

const renameServer = api.renameServer as unknown as ReturnType<typeof vi.fn>

function mountDialog() {
  const wrapper = mount(RenameServerDialog, {
    props: { open: false, serverName: 'gh' },
    global: { stubs: { BaseDialog: { template: '<div><slot /></div>' } } },
  })
  return wrapper
}

describe('RenameServerDialog', () => {
  beforeEach(() => renameServer.mockReset())

  it('prefills the current name and posts the new one', async () => {
    renameServer.mockResolvedValue({ from: 'gh', to: 'github', moved: {}, purged: {}, profiles: [] })
    const wrapper = mountDialog()
    await wrapper.setProps({ open: true })
    const input = wrapper.get('[data-test="server-rename-input"]')
    expect((input.element as HTMLInputElement).value).toBe('gh')
    expect(wrapper.get('[data-test="server-rename-submit"]').attributes('disabled')).toBeDefined()

    await input.setValue('github')
    expect(wrapper.text()).toContain('github:<tool>')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(renameServer).toHaveBeenCalledWith('gh', 'github')
    expect(wrapper.emitted('renamed')?.[0]).toEqual(['github'])
  })

  it('shows the refusal next to the field and does not emit renamed', async () => {
    renameServer.mockRejectedValueOnce(new Error("server 'github' already exists"))
    const wrapper = mountDialog()
    await wrapper.setProps({ open: true })
    await wrapper.get('[data-test="server-rename-input"]').setValue('github')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(wrapper.get('[data-test="server-rename-error"]').text()).toContain('already exists')
    expect(wrapper.get('[data-test="server-rename-input"]').attributes('aria-invalid')).toBe('true')
    expect(wrapper.emitted('renamed')).toBeUndefined()
  })
})
