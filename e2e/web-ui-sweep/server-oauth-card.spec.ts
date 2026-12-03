// Server Detail → Configuration → OAuth card.
//
// Before this card the Web UI never showed a server's `oauth` block, and REST
// PATCH refused it, so changing a client id or scope meant removing and
// re-adding the server. The spec seeds an HTTP server with an oauth block over
// REST (it needs no fixture: the upstream never has to answer), then checks
// that the card shows the block with the client secret masked, that an edit
// is saved through PATCH, and that the stored secret survives the round trip
// (GET renders the same mask, and the secret itself never reaches the page).
// "Convert to secret" asks config-to-secret to move the literal client secret
// (the request names the field and the keyring entry, never the value), and
// a secret that is already a reference offers no conversion.
//
// Launcher: scripts/run-web-smoke.sh (docs/development/web-ui-verification.md).
import { test, expect, Page } from '@playwright/test'
import path from 'node:path'
import { api } from './profiles-seed'

const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''
const REPORT_DIR = process.env.SWEEP_REPORT_DIR || './playwright-report'

const NAME = 'e2e-oauth-card'
const SECRET = 'e2e-client-secret-value'

function url(route: string): string {
  const sep = route.includes('?') ? '&' : '?'
  return KEY ? `${BASE}/ui${route}${sep}apikey=${encodeURIComponent(KEY)}` : `${BASE}/ui${route}`
}

async function shot(page: Page, name: string) {
  await page.screenshot({ path: path.join(REPORT_DIR, `server-oauth-card-${name}.png`), fullPage: false })
}

async function storedOAuth(): Promise<any> {
  const { data } = await api('GET', '/servers')
  return (data?.servers ?? []).find((s: any) => s.name === NAME)?.oauth
}

// GET renders an empty block with its empty string fields, so check for a
// present block that holds no setting.
function expectEmptyBlock(o: any, message: string) {
  expect(o, message).toBeTruthy()
  expect(o.autodiscovery, message).toBeFalsy()
  expect(o.client_id || o.client_secret || o.scopes || o.extra_params, message).toBeFalsy()
}

test.describe.configure({ mode: 'serial' })

test.beforeAll(async () => {
  await api('DELETE', `/servers/${NAME}`)
  const created = await api('POST', '/servers', {
    name: NAME,
    url: 'https://oauth-card.invalid/mcp',
    protocol: 'http',
    enabled: false,
    oauth: { client_id: 'e2e-client', client_secret: SECRET, scopes: ['read'] },
  })
  expect(created.status, JSON.stringify(created.data)).toBe(200)
})
test.afterAll(async () => {
  await api('DELETE', `/servers/${NAME}`)
})

