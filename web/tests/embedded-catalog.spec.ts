// Embedded Text catalog cold-start flow (signed-in).
//
// Verifies the curated-catalog empty-state path from docs/USER_FLOWS.md §4:
// a signed-in learner with no decks sees the catalog on the dashboard, picks a
// text, lands on Inspect with the full text loaded into the textarea, and can
// parse it. All backend calls are mocked so the test is deterministic and does
// not depend on the dictionary DB, mirroring web/tests/parse-results.spec.ts
// conventions.
import { expect, test, type Page } from '@playwright/test';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';

const CATALOG_TEXT = 'Kissa istui ikkunalla ja katseli lintuja pihalla. Aurinko paistoi kirkkaasti.';
const CATALOG_CREDIT = {
  attribution: 'Example contributors',
  source_url: 'https://example.org/source',
  license: 'CC BY-SA 4.0',
};
type CatalogSample = { id: string; language: string; title: string; text: string } & Partial<typeof CATALOG_CREDIT>;

function realCatalogSample(id: string): CatalogSample {
  const catalog = JSON.parse(readFileSync(join(__dirname, '../../internal/catalog/data/catalog.json'), 'utf8'));
  const entry = catalog.entries.find((entry: { id: string }) => entry.id === id);
  return { ...entry, text: readFileSync(join(__dirname, `../../internal/catalog/data/${id}.txt`), 'utf8') };
}

async function expectReadingCredit(page: Page, sample: CatalogSample): Promise<void> {
  const expected = { ...CATALOG_CREDIT, ...sample };
  const credit = page.locator('#reading-credit');
  await expect(credit).toBeVisible();
  await expect(credit).toContainText(expected.attribution);
  await expect(credit.getByRole('link', { name: 'Source', exact: true })).toHaveAttribute('href', expected.source_url);
  if (expected.license.includes('CC BY-SA 4.0')) {
    await expect(credit.getByRole('link', { name: 'CC BY-SA 4.0', exact: true })).toHaveAttribute('href', 'https://creativecommons.org/licenses/by-sa/4.0/');
    await expect(credit.getByRole('link')).toHaveCount(2);
  } else {
    await expect(credit).toContainText(expected.license);
    await expect(credit.getByRole('link')).toHaveCount(1);
  }
}

async function mockSignedInNoDecks(page: Page, active = 'FI', learning = ['FI', 'ET']): Promise<void> {
  await page.route('**/api/me*', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        authenticated: true,
        user: { id: 1, email: 'alice@example.com', is_admin: false },
        dashboard: { known_count: 0, due_count: 0, new_capacity_today: 0, decks: [] },
        languages: { learning, active, stats: {} },
      }),
    });
  });
}

async function mockCatalog(page: Page, sample: CatalogSample | CatalogSample[] = { id: 'fi-sample-story', language: 'fi', title: 'Kissa ikkunalla', text: CATALOG_TEXT }): Promise<void> {
  const samples = Array.isArray(sample) ? sample : [sample];
  await page.route('**/api/catalog', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        has_known_words: { FI: false, ET: false },
        entries: samples.map(sample => ({
            id: sample.id,
            language: sample.language,
            title: sample.title,
            author: 'FinnEst',
            genre: 'story',
            difficulty: 'easy',
            difficulty_review: 'pending',
            corpus_source: 'finnest-original',
            license: sample.license ?? CATALOG_CREDIT.license,
            source_url: sample.source_url ?? CATALOG_CREDIT.source_url,
            attribution: sample.attribution ?? CATALOG_CREDIT.attribution,
            text_length: sample.text.length,
            word_count: 11,
        })),
      }),
    });
  });

  for (const sample of samples) {
    await page.route(`**/api/catalog/${sample.id}/text`, async (route) => {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({
          id: sample.id,
          language: sample.language,
          title: sample.title,
          text: sample.text,
        }),
      });
    });
  }
}

