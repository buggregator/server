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

	"github.com/buggregator/server/v2/internal/storage"
)

// put asks PUT /api/mcp/servers/{name}.
func (s *stand) put(name, body string, want int) map[string]any {
	s.t.Helper()
	resp, err := http.DefaultClient.Do(s.request(context.Background(), "PUT", "/api/mcp/servers/"+name, body))
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		s.t.Fatal(err)
	}
	if resp.StatusCode != want {
		s.t.Fatalf("PUT %s %s: %d %v, want %d", name, body, resp.StatusCode, v, want)
	}
	return v
}

// ask sends a call to /mcp/{name} and returns the status.
func (s *stand) ask(name, body string) int {
	s.t.Helper()
	resp, err := http.DefaultClient.Do(s.request(context.Background(), "POST", "/mcp/"+name, body))
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	return resp.StatusCode
}

func (s *stand) count(query string, args ...any) (n int) {
	s.t.Helper()
	s.m.rec.queue.Flush()
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		s.t.Fatal(err)
	}
	return n
}

func TestServers_PutAndDelete(t *testing.T) {
	u := upstream(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, okAnswer) })
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "file", URL: u}}})
	card := s.put("shop", fmt.Sprintf(`{"url": "%s/mcp?api_key=hunter2"}`, u), 200)
	id := at(card, "id").(string)
	check(t, card, "default", "project")
	check(t, card, "never_called", "state")
	check(t, card, nil, "last_seen")
	check(t, card, "api", "source")
	check(t, card, false, "read_only")
	check(t, card, s.url+"/mcp/shop", "address")
	check(t, card, []any{}, "starts")
	check(t, card, []any{}, "clients")
	if target := at(card, "target").(string); strings.Contains(target, "hunter2") {
		t.Errorf("the key is shown: %s", target)
	}
	if code := s.ask("shop", callOrders); code != 200 {
		t.Fatalf("a call: %d", code)
	}
	s.until("ok")

	// Saved again as it is shown, it keeps its key and what was learnt.
	shown, _ := json.Marshal(map[string]any{"url": at(card, "target"), "project": "sales"})
	card = s.put("shop", string(shown), 200)
	check(t, card, id, "id")
	check(t, card, "sales", "project")
	check(t, card, "answers", "state")
	check(t, card, 1, "calls")
	check(t, card, []any{"claude-code"}, "clients")
	if n := s.count(`SELECT COUNT(*) FROM mcp_servers WHERE url LIKE '%hunter2'`); n != 1 {
		t.Error("the key is lost")
	}
	// Changed where the key is hidden, it is refused, not stored without it.
	for _, bad := range []string{"/other?api_key=***", "/mcp?api_key=%2A%2A%2A"} {
		s.put("shop", fmt.Sprintf(`{"url": "%s%s"}`, u, bad), 400)
	}
	if n := s.count(`SELECT COUNT(*) FROM mcp_servers WHERE url LIKE '%hunter2'`); n != 1 {
		t.Error("the key is lost")
	}
	// Another address is another server until it speaks.
	card = s.put("shop", fmt.Sprintf(`{"url": "%s/other"}`, u), 200)
	check(t, card, "sales", "project")
	check(t, card, "never_called", "state")
	check(t, card, nil, "last_seen")
	if s.told.count("events.project.default", ServerEvent) == 0 || s.told.count("events.project.sales", ServerEvent) == 0 {
		t.Error("the pages are not told")
	}

	file := at(s.list("servers?project=default")[0], "id").(string)
	check(t, s.list("servers")[0], true, "read_only")
	for _, tt := range []struct {
		name, body string
		want       int
	}{
		{"file", fmt.Sprintf(`{"url": %q}`, u), 409},
		{"Shop", fmt.Sprintf(`{"url": %q}`, u), 400},
		{"mock", fmt.Sprintf(`{"url": %q}`, u), 400},
		{"new", `{"url": "ftp://127.0.0.1/"}`, 400},
		{"new", `{}`, 400},
		{"new", `x`, 400},
		{"new", `{"url": "http://169.254.169.254/latest"}`, 400},
		{"new", `{"url": "http://[fe80::1]/mcp"}`, 400},
	} {
		s.put(tt.name, tt.body, tt.want)
	}
	s.api("DELETE", "servers/"+file, 409)
	s.api("DELETE", "servers/nope", 404)
	s.api("GET", "servers/nope", 404)
	check(t, s.api("GET", "status", 200), 2, "servers")

	s.api("DELETE", "servers/"+id, 200)
	if code := s.ask("shop", callOrders); code != 404 {
		t.Errorf("a deleted server: %d", code)
	}
	if n := s.count(`SELECT (SELECT COUNT(*) FROM mcp_calls) + (SELECT COUNT(*) FROM mcp_parts) + (SELECT COUNT(*) FROM mcp_runs)`); n != 0 {
		t.Errorf("%d rows are left", n)
	}
	check(t, s.api("GET", "status", 200), 1, "servers")
}

