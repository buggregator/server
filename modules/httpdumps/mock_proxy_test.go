package httpdumps

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A specific rule answers; the catch-all forwards the rest to the API, with
// Buggregator's own headers removed, and the exchange is captured.
func TestMockProxy_ForwardsUnmatched(t *testing.T) {
	var got struct {
		method, uri, body string
		header            http.Header
	}
	hits := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		b, _ := io.ReadAll(r.Body)
		got.method, got.uri, got.body, got.header = r.Method, r.RequestURI, string(b), r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Api", "real")
		w.Header().Set("Set-Cookie", "sid=1; Path=/; Domain=example.com")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"pay_1"}`))
	}))
	defer api.Close()

	env := newMockEnv(t, []MockRule{
		{Name: "declined", Method: "POST", Path: "/payments/charge", Status: 402, Body: `{"error":"card_declined"}`},
		{Name: "fallback", Method: "ANY", Path: "/payments/*", ProxyTo: api.URL + "/v1/"},
	})

	if w := env.do(t, "POST", "/mock/payments/charge", `{}`, nil); w.Code != 402 || hits != 0 {
		t.Fatalf("specific rule: %d, upstream hits %d", w.Code, hits)
	}

	w := env.do(t, "POST", "/mock/payments/refund?x=1", `{"amount":5}`, map[string]string{
		"Authorization":         "Bearer sk_live",
		"X-Buggregator-Project": "shop",
	})
	if w.Code != http.StatusCreated || w.Body.String() != `{"id":"pay_1"}` || w.Header().Get("X-Api") != "real" {
		t.Fatalf("forwarded answer: %d %q %v", w.Code, w.Body.String(), w.Header())
	}
	if w.Header().Get("Content-Security-Policy") == "" {
		t.Error("the forwarded answer lost the mock security headers")
	}
	if c := w.Header().Get("Set-Cookie"); strings.Contains(c, "Domain") || !strings.Contains(c, "Path=/mock/") {
		t.Errorf("Set-Cookie = %q, want it scoped to /mock", c)
	}
	if got.method != "POST" || got.uri != "/v1/payments/refund?x=1" || got.body != `{"amount":5}` {
		t.Errorf("upstream got %s %s %q", got.method, got.uri, got.body)
	}
	if got.header.Get("Authorization") != "Bearer sk_live" || got.header.Get("X-Buggregator-Project") != "" ||
		got.header.Get(mockForwardedHeader) != "1" || got.header.Get("X-Forwarded-Host") == "" {
		t.Errorf("upstream headers %v", got.header)
	}

	// An escaped slash reaches the API escaped (the rule matches the decoded path).
	if w := env.do(t, "GET", "/mock/payments/files/a%2Fb", "", nil); w.Code != http.StatusCreated || got.uri != "/v1/payments/files/a%2Fb" {
		t.Errorf("escaped path: %d, upstream got %s", w.Code, got.uri)
	}

	reqs := env.requests(t, "")
	if len(reqs) != 3 {
		t.Fatalf("captured %d requests, want 3", len(reqs))
	}
	var fwd map[string]any
	for _, ev := range reqs {
		if f, ok := mockField(t, ev)["forwarded"].(map[string]any); ok && strings.Contains(f["url"].(string), "refund") {
			fwd = f
			info := mockField(t, ev)
			if info["matched"] != true || info["rule_name"] != "fallback" || info["status"] != float64(201) {
				t.Errorf("mock field %v", info)
			}
			resp, _ := ev["payload"].(map[string]any)["response"].(map[string]any)
			if resp["status_code"] != float64(201) || resp["body"] != `{"id":"pay_1"}` {
				t.Errorf("response field %v", resp)
			}
		}
	}
	if fwd == nil || fwd["url"] != api.URL+"/v1/payments/refund?x=1" || fwd["status"] != float64(201) {
		t.Errorf("forwarded = %v", fwd)
	}
}

func TestMockProxy_Failures(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := "http://" + ln.Addr().String()
	ln.Close()

	for _, tc := range []struct {
		name, mode, proxyTo string
		hdr                 map[string]string
		code                int
		errPart             string
	}{
		{name: "API down", proxyTo: closed, code: 502, errPart: "connect"},
		{name: "cloud metadata always refused", proxyTo: "http://169.254.169.254/", code: 502, errPart: "not allowed"},
		{name: "public mode refuses loopback", mode: MockProxyPublic, proxyTo: closed, code: 502, errPart: "not allowed"},
		{name: "loop back to the mock server", proxyTo: closed, hdr: map[string]string{mockForwardedHeader: "1"}, code: 508, errPart: "points back"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newMockEnv(t, nil)
			if tc.mode != "" {
				env.mod.SetMockProxyTo(tc.mode)
			}
			env.mod.SetMockRules([]MockRule{{Path: "/api/*", ProxyTo: tc.proxyTo}})
			w := env.do(t, "GET", "/mock/api/x", "", tc.hdr)
			if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.errPart) {
				t.Errorf("got %d %s, want %d with %q", w.Code, w.Body.String(), tc.code, tc.errPart)
			}
			reqs := env.requests(t, "")
			if len(reqs) != 1 {
				t.Fatalf("captured %d, want 1", len(reqs))
			}
			fwd, _ := mockField(t, reqs[0])["forwarded"].(map[string]any)
			if e, _ := fwd["error"].(string); !strings.Contains(e, tc.errPart) {
				t.Errorf("forwarded = %v", fwd)
			}
		})
	}
}

// proxy_to comes from buggregator.yaml only; off skips such rules.
func TestMockProxy_ConfigOnly(t *testing.T) {
	env := newMockEnv(t, nil)
	if w := env.do(t, "POST", "/api/mocks", `{"path":"/a/*","proxy_to":"https://api.example.com"}`, nil); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "buggregator.yaml") {
		t.Errorf("create with proxy_to: %d %s", w.Code, w.Body.String())
	}
	rule := env.create(t, `{"path":"/b","body":"b"}`)
	if w := env.do(t, "PUT", "/api/mocks/"+rule.ID, `{"path":"/b","proxy_to":"https://api.example.com"}`, nil); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("update with proxy_to: %d %s", w.Code, w.Body.String())
	}

	env.mod.SetMockProxyTo(MockProxyOff)
	env.mod.SetMockRules([]MockRule{{Path: "/a/*", ProxyTo: "https://api.example.com/"}, {Path: "/c", Body: "c"}})
	if n := len(env.mod.mocks.config); n != 1 {
		t.Errorf("config rules with forwarding off = %d, want 1", n)
	}
}

func TestMockProxy_Validation(t *testing.T) {
	for _, bad := range []string{"ftp://x.example.com", "api.example.com", "https://u:p@api.example.com/", "https://api.example.com/?k=1", "https://"} {
		r := MockRule{Path: "/a/*", ProxyTo: bad}
		if verr, ok := r.Normalize().(ValidationError); !ok || verr["proxy_to"] == "" {
			t.Errorf("proxy_to %q accepted", bad)
		}
	}
	r := MockRule{Path: "/a/*", ProxyTo: "https://api.example.com/v1", Template: true}
	if verr, ok := r.Normalize().(ValidationError); !ok || verr["proxy_to"] == "" {
		t.Error("proxy_to with a template accepted")
	}
}

func TestProxyTarget(t *testing.T) {
	for _, tc := range []struct{ proxyTo, path, query, want string }{
		{"https://api.example.com", "/payments/1", "", "https://api.example.com/payments/1"},
		{"https://api.example.com/", "/payments/1", "a=1&b=2", "https://api.example.com/payments/1?a=1&b=2"},
		{"https://api.example.com/v1/", "/payments", "", "https://api.example.com/v1/payments"},
		{"http://127.0.0.1:9000/base", "/", "", "http://127.0.0.1:9000/base/"},
		// Escapes the client sent stay as sent.
		{"https://api.example.com", "/files/a%2Fb", "", "https://api.example.com/files/a%2Fb"},
		{"https://api.example.com/v1", "/files/a%2Fb/c%3Fd%23e%25f%20g", "x=%2F", "https://api.example.com/v1/files/a%2Fb/c%3Fd%23e%25f%20g?x=%2F"},
		{"https://api.example.com/a%2Fb/", "/c", "", "https://api.example.com/a%2Fb/c"},
	} {
		if got := proxyTarget(tc.proxyTo, tc.path, tc.query); got != tc.want {
			t.Errorf("proxyTarget(%q, %q, %q) = %q, want %q", tc.proxyTo, tc.path, tc.query, got, tc.want)
		}
	}
}

// An answer of the API that breaks off is stored as cut, and the client sees it
// broken too. Over real connections: a recorder cannot tell a broken end.
func TestMockProxy_CutAnswer(t *testing.T) {
	const part = "data: first\n\n"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/length" {
			w.Header().Set("Content-Length", "1000")
		}
		if r.URL.Path != "/empty" {
			_, _ = io.WriteString(w, part)
		}
		w.(http.Flusher).Flush()
		switch r.URL.Path {
		case "/whole":
		case "/leaves":
			<-r.Context().Done() // the stream goes on until the client has left
		default:
			panic(http.ErrAbortHandler)
		}
	}))
	defer api.Close()

	for _, tc := range []struct{ name, path, body, by string }{
		{"whole", "/whole", part, ""},
		{"the API breaks off, chunked", "/chunked", part, "server"},
		{"the API breaks off, Content-Length", "/length", part, "server"},
		{"the API breaks off before the body", "/empty", "", "server"},
		{"the client leaves", "/leaves", part, "client"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newMockEnv(t, []MockRule{{Path: "/*", ProxyTo: api.URL}})
			srv := httptest.NewServer(env.mux)
			defer srv.Close()
			client := &http.Client{Timeout: 10 * time.Second}
			resp, err := client.Get(srv.URL + "/mock" + tc.path)
			if err != nil {
				t.Fatalf("the status did not reach the client: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("status %d", resp.StatusCode)
			}
			if tc.by == "client" {
				if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
			} else {
				body, err := io.ReadAll(resp.Body)
				if string(body) != tc.body || (err != nil) != (tc.by == "server") {
					t.Errorf("the client got %q, error %v", body, err)
				}
			}

			var reqs []map[string]any
			for i := 0; i < 500 && len(reqs) == 0; i++ {
				time.Sleep(10 * time.Millisecond)
				reqs = env.requests(t, "")
			}
			if len(reqs) != 1 {
				t.Fatalf("captured %d requests, want 1", len(reqs))
			}
			stored, _ := reqs[0]["payload"].(map[string]any)["response"].(map[string]any)
			if stored["status_code"] != float64(200) || stored["body"] != tc.body {
				t.Errorf("stored response %v", stored)
			}
			cut, _ := stored["cut"].(map[string]any)
			by, _ := cut["by"].(string)
			if reason, _ := cut["error"].(string); by != tc.by || (reason != "") != (tc.by != "") {
				t.Errorf("stored cut %v, want one by %q", cut, tc.by)
			}
		})
	}
}