test('shows the oauth block with the secret masked and saves an edit', async ({ page }) => {
  const before = await storedOAuth()
  expect(before?.client_secret).toBeTruthy()
  expect(before.client_secret).not.toBe(SECRET)

  await page.goto(url(`/servers/${NAME}?tab=config`))
  await page.waitForLoadState('domcontentloaded')
  const card = page.locator('[data-test="server-oauth-card"]')
  await card.scrollIntoViewIfNeeded()
  await expect(card.locator('[data-test="server-oauth-view"]')).toContainText('e2e-client')
  await expect(card).toContainText(before.client_secret)
  expect(await page.content()).not.toContain(SECRET)
  await card.screenshot({ path: path.join(REPORT_DIR, 'server-oauth-card-1-view.png') })

  await card.locator('[data-test="server-oauth-edit"]').click()
  const secret = card.locator('[data-test="server-oauth-client_secret"]')
  await expect(secret).toHaveValue(before.client_secret)
  await expect(secret).toHaveAttribute('type', 'password')
  await card.locator('[data-test="server-oauth-client_secret-reveal"]').click()
  await expect(secret).toHaveAttribute('type', 'text')
  await card.locator('[data-test="server-oauth-client_secret-reveal"]').click()
  await expect(secret).toHaveAttribute('type', 'password')
  await card.locator('[data-test="server-oauth-scopes"]').fill('read write')
  await card.locator('[data-test="server-oauth-extra_params"]').fill('resource=https://oauth-card.invalid/mcp')
  await card.screenshot({ path: path.join(REPORT_DIR, 'server-oauth-card-2-edit.png') })

  // A line with no name is refused in the form, before any request.
  await card.locator('[data-test="server-oauth-extra_params"]').fill('novalue')
  await card.locator('[data-test="server-oauth-save"]').click()
  await expect(card.locator('[data-test="server-oauth-error"]')).toContainText('line 1')
  await card.locator('[data-test="server-oauth-extra_params"]').fill('resource=https://oauth-card.invalid/mcp')

  await card.locator('[data-test="server-oauth-save"]').click()
  await expect(card.locator('[data-test="server-oauth-form"]')).toHaveCount(0)
  await expect(card.locator('[data-test="server-oauth-view"]')).toContainText('read write')
  await card.screenshot({ path: path.join(REPORT_DIR, 'server-oauth-card-3-saved.png') })
  await shot(page, '4-page')

  const after = await storedOAuth()
  expect(after.scopes).toEqual(['read', 'write'])
  expect(after.extra_params).toEqual({ resource: 'https://oauth-card.invalid/mcp' })
  expect(after.client_id).toBe('e2e-client')
  expect(after.client_secret, 'the echoed mask kept the stored secret').toBe(before.client_secret)
})

test('a mask typed over with a different mask is refused and nothing is saved', async ({ page }) => {
  await page.goto(url(`/servers/${NAME}?tab=config`))
  await page.waitForLoadState('domcontentloaded')
  const card = page.locator('[data-test="server-oauth-card"]')
  await card.locator('[data-test="server-oauth-edit"]').click()
  await card.locator('[data-test="server-oauth-client_secret"]').fill('••••zz (9 chars)')
  await card.locator('[data-test="server-oauth-save"]').click()
  await expect(card.locator('[data-test="server-oauth-error"]')).toContainText('masked value')
  await card.screenshot({ path: path.join(REPORT_DIR, 'server-oauth-card-5-refused.png') })
  const after = await storedOAuth()
  expect(after.client_secret).not.toBe('••••zz (9 chars)')
})

test('Convert to secret moves a literal client secret to the keyring', async ({ page }) => {
  // The sweep instance has no OS keyring, so the request is answered here and
  // the test checks what the card sends; the Go tests of config-to-secret
  // cover the store, the rewrite and that the server stays signed in.
  let sent: any
  await page.route('**/config-to-secret*', async (route) => {
    sent = route.request().postDataJSON()
    await route.fulfill({ json: { success: true, data: { reference: `\${keyring:${NAME}-oauth-client-secret}` } } })
  })
  await page.goto(url(`/servers/${NAME}?tab=config`))
  await page.waitForLoadState('domcontentloaded')
  const card = page.locator('[data-test="server-oauth-card"]')
  await card.screenshot({ path: path.join(REPORT_DIR, 'server-oauth-card-5a-literal-secret.png') })
  await card.locator('[data-test="server-oauth-convert-secret"]').click()
  const modal = page.locator('.modal-open')
  await expect(modal.locator('input')).toHaveValue(`${NAME}-oauth-client-secret`)
  await modal.screenshot({ path: path.join(REPORT_DIR, 'server-oauth-card-5b-convert.png') })
  await modal.getByRole('button', { name: 'Convert' }).click()
  await expect(modal).toHaveCount(0)
  expect(sent).toEqual({ scope: 'oauth', key: 'client_secret', secret_name: `${NAME}-oauth-client-secret` })

  // A reference is shown as itself, with nothing to convert.
  const ref = `\${keyring:${NAME}-oauth-client-secret}`
  const patched = await api('PATCH', `/servers/${NAME}`, { oauth: { ...(await storedOAuth()), client_secret: ref } })
  expect(patched.status, JSON.stringify(patched.data)).toBe(200)
  await page.reload()
  await expect(card.locator('[data-test="server-oauth-view"]')).toContainText(ref)
  await expect(card.locator('[data-test="server-oauth-convert-secret"]')).toHaveCount(0)

  // Put the literal back: the tests after this one need a masked literal.
  const restored = await api('PATCH', `/servers/${NAME}`, { oauth: { ...(await storedOAuth()), client_secret: SECRET } })
  expect(restored.status, JSON.stringify(restored.data)).toBe(200)
})

