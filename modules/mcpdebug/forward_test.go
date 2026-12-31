package mcpdebug

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestForward_SameBytes: the agent gets the bytes of the server and the
// server those of the agent, whatever is made of them.
func TestForward_SameBytes(t *testing.T) {
	for _, tt := range []struct{ name, contentType, body, state string }{
		{"json", "application/json", "{ \"id\":1, \"jsonrpc\" : \"2.0\",\n\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"a<b & \\u00e9 password=hunter2\"}]}}\n", "ok"},
		{"stream", "text/event-stream", ": hello\r\nid: 5\r\nretry: 10\r\nevent: message\r\ndata: {\"jsonrpc\":\"2.0\",\r\ndata: \"id\":1,\"result\":{\"content\":[]}}\r\n\r\n:\n\nodd: field\n\n", "ok"},
		{"no JSON at all", "text/html", "<h1>Hi</h1>", "lost"},
		{"empty", "application/json", "", "lost"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got *http.Request
			var gotBody string
			s := shop(t, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				got, gotBody = r, string(b)
				w.Header().Set("Content-Type", tt.contentType)
				w.Header().Set("X-Of-The-Server", "yes")
				_, _ = io.WriteString(w, tt.body)
			})
			request := " " + callOrders + "\n"
			resp, body := s.post(request, "Authorization", "Bearer abc", "X-Buggregator-Event", "sentry", "Accept-Encoding", "gzip", "User-Agent", "agent/1")
			if body != tt.body {
				t.Errorf("the agent got %q, want %q", body, tt.body)
			}
			if resp.Header.Get("X-Of-The-Server") != "yes" || resp.Header.Get("Content-Type") != tt.contentType {
				t.Errorf("headers of the answer: %v", resp.Header)
			}
			if gotBody != request {
				t.Errorf("the server got %q", gotBody)
			}
			h := got.Header
			if got.URL.Path != "/mcp" || h.Get("Authorization") != "Bearer abc" || h.Get("X-Buggregator-Event") != "" || h.Get("Accept-Encoding") != "identity" ||
				h.Get("User-Agent") != "agent/1" || strings.HasSuffix(s.url, got.Host) {
				t.Errorf("the server was asked at %s%s with %v", got.Host, got.URL, h)
			}
			check(t, s.call(), tt.state, "call", "state")
		})
	}
}

// TestForward_AsItComes: an event reaches the agent while the call runs.
func TestForward_AsItComes(t *testing.T) {
	next := make(chan struct{})
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(w).Flush()
		<-next
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progressToken\":7,\"progress\":1,\"total\":2,\"message\":\"half\"}}\n\n")
		_ = http.NewResponseController(w).Flush()
		<-next
		fmt.Fprintf(w, "data: %s\n\n", okAnswer)
	})
	// The head comes before the first event.
	resp, err := http.DefaultClient.Do(s.request(t.Context(), "POST", "/mcp/shop", callOrders))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	next <- struct{}{}
	lines := bufio.NewReader(resp.Body)
	if line, _ := lines.ReadString('\n'); !strings.Contains(line, "half") {
		t.Fatalf("first line %q", line)
	}
	running := s.until("running")
	for at(running, "progress") == nil { // the record comes after the bytes
		running = s.until("running")
	}
	check(t, running, map[string]any{"done": 1, "total": 2, "message": "half"}, "progress")
	check(t, running, nil, "duration_ms")
	next <- struct{}{}
	if rest, _ := io.ReadAll(lines); !strings.Contains(string(rest), "two orders") {
		t.Fatalf("the rest %q", rest)
	}
	one := s.call()
	check(t, one, "ok", "call", "state")
	check(t, one, "half", "progress", 0, "message")
}

// TestForward_AgentLeaves: closing the exchange cancels the call, here and at
// the server.
func TestForward_AgentLeaves(t *testing.T) {
	left := make(chan struct{})
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		<-r.Context().Done()
		close(left)
	})
	ctx, leave := context.WithCancel(t.Context())
	go func() {
		s.until("running")
		leave()
	}()
	if _, err := http.DefaultClient.Do(s.request(ctx, "POST", "/mcp/shop", callOrders)); err == nil {
		t.Error("an answer came")
	}
	select {
	case <-left:
	case <-time.After(20 * time.Second):
		t.Fatal("the server was not told")
	}
	s.until("cancelled")
}

