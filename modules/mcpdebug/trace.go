package mcpdebug

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
)

// traceContext ties a call to what the server reports from inside it. The
// server gets it as headers: a Sentry SDK does not read _meta, and the message
// stays as the agent wrote it.
type traceContext struct {
	id, span string
	by       string // agent or buggregator, "" without one
	parent   string // the traceparent to send
	resumed  bool   // a person answered: the call has a trace already
}

// follow finds the trace of an exchange: the one the agent sent, in _meta or as
// a header. A call without one gets its own, if add is set.
func (l *link) follow(raw []byte, add bool) {
	calls, resumed := false, false
	for _, m := range readMessages(raw) {
		l.replies = l.replies || m.isAnswer()
		if !m.isRequest() {
			continue
		}
		calls = calls || isCall(m.Method)
		var p params
		_ = json.Unmarshal(m.Params, &p)
		resumed = resumed || len(p.InputResponses) > 0
		if id, span := readTraceparent(p.Meta.TraceParent); id != "" && l.trace.id == "" {
			l.trace = traceContext{id: id, span: span, by: "agent", parent: strings.TrimSpace(p.Meta.TraceParent)}
		}
	}
	if l.trace.id != "" {
		return
	}
	for _, parent := range []string{l.headers.Get("Traceparent"), fromSentryTrace(l.headers.Get("Sentry-Trace"))} {
		if id, span := readTraceparent(parent); id != "" {
			l.trace = traceContext{id: id, span: span, by: "agent", parent: parent}
			return
		}
	}
	if calls && add {
		var b [24]byte
		_, _ = rand.Read(b[:])
		l.trace = madeTrace(hex.EncodeToString(b[:16]), hex.EncodeToString(b[16:]))
		l.trace.resumed = resumed
	}
}

// madeTrace is a trace of ours. Its traceparent says «recorded»: a server with
// OpenTelemetry would else drop what it records without us.
func madeTrace(id, span string) traceContext {
	return traceContext{id: id, span: span, by: "buggregator", parent: "00-" + id + "-" + span + "-01"}
}

// resumedTrace is the trace of the call that goes on after a person's answer:
// all its rounds have one.
func (l *link) resumedTrace() traceContext {
	l.rec.mu.Lock()
	defer l.rec.mu.Unlock()
	if len(l.calls) == 0 || l.calls[0].TraceID == "" {
		return traceContext{}
	}
	return madeTrace(l.calls[0].TraceID, l.calls[0].SpanID)
}

// addTo puts the trace into the headers for the server, beside what the agent
// set itself. sentry-trace goes without its flag: that one would tell the
// server's SDK to record the request, whatever its own sample rate.
func (t traceContext) addTo(h http.Header) {
	if t.id == "" {
		return
	}
	if h.Get("Traceparent") == "" {
		h.Set("Traceparent", t.parent)
	}
	if h.Get("Sentry-Trace") == "" {
		h.Set("Sentry-Trace", t.id+"-"+t.span)
	}
}

// fromSentryTrace writes a sentry-trace header, trace-span[-flag], as a
// traceparent.
func fromSentryTrace(v string) string {
	parts := strings.Split(strings.TrimSpace(v), "-")
	if len(parts) < 2 {
		return ""
	}
	flags := "01"
	if len(parts) > 2 && parts[2] == "0" {
		flags = "00"
	}
	return "00-" + parts[0] + "-" + parts[1] + "-" + flags
}
