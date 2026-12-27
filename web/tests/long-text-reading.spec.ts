import { expect, test, type Page } from '@playwright/test';

// The Read tab holds the whole text but makes words tappable only around the
// screen, so a book must look and work as if all its words were ready.

const PARAGRAPHS = 300;
const WORDS = 30;
const wordAt = (p: number, w: number) => `s${p}x${w}`;
const allWords = Array.from({ length: PARAGRAPHS }, (_, p) => Array.from({ length: WORDS }, (_, w) => wordAt(p, w)));
const LAST = wordAt(PARAGRAPHS - 1, WORDS - 1);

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

const token = (page: Page, word: string) => page.locator('#read-text .read-token', { hasText: new RegExp(`^${word}$`) });
const tokenCount = (page: Page) => page.locator('#read-text .read-token').count();
const toEnd = (page: Page) => page.evaluate(() => document.querySelector('#read-text')!.scrollIntoView({ block: 'end' }));

test.beforeEach(async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 }); // the width at which the page scrolls
});

for (const [name, separator] of [['paragraphs', '\n\n'], ['single lines', '\n'], ['one line', ' ']]) {
  test(`a long text of ${name} is all there, and its words are ready where the reader is`, async ({ page }) => {
    const text = await read(page, separator);
    const shown = await page.locator('#read-text').evaluate(el => (el as HTMLElement).innerText);
    expect(shown.replace(/\s+/g, ' ').trim()).toBe(text.replace(/\s+/g, ' '));
    expect(await tokenCount(page)).toBeLessThan(PARAGRAPHS * WORDS / 5);
    await expect(token(page, LAST)).toHaveCount(0);

    await toEnd(page);
    await token(page, LAST).click();
    await expect(page.locator('#read-popover')).toContainText(`meaning of ${LAST}`);
    expect(await tokenCount(page)).toBeLessThan(PARAGRAPHS * WORDS / 5);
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
      visited.push(await page.evaluate(() => (document.activeElement as HTMLElement).dataset.readSurface || 'not a word'));
      await page.keyboard.press('Tab');
    }
    expect(visited).toEqual(allWords.flatMap(words => ['Koira', ...words]).slice(0, 1500));
  });
}

test('a word marked known is known further down too', async ({ page }) => {
  await read(page);
  await token(page, 'Koira').first().click();
  await page.locator('.read-pop-known').click();
  await page.keyboard.press('Escape');
  await toEnd(page);
  await expect(token(page, LAST)).toHaveClass(/is-new/);
  await expect(token(page, 'Koira').last()).toHaveClass(/is-known/);
  await expect(token(page, 'Koira').first()).toHaveClass(/is-known/);
});

test('a word found in the page stays marked', async ({ page }) => {
  await read(page);
  // The page has no focus while the browser's find bar is open.
  await page.evaluate(() => { document.hasFocus = () => false; });
  await toEnd(page);
  await page.waitForTimeout(200);
  await expect(token(page, LAST)).toHaveCount(0);

  // Closing the bar gives the focus back, with the found word selected.
  await page.evaluate(word => {
    const node = [...document.querySelectorAll('#read-text .read-piece')].at(-1)!.lastChild!;
    const at = node.textContent!.lastIndexOf(word);
    getSelection()!.setBaseAndExtent(node, at, node, at + word.length);
    document.hasFocus = () => true;
    window.dispatchEvent(new Event('focus'));
  }, LAST);
  await expect(token(page, wordAt(PARAGRAPHS - 3, 0))).toBeVisible();
  expect(await page.evaluate(() => getSelection()!.toString())).toBe(LAST);

  // A tap elsewhere lets go of the selection, and the words there are ready.
  await token(page, wordAt(PARAGRAPHS - 3, 0)).click();
  await page.keyboard.press('Escape');
  await token(page, LAST).click();
  await expect(page.locator('#read-popover')).toContainText(`meaning of ${LAST}`);
});

test('scrolling with the wheel readies the words even without focus', async ({ page }) => {
  await read(page);
  await page.evaluate(() => { document.hasFocus = () => false; });
  await toEnd(page);
  await page.mouse.move(200, 400);
  await page.mouse.wheel(0, -5);
  await expect(token(page, LAST)).toHaveCount(1);
});

test('printing gets every word with its color, and no word cut in two', async ({ page }) => {
  await read(page, ' ');
  await page.evaluate(() => window.dispatchEvent(new Event('beforeprint')));
  expect(await page.locator('#read-text .read-token').allTextContents()).toEqual(allWords.flatMap(words => ['Koira', ...words]));
});
