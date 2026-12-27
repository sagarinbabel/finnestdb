import { expect, test, type Page, type Route } from '@playwright/test';

// Marking a word and answering a review card used to wait for /api/me, which
// recounts the whole account (seconds on large ones). The recount now runs in
// the background. These specs hold its reply back to check what the learner sees
// meanwhile, and that a late, failed or repeated recount does no harm.

const json = (body: unknown) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });

type Me = ReturnType<typeof meStub>;

function meStub() {
  return {
    known: 1,
    active: 'FI',
    signedIn: true,
    asked: 0,       // recounts requested so far
    hold: false,    // keep replies waiting instead of answering at once
    held: [] as Array<{ route: Route; body: unknown }>,
    mostAtOnce: 0,
    // Counts are taken when the request arrives, as on the server.
    body(): unknown {
      if (!this.signedIn) return { authenticated: false, user: null, anon_max_chars: 20000 };
      const stats = { decks: 1, known_words: this.known };
      return {
        authenticated: true,
        user: { id: 1, email: 'alice@example.com', is_admin: false },
        dashboard: {
          known_count: this.known, due_count: 9, new_capacity_today: 5,
          decks: ['FI', 'ET'].map((lang, i) => ({ id: i + 1, title: `Deck ${lang}`, lang, known: this.known, unique: 10, due: 9 })),
        },
        languages: { learning: ['FI', 'ET'], active: this.active, stats: { FI: stats, ET: stats } },
      };
    },
    async release(index = 0): Promise<void> {
      const [{ route, body }] = this.held.splice(index, 1);
      await route.fulfill(json(body));
    },
  };
}

async function stubMe(page: Page): Promise<Me> {
  const me = meStub();
  await page.route('**/api/me*', async (route) => {
    me.asked++;
    if (!me.hold) return route.fulfill(json(me.body()));
    me.held.push({ route, body: me.body() });
    me.mostAtOnce = Math.max(me.mostAtOnce, me.held.length);
  });
  await page.route('**/api/me/languages', async (route) => {
    const { active } = route.request().postDataJSON();
    await route.fulfill(json({ learning: ['FI', 'ET'], active, stats: {} }));
  });
  await page.route('**/api/auth/logout', (route) => route.fulfill(json({})));
  return me;
}

async function openWords(page: Page): Promise<string[]> {
  const marks: string[] = [];
  await page.route('**/api/parse', (route) => route.fulfill(json({
    lang: 'FI', total_tokens: 3, parse_duration_ms: 1,
    words: ['kissa', 'koira', 'talo'].map(lemma => ({ lemma, pos: 'NOUN', forms: [lemma], count: 1, gloss: lemma })),
  })));
  await page.route('**/api/lemma-state', async (route) => {
    const { lemma, status } = route.request().postDataJSON();
    marks.push(`${lemma} ${status}`);
    await route.fulfill(json({ status }));
  });
  await page.goto('/#/inspect');
  await page.locator('#inspect-text').fill('kissa koira talo');
  await page.getByRole('button', { name: 'Parse text' }).click();
  await page.locator('#results-tab-words').click();
  return marks;
}

const knownButton = (page: Page, lemma: string) =>
  page.locator('#word-table-body tr', { hasText: lemma }).locator('.word-pill-known');

interface Review { answers: string[]; nextCalls: number; failSave: boolean; saveMs: number }

async function openReview(page: Page): Promise<Review> {
  const review: Review = { answers: [], nextCalls: 0, failSave: false, saveMs: 0 };
  await page.route('**/api/review/next**', async (route) => {
    const n = ++review.nextCalls;
    await route.fulfill(json({
      card_id: String(n), mode: 'sentence', deck_counts: [['Deck FI', '1']],
      front: { type: 'sentence', text: `Lause ${n}.`, highlight: 'sana' },
      back: { surface: `sana${n}`, lemma: `sana${n}`, pos: 'NOUN', lang: 'FI', meaning: 'word', grammar: '', examples: [] },
    }));
  });
  const save = async (route: Route) => {
    if (review.failSave) return route.abort();
    const { card_id, rating } = route.request().postDataJSON();
    review.answers.push(`${card_id} ${rating ?? 'mutate'}`);
    if (review.saveMs) await page.waitForTimeout(review.saveMs);
    await route.fulfill(json({}));
  };
  await page.route('**/api/review/answer', save);
  await page.route('**/api/card/*', save);
  await page.goto('/#/review');
  await expect(card(page)).toHaveText('sana1');
  return review;
}

