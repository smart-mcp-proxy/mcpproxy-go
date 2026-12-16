import { expect, test, type Page } from '@playwright/test'
import fs from 'node:fs'
import path from 'node:path'
import { api } from './profiles-seed'

// Spec 149 slice 5a: the policy rule editor, Save with the diff, a conflict, a
// proposal, the history with rollback, and Check one tool, against a real core
// (`SWEEP_SERVER_NAME` = a connected stdio upstream). Everything it creates is
// run-unique. The core's policy must be in force (any profile creates it).
const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''
const SERVER = process.env.SWEEP_SERVER_NAME || ''
const RUN = Date.now().toString(36)
const PROFILE = `e2e-pol-${RUN}`
const PROPOSER = `e2e-prop-${RUN}`

test.describe.configure({ mode: 'serial', retries: 0 })
test.use({ testIdAttribute: 'data-test' })
test.skip(!SERVER, 'SWEEP_SERVER_NAME (a connected upstream) is required')

function url(route: string) {
  const sep = route.includes('?') ? '&' : '?'
  return `${BASE}/ui${route}${sep}apikey=${encodeURIComponent(KEY)}`
}
async function shot(page: Page, name: string, locator?: ReturnType<Page['locator']>) {
  await page.waitForTimeout(400) // let button colour transitions settle
  const body = locator ? await locator.screenshot() : await page.screenshot({ fullPage: false })
  await test.info().attach(name, { body, contentType: 'image/png' })
  const dir = process.env.SWEEP_SCREENSHOT_DIR
  if (dir) {
    fs.mkdirSync(dir, { recursive: true })
    fs.writeFileSync(path.join(dir, `${name}.png`), body)
  }
}
async function head(): Promise<number> {
  return (await api('GET', '/policy')).data.revision
}
const pageErrors: string[] = []

test.beforeAll(async () => {
  const created = await api('POST', '/profiles', { name: PROFILE, title: 'E2E Policy', servers: [SERVER], max_tier: 'read', tools: { deny: [`${SERVER}:echo*`] } })
  expect(created.status).toBe(201)
  // A proposer profile and its token, then a widening proposal from that token.
  const got = await api('GET', '/policy')
  const doc = got.data.document
  doc.profiles[PROPOSER] = { title: 'E2E proposer', servers: [SERVER], max_tier: 'read', capabilities: { policy: 'propose' } }
  const put = await fetch(`${BASE}/api/v1/policy`, { method: 'PUT', headers: { 'X-API-Key': KEY, 'Content-Type': 'application/json', 'If-Match': `"${got.data.revision}"` }, body: JSON.stringify({ document: doc }) })
  expect(put.status).toBe(200)
  const tok = await api('POST', '/tokens', { name: `e2e-proposer-${RUN}`, profile: PROPOSER, expires_in: '24h' })
  const token = tok.data.token as string
  const patch = await fetch(`${BASE}/api/v1/policy/rules`, {
    method: 'PATCH',
    headers: { 'X-API-Key': token, 'Content-Type': 'application/json', 'If-Match': `"${await head()}"` },
    body: JSON.stringify({ ops: [{ op: 'add', profile: PROPOSER, id: 'allow-echo', rule: { id: 'allow-echo', effect: 'allow', tools: [`${SERVER}:echo`] } }], reason: 'The test agent needs echo' }),
  })
  expect(patch.status).toBe(202)
})

test.beforeEach(async ({ page }) => {
  page.on('pageerror', err => pageErrors.push(String(err)))
})
test.afterAll(() => {
  expect(pageErrors, 'uncaught page errors').toEqual([])
})

test('Profiles page shows proposals and the history', async ({ page }) => {
  await page.goto(url('/profiles'))
  await expect(page.getByTestId(`profile-card-${PROFILE}`)).toBeVisible()
  await expect(page.getByTestId('policy-proposals')).toBeVisible()
  await expect(page.getByTestId('policy-proposals-count')).toHaveText(/[1-9]/)
  await expect(page.getByTestId('policy-history')).toBeVisible()
  await expect(page.getByTestId('policy-health-banner')).toHaveCount(0)
  await page.getByTestId('policy-proposals').scrollIntoViewIfNeeded()
  await shot(page, '01-profiles-proposals-history')
})

