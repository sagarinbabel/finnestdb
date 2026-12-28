import { expect, test, type Page, type Route } from '@playwright/test';

// Every view and pending reply belongs to a login, even when the next login
// uses the same learner. Only anonymous demo text may carry into sign-in.
const alice = { id: 1, email: 'alice@example.test', is_admin: false };
const bob = { id: 2, email: 'bob@example.test', is_admin: false };
const source = 'Kissa nukkui pöydällä. Tämä on yksityinen lähdeteksti.';
const parse = {
  lang: 'FI', total_tokens: 8, parse_duration_ms: 2,
  words: [{ lemma: 'kissa', pos: 'NOUN', forms: ['Kissa'], count: 1, gloss: 'cat' }],
};
const card = {
  card_id: '42', mode: 'sentence', deck_counts: [['Private deck', '1']],
  front: { type: 'sentence', text: source, highlight: 'Kissa' },
  back: { surface: 'Kissa', lemma: 'kissa', pos: 'NOUN', lang: 'FI', meaning: 'cat',
    examples: [{ text: source, source_deck: 'Private deck' }] },
};
const json = (route: Route, body: unknown) => route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
const go = (page: Page, path: string) => page.evaluate(path => { location.hash = `#${path}`; }, path);
async function deliver(page: Page, route: Route, body: unknown): Promise<void> {
  const received = page.waitForResponse(response => response.request() === route.request());
  await json(route, body);
  await received;
  await page.waitForLoadState('networkidle');
}

class Server {
  user: typeof alice | null = alice;
  reviewCard: typeof card & { after?: typeof card } = card;
  async start(page: Page): Promise<void> {
    await page.route('**/api/me*', route => json(route, {
      authenticated: !!this.user, user: this.user,
      dashboard: this.user && { known_count: 0, due_count: 0, new_capacity_today: 1, decks: [] },
      languages: { learning: ['FI'], active: 'FI', stats: {} },
    }));
    await page.route('**/api/parse', route => json(route, parse));
    await page.route('**/api/lemma-states', route => json(route, { states: [] }));
    await page.route('**/api/review/next**', route => this.user === alice ? json(route, this.reviewCard) : route.fulfill({ status: 204 }));
    await page.route('**/api/decks/7', route => json(route, {
      ...parse, id: 7, parse_id: 9, title: 'Private deck', parser: 'custom',
      is_owner: true, is_public: false, created_at: '2026-06-03T12:00:00Z',
    }));
    await page.route('**/api/decks/7/comprehension', route => route.fulfill({ status: 404 }));
    await page.route('**/api/auth/logout', async route => {
      this.user = null;
      await route.fulfill({ status: 200, contentType: 'application/json', body: '{}', headers: { 'Set-Cookie': 'history_view=; Max-Age=0; Path=/' } });
    });
  }
  async open(page: Page, path: string): Promise<void> {
    await this.start(page);
    await page.context().addCookies([{ name: 'history_view', value: 'first', url: 'http://127.0.0.1:8125' }]);
    await page.goto(`/#${path}`);
    await expect(page.locator('#nav-user-email')).toHaveText(alice.email);
  }
  async switch(page: Page, user = bob): Promise<void> {
    this.user = user;
    await page.evaluate(() => {
      document.cookie = 'history_view=second; path=/';
      window.dispatchEvent(new Event('focus'));
    });
    await expect(page.locator('#nav-user-email')).toHaveText(user.email);
  }
}

async function inspect(page: Page): Promise<void> {
  await page.locator('#inspect-text').fill(source);
  await page.locator('#inspect-submit').click();
  await expect(page.locator('#results-page')).toHaveClass(/active/);
  await expect(page.locator('#read-view')).toContainText(source);
}

async function noOldParse(page: Page): Promise<void> {
  await expect(page.locator('#read-view')).not.toContainText(source);
  await expect(page.locator('#word-table-body')).toBeEmpty();
  await expect(page.locator('#inspect-text')).toHaveValue('');
  expect(await page.evaluate(() => sessionStorage.getItem('finnestdb:lastParse:v1'))).toBeNull();
}

test('sign-out in another tab discards an open saved-deck correction draft', async ({ page, context }) => {
  const server = new Server();
  await server.open(page, '/decks/7');
  await page.locator('.correction-btn').first().click();
  await page.locator('#correction-note').fill('Private correction draft');
  const other = await context.newPage();
  await server.start(other);
  await other.goto('/#/languages');
  await other.locator('#nav-signout').click();
  await page.bringToFront();
  await page.evaluate(() => window.dispatchEvent(new Event('focus')));
  await expect(page.locator('#landing-page')).toHaveClass(/active/);
  await expect(page.locator('#correction-modal')).toBeHidden();
  await expect(page.locator('#correction-note')).toHaveValue('');
  await expect(page.locator('#correction-lemma')).toBeEmpty();
});

