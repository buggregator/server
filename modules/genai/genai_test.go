package genai

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/internal/testport"
	"github.com/buggregator/server/v2/modules/proxy"
)

func newModule(t *testing.T) (*Module, *sql.DB) {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := New(nil)
	reg := module.NewRegistry()
	reg.Register(m)
	if err := reg.Init(db, http.NewServeMux(), storage.NewSQLiteStore(db)); err != nil {
		t.Fatal(err)
	}
	return m, db
}

// dumps receives the proxy's HTTP dumps.
type dumps struct {
	mu   sync.Mutex
	list []*event.Incoming
	got  chan struct{}
}

func (d *dumps) HandleIncoming(_ context.Context, inc *event.Incoming) error {
	d.mu.Lock()
	d.list = append(d.list, inc)
	d.mu.Unlock()
	d.got <- struct{}{}
	return nil
}

func (d *dumps) next(t *testing.T) *event.Incoming {
	t.Helper()
	select {
	case <-d.got:
	case <-time.After(10 * time.Second):
		t.Fatal("no HTTP dump")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.list[len(d.list)-1]
}

// startProxy runs the real proxy with m watching; the client goes through it.
func startProxy(t *testing.T, m *Module, setup ...func(*proxy.Module)) (*http.Client, *dumps) {
	t.Helper()
	addr := testport.Hold(t)
	d := &dumps{got: make(chan struct{}, 100)}
	p := proxy.New(addr)
	m.WatchProxy(p)
	for _, f := range setup {
		f(p)
	}
	p.SetEventService(d)
	srv := p.TCPServers()[0].Starter
	ctx, cancel := context.WithCancel(context.Background())
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = srv.Stop() })
	u, _ := url.Parse("http://" + addr)
	tr := &http.Transport{Proxy: http.ProxyURL(u), DisableCompression: true, DisableKeepAlives: true}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 20 * time.Second}, d
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func onlyCall(t *testing.T, db *sql.DB) *callDetail {
	t.Helper()
	res, err := listCalls(context.Background(), db, url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	calls := res["data"].([]*Call)
	if len(calls) != 1 {
		t.Fatalf("%d calls stored, want 1", len(calls))
	}
	c, err := getCall(context.Background(), db, calls[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// outline is a conversation in one line per part, to compare.
func outline(msgs []Message) string {
	var b strings.Builder
	for _, m := range msgs {
		for _, p := range m.Parts {
			fmt.Fprintf(&b, "%s %s", m.Role, p.Type)
			switch p.Type {
			case PartToolCall:
				fmt.Fprintf(&b, " %s %s", p.Name, jsonText(p.Arguments))
			case PartToolResponse:
				fmt.Fprintf(&b, " %s", jsonText(p.Response))
			case PartBlob:
				fmt.Fprintf(&b, " %s %d", p.Modality, p.Size)
			default:
				fmt.Fprintf(&b, " %s", p.Content)
			}
			b.WriteByte('\n')
		}
	}
	return strings.TrimSpace(b.String())
}

func num(n *int64) string {
	if n == nil {
		return "-"
	}
	return fmt.Sprint(*n)
}

func usageLine(c *Call) string {
	return fmt.Sprintf("in %s out %s cached %s write %s reasoning %s", num(c.Input), num(c.Output), num(c.Cached), num(c.CacheWrite), num(c.Reasoning))
}

// Each API, whole and streamed, through the real proxy.
func TestProxy_Providers(t *testing.T) {
	const weather = "assistant tool_call get_weather "
	tests := []struct {
		name, fixture, path, streamPath, streamType string
		api, model, messages                        string
		output, streamOutput                        string
		usage, streamUsage                          string
		finish, streamFinish                        string
		tools                                       int
	}{
		{
			name: "openai chat", fixture: "openai_chat", path: "/v1/chat/completions", api: "chat", model: "gpt-4o-mini-2024-07-18",
			messages: "system text You are terse.\nuser text Weather in Paris?\nuser blob image 8\n" +
				weather + `{"city":"Paris"}` + "\n" + `tool tool_call_response "rainy, 14C"`,
			output: "assistant text Rain, 14C.", streamOutput: "assistant text Let me check.\n" + weather + `{"city":"Paris"}`,
			usage: "in 1200 out 100 cached 1000 write - reasoning 40", streamUsage: "in 50 out 20 cached 0 write - reasoning 0",
			finish: "stop", streamFinish: "tool_calls", tools: 1,
		},
		{
			name: "openai responses", fixture: "openai_responses", path: "/v1/responses", api: "responses", model: "gpt-5-mini-2025-08-07",
			messages: "system text You are terse.\nuser text Weather in Paris?\n" + weather + `{"city":"Paris"}` + "\n" + `tool tool_call_response "rainy"`,
			output:   "assistant reasoning Use the tool result.\nassistant text Rain.\n" + weather + `{"city":"Lyon"}`,
			usage:    "in 90 out 30 cached 10 write 0 reasoning 12", finish: "completed", tools: 2,
		},
		{
			name: "anthropic", fixture: "anthropic", path: "/v1/messages", api: "messages", model: "claude-sonnet-4-5-20250929",
			messages: "system text You are terse.\nuser text Weather in Paris?\n" + weather + `{"city":"Paris"}` + "\n" +
				`tool tool_call_response "rainy"` + "\nuser text And Lyon?",
			output: "assistant reasoning Need the tool.\nassistant text Checking.\n" + weather + `{"city":"Lyon"}`,
			usage:  "in 1000 out 60 cached 700 write 200 reasoning -", finish: "tool_use", tools: 1,
		},
		{
			name: "gemini", fixture: "gemini", path: "/v1beta/models/gemini-2.5-flash:generateContent",
			streamPath: "/v1beta/models/gemini-2.5-flash:streamGenerateContent?alt=sse", api: "generate_content", model: "gemini-2.5-flash",
			messages: "system text You are terse.\nuser text Weather in Paris?\nuser blob image 8\n" + weather + `{"city":"Paris"}` + "\n" +
				`tool tool_call_response {"result":"rainy"}`,
			output: "assistant reasoning Thinking.\nassistant text Rain.\n" + weather + `{"city":"Lyon"}`,
			usage:  "in 100 out 50 cached 40 write - reasoning 30", finish: "STOP", tools: 2,
		},
		{
			name: "ollama", fixture: "ollama_chat", path: "/api/chat", streamType: "application/x-ndjson", api: "ollama", model: "llama3.2",
			messages: "system text You are terse.\nuser text Weather in Paris?\nuser blob image 8",
			output:   "assistant text Rain.\n" + weather + `{"city":"Lyon"}`,
			usage:    "in 26 out 29 cached - write - reasoning -", finish: "stop", tools: 1,
		},
	}
	for _, tt := range tests {
		for _, stream := range []bool{false, true} {
			for _, zipped := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%v/gzip=%v", tt.name, stream, zipped), func(t *testing.T) {
					m, db := newModule(t)
					client, d := startProxy(t, m)
					answer, contentType, path := fixture(t, tt.fixture+".response.json"), "application/json", tt.path
					output, usage, finish := tt.output, tt.usage, tt.finish
					if stream {
						answer, contentType, path = fixture(t, tt.fixture+".stream.txt"), first(tt.streamType, "text/event-stream"), first(tt.streamPath, tt.path)
						output, usage, finish = first(tt.streamOutput, output), first(tt.streamUsage, usage), first(tt.streamFinish, finish)
					}
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.Copy(io.Discard, r.Body)
						w.Header().Set("Content-Type", contentType)
						var out io.Writer = w
						if zipped {
							w.Header().Set("Content-Encoding", "gzip")
							zw := gzip.NewWriter(w)
							defer zw.Close()
							out = zw
						}
						// Cut anywhere: events do not end with network chunks.
						for i := 0; i < len(answer); i += 301 {
							_, _ = out.Write(answer[i:min(i+301, len(answer))])
							if zw, ok := out.(*gzip.Writer); ok {
								_ = zw.Flush()
							}
							w.(http.Flusher).Flush()
						}
					}))
					defer upstream.Close()

					req, _ := http.NewRequest("POST", upstream.URL+path, bytes.NewReader(fixture(t, tt.fixture+".request.json")))
					if zipped {
						// Else the proxy's own transport asks for gzip and unpacks it.
						req.Header.Set("Accept-Encoding", "gzip")
					}
					resp, err := client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					var body io.Reader = resp.Body
					if zipped {
						if body, err = gzip.NewReader(resp.Body); err != nil {
							t.Fatal(err)
						}
					}
					got, _ := io.ReadAll(body)
					resp.Body.Close()
					if !bytes.Equal(got, answer) {
						t.Errorf("the client got a changed answer:\n%s", got)
					}
					dump := d.next(t)

					c := onlyCall(t, db)
					if c.Source != SourceProxy || c.API != tt.api || c.Model != tt.model || c.Stream != stream || c.StatusCode != 200 {
						t.Errorf("source %q api %q model %q stream %v status %d", c.Source, c.API, c.Model, c.Stream, c.StatusCode)
					}
					if c.EventUUID != dump.UUID {
						t.Errorf("event_uuid %q, the dump is %q", c.EventUUID, dump.UUID)
					}
					if c.Error != "" {
						t.Errorf("error %q", c.Error)
					}
					if got := outline(c.Messages); got != tt.messages {
						t.Errorf("messages:\n%s\nwant:\n%s", got, tt.messages)
					}
					if got := outline(c.Output); got != output {
						t.Errorf("output:\n%s\nwant:\n%s", got, output)
					}
					if got := usageLine(c.Call); got != usage {
						t.Errorf("usage %s, want %s", got, usage)
					}
					if c.FinishReason != finish {
						t.Errorf("finish_reason %q, want %q", c.FinishReason, finish)
					}
					if (c.TTFTMs != nil) != stream {
						t.Errorf("ttft_ms = %s, stream = %v", num(c.TTFTMs), stream)
					}
					if len(c.Tools) != tt.tools {
						t.Errorf("%d tools, want %d", len(c.Tools), tt.tools)
					}
				})
			}
		}
	}
}

