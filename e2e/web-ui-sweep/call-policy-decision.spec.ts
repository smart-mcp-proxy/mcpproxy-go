import { expect, test, type Page } from '@playwright/test'
import fs from 'node:fs'
import path from 'node:path'
import { api } from './profiles-seed'

// Spec 149 FR-045a / Spec 124 FR-062a: which policy rule let a call through or
// refused it, in the Activity detail drawer and in the session timeline. One
// token makes three calls: one an allow rule admits, one a deny rule refuses,
// one only the profile's tier admits. Needs the fixture upstream
// (`SWEEP_SERVER_NAME`, tools `echo` and `ping`); what it creates is run-unique.
const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''
const SERVER = process.env.SWEEP_SERVER_NAME || ''
const RUN = Date.now().toString(36)
const NAME = `e2e-decision-${RUN}`
const ALLOW = 'allow-greetings'
const DENY = 'no-secrets'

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

/** The three calls, in one MCP session. */
async function makeCalls(token: string) {
  const headers: Record<string, string> = { 'Content-Type': 'application/json', Accept: 'application/json, text/event-stream', 'X-API-Key': token }
  const rpc = async (body: unknown) => {
    const r = await fetch(`${BASE}/mcp`, { method: 'POST', headers, body: JSON.stringify(body) })
    const raw = await r.text()
    expect(r.ok, raw).toBe(true)
    const sid = r.headers.get('mcp-session-id')
    if (sid) headers['Mcp-Session-Id'] = sid
    return raw
  }
  await rpc({ jsonrpc: '2.0', id: 1, method: 'initialize', params: { protocolVersion: '2025-03-26', capabilities: {}, clientInfo: { name: 'e2e-decision', version: '1.0' } } })
  await rpc({ jsonrpc: '2.0', method: 'notifications/initialized' })
  const call = (id: number, tool: string, args: unknown) =>
    rpc({ jsonrpc: '2.0', id, method: 'tools/call', params: { name: 'call_tool_read', arguments: { name: `${SERVER}:${tool}`, args_json: JSON.stringify(args) } } })
  await call(2, 'echo', { text: 'hello' })
  expect(await call(3, 'echo', { text: 'secret' })).toContain(DENY)
  await call(4, 'ping', {})
}

let rows: Record<'allowed' | 'refused' | 'tier', any>
let session = ''
const pageErrors: string[] = []

test.beforeAll(async () => {
  expect((await api('POST', '/profiles', { name: NAME, title: 'E2E call decision', servers: [SERVER], max_tier: 'read' })).status).toBe(201)
  const got = await api('GET', '/policy')
  const doc = got.data.document
  doc.requires = Array.from(new Set([...(doc.requires ?? []), 'args']))
  doc.profiles[NAME].rules = [
    { id: ALLOW, effect: 'allow', tools: [`${SERVER}:echo`], args: { text: { one_of: ['hello', 'hi'] } } },
    { id: DENY, effect: 'deny', tools: [`${SERVER}:echo`], args: { text: { equals: 'secret' } } },
  ]
  const put = await fetch(`${BASE}/api/v1/policy`, { method: 'PUT', headers: { 'X-API-Key': KEY, 'Content-Type': 'application/json', 'If-Match': `"${got.data.revision}"` }, body: JSON.stringify({ document: doc }) })
  expect(put.status, await put.text()).toBe(200)
  const tok = await api('POST', '/tokens', { name: NAME, profile: NAME, allowed_servers: [SERVER], permissions: ['read'], expires_in: '24h' })
  expect(tok.status, JSON.stringify(tok.data)).toBe(201)
  await makeCalls(tok.data.token)
  await expect.poll(async () => {
    const list = (await api('GET', `/activity?token=${NAME}&limit=20`)).data.activities as any[]
    rows = {
      allowed: list.find(a => a.type === 'tool_call' && a.tool_name === 'echo'),
      refused: list.find(a => a.type === 'policy_decision' && a.tool_name === 'echo'),
      tier: list.find(a => a.type === 'tool_call' && a.tool_name === 'ping'),
    }
    return Object.values(rows).every(Boolean)
  }).toBe(true)
  session = rows.allowed.work_session_id
  expect(session).toBeTruthy()
})