async function mockParse(page: Page): Promise<void> {
  await page.route('**/api/parse', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        lang: route.request().postDataJSON().lang,
        parser: 'custom',
        total_tokens: 11,
        stats: { unique_forms: 11, total_sentences: 2, resolved_tokens: 11, unresolved_tokens: 0, punct_tokens: 2, timings: {} },
        words: [
          { lemma: 'kissa', pos: 'NOUN', forms: ['Kissa'], count: 1, example_sentence: CATALOG_TEXT },
          { lemma: 'aurinko', pos: 'NOUN', forms: ['Aurinko'], count: 1, example_sentence: CATALOG_TEXT },
        ],
        sentences: [],
      }),
    });
  });
}

test('signed-in cold start: dashboard catalog -> pick text -> auto-parses and opens the Read tab', async ({ page }) => {
  await mockSignedInNoDecks(page);
  await mockCatalog(page);
  await mockParse(page);

  await page.goto('/#/dashboard');

  // The cold-start catalog section appears for a learner with no decks.
  const coldStart = page.locator('#dashboard-cold-start');
  await expect(coldStart).not.toHaveClass(/hidden/);
  await expect(page.locator('#dashboard-catalog')).toContainText('Kissa ikkunalla');
  await expect(page.locator('#dashboard-catalog')).toContainText('Easy (estimated)');
  await expect(page.locator('#dashboard-catalog a', { hasText: 'Source' })).toHaveAttribute('href', 'https://example.org/source');
  // With no known words, the card prompts import rather than showing coverage.
  await expect(page.locator('#dashboard-catalog')).toContainText('Import known words');

  // Pick the text: it opens like a book - parses immediately (no intermediate
  // Parse click) and lands on the results page's Read tab.
  await page.locator('#dashboard-catalog [data-catalog-id="fi-sample-story"]').click();
  await expect(page.locator('#reading-credit')).toContainText('Example contributors');
  await expect(page.locator('#reading-credit a', { hasText: 'CC BY-SA' })).toHaveAttribute('href', 'https://creativecommons.org/licenses/by-sa/4.0/');

  await expect(page.locator('#results-page')).toHaveClass(/active/);
  await expect(page.locator('#results-page')).toContainText('kissa');
  // Read tab is the active view, and the living text is rendered.
  await expect(page.locator('#results-tab-read')).toHaveAttribute('aria-selected', 'true');
  await expect(page.locator('#read-view')).not.toHaveClass(/hidden/);
  await expect(page.locator('#read-text')).toContainText('Kissa');

  // The text is still in the Inspect textarea so re-parse / edit stays possible.
  await page.goto('/#/inspect');
  await expect(page.locator('#inspect-text')).toHaveValue(CATALOG_TEXT);
});

test('inspect empty state shows the catalog and hides it after typing', async ({ page }) => {
  await mockSignedInNoDecks(page);
  await mockCatalog(page);

  await page.goto('/#/inspect');

  const section = page.locator('#inspect-catalog-section');
  await expect(section).not.toHaveClass(/hidden/);
  await expect(page.locator('#inspect-catalog')).toContainText('Kissa ikkunalla');

  await page.locator('#inspect-text').fill('Oma teksti tähän.');
  await expect(section).toHaveClass(/hidden/);
});

