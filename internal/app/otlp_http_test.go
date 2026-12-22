package app

import (
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

// The OTLP/HTTP port serves the three standard paths only, never the UI or
// the API behind the same handler; a taken port gives nil, not an exit.
func TestServeOTLPHTTP(t *testing.T) {
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "next") })

	if srv := serveOTLPHTTP(addr, next); srv != nil {
		t.Fatal("a taken port must give nil")
	}
	free.Close()

	srv := serveOTLPHTTP(addr, next)
	if srv == nil {
		t.Fatal("not started")
	}
	t.Cleanup(func() { _ = srv.Close() })

	for _, tt := range []struct {
		method, path string
		want         int
	}{
		{"POST", "/v1/traces", 200},
		{"POST", "/v1/logs", 200},
		{"POST", "/v1/metrics", 200},
		{"OPTIONS", "/v1/traces", 200},
		{"GET", "/", 404},
		{"GET", "/api/events", 404},
		{"DELETE", "/api/events", 404},
	} {
		req, _ := http.NewRequest(tt.method, "http://"+addr+tt.path, strings.NewReader(""))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tt.want {
			t.Errorf("%s %s = %d, want %d", tt.method, tt.path, resp.StatusCode, tt.want)
		}
	}
}
