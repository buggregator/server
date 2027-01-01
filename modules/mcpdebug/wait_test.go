package mcpdebug

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/mcpwire"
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
	if _, err := db.Exec(`UPDATE mcp_calls SET state = 'running', ended_us = NULL, end_seq = NULL WHERE name = 'read'`); err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)
	s = standOn(t, db, Config{})
	check(t, s.api("GET", "wait?tool=read&since="+since, 200), "lost", "state")
}

func readN(id int, path string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"read","arguments":{"path":%q}}}`, id, path)
}

// wantWaited: mcp_wait gives the calls one after the other, each once.
func wantWaited(s *stand, want ...string) {
	s.t.Helper()
	got, since := map[string]int{}, any("2020-01-01T00:00:00Z")
	for range len(want) + 1 {
		v := s.agent("mcp_wait", map[string]any{"since": since, "timeout_sec": 1})
		if at(v, "timed_out") == true {
			break
		}
		got[fmt.Sprint(at(v, "arguments", "path"))]++
		since = at(v, "cursor")
	}
	for _, path := range want {
		if got[path] != 1 || len(got) != len(want) {
			s.t.Errorf("the waits gave %v, want each of %v once", got, want)
			return
		}
	}
}

// Calls that end at one moment, with their program or with Buggregator.
func TestWait_EndAtOnce(t *testing.T) {
	three := func(s *stand) *fakeTap {
		f := s.tap("files")
		f.send(f.msg(10, "in", hello), f.msg(20, "out", helloA), f.msg(30, "in", readN(1, "a")), f.msg(31, "in", readN(2, "b")), f.msg(32, "in", readN(3, "c")))
		return f
	}
	t.Run("program", func(t *testing.T) {
		s, one := newStand(t, Config{}), 1
		f := three(s)
		f.send(f.after(500, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &one}))
		wantWaited(s, "a", "b", "c")
	})
	t.Run("restart", func(t *testing.T) {
		db := openDB(t)
		s := standOn(t, db, Config{})
		three(s)
		s.m.rec.queue.Flush()
		// The stop of the first one is not to end them.
		if _, err := db.Exec(`UPDATE mcp_calls SET state = 'running', ended_us = NULL, end_seq = NULL WHERE name = 'read'`); err != nil {
			t.Fatal(err)
		}
		s = standOn(t, db, Config{})
		wantWaited(s, "a", "b", "c")
	})
}

// A cursor that was taken before the end was stored.
func TestWait_CursorBeforeStored(t *testing.T) {
	s := shop(t, byTool)
	for range 5 {
		s.post(callOrders)
		v, err := s.m.agentCalls(context.Background(), callsInput{})
		if err != nil {
			t.Fatal(err)
		}
		calls := v["calls"].([]any)
		if len(calls) > 0 && calls[0].(map[string]any)["state"] == stateOK {
			continue // the writer was faster: it is in the list
		}
		v, err = s.m.agentWait(context.Background(), waitInput{Since: v["cursor"].(string), TimeoutSec: 5})
		if err != nil || v["timed_out"] == true {
			t.Fatalf("the end is in neither answer: %v %v", v, err)
		}
	}
}

// The end of a call in a program is heard of late, and its clock may be behind.
func TestWait_ProgramLate(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("files")
	f.began = time.Now().Add(-2 * time.Second)
	f.head.At = f.began
	f.send(f.msg(10, "in", hello), f.msg(20, "out", helloA), f.msg(1000, "in", read))
	since := time.Now()
	v := s.agent("mcp_calls", nil)
	check(t, v, stateRunning, "calls", 0, "state")
	f.send(f.after(1900, mcpwire.Frame{Kind: mcpwire.Message, Dir: "out", Size: len(readA), Msg: json.RawMessage(readA)}))
	v = s.agent("mcp_wait", map[string]any{"since": at(v, "cursor"), "timeout_sec": 5})
	check(t, v, false, "timed_out")
	check(t, s.api("GET", "wait?timeout=5s&since="+since.UTC().Format(time.RFC3339Nano), 200), stateOK, "state")
}

func TestWait_ProgramClockBehind(t *testing.T) {
	s := newStand(t, Config{})
	f := s.tap("files")
	behind := func() time.Time { return time.Now().Add(-900 * time.Millisecond) }
	f.began = behind()
	f.head.At = f.began
	send := func(dir, text string) {
		now := behind()
		f.head.Now = &now
		f.send(f.msg(int(now.Sub(f.began).Milliseconds()), dir, text))
	}
	send("in", hello)
	send("out", helloA)
	got := make(chan map[string]any, 1)
	go func() {
		v, _ := s.m.agentWait(context.Background(), waitInput{TimeoutSec: 5})
		got <- v
	}()
	time.Sleep(200 * time.Millisecond)
	send("in", read)
	send("out", readA)
	if v := <-got; v["timed_out"] != false {
		t.Errorf("a call made during the wait was not given: %v", v)
	}
}

// An end that is stored again keeps its number; an answer after all is another end.
func TestWait_Number(t *testing.T) {
	s := shop(t, byTool)
	c := &callRow{ID: "x", Name: "read", State: stateLost, Started: time.Now(), Ended: time.Now()}
	number := func() int64 {
		s.m.store([]write{{call: c}})
		list, err := s.m.calls(t.Context(), callSelect+` WHERE c.id = 'x'`)
		if err != nil || len(list) != 1 {
			t.Fatal(list, err)
		}
		return list[0].EndSeq
	}
	first := number()
	if again := number(); again != first {
		t.Errorf("stored again: %d, was %d", again, first)
	}
	c.State, c.Ended = stateOK, c.Ended.Add(-time.Second)
	if other := number(); other <= first || other > s.m.ends.last() {
		t.Errorf("another end: %d, was %d, the last %d", other, first, s.m.ends.last())
	}
}
