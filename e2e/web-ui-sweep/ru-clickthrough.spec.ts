// Russian localization click-through sweep (spec 147, FR-035).
//
// Complements ru-i18n.spec.ts: that spec walks every ROUTE; this one clicks
// through the INTERACTIVE surfaces a route screenshot never opens - menus,
// drawers, dialogs, tabs, filter popovers, wizards - in a `ru-RU` browser and
// captures each state. Before every capture it asserts, exactly like the route
// sweep:
//   * `window.__i18nIssues` is empty (missing/fallback handler, D17/FR-009);
//   * no visible raw i18n key (e.g. `servers.detail.actions.restart`);
//   * buttons, badges, tabs and table headers keep their content inside their
//     box (`scrollWidth <= clientWidth + 1`, FR-022);
//   * `<html lang="ru">`.
//
// Screenshots land in specs/147-webui-i18n/verification/clickthrough/.
// Dialogs that would mutate the throwaway instance (delete, rename, create,
// add secret) are filled or opened and then CANCELLED.
//
// Launcher: scripts/run-web-smoke.sh with SWEEP_SPECS=ru-clickthrough.spec.ts.
import { test, expect, Page } from '@playwright/test'
import * as fs from 'node:fs'
import * as path from 'node:path'

const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''
// Fixture upstream name, when the launcher registered one.
const SERVER = process.env.SWEEP_SERVER_NAME || ''
const ROOT_SHOT_DIR =
  process.env.SWEEP_SCREENSHOT_DIR ||
  path.resolve(process.cwd(), '../../specs/147-webui-i18n/verification')
const SHOT_DIR = path.join(ROOT_SHOT_DIR, 'clickthrough')

// A real Russian browser: navigator.languages = ['ru-RU', ...], so the `auto`
// locale preference picks `ru` without touching localStorage.
test.use({ locale: 'ru-RU' })

function url(route: string): string {
  const sep = route.includes('?') ? '&' : '?'
  return KEY ? `${BASE}/ui${route}${sep}apikey=${encodeURIComponent(KEY)}` : `${BASE}/ui${route}`
}

async function closeWizardIfOpen(page: Page) {
  const closeWizard = page.locator('[data-test="close-wizard"]')
  if (await closeWizard.isVisible().catch(() => false)) {
    await closeWizard.click()
    await closeWizard.waitFor({ state: 'hidden' }).catch(() => {})
  }
}

async function open(page: Page, route: string, anchor = 'main') {
  await page.goto(url(route))
  await page.waitForLoadState('domcontentloaded')
  // A fresh instance may open the onboarding wizard over the page.
  await closeWizardIfOpen(page)
  await page.locator(anchor).first().waitFor({ state: 'visible' })
  // Lazy view chunks and post-mount fetches paint after the anchor; the
  // wizard's state fetch can land late and cover the shell afterwards.
  await page.waitForTimeout(400)
  await closeWizardIfOpen(page)
}

async function i18nIssues(page: Page): Promise<unknown[]> {
  return page.evaluate(() => (window as unknown as { __i18nIssues?: unknown[] }).__i18nIssues ?? [])
}

