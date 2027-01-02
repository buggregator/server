package luaplugins

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/testport"
	lua "github.com/wippyai/go-lua"
)

// stored keeps the events of the ports.
type stored struct {
	mu   sync.Mutex
	list []payload
}

func (s *stored) HandleIncoming(_ context.Context, inc *event.Incoming) error {
	var p payload
	if err := json.Unmarshal(inc.Payload, &p); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.list = append(s.list, p)
	return nil
}

// wait gives the events once there are n.
func (s *stored) wait(t *testing.T, n int) []payload {
	t.Helper()
	var got []payload
	eventually(t, fmt.Sprintf("%d events", n), func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		got = append([]payload{}, s.list...)
		return len(got) >= n
	})
	if len(got) != n {
		t.Fatalf("%d events, want %d: %+v", len(got), n, got)
	}
	return got
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never: %s", what)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	_, port, _ := net.SplitHostPort(testport.Hold(t))
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// listenModule runs the plugins' ports; %d in a source is the port.
func listenModule(t *testing.T, files map[string]string, set func(p *ports)) (*Module, *stored, int) {
	t.Helper()
	n := freePort(t)
	for name, src := range files {
		files[name] = strings.ReplaceAll(src, "%PORT%", fmt.Sprint(n))
	}
	m, _ := newTestModule(t, files)
	s := &stored{}
	m.SetAddress("127.0.0.1:8000", map[string]int{"http": 8000})
	m.SetEventService(s)
	m.ports.poll = 10 * time.Millisecond
	if set != nil {
		set(m.ports)
	}
	if servers := m.TCPServers(); len(servers) != 1 || servers[0].Starter.Start(context.Background()) != nil {
		t.Fatal("the ports do not start")
	}
	return m, s, n
}

func dial(t *testing.T, port int) *net.TCPConn {
	t.Helper()
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	return c.(*net.TCPConn)
}

func isOpen(port int) bool {
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err == nil {
		c.Close()
	}
	return err == nil
}

// talk sends the parts one by one, ends the sending side and reads all.
func talk(t *testing.T, port int, parts ...string) string {
	t.Helper()
	c := dial(t, port)
	for _, p := range parts {
		if _, err := c.Write([]byte(p)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond) // so the parts arrive apart
	}
	_ = c.CloseWrite()
	b, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func portPlug(message, parse string) string {
	return "return { api = 1, listen = { port = %PORT%, message = " + message + " }, parse = function(msg) " + parse + " end }"
}

const echo = `return { title = msg.number .. ":" .. #msg.bytes, reply = "[" .. msg.bytes .. "]" }`

func TestPortMessages(t *testing.T) {
	long := strings.Repeat("x", 100_000)
	_, postgres, _ := strings.Cut(format, "\nmessage = ")
	postgres, _, _ = strings.Cut(postgres, "\n")
	for _, tt := range []struct {
		name, message string
		parts         []string
		want          string
		failed        string
	}{
		{"lines", `"line"`, []string{"a\r", "\nbb\n\nc", "c"}, "[a][bb][][cc]", ""},
		{"a long line", `"line"`, []string{long + "\n"}, "[" + long + "]", ""},
		{"close", `"close"`, []string{"a\n", "\x00b"}, "[a\n\x00b]", ""},
		{"length", `{ length = 2 }`, []string{"\x00\x01a\x00", "\x02b", "b\x00\x00"}, "[\x00\x01a][\x00\x02bb][\x00\x00]", ""},
		{"length of the whole, low byte first", `{ length = 4, skip = 1, add = -4, little = true }`, []string{"Q\x06\x00\x00\x00hi"}, "[Q\x06\x00\x00\x00hi]", ""},
		{"function", `function(b) local n = string.byte(b) if #b > n then return n + 1 end end`, []string{"\x02a", "b\x01c"}, "[\x02ab][\x01c]", ""},
		{"function that knows before the end", `function(b) return string.byte(b) + 1 end`, []string{"\x03a", "b", "c"}, "[\x03abc]", ""},
		{"PostgreSQL, as in format.md", postgres, []string{"\x00\x00", "\x00\x08\x04\xd2\x16\x2fQ\x00\x00", "\x00\x06hi"}, "[\x00\x00\x00\x08\x04\xd2\x16\x2f][Q\x00\x00\x00\x06hi]", ""},
		{"nothing sent", `"close"`, nil, "", ""},
		{"cut off", `{ length = 1 }`, []string{"\x01a\x05b"}, "[\x01a]", "in the middle of a message"},
		{"negative length", `{ length = 1, add = -4 }`, []string{"\x01a"}, "", "less than nothing"},
		{"huge length", `{ length = 8 }`, []string{"\xff\xff\xff\xff\xff\xff\xff\xff"}, "", "over 1024 KB"},
		{"function fails", `function(b) error("no such protocol") end`, []string{"a"}, "", "no such protocol"},
		{"function says 0", `function(b) return 0 end`, []string{"a"}, "", "how many bytes"},
		{"too long a line", `"line"`, []string{strings.Repeat("x", maxMessage+1)}, "", "over 1024 KB"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, s, n := listenModule(t, map[string]string{"p.lua": portPlug(tt.message, echo)}, nil)
			if got := talk(t, n, tt.parts...); got != tt.want {
				t.Errorf("replies %.200q, want %.200q", got, tt.want)
			}
			events := strings.Count(tt.want, "[")
			if tt.failed != "" {
				events++
			}
			list := s.wait(t, events)
			if tt.failed == "" {
				return
			}
			last := list[events-1]
			if last.Title != "could not read a message" || !strings.Contains(last.Error, tt.failed) || last.Labels[0].Text != "failed" || !strings.Contains(*last.Blocks[0].Text, tt.failed) || len(last.Request.Bytes) == 0 || len(last.Request.Bytes) > maxFailed {
				t.Errorf("failed event = %+v", last)
			}
			eventually(t, "counted", func() bool {
				v := m.list().Plugins[0]
				return v.Failed == 1 && v.LastError != nil && v.LastError.Event != "" && v.LastError.Via == viaPort && v.State == "ok"
			})
		})
	}
}

