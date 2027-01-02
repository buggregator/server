package mcpdebug

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
)

// notices keeps what the pages are told.
type notices struct {
	mu   sync.Mutex
	list []notice
}

type notice struct {
	channel, event string
	data           any
}

func (n *notices) Broadcast(channel, event string, data any) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.list = append(n.list, notice{channel, event, data})
}

func (n *notices) count(channel, event string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := 0
	for _, x := range n.list {
		if x.channel == channel && x.event == event {
			c++
		}
	}
	return c
}

type stand struct {
	t    *testing.T
	m    *Module
	db   *sql.DB
	url  string
	stop context.CancelFunc
	told *notices
	revs sync.Map // by start: the rev of the rules its tap has
	over sync.Map // exchangeHeader: a channel, closed at the end of the exchange
}

const exchangeHeader = "X-Test-Exchange"

// newStand is Buggregator with these servers behind /mcp/{name}.
func newStand(t *testing.T, cfg Config) *stand {
	t.Helper()
	return standOn(t, openDB(t), cfg)
}

// openDB is a database for several stands, one after another.
func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func standOn(t *testing.T, db *sql.DB, cfg Config) *stand {
	t.Helper()
	if cfg.SlowMs == 0 {
		cfg.SlowMs = 5000
	}
	s := &stand{t: t, m: New(cfg), db: db, told: &notices{}}
	ctx, stop := context.WithCancel(context.Background())
	s.stop = stop
	mux := http.NewServeMux()
	reg := module.NewRegistry()
	reg.Register(s.m)
	reg.UntilContext(ctx)
	s.m.SetBroadcaster(s.told)
	if err := reg.Init(db, mux, storage.NewSQLiteStore(db)); err != nil {
		t.Fatal(err)
	}
	reg.RegisterProtectedRoutes(mux, func(h http.Handler) http.Handler { return h })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if over, ok := s.over.LoadAndDelete(r.Header.Get(exchangeHeader)); ok {
			defer close(over.(chan struct{}))
		}
		r.Header.Del(exchangeHeader)
		if q := r.URL.Query(); r.URL.Path == mcpwire.RulesPath {
			s.revs.Store(q.Get("start"), q.Get("rev"))
		}
		mux.ServeHTTP(w, r)
	}))
	s.url = srv.URL
	t.Cleanup(func() {
		stop()
		srv.CloseClientConnections()
		srv.Close()
		s.m.Close()
		db.Close()
	})
	return s
}

// shop is a stand with one server, shop, that h answers for.
func shop(t *testing.T, h http.HandlerFunc) *stand {
	t.Helper()
	return newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: upstream(t, h) + "/mcp"}}})
}

func upstream(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	return srv.URL
}

// post sends a message to /mcp/shop as an agent of the modern protocol. It
// returns when the exchange is recorded: the agent has its answer before.
func (s *stand) post(body string, headers ...string) (*http.Response, string) {
	s.t.Helper()
	req, id, over := s.request(context.Background(), "POST", "/mcp/shop", body, headers...), newID(), make(chan struct{})
	s.over.Store(id, over)
	req.Header.Set(exchangeHeader, id)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	<-over
	return resp, string(got)
}

func (s *stand) request(ctx context.Context, method, path, body string, headers ...string) *http.Request {
	s.t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, s.url+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Mcp-Protocol-Version", modern)
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
		if headers[i+1] == "" {
			req.Header.Del(headers[i])
		}
	}
	return req
}

// api asks the API when all that was recorded is stored.
func (s *stand) api(method, path string, want int) map[string]any {
	s.t.Helper()
	s.m.rec.queue.Flush()
	resp, err := http.DefaultClient.Do(s.request(context.Background(), method, "/api/mcp/"+path, ""))
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	if resp.StatusCode != want {
		s.t.Fatalf("%s %s: %d %v, want %d", method, path, resp.StatusCode, v, want)
	}
	return v
}

func (s *stand) list(path string) []any {
	s.t.Helper()
	return s.api("GET", path, 200)["data"].([]any)
}

// call is the newest call in full.
func (s *stand) call() map[string]any {
	s.t.Helper()
	calls := s.list("calls?limit=1")
	if len(calls) != 1 {
		s.t.Fatal("no call is stored")
	}
	return s.api("GET", "calls/"+at(calls[0], "id").(string), 200)
}

// until waits for the newest call to get a state.
func (s *stand) until(state string) map[string]any {
	s.t.Helper()
	var last any
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if calls := s.list("calls?limit=1"); len(calls) == 1 {
			if last = at(calls[0], "state"); last == state {
				return calls[0].(map[string]any)
			}
		}
	}
	s.t.Fatalf("the call is %v, want %s", last, state)
	return nil
}

// at reads a place in decoded JSON: at(v, "answer", "text").
func at(v any, path ...any) any {
	for _, p := range path {
		switch p := p.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[p]
		case int:
			l, _ := v.([]any)
			if p >= len(l) {
				return nil
			}
			v = l[p]
		}
	}
	return v
}

func check(t *testing.T, v any, want any, path ...any) {
	t.Helper()
	got, _ := json.Marshal(at(v, path...))
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Errorf("%v = %.300s, want %.300s", path, got, exp)
	}
}

const (
	callOrders = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find_orders","arguments":{"status":"paid"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"claude-code","title":"Claude Code","version":"2.1.358"},"claudecode/toolUseId":"toolu_1","progressToken":7}}}`
	okAnswer   = `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"two orders"}]}}`
)

func answerJSONBody(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}