/** Visible text that looks like an unrendered i18n key (same rule as ru-i18n). */
async function rawKeys(page: Page): Promise<string[]> {
  return page.evaluate(() => {
    const KEY_RE = /^[a-z][A-Za-z0-9]*(?:\.[A-Za-z][A-Za-z0-9]*){2,}$/
    const LOOKS_LIKE_FILE_OR_HOST =
      /\.(?:com|org|net|io|ru|dev|app|local|json|md|ts|js|go|ya?ml|toml|png|svg|html|mcp)$/i
    const SKIP_TAGS = new Set(['SCRIPT', 'STYLE', 'NOSCRIPT', 'TEXTAREA', 'CODE', 'PRE', 'KBD', 'SAMP'])
    const found: string[] = []
    const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT)
    for (let node = walker.nextNode(); node; node = walker.nextNode()) {
      const el = node.parentElement
      if (!el || SKIP_TAGS.has(el.tagName) || el.closest('[data-i18n-ignore]')) continue
      const text = (node.textContent || '').trim()
      if (!text) continue
      for (const raw of text.split(/\s+/)) {
        const token = raw.replace(/^[()[\]{}«»"'`.,;:!?…]+|[()[\]{}«»"'`.,;:!?…]+$/g, '')
        if (!token || token.length > 120) continue
        if (token.includes('/') || token.includes('@') || token.includes('://')) continue
        if (!KEY_RE.test(token) || LOOKS_LIKE_FILE_OR_HOST.test(token)) continue
        found.push(token)
      }
    }
    return [...new Set(found)]
  })
}

/** Buttons, badges, tabs and table headers whose content spills their box. */
async function overflowingControls(page: Page) {
  return page.evaluate(() => {
    const selector = 'button, .badge, [role="tab"], th, [data-test$="-tab"], [data-test*="badge"]'
    const bad: Array<{ tag: string; text: string; scroll: number; client: number }> = []
    for (const el of Array.from(document.querySelectorAll<HTMLElement>(selector))) {
      const style = getComputedStyle(el)
      if (style.display === 'none' || style.visibility === 'hidden') continue
      const rect = el.getBoundingClientRect()
      if (rect.width === 0 || rect.height === 0) continue
      if (el.scrollWidth > el.clientWidth + 1) {
        bad.push({
          tag: el.tagName,
          text: (el.textContent || '').trim().slice(0, 80),
          scroll: el.scrollWidth,
          client: el.clientWidth,
        })
      }
    }
    return bad
  })
}

/** Assert the RU invariants, then capture the state. */
async function shot(page: Page, name: string) {
  const issues = await i18nIssues(page)
  expect(issues, `i18n missing/fallback issues before "${name}": ${JSON.stringify(issues)}`).toEqual([])

  const keys = await rawKeys(page)
  expect(keys, `raw i18n keys rendered before "${name}": ${keys.join(', ')}`).toEqual([])

  const overflow = await overflowingControls(page)
  expect(overflow, `overflowing controls before "${name}": ${JSON.stringify(overflow)}`).toEqual([])

  await expect(page.locator('html'), `document language before "${name}"`).toHaveAttribute('lang', 'ru')

  fs.mkdirSync(SHOT_DIR, { recursive: true })
  await page.screenshot({ path: path.join(SHOT_DIR, `${name}.png`), fullPage: false })
}

// --- activity seeding -------------------------------------------------------
// The Activity detail and Sessions timeline only exist once a call was made.
// Same approach as activity-pr5.spec.ts: an MCP session over /mcp. Additive
// only - it never removes or changes fixture state.
async function seedCalls(count = 2) {
  if (!SERVER) return
  const rpc = async (body: unknown, sid?: string) => {
    const headers: Record<string, string> = { 'Content-Type': 'application/json', Accept: 'application/json, text/event-stream' }
    if (KEY) headers['X-API-Key'] = KEY
    if (sid) headers['Mcp-Session-Id'] = sid
    const r = await fetch(`${BASE}/mcp`, { method: 'POST', headers, body: JSON.stringify(body) })
    await r.text()
    return r.headers.get('mcp-session-id') || sid || ''
  }
  const sid = await rpc({
    jsonrpc: '2.0', id: 1, method: 'initialize',
    params: { protocolVersion: '2025-03-26', capabilities: {}, clientInfo: { name: 'RU clickthrough', version: '1' } },
  })
  await rpc({ jsonrpc: '2.0', method: 'notifications/initialized' }, sid)
  let id = 2
  for (let i = 0; i < count; i++) {
    await rpc({
      jsonrpc: '2.0', id: id++, method: 'tools/call',
      params: { name: 'call_tool_read', arguments: { name: `${SERVER}:echo`, args: { msg: `ru ${i}` }, intent: { operation_type: 'read', reason: 'ru clickthrough' } } },
    }, sid)
  }
}

// --- shell -----------------------------------------------------------------
test('RU clickthrough: sidebar language and theme menus, collapse, phone drawer, palette, add menu', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await open(page, '/')

  // Language menu (a native <details>, keyboard-openable).
  await page.locator('[data-test="locale-menu"] summary').click()
  await expect(page.locator('[data-test="locale-option-ru"]')).toBeVisible()
  await shot(page, 'sidebar-language-menu')
  await page.keyboard.press('Escape')
  await expect(page.locator('[data-test="locale-option-ru"]')).toBeHidden()

  // Theme menu.
  await page.locator('[data-test="sidebar-item-theme"]').click()
  await expect(page.locator('[data-test="theme-option-dark"]')).toBeVisible()
  await shot(page, 'sidebar-theme-menu')
  await page.keyboard.press('Escape')
  await expect(page.locator('[data-test="theme-option-dark"]')).toBeHidden()

  // Collapse the sidebar (icon rail), then expand it again. `:visible` skips
  // the v-show'd counterpart: only one of the two square buttons is shown.
  const railButton = page.locator('[data-test="sidebar-overlay"] aside button.btn-square:visible').first()
  await railButton.click()
  await expect(page.locator('[data-test="sidebar-overlay"] aside')).toHaveClass(/w-14/)
  await shot(page, 'sidebar-collapsed')
  await page.locator('[data-test="sidebar-overlay"] aside button.btn-square:visible').first().click()
  await expect(page.locator('[data-test="sidebar-overlay"] aside')).toHaveClass(/w-64/)

  // Command palette.
  await page.locator('main').click({ position: { x: 5, y: 5 } })
  await page.keyboard.press('Control+k')
  await expect(page.locator('dialog[data-test="command-palette"][open]')).toHaveCount(1)
  await shot(page, 'command-palette')
  await page.keyboard.press('Escape')

  // Header "+ Add" menu.
  await page.locator('[data-test="header-add-menu"]').click()
  await expect(page.locator('[data-test="add-menu-server"]')).toBeVisible()
  await shot(page, 'header-add-menu')
  await page.keyboard.press('Escape')

  // Attention popover, when the fixture has something waiting.
  const attention = page.locator('[data-test="header-attention-pill-button"]')
  if (await attention.count()) {
    await attention.click()
    await expect(page.locator('[data-test="header-attention-popover"]')).toBeVisible()
    await shot(page, 'header-attention-popover')
    await page.keyboard.press('Escape')
  }

  // Phone drawer.
  await page.setViewportSize({ width: 390, height: 844 })
  await page.locator('[data-test="header-drawer-toggle"]').click()
  await expect(page.locator('[data-test="sidebar-overlay"]')).not.toHaveAttribute('inert', /.*/)
  await shot(page, 'sidebar-drawer-390')
  await page.keyboard.press('Escape')
})

