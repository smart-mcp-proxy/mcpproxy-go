// Remote browser sign-in in the Web UI (specs/145-remote-oauth-tunnel, PR-3).
//
// Drives the Web UI served by a REAL mcpproxy binary against a scratch core with
// remote mode on (scripts/run-remote-signin-sweep.sh): profiles `shared`
// (allow_remote on) and `private` (off). Creating a real remote sign-in request
// needs a tunnel, so the pending-request routes are mocked in the browser; the
// status, client and profile calls all hit the real core.
//
//   1. the profile editor: the checkbox is off by default, a save that does not
//      touch it carries no allow_remote, a changed one carries the value and the
//      loaded base, and the stored switch follows;
//   2. Clients -> Remote (?view=remote): remote mode on with its origin, Add
//      remote client (only profiles that allow remote), revoke and forget;
//   3. a client whose profile switches remote off shows as blocked with the reason;
//   4. a pending request renders hostile client strings as text, approves only
//      with the typed code (request_id + code in the body), shows a wrong-code
//      refusal, and Deny works.
//
// Environment: MCPPROXY_BASE_URL, MCPPROXY_API_KEY, REMOTE_SWEEP_PROFILE_ON,
// REMOTE_SWEEP_PROFILE_OFF, SWEEP_SCREENSHOT_DIR (optional).
import { test, expect, Page } from '@playwright/test'
import fs from 'node:fs'
import path from 'node:path'

const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''
const ON = process.env.REMOTE_SWEEP_PROFILE_ON || ''
const OFF = process.env.REMOTE_SWEEP_PROFILE_OFF || ''

test.skip(!ON || !OFF, 'REMOTE_SWEEP_PROFILE_ON / REMOTE_SWEEP_PROFILE_OFF are not set: use scripts/run-remote-signin-sweep.sh')
test.describe.configure({ mode: 'serial', retries: 0, timeout: 90_000 })
test.use({ trace: 'off' })

const pageErrors: string[] = []

async function shot(page: Page, name: string) {
  const body = await page.screenshot({ fullPage: false })
  await test.info().attach(`remote-${name}`, { body, contentType: 'image/png' })
  const dir = process.env.SWEEP_SCREENSHOT_DIR
  if (dir) {
    fs.mkdirSync(dir, { recursive: true })
    fs.writeFileSync(path.join(dir, `remote-${name}.png`), body)
  }
}

async function goto(page: Page, route: string) {
  await page.goto(`${BASE}/ui${route}`, { waitUntil: 'domcontentloaded' })
  const closeWizard = page.locator('[data-test="close-wizard"]')
  if (await closeWizard.isVisible({ timeout: 2_000 }).catch(() => false)) await closeWizard.click()
}

async function api(method: string, route: string, body?: unknown) {
  const res = await fetch(`${BASE}/api/v1${route}`, {
    method, headers: { 'X-API-Key': KEY, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body),
  })
  const json = await res.json().catch(() => ({}))
  return { status: res.status, data: json.data ?? json }
}

test.beforeEach(async ({ page }) => {
  page.on('pageerror', err => pageErrors.push(err.message))
  await page.addInitScript(({ key, origin }) => {
    if (window.location.origin === origin) window.localStorage.setItem('mcpproxy-api-key', key)
  }, { key: KEY, origin: new URL(BASE).origin })
})

