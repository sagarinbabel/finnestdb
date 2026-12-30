import { expect, test, type Page, type Route } from '@playwright/test';

// Deck and vocabulary actions used to wait for /api/me, which recounts the whole
// account (seconds on large ones), before showing their result. They now show it
// once the save is answered and recount in the background. These specs run every
// action against a small stand-in for the server whose recounts, saves and word
// lists can be held back, lost or refused.

const json = (body: unknown) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });

interface Deck { id: number; title: string; lang: string; is_public?: boolean; subscribed?: boolean }
interface Held { answer(): Promise<void>; lose(): Promise<void> }

class Server {
  decks: Deck[] = [
    { id: 1, title: 'Alku', lang: 'FI' },
    { id: 2, title: 'Muu', lang: 'FI' },
    { id: 3, title: 'Lisätty', lang: 'FI', is_public: true, subscribed: true },
    { id: 4, title: 'Eesti', lang: 'ET' },
  ];
  official: Deck[] = [{ id: 3, title: 'Lisätty', lang: 'FI' }, { id: 9, title: 'Uusi virallinen', lang: 'FI' }];
  words = [['vesi', 'FI'], ['talo', 'FI'], ['maja', 'ET']].map(([lemma, lang]) => ({ lemma, pos: 'NOUN', lang }));
  signedIn = true;
  refuse = false;                                 // saves answer 500
  hold = { me: false, saves: false, words: false };
  held = { me: [] as Held[], saves: [] as Held[], words: [] as Held[] };
  saves: string[] = [];
  recounts = 0;

  // Counts are taken when the request arrives, as on the real server.
  me(session: boolean): unknown {
    if (!this.signedIn) return { authenticated: false, user: null };
    const known = (lang: string) => this.words.filter(w => w.lang === lang).length;
    const stats = Object.fromEntries(['FI', 'ET'].map(l => [l, { decks: this.decks.filter(d => d.lang === l).length, known_words: known(l) }]));
    return {
      authenticated: true,
      user: { id: 1, email: 'alice@example.com', is_admin: true },
      languages: { learning: ['FI', 'ET'], active: 'FI', stats: session ? null : stats },
      dashboard: session ? undefined : {
        known_count: this.words.length, due_count: 0, new_capacity_today: 0,
        decks: this.decks.map(d => ({ ...d, known: known(d.lang), unique: 10, due: 0 })),
      },
    };
  }

  private async reply(kind: 'me' | 'saves' | 'words', route: Route, body: unknown): Promise<void> {
    const answer = json(body);
    if (!this.hold[kind]) return route.fulfill(answer);
    this.held[kind].push({ answer: () => route.fulfill(answer), lose: () => route.abort() });
  }

  private async save(route: Route, change: () => unknown): Promise<void> {
    const request = route.request();
    this.saves.push(`${request.method()} ${new URL(request.url()).pathname}`);
    if (this.refuse) return route.fulfill({ status: 500, contentType: 'text/plain', body: 'The disk is full' });
    await this.reply('saves', route, change() ?? { status: 'ok' });
  }

