package mcp

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`

// TestHTTPHandler_RefusesCrossSiteRequests: a web page cannot call the local
// MCP endpoint from the browser (GHSA-89xv-2j6f-qhc8); MCP clients still can.
func TestHTTPHandler_RefusesCrossSiteRequests(t *testing.T) {
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)
	srv := httptest.NewServer(httpHandler("", nil, nil, server))
	t.Cleanup(srv.Close)

	cases := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"mcp client", map[string]string{"Content-Type": "application/json"}, http.StatusOK},
		{"cross-site page, json", map[string]string{"Content-Type": "application/json", "Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"cross-site page, origin only", map[string]string{"Content-Type": "application/json", "Origin": "https://evil.example"}, http.StatusForbidden},
		{"simple form post, text/plain", map[string]string{"Content-Type": "text/plain"}, http.StatusUnsupportedMediaType},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, _ := http.NewRequest("POST", srv.URL+"/", strings.NewReader(initializeBody))
			req.Header.Set("Accept", "application/json, text/event-stream")
			for k, v := range c.headers {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != c.want {
				t.Errorf("status %d, want %d", resp.StatusCode, c.want)
			}
		})
	}
}

// TestHTTPHandler_AuthToken: with a token set, requests without it are refused.
func TestHTTPHandler_AuthToken(t *testing.T) {
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)
	srv := httptest.NewServer(httpHandler("secret", nil, nil, server))
	t.Cleanup(srv.Close)

	for token, want := range map[string]int{"": http.StatusUnauthorized, "secret": http.StatusOK} {
		req, _ := http.NewRequest("POST", srv.URL+"/", strings.NewReader(initializeBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("token %q: status %d, want %d", token, resp.StatusCode, want)
		}
	}
}

// TestHTTPHandler_Host: on a connection to a non-loopback address (a
// container) a browser request must name an allowed Host, as on the main
// port; MCP clients, which send no Origin, connect by any name.
func TestHTTPHandler_Host(t *testing.T) {
	listed := []string{"bugs.test"}
	cases := []struct {
		name, host, origin, fetchSite string
		token, sent                   string
		origins, hosts                []string
		want                          int
	}{
		{name: "browser, other host", host: "other.example:8001", origin: "http://other.example:8001", want: 403},
		{name: "browser, other host, fetch metadata only", host: "other.example:8001", fetchSite: "same-origin", want: 403},
		{name: "browser, host not in the list", host: "other.example:8001", origin: "http://other.example:8001", hosts: listed, want: 403},
		{name: "browser, allowed_hosts", host: "bugs.test:8001", origin: "http://bugs.test:8001", hosts: listed, want: 200},
		{name: "browser, allowed_hosts any", host: "other.example:8001", origin: "http://other.example:8001", hosts: []string{"*"}, want: 200},
		{name: "browser, host of a cors origin", host: "app.example", origin: "http://app.example", origins: []string{"*", "http://app.example"}, want: 200},
		{name: "browser, localhost", host: "localhost:8001", origin: "http://localhost:8001", want: 200},
		{name: "browser, 127.0.0.1", host: "127.0.0.1:8001", origin: "http://127.0.0.1:8001", want: 200},
		{name: "client, localhost", host: "localhost:8001", want: 200},
		{name: "client, 127.0.0.1", host: "127.0.0.1:8001", want: 200},
		{name: "client, compose service name", host: "buggregator:8001", want: 200},
		{name: "token, client on another machine", host: "bugs.example.com:8001", token: "secret", sent: "secret", want: 200},
		{name: "token, client without it", host: "bugs.example.com:8001", token: "secret", want: 401},
		{name: "token, browser, other host", host: "other.example:8001", origin: "http://other.example:8001", token: "secret", sent: "secret", want: 403},
		{name: "token, browser, allowed_hosts", host: "bugs.test:8001", origin: "http://bugs.test:8001", token: "secret", sent: "secret", hosts: listed, want: 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)
			r := httptest.NewRequest("POST", "http://"+c.host+"/mcp", strings.NewReader(initializeBody))
			r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(172, 17, 0, 2), Port: 8001}))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			for k, v := range map[string]string{"Origin": c.origin, "Sec-Fetch-Site": c.fetchSite} {
				if v != "" {
					r.Header.Set(k, v)
				}
			}
			if c.sent != "" {
				r.Header.Set("Authorization", "Bearer "+c.sent)
			}
			w := httptest.NewRecorder()
			httpHandler(c.token, c.origins, c.hosts, server).ServeHTTP(w, r)
			if w.Code != c.want {
				t.Fatalf("status %d, want %d (%s)", w.Code, c.want, w.Body.String())
			}
			if c.want == 403 && !strings.Contains(w.Body.String(), "ALLOWED_HOSTS") {
				t.Errorf("the refusal does not name the setting: %s", w.Body.String())
			}
		})
	}
}
