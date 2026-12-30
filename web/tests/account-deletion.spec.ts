import { expect, test, type Page } from '@playwright/test';

// Account deletion flow (Languages page → Account section).
//
// The backend (DELETE /api/me) cascades all user data, clears the session
// cookie, and is protected by the same-origin state-changing request guard
// (Origin/Referer must match the request host). These tests mock the API and
// assert the client side of the contract: a deliberate confirm dialog, a safe
// cancel path, the DELETE firing with same-origin guard headers, and the
// signed-out landing on success.

interface DeleteCapture {
  count: number;
  origin: string;
  referer: string;
  owner?: string;
}

// Mocks GET /api/me as a signed-in user and captures DELETE /api/me.
// `deleteStatus` controls the DELETE response so the failure path can be
// exercised with the same mock.
async function mockMeWithDelete(
  page: Page,
  capture: DeleteCapture,
  deleteStatus = 200,
): Promise<void> {
  await page.route('**/api/me*', async (route) => {
    const request = route.request();
    if (request.method() === 'DELETE') {
      capture.count += 1;
      capture.owner = request.headers()['x-learner-id'];
      capture.origin = request.headers()['origin'] ?? '';
      capture.referer = request.headers()['referer'] ?? '';
      if (deleteStatus === 200 || deleteStatus === 202) {
        await route.fulfill({
          status: deleteStatus,
          contentType: 'application/json',
          body: JSON.stringify({ status: deleteStatus === 202 ? 'deleting' : 'deleted' }),
        });
      } else {
        await route.fulfill({ status: deleteStatus, body: 'Database error' });
      }
      return;
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        authenticated: true,
        user: request.headers()['cookie']?.includes('history_view=bob')
          ? { id: 2, email: 'bob@example.com', is_admin: false }
          : { id: 1, email: 'alice@example.com', is_admin: false },
        dashboard: { known_count: 0, due_count: 0, new_capacity_today: 0, decks: [] },
        languages: {
          learning: ['FI', 'ET'],
          active: 'FI',
          stats: { FI: { decks: 0, known_words: 0 }, ET: { decks: 0, known_words: 0 } },
        },
      }),
    });
  });
}

test.describe('Account deletion', () => {
  test('requires confirm, sends guarded DELETE /api/me, lands signed out', async ({ page }) => {
    const capture: DeleteCapture = { count: 0, origin: '', referer: '' };
    await mockMeWithDelete(page, capture);

    await page.goto('/#/languages');
    await expect(page.locator('#languages-page')).toHaveClass(/active/);

    const deleteBtn = page.locator('#account-delete');
    await expect(deleteBtn).toBeVisible();
    // The tooltip wording is the contract: the button itself never deletes.
    await expect(deleteBtn).toHaveAttribute('data-tooltip', /confirm deletion/i);

    // Click → confirmation dialog spells out what is deleted and that it is
    // permanent.
    await deleteBtn.click();
    const dialog = page.locator('#dialog-modal');
    await expect(dialog).not.toHaveClass(/hidden/);
    await expect(dialog).toContainText(/Delete your account\?/i);
    await expect(dialog).toContainText('alice@example.com');
    await expect(dialog).toContainText(/decks/i);
    await expect(dialog).toContainText(/review history/i);
    await expect(dialog).toContainText(/known/i);
    await expect(dialog).toContainText(/cannot be undone/i);

    // Cancel path: dialog dismisses, no DELETE fires, still signed in on the
    // Languages page.
    await page.locator('#dialog-modal-cancel').click();
    await expect(dialog).toHaveClass(/hidden/);
    expect(capture.count).toBe(0);
    await expect(page.locator('#languages-page')).toHaveClass(/active/);

    // Confirm path: DELETE /api/me fires with the same-origin guard headers
    // the backend's allowStateChangingRequest checks (Origin/Referer).
    await deleteBtn.click();
    await expect(dialog).not.toHaveClass(/hidden/);
    await page.locator('#dialog-modal-confirm').click();
    await expect.poll(() => capture.count).toBe(1);
    const expectedOrigin = new URL(page.url()).origin;
    expect(
      capture.origin === expectedOrigin || capture.referer.startsWith(expectedOrigin),
      `DELETE must carry a same-origin Origin or Referer header (origin=${capture.origin}, referer=${capture.referer})`,
    ).toBe(true);

    expect(capture.owner).toBe('1');

    // Success: client state cleared, toast shown, routed to the signed-out
    // landing page.
    await expect(page.locator('body')).toHaveAttribute('data-auth-state', 'anon');
    await expect(page.locator('#landing-page')).toHaveClass(/active/);
    await expect(page.locator('.toast')).toContainText(/account and data have been deleted/i);
  });

  test('failed DELETE shows an error toast and leaves the app usable', async ({ page }) => {
    const capture: DeleteCapture = { count: 0, origin: '', referer: '' };
    await mockMeWithDelete(page, capture, 500);

    await page.goto('/#/languages');
    const deleteBtn = page.locator('#account-delete');
    await deleteBtn.click();
    await expect(page.locator('#dialog-modal')).not.toHaveClass(/hidden/);
    await page.locator('#dialog-modal-confirm').click();
    await expect.poll(() => capture.count).toBe(1);

    // Standard error toast, dialog closed, still signed in on the Languages
    // page with the button re-enabled for a retry.
    await expect(page.locator('.toast.error')).toBeVisible();
    await expect(page.locator('#dialog-modal')).toHaveClass(/hidden/);
    await expect(page.locator('body')).toHaveAttribute('data-auth-state', 'user');
    await expect(page.locator('#languages-page')).toHaveClass(/active/);
    await expect(deleteBtn).toBeEnabled();
  });
});