const card = (page: Page) => page.locator('#review-card-surface');
const good = (page: Page) => page.locator('[data-review-answer="good"]');

// A person's double click: two presses about 120 ms apart at the same spot.
async function doubleClick(page: Page, selector: string): Promise<void> {
  const box = await page.locator(selector).boundingBox();
  if (!box) throw new Error(`${selector} is not visible`);
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await page.mouse.down();
  await page.mouse.up();
  await page.waitForTimeout(120);
  await page.mouse.down({ clickCount: 2 });
  await page.mouse.up({ clickCount: 2 });
}

test('a marked word settles while the recount is still running', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  me.hold = true;

  await knownButton(page, 'kissa').click();
  await expect(page.locator('.toast.success')).toContainText('marked known');
  await expect(knownButton(page, 'kissa')).toBeEnabled();
  expect(me.held).toHaveLength(1);
});

test('the next review card appears while the recount is still running, and is asked for once', async ({ page }) => {
  const me = await stubMe(page);
  const review = await openReview(page);
  me.hold = true;

  await good(page).click();
  await expect(card(page)).toHaveText('sana2');
  await expect.poll(() => me.held.length).toBe(1);
  await me.release();
  await page.waitForTimeout(200);
  expect(review.nextCalls).toBe(2);
});

test('fast clicks share one more recount, never two at a time, and end on the right number', async ({ page }) => {
  const me = await stubMe(page);
  const marks = await openWords(page);
  me.hold = true;
  me.asked = 0;

  for (const lemma of ['kissa', 'koira', 'talo']) {
    me.known++;
    await knownButton(page, lemma).click();
    await expect(knownButton(page, lemma)).toHaveClass(/is-active/);
  }
  expect(marks).toEqual(['kissa known', 'koira known', 'talo known']);

  await expect.poll(() => me.held.length).toBe(1);
  await me.release();
  await expect.poll(() => me.held.length).toBe(1);
  await me.release();
  await expect(page.locator('#stat-known')).toHaveText('4');
  expect(me.asked).toBe(2);
  expect(me.mostAtOnce).toBe(1);
});

test('numbers on an open page change when the recount arrives', async ({ page }) => {
  const me = await stubMe(page);
  await page.route('**/api/known-words**', (route) => route.fulfill(json({ known_words: [] })));
  const marks = await openWords(page);
  me.hold = true;
  const places = [
    ['kissa', '#/decks', '#decks-list .deck-list-meta'],
    ['koira', '#/vocab', '#vocab-stat-total'],
    ['talo', '#/languages', '#languages-list .language-row-sub'],
  ];
  for (const [i, [lemma, hash, numbers]] of places.entries()) {
    await page.evaluate(() => { location.hash = '#/results'; });
    me.known = 100 + i;
    await knownButton(page, lemma).click();
    await expect.poll(() => me.held.length).toBe(1);
    await page.evaluate((h) => { location.hash = h; }, hash);
    await expect(page.locator(numbers).first()).not.toContainText(String(me.known));
    await me.release();
    await expect(page.locator(numbers).first()).toContainText(String(me.known));
  }
  expect(marks).toHaveLength(3);
});

test('a late recount does not bring back the language the learner just left', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  me.hold = true;
  me.known = 2;
  await knownButton(page, 'kissa').click();
  await expect.poll(() => me.held.length).toBe(1);

  const estonian = page.locator('#nav-language-menu [data-lang="ET"]');
  await page.locator('#nav-language-toggle').click();
  await estonian.click();
  await expect(estonian).toHaveAttribute('aria-selected', 'true');

  await me.release();
  await expect(page.locator('#stat-known')).toHaveText('2'); // the counts still count
  await expect(estonian).toHaveAttribute('aria-selected', 'true');
});

