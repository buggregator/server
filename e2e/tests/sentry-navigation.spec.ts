import { test, expect, Page } from '@playwright/test';
import { triggerExample, clearEvents, sendLogs, sendTrace, waitForEvents } from './helpers';

const BUGGREGATOR = 'http://localhost:8000';
const ERROR = { type: 'RuntimeException', value: 'Payment gateway connection refused' };

const card = (page: Page) => page.locator('.preview-card').first();
const tabs = (page: Page) => page.getByRole('navigation', { name: 'Sentry' });
const traceCards = (page: Page) => page.locator('.trace-card');

async function goToSentry(page: Page): Promise<void> {
  await page.goto(BUGGREGATOR);
  await page.getByRole('navigation', { name: 'Main' }).getByRole('link', { name: /^Sentry/ }).click();
  await expect(page).toHaveURL(/\/sentry\/exceptions/);
}

test.describe('Exceptions', () => {
  test.beforeAll(async () => {
    await clearEvents();
    await sendTrace(ERROR);
    await sendTrace(ERROR);
    await triggerExample('sentry:event');
    await waitForEvents(3);
  });

  test('the menu opens the timeline, with the tabs of Sentry', async ({ page }) => {
    await goToSentry(page);
    for (const tab of ['Exceptions', 'Traces', 'Logs']) {
      await expect(tabs(page).getByRole('link', { name: new RegExp(`^${tab}`) })).toBeVisible();
    }
    await expect(page.getByRole('button', { name: 'Timeline' })).toHaveAttribute('aria-pressed', 'true');
    await expect(page.locator('.preview-card')).toHaveCount(3);
  });

  test('a card names an error and opens its page', async ({ page }) => {
    await goToSentry(page);
    const own = page.locator('.preview-card').filter({ hasText: ERROR.value }).first();
    await expect(own.getByRole('link', { name: 'Error', exact: true })).toBeVisible();
    await own.getByRole('link', { name: ERROR.type }).click();

    await expect(page).toHaveURL(/\/sentry\/(event\/)?[0-9a-f-]{32,36}/);
    await expect(page.getByRole('main').getByRole('heading', { name: ERROR.type }).first()).toBeVisible();
    await expect(page.getByRole('main').getByText(ERROR.value).first()).toBeVisible();
  });

  test('«Open full event» opens the page too', async ({ page }) => {
    await goToSentry(page);
    await card(page).getByRole('link', { name: 'Open full event' }).click();
    await expect(page.getByRole('heading', { name: 'Error event' })).toBeAttached();
    await expect(page.getByRole('main').getByRole('article')).toBeVisible();
  });

  test('Grouped shows equal errors as one, Timeline brings the cards back', async ({ page }) => {
    await goToSentry(page);
    await page.getByRole('button', { name: 'Grouped' }).click();
    await expect(page.getByRole('main').getByText(ERROR.type)).toHaveCount(1);
    await expect(page.locator('.preview-card')).toHaveCount(0);

    await page.getByRole('button', { name: 'Timeline' }).click();
    await expect(page.locator('.preview-card')).toHaveCount(3);
  });
});

test.describe('Traces', () => {
  let traceId = '';
  test.beforeAll(async () => {
    await clearEvents();
    await sendTrace();
    traceId = await sendTrace(ERROR);
    await waitForEvents(1);
  });

  test('the tab lists the traces and leads back to the exceptions', async ({ page }) => {
    await goToSentry(page);
    await tabs(page).getByRole('link', { name: /^Traces/ }).click();
    await expect(page).toHaveURL(/\/sentry\/traces/);
    await expect(traceCards(page)).toHaveCount(2);
    await expect(page.getByRole('group', { name: 'Traces view' }).getByRole('button', { name: 'Map' })).toBeVisible();

    await tabs(page).getByRole('link', { name: /^Exceptions/ }).click();
    await expect(page).toHaveURL(/\/sentry\/exceptions/);
  });

  test('a trace opens with its request and its spans', async ({ page }) => {
    await page.goto(`${BUGGREGATOR}/sentry/traces`);
    await traceCards(page).filter({ hasText: 'error' }).first().click();
    await expect(page).toHaveURL(new RegExp(`/sentry/traces/${traceId}`));

    const main = page.getByRole('main');
    await expect(main.getByRole('heading', { name: 'POST /api/checkout' })).toBeVisible();
    await expect(main.getByText('INSERT INTO orders').first()).toBeVisible();
    await page.getByRole('tab', { name: 'Waterfall' }).click();
    await expect(main.getByText('POST https://payment.example.com/charge').first()).toBeVisible();
  });

  test('the errors of a trace lead to the error', async ({ page }) => {
    await page.goto(`${BUGGREGATOR}/sentry/traces/${traceId}`);
    await page.getByRole('tab', { name: /^Errors/ }).click();
    await page.getByRole('main').getByRole('link', { name: ERROR.type }).click();
    await expect(page).toHaveURL(/\/sentry\/event\/[0-9a-f-]+/);
    await expect(page.getByRole('main').getByText(ERROR.value).first()).toBeVisible();
  });
});

