// Visual / accessibility sweep — the regression net for the 2026-08 UX audit
// findings F9 (WCAG AA contrast), F14 (390px layout), F30 (accessible names,
// aria-live, table caption) and F29 (system theme). F32 (header search) is
// now covered by navigation-consistency.spec.ts.
//
// It runs against the Web UI served by a REAL mcpproxy binary, exactly like
// web-ui-sweep.spec.ts, and it MEASURES rather than eyeballs: every visible
// text node is resolved to its effective foreground/background (walking up
// through transparent ancestors and applying opacity) and scored with the WCAG
// 2.1 contrast formula, the same method the audit used.
//
// Launcher: scripts/run-web-smoke.sh (see docs/development/web-ui-verification.md).
import { test, expect, Page } from '@playwright/test'
import { CLIENT_ID, RO_PROFILE, SERVER, cleanupProfiles, openMcpSession, seedMissingProfile, seedProfiles, openManagePanel } from './profiles-seed'

const BASE = process.env.MCPPROXY_BASE_URL || 'http://127.0.0.1:18080'
const KEY = process.env.MCPPROXY_API_KEY || ''

/** Themes the app ships as its light/dark defaults; `system` resolves to one. */
const THEMES = ['corporate', 'dark'] as const

const VIEWPORTS = [
  { name: 'desktop', width: 1440, height: 900 },
  { name: 'tablet', width: 820, height: 1180 },
  { name: 'mobile', width: 390, height: 844 },
] as const

const ROUTES = ['/', '/servers', '/activity', '/tools', '/sessions', '/review', '/secrets', '/usage', '/clients?tab=tokens'] as const

function url(route: string): string {
  const sep = route.includes('?') ? '&' : '?'
  return KEY ? `${BASE}/ui${route}${sep}apikey=${encodeURIComponent(KEY)}` : `${BASE}/ui${route}`
}

/**
 * Navigate, optionally pinning a theme first.
 *
 * The theme is written to localStorage and the page reloaded rather than
 * registered with `addInitScript`: init scripts ACCUMULATE across calls on the
 * same page, so a second theme would leave two setters racing on the next
 * navigation.
 */
async function goto(page: Page, route: string, theme?: string) {
  if (theme) {
    // localStorage needs an origin, so land on the page once before writing.
    if (new URL(page.url() || 'about:blank').origin !== new URL(BASE).origin) {
      await page.goto(url(route))
      await page.waitForLoadState('domcontentloaded')
    }
    await page.evaluate((t) => window.localStorage.setItem('mcpproxy-theme', t), theme)
  }
  await page.goto(url(route))
  await page.waitForLoadState('domcontentloaded')
  if (theme) {
    await expect
      .poll(() => page.evaluate(() => document.documentElement.getAttribute('data-theme')))
      .toBe(theme)
  }
  const closeWizard = page.locator('[data-test="close-wizard"]')
  if (await closeWizard.isVisible().catch(() => false)) {
    await closeWizard.click()
  }
  await page.locator('main').first().waitFor({ state: 'visible' })
  // Give SSE-driven content one tick to paint.
  await page.waitForTimeout(750)
}

// #1661: a long config path can squeeze the Profile column enough for a
// credential label to wrap. Measure the actual text, not the badge's classes.
for (const theme of THEMES) {
  for (const width of [1440, 1280, 820, 390]) {
    test(`Clients credential badge contains its text (${theme}, ${width}px)`, async ({ page }, testInfo) => {
      await page.setViewportSize({ width, height: 900 })
      await page.route(/\/api\/v1\/clients(?:\?.*)?$/, route => {
        if (route.request().method() !== 'GET') return route.fallback()
        return route.fulfill({
          json: {
            success: true,
            data: {
              clients: ['Claude Desktop', 'Claude Code'].map((display_name, index) => ({
                id: `badge-layout-${index}`,
                display_name,
                kind: 'supported',
                state: 'installed',
                installed: true,
                connected: false,
                connection_unverified: true,
                last_seen: null,
                active_sessions: 0,
                calls_24h: 0,
                blocked_24h: 0,
                credential_state: 'none',
                rotation_pending: true,
                display_path: '~/Library/Application Support/Claude/claude_desktop_config.json',
              })),
              warnings: [],
            },
          },
        })
      })
      await goto(page, '/clients', theme)
      // Spec 134 FR-060: the credential and rotation badges sit in the Manage panel (the
      // profile column is gone), one client at a time.
      for (const id of ['badge-layout-0', 'badge-layout-1']) {
        await page.locator(`[data-test="client-manage-${id}"]`).click()
        const badges = page.locator('[data-test^="client-credential-badge-"]')
        await expect(badges).toHaveCount(1)
        await expect(badges).toHaveText('No credential')
        const rotationBadges = page.locator('[data-test^="client-rotation-badge-"]')
        await expect(rotationBadges).toHaveCount(1)
        await expect(badges.first()).toBeVisible()
        await badges.first().scrollIntoViewIfNeeded()
        await page.screenshot({ path: testInfo.outputPath(`credential-badges-${id}.png`), fullPage: true })
        for (const badge of [...await badges.all(), ...await rotationBadges.all()]) {
          const overflow = await badge.evaluate(el => {
            const box = el.getBoundingClientRect()
            const range = document.createRange()
            range.selectNodeContents(el)
            return Array.from(range.getClientRects()).map(text => ({
              above: box.top - text.top,
              below: text.bottom - box.bottom,
              left: box.left - text.left,
              right: text.right - box.right,
            }))
          })
          for (const line of overflow) {
            for (const amount of Object.values(line)) expect(amount).toBeLessThanOrEqual(1)
          }
        }
        await page.keyboard.press('Escape')
        await expect(page.locator(`[data-test="client-manage-panel-${id}"]`)).toHaveCount(0)
      }
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width)
    })
  }
}

