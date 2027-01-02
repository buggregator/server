package httpdumps

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/testport"
	"github.com/buggregator/server/v2/modules/proxy"
)

type answerWith proxy.Decision

func (a *answerWith) Intercept(*http.Request, []byte) *proxy.Decision { return (*proxy.Decision)(a) }

// noNetwork answers nothing: what a test sends by mistake stays here.
type noNetwork struct{}

func (noNetwork) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("no network in this test")
}

// storedDumps passes the proxy's dumps on and tells their uuids.
type storedDumps struct {
	to  proxy.EventStorer
	got chan string
}

func (s *storedDumps) HandleIncoming(ctx context.Context, inc *event.Incoming) error {
	err := s.to.HandleIncoming(ctx, inc)
	s.got <- inc.UUID
	return err
}

// throughProxy sends a request through the real proxy, which answers it itself
// and stores the dump in env; it returns the dump's uuid.
func throughProxy(t *testing.T, env *mockEnv, answer *proxy.Decision, method, target string, h http.Header, body string) string {
	t.Helper()
	answer.Action = proxy.ActionRespond
	addr := testport.Hold(t)
	p := proxy.New(addr)
	dumps := &storedDumps{env.mod, make(chan string, 1)}
	p.SetEventService(dumps)
	p.SetInterceptor((*answerWith)(answer))
	srv := p.TCPServers()[0].Starter
	ctx, cancel := context.WithCancel(context.Background())
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = srv.Stop() })
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: addr}), DisableKeepAlives: true}}
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = h
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	select {
	case uuid := <-dumps.got:
		return uuid
	case <-time.After(10 * time.Second):
		t.Fatal("no HTTP dump")
		return ""
	}
}

// everyTable is all that the database holds, as one text.
func everyTable(t *testing.T, env *mockEnv) string {
	t.Helper()
	rows, err := env.mod.db.Query(`SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	rows.Close()
	var b strings.Builder
	for _, n := range names {
		rows, err := env.mod.db.Query(`SELECT * FROM "` + n + `"`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(cols))
			for i := range values {
				values[i] = new(any)
			}
			if err := rows.Scan(values...); err != nil {
				t.Fatal(err)
			}
			for _, v := range values {
				switch x := (*v.(*any)).(type) {
				case []byte:
					b.Write(x)
				default:
					fmt.Fprint(&b, x)
				}
				b.WriteByte('\n')
			}
		}
		rows.Close()
	}
	return b.String()
}

// An agent sends its key not only with model calls: to a provider's host it is
// hidden whatever the path.
func TestKeys_HiddenInEveryRequestToAProvider(t *testing.T) {
	made := []string{"madeup-bearer-0123456789", "madeup-apikey-0123456789", "madeup-cookie-0123456789", "madeup-query-0123456789",
		"madeup-refresh-0123456789", "madeup-access-0123456789", "madeup-setcookie-0123456789"}
	for _, host := range []string{"api.anthropic.com", "statsig.anthropic.com", "platform.claude.com", "chatgpt.com"} {
		t.Run(host, func(t *testing.T) {
			env, up := newMockEnv(t, nil), echo(t)
			hidden := func(where, text string) {
				t.Helper()
				for _, key := range made {
					if strings.Contains(text, key) {
						t.Errorf("%s: %s in %s", where, key, text)
					}
				}
			}
			uuid := throughProxy(t, env, &proxy.Decision{
				Status:  200,
				Headers: map[string]string{"Content-Type": "application/json", "Set-Cookie": "session=" + made[6] + "; Path=/", "X-Ratelimit-Remaining-Tokens": "77"},
				Body:    []byte(`{"access_token":"` + made[5] + `","seen":"` + made[0] + `","plan":"max"}`),
			}, "POST", "http://"+host+"/api/settings?beta=true&key="+made[3], http.Header{
				"Authorization": {"Bearer " + made[0]}, "X-Api-Key": {made[1]}, "Cookie": {"a=" + made[2] + "; b=2"},
				"Content-Type": {"application/json"}, "User-Agent": {"claude-cli"},
			}, `{"refresh_token":"`+made[4]+`","note":"kept"}`)

			all := everyTable(t, env)
			hidden("database", all)
			for _, want := range []string{"Bearer ***6789", "claude-cli", "beta=true", `\"plan\":\"max\"`, "kept", "X-Ratelimit-Remaining-Tokens\":[\"77\"]"} {
				if !strings.Contains(all, want) {
					t.Errorf("no %s in %s", want, all)
				}
			}
			for _, format := range []string{ExportCurl, ExportHTTP, ExportHAR} {
				w := env.do(t, "GET", "/api/http-dumps/export?format="+format+"&uuids="+uuid, "", nil)
				if w.Code != 200 {
					t.Fatalf("%s: %d", format, w.Code)
				}
				hidden(format, w.Body.String())
			}

			// «Send again» wants the keys and the body, and hides them again.
			path := "/api/http-dump/" + uuid + "/replay"
			if w := env.do(t, "POST", path, "", jsonType); w.Code != 422 || !strings.Contains(w.Body.String(), "a key in the body is stored masked") {
				t.Errorf("%d %s", w.Code, w.Body)
			}
			if w := env.do(t, "POST", path, `{"body":"{}"}`, jsonType); w.Code != 422 || !strings.Contains(w.Body.String(), "give the key again") {
				t.Errorf("%d %s", w.Code, w.Body)
			}
			res, got := replay(t, env, uuid, `{"url":"`+up.URL+`/again","headers":{"Authorization":"Bearer `+made[0]+`","X-Api-Key":null,"Cookie":null},"body":"{\"refresh_token\":\"`+made[4]+`\"}"}`)
			if strings.Contains(got.Body, made[4]) {
				t.Errorf("the answer shows the key: %+v", got)
			}
			hidden("answer of the replay", fmt.Sprint(res))
			hidden("database after the replay", everyTable(t, env))
		})
	}
}

