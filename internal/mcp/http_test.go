package mcp

import (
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
	srv := httptest.NewServer(httpHandler("", server))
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
	srv := httptest.NewServer(httpHandler("secret", server))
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