test('a new endpoint host needs the secret typed again', async ({ page }) => {
  await page.goto(url(`/servers/${NAME}?tab=config`))
  await page.waitForLoadState('domcontentloaded')
  const card = page.locator('[data-test="server-oauth-card"]')
  await card.locator('[data-test="server-oauth-edit"]').click()
  await card.locator('summary', { hasText: 'Advanced' }).click()
  await card.locator('[data-test="server-oauth-token_endpoint"]').fill('https://other-host.invalid/token')
  await card.locator('[data-test="server-oauth-save"]').click()
  await expect(card.locator('[data-test="server-oauth-error"]')).toContainText('type the client secret again')
  await card.screenshot({ path: path.join(REPORT_DIR, 'server-oauth-card-7-endpoint-moved.png') })
  expect((await storedOAuth()).token_endpoint || '').toBe('')
  // The core refuses it too, for a client that skips the card's check.
  const before = await storedOAuth()
  const res = await api('PATCH', `/servers/${NAME}`, { oauth: { ...before, token_endpoint: 'https://other-host.invalid/token' } })
  expect(res.status, JSON.stringify(res.data)).toBe(400)
})

test('emptying the form keeps an empty block, which still forces OAuth', async ({ page }) => {
  await page.goto(url(`/servers/${NAME}?tab=config`))
  await page.waitForLoadState('domcontentloaded')
  const card = page.locator('[data-test="server-oauth-card"]')
  await card.locator('[data-test="server-oauth-edit"]').click()
  for (const field of ['client_id', 'client_secret', 'scopes', 'extra_params']) {
    await card.locator(`[data-test="server-oauth-${field}"]`).fill('')
  }
  await card.locator('[data-test="server-oauth-save"]').click()
  await expect(card.locator('[data-test="server-oauth-empty-block"]')).toBeVisible()
  expectEmptyBlock(await storedOAuth(), 'Save never deletes the block')
})

test('Remove asks first, and only the confirm deletes the block', async ({ page }) => {
  await page.goto(url(`/servers/${NAME}?tab=config`))
  await page.waitForLoadState('domcontentloaded')
  const card = page.locator('[data-test="server-oauth-card"]')
  await expect(card.locator('[data-test="server-oauth-empty-block"]')).toBeVisible()
  await card.locator('[data-test="server-oauth-edit"]').click()
  const dialog = page.locator('[data-test="server-oauth-remove-dialog"]')

  await card.locator('[data-test="server-oauth-remove"]').click()
  await expect(dialog.locator('[data-test="server-oauth-remove-confirm"]')).toBeVisible()
  await dialog.screenshot({ path: path.join(REPORT_DIR, 'server-oauth-card-6-remove-confirm.png') })
  await dialog.locator('[data-test="server-oauth-remove-cancel"]').click()
  await expect(dialog.locator('[data-test="server-oauth-remove-confirm"]')).toHaveCount(0)
  expectEmptyBlock(await storedOAuth(), 'Cancel kept the block')

  await card.locator('[data-test="server-oauth-remove"]').click()
  await dialog.locator('[data-test="server-oauth-remove-confirm"]').click()
  await expect(card.locator('[data-test="server-oauth-empty"]')).toBeVisible()
  expect(await storedOAuth()).toBeUndefined()
})
