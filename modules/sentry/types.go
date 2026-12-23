package sentry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/phpjson"
)

// FlexibleTS handles Sentry timestamps which can be either a numeric epoch
// (float64, used by SDK v3/v4) or an ISO 8601 string (used by SDK v2).
type FlexibleTS struct {
	value json.Number // normalized to json.Number for downstream consumers
}

func (t *FlexibleTS) UnmarshalJSON(data []byte) error {
	// Try as number first (v3/v4: 1774960590.323397).
	var num json.Number
	if json.Unmarshal(data, &num) == nil {
		t.value = num
		return nil
	}

	// Try as quoted string (v2: "2026-03-31T12:44:44Z").
	var s string
	if json.Unmarshal(data, &s) == nil {
		// Convert ISO 8601 to epoch seconds for uniform downstream handling.
		// sentry-go sends time.Time: RFC 3339 with nanoseconds and an offset.
		if parsed, err := time.Parse(time.RFC3339Nano, s); err == nil {
			// Exact digits: a float64 would turn .327121 into .327121019.
			frac := strings.TrimRight(fmt.Sprintf("%09d", parsed.Nanosecond()), "0")
			num := strconv.FormatInt(parsed.Unix(), 10)
			if frac != "" {
				num += "." + frac
			}
			t.value = json.Number(num)
			return nil
		}
		// Unrecognized string — store as-is.
		t.value = json.Number(s)
		return nil
	}

	return fmt.Errorf("FlexibleTS: cannot unmarshal %s", string(data))
}

// Number returns the underlying json.Number for use with parseTimestamp.
func (t FlexibleTS) Number() json.Number { return t.value }

// epochToTime reads epoch seconds such as "1795020502.327121" without going
// through float64, which is off by tens of nanoseconds at this magnitude. Only
// plain digits with an optional fraction take that path; a sign or an exponent
// ("1.795020502327121E9", as Java writes doubles) goes through ParseFloat.
func epochToTime(s string) (time.Time, bool) {
	whole, frac, hasDot := strings.Cut(s, ".")
	if !allDigits(whole) || (hasDot && !allDigits(frac)) {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return time.Time{}, false
		}
		sec := math.Floor(f)
		return time.Unix(int64(sec), int64((f-sec)*1e9)).UTC(), true
	}
	sec, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	var nsec int64
	if frac != "" {
		if len(frac) > 9 {
			frac = frac[:9]
		}
		nsec, _ = strconv.ParseInt(frac+strings.Repeat("0", 9-len(frac)), 10, 64)
	}
	return time.Unix(sec, nsec).UTC(), true
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// FlexibleMessage handles Sentry "message" which can be a plain string
// or an object {"message":"...", "params":[...], "formatted":"..."}.
type FlexibleMessage struct {
	Text     string   // plain message or the "formatted" / "message" fallback
	Template string   // the original template (message field from object form)
	Params   []string // interpolation parameters
}

func (m *FlexibleMessage) UnmarshalJSON(data []byte) error {
	// Try plain string first (most common).
	var s string
	if json.Unmarshal(data, &s) == nil {
		m.Text = s
		return nil
	}

	// Try structured form {"message":"...", "params":[...], "formatted":"..."}.
	// Params are mixed values (captureMessage('%s has %d items', ['cart', 3])).
	var obj struct {
		Message   string            `json:"message"`
		Params    []json.RawMessage `json:"params"`
		Formatted string            `json:"formatted"`
	}
	if json.Unmarshal(data, &obj) == nil {
		m.Template = obj.Message
		m.Params = make([]string, 0, len(obj.Params))
		for _, p := range obj.Params {
			var s string
			if json.Unmarshal(p, &s) != nil {
				s = string(p)
			}
			m.Params = append(m.Params, s)
		}
		if obj.Formatted != "" {
			m.Text = obj.Formatted
		} else {
			m.Text = obj.Message
		}
		return nil
	}

	return fmt.Errorf("FlexibleMessage: cannot unmarshal %s", string(data))
}

// String returns the display text.
func (m FlexibleMessage) String() string { return m.Text }

// EnvelopeItem represents a single parsed item from a Sentry envelope.
type EnvelopeItem struct {
	Type    string          // "event", "transaction", "spans", "log", "session", etc.
	Header  json.RawMessage // raw item header JSON
	Payload json.RawMessage // raw item body JSON
}