test('interrupted cleanup signs out without claiming all data is gone', async ({ page }) => {
  const capture: DeleteCapture = { count: 0, origin: '', referer: '' };
  await mockMeWithDelete(page, capture, 202);
  await page.goto('/#/languages');
  await page.locator('#account-delete').click();
  await page.locator('#dialog-modal-confirm').click();
  await expect(page.locator('body')).toHaveAttribute('data-auth-state', 'anon');
  await expect(page.locator('#landing-page')).toHaveClass(/active/);
  await expect(page.locator('.toast')).toContainText(/cleanup.*incomplete/i);
  expect(capture.count).toBe(1);
});

for (const [label, body] of [
  ['expired signed-out reply', '{"authenticated":false}'],
  ['malformed receipt', 'not json'],
  ['wrong status receipt', '{"status":"deleting"}'],
]) {
  test(`does not claim deletion for ${label}`, async ({ page }) => {
    const capture: DeleteCapture = { count: 0, origin: '', referer: '' };
    await mockMeWithDelete(page, capture);
    await page.route('**/api/me', async route => {
      if (route.request().method() === 'DELETE') {
        await route.fulfill({ status: 200, contentType: 'application/json', body });
      } else await route.fallback();
    });
    await page.goto('/#/languages');
    await page.locator('#account-delete').click();
    await page.locator('#dialog-modal-confirm').click();
    await expect(page.locator('.toast.error')).toBeVisible();
    await expect(page.locator('body')).toHaveAttribute('data-auth-state', 'user');
    await expect(page.locator('.toast').filter({ hasText: 'have been deleted' })).toHaveCount(0);
  });
}

test('a login replaced while confirming cannot delete its replacement', async ({ page, context, baseURL }) => {
  const capture: DeleteCapture = { count: 0, origin: '', referer: '' };
  await context.addCookies([{ name: 'history_view', value: 'alice', url: baseURL! }]);
  await mockMeWithDelete(page, capture);
  await page.goto('/#/languages');
  await page.locator('#account-delete').click();
  await page.evaluate(() => {
    document.cookie = 'history_view=bob; Path=/';
    document.getElementById('dialog-modal-confirm')!.click();
  });
  await expect(page.locator('#dialog-modal')).toHaveClass(/hidden/);
  await page.waitForTimeout(100);
  expect(capture.count).toBe(0);
  await expect(page.locator('.toast').filter({ hasText: 'have been deleted' })).toHaveCount(0);
});

for (const status of [200, 202]) {
  test(`a genuine ${status} receipt survives server cookie clearance`, async ({ page, context, baseURL }) => {
    const capture: DeleteCapture = { count: 0, origin: '', referer: '' };
    await context.addCookies([{ name: 'history_view', value: 'alice', url: baseURL! }]);
    await mockMeWithDelete(page, capture, status);
    await page.route('**/api/me', async route => {
      if (route.request().method() !== 'DELETE') return route.fallback();
      await route.fulfill({ status, contentType: 'application/json',
        headers: { 'Set-Cookie': 'history_view=; Max-Age=0; Path=/' },
        body: JSON.stringify({ status: status === 200 ? 'deleted' : 'deleting' }) });
    });
    await page.goto('/#/languages');
    await page.evaluate(() => sessionStorage.setItem('finnestdb:lastParse:v1', 'private Alice text'));
    await page.locator('#account-delete').click();
    await page.locator('#dialog-modal-confirm').click();
    await expect(page.locator('body')).toHaveAttribute('data-auth-state', 'anon');
    expect(await page.evaluate(() => sessionStorage.getItem('finnestdb:lastParse:v1'))).toBeNull();
    await expect(page.locator('.toast')).toContainText(status === 200 ? 'have been deleted' : 'cleanup is incomplete');
  });
}

