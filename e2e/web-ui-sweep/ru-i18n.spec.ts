// Russian localization sweep (spec 147, FR-034 / R4).
//
// Drives every route covered by the main sweep in a `ru-RU` browser (the
// default `auto` preference must resolve to Russian from
// `navigator.languages`), and for each route asserts:
//   * `window.__i18nIssues` is empty (missing/fallback handler, D17/FR-009);
//   * no visible raw i18n key (e.g. `servers.detail.actions.restart`);
//   * buttons, badges, tabs and table headers keep their content inside
//     their box (`scrollWidth <= clientWidth + 1`, FR-022);
// and captures full-page screenshots at 1440 px and 390 px into
// specs/147-webui-i18n/verification/.
//
// Launcher: scripts/run-web-smoke.sh with SWEEP_SPECS=ru-i18n.spec.ts.
import { test, expect, Page } from '@playwright/test'
import * as fs from 'node:fs'
import * as path from 'node:path'

const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''
// Fixture upstream name, when the launcher registered one.
const SERVER = process.env.SWEEP_SERVER_NAME || ''
const SHOT_DIR =
  process.env.SWEEP_SCREENSHOT_DIR ||
  path.resolve(process.cwd(), '../../specs/147-webui-i18n/verification')

// A real Russian browser: navigator.languages = ['ru-RU', ...], so the
// `auto` locale preference must pick `ru` without touching localStorage.
test.use({ locale: 'ru-RU' })

function url(route: string): string {
  const sep = route.includes('?') ? '&' : '?'
  return KEY ? `${BASE}/ui${route}${sep}apikey=${encodeURIComponent(KEY)}` : `${BASE}/ui${route}`
}

interface RouteCase {
  name: string
  route: string
  anchor: string
}

const ROUTES: RouteCase[] = [
  // `main` (not the sidebar) as the anchor: the sidebar is hidden at 390 px.
  { name: 'home', route: '/', anchor: 'main' },
  { name: 'servers', route: '/servers', anchor: 'main' },
  { name: 'servers-all', route: '/servers?filter=all', anchor: 'main' },
  ...(SERVER
    ? [
        { name: 'server-detail', route: `/servers/${encodeURIComponent(SERVER)}`, anchor: 'main' },
        { name: 'server-review', route: `/servers/${encodeURIComponent(SERVER)}?tab=review`, anchor: 'main' },
        { name: 'server-security', route: `/servers/${encodeURIComponent(SERVER)}?tab=security`, anchor: 'main' },
      ]
    : []),
  { name: 'tools', route: '/tools', anchor: '[data-test="tools-page"]' },
  { name: 'activity', route: '/activity', anchor: '[data-test="activity-filters-toggle"]' },
  { name: 'activity-sessions', route: '/activity?view=sessions', anchor: 'main' },
  { name: 'usage', route: '/usage', anchor: 'main' },
  { name: 'review', route: '/review', anchor: 'main' },
  { name: 'clients', route: '/clients', anchor: '[data-test="clients-page"]' },
  { name: 'clients-remote', route: '/clients?view=remote', anchor: '[data-test="clients-page"]' },
  { name: 'profiles', route: '/profiles', anchor: 'main' },
  // The tab rail is `hidden md:flex`: invisible at 390 px, so anchor on main.
  { name: 'settings-security', route: '/settings?tab=security', anchor: 'main' },
  { name: 'secrets', route: '/secrets', anchor: 'main' },
]

async function goto(page: Page, route: string, anchor: string) {
  await page.goto(url(route))
  await page.waitForLoadState('domcontentloaded')
  // A fresh instance may open the onboarding wizard over the page.
  const closeWizard = page.locator('[data-test="close-wizard"]')
  if (await closeWizard.isVisible().catch(() => false)) {
    await closeWizard.click()
  }
  await page.locator(anchor).first().waitFor({ state: 'visible' })
  // Lazy view chunks and post-mount fetches paint after the anchor.
  await page.waitForTimeout(400)
  await expect(page.locator('html'), 'document language must mirror the active locale').toHaveAttribute('lang', 'ru')
}

async function i18nIssues(page: Page): Promise<unknown[]> {
  return page.evaluate(() => (window as unknown as { __i18nIssues?: unknown[] }).__i18nIssues ?? [])
}

/**
 * Visible text that looks like an unrendered i18n key. Domains, file names
 * and paths are excluded: they are technical content, not keys.
 */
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

function slug(route: string): string {
  return route
    .replace(/[?#&=]/g, '-')
    .replace(/[^A-Za-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .toLowerCase() || 'root'
}

async function checkRoute(page: Page, name: string, route: string, anchor: string, viewport: { width: number; height: number }) {
  await page.setViewportSize(viewport)
  await goto(page, route, anchor)

  const issues = await i18nIssues(page)
  expect(issues, `i18n missing/fallback issues on ${route}: ${JSON.stringify(issues)}`).toEqual([])

  const keys = await rawKeys(page)
  expect(keys, `raw i18n keys rendered on ${route}: ${keys.join(', ')}`).toEqual([])

  const overflow = await overflowingControls(page)
  expect(overflow, `overflowing controls on ${route}: ${JSON.stringify(overflow)}`).toEqual([])

  fs.mkdirSync(SHOT_DIR, { recursive: true })
  await page.screenshot({
    path: path.join(SHOT_DIR, `${name}-${viewport.width}.png`),
    fullPage: true,
  })
}

for (const { name, route, anchor } of ROUTES) {
  test(`RU: ${name} (${route})`, async ({ page }) => {
    await checkRoute(page, name, route, anchor, { width: 1440, height: 900 })
    await checkRoute(page, name, route, anchor, { width: 390, height: 844 })
  })
}
