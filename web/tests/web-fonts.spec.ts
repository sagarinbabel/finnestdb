import { expect, test, type Page } from '@playwright/test';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';

// The web fonts come from Google, a server we do not control, and they are
// decoration: styles.css names a system font behind every one of them. When
// their stylesheet was a plain <link>, a Google server that hung left every
// visitor on a blank page. These tests keep the fonts optional, and keep them
// arriving under the security policy the production proxy sends.

const FONT_CSS = 'https://fonts.googleapis.com/**';

async function mockAnonMe(page: Page): Promise<void> {
  await page.route('**/api/me*', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ authenticated: false, user: null, anon_max_chars: 300000 }),
    });
  });
}

for (const failure of ['never answers', 'refuses the connection'] as const) {
  test(`the page appears and works when the font server ${failure}`, async ({ page }) => {
    const exceptions: string[] = [];
    page.on('pageerror', (err) => exceptions.push(err.message));
    let fontRequests = 0;
    await mockAnonMe(page);
    await page.route(FONT_CSS, async (route) => {
      fontRequests += 1;
      if (failure === 'refuses the connection') await route.abort('connectionrefused');
      // Otherwise leave the request open for good.
    });

    // Not the default 'load' event: that one does wait for the fonts.
    await page.goto('/', { waitUntil: 'commit' });

    // Ask the browser whether it painted. toBeVisible() is no proof here: it
    // reads layout, which exists even while the screen is still blank.
    await expect
      .poll(() => page.evaluate(() => performance.getEntriesByName('first-contentful-paint').length), { timeout: 5_000 })
      .toBe(1);
    await expect(page.locator('.hero-title')).toBeVisible();
    await page.locator('#theme-toggle').click({ timeout: 5_000 });
    await expect(page.locator('#theme-menu')).toBeVisible();

    expect(fontRequests, 'the page no longer asks for the fonts, so this test proves nothing').toBeGreaterThan(0);
    expect(exceptions).toEqual([]);
    await expect(page.locator('#toast-container')).toBeEmpty();
  });
}

test('the fonts are applied once they arrive, under the production security policy', async ({ page }) => {
  const caddyfile = readFileSync(join(__dirname, '../../deploy/Caddyfile'), 'utf8');
  const policy = /Content-Security-Policy "([^"]+)"/.exec(caddyfile)?.[1];
  expect(policy, 'no Content-Security-Policy found in deploy/Caddyfile').toBeTruthy();

  const violations: string[] = [];
  page.on('console', (msg) => {
    if (msg.text().includes('Content Security Policy')) violations.push(msg.text());
  });
  await mockAnonMe(page);
  // A marker instead of real font files: the test needs no network.
  await page.route(FONT_CSS, (route) =>
    route.fulfill({ contentType: 'text/css', body: ':root { --web-fonts: applied; }' }));
  await page.route((url) => url.pathname === '/', async (route) => {
    const response = await route.fetch();
    await route.fulfill({ response, headers: { ...response.headers(), 'content-security-policy': policy! } });
  });

  await page.goto('/');

  await expect
    .poll(() => page.evaluate(() => getComputedStyle(document.documentElement).getPropertyValue('--web-fonts').trim()))
    .toBe('applied');
  expect(violations).toEqual([]);
});
