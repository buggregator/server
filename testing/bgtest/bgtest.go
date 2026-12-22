// Package bgtest checks in a Go test what the app under test sent to
// Buggregator: mails, SMS, HTTP calls, logs and errors.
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
// It needs Buggregator v2.23.0 or newer.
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
	v := params("type", q.Type, "project", q.Project, "q", q.Q)
	if q.Type == "" {
		v.Set("type", "*")
	}
	for k, vals := range q.Filters {
		v[k] = append(v[k], vals...)
	}
	return v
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
		c.t.Fatalf("buggregator: GET %s: not Buggregator's answer (needs v2.23.0 or newer): %v", path, err)
	}
}