func TestPortEvent(t *testing.T) {
	_, s, n := listenModule(t, map[string]string{"p.lua": portPlug(`"close"`, `return { title = msg.port .. msg.project, reply = msg.remote }`)}, nil)
	remote := talk(t, n, "\x00\xff")
	talk(t, n, "text")
	list := s.wait(t, 2)
	r := list[0].Request
	if list[0].Plugin != "p" || list[0].Title != fmt.Sprintf("%ddefault", n) || r.Method != "TCP" || r.URI != fmt.Sprintf(":%d", n) || r.Host != remote || !bytes.Equal(r.Bytes, []byte{0, 0xff}) || !strings.Contains(r.Body, "00 ff") {
		t.Errorf("event = %+v", list[0])
	}
	if list[1].Request.Body != "text" {
		t.Errorf("text body = %q", list[1].Request.Body)
	}
}

// What parse returns besides the card.
func TestPortReturns(t *testing.T) {
	_, s, n := listenModule(t, map[string]string{"p.lua": portPlug(`"line"`, `
	  kept = (kept or 0) + 1
	  local b = msg.bytes
	  if b == "nil" then return nil end
	  if b == "quiet" then return { card = false, reply = "quiet " .. kept } end
	  if b == "set" then return { card = false, state = { n = 1, f = 1.0, ["\0\xff"] = { true, "x" }, list = json.decode("[]") } } end
	  if b == "keep" then return { card = false } end
	  if b == "get" then
	    local s = msg.state
	    return { card = false, reply = s and math.type(s.n) .. math.type(s.f) .. s["\0\xff"][2] .. #s["\0\xff"] .. json.encode(s.list) or "none" }
	  end
	  if b == "clear" then return { card = false, state = false } end
	  if b == "big" then return { state = string.rep("a", 65 * 1024) } end
	  if b == "bad" then return { state = print or function() end } end
	  if b == "reply" then return { reply = {} } end
	  if b == "bye" then return { card = false, reply = "bye", close = true } end`)}, nil)
	got := talk(t, n, "nil\nquiet\nquiet\nset\nkeep\nget\nclear\nget\nbig\nbad\nreply\nbye\nquiet\n")
	if want := "quiet 1quiet 1integerfloatx2[]nonebye"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for i, p := range s.wait(t, 3) {
		if want := []string{"state is over 64 KB", "state cannot keep a function", "reply must be text"}[i]; !strings.Contains(*p.Blocks[0].Text, want) {
			t.Errorf("%s, want %s", *p.Blocks[0].Text, want)
		}
	}
}

