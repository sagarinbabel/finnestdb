import { expect, test, type Page, type Route } from '@playwright/test';

// Marking a word and answering a review card used to wait for /api/me, which
// recounts the whole account (seconds on large ones). The recount now runs in
// the background, and only once a page that shows the counts is open. These specs
// check that such a page never keeps an old number. They hold the reply back to
// see what the learner gets meanwhile, and that a late, failed or repeated recount
// does no harm.

const json = (body: unknown) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
const signedOut = { status: 401, contentType: 'text/plain', body: 'Authentication required' };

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

// Opens a page as a click on a link does.
const go = (page: Page, hash: string) => page.evaluate((h) => { location.hash = h; }, hash);

async function openWords(page: Page, me?: Me): Promise<string[]> {
  const marks: string[] = [];
  await page.route('**/api/parse', (route) => route.fulfill(json({
    lang: 'FI', total_tokens: 3, parse_duration_ms: 1,
    words: ['kissa', 'koira', 'talo'].map(lemma => ({ lemma, pos: 'NOUN', forms: [lemma], count: 1, gloss: lemma })),
  })));
  await page.route('**/api/lemma-state', async (route) => {
    if (me && !me.signedIn) return route.fulfill(signedOut);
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

interface Review { answers: string[]; nextCalls: number; nextLang: string | null; failSave: boolean; saveMs: number }

async function openReview(page: Page, me?: Me): Promise<Review> {
  const review: Review = { answers: [], nextCalls: 0, nextLang: null, failSave: false, saveMs: 0 };
  await page.route('**/api/review/next**', async (route) => {
    if (me && !me.signedIn) return route.fulfill(signedOut);
    review.nextLang = new URL(route.request().url()).searchParams.get('lang');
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
  // Scroll to a stable target before pressing. Raw coordinates can miss an
  // off-screen button or move under a late font load.
  await page.locator(selector).dblclick({ delay: 60 });
}

test('a marked word settles at once and asks for no recount', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  me.asked = 0;

  await knownButton(page, 'kissa').click();
  await expect(page.locator('.toast.success')).toContainText('marked known');
  await expect(knownButton(page, 'kissa')).toBeEnabled();
  await page.waitForTimeout(200);
  expect(me.asked).toBe(0);
});

test('the next review card appears at once, is asked for once, and asks for no recount', async ({ page }) => {
  const me = await stubMe(page);
  const review = await openReview(page);
  me.asked = 0;

  await good(page).click();
  await expect(card(page)).toHaveText('sana2');
  await page.waitForTimeout(200);
  expect(review.nextCalls).toBe(2);
  expect(me.asked).toBe(0);
});

for (const [hash, numbers] of [
  ['#/dashboard', '#stat-known'],
  ['#/decks', '#decks-list .deck-list-meta'],
  ['#/vocab', '#vocab-stat-total'],
  ['#/languages', '#languages-list .language-row-sub'],
]) {
  test(`${hash} opened after some marks recounts once and shows the new number`, async ({ page }) => {
    const me = await stubMe(page);
    await page.route('**/api/known-words**', (route) => route.fulfill(json({ known_words: [] })));
    await page.goto(`/${hash}`);
    await expect(page.locator(numbers).first()).toContainText('1');
    await openWords(page);
    me.asked = 0;
    me.known = 100;
    await knownButton(page, 'kissa').click();
    await knownButton(page, 'koira').click();
    await expect(knownButton(page, 'koira')).toHaveClass(/is-active/);

    await page.goBack(); // to the parse form, which shows no counts
    await expect(page.locator('#inspect-page')).toHaveClass(/active/);
    expect(me.asked).toBe(0);
    await page.goBack();
    await expect(page.locator(numbers).first()).toContainText('100');
    expect(me.asked).toBe(1);

    // The numbers are right now, so moving on asks for nothing.
    for (const next of ['#/dashboard', '#/decks', '#/vocab', '#/languages']) await go(page, next);
    await page.waitForTimeout(200);
    expect(me.asked).toBe(1);
  });
}

test('marks made while a recount runs share one more, never two at a time, and end on the right number', async ({ page }) => {
  const me = await stubMe(page);
  const marks = await openWords(page);
  me.hold = true;
  me.asked = 0;

  me.known++;
  await knownButton(page, 'kissa').click();
  await expect(knownButton(page, 'kissa')).toHaveClass(/is-active/);
  await go(page, '#/dashboard');
  await expect.poll(() => me.held.length).toBe(1);

  await go(page, '#/results');
  for (const lemma of ['koira', 'talo']) {
    me.known++;
    await knownButton(page, lemma).click();
    await expect(knownButton(page, lemma)).toHaveClass(/is-active/);
  }
  expect(marks).toEqual(['kissa known', 'koira known', 'talo known']);
  await go(page, '#/dashboard');
  await me.release();
  await expect.poll(() => me.held.length).toBe(1);
  await me.release();
  await expect(page.locator('#stat-known')).toHaveText('4');
  expect(me.asked).toBe(2);
  expect(me.mostAtOnce).toBe(1);
});

test('marks made while a recount runs are not forgotten when it lands first', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  me.hold = true;
  await knownButton(page, 'kissa').click();
  await go(page, '#/dashboard');
  await expect.poll(() => me.held.length).toBe(1);
  await go(page, '#/results');
  me.known = 3;
  await knownButton(page, 'koira').click();
  await expect(knownButton(page, 'koira')).toHaveClass(/is-active/);
  await me.release();
  await page.waitForTimeout(200);

  me.hold = false;
  await go(page, '#/dashboard');
  await expect(page.locator('#stat-known')).toHaveText('3');
});

test('a mark saved after the learner has moved to the dashboard is counted there', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  let save: Route | undefined;
  await page.route('**/api/lemma-state', (route) => { save = route; });
  await knownButton(page, 'kissa').click();
  await expect.poll(() => save).toBeTruthy();
  await go(page, '#/dashboard');
  await expect(page.locator('#stat-known')).toHaveText('1');
  me.known = 2;
  await save!.fulfill(json({ status: 'known' }));
  await expect(page.locator('#stat-known')).toHaveText('2');
});

test('new numbers do not take a button in the deck list from under the learner', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  await knownButton(page, 'kissa').click();
  me.hold = true;
  me.known = 5;
  await go(page, '#/decks');
  const review = page.locator('#decks-list [data-open-review]').first();
  await review.focus();
  await me.release();
  await expect(page.locator('#decks-list .deck-list-meta').first()).toContainText('5/10 known (50%)');
  await expect(review).toBeFocused();
});

test('a late recount does not bring back the language the learner just left', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  me.hold = true;
  me.known = 2;
  await knownButton(page, 'kissa').click();
  await go(page, '#/dashboard');
  await expect.poll(() => me.held.length).toBe(1);

  const estonian = page.locator('#nav-language-menu [data-lang="ET"]');
  await page.locator('#nav-language-toggle').click();
  await estonian.click();
  await expect(estonian).toHaveAttribute('aria-selected', 'true');

  await me.release();
  await expect(page.locator('#stat-known')).toHaveText('2'); // the counts still count
  await expect(estonian).toHaveAttribute('aria-selected', 'true');
});

