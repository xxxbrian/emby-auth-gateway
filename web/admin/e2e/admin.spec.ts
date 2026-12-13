import { test, expect, type APIRequestContext, type Page } from '@playwright/test';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

// Real-backend regression: a fresh gateway (no upstream) started by
// scripts/run-admin-e2e.sh. Browser locale is en-US.
const baseURL = process.env.ADMIN_E2E_BASE || 'http://127.0.0.1:18090';
const email = process.env.ADMIN_E2E_EMAIL || 'admin@test.local';
const password = process.env.ADMIN_E2E_PASSWORD || 'adminpass123';

async function assertBaseReachable(request: APIRequestContext): Promise<void> {
  const res = await request.get('/admin/', { timeout: 5_000 }).catch((err: unknown) => {
    throw new Error(`Admin base URL not reachable at ${baseURL} (${String(err)}). Start the gateway (scripts/run-admin-e2e.sh) or set ADMIN_E2E_BASE.`);
  });
  if (res.status() >= 500) throw new Error(`Admin base URL ${baseURL} returned HTTP ${res.status()}.`);
}

async function fillLogin(page: Page, identity: string, pass: string): Promise<void> {
  await page.goto('/admin/');
  await expect(page.locator('#identity')).toBeVisible();
  await page.fill('#identity', identity);
  await page.fill('#password', pass);
  await page.getByRole('button', { name: 'Sign In' }).click();
}

const anonymous = { cookies: [], origins: [] };
const sessionState = path.join(os.tmpdir(), `eag-admin-e2e-${process.pid}.json`);
fs.writeFileSync(sessionState, JSON.stringify(anonymous)); // replaced by the beforeAll login

// Real sign-in through the form (no stored session).
async function loginFresh(page: Page): Promise<void> {
  await fillLogin(page, email, password);
  await expect(page.getByRole('heading', { name: 'Overview', exact: true })).toBeVisible({ timeout: 10_000 });
}

// Uses the session saved once in beforeAll.
async function login(page: Page): Promise<void> {
  await page.goto('/admin/');
  await expect(page.getByRole('heading', { name: 'Overview', exact: true })).toBeVisible({ timeout: 10_000 });
}

async function noHorizontalOverflow(page: Page): Promise<void> {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow).toBeLessThanOrEqual(1);
}

test.describe.configure({ mode: 'serial' });

test.use({ storageState: sessionState });

test.beforeAll(async ({ request, browser }) => {
  await assertBaseReachable(request);
  const context = await browser.newContext({ baseURL, storageState: anonymous });
  try {
    await loginFresh(await context.newPage());
    await context.storageState({ path: sessionState });
  } finally {
    await context.close();
  }
});

test('login page renders and rejects a wrong password', async ({ browser }) => {
  const context = await browser.newContext({ baseURL, storageState: anonymous });
  const page = await context.newPage();
  await page.goto('/admin/');
  await expect(page.getByRole('heading', { name: 'Sign in' })).toBeVisible();
  await page.fill('#identity', email);
  await page.fill('#password', 'definitely-wrong');
  await page.getByRole('button', { name: 'Sign In' }).click();
  await expect(page.getByTestId('login-error')).toBeVisible();
  await expect(page.getByRole('heading', { name: 'Overview', exact: true })).toHaveCount(0);
  await context.close();
});

test('login reaches Overview without storing credentials', async ({ browser }) => {
  const context = await browser.newContext({ baseURL, storageState: anonymous });
  const page = await context.newPage();
  let token = '';
  page.on('response', async (res) => {
    if (res.url().includes('auth-with-password') && res.ok()) token = ((await res.json()) as { token?: string }).token ?? '';
  });
  await loginFresh(page);
  const stored = await page.evaluate(() => {
    const all: string[] = [];
    for (const s of [localStorage, sessionStorage]) for (let i = 0; i < s.length; i++) all.push(`${s.key(i)}=${s.getItem(s.key(i)!)}`);
    return all;
  });
  expect(token).not.toBe('');
  for (const entry of stored) {
    expect(entry).not.toContain(token);
    expect(entry.toLowerCase()).not.toContain('token');
  }
  await expect(page.getByRole('region', { name: 'Service health' })).toBeVisible();
  await context.close();
});

