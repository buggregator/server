package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/httpdumps"
	"github.com/buggregator/server/v2/modules/monolog"
	"github.com/buggregator/server/v2/modules/profiler"
	"github.com/buggregator/server/v2/modules/sentry"
	"github.com/buggregator/server/v2/modules/smtp"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"net/http"
	"net/http/httptest"
)

const (
	checkoutTrace = "aaaa0000000000000000000000000001"
	otherTrace    = "bbbb0000000000000000000000000002"
	requestID     = "req-7f3a91c2"
)

type correlated struct {
	TraceIDs []string       `json:"trace_ids"`
	Counts   map[string]int `json:"counts"`
	Timeline []struct {
		Kind      string `json:"kind"`
		ID        string `json:"id"`
		Title     string `json:"title"`
		MatchedBy string `json:"matched_by"`
		OffsetMS  int64  `json:"offset_ms"`
		IsError   bool   `json:"is_error"`
	} `json:"timeline"`
	Omitted     int  `json:"omitted"`
	OtherTraces int  `json:"other_traces"`
	Truncated   bool `json:"truncated"`
	Cause       struct {
		Kind, ID  string
		MatchedBy string `json:"matched_by"`
	} `json:"likely_cause"`
}

// matched is "id:matched_by" of every item, sorted.
func (c correlated) matched() string {
	var out []string
	for _, it := range c.Timeline {
		out = append(out, it.ID+":"+it.MatchedBy)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// checkoutSession stores one failed checkout (project shop, time 1000):
// a request, its failed DB span under a failed parent, an exception, logs,
// an outgoing call, a mail; next to it a dump with no id and, at the same
// time, a request of another trace.
func checkoutSession(t *testing.T) *sdkmcp.ClientSession {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := storage.NewSQLiteStore(db)
	reg := module.NewRegistry()
	for _, m := range []module.Module{profiler.New(), sentry.New(), monolog.New("127.0.0.1:0"), smtp.New("127.0.0.1:0", nil, db), httpdumps.New(nil, db)} {
		reg.Register(m)
	}
	if err := reg.Init(db, http.NewServeMux(), store); err != nil {
		t.Fatal(err)
	}
	store.SetFacetFunc(reg.Previews().Facets)

	// As the SDKs send it: one envelope with one item.
	send := func(item, body string) {
		body = strings.NewReplacer("\n", "", "\t", "").Replace(body)
		var id struct {
			EventID string `json:"event_id"`
		}
		if err := json.Unmarshal([]byte(body), &id); err != nil {
			t.Fatal(err)
		}
		envelope := fmt.Sprintf("{\"event_id\":%q}\n{\"type\":%q}\n%s\n", id.EventID, item, body)
		req := httptest.NewRequest("POST", "/api/shop/envelope/", strings.NewReader(envelope))
		req.Header.Set("X-Buggregator-Detected-Type", "sentry")
		req.Header.Set("X-Sentry-Auth", "Sentry sentry_key=k")
		for _, h := range reg.Handlers() {
			if !h.Match(req) {
				continue
			}
			inc, err := h.Handle(req)
			if err != nil {
				t.Fatal(err)
			}
			if inc != nil {
				ev := event.NewEvent(inc)
				ev.Project, ev.Timestamp = "shop", 1001.2 // received after the request ended
				if err := store.Store(context.Background(), ev); err != nil {
					t.Fatal(err)
				}
			}
			return
		}
		t.Fatal("no handler")
	}
	send("transaction", fmt.Sprintf(`{"event_id":"txn1","type":"transaction","transaction":"POST /checkout","start_timestamp":1000,"timestamp":1001,
		"tags":{"request_id":"%s"},
		"contexts":{"trace":{"trace_id":"%s","span_id":"s0","op":"http.server","status":"internal_error"}},
		"spans":[
			{"span_id":"s1","parent_span_id":"s0","trace_id":"%[2]s","op":"service","description":"charge","status":"internal_error","start_timestamp":1000.1,"timestamp":1000.9},
			{"span_id":"s2","parent_span_id":"s1","trace_id":"%[2]s","op":"db.query","description":"insert into payments","status":"internal_error","start_timestamp":1000.2,"timestamp":1000.4}]}`, requestID, checkoutTrace))
	send("event", fmt.Sprintf(`{"event_id":"exc1","level":"error","timestamp":1000.8,"platform":"php",
		"exception":{"values":[{"type":"PDOException","value":"deadlock"},{"type":"CheckoutFailed","value":"payment not saved"}]},
		"contexts":{"trace":{"trace_id":"%s","span_id":"s1"}}}`, checkoutTrace))
	send("transaction", fmt.Sprintf(`{"event_id":"txn2","type":"transaction","transaction":"GET /health","start_timestamp":1000,"timestamp":1000.1,
		"contexts":{"trace":{"trace_id":"%s","span_id":"h0","op":"http.server","status":"ok"}},"spans":[]}`, otherTrace))

	for _, ev := range []event.Event{
		{UUID: "log1", Type: "monolog", Project: "default", Timestamp: 1000.3, Payload: json.RawMessage(`{"message":"charging","channel":"pay","level_name":"INFO","context":{"request_id":"` + requestID + `"},"extra":{"trace_id":"` + checkoutTrace + `"}}`)},
		{UUID: "http1", Type: "http-dump", Project: "default", Timestamp: 1000.5, Payload: json.RawMessage(`{"host":"api.stripe.com","proxy":true,"duration_ms":120.4,"request":{"method":"POST","uri":"v1/charges","headers":{"sentry-trace":["` + checkoutTrace + `-s1-1"]}},"response":{"status_code":502}}`)},
		{UUID: "mail1", Type: "smtp", Project: "default", Timestamp: 1000.95, Payload: json.RawMessage(`{"subject":"Payment failed","to":[{"email":"a@b.c"}],"raw":"X-Trace-Id: ` + checkoutTrace + `\r\n\r\nhi"}`)},
		{UUID: "dump1", Type: "var-dump", Project: "default", Timestamp: 1000.6, Payload: json.RawMessage(`{"payload":{"type":"string","value":"<b>cart</b>"}}`)},
		{UUID: "far1", Type: "var-dump", Project: "default", Timestamp: 1100, Payload: json.RawMessage(`{"payload":{"type":"string","value":"later"}}`)},
		{UUID: "team2", Type: "var-dump", Project: "other-app", Timestamp: 1000.6, Payload: json.RawMessage(`{"payload":{"type":"string","value":"not ours"}}`)},
	} {
		if err := store.Store(context.Background(), ev); err != nil {
			t.Fatal(err)
		}
	}
	return connectMCP(t, db, store)
}

func TestMCP_Correlate(t *testing.T) {
	session := checkoutSession(t)
	run := func(t *testing.T, args map[string]any) correlated {
		t.Helper()
		var c correlated
		if err := json.Unmarshal([]byte(callTool(t, session, "debug_correlate", args)), &c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	// The ids of transactions and spans are generated: count them by kind.
	kinds := func(c correlated, matched string) map[string]int {
		out := map[string]int{}
		for _, it := range c.Timeline {
			if it.MatchedBy == matched {
				out[it.Kind]++
			}
		}
		return out
	}
	tied := map[string]int{"transaction": 1, "span": 2, "exception": 1, "log": 1, "http": 1, "mail": 1}

	t.Run("trace", func(t *testing.T) {
		c := run(t, map[string]any{"trace_id": checkoutTrace})
		if got := kinds(c, "trace"); fmt.Sprint(got) != fmt.Sprint(tied) {
			t.Errorf("tied by trace: %v, want %v", got, tied)
		}
		// The dump has no id; the other app's and the late one stay out.
		if got := kinds(c, "time"); len(got) != 1 || got["dump"] != 1 {
			t.Errorf("tied by time: %v, want one dump", got)
		}
		if c.OtherTraces != 1 {
			t.Errorf("other_traces = %d, want 1 (GET /health)", c.OtherTraces)
		}
		for i := 1; i < len(c.Timeline); i++ {
			if c.Timeline[i].OffsetMS < c.Timeline[i-1].OffsetMS {
				t.Errorf("timeline is not sorted: %+v", c.Timeline)
			}
		}
		// The DB span failed first; its failed parent started earlier.
		var cause string
		for _, it := range c.Timeline {
			if it.ID == c.Cause.ID {
				cause = it.Title
			}
		}
		if c.Cause.Kind != "span" || cause != "db.query insert into payments" {
			t.Errorf("likely_cause = %+v %q, want the DB span", c.Cause, cause)
		}
	})

	t.Run("exception uuid", func(t *testing.T) {
		c := run(t, map[string]any{"uuid": "exc1"})
		if len(c.TraceIDs) != 1 || c.TraceIDs[0] != checkoutTrace || c.Counts["mail"] != 1 || c.Counts["http"] != 1 {
			t.Fatalf("got %+v", c)
		}
		for _, it := range c.Timeline {
			if it.ID == "exc1" && (it.MatchedBy != "anchor" || it.OffsetMS != 0 || it.Title != "CheckoutFailed: payment not saved") {
				t.Errorf("anchor item = %+v", it)
			}
		}
	})

	t.Run("request id", func(t *testing.T) {
		c := run(t, map[string]any{"request_id": requestID, "window_sec": 0})
		// The log carries the id itself; the rest follows its trace.
		if !strings.Contains(c.matched(), "log1:request_id") || c.Counts["exception"] != 1 || c.Counts["dump"] != 0 {
			t.Errorf("got %+v", c)
		}
	})

	t.Run("dump without a trace", func(t *testing.T) {
		c := run(t, map[string]any{"uuid": "dump1", "window_sec": 1})
		if len(c.TraceIDs) != 0 || c.Counts["transaction"] != 2 || c.Counts["dump"] != 2 {
			t.Errorf("got %+v", c)
		}
	})

	t.Run("project", func(t *testing.T) {
		c := run(t, map[string]any{"trace_id": checkoutTrace, "project": "shop"})
		if c.Counts["exception"] != 1 || c.Counts["log"]+c.Counts["mail"]+c.Counts["dump"] != 0 {
			t.Errorf("got %+v", c.Counts)
		}
	})

	t.Run("limit keeps the cause", func(t *testing.T) {
		c := run(t, map[string]any{"trace_id": checkoutTrace, "limit": 2})
		if len(c.Timeline) != 2 || c.Omitted != 6 || !strings.Contains(c.matched(), c.Cause.ID) {
			t.Errorf("got %+v", c)
		}
	})

	t.Run("moment", func(t *testing.T) {
		if got := run(t, map[string]any{"at": "1100"}).matched(); got != "far1:time" {
			t.Errorf("got %q", got)
		}
	})

	for name, args := range map[string]map[string]any{
		"no start":      {},
		"two starts":    {"uuid": "exc1", "trace_id": checkoutTrace},
		"unknown uuid":  {"uuid": "nope"},
		"unknown trace": {"trace_id": "cccc0000000000000000000000000003"},
		"short id":      {"request_id": "a"},
		"bad time":      {"at": "yesterday"},
	} {
		res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{Name: "debug_correlate", Arguments: args})
		if err != nil || !res.IsError {
			t.Errorf("%s: want a tool error, got %+v, %v", name, res, err)
		}
	}
}

func TestMCP_ServiceMap(t *testing.T) {
	session := checkoutSession(t)
	text := callTool(t, session, "service_map_get", map[string]any{"window": "all"})
	if strings.Contains(text, "buckets") || !strings.Contains(text, `"edges"`) {
		t.Errorf("got %s", text)
	}
	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{Name: "service_map_get", Arguments: map[string]any{"window": "soon"}})
	if err != nil || !res.IsError {
		t.Errorf("bad window: %+v, %v", res, err)
	}
}