test('profile editor: the checkbox is sent only when changed, with its loaded base', async ({ page }) => {
  await goto(page, `/profiles/${OFF}`)
  const box = page.locator('[data-test="profile-allow-remote-input"]')
  await expect(page.locator('[data-test="profile-allow-remote"]')).toContainText('Allow remote connection through the tunnel')
  await expect(box).not.toBeChecked()
  await shot(page, '01-profile-checkbox-off')

  // An unrelated edit: allow_remote must not be in the body.
  await page.locator('[data-test="profile-title"]').fill('Private (edited)')
  const plain = page.waitForRequest(r => r.url().includes(`/api/v1/profiles/${OFF}`) && r.method() === 'PUT')
  await page.locator('[data-test="profile-editor-save"]').click()
  const plainBody = JSON.parse((await plain).postData() || '{}')
  expect(plainBody.title).toBe('Private (edited)')
  expect('allow_remote' in plainBody, 'unchanged checkbox must not be sent').toBe(false)
  expect('allow_remote_base' in plainBody).toBe(false)
  await expect(page.locator('[data-test="profile-save-status"]')).toContainText('Saved')

  // Changed: value plus the loaded base.
  await box.check()
  const changed = page.waitForRequest(r => r.url().includes(`/api/v1/profiles/${OFF}`) && r.method() === 'PUT')
  await page.locator('[data-test="profile-editor-save"]').click()
  const changedBody = JSON.parse((await changed).postData() || '{}')
  expect(changedBody.allow_remote).toBe(true)
  expect(changedBody.allow_remote_base).toBe(false)
  await expect(page.locator('[data-test="profile-save-status"]')).toContainText('Saved')
  expect((await api('GET', `/profiles/${OFF}`)).data.allow_remote).toBe(true)
  await shot(page, '02-profile-checkbox-on')

  // Switch it back off (base = the stored true) so the rest starts from the seeded state.
  await box.uncheck()
  const back = page.waitForRequest(r => r.url().includes(`/api/v1/profiles/${OFF}`) && r.method() === 'PUT')
  await page.locator('[data-test="profile-editor-save"]').click()
  const backBody = JSON.parse((await back).postData() || '{}')
  expect(backBody.allow_remote).toBe(false)
  expect(backBody.allow_remote_base).toBe(true)
  await expect(page.locator('[data-test="profile-save-status"]')).toContainText('Saved')
  expect((await api('GET', `/profiles/${OFF}`)).data.allow_remote ?? false).toBe(false)
})

test('a stale editor is refused with the server message (409) and nothing is saved', async ({ page }) => {
  await goto(page, `/profiles/${OFF}`)
  await expect(page.locator('[data-test="profile-allow-remote-input"]')).not.toBeChecked()
  // The operator ticks it (the draft is now dirty, so a reload keeps it) ...
  await page.locator('[data-test="profile-allow-remote-input"]').check()
  // ... and someone else switches it on after this editor loaded it.
  const flip = await api('PUT', `/profiles/${OFF}`, { name: OFF, servers: [], title: 'Private (edited)', allow_remote: true, allow_remote_base: false })
  expect(flip.status).toBeLessThan(300)
  await expect(page.locator('[data-test="profile-allow-remote-input"]')).toBeChecked()
  await page.locator('[data-test="profile-editor-save"]').click()
  await expect(page.locator('[data-test="profile-allow-remote-error"]')).toBeVisible()
  await shot(page, '03-profile-conflict')
  // Restore.
  const off = await api('PUT', `/profiles/${OFF}`, { name: OFF, servers: [], title: 'Private (edited)', allow_remote: false, allow_remote_base: true })
  expect(off.status).toBeLessThan(300)
})

test('an unrelated save after another admin changed the switch never sends allow_remote', async ({ page }) => {
  await goto(page, `/profiles/${OFF}`)
  await expect(page.locator('[data-test="profile-allow-remote-input"]')).not.toBeChecked()
  await page.locator('[data-test="profile-title"]').fill('Private (unrelated)')
  const flip = await api('PUT', `/profiles/${OFF}`, { name: OFF, servers: [], title: 'Private (edited)', allow_remote: true, allow_remote_base: false })
  expect(flip.status).toBeLessThan(300)
  // The untouched checkbox follows the newly loaded value.
  await expect(page.locator('[data-test="profile-allow-remote-input"]')).toBeChecked()
  const put = page.waitForRequest(r => r.url().includes(`/api/v1/profiles/${OFF}`) && r.method() === 'PUT')
  await page.locator('[data-test="profile-editor-save"]').click()
  const body = JSON.parse((await put).postData() || '{}')
  expect(body.title).toBe('Private (unrelated)')
  expect('allow_remote' in body).toBe(false)
  await expect(page.locator('[data-test="profile-save-status"]')).toContainText('Saved')
  expect((await api('GET', `/profiles/${OFF}`)).data.allow_remote).toBe(true)
  const off = await api('PUT', `/profiles/${OFF}`, { name: OFF, servers: [], title: 'Private (edited)', allow_remote: false, allow_remote_base: true })
  expect(off.status).toBeLessThan(300)
})

