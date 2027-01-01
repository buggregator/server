package mcpdebug

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

// byTool answers a call by the name of its tool.
func byTool(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	answer := okAnswer
	switch {
	case strings.Contains(string(body), `"refund"`):
		answer = `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"Bank answered 404"}]}}`
	case strings.Contains(string(body), `"ask"`):
		answer = `{"jsonrpc":"2.0","id":1,"result":{"resultType":"input_required","inputRequests":{"sure":{"method":"elicitation/create","params":{"message":"Sure?"}}}}}`
	case strings.Contains(string(body), `"gone"`):
		answer = `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Unknown tool: gone"}}`
	case strings.Contains(string(body), `"stats"`):
		answer = `{"jsonrpc":"2.0","id":1,"result":{"content":[],"structuredContent":{"orders":2}}}`
	}
	answerJSONBody(w, 200, answer)
}

func toolCall(name string) string { return strings.Replace(callOrders, "find_orders", name, 1) }

func TestWait_Stored(t *testing.T) {
	s := shop(t, byTool)
	s.post(toolCall("refund"))
	s.post(callOrders)

	v := s.api("GET", "wait?server=shop", 200) // the one that ended last
	for path, want := range map[string]any{"server": "shop", "tool": "find_orders", "state": "ok", "is_error": false, "answer": "two orders",
		"arguments": map[string]any{"status": "paid"}, "source": "agent", "truncated": false} {
		check(t, v, want, path)
	}
	v = s.api("GET", "wait?tool=refund&state=failed&since="+time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), 200)
	check(t, v, "Bank answered 404", "answer")
	check(t, v, true, "is_error")
	v = s.api("GET", "wait?count=2", 200)
	check(t, v, "refund", "data", 0, "tool")
	check(t, v, "find_orders", "data", 1, "tool")
	s.post(toolCall("stats"))
	check(t, s.api("GET", "wait?tool=stats", 200), `{"orders":2}`, "answer")

	// What is over before since is not waited for.
	since := event.CursorAt("s", 1)
	s.api("GET", "wait?timeout=50ms&since="+since.String(), 408)
	for _, bad := range []string{"tol=x", "tool=", "tool=a&tool=b", "state=running", "since=yesterday", "timeout=-1", "count=0", "order=oldest", "tool=%zz"} {
		s.api("GET", "wait?timeout=50ms&"+bad, 400)
	}
}

// A wait sees the end only: not the start, a question or the talk around. What
// others store meanwhile goes on, on the one connection of the test.
func TestWait_New(t *testing.T) {
	s := shop(t, byTool)
	got := make(chan map[string]any, 1)
	go func() { got <- s.api("GET", "wait?server=shop&timeout=20s", 200) }()
	s.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	s.post(toolCall("ask"))
	check(t, s.until(stateWaiting), "ask", "name")
	select {
	case v := <-got:
		t.Fatalf("the wait answered with %v", v)
	case <-time.After(150 * time.Millisecond):
	}
	s.post(callOrders)
	check(t, <-got, "find_orders", "tool")
}

func TestWait_Stop(t *testing.T) {
	s := shop(t, byTool)
	began := time.Now()
	time.AfterFunc(50*time.Millisecond, s.stop)
	s.api("GET", "wait?timeout=20s", 408)
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("the wait held the stop up for %s", took)
	}
}

// What was open when Buggregator stopped is over with its next start.
func TestWait_LostWithRestart(t *testing.T) {
	db := openDB(t)
	s := standOn(t, db, Config{})
	f := s.tap("files")
	f.send(f.msg(10, "in", hello), f.msg(200, "out", helloA), f.msg(1000, "in", read))
	s.m.rec.queue.Flush()
	if _, err := db.Exec(`UPDATE mcp_calls SET state = 'running', ended_us = NULL WHERE name = 'read'`); err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)
	s = standOn(t, db, Config{})
	check(t, s.api("GET", "wait?tool=read&since="+since, 200), "lost", "state")
}
