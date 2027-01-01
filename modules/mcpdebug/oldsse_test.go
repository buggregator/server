package mcpdebug

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// oldServer is an MCP server of the transport HTTP+SSE with one session. endpoint
// is what its stream names first; answer gets each message and may write.
func oldServer(t *testing.T, endpoint func(r *http.Request) string, answer func(body string, say func(string))) string {
	t.Helper()
	out := make(chan string, 100)
	return upstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/base/sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			flush := http.NewResponseController(w).Flush
			fmt.Fprintf(w, ": hello\r\n\r\nevent: endpoint\r\ndata: %s\r\n\r\n", endpoint(r))
			_ = flush()
			for {
				select {
				case one, ok := <-out:
					if !ok {
						return
					}
					fmt.Fprintf(w, "event: message\r\ndata: %s\r\n\r\n", one)
					_ = flush()
				case <-r.Context().Done():
					return
				}
			}
		}
		if r.Method != http.MethodPost || r.URL.String() != "/messages/?session_id=s%201" {
			http.Error(w, "no such session: "+r.URL.String(), http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) == "bye" {
			close(out)
			return
		}
		answer(string(body), func(s string) { out <- s })
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "Accepted")
	}) + "/base/sse"
}

// oldAgent opens a stream through Buggregator and reads the address it is given.
type oldAgent struct {
	s        *stand
	stream   *bufio.Reader
	endpoint string
	key      string // Authorization of its messages
	close    func()
}

func (s *stand) connect() *oldAgent {
	s.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s.t.Cleanup(cancel)
	resp, err := http.DefaultClient.Do(s.request(ctx, "GET", "/mcp/shop", "", "Mcp-Protocol-Version", ""))
	if err != nil {
		s.t.Fatal(err)
	}
	a := &oldAgent{s: s, stream: bufio.NewReader(resp.Body), close: cancel}
	if got := a.event(); got != ": hello\r\n\r\n" {
		s.t.Fatalf("the comment before is %q", got)
	}
	got := a.event()
	named, ok := strings.CutPrefix(got, "event: endpoint\r\ndata: ")
	if !ok {
		s.t.Fatalf("the first event is %q", got)
	}
	a.endpoint = strings.TrimSuffix(named, "\r\n\r\n")
	return a
}

// event is the next block of the stream as it came.
func (a *oldAgent) event() string {
	a.s.t.Helper()
	var all strings.Builder
	for {
		line, err := a.stream.ReadString('\n')
		all.WriteString(line)
		if err != nil {
			a.s.t.Fatalf("the stream ended after %q: %v", all.String(), err)
		}
		if line == "\r\n" {
			return all.String()
		}
	}
}

func (a *oldAgent) post(body string, want int) {
	a.s.t.Helper()
	resp, err := http.DefaultClient.Do(a.s.request(context.Background(), "POST", a.endpoint, body, "Mcp-Protocol-Version", "", "Authorization", a.key))
	if err != nil {
		a.s.t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		a.s.t.Fatalf("POST %s: %d %s, want %d", a.endpoint, resp.StatusCode, got, want)
	}
}

const (
	oldHello  = `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"cursor","version":"3"}}}`
	oldHelloA = `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2024-11-05","serverInfo":{"name":"old","version":"1"},"capabilities":{}}}`
	askOrder  = `{"jsonrpc":"2.0","id":1,"method":"elicitation/create","params":{"message":"Refund order 1004?","requestedSchema":{"type":"object"}}}`
)

