package mcpdebug

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/batch"
	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/mcpwire"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
)

// feed gives the stand the event service of the app. Call it before anything is
// recorded.
func (s *stand) feed() *stand {
	reg := module.NewRegistry()
	reg.Register(s.m)
	s.m.SetEventService(serverhttp.NewEventService(storage.NewSQLiteStore(s.db), ws.NewHub(), reg, nil, nil))
	return s
}

// cards are the payloads in the feed, by replace key.
func (s *stand) cards() map[string]any {
	s.t.Helper()
	s.m.rec.queue.Flush()
	rows, err := s.db.Query(`SELECT replace_key, payload FROM events WHERE type = 'mcp'`)
	if err != nil {
		s.t.Fatal(err)
	}
	defer rows.Close()
	cards := map[string]any{}
	for rows.Next() {
		var key, payload string
		var v any
		if err := rows.Scan(&key, &payload); err != nil {
			s.t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(payload), &v); err != nil {
			s.t.Fatal(err)
		}
		cards[key] = v
	}
	return cards
}

func checkCard(t *testing.T, got any, want string) {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(want), &v); err != nil {
		t.Fatal(err)
	}
	check(t, got, v)
}

func TestFeed_Run(t *testing.T) {
	answer := okAnswer
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) { answerJSONBody(w, 200, answer) }).feed()
	s.post(callOrders)
	s.post(`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`)
	if n := len(s.cards()); n != 0 {
		t.Fatalf("%d cards of a run where all went well", n)
	}

	answer = `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"Payment failed"}]}}`
	s.post(callOrders)
	first := s.call()
	run := at(first, "call", "run_id").(string)
	key := "mcp:run:" + run
	const card = `{"kind":"run","run_id":"%s","call_id":"%s","server":"shop","tool":"find_orders","state":"%s","code":%s,"text":"%s",
		"client":{"name":"claude-code","title":"Claude Code","version":"2.1.358"},"failed":%d,"calls_total":%d}`
	checkCard(t, s.cards()[key], fmt.Sprintf(card, run, at(first, "call", "id"), "tool_error", "null", "Payment failed", 1, 2))

	answer = `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Unknown tool"}}`
	time.Sleep(2 * time.Millisecond) // the last failure is found by its time
	s.post(callOrders)
	cards := s.cards()
	checkCard(t, cards[key], fmt.Sprintf(card, run, at(s.call(), "call", "id"), "protocol_error", "-32602", "Unknown tool", 2, 3))
	if len(cards) != 1 {
		t.Errorf("%d cards, want one for the run", len(cards))
	}

	// Discovery of an old server fails by design.
	s.post(`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`)
	check(t, s.cards()[key], 2, "failed")

	// A card the person deleted is not back with a call that went well.
	if _, err := s.db.Exec(`DELETE FROM events`); err != nil {
		t.Fatal(err)
	}
	answer = okAnswer
	s.post(callOrders)
	if n := len(s.cards()); n != 0 {
		t.Errorf("%d cards after the card was deleted", n)
	}
}

// A person sees the answer where they made the call: no card, also when the run
// of an agent beside it has one.
func TestFeed_Person(t *testing.T) {
	f := newToolServer(false, func(w http.ResponseWriter, _ *http.Request, h heard) {
		h.answer(w, `{"isError":true,"content":[{"type":"text","text":"Payment failed"}]}`)
	})
	s := shop(t, f.ServeHTTP).feed()
	s.pay(202)
	s.until("tool_error")
	s.noneOpen()
	s.send("repeat", fmt.Sprintf(`{"call_id":%q,"confirm":true}`, at(s.call(), "call", "id")), 202)
	s.until("tool_error")
	s.noneOpen()
	check(t, s.list("runs")[0], "person", "by")
	check(t, s.list("runs")[0], 2, "failed")
	if cards := s.cards(); len(cards) != 0 {
		t.Fatalf("cards of calls a person made: %v", cards)
	}

	s.post(callOrders, "Mcp-Method", "tools/call")
	run := at(s.call(), "call", "run_id").(string)
	cards := s.cards()
	if len(cards) != 1 {
		t.Fatalf("cards %v, want that of the agent's run", cards)
	}
	check(t, cards["mcp:run:"+run], 1, "failed")
}

