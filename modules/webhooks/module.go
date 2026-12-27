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
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/metrics"
	"github.com/buggregator/server/v2/internal/module"
)

// WebhookConfig defines a single webhook from the configuration.
type WebhookConfig struct {
	Event     string            `yaml:"event"`      // Event type to match (e.g., "sentry", "*" for all).
	URL       string            `yaml:"url"`        // Target URL (http/https).
	Headers   map[string]string `yaml:"headers"`    // Custom HTTP headers.
	VerifySSL bool              `yaml:"verify_ssl"` // Verify SSL certificates.
	Retry     bool              `yaml:"retry"`      // Retry on failure (default: true).
}

const (
	// workersPerWebhook limits the concurrent requests to one webhook.
	workersPerWebhook = 8
	// queueSize is how many events wait for a free worker of one webhook;
	// events above it are dropped.
	queueSize = 1024
	// defaultRetryBaseDelay is the pause before the first retry; it doubles
	// with every next one.
	defaultRetryBaseDelay = 5 * time.Second
	// maxDrainBytes is how much of a response is read so that its connection
	// can be reused.
	maxDrainBytes = 8 << 10
	// maxRedirects is the limit of Go's client, which a custom CheckRedirect
	// turns off.
	maxRedirects = 10
)

// queue holds the deliveries of one webhook. Every webhook has its own, so an
// endpoint that is down or slow does not hold back the others.
type queue struct {
	webhook  WebhookConfig
	events   chan event.Event
	dropping atomic.Bool // warned about this overflow; reset when half empty
}

// Module implements the webhooks module.
type Module struct {
	module.BaseModule
	queues         []*queue
	metrics        *metrics.Collector
	retryBaseDelay time.Duration

	ctx    context.Context // cancelled by Stop
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// One client per TLS setting, so a webhook without certificate
	// verification does not turn it off for the others.
	strictClient   *http.Client
	insecureClient *http.Client
}