func TestOldSSE(t *testing.T) {
	u := oldServer(t, func(*http.Request) string { return "/messages/?session_id=s%201" }, func(body string, say func(string)) {
		switch {
		case strings.Contains(body, "initialize"):
			say(oldHelloA)
		case strings.Contains(body, "refund"):
			say(askOrder)
		case strings.Contains(body, "accept"):
			say(okAnswer)
		}
	})
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: u}}})
	a := s.connect()
	if !strings.HasPrefix(a.endpoint, "/mcp/shop/_sse/") || !strings.HasSuffix(a.endpoint, "?session_id=s%201") {
		t.Fatalf("the agent is sent to %q", a.endpoint)
	}
	a.post(oldHello, 202)
	if got := a.event(); got != "event: message\r\ndata: "+oldHelloA+"\r\n\r\n" {
		t.Errorf("the answer came as %q", got)
	}
	a.post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"refund"}}`, 202)
	a.event()
	waiting := s.until("waiting")
	check(t, waiting, "sse", "server", "transport")
	check(t, s.call(), "Refund order 1004?", "questions", 0, "text")
	a.post(`{"jsonrpc":"2.0","id":1,"result":{"action":"accept","content":{"sure":true}}}`, 202)
	a.event()
	s.until("ok")
	c := s.call()
	for path, want := range map[string]any{"name": "refund", "answer_start": "two orders", "rounds": 2} {
		check(t, c, want, "call", path)
	}
	check(t, c, "cursor", "client", "name")
	check(t, c, "2024-11-05", "protocol")
	check(t, c, "accept", "questions", 0, "action")
	check(t, c, map[string]any{"sure": true}, "questions", 0, "reply")

	// The agent takes one back; the server goes with another one open.
	a.post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow"}}`, 202)
	s.until("running")
	a.post(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`, 202)
	s.until("cancelled")
	a.post(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"slow"}}`, 202)
	s.until("running")
	a.post("bye", 200)
	s.until("lost")
	if _, err := io.ReadAll(a.stream); err != nil {
		t.Errorf("the end of the stream: %v", err)
	}
	a.post(oldHello, 404)
	check(t, s.list("servers")[0], "sse", "transport")
	check(t, s.list("runs")[0], 3, "calls_total")
	if n := len(s.m.oldSSE.open); n != 0 {
		t.Errorf("%d sessions are left", n)
	}

	// After a restart it is still an old one; at another address nobody knows.
	s.m.rec.queue.Flush()
	check(t, s.put("other", fmt.Sprintf(`{"url": "%s"}`, u), 200), "http", "transport")
}

// TestOldSSE_Refused: messages are sent to the origin of the server only.
func TestOldSSE_Refused(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the other origin was asked") }))
	defer other.Close()
	u := oldServer(t, func(*http.Request) string { return other.URL + "/messages?token=hunter2" }, nil)
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: u}}})
	resp, err := http.DefaultClient.Do(s.request(t.Context(), "GET", "/mcp/shop", "", "Mcp-Protocol-Version", ""))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(got), ": Buggregator closed the stream") || strings.Contains(string(got), "endpoint") || strings.Contains(string(got), "hunter2") {
		t.Errorf("the agent got %q", got)
	}
	check(t, s.list("servers")[0], "unreachable", "state")
}

func TestEndpointOf(t *testing.T) {
	for named, want := range map[string]string{
		"/messages?sessionId=1":                     "https://me:pw@old.test/messages?sessionId=1",
		"messages":                                  "https://me:pw@old.test/base/messages",
		"?sessionId=1":                              "https://me:pw@old.test/base/sse?sessionId=1",
		"https://OLD.test:443/m":                    "https://me:pw@OLD.test:443/m",
		"https://you:other@old.test/m":              "https://me:pw@old.test/m",
		"http://old.test/m":                         "",
		"https://old.test:8443/m":                   "",
		"//evil.test/m":                             "",
		"https://old.test@evil.test/m":              "",
		"/\\evil.test/m":                            "https://me:pw@old.test/%5Cevil.test/m",
		"javascript:alert(1)":                       "",
		"https://old.test.evil.test/m?a=b#old.test": "",
	} {
		base, _ := url.Parse("https://me:pw@old.test/base/sse?api_key=1")
		got := ""
		if u, err := endpointOf(base, named); err == nil {
			got = u.String()
		}
		if got != want {
			t.Errorf("%q: %q, want %q", named, got, want)
		}
	}
}

// TestEndpointGate: in chunks of any size only the address is another one.
func TestEndpointGate(t *testing.T) {
	long := "data: " + strings.Repeat("x", maxHeld+10)
	for in, want := range map[string]string{
		"event: endpoint\ndata: /a\n\nevent: message\ndata: {}\n\n":       "event: endpoint\ndata: NEW\n\nevent: message\ndata: {}\n\n",
		": ping\r\n\r\nid: 7\r\ndata:/a\r\nevent:endpoint\r\n\r\ndata: 1": ": ping\r\n\r\nid: 7\r\ndata: NEW\r\nevent:endpoint\r\n\r\ndata: 1",
		"retry: 5\r\revent: endpoint\rdata: /a\rdata: b\r\rdata: 1\r\r":   "retry: 5\r\revent: endpoint\rdata: NEW\r\rdata: 1\r\r",
		"event: message\ndata: {}\n\nevent: endpoint\ndata: /a\n\n":       "event: message\ndata: {}\n\nevent: endpoint\ndata: /a\n\n",
		"data: endpoint\n\n":          "data: endpoint\n\n",
		"event: endpoint\ndata: /cut": "event: endpoint\ndata: /cut",
		long:                          long,
	} {
		for _, size := range []int{1, 2, 7, len(in)} {
			g := &endpointGate{rewrite: func(string) (string, error) { return "NEW", nil }}
			var got strings.Builder
			for rest := in; rest != ""; {
				n := min(size, len(rest))
				out, err := g.pass([]byte(rest[:n]))
				if err != nil {
					t.Fatal(err)
				}
				got.Write(out)
				rest = rest[n:]
			}
			got.Write(g.held)
			if got.String() != want {
				t.Errorf("%.80q by %d: %.120q, want %.120q", in, size, got.String(), want)
			}
			if len(in) > 1000 {
				break
			}
		}
	}
}