test('editor lists the rules; an argument condition is checked and a bad condition shows the server message as is', async ({ page }) => {
  await page.goto(url(`/profiles/${PROFILE}`))
  await expect(page.getByTestId('policy-rule-id-0')).toHaveText('deny-1')
  await expect(page.getByTestId('profile-changed-elsewhere')).toHaveCount(0)
  await page.getByTestId('policy-rule-toggle-0').click()
  await page.getByTestId('policy-rule-0-arg-add').click()
  await page.getByTestId('policy-rule-0-arg-path-0').fill('force')
  await page.getByTestId('policy-rule-0-arg-type-0').selectOption('boolean')
  await page.getByTestId('policy-rule-0-arg-value-0').selectOption('true')
  await page.getByTestId('policy-rule-0-when').fill('args.force == true')
  await expect(page.getByTestId('policy-rule-0-when-status')).toContainText('The server accepts this condition.')
  await expect(page.getByTestId('policy-rule-0-args-error')).toHaveCount(0)
  // A condition the server refuses: the message is the server's own (validate route), not a guess of the form.
  const bad = 'args.force =='
  await page.getByTestId('policy-rule-0-when').fill(bad)
  const status = page.getByTestId('policy-rule-0-when-status')
  await expect(status.locator('[role="alert"]')).toHaveCount(1)
  const v = await api('POST', '/policy/validate', { document: { version: 'mcpproxy.policy/v1', requires: ['args', 'cel'], profiles: { p: { servers: [SERVER], rules: [{ id: 'deny-1', effect: 'deny', tools: [`${SERVER}:echo*`], args: { force: { equals: true } }, when: bad }] } } } })
  const issue = v.data.errors.find((e: { path: string }) => e.path === '/profiles/p/rules/0/when')
  expect(issue).toBeTruthy()
  expect(await status.locator('[role="alert"]').textContent()).toBe(issue.message)
  await page.getByTestId('policy-rules').scrollIntoViewIfNeeded()
  await shot(page, '02-rule-form-live-validation', page.getByTestId('policy-rules'))
  await page.getByTestId('profile-editor-discard').click()
  await expect(page.getByTestId('profile-save-status')).not.toHaveText('Unsaved changes')
})

test('rules with args and when are kept as loaded when another field is saved', async ({ page }) => {
  const name = `e2e-args-${RUN}`
  const rules = [
    { id: 'deny-args', effect: 'deny', tools: [`${SERVER}:echo`], description: 'kept as loaded', args: {
      message: { matches: '^secret-.*$' },
      count: { min: 1.5, optional: true },
      tags: { one_of: ['a', 'b'] },
    }, when: "args.message != 'ok'" },
    { id: 'deny-when', effect: 'deny', tools: [`${SERVER}:add`], when: 'has(args.a) && args.a > 5' },
  ]
  const got = await api('GET', '/policy')
  const doc = got.data.document
  doc.requires = [...new Set([...(doc.requires ?? []), 'args', 'cel'])]
  doc.profiles[name] = { title: 'E2E args', servers: [SERVER], max_tier: 'read', rules }
  const put = await fetch(`${BASE}/api/v1/policy`, { method: 'PUT', headers: { 'X-API-Key': KEY, 'Content-Type': 'application/json', 'If-Match': `"${got.data.revision}"` }, body: JSON.stringify({ document: doc }) })
  expect(put.status).toBe(200)
  const loaded = (await api('GET', '/policy')).data.document.profiles[name].rules

  await page.goto(url(`/profiles/${name}`))
  await expect(page.getByTestId('policy-rule-id-0')).toHaveText('deny-args')
  await expect(page.getByTestId('policy-rule-id-1')).toHaveText('deny-when')
  const before = await head()
  await page.locator('#profile-title').fill('E2E args edited')
  await page.getByTestId('profile-editor-save').click()
  const dialog = page.getByTestId('policy-diff-dialog')
  await expect(dialog.getByTestId('policy-diff-changes')).toContainText(`Changes title of profile ${name}`)
  await expect(dialog.getByTestId('policy-diff-changes')).not.toContainText('rule')
  await dialog.getByTestId('policy-diff-confirm').click()
  await expect(page.getByTestId('profile-save-status')).toHaveText(`Saved as revision ${before + 1}`)
  const after = (await api('GET', '/policy')).data.document.profiles[name]
  expect(after.title).toBe('E2E args edited')
  expect(after.rules).toEqual(loaded)
  expect(JSON.stringify(after.rules)).toBe(JSON.stringify(loaded))
  await api('DELETE', `/profiles/${name}`)
})