// A plugin that hangs costs its message and a pause; others go on, and the
// connection stays.
func TestPortHangs(t *testing.T) {
	other := freePort(t)
	m, s, n := listenModule(t, map[string]string{
		"p.lua": portPlug(`"line"`, `if msg.bytes == "hang" then while true do end end return { reply = "ok" }`),
		"q.lua": strings.ReplaceAll(portPlug(`"line"`, `return { reply = "other" }`), "%PORT%", fmt.Sprint(other)),
	}, nil)
	m.workers.limit = 300 * time.Millisecond
	c := dial(t, n)
	fmt.Fprint(c, "hang\n")
	s.wait(t, 1)
	m.workers.limit = 10 * time.Second
	if v, _ := m.get("p", ""); v.State != "paused" || !v.Listen.Open {
		t.Errorf("%+v %+v", v, v.Listen)
	}
	if got := talk(t, other, "a\n"); got != "other" {
		t.Errorf("the other plugin answers %q", got)
	}
	fmt.Fprint(c, "in the pause\n")
	if list := s.wait(t, 3); !strings.Contains(*list[2].Blocks[0].Text, "paused") || string(list[2].Request.Bytes) != "in the pause" {
		t.Errorf("in the pause: %+v", list[2])
	}
	if _, err := m.turn("p", true); err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(c, "a\n")
	b := make([]byte, 2)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "ok" {
		t.Errorf("after the pause %q %v", b, err)
	}
}

func TestPortSilence(t *testing.T) {
	_, s, n := listenModule(t, map[string]string{"p.lua": portPlug(`"line"`, echo)}, func(p *ports) {
		p.idle, p.middle = 300*time.Millisecond, 100*time.Millisecond
	})
	if b, err := io.ReadAll(dial(t, n)); err != nil || len(b) != 0 {
		t.Errorf("silent client: %q %v", b, err)
	}
	c := dial(t, n)
	fmt.Fprint(c, "half")
	if b, err := io.ReadAll(c); err != nil || len(b) != 0 {
		t.Errorf("half a message: %q %v", b, err)
	}
	if p := s.wait(t, 1)[0]; !strings.Contains(*p.Blocks[0].Text, "sent nothing for 100ms") || string(p.Request.Bytes) != "half" {
		t.Errorf("event = %+v", p)
	}
}

func TestPortManyConnections(t *testing.T) {
	m, s, n := listenModule(t, map[string]string{"p.lua": portPlug(`"line"`, echo)}, nil)
	conns := make([]*net.TCPConn, m.ports.maxConns)
	for i := range conns {
		conns[i] = dial(t, n)
	}
	status := func() listenView { return *m.list().Plugins[0].Listen }
	eventually(t, "all connected", func() bool { return status().Connections == len(conns) })
	if b, _ := io.ReadAll(dial(t, n)); len(b) != 0 {
		t.Errorf("one too many got %q", b)
	}
	if v := status(); v.Refused != 1 || v.Connections != len(conns) {
		t.Errorf("%+v", v)
	}
	var wg sync.WaitGroup
	for i, c := range conns {
		wg.Go(func() {
			fmt.Fprintf(c, "%02d\n", i)
			b := make([]byte, 4)
			if _, err := io.ReadFull(c, b); err != nil || string(b) != fmt.Sprintf("[%02d]", i) {
				t.Errorf("%d: %q %v", i, b, err)
			}
			c.Close()
		})
	}
	wg.Wait()
	s.wait(t, len(conns))
	eventually(t, "all gone", func() bool { return status().Connections == 0 })
}

func TestPortTaken(t *testing.T) {
	ln, err := net.Listen("tcp", testport.Hold(t))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	at := func(n int) string {
		return strings.ReplaceAll(portPlug(`"line"`, echo), "%PORT%", fmt.Sprint(n))
	}
	m, _, n := listenModule(t, map[string]string{
		"a.lua": portPlug(`"line"`, echo), "b.lua": portPlug(`"line"`, `return { reply = "b" }`),
		"own.lua": at(8000), "taken.lua": at(ln.Addr().(*net.TCPAddr).Port),
	}, func(p *ports) { p.retry = 10 * time.Millisecond })
	for name, w := range map[string][3]string{ // error, reason, by
		"a": {}, "b": {"taken by the plugin a", "plugin", "a"}, "own": {"one of the server's own (http)", "server", "http"}, "taken": {"cannot be opened", "taken", ""},
	} {
		v, _ := m.get(name, "")
		want := w[0]
		if v.Listen.Open != (want == "") || (v.State == "error") != (want != "") || !strings.Contains(v.Error, want) || v.Listen.Reason != w[1] || v.Listen.By != w[2] {
			t.Errorf("%s: %s %q %+v", name, v.State, v.Error, v.Listen)
		}
	}
	ln.Close()
	eventually(t, "the port is free again", func() bool {
		v, _ := m.get("taken", "")
		return v.State == "ok" && v.Listen.Open && v.Listen.Reason == ""
	})
	if _, err := m.turn("a", false); err != nil {
		t.Fatal(err)
	}
	if got := talk(t, n, "x\n"); got != "b" {
		t.Errorf("b answers %q", got)
	}
}

