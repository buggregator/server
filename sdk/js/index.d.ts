export interface BuggregatorOptions {
  /** Default: $BUGGREGATOR_URL, else http://localhost:8000 */
  url?: string;
  /** API token, only when Buggregator has auth on. Default: $BUGGREGATOR_TOKEN */
  token?: string;
}

export interface BuggregatorEvent<P = any> {
  uuid: string;
  type: string;
  payload: P;
  /** Unix seconds */
  timestamp: number;
  project?: string;
  is_pinned: boolean;
}

interface WaitOptions {
  /** A cursor(): older events do not count */
  since?: string | number;
  project?: string;
  /** Milliseconds, default 15000, at most 60000 */
  timeout?: number;
}

export interface EventQuery extends WaitOptions {
  /** `http-dump`, `sentry`, `monolog`...; default any */
  type?: string;
  /** Words the payload must contain, any case */
  q?: string;
  /** Words in the summary or the text of the event, as a reader sees it */
  search?: string;
  /** A regular expression over what `search` reads; not with `search` */
  match?: string;
  /** Fields of the event, all of them: { to: '*@example.com', level: ['error', 'critical'] }. The whole value, any case, `*` for any characters; a list is any of its values */
  where?: Record<string, string | number | (string | number)[]>;
  /** Feed filters: { level: 'error', tag: 'name:value', 'not.env': ['dev'] } */
  filters?: Record<string, string | string[]>;
}

export interface EmailQuery extends WaitOptions {
  to?: string;
  from?: string;
  cc?: string;
  subject?: string;
  subjectContains?: string;
  subjectRegex?: string;
  bodyContains?: string;
}

export interface SmsQuery extends WaitOptions {
  to?: string;
  from?: string;
  messageContains?: string;
  gateway?: string;
}

export type LogLevel = 'trace' | 'debug' | 'info' | 'warn' | 'error' | 'fatal';
export type LogSource = 'monolog' | 'sentry' | 'otel';

export interface LogQuery extends WaitOptions {
  /** A list is any of them */
  level?: LogLevel | LogLevel[];
  source?: LogSource | LogSource[];
  /** The whole Monolog channel */
  channel?: string;
  /** The whole service name of a Sentry or OpenTelemetry line */
  service?: string;
  traceId?: string;
  spanId?: string;
  /** Words in the message or in a value of the attributes */
  search?: string;
  /** A regular expression over what `search` reads; not with `search` */
  match?: string;
}

export interface BuggregatorLog {
  source: LogSource;
  /** The event's uuid for Monolog */
  id: string;
  level: LogLevel;
  level_name: string | null;
  body: string | null;
  channel: string | null;
  service_name: string | null;
  trace_id: string | null;
  span_id: string | null;
  /** Unix seconds */
  time: number | null;
  /** ISO 8601, UTC */
  timestamp: string;
  project: string | null;
  /** For Monolog { context, extra } */
  attributes: any;
}

type SpanValue = string | number | (string | number)[];

/** A condition on one span, all of its fields. A text is the whole value, any case, `*` for any characters; a list is any of its values */
export interface SpanCondition {
  op?: SpanValue;
  description?: SpanValue;
  service_name?: SpanValue;
  source?: 'sentry' | 'otel';
  peer_type?: 'db' | 'http' | 'cache' | 'queue' | 'unknown';
  is_error?: boolean;
  attributes?: Record<string, SpanValue>;
}

/** A trace comes in parts: it matches once all that has come of it does */
export interface TraceQuery extends WaitOptions {
  traceId?: string;
  source?: 'sentry' | 'otel';
  /** The whole name, any case, `*` for any characters */
  service?: string;
  /** The whole name of the root transaction, any case, `*` for any characters: 'GET /api/*' */
  name?: string;
  /** true: the root transaction has come, so the request is done */
  hasRoot?: boolean;
  /** A failed span, a Sentry error, or a log line of level error or fatal */
  hasErrors?: boolean;
  /** A repeated query */
  nPlusOne?: boolean;
  /** Of the whole trace */
  minDurationMs?: number;
  /** Spans and transactions */
  minSpans?: number;
  /** Each is met by a span of the trace */
  spans?: SpanCondition | SpanCondition[];
  /** Words in the names, attributes (key=value) and events of the spans */
  search?: string;
  /** `search` is a regular expression */
  regex?: boolean;
}

export interface BuggregatorTrace {
  trace_id: string;
  /** Of the root, null while it has not come */
  transaction_id: string | null;
  transaction_name: string | null;
  op: string | null;
  /** 'error' when error_count is above 0 */
  status: string;
  root_status: string;
  /** Unix seconds */
  timestamp: number | null;
  updated_timestamp: number;
  duration_ms: number | null;
  services: string[];
  sources: string[];
  projects: string[];
  span_count: number;
  error_count: number;
  failed_spans: number;
  exceptions: number;
  error_logs: number;
  n_plus_one_count: number;
}

export type ErrorSource = 'sentry' | 'monolog_error' | 'proxy_5xx';

export interface NoErrorsOptions {
  since?: string | number;
  until?: string | number;
  /** Default any. A numeric project in a Sentry DSN (http://key@host:8000/1) is `default`; `proxy_5xx` also checks every proxied call in `default` */
  project?: string;
  /** Default ['sentry'] */
  include?: ErrorSource[];
  /** Milliseconds to wait first: an SDK may send an error late */
  settle?: number;
}

export interface Violation {
  source: ErrorSource;
  uuid: string;
  type: string;
  project: string;
  timestamp: number;
  message: string;
}

export interface Link {
  url: string;
  text?: string;
  source: 'html' | 'text';
}

export class BuggregatorError extends Error {
  /** HTTP status, 408 when a wait timed out */
  status?: number;
  /** Set by expectNoErrors() */
  violations?: Violation[];
}

export class Buggregator {
  constructor(options?: BuggregatorOptions);
  cursor(): Promise<string>;
  waitForEvent<P = any>(query?: EventQuery): Promise<BuggregatorEvent<P>>;
  waitForEvents<P = any>(count: number, query?: EventQuery): Promise<BuggregatorEvent<P>[]>;
  waitForEmail(query?: EmailQuery): Promise<BuggregatorEvent>;
  waitForSms(query?: SmsQuery): Promise<BuggregatorEvent>;
  waitForLog(query?: LogQuery): Promise<BuggregatorLog>;
  waitForLogs(count: number, query?: LogQuery): Promise<BuggregatorLog[]>;
  /** Without `since` only what comes after the call counts */
  waitForTrace(query?: TraceQuery): Promise<BuggregatorTrace>;
  waitForTraces(count: number, query?: TraceQuery): Promise<BuggregatorTrace[]>;
  extractCodes(event: BuggregatorEvent, options?: { pattern?: string }): Promise<string[]>;
  extractLinks(event: BuggregatorEvent): Promise<Link[]>;
  expectNoErrors(options?: NoErrorsOptions): Promise<void>;
}