test('a replacement login while DELETE is in flight keeps its private view', async ({ page, context, baseURL }) => {
  const capture: DeleteCapture = { count: 0, origin: '', referer: '' };
  await context.addCookies([{ name: 'history_view', value: 'alice', url: baseURL! }]);
  await mockMeWithDelete(page, capture);
  let release!: () => void;
  const held = new Promise<void>(resolve => { release = resolve; });
  let deleting = false;
  await page.route('**/api/me', async route => {
    if (route.request().method() !== 'DELETE') return route.fallback();
    deleting = true;
    await held;
    await route.fulfill({ status: 200, contentType: 'application/json', body: '{"status":"deleted"}' });
  });
  await page.goto('/#/languages');
  await page.locator('#account-delete').click();
  await page.locator('#dialog-modal-confirm').click();
  await expect.poll(() => deleting).toBe(true);
  await context.addCookies([{ name: 'history_view', value: 'bob', url: baseURL! }]);
  await page.evaluate(() => window.dispatchEvent(new Event('focus')));
  await expect(page.locator('#nav-user-email')).toHaveText('bob@example.com');
  await page.evaluate(() => sessionStorage.setItem('finnestdb:lastParse:v1', 'private Bob text'));
  const deleted = page.waitForResponse(response => response.request().method() === 'DELETE');
  release();
  await deleted;
  // Flush response continuations before checking the replacement's storage.
  await page.evaluate(() => new Promise(resolve => setTimeout(resolve, 0)));
  expect(await page.evaluate(() => sessionStorage.getItem('finnestdb:lastParse:v1'))).toBe('private Bob text');
  await expect(page.locator('body')).toHaveAttribute('data-auth-state', 'user');
  await expect(page.locator('.toast').filter({ hasText: 'have been deleted' })).toHaveCount(0);
});

test('sign out clears only its own marker after a successful revocation', async ({ page, context, baseURL }) => {
  await context.addCookies([{ name: 'history_view', value: 'alice', url: baseURL! }]);
  await mockMeWithDelete(page, { count: 0, origin: '', referer: '' });
  let fail = true;
  await page.route('**/api/auth/logout', route => {
    expect(route.request().headers()['x-session-view']).toBe('alice');
    return route.fulfill({ status: fail ? 500 : 200, json: { authenticated: false } });
  });
  await page.goto('/#/languages');
  await page.locator('#nav-signout').click();
  await expect(page.locator('.toast')).toContainText('Could not confirm sign-out');
  await expect(page.locator('#nav-signout')).toBeVisible();
  expect(await page.evaluate(() => document.cookie)).toContain('history_view=alice');
  fail = false;
  await page.locator('#nav-signout').click();
  await expect(page.locator('body')).toHaveAttribute('data-auth-state', 'anon');
  expect(await page.evaluate(() => document.cookie)).not.toContain('history_view=');
});

