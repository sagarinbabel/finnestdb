import { expect, test, type Page, type Route } from '@playwright/test';

// A big deck's word table shows its first rows at once and adds the rest a
// slice per frame. Waiting for every row froze a 9,000-word deck for seconds on
// each open and sort. These specs stop the page between two slices and check
// what a learner sees and can do there, and that the finished table never lacks,
// repeats or misplaces a row.

const WORDS = 1000;
const LATE = 990; // a row of the last slice

type Word = { lemma: string; pos: string; forms: string[]; count: number; gloss: string; example_sentence: string };

// Decks list the most frequent words first, so word i starts out on row i.
// Sorting by lemma mixes them: 7 and 1000 have no common factor.
function makeWords(prefix: string, total = WORDS): Word[] {
  return Array.from({ length: total }, (_, i) => {
    const form = `${prefix}${String((i * 7) % total).padStart(4, '0')}`;
    return {
      lemma: form, pos: i % 2 ? 'VERB' : 'NOUN', forms: [form], count: total - i,
      gloss: `meaning ${i}`, example_sentence: `Tässä on ${form}.`,
    };
  });
}

const words = makeWords('sana');
// A second spelling of the same lemma arrives in a later slice.
words[LATE].lemma = words[4].lemma;
// Higher than the others, so the table's full height cannot be guessed exactly.
words[LATE + 1].gloss = 'a long meaning '.repeat(40);
const labels = (list: Word[]) => list.map(w => w.forms[0] === w.lemma ? w.lemma : w.forms[0] + " → " + w.lemma);
const byLemma = [...words].sort((a, b) => (a.lemma < b.lemma ? -1 : a.lemma > b.lemma ? 1 : b.count - a.count));

const ok = (route: Route, body: unknown = {}) =>
  route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });

async function start(page: Page): Promise<{ signedIn: boolean }> {
  const session = { signedIn: true };
  // A web font that arrives late changes the height of every row.
  await page.route('https://fonts.googleapis.com/**', (route) => route.abort());
  await page.route('**/api/me*', (route) => ok(route, session.signedIn ? {
    authenticated: true,
    user: { id: 1, email: 'alice@example.com', is_admin: false },
    dashboard: { known_count: 0, due_count: 0, new_capacity_today: 5, decks: [] },
    languages: { learning: ['FI', 'ET'], active: 'FI', stats: { FI: { decks: 1, known_words: 0 }, ET: { decks: 0, known_words: 0 } } },
  } : { authenticated: false, user: null, anon_max_chars: 20000 }));
  await page.route('**/api/decks/*', (route) => {
    const id = Number(route.request().url().split('/').pop());
    if (id === 3) return route.abort('connectionreset');
    const deckWords = id === 1 ? words : makeWords('muu', 700);
    return ok(route, { id, title: `Deck ${id}`, lang: 'FI', total_tokens: 5000, words: deckWords, created_at: '2026-01-01T00:00:00Z' });
  });
  await page.route('**/api/decks/*/comprehension', (route) => ok(route));
  await page.route('**/api/lemma-state', (route) => ok(route));

  // Frames wait until a test lets them through, so nothing depends on timing.
  await page.addInitScript(() => {
    const realFrame = window.requestAnimationFrame.bind(window);
    let waiting: FrameRequestCallback[] = [];
    let open = false;
    window.requestAnimationFrame = (callback) => (open ? realFrame(callback) : waiting.push(callback));
    (window as any).letFrames = (all: boolean) => {
      open = all;
      const now = waiting;
      waiting = [];
      now.forEach((callback) => realFrame(callback));
    };
  });
  return session;
}

async function openDeck(page: Page, id = 1): Promise<void> {
  await page.goto(`/#/decks/${id}`);
  await expect(page.locator('#results-title')).toContainText(`Deck ${id}`);
}

const shown = (page: Page) => page.locator('#word-table-body .lemma-side').evaluateAll((cells) => cells.map((cell) => cell.textContent));
const rowCount = (page: Page) => page.locator('#word-table-body tr').count();

async function oneFrame(page: Page): Promise<void> {
  await page.evaluate(() => (window as any).letFrames(false));
  // A frame, then the page's own work behind it.
  await page.waitForTimeout(100);
}

async function expectFinished(page: Page, expected: string[]): Promise<void> {
  await page.evaluate(() => (window as any).letFrames(true));
  await expect.poll(() => rowCount(page)).toBe(expected.length);
  await page.waitForTimeout(100); // nothing may be added after the last row
  expect(await shown(page)).toEqual(expected);
  expect(await page.locator('#word-table-body .col-row').allTextContents()).toEqual(expected.map((_, i) => String(i + 1)));
  expect(await page.locator('#word-table').evaluate((table) => parseFloat(getComputedStyle(table).marginBottom)), 'space left below the last row').toBe(0);
}

// The first screen is there, and it did not wait for the whole table.
async function expectFirstRowsOnly(page: Page, expected: string[]): Promise<void> {
  const now = await shown(page);
  expect(now.length).toBeGreaterThan(20);
  expect(now.length, 'rows built before the first screen').toBeLessThan(200);
  expect(now).toEqual(expected.slice(0, now.length));
}