test('switching logins clears the current Review sentence and deck', async ({ page }) => {
  const server = new Server();
  await server.open(page, '/review');
  await expect(page.locator('#review-card-example')).toContainText(source);
  await server.switch(page);
  await expect(page.locator('#review-card')).toBeHidden();
  await expect(page.locator('#review-page')).not.toContainText(source);
  await expect(page.locator('#review-page')).not.toContainText('Private deck');
});

test('a delayed Review card from the previous login cannot appear under the new email', async ({ page }) => {
  const server = new Server();
  await server.start(page);
  let held: Route | undefined;
  await page.route('**/api/review/next**', route => {
    if (!held) { held = route; return; }
    return route.fulfill({ status: 204 });
  });
  await page.goto('/#/review');
  await expect.poll(() => !!held).toBe(true);
  await server.switch(page);
  await deliver(page, held!, card);
  await expect(page.locator('#review-card')).toBeHidden();
  await expect(page.locator('#review-page')).not.toContainText(source);
});

test('switching logins discards signed-in Inspect results and their refresh cache', async ({ page }) => {
  const server = new Server();
  await server.open(page, '/inspect');
  await inspect(page);
  await server.switch(page);
  await noOldParse(page);
  await page.reload();
  await expect(page.locator('#inspect-page')).toHaveClass(/active/);
  await noOldParse(page);
});

test('a delayed Inspect parse cannot restore the previous login’s source text', async ({ page }) => {
  const server = new Server();
  await server.open(page, '/inspect');
  let held: Route | undefined;
  await page.route('**/api/parse', route => { held = route; });
  await page.locator('#inspect-text').fill(source);
  await page.locator('#inspect-submit').click();
  await expect.poll(() => !!held).toBe(true);
  await server.switch(page);
  await deliver(page, held!, parse);
  await expect(page.locator('#inspect-submit')).toBeEnabled();
  await noOldParse(page);
});

test('a delayed refresh of Inspect learning states cannot restore a previous login’s parse', async ({ page }) => {
  const server = new Server();
  await server.open(page, '/inspect');
  await inspect(page);
  let held: Route | undefined;
  await page.route('**/api/lemma-states', route => { held = route; });
  await page.reload();
  await expect.poll(() => !!held).toBe(true);
  await server.switch(page);
  await deliver(page, held!, { states: [] });
  await noOldParse(page);
});

for (const again of [false, true]) {
  test(`a lost Review answer cannot put the old card back after a ${again ? 'same-learner re-login' : 'learner switch'}`, async ({ page }) => {
    const server = new Server();
    server.reviewCard = { ...card, after: { ...card, card_id: '43' } };
    await server.open(page, '/review');
    let held: Route | undefined;
    await page.route('**/api/review/answer', route => { held = route; });
    await expect(page.locator('#review-card')).toBeVisible();
    // The following card is optimistic until the answer reply is confirmed.
    await page.route('**/api/review/next**', route => route.fulfill({ status: 204 }));
    await page.waitForTimeout(500); // intentional stray-click guard
    await page.locator('[data-review-answer="good"]').click();
    await expect.poll(() => !!held).toBe(true);
    await server.switch(page, again ? alice : bob);
    await held!.abort();
    await page.waitForLoadState('networkidle');
    await expect(page.locator('#review-card')).toBeHidden();
    await expect(page.locator('#review-page')).not.toContainText(source);
  });
}

for (const next of [alice, bob, null]) {
  test(`a closed document’s Inspect cache cannot cross ${next === alice ? 'a fresh login' : next ? 'a learner switch' : 'sign-out'}`, async ({ page }) => {
    const server = new Server();
    await server.open(page, '/inspect');
    await inspect(page);
    // No application code is listening to cookie changes while this document
    // is away. Session storage still belongs to this tab when it comes back.
    await page.goto('about:blank');
    server.user = next;
    await page.context().addCookies([{ name: 'history_view', value: next ? 'second' : '', url: 'http://127.0.0.1:8125' }]);
    await page.goto('/#/results');
    await expect(page.locator(next ? '#inspect-page' : '#landing-page')).toHaveClass(/active/);
    await noOldParse(page);
  });
}

test('a late successful answer cannot advance Review in a fresh login for the same learner', async ({ page }) => {
  const server = new Server();
  await server.open(page, '/review');
  let answer: Route | undefined;
  await page.route('**/api/review/answer', route => { answer = route; });
  await page.locator('[data-review-answer="good"]').click();
  await expect.poll(() => !!answer).toBe(true);
  let loads = 0;
  await page.route('**/api/review/next**', route => {
    loads++;
    return json(route, { ...card, card_id: '99', back: { ...card.back, surface: 'uusi' } });
  });
  await server.switch(page, alice);
  await expect(page.locator('#review-card-surface')).toHaveText('uusi');
  const before = loads;
  await deliver(page, answer!, {});
  expect(loads).toBe(before);
  await expect(page.locator('#review-card-surface')).toHaveText('uusi');
});

