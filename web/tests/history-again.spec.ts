import { expect, test, type Page, type Route } from '@playwright/test';

// The History page keeps the list it already has while a newer one is fetched.
// These tests guard what that must not cost: deleting the wrong text, a deleted
// text coming back, or one learner seeing another learner's texts.
//
// API calls are mocked; a list reply can be held back to put replies in any order.

interface Session {
  id: number; lang: string; parser: string; title: string; source_preview: string;
  total_tokens: number; unique_words: number; deck_count: number; feedback_count: number;
  created_at: string;
}

function session(id: number, title: string): Session {
  return {
    id, lang: 'FI', parser: 'custom', title, source_preview: title,
    total_tokens: 3, unique_words: 3, deck_count: 0, feedback_count: 0,
    created_at: '2026-06-03T12:00:00Z',
  };
}

const alice = { id: 1, email: 'alice@example.com' };
const bob = { id: 2, email: 'bob@example.com' };

class Server {
  user: { id: number; email: string } | null = alice;
  texts: Record<number, Session[]> = {
    1: [session(11, 'Kissa juoksee.'), session(12, 'Koira nukkuu.')],
    2: [session(21, 'Hevonen laukkaa.')],
  };
  fail: number | 'no network' | null = null;
  hold = false;
  held: Array<() => Promise<void>> = [];
  asked = 0;
  deleted: string[] = [];
  owners: Array<string | undefined> = [];

  async start(page: Page): Promise<void> {
    await page.context().addCookies([{ name: 'history_view', value: 'first', url: 'http://127.0.0.1:8081/' }]);
    await page.route('**/api/me*', route => json(route, {
      authenticated: !!this.user, user: this.user && { ...this.user, is_admin: false },
      dashboard: this.user && { known_count: 0, due_count: 0, new_capacity_today: 0, decks: [] },
    }));
    await page.route('**/api/auth/logout', route => { this.user = null; return json(route, {}); });
    await page.route('**/api/auth/login', route => {
      const email = route.request().postDataJSON().email;
      this.user = email === bob.email ? bob : alice;
      return json(route, { authenticated: true, user: this.user });
    });
    await page.route('**/api/parse/sessions**', async route => {
      this.owners.push(route.request().headers()['x-history-owner']);
      const one = route.request().url().match(/sessions\/(\d+)$/);
      const id = this.user?.id ?? 0;
      if (route.request().method() === 'DELETE') {
        this.deleted.push(one ? one[1] : 'all');
        this.texts[id] = one ? this.texts[id].filter(s => s.id !== Number(one[1])) : [];
        return json(route, { status: 'ok' });
      }
      this.asked++;
      // The reply is what was true when the server was asked, however late it arrives.
      const { fail } = this;
      const sessions = this.texts[id];
      const reply = () => fail === 'no network' ? route.abort()
        : fail ? route.fulfill({ status: fail, body: fail === 401 ? 'Authentication required' : 'Database error' })
        : json(route, { sessions });
      if (this.hold) this.held.push(reply); else await reply();
    });
  }

  async waitHeld(n: number): Promise<void> {
    await expect.poll(() => this.held.length).toBe(n);
  }
}

function json(route: Route, body: unknown): Promise<void> {
  return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
}

const go = (page: Page, route: string) => page.evaluate(r => { location.hash = `#${r}`; }, route);
const titles = (page: Page) => page.locator('#history-list .history-row-preview');
const deleteButton = (page: Page, id: number) => page.locator(`[data-delete-parse-session="${id}"]`);

async function openHistory(page: Page): Promise<Server> {
  const server = new Server();
  await server.start(page);
  await page.goto('/#/history');
  await expect(titles(page)).toHaveText(['Kissa juoksee.', 'Koira nukkuu.']);
  await expect(deleteButton(page, 11)).toBeEnabled();
  return server;
}

/** Leaves the page and comes back with the new list held back by the server. */
async function openAgain(page: Page, server: Server): Promise<void> {
  server.hold = true;
  const before = server.held.length;
  await go(page, '/languages');
  await expect(page.locator('#languages-page')).toHaveClass(/active/);
  await go(page, '/history');
  await expect(page.locator('#history-page')).toHaveClass(/active/);
  await server.waitHeld(before + 1);
}

async function signOutAndIn(page: Page, email: string): Promise<void> {
  await page.locator('#nav-signout').click();
  await expect(page.locator('#landing-page')).toHaveClass(/active/);
  await go(page, '/signin');
  await page.locator('#signin-email').fill(email);
  await page.locator('#signin-password').fill('test-only-pass');
  await page.locator('#signin-submit').click();
  await expect(page.locator('#nav-user-email')).toHaveText(email);
  await expect(page.locator('#dashboard-page')).toHaveClass(/active/);
}