// TestServers_PublicOnly: the address check follows mcp_debug.forward.
func TestServers_PublicOnly(t *testing.T) {
	s := newStand(t, Config{Forward: "public"})
	s.put("shop", `{"url": "http://127.0.0.1:3000/mcp"}`, 400)
	// A name is checked when it is dialled.
	s.put("shop", `{"url": "http://localhost:3000/mcp"}`, 200)
	if code := s.ask("shop", callOrders); code != 502 {
		t.Errorf("a local server in the mode public: %d", code)
	}
}

// TestServers_NameOfAProgram: a server a tap has seen keeps its name.
func TestServers_NameOfAProgram(t *testing.T) {
	s := newStand(t, Config{})
	if _, err := s.db.Exec(`INSERT INTO mcp_servers (id, project, name, transport, source, first_seen) VALUES ('t', 'default', 'stock', 'stdio', 'tap', 1)`); err != nil {
		t.Fatal(err)
	}
	s.put("stock", `{"url": "http://127.0.0.1:3000/mcp"}`, 409)
	card := s.api("GET", "servers/t", 200)
	check(t, card, nil, "address")
	check(t, card, false, "read_only")
	s.api("DELETE", "servers/t", 200)
	s.put("stock", `{"url": "http://127.0.0.1:3000/mcp"}`, 200)
}

func TestServers_States(t *testing.T) {
	type reply struct {
		code int
		body string
	}
	next := make(chan reply, 1)
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) {
		r := <-next
		if r.code == 0 {
			panic(http.ErrAbortHandler)
		}
		answerJSONBody(w, r.code, r.body)
	})
	step := func(code int, method, result, want string) map[string]any {
		t.Helper()
		next <- reply{code, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%s}`, result)}
		s.post(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q}`, method))
		card := s.api("GET", "servers/"+at(s.list("servers")[0], "id").(string), 200)
		check(t, card, want, "state")
		return card
	}
	check(t, s.list("servers")[0], "never_called", "state")
	step(401, "initialize", `{}`, "needs_key")
	step(0, "initialize", `{}`, "unreachable")
	card := step(200, "initialize", `{"protocolVersion":"2025-06-18","serverInfo":{"name":"shop-mcp","version":"1.2"},"instructions":"Ask first","capabilities":{"tools":{}}}`, "answers")
	check(t, card, "Ask first", "instructions")
	check(t, card, map[string]any{"tools": map[string]any{}}, "capabilities")
	check(t, card, "1.2", "info", "version")
	check(t, card, nil, "tools")
	check(t, card, map[string]any{"resources": nil, "prompts": nil}, "counts")
	check(t, step(200, "tools/list", `{"tools":[{"name":"a"},{"name":"b"}]}`, "answers"), 2, "tools")
	check(t, step(200, "prompts/list", `{"prompts":[]}`, "answers"), 0, "counts", "prompts")
	// A list in pages is not counted.
	check(t, step(200, "tools/list", `{"tools":[{"name":"a"}],"nextCursor":"2"}`, "answers"), nil, "tools")
	step(500, "ping", `{}`, "answers")
	// needs_key, unreachable, answers, info, two counts and none again.
	if n := s.told.count("events.project.default", ServerEvent); n != 6 {
		t.Errorf("the pages were told %d times", n)
	}
}