// EnvelopeHeader is the first line of a Sentry envelope.
type EnvelopeHeader struct {
	EventID string `json:"event_id"`
	SentAt  string `json:"sent_at"`
	DSN     string `json:"dsn"`
	// Trace is the dynamic sampling context. @sentry/node puts the
	// environment only here, not in a check_in item.
	Trace samplingContext `json:"trace"`
}

type samplingContext struct {
	Environment string `json:"environment"`
}

// UnmarshalJSON takes [] (an empty PHP array) as no sampling context: an
// error here would lose the header's event_id.
func (c *samplingContext) UnmarshalJSON(data []byte) error {
	type plain samplingContext
	return phpjson.Unmarshal(data, (*plain)(c))
}

// ItemHeader is the header line before each item body.
type ItemHeader struct {
	Type   string `json:"type"`
	Length int    `json:"length"`
}

// ErrorEvent represents a parsed Sentry error event.
type ErrorEvent struct {
	EventID     string          `json:"event_id"`
	Timestamp   FlexibleTS      `json:"timestamp"`
	Platform    string          `json:"platform"`
	Level       string          `json:"level"`
	Logger      string          `json:"logger"`
	Transaction string          `json:"transaction"`
	ServerName  string          `json:"server_name"`
	Environment string          `json:"environment"`
	Release     string          `json:"release"`
	Message     FlexibleMessage `json:"message"`
	LogEntry    *LogEntry       `json:"logentry"`
	Exception   *ExceptionList  `json:"exception"`
	Breadcrumbs *BreadcrumbList `json:"breadcrumbs"`
	Contexts    *Contexts       `json:"contexts"`
	SDK         *SDK            `json:"sdk"`
	Request     json.RawMessage `json:"request"`
	Modules     json.RawMessage `json:"modules"`
	Extra       json.RawMessage `json:"extra"`
	Tags        json.RawMessage `json:"tags"`
}

type LogEntry struct {
	Message string `json:"message"`
}

// UnmarshalJSON takes [] (an empty PHP array) as no message.
func (l *LogEntry) UnmarshalJSON(data []byte) error {
	type plain LogEntry
	return phpjson.Unmarshal(data, (*plain)(l))
}

type ExceptionList struct {
	Values []ExceptionValue `json:"values"`
}

// main is the thrown exception: Sentry lists a chain oldest (root cause)
// first, so it is the last value. Call only with at least one value.
func (l *ExceptionList) main() ExceptionValue {
	return l.Values[len(l.Values)-1]
}

// UnmarshalJSON also accepts a bare array of exceptions (sentry-go).
func (e *ExceptionList) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '[' {
		return json.Unmarshal(trimmed, &e.Values)
	}
	type alias ExceptionList
	var a alias
	if err := json.Unmarshal(trimmed, &a); err != nil {
		return err
	}
	e.Values = a.Values
	return nil
}

type ExceptionValue struct {
	Type       string          `json:"type"`
	Value      string          `json:"value"`
	Mechanism  *Mechanism      `json:"mechanism"`
	Stacktrace json.RawMessage `json:"stacktrace"`
}

type Mechanism struct {
	Type    string `json:"type"`
	Handled *bool  `json:"handled"`
}

// UnmarshalJSON takes [] (an empty PHP array) as no mechanism data.
func (m *Mechanism) UnmarshalJSON(data []byte) error {
	type plain Mechanism
	return phpjson.Unmarshal(data, (*plain)(m))
}

type BreadcrumbList struct {
	Values []Breadcrumb `json:"values"`
}

// UnmarshalJSON accepts both shapes Sentry SDKs emit for breadcrumbs: the
// "interface" object form {"values": [...]} (Python/PHP) and the bare-array
// form [...] (sentry.javascript / SvelteKit). Without this, a JS error event
// fails to parse and never lands in the sentry tables.
func (b *BreadcrumbList) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}

	if trimmed[0] == '[' {
		return json.Unmarshal(trimmed, &b.Values)
	}

	type alias BreadcrumbList
	var a alias
	if err := json.Unmarshal(trimmed, &a); err != nil {
		return err
	}
	b.Values = a.Values
	return nil
}