test('Save shows the diff and the backup notice, then writes against the loaded revision', async ({ page }) => {
  await page.goto(url(`/profiles/${PROFILE}`))
  await expect(page.getByTestId('policy-rule-id-0')).toBeVisible()
  const before = await head()
  await page.locator('#profile-title').fill('E2E Policy edited')
  await page.getByTestId('policy-rule-add').click()
  await page.getByTestId('policy-rule-1-tools').fill(`${SERVER}:add*`)
  await page.getByTestId('profile-editor-save').click()
  const dialog = page.getByTestId('policy-diff-dialog')
  await expect(dialog.getByTestId('policy-diff-changes')).toContainText(`Adds rule deny-2 in profile ${PROFILE}`)
  await expect(dialog.getByTestId('policy-diff-changes')).toContainText(`Changes title of profile ${PROFILE}`)
  await expect(dialog.getByTestId('policy-diff-backup')).toContainText(`Revision ${before} stays in the history`)
  await expect(dialog.getByTestId('policy-diff-confirm')).toBeEnabled()
  await shot(page, '03-save-diff-dialog')
  await dialog.getByTestId('policy-diff-confirm').click()
  await expect(page.getByTestId('profile-save-status')).toHaveText(`Saved as revision ${before + 1}`)
  const after = await api('GET', '/policy')
  expect(after.data.revision).toBe(before + 1)
  expect(after.data.document.profiles[PROFILE].title).toBe('E2E Policy edited')
  expect(after.data.document.profiles[PROFILE].rules).toEqual([
    { id: 'deny-1', effect: 'deny', tools: [`${SERVER}:echo*`] },
    { id: 'deny-2', effect: 'deny', tools: [`${SERVER}:add*`] },
  ])
  // The source view marks the rule's lines.
  await page.getByTestId('policy-rule-show-source-1').click()
  await expect(page.getByTestId('policy-source-section').locator('[data-highlight="true"]').first()).toContainText('- id: deny-2')
  await shot(page, '04-source-rule-highlight', page.getByTestId('policy-source-section'))
})

test('a change made elsewhere while the dialog is open is reported as a conflict with Reload', async ({ page }) => {
  await page.goto(url(`/profiles/${PROFILE}`))
  await expect(page.getByTestId('policy-rule-id-0')).toBeVisible()
  await page.locator('#profile-title').fill('Conflicting edit')
  await page.getByTestId('profile-editor-save').click()
  await expect(page.getByTestId('policy-diff-confirm')).toBeEnabled()
  // Another writer moves the head.
  const r = await api('PUT', `/profiles/${PROPOSER}`, { name: PROPOSER, title: 'E2E proposer (moved)', servers: [SERVER], max_tier: 'read' })
  expect(r.status).toBe(200)
  await page.getByTestId('policy-diff-confirm').click()
  await expect(page.getByTestId('policy-save-conflict')).toContainText('Nothing was saved')
  await shot(page, '05-conflict-reload')
  await page.getByTestId('policy-save-reload').click()
  await expect(page.locator('#profile-title')).toHaveValue('E2E Policy edited')
  // Opening Save on a stale base now is refused in the dialog, before sending.
  await page.locator('#profile-title').fill('Stale edit')
  await api('PUT', `/profiles/${PROPOSER}`, { name: PROPOSER, title: 'E2E proposer (moved again)', servers: [SERVER], max_tier: 'read' })
  await page.getByTestId('profile-editor-save').click()
  await expect(page.getByTestId('policy-diff-stale')).toBeVisible()
  await expect(page.getByTestId('policy-diff-confirm')).toBeDisabled()
  await shot(page, '06-stale-before-send')
  await page.getByTestId('policy-diff-reload').click()
  await expect(page.locator('#profile-title')).toHaveValue('E2E Policy edited')
})

