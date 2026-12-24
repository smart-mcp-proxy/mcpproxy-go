import { describe, it, expect, beforeEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import Secrets from '@/views/Secrets.vue'
import api from '@/services/api'

vi.mock('@/services/api', () => ({
  default: {
    getConfigSecrets: vi.fn(),
    runMigrationAnalysis: vi.fn(),
    setSecret: vi.fn(),
    deleteSecret: vi.fn(),
  },
}))

const secret = (name: string, isSet: boolean | null) => ({
  secret_ref: { name, original: `\${keyring:${name}}`, type: 'keyring' },
  is_set: isSet,
})

async function mountWithSecrets(
  secrets: ReturnType<typeof secret>[],
  keyringReason = '',
  keyringAvailable = true,
) {
  ;(api.getConfigSecrets as any).mockResolvedValue({
    success: true,
    data: {
      secrets,
      environment_vars: [],
      total_secrets: secrets.length,
      total_env_vars: 0,
      keyring_available: keyringAvailable,
      keyring_reason: keyringReason,
    },
  })
  const wrapper = mount(Secrets, { attachTo: document.body })
  await vi.advanceTimersByTimeAsync(150)
  await flushPromises()
  return wrapper
}

describe('Secrets page keyring status tri-state', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.useFakeTimers()
    ;(api.getConfigSecrets as any).mockReset()
  })

  it('does not offer Add Value for a locked or unknown credential', async () => {
    const wrapper = await mountWithSecrets(
      [secret('present', true), secret('missing', false), secret('locked', null)],
      'the OS keyring is locked',
    )

    const cards = wrapper.findAll('.card')
    expect(cards).toHaveLength(3)

    const byName = Object.fromEntries(
      cards.map((card) => [card.find('h3').text(), card]),
    )

    expect(byName.present.text()).toContain('✓ Set')
    expect(byName.present.findAll('button').some((b) => b.text().includes('Update'))).toBe(true)
    expect(byName.present.findAll('button').some((b) => b.text().includes('Remove'))).toBe(true)

    expect(byName.missing.text()).toContain('✗ Missing')
    expect(byName.missing.findAll('button').some((b) => b.text().includes('Add Value'))).toBe(true)
    expect(byName.missing.findAll('button').some((b) => b.text().includes('Update'))).toBe(false)

    const lockedCard = byName.locked
    expect(lockedCard.text()).toContain('Cannot tell')
    expect(lockedCard.text()).toContain('the OS keyring is locked')
    expect(lockedCard.text()).not.toContain('✗ Missing')
    expect(lockedCard.findAll('button').some((b) => b.text().includes('Add Value'))).toBe(false)
    expect(lockedCard.findAll('button').some((b) => b.text().includes('Update'))).toBe(false)
    expect(lockedCard.findAll('button').some((b) => b.text().includes('Remove'))).toBe(false)
    expect(lockedCard.find('.badge-warning').attributes('title')).toBe('the OS keyring is locked')

    const missingFilter = wrapper.findAll('button').find((b) => b.text().includes('Missing ('))
    expect(missingFilter?.text()).toContain('Missing (1)')
    await missingFilter?.trigger('click')
    await flushPromises()
    expect(wrapper.findAll('.card')).toHaveLength(1)
    expect(wrapper.find('.card h3').text()).toBe('missing')

    wrapper.unmount()
  })

  it('uses a neutral explanation when the server sends no keyring reason', async () => {
    const wrapper = await mountWithSecrets([secret('unknown', null)], '')

    const card = wrapper.find('.card')
    expect(card.text()).toContain('The keyring state could not be determined without an interactive prompt.')
    expect(card.find('.badge-warning').attributes('title')).toContain('could not be determined')

    wrapper.unmount()
  })

  it('disables every write entry point when the status probe says unavailable', async () => {
    const wrapper = await mountWithSecrets(
      [secret('missing', false)],
      'no display session (Secret Service needs an X11 or Wayland session)',
      false,
    )

    expect(wrapper.find('[data-test="secrets-add-button"]').attributes('disabled')).toBeDefined()
    const card = wrapper.find('.card')
    expect(card.findAll('button').some((b) => b.text().includes('Add Value'))).toBe(false)
    expect(wrapper.text()).toContain('no display session')

    wrapper.unmount()
  })

  it('disables the empty-state Add CTA when the keyring is unavailable', async () => {
    const wrapper = await mountWithSecrets([], 'the OS keyring is locked', false)

    expect(wrapper.find('[data-test="secrets-empty-add-button"]').attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-test="secrets-add-button"]').attributes('disabled')).toBeDefined()

    wrapper.unmount()
  })
})