const box = (page: Page) => page.locator('.word-table-scroll');
const place = (page: Page) => box(page).evaluate((el) => ({ top: el.scrollTop, height: el.scrollHeight, toEnd: el.scrollHeight - el.clientHeight - el.scrollTop }));
const rowInMiddle = (page: Page) => box(page).evaluate((el) => {
  const { left, top, height } = el.getBoundingClientRect();
  return document.elementFromPoint(left + 60, top + height / 2)?.closest('#word-table-body tr')?.querySelector('.lemma-side')?.textContent ?? null;
});
const sortBy = (page: Page, key: string) => page.locator(`.sort-btn[data-sort="${key}"]`).click();
const filterBy = (page: Page, pos: string) => page.locator(`.pos-filter-chip[data-filter="${pos}"]`).click();

test('opening shows the first rows at once, then adds a slice per frame', async ({ page }) => {
  await start(page);
  await openDeck(page);
  await expectFirstRowsOnly(page, labels(words));
  const early = await place(page);

  // One slice at a time: more in one go would freeze the page again.
  for (let before = await rowCount(page); before < WORDS; ) {
    await oneFrame(page);
    const after = await rowCount(page);
    expect(after).toBeGreaterThan(before);
    expect(after - before).toBeLessThanOrEqual(300);
    before = after;
  }
  await expectFinished(page, labels(words));

  // The scrollbar had about its final length from the start.
  const final = await place(page);
  expect(early.height / final.height).toBeGreaterThan(0.8);
  expect(early.height / final.height).toBeLessThan(1.25);
});

test('sorting and filtering while rows are still arriving', async ({ page }) => {
  await start(page);
  await openDeck(page);
  await oneFrame(page);

  await sortBy(page, 'lemma');
  await expectFirstRowsOnly(page, labels(byLemma));
  await oneFrame(page);
  // Twice quickly, with slices of the older orders still due.
  await sortBy(page, 'tokens');
  await sortBy(page, 'lemma');
  await expectFirstRowsOnly(page, labels(byLemma));
  await expectFinished(page, labels(byLemma));

  await page.evaluate(() => { (window as any).letFrames(false); });
  await filterBy(page, 'VERB');
  await oneFrame(page);
  await filterBy(page, 'NOUN');
  await expectFinished(page, labels(byLemma.filter((w) => w.pos === 'NOUN')));
  await filterBy(page, 'all');
  await expectFinished(page, labels(byLemma));
});