  async install(page: Page): Promise<void> {
    await page.route('**/api/me*', (route) => {
      const session = route.request().url().endsWith('?session=1');
      if (session) return route.fulfill(json(this.me(true)));
      this.recounts++;
      return this.reply('me', route, this.me(false));
    });
    await page.route('**/api/me/languages', (route) => route.fulfill(json(
      { learning: ['FI', 'ET'], active: route.request().postDataJSON().active, stats: {} })));
    await page.route('**/api/decks', (route) => this.save(route, () => {
      const { title, lang } = route.request().postDataJSON();
      this.decks.push({ id: 7, title, lang });
      return { deck_id: 7 };
    }));
    await page.route('**/api/decks/*', (route) => this.save(route, () => {
      const id = Number(route.request().url().split('/').pop());
      if (route.request().method() === 'DELETE') this.decks = this.decks.filter(d => d.id !== id);
      else Object.assign(this.decks.find(d => d.id === id)!, route.request().postDataJSON());
    }));
    await page.route('**/api/decks/*/subscribe', (route) => this.save(route, () => {
      const id = Number(route.request().url().split('/').at(-2));
      this.decks = this.decks.filter(d => d.id !== id);
      if (route.request().method() === 'POST') this.decks.push({ ...this.official.find(d => d.id === id)!, is_public: true, subscribed: true });
    }));
    await page.route('**/api/decks/public', (route) => route.fulfill(json({
      decks: this.official.map(d => ({ ...d, unique: 10, is_public: true, subscribed: this.decks.some(x => x.id === d.id) })),
    })));
    await page.route('**/api/known-words*', (route) => {
      const query = new URL(route.request().url()).searchParams;
      const lang = query.get('lang');
      if (route.request().method() === 'GET') return this.reply('words', route, { known_words: this.words.filter(w => w.lang === lang) });
      return this.save(route, () => {
        if (route.request().method() === 'DELETE') {
          this.words = this.words.filter(w => w.lang !== lang || (!query.get('all') && w.lemma !== query.get('lemma')));
          return;
        }
        const { words, lang: to } = route.request().postDataJSON();
        for (const lemma of words) this.words.push({ lemma, pos: 'NOUN', lang: to });
        return { imported: words.length, already_known: 0, unresolved: [] };
      });
    });
    await page.route('**/api/parse', (route) => route.fulfill(json({
      lang: 'FI', total_tokens: 1, parse_duration_ms: 1,
      words: [{ lemma: 'kissa', pos: 'NOUN', forms: ['kissa'], count: 1, gloss: 'cat' }],
    })));
  }
}

const go = (page: Page, hash: string) => page.evaluate((h) => { location.hash = h; }, hash);
const toast = (page: Page, text: string) => page.locator('#toast-container .toast', { hasText: text });
const myDecks = (page: Page) => page.locator('#decks-list');
const row = (page: Page, title: string) => page.locator('.deck-list-item:visible', { hasText: title });
const press = (page: Page, title: string, button: string) => row(page, title).getByRole('button', { name: button }).click();
const confirm = (page: Page) => page.locator('#dialog-modal-confirm').click();

async function rename(page: Page, from: string, to: string): Promise<void> {
  await press(page, from, 'Rename');
  await page.locator('#dialog-modal-input').fill(to);
  await confirm(page);
}

async function remove(page: Page, title: string, button = 'Delete'): Promise<void> {
  await press(page, title, button);
  await confirm(page);
}

async function vocabCounts(page: Page, total: number, language: number): Promise<void> {
  await expect(page.locator('#vocab-stat-total')).toHaveText(String(total));
  await expect(page.locator('#vocab-stat-lang')).toHaveText(String(language));
}

interface Action {
  name: string;
  at: string;                               // page it is done on
  prepare?(page: Page): Promise<void>;
  act(page: Page): Promise<void>;
  before(page: Page): Promise<void>;        // what that page shows without the change
  after(page: Page): Promise<void>;         // and with it, before any recount
  settled?(page: Page): Promise<void>;      // once recounted, if that shows more
  message: string;
}