func TestFeed_Names(t *testing.T) {
	u := upstream(t, func(w http.ResponseWriter, _ *http.Request) {
		answerJSONBody(w, 200, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":"Payment failed"}]}}`)
	})
	s := newStand(t, Config{Names: true, Servers: []ServerConfig{{Name: "shop", URL: u}}}).feed()
	s.post(callOrders)
	f := s.tap("stock")
	code := 1
	f.send(f.after(5, mcpwire.Frame{Kind: mcpwire.Stderr, Text: "Error: secret plans\n", Size: 20}), f.after(9, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &code}))
	cards := s.cards()
	if len(cards) != 2 {
		t.Fatalf("cards %v, want two", cards)
	}
	for _, c := range cards {
		check(t, c, nil, "text")
	}
}

// A legacy call without an answer may get it on another stream: its card waits,
// and goes when the answer comes after all.
func TestFeed_Lost(t *testing.T) {
	legacy := []string{"Mcp-Protocol-Version", "2025-06-18", "Mcp-Session-Id", "s1"}
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"export"}}`
	for _, c := range []struct {
		name  string
		delay time.Duration
		card  bool // seen before the answer comes
	}{{"before the card", time.Hour, false}, {"after it", 0, true}} {
		t.Run(c.name, func(t *testing.T) {
			s := shop(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if r.Method == http.MethodGet {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", okAnswer)
				}
			}).feed()
			s.m.rec.cardDelay = c.delay
			s.post(call, legacy...)
			s.until("lost")
			if c.card {
				for deadline := time.Now().Add(20 * time.Second); len(s.cards()) == 0; time.Sleep(5 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("no card of a lost call")
					}
				}
			} else if n := len(s.cards()); n != 0 {
				t.Fatalf("%d cards at once", n)
			}
			req := s.request(context.Background(), "GET", "/mcp/shop", "", legacy...)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			s.until("ok")
			if n := len(s.cards()); n != 0 {
				t.Errorf("%d cards of a call that was answered", n)
			}
		})
	}
}

func TestFeed_Start(t *testing.T) {
	s := newStand(t, Config{}).feed()
	one := 1
	good := s.tap("stock")
	good.send(good.msg(10, "in", hello), good.msg(20, "out", helloA), good.after(30, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &one}))
	if n := len(s.cards()); n != 0 {
		t.Fatalf("%d cards of a server that answered", n)
	}
	for range 2 {
		bad := s.tap("stock")
		stderr := "Error: connect ECONNREFUSED 127.0.0.1:5432\n    at TCPConnectWrap\n\nNode.js v22.11.0\n"
		end := []mcpwire.Frame{bad.msg(10, "in", hello), bad.after(20, mcpwire.Frame{Kind: mcpwire.Stderr, Text: stderr, Size: len(stderr)}), bad.after(30, mcpwire.Frame{Kind: mcpwire.End, ExitCode: &one})}
		bad.send(end...)
		bad.send(end...) // sent again
	}
	id := at(s.list("servers"), 0, "id").(string)
	cards := s.cards()
	checkCard(t, cards["mcp:start:"+id], `{"kind":"start","server_id":"`+id+`","server":"stock","state":"did_not_start","client":"claude-code",
		"exit_code":1,"signal":null,"text":"Error: connect ECONNREFUSED 127.0.0.1:5432","starts":3,"starts_failed":2}`)
	if len(cards) != 1 {
		t.Errorf("%d cards, want one for the server", len(cards))
	}
}

func TestTellingLine(t *testing.T) {
	for stderr, want := range map[string]string{
		"Error: no database\n    at x\n\nNode.js v22\n":                                              "Error: no database",
		"Traceback (most recent call last):\n  File \"a.py\"\nConnectionRefusedError: [Errno 111]\n": "ConnectionRefusedError: [Errno 111]",
		"starting\nno license\n\n":                                                                   "no license",
		"":                                                                                           "",
	} {
		if got := tellingLine(stderr); got != want {
			t.Errorf("%q: %q, want %q", stderr, got, want)
		}
	}
}

func TestFeed_Preview(t *testing.T) {
	db := openDB(t)
	t.Cleanup(func() { db.Close() })
	m := New(Config{})
	t.Cleanup(m.Close)
	reg := module.NewRegistry()
	reg.Register(m)
	if err := reg.Init(db, http.NewServeMux(), storage.NewSQLiteStore(db)); err != nil {
		t.Fatal(err)
	}
	p := reg.Previews().BuildPreview(event.Event{Type: EventType, Payload: json.RawMessage(`{"kind":"run","server":"pay","tool":"pay_order","state":"tool_error","text":"Payment failed"}`)})
	if p.SearchableText != "pay pay_order: Payment failed" {
		t.Errorf("searchable text %q", p.SearchableText)
	}
	if got := (previewMapper{}).ToSearchableText([]byte(`{"server":"stock","state":"did_not_start","text":null}`)); !strings.Contains(got, "stock: did not start") {
		t.Errorf("without a text: %q", got)
	}
}

// TestFeed_OldSSE: the answer to a call on a stream of old SSE comes there only.
// The card of one that got none does not wait for another stream.
func TestFeed_OldSSE(t *testing.T) {
	u := oldServer(t, func(*http.Request) string { return "/messages/?session_id=s%201" }, func(string, func(string)) {})
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: u}}}).feed()
	s.m.rec.cardDelay = time.Hour
	a := s.connect()
	a.post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}`, 202)
	s.until("running")
	a.close()
	s.until("lost")
	for deadline := time.Now().Add(10 * time.Second); len(s.cards()) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no card of a call lost with its stream")
		}
	}
	for _, c := range s.cards() {
		check(t, c, "lost", "state")
	}
}