// The port is open exactly while the plugin is there, on and loads.
func TestPortFollowsPlugin(t *testing.T) {
	m, s, n := listenModule(t, map[string]string{"p.lua": portPlug(`"line"`, echo)}, nil)
	src := strings.ReplaceAll(portPlug(`"line"`, echo), "%PORT%", fmt.Sprint(n))
	closed := func(what string, c *net.TCPConn) {
		t.Helper()
		if isOpen(n) || m.Listens(n) {
			t.Errorf("%s: the port is open", what)
		}
		if _, err := c.Read(make([]byte, 1)); err == nil || strings.Contains(err.Error(), "timeout") {
			t.Errorf("%s: the connection lives: %v", what, err)
		}
	}
	connect := func() *net.TCPConn {
		c := dial(t, n)
		fmt.Fprint(c, "a\nhalf")
		if _, err := io.ReadFull(c, make([]byte, 3)); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := connect()
	if !m.Listens(n) || m.Listens(n+1) {
		t.Error("whose port it is, is not known")
	}
	if v, err := m.turn("p", false); err != nil || v.Listen.Open {
		t.Fatalf("%+v %v", v, err)
	}
	closed("off", c)
	if v, err := m.turn("p", true); err != nil || !v.Listen.Open {
		t.Fatalf("%+v %v", v, err)
	}
	c = connect()
	writePlugin(t, m.folder.dir, "p.lua", "return {")
	eventually(t, "a broken file closes the port", func() bool { return !isOpen(n) })
	closed("broken", c)
	if v, err := m.save(context.Background(), saveInput{Name: "p", Source: src, Overwrite: true}); err != nil || !v.Listen.Open {
		t.Fatalf("saved: %+v %v", v, err)
	}
	c = connect()
	if err := m.remove("p"); err != nil {
		t.Fatal(err)
	}
	closed("deleted", c)
	if _, err := m.save(context.Background(), saveInput{Name: "p", Source: src}); err != nil {
		t.Fatal(err)
	}
	c = connect()
	m.Close()
	closed("server stopped", c)
	s.wait(t, 4) // half a message the server itself cut off is no event
}

// A reply nobody reads ends the connection.
func TestPortReplyNotRead(t *testing.T) {
	m, _, n := listenModule(t, map[string]string{"p.lua": portPlug(`"line"`, `return { card = false, reply = string.rep("a", 1024 * 1024) }`)},
		func(p *ports) { p.write = 100 * time.Millisecond })
	c := dial(t, n)
	go func() {
		for range 100 {
			if _, err := fmt.Fprint(c, "a\n"); err != nil {
				return
			}
		}
	}()
	eventually(t, "connected", func() bool { return m.list().Plugins[0].Listen.Connections == 1 })
	eventually(t, "closed", func() bool { return m.list().Plugins[0].Listen.Connections == 0 })
}

func TestListenErrors(t *testing.T) {
	m, _ := newTestModule(t, nil)
	for src, want := range map[string]string{
		`listen = 1`:                                                      "must be a table",
		`listen = { message = "line" }`:                                   "listen.port",
		`listen = { port = 70000, message = "line" }`:                     "listen.port",
		`listen = { port = 1 }`:                                           "listen.message",
		`listen = { port = 1, message = "lines" }`:                        "listen.message",
		`listen = { port = 1, message = {} }`:                             "listen.message.length",
		`listen = { port = 1, message = { length = 3 } }`:                 "1, 2, 4 or 8",
		`listen = { port = 1, message = { length = 1, more = 1 } }`:       "listen.message.more is not known",
		`listen = { port = 1, message = "line", udp = true }`:             "listen.udp is not known",
		`listen = { port = 1, message = "line" }, match = function() end`: "listen goes without match",
	} {
		if res := m.folder.check("p", "return { api = 1, "+src+", parse = function() end }"); !strings.Contains(res.Error, want) {
			t.Errorf("%s: %q, want %q", src, res.Error, want)
		}
	}
}

func TestStateUnreadable(t *testing.T) {
	j := luaJSON{list: &lua.LTable{}}
	for _, b := range []string{"x", "s\x05a", "i1", "{s\x01a", "{s\x01at", "tt", "s\xff\xff\xff\xff\xff\xff\xff\xff\xff\x01"} {
		if v, err := j.decodeState([]byte(b)); err == nil {
			t.Errorf("%q is read as %v", b, v)
		}
	}
	self := &lua.LTable{Metatable: lua.LNil}
	self.RawSetString("a", self)
	if _, err := j.encodeState(nil, self, 0); err == nil {
		t.Error("a table in itself is kept")
	}
}

// A plugin's answer to a caught HTTP request.
func TestHTTPReply(t *testing.T) {
	for _, tt := range []struct{ name, reply, want string }{
		{"none", `nil`, ""},
		{"defaults", `{}`, "200 application/json  "},
		{"all", `{ status = 201, headers = { ["x-id"] = 7, ["content-type"] = "text/plain" }, body = "a\0\xff" }`, "201 text/plain 7 a\x00\xff"},
		{"own header", `{ headers = { ["content-length"] = "1" } }`, "error Content-Length is set by the server"},
		{"cookie", `{ headers = { ["set-cookie"] = "a=1" } }`, "error Set-Cookie"},
		{"split header", `{ headers = { a = "b\r\nc: d" } }`, "error reply.headers"},
		{"bad name", `{ headers = { ["a b"] = "c" } }`, "error reply.headers"},
		{"status", `{ status = 100 }`, "error reply.status"},
		{"table body", `{ body = {} }`, "error json.encode"},
		{"text", `"ok"`, "error must be a table"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := newTestModule(t, map[string]string{"p.lua": plug(`return { title = "t", reply = ` + tt.reply + ` }`)})
			inc, p := handle(t, m, `{}`)
			if want, bad := strings.CutPrefix(tt.want, "error "); bad {
				if msg := fmt.Sprint(p["plugin_error"]); inc.Type != "http-dump" || inc.Respond != nil || !strings.Contains(msg, want) {
					t.Errorf("%s %s, want %s", inc.Type, msg, want)
				}
				return
			}
			got := ""
			if inc.Respond != nil {
				w := httptest.NewRecorder()
				inc.Respond(w)
				h := w.Result().Header
				got = fmt.Sprintf("%d %s %s %s", w.Code, h.Get("Content-Type"), h.Get("X-Id"), w.Body)
				if h.Get("Content-Security-Policy") != "sandbox" {
					t.Error("no protection headers")
				}
			}
			if inc.Type != Type || got != tt.want {
				t.Errorf("%s %q, want %q", inc.Type, got, tt.want)
			}
		})
	}
}