const words = (page: Page) => page.locator('#known-words-list');
const ACTIONS: Action[] = [
  {
    name: 'rename deck', at: '#/decks', message: 'Deck renamed.',
    act: (page) => rename(page, 'Alku', 'Loppu'),
    before: (page) => expect(myDecks(page)).toContainText('Alku'),
    after: async (page) => { await expect(row(page, 'Loppu')).toBeVisible(); await expect(myDecks(page)).not.toContainText('Alku'); },
  },
  {
    name: 'publish deck', at: '#/decks', message: 'Deck published as official.',
    act: (page) => remove(page, 'Alku', 'Publish'),
    before: (page) => expect(row(page, 'Alku').locator('.deck-badge')).toHaveCount(0),
    after: (page) => expect(row(page, 'Alku').locator('.deck-badge')).toHaveText('Official'),
  },
  {
    name: 'delete deck', at: '#/decks', message: 'Deck deleted.',
    act: (page) => remove(page, 'Alku'),
    before: (page) => expect(row(page, 'Alku')).toBeVisible(),
    after: async (page) => { await expect(row(page, 'Alku')).toHaveCount(0); await expect(row(page, 'Lisätty')).toBeVisible(); },
  },
  {
    name: 'remove official deck', at: '#/decks/official', message: 'Removed from your studying list.',
    act: (page) => remove(page, 'Lisätty', 'Remove from studying'),
    before: (page) => expect(row(page, 'Lisätty').getByRole('button')).toHaveText('Remove from studying'),
    after: async (page) => {
      await go(page, '#/decks/official');
      await expect(row(page, 'Lisätty').getByRole('button')).toHaveText('Add to studying list');
      await go(page, '#/decks');
      await expect(row(page, 'Lisätty')).toHaveCount(0);
      await expect(row(page, 'Alku')).toBeVisible();
    },
  },
  {
    name: 'add official deck', at: '#/decks/official', message: 'Added to your studying list.',
    act: (page) => press(page, 'Uusi virallinen', 'Add to studying list'),
    before: (page) => expect(row(page, 'Uusi virallinen').getByRole('button')).toHaveText('Add to studying list'),
    after: async (page) => {
      await go(page, '#/decks/official');
      await expect(row(page, 'Uusi virallinen').getByRole('button')).toHaveText('Remove from studying');
      await go(page, '#/decks');
      await expect(myDecks(page)).toHaveText('Loading…'); // its numbers are not known yet
    },
    settled: (page) => expect(row(page, 'Uusi virallinen')).toContainText('2/10 known'),
  },
  {
    name: 'save deck', at: '#/inspect', message: 'Deck saved (#7).',
    prepare: async (page) => {
      await page.locator('#inspect-text').fill('kissa');
      await page.getByRole('button', { name: 'Parse text' }).click();
      await page.locator('#results-save-toggle').click();
      await page.locator('#results-deck-title').fill('Tallennettu');
    },
    act: (page) => page.locator('#results-save-submit').click(),
    before: (page) => expect(page.locator('#results-save-submit')).toBeVisible(),
    after: async (page) => {
      await expect(page.locator('#decks-page')).toHaveClass(/active/);
      await expect(myDecks(page)).toHaveText('Loading…');
    },
    settled: (page) => expect(row(page, 'Tallennettu')).toContainText('2/10 known'),
  },
  {
    name: 'import typed words', at: '#/vocab', message: 'Known words imported.',
    act: async (page) => { await page.locator('#known-words-input').fill('kissa\nkoira'); await page.locator('#known-words-submit').click(); },
    before: async (page) => { await expect(words(page)).not.toContainText('kissa'); await vocabCounts(page, 3, 2); },
    after: async (page) => { await expect(words(page)).toContainText('kissa'); await vocabCounts(page, 5, 4); },
  },
  {
    name: 'import a file of words', at: '#/vocab', message: 'Known words imported.',
    act: (page) => page.locator('#vocab-file-input').setInputFiles({ name: 'w.txt', mimeType: 'text/plain', buffer: Buffer.from('kissa\nkoira\n') }),
    before: async (page) => { await expect(words(page)).not.toContainText('kissa'); await vocabCounts(page, 3, 2); },
    after: async (page) => { await expect(words(page)).toContainText('kissa'); await vocabCounts(page, 5, 4); },
  },
  {
    name: 'remove a known word', at: '#/vocab', message: 'Known word removed.',
    act: (page) => page.getByRole('button', { name: 'Remove vesi' }).click(),
    before: async (page) => { await expect(words(page)).toContainText('vesi'); await vocabCounts(page, 3, 2); },
    after: async (page) => {
      await expect(words(page)).not.toContainText('vesi');
      await expect(words(page)).toContainText('talo');
      await expect(page.locator('#known-words-summary')).toHaveText('1 known');
      await vocabCounts(page, 2, 1);
    },
  },
  {
    name: 'delete all known words', at: '#/vocab', message: 'Finnish vocabulary cleared.',
    act: async (page) => { await page.locator('#vocab-delete-all').click(); await confirm(page); },
    before: async (page) => { await expect(words(page)).toContainText('vesi'); await vocabCounts(page, 3, 2); },
    after: async (page) => { await expect(page.locator('.known-word-delete')).toHaveCount(0); await vocabCounts(page, 1, 0); },
  },
];

