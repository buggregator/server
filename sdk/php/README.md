# buggregator/testing-php

Take it from this folder at the release tag, for example [`v2.23.0`](https://github.com/buggregator/server/tree/v2.23.0/sdk/php).

Check in PHPUnit or Pest what your app sent to Buggregator. PHP 8.1+, no dependencies, Buggregator v2.23.0+.

```php
use Buggregator\Testing\InteractsWithBuggregator;

final class SignupTest extends TestCase
{
    use InteractsWithBuggregator; // Pest: uses(InteractsWithBuggregator::class)

    public function testSignup(): void
    {
        $since = $this->buggregator()->cursor();

        $this->post('/signup', ['email' => 'user@example.com']);

        $mail = $this->buggregator()->waitForEmail(to: 'user@example.com', since: $since);
        [$code] = $this->buggregator()->extractCodes($mail);

        $this->assertNoBuggregatorErrors($since, settle: 0.5);
    }
}
```

Also `waitForSms`, `waitForEvent`, `waitForEvents`, `extractLinks`. The address comes from `BUGGREGATOR_URL`
(default `http://localhost:8000`); with auth on, set `BUGGREGATOR_TOKEN`.
