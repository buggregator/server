package webhooks

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/metrics"
	"github.com/buggregator/server/v2/internal/testport"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// quiet is how long a test waits to see that nothing more is sent.
const quiet = 50 * time.Millisecond

// newTestModule creates a module with short retry pauses, stopped at the end
// of the test.
func newTestModule(t *testing.T, webhooks []WebhookConfig) *Module {
	t.Helper()
	mod := New(webhooks, nil)
	mod.retryBaseDelay = 10 * time.Millisecond
	t.Cleanup(mod.Stop)
	return mod
}

// settle waits until cond holds, then a moment more for extra deliveries.
func settle(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the webhook deliveries")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(quiet)
}

func TestMatchEvent(t *testing.T) {
	tests := []struct {
		pattern   string
		eventType string
		want      bool
	}{
		{"*", "sentry", true},
		{"*", "ray", true},
		{"sentry", "sentry", true},
		{"Sentry", "sentry", true},
		{"sentry", "Sentry", true},
		{"sentry", "ray", false},
		{"ray", "sentry", false},
		{"smtp", "smtp", true},
	}

	for _, tt := range tests {
		t.Run(tt.pattern+"_"+tt.eventType, func(t *testing.T) {
			got := matchEvent(tt.pattern, tt.eventType)
			if got != tt.want {
				t.Errorf("matchEvent(%q, %q) = %v, want %v", tt.pattern, tt.eventType, got, tt.want)
			}
		})
	}
}

func TestModule_OnEventStored_DeliveresToMatchingWebhook(t *testing.T) {
	var mu sync.Mutex
	var received []webhookPayload

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("expected Content-Type application/json, got %s", ct)
		}

		body, _ := io.ReadAll(r.Body)
		var p webhookPayload
		json.Unmarshal(body, &p)

		mu.Lock()
		received = append(received, p)
		mu.Unlock()

		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	mod := newTestModule(t, []WebhookConfig{
		{Event: "sentry", URL: srv.URL, Retry: false},
	})

	ev := event.Event{
		UUID:      "test-uuid",
		Type:      "sentry",
		Payload:   json.RawMessage(`{"message":"test error"}`),
		Timestamp: 1234567890.123,
		Project:   "default",
	}

	mod.OnEventStored(ev)

	settle(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(received) >= 1 })

	mu.Lock()
	defer mu.Unlock()

	if len(received) != 1 {
		t.Fatalf("expected 1 delivery, got %d", len(received))
	}
	if received[0].UUID != "test-uuid" {
		t.Errorf("uuid = %q, want %q", received[0].UUID, "test-uuid")
	}
	if received[0].Type != "sentry" {
		t.Errorf("type = %q, want %q", received[0].Type, "sentry")
	}
	if received[0].Project != "default" {
		t.Errorf("project = %q, want %q", received[0].Project, "default")
	}
}

func TestModule_OnEventStored_WildcardMatchesAll(t *testing.T) {
	var count atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	mod := newTestModule(t, []WebhookConfig{
		{Event: "*", URL: srv.URL, Retry: false},
	})

	for _, evType := range []string{"sentry", "ray", "smtp", "monolog"} {
		mod.OnEventStored(event.Event{
			UUID:    "uuid-" + evType,
			Type:    evType,
			Payload: json.RawMessage(`{}`),
		})
	}

	settle(t, func() bool { return count.Load() >= 4 })

	if v := count.Load(); v != 4 {
		t.Errorf("expected 4 deliveries, got %d", v)
	}
}

func TestModule_OnEventStored_SkipsNonMatchingEvents(t *testing.T) {
	var count atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	mod := newTestModule(t, []WebhookConfig{
		{Event: "sentry", URL: srv.URL, Retry: false},
	})

	// Send a ray event — should NOT trigger the sentry-only webhook.
	mod.OnEventStored(event.Event{
		UUID:    "ray-uuid",
		Type:    "ray",
		Payload: json.RawMessage(`{}`),
	})

	time.Sleep(quiet)

	if v := count.Load(); v != 0 {
		t.Errorf("expected 0 deliveries for non-matching event, got %d", v)
	}
}