// TestQuestion_Streamable: the same over streamable HTTP, where the answer of the
// person is a request of its own; and a server that gives up on it.
func TestQuestion_Streamable(t *testing.T) {
	next := make(chan string)
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"result"`) {
			w.WriteHeader(202)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for one := range next {
			fmt.Fprintf(w, "data: %s\n\n", one)
			_ = http.NewResponseController(w).Flush()
			if one == okAnswer {
				return
			}
		}
	})
	legacy := []string{"Mcp-Session-Id", "s1", "Mcp-Protocol-Version", "2025-06-18"}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.post(callFind, legacy...)
	}()
	next <- strings.Replace(askOrder, `"id":1`, `"id":"q1"`, 1)
	s.until("waiting")
	s.post(`{"jsonrpc":"2.0","id":"q1","result":{"action":"decline"}}`, append(legacy, "Mcp-Session-Id", "another")...)
	check(t, s.call(), "waiting", "call", "state")
	s.post(`{"jsonrpc":"2.0","id":"q1","result":{"action":"decline"}}`, legacy...)
	s.until("running")
	next <- strings.Replace(askOrder, `"id":1`, `"id":"q2"`, 1)
	s.until("waiting")
	next <- `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"q2"}}`
	s.until("running")
	next <- okAnswer
	<-done
	c := s.call()
	check(t, c, "ok", "call", "state")
	check(t, c, "decline", "questions", 0, "action")
	check(t, c, nil, "questions", 1, "action")
}

// TestQuestion_FastServer: the server ends the call as soon as it has the reply,
// on another exchange. The reply, a long one too, is in the record.
func TestQuestion_FastServer(t *testing.T) {
	got := make(chan struct{})
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"result"`) {
			got <- struct{}{}
			w.WriteHeader(202)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", strings.Replace(askOrder, `"id":1`, `"id":"q1"`, 1))
		_ = http.NewResponseController(w).Flush()
		<-got
		fmt.Fprintf(w, "data: %s\n\n", okAnswer)
	})
	legacy := []string{"Mcp-Session-Id", "s1", "Mcp-Protocol-Version", "2025-06-18"}
	one := `{"jsonrpc":"2.0","id":"q1","result":{"action":"accept","content":{"text":"` + strings.Repeat("some words of a model, ", 50_000) + `"}}}`
	for _, reply := range []string{one, one, "[" + `{"jsonrpc":"2.0","method":"notifications/x"},` + one + "]"} {
		done := make(chan struct{})
		go func() { defer close(done); s.post(callFind, legacy...) }()
		s.until("waiting")
		s.post(reply, legacy...)
		<-done
		c := s.call()
		check(t, c, "ok", "call", "state")
		check(t, c, "accept", "questions", 0, "action")
	}
}

// TestOldSSE_HugeAnswer: an answer too long to be read does not end a call it
// may not belong to.
func TestOldSSE_HugeAnswer(t *testing.T) {
	u := oldServer(t, func(*http.Request) string { return "/messages/?session_id=s%201" }, func(body string, say func(string)) {
		switch {
		case strings.Contains(body, `"id":2`):
			say(`{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"` + strings.Repeat("x", 33<<20) + `"}]}}`)
		case strings.Contains(body, `"id":3`):
			say(`{"jsonrpc":"2.0","id":3,"result":{"content":[]}}`)
		}
	})
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: u}}})
	a := s.connect()
	for id, name := range []string{"first", "second", "third"} {
		a.post(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"%s"}}`, id+1, name), 202)
	}
	a.event()
	a.event()
	s.until("ok") // the third: what came before it is recorded
	for _, c := range s.list("calls") {
		if name := at(c, "name"); name != "third" && at(c, "state") != "running" {
			t.Errorf("the call %v is %v", name, at(c, "state"))
		}
	}
}
