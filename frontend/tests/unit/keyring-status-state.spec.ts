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

type SecretState = 'set' | 'missing' | 'unknown'

const secret = (name: string, state: SecretState) => ({
  secret_ref: { name, original: `\${keyring:${name}}`, type: 'keyring' },
  // New wire protocol keeps is_set boolean for old clients and adds state.
  is_set: state === 'set',
  state,
})

const legacySecret = (name: string, isSet: boolean) => ({
  secret_ref: { name, original: `\${keyring:${name}}`, type: 'keyring' },
  is_set: isSet,
})

const rawSecret = (name: string, fields: Record<string, unknown>) => ({
  secret_ref: { name, original: `\${keyring:${name}}`, type: 'keyring' },
  ...fields,
})

async function mountWithSecrets(
  secrets: Array<ReturnType<typeof secret> | ReturnType<typeof legacySecret> | ReturnType<typeof rawSecret>>,
  options: { writeReason?: string; readReason?: string; writeAvailable?: boolean; readAvailable?: boolean } = {},
) {
  const {
    writeReason = '',
    readReason = '',
    writeAvailable = true,
    readAvailable = true,
  } = options
  ;(api.getConfigSecrets as any).mockResolvedValue({
    success: true,
    data: {
      secrets,
      environment_vars: [],
      total_secrets: secrets.length,
      total_env_vars: 0,
      keyring_available: writeAvailable,
      keyring_reason: writeReason,
      keyring_read_available: readAvailable,
      keyring_read_reason: readReason,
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
      [secret('present', 'set'), secret('missing', 'missing'), secret('locked', 'unknown')],
      { readReason: 'the OS keyring is locked' },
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

  it('uses a neutral explanation when the server sends no read reason', async () => {
    const wrapper = await mountWithSecrets([secret('unknown', 'unknown')])

    const card = wrapper.find('.card')
    expect(card.text()).toContain('The keyring state could not be determined without an interactive prompt.')
    expect(card.find('.badge-warning').attributes('title')).toContain('could not be determined')

    wrapper.unmount()
  })

  it('keeps readable macOS entries visible while the write gate disables actions', async () => {
    const writeReason = 'OS keychain writes require opting in on macOS outside the tray app'
    const wrapper = await mountWithSecrets(
      [secret('present', 'set'), secret('missing', 'missing')],
      { writeReason, writeAvailable: false },
    )

    const cards = wrapper.findAll('.card')
    expect(cards[0].text()).toContain('✓ Set')
    expect(cards[1].text()).toContain('✗ Missing')
    expect(wrapper.find('[data-test="secrets-add-button"]').attributes('disabled')).toBeDefined()
    const updateButton = cards[0].findAll('button').find((b) => b.text().includes('Update'))
    const addButton = cards[1].findAll('button').find((b) => b.text().includes('Add Value'))
    expect(updateButton?.attributes('disabled')).toBeDefined()
    expect(updateButton?.attributes('title')).toBe(writeReason)
    expect(addButton?.attributes('disabled')).toBeDefined()
    expect(addButton?.attributes('title')).toBe(writeReason)

    wrapper.unmount()
  })

  it('keeps page-level Add enabled when the read probe is unavailable but writes can be attempted', async () => {
    const wrapper = await mountWithSecrets(
      [secret('locked', 'unknown')],
      { writeAvailable: true, readAvailable: false, readReason: 'no OS keyring service is available on this session' },
    )

    expect(wrapper.find('[data-test="secrets-add-button"]').attributes('disabled')).toBeUndefined()
    const card = wrapper.find('.card')
    expect(card.findAll('button').some((b) => b.text().includes('Add Value'))).toBe(false)

    wrapper.unmount()
  })

  it('shows the write reason on write controls and the read reason on unknown rows', async () => {
    const writeReason = 'OS keychain writes require opting in on macOS outside the tray app'
    const readReason = 'the OS keyring is locked'
    const wrapper = await mountWithSecrets(
      [secret('locked', 'unknown')],
      { writeAvailable: false, writeReason, readAvailable: false, readReason },
    )

    expect(wrapper.find('[data-test="secrets-add-button"]').attributes('title')).toBe(writeReason)
    expect(wrapper.find('.alert').text()).toContain(writeReason)
    expect(wrapper.find('.badge-warning').attributes('title')).toBe(readReason)
    expect(wrapper.find('.card').text()).toContain(readReason)
    expect(wrapper.find('.alert').text()).not.toContain(readReason)

    wrapper.unmount()
  })

  it('treats null or unrecognized state values as unknown rather than missing', async () => {
    const wrapper = await mountWithSecrets([
      rawSecret('null-state', { is_set: null }),
      rawSecret('bad-state', { is_set: false, state: 'legacy' }),
    ])

    const cards = wrapper.findAll('.card')
    expect(cards).toHaveLength(2)
    for (const card of cards) {
      expect(card.text()).toContain('Cannot tell')
      expect(card.text()).not.toContain('✗ Missing')
      expect(card.findAll('button').some((b) => b.text().includes('Add Value'))).toBe(false)
    }

    wrapper.unmount()
  })

  it('decodes old boolean-only responses as missing or set', async () => {
    const wrapper = await mountWithSecrets([legacySecret('old-missing', false), legacySecret('old-set', true)])

    const cards = wrapper.findAll('.card')
    expect(cards[0].text()).toContain('✗ Missing')
    expect(cards[1].text()).toContain('✓ Set')
    expect(cards[0].findAll('button').some((b) => b.text().includes('Add Value'))).toBe(true)

    wrapper.unmount()
  })

  it('disables every write entry point when the write gate refuses', async () => {
    const writeReason = 'no display session (Secret Service needs an X11 or Wayland session)'
    const wrapper = await mountWithSecrets(
      [secret('missing', 'missing')],
      { writeReason, writeAvailable: false },
    )

    expect(wrapper.find('[data-test="secrets-add-button"]').attributes('disabled')).toBeDefined()
    const addButton = wrapper.find('.card').findAll('button').find((b) => b.text().includes('Add Value'))
    expect(addButton?.attributes('disabled')).toBeDefined()
    expect(addButton?.attributes('title')).toBe(writeReason)
    expect(wrapper.text()).toContain('no display session')

    wrapper.unmount()
  })

  it('disables the empty-state Add CTA when the write gate refuses', async () => {
    const wrapper = await mountWithSecrets([], { writeReason: 'headless', writeAvailable: false })

    expect(wrapper.find('[data-test="secrets-empty-add-button"]').attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-test="secrets-add-button"]').attributes('disabled')).toBeDefined()

    wrapper.unmount()
  })
})
