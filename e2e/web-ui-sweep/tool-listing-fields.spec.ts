// Tool titles, icons and listing badges in the Web UI (specs/137-tool-listing-fields, PR-4).
//
// Drives the embedded Web UI of a REAL core against two stdio fixtures whose
// tools set every listing field; start it with scripts/run-tool-listing-sweep.sh.
// Scenarios, in order, against fresh state:
//   1. the tool lists request no icon host; a click loads one icon as an image;
//   2. the review shows approved and waiting titles, and approving one title
//      refreshes an open Tools tab without a reload;
//   3. approving a quarantined server approves the ticked titles only.
import { test, expect, Page } from '@playwright/test'
import fs from 'node:fs'
import path from 'node:path'

const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''
const PNG = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==', 'base64')

test.skip(!process.env.LISTING_SWEEP, 'start with scripts/run-tool-listing-sweep.sh')
test.describe.configure({ mode: 'serial', retries: 0, timeout: 90_000 })
test.use({ trace: 'off' })

let iconRequests: string[] = []
let pageErrors: string[] = []
test.beforeEach(async ({ context, page }) => {
  iconRequests = []; pageErrors = []
  page.on('pageerror', e => pageErrors.push(String(e)))
  await context.route(/icons\.example\.test/, route => { iconRequests.push(route.request().url()); return route.fulfill({ contentType: 'image/png', body: PNG }) })
})
test.afterEach(() => { expect(pageErrors).toEqual([]) })

async function goto(page: Page, route: string) {
  await page.goto(`${BASE}/ui${route}${route.includes('?') ? '&' : '?'}apikey=${KEY}`, { waitUntil: 'domcontentloaded' })
  const close = page.locator('[data-test="close-wizard"]')
  if (await close.isVisible({ timeout: 2_000 }).catch(() => false)) await close.click()
}
async function shot(page: Page, name: string) {
  const body = await page.screenshot()
  await test.info().attach(name, { body, contentType: 'image/png' })
  const dir = process.env.SWEEP_SCREENSHOT_DIR
  if (dir) { fs.mkdirSync(dir, { recursive: true }); fs.writeFileSync(path.join(dir, `listing-${name}.png`), body) }
}
async function api(route: string) {
  const res = await fetch(`${BASE}/api/v1${route}`, { headers: { 'X-API-Key': KEY } })
  return (await res.json()).data
}
const noSideScroll = (page: Page) => page.evaluate(() => document.documentElement.scrollWidth <= document.documentElement.clientWidth)
const card = (page: Page, name: string) => page.locator('.card', { has: page.locator('h4, code', { hasText: new RegExp(`^${name}$`) }) }).last()
const reviewCard = (page: Page, name: string) => page.locator(`[data-test="review-tool-${name}"]`)

test('tool lists contact no icon host until the administrator asks', async ({ page }) => {
  await goto(page, '/servers/trusted?tab=tools')
  const remote = card(page, 'remote_icon')
  await expect(remote).toBeVisible()
  await expect(card(page, 'embedded_icon').locator('[data-test="tool-icon-image"]')).toHaveJSProperty('complete', true)
  expect(await card(page, 'embedded_icon').locator('[data-test="tool-icon-image"]').evaluate((i: HTMLImageElement) => i.naturalWidth)).toBeGreaterThan(0)
  await expect(remote).toContainText('Loads on demand')
  await expect(remote).toContainText('Title waiting for review')
  await expect(card(page, 'needs_tasks')).toContainText('Not callable yet')
  await expect(card(page, 'needs_tasks').locator('[data-test="tool-icon"]')).toHaveCount(0)
  await page.waitForLoadState('load')
  expect(iconRequests).toEqual([])
  await shot(page, 'server-tools')
  await remote.locator('[data-test="tool-icon-load"]').click()
  await expect.poll(() => iconRequests.length).toBe(1)
  await expect(remote.locator('[data-test="tool-icon-image"]')).toBeVisible()
  await goto(page, '/tools')
  await expect(page.locator('[data-test="tool-row"], [data-test="tools-section-toggle"]').first()).toBeVisible()
  expect(iconRequests).toHaveLength(1)
  await shot(page, 'tools-page')
})

test('approving a title refreshes an open Tools tab', async ({ page, context }) => {
  const tab = await context.newPage()
  await goto(tab, '/servers/trusted?tab=tools')
  await expect(card(tab, 'embedded_icon').locator('h4')).toHaveText('embedded_icon')

  await goto(page, '/review/trusted')
  await expect(page.locator('[data-test="review-titles-banner"]')).toContainText('2 tool titles')
  const item = reviewCard(page, 'embedded_icon')
  await expect(item.locator('[data-test="review-title-approved"]')).toHaveText('None')
  await expect(item.locator('[data-test="review-title-pending"]')).toHaveText('Look up an item')
  await expect(item.locator('[data-test="review-annotations-title-pending"]')).toHaveText('Item lookup')
  await expect(reviewCard(page, 'bad_title').locator('[data-test="review-title-invalid"]')).toContainText('longer than 256')
  await item.scrollIntoViewIfNeeded()
  await shot(page, 'review-titles')
  await item.locator('[data-test="review-title-approve"]').click()
  await expect(item.locator('[data-test="review-titles"]')).toHaveCount(0)
  await expect(item.locator('[data-test="review-tool-title"]')).toHaveText('Look up an item')

  await expect(tab.locator('h4', { hasText: 'Look up an item' })).toBeVisible({ timeout: 15_000 })
  await expect(tab.locator('[data-test="server-tool-name"]', { hasText: 'embedded_icon' })).toBeVisible()
  await shot(tab, 'server-tools-approved')
})

test('a server approval approves only the ticked titles, also on a phone', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await goto(page, '/review/fresh')
  const tick = reviewCard(page, 'remote_icon').locator('[data-test="review-title-select"]')
  await tick.scrollIntoViewIfNeeded()
  await tick.check()
  expect(await noSideScroll(page)).toBe(true)
  await shot(page, 'review-phone')
  const scanNow = page.locator('[data-test="review-scan-action"]')
  if (await scanNow.isVisible()) { await scanNow.click(); await expect(scanNow).toBeHidden({ timeout: 30_000 }) }
  await expect(tick).toBeChecked()
  for (const name of ['embedded_icon', 'remote_icon', 'needs_tasks', 'bad_title']) await reviewCard(page, name).locator(`[data-test="review-allow-${name}"]`).check()
  await page.locator('[data-test="review-approve-server"]').click()
  await expect.poll(async () => (await api('/servers/fresh/review')).server.quarantined, { timeout: 15_000 }).toBe(false)
  const tools = (await api('/servers/fresh/review')).tools
  const byName = (n: string) => tools.find((t: any) => t.name === n)
  expect(byName('remote_icon').title).toBe('List items')
  expect(byName('embedded_icon').title ?? '').toBe('')
  expect(byName('embedded_icon').title_pending).toBe(true)
  await goto(page, '/tools?q=List%20items')
  await expect(page.locator('[data-test="tool-title"]', { hasText: 'List items' }).first()).toBeVisible()
  expect(await noSideScroll(page)).toBe(true)
  await shot(page, 'tools-phone')
  expect(iconRequests).toEqual([])
})