// TestForward_Stop: an open subscription does not hold up the stop.
func TestForward_Stop(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	resp, err := http.DefaultClient.Do(s.request(t.Context(), "POST", "/mcp/shop", `{"jsonrpc":"2.0","id":"l","method":"subscriptions/listen"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	check(t, s.list("calls?service=1")[0], "listening", "state")
	s.stop()
	ended := make(chan struct{})
	go func() { _, _ = io.ReadAll(resp.Body); close(ended) }()
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("the stream is still open")
	}
}

// TestForward_ServerBreaks: the agent sees a broken answer as broken.
func TestForward_ServerBreaks(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": hi\n\n")
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	})
	resp, err := http.DefaultClient.Do(s.request(t.Context(), "POST", "/mcp/shop", callOrders))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Error("the agent does not see that the answer is cut")
	}
	check(t, s.until("lost"), "unexpected EOF", "error", "text")
}

func TestForward_Redirect(t *testing.T) {
	for _, tt := range []struct {
		name, to string
		code     int
		want     string
	}{
		{"same origin", "/mcp/", 200, "two orders"},
		{"elsewhere", "http://example.com/mcp?token=abc", 502, "it redirects to http://example.com/mcp?token=***"},
		{"in a circle", "/mcp", 502, "in a circle"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := shop(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if r.URL.Path == "/mcp/" && r.Method == "POST" && string(body) == callOrders {
					answerJSONBody(w, 200, okAnswer)
					return
				}
				w.Header().Set("Location", tt.to)
				w.WriteHeader(http.StatusTemporaryRedirect)
			})
			resp, body := s.post(callOrders)
			if resp.StatusCode != tt.code || !strings.Contains(body, tt.want) {
				t.Errorf("%d %s", resp.StatusCode, body)
			}
		})
	}
}

// TestForward_Refused: what is not passed on is answered as JSON-RPC with the
// id of the request.
func TestForward_Refused(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	s := newStand(t, Config{Servers: []ServerConfig{{Name: "down", URL: down.URL + "/?key=abc"}}})
	off := newStand(t, Config{Forward: "off", Servers: []ServerConfig{{Name: "shop", URL: down.URL}}})
	public := newStand(t, Config{Forward: "public", Servers: []ServerConfig{{Name: "shop", URL: down.URL}}})
	metadata := newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: "http://169.254.169.254/"}}})
	for _, tt := range []struct {
		name, path string
		s          *stand
		code       int
		want       string
	}{
		{"unknown", "/mcp/shop", s, 404, "mcp_debug.servers"},
		{"below a server", "/mcp/down/x", s, 404, "/mcp/down/x"},
		{"down", "/mcp/down", s, 502, "key=***"},
		{"off", "/mcp/shop", off, 403, "mcp_debug.forward"},
		{"public only", "/mcp/shop", public, 502, "no answer"},
		{"cloud metadata", "/mcp/shop", metadata, 502, "no answer"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := http.DefaultClient.Do(tt.s.request(t.Context(), "POST", tt.path, callOrders))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != tt.code || !strings.Contains(string(body), tt.want) || !strings.Contains(string(body), `"id":1,`) {
				t.Errorf("%d %s", resp.StatusCode, body)
			}
		})
	}
	check(t, s.call(), "lost", "call", "state")
}

func TestForward_Loop(t *testing.T) {
	var s *stand
	url := upstream(t, func(w http.ResponseWriter, r *http.Request) { s.m.forward(w, withName(r, "shop")) })
	s = newStand(t, Config{Servers: []ServerConfig{{Name: "shop", URL: url}}})
	if resp, body := s.post(callOrders); resp.StatusCode != http.StatusLoopDetected {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
}

func withName(r *http.Request, name string) *http.Request {
	r.SetPathValue("name", name)
	return r
}

func TestForward_TooLarge(t *testing.T) {
	s := shop(t, func(http.ResponseWriter, *http.Request) { t.Error("it was passed on") })
	req := s.request(t.Context(), "POST", "/mcp/shop", strings.Repeat(" ", maxRequest+1))
	if resp, err := http.DefaultClient.Do(req); err == nil { // the connection may break first
		resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Errorf("status %d", resp.StatusCode)
		}
	}
}

func TestSSEReader(t *testing.T) {
	const stream = "data: one\n\ndata:two\r\ndata\r\ndata: three\r\n\r\n: comment\rdata: four\r\rdatax: no\n\ndata: cut"
	want := []string{"one", "two\n\nthree", "four"}
	for size := 1; size <= len(stream); size++ {
		var got []string
		r := &sseReader{event: func(k kept) { got = append(got, string(k.body)) }}
		for rest := stream; rest != ""; {
			n := min(size, len(rest))
			r.write([]byte(rest[:n]))
			rest = rest[n:]
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("chunks of %d: %q", size, got)
		}
	}
}

// TestForward_StopInAnAnswer: half a JSON must not look like a whole answer.
func TestForward_StopInAnAnswer(t *testing.T) {
	s := shop(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0",`)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	resp, err := http.DefaultClient.Do(s.request(t.Context(), "POST", "/mcp/shop", callOrders))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	s.stop()
	if got, err := io.ReadAll(resp.Body); err == nil {
		t.Errorf("the agent got %q as a whole answer", got)
	}
}
