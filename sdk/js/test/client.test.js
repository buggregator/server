// Runs against a live server: BUGGREGATOR_URL (default http://localhost:8000)
// and BUGGREGATOR_SMTP (default localhost:1025).
import assert from 'node:assert/strict';
import { once } from 'node:events';
import http from 'node:http';
import net from 'node:net';
import test from 'node:test';
import { Buggregator } from '../index.js';

const bg = new Buggregator();
const project = `js-${Date.now()}`;
const post = (path, body, headers = {}) =>
  fetch(bg.url + path, { method: 'POST', body: JSON.stringify(body), headers: { 'Content-Type': 'application/json', ...headers } });

function sendMail(to, subject, html) {
  const [host, port] = (process.env.BUGGREGATOR_SMTP ?? 'localhost:1025').split(':');
  const lines = ['EHLO test', 'MAIL FROM:<app@example.com>', `RCPT TO:<${to}>`, 'DATA',
    `From: app@example.com\r\nTo: ${to}\r\nSubject: ${subject}\r\nContent-Type: text/html\r\n\r\n${html}\r\n.`, 'QUIT'];
  return new Promise((resolve, reject) => {
    const socket = net.connect(Number(port), host);
    socket.on('data', (data) => {
      const last = data.toString().trim().split('\r\n').pop();
      if (/^[45]/.test(last)) reject(new Error(last));
      if (/^\d{3} /.test(last) && lines.length) socket.write(`${lines.shift()}\r\n`);
    });
    socket.on('close', resolve);
    socket.on('error', reject);
  });
}

test('waits for a mail, reads its code and link', async () => {
  const since = await bg.cursor();
  const to = `${project}@example.com`;
  const waiting = bg.waitForEmail({ to, subjectContains: 'Confirm', since });
  await sendMail(to, 'Confirm your address', '<p>Code 4821</p><a href="https://app.test/confirm">Confirm</a>');
  const mail = await waiting;
  assert.deepEqual(await bg.extractCodes(mail), ['4821']);
  assert.equal((await bg.extractLinks(mail))[0].url, 'https://app.test/confirm');
});

test('waits for an SMS and an HTTP dump', async () => {
  const since = await bg.cursor();
  const waiting = bg.waitForSms({ to: '+15550001', project, since });
  await post(`/sms/twilio/${project}`, { From: '+1', To: '+15550001', Body: 'Your code: 7312' });
  assert.deepEqual(await bg.extractCodes(await waiting), ['7312']);

  await post('/hooks/pay', { event: 'order.paid' }, { 'X-Buggregator-Event': 'http-dump', 'X-Buggregator-Project': project });
  const dump = await bg.waitForEvent({ type: 'http-dump', q: 'ORDER.paid', project, since });
  assert.equal(dump.type, 'http-dump');
  assert.equal((await bg.waitForEvents(2, { project, since })).length, 2);
});

const id = () => crypto.randomUUID().replaceAll('-', '');
const envelope = (item, payload) => fetch(`${bg.url}/api/${project}/envelope/`, {
  method: 'POST',
  body: [{ event_id: id() }, item, payload].map((line) => JSON.stringify(line)).join('\n'),
  headers: { 'Content-Type': 'application/x-sentry-envelope', 'X-Sentry-Auth': 'Sentry sentry_version=7, sentry_key=key' },
});

test('waits by the fields and the text of an event', async () => {
  const query = { type: 'http-dump', project, since: await bg.cursor() };
  const dump = { 'X-Buggregator-Event': 'http-dump', 'X-Buggregator-Project': project };
  await post('/orders/17', { event: 'order.paid' }, dump);
  await post('/cards/18', { event: 'card.declined' }, dump);

  const paid = async (q) => assert.match(JSON.stringify(await bg.waitForEvent({ ...query, ...q })), /order\.paid/);
  await paid({ where: { method: ['put', 'post'], path: '*ORDERS/*' } });
  await paid({ filters: { 'where[path]': '*orders/17' } });
  await paid({ search: 'paid order' });
  await paid({ match: 'order\\.(paid|sent)' });
  assert.equal((await bg.waitForEvents(1, { ...query, where: { path: '*orders/*' } })).length, 1);
  await assert.rejects(bg.waitForEvent({ ...query, where: { path: undefined } }), TypeError);
  await assert.rejects(bg.waitForEvent({ ...query, where: { path: '*refunds*' }, timeout: 50 }), { status: 408 });
});