test('Clients -> Remote: status, add, blocked state, revoke and forget', async ({ page }) => {
  await goto(page, '/clients?view=remote')
  await expect(page.locator('[data-test="remote-signin"]')).toBeVisible()
  await expect(page.locator('[data-test="remote-mode-badge"]')).toHaveText('on')
  await expect(page.locator('[data-test="remote-origin"]')).toHaveText('https://tunnel.example.org')
  await expect(page.locator('[data-test="remote-clients-empty"]')).toBeVisible()
  await shot(page, '04-remote-status')

  await page.locator('[data-test="remote-add-client"]').click()
  const dialog = page.locator('[data-test="remote-add-dialog"]')
  await expect(dialog).toBeVisible()
  // Only profiles that allow remote are offered.
  const options = await dialog.locator('[data-test="remote-add-profile"] option').allTextContents()
  expect(options.join('|')).toContain(ON)
  expect(options.join('|')).not.toContain(OFF)
  await dialog.locator('[data-test="remote-add-id"]').fill('chatgpt')
  await dialog.locator('[data-test="remote-add-name"]').fill('ChatGPT')
  await dialog.locator('[data-test="remote-add-profile"]').selectOption(ON)
  await dialog.locator('[data-test="remote-add-submit"]').click()
  const row = page.locator('[data-test="remote-client-chatgpt"]')
  await expect(row).toBeVisible()
  await expect(row.locator('[data-test="remote-marker-badge"]')).toHaveText('remote')
  await expect(row.locator('[data-test="remote-state"]')).toHaveText('can sign in')
  // The address to paste into the client: in the success note and in the row.
  const url = 'https://tunnel.example.org/mcp/oauth/chatgpt'
  await expect(page.locator('[data-test="remote-added"]')).toContainText('Paste this URL into the client')
  await expect(page.locator('[data-test="remote-url-added"]')).toHaveText(url)
  await expect(row.locator('[data-test="remote-url-chatgpt"]')).toHaveText(url)
  expect((await api('GET', '/oauth/remote/clients/chatgpt')).data.mcp_url).toBe(url)
  await page.context().grantPermissions(['clipboard-read', 'clipboard-write'], { origin: new URL(BASE).origin })
  const copy = row.locator('[data-test="remote-url-copy-chatgpt"]')
  await expect(copy).toHaveAttribute('aria-label', 'Copy MCP address of chatgpt')
  await copy.click()
  await expect(copy).toHaveText('Copied')
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(url)
  await shot(page, '05-remote-client-added')
  // A config reload (new public origin, remote mode off) refetches the list,
  // so Copy never hands out a stale address.
  for (const name of ['mcpproxy:config-reloaded', 'mcpproxy:config-saved']) {
    const refetch = page.waitForRequest(r => r.url().endsWith('/api/v1/oauth/remote/clients') && r.method() === 'GET')
    await page.evaluate(n => window.dispatchEvent(new CustomEvent(n, { detail: {} })), name)
    await refetch
  }
  await page.locator('[data-test="remote-added-dismiss"]').click()
  await expect(page.locator('[data-test="remote-added"]')).toHaveCount(0)

  // Switching the profile's remote switch off blocks the client, with the reason.
  const off = await api('PUT', `/profiles/${ON}`, { name: ON, servers: [], title: 'Shared', allow_remote: false, allow_remote_base: true })
  expect(off.status).toBeLessThan(300)
  await page.reload({ waitUntil: 'domcontentloaded' })
  await expect(row.locator('[data-test="remote-state"]')).toHaveText('blocked')
  await expect(page.locator('[data-test="remote-blocked-chatgpt"]')).toContainText('Allow remote connection through the tunnel')
  await shot(page, '06-remote-client-blocked')
  const on = await api('PUT', `/profiles/${ON}`, { name: ON, servers: [], title: 'Shared', allow_remote: true, allow_remote_base: false })
  expect(on.status).toBeLessThan(300)

  await page.reload({ waitUntil: 'domcontentloaded' })
  await row.locator('[data-test="remote-revoke-chatgpt"]').click()
  await expect(page.locator('[data-test="remote-confirm-text"]')).toContainText('Revoke every login')
  await page.locator('[data-test="remote-confirm-yes"]').click()
  await expect(row).toBeVisible()
  await row.locator('[data-test="remote-forget-chatgpt"]').click()
  await page.locator('[data-test="remote-confirm-yes"]').click()
  await expect(page.locator('[data-test="remote-clients-empty"]')).toBeVisible()
  expect((await api('GET', '/oauth/remote/clients')).data.clients ?? []).toHaveLength(0)
})

