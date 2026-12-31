const env = globalThis.process?.env ?? {};
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

/**
 * Client of Buggregator's testing API (server v2.23.0 or newer; `where`, `search`, `match`
 * and the waits for logs and traces: v2.25.0 or newer).
 */
export class Buggregator {
  constructor({ url, token } = {}) {
    this.url = (url ?? env.BUGGREGATOR_URL ?? 'http://localhost:8000').replace(/\/+$/, '');
    this.token = token ?? env.BUGGREGATOR_TOKEN ?? '';
  }

  /** The server's time now: take it before the action, pass it as `since`. */
  async cursor() {
    return (await this.#get('/api/events/cursor')).cursor;
  }

  /** The newest event that matches, waiting for one if needed. */
  async waitForEvent({ type = '*', project, since, q, search, match, where, timeout, filters } = {}) {
    return this.#get('/api/events/wait', { search, match, ...filters, ...fields(where), type, project, since, q, timeout: duration(timeout) });
  }

  /** Waits until `count` events match; oldest first. */
  async waitForEvents(count, { type = '*', project, since, q, search, match, where, timeout, filters } = {}) {
    const query = { search, match, ...filters, ...fields(where), type, project, since, q, timeout: duration(timeout), count };
    return (await this.#get('/api/events/wait', query)).data;
  }

  /** The newest mail that matches, waiting for one if needed. */
  async waitForEmail({ to, from, cc, subject, subjectContains, subjectRegex, bodyContains, project, since, timeout = 15000 } = {}) {
    return this.#get('/api/smtp/messages/wait', {
      to, from, cc, subject, project, since,
      subject_contains: subjectContains, subject_regex: subjectRegex, body_contains: bodyContains,
      timeout: duration(timeout),
    });
  }

  /** The newest SMS that matches, waiting for one if needed. */
  async waitForSms({ to, from, messageContains, gateway, project, since, timeout } = {}) {
    return this.#get('/api/sms/messages/wait', {
      to, from, message_contains: messageContains, gateway, project, since, timeout: duration(timeout),
    });
  }

  /** The newest log line that matches, waiting for one if needed. */
  async waitForLog(query = {}) {
    return this.#get('/api/logs/wait', logQuery(query));
  }

  /** Waits until `count` log lines match; oldest first. */
  async waitForLogs(count, query = {}) {
    return (await this.#get('/api/logs/wait', { ...logQuery(query), count })).data;
  }

  /** The first trace that changes after `since` (default: now) and matches. */
  async waitForTrace(query = {}) {
    return (await this.waitForTraces(1, query))[0];
  }

  /** Waits until `count` traces match; the least recently changed first. */
  async waitForTraces(count, {
    traceId, project, source, service, name, hasRoot, hasErrors, nPlusOne, minDurationMs, minSpans, spans, search, regex, since, timeout,
  } = {}) {
    return (await this.#get('/api/traces/find/wait', {
      trace_id: traceId, project, source, service, name, has_root: hasRoot, has_errors: hasErrors, n_plus_one: nPlusOne,
      min_duration_ms: minDurationMs, min_spans: minSpans, spans: spans && JSON.stringify(spans, defined), search, regex,
      since, timeout: duration(timeout), count,
    })).data;
  }

  /** One-time codes in a mail or an SMS; `pattern` is a Go regular expression. */
  async extractCodes(event, { pattern } = {}) {
    if (event?.type !== 'smtp' && event?.type !== 'sms') {
      throw new TypeError(`extractCodes needs a mail or an SMS event, got ${event?.type}`);
    }
    return (await this.#get(`/api/${event.type}/message/${encodeURIComponent(event.uuid)}/codes`, { pattern })).data;
  }

  /** Links in a mail: [{ url, text, source }]. */
  async extractLinks(event) {
    return (await this.#get(`/api/smtp/message/${encodeURIComponent(event.uuid)}/links`)).data;
  }

  /** Throws when the app reported errors. `settle`: ms to wait first for late ones. */
  async expectNoErrors({ since, until, project, include, settle = 0 } = {}) {
    if (settle > 0) await sleep(settle);
    const res = await this.#get('/api/assert/no-errors', { since, until, project, include: include?.join(',') });
    if (res.ok) return;
    const lines = res.violations.map((v) => `\n  [${v.source}] ${v.message} (${v.uuid})`);
    const error = new BuggregatorError(`Buggregator: the app reported ${res.error_count} error(s):${lines.join('')}`);
    error.violations = res.violations;
    throw error;
  }

  async #get(path, query = {}) {
    const params = new URLSearchParams();
    for (const [key, value] of Object.entries(query)) {
      for (const v of [value].flat()) {
        if (v !== undefined && v !== null && v !== '') params.append(key, String(v));
      }
    }
    const headers = this.token ? { 'X-Auth-Token': this.token } : {};
    const response = await fetch(`${this.url}${path}?${params}`, { headers });
    const text = await response.text();
    if (!response.ok) {
      const error = new BuggregatorError(`Buggregator: GET ${path}?${params}: HTTP ${response.status}: ${text.trim()}`);
      error.status = response.status;
      throw error;
    }
    try {
      return JSON.parse(text);
    } catch {
      throw new BuggregatorError(`Buggregator: GET ${path}: not its answer (needs ${since25.includes(path) ? 'v2.25.0' : 'v2.23.0'} or newer)`);
    }
  }
}

export class BuggregatorError extends Error {
  name = 'BuggregatorError';
}

// An older server answers these with the page of its UI.
const since25 = ['/api/logs/wait', '/api/traces/find/wait'];

/** The values of a condition. An empty one, left out, would widen the wait, so it throws. */
function list(name, value) {
  const values = [value].flat();
  if (!values.length || values.some((v) => v === undefined || v === null || v === '')) {
    throw new TypeError(`${name} has an empty value`);
  }
  return values;
}

/** Replacer of JSON.stringify, which leaves undefined out; the server refuses the other empty values. */
function defined(key, value) {
  if (value === undefined) throw new TypeError(`spans: ${key} is undefined`);
  return value;
}

const logQuery = ({ level, source, channel, service, traceId, spanId, search, match, project, since, timeout }) => ({
  level: level == null ? undefined : list('level', level).join(','),
  source: source == null ? undefined : list('source', source).join(','),
  channel, service, trace_id: traceId, span_id: spanId, search, match, project, since, timeout: duration(timeout),
});

/** `where` as query parameters. */
function fields(where = {}) {
  return Object.fromEntries(Object.entries(where).map(([field, value]) => [`where[${field}]`, list(`where.${field}`, value)]));
}

const duration = (ms) => (ms === undefined ? undefined : `${Math.round(ms)}ms`);