// The client gets each piece when the server sends it, and TTFT is the time of
// the first output, not of the first event.
func TestProxy_StreamIsNotHeldBack(t *testing.T) {
	m, db := newModule(t)
	client, d := startProxy(t, m)
	next := make(chan string)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for s := range next {
			fmt.Fprintf(w, "data: %s\n\n", s)
			w.(http.Flusher).Flush()
		}
	}))
	defer upstream.Close()

	go func() {
		next <- `{"id":"x","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`
	}()
	resp, err := client.Post(upstream.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := bufio.NewReader(resp.Body)
	read := func(want string) {
		t.Helper()
		line, err := lines.ReadString('\n')
		if err != nil || !strings.Contains(line, want) {
			t.Fatalf("got %q (%v), want %q", line, err, want)
		}
		_, _ = lines.ReadString('\n')
	}
	read(`"role":"assistant"`) // while the server waits for the next piece
	time.Sleep(300 * time.Millisecond)
	next <- `{"choices":[{"index":0,"delta":{"content":"Hello"}}]}`
	read("Hello")
	time.Sleep(300 * time.Millisecond)
	next <- `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
	read("stop")
	close(next)
	d.next(t)

	c := onlyCall(t, db)
	if c.TTFTMs == nil || *c.TTFTMs < 300 || *c.TTFTMs > c.DurationMs-250 {
		t.Errorf("ttft_ms %s, duration_ms %d", num(c.TTFTMs), c.DurationMs)
	}
	if c.Input != nil || c.CostUSD != nil {
		t.Error("tokens and cost must be null when the stream reports no usage")
	}
}

func TestProxy_Errors(t *testing.T) {
	tests := []struct {
		name, path, request, contentType, answer, want string
		status                                         int
	}{
		{"http error", "/v1/chat/completions", `{"model":"m","messages":[]}`, "application/json",
			`{"error":{"message":"Incorrect API key provided","type":"invalid_request_error"}}`, "Incorrect API key provided", 401},
		{"gemini error in a list", "/v1beta/models/g:streamGenerateContent", `{"contents":[]}`, "application/json",
			`[{"error":{"code":429,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED"}}]`, "Quota exceeded", 429},
		{"html error", "/v1/chat/completions", `{"model":"m","messages":[]}`, "text/html", `<h1>Bad gateway</h1>`, "<h1>Bad gateway</h1>", 502},
		{"empty body", "/v1/chat/completions", `{"model":"m","messages":[]}`, "application/json", "", "Bad Gateway", 502},
		{"empty body, status without a name", "/v1/chat/completions", `{"model":"m","messages":[]}`, "application/json", "", "HTTP 529", 529},
		{"error inside a stream", "/v1/messages", `{"model":"m","max_tokens":1,"messages":[]}`, "text/event-stream",
			"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n", "Overloaded", 200},
		{"cut stream", "/v1/chat/completions", `{"model":"m","messages":[]}`, "text/event-stream",
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hel\"}}]}\n\n", "the stream ended before the model finished", 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, db := newModule(t)
			client, d := startProxy(t, m)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.answer)
			}))
			defer upstream.Close()
			resp, err := client.Post(upstream.URL+tt.path, "application/json", strings.NewReader(tt.request))
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			d.next(t)
			if c := onlyCall(t, db); c.Error != tt.want || c.StatusCode != tt.status {
				t.Errorf("error %q status %d", c.Error, c.StatusCode)
			}
		})
	}
}