test('a language chosen in another tab does not change a review, and shows on the next page with counts', async ({ page }) => {
  const me = await stubMe(page);
  const review = await openReview(page);
  me.active = 'ET';
  await good(page).click();
  await expect(card(page)).toHaveText('sana2');
  await page.waitForTimeout(200);
  expect(review.nextLang).toBe('FI');

  await go(page, '#/dashboard');
  await expect(page.locator('#dashboard-decks-list')).toContainText('Deck ET');
  await expect(page.locator('#nav-language-menu [data-lang="ET"]')).toHaveAttribute('aria-selected', 'true');
  await go(page, '#/review');
  await expect.poll(() => review.nextLang).toBe('ET');
});

test('a late recount does not sign a signed-out learner back in', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  me.hold = true;
  await knownButton(page, 'kissa').click();
  await go(page, '#/dashboard');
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
  await go(page, '#/vocab');
  await expect.poll(() => me.held.length).toBe(1);

  // Removing a known word shows the new number without waiting for a recount.
  me.known = 1;
  await page.getByRole('button', { name: 'Remove vesi' }).click();
  await expect(page.locator('.toast.success', { hasText: 'removed' })).toBeVisible();
  await expect(page.locator('#vocab-stat-total')).toHaveText('0');
  // The recount asked for before the removal says 2: it comes too late to count.
  await me.release();
  await expect.poll(() => me.held.length).toBe(1);
  await expect(page.locator('#vocab-stat-total')).toHaveText('0');
  // The one asked for after it does count.
  await me.release();
  await expect(page.locator('#vocab-stat-total')).toHaveText('1');
});

test('a failed recount leaves no old number on the page, and the next page asks again', async ({ page }) => {
  const me = await stubMe(page);
  await openReview(page);
  me.hold = true;
  me.known = 7;
  await good(page).click();
  await go(page, '#/dashboard');
  await expect.poll(() => me.held.length).toBe(1);
  await me.held.shift()!.route.abort();
  await expect(page.locator('#dashboard-decks-list')).toContainText("Couldn't load");
  await expect(page.locator('#stat-known')).toHaveText('-');
  await expect(page.locator('#nav-signout')).toBeVisible();

  me.hold = false;
  await go(page, '#/decks');
  await expect(page.locator('#decks-list .deck-list-meta')).toContainText('7/10 known');
  await go(page, '#/dashboard');
  await expect(page.locator('#stat-known')).toHaveText('7');
});

