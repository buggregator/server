package secrets

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestField(t *testing.T) {
	for _, n := range []string{"token", "password", "passwd", "secret", "api_key", "apiKey", "API-KEY", "stripe_api_key", "access_key",
		"AWS_SECRET_ACCESS_KEY", "privateKey", "authorization", "Cookie", "refreshToken", "client_secret", "secret_key", "SECRET_KEY_BASE", "api_keys", "X-Auth-Token", "Ocp-Apim-Subscription-Key", "subscription-key"} {
		if !Field(n) {
			t.Errorf("%s is a secret", n)
		}
	}
	for _, n := range []string{"progressToken", "progress_token", "max_tokens", "maxTokens", "tokens", "nextCursor", "nextPageToken",
		"page_token", "key", "keyboard", "token_type", "secretary", "nextToken", "tokens_about", "idempotency_key", ""} {
		if Field(n) {
			t.Errorf("%s is no secret", n)
		}
	}
}

func TestHeader(t *testing.T) {
	for _, n := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie", "X-Api-Key", "x-goog-api-key", "X-Token-Id", "Mcp-Param-Password", "X-Secret"} {
		if !Header(n) {
			t.Errorf("%s is a secret", n)
		}
	}
	for _, n := range []string{"Content-Type", "Mcp-Name", "Mcp-Param-Status", "User-Agent"} {
		if Header(n) {
			t.Errorf("%s is no secret", n)
		}
	}
}

func TestText(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"env", `DB_PASSWORD=hunter2 APP_ENV=local`, `DB_PASSWORD=*** APP_ENV=local`},
		{"quoted", `password="two words" user='bob'`, `password="***" user='bob'`},
		{"log line", `token: abc123, limit: 5`, `token: ***, limit: 5`},
		{"counts stay", `max_tokens=4096 progressToken=7`, `max_tokens=4096 progressToken=7`},
		{"flags", `node server.mjs --api-key abc --port 8080 --token=x1`, `node server.mjs --api-key *** --port 8080 --token=***`},
		{"bearer", `sent Bearer a1b2c3d4e5 to it`, `sent Bearer *** to it`},
		{"bearer in words", `Bearer authentication is required`, `Bearer authentication is required`},
		{"header line", "Cookie: a=1; b=2\nAccept: */*", "Cookie: ***\nAccept: */*"},
		{"address", `postgres://root:pw@db:5432/app`, `postgres://***@db:5432/app`},
		{"known beginnings", `sk-proj-ABCDEFGHIJKLMNOPQRST ghp_ABCDEFGHIJKLMNOPQRSTUV xoxb-1234567890-ab AKIAABCDEFGHIJKLMNOP sk_live_abcdefghij1234`, `*** *** *** *** ***`},
		{"private key", "-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY-----\nrest", "-----BEGIN RSA PRIVATE KEY-----***-----END RSA PRIVATE KEY-----\nrest"},
		{"cut private key", "-----BEGIN PRIVATE KEY-----\nMIIE", "-----BEGIN PRIVATE KEY-----***-----END PRIVATE KEY-----"},
		{"whole JSON", `{"id": 1, "token": "abc"}`, `{"id": 1, "token": "***"}`},
		{"JSON in a sentence", `Got {"id": 1, "api_key": "k 1"} back`, `Got {"id": 1, "api_key": "***"} back`},
		{"broken JSON", `{"password": "hunter2", "id":`, `{"password": "***", "id":`},
		{"JSON cut in the secret", `{"id": 1, "password": "hunt`, `{"id": 1, "password": "***"`},
		{"escaped JSON", `body: "{\"password\": \"hunter2\", \"id\": 1}"`, `body: "{\"password\": \"***\", \"id\": 1}"`},
		{"list in a sentence", `Tool failed: {"token":["a","b"],"id":1}`, `Tool failed: {"token":"***","id":1}`},
		{"object in cut JSON", `{"credentials":{"user":"bob","in":{"value":"x}"}},"x":`, `{"credentials":"***","x":`},
		{"python", `{'password': 'hunter2', 'id': 1}`, `{'password': '***', 'id': 1}`},
		{"php", `['password' => 'hunter2', 'id' => 1]`, `['password' => '***', 'id' => 1]`},
		{"no quotes", `{token: abc}`, `{token: ***}`},
		{"cut quotes", `password="hunt`, `password="***"`},
		{"header in a command", `curl -H "Authorization: ApiKey abc" -H 'Cookie: sid=a; other=b' https://x`, `curl -H "Authorization: ***" -H 'Cookie: ***' https://x`},
		{"parser's words", `Unexpected token: } and token == null, token: null`, `Unexpected token: } and token == null, token: null`},
		{"flags in a sentence", `use --token or --password to log in`, `use --token or --password to log in`},
		{"cursor", `nextToken=abc next_token: abc`, `nextToken=abc next_token: abc`},
		{"error name", `TokenMismatchException: CSRF token mismatch.`, `TokenMismatchException: CSRF token mismatch.`},
		{"method", `VerifyCsrfToken::handle (VerifyCsrfToken.php:85)`, `VerifyCsrfToken::handle (VerifyCsrfToken.php:85)`},
		{"plain", `Order 77: the bank answered 404`, `Order 77: the bank answered 404`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Text(tt.in)
			if got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
			if again := Text(got); again != got {
				t.Errorf("the second pass changed it: %s", again)
			}
		})
	}
}

func TestURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://bob:pw@crm.example.com/mcp":                           "https://***@crm.example.com/mcp",
		"https://crm.example.com/mcp?api_key=abc&page=2#top":           "https://crm.example.com/mcp?api_key=***&page=2#top",
		"https://crm.example.com/mcp?key=abc&access%5Ftoken=1":         "https://crm.example.com/mcp?key=***&access%5Ftoken=***",
		"https://x/?a=ghp_ABCDEFGHIJKLMNOPQRSTUV#access_token=abc&n=1": "https://x/?a=***#access_token=***&n=1",
		"http://127.0.0.1:18700/mcp":                                   "http://127.0.0.1:18700/mcp",
	} {
		if got := URL(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestJSON(t *testing.T) {
	tests := []struct {
		name, in, want string
		hidden         []string
	}{
		{"depth, order and spacing", `{"b": 1,  "a": {"apiKey":"k","n": 1.50}, "list":[{"token":"t"},{"token":""}]}`,
			`{"b": 1,  "a": {"apiKey":"***","n": 1.50}, "list":[{"token":"***"},{"token":""}]}`, []string{"a.apiKey", "list[0].token"}},
		{"number, null, bool", `{"password":123456,"secret":null,"token":true}`, `{"password":"***","secret":null,"token":true}`, []string{"password"}},
		{"list of secrets", `{"authorization":["Bearer x","y"],"accept":["*/*"]}`, `{"authorization":["***","***"],"accept":["*/*"]}`, []string{"authorization[0]", "authorization[1]"}},
		{"object of a secret", `{"credentials":{"user":"bob","value":"x"}}`, `{"credentials":{"user":"***","value":"***"}}`, []string{"credentials.user", "credentials.value"}},
		{"schema", `{"properties":{"password":{"type":"string","description":"Your password"}}}`, `{"properties":{"password":{"type":"string","description":"Your password"}}}`, nil},
		{"schema with a value", `{"password":{"type":"string","minLength":8,"default":"hunter2","examples":["a"]}}`, `{"password":{"type":"string","minLength":8,"default":"***","examples":["***"]}}`, []string{"password.default", "password.examples[0]"}},
		{"schema of an object", `{"credentials":{"type":"object","required":["user"],"properties":{"user":{"type":"string"}}}}`, `{"credentials":{"type":"object","required":["user"],"properties":{"user":{"type":"string"}}}}`, nil},
		{"not secrets", `{"_meta":{"progressToken":3},"max_tokens":5,"nextCursor":"abc"}`, `{"_meta":{"progressToken":3},"max_tokens":5,"nextCursor":"abc"}`, nil},
		{"JSON in a text", `{"text":"{\"id\":1,\"token\":\"abc\"}"}`, `{"text":"{\"id\":1,\"token\":\"***\"}"}`, nil},
		{"secret in a text", `{"text":"<b>password=hunter2</b> é"}`, `{"text":"<b>password=***</b> é"}`, nil},
		{"text at the top", `"Bearer a1b2c3d4e5"`, `"Bearer ***"`, nil},
		{"list at the top", `[{"token":"a"}]`, `[{"token":"***"}]`, []string{"[0].token"}},
		{"unreadable", `{"token":"abc"`, `{"token":"***"`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, hidden := JSON([]byte(tt.in))
			if string(got) != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
			if !reflect.DeepEqual(hidden, tt.hidden) {
				t.Errorf("hidden %v, want %v", hidden, tt.hidden)
			}
		})
	}
}

// A deep document takes no more than its size: isSchema reads each level again.
func TestJSON_Deep(t *testing.T) {
	const depth = 9000
	in := strings.Repeat(`{"password":`, depth) + `"x"` + strings.Repeat("}", depth)
	start := time.Now()
	Text("token: [" + strings.Repeat(`\\`, 1<<17))
	Text(strings.Repeat("token: [", 1<<14))
	JSON([]byte(strings.Repeat(`{"password":{"type":"string","description":`, 4000) + `"x"` + strings.Repeat("}}", 4000)))
	out, _ := JSON([]byte(in))
	if want := strings.Replace(in, `"x"`, `"***"`, 1); string(out) != want {
		t.Error("the value at the bottom stays")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("%d bytes took %s", len(in), took)
	}
}

// Whatever comes in, a readable document stays readable.
func FuzzJSON(f *testing.F) {
	f.Add(`{"a":[1,{"token":"x"}],"t":"password=1"}`)
	f.Add(`"\ud800 token=\"a\\"`)
	f.Add("\"0token=\x83\\\"\"")
	f.Fuzz(func(t *testing.T, s string) {
		out, _ := JSON([]byte(s))
		if json.Valid([]byte(s)) && !json.Valid(out) {
			t.Errorf("%q became %q", s, out)
		}
	})
}

func BenchmarkJSON_1MB(b *testing.B) {
	doc := []byte(`{"rows":[` + strings.TrimSuffix(strings.Repeat(`{"id":1,"name":"Order 77 of Bob","token":"abc","note":"paid: yes"},`, 15000), ",") + `]}`)
	b.SetBytes(int64(len(doc)))
	for b.Loop() {
		JSON(doc)
	}
}

// A harmless name before the secret does not take it for its own value.
func TestText_SecretAfterAnotherName(t *testing.T) {
	for in, want := range map[string]string{
		`ERROR: password=hunter2`:                   `ERROR: password=***`,
		`env: DB_PASSWORD=hunter2 APP=1`:            `env: DB_PASSWORD=*** APP=1`,
		`GET https://x/?access_token=abc123&page=2`: `GET https://x/?access_token=***&page=2`,
		`Location: /cb?token=abc123`:                `Location: /cb?token=***`,
	} {
		if got := Text(in); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
}

func TestText_AuthorizationInCommand(t *testing.T) {
	for _, in := range []string{
		`npx mcp-remote https://x/mcp --header "Authorization: ApiKey a1b2c3d4e5f6"`,
		`npx mcp-remote https://x/mcp --header "Authorization: token a1b2c3d4e5f6"`,
		`npx mcp-remote https://x/mcp --header "Authorization: Basic a1b2c3d4e5f6"`,
	} {
		if got := Text(in); strings.Contains(got, "a1b2c3d4e5f6") {
			t.Errorf("survived: %s", got)
		}
	}
}

func TestJSON_TypedValueIsNoSchema(t *testing.T) {
	// terraform output -json
	in := `{"db_password":{"sensitive":true,"type":"string","value":"hunter2"}}`
	if out, _ := JSON([]byte(in)); strings.Contains(string(out), "hunter2") {
		t.Errorf("survived: %s", out)
	}
	in = `{"password":{"type":"string","default":"hunter2"}}`
	if out, _ := JSON([]byte(in)); strings.Contains(string(out), "hunter2") {
		t.Errorf("survived: %s", out)
	}
}

// A header goes on after a quote of its own, wherever it starts.
func TestText_QuotesInsideHeader(t *testing.T) {
	const key = "6629fae49393"
	for _, in := range []string{
		`Authorization: Digest username="bob", realm="x", response="6629fae49393"`,
		`Authorization: OAuth oauth_consumer_key="ck1", oauth_signature="6629fae49393"`,
		"Host: x\nCookie: theme=\"dark\"; sid=6629fae49393\nAccept: */*",
		`curl -H 'Cookie: theme="dark"; sid=6629fae49393' https://x/`,
		`curl -H 'Authorization: Digest username="bob", response="6629fae49393"' https://x/`,
		`> Cookie: a="b"; sid=6629fae49393`,
		`< Set-Cookie: "a"; sid=6629fae49393`,
		`sent "Authorization: Digest username="bob", response="6629fae49393""`,
		`{\"h\":\"Cookie: a=\\\"b\\\"; sid=6629fae49393\"}`,
		`curl -H Authorization:\ Bearer\ 6629fae49393`,
		`AUTHORIZATION=ApiKey 6629fae49393`,
		`"Authorization": ApiKey 6629fae49393`,
		`Cookies: a=1; sid=6629fae49393`,
	} {
		if got := Text(in); strings.Contains(got, key) {
			t.Errorf("survived: %s", got)
		}
		doc := []byte(quote(in))
		if out, _ := JSON(doc); strings.Contains(string(out), key) || !json.Valid(out) {
			t.Errorf("survived in JSON: %s", out)
		}
	}
	for in, want := range map[string]string{
		"Host: x\nCookie: a=\"b\"; c=d\nAccept: */*":  "Host: x\nCookie: ***\nAccept: */*",
		`curl -H 'Cookie: a="b"; c=d' https://x/`:     `curl -H 'Cookie: ***' https://x/`,
		`{"Authorization":"Bearer x y","page":2} cut`: `{"Authorization":"***","page":2} cut`,
	} {
		if got := Text(in); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestText_OtherSpellings(t *testing.T) {
	for in, want := range map[string]string{
		`x {\"password\":\"hun\\\"ter2\",\"b\":1}`:  `x {\"password\":\"***\",\"b\":1}`,
		`password := "hunter2"`:                     `password := "***"`,
		`[password] => hunter2`:                     `[password] => ***`,
		"[\"password\"]=>\n  string(7) \"hunter2\"": "[\"password\"]=>\n  string(7) \"***\"",
		`password="ends with \\" and more`:          `password="***" and more`,
	} {
		if got := Text(in); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}

// `${type} ${token}` with no type: the word before the key is no value of its own.
func TestText_HeaderWithLostScheme(t *testing.T) {
	const key = "6629fae49393"
	for _, in := range []string{
		`Authorization: undefined 6629fae49393`,
		`Authorization: None 6629fae49393`,
		`> Authorization: null 6629fae49393`,
		`curl -H "Authorization: undefined 6629fae49393" https://x/`,
		`Cookie: undefined; sid=6629fae49393`,
	} {
		if got := Text(in); strings.Contains(got, key) {
			t.Errorf("survived: %s", got)
		}
		if out, _ := JSON([]byte(`{"text":` + quote(in) + `}`)); strings.Contains(string(out), key) {
			t.Errorf("survived in JSON: %s", out)
		}
	}
	for _, in := range []string{`Authorization: undefined`, "Authorization: null\nHost: x", `{"Authorization": null, "page": 2} cut`} {
		if got := Text(in); got != in {
			t.Errorf("Text(%q) = %q", in, got)
		}
	}
}

// Many headers on one line: 8 times the text takes about 8 times the time.
func TestText_ManyHeadersInOneLine(t *testing.T) {
	for _, header := range []string{`"Cookie: a" `, "cookie:)"} {
		took := func(n int) time.Duration {
			s, best := strings.Repeat(header, n), time.Hour
			for range 3 {
				start := time.Now()
				Text(s)
				best = min(best, time.Since(start))
			}
			return best
		}
		if small, big := took(2000), took(16000); big > 30*small {
			t.Errorf("%q: 2000 take %v, 16000 %v", header, small, big)
		}
	}
}