interface ContrastFailure {
  text: string
  ratio: number
  fg: string
  bg: string
  selector: string
}

/**
 * Walk every visible text node, resolve its effective colours and return the
 * ones below the WCAG AA threshold for their size.
 *
 * Known limits, deliberately: the backdrop is taken from `background-color`
 * only (a gradient or background image behind text is not sampled), and text
 * over media is not evaluated. Both would need pixel sampling; the failures
 * this catches are the palette ones the audit was about. It errs toward
 * silence, never toward a false failure.
 */
async function contrastFailures(page: Page): Promise<ContrastFailure[]> {
  return page.evaluate(() => {
    // Computed styles come back in the syntax they were authored in — the
    // daisyUI themes are `oklch()`, and Chromium keeps them that way — so the
    // only reliable reader is the browser's own colour pipeline. Painting the
    // value onto a 1x1 canvas gives the sRGB bytes a user actually sees, which
    // is exactly how the audit sampled its numbers.
    const canvas = document.createElement('canvas')
    canvas.width = canvas.height = 1
    const ctx = canvas.getContext('2d', { willReadFrequently: true })!
    const cache = new Map<string, [number, number, number, number]>()
    const parse = (value: string): [number, number, number, number] => {
      const hit = cache.get(value)
      if (hit) return hit
      ctx.clearRect(0, 0, 1, 1)
      ctx.fillStyle = '#000000'
      ctx.fillStyle = value
      // An unparseable value leaves fillStyle at the previous colour; treat a
      // literal `transparent` as fully transparent rather than opaque black.
      if (/^(transparent|rgba?\(0,\s*0,\s*0,\s*0\))$/i.test(value.trim())) {
        const clear: [number, number, number, number] = [0, 0, 0, 0]
        cache.set(value, clear)
        return clear
      }
      ctx.fillRect(0, 0, 1, 1)
      const d = ctx.getImageData(0, 0, 1, 1).data
      const out: [number, number, number, number] = [d[0], d[1], d[2], d[3] / 255]
      cache.set(value, out)
      return out
    }
    const lum = ([r, g, b]: number[]) => {
      const f = (c: number) => {
        const v = c / 255
        return v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4)
      }
      return 0.2126 * f(r) + 0.7152 * f(g) + 0.0722 * f(b)
    }
    const ratio = (a: number[], b: number[]) => {
      const [hi, lo] = lum(a) >= lum(b) ? [lum(a), lum(b)] : [lum(b), lum(a)]
      return (hi + 0.05) / (lo + 0.05)
    }
    const over = (fg: number[], alpha: number, bg: number[]) =>
      [0, 1, 2].map((i) => fg[i] * alpha + bg[i] * (1 - alpha))

    /** Composite every non-opaque background from the element up to <html>. */
    const effectiveBackground = (el: Element): number[] => {
      const stack: Array<[number[], number]> = []
      let node: Element | null = el
      while (node) {
        const cs = getComputedStyle(node)
        const [r, g, b, a] = parse(cs.backgroundColor)
        const alpha = a * Number(cs.opacity || '1')
        if (alpha > 0) stack.push([[r, g, b], alpha])
        if (alpha >= 1) break
        node = node.parentElement
      }
      let base = [255, 255, 255]
      for (let i = stack.length - 1; i >= 0; i--) {
        base = over(stack[i][0], stack[i][1], base)
      }
      return base
    }

    const cumulativeOpacity = (el: Element): number => {
      let o = 1
      let node: Element | null = el
      while (node) {
        o *= Number(getComputedStyle(node).opacity || '1')
        node = node.parentElement
      }
      return o
    }

    const describe = (el: Element): string => {
      const cls = (el.className || '').toString().split(/\s+/).filter(Boolean).slice(0, 4)
      return `${el.tagName.toLowerCase()}${cls.length ? '.' + cls.join('.') : ''}`
    }

    const failures: Array<{
      text: string
      ratio: number
      fg: string
      bg: string
      selector: string
    }> = []
    const seen = new Set<Element>()

    const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT)
    let node: Node | null
    while ((node = walker.nextNode())) {
      const text = (node.textContent || '').trim()
      if (!text) continue
      const el = node.parentElement
      if (!el || seen.has(el)) continue
      seen.add(el)
      // WCAG 1.4.3 exempts disabled controls and purely decorative text.
      if (
        el.closest(
          'script, style, svg, [aria-hidden="true"], .sr-only, [disabled], .btn-disabled, .tab-disabled',
        )
      ) {
        continue
      }

      const rect = el.getBoundingClientRect()
      if (rect.width < 2 || rect.height < 2) continue
      const cs = getComputedStyle(el)
      if (cs.visibility === 'hidden' || cs.display === 'none') continue

      const [r, g, b, a] = parse(cs.color)
      const alpha = a * cumulativeOpacity(el)
      if (alpha <= 0.05) continue
      const bg = effectiveBackground(el)
      const fg = over([r, g, b], alpha, bg)

      const size = parseFloat(cs.fontSize)
      const weight = Number(cs.fontWeight) || 400
      const large = size >= 24 || (size >= 18.66 && weight >= 700)
      const threshold = large ? 3 : 4.5

      const value = ratio(fg, bg)
      if (value + 0.005 < threshold) {
        failures.push({
          text: text.slice(0, 70),
          ratio: Math.round(value * 100) / 100,
          fg: `rgb(${fg.map((c) => Math.round(c)).join(' ')})`,
          bg: `rgb(${bg.map((c) => Math.round(c)).join(' ')})`,
          selector: describe(el),
        })
      }
    }
    return failures
  })
}

