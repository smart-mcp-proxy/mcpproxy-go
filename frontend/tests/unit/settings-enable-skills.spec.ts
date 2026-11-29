import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { reactive } from 'vue'

// Skills over MCP (enable_skills) is a plain bool that is on by default, like
// enable_prompts. The General section offers a switch for it right below
// "Expose MCP prompts to clients"; the config document always carries the
// value, and toggling the switch saves it.

const patchConfig = vi.fn(() =>
  Promise.resolve({ success: true, data: { changed_fields: [], requires_restart: false } })
)
vi.mock('@/services/api', () => ({
  default: { patchConfig: (...args: unknown[]) => patchConfig(...args) },
}))
vi.mock('@/stores/system', () => ({ useSystemStore: () => ({ addToast: vi.fn() }) }))

import SettingsSection from '@/components/settings/SettingsSection.vue'
import SettingField from '@/components/settings/SettingField.vue'
import { GENERAL_FIELDS, hydrateConfigState, docsUrl } from '@/views/settings/fields'

const skillsField = () => {
  const f = GENERAL_FIELDS.find((x) => x.key === 'enable_skills')
  if (!f) throw new Error('no enable_skills field in GENERAL_FIELDS')
  return f
}

const toggleChecked = (value: boolean) => {
  const w = mount(SettingField, { props: { field: skillsField(), modelValue: value, dirty: false } })
  return (w.find('[data-test="setting-toggle-enable_skills"]').element as HTMLInputElement).checked
}

describe('Settings > General: Skills over MCP switch', () => {
  beforeEach(() => patchConfig.mockClear())

  it('sits directly below "Expose MCP prompts to clients", like its neighbour', () => {
    const keys = GENERAL_FIELDS.map((f) => f.key)
    expect(keys.indexOf('enable_skills')).toBe(keys.indexOf('enable_prompts') + 1)
    const f = skillsField()
    expect(f.label).toBe('Skills over MCP')
    expect(f.control).toBe('toggle')
    expect(f.docs).toBe('/features/skills')
    expect(docsUrl(f.docs)).toContain('/features/skills')
    // enable_skills is hot-reloadable (RefreshSkillsAvailability): no restart badge.
    expect(f.restart).toBeFalsy()
    // Review depends on the trust mode and the quarantine setting.
    expect(f.help).toMatch(/trust mode/)
    expect(f.help).toMatch(/quarantine/)
  })

  it('shows on for enable_skills: true and off for false', () => {
    expect(toggleChecked(hydrateConfigState({ enable_skills: true }).working.enable_skills)).toBe(true)
    expect(toggleChecked(hydrateConfigState({ enable_skills: false }).working.enable_skills)).toBe(false)
  })

  async function saveAfter(cfg: any, edit: (rw: any) => void) {
    const { working, original } = hydrateConfigState(cfg)
    const rw = reactive(working)
    const w = mount(SettingsSection, {
      props: { sectionId: 'general', fields: GENERAL_FIELDS, working: rw, original: reactive(original) },
    })
    edit(rw)
    await flushPromises()
    await w.find('[data-test="settings-apply-general"]').trigger('click')
    await flushPromises()
    expect(patchConfig).toHaveBeenCalledTimes(1)
    return patchConfig.mock.calls[0][0] as Record<string, unknown>
  }

  it('turning the switch off saves enable_skills: false', async () => {
    expect(await saveAfter({ enable_prompts: true, enable_skills: true }, (rw) => (rw.enable_skills = false))).toEqual({ enable_skills: false })
  })

  it('turning the switch on saves enable_skills: true', async () => {
    expect(await saveAfter({ enable_prompts: true, enable_skills: false }, (rw) => (rw.enable_skills = true))).toEqual({ enable_skills: true })
  })

  it('saving another General field sends only that field', async () => {
    expect(await saveAfter({ enable_prompts: true, enable_skills: true }, (rw) => (rw.enable_prompts = false))).toEqual({ enable_prompts: false })
  })
})