// A visible identity belongs to its confirmed login, even while the cookie
// already points at a replacement. A failed identity check must keep writes
// blocked; otherwise an old tab can revoke or delete the replacement login.
for (const replacement of ['bob', 'alice-again']) {
  for (const action of ['sign out', 'delete account', 'change languages']) {
    test(`cannot ${action} before confirming ${replacement}'s replacement login`, async ({ page, context, baseURL }) => {
      const capture: DeleteCapture = { count: 0, origin: '', referer: '' };
      await context.addCookies([
        { name: 'history_view', value: 'alice', url: baseURL! },
        { name: 'session_token', value: 'alice-token', httpOnly: true, url: baseURL! },
      ]);
      await mockMeWithDelete(page, capture);
      let logoutCount = 0;
      let languageChanges = 0;
      await page.route('**/api/me/languages', route => {
        ++languageChanges;
        return route.fulfill({ json: { learning: ['FI', 'ET'], active: 'ET', stats: {} } });
      });
      await page.route('**/api/auth/logout', route => {
        ++logoutCount;
        expect(route.request().headers()['x-session-view']).toBe(replacement);
        return route.fulfill({ json: { authenticated: false } });
      });
      let mode = 'held';
      let checking = false;
      let release!: () => void;
      const held = new Promise<void>(resolve => { release = resolve; });
      await page.route('**/api/me*', async route => {
        if (route.request().method() !== 'GET'
          || !route.request().headers()['cookie']?.includes(`history_view=${replacement}`)) return route.fallback();
        checking = true;
        if (mode === 'held') await held;
        if (mode !== 'confirmed') return route.fulfill({ status: 503, body: 'Identity check unavailable' });
        return route.fallback();
      });
      await page.goto('/#/languages');
      await expect(page.locator('#nav-user-email')).toHaveText('alice@example.com');
      await context.addCookies([
        { name: 'history_view', value: replacement, url: baseURL! },
        { name: 'session_token', value: `${replacement}-token`, httpOnly: true, url: baseURL! },
      ]);
      await page.evaluate(() => window.dispatchEvent(new Event('focus')));
      await expect.poll(() => checking).toBe(true);
      const attempt = async () => {
        await page.evaluate(action => {
          if (action === 'change languages') {
            document.querySelector<HTMLButtonElement>('[data-set-active="ET"]')!.click();
          } else document.getElementById(action === 'sign out' ? 'nav-signout' : 'account-delete')!.click();
          if (action === 'delete account') document.getElementById('dialog-modal-confirm')!.click();
        }, action);
        // Flush the click continuation and any attempted network request.
        await page.waitForTimeout(100);
        expect(logoutCount).toBe(0);
        expect(capture.count).toBe(0);
        expect(languageChanges).toBe(0);
        await expect(page.locator('body')).toHaveAttribute('data-auth-state', 'user');
        await expect(page.locator('#dialog-modal')).toHaveClass(/hidden/);
      };
      try {
        await attempt();
        const failed = page.waitForResponse(response => response.request().method() === 'GET'
          && new URL(response.url()).pathname === '/api/me' && response.status() === 503);
        mode = 'failed';
        release();
        await failed;
        await page.evaluate(() => new Promise(resolve => setTimeout(resolve, 0)));
        await attempt();
        // A later matching GET confirms the marker and restores normal actions.
        mode = 'confirmed';
        const confirmed = page.waitForResponse(response => response.request().method() === 'GET'
          && new URL(response.url()).pathname === '/api/me' && response.status() === 200);
        await page.evaluate(() => window.dispatchEvent(new Event('focus')));
        await confirmed;
        await expect(page.locator('#nav-user-email')).toHaveText(replacement === 'bob' ? 'bob@example.com' : 'alice@example.com');
        if (action === 'sign out') {
          await page.locator('#nav-signout').click();
          await expect.poll(() => logoutCount).toBe(1);
        } else if (action === 'delete account') {
          await page.locator('#account-delete').click();
          await page.locator('#dialog-modal-confirm').click();
          await expect.poll(() => capture.count).toBe(1);
          expect(capture.owner).toBe(replacement === 'bob' ? '2' : '1');
        } else {
          await page.locator('[data-set-active="ET"]').click();
          await expect.poll(() => languageChanges).toBe(1);
        }
        await expect(page.locator('body')).toHaveAttribute('data-auth-state', action === 'change languages' ? 'user' : 'anon');
      } finally {
        release();
      }
    });
  }
}

