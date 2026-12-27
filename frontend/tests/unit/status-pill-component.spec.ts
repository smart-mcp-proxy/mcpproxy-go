import { describe, it, expect } from 'vitest'
import { mount } from '@vue/test-utils'
import StatusPill from '@/components/StatusPill.vue'

describe('StatusPill', () => {
  it('renders a sleeping server from its health status, not as an outage', () => {
    // Spec 144 FR-025: a sleeping server reports health.status "sleeping" and
    // level "healthy". The pill must show that status and must never colour it
    // as an error (it is disconnected on purpose).
    const wrapper = mount(StatusPill, { props: { status: 'sleeping', level: 'healthy' } })

    expect(wrapper.text().toLowerCase()).toContain('sleeping')
    expect(wrapper.attributes('data-tone')).not.toBe('error')
  })

  it('has no separate sleeping override: an error status stays an error', () => {
    // The old marker was a `sleeping` prop that owned the pill. It is gone;
    // a stray attribute must not change what the health status says.
    const wrapper = mount(StatusPill, {
      props: { status: 'error', level: 'unhealthy' },
      attrs: { sleeping: 'true' },
    })

    expect(wrapper.text()).toBe('Error')
    expect(wrapper.attributes('data-tone')).toBe('error')
  })

  it('renders nothing without a status', () => {
    const wrapper = mount(StatusPill, { props: {} })

    expect(wrapper.find('[data-test="status-pill"]').exists()).toBe(false)
  })
})