// A dump without a key, sent again to a provider with one, hides it too.
func TestKeys_GivenOnlyToTheReplay(t *testing.T) {
	const key = "madeup-bearer-0123456789"
	for host, want := range map[string]bool{"api.openai.com": true, "api.shop.example": false} {
		req := &proxy.CapturedRequest{Host: host, URI: "/v1/files", URL: "https://" + host + "/v1/files", Headers: http.Header{"Authorization": {"Bearer " + key}}}
		proxy.MaskKeysLike(req, http.Header{}, req.URL, false)
		if masked := !strings.Contains(fmt.Sprint(proxy.DumpPayload(req, nil, 1, "")), key); masked != want {
			t.Errorf("%s: masked %v, want %v", host, masked, want)
		}
	}
}

// What the person's own app sends to another API is stored as it was sent.
func TestKeys_OtherHostsAreLeftAlone(t *testing.T) {
	for _, host := range []string{"api.shop.example", "notanthropic.com", "anthropic.com.evil.example"} {
		env := newMockEnv(t, nil)
		throughProxy(t, env, &proxy.Decision{Status: 200, Headers: map[string]string{"Set-Cookie": "s=cookie-of-the-answer"}, Body: []byte(`{"access_token":"token-of-the-answer"}`)},
			"POST", "http://"+host+"/login?key=key-in-the-query", http.Header{"Authorization": {"Bearer token-of-the-app"}, "Cookie": {"s=cookie-of-the-app"}}, `{"password":"word-of-the-app"}`)
		all := everyTable(t, env)
		for _, want := range []string{"cookie-of-the-answer", "token-of-the-answer", "key-in-the-query", "Bearer token-of-the-app", "cookie-of-the-app", "word-of-the-app"} {
			if !strings.Contains(all, want) {
				t.Errorf("%s: no %s in %s", host, want, all)
			}
		}
	}
}