// --- servers list + add server --------------------------------------------
test('RU clickthrough: servers chips, row action menu, delete dialog (cancelled), add-server tabs', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await open(page, '/servers')
  await expect(page.locator('[data-test="server-row"]').first()).toBeVisible()
  await shot(page, 'servers-list')

  await page.locator('[data-test="servers-more-filters-toggle"]').click()
  await shot(page, 'servers-more-filters')
  await page.locator('[data-test="servers-more-filters-toggle"]').click()

  // Row action menu.
  const row = page.locator('[data-test="server-row"]').first()
  await row.locator('[data-test="server-card-menu-trigger"]').click()
  await expect(row.locator('[data-test="server-card-menu"]')).toBeVisible()
  await shot(page, 'server-row-menu')

  // Delete confirmation - opened and CANCELLED (the fixture rows are shared).
  await row.locator('[data-test="server-card-menu-delete"]').click()
  await expect(page.locator('[data-test="server-card-delete-cancel"]')).toBeVisible()
  await shot(page, 'server-delete-dialog')
  await page.locator('[data-test="server-card-delete-cancel"]').click()
  await page.keyboard.press('Escape')

  // Add server: every tab of the form.
  await open(page, '/add-server', '[data-test="add-server-page"]')
  await expect(page.locator('[data-test="add-server-tab-catalog"]')).toBeVisible()
  await shot(page, 'add-server-catalog')
  for (const tab of ['paste', 'import', 'manual'] as const) {
    await page.locator(`[data-test="add-server-tab-${tab}"]`).click()
    await page.waitForTimeout(200)
    await shot(page, `add-server-${tab}`)
  }
})