test('a late recount does not sign a signed-out learner back in', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  me.hold = true;
  await knownButton(page, 'kissa').click();
  await expect.poll(() => me.held.length).toBe(1);

  await page.locator('#nav-signout').click();
  await expect(page.locator('#landing-page')).toHaveClass(/active/);
  await me.release();
  await page.waitForTimeout(200);
  await expect(page.locator('#nav-signout')).toBeHidden();
  await expect(page.locator('.nav-signin').first()).toBeVisible();
});

test('a late recount does not replace newer numbers', async ({ page }) => {
  const me = await stubMe(page);
  await page.route('**/api/known-words**', (route) => route.fulfill(json(
    { known_words: [{ lemma: 'vesi', pos: 'NOUN', lang: 'FI' }] })));
  await openWords(page);
  me.hold = true;
  me.known = 2;
  await knownButton(page, 'kissa').click();
  await expect.poll(() => me.held.length).toBe(1);

  // Removing a known word still waits for its own, newer recount.
  await page.evaluate(() => { location.hash = '#/vocab'; });
  me.known = 1;
  await page.getByRole('button', { name: 'Remove vesi' }).click();
  await expect.poll(() => me.held.length).toBe(2);
  await me.release(1);
  await expect(page.locator('.toast.success', { hasText: 'removed' })).toBeVisible();
  await me.release(0);
  await page.waitForTimeout(200);
  await expect(page.locator('#vocab-stat-total')).toHaveText('1');
});

test('a failed recount keeps the learner in the review, and the next answer recounts again', async ({ page }) => {
  const me = await stubMe(page);
  await openReview(page);
  me.hold = true;
  await good(page).click();
  await expect.poll(() => me.held.length).toBe(1);
  await me.held.shift()!.route.abort();

  await expect(card(page)).toHaveText('sana2');
  await page.waitForTimeout(500);
  await expect(page.locator('#review-page')).toHaveClass(/active/);
  await expect(page.locator('#nav-signout')).toBeVisible();
  await expect(page.locator('#stat-known')).toHaveText('1');

  me.hold = false;
  me.known = 7;
  await good(page).click();
  await expect(page.locator('#stat-known')).toHaveText('7');
});

test('a recount that says the session ended still leads to sign-in', async ({ page }) => {
  const me = await stubMe(page);
  await openReview(page);
  me.signedIn = false;
  await good(page).click();
  await expect(page.locator('#signin-page')).toHaveClass(/active/);
});

test('a recount that says the session ended takes the word buttons away', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  me.signedIn = false;
  await knownButton(page, 'kissa').click();
  // Results stay readable signed out, but a mark could no longer be saved.
  await expect(page.locator('#word-table-body .word-pill-known')).toHaveCount(0);
  await expect(page.locator('#word-table-body tr', { hasText: 'koira' })).toBeVisible();
});

test('a recount that says the session ended takes the buttons out of the open reading popover', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  await page.locator('#results-tab-read').click();
  await page.locator('.read-token', { hasText: 'kissa' }).click();
  const popover = page.locator('#read-popover');
  me.hold = true;
  me.signedIn = false;
  await popover.locator('[data-read-action="known"]').click();
  await expect(popover.locator('[data-read-action="known"]')).toHaveText('Known');
  await expect.poll(() => me.held.length).toBe(1);
  await me.release();
  await expect(popover.locator('[data-read-action]')).toHaveCount(0);
  await expect(popover).toContainText('Create an account');
});

test('the recount leaves the card, the deck filter and the focus alone', async ({ page }) => {
  const me = await stubMe(page);
  const review = await openReview(page);
  me.hold = true;
  me.known = 2;
  await good(page).click();
  await expect(card(page)).toHaveText('sana2');
  const filter = page.locator('#review-deck-filter');
  await filter.focus();
  // Rebuilding the options would close the list under the learner's finger.
  await filter.locator('option').last().evaluate((el) => { el.id = 'same-option'; });

  await expect.poll(() => me.held.length).toBe(1);
  await me.release();
  await expect(page.locator('#stat-known')).toHaveText('2');
  await expect(page.locator('#same-option')).toHaveCount(1);
  await expect(filter).toBeFocused();
  await expect(card(page)).toHaveText('sana2');
  expect(review.nextCalls).toBe(2);
});

