// Server Detail → Configuration → OAuth card → Sign-in.
//
// Most OAuth servers configure nothing: what discovery found and what a
// dynamic client registration stored used to show only in logs and
// `mcpproxy auth status`. The card now lists them read-only, and Forget
// registration clears the stored client and sign-in.
//
// The sweep instance has no upstream that signs in, so the spec seeds a
// server over REST and adds the runtime state to its GET responses in the
// browser; the Go tests cover where that state comes from. Forget goes to the
// real logout door, which deletes the stored record.
//
// Launcher: scripts/run-web-smoke.sh (docs/development/web-ui-verification.md).
import { test, expect, Page } from '@playwright/test'
import path from 'node:path'
import { api } from './profiles-seed'

const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''
const REPORT_DIR = process.env.SWEEP_REPORT_DIR || './playwright-report'

const NAME = 'e2e-oauth-state'
const ISSUER = 'https://auth.oauth-state.invalid'

function url(route: string): string {
  const sep = route.includes('?') ? '&' : '?'
  return KEY ? `${BASE}/ui${route}${sep}apikey=${encodeURIComponent(KEY)}` : `${BASE}/ui${route}`
}

// withRuntimeState adds what a signed-in, dynamically registered server
// reports to every server listing and detail response for NAME.
async function withRuntimeState(page: Page, state: Record<string, unknown>, authenticated: boolean) {
  await page.route(/\/api\/v1\/servers(\/[^/?]+)?(\?.*)?$/, async (route) => {
    if (route.request().method() !== 'GET') return route.fallback()
    const resp = await route.fetch()
    const body = await resp.json()
    const patch = (s: any) => {
      if (s?.name !== NAME) return
      s.authenticated = authenticated
      s.oauth = { ...(s.oauth ?? { autodiscovery: true }), ...state }
    }
    ;(body?.data?.servers ?? []).forEach(patch)
    patch(body?.data?.server)
    patch(body?.data)
    await route.fulfill({ response: resp, json: body })
  })
}

test.describe.configure({ mode: 'serial' })

test.beforeAll(async () => {
  await api('DELETE', `/servers/${NAME}`)
  const created = await api('POST', '/servers', {
    name: NAME,
    url: 'https://oauth-state.invalid/mcp',
    protocol: 'http',
    enabled: false,
  })
  expect(created.status, JSON.stringify(created.data)).toBe(200)
})
test.afterAll(async () => {
  await api('DELETE', `/servers/${NAME}`)
})

test('shows what discovery found and the registered client, never a secret', async ({ page }) => {
  await withRuntimeState(page, {
    discovery: {
      metadata_url: `${ISSUER}/.well-known/oauth-authorization-server`,
      issuer: ISSUER,
      authorization_endpoint: `${ISSUER}/authorize`,
      token_endpoint: `${ISSUER}/token`,
      registration_endpoint: `${ISSUER}/register`,
    },
    registered_client_id: 'dcr-client-123',
    registered_redirect_uri: 'http://127.0.0.1:43123/oauth/callback',
    has_refresh_token: true,
    token_expires_at: '2030-01-02T03:04:05Z',
    token_valid: true,
  }, true)
  await page.goto(url(`/servers/${NAME}?tab=config`))
  await page.waitForLoadState('domcontentloaded')
  const state = page.locator('[data-test="server-oauth-state"]')
  await state.scrollIntoViewIfNeeded()
  await expect(state).toContainText('Signed in')
  await expect(state).toContainText(ISSUER)
  await expect(state).toContainText(`${ISSUER}/token`)
  await expect(state).toContainText('dcr-client-123')
  await expect(state).toContainText('Refresh token')
  await expect(state.locator('[data-test="server-oauth-not-discovered"]')).toHaveCount(0)
  await page.locator('[data-test="server-oauth-card"]').screenshot({ path: path.join(REPORT_DIR, 'server-oauth-state-1-view.png') })
})

test('Forget registration asks first, then signs out through logout', async ({ page }) => {
  await withRuntimeState(page, { registered_client_id: 'dcr-client-123' }, false)
  let logout = 0
  page.on('request', (r) => {
    if (r.method() === 'POST' && r.url().includes(`/servers/${NAME}/logout`)) logout++
  })
  await page.goto(url(`/servers/${NAME}?tab=config`))
  await page.waitForLoadState('domcontentloaded')
  const state = page.locator('[data-test="server-oauth-state"]')
  await expect(state.locator('[data-test="server-oauth-not-discovered"]')).toBeVisible()
  await state.locator('[data-test="server-oauth-forget"]').click()
  await expect(state.locator('[data-test="server-oauth-forget-confirm"]')).toBeVisible()
  expect(logout, 'nothing is sent before the confirmation').toBe(0)
  await page.locator('[data-test="server-oauth-card"]').screenshot({ path: path.join(REPORT_DIR, 'server-oauth-state-2-confirm.png') })
  await state.locator('[data-test="server-oauth-forget-yes"]').click()
  await expect.poll(() => logout).toBe(1)
})

test('a server with no OAuth shows no sign-in section', async ({ page }) => {
  await page.goto(url(`/servers/${NAME}?tab=config`))
  await page.waitForLoadState('domcontentloaded')
  await expect(page.locator('[data-test="server-oauth-card"]')).toBeVisible()
  await expect(page.locator('[data-test="server-oauth-state"]')).toHaveCount(0)
})
