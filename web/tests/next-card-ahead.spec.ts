import { expect, test, type Page, type Route } from '@playwright/test';

// After an answer the next card shows at once: the server named it along with
// the card before. The answer is still on its way then, so the new card cannot
// be used yet, and an answer that was not saved must never look saved.

const json = (body: unknown) => ({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });

type Card = { card_id: string; after?: Card; [field: string]: unknown };

function makeCard(id: string, meaning = 'word'): Card {
  return {
    card_id: id, mode: 'sentence', deck_counts: [['Deck FI', '1']],
    front: { type: 'sentence', text: `Lause ${id}.`, highlight: 'sana' },
    back: { surface: `sana${id}`, lemma: `sana${id}`, pos: 'NOUN', lang: 'FI', meaning, grammar: '', examples: [] },
  };
}

// A small server: a queue per deck and language, and saves that can be held back.
interface Server {
  queues: Record<string, Card[]>;
  saved: string[];
  names: boolean;     // false: an older server, which does not name the next card
  hold: boolean;      // keep saves waiting until release()
  held: Array<() => Promise<void>>;
  refuse: number;     // answer saves with this status
  loads: number;
}

async function openReview(page: Page): Promise<Server> {
  const server: Server = {
    queues: { FI: ['1', '2', '3', '4', '5'].map(id => makeCard(id)), ET: ['31', '32'].map(id => makeCard(id)), deck2: ['21', '22'].map(id => makeCard(id)) },
    saved: [], names: true, hold: false, held: [], refuse: 0, loads: 0,
  };
  await page.route('**/api/me*', (route) => route.fulfill(json({
    authenticated: true,
    user: { id: 1, email: 'alice@example.com', is_admin: false },
    dashboard: { known_count: 1, due_count: 9, new_capacity_today: 5, decks: [{ id: 2, title: 'Deck 2', lang: 'FI', known: 1, unique: 10, due: 9 }] },
    languages: { learning: ['FI', 'ET'], active: 'FI', stats: {} },
  })));
  await page.route('**/api/me/languages', (route) => route.fulfill(json({ learning: ['FI', 'ET'], active: route.request().postDataJSON().active, stats: {} })));
  await page.route('**/api/auth/logout', (route) => route.fulfill(json({})));
  await page.route('**/api/review/next**', async (route) => {
    server.loads++;
    const params = new URL(route.request().url()).searchParams;
    const [card, after] = server.queues[params.get('deck_id') ? 'deck2' : params.get('lang')!];
    if (!card) return route.fulfill({ status: 204 });
    await route.fulfill(json(after && server.names ? { ...card, after } : card));
  });
  const save = async (route: Route) => {
    const finish = async () => {
      if (server.refuse) return route.fulfill({ status: server.refuse, body: 'Could not save' });
      const { card_id, rating } = route.request().postDataJSON();
      server.saved.push(`${card_id} ${rating ?? 'mark'}`);
      for (const key of Object.keys(server.queues)) {
        server.queues[key] = server.queues[key].filter(c => c.card_id !== String(card_id));
      }
      await route.fulfill(json({}));
    };
    if (server.hold) server.held.push(finish);
    else await finish();
  };
  await page.route('**/api/review/answer', save);
  await page.route('**/api/card/*', save);
  await page.goto('/#/review');
  await expect(word(page)).toHaveText('sana1');
  return server;
}

const word = (page: Page) => page.locator('#review-card-surface');
const good = (page: Page) => page.locator('[data-review-answer="good"]');
const savingLine = (page: Page) => page.locator('.review-saving');

