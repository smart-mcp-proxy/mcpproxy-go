import { expect, test, type Page } from '@playwright/test'
import fs from 'node:fs'
import path from 'node:path'
import { api } from './profiles-seed'

// Spec 149 slice 5b (US7): a call refused by a policy rule, seen in Activity:
// the rule reference, its link into the profile editor, "the current policy
// differs", Fix this through the diff dialog (then the same call passes), a
// policy_change row linking to its revision diff, and Try it with sample
// arguments. Needs the fixture upstream (`SWEEP_SERVER_NAME`, tool `echo`);
// everything it creates is run-unique.
const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''
const SERVER = process.env.SWEEP_SERVER_NAME || ''
const RUN = Date.now().toString(36)
const PROFILE = `e2e-ref-${RUN}`
const TOKEN = `e2e-ref-${RUN}`
const RULE = 'echo-text-hello'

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

async function putDocument(mutate: (doc: any) => void): Promise<number> {
  const got = await api('GET', '/policy')
  const doc = got.data.document
  mutate(doc)
  const put = await fetch(`${BASE}/api/v1/policy`, { method: 'PUT', headers: { 'X-API-Key': KEY, 'Content-Type': 'application/json', 'If-Match': `"${got.data.revision}"` }, body: JSON.stringify({ document: doc }) })
  const body = await put.json()
  expect(put.status, JSON.stringify(body)).toBe(200)
  return body.data.revision.id
}

let token = ''
/** One echo call through /mcp with the run's token; returns the tool result text. */
async function echo(text: string): Promise<{ isError: boolean; text: string }> {
  const endpoint = `${BASE}/mcp`
  const headers: Record<string, string> = { 'Content-Type': 'application/json', Accept: 'application/json, text/event-stream', 'X-API-Key': token }
  const rpc = async (body: unknown) => {
    const r = await fetch(endpoint, { method: 'POST', headers, body: JSON.stringify(body) })
    const raw = await r.text()
    expect(r.ok, raw).toBe(true)
    const sid = r.headers.get('mcp-session-id')
    if (sid) headers['Mcp-Session-Id'] = sid
    const json = raw.startsWith('{') ? raw : (raw.split('\n').find(l => l.startsWith('data:')) ?? 'data: {}').slice(5)
    return JSON.parse(json)
  }
  await rpc({ jsonrpc: '2.0', id: 1, method: 'initialize', params: { protocolVersion: '2025-03-26', capabilities: {}, clientInfo: { name: 'e2e-ref-client', version: '1.0' } } })
  await fetch(endpoint, { method: 'POST', headers, body: JSON.stringify({ jsonrpc: '2.0', method: 'notifications/initialized' }) })
  const out = await rpc({ jsonrpc: '2.0', id: 2, method: 'tools/call', params: { name: 'call_tool_read', arguments: { name: `${SERVER}:echo`, args_json: JSON.stringify({ text }) } } })
  try { await fetch(endpoint, { method: 'DELETE', headers }) } catch { /* best effort */ }
  const result = out.result ?? {}
  return { isError: Boolean(result.isError) || Boolean(out.error), text: JSON.stringify(out) }
}

let decisionId = ''
const pageErrors: string[] = []

test.beforeAll(async () => {
  const created = await api('POST', '/profiles', { name: PROFILE, title: 'E2E rule reference', servers: [SERVER], max_tier: 'read' })
  expect(created.status).toBe(201)
  await putDocument(doc => {
    doc.requires = Array.from(new Set([...(doc.requires ?? []), 'args']))
    doc.profiles[PROFILE].rules = [{ id: RULE, effect: 'require', tools: [`${SERVER}:echo`], args: { text: { one_of: ['hello'] } } }]
  })
  const tok = await api('POST', '/tokens', { name: TOKEN, profile: PROFILE, allowed_servers: [SERVER], permissions: ['read'], expires_in: '24h' })
  expect(tok.status, JSON.stringify(tok.data)).toBe(201)
  token = tok.data.token as string
  const refused = await echo('acme')
  expect(refused.isError, refused.text).toBe(true)
  expect(refused.text).toContain(RULE)
  const rows = await api('GET', `/activity?rule_id=${RULE}&limit=5`)
  decisionId = rows.data.activities[0].id
  expect(decisionId).toBeTruthy()
})

test.beforeEach(async ({ page }) => {
  page.on('pageerror', err => pageErrors.push(String(err)))
})

async function openRow(page: Page, id: string) {
  await page.goto(url('/activity?view=all'))
  await page.getByTestId(`activity-open-${id}`).click()
  return page.locator('[data-test="activity-detail-panel"]')
}