type Breadcrumb struct {
	Type      string          `json:"type"`
	Category  string          `json:"category"`
	Level     string          `json:"level"`
	Message   string          `json:"message"`
	Timestamp FlexibleTS      `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
}

type Contexts struct {
	Trace *TraceContext `json:"trace"`
}

// UnmarshalJSON takes [] (an empty PHP array) as no contexts.
func (c *Contexts) UnmarshalJSON(data []byte) error {
	type plain Contexts
	return phpjson.Unmarshal(data, (*plain)(c))
}

type TraceContext struct {
	TraceID      string           `json:"trace_id"`
	SpanID       string           `json:"span_id"`
	ParentSpanID string           `json:"parent_span_id"`
	Op           string           `json:"op"`
	Status       string           `json:"status"`
	Data         phpjson.Map[any] `json:"data"`
}

// UnmarshalJSON takes [] (an empty PHP array) as an empty trace context.
func (c *TraceContext) UnmarshalJSON(data []byte) error {
	type plain TraceContext
	return phpjson.Unmarshal(data, (*plain)(c))
}

type SDK struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// UnmarshalJSON takes [] (an empty PHP array) as an unnamed SDK.
func (s *SDK) UnmarshalJSON(data []byte) error {
	type plain SDK
	return phpjson.Unmarshal(data, (*plain)(s))
}

// Transaction represents a Sentry transaction envelope item.
type Transaction struct {
	EventID      string          `json:"event_id"`
	Type         string          `json:"type"`
	Transaction  string          `json:"transaction"`
	Timestamp    FlexibleTS      `json:"timestamp"`
	StartTime    FlexibleTS      `json:"start_timestamp"`
	Platform     string          `json:"platform"`
	Environment  string          `json:"environment"`
	Release      string          `json:"release"`
	Contexts     *Contexts       `json:"contexts"`
	Spans        []RawSpan       `json:"spans"`
	Measurements json.RawMessage `json:"measurements"`
	SDK          *SDK            `json:"sdk"`
	ServerName   string          `json:"server_name"`

	// Root span fields
	Op     string `json:"op,omitempty"`
	Status string `json:"status,omitempty"`
}

// RawSpan represents a span within a transaction or spans envelope item.
type RawSpan struct {
	SpanID         string     `json:"span_id"`
	ParentSpanID   string     `json:"parent_span_id"`
	TraceID        string     `json:"trace_id"`
	Op             string     `json:"op"`
	Description    string     `json:"description"`
	Status         string     `json:"status"`
	StartTimestamp FlexibleTS `json:"start_timestamp"`
	Timestamp      FlexibleTS `json:"timestamp"`
	IsSegment      bool       `json:"is_segment"`
	Data           SpanData   `json:"data"`

	// Set by the OTLP receiver only. Source is "otel" (empty = "sentry");
	// Attrs, when set, is stored as the span's attributes instead of Data,
	// so nested values (otel.events, otel.links, ...) stay JSON, not strings.
	Source string         `json:"-"`
	Attrs  map[string]any `json:"-"`
}

// UnmarshalJSON also accepts the Span v2 format (SDK v4 "span" items):
// name, end_timestamp and typed attributes {"key":{"type":"string","value":...}}.
func (s *RawSpan) UnmarshalJSON(data []byte) error {
	type rawSpan RawSpan
	var v struct {
		rawSpan
		Name         string                       `json:"name"`
		EndTimestamp FlexibleTS                   `json:"end_timestamp"`
		Attributes   phpjson.Map[json.RawMessage] `json:"attributes"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*s = RawSpan(v.rawSpan)

	if s.Description == "" {
		s.Description = v.Name
	}
	if s.Timestamp.Number() == "" {
		s.Timestamp = v.EndTimestamp
	}
	if len(v.Attributes) > 0 {
		if s.Data == nil {
			s.Data = make(SpanData, len(v.Attributes))
		}
		for key, raw := range v.Attributes {
			var typed struct {
				Value any `json:"value"`
			}
			var val any
			if json.Unmarshal(raw, &typed) == nil && typed.Value != nil {
				val = typed.Value
			} else if json.Unmarshal(raw, &val) != nil {
				continue
			}
			str, err := spanDataString(val)
			if err != nil {
				return err
			}
			s.Data[key] = str
		}
	}
	if s.Op == "" {
		s.Op = s.Data["sentry.op"]
	}
	return nil
}