func TestModule_OnEventStored_MultipleWebhooks(t *testing.T) {
	var countA, countB atomic.Int32

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		countA.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		countB.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srvB.Close()

	mod := newTestModule(t, []WebhookConfig{
		{Event: "sentry", URL: srvA.URL, Retry: false},
		{Event: "*", URL: srvB.URL, Retry: false},
	})

	mod.OnEventStored(event.Event{
		UUID:    "test-uuid",
		Type:    "sentry",
		Payload: json.RawMessage(`{}`),
	})

	settle(t, func() bool { return countA.Load() >= 1 && countB.Load() >= 1 })

	if v := countA.Load(); v != 1 {
		t.Errorf("sentry webhook: expected 1, got %d", v)
	}
	if v := countB.Load(); v != 1 {
		t.Errorf("wildcard webhook: expected 1, got %d", v)
	}
}

func TestModule_OnEventStored_CustomHeaders(t *testing.T) {
	receivedAuth := make(chan string, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	mod := newTestModule(t, []WebhookConfig{
		{
			Event:   "*",
			URL:     srv.URL,
			Headers: map[string]string{"Authorization": "Bearer secret-token"},
			Retry:   false,
		},
	})

	mod.OnEventStored(event.Event{
		UUID:    "test-uuid",
		Type:    "sentry",
		Payload: json.RawMessage(`{}`),
	})

	select {
	case got := <-receivedAuth:
		if got != "Bearer secret-token" {
			t.Errorf("Authorization header = %q, want %q", got, "Bearer secret-token")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("webhook was not delivered")
	}
}

func TestModule_OnEventStored_RetriesOnServerError(t *testing.T) {
	var count atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := count.Add(1)
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	mod := newTestModule(t, []WebhookConfig{
		{Event: "*", URL: srv.URL, Retry: true},
	})

	mod.OnEventStored(event.Event{
		UUID:    "retry-uuid",
		Type:    "sentry",
		Payload: json.RawMessage(`{}`),
	})

	settle(t, func() bool { return count.Load() >= 3 })

	if v := count.Load(); v != 3 {
		t.Errorf("expected 3 attempts (2 failures + 1 success), got %d", v)
	}
}

func TestModule_OnEventStored_NoRetryWhenDisabled(t *testing.T) {
	var count atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	mod := newTestModule(t, []WebhookConfig{
		{Event: "*", URL: srv.URL, Retry: false},
	})

	mod.OnEventStored(event.Event{
		UUID:    "no-retry-uuid",
		Type:    "sentry",
		Payload: json.RawMessage(`{}`),
	})

	settle(t, func() bool { return count.Load() >= 1 })

	if v := count.Load(); v != 1 {
		t.Errorf("expected 1 attempt (no retry), got %d", v)
	}
}

func TestModule_FailedStatuses(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	tests := []struct {
		status   int
		attempts int32
	}{
		{http.StatusBadRequest, 1},
		{http.StatusUnauthorized, 1},
		{http.StatusNotFound, 1},
		{http.StatusRequestTimeout, 3},
		{http.StatusTooEarly, 3},
		{http.StatusTooManyRequests, 3},
		{http.StatusBadGateway, 3},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.status), func(t *testing.T) {
			logs.Reset()
			var count atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			sent := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sent"}, []string{"event", "url", "success"})
			mod := newTestModule(t, nil)
			mod.metrics = &metrics.Collector{WebhooksSentTotal: sent}
			mod.deliver(
				WebhookConfig{URL: srv.URL + "/SECRET", Retry: true},
				event.Event{UUID: "u", Type: "sentry", Payload: json.RawMessage(`{}`)},
			)

			if v := count.Load(); v != tt.attempts {
				t.Errorf("attempts = %d, want %d", v, tt.attempts)
			}
			for success, want := range map[string]float64{"true": 0, "false": 1} {
				var got dto.Metric
				if err := sent.WithLabelValues("sentry", srv.URL, success).Write(&got); err != nil {
					t.Fatal(err)
				}
				if v := got.GetCounter().GetValue(); v != want {
					t.Errorf("sent{success=%s} = %v, want %v", success, v, want)
				}
			}
			out := logs.String()
			if !strings.Contains(out, srv.URL) || !strings.Contains(out, fmt.Sprint(tt.status)) {
				t.Errorf("no address or status in the log: %s", out)
			}
			if strings.Contains(out, "SECRET") {
				t.Errorf("secret in the log: %s", out)
			}
		})
	}
}

