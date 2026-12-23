package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type interceptFunc func(*http.Request, []byte) *Decision

func (f interceptFunc) Intercept(r *http.Request, body []byte) *Decision { return f(r, body) }

// startProxy runs the proxy with rules in front of an HTTPS upstream and
// returns a client that trusts the proxy's CA.
func startProxy(t *testing.T, rules Interceptor) (client *http.Client, upstream string, calls *atomic.Int32, spy *spyStorer) {
	t.Helper()
	calls = &atomic.Int32{}
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, "real")
	}))
	t.Cleanup(up.Close)

	spy = &spyStorer{}
	m := New("127.0.0.1:0")
	m.SetEventService(spy)
	m.SetInterceptor(rules)
	s := m.TCPServers()[0].Starter.(*proxyServer)
	roots := x509.NewCertPool()
	roots.AddCert(up.Certificate())
	s.transport.TLSClientConfig = &tls.Config{RootCAs: roots}
	ctx, cancel := context.WithCancel(context.Background())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); s.Stop() })

	pool := x509.NewCertPool()
	pool.AddCert(s.ca.Leaf)
	tr := &http.Transport{
		Proxy:           http.ProxyURL(&url.URL{Scheme: "http", Host: s.listener.Addr().String()}),
		TLSClientConfig: &tls.Config{RootCAs: pool},
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}, up.URL, calls, spy
}

func (s *spyStorer) payload(t *testing.T, i int) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		if len(s.got) > i {
			raw := s.got[i].Payload
			s.mu.Unlock()
			var p map[string]any
			if err := json.Unmarshal(raw, &p); err != nil {
				t.Fatal(err)
			}
			return p
		}
		s.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("event %d was not stored", i)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestProxyRules_RespondOverHTTPS(t *testing.T) {
	rules := interceptFunc(func(r *http.Request, body []byte) *Decision {
		if r.URL.Path != "/limited" {
			return nil
		}
		return &Decision{Action: ActionRespond, Status: 429, Headers: map[string]string{"Retry-After": "30"},
			Body: []byte(`{"got":"` + string(body[:2]) + `"}`), Info: map[string]any{"rule_id": "r1"}}
	})
	client, upstream, calls, spy := startProxy(t, rules)

	// A body over the capture limit is read to its end, so the same tunnel
	// carries the next request.
	resp, err := client.Post(upstream+"/limited", "text/plain", strings.NewReader("hi"+strings.Repeat("x", maxBodySize+1000)))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "30" || string(body) != `{"got":"hi"}` {
		t.Fatalf("got %d %v %q", resp.StatusCode, resp.Header, body)
	}
	if calls.Load() != 0 {
		t.Fatal("the upstream was called")
	}
	resp, err = client.Get(upstream + "/other?a=1")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "real" || calls.Load() != 1 {
		t.Fatalf("unmatched request: %q, %d upstream calls", body, calls.Load())
	}

	p := spy.payload(t, 0)
	if p["proxy_rule"].(map[string]any)["rule_id"] != "r1" || p["response"].(map[string]any)["status_code"] != 429.0 {
		t.Fatalf("stored %v", p)
	}
	p = spy.payload(t, 1)
	if _, ok := p["proxy_rule"]; ok || p["url"] != upstream+"/other?a=1" {
		t.Fatalf("stored %v", p)
	}
}

func TestProxyRules_HeadAndNoContentHaveNoBody(t *testing.T) {
	for _, tt := range []struct {
		method string
		status int
	}{{"HEAD", 200}, {"GET", 204}, {"GET", 304}} {
		client, upstream, _, _ := startProxy(t, interceptFunc(func(*http.Request, []byte) *Decision {
			return &Decision{Action: ActionRespond, Status: tt.status, Body: []byte("body")}
		}))
		for range 2 { // the second one fails when the first left bytes behind
			req, _ := http.NewRequest(tt.method, upstream+"/", nil)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s %d: %v", tt.method, tt.status, err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || len(body) != 0 || resp.StatusCode != tt.status {
				t.Fatalf("%s %d: got %d %q %v", tt.method, tt.status, resp.StatusCode, body, err)
			}
		}
	}
}

func TestProxyRules_DelayThenPass(t *testing.T) {
	client, upstream, calls, _ := startProxy(t, interceptFunc(func(*http.Request, []byte) *Decision {
		return &Decision{Action: ActionPass, Delay: 120 * time.Millisecond}
	}))
	start := time.Now()
	resp, err := client.Get(upstream)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if d := time.Since(start); d < 120*time.Millisecond || calls.Load() != 1 {
		t.Fatalf("answered after %v, %d upstream calls", d, calls.Load())
	}
}

func TestProxyRules_Reset(t *testing.T) {
	client, upstream, calls, spy := startProxy(t, interceptFunc(func(*http.Request, []byte) *Decision {
		return &Decision{Action: ActionReset, Info: map[string]any{"action": "reset"}}
	}))
	_, err := client.Post(upstream, "text/plain", strings.NewReader("x"))
	if !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("err = %v, want connection reset", err)
	}
	if calls.Load() != 0 {
		t.Fatal("the upstream was called")
	}
	if p := spy.payload(t, 0); p["error"] == nil || p["response"] != nil {
		t.Fatalf("stored %v", p)
	}
}

