<?php

declare(strict_types=1);

namespace Buggregator\Testing;

/**
 * Client of Buggregator's testing API (server v2.23.0 or newer).
 *
 * Events are arrays: uuid, type, payload, timestamp, project.
 * Timeouts are seconds, at most 60.
 */
final class Buggregator
{
    private readonly string $url;
    private readonly string $token;

    /**
     * @param string|null $url Default: BUGGREGATOR_URL, else http://localhost:8000
     * @param string|null $token API token, only when Buggregator has auth on. Default: BUGGREGATOR_TOKEN
     */
    public function __construct(?string $url = null, ?string $token = null)
    {
        $this->url = \rtrim($url ?? (self::env('BUGGREGATOR_URL') ?: 'http://localhost:8000'), '/');
        $this->token = $token ?? self::env('BUGGREGATOR_TOKEN');
    }

    /** The server's time now: take it before the action, pass it as $since. */
    public function cursor(): string
    {
        return $this->get('/api/events/cursor')['cursor'];
    }

    /**
     * The newest event that matches, waiting for one if needed.
     *
     * @param string $type "http-dump", "sentry", "monolog"...; "*" is any
     * @param string|null $q words the payload must contain, any case
     * @param array<string, string|list<string>> $filters feed filters: ['level' => 'error', 'tag' => 'name:value']
     */
    public function waitForEvent(
        string $type = '*',
        ?string $since = null,
        ?string $q = null,
        ?string $project = null,
        array $filters = [],
        float $timeout = 15,
    ): array {
        return $this->wait('/api/events/wait', \compact('type', 'since', 'q', 'project') + $filters, $timeout);
    }

    /**
     * Waits until $count events match; oldest first.
     *
     * @param array<string, string|list<string>> $filters
     * @return list<array>
     */
    public function waitForEvents(
        int $count,
        string $type = '*',
        ?string $since = null,
        ?string $q = null,
        ?string $project = null,
        array $filters = [],
        float $timeout = 15,
    ): array {
        $query = \compact('count', 'type', 'since', 'q', 'project') + $filters;

        return $this->wait('/api/events/wait', $query, $timeout)['data'];
    }

    /** The newest mail that matches, waiting for one if needed. */
    public function waitForEmail(
        ?string $to = null,
        ?string $since = null,
        ?string $subject = null,
        ?string $subjectContains = null,
        ?string $bodyContains = null,
        ?string $from = null,
        ?string $project = null,
        float $timeout = 15,
    ): array {
        return $this->wait('/api/smtp/messages/wait', \compact('to', 'since', 'subject', 'from', 'project') + [
            'subject_contains' => $subjectContains,
            'body_contains' => $bodyContains,
        ], $timeout);
    }

    /** The newest SMS that matches, waiting for one if needed. */
    public function waitForSms(
        ?string $to = null,
        ?string $since = null,
        ?string $messageContains = null,
        ?string $from = null,
        ?string $gateway = null,
        ?string $project = null,
        float $timeout = 15,
    ): array {
        return $this->wait('/api/sms/messages/wait', \compact('to', 'since', 'from', 'gateway', 'project') + [
            'message_contains' => $messageContains,
        ], $timeout);
    }

    /**
     * One-time codes in a mail or an SMS.
     *
     * @param string|null $pattern a Go regular expression; default 4 to 8 digits
     * @return list<string>
     */
    public function extractCodes(array $event, ?string $pattern = null): array
    {
        $type = $event['type'] ?? '';
        if ($type !== 'smtp' && $type !== 'sms') {
            throw new \InvalidArgumentException("extractCodes needs a mail or an SMS event, got \"$type\"");
        }

        return $this->get("/api/$type/message/" . \rawurlencode($event['uuid']) . '/codes', ['pattern' => $pattern])['data'];
    }

    /** @return list<array{url: string, text?: string, source: string}> */
    public function extractLinks(array $event): array
    {
        return $this->get('/api/smtp/message/' . \rawurlencode($event['uuid']) . '/links')['data'];
    }

    /**
     * Errors the app reported.
     *
     * @param list<string> $include "sentry" (default), "monolog_error", "proxy_5xx"
     * @return array{ok: bool, error_count: int, violations: list<array>}
     */
    public function errors(?string $since = null, ?string $project = null, array $include = [], ?string $until = null): array
    {
        return $this->get('/api/assert/no-errors', \compact('since', 'until', 'project') + ['include' => \implode(',', $include)]);
    }

    private function wait(string $path, array $query, float $timeout): array
    {
        return $this->get($path, $query + ['timeout' => \round($timeout * 1000) . 'ms'], $timeout);
    }

    private function get(string $path, array $query = [], float $wait = 0): array
    {
        $pairs = [];
        foreach ($query as $key => $values) {
            foreach ((array) $values as $value) {
                if ($value !== null && $value !== '') {
                    $pairs[] = \rawurlencode((string) $key) . '=' . \rawurlencode((string) $value);
                }
            }
        }
        $url = $this->url . $path . '?' . \implode('&', $pairs);
        $context = \stream_context_create(['http' => [
            'timeout' => $wait + 10,
            'ignore_errors' => true,
            'header' => $this->token === '' ? [] : ["X-Auth-Token: $this->token"],
        ]]);

        $stream = @\fopen($url, 'r', false, $context);
        if ($stream === false) {
            throw new BuggregatorException("Buggregator does not answer at $this->url");
        }
        $body = (string) \stream_get_contents($stream);
        $status = 0;
        foreach (\stream_get_meta_data($stream)['wrapper_data'] ?? [] as $line) {
            if (\is_string($line) && \preg_match('~^HTTP/\S+ (\d{3})~', $line, $m)) {
                $status = (int) $m[1];
            }
        }
        \fclose($stream);

        if ($status !== 200) {
            throw new BuggregatorException("Buggregator: GET $url: HTTP $status: " . \trim($body), $status);
        }
        $data = \json_decode($body, true);
        if (!\is_array($data)) {
            throw new BuggregatorException("Buggregator: GET $path: not its answer (needs v2.23.0 or newer)");
        }

        return $data;
    }

    private static function env(string $name): string
    {
        return (string) ($_ENV[$name] ?? \getenv($name));
    }
}
