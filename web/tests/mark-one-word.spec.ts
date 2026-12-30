import { expect, test, type Locator, type Page, type Route } from '@playwright/test';

// Marking a word redraws only that word. Each test marks words, then forces a
// full redraw and expects exactly the same HTML, so the quick path can never
// show something the full one would not. The other rows must keep their DOM
// nodes: rebuilding them all froze big decks for about a second per click.

const sentence = 'Kissa näki kissan. Koira juoksee ja koira nukkuu. Pihalla kasvaa kuusi.';

const words = [
  { lemma: 'kissa', pos: 'NOUN', forms: ['Kissa'], count: 1, gloss: 'cat', grammar_label: 'Nominative', example_sentence: 'Kissa näki kissan.' },
  // The same lemma and part of speech on a second row.
  { lemma: 'kissa', pos: 'NOUN', forms: ['kissan'], count: 1, gloss: 'cat', grammar_label: 'Genitive' },
  { lemma: 'koira', pos: 'NOUN', forms: ['Koira', 'koira'], count: 2, gloss: 'dog', example_sentence: 'Koira juoksee ja koira nukkuu.' },
  { lemma: 'juosta', pos: 'VERB', forms: ['juoksee'], count: 1, gloss: 'to run', learning_state: 'known' },
  { lemma: 'nukkua', pos: 'VERB', forms: ['nukkuu'], count: 1, gloss: 'to sleep', learning_state: 'ignored' },
  { lemma: 'kuusi', pos: 'NUM', forms: ['kuusi'], count: 1, gloss: 'six', example_sentence: 'Pihalla kasvaa kuusi.' },
  // Same lemma, other part of speech: must not follow kuusi NUM.
  { lemma: 'kuusi', pos: 'NOUN', forms: ['kuusi'], count: 1, gloss: 'spruce' },
  { lemma: `rock'n"roll <b>&`, pos: 'NOUN', forms: ['kasvaa'], count: 1, gloss: 'awkward to escape' },
];

const ambiguous = [{
  surface: 'kuusi',
  example: 'Pihalla kasvaa kuusi.',
  candidates: [
    { lemma: 'kuusi', pos: 'NUM', gloss: 'six', source: 'dict' },
    { lemma: 'kuusi', pos: 'NOUN', gloss: 'spruce', source: 'fst' },
  ],
}, {
  surface: 'kasvaa',
  example: 'Pihalla kasvaa kuusi.',
  candidates: [
    { lemma: `rock'n"roll <b>&`, pos: 'NOUN', gloss: 'awkward to escape', source: 'dict' },
    { lemma: 'kasvaa', pos: 'VERB', gloss: 'to grow', source: 'fst' },
  ],
}];

const ok = (route: Route, body: unknown = {}) =>
  route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });

async function openResults(page: Page, tab: 'words' | 'read'): Promise<void> {
  await page.route('**/api/me*', (route) => ok(route, {
    authenticated: true,
    user: { id: 1, email: 'alice@example.com', is_admin: false },
    dashboard: { known_count: 0, due_count: 0, new_capacity_today: 5, decks: [] },
    languages: { learning: ['FI', 'ET'], active: 'FI', stats: { FI: { decks: 0, known_words: 0 }, ET: { decks: 0, known_words: 0 } } },
  }));
  await page.route('**/api/parse', (route) => ok(route, {
    lang: 'FI', total_tokens: 11, parse_duration_ms: 5, words, ambiguous_surfaces: ambiguous,
  }));
  await page.route('**/api/lemma-state', (route) => ok(route));
  // No click redraws every view any more, so hand the page's own full redraw to the tests.
  await page.route('**/app.js*', async (route) => {
    const response = await route.fetch();
    await route.fulfill({ response, body: `${await response.text()}\nwindow.fullRedraw = () => { refreshResultsViews(); renderReadView(state.currentResults); };` });
  });

  await page.goto('/#/inspect');
  await page.locator('#inspect-text').fill(sentence);
  await page.getByRole('button', { name: 'Parse text' }).click();
  await expect(page.locator('#results-page')).toHaveClass(/active/);
  await forceFullRedraw(page); // ends the coverage bar's entrance animation
  await page.locator(`#results-tab-${tab}`).click();
}