func TestModule_RedirectWithoutTheEventIsAFailure(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	tests := []struct {
		status   int
		location string
		logged   string
	}{
		{http.StatusMovedPermanently, "https://new.example/SECRET?token=SECRET", "redirects_to=https://new.example"},
		{http.StatusFound, "https://new.example/SECRET?token=SECRET", "redirects_to=https://new.example"},
		{http.StatusSeeOther, "https://new.example/SECRET?token=SECRET", "redirects_to=https://new.example"},
		{http.StatusMovedPermanently, "/new", "redirects_to=http://127.0.0.1"},
		{http.StatusNotModified, "", "webhook rejected the event"},
		{http.StatusPermanentRedirect, "", "webhook rejected the event"},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.status, tt.location), func(t *testing.T) {
			logs.Reset()
			var count atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				if r.URL.Path == "/new" {
					return // 200 to the GET without the event
				}
				if tt.location != "" {
					w.Header().Set("Location", tt.location)
				}
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			sent := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sent"}, []string{"event", "url", "success"})
			mod := newTestModule(t, nil)
			mod.metrics = &metrics.Collector{WebhooksSentTotal: sent}
			mod.deliver(
				WebhookConfig{URL: srv.URL + "/SECRET", Retry: true},
				event.Event{UUID: "u", Type: "sentry", Payload: json.RawMessage(`{}`)},
			)

			if v := count.Load(); v != 1 {
				t.Errorf("requests = %d, want 1", v)
			}
			for success, want := range map[string]float64{"true": 0, "false": 1} {
				var got dto.Metric
				if err := sent.WithLabelValues("sentry", srv.URL, success).Write(&got); err != nil {
					t.Fatal(err)
				}
				if v := got.GetCounter().GetValue(); v != want {
					t.Errorf("sent{success=%s} = %v, want %v", success, v, want)
				}
			}
			out := logs.String()
			for _, want := range []string{srv.URL, fmt.Sprintf("status=%d", tt.status), tt.logged} {
				if !strings.Contains(out, want) {
					t.Errorf("no %q in the log: %s", want, out)
				}
			}
			if strings.Contains(out, "SECRET") {
				t.Errorf("secret in the log: %s", out)
			}
		})
	}
}

func TestModule_RedirectKeepsThePost(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, otherHost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d other host %v", status, otherHost), func(t *testing.T) {
				var got *http.Request
				var body []byte
				var srv *httptest.Server
				srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/new" {
						got = r
						body, _ = io.ReadAll(r.Body)
						return
					}
					target := srv.URL + "/new"
					if otherHost {
						target = strings.Replace(target, "127.0.0.1", "localhost", 1)
					}
					http.Redirect(w, r, target, status)
				}))
				defer srv.Close()

				mod := newTestModule(t, nil)
				err := mod.doRequest(WebhookConfig{
					URL:     srv.URL + "/SECRET",
					Headers: map[string]string{"X-Api-Key": "SECRET", "Authorization": "SECRET"},
				}, []byte(`{"uuid":"u"}`))
				if err != nil {
					t.Fatal(err)
				}
				if got == nil {
					t.Fatal("the redirect was not followed")
				}
				if got.Method != http.MethodPost || string(body) != `{"uuid":"u"}` {
					t.Errorf("got %s with body %q", got.Method, body)
				}
				if v := got.Header.Get("Content-Type"); v != "application/json" {
					t.Errorf("Content-Type = %q", v)
				}
				if otherHost {
					if out := fmt.Sprint(got.Header); strings.Contains(out, "SECRET") {
						t.Errorf("secret sent to another host: %s", out)
					}
				} else if got.Header.Get("X-Api-Key") != "SECRET" || got.Header.Get("Authorization") != "SECRET" {
					t.Errorf("configured headers lost on the same host: %v", got.Header)
				}
			})
		}
	}
}

