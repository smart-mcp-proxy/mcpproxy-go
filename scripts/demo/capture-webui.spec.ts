import { test, type Page } from '@playwright/test';

// Records four web-UI walkthroughs as video (saved to outputDir by the `video`
// config) for the README demo GIF. Navigation + dwell driven, with a spinner
// guard so we never film a loading state. Run against a LIVE mcpproxy:
//   MCPPROXY_BASE_URL=http://127.0.0.1:18082 MCPPROXY_API_KEY=... \
//   DEMO_SESSION=<work session id with a failure> DEMO_REVIEW_SERVER=<quarantined server> \
//     ./node_modules/.bin/playwright test --config=playwright.config.ts
//
// Beats (the leading number fixes the order in build-demo.sh):
//   1 servers   Home ("is anything wrong?") then the Servers table
//   2 tools     Tools grouped by server
//   3 activity  Work sessions, then the failure timeline of one run
//   4 security  Review of a quarantined server

const KEY = process.env.MCPPROXY_API_KEY || '';
const SESSION = process.env.DEMO_SESSION || '';
const REVIEW_SERVER = process.env.DEMO_REVIEW_SERVER || 'fetch';
const THEME = process.env.DEMO_THEME || 'dark';

// Seed the API key and theme into localStorage before any page script runs.
test.beforeEach(async ({ context }) => {
  await context.addInitScript(
    ([key, theme]) => {
      try {
        localStorage.setItem('mcpproxy-api-key', key);
        localStorage.setItem('mcpproxy-theme', theme);
        // The demo instance runs with telemetry off; keep its notice out of the video.
        localStorage.setItem('telemetry-banner-dismissed', 'true');
      } catch {
        /* ignore */
      }
    },
    [KEY, THEME],
  );
});

// Settle: domcontentloaded, close the setup wizard and auth modal if present,
// wait for any spinner to disappear, then dwell. Never networkidle — SSE keeps
// the network busy forever.
async function ready(page: Page, dwellMs: number) {
  await page.waitForLoadState('domcontentloaded');
  for (const close of [
    page.getByRole('button', { name: /close for now/i }),
    page.locator('[data-test="close-wizard"]'),
  ]) {
    await close.click({ timeout: 1500 }).catch(() => {});
  }
  try {
    const keyInput = page.locator('input[placeholder*="api key" i]').first();
    if (await keyInput.isVisible({ timeout: 1000 })) {
      await keyInput.fill(KEY);
      await page.getByRole('button', { name: /set key/i }).click({ timeout: 3000 });
      await keyInput.waitFor({ state: 'detached', timeout: 6000 }).catch(() => {});
    }
  } catch {
    /* no modal */
  }
  await page
    .locator('.loading, .spinner, [class*="spinner"], [class*="loading"], [role="progressbar"]')
    .first()
    .waitFor({ state: 'detached', timeout: 6000 })
    .catch(() => {});
  await page.waitForTimeout(dwellMs);
}

const q = `?apikey=${KEY}`;

test('1 servers', async ({ page }) => {
  await page.goto(`/ui/${q}`);
  await ready(page, 2800); // Home: attention list, usage strip, recent activity
  await page.goto('/ui/servers');
  await ready(page, 2800); // Servers table, problems first, one action per row
});

test('2 tools discovery', async ({ page }) => {
  await page.goto(`/ui/tools${q}`);
  await ready(page, 2600); // tools grouped by server with exception labels
  await page.mouse.wheel(0, 320);
  await page.waitForTimeout(1600);
  await page.mouse.wheel(0, -320);
  await page.waitForTimeout(600);
});

test('3 activity log', async ({ page }) => {
  await page.goto(`/ui/activity${q}&view=sessions`);
  await ready(page, 2400); // work sessions with failure counts
  if (SESSION) {
    await page.goto(`/ui/activity?view=sessions&ws=${SESSION}`);
    await ready(page, 3600); // failure timeline, opened at the first failure
  }
});

test('4 security quarantine', async ({ page }) => {
  await page.goto(`/ui/servers/${REVIEW_SERVER}${q}&tab=review`);
  await ready(page, 3000); // quarantined server: scan verdict, tools to review, Approve
  await page.mouse.wheel(0, 260);
  await page.waitForTimeout(1600);
});