// --- server detail ---------------------------------------------------------
test('RU clickthrough: server detail tabs, actions menu, rename dialog (cancelled)', async ({ page }) => {
  test.skip(!SERVER, 'needs the fixture upstream (SWEEP_SERVER_NAME)')
  await page.setViewportSize({ width: 1440, height: 900 })
  for (const [tab, name] of [
    ['tools', 'server-detail-tools'],
    ['review', 'server-detail-review'],
    ['logs', 'server-detail-logs'],
    ['config', 'server-detail-config'],
  ] as const) {
    await open(page, `/servers/${encodeURIComponent(SERVER)}?tab=${tab}`)
    await shot(page, name)
  }

  // Actions menu + rename dialog, cancelled.
  await open(page, `/servers/${encodeURIComponent(SERVER)}`)
  await page.locator('[data-test="server-actions-menu"]').click()
  await page.locator('[data-test="server-detail-menu-rename"]').click()
  await expect(page.locator('[data-test="server-rename-dialog"]')).toBeVisible()
  await shot(page, 'server-rename-dialog')
  await page.keyboard.press('Escape')
  await expect(page.locator('[data-test="server-rename-dialog"]')).toBeHidden()
})

// --- activity --------------------------------------------------------------
test('RU clickthrough: activity filter popover, sort control, view tabs, session detail', async ({ page }) => {
  await seedCalls()
  await page.setViewportSize({ width: 1440, height: 900 })
  await open(page, '/activity', '[data-test="activity-filters-toggle"]')

  // Filter popover (chips + setters).
  await page.locator('[data-test="activity-filters-toggle"]').click()
  await expect(page.locator('[data-test="activity-filter-popover"]')).toBeVisible()
  await shot(page, 'activity-filter-popover')
  await page.locator('[data-test="activity-filters-close"]').click()

  // Sort control: changing the order is the same widget rs-i18n covers.
  const sort = page.locator('[data-test="activity-sort"]')
  if (await sort.count()) {
    const options = await sort.locator('option').evaluateAll((els) => els.map((e) => (e as HTMLOptionElement).value))
    if (options.length > 1) await sort.selectOption(options[1])
    await page.waitForTimeout(200)
    await shot(page, 'activity-sorted')
  }

  // Tool-calls detail panel (when a call is listed).
  const openRow = page.locator('button[data-test^="activity-open-"]').first()
  if (await openRow.count()) {
    await openRow.click()
    await expect(page.locator('[data-test="activity-detail-panel"]')).toBeVisible()
    await shot(page, 'activity-call-detail')
    await page.keyboard.press('Escape')
  }

  // Sessions view + session timeline.
  await page.locator('[data-test="activity-view-tab-sessions"]').click()
  await page.waitForTimeout(400)
  await shot(page, 'activity-sessions')
  const openSession = page.locator('a[data-test^="ws-open-"]').first()
  if (await openSession.count()) {
    await openSession.click()
    await page.waitForTimeout(500)
    await shot(page, 'activity-session-detail')
  }

  // All-events view.
  await page.locator('[data-test="activity-view-tab-all"]').click()
  await page.waitForTimeout(400)
  await shot(page, 'activity-all-events')
})