// ---------------------------------------------------------------------------
// F9 — WCAG AA contrast on every main screen, in both shipped themes.
// ---------------------------------------------------------------------------
for (const theme of THEMES) {
  for (const route of ROUTES) {
    test(`contrast AA: ${route} (${theme})`, async ({ page }) => {
      await goto(page, route, theme)
      const failures = await contrastFailures(page)
      expect(
        failures,
        `WCAG AA contrast failures on ${route} (${theme}):\n` +
          failures
            .map((f) => `  ${f.ratio}:1  ${f.selector}  ${f.fg} on ${f.bg}  "${f.text}"`)
            .join('\n'),
      ).toEqual([])
    })
  }
}

// The Home dashboard lists every live MCP session under "Connected" with a relative
// "Xs ago" timestamp. The loop above only sees that line when some earlier spec happens
// to leave a session open, which made this gate depend on spec order (Spec 108-j QA.1,
// follow-up #1433 item 1), so the session is opened here on purpose.
for (const theme of THEMES) {
  test(`contrast AA: / with a live MCP client (${theme})`, async ({ page }) => {
    const session = await openMcpSession(KEY, [], 'e2e-home-client', true)
    try {
      // The live clients sit in the topology section, collapsed by default
      // (spec 134 FR-040); open it the way a user does and keep its state.
      await goto(page, '/', theme)
      await page.evaluate(() => localStorage.setItem('mcpproxy.home.topology', 'open'))
      await page.reload()
      await page.locator('main').first().waitFor({ state: 'visible' })
      const age = page.locator('[data-test="dashboard-live-client-age"]').first()
      await expect(age).toBeVisible()
      const failures = await contrastFailures(page)
      expect(
        failures,
        `WCAG AA contrast failures on / with a live client (${theme}):\n` +
          failures.map((f) => `  ${f.ratio}:1  ${f.selector}  ${f.fg} on ${f.bg}  "${f.text}"`).join('\n'),
      ).toEqual([])
    } finally {
      await session.close()
    }
  })
}

test('contrast AA: filled primary buttons in both themes', async ({ page }) => {
  // Measured on the BUTTON elements directly. Filtering the generic walker's
  // output by class would silently match nothing, because a button's label
  // usually lives in a nested <span> and that span is what the walker reports.
  for (const theme of THEMES) {
    await goto(page, '/servers', theme)
    const measured = await page.evaluate(() => {
      const canvas = document.createElement('canvas')
      canvas.width = canvas.height = 1
      const ctx = canvas.getContext('2d', { willReadFrequently: true })!
      const resolve = (value: string) => {
        ctx.clearRect(0, 0, 1, 1)
        ctx.fillStyle = '#000000'
        ctx.fillStyle = value
        ctx.fillRect(0, 0, 1, 1)
        const d = ctx.getImageData(0, 0, 1, 1).data
        return [d[0], d[1], d[2]]
      }
      const lum = (c: number[]) =>
        c
          .map((v) => v / 255)
          .map((v) => (v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4)))
          .reduce((acc, v, i) => acc + v * [0.2126, 0.7152, 0.0722][i], 0)

      const out: Array<{ label: string; ratio: number }> = []
      document.querySelectorAll('.btn-primary').forEach((el) => {
        const button = el as HTMLElement
        if (button.hasAttribute('disabled') || button.classList.contains('btn-disabled')) return
        const rect = button.getBoundingClientRect()
        if (rect.width < 2 || rect.height < 2) return
        const cs = getComputedStyle(button)
        const fg = resolve(cs.color)
        const bg = resolve(cs.backgroundColor)
        const a = lum(fg)
        const b = lum(bg)
        const ratio = (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05)
        out.push({ label: (button.textContent || '').trim().slice(0, 40), ratio })
      })
      return out
    })

    expect(measured.length, `no .btn-primary rendered in ${theme}`).toBeGreaterThan(0)
    const failures = measured.filter((m) => m.ratio + 0.005 < 4.5)
    expect(
      failures,
      `primary button contrast in ${theme}: ` +
        failures.map((f) => `${f.ratio.toFixed(2)}:1 "${f.label}"`).join(', '),
    ).toEqual([])
  }
})

