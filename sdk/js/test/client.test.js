// Runs against a live server: BUGGREGATOR_URL (default http://localhost:8000)
// and BUGGREGATOR_SMTP (default localhost:1025).
import assert from 'node:assert/strict';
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