test('a count older than a mark does not stay when the newer recount fails', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  await page.route('**/api/decks/1', (route) => route.fulfill(json({})));
  await go(page, '#/decks');
  me.hold = true;
  await page.locator('[data-rename-deck="1"]').click();
  await page.locator('#dialog-modal-input').fill('New name');
  await page.locator('#dialog-modal-confirm').click();
  await expect.poll(() => me.held.length).toBe(1); // renaming recounts too

  await go(page, '#/results');
  await knownButton(page, 'kissa').click();
  await expect(knownButton(page, 'kissa')).toHaveClass(/is-active/);
  me.known = 2;
  await go(page, '#/dashboard');
  // The mark's recount waits for the one that is running, which is older than the mark.
  expect(me.held.length).toBe(1);
  await me.release();
  await expect.poll(() => me.held.length).toBe(1);
  await me.held.shift()!.route.abort();
  await expect(page.locator('#stat-known')).toHaveText('-');

  me.hold = false;
  await go(page, '#/decks');
  await expect(page.locator('#stat-known')).toHaveText('2');
});

test('a session that ended between an answer and the next card leads to sign-in', async ({ page }) => {
  const me = await stubMe(page);
  await openReview(page, me);
  me.signedIn = false;
  await good(page).click();
  await expect(page.locator('#signin-page')).toHaveClass(/active/);
});

test('a mark after the session ended says so, and the next page with counts leads to sign-in', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page, me);
  await knownButton(page, 'kissa').click();
  await expect(knownButton(page, 'kissa')).toHaveClass(/is-active/);
  me.signedIn = false;
  await knownButton(page, 'koira').click();
  await expect(page.locator('.toast.error')).toContainText('Authentication required');
  await expect(page.locator('#results-page')).toHaveClass(/active/);
  await go(page, '#/dashboard');
  await expect(page.locator('#signin-page')).toHaveClass(/active/);
});

test('a recount that says the session ended discards the signed-in text and word buttons', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  await knownButton(page, 'kissa').click();
  await expect(knownButton(page, 'kissa')).toHaveClass(/is-active/);
  me.hold = true;
  me.signedIn = false;
  await go(page, '#/dashboard');
  await expect.poll(() => me.held.length).toBe(1);
  await go(page, '#/results');
  await expect(knownButton(page, 'koira')).toBeVisible();
  await me.release();
  // Signed-in source text belongs to the ended login, even in a hidden view.
  await expect(page.locator('#word-table-body .word-pill-known')).toHaveCount(0);
  await expect(page.locator('#word-table-body')).toBeEmpty();
  await expect(page.locator('#read-text')).toBeEmpty();
  await expect(page.locator('#inspect-text')).toHaveValue('');
  expect(await page.evaluate(() => sessionStorage.getItem('finnestdb:lastParse:v1'))).toBeNull();
});

test('a recount that says the session ended discards the open reading popover and its word', async ({ page }) => {
  const me = await stubMe(page);
  await openWords(page);
  await knownButton(page, 'kissa').click();
  await expect(knownButton(page, 'kissa')).toHaveClass(/is-active/);
  me.hold = true;
  me.signedIn = false;
  await go(page, '#/dashboard');
  await expect.poll(() => me.held.length).toBe(1);
  await go(page, '#/results');
  await page.locator('#results-tab-read').click();
  await page.locator('.read-token', { hasText: 'kissa' }).click();
  const popover = page.locator('#read-popover');
  await expect(popover.locator('[data-read-action="known"]')).toBeVisible();
  await me.release();
  await expect(popover.locator('[data-read-action]')).toHaveCount(0);
  await expect(popover).toBeHidden();
  await expect(page.locator('#read-popover-body')).toBeEmpty();
  await expect(page.locator('#read-text')).toBeEmpty();
});

test('a recount that lands in the review leaves the card, the deck filter and the focus alone', async ({ page }) => {
  const me = await stubMe(page);
  const review = await openReview(page);
  me.hold = true;
  me.known = 2;
  await good(page).click();
  await expect(card(page)).toHaveText('sana2');
  await go(page, '#/dashboard');
  await expect.poll(() => me.held.length).toBe(1);
  await go(page, '#/review');
  await expect(card(page)).toHaveText('sana3');
  const filter = page.locator('#review-deck-filter');
  await filter.focus();
  // Rebuilding the options would close the list under the learner's finger.
  await filter.locator('option').last().evaluate((el) => { el.id = 'same-option'; });

  await me.release();
  await expect(page.locator('#stat-known')).toHaveText('2');
  await expect(page.locator('#same-option')).toHaveCount(1);
  await expect(filter).toBeFocused();
  await expect(card(page)).toHaveText('sana3');
  expect(review.nextCalls).toBe(3);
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
  // A font swap between pointer down and up can move the button out
  // from under both presses. Exercise the real double click on system fonts.
  await page.route('https://fonts.googleapis.com/**', route => route.abort());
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