test('contrast AA: buttons and links on a coloured alert, hovered', async ({ page }) => {
  // daisyUI paints a base surface into `--btn-bg` on hover, which on a coloured
  // alert dropped a ghost button to 3.47:1. Hover is only reachable with a real
  // pointer, so it is measured here rather than in the unit test.
  //
  // Real elements only: injecting markup that uses a class the app never ships
  // measures nothing meaningful, because Tailwind only compiles the classes it
  // finds in the source — an injected `.btn-link` inherits plain `.btn` styling
  // and reports a failure that cannot occur in the product.
  const measured: Record<string, number> = {}
  for (const theme of THEMES) {
    measured[theme] = 0
    for (const route of ['/', '/servers', '/clients', '/tools', '/activity', '/settings', '/review'] as const) {
      await goto(page, route, theme)
      const targets = page.locator(
        ':is(.alert-info, .alert-success, .alert-warning, .alert-error) :is(.btn-ghost, a.link, .btn-link)',
      )
      const count = await targets.count()
      for (let i = 0; i < count; i++) {
        const target = targets.nth(i)
        if (!(await target.isVisible().catch(() => false))) continue
        await target.hover()
        const result = await target.evaluate((el) => {
          const canvas = document.createElement('canvas')
          canvas.width = canvas.height = 1
          const ctx = canvas.getContext('2d', { willReadFrequently: true })!
          const resolve = (v: string) => {
            ctx.clearRect(0, 0, 1, 1)
            ctx.fillStyle = '#000000'
            ctx.fillStyle = v
            ctx.fillRect(0, 0, 1, 1)
            const d = ctx.getImageData(0, 0, 1, 1).data
            return [d[0], d[1], d[2], d[3] / 255]
          }
          const lum = (c: number[]) =>
            c
              .slice(0, 3)
              .map((v) => v / 255)
              .map((v) => (v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4)))
              .reduce((acc, v, i) => acc + v * [0.2126, 0.7152, 0.0722][i], 0)
          const cs = getComputedStyle(el as HTMLElement)
          const alertBg = resolve(getComputedStyle((el as HTMLElement).closest('.alert')!).backgroundColor)
          const own = resolve(cs.backgroundColor)
          const bg = [0, 1, 2].map((i) => own[i] * own[3] + alertBg[i] * (1 - own[3]))
          const fg = resolve(cs.color)
          const [hi, lo] = lum(fg) >= lum(bg) ? [lum(fg), lum(bg)] : [lum(bg), lum(fg)]
          return {
            ratio: Math.round(((hi + 0.05) / (lo + 0.05)) * 100) / 100,
            label: (el.textContent || '').trim().slice(0, 30),
            isGhost: (el as HTMLElement).classList.contains('btn-ghost'),
          }
        })
        if (result.isGhost) measured[theme]++
        expect(
          result.ratio,
          `${theme} ${route}: "${result.label}" inside a coloured alert measures ${result.ratio}:1 while hovered`,
        ).toBeGreaterThanOrEqual(4.5 - 0.005)
      }
    }
  }
  // Spec 134 PR 4: Home's notices are no longer daisyUI coloured alerts, so on
  // a clean instance no swept route may show one. Say so instead of failing;
  // when one is on screen (update notice from another page, a refusal) it is
  // still measured above, and must then be measured in both themes.
  if (THEMES.every((t) => measured[t] === 0)) {
    test.info().annotations.push({ type: 'skip-part', description: 'no hovered .btn-ghost inside a coloured alert on the swept routes' })
    return
  }
  // Per theme, and specifically a ghost button — the variant daisyUI repaints
  // on hover. An ordinary link passing in one theme is not coverage.
  for (const theme of THEMES) {
    expect(
      measured[theme],
      `no hovered .btn-ghost inside a coloured alert was measured in ${theme}`,
    ).toBeGreaterThan(0)
  }
})

// ---------------------------------------------------------------------------
// F29 — "match system" theme.
// ---------------------------------------------------------------------------
test('system theme follows the OS colour scheme', async ({ browser }) => {
  const dark = await browser.newPage({ colorScheme: 'dark' })
  await dark.goto(url('/'))
  await dark.waitForLoadState('domcontentloaded')
  await expect
    .poll(() => dark.evaluate(() => document.documentElement.getAttribute('data-theme')))
    .toBe('dark')
  await dark.close()

  const light = await browser.newPage({ colorScheme: 'light' })
  await light.goto(url('/'))
  await light.waitForLoadState('domcontentloaded')
  await expect
    .poll(() => light.evaluate(() => document.documentElement.getAttribute('data-theme')))
    .toBe('corporate')
  await light.close()
})

test('an explicit theme choice survives the OS preference', async ({ browser }) => {
  const page = await browser.newPage({ colorScheme: 'dark' })
  await page.addInitScript(() => window.localStorage.setItem('mcpproxy-theme', 'corporate'))
  await page.goto(url('/'))
  await page.waitForLoadState('domcontentloaded')
  await expect
    .poll(() => page.evaluate(() => document.documentElement.getAttribute('data-theme')))
    .toBe('corporate')
  await page.close()
})