async function open(page: Page, hash: string): Promise<Server> {
  const server = new Server();
  await server.install(page);
  await page.goto(`/${hash}`);
  await expect(page.locator('#stat-known')).toHaveText('3');
  return server;
}

for (const action of ACTIONS) {
  test(`${action.name}: shown before the recount, and an older recount does not undo it`, async ({ page }) => {
    const server = await open(page, '#/decks');
    server.hold.me = true;
    await rename(page, 'Muu', 'Toinen'); // starts a recount that cannot know the change
    await expect.poll(() => server.held.me.length).toBe(1);
    await toast(page, 'Deck renamed.').evaluate(el => el.remove()); // only the action's own message counts below
    await go(page, action.at);
    await action.prepare?.(page);
    await action.before(page);

    await action.act(page);
    await expect(toast(page, action.message)).toBeVisible();
    await action.after(page);
    expect(server.held.me).toHaveLength(1);

    await server.held.me.shift()!.answer();
    await expect.poll(() => server.held.me.length).toBe(1); // the one that knows it
    await action.after(page);
    server.hold.me = false;
    await server.held.me.shift()!.answer();
    await page.waitForTimeout(100);
    await (action.settled ?? action.after)(page);
    expect(server.recounts).toBe(3); // opening, the rename, the action
    await expect(page.locator('#stat-known')).toHaveText(String(server.words.length));
  });

  test(`${action.name}: nothing is shown before the server has saved it`, async ({ page }) => {
    const server = await open(page, action.at);
    await action.prepare?.(page);
    server.hold.saves = true;
    await action.act(page);
    await expect.poll(() => server.held.saves.length).toBe(1);
    await page.waitForTimeout(100);
    await action.before(page);
    await expect(page.locator('.toast')).toHaveCount(0);
    expect(server.recounts).toBe(1);

    await server.held.saves.shift()!.answer();
    await expect(toast(page, action.message)).toBeVisible();
  });

  test(`${action.name}: a refused save changes nothing and says why`, async ({ page }) => {
    const server = await open(page, action.at);
    await action.prepare?.(page);
    server.refuse = true;
    await action.act(page);
    await expect(toast(page, 'The disk is full')).toHaveClass(/error/);
    await action.before(page);
    await expect(page.locator('.toast.success')).toHaveCount(0);
    expect(server.recounts).toBe(1);
  });

  test(`${action.name}: a recount lost after the save signs nobody out and is asked for again`, async ({ page }) => {
    const server = await open(page, action.at);
    await action.prepare?.(page);
    server.hold.me = true;
    await action.act(page);
    await expect(toast(page, action.message)).toBeVisible();
    await expect.poll(() => server.held.me.length).toBe(1);
    await server.held.me.shift()!.lose();
    // The old numbers are known to be wrong now, so they go.
    await expect(page.locator('#stat-known')).toHaveText('-');
    await expect(page.locator('#nav-signout')).toBeVisible();

    server.hold.me = false;
    await go(page, '#/languages');
    await expect(page.locator('#stat-known')).toHaveText(String(server.words.length));
    await go(page, '#/decks');
    for (const deck of server.decks.filter(d => d.lang === 'FI')) await expect(row(page, deck.title)).toBeVisible();
    await expect(page.locator('.deck-list-item:visible')).toHaveCount(server.decks.filter(d => d.lang === 'FI').length);
  });
}

