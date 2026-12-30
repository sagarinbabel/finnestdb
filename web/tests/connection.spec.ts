import { expect, test, type Page } from '@playwright/test';

async function openDemo(page: Page) {
  await page.route('**/api/me*', route => route.fulfill({ json: { authenticated: false, user: null } }));
  await page.goto('/');
  await page.locator('#landing-text').fill('Kissa nukkuu.');
}

test('a silent connection releases the parse button without submitting twice', async ({ page }) => {
  await page.addInitScript(() => {
    const timeout = AbortSignal.timeout.bind(AbortSignal);
    AbortSignal.timeout = ms => timeout(Math.min(ms, 300));
  });
  let calls = 0;
  await page.route('**/api/parse', () => { calls++; });
  await openDemo(page);
  await page.locator('#landing-submit').click();
  await expect(page.locator('.toast.error')).toContainText(/timed out|timeout/i);
  await expect(page.locator('#landing-submit')).toBeEnabled();
  expect(calls).toBe(1);
});

test('one busy parse waits for Retry-After and resends exactly the same input', async ({ page }) => {
  const calls: string[] = [];
  const times: number[] = [];
  await page.route('**/api/parse', async route => {
    calls.push(route.request().postData()!);
    times.push(Date.now());
    if (calls.length === 1) {
      await route.fulfill({ status: 503, headers: { 'Retry-After': '1' }, json: { error: 'Parser at capacity' } });
    } else {
      await route.fulfill({ json: { lang: 'FI', total_tokens: 2, words: [{ lemma: 'kissa', forms: ['Kissa'], count: 1, pos: 'NOUN' }] } });
    }
  });
  await openDemo(page);
  await page.locator('#landing-submit').click();
  await expect(page.locator('#results-page')).toHaveClass(/active/);
  expect(calls).toHaveLength(2);
  expect(calls[0]).toBe(calls[1]);
  expect(times[1] - times[0]).toBeGreaterThanOrEqual(950);
});

for (const status of [503, 429, 400]) {
  test(`a persistent ${status} results in an actionable error, with at most one capacity retry`, async ({ page }) => {
    let calls = 0;
    await page.route('**/api/parse', route => {
      calls++;
      return route.fulfill({ status, headers: { 'Retry-After': '0' }, json: { error: 'Try later' } });
    });
    await openDemo(page);
    await page.locator('#landing-submit').click();
    await expect(page.locator('.toast.error')).toContainText('Try later');
    await expect(page.locator('#landing-submit')).toBeEnabled();
    expect(calls).toBe(status === 503 ? 2 : 1);
  });
}

test('the busy-parser retry never sends text under a replacement login', async ({ page }) => {
  let calls = 0;
  await page.route('**/api/parse', route => {
    calls++;
    return route.fulfill({ status: 503, headers: { 'Retry-After': '1' }, json: { error: 'At capacity' } });
  });
  await openDemo(page);
  const busy = page.waitForResponse('**/api/parse');
  await page.locator('#landing-submit').click();
  await busy;
  await page.evaluate(() => { document.cookie = 'history_view=replaced; path=/'; });
  await page.waitForTimeout(1250);
  expect(calls).toBe(1);
});