// These real Estonian readings contain ä without õ. Their published language
// is stronger evidence than the deliberately small paste-language heuristic.
for (const id of ['et-puhapaev-article', 'et-varjutus-article']) {
  for (const active of ['ET', 'FI']) {
    test(`catalog ${id} uses its known Estonian language with active ${active}`, async ({ page }) => {
      await mockSignedInNoDecks(page, active, active === 'ET' ? ['FI', 'ET'] : ['FI']);
      const text = readFileSync(join(__dirname, `../../internal/catalog/data/${id}.txt`), 'utf8').trim();
      await mockCatalog(page, { id, language: 'et', title: id, text });
      await mockParse(page);
      await page.goto('/#/dashboard');

      const request = page.waitForRequest('**/api/parse');
      await page.locator(`#dashboard-catalog [data-catalog-id="${id}"]`).click();
      expect((await request).postDataJSON()).toMatchObject({ lang: 'ET', text });
      await expect(page.locator('#results-page')).toHaveClass(/active/);
      await expect(page.locator('#results-tab-read')).toHaveAttribute('aria-selected', 'true');
      await expect(page.locator('#read-text > p')).toHaveText(text.split(/\n\s*\n/));

      // Editing makes this learner text again: long untrusted text must retain
      // the existing warning and gate rather than inheriting catalog trust.
      await page.goto('/#/inspect');
      await expect(page.locator('#inspect-lang-warning')).toBeHidden();
      const reparse = page.waitForRequest('**/api/parse');
      await page.locator('#inspect-submit').click();
      expect((await reparse).postDataJSON()).toMatchObject({ lang: 'ET', text });
      await expect(page.locator('#results-page')).toHaveClass(/active/);
      await page.goto('/#/inspect');
      if (active === 'ET') {
        await page.locator('#inspect-text').fill('Menin pankkiin tänään ja söin hyvää leipää.');
        await expect(page.locator('#inspect-lang-warning')).toContainText('looks like Finnish');
        await expect(page.locator('#inspect-submit')).toBeDisabled();
      }
    });
  }
}

// A catalog choice replaces the live upload handler's source, not just the
// textarea. Both the automatic read and a later submit must send that article.
for (const active of ['ET', 'FI']) {
  for (const previous of ['EPUB', 'plain text', 'reset EPUB', 'trusted article']) {
    test(`catalog replaces ${previous} with active ${active} for Read and resubmit`, async ({ page }) => {
      await mockSignedInNoDecks(page, active, active === 'ET' ? ['FI', 'ET'] : ['FI']);
      const id = 'et-varjutus-article';
      const sample = realCatalogSample(id);
      const text = sample.text.trim();
      expect(sample.text.endsWith('\n')).toBe(true);
      await mockCatalog(page, sample);
      await mockParse(page);
      const requests: unknown[] = [];
      page.on('request', request => {
        if (new URL(request.url()).pathname === '/api/parse') requests.push(request.postDataJSON());
      });
      const bookText = 'Kissa juoksee.';
      await page.route('**/api/import/extract', route => route.fulfill({ json: {
        text: bookText, filename: 'old-book.epub', book_title: 'Previous book',
        char_count: bookText.length,
        chapters: [{ title: 'Old chapter', text: bookText, char_count: bookText.length }],
      } }));
      await page.goto('/#/inspect');
      if (previous.includes('EPUB')) {
        await page.locator('#inspect-file').setInputFiles({
          name: 'old-book.epub', mimeType: 'application/epub+zip', buffer: Buffer.from('placeholder'),
        });
        await expect(page.locator('#inspect-loaded')).toContainText('Previous book');
        if (previous === 'reset EPUB') {
          await page.locator('#inspect-form').evaluate((form: HTMLFormElement) => form.reset());
          await expect(page.locator('#inspect-loaded')).toBeHidden();
        }
      } else if (previous === 'plain text') {
        await page.locator('#inspect-text').fill(bookText);
      } else {
        await page.locator(`#inspect-catalog [data-catalog-id="${id}"]`).click();
        await expect(page.locator('#results-page')).toHaveClass(/active/);
        requests.length = 0;
      }

      await page.goto('/#/dashboard');
      await page.locator(`#dashboard-catalog [data-catalog-id="${id}"]`).click();
      await expect.poll(() => requests.length).toBe(1);
      expect(requests[0]).toEqual({ lang: 'ET', parser: 'custom', text });
      await expect(page.locator('#results-page')).toHaveClass(/active/);
      await expect(page.locator('#results-tab-read')).toHaveAttribute('aria-selected', 'true');
      await expect(page.locator('#read-text > p')).toHaveText(text.split(/\n\s*\n/));
      await expect(page.locator('#results-chapter-nav')).toBeHidden();
      await expectReadingCredit(page, sample);

      await page.goto('/#/inspect');
      await expect(page.locator('#inspect-text')).toHaveValue(sample.text);
      await expect(page.locator('#inspect-text')).toBeEnabled();
      await expect(page.locator('#inspect-loaded')).toBeHidden();
      await expect(page.locator('#inspect-chapters')).toBeHidden();
      expect(await page.locator('#inspect-file').evaluate((input: HTMLInputElement) => input.files?.length)).toBe(0);
      await expect(page.locator('#inspect-lang-warning')).toBeHidden();
      await page.locator('#inspect-submit').click();
      await expect.poll(() => requests.length).toBe(2);
      expect(requests[1]).toEqual({ lang: 'ET', parser: 'custom', text });
      await expect(page.locator('#results-page')).toHaveClass(/active/);
      await expect(page.locator('#results-tab-read')).toHaveAttribute('aria-selected', 'true');
      await expect(page.locator('#read-text > p')).toHaveText(text.split(/\n\s*\n/));
      await expect(page.locator('#results-chapter-nav')).toBeHidden();
      await expectReadingCredit(page, sample);
    });
  }
}