// TestFeed_Moved: the answer of the model is stored after the calls, which go to
// its run then. The cards follow, however the writes fall into batches.
func TestFeed_Moved(t *testing.T) {
	for name, tc := range map[string]struct {
		good, bad bool // which of the two calls the answer asked for
		wantRuns  string
		oldCard   bool // the run that had the card keeps it
	}{
		"both":            {true, true, "model Pay order 77 2/1 2", false},
		"the failed one":  {false, true, "model Pay order 77 1/1 1; time find 1/0 1", false},
		"the other one":   {true, false, "model Pay order 77 1/0 1; time pay 1/1 1", true},
		"none of the two": {false, false, "time find, pay 2/1 2", true},
	} {
		for _, size := range []int{200, 1} {
			t.Run(fmt.Sprintf("%s, batches of %d", name, size), func(t *testing.T) {
				s := newModelStand(t, Config{})
				s.feed()
				s.m.rec.queue.Close()
				s.m.rec.queue = batch.New(2000, 64<<20, size, time.Millisecond, s.m.store)
				a, b := use(), use()
				answered := s.asks("Pay order 77")
				s.calls("shop", "find", a)
				s.calls("bad", "pay", b)
				runs, _ := s.runs()
				old := "mcp:run:" + at(runs[0], "id").(string)
				if cards := s.cards(); len(cards) != 1 || cards[old] == nil {
					t.Fatalf("cards before the answer: %v", cards)
				}
				var asked []string
				if tc.good {
					asked = append(asked, a+" mcp__shop__find")
				}
				if tc.bad {
					asked = append(asked, b+" mcp__bad__pay")
				}
				if len(asked) == 0 {
					asked = []string{"Nothing to do"}
				}
				answered(asked...)
				runs, got := s.runs()
				all := strings.Split(got, "; ") // two of one millisecond come in any order
				slices.Sort(all)
				if got = strings.Join(all, "; "); got != tc.wantRuns {
					t.Fatalf("runs %s, want %s", got, tc.wantRuns)
				}
				cards := s.cards()
				if len(cards) != 1 || (cards[old] != nil) != tc.oldCard {
					t.Fatalf("cards after the answer: %v", cards)
				}
				for _, r := range runs {
					card := cards["mcp:run:"+at(r, "id").(string)]
					if at(r, "failed") == 0.0 {
						if card != nil {
							t.Errorf("a card of a run where all went well: %v", card)
						}
						continue
					}
					if card == nil {
						t.Fatalf("no card of the run %v", r)
					}
					check(t, card, at(r, "id"), "run_id")
					check(t, card, at(r, "calls_total"), "calls_total")
					check(t, card, at(r, "failed"), "failed")
				}
			})
		}
	}
}