// New creates a new webhooks module with the given webhook configurations and
// starts its delivery workers; Stop ends them.
func New(webhooks []WebhookConfig, m *metrics.Collector) *Module {
	// Set defaults.
	for i := range webhooks {
		if webhooks[i].Headers == nil {
			webhooks[i].Headers = make(map[string]string)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	mod := &Module{
		metrics:        m,
		retryBaseDelay: defaultRetryBaseDelay,
		ctx:            ctx,
		cancel:         cancel,
		strictClient:   newHTTPClient(true),
		insecureClient: newHTTPClient(false),
	}

	for _, wh := range webhooks {
		q := &queue{webhook: wh, events: make(chan event.Event, queueSize)}
		mod.queues = append(mod.queues, q)
		for range workersPerWebhook {
			mod.wg.Go(func() { mod.work(q) })
		}
	}

	return mod
}

// Stop cancels the running deliveries, drops the queued ones and waits for the
// workers to end. Events stored after it are not delivered.
func (m *Module) Stop() {
	m.cancel()
	m.wg.Wait()
}

func (m *Module) Name() string { return "Webhooks" }
func (m *Module) Type() string { return "webhooks" }

// OnEventStored is called after any event is persisted.
// It queues the event for the matching webhooks and never blocks: when a queue
// is full, the event is dropped for that webhook.
func (m *Module) OnEventStored(ev event.Event) {
	if m.ctx.Err() != nil {
		return
	}
	for _, q := range m.queues {
		if !matchEvent(q.webhook.Event, ev.Type) {
			continue
		}
		select {
		case q.events <- ev:
			// Not at the first free slot: a slow endpoint frees them all the
			// time, and every next drop would warn again.
			if len(q.events) <= queueSize/2 {
				q.dropping.Store(false)
			}
		default:
			m.recordDrop(ev.Type, q.webhook.URL)
			if q.dropping.CompareAndSwap(false, true) {
				slog.Warn("webhook queue is full, dropping events",
					"url", safeURL(q.webhook.URL), "event", ev.Type, "queue_size", queueSize)
			}
		}
	}
}

// work delivers the queued events of one webhook until Stop.
func (m *Module) work(q *queue) {
	for {
		select {
		case <-m.ctx.Done():
			return
		case ev := <-q.events:
			m.deliver(q.webhook, ev)
		}
	}
}

// matchEvent checks if a webhook event pattern matches the event type.
// Supports exact match ("sentry") and wildcard ("*").
func matchEvent(pattern, eventType string) bool {
	if pattern == "*" {
		return true
	}
	return strings.EqualFold(pattern, eventType)
}

// webhookPayload is the JSON payload sent to webhook endpoints.
type webhookPayload struct {
	UUID      string          `json:"uuid"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
	Timestamp float64         `json:"timestamp"`
	Project   string          `json:"project,omitempty"`
}

// deliver sends the event to the webhook URL with retries.
func (m *Module) deliver(wh WebhookConfig, ev event.Event) {
	payload := webhookPayload{
		UUID:      ev.UUID,
		Type:      ev.Type,
		Payload:   ev.Payload,
		Timestamp: ev.Timestamp,
		Project:   ev.Project,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		slog.Error("webhook: failed to marshal payload", "err", err)
		return
	}

	maxAttempts := 1
	if wh.Retry {
		maxAttempts = 3
	}

	var lastErr error
	for attempt := range maxAttempts {
		if attempt > 0 {
			// Exponential backoff: 5s, 10s.
			select {
			case <-m.ctx.Done():
				return
			case <-time.After(m.retryBaseDelay << (attempt - 1)):
			}
		}

		lastErr = m.doRequest(wh, body)
		if lastErr == nil {
			m.recordMetric(ev.Type, wh.URL, true)
			return
		}
		if m.ctx.Err() != nil {
			return // cancelled by Stop, not a failure of the webhook
		}

		var status statusError
		if errors.As(lastErr, &status) && !status.temporary() {
			m.recordMetric(ev.Type, wh.URL, false)
			if status.location != "" {
				slog.Error("webhook address redirects without the event, not retrying; set the new address in its url",
					"url", safeURL(wh.URL), "event", ev.Type, "status", status.code,
					"redirects_to", status.location,
				)
				return
			}
			slog.Error("webhook rejected the event, not retrying",
				"url", safeURL(wh.URL), "event", ev.Type, "status", status.code,
			)
			return
		}

		slog.Warn("webhook delivery failed",
			"url", safeURL(wh.URL), "event", ev.Type, "attempt", attempt+1,
			"max_attempts", maxAttempts, "err", lastErr,
		)
	}

	m.recordMetric(ev.Type, wh.URL, false)
	slog.Error("webhook delivery exhausted all retries",
		"url", safeURL(wh.URL), "event", ev.Type, "err", lastErr,
	)
}

// statusError is an HTTP status that means the event was not accepted.
type statusError struct {
	code     int
	location string // where a redirect that was not followed leads, as safeURL
}

func (s statusError) Error() string {
	switch {
	case s.code >= 500:
		return fmt.Sprintf("server error: status %d", s.code)
	case s.code >= 400:
		return fmt.Sprintf("client error: status %d", s.code)
	}
	return fmt.Sprintf("not delivered: status %d", s.code)
}

// temporary reports whether the same request may succeed later. A 3xx and the
// other 4xx (wrong address, no access, bad request) give the same answer every
// time.
func (s statusError) temporary() bool {
	switch s.code {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	}
	return s.code >= 500
}

// doRequest performs a single HTTP POST to the webhook URL.
func (m *Module) doRequest(wh WebhookConfig, body []byte) error {
	ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, wh.URL, bytes.NewReader(body))
	if err != nil {
		// Only a bad URL gets here, and the error quotes it.
		return errors.New("create request: invalid webhook URL")
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Buggregator/Webhooks")
	for k, v := range wh.Headers {
		req.Header.Set(k, v)
	}

	client := m.insecureClient
	if wh.VerifySSL {
		client = m.strictClient
	}

	resp, err := client.Do(req)
	if err != nil {
		// url.Error puts the full URL in its text.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()
	// Without reading the body the connection is closed instead of reused.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))

	if resp.StatusCode >= 300 {
		status := statusError{code: resp.StatusCode}
		if loc, err := resp.Location(); err == nil {
			status.location = safeURL(loc.String())
		}
		return status
	}

	return nil
}

// safeURL is how a webhook URL appears in metrics and logs: scheme and host
// only. Webhook URLs often hold a secret in the user info, path or query;
// /metrics may be open to anyone, and logs get shipped and shared.
func safeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "invalid"
	}
	return u.Scheme + "://" + u.Host
}

func (m *Module) recordMetric(eventType, webhookURL string, success bool) {
	if m.metrics == nil {
		return
	}
	s := "false"
	if success {
		s = "true"
	}
	m.metrics.WebhooksSentTotal.WithLabelValues(eventType, safeURL(webhookURL), s).Inc()
}

func (m *Module) recordDrop(eventType, webhookURL string) {
	if m.metrics == nil {
		return
	}
	m.metrics.WebhooksDroppedTotal.WithLabelValues(eventType, safeURL(webhookURL)).Inc()
}

// newHTTPClient creates an HTTP client that verifies TLS certificates or skips
// the verification. It keeps an idle connection for every worker; the default
// of 2 per host would close most of them under load.
func newHTTPClient(verifySSL bool) *http.Client {
	var transport *http.Transport
	if verifySSL {
		transport = http.DefaultTransport.(*http.Transport).Clone()
	} else {
		transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // G402: the webhook sets verify_ssl: false
		}
	}
	transport.MaxIdleConnsPerHost = workersPerWebhook

	return &http.Client{
		Timeout:       10 * time.Second,
		Transport:     transport,
		CheckRedirect: checkRedirect,
	}
}

// checkRedirect follows only the redirects that repeat the POST with its body
// (307, 308). After 301, 302 and 303 Go's client sends a GET without the event,
// so the redirect itself becomes the answer.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if req.Method != http.MethodPost {
		return http.ErrUseLastResponse
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	// The configured headers often hold a secret, and so does the webhook URL,
	// which Go puts into Referer. Go itself removes only Authorization and
	// cookies, and keeps them for subdomains.
	if !strings.EqualFold(req.URL.Hostname(), via[0].URL.Hostname()) {
		req.Header = http.Header{
			"Content-Type": req.Header["Content-Type"],
			"User-Agent":   req.Header["User-Agent"],
		}
	}
	return nil
}
