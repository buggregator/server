package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The time of a call runs to the end of its answer, not to its headers: a
// streamed answer may go on long after them.
func TestProxyAndRecord_DurationOfStream(t *testing.T) {
	const pause = 300 * time.Millisecond
	for _, tc := range []struct {
		name string
		cut  bool
	}{{"whole", false}, {"cut by the server", true}} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: first\n\n")
				w.(http.Flusher).Flush()
				time.Sleep(pause)
				if tc.cut {
					panic(http.ErrAbortHandler)
				}
				_, _ = io.WriteString(w, "data: last\n\n")
			}))
			defer upstream.Close()

			spy := &spyStorer{}
			s := newProxyServer("", spy)
			req, err := http.NewRequest(http.MethodGet, upstream.URL+"/events", nil)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			s.proxyAndRecord(context.Background(), &out, req, "http")

			if len(spy.got) != 1 {
				t.Fatalf("%d events stored, want 1", len(spy.got))
			}
			var p struct {
				DurationMs float64 `json:"duration_ms"`
			}
			if err := json.Unmarshal(spy.got[0].Payload, &p); err != nil {
				t.Fatal(err)
			}
			if p.DurationMs < float64(pause.Milliseconds()) {
				t.Errorf("duration_ms = %v, want at least %d", p.DurationMs, pause.Milliseconds())
			}
			if _, err := http.ReadResponse(bufio.NewReader(&out), req); err != nil {
				t.Errorf("the client's answer: %v", err)
			}
		})
	}
}
