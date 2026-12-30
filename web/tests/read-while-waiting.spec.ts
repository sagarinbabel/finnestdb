import { expect, test, type Page } from '@playwright/test';

// Looking up a long text can take many seconds. Its reader then gets the text to read
// meanwhile, and must end up exactly where they would have without it. Most answers
// come sooner, and their readers must notice nothing. The server is mocked and answers
// when the test says so; the limit passes on the page's own clock.

const LIMIT_MS = 3250;
const PARAGRAPHS = 60;
// Lines of four words fit every screen, so no font or color can change a paragraph's height.
const paragraph = (p: number) => `Koira${p} ${Array.from({ length: 30 }, (_, w) => `s${p}x${w}${w % 4 === 2 ? '\n' : ' '}`).join('').trim()}.`;
const chapterText = Array.from({ length: PARAGRAPHS }, (_, p) => paragraph(p)).join('\n\n');
const bookText = `Kansi\n\n${chapterText}`; // a title page of one word, then the only long chapter

const json = (body: unknown, status = 200) => ({ status, contentType: 'application/json', body: JSON.stringify(body) });
const words = Array.from({ length: PARAGRAPHS }, (_, p) => ({ lemma: `koira${p}`, pos: 'NOUN', forms: [`Koira${p}`], count: 1, gloss: `dog ${p}` }));
const cover = [{ lemma: 'kansi', pos: 'NOUN', forms: ['Kansi'], count: 1, gloss: 'cover' }];
const parsed = { lang: 'FI', total_tokens: 1861, parse_duration_ms: 1, words: [...cover, ...words] };
const parsedBook = {
  ...parsed,
  chapters: [
    { title: 'Cover', char_count: 5, token_count: 1, words: cover },
    { title: 'Dogs', char_count: chapterText.length, token_count: 1860, words },
  ],
};

type Waiting = { answer: (status?: number, body?: unknown, headers?: Record<string, string>) => Promise<void>; drop: () => Promise<void>; asked: () => number };

async function start(page: Page, { signedIn = true } = {}): Promise<Waiting> {
  await page.clock.install();
  await page.route('**/api/me*', route => route.fulfill(signedIn ? json({
    authenticated: true,
    user: { id: 1, email: 'alice@example.com', is_admin: false },
    dashboard: { known_count: 0, due_count: 0, new_capacity_today: 5, decks: [] },
    languages: { learning: ['FI'], active: 'FI', stats: { FI: { decks: 0, known_words: 0 } } },
  }) : json({ error: 'authentication required' }, 401)));
  await page.route('**/api/lemma-states', route => route.fulfill(json({ states: [] })));
  await page.route('**/api/import/extract', route => route.fulfill(json({
    text: bookText,
    filename: 'dogs.epub',
    char_count: bookText.length,
    truncated: false,
    book_title: 'Dogs',
    chapters: [{ title: 'Cover', text: 'Kansi', char_count: 5 }, { title: 'Dogs', text: chapterText, char_count: chapterText.length }],
  })));
  const waiting: any[] = [];
  let asked = 0;
  await page.route('**/api/parse', (route) => { asked++; waiting.push(route); });
  const next = async () => { await expect.poll(() => waiting.length).toBeGreaterThan(0); return waiting.shift(); };
  await page.goto(signedIn ? '/#/inspect' : '/#/');
  return {
    answer: async (status = 200, body = parsed, headers) => (await next()).fulfill({ ...json(body, status), headers }),
    drop: async () => (await next()).abort('connectionreset'),
    asked: () => asked,
  };
}

async function inspect(page: Page, text = bookText): Promise<void> {
  await page.locator('#inspect-text').fill(text);
  await page.locator('#inspect-submit').click();
}

async function waitLong(page: Page): Promise<void> {
  await page.clock.fastForward(LIMIT_MS);
  await expect(page.locator('#reading-page')).toBeVisible();
}