func TestModule_RedirectLoopStops(t *testing.T) {
	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		http.Redirect(w, r, "/", http.StatusPermanentRedirect)
	}))
	defer srv.Close()

	if err := newTestModule(t, nil).doRequest(WebhookConfig{URL: srv.URL}, []byte(`{}`)); err == nil {
		t.Error("a redirect loop counts as delivered")
	}
	if v := count.Load(); v != maxRedirects {
		t.Errorf("requests = %d, want %d", v, maxRedirects)
	}
}

func TestModule_VerifySSLIsPerWebhook(t *testing.T) {
	var strictHits, insecureHits atomic.Int32

	// The test server's certificate is self-signed, so verification must fail.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/strict":
			strictHits.Add(1)
		case "/insecure":
			insecureHits.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	strict := WebhookConfig{Event: "*", URL: srv.URL + "/strict", VerifySSL: true}
	insecure := WebhookConfig{Event: "*", URL: srv.URL + "/insecure", VerifySSL: false}
	mod := newTestModule(t, []WebhookConfig{strict, insecure})

	// The insecure webhook goes first: its open connection must not be reused
	// by the strict one.
	if err := mod.doRequest(insecure, []byte(`{}`)); err != nil {
		t.Errorf("verify_ssl: false: unexpected error: %v", err)
	}

	err := mod.doRequest(strict, []byte(`{}`))
	var certErr *tls.CertificateVerificationError
	if !errors.As(err, &certErr) {
		t.Errorf("verify_ssl: true: expected a certificate error, got %v", err)
	}

	if v := insecureHits.Load(); v != 1 {
		t.Errorf("insecure webhook: expected 1 delivery, got %d", v)
	}
	if v := strictHits.Load(); v != 0 {
		t.Errorf("strict webhook: expected 0 deliveries, got %d", v)
	}
}

// blockingServer answers no request until release is called.
func blockingServer(t *testing.T) (url string, active *atomic.Int32, release func()) {
	t.Helper()
	active = new(atomic.Int32)
	gate := make(chan struct{})
	release = sync.OnceFunc(func() { close(gate) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server notices a cancelled request only after its body is read.
		_, _ = io.Copy(io.Discard, r.Body)
		active.Add(1)
		defer active.Add(-1)
		select {
		case <-gate:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(release)
	return srv.URL, active, release
}

func TestModule_OnEventStored_FullQueueDropsWithoutBlocking(t *testing.T) {
	url, active, _ := blockingServer(t)

	var healthy atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		healthy.Add(1)
	}))
	defer other.Close()

	dropped := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dropped"}, []string{"event", "url"})
	sent := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sent"}, []string{"event", "url", "success"})
	mod := New([]WebhookConfig{
		{Event: "sentry", URL: url},
		{Event: "ray", URL: other.URL},
	}, &metrics.Collector{WebhooksDroppedTotal: dropped, WebhooksSentTotal: sent})
	t.Cleanup(mod.Stop)

	ev := event.Event{UUID: "u", Type: "sentry", Payload: json.RawMessage(`{}`)}

	// Every worker is busy, then the queue is filled, then it overflows.
	for range workersPerWebhook {
		mod.OnEventStored(ev)
	}
	settle(t, func() bool { return active.Load() == workersPerWebhook })

	const extra = 10
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range queueSize + extra {
			mod.OnEventStored(ev)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("OnEventStored blocked on a full queue")
	}

	if v := active.Load(); v != workersPerWebhook {
		t.Errorf("concurrent requests = %d, want %d", v, workersPerWebhook)
	}
	var got dto.Metric
	if err := dropped.WithLabelValues("sentry", url).Write(&got); err != nil {
		t.Fatal(err)
	}
	if v := got.GetCounter().GetValue(); v != extra {
		t.Errorf("dropped = %v, want %d", v, extra)
	}

	// The stuck webhook does not hold back another one.
	mod.OnEventStored(event.Event{UUID: "r", Type: "ray", Payload: json.RawMessage(`{}`)})
	settle(t, func() bool { return healthy.Load() == 1 })
}

