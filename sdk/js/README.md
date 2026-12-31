# @buggregator/testing

Check in Playwright, Vitest or Jest what your app sent to [Buggregator](https://buggregator.dev). No dependencies, Node 18+, Buggregator v2.23.0+.

```bash
npm i -D @buggregator/testing
```

```ts
import { test, expect } from '@playwright/test';
import { Buggregator } from '@buggregator/testing';

const bg = new Buggregator(); // BUGGREGATOR_URL or http://localhost:8000

test('sign up', async ({ page }) => {
  const since = await bg.cursor();
  await page.goto('/signup');
  await page.getByLabel('Email').fill('user@example.com');
  await page.getByRole('button', { name: 'Sign up' }).click();

  const mail = await bg.waitForEmail({ to: 'user@example.com', since });
  const [code] = await bg.extractCodes(mail);
  await page.getByLabel('Code').fill(code);

  await bg.waitForEvent({ type: 'http-dump', q: 'user.created', since });
  await bg.expectNoErrors({ since, settle: 500 });
});
```

Also `waitForSms`, `waitForEvents(count, …)`, `extractLinks`. Types are included.

With Buggregator v2.25.0+ you can also wait by the fields of an event, for log lines and for traces:

```ts
await bg.waitForEvent({ type: 'smtp', where: { to: '*@example.com', subject: 'Welcome*' }, since });
await bg.waitForEvent({ type: 'monolog', match: 'order \\d+ paid', since });

await bg.waitForLog({ level: 'error', search: 'payment declined', since });

// The request is done, and it queried MySQL
const trace = await bg.waitForTrace({
  name: 'POST /checkout',
  hasRoot: true,
  spans: { op: 'db*', attributes: { 'db.system': 'mysql' } },
  since,
});
expect(trace.n_plus_one_count).toBe(0);
```

`waitForLogs(count, …)` and `waitForTraces(count, …)` wait for several.

With auth on, set `BUGGREGATOR_TOKEN`.

It is an ES module. Jest must transform it: [how to set it up](https://docs.buggregator.dev/guides/testing.html#playwright-vitest-jest).
