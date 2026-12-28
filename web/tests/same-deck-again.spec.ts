import { expect, test, type Page, type Route } from '@playwright/test';

// The page keeps the deck opened last and asks the server only whether it has
// changed. These tests guard what that must not cost: an old deck shown as the
// current one, another deck's words, or a deck outliving the learner's session.
//
// API calls are mocked; the mock answers 304 only to the tag of the current deck.

const alice = { id: 1, email: 'alice@example.com' };
const bob = { id: 2, email: 'bob@example.com' };

class Server {
  user: { id: number; email: string } | null = alice;
  owner = alice.id;
  words: Record<number, string[]> = { 7: ['kissa', 'koira'], 8: ['hevonen'] };
  fail: number | 'no network' | null = null;
  hold: Promise<void> | null = null;
  asked: Array<{ deck: number; tag: string | null }> = [];
  replies: number[] = [];

  tag(deck: number): string { return `W/"${deck}-${this.words[deck].join('-')}"`; }

  async start(page: Page): Promise<void> {
    await page.route('**/api/me*', route => json(route, {
      authenticated: !!this.user, user: this.user && { ...this.user, is_admin: false },
      dashboard: this.user && { known_count: 0, due_count: 0, new_capacity_today: 0, decks: [] },
    }));
    await page.route('**/api/auth/logout', route => { this.user = null; return json(route, {}); });
    await page.route('**/api/auth/login', route => {
      this.user = route.request().postDataJSON().email === bob.email ? bob : alice;
      return json(route, { authenticated: true, user: this.user });
    });
    await page.route(/\/api\/decks\/\d+$/, async route => {
      const deck = Number(route.request().url().match(/\d+$/)![0]);
      const tag = await route.request().headerValue('if-none-match');
      this.asked.push({ deck, tag });
      const { fail, user } = this;
      if (this.hold) await this.hold;
      const reply = (status: number, body = '') => {
        this.replies.push(status);
        return route.fulfill({ status, body, headers: { ETag: this.tag(deck), 'Content-Type': 'application/json' } });
      };
      if (fail === 'no network') return route.abort();
      if (fail) return reply(fail, 'Database error');
      if (user?.id !== this.owner) return reply(404, 'Deck not found');
      if (tag === this.tag(deck)) return reply(304);
      return reply(200, JSON.stringify({
        id: deck, title: `Deck ${deck}`, lang: 'FI', parser: 'custom', created_at: '2026-06-03T12:00:00Z',
        total_tokens: 2, is_owner: true, is_public: false, subscribed: false,
        words: this.words[deck].map(lemma => ({ lemma, pos: 'NOUN', count: 1, definition: 'animal', forms: [lemma] })),
      }));
    });
    await page.route('**/api/decks/*/comprehension', route => route.fulfill({ status: 404, body: '' }));
  }
}

function json(route: Route, body: unknown): Promise<void> {
  return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
}

const go = (page: Page, route: string) => page.evaluate(r => { location.hash = `#${r}`; }, route);

async function shows(page: Page, words: string[]): Promise<void> {
  await expect(page.locator('#word-table-body tr')).toHaveCount(words.length);
  for (const word of words) await expect(page.locator('#word-table-body')).toContainText(word);
}

async function leave(page: Page): Promise<void> {
  await go(page, '/languages');
  await expect(page.locator('#languages-page')).toHaveClass(/active/);
}

async function openDeck(page: Page): Promise<Server> {
  const server = new Server();
  await server.start(page);
  await page.goto('/#/decks/7');
  await shows(page, ['kissa', 'koira']);
  await leave(page);
  return server;
}

async function signOut(page: Page): Promise<void> {
  await page.locator('#nav-signout').click();
  await expect(page.locator('#landing-page')).toHaveClass(/active/);
}

async function signIn(page: Page, email: string): Promise<void> {
  await go(page, '/signin');
  await page.locator('#signin-email').fill(email);
  await page.locator('#signin-password').fill('test-only-pass');
  await page.locator('#signin-submit').click();
  await expect(page.locator('#nav-user-email')).toHaveText(email);
  await expect(page.locator('#dashboard-page')).toHaveClass(/active/);
}

test('an unchanged deck is shown again without being sent again', async ({ page }) => {
  const server = await openDeck(page);
  for (let i = 0; i < 2; i++) {
    await go(page, '/decks/7');
    await shows(page, ['kissa', 'koira']);
    await expect(page.locator('#results-title')).toContainText('Deck 7');
    await leave(page);
  }
  expect(server.asked[0].tag).toBeNull();
  expect(server.replies).toEqual([200, 304, 304]);
});

test('a changed deck is shown as it is now, and so is the change after that', async ({ page }) => {
  const server = await openDeck(page);
  for (const words of [['kissa', 'lintu', 'karhu'], ['karhu']]) {
    server.words[7] = words;
    await go(page, '/decks/7');
    await shows(page, words);
    await leave(page);
  }
  await go(page, '/decks/7');
  await shows(page, ['karhu']);
  expect(server.replies).toEqual([200, 200, 200, 304]);
});

