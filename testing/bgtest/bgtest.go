// Package bgtest checks in a Go test what the app under test sent to
// Buggregator: mails, SMS, HTTP calls, logs, traces and errors.
//
//	func TestSignup(t *testing.T) {
//		bg := bgtest.New(t)
//		bg.FailOnErrors() // the test fails if the app reports an error
//
//		signUp("user@example.com")
//
//		mail := bg.WaitForEmail(bgtest.Email{To: "user@example.com"})
//		code := bg.Codes(mail)[0]
//		...
//	}
//
// It needs Buggregator v2.23.0 or newer; Where, Search, Match and the waits for
// logs and traces need v2.25.0.
package bgtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Client talks to one Buggregator on behalf of one test. Every failed call
// ends the test with t.Fatal.
type Client struct {
	t      testing.TB
	url    string
	token  string
	cursor string
}

// Option changes a Client.
type Option func(*Client)

// WithURL sets Buggregator's address. Default: $BUGGREGATOR_URL, else
// http://localhost:8000.
func WithURL(u string) Option { return func(c *Client) { c.url = u } }

// WithToken sets the API token, needed only when Buggregator has auth on.
// Default: $BUGGREGATOR_TOKEN.
func WithToken(token string) Option { return func(c *Client) { c.token = token } }

// New connects t to Buggregator. Only events that arrive from now on count.
func New(t testing.TB, opts ...Option) *Client {
	t.Helper()
	c := &Client{t: t, url: os.Getenv("BUGGREGATOR_URL"), token: os.Getenv("BUGGREGATOR_TOKEN")}
	for _, o := range opts {
		o(c)
	}
	if c.url == "" {
		c.url = "http://localhost:8000"
	}
	c.url = strings.TrimRight(c.url, "/")
	c.Reset()
	return c
}

// Reset forgets the events so far: the next calls see only newer ones.
func (c *Client) Reset() {
	c.t.Helper()
	var res struct {
		Cursor string `json:"cursor"`
	}
	c.get("/api/events/cursor", nil, 0, &res)
	c.cursor = res.Cursor
}