const readingPage = (page: Page) => page.locator('#reading-page');
const active = (page: Page) => page.evaluate(() => Array.from(document.querySelectorAll('.page.active'), el => el.id).join());
const topOf = (page: Page, host: string, p: number) => page.evaluate(([sel, start]) =>
  Array.from(document.querySelectorAll(`${sel} .read-para`)).find(el => el.textContent!.startsWith(start))!.getBoundingClientRect().top,
[host, `Koira${p} `]);

test.beforeEach(async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
});

// Turns the wheel until a paragraph is a little below the top, as a reader would. A
// script could also scroll what no reader can.
async function wheelTo(page: Page, host: string, p: number): Promise<void> {
  await page.mouse.move(page.viewportSize()!.width / 2, 400);
  await page.mouse.wheel(0, await topOf(page, host, p) - 120);
  await expect.poll(async () => Math.abs(await topOf(page, host, p) - 120)).toBeLessThan(3);
}

// The results have a layout of their own above 768 px.
for (const [screen, width, height] of [['a phone', 390, 844], ['a low laptop screen', 1280, 600]] as const) {
  test(`a reader who has scrolled keeps their place when the words arrive, on ${screen}`, async ({ page }) => {
    await page.setViewportSize({ width, height });
    const server = await start(page);
    await inspect(page);
    await waitLong(page);
    await expect(readingPage(page).getByRole('status')).toContainText('You can start reading');
    await expect(page.locator('#reading-title')).toContainText('(Finnish)');
    await wheelTo(page, '#reading-text', 40);
    const before = await topOf(page, '#reading-text', 40);

    await server.answer();
    await expect(page.locator('#results-page')).toBeVisible();
    expect(Math.abs(await topOf(page, '#read-text', 40) - before)).toBeLessThan(3);
    await page.locator('#read-text .read-token', { hasText: /^Koira40$/ }).click();
    await expect(page.locator('#read-popover')).toContainText('dog 40');
    expect(Math.abs(await topOf(page, '#read-text', 40) - before)).toBeLessThan(3);
    await expect(readingPage(page).locator('#reading-text')).toBeEmpty();
    expect(server.asked()).toBe(1);
  });
}

test('on a wide screen the results are read on from there, and the next text starts at its top', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 600 });
  const server = await start(page);
  await inspect(page);
  await waitLong(page);
  await server.answer();
  await expect(page.locator('#results-page')).toBeVisible();
  await wheelTo(page, '#read-text', 50);

  // The list of words still scrolls under a header that stays put.
  await page.keyboard.press('Home');
  await page.locator('#results-tab-words').click();
  await page.mouse.move(640, 540);
  await page.mouse.wheel(0, 2000);
  await page.waitForTimeout(300);
  await expect(page.locator('#results-tab-words')).toBeInViewport();
  await page.locator('#results-tab-read').click();

  await wheelTo(page, '#read-text', 50);
  await page.evaluate(() => { window.location.hash = '#/inspect'; });
  await inspect(page);
  await waitLong(page);
  await expect(page.locator('#reading-back')).toBeInViewport();
  await page.keyboard.press('End');
  await expect(page.locator('#reading-text .read-para').last()).toBeInViewport();
  await page.evaluate(() => { window.location.hash = '#/dashboard'; });
  await expect(page.locator('#dashboard-page')).toBeVisible();
  await server.answer();
  await expect(page.locator('#results-back')).toBeInViewport();
});