test('the known list is shown at once and a new text joins it when the reply comes', async ({ page }) => {
  const server = await openHistory(page);
  server.texts[1] = [session(13, 'Lintu laulaa.'), ...server.texts[1]];
  await openAgain(page, server);

  await expect(titles(page)).toHaveText(['Kissa juoksee.', 'Koira nukkuu.']);
  // The new row will push the others down, so nothing can be deleted until it is in.
  for (const button of await page.locator('[data-delete-parse-session]').all()) await expect(button).toBeDisabled();
  await expect(page.locator('#history-delete-all')).toBeDisabled();

  await server.held[0]();
  await expect(titles(page)).toHaveText(['Lintu laulaa.', 'Kissa juoksee.', 'Koira nukkuu.']);
  for (const button of await page.locator('[data-delete-parse-session]').all()) await expect(button).toBeEnabled();
  await expect(page.locator('#history-delete-all')).toBeEnabled();
});

test('the delete question names the text', async ({ page }) => {
  const server = await openHistory(page);
  await deleteButton(page, 12).click();
  await expect(page.locator('#dialog-modal-message')).toContainText('Koira nukkuu.');
  await page.locator('#dialog-modal-cancel').click();
  expect(server.deleted).toEqual([]);
});

test('an empty list is not shown again as an answer before the server has replied', async ({ page }) => {
  const server = await openHistory(page);
  await page.locator('#history-delete-all').click();
  await page.locator('#dialog-modal-confirm').click();
  await expect(page.locator('#history-empty')).toBeVisible();

  server.texts[1] = [session(13, 'Lintu laulaa.')];
  await openAgain(page, server);
  await expect(page.locator('#history-empty')).toBeHidden();
  await expect(page.locator('#history-list')).toContainText('Loading parse history...');
  await server.held[0]();
  await expect(titles(page)).toHaveText(['Lintu laulaa.']);
});

for (const all of [false, true]) {
  test(`a list asked for before ${all ? 'everything' : 'one text'} was deleted does not bring it back`, async ({ page }) => {
    const server = await openHistory(page);
    // An earlier response is still in flight, but the newer list is confirmed.
    await openAgain(page, server);
    await openAgain(page, server);
    await server.held[1]();
    await (all ? page.locator('#history-delete-all') : deleteButton(page, 11)).click();
    await expect(page.locator('#dialog-modal')).toBeVisible();
    await page.locator('#dialog-modal-confirm').click();
    await expect.poll(() => server.deleted).toEqual([all ? 'all' : '11']);
    await server.waitHeld(3);
    expect(server.owners).toEqual(['1', '1', '1', '1', '1']);

    const left = all ? [] : ['Koira nukkuu.'];
    await expect(titles(page)).toHaveText(left);
    await server.held[0]();
    await page.waitForTimeout(200);
    await expect(titles(page)).toHaveText(left);
    await server.held[2]();
    if (all) await expect(page.locator('#history-empty')).toBeVisible();
    else await expect(deleteButton(page, 12)).toBeEnabled();
    await expect(titles(page)).toHaveText(left);
  });
}

test('replies in the wrong order leave the newest list', async ({ page }) => {
  const server = await openHistory(page);
  await openAgain(page, server);
  server.texts[1] = [session(13, 'Lintu laulaa.'), ...server.texts[1]];
  await openAgain(page, server);
  await server.held[1]();
  await expect(titles(page)).toHaveCount(3);
  await server.held[0]();
  await page.waitForTimeout(200);
  await expect(titles(page)).toHaveCount(3);
  await expect(deleteButton(page, 13)).toBeEnabled();
});

for (const fail of [500, 'no network'] as const) {
  test(`a failed reply (${fail}) keeps the list and says so`, async ({ page }) => {
    const server = await openHistory(page);
    server.fail = fail;
    await openAgain(page, server);
    await server.held[0]();
    await expect(page.locator('#toast-container')).toContainText(fail === 500 ? 'Database error' : /fetch/i);
    await expect(titles(page)).toHaveText(['Kissa juoksee.', 'Koira nukkuu.']);
    await expect(deleteButton(page, 11)).toBeDisabled();
    await expect(page.locator('#history-delete-all')).toBeDisabled();
    server.fail = null;
    await openAgain(page, server);
    await server.held[1]();
    await expect(deleteButton(page, 11)).toBeEnabled();
  });

  test(`a different login never sees a preview while waiting or after ${fail}`, async ({ page }) => {
    const server = await openHistory(page);
    server.user = bob;
    server.fail = fail;
    const other = await page.context().newPage();
    await other.goto('/');
    await other.evaluate(() => { document.cookie = 'history_view=second; path=/'; });
    await openAgain(page, server);
    await expect(titles(page)).toHaveCount(0);
    await expect(page.locator('#history-delete-all')).toBeDisabled();
    // Login notifications may queue another request. All requests in this
    // scenario fail, including those started after the first held response.
    server.hold = false;
    await Promise.all(server.held.map(reply => reply()));
    await expect(page.locator('#history-list')).toContainText('Could not load');
    await expect(titles(page)).toHaveCount(0);
    await expect(page.locator('#history-delete-all')).toBeDisabled();
  });
}