// ---------------------------------------------------------------------------
// F14 — 390px layout: nothing clips, no horizontal page scroll, Status visible.
// ---------------------------------------------------------------------------
for (const vp of VIEWPORTS) {
  test(`layout holds at ${vp.width}px (${vp.name})`, async ({ page }) => {
    await page.setViewportSize({ width: vp.width, height: vp.height })
    for (const route of ROUTES) {
      await goto(page, route)
      const overflow = await page.evaluate(
        () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
      )
      expect(overflow, `horizontal page overflow on ${route} at ${vp.width}px`).toBeLessThanOrEqual(1)
    }
  })
}

test('activity keeps the Status column on a phone', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await goto(page, '/activity')
  const rows = page.locator('[data-test="activity-row"]')
  if ((await rows.count()) === 0) test.skip(true, 'no activity records on this instance')
  const status = rows.first().locator('[data-test="activity-status"]')
  await expect(status).toBeVisible()
  const box = await status.boundingBox()
  expect(box, 'status cell has no box').not.toBeNull()
  expect(box!.x + box!.width, 'Status column is clipped off the right edge').toBeLessThanOrEqual(390)
  // …and the label itself must not be cut off inside its own cell.
  const clipped = await status.evaluate((el) => {
    const cell = el.closest('td')!
    return cell.scrollWidth - cell.clientWidth
  })
  expect(clipped, 'Status label is clipped inside its cell').toBeLessThanOrEqual(1)
})

test('the footer never overlaps the page content', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await goto(page, '/activity')
  const overlap = await page.evaluate(() => {
    const footer = document.querySelector('footer')
    const main = document.querySelector('main')
    if (!footer || !main) return 0
    return main.getBoundingClientRect().bottom - footer.getBoundingClientRect().top
  })
  expect(overlap, 'main content bleeds under the footer').toBeLessThanOrEqual(1)
})

// Spec 109 PR-a review round 1 (H4) / round 3 finding 2, T007's Playwright
// half: proves the --z-header/--z-sidebar fix (frontend/src/assets/z-index.css,
// frontend/tests/unit/z-index-scale.spec.ts) holds under REAL layout and
// paint, not just token ordering in jsdom. Round 1 shipped these tokens
// inverted, which put the sticky TopHeader back on top of the open mobile
// drawer instead of the other way around — the exact class of stacking bug
// this z-index scale exists to prevent (see z-index.css's own header
// comment). `elementFromPoint` at a coordinate the sticky header and the open
// drawer both occupy is the only way to prove which one the browser actually
// painted on top; a bounding-box/CSS-value assertion would pass even if a
// third ancestor's stacking context silently swallowed the token.
test('mobile drawer sidebar paints above the sticky header, not under it (H4)', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await goto(page, '/')

  const header = page.locator('header')
  await expect(header).toBeVisible()
  const headerBox = await header.boundingBox()
  expect(headerBox, 'header has no box').not.toBeNull()
  // A point inside the sticky header's own bounding box — this is exactly
  // where the header used to win when the tokens were inverted.
  const point = { x: headerBox!.x + headerBox!.width / 2, y: headerBox!.y + headerBox!.height / 2 }

  // Sanity check: before the drawer opens, that point IS the header (proves
  // the point is meaningful, not e.g. sitting over a hole in the header).
  const beforeOpen = await page.evaluate(
    (p) => !!document.elementFromPoint(p.x, p.y)?.closest('header'),
    point,
  )
  expect(beforeOpen, 'test point does not land on the header before the drawer opens').toBe(true)

  await page.locator('[data-test="header-drawer-toggle"]').click()
  await expect(page.locator('#sidebar-drawer')).toBeChecked()

  // daisyUI's drawer opens via a `visibility`/`opacity` CSS transition
  // (`allow-discrete`, ~0.2-0.3s), not instantly when the checkbox flips —
  // during that brief window the drawer is not yet paintable/hit-testable
  // and elementFromPoint legitimately still returns the header underneath,
  // exactly like a real user would see for a couple of frames. That is
  // normal opening animation, not the H4 regression (a permanently wrong
  // SETTLED z-index, not a transient mid-transition frame), so poll for the
  // settled state instead of asserting on the very next frame.
  const elementAtPoint = () =>
    page.evaluate((p) => {
      const el = document.elementFromPoint(p.x, p.y)
      return {
        insideHeader: !!el?.closest('header'),
        insideDrawer: !!el?.closest('.drawer-side'),
      }
    }, point)

  await expect
    .poll(elementAtPoint, { message: 'drawer never settled above the header at the shared point' })
    .toEqual({ insideHeader: false, insideDrawer: true })
})

