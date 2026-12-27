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