for (const width of [320, 1280]) {
  test(`waiting ends in the same page as an answer that comes at once, ${width} px wide`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 });
    const server = await start(page);
    const result = async (wait: boolean) => {
      await page.goto('/#/inspect');
      await page.reload();
      await page.locator('#inspect-file').setInputFiles({ name: 'dogs.epub', mimeType: 'application/epub+zip', buffer: Buffer.from('placeholder') });
      await expect(page.locator('.loaded-filename').first()).toHaveText('Dogs');
      const answer = wait ? null : server.answer(200, parsedBook);
      await page.locator('#inspect-submit').click();
      if (wait) {
        await waitLong(page);
        expect(await page.locator('#reading-text').evaluate(el => (el as HTMLElement).innerText.replace(/\s+/g, ' '))).toBe(bookText.replace(/\s+/g, ' '));
        await server.answer(200, parsedBook);
      }
      await answer;
      await expect(page.locator('#coverage-reveal')).toBeVisible();
      await expect(page.locator('#read-text .read-token').first()).toBeVisible();
      await page.waitForTimeout(1500); // the coverage figure counts up
      return page.evaluate(() => ({
        shown: Array.from(document.querySelectorAll('.page.active'), el => (el as HTMLElement).innerHTML),
        route: window.location.hash,
        scrolled: window.scrollY,
        kept: Object.entries(localStorage).sort(),
      }));
    };
    const atOnce = await result(false);
    const afterWaiting = await result(true);
    expect(afterWaiting).toEqual(atOnce);
    expect(afterWaiting.shown).toHaveLength(1);
    expect(afterWaiting.scrolled).toBe(0);
  });
}

for (const [name, fail, message] of [
  ['the server is still full after one retry', async (s: Waiting) => {
    const busy = { error: 'Parser is at capacity. Please retry shortly.' };
    await s.answer(503, busy);
    await s.answer(503, busy);
    expect(s.asked()).toBe(2);
  }, 'at capacity'],
  ['the visitor has asked too often', (s: Waiting) => s.answer(429, { error: 'rate limit exceeded' }), 'rate limit'],
  ['the text is too long', (s: Waiting) => s.answer(400, { error: 'text exceeds maximum length' }), 'maximum length'],
  ['the connection drops', (s: Waiting) => s.drop(), 'Parse failed'],
] as [string, (s: Waiting) => Promise<void>, string][]) {
  test(`when ${name}, the form comes back with the text and a message`, async ({ page }) => {
    const server = await start(page);
    await inspect(page);
    await waitLong(page);
    await fail(server);
    await expect(page.locator('#toast-container')).toContainText(message);
    expect(await active(page)).toBe('inspect-page');
    await expect(page.locator('#inspect-text')).toHaveValue(bookText);

    await page.locator('#inspect-submit').click();
    await server.answer();
    await expect(page.locator('#results-page')).toBeVisible();
  });
}

for (const [name, leave, shown] of [
  ['Back', (page: Page) => page.locator('#reading-back').click(), 'inspect-page'],
  ['the link to another page', (page: Page) => page.locator('.nav-link[data-route="/dashboard"]').click(), 'dashboard-page'],
  ["the browser's own Back", (page: Page) => page.goBack(), 'dashboard-page'],
] as [string, (page: Page) => Promise<unknown>, string][]) {
  test(`${name} leaves the text while waiting`, async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 844 });
    const server = await start(page);
    await page.goto('/#/dashboard');
    await expect(page.locator('#dashboard-page')).toBeVisible();
    await page.goto('/#/inspect');
    await inspect(page);
    await waitLong(page);
    await leave(page);
    await expect(page.locator(`#${shown}`)).toBeVisible();
    await page.clock.fastForward(2 * LIMIT_MS);
    expect(await active(page)).toBe(shown);
    await expect(page.locator('#inspect-text')).toHaveValue(bookText);

    await server.answer(); // opens the results wherever the reader is, as it always has
    await expect(page.locator('#results-page')).toBeVisible();
    await expect(page.locator('#reading-text')).toBeEmpty();
    expect(await page.evaluate(() => window.scrollY)).toBe(0);
  });
}

test('a failed text does not close the next one the reader has opened', async ({ page }) => {
  const server = await start(page);
  await inspect(page);
  await waitLong(page);
  await page.locator('#reading-back').click();
  // The form's button waits for the first answer, but the page has other forms and texts to open.
  await page.evaluate(() => { (document.getElementById('inspect-submit') as HTMLButtonElement).disabled = false; });
  await inspect(page, `Toinen ${chapterText}`);
  await waitLong(page);
  await expect(page.locator('#reading-text')).toContainText('Toinen');
  await server.drop();
  await expect(page.locator('#toast-container')).toContainText('Parse failed');
  await expect(page.locator('#reading-text')).toContainText('Toinen');
});

