package secrets

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestField(t *testing.T) {
	for _, n := range []string{"token", "password", "passwd", "secret", "api_key", "apiKey", "API-KEY", "stripe_api_key", "access_key",
		"AWS_SECRET_ACCESS_KEY", "privateKey", "authorization", "Cookie", "refreshToken", "client_secret", "secret_key", "X-Auth-Token"} {
		if !Field(n) {
			t.Errorf("%s is a secret", n)
		}
	}
	for _, n := range []string{"progressToken", "progress_token", "max_tokens", "maxTokens", "tokens", "nextCursor", "nextPageToken",
		"page_token", "key", "keyboard", "token_type", "secretary", "tokens_about", "idempotency_key", ""} {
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
		{"quoted", `password="two words" user='bob'`, `password=*** user='bob'`},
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
		"https://bob:pw@crm.example.com/mcp":                   "https://***@crm.example.com/mcp",
		"https://crm.example.com/mcp?api_key=abc&page=2#top":   "https://crm.example.com/mcp?api_key=***&page=2#top",
		"https://crm.example.com/mcp?key=abc&access%5Ftoken=1": "https://crm.example.com/mcp?key=***&access%5Ftoken=***",
		"http://127.0.0.1:18700/mcp":                           "http://127.0.0.1:18700/mcp",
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