test('every section is reachable from the navigation', async ({ page }) => {
  await login(page);
  const nav = page.getByRole('navigation', { name: 'Main' }).first();
  for (const [link, heading] of [
    ['Playback', 'Playback'],
    ['Performance', 'Performance'],
    ['Traffic', 'Traffic'],
    ['Users', 'Users'],
    ['System', 'System'],
    ['Overview', 'Overview'],
  ]) {
    await nav.getByRole('link', { name: link, exact: true }).click();
    await expect(page.getByRole('heading', { name: heading, exact: true, level: 1 })).toBeVisible();
  }
});

test('history endpoints answer on a fresh database', async ({ page }) => {
  await login(page);
  for (const path of ['/admin/api/v1/history/metrics', '/admin/api/v1/history/summary', '/admin/api/v1/history/playbacks', '/admin/api/v1/history/streams', '/admin/api/v1/history/status']) {
    const res = await page.request.get(path);
    expect(res.status(), path).toBe(200);
  }
  await page.goto('/admin/#/traffic');
  await expect(page.getByRole('region', { name: 'Requests', exact: true })).toBeVisible();
});

test('create a user, reject a duplicate, then disable and re-enable it', async ({ page }) => {
  await login(page);
  const name = `e2e-${Date.now().toString(36)}`;
  await page.goto('/admin/#/users');
  await page.getByRole('button', { name: 'Create user' }).first().click();
  await page.fill('#username', name);
  await page.fill('#password', 'e2e-password-1');
  await expect(page.locator('#syn_id')).toHaveValue('');
  const created = page.waitForResponse((r) => r.url().endsWith('/admin/api/v1/users') && r.request().method() === 'POST');
  await page.getByRole('dialog').getByRole('button', { name: 'Create user' }).click();
  const res = await created;
  expect(res.status()).toBe(200);
  expect(res.request().postDataJSON()).not.toHaveProperty('synthetic_user_id');
  const body = (await res.json()) as { id: string; username: string; enabled: boolean; synthetic_user_id: string };
  expect(body.username).toBe(name);
  expect(body.enabled).toBe(true);
  expect(body.synthetic_user_id).toMatch(/^[0-9a-f]{32}$/);
  await expect(page.getByRole('link', { name: new RegExp(name) }).first()).toBeVisible();

  await page.getByRole('button', { name: 'Create user' }).first().click();
  await page.fill('#username', name);
  await page.fill('#password', 'e2e-password-1');
  await page.getByRole('dialog').getByRole('button', { name: 'Create user' }).click();
  await expect(page.getByRole('dialog').getByRole('alert')).toContainText(/already exists/i);
  await page.keyboard.press('Escape');

  const search = page.getByRole('searchbox', { name: 'Search users' });
  await search.fill(`${name}-missing`);
  await expect(page.getByText('No users match your search')).toBeVisible();
  await search.fill(body.synthetic_user_id.toUpperCase());
  await page.getByRole('link', { name: new RegExp(name) }).first().click();
  await expect(page.getByRole('heading', { name, level: 1 })).toBeVisible();
  await page.getByRole('button', { name: 'Disable' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Disable' }).click();
  await expect(page.getByText('Disabled', { exact: true }).first()).toBeVisible();
  await page.getByRole('button', { name: 'Enable' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Enable' }).click();
  await expect(page.getByText('Enabled', { exact: true }).first()).toBeVisible();
});

test('save and preview a wildcard access policy', async ({ page }) => {
  await login(page);
  await page.goto('/admin/#/system?tab=policies');
  await expect(page.getByRole('tab', { name: 'Access policies' })).toHaveAttribute('aria-selected', 'true');
  await expect(page.locator('table tbody tr').first()).toBeVisible();

  const policyPath = '/Items/e2e-policy';
  const endpoint = '/admin/api/v1/path-policies';
  await page.getByRole('button', { name: 'Add policy' }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog.getByLabel('Method')).toHaveValue('*');
  await dialog.getByLabel('Path', { exact: true }).fill(policyPath);
  const created = page.waitForResponse((res) => res.url().endsWith(endpoint) && res.request().method() === 'POST');
  await dialog.getByRole('button', { name: 'Save', exact: true }).click();
  const saved = await created;
  expect(saved.request().postDataJSON()).toMatchObject({ method: '*' });
  expect(saved.status()).toBe(200);
  const { id } = (await saved.json()) as { id: string };

  const list = await page.request.get(endpoint);
  expect(list.status()).toBe(200);
  expect((await list.json()).items).toContainEqual(expect.objectContaining({ id, method: '*', path: policyPath.toLowerCase() }));

  await page.fill('#preview_path', `/Emby${policyPath}`);
  await page.getByRole('button', { name: 'Test', exact: true }).click();
  await expect(page.getByRole('status').filter({ hasText: 'Denied' })).toBeVisible();
});

test('unknown and pre-0.12.6 addresses show the not-found page and return home', async ({ page }) => {
  await login(page);
  for (const hash of ['#/buffer?window=1h', '#/activity?tab=transfers', '#/transcoding?job=missing&boot=missing', '#/users/%ZZ']) {
    await page.goto(`/admin/${hash}`);
    await expect(page.getByRole('heading', { name: 'Page not found', level: 1 })).toBeVisible();
  }
  await page.getByRole('link', { name: 'Go to overview' }).click();
  await expect(page.getByRole('heading', { name: 'Overview', exact: true, level: 1 })).toBeVisible();
});

test('language switch loads Chinese on demand and persists across reload', async ({ page }) => {
  await login(page);
  const zhRequest = page.waitForResponse((res) => /\/admin\/assets\/zh-[^/]+\.js$/.test(new URL(res.url()).pathname) && res.status() === 200);
  await page.getByRole('button', { name: 'Switch language' }).click();
  await zhRequest;
  await expect(page.getByRole('heading', { name: '概览', level: 1 })).toBeVisible();
  await page.reload();
  await expect(page.getByRole('heading', { name: '概览', level: 1 })).toBeVisible();
  await page.getByRole('button', { name: '切换语言' }).click();
  await expect(page.getByRole('heading', { name: 'Overview', level: 1 })).toBeVisible();
});

test('phone layout has no horizontal overflow and a bottom tab bar', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await login(page);
  for (const path of ['#/', '#/playback?tab=history', '#/performance', '#/traffic', '#/traffic?tab=logs', '#/users', '#/system', '#/system?tab=routing']) {
    await page.goto(`/admin/${path}`);
    await page.waitForTimeout(400);
    await noHorizontalOverflow(page);
  }
  const tabbar = page.getByRole('navigation', { name: 'Main' }).last();
  await expect(tabbar).toBeVisible();
  await tabbar.getByRole('link', { name: 'Users' }).click();
  await expect(page.getByRole('heading', { name: 'Users', level: 1 })).toBeVisible();
});

test('sign out returns to the login page and ends the session', async ({ page }) => {
  await login(page);
  await page.getByRole('button', { name: 'Account' }).click();
  await page.getByRole('menuitem', { name: 'Sign out' }).click();
  await expect(page.getByRole('heading', { name: 'Sign in' })).toBeVisible();
  await page.reload();
  await expect(page.getByRole('heading', { name: 'Sign in' })).toBeVisible();
  const res = await page.request.get('/admin/api/v1/session');
  expect(res.status()).toBe(401);
});
