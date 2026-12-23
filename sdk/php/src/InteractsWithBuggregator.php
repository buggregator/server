<?php

declare(strict_types=1);

namespace Buggregator\Testing;

use PHPUnit\Framework\Assert;

/** For a PHPUnit test case, or Pest: uses(InteractsWithBuggregator::class). */
trait InteractsWithBuggregator
{
    private ?Buggregator $buggregator = null;

    protected function buggregator(): Buggregator
    {
        return $this->buggregator ??= new Buggregator();
    }

    /**
     * Fails when the app reported errors.
     *
     * @param string|null $project default any; a numeric project in a Sentry DSN (http://key@host:8000/1) is "default";
     *                             "proxy_5xx" also checks every proxied call in "default"
     * @param list<string> $include "sentry" (default), "monolog_error", "proxy_5xx"
     * @param float $settle seconds to wait first: an SDK may send an error late
     */
    protected function assertNoBuggregatorErrors(
        ?string $since = null,
        ?string $project = null,
        array $include = [],
        float $settle = 0,
    ): void {
        \usleep((int) ($settle * 1_000_000));
        $result = $this->buggregator()->errors($since, $project, $include);
        $message = "The app reported {$result['error_count']} error(s) to Buggregator:";
        foreach ($result['violations'] as $v) {
            $message .= "\n  [{$v['source']}] {$v['message']} ({$v['uuid']})";
        }
        Assert::assertTrue($result['ok'], $message);
    }
}