test('the next card shows while the answer is still being saved, and can be answered once it is', async ({ page }) => {
  const server = await openReview(page);
  server.hold = true;
  await good(page).click();
  await expect(word(page)).toHaveText('sana2');
  expect(server.saved).toEqual([]);
  for (const button of await page.locator('#review-card .btn').all()) await expect(button).toBeDisabled();
  await expect(savingLine(page)).toBeHidden(); // no word about a save of normal length
  await expect(savingLine(page)).toBeVisible({ timeout: 3000 });

  // The learner has started reading: a selection must survive the confirmation.
  await word(page).selectText();
  await server.held.shift()!();
  await expect(good(page)).toBeEnabled();
  await expect(savingLine(page)).toBeHidden();
  expect(await page.evaluate(() => getSelection()!.toString())).toBe('sana2');

  await good(page).click();
  await expect(word(page)).toHaveText('sana3'); // at once again: the reply named it
  expect(server.saved).toEqual(['1 good']);
  await server.held.shift()!();
  await expect(good(page)).toBeEnabled();
  expect(server.saved).toEqual(['1 good', '2 good']);
});

test('nothing can be done to the next card before the answer is saved', async ({ page }) => {
  const server = await openReview(page);
  let flags = 0;
  await page.route('**/api/parse/feedback', (route) => { flags++; return route.fulfill(json({})); });
  server.hold = true;
  await good(page).click();
  await expect(word(page)).toHaveText('sana2');
  await page.waitForTimeout(600); // past the pause that stops a double click
  await expect(good(page)).toBeFocused();
  await page.keyboard.press('Enter');
  for (const id of ['review-mark-known', 'review-mark-ignored', 'review-flag', 'review-skip']) {
    await page.locator(`#${id}`).evaluate((el: HTMLElement) => el.click());
  }
  await page.waitForTimeout(200);
  await expect(word(page)).toHaveText('sana2');
  expect(server.held).toHaveLength(1);
  expect(server.loads).toBe(1);
  expect(flags).toBe(0);
});

test('a double click answers one card when the next one shows at once', async ({ page }) => {
  const server = await openReview(page);
  const box = (await good(page).boundingBox())!;
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await page.mouse.down();
  await page.mouse.up();
  await expect(good(page)).toBeEnabled(); // saved already: a fast line
  await page.mouse.down({ clickCount: 2 });
  await page.mouse.up({ clickCount: 2 });
  await page.waitForTimeout(600);
  expect(server.saved).toEqual(['1 good']);
  await expect(word(page)).toHaveText('sana2');
});

for (const [name, status] of [['that the server refuses', 500], ['after the session ended', 401]] as const) {
  test(`an answer ${name} brings its card back, to be answered again`, async ({ page }) => {
    const server = await openReview(page);
    server.hold = true;
    server.refuse = status;
    await good(page).click();
    await expect(word(page)).toHaveText('sana2');
    await server.held.shift()!();
    await expect(word(page)).toHaveText('sana1');
    await expect(page.locator('.toast.error')).toContainText('Could not save');
    await expect(good(page)).toBeEnabled();

    server.hold = false;
    server.refuse = 0;
    await page.waitForTimeout(600);
    await good(page).click();
    await expect(word(page)).toHaveText('sana2');
    await expect(good(page)).toBeEnabled();
    expect(server.saved).toEqual(['1 good']);
  });
}

test('the server decides: another card, a changed card or no card replaces the one shown ahead', async ({ page }) => {
  const server = await openReview(page);
  server.queues.FI.splice(1, 1); // marked known on another device
  await good(page).click();
  await expect(word(page)).toHaveText('sana3');
  await expect(good(page)).toBeEnabled();

  server.queues.FI[1] = makeCard('4', 'a better translation');
  await page.waitForTimeout(600);
  await good(page).click();
  await expect(page.locator('#review-card-meaning')).toHaveText('a better translation');
  await expect(good(page)).toBeEnabled();

  server.queues.FI.splice(1);
  await page.waitForTimeout(600);
  await good(page).click();
  await expect(page.locator('#review-empty')).toBeVisible();
  await expect(page.locator('#review-card')).toBeHidden();
  expect(server.saved).toEqual(['1 good', '3 good', '4 good']);
});

test('the last card of the queue waits for the server, as does every card of an older server', async ({ page }) => {
  const server = await openReview(page);
  server.names = false;
  await good(page).click();
  await expect(good(page)).toBeEnabled(); // card 2, from a reply that names nothing
  await page.waitForTimeout(600);
  server.hold = true;
  await good(page).click();
  await page.waitForTimeout(200);
  await expect(word(page)).toHaveText('sana2');
  await server.held.shift()!();
  await expect(word(page)).toHaveText('sana3');
  expect(server.saved).toEqual(['1 good', '2 good']);
});