// The provider's key never reaches the stored dump; the server still gets it.
// Other requests keep their headers as they are.
func TestProxy_MasksKeysOfModelCallsOnly(t *testing.T) {
	const key = "sk-proj-abcdefghijklmnopqrstuvwxyz"
	m, db := newModule(t)
	client, d := startProxy(t, m)
	var got http.Header
	var gotKey string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, gotKey = r.Header.Clone(), r.URL.Query().Get("key")
		_, _ = io.WriteString(w, `{"id":"1"}`)
	}))
	defer upstream.Close()
	send := func(path, body string) string {
		t.Helper()
		req, _ := http.NewRequest("POST", upstream.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-Api-Key", key)
		req.Header.Set("X-Goog-Api-Key", key)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if got.Get("Authorization") != "Bearer "+key || got.Get("X-Api-Key") != key || gotKey != key {
			t.Errorf("the server did not get the key: %v %q", got, gotKey)
		}
		return string(d.next(t).Payload)
	}

	for _, path := range []string{"/v1/chat/completions?key=" + key, "/v1beta/models/g:generateContent?key=" + key} {
		dump := send(path, `{"model":"m","messages":[],"contents":[]}`)
		if strings.Contains(dump, key) {
			t.Errorf("%s: the key is in the dump: %s", path, dump)
		}
		if !strings.Contains(dump, "Bearer ***wxyz") {
			t.Errorf("%s: no masked key in %s", path, dump)
		}
	}
	// The conversation is stored as it was sent, but for the key itself.
	if dump := send("/v1/chat/completions?key="+key, `{"model":"m","messages":[{"role":"user","content":"password=hunter2 `+key+`"}]}`); strings.Contains(dump, key) || !strings.Contains(dump, "password=hunter2 ***") {
		t.Errorf("conversation: %s", dump)
	}
	// An app's own API on the same path is not a model call.
	if dump := send("/v1/messages?key="+key, `{"text":"hello"}`); !strings.Contains(dump, key) {
		t.Error("a request that is no model call was masked")
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM genai_calls`).Scan(&n); err != nil || n != 3 {
		t.Errorf("%d calls (%v), want 3", n, err)
	}
}

type interceptFunc func() *proxy.Decision

func (f interceptFunc) Intercept(*http.Request, []byte) *proxy.Decision { return f() }

// A call a proxy rule answers, breaks or holds is a call like any other: it is
// recorded under its dump, and its key is masked, in the URL too.
func TestProxy_CallsMetByARule(t *testing.T) {
	const key = "AIzaabcdefghijklmnopqrstuvwxyz"
	const answer = `{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}`
	tests := []struct {
		name      string
		rule      proxy.Decision
		leave     bool // the client gives up once the request is with the proxy
		status    int
		wantError string
	}{
		{"answer", proxy.Decision{Action: proxy.ActionRespond, Status: 200, Body: []byte(answer)}, false, 200, ""},
		{"error answer", proxy.Decision{Action: proxy.ActionRespond, Status: 429, Body: []byte(`{"error":{"message":"Quota exceeded"}}`)}, false, 429, "Quota exceeded"},
		{"reset", proxy.Decision{Action: proxy.ActionReset}, false, 0, "connection reset by a proxy rule"},
		{"timeout", proxy.Decision{Action: proxy.ActionTimeout}, true, 0, "no answer: held by a proxy rule"},
		{"left during the delay", proxy.Decision{Action: proxy.ActionPass, Delay: 20 * time.Second}, true, 0, proxy.ClientLeft},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, db := newModule(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			client, d := startProxy(t, m, func(p *proxy.Module) {
				p.SetInterceptor(interceptFunc(func() *proxy.Decision {
					if tt.leave {
						cancel()
					}
					return &tt.rule
				}))
			})
			req, _ := http.NewRequestWithContext(ctx, "POST",
				"http://gemini.test/v1beta/models/g:generateContent?alt=json&key="+key, strings.NewReader(`{"contents":[]}`))
			req.Header.Set("X-Goog-Api-Key", key)
			if resp, err := client.Do(req); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			dump := d.next(t)
			if s := string(dump.Payload); strings.Contains(s, key) || !strings.Contains(s, "generateContent?alt=json\\u0026key=***wxyz") {
				t.Errorf("the key is not masked: %s", s)
			}
			c := onlyCall(t, db)
			if c.StatusCode != tt.status || c.Error != tt.wantError || c.EventUUID != dump.UUID {
				t.Errorf("status %d, error %q, event %q (dump %q)", c.StatusCode, c.Error, c.EventUUID, dump.UUID)
			}
			if tt.wantError == "" && (c.Usage.Output == nil || *c.Usage.Output != 2) {
				t.Errorf("output tokens %s, want 2", num(c.Usage.Output))
			}
		})
	}
}

// A request without a required field, sent to a provider's own host, is a call
// the provider refuses: it is recorded, and its key is masked.
func TestProxy_RefusedCallAtAProvider(t *testing.T) {
	const key = "sk-ant-abcdefghijklmnopqrstuvwxyz"
	for host, recorded := range map[string]bool{"api.anthropic.com": true, "app.test": false} {
		t.Run(host, func(t *testing.T) {
			m, db := newModule(t)
			client, d := startProxy(t, m, func(p *proxy.Module) {
				p.SetInterceptor(interceptFunc(func() *proxy.Decision {
					return &proxy.Decision{Action: proxy.ActionRespond, Status: 400, Body: []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens: Field required"}}`)}
				}))
			})
			req, _ := http.NewRequest("POST", "http://"+host+"/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"Hi"}]}`))
			req.Header.Set("X-Api-Key", key)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if masked := !strings.Contains(string(d.next(t).Payload), key); masked != recorded {
				t.Errorf("key masked: %v, want %v", masked, recorded)
			}
			if recorded {
				if c := onlyCall(t, db); c.Error != "max_tokens: Field required" || c.StatusCode != 400 {
					t.Errorf("error %q, status %d", c.Error, c.StatusCode)
				}
			}
		})
	}
}