// A try-out of a plugin with a port cuts and answers as the port does.
func TestTryPort(t *testing.T) {
	const parse = `
	  if msg.bytes == "error" then error("oops") end
	  if msg.bytes == "hang" then while true do end end
	  local n = (msg.state or 0) + 1
	  return { title = n .. msg.remote .. msg.port .. msg.project, reply = "[" .. msg.bytes .. "]", state = n, close = msg.bytes == "bye", x = 1 }`
	m, s, n := listenModule(t, map[string]string{"p.lua": portPlug(`{ length = 1 }`, `error("no such command")`)}, nil)
	talk(t, n, "\x02a\xff")
	s.wait(t, 1)
	failed := s.list[0]
	raw, _ := json.Marshal(failed)
	m.RegisterRoutes(nil, &events{list: []event.Event{
		{UUID: "dump", Type: "http-dump", Payload: []byte(`{"request":{"method":"POST","uri":"/","body":"{}"}}`)},
		{UUID: "port", Type: Type, Payload: raw},
	}})
	line, length := portPlug(`"line"`, parse), portPlug(`{ length = 1 }`, parse)
	requests := plug(`return { reply = { status = 202, body = "x" }, state = 1 }`)
	card := func(n int) string { return fmt.Sprintf("%d127.0.0.1:500005140default", n) }
	for _, tt := range []struct {
		name string
		in   tryInput
		code int
		want string // title|reply|error of each message, then /error/rest/warnings, or the refusal
	}{
		{"text", tryInput{Source: line, Text: "a\r\nb"}, 200, card(1) + "|[a]| " + card(2) + "|[b]| ///"},
		{"hex", tryInput{Source: length, Hex: "01 61\n0162"}, 200, card(1) + "|[\x01a]| " + card(2) + "|[\x01b]| ///"},
		{"base64", tryInput{Source: length, Bytes: "Af8="}, 200, card(1) + "|[\x01\xff]| ///"},
		{"an error, then on", tryInput{Source: line, Text: "a\nerror\nb"}, 200, card(1) + "|[a]| ||plugin.lua:2: oops " + card(2) + "|[b]| ///"},
		{"half a message", tryInput{Source: length, Hex: "0161 05 62"}, 200, card(1) + "|[\x01a]| /the client closed the connection in the middle of a message/\x05b/"},
		{"cutting fails", tryInput{Source: portPlug(`function(b) error("no such protocol") end`, parse), Text: "a"}, 200, "/plugin.lua:1: no such protocol/a/"},
		{"closes", tryInput{Source: line, Text: "bye\nb"}, 200, card(1) + "|[bye]| //b/the plugin closed the connection before the last bytes"},
		{"hangs", tryInput{Source: line, Text: "hang\nb"}, 200, "||ran longer than 300ms //b/the messages after the one that ended the plugin's process were not run"},
		{"many", tryInput{Source: portPlug(`"line"`, ``), Text: strings.Repeat("\n", maxTried) + "b"}, 200, strings.Repeat("|| ", maxTried) + "//b/only the first 20 messages were run"},
		{"does not load", tryInput{Source: "return {", Text: "a"}, 200, "/plugin.lua"},
		{"a failed event", tryInput{Source: portPlug(`{ length = 1 }`, `return { title = msg.remote, reply = msg.bytes }`), Event: "port"}, 200, failed.Request.Host + "|\x02a\xff| ///"},
		{"saved", tryInput{Name: "p", Event: "port"}, 200, "||p.lua:1: no such command ///"},

		{"an event without a message", tryInput{Name: "p", Event: "dump"}, 422, "holds no message of a port"},
		{"a message for requests", tryInput{Source: requests, Event: "port"}, 422, "has no listen"},
		{"bytes for requests", tryInput{Source: requests, Text: "{}"}, 422, "for a plugin with listen"},
		{"bad hex", tryInput{Name: "p", Hex: "0g"}, 422, "hex is not readable"},
		{"bad base64", tryInput{Name: "p", Bytes: "?"}, 422, "not base64"},
		{"nothing", tryInput{Name: "p"}, 422, "give one of"},
		{"two", tryInput{Name: "p", Text: "a", Event: "port"}, 422, "give one of"},
		{"too much", tryInput{Name: "p", Text: strings.Repeat("a", maxMessage+1)}, 422, "over 1024 KB"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "hangs" {
				m.workers.limit = 300 * time.Millisecond
				defer func() { m.workers.limit = 10 * time.Second }()
			}
			tt.in.Source = strings.ReplaceAll(tt.in.Source, "%PORT%", "5140")
			body, _ := json.Marshal(tt.in)
			w := httptest.NewRecorder()
			mux := http.NewServeMux()
			m.RegisterProtectedRoutes(mux, func(h http.Handler) http.Handler { return h })
			mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/plugins/try", bytes.NewReader(body)))
			if w.Code != tt.code {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			if tt.code != 200 {
				if !strings.Contains(w.Body.String(), tt.want) {
					t.Errorf("%s, want %s", w.Body, tt.want)
				}
				return
			}
			var out tryResult
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, one := range out.Messages {
				title := ""
				if one.Card != nil {
					title = one.Card.Title
				}
				got += title + "|" + string(one.Reply) + "|" + one.Error + " "
			}
			got += "/" + out.Error + "/" + string(out.Rest) + "/" + strings.Join(out.Warnings, ",")
			if ok := got == tt.want || tt.name == "does not load" && strings.HasPrefix(got, tt.want); !ok || out.Taken != (len(out.Messages) > 0) {
				t.Errorf("got  %q\nwant %q", got, tt.want)
			}
		})
	}
	if code, out := api(t, m, "POST", "/api/plugins/try", `{"source":`+fmt.Sprintf("%q", requests)+`,"event":"dump"}`); code != 200 || fmt.Sprint(out["reply"]) != "map[body:x headers:map[Content-Type:application/json] status:202]" || fmt.Sprint(out["warnings"]) != "[state is not known and does nothing]" || out["messages"] != nil {
		t.Errorf("%d %v", code, out)
	}
	s.wait(t, 1) // nothing is stored
	if v := m.list().Plugins[0]; v.Failed != 1 || v.Listen.Connections != 0 {
		t.Errorf("a try-out counts: %+v", v)
	}
}

