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
  await expect(page.locator('#results-chapter-nav .chapter-nav-label')).toHaveText(['📖 Whole book', 'Cat', 'Blank', 'Dog']);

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

test('a large book replaces the older result even when the parsed response exceeds tab storage', async ({ page }) => {
  const sent = await openBook(page);
  await page.goto('/#/inspect');
  await page.locator('.loaded-clear').click();

  const first = 'Kissa. '.repeat(60_000).trim();
  const second = 'Koira haukkuu.';
  const source = first + '\n\n' + second;
  const parts = [{ title: 'First', text: first }, { title: 'Second', text: second }];
  await page.route('**/api/import/extract', route => route.fulfill({ json: {
    text: source, char_count: source.length, book_title: 'Long book',
    chapters: parts.map(p => ({ ...p, char_count: p.text.length })),
  } }));
  let parses = 0;
  await page.route('**/api/parse', route => {
    const { chapters } = route.request().postDataJSON();
    // The compact restore also goes through the busy-parser path.
    if (++parses === 2) {
      return route.fulfill({ status: 503, headers: { 'Retry-After': '0' }, json: { error: 'At capacity' } });
    }
    expect(chapters).toEqual(parts);
    return route.fulfill({ json: {
      lang: 'FI', total_tokens: 60_002, parse_duration_ms: 1,
      words: rows([['kissa', 'NOUN', 'Kissa'], ['koira', 'NOUN', 'Koira']]),
      chapters: parts.map((part, idx) => ({
        title: part.title, token_count: idx ? 2 : 60_000,
        words: rows([idx ? ['koira', 'NOUN', 'Koira'] : ['kissa', 'NOUN', 'Kissa']]),
      })),
      // Model a large dictionary response without rendering a huge table.
      padding: 'x'.repeat(5_300_000),
    } });
  });
  await page.locator('#inspect-file').setInputFiles({
    name: 'long.epub', mimeType: 'application/epub+zip', buffer: Buffer.from('book'),
  });
  await expect(page.locator('.loaded-filename').first()).toHaveText('Long book');
  await page.locator('#inspect-submit').click();
  await expect(page.locator('#results-title')).toContainText('Long book');

  await page.reload();
  await expect(page.locator('#results-title')).toContainText('Long book');
  await choose(page, 1);
  await expectRead(page, 'Second', [second]);
  await page.reload();
  await expectRead(page, 'Second', [second]);
  await choose(page, -1);
  await expect(page.locator('#results-title')).toContainText('Long book');
  await page.locator('#results-save-toggle').click();
  await page.locator('#results-deck-title').fill('Long book');
  await page.locator('#results-save-submit').click();
  await expect.poll(() => sent.decks.length).toBe(1);
  expect(sent.decks[0].text).toBe(source);
});

test('if even the source cannot be cached, refresh never opens the previous text', async ({ page }) => {
  await openBook(page);
  await page.goto('/#/inspect');
  await page.locator('.loaded-clear').click();
  await page.evaluate(() => {
    Storage.prototype.setItem = () => { throw new DOMException('Full', 'QuotaExceededError'); };
  });
  await page.locator('#inspect-text').fill('Lintu laulaa.');
  await page.locator('#inspect-submit').click();
  await expect(page.locator('#results-title')).toContainText('Lintu');
  await page.reload();
  await expect(page.locator('#inspect-page')).toHaveClass(/active/);
  await expect(page.locator('#results-title')).not.toContainText('Pets');
});