test('pending request: hostile strings stay text, approval needs the typed code, wrong code and deny', async ({ page }) => {
  const hostile = '<img src=x onerror="window.__pwned=1">Evil'
  const now = Date.now()
  let pending = [{
    request_id: 'req-1', client_id: 'chatgpt', display_name: hostile, profile: ON, profile_max_tier: 'read', eligible: true,
    redirect_host: 'chatgpt.com', reported_name: hostile, requester_address: '203.0.113.9', existing_logins: 0, status: 'pending',
    created_at: new Date(now).toISOString(), expires_at: new Date(now + 300_000).toISOString(),
  }]
  const approvals: Array<Record<string, unknown>> = []
  await page.route('**/api/v1/oauth/remote/requests', route => route.fulfill({ json: { success: true, data: { requests: pending } } }))
  await page.route('**/api/v1/oauth/remote/requests/approve', route => {
    const body = JSON.parse(route.request().postData() || '{}')
    approvals.push(body)
    if (body.code !== 'K7QM-4XTP') {
      return route.fulfill({ status: 422, json: { success: false, error: 'that code does not match a waiting sign-in', code: 'wrong_code' } })
    }
    pending = []
    return route.fulfill({ json: { success: true, data: { request_id: body.request_id, status: 'approved' } } })
  })
  let denied = ''
  await page.route('**/api/v1/oauth/remote/requests/*/deny', route => {
    denied = route.request().url()
    pending = []
    return route.fulfill({ json: { success: true, data: { denied: true } } })
  })

  await goto(page, '/clients?view=remote')
  const card = page.locator('[data-test="remote-request-req-1"]')
  await expect(card).toBeVisible()
  // Client strings are text: no element was injected and the script never ran.
  await expect(card.locator('img')).toHaveCount(0)
  expect(await page.evaluate(() => (window as unknown as { __pwned?: number }).__pwned)).toBeUndefined()
  await expect(card.locator('[data-test="remote-request-name"]')).toHaveText(hostile)
  await expect(card).toContainText('unverified')
  await expect(card.locator('[data-test="remote-approve-req-1"]')).toBeDisabled()
  await shot(page, '07-pending-request')

  await card.locator('[data-test="remote-code-req-1"]').fill('WRONG-CODE')
  await card.locator('[data-test="remote-approve-req-1"]').click()
  await expect(card.locator('[data-test="remote-request-error-req-1"]')).toContainText('does not match')
  await expect(card.locator('[data-test="remote-code-req-1"]')).toHaveValue('')
  expect(approvals[0]).toEqual({ request_id: 'req-1', code: 'WRONG-CODE' })
  await shot(page, '08-wrong-code')

  await card.locator('[data-test="remote-code-req-1"]').fill('K7QM-4XTP')
  await card.locator('[data-test="remote-approve-req-1"]').click()
  await expect(page.locator('[data-test="remote-pending-empty"]')).toBeVisible()
  expect(approvals[1]).toEqual({ request_id: 'req-1', code: 'K7QM-4XTP' })

  // Deny.
  pending = [{ ...({} as object), request_id: 'req-2', client_id: 'chatgpt', display_name: 'ChatGPT', profile: ON, profile_max_tier: 'read', eligible: true,
    redirect_host: 'chatgpt.com', requester_address: 'unknown', existing_logins: 1, status: 'pending',
    created_at: new Date(now).toISOString(), expires_at: new Date(now + 300_000).toISOString() }] as typeof pending
  await page.reload({ waitUntil: 'domcontentloaded' })
  await page.locator('[data-test="remote-deny-req-2"]').click()
  await expect(page.locator('[data-test="remote-pending-empty"]')).toBeVisible()
  expect(denied).toContain('/requests/req-2/deny')
})

test('no uncaught page errors', async () => {
  expect(pageErrors, pageErrors.join('\n')).toEqual([])
})