// TestServers_Restart: added servers come back, and the file wins.
func TestServers_Restart(t *testing.T) {
	db, err := storage.Open("file:" + t.TempDir() + "/b.db")
	if err != nil {
		t.Fatal(err)
	}
	u := upstream(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, okAnswer) })
	s := standOn(t, db, Config{Servers: []ServerConfig{{Name: "old", URL: u}, {Name: "idle", URL: u}}})
	s.put("shop", fmt.Sprintf(`{"url": "%s/a"}`, u), 200)
	s.put("crm", fmt.Sprintf(`{"url": "%s/b", "project": "sales"}`, u), 200)
	for _, name := range []string{"shop", "crm", "old"} {
		s.ask(name, callOrders)
	}
	s.m.rec.queue.Flush()

	again := standOn(t, db, Config{Servers: []ServerConfig{{Name: "shop", URL: u + "/file"}}})
	got := map[string]string{}
	for _, v := range again.list("servers") {
		got[at(v, "name").(string)] = fmt.Sprintf("%v %v %v %v %v", at(v, "source"), at(v, "read_only"), at(v, "state"), at(v, "calls"), at(v, "address") != nil)
	}
	want := map[string]string{
		"shop": "config true never_called 1 true", // at another address
		"crm":  "api false answers 1 true",
		"old":  "config false answers 1 false", // gone from the file, its calls are here
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("servers %v\nwant    %v", got, want)
	}
	if code := again.ask("crm", callOrders); code != 200 {
		t.Errorf("an added server after a restart: %d", code)
	}

	// Out of the file again, the added one is back.
	third := standOn(t, db, Config{})
	for _, v := range third.list("servers") {
		if at(v, "name") == "shop" {
			check(t, v, "api", "source")
			check(t, v, u+"/a", "target")
		}
	}
	if code := third.ask("shop", callOrders); code != 200 {
		t.Errorf("an added server the file had for a while: %d", code)
	}
}

// TestServers_DeleteSharedRun: a run keeps the calls of other servers, also
// those that still go on, and a call of the deleted one leaves nothing.
func TestServers_DeleteSharedRun(t *testing.T) {
	next := make(chan struct{})
	u := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(w).Flush()
		if r.Header.Get("X-Wait") != "" {
			<-next
		}
		fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progressToken\":7,\"progress\":1}}\n\ndata: %s\n\n", okAnswer)
	})
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "stay", URL: u}}})
	id := at(s.put("gone", fmt.Sprintf(`{"url": %q}`, u), 200), "id").(string)
	s.ask("stay", callOrders)
	s.ask("gone", callOrders)
	done := make(chan struct{})
	for _, name := range []string{"stay", "gone"} {
		go func() {
			defer func() { done <- struct{}{} }()
			resp, err := http.DefaultClient.Do(s.request(context.Background(), "POST", "/mcp/"+name, callOrders, "X-Wait", "1"))
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			if b, _ := io.ReadAll(resp.Body); !strings.Contains(string(b), "two orders") {
				t.Errorf("%s: the talk broke: %s", name, b)
			}
		}()
	}
	for deadline := time.Now().Add(20 * time.Second); s.count(`SELECT COUNT(*) FROM mcp_calls`) < 4; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the calls do not come")
		}
	}
	s.api("DELETE", "servers/"+id, 200)
	runs := s.list("runs")
	check(t, runs[0], 2, "calls_total")
	check(t, runs[0], []any{"stay"}, "servers")
	close(next)
	<-done
	<-done
	s.until("ok")
	runs = s.list("runs")
	check(t, runs[0], 2, "calls_total")
	check(t, runs[0], 0, "failed")
	if n := len(runs[0].(map[string]any)["calls"].([]any)); len(runs) != 1 || n != 2 {
		t.Errorf("%d runs, %d calls", len(runs), n)
	}
	if n := s.count(`SELECT (SELECT COUNT(*) FROM mcp_servers WHERE id = ?1) + (SELECT COUNT(*) FROM mcp_parts WHERE call_id NOT IN (SELECT id FROM mcp_calls))`, id); n != 0 {
		t.Errorf("%d rows of the deleted server", n)
	}
}

