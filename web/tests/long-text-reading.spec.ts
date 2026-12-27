import { expect, test, type Page } from '@playwright/test';

// The Read tab holds the whole text but makes words tappable only around the
// screen, so a book must look and work as if all its words were ready.

const PARAGRAPHS = 300;
const WORDS = 30;
const wordAt = (p: number, w: number) => `s${p}x${w}`;
const allWords = Array.from({ length: PARAGRAPHS }, (_, p) => Array.from({ length: WORDS }, (_, w) => wordAt(p, w)));
const DEEP = 150; // a paragraph far from both ends, where words are ready from the start

// separator: blank lines, single newlines (one huge paragraph), or no line at all.
async function read(page: Page, separator = '\n\n'): Promise<string> {
  const json = (body: unknown) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
  await page.route('**/api/me*', route => route.fulfill(json({
    authenticated: true,
    user: { id: 1, email: 'alice@example.com', is_admin: false },
    dashboard: { known_count: 0, due_count: 0, new_capacity_today: 5, decks: [] },
    languages: { learning: ['FI'], active: 'FI', stats: { FI: { decks: 0, known_words: 0 } } },
  })));
  await page.route('**/api/lemma-state', route => route.fulfill(json({ ok: true })));
  await page.route('**/api/parse', route => route.fulfill(json({
    lang: 'FI',
    total_tokens: PARAGRAPHS * (WORDS + 1),
    parse_duration_ms: 1,
    // "Koira" is in every paragraph, so that one word is found all over the text.
    words: [...allWords.flat(), 'Koira'].map(form => ({ lemma: form, pos: 'NOUN', forms: [form], count: 1, gloss: `meaning of ${form}` })),
  })));
  const text = allWords.map(words => `Koira ${words.join(' ')}.`).join(separator);
  await page.goto('/#/inspect');
  await page.locator('#inspect-text').fill(text);
  await page.locator('#inspect-submit').click();
  await expect(token(page, wordAt(0, 0))).toBeVisible();
  return text;
}

const everyWord = allWords.flatMap(words => ['Koira', ...words]); // in the order of the text
const token = (page: Page, word: string) => page.locator('#read-text .read-token', { hasText: new RegExp(`^${word}$`) });
const tokenCount = (page: Page) => page.locator('#read-text .read-token').count();
const toDeep = (page: Page) => page.evaluate(word => {
  [...document.querySelectorAll('#read-text .read-piece')].find(piece => piece.textContent!.includes(word))!.scrollIntoView({ block: 'center' });
}, wordAt(DEEP, 5));
const focused = (page: Page) => page.evaluate(() => (document.activeElement as HTMLElement).dataset.readSurface || 'not a word');

test.beforeEach(async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 }); // the width at which the page scrolls
});

for (const [name, separator] of [['paragraphs', '\n\n'], ['single lines', '\n'], ['one line', ' ']]) {
  test(`a long text of ${name} is all there, and its words are ready where the reader is`, async ({ page }) => {
    const text = await read(page, separator);
    const shown = await page.locator('#read-text').evaluate(el => (el as HTMLElement).innerText);
    expect(shown.replace(/\s+/g, ' ').trim()).toBe(text.replace(/\s+/g, ' '));
    expect(await tokenCount(page)).toBeLessThan(PARAGRAPHS * WORDS / 3);
    await expect(token(page, wordAt(DEEP, 5))).toHaveCount(0);

    await toDeep(page);
    await token(page, wordAt(DEEP, 5)).click();
    await expect(page.locator('#read-popover')).toContainText(`meaning of ${wordAt(DEEP, 5)}`);
    expect(await tokenCount(page)).toBeLessThan(PARAGRAPHS * WORDS / 3);
    // Making words tappable changed no character of the text.
    expect(await page.locator('#read-text').evaluate(el => (el as HTMLElement).innerText)).toBe(shown);
  });
}

for (const width of [390, 1280]) {
  test(`Tab goes from word to word without a gap, ${width} px wide`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 });
    await read(page);
    await page.locator('#read-text .read-token').first().focus();
    const visited: string[] = [];
    for (let i = 0; i < 1500; i++) {
      visited.push(await focused(page));
      await page.keyboard.press('Tab');
    }
    expect(visited).toEqual(everyWord.slice(0, 1500));
  });

  test(`Shift+Tab from the browser's own bar goes back from the last word without a gap, ${width} px wide`, async ({ page }) => {
    await page.setViewportSize({ width, height: 844 });
    await read(page);
    // Back from the first stop of the page is where the browser's bar leads to.
    await page.keyboard.press('Shift+Tab');
    while (await focused(page) === 'not a word') await page.keyboard.press('Shift+Tab');
    const visited: string[] = [];
    for (let i = 0; i < 1500; i++) {
      visited.push(await focused(page));
      await page.keyboard.press('Shift+Tab');
    }
    expect(visited).toEqual(everyWord.slice(-1500).reverse());
  });
}

