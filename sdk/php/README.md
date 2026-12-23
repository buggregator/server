# buggregator/testing-php

Not on Packagist yet: use it from this folder.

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