// ---------------------------------------------------------------------------
// F30 — accessible names, live region, table caption.
// ---------------------------------------------------------------------------
test('every form control on the main screens has an accessible name', async ({ page }) => {
  for (const route of ROUTES) {
    await goto(page, route)
    const unnamed = await page.evaluate(() => {
      const out: string[] = []
      const controls = document.querySelectorAll('input, select, textarea')
      controls.forEach((el) => {
        const c = el as HTMLInputElement
        if (c.type === 'hidden') return
        const rect = c.getBoundingClientRect()
        if (rect.width < 2 || rect.height < 2) return
        // An `aria-labelledby` only names a control if its target exists and
        // actually has text, so it is resolved rather than trusted.
        const labelledBy = (c.getAttribute('aria-labelledby') || '')
          .split(/\s+/)
          .filter(Boolean)
          .map((id) => document.getElementById(id))
          .filter((n): n is HTMLElement => !!n && !!(n.textContent || '').trim())
        const labelled =
          (c.getAttribute('aria-label') || '').trim() ||
          labelledBy.length > 0 ||
          (c.getAttribute('placeholder') || '').trim() ||
          (c.getAttribute('title') || '').trim() ||
          (c.id && document.querySelector(`label[for="${CSS.escape(c.id)}"]`)) ||
          c.closest('label')
        if (!labelled) {
          out.push(`${c.tagName.toLowerCase()}[type=${c.type}] .${c.className}`)
        }
      })
      return out
    })
    expect(unnamed, `unnamed form controls on ${route}`).toEqual([])
  }
})

test('the activity table announces updates and carries a caption', async ({ page }) => {
  await goto(page, '/activity')
  // The live region reports the row count in every state, empty included, so
  // this check does not depend on the instance having traffic.
  await expect(page.locator('[data-test="activity-live-region"]')).toHaveCount(1)
  await expect(page.locator('[data-test="activity-live-region"]')).toHaveAttribute(
    'aria-live',
    'polite',
  )
  await expect(page.locator('[data-test="activity-live-region"]')).toContainText(/\d+ of \d+/)

  // The caption only exists when there is a table to caption.
  if ((await page.locator('[data-test="activity-row"]').count()) > 0) {
    const captions = await page.locator('table caption').count()
    expect(captions, 'activity table has no <caption>').toBeGreaterThan(0)
  }
})

test('activity rows open their details from the keyboard, at every width', async ({ page }) => {
  // Clicking the row is a shortcut; the per-row button is the real control, and
  // it must survive the narrow layout (it used to be hidden below `sm`).
  for (const width of [1440, 390]) {
    await page.setViewportSize({ width, height: 844 })
    await goto(page, '/activity')
    const rows = page.locator('[data-test="activity-row"]')
    if ((await rows.count()) === 0) {
      test.skip(true, 'no activity records on this instance')
    }
    const open = rows.first().locator('button[aria-label^="Open details"]')
    await expect(open, `row button missing at ${width}px`).toBeVisible()
    await open.focus()
    await page.keyboard.press('Enter')
    await expect(page.locator('#activity-detail-drawer')).toBeChecked()
    await page.keyboard.press('Escape')
  }
})

// ---------------------------------------------------------------------------
// F32 (the header search button) and the header Add Server action moved to
// navigation-consistency.spec.ts with Spec 109-i: the header search is now a
// launcher that opens the command palette (no separate button), and the Add
// Server action is the "+ Add" menu. Browser-level modal focus coverage stays
// on the still-reachable Add Secret dialog below.
// ---------------------------------------------------------------------------
test('the Add Secret modal takes focus, traps Tab and closes on Escape', async ({ page }) => {
  // The sweep core runs on a host with no OS keyring, and since #2429 it says
  // so: keyring_available is false and the page disables Add Secret with the
  // reason. This test is about the modal's focus handling, so the status is
  // answered as writable here; the rest of the response is the core's own.
  await page.route('**/api/v1/secrets/config*', async (route) => {
    const response = await route.fetch()
    const body = await response.json()
    if (body?.data) body.data.keyring_available = true
    await route.fulfill({ response, json: body })
  })
  await goto(page, '/secrets')

  const trigger = page.locator('[data-test="secrets-add-button"]')
  await trigger.click()
  const dialog = page.locator('dialog[data-test="add-secret-modal"]')
  await expect(dialog).toHaveAttribute('open', '')

  const box = dialog.locator('[role="dialog"]')
  const focus = await page.evaluate(() => {
    const box = document.querySelector('[data-test="add-secret-modal"] [role="dialog"]')
    const active = document.activeElement as HTMLElement | null
    return {
      inside: !!box && !!active && box.contains(active),
      onCloseButton: !!active && active.hasAttribute('data-modal-close-button'),
    }
  })
  expect(focus.inside, 'focus never entered the Add Secret dialog').toBe(true)
  expect(focus.onCloseButton, 'focus landed on the close button instead of the form').toBe(false)

  const wrapped = await box.evaluate((element) => {
    const focusables = Array.from(
      element.querySelectorAll<HTMLElement>(
        'a[href],button:not([disabled]),input:not([disabled]):not([type="hidden"]),select:not([disabled]),textarea:not([disabled]),[tabindex]:not([tabindex="-1"])',
      ),
    ).filter((el) => el.checkVisibility({ checkVisibilityCSS: true }))
    if (focusables.length < 2) return false
    focusables[focusables.length - 1].focus()
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', bubbles: true }))
    return document.activeElement === focusables[0]
  })
  expect(wrapped, 'Tab escaped the dialog instead of wrapping to the first control').toBe(true)

  await page.evaluate(() => document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })))
  await expect(dialog).not.toHaveAttribute('open', '')
  await expect.poll(() => page.evaluate(() => document.activeElement?.getAttribute('data-test') ?? null)).toBe('secrets-add-button')
})

