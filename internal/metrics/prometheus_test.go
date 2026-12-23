package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// GET /metrics is a page of the UI for a browser and the Prometheus text for
// everyone else, whatever the client does not say.
func TestHandlePrometheus(t *testing.T) {
	h := HandlePrometheus(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "the page")
	}))

	for _, tt := range []struct {
		name, accept string
		page         bool
	}{
		{"chrome", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7", true},
		{"firefox", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8", true},
		{"prometheus 3", "application/openmetrics-text;version=1.0.0;escaping=allow-utf-8;q=0.6,application/openmetrics-text;version=0.0.1;q=0.5,text/plain;version=1.0.0;escaping=allow-utf-8;q=0.4,text/plain;version=0.0.4;q=0.3,*/*;q=0.2", false},
		{"prometheus 2", "application/openmetrics-text;version=1.0.0,application/openmetrics-text;version=0.0.1;q=0.75,text/plain;version=0.0.4;q=0.5,*/*;q=0.1", false},
		{"prometheus protobuf", "application/vnd.google.protobuf;proto=io.prometheus.client.MetricFamily;encoding=delimited;q=0.6,text/plain;version=0.0.4;q=0.3,*/*;q=0.2", false},
		{"curl", "*/*", false},
		{"no accept", "", false},
		{"java default", "text/html, image/gif, image/jpeg, *; q=.2, */*; q=.2", false},
		{"html alone", "text/html", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			if tt.accept != "" {
				req.Header.Set("Accept", tt.accept)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d", rec.Code)
			}
			if isPage := rec.Body.String() == "the page"; isPage != tt.page {
				t.Errorf("page = %v, want %v", isPage, tt.page)
			}
			if !tt.page {
				// The headers a scraper got before the page shared the address.
				plain := httptest.NewRecorder()
				promhttp.Handler().ServeHTTP(plain, req)
				if got, want := rec.Header().Get("Content-Type"), plain.Header().Get("Content-Type"); got != want {
					t.Errorf("Content-Type = %q, want %q", got, want)
				}
			}
			if got := rec.Header().Get("Vary"); got != "Accept" {
				t.Errorf("Vary = %q, want Accept", got)
			}
		})
	}
}
