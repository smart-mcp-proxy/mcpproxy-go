import { expect, test, type Page } from '@playwright/test'
import fs from 'node:fs'
import path from 'node:path'

// The one-time notice after the Spec 149 first-start migration, on the
// Profiles page and the dashboard. A throwaway sweep instance starts with no
// profiles, so its own first start migrates nothing; the GET /policy answer is
// given the notice the core sends after a real migration, and the dismiss call
// is observed. The core side (stored notice, REST, doctor) is covered by Go
// tests and ./scripts/test-api-e2e.sh.
const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''
const BACKUP = '/tmp/mcp_config.json.pre-policy.20261220T100000Z.bak'

test.use({ testIdAttribute: 'data-test' })

function url(route: string) {
  const sep = route.includes('?') ? '&' : '?'
  return `${BASE}/ui${route}${sep}apikey=${encodeURIComponent(KEY)}`
}
async function shot(page: Page, name: string) {
  const body = await page.screenshot({ fullPage: false })
  await test.info().attach(name, { body, contentType: 'image/png' })
  const dir = process.env.SWEEP_SCREENSHOT_DIR
  if (dir) {
    fs.mkdirSync(dir, { recursive: true })
    fs.writeFileSync(path.join(dir, `${name}.png`), body)
  }
}

async function withNotice(page: Page) {
  let dismissed = 0
  await page.route('**/api/v1/policy/notices/policy_migration/dismiss', async (route) => {
    dismissed++
    await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ success: true, data: { id: 'policy_migration', dismissed: true } }) })
  })
  await page.route(/\/api\/v1\/policy(\?.*)?$/, async (route) => {
    if (route.request().method() !== 'GET') return route.continue()
    const res = await route.fetch()
    const body = await res.json()
    body.data = body.data || {}
    body.data.health = { ...(body.data.health || { state: 'ok', revision: 1 }) }
    if (!dismissed) body.data.health.notices = [{ id: 'policy_migration', revision: 1, backup: BACKUP, at: new Date().toISOString() }]
    await route.fulfill({ response: res, json: body })
  })
  return () => dismissed
}

for (const [name, route] of [['profiles', '/profiles'], ['dashboard', '/']] as const) {
  test(`migration notice on ${name}: text, actions, dismiss`, async ({ page }) => {
    const errors: string[] = []
    page.on('pageerror', (e) => errors.push(e.message))
    const dismissedCount = await withNotice(page)
    await page.goto(url(route))
    const notice = page.getByTestId('policy-migration-notice')
    await expect(notice).toBeVisible()
    await expect(notice).toContainText('Your profiles now live in policy.yaml. Access is unchanged.')
    await expect(notice).toContainText(`A backup of the previous configuration is at ${BACKUP}.`)
    await expect(page.getByTestId('policy-migration-revision')).toHaveAttribute('href', /\/profiles\?revision=1$/)
    await shot(page, `policy-migration-notice-${name}`)

    await page.getByTestId('policy-migration-view').click()
    await expect(page.getByTestId('policy-migration-view')).toHaveText(/Hide policy file/)

    await page.getByTestId('policy-migration-dismiss').click()
    await expect(notice).toBeHidden()
    expect(dismissedCount()).toBe(1)
    expect(errors).toEqual([])
  })
}