// An agent reads bytes as text, or as a hex dump.
func TestTryReadable(t *testing.T) {
	out := tryResult{Rest: []byte("b"), Messages: []tryMessage{{Bytes: []byte("PING\r\n"), Reply: []byte{0, 0xff}}, {}}}
	out.readable()
	b, _ := json.Marshal(out)
	if got := string(b); !strings.Contains(got, `"bytes_text":"PING\r\n"`) || !strings.Contains(got, `"reply_text":"00000000  00 ff`) || !strings.Contains(got, `"rest_text":"b"`) || strings.Contains(got, `"bytes":`) || strings.Contains(got, `"reply":`) || strings.Contains(got, `"rest":`) {
		t.Error(got)
	}
}

// In a container the person must publish the port.
func TestPortInContainer(t *testing.T) {
	m, _, n := listenModule(t, map[string]string{}, nil)
	src := strings.ReplaceAll(portPlug(`"line"`, echo), "%PORT%", fmt.Sprint(n))
	for _, in := range []bool{false, true} {
		m.SetContainer(in)
		v, err := m.save(t.Context(), saveInput{Name: "p", Source: src, Overwrite: true})
		if err != nil || strings.Contains(v.Note, fmt.Sprintf("-p %d:%d", n, n)) != in || m.list().Container != in {
			t.Errorf("container %v: %q %v", in, v.Note, err)
		}
		if v, err := m.save(t.Context(), saveInput{Name: "q", Source: plug(`return {}`), Overwrite: true}); err != nil || strings.Contains(v.Note, "-p ") {
			t.Errorf("without a port: %q %v", v.Note, err)
		}
	}
}