// Webhook URLs hold secrets (Slack: in the path) and /metrics may be open.
func TestModule_MetricsHideWebhookSecrets(t *testing.T) {
	tests := map[string]string{
		"https://hooks.example.com/services/T0/B0/SECRET":  "https://hooks.example.com",
		"http://example.com:8080/hook?token=SECRET#SECRET": "http://example.com:8080",
		"https://user:SECRET@example.com/hook":             "https://example.com",
		"https://example.com":                              "https://example.com",
		"example.com/SECRET":                               "invalid",
		"https://example.com/%zz/SECRET":                   "invalid",
		"":                                                 "invalid",
	}
	for raw, want := range tests {
		t.Run(raw, func(t *testing.T) {
			dropped := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dropped"}, []string{"event", "url"})
			sent := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "sent"}, []string{"event", "url", "success"})
			mod := New(nil, &metrics.Collector{WebhooksDroppedTotal: dropped, WebhooksSentTotal: sent})
			t.Cleanup(mod.Stop)

			mod.recordMetric("sentry", raw, true)
			mod.recordMetric("sentry", raw, false)
			mod.recordDrop("sentry", raw)

			reg := prometheus.NewRegistry()
			reg.MustRegister(dropped, sent)
			families, err := reg.Gather()
			if err != nil {
				t.Fatal(err)
			}
			series := 0
			for _, f := range families {
				for _, m := range f.GetMetric() {
					series++
					for _, l := range m.GetLabel() {
						if l.GetName() == "url" && l.GetValue() != want {
							t.Errorf("%s: url label = %q, want %q", f.GetName(), l.GetValue(), want)
						}
					}
				}
			}
			if series != 3 {
				t.Errorf("series = %d, want 3", series)
			}
		})
	}
}

func TestModule_LogsHideWebhookSecrets(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failing.Close()

	ev := event.Event{UUID: "u", Type: "sentry", Payload: json.RawMessage(`{}`)}
	mod := newTestModule(t, nil)
	for _, base := range []string{failing.URL, "http://" + testport.Nobody, "https://example.com/%zz"} {
		logs.Reset()
		mod.deliver(WebhookConfig{URL: base + "/SECRET?token=SECRET"}, ev)
		for _, msg := range []string{"webhook delivery failed", "webhook delivery exhausted all retries"} {
			if !strings.Contains(logs.String(), msg) {
				t.Errorf("%s: no log line %q", base, msg)
			}
		}
		if strings.Contains(logs.String(), "SECRET") {
			t.Errorf("%s: secret in the log: %s", base, logs.String())
		}
	}

	// A queue without workers or room: the event is dropped.
	logs.Reset()
	mod.queues = []*queue{{webhook: WebhookConfig{Event: "*", URL: failing.URL + "/SECRET"}, events: make(chan event.Event)}}
	mod.OnEventStored(ev)
	if got := logs.String(); !strings.Contains(got, "webhook queue is full") || strings.Contains(got, "SECRET") {
		t.Errorf("queue overflow log: %s", got)
	}
}