test('words are ready however fast the focus moves on', async ({ page }) => {
  await read(page);
  // All in one go, so that the page cannot draw or look at the screen in between.
  const visited = await page.evaluate(() => {
    const words: string[] = [];
    let next = document.querySelector<HTMLElement>('#read-text .read-token');
    while (next && words.length < 4000) {
      next.focus();
      words.push(next.dataset.readSurface!);
      const all = [...next.closest('p')!.querySelectorAll<HTMLElement>('.read-token')];
      next = all[all.indexOf(next) + 1] || next.closest('p')!.nextElementSibling?.querySelector('.read-token') || null;
    }
    return words;
  });
  expect(visited).toEqual(everyWord.slice(0, 4000));
});

test('a word marked known is known further down too', async ({ page }) => {
  await read(page);
  await token(page, 'Koira').first().click();
  await page.locator('.read-pop-known').click();
  await page.keyboard.press('Escape');
  await toDeep(page);
  await expect(token(page, wordAt(DEEP, 5))).toHaveClass(/is-new/);
  await expect(page.locator('.read-para').nth(DEEP).locator('.read-token').first()).toHaveClass(/is-known/);
  await expect(token(page, 'Koira').first()).toHaveClass(/is-known/);
  await expect(token(page, 'Koira').last()).toHaveClass(/is-known/);
});

test('a word found in the page stays marked, and Tab goes on from it', async ({ page }) => {
  await read(page);
  const found = wordAt(DEEP, 5);
  // The page has no focus while the browser's find bar is open.
  await page.evaluate(() => { document.hasFocus = () => false; });
  await toDeep(page);
  await page.waitForTimeout(200);
  await expect(token(page, found)).toHaveCount(0);

  // Closing the bar gives the focus back, with the found word selected. The browser
  // focuses nothing then, because the word was plain text.
  await page.evaluate(word => {
    const piece = [...document.querySelectorAll('#read-text .read-piece')].find(piece => piece.textContent!.includes(word))!;
    const node = piece.lastChild!;
    const at = node.textContent!.indexOf(word);
    getSelection()!.setBaseAndExtent(node, at, node, at + word.length);
    (document.activeElement as HTMLElement).blur();
    document.hasFocus = () => true;
    window.dispatchEvent(new Event('focus'));
  }, found);
  await expect(token(page, found)).toHaveCount(1);
  expect(await page.evaluate(() => getSelection()!.toString())).toBe(found);
  await page.keyboard.press('Tab');
  expect(await focused(page)).toBe(wordAt(DEEP, 6));
  await page.keyboard.press('Shift+Tab');
  await page.keyboard.press('Shift+Tab');
  expect(await focused(page)).toBe(wordAt(DEEP, 4));
});

test('an open word stays open next to its word while words get ready around it', async ({ page }) => {
  await page.setViewportSize({ width: 600, height: 844 }); // wide enough to not be a sheet at the bottom
  await read(page);
  // Ready words may wrap differently, here a lot.
  await page.addStyleTag({ content: '.read-piece { font-size: 50%; }' });
  await toDeep(page);
  await token(page, wordAt(DEEP, 5)).click();
  const distance = () => page.evaluate(word => {
    const at = document.querySelector(`[data-read-surface="${word}"]`)!.getBoundingClientRect();
    const pop = document.querySelector('#read-popover:not(.hidden)')!.getBoundingClientRect();
    return pop.top - at.top;
  }, wordAt(DEEP, 5));
  const before = await distance();
  const ready = await tokenCount(page);
  for (let i = 0; i < 10; i++) {
    await page.mouse.wheel(0, -200);
    await page.waitForTimeout(30);
  }
  await expect.poll(() => tokenCount(page)).toBeGreaterThan(ready);
  expect(Math.abs(await distance() - before)).toBeLessThan(3);
});

test('scrolling with the wheel readies the words even without focus', async ({ page }) => {
  await read(page);
  await page.evaluate(() => { document.hasFocus = () => false; });
  await toDeep(page);
  await page.mouse.move(200, 400);
  await page.mouse.wheel(0, -5);
  await expect(token(page, wordAt(DEEP, 5))).toHaveCount(1);
});

test('printing gets every word with its color, and no word cut in two', async ({ page }) => {
  await read(page, ' ');
  await page.evaluate(() => window.dispatchEvent(new Event('beforeprint')));
  expect(await page.locator('#read-text .read-token').allTextContents()).toEqual(everyWord);
});
