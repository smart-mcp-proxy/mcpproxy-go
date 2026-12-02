import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import Services from '@/views/Services.vue'
import api from '@/services/api'
import { useServersStore } from '@/stores/servers'
import type { ServiceView } from '@/types/api'

vi.mock('@/services/api', () => ({
  default: {
    getServices: vi.fn(),
    createService: vi.fn(),
    updateService: vi.fn(),
    deleteService: vi.fn(),
    restartService: vi.fn(),
    getServiceLogs: vi.fn(),
    getServers: vi.fn(async () => ({ success: true, data: { servers: [] } })),
  },
}))

const searxng: ServiceView = {
  name: 'searxng',
  command: 'docker',
  args: ['run', '--rm', '-p', '127.0.0.1:8888:8080', 'docker.io/searxng/searxng'],
  ready_url: 'http://127.0.0.1:8888/healthz',
  used_by: ['search', 'gone'],
  enabled: true,
  unknown_servers: ['gone'],
  status: { name: 'searxng', state: 'running', pid: 42, started_at: new Date().toISOString(), restarts: 0 },
}

async function mountPage() {
  const stub = { template: '<div />' }
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/services', component: Services }, { path: '/servers/:name', component: stub }] })
  await router.push('/services')
  await router.isReady()
  const w = mount(Services, { global: { plugins: [router] }, attachTo: document.body })
  await flushPromises()
  return w
}

describe('Services page', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.mocked(api.getServices).mockReset().mockResolvedValue([searxng])
    vi.mocked(api.createService).mockReset().mockResolvedValue(searxng)
  })

  it('shows each service with its state, command and the servers that use it', async () => {
    const w = await mountPage()
    const card = w.get('[data-test="service-searxng"]')
    expect(card.get('[data-test="service-state"]').text()).toBe('Running')
    expect(card.get('[data-test="service-state-detail"]').text()).toContain('PID 42')
    expect(card.get('[data-test="service-command"]').text()).toBe('docker run --rm -p 127.0.0.1:8888:8080 docker.io/searxng/searxng')
    const usedBy = card.get('[data-test="service-used-by"]')
    expect(usedBy.get('a').attributes('href')).toBe('/servers/search')
    expect(usedBy.text()).toContain('gone (unknown)')
    w.unmount()
  })

  it('offers an example when there is no service yet', async () => {
    vi.mocked(api.getServices).mockResolvedValue([])
    const w = await mountPage()
    expect(w.get('[data-test="services-empty"]').text()).toContain('searxng')
    w.unmount()
  })

  it('adds a service with one argument per line and KEY=value environment', async () => {
    vi.mocked(api.getServices).mockResolvedValue([])
    useServersStore().servers = [{ name: 'search' } as never]
    const w = await mountPage()
    await w.get('[data-test="services-add"]').trigger('click')
    await w.get('[data-test="service-form-name"]').setValue('pf')
    await w.get('[data-test="service-form-command"]').setValue('kubectl')
    await w.get('[data-test="service-form-args"]').setValue('port-forward\r\nsvc/db\n\n5432:5432\n')
    await w.get('[data-test="service-form-env"]').setValue('KUBECONFIG=/a=b')
    await w.get('[data-test="service-form-used-by"] input[value="search"]').setValue(true)
    await w.get('form').trigger('submit')
    await flushPromises()
    expect(api.createService).toHaveBeenCalledWith({
      name: 'pf',
      command: 'kubectl',
      args: ['port-forward', 'svc/db', '5432:5432'],
      env: { KUBECONFIG: '/a=b' },
      working_dir: undefined,
      ready_url: undefined,
      used_by: ['search'],
      enabled: true,
    })
    w.unmount()
  })

  it('refuses an environment line without "="', async () => {
    const w = await mountPage()
    await w.get('[data-test="services-add"]').trigger('click')
    await w.get('[data-test="service-form-name"]').setValue('x')
    await w.get('[data-test="service-form-command"]').setValue('x')
    await w.get('[data-test="service-form-env"]').setValue('NOPE')
    await w.get('form').trigger('submit')
    expect(w.get('[data-test="service-form-error"]').text()).toContain('NOPE')
    expect(api.createService).not.toHaveBeenCalled()
    w.unmount()
  })
})
