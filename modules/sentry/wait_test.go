package sentry

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

type waitAnswer struct {
	code int
	body map[string]any
}

// ids of the rows of the answer: a trace's id, a line's body.
func (a waitAnswer) ids() string {
	rows, ok := a.body["data"].([]any)
	if !ok {
		rows = []any{a.body}
	}
	out := ""
	for _, r := range rows {
		row := r.(map[string]any)
		for _, k := range []string{"trace_id", "body"} {
			if s, _ := row[k].(string); s != "" {
				out += s
				break
			}
		}
	}
	return out
}

func (e *changesEnv) wait(what, query string) waitAnswer {
	h := handleTracesWait(e.m.db)
	switch what {
	case "logs":
		h = handleLogsWait(e.m.db)
	case "find":
		h = handleTracesFindWait(e.m.db)
	}
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest(http.MethodGet, "/api/"+what+"/wait?"+query, nil))
	a := waitAnswer{code: w.Code}
	if err := json.Unmarshal(w.Body.Bytes(), &a.body); err != nil {
		e.Errorf("%s: %v: %s", query, err, w.Body)
	}
	return a
}

// during starts the wait, runs write while it is open and gives the answer.
func (e *changesEnv) during(what, query string, write func()) waitAnswer {
	e.Helper()
	got := make(chan waitAnswer, 1)
	go func() { got <- e.wait(what, query) }()
	time.Sleep(2 * waitPause)
	select {
	case a := <-got:
		e.Fatalf("%s: answered before the write: %d %v", query, a.code, a.body)
	default:
	}
	write()
	select {
	case a := <-got:
		return a
	case <-time.After(10 * time.Second):
		e.Fatalf("%s: no answer", query)
		return waitAnswer{}
	}
}

func (e *changesEnv) log(level, body string, at float64, project string) {
	e.Helper()
	var line LogRecord
	e.must(json.Unmarshal(fmt.Appendf(nil, `{"level":%q,"body":%q,"timestamp":%v}`, level, body, at), &line))
	e.must(storeLogs(e.m.db, []LogRecord{line}, project))
}

func TestTracesWait(t *testing.T) {
	e := newChangesEnv(t)
	e.transaction("a")
	e.transaction("b")
	e.transaction("c")
	e.error("e1", "a", false) // a changed last

	if a := e.wait("traces", "name=get"); a.code != 200 || a.ids() != "a" || a.body["transaction_name"] != "GET /" {
		t.Errorf("one: %d %v", a.code, a.body)
	}
	if a := e.wait("traces", "count=2"); a.code != 200 || a.ids() != "ca" {
		t.Errorf("the two changed last, the oldest change first: %d %q", a.code, a.ids())
	}
	since := "since=" + url.QueryEscape(e.cursor())
	if a := e.wait("traces", since+"&count=2&timeout=60ms"); a.code != 408 || a.body["message"] != "timeout: 0 of 2 matching traces after 60ms" {
		t.Errorf("timeout: %d %v", a.code, a.body)
	}
	if a := e.during("traces", since+"&has_errors=1", func() { e.transaction("d"); e.error("e2", "b", false) }); a.code != 200 || a.ids() != "b" {
		t.Errorf("an error came: %d %q", a.code, a.ids())
	}
	since = "since=" + url.QueryEscape(e.cursor())
	if a := e.during("traces", since, func() { e.event("m1", "monolog", monologLine("ERROR", "x", "c")) }); a.ids() != "c" {
		t.Errorf("a Monolog error came: %d %q", a.code, a.ids())
	}
}

