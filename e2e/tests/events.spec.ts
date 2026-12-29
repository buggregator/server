import { test, expect, Page } from '@playwright/test';
import { triggerExample, clearEvents } from './helpers';

const BUGGREGATOR = 'http://localhost:8000';

/** Open the feed of one type by its entry in the menu. */
async function goToSection(page: Page, path: string) {
  await page.goto(BUGGREGATOR);
  await page.getByRole('navigation', { name: 'Main' }).locator(`a[href="${path}"]`).first().click();
  await expect(page).toHaveURL(new RegExp(`${path}(\\?|$)`));
}

const firstCard = (page: Page) => page.locator('.preview-card').first();

/** Open the page of the newest event. */
async function openFirstEvent(page: Page) {
  await firstCard(page).getByRole('link', { name: 'Open full event' }).click();
  await expect(page).toHaveURL(/\/[0-9a-f-]{32,36}/);
  await expect(page.getByRole('main').getByRole('article')).toBeVisible();
}

/** The file is a real link of the server, and it gives the file. */
async function expectDownloadable(page: Page, api: string) {
  const link = page.getByRole('main').locator('a[href*="/attachments/"]').first();
  await expect(link).toBeVisible();
  const href = (await link.getAttribute('href'))!;
  expect(href).toContain(`${api}/attachments/`);
  const res = await page.request.get(href);
  expect(res.status()).toBe(200);
  expect((await res.body()).length).toBeGreaterThan(0);
}

test.beforeEach(clearEvents);

test('Sentry: an error comes to the feed and has a page', async ({ page }) => {
  await goToSection(page, '/sentry/exceptions');
  await triggerExample('sentry:event');

  await expect(firstCard(page).getByRole('link', { name: 'Error', exact: true })).toBeVisible();
  const title = (await firstCard(page).getByRole('heading').textContent())!.trim();
  await openFirstEvent(page);

  await expect(page.getByRole('heading', { name: 'Error event' })).toBeAttached();
  await expect(page.getByRole('main').getByRole('heading', { name: title }).first()).toBeVisible();
});

test('Ray: a dump comes to the feed and has a page', async ({ page }) => {
  await goToSection(page, '/ray');
  await triggerExample('ray:string');

  await expect(firstCard(page)).toBeVisible();
  await openFirstEvent(page);
  await expect(page.getByRole('heading', { name: 'Ray event' })).toBeAttached();
  await expect(page.getByRole('main').getByRole('article')).toContainText('Here is a random phrase');
});

test('Monolog: a record comes to the feed and has a page', async ({ page }) => {
  await goToSection(page, '/monolog');
  await triggerExample('monolog:error');

  await expect(firstCard(page)).toContainText('ERROR');
  const message = (await firstCard(page).getByRole('heading').textContent())!.trim();
  await openFirstEvent(page);
  await expect(page.getByRole('main').getByText(message).first()).toBeVisible();
});

test('VarDumper: the value is in the feed, not empty', async ({ page }) => {
  await goToSection(page, '/var-dump');
  await triggerExample('var_dump:array');

  await expect(firstCard(page)).toContainText('array:3');
  await expect(firstCard(page)).toContainText('"a" => 4');
});

test('SMTP: a mail has its people, the letter, its facts and a file', async ({ page }) => {
  await goToSection(page, '/smtp');
  await triggerExample('smtp:welcome_mail');

  await expect(firstCard(page).getByRole('heading', { name: 'Welcome Mail' })).toBeVisible();
  await openFirstEvent(page);

  const main = page.getByRole('main');
  await expect(main.getByRole('heading', { name: 'Welcome Mail' })).toBeVisible();
  await expect(main.locator('dt', { hasText: /^From$/ }).locator('+ dd')).toContainText('sender@example.com');
  await expect(main.locator('dt', { hasText: /^To$/ }).locator('+ dd')).toContainText('@');
  for (const section of ['Files', 'Checks', 'Message']) {
    await expect(main.getByRole('heading', { name: section, exact: true })).toBeVisible();
  }

  // The letter itself, in its frame.
  await expect(page.getByRole('tab', { name: 'HTML Preview' })).toHaveAttribute('aria-selected', 'true');
  await expect(page.frameLocator('main iframe').getByText('Debug with Buggregator').first()).toBeVisible();
  await page.getByRole('tab', { name: 'Raw' }).click();
  await expect(main.getByText('Subject: Welcome Mail').first()).toBeVisible();

  await expectDownloadable(page, '/api/smtp');
});

test('Inspector: a transaction comes to the feed and has a page', async ({ page }) => {
  await goToSection(page, '/inspector');
  await triggerExample('inspector:request');

  await expect(firstCard(page)).toBeVisible();
  await openFirstEvent(page);
  await expect(page.getByRole('heading', { name: 'Inspector event' })).toBeAttached();
  await expect(page.getByRole('main').getByRole('article')).toContainText('Where the time went');
});

test('Profiler: the page has the call graph, the flame chart and the top functions', async ({ page }) => {
  await goToSection(page, '/profiler');
  await triggerExample('profiler:report', '/example/call/profiler');

  await expect(firstCard(page).getByRole('heading', { name: 'Simple app' })).toBeVisible();
  await openFirstEvent(page);

  await expect(page.getByRole('tab', { name: 'Call graph' })).toHaveAttribute('aria-selected', 'true');
  await expect(page.getByRole('tabpanel', { name: 'Call graph' })).toContainText('main()');

  await page.getByRole('tab', { name: 'Top functions' }).click();
  const top = page.getByRole('tabpanel', { name: 'Top functions' });
  await expect(top.getByText('Function', { exact: true }).first()).toBeVisible();
  await expect(top).toContainText('Illuminate\\Database');

  await page.getByRole('tab', { name: 'Flame' }).click();
  await expect(page.getByRole('tabpanel', { name: 'Flame' }).locator('canvas')).toBeVisible();
});

test('HTTP dump: the page has the request, its headers, a file and cURL', async ({ page }) => {
  await goToSection(page, '/http-dump');
  await triggerExample('http:post');

  await expect(firstCard(page).getByRole('heading', { name: 'POST /some-path' })).toBeVisible();
  await openFirstEvent(page);

  const main = page.getByRole('main');
  await expect(main.getByRole('heading', { name: 'POST /some-path' })).toBeVisible();
  await expect(main.getByRole('heading', { name: 'Headers', exact: true })).toBeVisible();
  await expect(main.getByRole('heading', { name: 'Files', exact: true })).toBeVisible();
  await expect(main.getByRole('button', { name: 'Copy cURL' })).toBeVisible();
  await expectDownloadable(page, '/api/http-dump');
});

test('SMS: a message shows its gateway, people and text', async ({ page }) => {
  await goToSection(page, '/sms');
  const res = await page.request.post(`${BUGGREGATOR}/sms/twilio`, {
    data: { MessageSid: 'SM-e2e', From: '+1234567890', To: '+0987654321', Body: 'E2E test SMS message' },
  });
  expect(res.ok()).toBe(true);

  for (const text of ['twilio', '+1234567890', '+0987654321', 'E2E test SMS message']) {
    await expect(firstCard(page)).toContainText(text);
  }
});