// TestServers_DeleteAfterPrune: runs that are deleted already do not come back.
func TestServers_DeleteAfterPrune(t *testing.T) {
	u := upstream(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, okAnswer) })
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "stay", URL: u}}})
	id := at(s.put("gone", fmt.Sprintf(`{"url": %q}`, u), 200), "id").(string)
	s.ask("stay", callOrders)
	s.ask("gone", callOrders)
	// An answer reaches the asker before its call is recorded as ended, and a call that goes on is not pruned.
	for deadline := time.Now().Add(20 * time.Second); s.count(`SELECT COUNT(*) FROM mcp_calls WHERE state = 'ok'`) < 2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the calls do not end")
		}
	}
	if n, err := s.m.PruneBefore(t.Context(), time.Now().Add(time.Hour)); err != nil || n != 2 {
		t.Fatalf("%d deleted, %v", n, err)
	}
	s.api("DELETE", "servers/"+id, 200)
	if n := s.count(`SELECT COUNT(*) FROM mcp_runs`); n != 0 {
		t.Errorf("%d runs without calls", n)
	}
}

// fill stores finished calls, each in a run of its own, begun a second apart.
func (s *stand) fill(n, size int, from time.Time) {
	for i := range n {
		id, at := newID(), from.Add(time.Duration(i)*time.Second)
		c := &callRow{ID: id, Project: "default", RunID: id, ServerID: "s", Source: "agent", Method: "tools/call", Name: "t", State: stateOK, Started: at, Content: true}
		s.m.rec.queue.Put(write{call: c, run: &runRow{ID: id, Project: "default", By: "time", Started: at, Last: at, Calls: 1},
			parts: []part{{call: id, seq: 1, at: at, kind: "answer", size: size, body: strings.Repeat("x", size)}}}, 0, true)
		if i%100 == 99 {
			s.m.rec.queue.Flush()
		}
	}
	s.m.rec.queue.Flush()
}

// TestCaps: under a stream of calls no more is kept than the limits say, and a
// call that runs stays whatever its age.
func TestCaps(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  Config
		size int
	}{
		{"calls", Config{MaxCalls: 400}, 10},
		{"size", Config{MaxSizeMB: 2}, 10_000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newStand(t, tt.cfg)
			old := time.Now().Add(-24 * time.Hour)
			for _, state := range []string{stateRunning, stateListening, stateWaiting} {
				s.m.rec.queue.Put(write{call: &callRow{ID: state, Project: "default", ServerID: "s", State: state, Started: old}}, 0, true)
			}
			s.fill(1000, tt.size, old.Add(time.Hour))
			calls := s.count(`SELECT COUNT(*) FROM mcp_calls`)
			size := s.count(`SELECT SUM(stored) FROM mcp_calls`)
			if tt.cfg.MaxCalls > 0 && (calls > 400 || calls < 380) || tt.cfg.MaxSizeMB > 0 && (size > 2<<20 || size < 1900<<10) {
				t.Errorf("%d calls of %d bytes are kept", calls, size)
			}
			if n := s.count(`SELECT COUNT(*) FROM mcp_calls WHERE id IN ('running', 'listening')`); n != 2 {
				t.Errorf("%d of the calls that go on are kept", n)
			}
			if n := s.count(`SELECT COUNT(*) FROM mcp_calls WHERE id = 'waiting'`); n != 0 {
				t.Error("a question nobody answered for a day is kept")
			}
			if newest := s.count(`SELECT COUNT(*) FROM mcp_calls WHERE started_at >= ?`, old.Add(time.Hour+900*time.Second).UnixMilli()); newest != 100 {
				t.Errorf("%d of the newest 100 are kept", newest)
			}
			if n := s.count(`SELECT (SELECT COUNT(*) FROM mcp_parts WHERE call_id NOT IN (SELECT id FROM mcp_calls)) + (SELECT COUNT(*) FROM mcp_runs WHERE id NOT IN (SELECT run_id FROM mcp_calls))`); n != 0 {
				t.Errorf("%d parts and runs without a call", n)
			}
		})
	}
}