func TestPortExamples(t *testing.T) {
	files := map[string]string{}
	for _, name := range []string{"syslog.lua", "redis.lua"} {
		b, err := os.ReadFile(filepath.Join("../../examples/plugins", name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(b)
	}
	sys, red := freePort(t), freePort(t)
	files["syslog.lua"] = strings.Replace(files["syslog.lua"], "port = 5140", fmt.Sprintf("port = %d", sys), 1)
	files["redis.lua"] = strings.Replace(files["redis.lua"], "port = 6390", fmt.Sprintf("port = %d", red), 1)
	_, s, _ := listenModule(t, files, nil)

	talk(t, sys, `<11>1 2026-12-29T20:00:00.000000+04:00 host shop 42 - [timeQuality tzKnown="1" note="a \"b\" ]"][x@1] payment failed`+"\n", "<14>1 - h app - - - \n", "hello\n")
	list := s.wait(t, 3)
	if p := list[0]; p.Title != "payment failed" || p.Labels[0].Text != "error" || p.Blocks[1].Items[4].Value != "user" || fmt.Sprint(p.Blocks[2].Items) != `[{tzKnown 1} {note a \"b\" ]}]` {
		t.Errorf("syslog: %+v", p)
	}
	if list[1].Title != "app" || !strings.Contains(*list[2].Blocks[0].Text, "not an RFC 5424 message") {
		t.Errorf("syslog: %+v", list[1:])
	}

	got := talk(t, red, "*1\r\n$4\r\nPING\r\n*3\r\n$3\r\nSET\r\n$1\r\na\r\n$4\r\n\x00\r\n", "\xff\r\n*2\r\n$3\r\nGET\r\n$1\r\na\r\n*2\r\n$3\r\nDEL\r\n$1\r\na\r\n*2\r\n$3\r\nGET\r\n$1\r\na\r\n*1\r\n$5\r\nHELLO\r\n")
	if want := "+PONG\r\n+OK\r\n$4\r\n\x00\r\n\xff\r\n:1\r\n$-1\r\n-ERR "; !strings.HasPrefix(got, want) {
		t.Errorf("redis: %q", got)
	}
	if list = s.wait(t, 9); list[4].Title != "SET a" || list[8].Labels[0].Text != "error" {
		t.Errorf("redis: %+v", list[3:])
	}
}

// The examples that stand in for a service; the bytes are those of real
// clients: predis 3.9 and phpredis 6.3 for Redis, php8-smpp 0.1 and smpplib 2.2
// for SMPP.
func TestStandInExamples(t *testing.T) {
	files := map[string]string{}
	port := map[string]int{"redis-answers.lua": 6391, "smpp.lua": 2775}
	for name, usual := range port {
		b, err := os.ReadFile(filepath.Join("../../examples/plugins", name))
		if err != nil {
			t.Fatal(err)
		}
		port[name] = freePort(t)
		files[name] = strings.Replace(string(b), fmt.Sprintf("port = %d", usual), fmt.Sprintf("port = %d", port[name]), 1)
	}
	_, s, _ := listenModule(t, files, nil)

	command := func(words ...string) string {
		out := fmt.Sprintf("*%d\r\n", len(words))
		for _, w := range words {
			out += fmt.Sprintf("$%d\r\n%s\r\n", len(w), w)
		}
		return out
	}
	// A second connection stays open and gets its answers in between.
	other := dial(t, port["redis-answers.lua"])
	ask := func(words ...string) string {
		t.Helper()
		if _, err := other.Write([]byte(command(words...))); err != nil {
			t.Fatal(err)
		}
		_ = other.SetReadDeadline(time.Now().Add(10 * time.Second))
		b := make([]byte, 1024)
		n, err := other.Read(b)
		if err != nil {
			t.Fatal(err)
		}
		return string(b[:n])
	}
	if got := ask("SELECT", "1"); got != "+OK\r\n" {
		t.Errorf("select: %q", got)
	}
	got := talk(t, port["redis-answers.lua"],
		command("HELLO", "3")+command("CLIENT", "SETINFO", "LIB-NAME", "predis")+command("SET", "a", "1")+command("GET", "a")+
			command("GET", "product:7:name")+command("MGET", "product:7:stock", "user:42")+command("GET", "user:42")+
			command("EXISTS", "session:abc", "no")+command("INCR", "a"))
	if want := "-NOPROTO unsupported protocol version\r\n+OK\r\n+OK\r\n$-1\r\n$8\r\nBlue mug\r\n*2\r\n$1\r\n3\r\n$-1\r\n-WRONGTYPE "; !strings.HasPrefix(got, want) {
		t.Errorf("redis: %q", got)
	}
	if !strings.HasSuffix(got, "\r\n:1\r\n-ERR no answer for INCR in this stand-in for Redis\r\n") {
		t.Errorf("redis: %q", got)
	}
	if got := ask("HGETALL", "user:42"); got != "*4\r\n$4\r\ncity\r\n$6\r\nLondon\r\n$4\r\nname\r\n$3\r\nAda\r\n" {
		t.Errorf("hash: %q", got)
	}
	list := s.wait(t, 11)
	if p := list[5]; p.Title != "GET product:7:name" || p.Labels[0].Text != "ok" || list[4].Labels[0].Text != "no such key" || list[9].Labels[0].Text != "error" {
		t.Errorf("redis: %+v", list)
	}

	if got := ask("SET", "page", strings.Repeat("é", 300_000)); got != "+OK\r\n" {
		t.Errorf("a long value: %q", got)
	}
	s.wait(t, 12)

	pdu := func(command, sequence uint32, body string) string {
		b := binary.BigEndian.AppendUint32(nil, uint32(16+len(body)))
		b = binary.BigEndian.AppendUint32(b, command)
		b = binary.BigEndian.AppendUint32(b, 0)
		return string(binary.BigEndian.AppendUint32(b, sequence)) + body
	}
	sms := func(sequence uint32, to string, class, coding byte, text, rest string) string {
		return pdu(4, sequence, "\x00\x05\x00Shop\x00\x01\x01"+to+"\x00"+string([]byte{class, 0, 0, 0, 0, 1, 0, coding, 0, byte(len(text))})+text+rest)
	}
	got = talk(t, port["smpp.lua"],
		pdu(9, 1, "shop\x00secret\x00WWW\x00\x34\x00\x00\x00"),
		sms(2, "4512345678", 0, 0, "10\x1b\x65 \x00", ""), // the escape code, then @ as a zero byte
		sms(3, "4500000000", 0, 0, "no", ""),
		// UCS-2 with a pair of units for one sign; a zero byte after the text, then the optional fields of a part
		sms(4, "4512345678", 0, 8, "\x04\x1f\xd8\x3d\xdc\x4d", "\x00\x02\x0c\x00\x02\x00\x07\x02\x0e\x00\x01\x02\x02\x0f\x00\x01\x01"),
		sms(5, "4512345678", 0x40, 0, "\x05\x00\x03\x07\x02\x02rest", ""),
		sms(9, "4512345678", 0, 0x18, "\x04\x1f", "\x02\x0e\x00\x00\x02\x0f\x00\x01\x01"), // flash, and a part of nothing
		pdu(0x15, 6, ""), pdu(3, 7, "x\x00"), pdu(6, 8, ""))
	var answers []string
	for len(got) >= 16 {
		n := int(binary.BigEndian.Uint32([]byte(got)))
		if n < 16 || n > len(got) {
			t.Fatalf("smpp: %q", got)
		}
		answers = append(answers, fmt.Sprintf("%x %d %d", got[4:8], got[11], got[15]))
		got = got[n:]
	}
	if want := "80000009 0 1,80000004 0 2,80000004 11 3,80000004 0 4,80000004 0 5,80000004 0 9,80000015 0 6,80000000 3 7,80000006 0 8"; strings.Join(answers, ",") != want {
		t.Errorf("smpp: %v", answers)
	}
	list = s.wait(t, 18)[12:]
	for i, want := range []string{"10€ @ accepted", "no refused", "П👍 accepted part 1 of 2", "rest accepted part 2 of 2", "П accepted"} {
		p := list[i]
		have := *p.Blocks[0].Text
		for _, l := range p.Labels {
			have += " " + l.Text
		}
		if have != want {
			t.Errorf("sms %d: %q, want %q", i, have, want)
		}
	}
	if list[5].Title != "Unknown command 0x00000003" {
		t.Errorf("smpp: %+v", list[5])
	}
}