func TestDetectAndProvider(t *testing.T) {
	tests := []struct{ url, api, provider string }{
		{"https://api.openai.com:443/v1/chat/completions", "chat", "openai"},
		{"https://api.openai.com/v1/responses", "responses", "openai"},
		{"https://x.openai.azure.com/openai/deployments/gpt-4o/chat/completions?api-version=1", "chat", "azure"},
		{"https://api.groq.com/openai/v1/chat/completions", "chat", "groq"},
		{"https://openrouter.ai/api/v1/chat/completions", "chat", "openrouter"},
		{"https://api.x.ai/v1/chat/completions", "chat", "xai"},
		{"https://notx.ai/v1/chat/completions", "chat", "openai-compatible"},
		{"https://api.anthropic.com/v1/messages?beta=true", "messages", "anthropic"},
		{"https://generativelanguage.googleapis.com/v1beta/models/gemini-2.5-pro:streamGenerateContent", "generate_content", "gemini"},
		{"http://localhost:11434/api/chat", "ollama", "ollama"},
		{"http://localhost:11434/v1/chat/completions", "chat", "ollama"},
		{"http://vllm:8000/v1/chat/completions", "chat", "openai-compatible"},
		{"https://api.anthropic.com/v1/messages/count_tokens", "", ""},
		{"https://api.openai.com/v1/embeddings", "", ""},
		{"https://shop.example/api/responses", "", ""},
	}
	for _, tt := range tests {
		r, _ := http.NewRequest("POST", tt.url, nil)
		name, a := detect(r)
		if name != tt.api {
			t.Errorf("%s: api %q, want %q", tt.url, name, tt.api)
		}
		if a != nil {
			if p := providerOf(name, r.URL); p != tt.provider {
				t.Errorf("%s: provider %q, want %q", tt.url, p, tt.provider)
			}
		}
	}
}