test('a delayed EPUB extraction cannot repopulate Inspect after switching learners', async ({ page }) => {
  const server = new Server();
  await server.open(page, '/inspect');
  let held: Route | undefined;
  await page.route('**/api/import/extract', route => { held = route; });
  await page.locator('#inspect-file').setInputFiles({ name: 'private.epub', mimeType: 'application/epub+zip', buffer: Buffer.from('mock EPUB') });
  await expect.poll(() => !!held).toBe(true);
  await server.switch(page);
  await deliver(page, held!, {
    filename: 'private.epub', book_title: 'Private book', text: source,
    char_count: source.length, chapters: [{ title: 'Private chapter', text: source, char_count: source.length }],
  });
  await expect(page.locator('#inspect-loaded')).toBeHidden();
  await expect(page.locator('#inspect-chapters')).toBeEmpty();
  await expect(page.locator('#inspect-file')).toHaveValue('');
  await expect(page.locator('#inspect-text')).toHaveValue('');
});

test('a correction reply from the previous login cannot close a new draft', async ({ page }) => {
  const server = new Server();
  await server.open(page, '/decks/7');
  let held: Route | undefined;
  await page.route('**/api/parse/feedback', route => { held = route; });
  await page.locator('.correction-btn').first().click();
  await page.locator('#correction-note').fill('Old private note');
  await page.locator('#correction-submit').click();
  await expect.poll(() => !!held).toBe(true);
  await server.switch(page);
  await go(page, '/inspect');
  await inspect(page);
  await page.locator('#results-tab-words').click();
  await page.locator('.correction-btn').first().click();
  await page.locator('#correction-note').fill('New draft');
  await deliver(page, held!, {});
  await expect(page.locator('#correction-modal')).toBeVisible();
  await expect(page.locator('#correction-note')).toHaveValue('New draft');
  await expect(page.locator('#correction-submit')).toBeEnabled();
});

test('switching learners discards the loaded EPUB and a chapter tooltip already on screen', async ({ page }) => {
  const server = new Server();
  await server.open(page, '/inspect');
  await page.route('**/api/import/extract', route => json(route, {
    filename: 'private.epub', book_title: 'Private book', text: source,
    char_count: source.length, chapters: [{ title: 'Private chapter', text: source, char_count: source.length }],
  }));
  await page.locator('#inspect-file').setInputFiles({ name: 'private.epub', mimeType: 'application/epub+zip', buffer: Buffer.from('mock EPUB') });
  await page.locator('#inspect-chapters li').hover();
  await expect(page.locator('.portal-tooltip.visible')).toContainText('yksityinen');
  await server.switch(page);
  await expect(page.locator('.portal-tooltip')).toBeEmpty();
  await expect(page.locator('.portal-tooltip')).not.toHaveClass(/visible/);
  await expect(page.locator('#inspect-loaded')).toBeEmpty();
  await expect(page.locator('#inspect-chapters')).toBeEmpty();
  // The form's held book must be gone too, so another submit cannot reuse it.
  let submitted = '';
  await page.route('**/api/parse', route => {
    submitted = route.request().postData() || '';
    return json(route, parse);
  });
  await page.locator('#inspect-text').fill('Uusi teksti.');
  await page.locator('#inspect-submit').click();
  await expect.poll(() => submitted).not.toBe('');
  expect(JSON.parse(submitted)).toMatchObject({ text: 'Uusi teksti.' });
  expect(submitted).not.toContain(source);
});

test('after sign-out a fresh anonymous demo works without reloading the tab', async ({ page }) => {
  const server = new Server();
  await server.open(page, '/inspect');
  await inspect(page);
  await page.locator('#nav-signout').click();
  await expect(page.locator('#landing-page')).toHaveClass(/active/);
  await noOldParse(page);
  await page.locator('#landing-text').fill('Kissa.');
  const demo = page.waitForResponse('**/api/parse');
  await page.locator('#landing-submit').click();
  expect((await demo).status()).toBe(200);
  await expect(page.locator('#results-page')).toHaveClass(/active/);
  await expect(page.locator('#anon-privacy-footer')).toBeVisible();
  await expect(page.locator('#read-view')).toContainText('Kissa.');
  await expect(page.locator('#read-view')).not.toContainText(source);
  await expect(page.locator('#landing-submit')).toBeEnabled();
});