test('a late card in the old language does not replace the one in the language switched to', async ({ page }) => {
  const me = await stubMe(page);
  await openReview(page);
  let slowReply: Route | undefined;
  const reply = (lang: string) => json({
    card_id: '99', mode: 'sentence', deck_counts: [[`Deck ${lang}`, '1']],
    front: { type: 'sentence', text: `Lause ${lang}.`, highlight: 'sana' },
    back: { surface: `sana${lang}`, lemma: `sana${lang}`, pos: 'NOUN', lang, meaning: 'word', grammar: '', examples: [] },
  });
  await page.route('**/api/review/next**', async (route) => {
    const lang = new URL(route.request().url()).searchParams.get('lang')!;
    if (lang === 'FI') { slowReply = route; return; }
    await route.fulfill(reply(lang));
  });

  await good(page).click();
  await expect.poll(() => slowReply !== undefined).toBe(true);
  me.active = 'ET';
  await page.locator('#nav-language-toggle').click();
  await page.locator('#nav-language-menu [data-lang="ET"]').click();
  await expect(card(page)).toHaveText('sanaET');

  await slowReply!.fulfill(reply('FI'));
  await page.waitForTimeout(200);
  await expect(card(page)).toHaveText('sanaET');
});

test('a double click answers one card, once', async ({ page }) => {
  await stubMe(page);
  const review = await openReview(page);

  await doubleClick(page, '[data-review-answer="good"]');
  await expect(card(page)).toHaveText('sana2');
  await page.waitForTimeout(500);
  expect(review.answers).toEqual(['1 good']);

  await doubleClick(page, '#review-mark-known');
  await expect(card(page)).toHaveText('sana3');
  await page.waitForTimeout(500);
  expect(review.answers).toEqual(['1 good', '2 mutate']);

  // Slow connection: the second press comes while the answer is being saved.
  review.saveMs = 400;
  await doubleClick(page, '[data-review-answer="good"]');
  await expect(card(page)).toHaveText('sana4');
  await page.waitForTimeout(500);
  expect(review.answers).toEqual(['1 good', '2 mutate', '3 good']);

  // The pause is short: the next card can be answered as usual.
  await good(page).click();
  await expect(card(page)).toHaveText('sana5');
  expect(review.answers).toEqual(['1 good', '2 mutate', '3 good', '4 good']);
});

test('an answer that could not be saved can be given again at once', async ({ page }) => {
  await stubMe(page);
  const review = await openReview(page);
  review.failSave = true;
  await good(page).click();
  await expect(page.locator('.toast.error')).toBeVisible();
  await expect(card(page)).toHaveText('sana1');

  review.failSave = false;
  await good(page).click();
  await expect(card(page)).toHaveText('sana2');
  expect(review.answers).toEqual(['1 good']);
});

test('a double click on a word marks it and does not undo it', async ({ page }) => {
  await stubMe(page);
  const marks = await openWords(page);

  await doubleClick(page, '#word-table-body tr:first-child .word-pill-known');
  await page.waitForTimeout(500);
  expect(marks).toEqual(['kissa known']);

  // A separate click later still takes the mark back.
  await knownButton(page, 'kissa').click();
  await expect.poll(() => marks).toEqual(['kissa known', 'kissa ']);
});

test('the next card starts at the top of the page on a phone', async ({ page }) => {
  await page.setViewportSize({ width: 320, height: 400 });
  await stubMe(page);
  await openReview(page);
  await good(page).scrollIntoViewIfNeeded();
  expect(await page.evaluate(() => window.scrollY)).toBeGreaterThan(0);
  await good(page).click();
  await expect(card(page)).toHaveText('sana2');
  await expect.poll(() => page.evaluate(() => window.scrollY)).toBe(0);
});
