import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import Services from '@/views/Services.vue'
import api from '@/services/api'
import type { ServiceView } from '@/types/api'

vi.mock('@/services/api', () => ({
  default: {
    getServices: vi.fn(),
    createService: vi.fn(),
    updateService: vi.fn(),
    deleteService: vi.fn(),
    restartService: vi.fn(),
    getServiceLogs: vi.fn(),
    inspectServiceImage: vi.fn(),
  },
}))

const searxng: ServiceView = {
  name: 'searxng',
  command: 'docker',
  args: ['run', '--rm', '-p', '127.0.0.1:8888:8080', 'docker.io/searxng/searxng'],
  ready_url: 'http://127.0.0.1:8888/healthz',
  used_by: ['search'],
  enabled: true,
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
    w.unmount()
  })

  it('offers an example when there is no service yet', async () => {
    vi.mocked(api.getServices).mockResolvedValue([])
    const w = await mountPage()
    expect(w.get('[data-test="services-empty"]').text()).toContain('docker.io/qdrant/qdrant')
    w.unmount()
  })

  it('adds a service with one argument per line and KEY=value environment', async () => {
    vi.mocked(api.getServices).mockResolvedValue([])
    const w = await mountPage()
    await w.get('[data-test="services-add"]').trigger('click')
    await w.get('[data-test="service-form-kind-command"]').setValue(true)
    await w.get('[data-test="service-form-name"]').setValue('pf')
    await w.get('[data-test="service-form-command"]').setValue('kubectl')
    await w.get('[data-test="service-form-args"]').setValue('port-forward\r\nsvc/db\n\n5432:5432\n')
    await w.get('[data-test="service-form-env"]').setValue('KUBECONFIG=/a=b')
    await w.get('form').trigger('submit')
    await flushPromises()
    expect(api.createService).toHaveBeenCalledWith({
      name: 'pf',
      command: 'kubectl',
      args: ['port-forward', 'svc/db', '5432:5432'],
      env: { KUBECONFIG: '/a=b' },
      working_dir: undefined,
      ready_url: undefined,
      enabled: true,
    })
    w.unmount()
  })

  it('saves always_on from the form and keeps it when the service is toggled', async () => {
    const pf: ServiceView = { ...searxng, name: 'pf', used_by: [], always_on: true }
    vi.mocked(api.getServices).mockResolvedValue([pf])
    vi.mocked(api.updateService).mockReset().mockResolvedValue(pf)
    const w = await mountPage()
    const card = w.get('[data-test="service-pf"]')
    expect(card.get('[data-test="service-used-by-none"]').text()).toContain('always on')
    expect(card.find('[data-test="service-always-on"]').exists()).toBe(true)

    await card.get('[data-test="service-enabled"]').setValue(false)
    await flushPromises()
    expect(vi.mocked(api.updateService).mock.calls[0][1]).toMatchObject({ enabled: false, always_on: true })

    await w.get('[data-test="services-add"]').trigger('click')
    await w.get('[data-test="service-form-kind-command"]').setValue(true)
    await w.get('[data-test="service-form-name"]').setValue('tunnel')
    await w.get('[data-test="service-form-command"]').setValue('ssh')
    await w.get('[data-test="service-form-always-on"]').setValue(true)
    await w.get('form').trigger('submit')
    await flushPromises()
    expect(vi.mocked(api.createService).mock.calls[0][0]).toMatchObject({ name: 'tunnel', always_on: true })
    w.unmount()
  })

  it('does not say a disabled always-on service runs', async () => {
    vi.mocked(api.getServices).mockResolvedValue([{ ...searxng, used_by: [], always_on: true, enabled: false, status: { name: 'searxng', state: 'disabled', restarts: 0 } }])
    const w = await mountPage()
    expect(w.get('[data-test="service-used-by-none"]').text()).toContain('does not run')
    w.unmount()
  })

  it('refuses an environment line without "="', async () => {
    const w = await mountPage()
    await w.get('[data-test="services-add"]').trigger('click')
    await w.get('[data-test="service-form-kind-command"]').setValue(true)
    await w.get('[data-test="service-form-name"]').setValue('x')
    await w.get('[data-test="service-form-command"]').setValue('x')
    await w.get('[data-test="service-form-env"]').setValue('NOPE')
    await w.get('form').trigger('submit')
    expect(w.get('[data-test="service-form-error"]').text()).toContain('NOPE')
    expect(api.createService).not.toHaveBeenCalled()
    w.unmount()
  })
  it('shows and edits what a service starts after, and keeps it on a toggle', async () => {
    const db: ServiceView = { name: 'db', command: 'docker', used_by: [], needed_by: ['api'], enabled: true, status: { name: 'db', state: 'starting', restarts: 0 } }
    const api_: ServiceView = { name: 'api', command: 'docker', used_by: ['search'], depends_on: ['db'], enabled: true, status: { name: 'api', state: 'starting', restarts: 0, waiting_for: 'db' } }
    vi.mocked(api.getServices).mockResolvedValue([searxng, db, api_])
    vi.mocked(api.updateService).mockReset().mockResolvedValue(api_)
    const w = await mountPage()

    const card = w.get('[data-test="service-api"]')
    expect(card.get('[data-test="service-state-detail"]').text()).toBe('Waiting for the service db to run first')
    // The API refuses to restart a start held for another service.
    expect(card.get('[data-test="service-restart"]').attributes('disabled')).toBeDefined()
    expect(w.get('[data-test="service-db"]').get('[data-test="service-restart"]').attributes('disabled')).toBeUndefined()
    expect(card.get('[data-test="service-depends-on"]').text()).toBe('db')
    expect(w.get('[data-test="service-db"]').get('[data-test="service-needed-by-api"]').text()).toBe('service api')

    await card.get('[data-test="service-enabled"]').setValue(false)
    await flushPromises()
    expect(vi.mocked(api.updateService).mock.calls[0][1]).toMatchObject({ enabled: false, depends_on: ['db'] })

    // Ticked out of order, saved in config order; a service never lists itself.
    await card.get('[data-test="service-edit"]').trigger('click')
    expect(w.find('[data-test="service-form-depends-on-api"]').exists()).toBe(false)
    await w.get('[data-test="service-form-depends-on-db"]').setValue(false)
    await w.get('[data-test="service-form-depends-on-db"]').setValue(true)
    await w.get('[data-test="service-form-depends-on-searxng"]').setValue(true)
    await w.get('form').trigger('submit')
    await flushPromises()
    expect(vi.mocked(api.updateService).mock.calls[1][1]).toMatchObject({ name: 'api', depends_on: ['searxng', 'db'] })

    // db can't be deleted while api starts after it.
    await w.get('[data-test="service-db"]').get('[data-test="service-delete"]').trigger('click')
    expect(w.get('[data-test="service-delete-needed-by"]').text()).toContain('api starts after it')
    expect(w.get('[data-test="service-delete-confirm"]').attributes('disabled')).toBeDefined()
    w.unmount()
  })

  it('adds a container image service, with its ports read from the image', async () => {
    vi.mocked(api.getServices).mockResolvedValue([])
    vi.mocked(api.inspectServiceImage).mockReset().mockResolvedValue({ ports: ['6333/tcp', '6334/tcp'], health_check_known: true })
    const w = await mountPage()
    await w.get('[data-test="services-add"]').trigger('click')
    // A new service starts on the container form.
    expect((w.get('[data-test="service-form-kind-image"]').element as HTMLInputElement).checked).toBe(true)
    expect(w.find('[data-test="service-form-command"]').exists()).toBe(false)
    await w.get('[data-test="service-form-name"]').setValue('qdrant')
    await w.get('[data-test="service-form-image"]').setValue('docker.io/qdrant/qdrant')
    await w.get('[data-test="service-form-inspect"]').trigger('click')
    await flushPromises()
    expect(api.inspectServiceImage).toHaveBeenCalledWith('docker.io/qdrant/qdrant')
    expect((w.get('[data-test="service-form-ports"]').element as HTMLTextAreaElement).value).toBe('6333\n6334')
    expect(w.get('[data-test="service-form-image-note"]').text()).toContain('no health check')
    await w.get('[data-test="service-form-volumes"]').setValue('qdrant-data:/qdrant/storage')
    await w.get('form').trigger('submit')
    await flushPromises()
    const cfg = vi.mocked(api.createService).mock.calls[0][0]
    expect(cfg).toMatchObject({ name: 'qdrant', image: 'docker.io/qdrant/qdrant', ports: ['6333', '6334'], volumes: ['qdrant-data:/qdrant/storage'] })
    expect(cfg.command).toBeUndefined()
    w.unmount()
  })

  it('drops a Read image answer that arrives after the editor was reopened for another service', async () => {
    const a: ServiceView = { name: 'a', image: 'docker.io/x/same', ports: [], used_by: [], enabled: true, status: { name: 'a', state: 'running', restarts: 0 } }
    const b: ServiceView = { name: 'b', image: 'docker.io/x/same', ports: [], used_by: [], enabled: true, status: { name: 'b', state: 'running', restarts: 0 } }
    vi.mocked(api.getServices).mockResolvedValue([a, b])
    let answer: (v: { ports: string[]; health_check_known: boolean }) => void = () => {}
    vi.mocked(api.inspectServiceImage).mockReset().mockReturnValue(new Promise(resolve => { answer = resolve }))
    const w = await mountPage()
    await w.get('[data-test="service-a"]').get('[data-test="service-edit"]').trigger('click')
    await w.get('[data-test="service-form-inspect"]').trigger('click')
    // Cancel, open the other service (same image), then the first answer lands.
    await w.get('[data-test="service-b"]').get('[data-test="service-edit"]').trigger('click')
    answer({ ports: ['9999/tcp'], health_check_known: true })
    await flushPromises()
    expect((w.get('[data-test="service-form-ports"]').element as HTMLTextAreaElement).value).toBe('')
    expect(w.find('[data-test="service-form-image-note"]').exists()).toBe(false)
    w.unmount()
  })

  it('shows an image service and keeps its image fields on a toggle', async () => {
    const qdrant: ServiceView = {
      name: 'qdrant', image: 'docker.io/qdrant/qdrant', args: ['./entrypoint.sh'], ports: ['6333'], volumes: ['q:/qdrant/storage'], health_cmd: 'true',
      used_by: ['memory'], enabled: true, status: { name: 'qdrant', state: 'starting', restarts: 0 },
    }
    vi.mocked(api.getServices).mockResolvedValue([qdrant])
    vi.mocked(api.updateService).mockReset().mockResolvedValue(qdrant)
    const w = await mountPage()
    const card = w.get('[data-test="service-qdrant"]')
    expect(card.get('[data-test="service-command"]').text()).toBe('docker.io/qdrant/qdrant ./entrypoint.sh')
    expect(card.get('[data-test="service-ports"]').text()).toBe('6333')
    expect(card.get('[data-test="service-ready-when"]').text()).toBe('true succeeds in the container')
    expect(card.get('[data-test="service-state-detail"]').text()).toContain('Waiting for the container to be ready')
    await card.get('[data-test="service-enabled"]').setValue(false)
    await flushPromises()
    expect(vi.mocked(api.updateService).mock.calls[0][1]).toMatchObject({ enabled: false, image: 'docker.io/qdrant/qdrant', ports: ['6333'], volumes: ['q:/qdrant/storage'], health_cmd: 'true' })

    // Switched to a command, it sends its own args and none of the image fields.
    await card.get('[data-test="service-edit"]').trigger('click')
    const args = () => (w.get('[data-test="service-form-args"]').element as HTMLTextAreaElement).value
    expect(args()).toBe('./entrypoint.sh')
    await w.get('[data-test="service-form-kind-command"]').setValue(true)
    expect(args()).toBe('') // the container's command is not the program's arguments
    await w.get('[data-test="service-form-kind-image"]').setValue(true)
    expect(args()).toBe('./entrypoint.sh')
    await w.get('[data-test="service-form-kind-command"]').setValue(true)
    await w.get('[data-test="service-form-command"]').setValue('qdrant')
    await w.get('form').trigger('submit')
    await flushPromises()
    const cfg = vi.mocked(api.updateService).mock.calls[1][1]
    expect(cfg).toMatchObject({ command: 'qdrant', args: [] })
    expect(cfg.image ?? cfg.ports ?? cfg.volumes ?? cfg.health_cmd).toBeUndefined()
    w.unmount()
  })
})
