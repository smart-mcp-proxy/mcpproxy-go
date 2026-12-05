import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import ServerOAuthCard from '@/components/ServerOAuthCard.vue'
import type { Server } from '@/types'

const status = (server: Partial<Server>) => {
  const pinia = createPinia()
  setActivePinia(pinia)
  const w = mount(ServerOAuthCard, {
    props: { server: { name: 'o', protocol: 'http', url: 'https://example.com/mcp', enabled: true, oauth: { token_valid: true }, ...server } as Server },
    global: { plugins: [pinia] },
  })
  const text = w.find('[data-test="server-oauth-state"]').text()
  w.unmount()
  return text
}

describe('ServerOAuthCard sign-in status', () => {
  it('says the sign-in is refused when the server rejects a stored token', () => {
    expect(status({ authenticated: true, oauth_status: 'authenticated' })).toContain('Signed in')
    const refused = status({ authenticated: true, oauth_status: 'error' })
    expect(refused).toContain('Refused by the server')
    expect(refused).not.toContain('Signed in')
    expect(status({ authenticated: false, oauth_status: 'error' })).toContain('Not signed in')
  })
})