// A key is found by the name of Azure's own header, and one that is known from a
// header also in the address, where no name tells it.
func TestKeys_HiddenInTheAddressAndUnderAzuresName(t *testing.T) {
	const key = "madeup+key/0123456789=abcdefgh"
	const escaped = "madeup%2Bkey%2F0123456789%3Dabcdefgh"
	azure, anthropic := "http://x.cognitiveservices.azure.com/language/analyze", "http://api.anthropic.com/v1/"
	bearer := http.Header{"Authorization": {"Bearer " + key}}
	for name, tt := range map[string]struct {
		url, body string
		h         http.Header
		where     string // what «send again» asks for once the headers are given
	}{
		"azure header":     {azure, "", http.Header{"Ocp-Apim-Subscription-Key": {key}}, "header Ocp-Apim-Subscription-Key"},
		"azure and a body": {azure, `{"note":"` + key + `"}`, http.Header{"Ocp-Apim-Subscription-Key": {key}}, "a key in the body"},
		"azure query":      {azure + "?subscription-key=" + escaped, "", http.Header{}, "subscription-key in the URL"},
		"path":             {anthropic + "keys/" + escaped + "/info?a=%2F1", "", bearer, "path of the URL"},
		"path, lower case": {anthropic + "keys/" + strings.ToLower(escaped[:12]) + escaped[12:] + "/info", "", bearer, "path of the URL"},
		"odd query name":   {anthropic + "info?k=" + escaped + "&a=%2F1", "", bearer, "k in the URL"},
		"name of a query":  {anthropic + "info?" + escaped + "=1&a=%2F1", "", bearer, "*** in the URL"},
		"name alone":       {anthropic + "info?" + escaped, "", bearer, "*** in the URL"},
		"path, plain /":    {anthropic + "keys/" + strings.Replace(escaped, "%2F", "/", 1) + "/info", "", bearer, "path of the URL"},
		"path, twice":      {anthropic + "keys/" + url.PathEscape(escaped) + "/info", "", bearer, "path of the URL"},
		"query, twice":     {anthropic + "info?k=" + url.QueryEscape(escaped), "", bearer, "k in the URL"},
		"query, plain /":   {anthropic + "info?k=" + strings.Replace(escaped, "%2F", "/", 1), "", bearer, "k in the URL"},
		"query, plain +":   {anthropic + "info?k=" + key, "", bearer, "k in the URL"},
		"query, + alone":   {anthropic + "info?k=" + strings.Replace(escaped, "%2B", "+", 1), "", bearer, "k in the URL"},
		"name, + alone":    {anthropic + "info?" + strings.Replace(escaped, "%2B", "+", 1) + "=1", "", bearer, "*** in the URL"},
		"broken %":         {anthropic + "info?k=%%%zz" + escaped, "", bearer, "query of the URL"},
		"plain %, twice":   {anthropic + "info?k=100%25+" + url.QueryEscape(escaped), "", bearer, "k in the URL"},
		"escaped in body":  {anthropic + "log", `{"note":"bad url ?k=` + escaped + `"}`, bearer, "a key in the body"},
		"cut body":         {anthropic + "log", strings.Repeat("a b ", proxy.MaxCapturedBody/4-5) + key, bearer, "were stored"},
	} {
		t.Run(name, func(t *testing.T) {
			env := newMockEnv(t, nil)
			uuid := throughProxy(t, env, &proxy.Decision{Status: 200}, "POST", tt.url, tt.h, tt.body)
			env.mod.replayClient = &http.Client{Transport: noNetwork{}}
			texts := everyTable(t, env)
			for _, format := range []string{ExportCurl, ExportHTTP, ExportHAR} {
				texts += env.do(t, "GET", "/api/http-dumps/export?format="+format+"&uuids="+uuid, "", nil).Body.String()
			}
			for _, part := range []string{"madeup+key/01", "madeup key", "madeup%2Bkey", "madeup%252Bkey", "madeup%2bkey", `madeup\u002bkey`} {
				if strings.Contains(texts, part) {
					t.Errorf("%s is in %s", part, texts[max(0, strings.Index(texts, part)-200):][:300])
				}
			}
			if strings.Contains(tt.url, "a=%2F1") && !strings.Contains(texts, "a=%2F1") {
				t.Error("the rest of the address was rewritten")
			}
			again := `{}`
			if tt.h.Get("Authorization") != "" {
				again = `{"headers":{"Authorization":"Bearer x"}}`
			}
			if w := env.do(t, "POST", "/api/http-dump/"+uuid+"/replay", again, jsonType); w.Code != 422 || !strings.Contains(w.Body.String(), tt.where) {
				t.Errorf("%d %s", w.Code, w.Body)
			}
		})
	}
}
