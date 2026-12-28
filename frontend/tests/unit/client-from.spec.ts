import { beforeEach, describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import ClientsTable from '@/components/clients/ClientsTable.vue'
import ClientManagePanel from '@/components/clients/ClientManagePanel.vue'
import SessionConnections from '@/components/activity/SessionConnections.vue'
import { clientFrom } from '@/utils/clientFrom'
import { makeClient } from './fixtures/profiles108i'

// Spec 145 FR-056 / Spec 134 FR-060: where a client connects from. The address a
// proxy reports is always shown with the header that reported it.

const reported = { kind: 'forwarded', address: '203.0.113.7', header: 'CF-Connecting-IP' } as const
const router = () => createRouter({ history: createMemoryHistory(), routes: ['activity', 'clients', 'tools', 'tokens', 'usage'].map(name => ({ path: `/${name}`, name, component: { template: '<div />' } })) })
const session = { id: 'sess-1234567890ab', status: 'active', start_time: '2026-12-23T10:00:00Z', last_activity: '2026-12-23T10:00:00Z', tool_call_count: 0, total_tokens: 0, client_name: 'claude-code' } as const

beforeEach(() => setActivePinia(createPinia()))

describe('clientFrom', () => {
  it.each([
    [undefined, '—', ''],
    [null, '—', ''],
    [{ kind: 'local' }, 'Local', ''],
    [{ kind: 'proxy' }, 'Local proxy', 'address not trusted'],
    [{ kind: 'network', address: '192.168.1.20' }, '192.168.1.20', 'direct'],
    [reported, '203.0.113.7', 'reported by CF-Connecting-IP'],
    [{ kind: 'forwarded' }, 'Remote', 'address not reported'],
    // A proxy that reports loopback is still a proxy: never "Local".
    [{ kind: 'forwarded', address: '127.0.0.1', header: 'X-Forwarded-For' }, '127.0.0.1', 'reported by X-Forwarded-For'],
    [{ kind: 'from-a-newer-core', address: '1.2.3.4' }, '—', ''],
  ])('%j', (from, text, note) => {
    expect(clientFrom(from as never)).toMatchObject({ text, note })
  })
})

describe('where it is shown', () => {
  it('the Clients table has a From column before Last seen', () => {
    const wrapper = mount(ClientsTable, { props: { clients: [makeClient('cursor', { from: reported }), makeClient('codex')], errors: { codex: new Error('x') } }, global: { plugins: [router()] } })
    expect(wrapper.findAll('thead th').map(th => th.text())).toEqual(['Client', 'State', 'Reach', 'From', 'Last seen', 'Actions'])
    expect(wrapper.get('[data-test="client-from-cursor"]').text()).toMatch(/203\.0\.113\.7\s*reported by CF-Connecting-IP/)
    expect(wrapper.get('[data-test="client-from-codex"]').text()).toContain('Not recorded')
    expect(wrapper.get('[data-test="client-row-error-codex"] td').attributes('colspan')).toBe('6')
  })

  it('Manage says it under How it connects, and says when nothing was recorded', () => {
    const at = (from?: unknown) => mount(ClientManagePanel, { props: { client: makeClient('cursor', { from } as never) }, global: { plugins: [router()], stubs: { ClientBindingControls: true, ClientCredentials: true, ProfileChip: true, CredentialLifecycle: true } } })
    const text = at(reported).get('[data-test="client-manage-connect-cursor"] [data-test="client-manage-from-cursor"]').text()
    expect(text).toContain('203.0.113.7')
    expect(text).toContain('reported by CF-Connecting-IP')
    expect(at().get('[data-test="client-manage-from-cursor"]').text()).toContain('Not recorded')
  })

  it('a client connection row shows it, and a row recorded before this shows nothing', () => {
    const wrapper = mount(SessionConnections, { props: { sessions: [{ ...session, from: reported }, { ...session, id: 'sess-old-000000' }] }, global: { plugins: [router()] } })
    const cells = wrapper.findAll('[data-test="sessions-from"]')
    expect(cells).toHaveLength(1)
    expect(cells[0].text()).toContain('203.0.113.7')
    expect(cells[0].text()).toContain('reported by CF-Connecting-IP')
  })
})