// Credit belongs to the selected catalog text, not the textarea or learner.
// Returning to the same bytes after an intervening replacement must not revive it.
for (const replacement of ['edit', 'unrelated text', 'edit then restore', 'text upload', 'identical text upload', 'EPUB upload', 'form reset', 'learner change']) {
  test(`catalog credit is cleared by ${replacement}`, async ({ page }) => {
    await mockSignedInNoDecks(page);
    await mockCatalog(page);
    await mockParse(page);
    await page.goto('/#/dashboard');
    await page.locator('#dashboard-catalog [data-catalog-id="fi-sample-story"]').click();
    await expectReadingCredit(page, { id: 'fi-sample-story', language: 'fi', title: 'Kissa ikkunalla', text: CATALOG_TEXT });
    await page.goto('/#/inspect');

    let text = 'Lintu laulaa.';
    if (replacement === 'edit') {
      text = CATALOG_TEXT + ' Oma lause.';
      await page.locator('#inspect-text').fill(text);
    } else if (replacement === 'edit then restore') {
      await page.locator('#inspect-text').fill(text);
      text = CATALOG_TEXT;
      await page.locator('#inspect-text').fill(text);
    } else if (replacement.includes('text upload')) {
      if (replacement === 'identical text upload') text = CATALOG_TEXT;
      await page.locator('#inspect-file').setInputFiles({ name: 'own.txt', mimeType: 'text/plain', buffer: Buffer.from(text) });
      await expect(page.locator('#inspect-text')).toHaveValue(text);
    } else if (replacement === 'EPUB upload') {
      await page.route('**/api/import/extract', route => route.fulfill({ json: {
        text, filename: 'own.epub', book_title: 'Own book', char_count: text.length,
        chapters: [{ title: 'Own chapter', text, char_count: text.length }],
      } }));
      await page.locator('#inspect-file').setInputFiles({ name: 'own.epub', mimeType: 'application/epub+zip', buffer: Buffer.from('placeholder') });
      await expect(page.locator('#inspect-loaded')).toContainText('Own book');
    } else {
      if (replacement === 'form reset') {
        await page.locator('#inspect-form').evaluate((form: HTMLFormElement) => form.reset());
        text = CATALOG_TEXT;
      } else if (replacement === 'learner change') {
        await page.route('**/api/me*', route => route.fulfill({ json: {
          authenticated: true, user: { id: 2, email: 'bob@example.com', is_admin: false },
          dashboard: { decks: [] }, languages: { learning: ['FI'], active: 'FI', stats: {} },
        } }));
        await page.evaluate(() => {
          document.cookie = 'history_view=second; path=/';
          window.dispatchEvent(new Event('focus'));
        });
        await expect(page.locator('#nav-user-email')).toHaveText('bob@example.com');
        await expect(page.locator('#inspect-text')).toHaveValue('');
        text = CATALOG_TEXT;
      }
      await page.locator('#inspect-text').fill(text);
    }

    const request = page.waitForRequest('**/api/parse');
    await page.locator('#inspect-submit').click();
    const body = (await request).postDataJSON();
    if (replacement === 'EPUB upload') expect(body.chapters).toEqual([{ title: 'Own chapter', text }]);
    else expect(body).toMatchObject({ lang: 'FI', text });
    await expect(page.locator('#results-page')).toHaveClass(/active/);
    await expect(page.locator('#read-text')).toContainText(text);
    await expect(page.locator('#reading-credit')).toBeHidden();
    await expect(page.locator('#reading-credit')).toBeEmpty();
    await expect(page.locator('#reading-credit a')).toHaveCount(0);
  });
}