test('waits for log lines and for a trace', async () => {
  const since = await bg.cursor();
  const now = Date.now() / 1000;
  const traceId = id();
  await envelope({ type: 'log', item_count: 2, content_type: 'application/vnd.sentry.items.log+json' }, {
    items: [
      { timestamp: now - 2, trace_id: traceId, level: 'info', body: 'order 17 paid', attributes: {} },
      { timestamp: now - 1, trace_id: traceId, level: 'error', body: 'card declined', attributes: {} },
    ],
  });
  assert.equal((await bg.waitForLog({ level: ['error', 'fatal'], traceId, project, since })).body, 'card declined');
  assert.equal((await bg.waitForLog({ match: 'order \\d+', project, since })).level, 'info');
  assert.deepEqual((await bg.waitForLogs(2, { source: 'sentry', project, since })).map((l) => l.level), ['info', 'error']);

  const waiting = bg.waitForTrace({
    traceId, name: 'POST /check*', hasRoot: true, spans: { op: 'db*', attributes: { 'db.system': 'mysql' } }, project, since,
  });
  const span = { trace_id: traceId, start_timestamp: now - 1, timestamp: now };
  await envelope({ type: 'transaction' }, {
    type: 'transaction', event_id: id(), transaction: 'POST /checkout', start_timestamp: now - 1, timestamp: now,
    contexts: { trace: { trace_id: traceId, span_id: 'aaaaaaaaaaaaaaaa', op: 'http.server', status: 'ok' } },
    spans: [{ ...span, span_id: 'bbbbbbbbbbbbbbbb', parent_span_id: 'aaaaaaaaaaaaaaaa', op: 'db.sql.query', description: 'SELECT 1', data: { 'db.system': 'mysql' } }],
  });
  const trace = await waiting;
  assert.equal(trace.trace_id, traceId);
  assert.equal(trace.transaction_name, 'POST /checkout');
  assert.equal(trace.span_count, 2);
});

test('an empty value of a condition throws', async () => {
  for (const empty of [[], '', [undefined], ['error', undefined], ['error', '']]) {
    await assert.rejects(bg.waitForLog({ level: empty, timeout: 50 }), TypeError);
    await assert.rejects(bg.waitForLogs(1, { source: empty, timeout: 50 }), TypeError);
  }
  for (const spans of [{ op: undefined, description: 'x' }, [{ op: ['db', undefined] }], { attributes: { 'db.system': undefined, a: 'b' } }]) {
    await assert.rejects(bg.waitForTrace({ spans, timeout: 50 }), TypeError);
  }
  await assert.rejects(bg.waitForTrace({ spans: { op: '' }, timeout: 50 }), { status: 400 });
  await assert.rejects(bg.waitForLog({ level: undefined, project: 'none', timeout: 50 }), { status: 408 });
});

test('names the version a call needs', async () => {
  const old = http.createServer((_, response) => response.end('<html></html>')).listen(0, '127.0.0.1');
  await once(old, 'listening');
  try {
    const client = new Buggregator({ url: `http://127.0.0.1:${old.address().port}` });
    await assert.rejects(client.waitForLog(), /needs v2\.25\.0/);
    await assert.rejects(client.waitForTrace(), /needs v2\.25\.0/);
    await assert.rejects(client.waitForEvent(), /needs v2\.23\.0/);
  } finally {
    old.closeAllConnections();
    old.close();
  }
});

test('times out with status 408', async () => {
  await assert.rejects(bg.waitForSms({ to: 'nobody', since: await bg.cursor(), timeout: 50 }), { status: 408 });
});

test('expectNoErrors names what the app reported', async () => {
  const since = await bg.cursor();
  const sentryProject = `${project}-errors`;
  await bg.expectNoErrors({ since, project: sentryProject, include: ['sentry', 'monolog_error', 'proxy_5xx'] });
  await post(`/api/${sentryProject}/store/`, { event_id: crypto.randomUUID().replaceAll('-', ''), level: 'error', message: 'Payment failed' },
    { 'X-Sentry-Auth': 'Sentry sentry_version=7, sentry_key=key' });
  await assert.rejects(bg.expectNoErrors({ since, project: sentryProject }), (e) =>
    /1 error\(s\):\n {2}\[sentry\] Payment failed/.test(e.message) && e.violations.length === 1);
});
