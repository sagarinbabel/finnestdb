import { expect, test, type Page, type Route } from '@playwright/test';

// Signing in used to wait for the full /api/me, which recounts the whole account
// (seconds on large ones), before it showed any page. Like opening the app (see
// open-without-recount.spec.ts), it now goes on with /api/me?session=1 and fills in
// the counts when they come. These specs hold either reply back or lose it.

const json = (body: unknown) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });

const signedOut = { authenticated: false, user: null, anon_max_chars: 20000 };
const learner = (id: number, email: string) => ({
  authenticated: true,
  user: { id, email, is_admin: false },
  anon_max_chars: 20000,
  languages: { learning: ['FI'], active: 'FI', stats: null },
});
const counted = (who: ReturnType<typeof learner>, known: number, decks: string[]) => ({
  ...who,
  dashboard: {
    known_count: known, due_count: 9, new_capacity_today: 5, cards_in_review: 7, reviews_today: 3,
    decks: decks.map((title, i) => ({ id: i + 1, title, lang: 'FI', known: 4, unique: 10, due: 9 })),
  },
  languages: { ...who.languages, stats: { FI: { decks: decks.length, known_words: known } } },
});
const alice = learner(1, 'alice@example.com');
const aliceFull = counted(alice, 1234, ['Deck of Alice']);
const bob = learner(2, 'bob@example.com');
const bobFull = counted(bob, 56, ['Deck of Bob']);

interface Held { sessions: Route[]; counts: Route[]; marks: Route[] }

// Every /api/me and /api/lemma-states request waits until the test answers it.
async function hold(page: Page): Promise<Held> {
  const held: Held = { sessions: [], counts: [], marks: [] };
  await page.route(/fonts\.(googleapis|gstatic)\.com/, (route) => route.abort());
  await page.route('**/api/me*', (route) => {
    (route.request().url().endsWith('?session=1') ? held.sessions : held.counts).push(route);
  });
  await page.route('**/api/lemma-states', (route) => { held.marks.push(route); });
  await page.route('**/api/auth/*', (route) => route.fulfill(json({ authenticated: true, user: alice.user })));
  await page.route('**/api/known-words**', (route) => route.fulfill(json({ known_words: [] })));
  await page.route('**/api/catalog**', (route) => route.fulfill(json({ entries: [], has_known_words: {} })));
  await page.route('**/api/parse', (route) => route.fulfill(json({
    lang: 'FI', parse_id: null, total_tokens: 6, parse_duration_ms: 8,
    words: [
      { lemma: 'pankki', pos: 'NOUN', forms: ['pankkiin'], count: 3, gloss: 'bank' },
      { lemma: 'kissa', pos: 'NOUN', forms: ['Kissa'], count: 3, gloss: 'cat' },
    ],
  })));
  return held;
}

async function answer(routes: Route[], body: unknown): Promise<void> {
  await expect.poll(() => routes.length).toBeGreaterThan(0);
  await routes.shift()!.fulfill(json(body));
}

// Resolves once the page has dealt with the lost reply.
async function lose(page: Page, routes: Route[]): Promise<void> {
  await expect.poll(() => routes.length).toBeGreaterThan(0);
  const failed = page.waitForEvent('requestfailed');
  await routes.shift()!.abort();
  await failed;
  await page.evaluate(() => new Promise((done) => { setTimeout(done); }));
}

const active = (page: Page, id: string) => expect(page.locator(id)).toHaveClass(/active/);

async function submit(page: Page, mode: 'login' | 'register' = 'login'): Promise<void> {
  await page.evaluate(() => { location.hash = '#/signin'; });
  await active(page, '#signin-page');
  if (mode === 'register') await page.locator('#signin-tab-register').click();
  await page.locator('#signin-email').fill('someone@example.com');
  await page.locator('#signin-password').fill('password123');
  await page.locator('#signin-submit').click();
}

// Opens the app signed out; its own recount is answered too.
async function visit(page: Page): Promise<Held> {
  const held = await hold(page);
  await page.goto('/');
  await answer(held.counts, signedOut);
  await answer(held.sessions, signedOut);
  await active(page, '#landing-page');
  return held;
}