for (const extension of ['epub', 'txt']) {
  test(`a failed ${extension} upload keeps the unchanged catalog credit on resubmit`, async ({ page }) => {
    const sample = realCatalogSample('et-varjutus-article');
    if (extension === 'txt') {
      await page.addInitScript(() => {
        File.prototype.text = async () => { throw new Error('Could not read file.'); };
      });
    }
    await mockSignedInNoDecks(page, 'ET');
    await mockCatalog(page, sample);
    await mockParse(page);
    await page.route('**/api/import/extract', route => route.fulfill({ status: 400, body: 'Could not extract book.' }));
    await page.goto('/#/dashboard');
    await page.locator(`#dashboard-catalog [data-catalog-id="${sample.id}"]`).click();
    await expectReadingCredit(page, sample);
    await page.goto('/#/inspect');
    await page.locator('#inspect-file').setInputFiles({
      name: `failed.${extension}`, mimeType: extension === 'epub' ? 'application/epub+zip' : 'text/plain', buffer: Buffer.from('unreadable'),
    });
    await expect(page.locator('.toast')).toContainText(extension === 'epub' ? 'Could not extract book.' : 'Could not read file.');
    await expect(page.locator('#inspect-text')).toHaveValue(sample.text);
    const request = page.waitForRequest('**/api/parse');
    await page.locator('#inspect-submit').click();
    expect((await request).postDataJSON()).toMatchObject({ lang: 'ET', text: sample.text.trim() });
    await expect(page.locator('#results-page')).toHaveClass(/active/);
    await expectReadingCredit(page, sample);
  });
}

test('a new catalog selection replaces credit and retains its own public-domain license on resubmit', async ({ page }) => {
  const first = realCatalogSample('fi-sauna-article');
  const second = realCatalogSample('fi-syy-poem');
  await mockSignedInNoDecks(page);
  await mockCatalog(page, [first, second]);
  await mockParse(page);
  await page.goto('/#/dashboard');
  await page.locator(`#dashboard-catalog [data-catalog-id="${first.id}"]`).click();
  await expectReadingCredit(page, first);

  await page.goto('/#/dashboard');
  await page.locator(`#dashboard-catalog [data-catalog-id="${second.id}"]`).click();
  await expectReadingCredit(page, second);
  await expect(page.locator('#reading-credit')).not.toContainText(first.attribution!);
  await page.goto('/#/inspect');
  await expect(page.locator('#inspect-text')).toHaveValue(second.text);
  const request = page.waitForRequest('**/api/parse');
  await page.locator('#inspect-submit').click();
  expect((await request).postDataJSON()).toMatchObject({ lang: 'FI', text: second.text.trim() });
  await expect(page.locator('#results-page')).toHaveClass(/active/);
  await expect(page.locator('#read-text > p')).toHaveText(second.text.trim().split(/\n\s*\n/), { useInnerText: true });
  await expectReadingCredit(page, second);
});