test('another deck, leaving, and a lost connection while rows are still arriving', async ({ page }) => {
  await start(page);
  await openDeck(page);
  await oneFrame(page);
  await openDeck(page, 2);
  await expectFinished(page, labels(makeWords('muu', 700)));

  // Away and back.
  await page.evaluate(() => { (window as any).letFrames(false); });
  await openDeck(page);
  await page.goto('/#/history');
  await oneFrame(page);
  await openDeck(page);
  await expectFinished(page, labels(words));

  // The next deck never comes: no rows of the last one, no empty space.
  await page.evaluate(() => { (window as any).letFrames(false); });
  await openDeck(page, 2);
  await page.goto('/#/decks/3');
  await expect(page).toHaveURL(/#\/decks$/);
  await expectFinished(page, []);
});

test('a mark stays on its form when a later row shares its lemma', async ({ page }) => {
  await start(page);
  await openDeck(page);
  const pills = page.locator(`#word-table-body .word-pill-known[data-lemma="${words[4].lemma}"]`);
  await expect(pills).toHaveCount(1);
  await pills.click();
  await expect(pills).toHaveText('Known');
  await expectFinished(page, labels(words));
  await expect(pills).toHaveText(['Known', 'Unknown']);

  // A refused save leaves both rows as they were.
  await page.evaluate(() => { (window as any).letFrames(false); });
  await sortBy(page, 'tokens');
  await sortBy(page, 'tokens');
  await page.route('**/api/lemma-state', (route) => route.fulfill({ status: 500, body: 'no luck' }));
  await page.waitForTimeout(450); // for 0.4 s the page takes a second click on a word for half of a double click
  await pills.first().click();
  await expect(page.locator('.toast.error')).toBeVisible();
  await expectFinished(page, labels(words));
  await expect(pills).toHaveText(['Known', 'Unknown']);
  await expect(pills.last()).toBeEnabled();
});

test('buttons on rows that came late work, and an open example stays open', async ({ page }) => {
  await start(page);
  await openDeck(page);
  const row = (i: number) => page.locator('#word-table-body tr.word-row').nth(i);
  await row(2).locator('.example-toggle').click();
  await expectFinished(page, labels(words));
  await expect(row(2).locator('.example-text')).toHaveText(words[2].example_sentence);
  await expect(row(2).locator('.example-text')).toBeVisible();

  await row(LATE + 1).locator('.example-toggle').click();
  await expect(row(LATE + 1).locator('.example-text')).toHaveText(words[LATE + 1].example_sentence);
  const save = page.waitForRequest('**/api/lemma-state');
  await row(LATE + 1).locator('.word-pill-known').click();
  expect((await save).postDataJSON()).toMatchObject({ lemma: words[LATE + 1].lemma, status: 'known' });
  await expect(row(LATE + 1).locator('.word-pill-known')).toHaveText('Known');
});

test('an ended session discards private rows and pending slices cannot bring them back', async ({ page }) => {
  const session = await start(page);
  await page.route('**/api/parse', (route) => ok(route, { lang: 'FI', total_tokens: 5000, parse_duration_ms: 1, words }));
  await page.goto('/#/inspect');
  await page.locator('#inspect-text').fill('sana');
  await page.getByRole('button', { name: 'Parse text' }).click();
  await page.locator('#results-tab-words').click();
  await expectFirstRowsOnly(page, labels(words));

  // The recount after this mark finds the learner signed out. It may wait until a
  // page that shows counts is opened.
  session.signedIn = false;
  await page.locator('#word-table-body .word-pill-known').first().click();
  await page.evaluate(() => { location.hash = '#/decks'; });
  await expect(page.locator('#word-table-body button.word-pill-known')).toHaveCount(0);
  await expectFinished(page, []);
  await expect(page.locator('#word-table-body .col-actions')).toHaveCount(0);
  await expect(page.locator('#read-text')).toBeEmpty();
  await expect(page.locator('#inspect-text')).toHaveValue('');
  expect(await page.evaluate(() => sessionStorage.getItem('finnestdb:lastParse:v1'))).toBeNull();
});

for (const [need, event] of [
  ['the find bar, which takes the focus from the page', 'blur'],
  ['printing', 'beforeprint'],
  ['copying', 'copy'],
]) {
  test(`every row is there at once for ${need}`, async ({ page }) => {
    await start(page);
    await openDeck(page);
    await expectFirstRowsOnly(page, labels(words));
    if (event === 'copy') await page.keyboard.press('ControlOrMeta+a');
    const { rows, selected } = await page.evaluate((name) => {
      window.dispatchEvent(new Event(name));
      return { rows: document.querySelectorAll('#word-table-body tr').length, selected: String(getSelection()) };
    }, event);
    expect(rows).toBe(WORDS);
    if (event === 'copy') expect(selected).toContain(words[WORDS - 1].gloss);
    await expectFinished(page, labels(words));
  });
}

test('going to the end while rows are still arriving ends on the last row', async ({ page }) => {
  await start(page);
  await openDeck(page);
  await box(page).evaluate((el) => { el.scrollTop = el.scrollHeight; });
  await expectFinished(page, labels(words));
  expect((await place(page)).toEnd).toBeLessThan(2);
  await expect(page.locator('#word-table-body tr').last()).toBeInViewport();
});

test('resting on the empty space brings the rows without waiting for every slice', async ({ page }) => {
  await start(page);
  await openDeck(page);
  await box(page).evaluate((el) => { el.scrollTop = el.scrollHeight * 0.8; });
  expect(await rowInMiddle(page)).toBeNull();
  await oneFrame(page);
  await oneFrame(page);
  expect(await rowInMiddle(page)).not.toBeNull();
  expect(await rowCount(page)).toBe(WORDS);
});

test('sorting far down keeps the place, with rows on the screen', async ({ page }) => {
  await start(page);
  await openDeck(page);
  await expectFinished(page, labels(words));
  await page.evaluate(() => { (window as any).letFrames(false); });
  await box(page).evaluate((el) => { el.scrollTop = el.scrollHeight / 2; });
  const { top } = await place(page);

  await sortBy(page, 'lemma');
  expect((await place(page)).top).toBe(top);
  const middle = await rowInMiddle(page);
  expect(middle).not.toBeNull();
  await expectFinished(page, labels(byLemma));
  expect((await place(page)).top).toBe(top);
  expect(await rowInMiddle(page)).toBe(middle);
});

// Chromium repaints a table that scrolls sideways in full for every slice: the
// pauses on a phone doubled, and a word that long covered its row's buttons.
test('a long word on a phone wraps and does not make the table scroll sideways', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 800 });
  await start(page);
  const long = 'lentokonesuihkuturbiinimoottoriapumekaanikkoaliupseerioppilas';
  await page.route('**/api/decks/4', (route) => ok(route, {
    id: 4, title: 'Deck 4', lang: 'FI', total_tokens: 5000, created_at: '2026-01-01T00:00:00Z',
    words: [{ ...words[0], lemma: long, forms: [long] }, ...words.slice(1, 5)],
  }));
  await openDeck(page, 4);

  expect(await box(page).evaluate((el) => el.scrollWidth - el.clientWidth)).toBe(0);
  const word = (await page.locator('.lemma-side', { hasText: long }).boundingBox())!;
  const count = (await page.locator('#word-table-body .col-count').first().boundingBox())!;
  expect(word.x + word.width).toBeLessThanOrEqual(count.x);
});