const forceFullRedraw = (page: Page) => page.evaluate(() => (window as any).fullRedraw());

const views = (page: Page) => page.evaluate(() =>
  Object.fromEntries(['word-table-body', 'read-text', 'coverage-reveal', 'results-help'].map(
    (id) => [id, document.getElementById(id)!.innerHTML])));

// Remember today's nodes; after a mark, only a quick redraw leaves them in the page.
async function rememberNodes(page: Page): Promise<void> {
  await page.evaluate(() => {
    (window as any).kept = [...document.querySelectorAll('#word-table-body tr, #word-table-body button, #read-text .read-token')];
  });
}
const replacedNodes = (page: Page) =>
  page.evaluate(() => (window as any).kept.filter((node: Element) => !node.isConnected).length);

async function expectSameAsFullRedraw(page: Page): Promise<void> {
  expect(await replacedNodes(page), 'rows or tokens that were rebuilt').toBe(0);
  const quick = await views(page);
  await forceFullRedraw(page);
  const all = await page.evaluate(() => (window as any).kept.length);
  expect(await replacedNodes(page), 'the full redraw must really rebuild everything').toBe(all);
  expect(quick).toEqual(await views(page));
  await rememberNodes(page);
}

const row = (page: Page, form: string): Locator =>
  page.locator('#word-table-body tr.word-row').filter({ has: page.locator(`.correction-btn[data-surface="${form}"]`) });
const known = (page: Page, form: string) => row(page, form).locator('.word-pill-known');
const ignore = (page: Page, form: string) => row(page, form).locator('.word-icon-ignore');
const token = (page: Page, text: string) => page.locator('#read-text .read-token', { hasText: new RegExp(`^${text}$`) });
// A second click on the same word this soon counts as a double click and is ignored.
const afterDoubleClickPause = (page: Page) => page.waitForTimeout(450);
const settled = (page: Page) => expect(page.locator('#word-table-body [data-lemma-status]:disabled')).toHaveCount(0);

test('known and ignore, on and off, match a full redraw and leave the other rows alone', async ({ page }) => {
  await openResults(page, 'words');
  await rememberNodes(page);

  // Only this inflection and its tokens become known. Ignore still applies to both.
  await known(page, 'Kissa').click();
  await expect(known(page, 'Kissa')).toHaveText('Known');
  await expect(known(page, 'kissan')).toHaveText('Unknown');
  await expect(known(page, 'Kissa')).toHaveAttribute('data-tooltip', 'Mark as unknown');
  await expect(token(page, 'Kissa')).toHaveClass(/is-known/);
  await expect(token(page, 'kissan')).toHaveClass(/is-new/);
  await settled(page);
  await expectSameAsFullRedraw(page);

  // Known straight to ignored: both buttons of the row change.
  await afterDoubleClickPause(page);
  await ignore(page, 'kissan').click();
  await expect(ignore(page, 'Kissa')).toHaveAttribute('aria-label', 'Stop ignoring');
  await expect(known(page, 'Kissa')).toHaveText('Unknown');
  await settled(page);
  await expectSameAsFullRedraw(page);

  // Back to unknown, from each of the two states.
  await ignore(page, 'nukkuu').click();
  await expect(ignore(page, 'nukkuu')).toHaveAttribute('data-tooltip', 'Ignore all forms of this meaning');
  await known(page, 'juoksee').click();
  await expect(known(page, 'juoksee')).toHaveText('Unknown');
  await settled(page);
  await expectSameAsFullRedraw(page);

  // The other part of speech and a lemma full of markup.
  await page.locator('#word-table-body .word-pill-known[data-lemma="kuusi"][data-pos="NUM"]').click();
  await known(page, 'kasvaa').click();
  await expect(known(page, 'kasvaa')).toHaveText('Known');
  await expect(page.locator('#word-table-body .word-pill-known[data-lemma="kuusi"][data-pos="NOUN"]')).toHaveText('Unknown');
  await settled(page);
  await expectSameAsFullRedraw(page);
});