test('a late EPUB extraction cannot replace a newer file', async ({ page }) => {
  await openBook(page);
  await page.goto('/#/inspect');
  await page.locator('.loaded-clear').click();
  let release!: () => void;
  await page.route('**/api/import/extract', async route => {
    await new Promise<void>(resolve => { release = resolve; });
    await route.fulfill({ json: {
      text: bookText, book_title: 'Slow book',
      chapters: chapters.map(ch => ({ ...ch, char_count: ch.text.length })),
    } });
  });
  const input = page.locator('#inspect-file');
  await input.setInputFiles({ name: 'slow.epub', mimeType: 'application/epub+zip', buffer: Buffer.from('book') });
  await expect.poll(() => !!release).toBe(true);
  await input.setInputFiles({ name: 'new.txt', mimeType: 'text/plain', buffer: Buffer.from('Lintu laulaa.') });
  await expect(page.locator('#inspect-text')).toHaveValue('Lintu laulaa.');
  const received = page.waitForResponse('**/api/import/extract');
  release();
  await (await received).finished();
  await page.locator('#inspect-submit').click();
  await expectRead(page, 'Lintu', ['Lintu laulaa.']);
});

test('a restored chapter uses the current known words from the whole book lookup', async ({ page }) => {
  await openBook(page);
  await choose(page, 2);
  await expect(page.locator('#results-title')).toContainText('Dog');
  await page.route('**/api/lemma-states', route => route.fulfill({ json: {
    states: [
      { lemma: 'koira', pos: 'NOUN', status: 'known' },
      { lemma: 'kissa', pos: 'NOUN', status: 'known' },
    ],
  } }));
  await page.reload();
  await expectRead(page, 'Dog', ['Dog', 'Koira haukkuu.']);
  await expect(page.locator('#read-text .read-token', { hasText: 'Koira' })).toHaveClass(/is-known/);
  await choose(page, 0);
  await expectRead(page, 'Cat', ['Kissa juoksee.']);
  await expect(page.locator('#read-text .read-token', { hasText: 'Kissa' })).toHaveClass(/is-known/);
});