// TestPruneBefore: retention by age, as for the other modules.
func TestPruneBefore(t *testing.T) {
	s := newStand(t, Config{})
	old := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
	s.m.rec.queue.Put(write{server: &serverRow{ID: "s", Project: "default", Name: "stock", Transport: "stdio", Source: "tap", face: face{State: "ended"}}}, 0, true)
	s.m.rec.queue.Put(write{call: &callRow{ID: "running", Project: "default", ServerID: "other", State: stateRunning, Started: old}}, 0, true)
	s.fill(1200, 10, old)
	if last, err := s.m.OldestShare(t.Context(), 0.5); err != nil || !last.Equal(old.Add(599*time.Second)) {
		t.Errorf("half of the calls end at %v, %v", last, err)
	}
	if n, err := s.m.PruneBefore(t.Context(), old.Add(600*time.Second)); err != nil || n != 600 {
		t.Errorf("%d deleted, %v", n, err)
	}
	if n := s.count(`SELECT COUNT(*) FROM mcp_calls`) + s.count(`SELECT COUNT(*) FROM mcp_runs`) + s.count(`SELECT COUNT(*) FROM mcp_parts`); n != 601+600+600 {
		t.Errorf("%d rows are left", n)
	}
	check(t, s.api("GET", "status", 200), 1, "servers")
	if n, err := s.m.PruneBefore(t.Context(), time.Now()); err != nil || n != 600 {
		t.Errorf("%d deleted, %v", n, err)
	}
	check(t, s.api("GET", "status", 200), 0, "servers") // seen by a tap only, no calls
	if n := s.count(`SELECT COUNT(*) FROM mcp_calls WHERE id = 'running'`); n != 1 {
		t.Error("a running call is deleted")
	}
	if last, err := s.m.OldestShare(t.Context(), 0.5); err != nil || !last.IsZero() {
		t.Errorf("nothing to delete: %v, %v", last, err)
	}
}

// The calls of the deleted server went before it, by the limit.
func TestServers_DeletedNameLeavesRuns(t *testing.T) {
	u := upstream(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, okAnswer) })
	db := openDB(t)
	cfg := Config{Servers: []ServerConfig{{Name: "stay", URL: u}}}
	s := standOn(t, db, cfg)
	id := at(s.put("gone", fmt.Sprintf(`{"url": %q}`, u), 200), "id").(string)
	s.ask("gone", callOrders)
	s.ask("stay", callOrders)
	s.until("ok")
	s.m.rec.queue.Flush()
	if _, err := db.Exec(`DELETE FROM mcp_calls WHERE server_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	s = standOn(t, db, cfg)
	s.api("DELETE", "servers/"+id, 200)
	check(t, s.list("runs")[0], []any{"stay"}, "servers")
	s.ask("stay", callOrders)
	time.Sleep(50 * time.Millisecond)
	s.m.rec.queue.Flush()
	check(t, s.list("runs")[0], []any{"stay"}, "servers")
}

// The file takes the name of an added server and moves it to another project:
// the address given over the API waits.
func TestServers_FileMovesTheName(t *testing.T) {
	db := openDB(t)
	const u = "http://127.0.0.1:3000/mcp"
	standOn(t, db, Config{}).put("shop", `{"url":"`+u+`?api_key=hunter2"}`, 200)
	var s *stand
	for _, c := range []Config{{Servers: []ServerConfig{{Name: "shop", URL: u}}}, {Servers: []ServerConfig{{Name: "shop", URL: u, Project: "sales"}}}, {}} {
		s = standOn(t, db, c)
		if n := s.count(`SELECT COUNT(*) FROM mcp_servers WHERE url LIKE '%hunter2'`); n != 1 {
			t.Errorf("%d rows with the address", n)
		}
	}
	if s.m.servers["shop"] == nil {
		t.Error("the server is not back")
	}
}