func TestLogsWait(t *testing.T) {
	e := newChangesEnv(t)
	e.log("info", "a", 1000, "shop")
	e.log("error", "b", 3000, "billing")
	e.log("error", "c", 2000, "shop")

	if a := e.wait("logs", "level=error"); a.code != 200 || a.ids() != "b" {
		t.Errorf("one, the newest by its time: %d %v", a.code, a.body)
	}
	if a := e.wait("logs", "count=2&project=shop"); a.ids() != "ac" {
		t.Errorf("count: %d %q", a.code, a.ids())
	}
	if a := e.wait("logs", "count=3&project=shop&project=billing"); a.ids() != "acb" {
		t.Errorf("any of the projects: %d %q", a.code, a.ids())
	}
	since := "since=" + url.QueryEscape(e.cursor())
	if a := e.during("logs", since+"&count=2", func() {
		e.log("info", "e", 5000, "")
		e.event("m1", "monolog", monologLine("INFO", "d", ""))
	}); a.code != 200 || a.ids() != "de" {
		t.Errorf("new lines by their time: %d %q", a.code, a.ids())
	}
	if a := e.wait("logs", since+"&count=3&timeout=60ms"); a.code != 408 || a.body["message"] != "timeout: 2 of 3 matching log lines after 60ms" || a.body["data"] != nil {
		t.Errorf("timeout: %d %v", a.code, a.body)
	}
}

func TestLogsWait_OldestFirst(t *testing.T) {
	e := newChangesEnv(t)
	since := e.cursor()
	query := func() string { return "order=oldest&since=" + url.QueryEscape(since) }
	next := func(a waitAnswer) bool {
		meta := a.body["meta"].(map[string]any)
		since = meta["cursor"].(string)
		return meta["has_more"].(bool)
	}
	e.log("info", "a", 3000, "")
	e.log("info", "b", 2000, "")
	e.log("info", "c", 1000, "")
	a := e.wait("logs", query()+"&count=2")
	if a.code != 200 || a.ids() != "ab" || !next(a) {
		t.Fatalf("the first two added: %d %v", a.code, a.body)
	}
	a = e.wait("logs", query())
	if a.ids() != "c" || next(a) {
		t.Fatalf("the rest, as data without count too: %d %v", a.code, a.body)
	}
	a = e.wait("logs", query()+"&timeout=60ms")
	if data, ok := a.body["data"].([]any); a.code != 408 || !ok || len(data) != 0 || next(a) {
		t.Fatalf("timeout: %d %v", a.code, a.body)
	}
	a = e.during("logs", query()+"&count=2&level=error", func() {
		e.log("error", "d", 1000, "")
		e.log("info", "x", 1000, "")
		time.Sleep(3 * waitPause) // another look, on from its cursor
		e.log("error", "e", 1000, "")
	})
	if a.code != 200 || a.ids() != "de" || next(a) {
		t.Fatalf("over two looks: %d %v", a.code, a.body)
	}
}

// The time of a wait may run out before its first look has read anything: the
// cursor of its 408 is since then, not one of 1970, from which the next wait
// would get the old lines again.
func TestLogsWait_CursorBeforeFirstLook(t *testing.T) {
	e := newChangesEnv(t)
	e.log("info", "old", 1000, "")
	since := e.cursor()
	a := e.wait("logs", "order=oldest&timeout=1ns&since="+url.QueryEscape(since))
	if got := a.body["meta"].(map[string]any)["cursor"]; a.code != 408 || got != since {
		t.Errorf("%d, cursor %v, want %s", a.code, got, since)
	}
}

// Whatever a wait cannot read is 400: read as absent, it would widen the wait.
func TestWait_BadParams(t *testing.T) {
	e := newChangesEnv(t)
	both := []string{"page=2", "limit=5", "since=", "since=soon", "since=2099-01-01T00:00:00.000000Z~other.1.1.1", "count=0", "count=101", "timeout=soon", "service=a&service=b",
		"window=24hours", "window=0", "to=soon", "from=0", "window=1h&from=1000", "source=x", "nope=1", "environment=%zz", "level=%zz", "service=a;b"}
	for what, more := range map[string][]string{
		"traces": {"sort=duration", "order=oldest", "ids=a", "has_errors=yes", "min_duration=x", "project=a&project=b"},
		"logs":   {"level=,", "source=,", "search=%22%22", "level=bad", "order=up", "level=error&level=info", "project="},
	} {
		for _, query := range append(more, both...) {
			if query != "timeout=soon" { // over before the first look: what is wrong is told first
				query += "&timeout=1ns"
			}
			if a := e.wait(what, query); a.code != 400 || a.body["message"] == "" {
				t.Errorf("%s %s: %d %v", what, query, a.code, a.body)
			}
		}
		if a := e.wait(what, "window=all&timeout=1ms"); a.code != 408 {
			t.Errorf("%s window=all: %d %v", what, a.code, a.body)
		}
	}
}