test('chapter switches keep exact known forms and explicit meanings until a new parse', async ({ page }) => {
  const sent = await openBook(page);
  await page.goto('/#/inspect');
  await page.locator('.loaded-clear').click();
  const parts = [{ title: 'Cats', text: 'Kissa kissan kuusi.' }, { title: 'Dog', text: 'Koira.' }];
  const text = parts.map(part => part.text).join('\n\n');
  const words = [
    { lemma: 'kissa', pos: 'NOUN', forms: ['Kissa'], count: 1, gloss: 'cat' },
    { lemma: 'kissa', pos: 'NOUN', forms: ['kissan'], count: 1, gloss: 'cat' },
    { lemma: 'kuusi', pos: 'NUM', forms: ['kuusi'], count: 1, gloss: 'six' },
    { lemma: 'koira', pos: 'NOUN', forms: ['Koira'], count: 1, gloss: 'dog' },
  ];
  await page.route('**/api/import/extract', route => route.fulfill({ json: {
    text, char_count: text.length, book_title: 'Animals',
    chapters: parts.map(part => ({ ...part, char_count: part.text.length })),
  } }));
  await page.route('**/api/parse', route => route.fulfill({ json: route.request().postDataJSON().text
    ? { lang: 'FI', total_tokens: 1, parse_duration_ms: 1, words: rows([['kuusi', 'NUM', 'kuusi']]) }
    : {
      lang: 'FI', total_tokens: 4, parse_duration_ms: 1, words,
      chapters: parts.map((part, idx) => ({
        ...part, token_count: idx ? 1 : 3, words: idx ? words.slice(3) : words.slice(0, 3),
      })),
      ambiguous_surfaces: [{ surface: 'kuusi', example: parts[0].text, candidates: [
        { lemma: 'kuusi', pos: 'NUM', gloss: 'six', source: 'dict' },
        { lemma: 'kuusi', pos: 'NOUN', gloss: 'spruce', source: 'fst' },
      ] }],
    },
  }));
  await page.route('**/api/lemma-state', route => route.fulfill({ json: { status: 'known' } }));
  await page.locator('#inspect-file').setInputFiles({
    name: 'animals.epub', mimeType: 'application/epub+zip', buffer: Buffer.from('book'),
  });
  await expect(page.locator('.loaded-filename').first()).toHaveText('Animals');
  await page.locator('#inspect-submit').click();
  await page.locator('#results-tab-words').click();
  await page.locator('.word-pill-known[data-surface="kissan"]').click();
  await expect(page.locator('.word-pill-known[data-surface="kissan"]')).toHaveClass(/is-active/);
  await page.locator('.ambiguity-chip').click();
  await page.locator('.ambiguity-candidate', { hasText: 'spruce' }).getByRole('button', { name: 'Study this meaning' }).click();

  for (const idx of [0, -1]) {
    await choose(page, idx);
    await expect(page.locator('#results-title')).toContainText(idx === 0 ? 'Cats' : 'Animals');
    await expect(page.locator('.word-pill-known[data-surface="kissan"]')).toHaveClass(/is-active/);
    await expect(page.locator('.word-pill-known[data-surface="Kissa"]')).not.toHaveClass(/is-active/);
    await expect(page.locator('.ambiguity-chip')).toHaveCount(1);
    if (!await page.locator('.ambiguity-panel').isVisible()) await page.locator('.ambiguity-chip').click();
    await expect(page.locator('.ambiguity-candidate', { hasText: 'spruce' })).toContainText('Selected to study');
    await expect(page.locator('#results-stats')).toContainText(idx === 0 ? '2/2 with definitions' : '3/3 with definitions');
    await page.locator('#results-tab-read').click();
    await expect(page.locator('#read-text [data-read-surface="kissan"]').first()).toHaveClass(/is-known/);
    await expect(page.locator('#read-text [data-read-surface="Kissa"]').first()).toHaveClass(/is-new/);
  }
  await choose(page, 1);
  await expect(page.locator('#results-title')).toContainText('Dog');
  await expect(page.locator('.ambiguity-chip')).toHaveCount(0);
  await choose(page, -1);
  await expect(page.locator('#results-title')).toContainText('Animals');
  await page.locator('#results-save-toggle').click();
  await page.locator('#results-deck-title').fill('Animals');
  await page.locator('#results-save-submit').click();
  await expect.poll(() => sent.decks.length).toBe(1);
  expect(sent.decks[0].selected_senses).toEqual([{ surface: 'kuusi', lemma: 'kuusi', pos: 'NOUN' }]);
  await expect(page.locator('#decks-page')).toHaveClass(/active/);

  await page.goto('/#/inspect');
  await page.locator('.loaded-clear').click();
  await page.locator('#inspect-text').fill('kuusi');
  await page.locator('#inspect-submit').click();
  await page.locator('#results-save-toggle').click();
  await page.locator('#results-deck-title').fill('New text');
  await page.locator('#results-save-submit').click();
  await expect.poll(() => sent.decks.length).toBe(2);
  expect(sent.decks[1].selected_senses).toEqual([]);
});

test('a source-only fallback cannot reparse another learner’s book on reload', async ({ page }) => {
  await page.addInitScript(() => {
    const set = Storage.prototype.setItem;
    Storage.prototype.setItem = function (key, value) {
      if (key === 'finnestdb:lastParse:v1' && JSON.parse(value).data) throw new DOMException('Full', 'QuotaExceededError');
      set.call(this, key, value);
    };
  });
  await openBook(page);
  expect(await page.evaluate(() => sessionStorage.getItem('finnestdb:lastParse:v1'))).toContain('Kissa');
  await page.route('**/api/me*', route => route.fulfill({ json: {
    authenticated: true, user: { id: 2, email: 'bob@example.com', is_admin: false },
    dashboard: { decks: [] }, languages: { learning: ['FI'], active: 'FI', stats: {} },
  } }));
  const parses: string[] = [];
  page.on('request', req => { if (req.url().endsWith('/api/parse')) parses.push(req.url()); });
  await page.reload();
  await expect(page.locator('#inspect-page')).toHaveClass(/active/);
  expect(parses).toEqual([]);
  expect(await page.evaluate(() => sessionStorage.getItem('finnestdb:lastParse:v1'))).toBeNull();
  expect(await page.evaluate(() => sessionStorage.getItem('finnestdb:lastChapter'))).toBeNull();
});