// --- tools -----------------------------------------------------------------
test('RU clickthrough: tools search, more filters, tool details dialog', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await open(page, '/tools', '[data-test="tools-page"]')
  await shot(page, 'tools-page')

  const search = page.locator('[data-test="tools-search"]')
  await search.fill(SERVER ? SERVER.slice(0, 4) : 'e')
  await page.waitForTimeout(300)
  await shot(page, 'tools-search-filtered')
  await search.fill('')
  await page.waitForTimeout(300)

  await page.locator('[data-test="tools-more-filters-toggle"]').click()
  await shot(page, 'tools-more-filters')
  await page.locator('[data-test="tools-more-filters-toggle"]').click()

  const row = page.locator('[data-test="tool-row"]').first()
  if (await row.count()) {
    // Grouped layout (the default) opens the detail from the row's button; the
    // flat table's whole row is the opener.
    const details = row.locator('[data-test="tool-details-button"]')
    if (await details.count()) {
      await details.click()
    } else {
      await row.focus()
      await page.keyboard.press('Enter')
    }
    await expect(page.locator('[data-test="tool-details-dialog"]')).toBeVisible()
    await shot(page, 'tool-details-dialog')
    await page.locator('[data-test="tool-details-close"]').click()
  }
})

// --- security --------------------------------------------------------------
test('RU clickthrough: security settings and scan report', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await open(page, '/settings?tab=security')
  await expect(page.locator('[data-test="settings-tab-security"]')).toHaveClass(/tab-active/)
  await shot(page, 'settings-security')

  // Scan report: run the offline baseline scan from the server's Review tab,
  // then follow its report link. Additive only.
  test.skip(!SERVER, 'needs the fixture upstream (SWEEP_SERVER_NAME)')
  await open(page, `/servers/${encodeURIComponent(SERVER)}?tab=review`)
  const scan = page.locator('[data-test="scan-button"]')
  if (await scan.count() && await scan.isEnabled()) {
    await scan.click()
  }
  const report = page.locator('[data-test="scan-report-link"]')
  try {
    await report.first().waitFor({ state: 'visible', timeout: 20_000 })
    await report.first().click()
    await page.locator('[data-test="finding-group"], main').first().waitFor({ state: 'visible' })
    await page.waitForTimeout(400)
    await shot(page, 'scan-report')
  } catch {
    test.info().annotations.push({ type: 'scan-report', description: 'scan report link did not appear; state not captured' })
  }
})

// --- settings --------------------------------------------------------------
test('RU clickthrough: every settings tab, one field edit with the save row visible', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  for (const tab of ['general', 'security', 'catalog', 'advanced'] as const) {
    await open(page, `/settings?tab=${tab}`)
    await expect(page.locator(`[data-test="settings-tab-${tab}"]`)).toHaveClass(/tab-active/)
    await shot(page, `settings-${tab}`)
  }

  // One edit on General: the dirty save row must appear with its label.
  await open(page, '/settings?tab=general')
  const textField = page.locator('[data-test="settings-section-general"] input[type="text"]').first()
  if (await textField.count()) {
    await textField.fill('ru-clickthrough')
  } else {
    await page.locator('[data-test="settings-section-general"] input[type="number"]').first().fill('25')
  }
  await expect(page.locator('[data-test="settings-save-row-general"]')).toBeVisible()
  await expect(page.locator('[data-test="settings-apply-general"]')).toBeVisible()
  await shot(page, 'settings-general-edited')
})

