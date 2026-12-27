import { expect, test, type Page } from '@playwright/test';

// A book's chapters on the results page. Choosing a chapter must show that
// chapter's own text, while Save and feedback keep the whole book. The server
// is mocked, so this runs without the parser.

const chapters = [
  { title: 'Cat', text: 'Kissa juoksee.', words: [['kissa', 'NOUN', 'Kissa'], ['juosta', 'VERB', 'juoksee']] },
  { title: 'Blank', text: '', words: [] },
  { title: 'Dog', text: 'Dog\n\nKoira haukkuu.', words: [['koira', 'NOUN', 'Koira'], ['haukkua', 'VERB', 'haukkuu']] },
];
const bookText = 'Kissa juoksee.\n\n\n\nDog\n\nKoira haukkuu.';
const rows = (list: string[][]) => list.map(([lemma, pos, form]) => ({ lemma, pos, forms: [form], count: 1 }));

async function openBook(page: Page): Promise<{ decks: any[]; feedback: any[] }> {
  const sent = { decks: [] as any[], feedback: [] as any[] };
  const json = (body: unknown) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
  await page.route('**/api/me*', route => route.fulfill(json({
    authenticated: true,
    user: { id: 1, email: 'alice@example.com', is_admin: false },
    dashboard: { known_count: 0, due_count: 0, new_capacity_today: 5, decks: [] },
    languages: { learning: ['FI'], active: 'FI', stats: { FI: { decks: 0, known_words: 0 } } },
  })));
  await page.route('**/api/lemma-states', route => route.fulfill(json({ states: [] })));
  await page.route('**/api/import/extract', route => route.fulfill(json({
    text: bookText,
    filename: 'pets.epub',
    char_count: bookText.length,
    truncated: false,
    book_title: 'Pets',
    chapters: chapters.map(c => ({ title: c.title, text: c.text, char_count: c.text.length })),
  })));
  await page.route('**/api/parse', (route) => {
    const text = route.request().postDataJSON().text as string | undefined;
    return route.fulfill(json(text
      ? { lang: 'FI', total_tokens: 1, parse_duration_ms: 1, words: rows([['lintu', 'NOUN', 'Lintu']]) }
      : {
        lang: 'FI',
        total_tokens: 5,
        parse_duration_ms: 1,
        words: rows(chapters.flatMap(c => c.words)),
        chapters: chapters.map(c => ({ title: c.title, char_count: c.text.length, token_count: c.words.length, words: rows(c.words) })),
      }));
  });
  await page.route('**/api/decks', (route) => {
    sent.decks.push(route.request().postDataJSON());
    return route.fulfill(json({ deck_id: 7 }));
  });
  await page.route('**/api/parse/feedback', (route) => {
    sent.feedback.push(route.request().postDataJSON());
    return route.fulfill(json({ status: 'ok' }));
  });

  await page.goto('/#/inspect');
  await page.locator('#inspect-file').setInputFiles({
    name: 'pets.epub', mimeType: 'application/epub+zip', buffer: Buffer.from('placeholder'),
  });
  await expect(page.locator('.loaded-filename').first()).toHaveText('Pets');
  await page.getByRole('button', { name: 'Parse text' }).click();
  await expect(page.locator('#results-page')).toHaveClass(/active/);
  return sent;
}

async function choose(page: Page, idx: number): Promise<void> {
  await page.locator('#results-tab-words').click();
  await page.locator(`[data-chapter-idx="${idx}"]`).click();
}

async function expectRead(page: Page, title: string, paragraphs: string[]): Promise<void> {
  await expect(page.locator('#results-title')).toContainText(title);
  await page.locator('#results-tab-read').click();
  await expect(page.locator('#read-text .read-para')).toHaveText(paragraphs);
}

test('the Read tab shows the chosen chapter, and the whole book again after it', async ({ page }) => {
  await openBook(page);
  await expectRead(page, 'Pets', ['Kissa juoksee.', 'Dog', 'Koira haukkuu.']);

  await choose(page, 2);
  await expectRead(page, 'Dog', ['Dog', 'Koira haukkuu.']);
  // Its words are the chapter's, so each can be tapped.
  await expect(page.locator('#read-text .read-token')).toHaveText(['Koira', 'haukkuu']);

  await choose(page, 0);
  await expectRead(page, 'Cat', ['Kissa juoksee.']);

  // A chapter without text changes nothing.
  await choose(page, 1);
  await expect(page.locator('#toast-container')).toContainText('no parseable text');
  await expectRead(page, 'Cat', ['Kissa juoksee.']);

  await choose(page, -1);
  await expectRead(page, 'Pets', ['Kissa juoksee.', 'Dog', 'Koira haukkuu.']);
});

test('Save and feedback keep the whole book while a chapter is on show, also after a reload', async ({ page }) => {
  const sent = await openBook(page);
  await choose(page, 2);
  await page.locator('.correction-btn').first().click();
  await page.locator('#correction-submit').click();
  await expect.poll(() => sent.feedback.length).toBe(1);
  expect(sent.feedback[0].source_text).toBe(bookText);

  await page.reload();
  await expectRead(page, 'Dog', ['Dog', 'Koira haukkuu.']);

  await page.locator('#results-save-toggle').click();
  await page.locator('#results-deck-title').fill('Pets');
  await page.locator('#results-save-submit').click();
  await expect.poll(() => sent.decks.length).toBe(1);
  expect(sent.decks[0].text).toBe(bookText);
});

test('a new text after a chapter shows its own text', async ({ page }) => {
  await openBook(page);
  await choose(page, 2);
  await expect(page.locator('#results-title')).toContainText('Dog');
  await page.goto('/#/inspect');
  await page.locator('.loaded-clear').click();
  await page.locator('#inspect-text').fill('Lintu laulaa.');
  await page.getByRole('button', { name: 'Parse text' }).click();
  await expectRead(page, 'Lintu', ['Lintu laulaa.']);
});