test('a wait shorter than the limit shows nothing new, and neither does a quick refusal', async ({ page }) => {
  const server = await start(page);
  // The initial session check can finish after page.goto. Observe only the parse.
  await expect(page.locator('#inspect-page')).toBeVisible();
  // Every page shown and every drawing of the text, even one gone before the next look at it.
  await page.evaluate(() => {
    const seen: string[] = (window as any).seen = [];
    new MutationObserver(changes => changes.forEach(({ target }) => {
      const el = target as HTMLElement;
      if (el.id === 'reading-text' && el.childNodes.length || el.matches('.page.active')) seen.push(el.id);
    })).observe(document.body, { subtree: true, childList: true, attributes: true, attributeFilter: ['class'] });
  });
  await page.locator('#inspect-text').fill(bookText);
  await page.clock.pauseAt(Date.now() + 60_000);
  await page.locator('#inspect-submit').click();
  await page.clock.runFor(LIMIT_MS - 1);
  // A delay above the ten-second retry limit must return control immediately.
  await server.answer(503, { error: 'Parser is at capacity. Please retry shortly.' }, { 'Retry-After': '11' });
  await expect(page.locator('#toast-container')).toContainText('at capacity');
  await page.clock.runFor(2 * LIMIT_MS);
  expect(server.asked()).toBe(1);
  expect(await page.evaluate(() => (window as any).seen)).toEqual([]);

  await page.locator('#inspect-submit').click();
  await page.clock.runFor(LIMIT_MS - 1);
  await server.answer();
  await expect(page.locator('#results-page')).toBeVisible();
  await page.clock.runFor(2 * LIMIT_MS);
  expect(await page.evaluate(() => [...new Set((window as any).seen)])).toEqual(['results-page']);

  await page.evaluate(() => { window.location.hash = '#/inspect'; });
  await page.locator('#inspect-submit').click();
  await page.clock.runFor(LIMIT_MS);
  expect(await active(page)).toBe('reading-page');
});

test('nothing new is shown for a short text or a reader who last used the Words tab', async ({ page }) => {
  const server = await start(page);
  await inspect(page, paragraph(0));
  await page.clock.fastForward(2 * LIMIT_MS);
  expect(await active(page)).toBe('inspect-page');
  await server.answer();
  await expect(page.locator('#results-page')).toBeVisible();

  await page.locator('#results-tab-words').click();
  await page.goto('/#/inspect');
  await inspect(page);
  await page.clock.fastForward(2 * LIMIT_MS);
  expect(await active(page)).toBe('inspect-page');
  await server.answer();
  await expect(page.locator('#words-view')).toBeVisible();
});

test('a reader who leaves the form before the limit is not brought back', async ({ page }) => {
  await start(page);
  await inspect(page);
  await page.evaluate(() => { window.location.hash = '#/dashboard'; });
  await expect(page.locator('#dashboard-page')).toBeVisible();
  await page.clock.fastForward(2 * LIMIT_MS);
  expect(await active(page)).toBe('dashboard-page');
});

// Their results start with a sign-up note, which would push the text down under the eyes
// of somebody who is reading.
test('a visitor without an account waits on the form, as before', async ({ page }) => {
  const server = await start(page, { signedIn: false });
  await page.locator('#landing-text').fill(bookText);
  await page.locator('#landing-submit').click();
  await page.clock.fastForward(2 * LIMIT_MS);
  expect(await active(page)).toBe('landing-page');
  await server.answer();
  await expect(page.locator('#read-text')).toBeVisible();
  await expect(page.locator('#anon-signup-ribbon')).toBeVisible();
});