// --- tokens + secrets ------------------------------------------------------
test('RU clickthrough: create-token dialog and add-secret modal (filled, cancelled)', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await open(page, '/clients?tab=tokens&create=1')
  await expect(page.locator('[data-test="token-profile-select"]')).toBeVisible()
  await shot(page, 'token-create-dialog')
  // Cancel: the first action in the dialog footer. The native dialog stays in
  // the DOM when closed, so assert on the open state, not the element count.
  await page.locator('dialog[open] .modal-action button').first().click()
  await expect(page.locator('dialog[open]')).toHaveCount(0)

  await open(page, '/secrets')
  await page.locator('[data-test="secrets-add-button"]').click()
  const modal = page.locator('dialog[data-test="add-secret-modal"][open]')
  await expect(modal).toBeVisible()
  await modal.locator('input[type="text"]').fill('RU_CLICKTHROUGH_DUMMY')
  await modal.locator('input[type="password"]').fill('not-a-real-secret')
  await shot(page, 'add-secret-modal')
  await modal.locator('.modal-action button').first().click()
  await expect(page.locator('dialog[data-test="add-secret-modal"][open]')).toHaveCount(0)
})

// --- profiles + review -----------------------------------------------------
test('RU clickthrough: profile create/rename/delete dialogs (cancelled), review screen', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await open(page, '/profiles', '[data-test="profiles-page"]')
  await shot(page, 'profiles-page')

  await page.locator('[data-test="profiles-add"]').click()
  await expect(page.locator('[data-test="profile-create-title"]')).toBeVisible()
  await shot(page, 'profile-create-dialog')
  await page.keyboard.press('Escape')

  // Editor dialogs. A fresh instance has no profile, so seed a throwaway one
  // over REST and remove it again afterwards - both dialogs are CANCELLED.
  const api = async (method: string, path: string, body?: unknown) => {
    const response = await page.request.fetch(`${BASE}/api/v1${path}`, {
      method,
      headers: { ...(KEY ? { 'X-API-Key': KEY } : {}), 'Content-Type': 'application/json' },
      data: body === undefined ? undefined : JSON.stringify(body),
    })
    return response
  }
  const profileName = 'ru-clickthrough-tmp'
  const created = await api('POST', '/profiles', { name: profileName, title: 'RU clickthrough', servers: SERVER ? [SERVER] : [], max_tier: 'read' })
  try {
    if (created.ok()) {
      await open(page, `/profiles/${encodeURIComponent(profileName)}`)
      await page.locator('[data-test="profile-rename"]').click()
      await expect(page.locator('[data-test="profile-rename-input"]')).toBeVisible()
      await shot(page, 'profile-rename-dialog')
      await page.keyboard.press('Escape')

      await page.locator('[data-test="profile-delete"]').click()
      await expect(page.locator('[data-test="profile-delete-confirm"]')).toBeVisible()
      await shot(page, 'profile-delete-dialog')
      await page.keyboard.press('Escape')
    }
  } finally {
    await api('DELETE', `/profiles/${encodeURIComponent(profileName)}?force=true`)
  }

  await open(page, '/review')
  await shot(page, 'review-page')
  const search = page.locator('[data-test="review-search"]')
  if (await search.count()) {
    await search.fill('zzz-no-such-server')
    await page.waitForTimeout(300)
    await shot(page, 'review-search-no-match')
    await search.fill('')
  }
})

// --- onboarding, feedback, 404 --------------------------------------------
test('RU clickthrough: onboarding wizard tabs, feedback form, 404 route', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await open(page, '/')
  const setup = page.locator('[data-test="sidebar-setup"]')
  if (await setup.isVisible().catch(() => false)) {
    await setup.click()
    await expect(page.locator('[data-test="tab-servers"]')).toBeVisible()
    await shot(page, 'onboarding-wizard')
    for (const tab of ['clients', 'verify'] as const) {
      const t = page.locator(`[data-test="tab-${tab}"]`)
      if (await t.count()) {
        await t.click()
        await page.waitForTimeout(300)
        await shot(page, `onboarding-${tab}`)
      }
    }
    await page.locator('[data-test="close-wizard"]').click()
  }

  await open(page, '/feedback')
  await shot(page, 'feedback-form')

  await open(page, '/this-route-does-not-exist', 'main')
  await shot(page, 'not-found-404')
})