func TestProxyRules_TimeoutHoldsUntilTheClientLeaves(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, upstream, _, spy := startProxy(t, interceptFunc(func(*http.Request, []byte) *Decision {
		// From here, not from the start: the handshake takes its own time.
		time.AfterFunc(300*time.Millisecond, cancel)
		return &Decision{Action: ActionTimeout}
	}))
	req, _ := http.NewRequestWithContext(ctx, "GET", upstream, nil)
	if _, err := client.Do(req); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the client's own cancel", err)
	}
	if p := spy.payload(t, 0); p["error"] == nil {
		t.Fatalf("stored %v", p)
	}
}

func TestClientConn_HangEndsWithTheServer(t *testing.T) {
	a, b := tcpPair(t)
	defer b.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		(&clientConn{Writer: a, raw: a, reader: bufio.NewReader(a)}).hang(ctx, time.Minute)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a held connection outlives the server")
	}
}

func TestCA_KeptBetweenRuns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ca")
	first, err := (&caStore{dir: dir}).get()
	if err != nil {
		t.Fatal(err)
	}
	second, err := (&caStore{dir: dir}).get()
	if err != nil {
		t.Fatal(err)
	}
	if !first.Leaf.Equal(second.Leaf) {
		t.Fatal("a restart made another CA")
	}
	if fi, err := os.Stat(filepath.Join(dir, caKeyFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", fi, err)
	}
	crt, _ := os.ReadFile(filepath.Join(dir, caCertFile))
	if string(crt) != string(certPEM(first)) {
		t.Fatal("ca.crt is not the CA certificate")
	}

	// The loaded CA signs certificates clients accept.
	host, err := generateHostCert(second, "api.example.com")
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(host.Certificate[0])
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(crt)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "api.example.com"}); err != nil {
		t.Fatal(err)
	}
}

func TestCA_BrokenFileIsKeptAndTheProxyStillStarts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, caKeyFile)
	if err := os.WriteFile(path, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ca, err := (&caStore{dir: dir}).get(); err != nil || ca == nil {
		t.Fatalf("no CA in memory: %v", err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "not a key" {
		t.Fatal("the file was overwritten")
	}
}

func TestCARoute_ServesTheCertificateOnly(t *testing.T) {
	m := New("")
	mux := http.NewServeMux()
	m.RegisterRoutes(mux, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/proxy/ca.crt", nil))
	pool := x509.NewCertPool()
	if w.Code != 200 || !pool.AppendCertsFromPEM(w.Body.Bytes()) {
		t.Fatalf("got %d %q", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "PRIVATE KEY") {
		t.Fatal("the private key is served")
	}
}

func TestRequestURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://api.example.com:443/a%2Fb?x=1&x=2": "https://api.example.com/a%2Fb?x=1&x=2",
		"https://api.example.com:8443/":             "https://api.example.com:8443/",
		"http://u:p@h:80/":                          "http://h/",
	} {
		u, _ := url.Parse(in)
		if got := requestURL(u); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func tcpPair(t *testing.T) (server, client net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if client, err = net.Dial("tcp", ln.Addr().String()); err != nil {
		t.Fatal(err)
	}
	if server, err = ln.Accept(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	return server, client
}

// A client that gives up during the delay: the real API is not called.
func TestProxyRules_DelayEndsWhenTheClientLeaves(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, upstream, calls, spy := startProxy(t, interceptFunc(func(*http.Request, []byte) *Decision {
		// The client leaves once the request is here: on a slow machine a
		// short timeout would end during the TLS handshake.
		cancel()
		return &Decision{Action: ActionPass, Delay: 700 * time.Millisecond}
	}))
	req, _ := http.NewRequestWithContext(ctx, "POST", upstream, strings.NewReader("x"))
	if _, err := client.Do(req); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if p := spy.payload(t, 0); p["error"] != ClientLeft {
		t.Fatalf("stored %v", p)
	}
	time.Sleep(700 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatal("the upstream was called for a client that left")
	}
}

// The delay reads from the tunnel: the next requests and a long body must
// come through it whole.
func TestProxyRules_DelayKeepsTheTunnel(t *testing.T) {
	client, upstream, calls, spy := startProxy(t, interceptFunc(func(*http.Request, []byte) *Decision {
		return &Decision{Action: ActionPass, Delay: 60 * time.Millisecond}
	}))
	for i, size := range []int{1, maxBodySize + 100000, 1} {
		start := time.Now()
		resp, err := client.Post(upstream, "text/plain", strings.NewReader(strings.Repeat("x", size)))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "real" || time.Since(start) < 60*time.Millisecond {
			t.Fatalf("request %d: %q after %v", i, body, time.Since(start))
		}
		spy.payload(t, i)
	}
	if calls.Load() != 3 {
		t.Fatalf("%d upstream calls", calls.Load())
	}
}