test.describe('Logs', () => {
  const line = (page: Page, text: string) => page.getByRole('main').getByRole('button', { name: text });
  const traceLinks = (page: Page) => page.getByRole('main').getByRole('link', { name: /^trace/ });
  test.beforeEach(clearEvents);

  test('the level narrows the lines', async ({ page }) => {
    await sendLogs();
    await page.goto(`${BUGGREGATOR}/sentry/logs`);
    await expect(line(page, 'User signed in')).toBeVisible();
    await expect(line(page, 'Mail server timed out')).toBeVisible();

    await page.getByRole('group', { name: 'Level' }).getByRole('button', { name: 'Error', exact: true }).click();
    await expect(line(page, 'User signed in')).toHaveCount(0);
    await expect(line(page, 'Mail server timed out')).toBeVisible();
  });

  test('only a line of a stored trace links to it', async ({ page }) => {
    await sendLogs();
    await page.goto(`${BUGGREGATOR}/sentry/logs`);
    await expect(line(page, 'User signed in')).toBeVisible();
    await expect(traceLinks(page)).toHaveCount(0);

    const traceId = await sendTrace();
    await sendLogs(traceId);
    await page.reload();
    await expect(traceLinks(page)).toHaveCount(2);
    await traceLinks(page).first().click();
    await expect(page).toHaveURL(new RegExp(`/sentry/traces/${traceId}`));
    await expect(page.getByRole('main').getByRole('heading', { name: 'POST /api/checkout' })).toBeVisible();
  });
});

test.describe('Addresses', () => {
  test('/sentry opens the exceptions', async ({ page }) => {
    await page.goto(`${BUGGREGATOR}/sentry`);
    await expect(page).toHaveURL(/\/sentry\/exceptions/);
    await expect(tabs(page).getByRole('link', { name: /^Exceptions/ })).toBeVisible();
  });

  for (const [path, heading] of [['traces', 'Sentry traces'], ['logs', 'Sentry logs']]) {
    test(`/sentry/${path} opens`, async ({ page }) => {
      await page.goto(`${BUGGREGATOR}/sentry/${path}`);
      await expect(page.getByRole('heading', { name: heading })).toBeAttached();
    });
  }

  test('an error opens from the feed of everything, and by the old address', async ({ page }) => {
    await clearEvents();
    await sendTrace(ERROR);
    await waitForEvents(1);

    await page.goto(BUGGREGATOR);
    await page.locator('.preview-card--type-sentry').getByRole('link', { name: ERROR.type }).click();
    await expect(page).toHaveURL(/\/sentry\/(event\/)?[0-9a-f-]{32,36}/);
    await expect(page.getByRole('main').getByText(ERROR.value).first()).toBeVisible();

    const { data } = await (await fetch(`${BUGGREGATOR}/api/events?type=sentry`)).json();
    await page.goto(`${BUGGREGATOR}/sentry/${data[0].uuid}`);
    await expect(page).toHaveURL(new RegExp(`/sentry/event/${data[0].uuid}`));
    await expect(page.getByRole('main').getByText(ERROR.value).first()).toBeVisible();
  });
});
