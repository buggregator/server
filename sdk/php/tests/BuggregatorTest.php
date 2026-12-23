<?php

declare(strict_types=1);

namespace Buggregator\Testing\Tests;

use Buggregator\Testing\BuggregatorException;
use Buggregator\Testing\InteractsWithBuggregator;
use PHPUnit\Framework\AssertionFailedError;
use PHPUnit\Framework\TestCase;

/** Runs against a live server: BUGGREGATOR_URL and BUGGREGATOR_SMTP. */
final class BuggregatorTest extends TestCase
{
    use InteractsWithBuggregator;

    public function testMailWithCodeAndLink(): void
    {
        $since = $this->buggregator()->cursor();
        $to = \uniqid('php') . '@example.com';
        $this->sendMail($to, 'Confirm your address', '<p>Code 4821</p><a href="https://app.test/confirm">Confirm</a>');

        $mail = $this->buggregator()->waitForEmail(to: $to, since: $since, subjectContains: 'Confirm');

        self::assertSame(['4821'], $this->buggregator()->extractCodes($mail));
        self::assertSame('https://app.test/confirm', $this->buggregator()->extractLinks($mail)[0]['url']);
    }

    public function testSmsAndEvents(): void
    {
        $bg = $this->buggregator();
        $project = \uniqid('php');
        $since = $bg->cursor();
        $this->post("/sms/twilio/$project", ['From' => '+1', 'To' => '+15550001', 'Body' => 'Your code: 7312']);
        $this->post('/hooks/pay', ['event' => 'order.paid'], ['X-Buggregator-Event: http-dump', "X-Buggregator-Project: $project"]);

        self::assertSame(['7312'], $bg->extractCodes($bg->waitForSms(to: '+15550001', since: $since, project: $project)));
        self::assertSame('http-dump', $bg->waitForEvent('http-dump', $since, q: 'ORDER.paid', project: $project)['type']);
        self::assertCount(2, $bg->waitForEvents(2, since: $since, project: $project));
    }

    public function testTimeout(): void
    {
        $this->expectException(BuggregatorException::class);
        $this->expectExceptionCode(408);
        $this->buggregator()->waitForSms(to: 'nobody', since: $this->buggregator()->cursor(), timeout: 0.05);
    }

    public function testNoErrors(): void
    {
        $since = $this->buggregator()->cursor();
        $project = \uniqid('errors');
        $this->assertNoBuggregatorErrors($since, $project, ['sentry', 'monolog_error', 'proxy_5xx']);

        $this->post("/api/$project/store/", ['event_id' => \bin2hex(\random_bytes(16)), 'level' => 'error', 'message' => 'Payment failed'],
            ['X-Sentry-Auth: Sentry sentry_version=7, sentry_key=key']);
        try {
            $this->assertNoBuggregatorErrors($since, $project);
        } catch (AssertionFailedError $e) {
            self::assertStringContainsString("1 error(s) to Buggregator:\n  [sentry] Payment failed", $e->getMessage());

            return;
        }
        self::fail('the reported error went unnoticed');
    }

    private function post(string $path, array $body, array $headers = []): void
    {
        $url = (\getenv('BUGGREGATOR_URL') ?: 'http://localhost:8000') . $path;
        \file_get_contents($url, false, \stream_context_create(['http' => [
            'method' => 'POST',
            'header' => ['Content-Type: application/json', ...$headers],
            'content' => \json_encode($body),
        ]]));
    }

    private function sendMail(string $to, string $subject, string $html): void
    {
        $socket = \stream_socket_client('tcp://' . (\getenv('BUGGREGATOR_SMTP') ?: 'localhost:1025'));
        $read = static function () use ($socket): void {
            do {
                $line = (string) \fgets($socket);
            } while (($line[3] ?? ' ') === '-');
            self::assertMatchesRegularExpression('/^[23]/', $line);
        };
        $read();
        $data = "From: app@example.com\r\nTo: $to\r\nSubject: $subject\r\nContent-Type: text/html\r\n\r\n$html\r\n.";
        foreach (['EHLO test', 'MAIL FROM:<app@example.com>', "RCPT TO:<$to>", 'DATA', $data, 'QUIT'] as $command) {
            \fwrite($socket, "$command\r\n");
            $read();
        }
    }
}