func ptr(n int64) *int64 { return &n }

func TestCost(t *testing.T) {
	read, write, write1h := 0.3, 3.75, 6.0
	own := 0.1
	l := &priceList{
		overrides: []Price{{Model: "local/*", Input: 1, Output: 2}, {Model: "gpt-x", Provider: "azure", Input: 5, Output: 5, CacheRead: &own}},
		models: map[string]Price{
			"anthropic/claude-sonnet-4-5": {Input: 3, Output: 15, CacheRead: &read, CacheWrite: &write, Write1h: &write1h},
			"gemini/pro":                  {Input: 1, Output: 10, LongOver: 200000, Long: &Price{Input: 2, Output: 15}},
			"openai/gpt-x":                {Input: 1, Output: 1},
		},
	}
	tests := []struct {
		name string
		call Call
		want float64 // -1: unknown
	}{
		{"cache", Call{Provider: "anthropic", Model: "claude-sonnet-4-5-20250929",
			Usage: Usage{Input: ptr(1000), Cached: ptr(700), CacheWrite: ptr(200), cacheWrite1h: 50, Output: ptr(60)}},
			(100*3 + 700*0.3 + 150*3.75 + 50*6 + 60*15) / 1e6},
		{"long prompt", Call{Provider: "gemini", Model: "pro", Usage: Usage{Input: ptr(300000), Output: ptr(100)}}, (300000*2 + 100*15) / 1e6},
		{"at the limit", Call{Provider: "gemini", Model: "models/pro", Usage: Usage{Input: ptr(200000), Output: ptr(0)}}, 0.2},
		{"override with *", Call{Provider: "openai-compatible", Model: "local/llama/8b", Usage: Usage{Input: ptr(1e6), Output: ptr(1e6)}}, 3},
		{"override of one provider", Call{Provider: "azure", Model: "gpt-x", Usage: Usage{Input: ptr(1e6), Cached: ptr(1e6), Output: ptr(0)}}, 0.1},
		{"not that provider", Call{Provider: "openai", Model: "gpt-x", Usage: Usage{Input: ptr(1e6), Output: ptr(0)}}, 1},
		{"requested model", Call{Provider: "openai", Model: "alias", RequestModel: "gpt-x", Usage: Usage{Input: ptr(1e6), Output: ptr(0)}}, 1},
		{"unknown model", Call{Provider: "openai", Model: "nope", Usage: Usage{Input: ptr(1), Output: ptr(1)}}, -1},
		{"no usage", Call{Provider: "openai", Model: "gpt-x"}, -1},
		{"other tier", Call{Provider: "openai", Model: "gpt-x", serviceTier: "priority", Usage: Usage{Input: ptr(1), Output: ptr(1)}}, -1},
	}
	for _, tt := range tests {
		got := l.cost(&tt.call)
		switch {
		case tt.want < 0 && got != nil:
			t.Errorf("%s: %v, want unknown", tt.name, *got)
		case tt.want >= 0 && (got == nil || math.Abs(*got-tt.want) > 1e-9):
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestEmbeddedPrices(t *testing.T) {
	l := newPriceList(nil)
	if len(l.models) < 100 {
		t.Fatalf("%d models in the price list", len(l.models))
	}
	for _, m := range [][2]string{{"openai", "gpt-4o-mini"}, {"anthropic", "claude-sonnet-4-5-20250929"}, {"gemini", "gemini-2.5-flash"}} {
		if p, ok := l.find(m[0], m[1]); !ok || p.Input <= 0 || p.Output <= p.Input {
			t.Errorf("%v: %+v %v", m, p, ok)
		}
	}
}

func TestDetail_LongConversationIsBounded(t *testing.T) {
	c := &Call{}
	c.Detail.Messages = []Message{{Role: "system", Parts: []Part{{Type: PartText, Content: "rules"}}}}
	for i := range 100 {
		c.Detail.Messages = append(c.Detail.Messages, Message{Role: "user", Parts: []Part{{Type: PartText, Content: fmt.Sprint(i, " ", strings.Repeat("é", maxPartText))}}})
	}
	c.finalize()
	d := c.Detail
	if d.Messages[0].Role != "system" || d.OmittedMessages == 0 || d.OmittedMessages+len(d.Messages) != 101 {
		t.Fatalf("%d kept, %d omitted", len(d.Messages), d.OmittedMessages)
	}
	last := d.Messages[len(d.Messages)-1].Parts[0]
	if !strings.HasPrefix(last.Content, "99 ") || !last.Truncated || len(last.Content) > maxPartText {
		t.Errorf("last message: %.10s… truncated %v, %d bytes", last.Content, last.Truncated, len(last.Content))
	}
	if b, _ := json.Marshal(d); len(b) > 2*maxDetailText {
		t.Errorf("detail is %d bytes", len(b))
	}
	if !strings.HasPrefix(c.Prompt, "99 ") {
		t.Errorf("prompt %q", c.Prompt)
	}
}

// The key is masked also when the call cannot be read: the server refused
// before it had the whole request, the client left, the reader failed.
func TestProxy_MasksKeyOfUnreadCalls(t *testing.T) {
	const key = "sk-proj-abcdefghijklmnopqrstuvwxyz"
	tests := []struct {
		name, path, request, answer string
		status                      int
		sent                        int // bytes of the request sent before the client leaves; 0: all
		calls                       int
	}{
		{"early refusal", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("x", 12<<20) + `"}]}`,
			`{"error":{"message":"no"}}`, 401, 0, 1},
		{"client left", "/v1/chat/completions", `{"model":"m","messages":[{"role":"user"`, `{}`, 200, 30, 1},
		{"absurd index", "/v1beta/models/g:generateContent", `{"contents":[]}`, `{"candidates":[{"index":1e30,"content":{"parts":[{"text":"x"}]}}]}`, 200, 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, db := newModule(t)
			client, d := startProxy(t, m)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.sent > 0 {
					_, _ = io.Copy(io.Discard, r.Body)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.answer)
			}))
			defer upstream.Close()
			if tt.sent > 0 {
				u, _ := client.Transport.(*http.Transport).Proxy(nil)
				conn, err := net.Dial("tcp", u.Host)
				if err != nil {
					t.Fatal(err)
				}
				fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
					upstream.URL+tt.path, key, len(tt.request)+1000, tt.request[:tt.sent])
				time.Sleep(100 * time.Millisecond)
				conn.Close()
			} else {
				req, _ := http.NewRequest("POST", upstream.URL+tt.path, strings.NewReader(tt.request))
				req.Header.Set("Authorization", "Bearer "+key)
				if resp, err := client.Do(req); err == nil { // the refusal may break the upload
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}
			if dump := string(d.next(t).Payload); strings.Contains(dump, key) || !strings.Contains(dump, "***wxyz") {
				t.Error("the key is not masked in the dump")
			}
			if n := rowCount(t, db); n != tt.calls {
				t.Errorf("%d calls, want %d", n, tt.calls)
			}
		})
	}
}