test('quick changes one after another all stay, and share one more recount', async ({ page }) => {
  const server = await open(page, '#/decks');
  server.hold.me = true;
  await rename(page, 'Alku', 'Loppu');
  await remove(page, 'Loppu');
  await remove(page, 'Muu');
  await expect(page.locator('.deck-list-item:visible')).toHaveCount(1);
  expect(server.held.me).toHaveLength(1);
  await server.held.me.shift()!.answer();
  await expect.poll(() => server.held.me.length).toBe(1);
  await expect(page.locator('.deck-list-item:visible')).toHaveCount(1);
  await server.held.me.shift()!.answer();
  await page.waitForTimeout(100);
  await expect(page.locator('.deck-list-item:visible')).toHaveCount(1);
  expect(server.recounts).toBe(3);
});

test('leaving the page during the recount: the next page has the change, and the numbers follow', async ({ page }) => {
  const server = await open(page, '#/decks');
  server.hold.me = true;
  server.words.pop(); // in another tab: only the recount can know
  await remove(page, 'Alku');
  await expect(toast(page, 'Deck deleted.')).toBeVisible();
  await go(page, '#/dashboard');
  await expect(page.locator('#dashboard-decks-list')).toContainText('Muu');
  await expect(page.locator('#dashboard-decks-list')).not.toContainText('Alku');
  await server.held.me.shift()!.answer();
  await expect(page.locator('#stat-known')).toHaveText('2');
  await expect(page.locator('#dashboard-decks-list')).not.toContainText('Alku');
});

test('switching language during the recount keeps the language and the change', async ({ page }) => {
  const server = await open(page, '#/decks');
  server.hold.me = true;
  await remove(page, 'Alku');
  await expect(toast(page, 'Deck deleted.')).toBeVisible();
  const choose = async (lang: string) => {
    await page.locator('#nav-language-toggle').click();
    await page.locator(`#nav-language-menu [data-lang="${lang}"]`).click();
  };
  await choose('ET');
  await expect(row(page, 'Eesti')).toBeVisible();
  await server.held.me.shift()!.answer();
  await page.waitForTimeout(100);
  await expect(row(page, 'Eesti')).toBeVisible();
  await choose('FI');
  await expect(row(page, 'Muu')).toBeVisible();
  await expect(row(page, 'Alku')).toHaveCount(0);
});

test('a word removed while the language is switched leaves the new language alone', async ({ page }) => {
  const server = await open(page, '#/decks');
  server.words[0].lemma = 'maja'; // now a word in both languages
  await go(page, '#/vocab');
  server.hold.saves = true;
  server.hold.me = true;
  await page.getByRole('button', { name: 'Remove maja' }).click();
  await expect.poll(() => server.held.saves.length).toBe(1);
  await page.locator('#nav-language-toggle').click();
  await page.locator('#nav-language-menu [data-lang="ET"]').click();
  await expect(words(page)).toContainText('maja');
  await server.held.saves.shift()!.answer();
  await expect(toast(page, 'Known word removed.')).toBeVisible();
  await expect(words(page)).toContainText('maja');
  await expect(page.locator('#vocab-stat-lang')).toHaveText('1');
  await server.held.me.shift()!.answer();
  await vocabCounts(page, 2, 1);
});

test('a session that ended during the recount leads to sign-in', async ({ page }) => {
  const server = await open(page, '#/decks');
  server.hold.saves = true;
  await remove(page, 'Alku');
  await expect.poll(() => server.held.saves.length).toBe(1);
  server.signedIn = false;
  await server.held.saves.shift()!.answer();
  await expect(page.locator('#signin-page')).toHaveClass(/active/);
});

test('a word list asked for before a removal does not bring the word back', async ({ page }) => {
  const server = await open(page, '#/vocab');
  await expect(words(page)).toContainText('vesi');
  server.hold.words = true;
  await go(page, '#/languages');
  await go(page, '#/vocab'); // shows the list it has and asks for a new one
  await expect.poll(() => server.held.words.length).toBe(1);
  await page.getByRole('button', { name: 'Remove vesi' }).click();
  await expect(toast(page, 'Known word removed.')).toBeVisible();
  server.hold.words = false;
  await server.held.words.shift()!.answer();
  await page.waitForTimeout(100);
  await expect(words(page)).not.toContainText('vesi');
  await expect(words(page)).toContainText('talo');
});