// SpansEnvelope represents a Sentry spans (v2) envelope item body.
type SpansEnvelope struct {
	Items []RawSpan `json:"items"`
}

// LogEnvelope represents a Sentry log envelope item body.
type LogEnvelope struct {
	Items []LogRecord `json:"items"`
}

// LogRecord represents a single Sentry native log entry.
type LogRecord struct {
	TraceID        string           `json:"trace_id"`
	SpanID         string           `json:"span_id"`
	Level          string           `json:"level"`
	SeverityNumber int              `json:"severity_number"`
	Body           string           `json:"body"`
	Timestamp      FlexibleTS       `json:"timestamp"`
	Attributes     phpjson.Map[any] `json:"attributes"`

	// Set by the OTLP receiver only: "otel" (empty = "sentry") and the
	// resource service.name.
	Source      string `json:"-"`
	ServiceName string `json:"-"`
}

// MetricEnvelope represents a Sentry "trace_metric" envelope item body.
type MetricEnvelope struct {
	Items []MetricRecord `json:"items"`
}

// MetricRecord represents a single Sentry trace metric: a counter, gauge or
// distribution value, linked to the trace and span it was recorded in.
type MetricRecord struct {
	TraceID    string           `json:"trace_id"`
	SpanID     string           `json:"span_id"`
	Name       string           `json:"name"`
	Type       string           `json:"type"`
	Value      float64          `json:"value"`
	Unit       string           `json:"unit"`
	Timestamp  FlexibleTS       `json:"timestamp"` // epoch seconds, or RFC 3339 from sentry-go (time.Time)
	Attributes phpjson.Map[any] `json:"attributes"`

	Source      string `json:"-"` // "otel" for OTLP metrics; empty = sentry
	ServiceName string `json:"-"` // OTel resource service.name

	StartTS   string           `json:"-"` // OTel: when a running total started
	Exemplars []MetricExemplar `json:"-"` // OTel: measurements with their trace
}

// MetricExemplar is one measurement behind an OpenTelemetry data point and the
// trace it was made in.
type MetricExemplar struct {
	Value   float64 `json:"value"`
	TS      string  `json:"ts"`
	TraceID string  `json:"trace_id"`
	SpanID  string  `json:"span_id"`
}

// effectiveMessage returns the event message, checking logentry fallback.
func (e *ErrorEvent) effectiveMessage() string {
	if e.Message.Text != "" {
		return e.Message.Text
	}
	if e.LogEntry != nil {
		return e.LogEntry.Message
	}
	return ""
}

// traceID extracts trace_id from contexts.trace if available.
func (e *ErrorEvent) traceID() string {
	if e.Contexts != nil && e.Contexts.Trace != nil {
		return e.Contexts.Trace.TraceID
	}
	return ""
}

// spanID extracts span_id from contexts.trace if available.
func (e *ErrorEvent) spanID() string {
	if e.Contexts != nil && e.Contexts.Trace != nil {
		return e.Contexts.Trace.SpanID
	}
	return ""
}

// SpanData holds span attributes. SDKs put more than strings in there: numbers
// and booleans as well (http.response.status_code: 200, http.request.redirect:
// false). With the declared map[string]string a single numeric attribute made
// the whole envelope item fail to unmarshal, so the transaction and all of its
// spans were dropped. Values are normalized to strings, which keeps existing
// consumers (classifySpan, extractServiceName, the spans table) unchanged.
type SpanData map[string]string

func (d *SpanData) UnmarshalJSON(data []byte) error {
	var raw phpjson.Map[any]
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	out := make(SpanData, len(raw))
	for k, v := range raw {
		str, err := spanDataString(v)
		if err != nil {
			return err
		}
		out[k] = str
	}
	*d = out
	return nil
}

// spanDataString normalizes one span attribute value to a string.
func spanDataString(v any) (string, error) {
	switch t := v.(type) {
	case nil:
		return "", nil
	case string:
		return t, nil
	case bool:
		return strconv.FormatBool(t), nil
	case json.Number:
		return t.String(), nil
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), nil
	default:
		// Objects and arrays: keep the raw JSON rather than losing the value.
		b, err := json.Marshal(t)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}
