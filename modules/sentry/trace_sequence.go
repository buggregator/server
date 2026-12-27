package sentry

import (
	"database/sql"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

// seqSpan is one span of a trace: a span row, or a transaction (the span
// where a request entered a service).
type seqSpan struct {
	spanID, txnID, parent, service, op, desc, status, peerType, peerAddr string
	start, end                                                           time.Time
	duration                                                             sql.NullInt64
	isError                                                              bool
	// Set for a transaction: its id, and whether its status is not ok.
	ownTxn    string
	txnFailed bool
}

// callOp matches the caller's own span of a call: http.client, queue.publish,
// OTel's client and producer.
var callOp = regexp.MustCompile(`client|publish|producer`)

// consumeOp matches the span that handles a queue message. It names the queue
// too, but calls nobody.
var consumeOp = regexp.MustCompile(`^queue\.(process|receive|consume|settle|task)`)

// isCall: the span is the caller's side of a call, so it says how long the
// caller waited. A consumer has the queue's address too, but calls nobody.
func (s seqSpan) isCall() bool {
	return callOp.MatchString(s.op) || s.peerAddr != "" && s.peerType != "queue"
}

func (s seqSpan) opType() string {
	if s.peerType != "" && s.peerType != "unknown" {
		return s.peerType
	}
	switch {
	case strings.HasPrefix(s.op, "http"):
		return "http"
	case strings.HasPrefix(s.op, "queue"), s.op == "producer", s.op == "consumer":
		return "queue"
	}
	return "unknown"
}

// loadSequenceSpans reads a trace's spans and transactions, each span once: a
// transaction stored as a span row too is that row.
func loadSequenceSpans(db *sql.DB, traceID, pc string, pa []any) ([]seqSpan, error) {
	args := append([]any{traceID}, pa...)
	var txns []seqSpan
	tRows, err := db.Query(`SELECT t.id, COALESCE(CASE WHEN json_valid(t.payload) THEN `+txnSpanIDSQL+` END, ''),
			COALESCE(t.parent_span_id, ''), COALESCE(t.service_name, ''), COALESCE(t.op, ''),
			COALESCE(t.transaction_name, ''), COALESCE(t.status, ''), t.start_ts, t.end_ts, t.duration_ms
		FROM sentry_transactions t WHERE t.trace_id = ?`+pc+` ORDER BY t.start_ts, t.id`, args...)
	if err != nil {
		return nil, err
	}
	defer tRows.Close()
	for tRows.Next() {
		var t seqSpan
		var start, end sql.NullString
		if err := tRows.Scan(&t.ownTxn, &t.spanID, &t.parent, &t.service, &t.op, &t.desc, &t.status,
			&start, &end, &t.duration); err != nil {
			return nil, err
		}
		t.start, t.end = parseTS(start.String), parseTS(end.String)
		t.isError, t.txnFailed = isErrorStatus(t.status), txnIsError(t.status)
		txns = append(txns, t)
	}
	if err := tRows.Err(); err != nil {
		return nil, err
	}

	var spans []seqSpan
	sRows, err := db.Query(`SELECT COALESCE(span_id, ''), COALESCE(transaction_id, ''), COALESCE(parent_span_id, ''),
			COALESCE(service_name, ''), COALESCE(op, ''), COALESCE(description, ''), COALESCE(status, ''),
			COALESCE(peer_type, ''), COALESCE(peer_address, ''), start_ts, end_ts, duration_ms, COALESCE(is_error, 0)
		FROM sentry_spans WHERE trace_id = ?`+pc+` ORDER BY start_ts, id`, args...)
	if err != nil {
		return nil, err
	}
	defer sRows.Close()
	for sRows.Next() {
		var s seqSpan
		var start, end sql.NullString
		if err := sRows.Scan(&s.spanID, &s.txnID, &s.parent, &s.service, &s.op, &s.desc, &s.status,
			&s.peerType, &s.peerAddr, &start, &end, &s.duration, &s.isError); err != nil {
			return nil, err
		}
		s.start, s.end = parseTS(start.String), parseTS(end.String)
		spans = append(spans, s)
	}
	if err := sRows.Err(); err != nil {
		return nil, err
	}

	// A transaction and its spans name each other's service.
	txnAt, rowAt := map[string]int{}, map[string]int{}
	for i, t := range txns {
		txnAt[t.ownTxn] = i
	}
	for i := range spans {
		s := &spans[i]
		if s.spanID != "" {
			rowAt[s.spanID] = i
		}
		if t, ok := txnAt[s.txnID]; ok {
			if txns[t].service == "" {
				txns[t].service = s.service
			}
			s.service = firstNonEmpty(s.service, txns[t].service)
		}
	}
	for _, t := range txns {
		if i, ok := rowAt[t.spanID]; ok {
			spans[i].ownTxn, spans[i].txnFailed = t.ownTxn, t.txnFailed
			continue
		}
		spans = append(spans, t)
	}
	return spans, nil
}

// handleOp matches the span of a request or a message that the service handles.
// OpenTelemetry sends it with its caller's span in one batch, when the service
// called itself: then it is no transaction.
var handleOp = regexp.MustCompile(`^(http\.server|server|consumer)$|` + consumeOp.String())

// callsAround is, for each span, the nearest call of the same service around
// it, the span itself included, or -1. A request or a message that the service
// handles is no part of the call that brought it. Each span is walked once.
func callsAround(spans []seqSpan, byID map[string]int) []int {
	around, seen := make([]int, len(spans)), make([]bool, len(spans))
	var path []int
	for i := range spans {
		path = path[:0]
		found := -1
		for j := i; ; {
			if seen[j] { // walked before, or parents form a loop
				found = around[j]
				break
			}
			seen[j], around[j] = true, -1
			path = append(path, j)
			s := &spans[j]
			if s.isCall() {
				found = j
				break
			}
			p, ok := byID[s.parent]
			if !ok || s.parent == "" || s.ownTxn != "" || handleOp.MatchString(s.op) || spans[p].service != s.service {
				break
			}
			j = p
		}
		for _, j := range path {
			around[j] = found
		}
	}
	return around
}

// carries: the call c, with spans of its own service between, is the one that
// callee answered. A message sent during an HTTP call is another call.
func (c seqSpan) carries(callee seqSpan) bool {
	return callOp.MatchString(c.op) && (c.opType() == "queue") == (callee.opType() == "queue")
}

// handleTraceSequence lists a trace's calls in time order: who called whom,
// how long the caller waited, and whether the callee was still working after
// the caller stopped waiting (late_ms > 0).
//
// A span whose parent is a span of another service is a call between the two,
// as the UI's call graph draws it. The caller's own span of the call
// (http.client, queue.publish) and the callee's are one call; without the
// caller's, the callee's span describes it. Spans of the caller between the two
// (a middleware) change nothing, unless several services answered inside the
// caller's span: then it is not known whose call it was. A span with a peer
// address that no other service answers is a call to that address.
func handleTraceSequence(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		traceID := r.PathValue("traceId")
		pc, pa := projectClause(r, "project_id")
		spans, err := loadSequenceSpans(db, traceID, pc, pa)
		if err != nil {
			apiError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if len(spans) == 0 {
			apiError(w, "trace not found", http.StatusNotFound)
			return
		}

		serviceOf := func(s seqSpan) string { return firstNonEmpty(s.service, "unknown") }
		byID := map[string]int{}
		for i, s := range spans {
			if s.spanID != "" {
				byID[s.spanID] = i
			}
		}

		type call struct {
			start, calleeStart time.Time
			json               map[string]any
		}
		var calls []call
		order := map[string]time.Time{}
		note := func(service string, t time.Time) {
			if cur, ok := order[service]; !ok || t.Before(cur) {
				order[service] = t
			}
		}
		// by is the span that describes the call.
		add := func(from, to, opType string, by seqSpan, callee *seqSpan) {
			c := call{start: by.start, calleeStart: by.start}
			var calleeJSON map[string]any
			var late any
			if callee != nil {
				c.calleeStart = callee.start
				calleeJSON = map[string]any{
					"service": to, "start_ts": formatTS(callee.start), "end_ts": formatTS(callee.end),
					"duration_ms": scanNullInt(callee.duration), "is_error": callee.isError || callee.txnFailed,
					"transaction_id": nullIfEmpty(callee.ownTxn),
				}
				// Nobody waits for a message to be handled, and without the
				// caller's span nobody knows how long it waited.
				if opType != "queue" && by.spanID != callee.spanID && !callee.end.IsZero() && !by.end.IsZero() {
					late = callee.end.Sub(by.end).Milliseconds()
				}
			}
			c.json = map[string]any{
				"span_id":     by.spanID,
				"from":        from,
				"to":          to,
				"op_type":     opType,
				"description": by.desc,
				"start_ts":    formatTS(by.start),
				"end_ts":      formatTS(by.end),
				"duration_ms": scanNullInt(by.duration),
				"is_error":    by.isError,
				"status":      by.status,
				"callee":      calleeJSON,
				"late_ms":     late,
			}
			calls = append(calls, c)
		}

		// How many spans of other services answered inside a call.
		callAround := callsAround(spans, byID)
		answers := map[int]int{}
		for i, s := range spans {
			if p, ok := byID[s.parent]; ok && s.parent != "" && p != i && serviceOf(spans[p]) != serviceOf(s) {
				answers[callAround[p]]++
			}
		}

		// Spans whose call is drawn already: to the service that answered it,
		// or by the client span to the same host inside it (an HTTP library over another).
		drawn := map[int]bool{}
		for i, s := range spans {
			if s.ownTxn != "" && s.service != "" {
				note(s.service, s.start)
			}
			p, ok := byID[s.parent]
			if s.parent == "" || !ok || p == i {
				continue
			}
			parent := spans[p]
			from, to := serviceOf(parent), serviceOf(s)
			around := callAround[p]
			if from == to {
				if around >= 0 && s.peerType == "http" && s.peerAddr != "" &&
					spans[around].peerType == "http" && s.peerAddr == spans[around].peerAddr {
					drawn[around] = true
				}
				continue
			}
			drawn[p] = true
			if around >= 0 && around != p && answers[around] == 1 && spans[around].carries(s) {
				p, parent = around, spans[around]
			}
			drawn[p] = true
			// It handled the message, whatever its op is called.
			if s.peerType == "queue" && !callOp.MatchString(s.op) && (!parent.isCall() || parent.opType() == "queue") {
				drawn[i] = true
			}
			note(from, parent.start)
			note(to, s.start)
			if parent.isCall() {
				add(from, to, parent.opType(), parent, &s)
			} else {
				add(from, to, s.opType(), s, &s)
			}
		}
		for i, s := range spans {
			if s.peerAddr == "" || drawn[i] || consumeOp.MatchString(s.op) {
				continue
			}
			note(serviceOf(s), s.start)
			add(serviceOf(s), s.peerAddr, firstNonEmpty(s.peerType, "unknown"), s, nil)
		}

		// At one instant the outer call goes first: its callee started before
		// the callee's own calls did.
		sort.SliceStable(calls, func(i, j int) bool {
			if !calls[i].start.Equal(calls[j].start) {
				return calls[i].start.Before(calls[j].start)
			}
			return calls[i].calleeStart.Before(calls[j].calleeStart)
		})
		callsJSON := make([]map[string]any, len(calls))
		for i, c := range calls {
			callsJSON[i] = c.json
		}

		services := sortedKeys(order)
		sort.SliceStable(services, func(i, j int) bool { return order[services[i]].Before(order[services[j]]) })

		apiJSON(w, map[string]any{
			"trace_id": traceID,
			"services": services,
			"calls":    callsJSON,
		})
	}
}