// ---------------------------------------------------------------------------
// Spec 108-i — the Profiles v3 screens: the Profiles page, the policy editor
// and the Clients page with the profile chip. The editor and the chip need the
// seeded profile and client (profiles-seed.ts), so they are skipped on an
// instance with no fixture upstream.
// ---------------------------------------------------------------------------
// Spec 108-j adds the scoped Tools (view-as: greyed rows, banner, reason words) and
// Activity (scope chips) pages: the greyed rows must still pass AA contrast.
const PROFILE_ROUTES = ['/profiles', '/clients', `/profiles/${RO_PROFILE}`, `/tools?client=${CLIENT_ID}`, `/activity?client=${CLIENT_ID}&status=blocked`] as const

test.describe('Profiles v3 screens (Spec 108-i)', () => {
  test.beforeAll(async () => {
    if (!SERVER) return
    await cleanupProfiles()
    await seedProfiles()
    // A dangling pin: the danger-styled `profile_missing` chip and its warning banner.
    await seedMissingProfile()
  })
  test.afterAll(async () => {
    if (!SERVER) return
    await cleanupProfiles()
  })

  for (const theme of THEMES) {
    for (const route of PROFILE_ROUTES) {
      test(`contrast AA: ${route} (${theme})`, async ({ page }) => {
        test.skip(!SERVER && route !== '/profiles', 'needs the seeded profile and client (no fixture upstream)')
        await goto(page, route, theme)
        // The chip, the credential badges and the danger text must be on screen when measured.
        if (route === '/clients') {
          await expect(page.locator('[data-test="client-reach-e2e-orphan"]')).toContainText('missing')
          await expect(page.locator('[data-test="clients-warnings-banner"]')).toBeVisible()
        }
        if (route.startsWith('/profiles/')) await expect(page.locator('[data-test="profile-editor"]')).toBeVisible()
        if (route.startsWith('/tools?client=')) {
          await expect(page.locator('[data-test="tools-view-as-banner"]')).toBeVisible()
          await expect(page.locator('[data-test="tool-row"][data-not-callable="true"]').first()).toBeVisible()
        }
        if (route.startsWith('/activity?client=')) await expect(page.locator('[data-test="scope-chip-client"]')).toBeVisible()
        const failures = await contrastFailures(page)
        if (route === '/clients') {
          // The Manage panel with its chip, badges and danger text.
          await page.locator('[data-test="client-manage-e2e-orphan"]').click()
          await expect(page.locator('[data-test="client-profile-chip-e2e-orphan"]')).toContainText('missing')
          await page.locator('[data-test="client-manage-remove-e2e-orphan"] summary').click()
          failures.push(...await contrastFailures(page))
        }
        expect(
          failures,
          `WCAG AA contrast failures on ${route} (${theme}):\n` +
            failures.map((f) => `  ${f.ratio}:1  ${f.selector}  ${f.fg} on ${f.bg}  "${f.text}"`).join('\n'),
        ).toEqual([])
      })
    }
  }

  for (const vp of VIEWPORTS) {
    test(`layout holds at ${vp.width}px (${vp.name}): profiles and clients`, async ({ page }) => {
      test.skip(!SERVER, 'needs the seeded profile and client (no fixture upstream)')
      await page.setViewportSize({ width: vp.width, height: vp.height })
      for (const route of PROFILE_ROUTES) {
        await goto(page, route)
        const overflow = await page.evaluate(
          () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
        )
        expect(overflow, `horizontal page overflow on ${route} at ${vp.width}px`).toBeLessThanOrEqual(1)
      }
    })
  }

  test('every form control on the Profiles screens has an accessible name', async ({ page }) => {
    test.skip(!SERVER, 'needs the seeded profile and client (no fixture upstream)')
    for (const route of PROFILE_ROUTES) {
      await goto(page, route)
      const unnamed = await page.evaluate(() => {
        const out: string[] = []
        document.querySelectorAll('input, select, textarea').forEach((el) => {
          const c = el as HTMLInputElement
          if (c.type === 'hidden') return
          const rect = c.getBoundingClientRect()
          if (rect.width < 2 || rect.height < 2) return
          const labelledBy = (c.getAttribute('aria-labelledby') || '')
            .split(/\s+/)
            .filter(Boolean)
            .map((id) => document.getElementById(id))
            .filter((n): n is HTMLElement => !!n && !!(n.textContent || '').trim())
          const labelled =
            (c.getAttribute('aria-label') || '').trim() ||
            labelledBy.length > 0 ||
            (c.getAttribute('placeholder') || '').trim() ||
            (c.getAttribute('title') || '').trim() ||
            (c.id && document.querySelector(`label[for="${CSS.escape(c.id)}"]`)) ||
            c.closest('label')
          if (!labelled) out.push(`${c.tagName.toLowerCase()}[type=${c.type}] .${c.className}`)
        })
        return out
      })
      expect(unnamed, `unnamed form controls on ${route}`).toEqual([])
    }
  })
})

