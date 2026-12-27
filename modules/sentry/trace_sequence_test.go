package sentry

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// A span whose parent is a span of another service is a call between the two,
// in the sequence as in the UI's call graph.
func TestTraceSequence_CallsFromParentAndChild(t *testing.T) {
	// A span row, or a transaction when txn is set. Times are ms from the start.
	type span struct {
		txn                     bool
		id, parent, service, op string
		peerType, peerAddr      string
		start, duration         int
		failed                  bool
	}
	for _, tt := range []struct {
		name     string
		spans    []span
		services string
		// from->to op_type span_id late_ms (- when null), ! when failed
		calls []string
	}{
		{
			// The trace of the report: no span of the call on the caller's side.
			name: "parent and child",
			spans: []span{
				{txn: true, id: "root", service: "storefront", op: "http.server", duration: 500},
				{txn: true, id: "inv", parent: "root", service: "inventory", op: "http.server", start: 300, duration: 119, failed: true},
				{txn: true, id: "pay", parent: "root", service: "payments", op: "http.server", start: 20, duration: 390},
				{id: "stripe", parent: "pay", service: "payments", op: "http.client", peerType: "http", peerAddr: "api.stripe.com", start: 40, duration: 330},
				{id: "sql", parent: "inv", service: "inventory", op: "db", peerType: "unknown", start: 310, duration: 75},
			},
			services: "storefront payments inventory",
			calls: []string{
				"storefront->payments http pay -",
				"payments->api.stripe.com http stripe -",
				"storefront->inventory http inv - !",
			},
		},
		{
			name: "client and server span are one call",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "cli", parent: "root", service: "shop", op: "http.client", peerType: "http", peerAddr: "checkout:8080", start: 10, duration: 50},
				{txn: true, id: "srv", parent: "cli", service: "checkout", op: "http.server", start: 12, duration: 70},
				// Stored as a row too: still the same span.
				{id: "srv", parent: "cli", service: "checkout", op: "http.server", start: 12, duration: 70},
			},
			services: "shop checkout",
			calls:    []string{"shop->checkout http cli 22"},
		},
		{
			name: "a client span inside a client span is one call",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "guzzle", parent: "root", service: "shop", op: "http.client", peerType: "http", peerAddr: "checkout:8080", start: 10, duration: 50},
				{id: "curl", parent: "guzzle", service: "shop", op: "http.client", peerType: "http", peerAddr: "checkout:8080", start: 11, duration: 48},
				{txn: true, id: "srv", parent: "curl", service: "checkout", op: "http.server", start: 12, duration: 40},
			},
			services: "shop checkout",
			calls:    []string{"shop->checkout http curl -7"},
		},
		{
			// A middleware fetches a token inside the call: two hosts, two calls.
			name: "a client span to another host inside a client span",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "outer", parent: "root", service: "shop", op: "http.client", peerType: "http", peerAddr: "payments", start: 10, duration: 50},
				{id: "token", parent: "outer", service: "shop", op: "http.client", peerType: "http", peerAddr: "auth", start: 11, duration: 5},
			},
			services: "shop",
			calls: []string{
				"shop->payments http outer -",
				"shop->auth http token -",
			},
		},
		{
			name: "a middleware between the client and the server span",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "guzzle", parent: "root", service: "shop", op: "http.client", peerType: "http", peerAddr: "checkout:8080", start: 10, duration: 50},
				{id: "retry", parent: "guzzle", service: "shop", op: "middleware", start: 11, duration: 48},
				{txn: true, id: "srv", parent: "retry", service: "checkout", op: "http.server", start: 12, duration: 40},
			},
			services: "shop checkout",
			calls:    []string{"shop->checkout http guzzle -8"},
		},
		{
			name: "a middleware between two client spans of one call",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "guzzle", parent: "root", service: "shop", op: "http.client", peerType: "http", peerAddr: "checkout:8080", start: 10, duration: 50},
				{id: "retry", parent: "guzzle", service: "shop", op: "middleware", start: 11, duration: 48},
				{id: "curl", parent: "retry", service: "shop", op: "http.client", peerType: "http", peerAddr: "checkout:8080", start: 12, duration: 46},
				{txn: true, id: "srv", parent: "curl", service: "checkout", op: "http.server", start: 13, duration: 40},
			},
			services: "shop checkout",
			calls:    []string{"shop->checkout http curl -5"},
		},
		{
			// auth is called by the middleware, with no client span of that call.
			name: "two services answer inside one client span",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "guzzle", parent: "root", service: "shop", op: "http.client", peerType: "http", peerAddr: "payments:8080", start: 10, duration: 50},
				{id: "sign", parent: "guzzle", service: "shop", op: "middleware", start: 11, duration: 10},
				{txn: true, id: "auth", parent: "sign", service: "auth", op: "http.server", start: 12, duration: 5},
				{txn: true, id: "pay", parent: "guzzle", service: "payments", op: "http.server", start: 30, duration: 20},
			},
			services: "shop auth payments",
			calls: []string{
				"shop->payments http guzzle -10",
				"shop->auth http auth -",
			},
		},
		{
			// shop calls itself; what the inner request calls is a call of its own.
			name: "a request of the service to itself",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "self", parent: "root", service: "shop", op: "http.client", peerType: "http", peerAddr: "shop", start: 10, duration: 50},
				{txn: true, id: "inner", parent: "self", service: "shop", op: "http.server", start: 11, duration: 45},
				{txn: true, id: "srv", parent: "inner", service: "checkout", op: "http.server", start: 12, duration: 40},
			},
			services: "shop checkout",
			calls: []string{
				"shop->shop http self -",
				"shop->checkout http srv -",
			},
		},
		{
			// OpenTelemetry: both sides in one batch, the server span is no transaction.
			name: "a request of the service to itself, stored as a span",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "self", parent: "root", service: "shop", op: "http.client", peerType: "http", peerAddr: "shop", start: 10, duration: 50},
				{id: "inner", parent: "self", service: "shop", op: "http.server", start: 11, duration: 45},
				{txn: true, id: "srv", parent: "inner", service: "checkout", op: "http.server", start: 12, duration: 20},
				{id: "again", parent: "inner", service: "shop", op: "http.client", peerType: "http", peerAddr: "shop", start: 40, duration: 10},
			},
			services: "shop checkout",
			calls: []string{
				"shop->shop http self -",
				"shop->checkout http srv -",
				"shop->shop http again -",
			},
		},
		{
			name: "a consumer of the service itself calls another",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "pub", parent: "root", service: "shop", op: "producer", start: 10, duration: 2},
				{id: "job", parent: "pub", service: "shop", op: "consumer", start: 20, duration: 30},
				{txn: true, id: "stats", parent: "job", service: "stats", op: "consumer", start: 25, duration: 5},
			},
			services: "shop stats",
			calls:    []string{"shop->stats queue stats -"},
		},
		{
			name: "a second queue span of the sender",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "pub", parent: "root", service: "shop", op: "queue.publish", peerType: "queue", peerAddr: "mails", start: 10, duration: 5},
				{id: "send", parent: "pub", service: "shop", op: "queue.send", peerType: "queue", peerAddr: "mails", start: 11, duration: 3},
				{txn: true, id: "job", parent: "send", service: "mailer", op: "queue.process", start: 50, duration: 5},
			},
			services: "shop mailer",
			calls:    []string{"shop->mailer queue pub -"},
		},
		{
			name: "the answering service sends a message",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "cli", parent: "root", service: "shop", op: "http.client", peerType: "http", peerAddr: "mailer", start: 10, duration: 50},
				{id: "send", parent: "cli", service: "mailer", op: "queue.send", peerType: "queue", peerAddr: "mails", start: 20, duration: 5},
			},
			services: "shop mailer",
			calls: []string{
				"shop->mailer http cli -35",
				"mailer->mails queue send -",
			},
		},
		{
			name: "a message sent during an HTTP call",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "cli", parent: "root", service: "shop", op: "http.client", peerType: "http", peerAddr: "api.stripe.com", start: 10, duration: 50},
				{id: "log", parent: "cli", service: "shop", op: "middleware", start: 11, duration: 5},
				{txn: true, id: "job", parent: "log", service: "audit", op: "queue.process", start: 12, duration: 5},
			},
			services: "shop audit",
			calls: []string{
				"shop->api.stripe.com http cli -",
				"shop->audit queue job -",
			},
		},
		{
			name: "a consumer calls nobody, whatever its op",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "pub", parent: "root", service: "shop", op: "queue.publish", peerType: "queue", peerAddr: "mails", start: 10, duration: 2},
				{id: "poll", parent: "pub", service: "mailer", op: "queue.poll", peerType: "queue", peerAddr: "mails", start: 50, duration: 30},
				{id: "orphan", parent: "gone", service: "mailer", op: "queue.consume", peerType: "queue", peerAddr: "mails", start: 60, duration: 30},
			},
			services: "shop mailer",
			calls:    []string{"shop->mailer queue pub -"},
		},
		{
			name: "queue message handled by its sender, and one without its sender",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "pub", parent: "root", service: "shop", op: "queue.publish", peerType: "queue", peerAddr: "mails", start: 10, duration: 2},
				{id: "job", parent: "pub", service: "shop", op: "queue.process", peerType: "queue", peerAddr: "mails", start: 50, duration: 30},
				{id: "orphan", parent: "gone", service: "mailer", op: "queue.process", peerType: "queue", peerAddr: "mails", start: 60, duration: 30},
			},
			services: "shop",
			calls:    []string{"shop->mails queue pub -"},
		},
		{
			name: "queue message",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "pub", parent: "root", service: "shop", op: "queue.publish", peerType: "queue", peerAddr: "mails", start: 10, duration: 2},
				{id: "job", parent: "pub", service: "mailer", op: "queue.process", peerType: "queue", peerAddr: "mails", start: 900, duration: 30},
				{txn: true, id: "direct", parent: "root", service: "stats", op: "queue.process", start: 50, duration: 5},
				// Nobody reports handling this one: it stays a call to the queue.
				{id: "lost", parent: "root", service: "shop", op: "queue.publish", peerType: "queue", peerAddr: "audit", start: 60, duration: 1},
			},
			services: "shop stats mailer",
			calls: []string{
				"shop->mailer queue pub -",
				"shop->stats queue direct -",
				"shop->audit queue lost -",
			},
		},
		{
			name: "one service",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{id: "view", parent: "root", service: "shop", op: "view.render", start: 10, duration: 5},
				{txn: true, id: "job", parent: "root", service: "shop", op: "queue.process", start: 20, duration: 5},
			},
			services: "shop",
		},
		{
			name: "missing parent",
			spans: []span{
				{txn: true, id: "root", service: "shop", op: "http.server", duration: 100},
				{txn: true, id: "srv", parent: "gone", service: "checkout", op: "http.server", start: 12, duration: 70},
				{id: "leaf", parent: "gone-too", service: "search", op: "function", start: 15, duration: 5},
			},
			services: "shop checkout",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := setupTestDB(t)
			mux := http.NewServeMux()
			registerAPI(mux, db, noAuth)
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			at := func(ms int) string {
				return time.Date(2026, 12, 24, 12, 0, 0, ms*int(time.Millisecond), time.UTC).Format(time.RFC3339Nano)
			}
			exec(`INSERT INTO sentry_traces (trace_id) VALUES ('tr')`)
			for i, s := range tt.spans {
				status := "ok"
				if s.failed {
					status = "internal_error"
				}
				if s.txn {
					exec(`INSERT INTO sentry_transactions (id, event_id, trace_id, transaction_name, op, status, start_ts, end_ts, duration_ms, payload, service_name, parent_span_id)
						VALUES (?, ?, 'tr', ?, ?, ?, ?, ?, ?, ?, ?, ?)`, "txn-"+s.id, "ev-"+s.id, s.id, s.op, status, at(s.start), at(s.start+s.duration), s.duration,
						fmt.Sprintf(`{"span_id":%q}`, s.id), s.service, nullIfEmpty(s.parent))
					continue
				}
				exec(`INSERT INTO sentry_spans (id, span_id, trace_id, parent_span_id, op, status, start_ts, end_ts, duration_ms, service_name, peer_type, peer_address, is_error)
					VALUES (?, ?, 'tr', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, fmt.Sprint(i), s.id, nullIfEmpty(s.parent), s.op, status, at(s.start), at(s.start+s.duration), s.duration,
					s.service, nullIfEmpty(s.peerType), nullIfEmpty(s.peerAddr), s.failed)
			}

			var resp struct {
				Services []string
				Calls    []struct {
					SpanID   string `json:"span_id"`
					From, To string
					OpType   string `json:"op_type"`
					IsError  bool   `json:"is_error"`
					LateMS   *int64 `json:"late_ms"`
				}
			}
			getJSON(t, mux, "/api/sentry/traces/tr/sequence", &resp)
			var calls []string
			for _, c := range resp.Calls {
				late := "-"
				if c.LateMS != nil {
					late = fmt.Sprint(*c.LateMS)
				}
				line := fmt.Sprintf("%s->%s %s %s %s", c.From, c.To, c.OpType, c.SpanID, late)
				if c.IsError {
					line += " !"
				}
				calls = append(calls, line)
			}
			if got, want := strings.Join(calls, "\n"), strings.Join(tt.calls, "\n"); got != want {
				t.Errorf("calls:\n%s\nwant:\n%s", got, want)
			}
			if got := strings.Join(resp.Services, " "); got != tt.services {
				t.Errorf("services = %s, want %s", got, tt.services)
			}
		})
	}
}

// Each span is walked once: a walk per span took 19 s for one chain of 10,000
// spans, and this one would not end in the time of a test.
func TestCallsAround_DeepTrace(t *testing.T) {
	const n = 300_000
	spans, byID := make([]seqSpan, n), map[string]int{}
	for i := range spans {
		spans[i] = seqSpan{spanID: fmt.Sprint(i), parent: fmt.Sprint(i - 1), service: "shop", op: "function"}
		byID[spans[i].spanID] = i
	}
	// The first half hangs under a call, the second under a span that is its own parent.
	spans[0].op = "http.client"
	spans[n/2].parent = spans[n/2].spanID
	slices.Reverse(spans) // the leaves first: the longest walks
	for id, i := range byID {
		byID[id] = n - 1 - i
	}
	around := callsAround(spans, byID)
	if got := around[byID[fmt.Sprint(n/2-1)]]; got != n-1 {
		t.Errorf("under the call: %d, want %d", got, n-1)
	}
	if got := around[0]; got != -1 {
		t.Errorf("under the loop: %d, want -1", got)
	}
}
