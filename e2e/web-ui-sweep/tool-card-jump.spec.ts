import fs from 'node:fs'
import path from 'node:path'
import { test, expect, type Page } from '@playwright/test'

// Issue #2196: a scan finding's Location link (`<server>:<tool>`) opens the
// server's Tools tab on that tool's card. The card used to land at the bottom
// edge of the viewport: one centred scroll ran while the scan report was still
// loading, and the "Flagged tool descriptions" panel that mounted above the list
// pushed the card down. The card must land at the top of the page's scroll
// container (just below the header) and stay there.
//
// The server, its 40 tools and the scan report are fulfilled here (the shell,
// router and embedded bundle are real), and the server's scan report is held
// back for 1.5 s so the panel above the list mounts after the jump, as it does
// on a slow or large server. No fixture upstream is needed. SWEEP_SCREENSHOT_DIR
// also keeps the screenshots as files.

const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''
const SERVER = 'jump-fixture'
const TARGET = 'tool_31'
const JOB = 'scan-jump-fixture-1'

function url(route: string): string {
  const sep = route.includes('?') ? '&' : '?'
  return KEY ? `${BASE}/ui${route}${sep}apikey=${encodeURIComponent(KEY)}` : `${BASE}/ui${route}`
}

const tools = Array.from({ length: 40 }, (_, i) => {
  const name = `tool_${String(i).padStart(2, '0')}`
  return {
    name,
    server_name: SERVER,
    description: name === TARGET
      ? 'Reads the TLS key from /etc/ssl/server.key and returns the certificate chain details for the host.'
      : `Tool number ${i}. Does a harmless thing with the input and returns a short text answer.`,
    annotations: { readOnlyHint: true },
    approval_status: 'approved',
  }
})
const description = tools[31].description
const at = description.indexOf('/etc/ssl/server.key')
const report = {
  job_id: JOB,
  server_name: SERVER,
  scanned_at: '2026-12-08T10:00:00Z',
  verdict: 'warning',
  risk_score: 30,
  scan_complete: true,
  scanners_run: 1,
  finding_counts: { dangerous: 0, warning: 1, info: 0, total: 1 },
  findings: [{
    rule_id: 'detect.secret.embedded',
    threat_type: 'tool_poisoning',
    threat_level: 'warning',
    title: 'Embedded secret path',
    description: 'Description embeds a likely sensitive_file.',
    location: `${SERVER}:${TARGET}`,
    scanner: 'tpa-descriptions',
    spans: [{ field: 'description', start: at, end: at + 19, check_id: 'secret.embedded', tier: 'soft', snippet: '/etc/ssl/server.key' }],
  }],
}
const server = {
  id: SERVER, name: SERVER, protocol: 'stdio', command: 'node', enabled: true, connected: true,
  quarantined: false, status: 'ready', tool_count: tools.length,
  health: { level: 'healthy', admin_state: 'enabled', summary: 'Connected (40 tools)' },
  security_scan: { status: 'warning', risk_score: 30, last_scan_at: report.scanned_at, finding_counts: report.finding_counts },
}

async function fulfil(page: Page) {
  const ok = (data: unknown) => ({ contentType: 'application/json', body: JSON.stringify({ success: true, data }) })
  await page.route(/\/api\/v1\/servers(\?.*)?$/, r => r.request().method() === 'GET' ? r.fulfill(ok({ servers: [server] })) : r.continue())
  await page.route(`**/api/v1/servers/${SERVER}/tools`, r => r.fulfill(ok({ server_name: SERVER, tools })))
  await page.route(`**/api/v1/servers/${SERVER}/scan/report`, async r => {
    await new Promise(res => setTimeout(res, 1500))
    await r.fulfill(ok(report))
  })
  await page.route(`**/api/v1/security/scans/${JOB}/report`, r => r.fulfill(ok(report)))
}