test('another deck is asked for without the tag of the last one', async ({ page }) => {
  const server = await openDeck(page);
  await go(page, '/decks/8');
  await shows(page, ['hevonen']);
  await leave(page);
  await go(page, '/decks/8');
  await shows(page, ['hevonen']);
  expect(server.asked.slice(1)).toEqual([{ deck: 8, tag: null }, { deck: 8, tag: server.tag(8) }]);
});

test('signing out forgets the deck, whoever signs in next', async ({ page }) => {
  const server = await openDeck(page);
  await signOut(page);
  // The same learner has to fetch it again too: nothing was left in the page.
  await signIn(page, alice.email);
  await go(page, '/decks/7');
  await shows(page, ['kissa', 'koira']);
  expect(server.asked[1]).toEqual({ deck: 7, tag: null });

  await signOut(page);
  await signIn(page, bob.email);
  await go(page, '/decks/7');
  await expect(page.locator('.toast').filter({ hasText: 'Deck not found.' })).toBeVisible();
  await expect(page.locator('#word-table-body')).not.toContainText('kissa');
  expect(server.asked[2]).toEqual({ deck: 7, tag: null });
});

test('the back button after signing out does not bring the deck back', async ({ page }) => {
  const server = await openDeck(page);
  await go(page, '/decks/7');
  await shows(page, ['kissa', 'koira']);
  await signOut(page);
  await page.goBack();
  await expect(page.locator('#word-table-body')).not.toContainText('kissa');
  await signIn(page, bob.email);
  for (let i = 0; i < 4; i++) {
    await page.goBack();
    await expect(page.locator('#word-table-body')).not.toContainText('kissa');
  }
  expect(server.replies.slice(2)).not.toContain(200);
  expect(server.replies.slice(2)).not.toContain(304);
});

test('a learner who signed in from another tab does not inherit the deck', async ({ page }) => {
  const server = await openDeck(page);
  server.user = bob;  // this tab learns of it when it next asks who is signed in
  await page.route('**/api/known-words**', route => json(route, { known_words: [], imported: [], unresolved: [] }));
  await go(page, '/vocab');
  await page.locator('#known-words-input').fill('kissa');
  await page.locator('#known-words-submit').click();
  await expect(page.locator('#nav-user-email')).toHaveText(bob.email);
  await go(page, '/decks/7');
  await expect(page.locator('.toast').filter({ hasText: 'Deck not found.' })).toBeVisible();
  expect(server.asked[1]).toEqual({ deck: 7, tag: null });
});

test('a deck that arrives after signing out is not kept', async ({ page }) => {
  const server = await openDeck(page);
  let release = () => {};
  server.hold = new Promise(done => { release = done; });
  server.words[7] = ['karhu'];
  await go(page, '/decks/7');
  await expect.poll(() => server.asked.length).toBe(2);
  await signOut(page);
  release();
  server.hold = null;
  await expect.poll(() => server.replies.length).toBe(2);
  await signIn(page, alice.email);
  await go(page, '/decks/7');
  await expect.poll(() => server.asked.length).toBe(3);
  expect(server.asked[2].tag).toBeNull();
});

for (const fail of [500, 'no network'] as const) {
  test(`a failed reply (${fail}) is reported, not covered up with the kept deck`, async ({ page }) => {
    const server = await openDeck(page);
    server.fail = fail;
    await go(page, '/decks/7');
    await expect(page.locator('.toast.error, .toast-error').first()).toBeVisible();
    await expect(page.locator('#word-table-body')).not.toContainText('kissa');
    server.fail = null;
    await leave(page);
    await go(page, '/decks/7');
    await shows(page, ['kissa', 'koira']);
    expect(server.replies.at(-1)).toBe(304);
  });
}

const wordsOf = (...lemmas: string[]) => ({
  known_words: lemmas.map(lemma => ({ lang: 'FI', pos: 'NOUN', lemma })),
});

test('sign-out clears vocabulary and a late list cannot overwrite the next learner’s words', async ({ page }) => {
  const server = new Server();
  await server.start(page);
  const held: Route[] = [];
  let hold = false;
  await page.route('**/api/known-words**', route => {
    if (hold) { held.push(route); return; }
    return json(route, wordsOf('salaisuus'));
  });
  const list = page.locator('#known-words-list');
  const input = page.locator('#known-words-input');
  await page.goto('/#/vocab');
  await expect(list).toContainText('salaisuus');
  await input.fill('private draft');
  await leave(page);
  hold = true;
  await go(page, '/vocab');
  await expect.poll(() => held.length).toBe(1);
  await signOut(page);
  await signIn(page, bob.email);
  await go(page, '/vocab');
  await expect.poll(() => held.length).toBe(2);
  await expect(list).toBeEmpty();
  await expect(input).toHaveValue('');
  await expect(page.locator('#known-words-summary')).toBeEmpty();
  await json(held[1], wordsOf('kirja'));
  await expect(list).toContainText('kirja');
  const finished = page.waitForEvent('requestfinished', req => req.url().includes('/api/known-words'));
  await json(held[0], wordsOf('salaisuus'));
  await finished;
  await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  await expect(list).toContainText('kirja');
  await expect(list).not.toContainText('salaisuus');
});