func TestModule_Stop(t *testing.T) {
	stop := func(t *testing.T, mod *Module) {
		t.Helper()
		done := make(chan struct{})
		go func() { defer close(done); mod.Stop() }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not return")
		}
	}
	ev := event.Event{UUID: "u", Type: "sentry", Payload: json.RawMessage(`{}`)}

	t.Run("cancels a running request", func(t *testing.T) {
		url, active, _ := blockingServer(t)
		mod := newTestModule(t, []WebhookConfig{{Event: "*", URL: url, Retry: true}})
		mod.OnEventStored(ev)
		settle(t, func() bool { return active.Load() == 1 })
		stop(t, mod)
	})

	t.Run("cancels the wait for a retry", func(t *testing.T) {
		var count atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			count.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		mod := newTestModule(t, []WebhookConfig{{Event: "*", URL: srv.URL, Retry: true}})
		mod.retryBaseDelay = time.Hour
		mod.OnEventStored(ev)
		settle(t, func() bool { return count.Load() == 1 })
		stop(t, mod)

		mod.OnEventStored(ev) // after Stop: ignored
		time.Sleep(quiet)
		if v := count.Load(); v != 1 {
			t.Errorf("requests = %d, want 1", v)
		}
	})
}

func TestModule_ReusesConnections(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 4<<10))
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	mod := newTestModule(t, nil)
	for range 5 {
		if err := mod.doRequest(WebhookConfig{URL: srv.URL}, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if v := conns.Load(); v != 1 {
		t.Errorf("connections = %d, want 1", v)
	}
}

func TestModule_ReusesConnectionsUnderLoad(t *testing.T) {
	for _, verifySSL := range []bool{true, false} {
		t.Run(fmt.Sprintf("verify_ssl=%v", verifySSL), func(t *testing.T) {
			var conns, count atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
			}))
			srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
				if s == http.StateNew {
					conns.Add(1)
				}
			}
			srv.Start()
			defer srv.Close()

			const events = 800
			mod := newTestModule(t, []WebhookConfig{{Event: "*", URL: srv.URL, VerifySSL: verifySSL}})
			for range events {
				mod.OnEventStored(event.Event{UUID: "u", Type: "sentry", Payload: json.RawMessage(`{}`)})
			}
			settle(t, func() bool { return count.Load() == events })

			// A few spare: a request may open a connection and then get a freed one.
			if v := conns.Load(); v > 2*workersPerWebhook {
				t.Errorf("connections = %d, want about %d", v, workersPerWebhook)
			}
		})
	}
}

func TestModule_OnEventStored_WarnsOncePerOverflow(t *testing.T) {
	// No workers: the test itself takes events out of the queue.
	q := &queue{webhook: WebhookConfig{Event: "*"}, events: make(chan event.Event, queueSize)}
	mod := &Module{ctx: context.Background(), queues: []*queue{q}}
	ev := event.Event{UUID: "u", Type: "sentry"}

	for range queueSize + 1 {
		mod.OnEventStored(ev)
	}
	if !q.dropping.Load() {
		t.Fatal("an overflow is not marked")
	}

	<-q.events
	mod.OnEventStored(ev)
	if !q.dropping.Load() {
		t.Error("one free slot ended the overflow: the next drop would warn again")
	}

	for len(q.events) >= queueSize/2 {
		<-q.events
	}
	mod.OnEventStored(ev)
	if q.dropping.Load() {
		t.Error("the overflow did not end with the queue half empty")
	}
}

func TestModule_NameAndType(t *testing.T) {
	mod := newTestModule(t, nil)
	if mod.Name() != "Webhooks" {
		t.Errorf("Name() = %q, want %q", mod.Name(), "Webhooks")
	}
	if mod.Type() != "webhooks" {
		t.Errorf("Type() = %q, want %q", mod.Type(), "webhooks")
	}
}
