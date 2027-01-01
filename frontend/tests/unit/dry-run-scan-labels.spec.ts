import { describe, it, expect, beforeEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createRouter, createMemoryHistory } from 'vue-router'
import Security from '@/views/Security.vue'
import ScanReport from '@/views/ScanReport.vue'
import api from '@/services/api'

vi.mock('@/services/api', () => ({
  default: {
    listScanners: vi.fn(),
    getSecurityOverview: vi.fn(),
    getConfig: vi.fn(),
    getServers: vi.fn(),
    listScanHistory: vi.fn(),
    getQueueProgress: vi.fn(),
    getScanReportByJobId: vi.fn(),
    getScanFiles: vi.fn(),
  },
}))

const mockedApi = vi.mocked(api)

function makeRouter() {
  return createRouter({
    history: createMemoryHistory(),
    routes: [
      { path: '/', name: 'home', component: { template: '<div>Home</div>' } },
      { path: '/review', name: 'review', component: { template: '<div>Review</div>' } },
      { path: '/servers/:serverName', name: 'server-detail', component: { template: '<div>Server</div>' } },
      { path: '/security/scans/:jobId', name: 'scan-report', component: { template: '<div>Report</div>' } },
    ],
  })
}

describe('Dry run labels on Security history and ScanReport views', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.clearAllMocks()
    mockedApi.listScanners.mockResolvedValue({ success: true, data: [] })
    mockedApi.getSecurityOverview.mockResolvedValue({
      success: true,
      data: { scanners_installed: 1, scanners_enabled: 1, total_scans: 2, active_scans: 0, findings_by_severity: {} },
    })
    mockedApi.getConfig.mockResolvedValue({ success: true, data: { config: {} } })
    mockedApi.getServers.mockResolvedValue({ success: true, data: { servers: [] } })
    mockedApi.getQueueProgress.mockResolvedValue({ success: true, data: { status: 'idle' } })
  })

  it('marks dry-run rows and leaves real scans unmarked in Security scan history', async () => {
    mockedApi.listScanHistory.mockResolvedValue({
      success: true,
      data: {
        total: 2,
        scans: [
          {
            id: 'scan-dry-1',
            server_name: 'dry-server',
            status: 'completed',
            scan_pass: 1,
            started_at: '2027-01-01T00:00:00Z',
            findings_count: 0,
            risk_score: 0,
            scanners: ['mcp-scan'],
            dry_run: true,
          },
          {
            id: 'scan-real-1',
            server_name: 'real-server',
            status: 'completed',
            scan_pass: 1,
            started_at: '2026-12-31T23:00:00Z',
            findings_count: 2,
            risk_score: 80,
            scanners: ['mcp-scan'],
            dry_run: false,
          },
        ],
      },
    })

    const router = makeRouter()
    await router.push('/')
    await router.isReady()

    const wrapper = mount(Security, {
      global: { plugins: [router] },
    })
    await flushPromises()

    const rows = wrapper.findAll('tbody tr')
    expect(rows).toHaveLength(2)

    const dryRow = rows[0]
    expect(dryRow.text()).toContain('dry-server')
    expect(dryRow.find('[data-testid="dry-run-badge"]').text()).toBe('Dry run')
    expect(dryRow.find('[data-testid="dry-run-note"]').text()).toContain('Does not affect approval')

    const realRow = rows[1]
    expect(realRow.text()).toContain('real-server')
    expect(realRow.find('[data-testid="dry-run-badge"]').exists()).toBe(false)
    expect(realRow.find('[data-testid="dry-run-note"]').exists()).toBe(false)
  })

  it('shows the Dry run badge and notice on ScanReport for a dry-run scan', async () => {
    mockedApi.getScanReportByJobId.mockResolvedValue({
      success: true,
      data: {
        job_id: 'scan-dry-1',
        server_name: 'dry-server',
        findings: [],
        risk_score: 0,
        verdict: 'clean',
        scanned_at: '2027-01-01T00:00:00Z',
        scanners_run: 1,
        scanners_failed: 0,
        scanners_total: 1,
        scan_complete: true,
        dry_run: true,
      },
    })

    const router = makeRouter()
    await router.push('/security/scans/scan-dry-1')
    await router.isReady()

    const wrapper = mount(ScanReport, {
      props: { jobId: 'scan-dry-1' },
      global: { plugins: [router] },
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="dry-run-badge"]').text()).toBe('Dry run')
    const notice = wrapper.find('[data-testid="dry-run-notice"]')
    expect(notice.exists()).toBe(true)
    expect(notice.text()).toContain('Dry run')
    expect(notice.text()).toContain('does not affect')
  })

  it('omits the Dry run badge and notice on ScanReport for a real scan', async () => {
    mockedApi.getScanReportByJobId.mockResolvedValue({
      success: true,
      data: {
        job_id: 'scan-real-1',
        server_name: 'real-server',
        findings: [],
        risk_score: 0,
        verdict: 'clean',
        scanned_at: '2027-01-01T00:00:00Z',
        scanners_run: 1,
        scanners_failed: 0,
        scanners_total: 1,
        scan_complete: true,
        dry_run: false,
      },
    })

    const router = makeRouter()
    await router.push('/security/scans/scan-real-1')
    await router.isReady()

    const wrapper = mount(ScanReport, {
      props: { jobId: 'scan-real-1' },
      global: { plugins: [router] },
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="dry-run-badge"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="dry-run-notice"]').exists()).toBe(false)
  })

  async function mountReport(dryRun: boolean, extra: Record<string, unknown> = {}) {
    const jobId = dryRun ? 'scan-dry-1' : 'scan-real-1'
    mockedApi.getServers.mockResolvedValue({
      success: true,
      data: { servers: [{ name: 'srv', health: { admin_state: 'quarantined' } }] },
    } as any)
    mockedApi.getScanFiles.mockResolvedValue({
      success: true,
      data: { files: [{ path: 'tools.json', suspicious: false }], total_files: 1 },
    })
    mockedApi.getScanReportByJobId.mockResolvedValue({
      success: true,
      data: { job_id: jobId, server_name: 'srv', findings: [], scan_complete: true, dry_run: dryRun, ...extra },
    })
    const router = makeRouter()
    await router.push(`/security/scans/${jobId}`)
    await router.isReady()
    const wrapper = mount(ScanReport, { props: { jobId }, global: { plugins: [router] } })
    await flushPromises()
    return wrapper
  }

  // Reject deletes every scan of the server and its approval baseline.
  it('offers Reject on a real scan only', async () => {
    const dry = await mountReport(true)
    expect(dry.text()).toContain('Review Server')
    expect(dry.find('[data-testid="scan-report-reject"]').exists()).toBe(false)
    const real = await mountReport(false)
    expect(real.find('[data-testid="scan-report-reject"]').exists()).toBe(true)
  })

  it('lists the files of the dry run itself, without a pass selector', async () => {
    const dry = await mountReport(true)
    await dry.find('[data-testid="scanned-files-toggle"]').setValue(true)
    await flushPromises()
    expect(mockedApi.getScanFiles).toHaveBeenCalledWith('srv', 100, 0, 1, false, 'scan-dry-1')
    expect(dry.find('[data-testid="scanned-files-pass"]').exists()).toBe(false)
  })

  it('keeps the request and the pass selector of a real scan', async () => {
    const real = await mountReport(false)
    await real.find('[data-testid="scanned-files-toggle"]').setValue(true)
    await flushPromises()
    expect(mockedApi.getScanFiles).toHaveBeenCalledWith('srv', 100, 0, 1, false, undefined)
    expect(real.find('[data-testid="scanned-files-pass"]').exists()).toBe(true)
  })

  it('does not say a deep scan ran when none ran in the dry run', async () => {
    const dry = await mountReport(true, { deep_scan: { enabled: true, ran: false, available: false } })
    expect(dry.text()).toContain('No deep scan ran in this dry run.')
    expect(dry.text()).not.toContain('Deep scan ran.')
  })
})