func TestLogs_Match(t *testing.T) {
	e := newChangesEnv(t)
	since := e.cursor()
	e.log("info", "order 7 paid", 1000, "")
	e.log("info", "order x paid", 2000, "")
	e.event("m1", "monolog", `{"level_name":"INFO","message":"refund","context":{"note":"for order 9","id":77},"extra":[]}`)

	list := func(query string) waitAnswer {
		w := httptest.NewRecorder()
		handleLogStream(e.m.db)(w, httptest.NewRequest(http.MethodGet, "/api/logs?"+query, nil))
		a := waitAnswer{code: w.Code}
		e.must(json.Unmarshal(w.Body.Bytes(), &a.body))
		return a
	}
	pattern := "match=" + url.QueryEscape(`ORDER \d`)
	for query, want := range map[string]string{
		pattern:                     "refundorder 7 paid", // by the time of the lines, both at 1000
		pattern + "&limit=1":        "refund",
		pattern + "&limit=1&page=2": "order 7 paid",
		pattern + "&order=oldest&since=" + url.QueryEscape(since): "order 7 paidrefund",
		"match=%5E77%24": "refund", // a number of the context
	} {
		a := list(query)
		total := 2.0
		if query == "match=%5E77%24" {
			total = 1
		}
		if a.code != 200 || a.ids() != want || a.body["meta"].(map[string]any)["total"] != total {
			t.Errorf("%s: %d %q %v, want %q", query, a.code, a.ids(), a.body["meta"], want)
		}
	}
	if a := e.wait("logs", pattern+"&count=2&order=oldest"); a.code != 200 || a.ids() != "order 7 paidrefund" {
		t.Errorf("wait, oldest: %d %v", a.code, a.body)
	}
	if a := e.wait("logs", pattern+"&count=2"); a.code != 200 || len(a.body["data"].([]any)) != 2 {
		t.Errorf("wait: %d %v", a.code, a.body)
	}
	for _, bad := range []string{"match=", "match=(", "match=a&match=b", "match=a&search=b"} {
		if a := list(bad); a.code != 400 {
			t.Errorf("list %s: %d", bad, a.code)
		}
		if a := e.wait("logs", bad+"&timeout=1ms"); a.code != 400 {
			t.Errorf("wait %s: %d", bad, a.code)
		}
	}
}

// The in-memory database has one connection: an event stored while a pattern is
// checked would wait for a query that is open, here for ever.
func TestScanLogs_HoldsNoQuery(t *testing.T) {
	e := newChangesEnv(t)
	for i := range 3 {
		e.event(fmt.Sprint(i), "monolog", monologLine("INFO", "line", ""))
	}
	r := httptest.NewRequest(http.MethodGet, "/api/logs?match=line", nil)
	f, err := parseLogFilter(r)
	e.must(err)
	f.match, err = matchParam(r.URL.Query())
	e.must(err)
	ids, err := logIDs(r.Context(), e.m.db, f)
	e.must(err)
	n := 0
	end, err := scanLogs(r.Context(), e.m.db, f, ids, time.Time{}, func(map[string]any) bool {
		e.event(fmt.Sprint("new", n), "monolog", monologLine("INFO", "line", ""))
		n++
		return true
	})
	if err != nil || !end || n != 3 {
		t.Error(n, end, err)
	}
}
