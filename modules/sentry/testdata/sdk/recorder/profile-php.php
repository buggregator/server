<?php
// Records what sentry/sentry (PHP) sends with profiling on: one envelope with a
// transaction and its v1 profile item (needs the Excimer extension).
// Runs in Docker (see README): the host is host.docker.internal there; export rewrites it to 127.0.0.1.
require __DIR__ . '/vendor/autoload.php';

\Sentry\init([
    'dsn' => 'http://publickey@host.docker.internal:18490/42',
    'traces_sample_rate' => 1.0,
    'profiles_sample_rate' => 1.0,
    'environment' => 'local',
    'release' => '1.0.0',
    'http_compression' => false,
]);

function fib(int $n): int { return $n < 2 ? $n : fib($n - 1) + fib($n - 2); }
function hashWork(): string { $s = ''; for ($i = 0; $i < 300000; $i++) { $s = md5($s . $i); } return $s; }
function sortWork(): int { $a = range(1, 1000000); shuffle($a); sort($a); return count($a); }
function handleRequest(): void { fib(30); hashWork(); sortWork(); }

$tx = \Sentry\startTransaction(\Sentry\Tracing\TransactionContext::make()->setName('GET /report')->setOp('http.server'));
\Sentry\SentrySdk::getCurrentHub()->setSpan($tx);
handleRequest();
$tx->finish();
\Sentry\flush();