// ---------------------------------------------------------------------------
// Spec 134 PR 3: server detail tabs (FR-030/FR-031), contrast, layout, 44 px buttons.
// ---------------------------------------------------------------------------
const DETAIL_SERVER = process.env.SWEEP_SERVER_NAME || ''
const DETAIL_ROUTES = DETAIL_SERVER
  ? (['tools', 'review', 'security', 'logs', 'config'] as const).map((t) => `/servers/${encodeURIComponent(DETAIL_SERVER)}?tab=${t}`)
  : []

for (const theme of THEMES) {
  for (const route of DETAIL_ROUTES) {
    test(`contrast AA: ${route} (${theme}) [spec 134 PR 3]`, async ({ page }) => {
      await goto(page, route, theme)
      await page.locator('[data-test="server-facts"]').waitFor({ state: 'visible' })
      const failures = await contrastFailures(page)
      expect(
        failures,
        `WCAG AA contrast failures on ${route} (${theme}):\n` +
          failures.map((f) => `  ${f.ratio}:1  ${f.selector}  ${f.fg} on ${f.bg}  "${f.text}"`).join('\n'),
      ).toEqual([])
    })
  }
}

for (const vp of VIEWPORTS) {
  test(`server detail layout holds at ${vp.width}px [spec 134 PR 3]`, async ({ page }) => {
    test.skip(!DETAIL_SERVER, 'no fixture upstream registered for this sweep')
    await page.setViewportSize({ width: vp.width, height: vp.height })
    for (const route of DETAIL_ROUTES) {
      await goto(page, route)
      await page.locator('[data-test="server-facts"]').waitFor({ state: 'visible' })
      const overflow = await page.evaluate(
        () => document.documentElement.scrollWidth - document.documentElement.clientWidth,
      )
      expect(overflow, `horizontal page overflow on ${route} at ${vp.width}px`).toBeLessThanOrEqual(1)
      if (vp.width < 768) {
        const small = await page.evaluate(() =>
          Array.from(document.querySelectorAll('main .btn, main .tab'))
            .filter((el) => (el as HTMLElement).offsetParent !== null && !el.closest('dialog:not([open])'))
            .map((el) => ({ el: (el as HTMLElement).dataset.test || el.textContent?.trim().slice(0, 30) || el.className, h: el.getBoundingClientRect().height }))
            .filter((b) => b.h < 43.5),
        )
        expect(small, `body buttons under 44 px on ${route} at ${vp.width}px`).toEqual([])
      }
    }
  })
}

test('server detail: Review and scans parts, first-screen facts and keyboard [spec 134 PR 3]', async ({ page }) => {
  test.skip(!DETAIL_SERVER, 'no fixture upstream registered for this sweep')
  await page.setViewportSize({ width: 1440, height: 900 })
  await goto(page, `/servers/${encodeURIComponent(DETAIL_SERVER)}?tab=review`)
  await expect(page.locator('[data-test="server-facts"]')).toBeVisible()
  await expect(page.locator('[data-test="review-part"]')).toBeVisible()
  await expect(page.locator('[data-test="scans-part"]')).toBeVisible()
  // The scan part keeps Scan Now; the Scans link by keyboard moves focus into it.
  await page.locator('[data-test="scans-part-link"]').focus()
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(/tab=security/)
  await expect(page.locator('[data-test="scans-part"]')).toBeFocused()
  await expect(page.locator('[data-test="scan-button"]')).toBeVisible()
  // rc.2 QA: a direct ?tab=security load ends on the scan part, at desktop and phone width, even though the
  // review part above it finishes loading (and grows) after the first scroll.
  for (const size of [{ width: 1440, height: 900 }, { width: 390, height: 844 }]) {
    await page.setViewportSize(size)
    // The review answer is held back so the first scroll happens while the review part is still its spinner.
    const reviewAnswered = { done: false }
    await page.route('**/api/v1/servers/*/review', async (route) => {
      await new Promise(resolve => setTimeout(resolve, 1500))
      reviewAnswered.done = true
      await route.continue()
    })
    await goto(page, `/servers/${encodeURIComponent(DETAIL_SERVER)}?tab=security`)
    await expect(page.locator('[data-test="scans-part"]')).toBeFocused()
    await expect(page.locator('[data-test="review-part"] [data-test="review-heading"]')).toBeVisible()
    expect(reviewAnswered.done).toBe(true)
    await expect(page.locator('#scans-heading')).toBeInViewport()
    await page.unroute('**/api/v1/servers/*/review')
  }
  await page.setViewportSize({ width: 1440, height: 900 })
  await goto(page, `/servers/${encodeURIComponent(DETAIL_SERVER)}?tab=review`)
  // The complete diagnostic opens from the first screen, on a tab other than Tools, and Escape returns focus.
  // The fixture upstream is healthy: its whole diagnostic is the summary line the header already shows, so the
  // "Full diagnostic" button is not offered. Opening the dialog by keyboard and the return of focus are covered
  // by frontend/tests/unit/server-detail-pr3.spec.ts on a failing server.
  await expect(page.locator('[data-test="server-status-pill"], [data-test="status-pill"]').first()).toBeVisible()
  await expect(page.locator('[data-test="open-diagnostic"]')).toHaveCount(0)
})