// Saving Known invalidates personalized catalog fit. The still-rendered picker
// must keep the next text's public credit, on both its first Read and resubmit.
for (const grid of ['inspect', 'dashboard']) {
  test(`catalog credit survives a Known save before selecting from ${grid}`, async ({ page }) => {
    const first = realCatalogSample('et-puhapaev-article');
    const second = realCatalogSample('et-varjutus-article');
    await mockSignedInNoDecks(page, 'ET');
    await mockCatalog(page, [first, second]);
    await page.route('**/api/parse', route => route.fulfill({ json: {
      lang: route.request().postDataJSON().lang,
      parser: 'custom', total_tokens: 1,
      words: [{ lemma: 'pühapäev', pos: 'NOUN', forms: ['Pühapäev'], count: 1 }],
      sentences: [],
    } }));
    await page.route('**/api/lemma-state', route => route.fulfill({ json: { status: 'known' } }));
    await page.goto('/#/inspect');
    await page.locator(`#inspect-catalog [data-catalog-id="${first.id}"]`).click();
    await expectReadingCredit(page, first);

    await page.locator('#results-tab-words').click();
    const mark = page.locator('#word-table-body .word-pill-known').first();
    await expect(mark).toHaveText('Unknown');
    const saved = page.waitForResponse(response => response.url().endsWith('/api/lemma-state') && response.request().method() === 'POST');
    await mark.click();
    const response = await saved;
    expect(response.status()).toBe(200);
    expect(response.request().postDataJSON()).toMatchObject({ lang: 'ET', lemma: 'pühapäev', pos: 'NOUN', status: 'known' });
    await expect(mark).toHaveText('Known');
    await expect(mark).toBeEnabled();
    await expect(page.locator('.toast.success')).toContainText('Word marked known.');

    await page.goto('/#/inspect');
    await page.locator('#inspect-text').fill('');
    await expect(page.locator('#inspect-catalog-section')).toBeVisible();
    if (grid === 'dashboard') await page.goto('/#/dashboard');
    const opened = page.waitForRequest('**/api/parse');
    await page.locator(`#${grid}-catalog [data-catalog-id="${second.id}"]`).click();
    expect((await opened).postDataJSON()).toEqual({ lang: 'ET', parser: 'custom', text: second.text.trim() });
    await expect(page.locator('#results-page')).toHaveClass(/active/);
    await expect(page.locator('#results-tab-read')).toHaveAttribute('aria-selected', 'true');
    await expect(page.locator('#read-text > p')).toHaveText(second.text.trim().split(/\n\s*\n/));
    await expectReadingCredit(page, second);

    await page.goto('/#/inspect');
    await expect(page.locator('#inspect-text')).toHaveValue(second.text);
    const resubmitted = page.waitForRequest('**/api/parse');
    await page.locator('#inspect-submit').click();
    expect((await resubmitted).postDataJSON()).toEqual({ lang: 'ET', parser: 'custom', text: second.text.trim() });
    await expect(page.locator('#results-page')).toHaveClass(/active/);
    await expect(page.locator('#results-tab-read')).toHaveAttribute('aria-selected', 'true');
    await expect(page.locator('#read-text > p')).toHaveText(second.text.trim().split(/\n\s*\n/));
    await expectReadingCredit(page, second);
  });
}

