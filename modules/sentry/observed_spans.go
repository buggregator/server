package sentry

import (
	"strings"
	"time"
)

// ObservedSpan is a stored AI span handed to the span observer.
type ObservedSpan struct {
	TraceID, SpanID, ParentSpanID string
	Op, Name, Status              string
	Project, Service              string
	Start, End                    time.Time
	// Attrs are the span's attributes: strings from Sentry SDKs, typed values
	// from OTLP, where otel.events holds the span's events.
	Attrs map[string]any
}

// SetSpanObserver sets who is told of stored gen_ai spans: the LLM inspector
// (modules/genai). It sees them at ingestion, from transactions, Span v2 items
// and OTLP alike, wherever each is stored.
func (m *Module) SetSpanObserver(fn func([]ObservedSpan)) { m.observeSpans = fn }

// isAISpan reports a span about a language model: by its op or attributes.
func isAISpan(op string, attrs map[string]any) bool {
	if strings.HasPrefix(op, "gen_ai.") || strings.HasPrefix(op, "ai.") {
		return true
	}
	for k := range attrs {
		if strings.HasPrefix(k, "gen_ai.") {
			return true
		}
	}
	return false
}

func (h *handler) observeRawSpans(spans []RawSpan, service, project string) {
	if h.observeSpans == nil {
		return
	}
	var out []ObservedSpan
	for _, s := range spans {
		attrs := s.Attrs
		if attrs == nil {
			attrs = make(map[string]any, len(s.Data))
			for k, v := range s.Data {
				attrs[k] = v
			}
		}
		if !isAISpan(s.Op, attrs) {
			continue
		}
		out = append(out, ObservedSpan{
			TraceID: s.TraceID, SpanID: s.SpanID, ParentSpanID: s.ParentSpanID,
			Op: s.Op, Name: s.Description, Status: s.Status,
			Project: projectKey(project), Service: firstNonEmpty(s.Data["service.name"], service),
			Start: flexTime(s.StartTimestamp), End: flexTime(s.Timestamp), Attrs: attrs,
		})
	}
	if len(out) > 0 {
		h.observeSpans(out)
	}
}

// observeTransaction hands over a transaction's spans and its root span.
func (h *handler) observeTransaction(txn *Transaction, project string) {
	if h.observeSpans == nil {
		return
	}
	spans := txn.Spans
	if txn.Contexts != nil && txn.Contexts.Trace != nil {
		root := txn.Contexts.Trace
		for i := range spans {
			if spans[i].TraceID == "" {
				spans[i].TraceID = root.TraceID
			}
		}
		spans = append(spans[:len(spans):len(spans)], RawSpan{
			TraceID: root.TraceID, SpanID: root.SpanID, ParentSpanID: root.ParentSpanID,
			Op: firstNonEmpty(txn.Op, root.Op), Description: txn.Transaction, Status: firstNonEmpty(txn.Status, root.Status),
			StartTimestamp: txn.StartTime, Timestamp: txn.Timestamp, Attrs: root.Data,
		})
	}
	h.observeRawSpans(spans, transactionService(txn), project)
}

func flexTime(ts FlexibleTS) time.Time {
	if s := parseTimestamp(ts.Number()); s != nil {
		if t, err := time.Parse(time.RFC3339Nano, *s); err == nil {
			return t
		}
	}
	return time.Time{}
}