test('the new color shows at once instead of fading over many repaints', async ({ page }) => {
  await openResults(page, 'words');
  await known(page, 'Koira').click();
  await expect(known(page, 'Koira')).toHaveText('Known');
  await afterDoubleClickPause(page);
  // Stopped on the frame of the change, no color transition may be running.
  const fades = await page.evaluate(() => new Promise<number>((resolve) => {
    const button = document.querySelector<HTMLElement>('.word-pill-known[data-lemma="koira"]')!;
    new MutationObserver((_, seen) => {
      if (button.classList.contains('is-active')) return;
      seen.disconnect();
      resolve(button.getAnimations().length);
    }).observe(button, { attributes: true });
    button.click();
  }));
  expect(fades).toBe(0);
});

test('a save in progress disables only that word, and a second click sends nothing', async ({ page }) => {
  await openResults(page, 'words');
  await rememberNodes(page);
  let saves = 0;
  let finish: () => void = () => {};
  const held = new Promise<void>((resolve) => { finish = resolve; });
  await page.route('**/api/lemma-state', async (route) => { saves++; await held; await ok(route); });

  await known(page, 'Kissa').click();
  await expect(page.locator('#word-table-body [data-lemma-status]:disabled')).toHaveCount(4); // two rows, two buttons each
  await expect(known(page, 'kissan')).toBeDisabled();
  await expect(known(page, 'Kissa')).toHaveText('Unknown');
  await known(page, 'kissan').dispatchEvent('click');
  await expectSameAsFullRedraw(page);

  finish();
  await expect(known(page, 'Kissa')).toHaveText('Known');
  await settled(page);
  expect(saves).toBe(1);
  await expectSameAsFullRedraw(page);
});

for (const [name, fail] of [
  ['refused by the server', (route: Route) => route.fulfill({ status: 500, body: 'no luck' })],
  ['cut off by the network', (route: Route) => route.abort('connectionreset')],
  ['refused because the session ended', (route: Route) => route.fulfill({ status: 401, body: 'sign in again' })],
] as const) {
  test(`a save ${name} leaves the old state and a working button`, async ({ page }) => {
    await openResults(page, 'words');
    await rememberNodes(page);
    await page.route('**/api/lemma-state', fail);
    await known(page, 'Koira').click();
    await expect(page.locator('.toast').last()).toBeVisible();
    await expect(known(page, 'Koira')).toBeEnabled();
    await expect(known(page, 'Koira')).toHaveText('Unknown');
    await expectSameAsFullRedraw(page);

    await page.route('**/api/lemma-state', (route) => ok(route));
    await afterDoubleClickPause(page);
    await known(page, 'Koira').click();
    await expect(known(page, 'Koira')).toHaveText('Known');
    await settled(page);
    await expectSameAsFullRedraw(page);
  });
}

test('a sorted and filtered table keeps its order and rows', async ({ page }) => {
  await openResults(page, 'words');
  await page.locator('.sort-btn[data-sort="lemma"]').click();
  await page.locator('.pos-filter-chip[data-filter="NOUN"]').click();
  await rememberNodes(page);
  const order = await page.locator('#word-table-body .lemma-side').allTextContents();

  await known(page, 'Koira').click();
  await ignore(page, 'kissan').click();
  await expect(known(page, 'Koira')).toHaveText('Known');
  await expect(ignore(page, 'Kissa')).toHaveAttribute('aria-label', 'Stop ignoring');
  await settled(page);
  expect(await page.locator('#word-table-body .lemma-side').allTextContents()).toEqual(order);
  await expectSameAsFullRedraw(page);

  // Rows hidden by the filter show the new state when it is lifted.
  await page.locator('.pos-filter-chip[data-filter="VERB"]').click();
  await page.locator('.pos-filter-chip[data-filter="all"]').click();
  await expect(known(page, 'Koira')).toHaveText('Known');
});

