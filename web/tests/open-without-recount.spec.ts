import { expect, test, type Page, type Route } from '@playwright/test';

// Opening the app used to wait for the full /api/me, which recounts the whole
// account (seconds on large ones). The page now opens on /api/me?session=1 and
// fills in the counts when they come. These specs hold either reply back or lose
// it, to check that no page claims "you have none" meanwhile and that nothing the
// learner does before the counts arrive is lost.

const json = (body: unknown) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });

const signedOut = { authenticated: false, user: null, anon_max_chars: 20000 };
const session = {
  authenticated: true,
  user: { id: 1, email: 'alice@example.com', is_admin: false },
  anon_max_chars: 20000,
  languages: { learning: ['FI', 'ET'], active: 'FI', stats: null },
};
const stats = { decks: 1, known_words: 1234 };
const full = {
  ...session,
  dashboard: {
    known_count: 1234, due_count: 9, new_capacity_today: 5, cards_in_review: 7, reviews_today: 3,
    decks: [{ id: 1, title: 'Deck FI', lang: 'FI', known: 4, unique: 10, due: 9 }],
  },
  languages: { ...session.languages, stats: { FI: stats, ET: stats } },
};
const noDecksYet = { ...full, dashboard: { ...full.dashboard, decks: [] } };

interface Held { sessions: Route[]; counts: Route[] }

// Every /api/me request waits until the test answers it.
async function holdMe(page: Page): Promise<Held> {
  const held: Held = { sessions: [], counts: [] };
  await page.route('**/api/me*', (route) => {
    (route.request().url().endsWith('?session=1') ? held.sessions : held.counts).push(route);
  });
  await page.route('**/api/known-words**', (route) => route.fulfill(json({ known_words: [] })));
  await page.route('**/api/parse-sessions**', (route) => route.fulfill(json({ sessions: [] })));
  await page.route('**/api/catalog**', (route) => route.fulfill(json({ entries: [], has_known_words: {} })));
  await page.route('**/api/review/next**', (route) => route.fulfill(json({
    card_id: '1', mode: 'sentence', deck_counts: [['Deck FI', '1']],
    front: { type: 'sentence', text: 'Lause 1.', highlight: 'sana' },
    back: { surface: 'sana1', lemma: 'sana1', pos: 'NOUN', lang: 'FI', meaning: 'word', grammar: '', examples: [] },
  })));
  await page.route('**/api/decks/public', (route) => route.fulfill(json({
    decks: [{ id: 9, title: 'Top 1000', lang: 'FI', unique: 1000, subscribed: false }],
  })));
  return held;
}

async function answer(routes: Route[], body: unknown): Promise<void> {
  await expect.poll(() => routes.length).toBeGreaterThan(0);
  await routes.shift()!.fulfill(json(body));
}

async function lose(routes: Route[]): Promise<void> {
  await expect.poll(() => routes.length).toBeGreaterThan(0);
  await routes.shift()!.abort();
}

async function open(page: Page, hash: string): Promise<Held> {
  const held = await holdMe(page);
  await page.goto(`/${hash}`);
  await answer(held.sessions, session);
  return held;
}

const active = (page: Page, id: string) => expect(page.locator(id)).toHaveClass(/active/);