// A queued recount can confirm another login before a background tab gets its
// focus/cookie notification. The learner ID stays the same, but old replies
// must not clear that login's private view or report its operation as failed.
for (const action of ['logout', 'delete'] as const) {
  for (const status of [200, 500]) {
    test(`a queued recount protects the same learner's new login from a late ${action} ${status}`, async ({ page, context, baseURL }) => {
      await page.addInitScript(() => {
        // Model a browser without CookieStore while this tab has not yet been
        // focused. All requests and form submissions still use the real app.
        Object.defineProperty(window, 'cookieStore', { value: undefined });
        window.addEventListener('focus', event => event.stopImmediatePropagation(), true);
        document.addEventListener('visibilitychange', event => event.stopImmediatePropagation(), true);
      });
      const other = await context.newPage();
      await mockMeWithDelete(other, { count: 0, origin: '', referer: '' });
      await other.route('**/api/me*', route => route.request().headers()['cookie']?.includes('history_view=')
        ? route.fallback() : route.fulfill({ json: { authenticated: false, user: null } }));
      await other.route('**/api/auth/login', route => route.fulfill({
        headers: { 'Set-Cookie': 'history_view=alice-again; Path=/; SameSite=Lax' },
        json: { authenticated: true, user: { id: 1, email: 'alice@example.com', is_admin: false } },
      }));
      await other.goto('/#/signin');
      await expect(other.locator('#signin-submit')).toBeVisible();
      const oldMarker = 'alice';
      await context.addCookies([{ name: 'history_view', value: oldMarker, url: baseURL! }]);
      await mockMeWithDelete(page, { count: 0, origin: '', referer: '' });
      const heldCounts: Array<() => Promise<void>> = [];
      let holdCounts = false;
      await page.route('**/api/me', async route => {
        if (route.request().method() !== 'GET' || !holdCounts) return route.fallback();
        heldCounts.push(() => route.fallback());
      });
      // Saving through the vocabulary UI queues the recount. Authentication
      // is mocked so this spec neither registers accounts nor uses a shared DB.
      let words: Array<{ lemma: string; pos: string; lang: string }> = [];
      await page.route('**/api/known-words*', async route => {
        if (route.request().method() === 'GET') return route.fulfill({ json: { known_words: words } });
        const saved = route.request().postDataJSON();
        words = [...words, ...saved.words.map((lemma: string) => ({ lemma, pos: 'NOUN', lang: 'FI' }))];
        await route.fulfill({ json: { imported: saved.words.length, already_known: 0, unresolved: [] } });
      });
      let reply!: () => Promise<void>;
      await page.route(action === 'logout' ? '**/api/auth/logout' : '**/api/me', async route => {
        if (route.request().method() !== (action === 'logout' ? 'POST' : 'DELETE')) return route.fallback();
        expect(route.request().headers()['x-session-view']).toBe(oldMarker);
        reply = () => route.fulfill({ status, json: action === 'delete' ? { status: 'deleted' } : {} });
      });
      await page.goto('/#/vocab');
      await expect(page.locator('#nav-user-email')).toHaveText('alice@example.com');
      await expect(page.locator('#stat-known')).toHaveText('0');
      holdCounts = true;
      for (const word of ['kissa', 'koira']) {
        await page.locator('#known-words-input').fill(word);
        await page.locator('#known-words-submit').click();
        await expect(page.locator('#known-words-list')).toContainText(word);
        await expect.poll(() => heldCounts.length).toBe(1);
      }
      await expect(page.locator('#stat-known')).toHaveText('2');
      if (action === 'logout') await page.locator('#nav-signout').click();
      else {
        await page.evaluate(() => { location.hash = '#/languages'; });
        await page.locator('#account-delete').click();
        await page.locator('#dialog-modal-confirm').click();
      }
      await expect.poll(() => !!reply).toBe(true);
      await other.locator('#signin-email').fill('alice@example.com');
      await other.locator('#signin-password').fill('test-only-pass');
      await other.locator('#signin-submit').click();
      await expect(other.locator('#nav-user-email')).toHaveText('alice@example.com');
      const newMarker = (await context.cookies()).find(cookie => cookie.name === 'history_view')!.value;
      expect(newMarker).not.toBe(oldMarker);
      await heldCounts[0]();
      await expect.poll(() => heldCounts.length).toBe(2);
      await heldCounts[1]();
      // The new recount replaces the optimistic counts from the mock save.
      await expect(page.locator('#stat-known')).toHaveText('0');
      await page.evaluate(() => {
        sessionStorage.setItem('finnestdb:lastParse:v1', 'private replacement text');
        document.querySelectorAll('.toast').forEach(toast => toast.remove());
      });
      const received = page.waitForResponse(response => response.request().method() === (action === 'logout' ? 'POST' : 'DELETE')
        && new URL(response.url()).pathname === (action === 'logout' ? '/api/auth/logout' : '/api/me'));
      await reply();
      await received;
      await page.waitForTimeout(100);
      await expect(page.locator('body')).toHaveAttribute('data-auth-state', 'user');
      expect(await page.evaluate(() => sessionStorage.getItem('finnestdb:lastParse:v1'))).toBe('private replacement text');
      expect(await page.locator('.toast').count()).toBe(0);
      expect((await context.cookies()).find(cookie => cookie.name === 'history_view')!.value).toBe(newMarker);
    });
  }
}