// A visitor who has a text open.
async function visitWithText(page: Page): Promise<Held> {
  const held = await visit(page);
  await page.locator('#landing-text').fill('Menin pankkiin eilen ja ostin hyvää leipää. Kissa nukkui pöydällä.');
  await page.locator('#landing-submit').click();
  await active(page, '#results-page');
  return held;
}

const kissaKnown = { states: [{ lemma: 'kissa', pos: 'NOUN', status: 'known' }] };

test('signing in opens the dashboard before the counts, which then fill in', async ({ page }) => {
  const held = await visit(page);
  await submit(page);
  await answer(held.sessions, alice);
  await active(page, '#dashboard-page');
  await expect(page.locator('#nav-signout')).toBeVisible();
  await expect(page.locator('#dashboard-decks-list')).toHaveText('Loading…');
  await expect(page.locator('#stat-known')).toHaveText('-');

  await answer(held.counts, aliceFull);
  await expect(page.locator('#stat-known')).toHaveText('1,234');
  await expect(page.locator('#dashboard-decks-list')).toContainText('Deck of Alice');
  expect(held).toEqual({ sessions: [], counts: [], marks: [] }); // one request of each kind
});

test('a new account is offered the starter texts only once it is certain it has no decks', async ({ page }) => {
  const held = await visit(page);
  await submit(page, 'register');
  await answer(held.sessions, alice);
  await active(page, '#dashboard-page');
  await expect(page.locator('#dashboard-decks-list')).toHaveText('Loading…');
  await expect(page.locator('#dashboard-cold-start')).toBeHidden();

  await answer(held.counts, counted(alice, 0, []));
  await expect(page.locator('#dashboard-cold-start')).toBeVisible();
  await expect(page.locator('#dashboard-decks-list')).toContainText('No decks yet');
});

test('an open text comes back with the learner\'s marks before the counts are in', async ({ page }) => {
  const held = await visitWithText(page);
  await submit(page);
  await answer(held.sessions, alice);
  await answer(held.marks, kissaKnown);
  await active(page, '#results-page');
  await expect(page.locator('#coverage-reveal')).toContainText('You already know');
  expect(held.counts).toHaveLength(1); // still held back
});

test('counts that come while an open text is being brought back do not show the dashboard first', async ({ page }) => {
  const held = await visitWithText(page);
  await submit(page);
  await page.evaluate(() => {
    const seen: string[] = (window as any).seen = [];
    addEventListener('hashchange', () => seen.push(location.hash));
  });
  await answer(held.sessions, alice);
  await expect.poll(() => held.marks.length).toBe(1);
  await answer(held.counts, aliceFull);
  await expect(page.locator('#stat-known')).toHaveText('1,234');
  await answer(held.marks, kissaKnown);
  await active(page, '#results-page');
  await expect(page.locator('#coverage-reveal')).toContainText('You already know');
  expect(await page.evaluate(() => (window as any).seen)).toEqual(['#/results']);
});

test('when the session reply is lost, an open text waits for the full one to say who it is', async ({ page }) => {
  const held = await visitWithText(page);
  await submit(page);
  await lose(page, held.sessions);
  expect(held.marks).toHaveLength(0);
  await answer(held.counts, aliceFull);
  await answer(held.marks, kissaKnown);
  await active(page, '#results-page');
  await expect(page.locator('#coverage-reveal')).toContainText('You already know');
});

test('when both replies are lost, the sign-in form can be used again', async ({ page }) => {
  const held = await visit(page);
  await submit(page);
  await lose(page, held.sessions);
  await lose(page, held.counts);
  await active(page, '#signin-page');
  await expect(page.locator('#signin-submit')).toBeEnabled();

  await page.locator('#signin-submit').click();
  await answer(held.sessions, alice);
  await active(page, '#dashboard-page');
});