// Anthropic counts one output token when a stream begins; a cut stream keeps
// that count, which is no price.
func TestProxy_CutStreamHasNoCost(t *testing.T) {
	stream := string(fixture(t, "anthropic.stream.txt"))
	for name, answer := range map[string]string{
		"whole": stream,
		"cut":   stream[:strings.Index(stream, "event: message_delta")],
	} {
		t.Run(name, func(t *testing.T) {
			m, db := newModule(t)
			m.prices = newPriceList([]Price{{Model: "claude-*", Input: 3, Output: 15}})
			client, d := startProxy(t, m)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, answer)
			}))
			resp, err := client.Post(upstream.URL+"/v1/messages", "application/json", bytes.NewReader(fixture(t, "anthropic.request.json")))
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			d.next(t)
			upstream.Close()
			if c := onlyCall(t, db); (c.CostUSD != nil) != (name == "whole") {
				t.Errorf("cost %v, error %q, %s", c.CostUSD, c.Error, usageLine(c.Call))
			}
		})
	}
}

// A small answer that unpacks to a huge one is read up to a limit.
func TestReadAnswer_DecompressedSizeIsBounded(t *testing.T) {
	var z bytes.Buffer
	zw := gzip.NewWriter(&z)
	_, _ = io.WriteString(zw, `data: {"id":"x","pad":"`)
	pad := bytes.Repeat([]byte("a"), 1<<20)
	for range maxDecoded>>20 + 1 {
		_, _ = zw.Write(pad)
	}
	_, _ = io.WriteString(zw, "\"}\n\n")
	_ = zw.Close()
	e := &exchange{name: "chat", api: &openAIChat{}, resHeaders: http.Header{"Content-Encoding": {"gzip"}, "Content-Type": {"text/event-stream"}}}
	e.call.StatusCode = 200
	if e.readAnswer([]chunk{{data: z.Bytes()}}, false); !e.call.Detail.Truncated || !e.call.partial || e.call.ResponseID != "" {
		t.Errorf("truncated %v partial %v id %q", e.call.Detail.Truncated, e.call.partial, e.call.ResponseID)
	}
}