// Where each page shows the counts, and what it must not say before they come.
const PAGES = [
  { hash: '#/dashboard', page: '#dashboard-page', at: '#dashboard-decks-list', then: 'Deck FI', never: /No decks|No Finnish decks/ },
  { hash: '#/decks', page: '#decks-page', at: '#decks-list', then: 'Deck FI', never: /don't have any decks/ },
  { hash: '#/languages', page: '#languages-page', at: '#languages-list .language-row-sub >> nth=0', then: '1,234 known words', never: /0 decks|0 known/ },
];

for (const p of PAGES) {
  test(`${p.hash} opens before the counts, says they are loading, then shows them`, async ({ page }) => {
    const held = await open(page, p.hash);
    await active(page, p.page);
    await expect(page.locator(p.at)).toHaveText('Loading…');
    await expect(page.locator(p.page)).not.toContainText(p.never, { useInnerText: true });
    await expect(page.locator('#dashboard-cold-start')).toHaveClass(/hidden/);

    await answer(held.counts, full);
    await expect(page.locator(p.at)).toContainText(p.then);
    await expect(page.locator(p.page)).not.toContainText('Loading…', { useInnerText: true });
    expect(held).toEqual({ sessions: [], counts: [] }); // one request of each kind
  });

  test(`${p.hash} says so when the counts are lost, and gets them on the next page`, async ({ page }) => {
    const held = await open(page, p.hash);
    await active(page, p.page); // lost any earlier, the page asks again as it opens
    await lose(held.counts);
    await expect(page.locator(p.at)).toContainText("Couldn't load");
    await expect(page.locator(p.page)).not.toContainText(p.never, { useInnerText: true });
    await active(page, p.page);
    await expect(page.locator('#nav-signout')).toBeVisible();
    expect(held.counts).toHaveLength(0); // no retry loop

    await page.evaluate(() => { location.hash = '#/inspect'; });
    await answer(held.counts, full);
    await page.evaluate((h) => { location.hash = h; }, p.hash);
    await expect(page.locator(p.at)).toContainText(p.then);
  });
}

test('counts lost before the page knows who is signed in are asked for again', async ({ page }) => {
  const held = await holdMe(page);
  await page.goto('/#/languages');
  await lose(held.counts);
  await answer(held.sessions, session);
  await active(page, '#languages-page');
  await answer(held.counts, full);
  await expect(page.locator('#languages-list .language-row-sub').first()).toContainText('1,234 known words');
});

test('a studying language added in another tab since the page opened gets its own buttons', async ({ page }) => {
  const held = await holdMe(page);
  await page.goto('/#/languages');
  await answer(held.sessions, { ...session, languages: { ...session.languages, learning: ['FI'] } });
  const remove = page.locator('#languages-list [data-studying="1"]');
  await expect(remove).toHaveCount(1);
  await expect(remove).toBeDisabled(); // the only language can't be removed
  await answer(held.counts, full);
  await expect(remove).toHaveCount(2);
  await expect(remove.first()).toBeEnabled();
});

test('the vocabulary page shows no false zero while the counts are on their way', async ({ page }) => {
  const held = await open(page, '#/vocab');
  await expect(page.locator('#known-words-empty')).toBeVisible(); // its own list has landed
  await expect(page.locator('#vocab-stat-total')).toHaveText('-');
  await expect(page.locator('#vocab-stat-lang')).toHaveText('-');
  await answer(held.counts, full);
  await expect(page.locator('#vocab-stat-total')).toHaveText('1,234');
  await expect(page.locator('#vocab-stat-lang')).toHaveText('1,234');
});

test('a review starts before the counts, which only add the decks to its filter', async ({ page }) => {
  const held = await open(page, '#/review');
  await expect(page.locator('#review-card-surface')).toHaveText('sana1');
  await page.locator('#review-card-surface').evaluate((el) => { el.dataset.mine = '1'; });
  await answer(held.counts, full);
  await expect(page.locator('#review-deck-filter option')).toHaveText(['All decks', 'Deck FI']);
  await expect(page.locator('#review-card-surface[data-mine]')).toHaveText('sana1');
});

test('a learner without decks is offered the starter texts only once that is certain', async ({ page }) => {
  const held = await open(page, '#/dashboard');
  await expect(page.locator('#dashboard-decks-list')).toHaveText('Loading…');
  await expect(page.locator('#dashboard-cold-start')).toBeHidden();
  await answer(held.counts, noDecksYet);
  await expect(page.locator('#dashboard-cold-start')).toBeVisible();
  await expect(page.locator('#dashboard-decks-list')).toContainText('No decks yet');
});

test('late counts leave typed text, an open menu and the page the learner moved to alone', async ({ page }) => {
  const held = await open(page, '#/dashboard');
  await page.evaluate(() => { location.hash = '#/inspect'; });
  await page.locator('#inspect-text').fill('kissa koira');
  await page.locator('#nav-language-toggle').click();
  const estonian = page.locator('#nav-language-menu [data-lang="ET"]');
  await estonian.focus();

  await answer(held.counts, full);
  await expect(page.locator('#stat-known')).toHaveText('1,234');
  await active(page, '#inspect-page');
  await expect(page.locator('#inspect-text')).toHaveValue('kissa koira');
  await expect(estonian).toBeVisible();
  await expect(estonian).toBeFocused();
});

for (const [hash, button] of [
  ['#/languages', '[data-set-active="ET"]'],
  ['#/decks/official', '[data-subscribe-deck="9"]'],
]) {
  test(`late counts do not take a button on ${hash} from under the learner`, async ({ page }) => {
    const held = await open(page, hash);
    await page.locator(button).focus();
    await answer(held.counts, full);
    await expect(page.locator('#stat-known')).toHaveText('1,234');
    await expect(page.locator(button)).toBeFocused();
  });
}

test('a language chosen before the counts arrive stays chosen', async ({ page }) => {
  await page.route('**/api/me/languages', (route) => route.fulfill(json({ learning: ['FI', 'ET'], active: 'ET', stats: {} })));
  const held = await open(page, '#/languages');
  await page.locator('[data-set-active="ET"]').click();
  await expect(page.locator('[data-set-active="FI"]')).toBeVisible();
  await answer(held.counts, full); // counted before the change: still says FI
  await expect(page.locator('#stat-known')).toHaveText('1,234');
  await expect(page.locator('[data-set-active="FI"]')).toBeVisible();
});

test('signed-out visitors get the sign-in page at once, without waiting for the second reply', async ({ page }) => {
  const held = await holdMe(page);
  await page.goto('/#/decks');
  await answer(held.sessions, signedOut);
  await active(page, '#signin-page');
  await answer(held.counts, signedOut);
  await page.waitForTimeout(200);
  await active(page, '#signin-page');
});

test('a session that ends between the two replies leads to sign-in', async ({ page }) => {
  const held = await open(page, '#/decks');
  await active(page, '#decks-page');
  await answer(held.counts, signedOut);
  await active(page, '#signin-page');
});

test('the full reply opens the page if it comes first, and the late session reply changes nothing', async ({ page }) => {
  const held = await holdMe(page);
  await page.goto('/');
  await answer(held.counts, full);
  await active(page, '#dashboard-page'); // the redirect works before the session reply too
  await expect(page.locator('#stat-known')).toHaveText('1,234');
  await answer(held.sessions, session);
  await page.waitForTimeout(200);
  await expect(page.locator('#stat-known')).toHaveText('1,234');
  await expect(page.locator('#dashboard-decks-list')).toContainText('Deck FI');
});

test('a lost session reply is made good by the full one', async ({ page }) => {
  const held = await holdMe(page);
  await page.goto('/#/decks');
  await lose(held.sessions);
  await answer(held.counts, full);
  await expect(page.locator('#nav-signout')).toBeVisible();
  await active(page, '#dashboard-page');
});

test('an older server that ignores the parameter still opens the page complete', async ({ page }) => {
  const held = await holdMe(page);
  await page.goto('/#/decks');
  await answer(held.sessions, full);
  await expect(page.locator('#decks-list')).toContainText('Deck FI');
  await answer(held.counts, full);
  await page.waitForTimeout(200);
  await expect(page.locator('#decks-list')).toContainText('Deck FI');
});