test('a refused row names the rule, its revision and source, and links to it', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 1000 })
  const panel = await openRow(page, decisionId)
  const ref = panel.getByTestId('rule-ref')
  await expect(ref.getByTestId('rule-ref-id')).toHaveText(RULE)
  await expect(ref.getByTestId('rule-ref-reason')).toContainText('requirement')
  await expect(ref.getByTestId('rule-ref-argument')).toContainText('text')
  await expect(ref.getByTestId('rule-ref-source')).toContainText('one_of')
  await expect(ref.getByTestId('rule-ref-differs')).toHaveCount(0)
  await expect(ref.getByTestId('rule-ref-fix')).toBeVisible()
  await shot(page, '01-activity-rule-reference', panel)

  await ref.getByTestId('rule-ref-link').click()
  await expect(page).toHaveURL(new RegExp(`/profiles/${PROFILE}\\?rule=${RULE}&revision=\\d+`))
  await expect(page.getByTestId('policy-rule-toggle-0')).toHaveAttribute('aria-expanded', 'true')
  await expect(page.getByTestId('policy-source').locator('[data-highlight="true"]').first()).toContainText(RULE)
  await shot(page, '02-editor-at-rule')
})

test('after the rule changes, the row shows it as it was and says the current policy differs', async ({ page }) => {
  await putDocument(doc => { doc.profiles[PROFILE].rules[0].args.text.one_of = ['hello', 'hi'] })
  const panel = await openRow(page, decisionId)
  await expect(panel.getByTestId('rule-ref-differs')).toBeVisible()
  await expect(panel.getByTestId('rule-ref-source')).not.toContainText('hi')
  await shot(page, '03-activity-rule-differs', panel)
  await panel.getByTestId('rule-ref-link').click()
  await expect(page.getByTestId('policy-rule-link-older')).toContainText('The current policy differs')
  await shot(page, '04-editor-older-revision', page.getByTestId('policy-rule-link-older'))
})

test('Fix this: a checked candidate, the diff with the backup notice, then the same call passes', async ({ page }) => {
  const panel = await openRow(page, decisionId)
  await panel.getByTestId('rule-ref-fix').click()
  const dialog = page.getByTestId('fix-dialog')
  await expect(dialog.getByTestId('fix-candidate-0')).toBeVisible()
  await shot(page, '05-fix-candidates')
  const candidates = dialog.locator('[data-test^="fix-candidate-"]')
  const n = await candidates.count()
  let pick = 0
  for (let i = 0; i < n; i++) if ((await candidates.nth(i).textContent())?.includes('acme')) { pick = i; break }
  await dialog.getByTestId(`fix-choose-${pick}`).click()
  await expect(dialog.getByTestId('fix-chosen')).toBeVisible()
  await shot(page, '06-fix-rule-form')
  await dialog.getByTestId('fix-review').click()
  const diff = page.getByTestId('policy-diff-dialog')
  await expect(diff.getByTestId('policy-diff-changes')).toContainText(RULE)
  await expect(diff.getByTestId('policy-diff-backup')).toContainText('stays in the history')
  await shot(page, '07-fix-diff')
  await diff.getByTestId('policy-diff-confirm').click()
  await expect(dialog.getByTestId('fix-result')).toContainText('Saved as policy revision')
  await shot(page, '08-fix-saved')
  const again = await echo('acme')
  expect(again.isError, again.text).toBe(false)
})

test('the policy_change row of the fix links to its revision diff', async ({ page }) => {
  const rows = await api('GET', '/activity?type=policy_change&limit=5')
  const row = rows.data.activities.find((a: any) => a.policy_change?.outcome === 'applied' && a.policy_change?.door === 'rest')
    ?? rows.data.activities.find((a: any) => a.policy_change?.outcome === 'applied')
  expect(row).toBeTruthy()
  await page.goto(url('/activity?view=all&type=policy_change'))
  await page.getByTestId(`activity-open-${row.id}`).click()
  const panel = page.locator('[data-test="activity-detail-panel"]')
  const change = panel.getByTestId('activity-policy-change')
  await expect(change.getByTestId('activity-policy-change-outcome')).toHaveText('Applied')
  await shot(page, '09-activity-policy-change', panel)
  await change.getByTestId('activity-policy-change-revision-link').click()
  await expect(page.getByTestId(`policy-revision-diff-body-${row.policy_change.revision}`)).toBeVisible()
  await shot(page, '10-revision-diff-from-activity', page.getByTestId('policy-history'))
})

test('Try it with sample arguments names the deciding rule', async ({ page }) => {
  await page.goto(url(`/profiles/${PROFILE}`))
  await expect(page.getByTestId('policy-rule-id-0')).toHaveText(RULE)
  await page.getByTestId('profile-try-tool').fill(`${SERVER}:echo`)
  await page.getByTestId('profile-try-args').fill('{"text": "nope"}')
  await page.getByTestId('profile-try-check').click()
  await expect(page.getByTestId('profile-try-rule')).toContainText(RULE)
  await page.getByTestId('profile-try-explain').scrollIntoViewIfNeeded()
  await shot(page, '11-try-sample-arguments', page.getByTestId('profile-try'))
})

test.afterAll(async () => {
  expect(pageErrors, 'uncaught page errors').toEqual([])
  const quiet = async (run: () => Promise<unknown>) => { try { await run() } catch { /* best effort */ } }
  await quiet(() => api('DELETE', `/tokens/${TOKEN}`))
  await quiet(() => api('DELETE', `/tokens/${TOKEN}/permanent`))
  await quiet(() => api('DELETE', `/profiles/${PROFILE}?force=true`))
})
