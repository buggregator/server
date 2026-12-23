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
  extractCodes(event: BuggregatorEvent, options?: { pattern?: string }): Promise<string[]>;
  extractLinks(event: BuggregatorEvent): Promise<Link[]>;
  expectNoErrors(options?: NoErrorsOptions): Promise<void>;
}