test('a proposal is reviewed with its diff and approved', async ({ page }) => {
  await page.goto(url('/profiles'))
  // The PUT in the conflict test made the proposal stale: rebase it first.
  const list = (await api('GET', '/policy/proposals')).data.proposals as Array<{ id: string; state: string; proposer_name?: string }>
  const p = list.find(x => x.proposer_name === `e2e-proposer-${RUN}`)!
  await page.getByTestId(`policy-proposal-review-${p.id}`).click()
  const body = page.getByTestId(`policy-proposal-body-${p.id}`)
  await expect(body).toContainText('allow-echo')
  await expect(body.getByTestId('policy-proposal-backup')).toBeVisible()
  if (await body.getByTestId(`policy-proposal-rebase-${p.id}`).count()) {
    await shot(page, '07a-proposal-stale-rebase')
    await body.getByTestId(`policy-proposal-rebase-${p.id}`).click()
    await expect(page.getByTestId('policy-proposals-result')).toContainText('Rebased')
  }
  await expect(body.getByTestId(`policy-proposal-approve-${p.id}`)).toBeVisible()
  await shot(page, '07-proposal-review')
  await body.getByTestId(`policy-proposal-approve-${p.id}`).click()
  await expect(page.getByTestId('policy-proposals-result')).toContainText(`Approved ${p.id}`)
  const doc = (await api('GET', '/policy')).data.document
  expect(doc.profiles[PROPOSER].rules).toEqual([{ id: 'allow-echo', effect: 'allow', tools: [`${SERVER}:echo`] }])
})

test('history shows a diff and the source, and rolls back after its own diff', async ({ page }) => {
  await page.goto(url('/profiles'))
  const h = await head()
  const target = h - 1
  await page.getByTestId(`policy-revision-diff-${h}`).click()
  await expect(page.getByTestId(`policy-revision-diff-body-${h}`)).toContainText('rule')
  await page.getByTestId(`policy-revision-source-${target}`).click()
  await expect(page.getByTestId(`policy-revision-yaml-${target}`)).toContainText('version: mcpproxy.policy/v1')
  await shot(page, '08-history-diff-source', page.getByTestId('policy-history'))
  await page.getByTestId(`policy-revision-rollback-${target}`).click()
  const dialog = page.getByTestId('policy-diff-dialog')
  await expect(dialog.getByTestId('policy-diff-changes')).toContainText('allow-echo')
  await expect(dialog.getByTestId('policy-diff-backup')).toContainText(`Revision ${h} stays in the history`)
  await shot(page, '09-rollback-diff')
  await dialog.getByTestId('policy-diff-confirm').click()
  await expect(page.getByTestId('policy-history-result')).toContainText(`Rolled back to revision ${target}`)
  const doc = (await api('GET', '/policy')).data.document
  expect(doc.profiles[PROPOSER].rules ?? []).toEqual([])
})

test('Check one tool explains a decision under the unsaved form', async ({ page }) => {
  await page.goto(url(`/profiles/${PROFILE}`))
  await expect(page.getByTestId('policy-rule-id-0')).toBeVisible()
  await page.getByTestId('profile-try-tool').fill(`${SERVER}:echo`)
  await page.getByTestId('profile-try-check').click()
  await expect(page.getByTestId('profile-try-verdict')).toBeVisible()
  await expect(page.getByTestId('profile-try-no-args')).toContainText('no arguments')
  await page.getByTestId('profile-try-explain').scrollIntoViewIfNeeded()
  await shot(page, '10-check-one-tool', page.getByTestId('profile-try'))
})

test.afterAll(async () => {
  const quiet = async (run: () => Promise<unknown>) => { try { await run() } catch { /* best effort */ } }
  await quiet(() => api('DELETE', `/tokens/e2e-proposer-${RUN}/permanent`))
  await quiet(() => api('DELETE', `/profiles/${PROFILE}?force=true`))
  await quiet(() => api('DELETE', `/profiles/${PROPOSER}?force=true`))
})