test.beforeEach(async ({ page }) => {
  page.on('pageerror', err => pageErrors.push(String(err)))
})

async function openRow(page: Page, id: string) {
  await page.goto(url(`/activity?view=all&token=${NAME}`))
  await page.getByTestId(`activity-open-${id}`).click()
  return page.locator('[data-test="activity-detail-panel"]')
}

test('an allowed call names the rule that let it through and links to it', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 1000 })
  const panel = await openRow(page, rows.allowed.id)
  await shot(page, '01-drawer-allowed')
  const policy = panel.getByTestId('activity-call-policy')
  await expect(policy.getByTestId('rule-ref-id')).toHaveText(ALLOW)
  await expect(policy.getByTestId('rule-ref-source')).toContainText('one_of')
  await expect(policy.getByTestId('rule-ref-fix')).toHaveCount(0)
  await policy.getByTestId('rule-ref-link').click()
  await expect(page).toHaveURL(new RegExp(`/profiles/${NAME}\\?rule=${ALLOW}&revision=\\d+`))
  await expect(page.getByTestId('policy-source').locator('[data-highlight="true"]').first()).toContainText(ALLOW)
})

test('a call no allow rule decided says the tier did', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 1000 })
  const panel = await openRow(page, rows.tier.id)
  await shot(page, '02-drawer-tier')
  await expect(panel.getByTestId('call-policy-tier')).toHaveText('No allow rule decided this call. The tool is read tier, and the profile allows up to read.')
})

test('the timeline names the decision of each call, and the rule in the opened row', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 1000 })
  await page.goto(url(`/activity?view=sessions&ws=${session}&at=end`))
  await expect(page.getByTestId('timeline-table')).toBeVisible()
  await shot(page, '03-timeline')
  const chips = page.getByTestId('timeline-policy')
  await expect(chips).toHaveText([`allowed by ${ALLOW}`, `refused by ${DENY}`, 'allowed by tier: read'])
  const row = page.getByTestId('timeline-row').filter({ hasText: `refused by ${DENY}` })
  await row.getByRole('button').click()
  const index = await row.getAttribute('data-index')
  await expect(page.getByTestId(`timeline-policy-detail-${index}`).getByTestId('rule-ref-source')).toContainText('secret')
  await shot(page, '04-timeline-opened')
})

test('at 390 px and in the dark theme the chips fit and the page does not scroll sideways', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  for (const theme of ['corporate', 'dark']) {
    await page.goto(url(`/activity?view=sessions&ws=${session}&at=end`))
    await page.evaluate(t => document.documentElement.setAttribute('data-theme', t), theme)
    await expect(page.getByTestId('timeline-policy').first()).toBeVisible()
    const overflow = await page.evaluate(() => {
      const wrap = document.querySelector('[data-test="timeline-table"]')!.parentElement!
      return [document.documentElement.scrollWidth - document.documentElement.clientWidth, wrap.scrollWidth - wrap.clientWidth]
    })
    expect(overflow).toEqual([0, 0])
    await page.getByTestId('timeline-table').scrollIntoViewIfNeeded()
    await shot(page, `05-timeline-390-${theme}`)
  }
  await page.setViewportSize({ width: 1440, height: 1000 })
  await shot(page, '06-timeline-dark')
})

test.afterAll(async () => {
  expect(pageErrors, 'uncaught page errors').toEqual([])
  const quiet = async (run: () => Promise<unknown>) => { try { await run() } catch { /* best effort */ } }
  await quiet(() => api('DELETE', `/tokens/${NAME}`))
  await quiet(() => api('DELETE', `/tokens/${NAME}/permanent`))
  await quiet(() => api('DELETE', `/profiles/${NAME}?force=true`))
})