test('a history request under the old owner cannot leave a permanent spinner after the new identity arrives', async ({ page }) => {
  const server = await openHistory(page);
  const identities: Array<() => Promise<void>> = [];
  let holdIdentity = true;
  await page.route('**/api/me*', route => {
    if (!holdIdentity) return route.fallback();
    identities.push(() => route.fallback());
  });
  server.user = bob;
  await page.evaluate(() => {
    document.cookie = 'history_view=second; path=/';
    window.dispatchEvent(new Event('focus'));
  });
  await expect.poll(() => identities.length).toBeGreaterThan(0);
  await openAgain(page, server);
  expect(server.owners.at(-1)).toBe('1'); // the replacement identity is still held
  await expect(titles(page)).toHaveCount(0);
  holdIdentity = false;
  await Promise.all(identities.map(reply => reply()));
  await expect(page.locator('#nav-user-email')).toHaveText(bob.email);
  await expect(page.locator('#history-list')).toContainText('Could not load');
  await expect(page.locator('#history-delete-all')).toBeDisabled();
  await server.held[0](); // a successful old-owner reply is stale, too
  await page.waitForTimeout(100);
  await expect(titles(page)).toHaveCount(0);
  await expect(page.locator('#history-list')).toContainText('Could not load');
  expect(server.asked).toBe(2); // opening plus the held request; no duplicate reload
  await openAgain(page, server);
  expect(server.owners.at(-1)).toBe('2');
  await server.held[1]();
  await expect(titles(page)).toHaveText(['Hevonen laukkaa.']);
  await expect(deleteButton(page, 21)).toBeEnabled();
});

test('a change during confirmation cancels deletion and invalidates the title', async ({ page }) => {
  const server = await openHistory(page);
  await deleteButton(page, 11).click();
  await expect(page.locator('#dialog-modal')).toBeVisible();
  server.user = bob;
  await page.evaluate(() => {
    document.cookie = 'history_view=second; path=/';
    window.dispatchEvent(new Event('focus'));
  });
  await expect(page.locator('#dialog-modal')).toBeHidden();
  await expect(titles(page)).toHaveCount(0);
  expect(server.deleted).toEqual([]);
});

test('a reply from an old login is ignored even before the next account check', async ({ page }) => {
  const server = await openHistory(page);
  await openAgain(page, server);
  await page.evaluate(() => { document.cookie = 'history_view=second; path=/'; });
  const reply = page.waitForResponse('**/api/parse/sessions');
  await server.held[0]();
  await (await reply).finished();
  await expect(titles(page)).toHaveCount(0);
  await expect(page.locator('#history-delete-all')).toBeDisabled();
});

test('when the session has ended the list goes away', async ({ page }) => {
  const server = await openHistory(page);
  server.fail = 401;
  await openAgain(page, server);
  await server.held[0]();
  await expect(page.locator('#toast-container')).toContainText('Authentication required');
  await expect(titles(page)).toHaveCount(0);
});

test('the next learner on the same page never sees the previous list', async ({ page }) => {
  const server = await openHistory(page);
  await openAgain(page, server); // Alice's list is still on its way when she signs out
  await signOutAndIn(page, bob.email);
  await go(page, '/history');
  await server.waitHeld(2);
  await expect(page.locator('#history-list')).toHaveText('Loading parse history...');

  await server.held[0]();
  await page.waitForTimeout(200);
  await expect(page.locator('#history-list')).toHaveText('Loading parse history...');
  await server.held[1]();
  await expect(titles(page)).toHaveText(['Hevonen laukkaa.']);
});

test('a learner change found by /api/me alone drops the previous list', async ({ page }) => {
  const server = await openHistory(page);
  server.hold = true;
  // Bob signed in from another tab; this tab learns of it when it next asks who is signed in.
  server.user = bob;
  await page.route('**/api/known-words**', route => json(route, { known_words: [], imported: [], unresolved: [] }));
  await go(page, '/vocab');
  await page.locator('#known-words-input').fill('kissa');
  await page.locator('#known-words-submit').click();
  await expect(page.locator('#nav-user-email')).toHaveText(bob.email);
  await go(page, '/history');
  await server.waitHeld(1);
  await expect(page.locator('#history-list')).toHaveText('Loading parse history...');
  await server.held[0]();
  await expect(titles(page)).toHaveText(['Hevonen laukkaa.']);
});
