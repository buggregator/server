package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A client that trusts the proxy's CA reaches an HTTPS upstream through
// CONNECT, several requests per tunnel, and each exchange is recorded.
func TestProxy_ConnectRecordsHTTPS(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, r.URL.Path+" "+string(body))
	}))
	defer up.Close()

	spy := &spyStorer{}
	m := New("127.0.0.1:0")
	if s := m.TCPServers(); s != nil {
		t.Fatalf("a module without the event service gave servers: %v", s)
	}
	m.SetEventService(spy)
	s := m.TCPServers()[0].Starter.(*proxyServer)
	upstreamCAs := x509.NewCertPool()
	upstreamCAs.AddCert(up.Certificate())
	s.transport.TLSClientConfig = &tls.Config{RootCAs: upstreamCAs}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	defer cancel() // before Stop, as the app does

	proxyCA := x509.NewCertPool()
	proxyCA.AddCert(caLeaf(t, s))
	tr := &http.Transport{
		Proxy:           http.ProxyURL(&url.URL{Scheme: "http", Host: s.listener.Addr().String()}),
		TLSClientConfig: &tls.Config{RootCAs: proxyCA},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	for _, path := range []string{"/a", "/b"} {
		resp, err := client.Post(up.URL+path, "text/plain", strings.NewReader("hi"))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated || string(body) != path+" hi" {
			t.Errorf("%s: %d %q", path, resp.StatusCode, body)
		}
	}

	// An exchange is recorded after its answer went out.
	recorded := func() int {
		spy.mu.Lock()
		defer spy.mu.Unlock()
		return len(spy.got)
	}
	for i := 0; i < 500 && recorded() < 2; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if len(spy.got) != 2 {
		t.Fatalf("recorded %d exchanges, want 2", len(spy.got))
	}
	for i, path := range []string{"/a", "/b"} {
		inc := spy.got[i]
		if inc.Type != "http-dump" || !json.Valid(inc.Payload) || !strings.Contains(string(inc.Payload), `"uri":"`+path+`"`) {
			t.Errorf("event %d = %s %s", i, inc.Type, inc.Payload)
		}
	}
}

func caLeaf(t *testing.T, s *proxyServer) *x509.Certificate {
	t.Helper()
	ca, err := s.ca.Get()
	if err != nil {
		t.Fatal(err)
	}
	return ca.Leaf
}