// Event is a stored event; the shape of Payload depends on Type.
type Event struct {
	UUID      string          `json:"uuid"`
	Type      string          `json:"type"`
	Project   string          `json:"project"`
	Timestamp float64         `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

// Query selects events of any type.
type Query struct {
	Type    string        // "http-dump", "sentry", "monolog"...; empty = any
	Project string        // empty = any
	Q       string        // words the payload must contain, any case
	Filters url.Values    // feed filters: level, env, host, tag=name:value, not.level...
	Where   url.Values    // fields of the event: {"to": {"*@example.com"}}; whole value, any case, * for any characters, any of the values
	Search  string        // words in the summary or the text of the event, as a reader sees it
	Match   string        // a regular expression over what Search reads; not with Search
	Timeout time.Duration // default 15s, at most 60s
}

// Email selects a mail. To, From and Cc match a part of the address or name,
// in any case.
type Email struct {
	To, From, Cc    string
	Subject         string // the whole subject
	SubjectContains string
	SubjectRegex    string
	BodyContains    string
	Project         string
	Timeout         time.Duration // default 15s, at most 60s
}

// SMS selects a text message. To and From match a part of the number.
type SMS struct {
	To, From        string
	MessageContains string
	Gateway         string // "twilio", "vonage"...
	Project         string
	Timeout         time.Duration // default 15s, at most 60s
}

// WaitForEvent returns the newest event that fits q, waiting for one if needed.
func (c *Client) WaitForEvent(q Query) Event {
	c.t.Helper()
	var ev Event
	c.wait("/api/events/wait", q.values(), q.Timeout, &ev)
	return ev
}

// WaitForEvents waits until n events (up to 100) fit q and returns them,
// oldest first.
func (c *Client) WaitForEvents(n int, q Query) []Event {
	c.t.Helper()
	v := q.values()
	v.Set("count", strconv.Itoa(n))
	var res struct {
		Data []Event `json:"data"`
	}
	c.wait("/api/events/wait", v, q.Timeout, &res)
	return res.Data
}

// WaitForEmail returns the newest mail that fits m, waiting for one if needed.
func (c *Client) WaitForEmail(m Email) Event {
	c.t.Helper()
	var ev Event
	c.wait("/api/smtp/messages/wait", params(
		"to", m.To, "from", m.From, "cc", m.Cc, "subject", m.Subject, "subject_contains", m.SubjectContains,
		"subject_regex", m.SubjectRegex, "body_contains", m.BodyContains, "project", m.Project), m.Timeout, &ev)
	return ev
}

// WaitForSMS returns the newest SMS that fits m, waiting for one if needed.
func (c *Client) WaitForSMS(m SMS) Event {
	c.t.Helper()
	var ev Event
	c.wait("/api/sms/messages/wait", params(
		"to", m.To, "from", m.From, "message_contains", m.MessageContains, "gateway", m.Gateway, "project", m.Project), m.Timeout, &ev)
	return ev
}

// LogQuery selects log lines of Monolog, Sentry and OpenTelemetry.
type LogQuery struct {
	Level   string // trace, debug, info, warn, error, fatal; a comma list is any of them
	Source  string // monolog, sentry, otel; a comma list is any of them
	Channel string // the whole Monolog channel
	Service string // the whole service name of a Sentry or OpenTelemetry line
	TraceID string
	SpanID  string
	Search  string // words in the message or in a value of the attributes
	Match   string // a regular expression over what Search reads; not with Search
	Project string
	Timeout time.Duration // default 15s, at most 60s
}

// Log is a log line.
type Log struct {
	Source     string          `json:"source"` // monolog, sentry, otel
	ID         string          `json:"id"`     // the event's uuid for Monolog
	Level      string          `json:"level"`  // trace, debug, info, warn, error, fatal
	LevelName  string          `json:"level_name"`
	Body       string          `json:"body"`
	Channel    string          `json:"channel"`
	Service    string          `json:"service_name"`
	TraceID    string          `json:"trace_id"`
	SpanID     string          `json:"span_id"`
	Timestamp  string          `json:"timestamp"` // ISO 8601, UTC
	Project    string          `json:"project"`
	Attributes json.RawMessage `json:"attributes"` // for Monolog {"context": ..., "extra": ...}
}

// WaitForLog returns the newest log line that fits q, waiting for one if needed.
func (c *Client) WaitForLog(q LogQuery) Log {
	c.t.Helper()
	var line Log
	c.wait("/api/logs/wait", q.values(), q.Timeout, &line)
	return line
}

// WaitForLogs waits until n log lines (up to 100) fit q and returns them,
// oldest first.
func (c *Client) WaitForLogs(n int, q LogQuery) []Log {
	c.t.Helper()
	v := q.values()
	v.Set("count", strconv.Itoa(n))
	var res struct {
		Data []Log `json:"data"`
	}
	c.wait("/api/logs/wait", v, q.Timeout, &res)
	return res.Data
}

// TraceQuery selects traces of Sentry and OpenTelemetry. A trace comes in parts:
// it fits once all that has come of it does. So wait for HasRoot when the
// request must be done, or for the Spans the test needs.
type TraceQuery struct {
	TraceID     string
	Name        string        // the whole name of the root transaction, any case, * for any characters: "GET /api/*"
	Service     string        // a part of the trace is of this service, as Name
	Source      string        // "sentry" or "otel"
	HasRoot     bool          // the root transaction has come
	HasErrors   bool          // a failed span, a Sentry error, or a log line of level error or fatal
	NPlusOne    bool          // a repeated query
	MinDuration time.Duration // of the whole trace
	MinSpans    int           // spans and transactions
	Spans       []Span        // each is met by a span of the trace
	Search      string        // words in the names, attributes (key=value) and events of the spans
	Regex       bool          // Search is a regular expression
	Project     string
	Timeout     time.Duration // default 15s, at most 60s
}

// Span is a condition on one span; all its fields must hold. A text is the
// whole value, any case, * for any characters.
type Span struct {
	Op          string         `json:"op,omitempty"`
	Description string         `json:"description,omitempty"`
	Service     string         `json:"service_name,omitempty"`
	PeerType    string         `json:"peer_type,omitempty"` // db, http, cache, queue, unknown
	IsError     bool           `json:"is_error,omitempty"`
	Attributes  map[string]any `json:"attributes,omitempty"` // a text, a number, or a list of these: any of them
}

// Trace sums up a trace.
type Trace struct {
	TraceID       string   `json:"trace_id"`
	TransactionID string   `json:"transaction_id"` // of the root; empty while it has not come
	Name          string   `json:"transaction_name"`
	Op            string   `json:"op"`
	Status        string   `json:"status"` // "error" when ErrorCount is above 0
	DurationMS    float64  `json:"duration_ms"`
	Services      []string `json:"services"`
	Sources       []string `json:"sources"`
	Projects      []string `json:"projects"`
	SpanCount     int      `json:"span_count"`
	ErrorCount    int      `json:"error_count"` // FailedSpans + Exceptions + ErrorLogs
	FailedSpans   int      `json:"failed_spans"`
	Exceptions    int      `json:"exceptions"`
	ErrorLogs     int      `json:"error_logs"`
	NPlusOneCount int      `json:"n_plus_one_count"`
}

// WaitForTrace returns the first trace that fits q, waiting for one if needed.
func (c *Client) WaitForTrace(q TraceQuery) Trace {
	c.t.Helper()
	return c.WaitForTraces(1, q)[0]
}

// WaitForTraces waits until n traces (up to 100) fit q and returns them, the
// least recently changed first.
func (c *Client) WaitForTraces(n int, q TraceQuery) []Trace {
	c.t.Helper()
	v := params("trace_id", q.TraceID, "name", q.Name, "service", q.Service, "source", q.Source, "search", q.Search, "project", q.Project)
	for name, on := range map[string]bool{"has_root": q.HasRoot, "has_errors": q.HasErrors, "n_plus_one": q.NPlusOne, "regex": q.Regex} {
		if on {
			v.Set(name, "true")
		}
	}
	if q.MinDuration != 0 {
		v.Set("min_duration_ms", strconv.FormatFloat(float64(q.MinDuration)/float64(time.Millisecond), 'f', -1, 64))
	}
	if q.MinSpans != 0 {
		v.Set("min_spans", strconv.Itoa(q.MinSpans))
	}
	if len(q.Spans) > 0 {
		spans, err := json.Marshal(q.Spans)
		if err != nil {
			c.t.Fatalf("buggregator: Spans: %v", err)
		}
		v.Set("spans", string(spans))
	}
	v.Set("count", strconv.Itoa(n))
	var res struct {
		Data []Trace `json:"data"`
	}
	c.wait("/api/traces/find/wait", v, q.Timeout, &res)
	return res.Data
}

// Codes returns the one-time codes (4 to 8 digits) in a mail or an SMS.
func (c *Client) Codes(ev Event) []string {
	c.t.Helper()
	if ev.Type != "smtp" && ev.Type != "sms" {
		c.t.Fatalf("buggregator: Codes needs a mail or an SMS, got %q", ev.Type)
	}
	var res struct {
		Data []string `json:"data"`
	}
	c.get("/api/"+ev.Type+"/message/"+url.PathEscape(ev.UUID)+"/codes", nil, 0, &res)
	return res.Data
}

// Links returns the URLs in a mail.
func (c *Client) Links(ev Event) []string {
	c.t.Helper()
	var res struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	c.get("/api/smtp/message/"+url.PathEscape(ev.UUID)+"/links", nil, 0, &res)
	links := make([]string, len(res.Data))
	for i, l := range res.Data {
		links[i] = l.URL
	}
	return links
}

// Errors says what AssertNoErrors looks at.
type Errors struct {
	// Project: empty = any. A numeric project in a Sentry DSN
	// (http://key@host:8000/1) is "default". The HTTP proxy knows no project:
	// "proxy_5xx" checks all proxied calls whatever is set here.
	Project string
	// Include: "sentry" (the default), "monolog_error", "proxy_5xx".
	Include []string
	// Settle waits this long first: an SDK may send an error after the
	// request that caused it has been answered.
	Settle time.Duration
}

// AssertNoErrors marks the test failed if the app reported errors since New
// or Reset. At most one Errors may be given.
func (c *Client) AssertNoErrors(opts ...Errors) {
	c.t.Helper()
	var o Errors
	if len(opts) > 0 {
		o = opts[0]
	}
	time.Sleep(o.Settle)
	var res struct {
		OK         bool `json:"ok"`
		ErrorCount int  `json:"error_count"`
		Violations []struct {
			Source  string `json:"source"`
			Message string `json:"message"`
			UUID    string `json:"uuid"`
		} `json:"violations"`
	}
	v := params("project", o.Project, "include", strings.Join(o.Include, ","), "since", c.cursor)
	c.get("/api/assert/no-errors", v, 0, &res)
	if res.OK {
		return
	}
	var b strings.Builder
	for _, x := range res.Violations {
		fmt.Fprintf(&b, "\n  [%s] %s (%s)", x.Source, x.Message, x.UUID)
	}
	c.t.Errorf("buggregator: the app reported %d error(s):%s", res.ErrorCount, b.String())
}

// FailOnErrors runs AssertNoErrors when the test ends.
func (c *Client) FailOnErrors(opts ...Errors) {
	c.t.Helper()
	c.t.Cleanup(func() {
		c.t.Helper()
		c.AssertNoErrors(opts...)
	})
}

func (q Query) values() url.Values {
	v := params("type", q.Type, "project", q.Project, "q", q.Q, "search", q.Search, "match", q.Match)
	if q.Type == "" {
		v.Set("type", "*")
	}
	for k, vals := range q.Filters {
		v[k] = append(v[k], vals...)
	}
	for field, vals := range q.Where {
		if len(vals) == 0 {
			vals = []string{""} // the server refuses it; left out, it would widen the wait
		}
		name := "where[" + field + "]"
		v[name] = append(v[name], vals...)
	}
	return v
}

func (q LogQuery) values() url.Values {
	return params("level", q.Level, "source", q.Source, "channel", q.Channel, "service", q.Service, "trace_id", q.TraceID,
		"span_id", q.SpanID, "search", q.Search, "match", q.Match, "project", q.Project)
}

func params(kv ...string) url.Values {
	v := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1] != "" {
			v.Set(kv[i], kv[i+1])
		}
	}
	return v
}

func (c *Client) wait(path string, q url.Values, timeout time.Duration, out any) {
	c.t.Helper()
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	q.Set("timeout", timeout.String())
	q.Set("since", c.cursor)
	c.get(path, q, timeout, out)
}

func (c *Client) get(path string, q url.Values, wait time.Duration, out any) {
	c.t.Helper()
	req, err := http.NewRequest(http.MethodGet, c.url+path+"?"+q.Encode(), nil)
	if err != nil {
		c.t.Fatalf("buggregator: %v", err)
	}
	if c.token != "" {
		req.Header.Set("X-Auth-Token", c.token)
	}
	resp, err := (&http.Client{Timeout: wait + 10*time.Second}).Do(req)
	if err != nil {
		c.t.Fatalf("buggregator: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("buggregator: GET %s: %v", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("buggregator: GET %s?%s: HTTP %d: %s", path, q.Encode(), resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, out); err != nil {
		needs := "v2.23.0"
		if path == "/api/logs/wait" || path == "/api/traces/find/wait" {
			needs = "v2.25.0" // an older server answers with the page of its UI
		}
		c.t.Fatalf("buggregator: GET %s: not Buggregator's answer (needs %s or newer): %v", path, needs, err)
	}
}
