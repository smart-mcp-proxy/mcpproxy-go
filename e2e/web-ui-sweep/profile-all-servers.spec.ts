import { expect, test, type Page } from '@playwright/test'
import fs from 'node:fs'
import path from 'node:path'
import { api } from './profiles-seed'

// Issue #2315: the profile editor's "All servers" choice writes servers: ["*"]
// with the all_servers feature, against a real core (`SWEEP_SERVER_NAME` = a
// connected upstream). Everything it creates is run-unique.
const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''
const SERVER = process.env.SWEEP_SERVER_NAME || ''
const RUN = Date.now().toString(36)
const PROFILE = `e2e-all-${RUN}`

test.describe.configure({ mode: 'serial', retries: 0 })
test.use({ testIdAttribute: 'data-test' })
test.skip(!SERVER, 'SWEEP_SERVER_NAME (a connected upstream) is required')

function url(route: string) {
  const sep = route.includes('?') ? '&' : '?'
  return `${BASE}/ui${route}${sep}apikey=${encodeURIComponent(KEY)}`
}
async function shot(page: Page, name: string, locator?: ReturnType<Page['locator']>) {
  await page.waitForTimeout(400)
  const body = locator ? await locator.screenshot() : await page.screenshot({ fullPage: false })
  await test.info().attach(name, { body, contentType: 'image/png' })
  const dir = process.env.SWEEP_SCREENSHOT_DIR
  if (dir) {
    fs.mkdirSync(dir, { recursive: true })
    fs.writeFileSync(path.join(dir, `${name}.png`), body)
  }
}
const pageErrors: string[] = []

test.beforeAll(async () => {
  const created = await api('POST', '/profiles', { name: PROFILE, title: 'E2E All servers', servers: [SERVER], max_tier: 'read', unannotated: 'deny' })
  expect(created.status).toBe(201)
})
test.beforeEach(async ({ page }) => {
  page.on('pageerror', err => pageErrors.push(String(err)))
})
test.afterAll(async () => {
  await api('DELETE', `/profiles/${PROFILE}`)
  expect(pageErrors, 'uncaught page errors').toEqual([])
})

test('All servers writes ["*"] with the all_servers feature, and the card says so', async ({ page }) => {
  await page.goto(url(`/profiles/${PROFILE}`))
  const all = page.getByTestId('profile-servers-all')
  await expect(all).not.toBeChecked()
  await expect(page.getByTestId(`profile-server-${SERVER}`)).toBeChecked()
  await all.check()
  await expect(page.getByTestId(`profile-server-${SERVER}`)).toHaveCount(0)
  await expect(page.getByTestId('profile-servers-all-note')).toContainText('Quarantine')
  await shot(page, '01-all-servers-choice', page.getByTestId('profile-servers'))
  await page.getByTestId('profile-editor-save').click()
  const dialog = page.getByTestId('policy-diff-dialog')
  await expect(dialog.getByTestId('policy-diff-confirm')).toBeEnabled()
  await shot(page, '02-all-servers-diff')
  await dialog.getByTestId('policy-diff-confirm').click()
  await expect(page.getByTestId('profile-save-status')).toHaveText(/Saved as revision/)

  const doc = (await api('GET', '/policy')).data.document
  expect(doc.profiles[PROFILE].servers).toEqual(['*'])
  expect(doc.requires).toContain('all_servers')
  const view = (await api('GET', `/profiles/${PROFILE}`)).data
  expect(view.effective_servers).toContain(SERVER)

  // A reload shows the stored scope.
  await page.reload()
  await expect(page.getByTestId('profile-servers-all')).toBeChecked()
  await page.goto(url('/profiles'))
  await expect(page.getByTestId(`profile-all-servers-${PROFILE}`)).toBeVisible()
  await shot(page, '03-profiles-card-badge', page.getByTestId(`profile-card-${PROFILE}`))

  // Back to a list (narrowing).
  await page.goto(url(`/profiles/${PROFILE}`))
  await page.getByTestId('profile-servers-all').uncheck()
  await page.getByTestId(`profile-server-${SERVER}`).check()
  await page.getByTestId('profile-editor-save').click()
  await page.getByTestId('policy-diff-dialog').getByTestId('policy-diff-confirm').click()
  await expect(page.getByTestId('profile-save-status')).toHaveText(/Saved as revision/)
  expect((await api('GET', '/policy')).data.document.profiles[PROFILE].servers).toEqual([SERVER])
})