test('an open example stays open, and an open meanings panel follows the mark', async ({ page }) => {
  await openResults(page, 'words');
  await row(page, 'Koira').locator('.example-toggle').click();
  await known(page, 'Kissa').click();
  await known(page, 'Koira').click();
  await expect(known(page, 'Koira')).toHaveText('Known');
  await settled(page);
  await expect(row(page, 'Koira').locator('.example-text')).toBeVisible();

  await page.locator('.ambiguity-chip').first().click();
  const six = page.locator('#word-table-body .ambiguity-candidate[data-pos="NUM"]').first();
  await expect(six).not.toHaveClass(/is-known/);
  await page.locator('#word-table-body .word-pill-known[data-lemma="kuusi"][data-pos="NUM"]').click();
  await expect(six).toHaveClass(/is-known/);
  await expect(six.locator('.ambiguity-know-btn')).toHaveText(/You know this meaning/);
});

test('keyboard: Tab goes on from the button that was pressed', async ({ page }) => {
  await openResults(page, 'words');
  await known(page, 'Koira').focus();
  await page.keyboard.press('Space');
  await expect(known(page, 'Koira')).toHaveText('Known');
  await settled(page);
  await page.keyboard.press('Tab');
  await expect(ignore(page, 'Koira')).toBeFocused();
});

test('marks made in the Read view recolor only that word and match a full redraw', async ({ page }) => {
  await openResults(page, 'read');
  await rememberNodes(page);
  const coverage = page.locator('#coverage-reveal');
  const before = await coverage.innerText();

  await token(page, 'koira').click();
  await page.locator('#read-popover [data-read-action="study"]').click();
  await expect(token(page, 'koira')).toHaveClass(/is-learning/);
  await expectSameAsFullRedraw(page);

  await page.locator('#read-popover [data-read-action="known"]').click();
  await expect(token(page, 'Koira')).toHaveClass(/is-known/);
  await expect(page.locator('#read-popover [data-read-action="known"]')).toHaveText(/Known/);
  await expect(token(page, 'kissan')).toHaveClass(/is-new/);
  expect(await coverage.innerText()).not.toBe(before);
  await expectSameAsFullRedraw(page);

  await afterDoubleClickPause(page);
  await page.locator('#read-popover [data-read-action="ignore"]').click();
  await expect(token(page, 'Koira')).toHaveClass(/is-neutral/);
  await expectSameAsFullRedraw(page);
  await page.locator('#read-popover-close').click();

  // One meaning of a homograph, from its panel in the popover.
  await token(page, 'kuusi').click();
  await page.locator('#read-popover .ambiguity-candidate[data-pos="NUM"] .ambiguity-know-btn').click();
  await expect(page.locator('#read-popover .ambiguity-candidate[data-pos="NUM"]')).toHaveClass(/is-known/);
  await expect(token(page, 'kuusi')).toHaveClass(/is-known/);
  await expectSameAsFullRedraw(page);
});

test('choosing a meaning in the Read view recolors only that word and matches a full redraw', async ({ page }) => {
  await openResults(page, 'read');
  await rememberNodes(page);

  await expect(token(page, 'kasvaa')).toHaveClass(/is-new/);
  await token(page, 'kasvaa').click();
  const study = page.locator('#read-popover .ambiguity-candidate[data-pos="NOUN"] [data-ambiguity-action="study"]');
  await study.click();
  await expect(token(page, 'kasvaa')).toHaveClass(/is-learning/);
  await expect(study).toHaveText(/Selected to study/);
  await expect(token(page, 'kissan')).toHaveClass(/is-new/);
  await expectSameAsFullRedraw(page);
  await page.locator('#read-popover-close').click();

  await token(page, 'kuusi').click();
  await page.locator('#read-popover .ambiguity-candidate[data-pos="NUM"] [data-ambiguity-action="notsure"]').click();
  await expect(page.locator('#read-popover .ambiguity-candidate[data-pos="NUM"] [data-ambiguity-action="study"]')).toHaveText(/Selected to study/);
  await expectSameAsFullRedraw(page);
});