test('a second click where a word was removed must spare the word that moved under the pointer', async ({ page }) => {
  const server = new Server();
  await server.start(page);
  const removed: string[] = [];
  await page.route('**/api/known-words**', route => {
    if (route.request().method() === 'DELETE') {
      removed.push(new URL(route.request().url()).searchParams.get('lemma')!);
      return json(route, {});
    }
    return json(route, wordsOf('kissa', 'koira'));
  });
  await page.goto('/#/vocab');
  const first = page.getByRole('button', { name: 'Remove kissa' });
  const next = page.getByRole('button', { name: 'Remove koira' });
  await first.click();
  await expect(first).toHaveCount(0);
  await next.click();
  // Wait past the stray-click interval. A deliberate removal must still work.
  await page.waitForTimeout(500);
  expect(removed).toEqual(['kissa']);
  await next.click();
  await expect(next).toHaveCount(0);
  expect(removed).toEqual(['kissa', 'koira']);
});

test('a deck arriving after a different sign-in cannot take over the screen', async ({ page }) => {
  const server = new Server();
  await server.start(page);
  let release = () => {};
  server.hold = new Promise(done => { release = done; });
  await page.goto('/#/decks/7');
  await expect.poll(() => server.asked.length).toBe(1);
  await signOut(page);
  await signIn(page, bob.email);
  const finished = page.waitForEvent('requestfinished', req => req.url().endsWith('/api/decks/7'));
  release();
  await finished;
  await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  await expect(page.locator('#word-table-body')).toBeEmpty();
  await expect(page.locator('#results-title')).not.toContainText('Deck 7');
  await expect(page.locator('#dashboard-page')).toHaveClass(/active/);
});

test('a restored page hides the old deck before Back can expose it after another tab signs out', async ({ page, context }) => {
  const server = new Server();
  await server.start(page);
  await page.goto('/#/decks/7');
  await shows(page, ['kissa', 'koira']);
  // Playwright disables the back/forward cache by default. Check what is
  // visible at freeze and restore even on browsers that never cache the page.
  await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true })));
  await expect(page.locator('#word-table-body')).toBeHidden();
  const other = await context.newPage();
  await server.start(other);
  await other.goto('/#/languages');
  await signOut(other);
  await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true })));
  await expect(page.locator('#word-table-body')).toBeEmpty();
  await expect(page.locator('#signin-page')).toBeVisible();
  expect(server.asked).toHaveLength(1);
});

test('a sign-out in another tab clears the open deck even before a new request', async ({ page, context, baseURL }) => {
  const server = new Server();
  await server.start(page);
  // Start signed in. Reloading and changing the hash while the first
  // account check runs can load the deck twice before the second tab opens.
  await context.addCookies([{ name: 'history_view', value: 'first', url: baseURL! }]);
  await page.goto('/#/decks/7');
  await shows(page, ['kissa', 'koira']);
  expect(server.asked).toHaveLength(1);
  const other = await context.newPage();
  await server.start(other);
  await other.goto('/#/languages');
  await signOut(other);
  await other.evaluate(() => { document.cookie = 'history_view=; max-age=0; path=/'; });
  await page.bringToFront();
  await page.evaluate(() => window.dispatchEvent(new Event('focus')));
  await expect(page.locator('#word-table-body')).toBeEmpty();
  await expect(page.locator('#results-title')).toBeEmpty();
  expect(server.asked).toHaveLength(1);
});

test('switching logins clears a pending import and loads only the new account’s words', async ({ page }) => {
  const server = new Server();
  await server.start(page);
  const imports: Route[] = [];
  await page.route('**/api/known-words**', route => {
    if (route.request().method() === 'POST') { imports.push(route); return; }
    return json(route, wordsOf(server.user === alice ? 'salaisuus' : 'kirja'));
  });
  const list = page.locator('#known-words-list');
  await page.goto('/#/vocab');
  await expect(list).toContainText('salaisuus');
  await page.locator('#known-words-input').fill('private');
  await page.locator('#known-words-submit').click();
  await expect.poll(() => imports.length).toBe(1);
  server.user = bob;
  await page.evaluate(() => {
    document.cookie = 'history_view=second; path=/';
    window.dispatchEvent(new Event('focus'));
  });
  await expect(page.locator('#nav-user-email')).toHaveText(bob.email);
  await expect(list).toContainText('kirja');
  await json(imports[0], { imported: [], unresolved: ['private'] });
  await expect(page.locator('#known-words-submit')).toBeEnabled();
  await expect(page.locator('#known-words-input')).toHaveValue('');
  await expect(page.locator('#known-words-unresolved')).toBeEmpty();
  await expect(list).not.toContainText('salaisuus');
});