test('the deck filter on the review page loses a deck deleted just before', async ({ page }) => {
  const server = await open(page, '#/decks');
  await page.route('**/api/review/next**', (route) => route.fulfill({ status: 204 }));
  server.hold.me = true;
  await remove(page, 'Alku');
  await expect(toast(page, 'Deck deleted.')).toBeVisible();
  await go(page, '#/review');
  await expect(page.locator('#review-page option', { hasText: 'Muu' })).toHaveCount(1);
  await expect(page.locator('#review-page option', { hasText: 'Alku' })).toHaveCount(0);
});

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

test('a double click on Save makes one deck, also while the save is slow', async ({ page }) => {
  for (const slow of [false, true]) {
    const server = await open(page, '#/inspect');
    await ACTIONS.find(a => a.name === 'save deck')!.prepare!(page);
    server.hold.saves = slow;
    await doubleClick(page, '#results-save-submit');
    await page.waitForTimeout(100);
    if (slow) await server.held.saves.shift()!.answer();
    await expect(page.locator('#decks-page')).toHaveClass(/active/);
    expect(server.saves).toEqual(['POST /api/decks']);
    await page.unrouteAll({ behavior: 'ignoreErrors' });
    await page.goto('about:blank');
  }
});

test('a double click on Add does not go on to ask about removing the deck', async ({ page }) => {
  const server = await open(page, '#/decks/official');
  await doubleClick(page, '[data-subscribe-deck="9"]');
  await expect(row(page, 'Uusi virallinen').getByRole('button')).toHaveText('Remove from studying');
  await page.waitForTimeout(100);
  await expect(page.locator('#dialog-modal')).toBeHidden();
  expect(server.saves).toEqual(['POST /api/decks/9/subscribe']);
});

test('a lost deck save is retried with the same key until the learner changes the deck', async ({ page }) => {
  await open(page, '#/inspect');
  await ACTIONS.find(a => a.name === 'save deck')!.prepare!(page);
  const keys: string[] = [];
  await page.route('**/api/decks', async route => {
    keys.push(route.request().headers()['idempotency-key']);
    if (keys.length < 3) return route.abort();
    return route.fallback();
  });
  const button = page.locator('#results-save-submit');
  for (let n = 1; n <= 2; n++) {
    await button.click();
    await expect.poll(() => keys.length).toBe(n);
    await expect(button).toBeEnabled();
  }
  await page.locator('#results-deck-title').fill('Different title');
  await button.click();
  await expect(page.locator('#decks-page')).toHaveClass(/active/);
  expect(keys[0]).toBeTruthy();
  expect(keys[1]).toBe(keys[0]);
  expect(keys[2]).not.toBe(keys[0]);
});

test('a published deck renamed in My decks updates the already loaded Official list', async ({ page }) => {
  const server = new Server();
  const owned = server.decks[0];
  owned.is_public = true;
  server.official.push(owned);
  await server.install(page);
  await page.goto('/#/decks/official');
  await expect(row(page, 'Alku')).toBeVisible();
  await go(page, '#/decks');
  server.hold.saves = true;
  await rename(page, 'Alku', 'Loppu');
  await expect.poll(() => server.held.saves.length).toBe(1);
  await go(page, '#/decks/official');
  await expect(row(page, 'Alku')).toBeVisible();
  await server.held.saves[0].answer();
  await expect(row(page, 'Loppu')).toBeVisible();
  await expect(row(page, 'Alku')).toHaveCount(0);
});

test('another open Official tab fetches the published title after a rename', async ({ page, context }) => {
  const server = new Server();
  const owned = server.decks[0];
  owned.is_public = true;
  server.official.push(owned);
  const other = await context.newPage();
  await server.install(other);
  await other.goto('/#/decks/official');
  await expect(row(other, 'Alku')).toBeVisible();
  await server.install(page);
  await page.goto('/#/decks');
  await rename(page, 'Alku', 'Loppu');
  await expect(row(page, 'Loppu')).toBeVisible();
  await expect(row(other, 'Loppu')).toBeVisible();
  await expect(row(other, 'Alku')).toHaveCount(0);
});
