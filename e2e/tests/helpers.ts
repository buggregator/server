import { randomBytes } from 'crypto';
import { Page, expect } from '@playwright/test';

const BUGGREGATOR_URL = 'http://localhost:8000';
const EXAMPLES_URL = 'http://localhost:8080';

/** Trigger an action via the examples Laravel app */
export async function triggerExample(action: string, route = '/example/call'): Promise<void> {
  const res = await fetch(`${EXAMPLES_URL}${route}`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
    body: `action=${encodeURIComponent(action)}`,
    redirect: 'follow',
  });
  // An action this examples image does not have is a 404: say so here, not as
  // an event that never came.
  if (res.status === 404) throw new Error(`the examples app has no action "${action}"`);
}

const hex = (bytes: number) => randomBytes(bytes).toString('hex');

async function sendEnvelope(eventId: string, items: [object, object][]): Promise<void> {
  const lines = [{ event_id: eventId, sent_at: new Date().toISOString() }, ...items.flat()];
  const res = await fetch(`${BUGGREGATOR_URL}/api/default/envelope/`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/x-sentry-envelope', 'X-Sentry-Auth': 'Sentry sentry_key=e2e' },
    body: lines.map((l) => JSON.stringify(l)).join('\n'),
  });
  expect(res.status).toBe(200);
}

/** Send a checkout request as a Sentry SDK does: a transaction with a query and an HTTP call. Returns its trace id. */
export async function sendTrace(error?: { type: string; value: string }): Promise<string> {
  const traceId = hex(16);
  const root = hex(8);
  const call = hex(8);
  const end = Date.now() / 1000;
  const start = end - 0.2;
  const common = { platform: 'php', environment: 'e2e', server_name: 'shop-web-1' };
  const span = (id: string, op: string, description: string, from: number, to: number, status = 'ok') => ({
    trace_id: traceId, span_id: id, parent_span_id: root, op, description, status,
    start_timestamp: start + from, timestamp: start + to,
  });

  if (error) {
    const eventId = hex(16);
    await sendEnvelope(eventId, [[{ type: 'event' }, {
      ...common, event_id: eventId, timestamp: end, level: 'error',
      contexts: { trace: { trace_id: traceId, span_id: call } },
      exception: { values: [{ ...error, stacktrace: { frames: [{ filename: '/app/Checkout.php', lineno: 42, function: 'pay', in_app: true }] } }] },
    }]]);
  }

  const eventId = hex(16);
  await sendEnvelope(eventId, [[{ type: 'transaction' }, {
    ...common, event_id: eventId, type: 'transaction', transaction: 'POST /api/checkout',
    start_timestamp: start, timestamp: end,
    contexts: { trace: { trace_id: traceId, span_id: root, op: 'http.server', status: error ? 'internal_error' : 'ok' } },
    spans: [
      span(hex(8), 'db.query', 'INSERT INTO orders (user_id, total) VALUES (42, 99.99)', 0.01, 0.04),
      span(call, 'http.client', 'POST https://payment.example.com/charge', 0.05, 0.15, error ? 'internal_error' : 'ok'),
    ],
  }]]);
  return traceId;
}

/** Send two Sentry log lines, an info and an error, of a trace (a trace the server does not know by default). */
export async function sendLogs(traceId = hex(16)): Promise<void> {
  const timestamp = Date.now() / 1000;
  const items = [
    { trace_id: traceId, timestamp, level: 'info', severity_number: 9, body: 'User signed in' },
    { trace_id: traceId, timestamp, level: 'error', severity_number: 17, body: 'Mail server timed out' },
  ];
  await sendEnvelope(hex(16), [[{ type: 'log', item_count: items.length, content_type: 'application/vnd.sentry.items.log+json' }, { items }]]);
}

/** Clear all events via the API (including sentry structured tables) */
export async function clearEvents(): Promise<void> {
  await fetch(`${BUGGREGATOR_URL}/api/events`, {
    method: 'DELETE',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({}),
  });
  // Also clear sentry structured tables.
  await fetch(`${BUGGREGATOR_URL}/api/sentry/all`, {
    method: 'DELETE',
  }).catch(() => {});
}

/** Get event count from the API */
export async function getEventCount(type?: string): Promise<number> {
  const url = type
    ? `${BUGGREGATOR_URL}/api/events?type=${type}`
    : `${BUGGREGATOR_URL}/api/events`;
  const res = await fetch(url);
  const json = await res.json();
  return json.data?.length ?? 0;
}

/** Navigate to buggregator and wait for it to load */
export async function openBuggregator(page: Page): Promise<void> {
  await page.goto(BUGGREGATOR_URL);
  await page.waitForLoadState('networkidle');
}

/** Wait for at least N events to appear in the event list */
export async function waitForEvents(minCount: number, timeoutMs = 10_000): Promise<void> {
  await expect(async () => {
    const count = await getEventCount();
    expect(count).toBeGreaterThanOrEqual(minCount);
  }).toPass({ timeout: timeoutMs });
}