for (const id of ['et-varjutus-article', 'fi-syy-poem']) {
  test(`quota fallback restores ${id} with its attribution and links`, async ({ page }) => {
    const sample = realCatalogSample(id);
    await page.addInitScript(() => {
      const set = Storage.prototype.setItem;
      Storage.prototype.setItem = function (key, value) {
        if (key === 'finnestdb:lastParse:v1' && JSON.parse(value).data) throw new DOMException('Full', 'QuotaExceededError');
        set.call(this, key, value);
      };
    });
    await mockSignedInNoDecks(page, sample.language.toUpperCase());
    await mockCatalog(page, sample);
    await mockParse(page);
    await page.goto('/#/dashboard');
    await page.locator(`#dashboard-catalog [data-catalog-id="${id}"]`).click();
    await expectReadingCredit(page, sample);
    await page.goto('/#/inspect');
    await page.locator('#inspect-submit').click();
    await expect(page.locator('#results-page')).toHaveClass(/active/);
    await expectReadingCredit(page, sample);
    expect(await page.evaluate(() => JSON.parse(sessionStorage.getItem('finnestdb:lastParse:v1')!).data)).toBeUndefined();

    const restored = page.waitForRequest('**/api/parse');
    await page.reload();
    expect((await restored).postDataJSON()).toEqual({ lang: sample.language.toUpperCase(), parser: 'custom', text: sample.text.trim() });
    await expect(page.locator('#results-page')).toHaveClass(/active/);
    await expect(page.locator('#results-tab-read')).toHaveAttribute('aria-selected', 'true');
    await expect(page.locator('#read-text > p')).toHaveText(sample.text.trim().split(/\n\s*\n/), { useInnerText: true });
    await expectReadingCredit(page, sample);

    // Saving a different source-only parse replaces the credit too.
    await page.goto('/#/inspect');
    await page.locator('#inspect-text').fill('Oma teksti.');
    await page.locator('#inspect-submit').click();
    await expect(page.locator('#results-page')).toHaveClass(/active/);
    await page.reload();
    await expect(page.locator('#results-page')).toHaveClass(/active/);
    await expect(page.locator('#read-text')).toHaveText('Oma teksti.');
    await expect(page.locator('#reading-credit')).toBeHidden();
    await expect(page.locator('#reading-credit')).toBeEmpty();
  });
}

test('short own Estonian text submits when the warning is below its minimum length', async ({ page }) => {
  await mockSignedInNoDecks(page, 'ET');
  await mockParse(page);
  await page.goto('/#/inspect');
  await page.locator('#inspect-text').fill('Kass nägi kassi.');
  await expect(page.locator('#inspect-lang-warning')).toBeHidden();
  await expect(page.locator('#inspect-submit')).toBeEnabled();

  const request = page.waitForRequest('**/api/parse');
  await page.locator('#inspect-submit').click();
  expect((await request).postDataJSON()).toMatchObject({ lang: 'ET', text: 'Kass nägi kassi.' });
  await expect(page.locator('#results-page')).toHaveClass(/active/);
});

test('landing demo uses its known Estonian language until the visitor edits it', async ({ page }) => {
  await page.route('**/api/me*', route => route.fulfill({ json: { authenticated: false, user: null } }));
  const text = readFileSync(join(__dirname, '../../internal/catalog/data/et-puhapaev-article.txt'), 'utf8').trim();
  await page.route('**/api/demo/text/et-linnu-keel-story', route => route.fulfill({ json: { language: 'et', text } }));
  await mockParse(page);
  await page.goto('/#/');
  await page.locator('[data-demo-id="et-linnu-keel-story"]').click();
  await expect(page.locator('#landing-text')).toHaveValue(text);
  await expect(page.locator('#landing-lang-warning')).toBeHidden();
  await expect(page.locator('#landing-submit')).toBeEnabled();

  const request = page.waitForRequest('**/api/parse');
  await page.locator('#landing-submit').click();
  expect((await request).postDataJSON()).toMatchObject({ lang: 'ET', text });
  await expect(page.locator('#results-page')).toHaveClass(/active/);

  await page.goto('/#/');
  await page.locator('#landing-text').fill('Menin pankkiin tänään ja söin hyvää leipää.');
  await expect(page.locator('#landing-lang-warning')).toContainText('looks like Finnish');
  await expect(page.locator('#landing-submit')).toBeDisabled();
});