test('counts lost after signing in are asked for on the next page, and may find the session ended', async ({ page }) => {
  const held = await visit(page);
  await submit(page);
  await answer(held.sessions, alice);
  await active(page, '#dashboard-page');
  await lose(page, held.counts);
  await expect(page.locator('#dashboard-decks-list')).toContainText("Couldn't load");

  await page.evaluate(() => { location.hash = '#/decks'; });
  await active(page, '#decks-page');
  await answer(held.counts, signedOut);
  await active(page, '#signin-page');
});

// The recount the app started when it opened, signed out, can outlast the sign-in.
for (const early of [true, false]) {
  test(`a signed-out recount that ends ${early ? 'before' : 'after'} the session reply does not cost the counts`, async ({ page }) => {
    const held = await hold(page);
    await page.goto('/');
    await answer(held.sessions, signedOut);
    await active(page, '#landing-page');
    await expect.poll(() => held.counts.length).toBe(1);
    await submit(page);
    await expect.poll(() => held.sessions.length).toBe(1);

    if (early) await answer(held.counts, signedOut);
    await answer(held.sessions, alice);
    await active(page, '#dashboard-page');
    if (!early) await answer(held.counts, signedOut);

    await answer(held.counts, aliceFull);
    await expect(page.locator('#stat-known')).toHaveText('1,234');
    await active(page, '#dashboard-page');
    await expect(page.locator('#nav-signout')).toBeVisible();
  });
}

for (const early of [true, false]) {
  test(`with the session reply lost, a signed-out recount that ends ${early ? 'before' : 'after'} it does not leave the learner signed out`, async ({ page }) => {
    const held = await hold(page);
    await page.goto('/');
    await answer(held.sessions, signedOut);
    await active(page, '#landing-page');
    await expect.poll(() => held.counts.length).toBe(1);
    await submit(page);
    await expect.poll(() => held.sessions.length).toBe(1);

    if (early) await answer(held.counts, signedOut);
    await lose(page, held.sessions);
    await expect.poll(() => held.counts.length).toBe(early ? 1 : 2);
    await answer(early ? held.counts : held.counts.splice(1), aliceFull);
    await active(page, '#dashboard-page');
    await expect(page.locator('#nav-signout')).toBeVisible();
    if (!early) await answer(held.counts, signedOut);
    await expect(page.locator('#stat-known')).toHaveText('1,234');
    await active(page, '#dashboard-page');
  });
}

for (const early of [true, false]) {
  test(`counts of the previous learner that come ${early ? 'before' : 'after'} the next one's session reply are not shown`, async ({ page }) => {
    const held = await hold(page);
    await page.goto('/');
    await answer(held.sessions, alice);
    await active(page, '#dashboard-page');
    await page.evaluate(() => {
      const text: string[] = (window as any).text = [];
      const shown = document.getElementById('dashboard-page')!;
      new MutationObserver(() => text.push(shown.textContent || '')).observe(shown, { childList: true, characterData: true, subtree: true });
    });
    await expect.poll(() => held.counts.length).toBe(1);
    await page.locator('#nav-signout').click();
    await active(page, '#landing-page');
    await submit(page);
    await expect.poll(() => held.sessions.length).toBe(1);

    if (early) await answer(held.counts, aliceFull);
    await answer(held.sessions, bob);
    await active(page, '#dashboard-page');
    if (!early) await answer(held.counts, aliceFull);

    await answer(held.counts, bobFull);
    await expect(page.locator('#stat-known')).toHaveText('56');
    await expect(page.locator('#dashboard-decks-list')).toContainText('Deck of Bob');
    expect(await page.evaluate(() => (window as any).text.join(' '))).not.toMatch(/Deck of Alice|1,234/);
  });
}

test('a wrong password says so and asks for nothing else', async ({ page }) => {
  const held = await visit(page);
  await page.route('**/api/auth/login', (route) => route.fulfill({ status: 401, body: 'Invalid email or password' }));
  await submit(page);
  await expect(page.locator('#signin-error')).toHaveText('Invalid email or password');
  await active(page, '#signin-page');
  await expect(page.locator('#signin-submit')).toBeEnabled();
  expect(held).toEqual({ sessions: [], counts: [], marks: [] });
});