test('changing the deck or the language during a save shows a card from there', async ({ page }) => {
  const server = await openReview(page);
  server.hold = true;
  await good(page).click();
  await expect(word(page)).toHaveText('sana2');
  await page.locator('#review-deck-filter').selectOption('2');
  await expect(word(page)).toHaveText('sana21');
  await expect(good(page)).toBeEnabled();
  await server.held.shift()!();
  await expect.poll(() => server.loads).toBe(3);
  await expect(word(page)).toHaveText('sana21');

  await page.waitForTimeout(600);
  server.refuse = 500;
  await good(page).click();
  await expect(word(page)).toHaveText('sana22');
  await page.locator('#nav-language-toggle').click();
  await page.locator('#nav-language-menu [data-lang="ET"]').click();
  await expect(word(page)).toHaveText('sana31');
  await server.held.shift()!();
  await expect(page.locator('.toast.error')).toBeVisible(); // told, but not pulled back
  await expect(word(page)).toHaveText('sana31');
});

test('the card named for one deck is not shown after changing to another', async ({ page }) => {
  const server = await openReview(page);
  let late: Route | undefined;
  await page.route('**/api/review/next?*deck_id=2*', (route) => { late = route; });
  await page.locator('#review-deck-filter').selectOption('2');
  await expect.poll(() => late !== undefined).toBe(true);
  server.hold = true;
  await good(page).click();
  await page.waitForTimeout(200);
  await expect(word(page)).toHaveText('sana1');
});

test('leaving the review during a save, or signing out, leaves nothing behind', async ({ page }) => {
  const server = await openReview(page);
  server.hold = true;
  await good(page).click();
  await expect(word(page)).toHaveText('sana2');
  await page.evaluate(() => { location.hash = '#/decks'; });
  await server.held.shift()!();
  await expect.poll(() => server.loads).toBe(2);
  await page.evaluate(() => { location.hash = '#/review'; });
  await expect(word(page)).toHaveText('sana2');
  await expect(good(page)).toBeEnabled();

  await page.waitForTimeout(600);
  await good(page).click();
  await expect(word(page)).toHaveText('sana3');
  await page.locator('#nav-signout').click();
  await expect(page.locator('#landing-page')).toHaveClass(/active/);
  await server.held.shift()!();
  await page.waitForTimeout(200);
  await expect(page.locator('#landing-page')).toHaveClass(/active/);
  expect(server.saved).toEqual(['1 good', '2 good']);
});

test('marking a card known still waits for the server, which may skip what was named', async ({ page }) => {
  const server = await openReview(page);
  server.hold = true;
  await page.locator('#review-mark-known').click();
  await page.waitForTimeout(200);
  await expect(word(page)).toHaveText('sana1');
  server.queues.FI.splice(1, 1); // card 2 was another form of the same word
  await server.held.shift()!();
  await expect(word(page)).toHaveText('sana3');
});

test('retrying a lost answer identifies the same action, but the next card has its own', async ({ page }) => {
  await openReview(page);
  const keys: string[] = [];
  await page.route('**/api/review/answer', async route => {
    keys.push(route.request().headers()['idempotency-key']);
    if (keys.length === 1) return route.abort();
    return route.fallback();
  });
  await good(page).click();
  await expect(page.locator('.toast.error')).toBeVisible();
  await expect(word(page)).toHaveText('sana1');
  await page.waitForTimeout(600); // past the double-click guard
  await good(page).click();
  await expect(word(page)).toHaveText('sana2');
  await expect(good(page)).toBeEnabled();
  await page.waitForTimeout(600);
  await good(page).click();
  await expect(word(page)).toHaveText('sana3');
  await expect(good(page)).toBeEnabled();
  expect(keys[0]).toBeTruthy();
  expect(keys[1]).toBe(keys[0]);
  expect(keys[2]).not.toBe(keys[0]);
});
