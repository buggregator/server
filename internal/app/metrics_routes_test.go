package app

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/metrics"
)

const browserAccept = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"

// Who gets what on the main port, with auth on: /metrics needs no login for a
// scraper and is the UI page for a browser; the JSON stays behind auth. With
// metrics.addr set, /metrics on the main port is the page for everyone and the
// own server gives metrics to everyone, a browser included.
func TestRegisterMetrics(t *testing.T) {
	routes := func(addr string) *http.ServeMux {
		a := &App{metrics: &metrics.Collector{}}
		a.cfg.Metrics.Addr = addr
		page := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "page") })
		deny := func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
		}
		mux := http.NewServeMux()
		mux.Handle("/", page)
		a.registerMetrics(mux, deny, page)
		return mux
	}

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	free.Close()

	shared, separate := routes(""), routes(addr)
	for _, tt := range []struct {
		name         string
		mux          *http.ServeMux
		path, accept string
		want         string
	}{
		{"shared, browser", shared, "/metrics", browserAccept, "page"},
		{"shared, curl", shared, "/metrics", "*/*", "metrics"},
		{"shared, json", shared, "/api/metrics", "*/*", "401"},
		{"separate, browser", separate, "/metrics", browserAccept, "page"},
		{"separate, curl", separate, "/metrics", "*/*", "page"},
		{"separate, json", separate, "/api/metrics", "*/*", "401"},
	} {
		req := httptest.NewRequest(http.MethodGet, tt.path, nil)
		req.Header.Set("Accept", tt.accept)
		rec := httptest.NewRecorder()
		tt.mux.ServeHTTP(rec, req)
		if got := answer(rec.Code, rec.Body.String()); got != tt.want {
			t.Errorf("%s: got %s, want %s", tt.name, got, tt.want)
		}
	}

	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/metrics", nil)
	req.Header.Set("Accept", browserAccept)
	var resp *http.Response
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if resp, err = http.DefaultClient.Do(req); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if got := answer(resp.StatusCode, string(body)); got != "metrics" {
		t.Errorf("own server, browser: got %s, want metrics", got)
	}
}

func answer(code int, body string) string {
	switch {
	case code == http.StatusUnauthorized:
		return "401"
	case strings.Contains(body, "# TYPE go_goroutines"):
		return "metrics"
	}
	return body
}