// The key a call was sent with is not in its record either: a provider may
// repeat it in an error, a model in its answer.
func TestProxy_KeyIsNotInTheRecord(t *testing.T) {
	const key = "madeup/key+0123456789=abcdefgh"
	long := strings.Repeat("x", previewRunes-10) + " " + key // the error is cut inside the key
	escaped := url.QueryEscape(key)
	const ask = `{"model":"m-` + key + `","max_tokens":9,"tools":[{"name":"t","description":"` + key + `"}],"messages":[{"role":"user","content":"my key is ` + key + `"}]}`
	sse := func(events ...string) string { return "data: " + strings.Join(events, "\n\ndata: ") + "\n\n" }
	for name, tt := range map[string]struct {
		path, answer, contentType string
		status                    int
	}{
		"error":               {"/v1/messages", `{"error":{"message":"Incorrect API key provided: ` + key + `"}}`, "application/json", 401},
		"long error":          {"/v1/messages", `{"error":{"message":"` + long + `"}}`, "application/json", 401},
		"error, no JSON":      {"/v1/messages", long, "text/plain", 401},
		"error in stream":     {"/v1/messages", sse(`{"type":"error","error":{"message":"` + long + `"}}`), "text/event-stream", 200},
		"escaped in an error": {"/v1/messages", `{"error":{"message":"bad url ?key=` + escaped + `"}}`, "application/json", 401},
		"other fields": {"/v1/chat/completions", `{"id":"` + key + `","model":"` + key + `","choices":[{"finish_reason":"` + key + `","message":{"role":"` + key +
			`","content":"","tool_calls":[{"id":"` + key + `","type":"function","function":{"name":"t","arguments":"{}"}}]}}]}`, "application/json", 200},
		"answer": {"/v1/chat/completions", `{"id":"1","model":"m","choices":[{"message":{"role":"assistant","content":"it is ` + key +
			`","tool_calls":[{"id":"c1","type":"function","function":{"name":"t","arguments":"{\"k\":[\"` + key + `\"]}"}}]}}]}`, "application/json", 200},
		"answer in pieces": {"/v1/chat/completions", sse(`{"id":"1","model":"m","choices":[{"delta":{"content":"it is `+key[:12]+`"}}]}`,
			`{"id":"1","choices":[{"delta":{"content":"`+key[12:]+`"},"finish_reason":"stop"}]}`, "[DONE]"), "text/event-stream", 200},
	} {
		t.Run(name, func(t *testing.T) {
			m, db := newModule(t)
			client, d := startProxy(t, m, func(p *proxy.Module) {
				p.SetInterceptor(interceptFunc(func() *proxy.Decision {
					return &proxy.Decision{Action: proxy.ActionRespond, Status: tt.status, Headers: map[string]string{"Content-Type": tt.contentType}, Body: []byte(tt.answer)}
				}))
			})
			req, _ := http.NewRequest("POST", "http://api.anthropic.com"+tt.path, strings.NewReader(ask))
			req.Header.Set("Authorization", "Bearer "+key)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			d.next(t)
			c := onlyCall(t, db)
			var row strings.Builder
			rows, err := db.Query(`SELECT * FROM genai_calls`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			cols, _ := rows.Columns()
			for rows.Next() {
				values := make([]any, len(cols))
				for i := range values {
					values[i] = new(any)
				}
				if err := rows.Scan(values...); err != nil {
					t.Fatal(err)
				}
				for _, v := range values {
					fmt.Fprintf(&row, "%s\n", *v.(*any))
				}
			}
			if text := row.String(); strings.Contains(text, key[:8]) || !strings.Contains(text, "my key is ***") {
				t.Errorf("the record holds the key: %s", text)
			}
			if tt.status != 200 && c.Error == "" {
				t.Error("no error")
			}
		})
	}
}