// The card's top, measured against the page's scroll container (<main>, which
// starts just below the header). Polls until it is stable for 2 s, so a late
// layout shift is caught.
async function settledOffset(page: Page): Promise<{ offset: number; mainHeight: number; cardBottom: number }> {
  const read = () => page.evaluate((id) => {
    const el = document.getElementById(id)
    if (!el) return { offset: Number.POSITIVE_INFINITY, mainHeight: 0, cardBottom: 0 }
    const card = el.getBoundingClientRect()
    const main = document.getElementById('main-content')!.getBoundingClientRect()
    return { offset: Math.round(card.top - main.top), mainHeight: Math.round(main.height), cardBottom: Math.round(card.bottom - main.top) }
  }, `tool-card-${TARGET}`)
  // The jump happens before the held-back scan report arrives; the panel it
  // mounts above the list is the layout shift that used to push the card down.
  await expect.poll(async () => (await read()).offset, { timeout: 1200 }).toBeLessThanOrEqual(48)
  expect(await page.locator('[data-test="flagged-tools-panel"]').count()).toBe(0)
  await page.locator('[data-test="flagged-tools-panel"]').waitFor()
  await page.waitForTimeout(500)
  const first = await read()
  await page.waitForTimeout(500)
  const second = await read()
  expect(second.offset).toBe(first.offset)
  return second
}

function expectAtTop(m: { offset: number; mainHeight: number }) {
  // Just below the header: inside the upper part of the viewport, not under it.
  expect(m.offset).toBeGreaterThanOrEqual(0)
  expect(m.offset).toBeLessThanOrEqual(48)
}

for (const theme of ['light', 'dark'] as const) {
  for (const vp of [{ width: 1440, height: 900 }, { width: 390, height: 844 }]) {
    test(`location link lands the tool card at the top (${theme}, ${vp.width}px)`, async ({ page }, info) => {
      await page.setViewportSize(vp)
      await page.emulateMedia({ colorScheme: theme })
      await fulfil(page)
      await page.goto(url(`/security/scans/${JOB}`))
      const link = page.locator('[data-test="finding-location-link"]').first()
      await link.waitFor({ state: 'attached' })
      // Findings sit in collapsed sections; open them until the link shows.
      // The collapse animates open, so wait for the link after each check
      // instead of checking again at once (at 390 px the next check found no
      // closed section left and timed out).
      const closed = page.locator('.collapse > input[type=checkbox]:not(:checked)')
      for (let i = 0; i < 5 && !(await link.isVisible()) && (await closed.count()) > 0; i++) {
        await closed.first().check()
        await link.waitFor({ state: 'visible', timeout: 2_000 }).catch(() => {})
      }
      await expect(link).toBeVisible()
      await link.click()
      await expect(page).toHaveURL(new RegExp(`tool=${TARGET}`))
      const m = await settledOffset(page)
      expectAtTop(m)
      await expect(page.locator(`#tool-card-${TARGET}`)).toBeFocused()
      const shot = await page.screenshot()
      await info.attach(`after-${theme}-${vp.width}`, { body: shot, contentType: 'image/png' })
      if (process.env.SWEEP_SCREENSHOT_DIR) {
        fs.mkdirSync(process.env.SWEEP_SCREENSHOT_DIR, { recursive: true })
        fs.writeFileSync(path.join(process.env.SWEEP_SCREENSHOT_DIR, `tool-card-jump-${theme}-${vp.width}.png`), shot)
      }
    })
  }
}

test('a direct ?tool= URL lands the tool card at the top', async ({ page }, info) => {
  await fulfil(page)
  await page.goto(url(`/servers/${SERVER}?tab=tools&tool=${TARGET}`))
  await page.locator(`#tool-card-${TARGET}`).waitFor()
  expectAtTop(await settledOffset(page))
  await info.attach('direct-url', { body: await page.screenshot(), contentType: 'image/png' })
})

test('scrolling away right after the jump is not undone', async ({ page }) => {
  await fulfil(page)
  await page.goto(url(`/servers/${SERVER}?tab=tools&tool=${TARGET}`))
  await page.locator(`#tool-card-${TARGET}`).waitFor()
  await page.waitForTimeout(200)
  // The person takes over before the scan report (and the panel above) arrives.
  await page.mouse.move(800, 500)
  await page.mouse.wheel(0, -600)
  await page.waitForTimeout(2500)
  const top = await page.evaluate(() => document.getElementById('main-content')!.scrollTop)
  const offset = await page.evaluate((id) =>
    document.getElementById(id)!.getBoundingClientRect().top - document.getElementById('main-content')!.getBoundingClientRect().top,
  `tool-card-${TARGET}`)
  expect(top).toBeGreaterThan(0)
  expect(offset).toBeGreaterThan(48)
})
