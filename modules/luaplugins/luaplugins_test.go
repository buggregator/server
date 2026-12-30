package luaplugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/modules/httpdumps"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The test binary is its own plugin process.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == WorkerArg {
		_ = RunWorker(os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

func newTestModule(t *testing.T, files map[string]string) (*Module, string) {
	t.Helper()
	dir := t.TempDir()
	for name, src := range files {
		writePlugin(t, dir, name, src)
	}
	m := New(dir, httpdumps.New(nil, nil).HTTPHandler())
	m.workers.limit = 10 * time.Second // a busy machine is no failure of a plugin
	t.Cleanup(m.Close)
	return m, dir
}

func writePlugin(t *testing.T, dir, name, src string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
}

func handle(t *testing.T, m *Module, body string) (*event.Incoming, map[string]any) {
	t.Helper()
	r := httptest.NewRequest("POST", "/hook?a=1", strings.NewReader(body))
	r.Header.Set("X-Kind", "test")
	r.Header.Set("Content-Type", "application/json")
	h := m.HTTPHandler()
	if !h.Match(r) {
		t.Fatal("not matched")
	}
	inc, err := h.Handle(r)
	if err != nil {
		t.Fatal(err)
	}
	if inc == nil {
		// The HTTP dump behind it still gets the whole body.
		if rest, _ := io.ReadAll(r.Body); string(rest) != body {
			t.Errorf("body left = %q", rest)
		}
		return nil, nil
	}
	var p map[string]any
	if err := json.Unmarshal(inc.Payload, &p); err != nil {
		t.Fatal(err)
	}
	return inc, p
}

// plug is a plugin that takes everything and whose parse has the given body.
func plug(parse string) string {
	return "return { api = 1, match = function(req) return true end, parse = function(req) " + parse + " end }"
}

func TestCard(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"shop.lua": `return {
	  api = 1,
	  match = function(req) return req.method == "POST" and req.path == "/hook" and req.query.a == "1" and req.headers["x-kind"] == "test" and req.project == "default" end,
	  parse = function(req)
	    local b = req.body
	    return { title = b.kind, labels = { "plain", { text = b.live, color = "green" } }, blocks = {
	      { type = "text", title = "T", text = "a\n<b>" },
	      { type = "labels", labels = { 7 } },
	      { type = "keyvalue", items = { { "sum", b.sum }, { "none", b.none }, { "big", b.big } } },
	      { type = "table", columns = { "A", "B", "C" }, rows = { { 1, nil, 2.5 } } },
	      { type = "code", language = "json", code = json.encode(b.meta) },
	    } }
	  end }`})
	inc, _ := handle(t, m, `{"kind":"paid","live":true,"sum":2000,"none":null,"big":18446744073709551616,"meta":{"z":[],"a":{},"l":[1,null,"<x>"]}}`)
	if inc == nil || inc.Type != Type {
		t.Fatalf("incoming = %+v", inc)
	}
	preview, err := previewMapper{}.ToPreview(inc.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	_ = json.Unmarshal(preview, &got)
	_ = json.Unmarshal([]byte(`{"plugin":"shop","title":"paid",
	  "labels":[{"text":"plain","color":"gray"},{"text":"true","color":"green"}],
	  "blocks":[
	    {"type":"text","title":"T","text":"a\n<b>"},
	    {"type":"labels","labels":[{"text":"7","color":"gray"}]},
	    {"type":"keyvalue","items":[{"key":"sum","value":"2000"},{"key":"none","value":""},{"key":"big","value":"18446744073709551616"}]},
	    {"type":"table","columns":["A","B","C"],"rows":[["1","","2.5"]]},
	    {"type":"code","language":"json","code":"{\n  \"a\": {},\n  \"l\": [\n    1,\n    null,\n    \"<x>\"\n  ],\n  \"z\": []\n}"}
	  ]}`), &want)
	g, _ := json.MarshalIndent(got, "", " ")
	w, _ := json.MarshalIndent(want, "", " ")
	if string(g) != string(w) {
		t.Errorf("card:\n%s\nwant:\n%s", g, w)
	}
}

func TestNotTaken(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"no.lua": `return { api = 1, match = function(req) return req.body.x == 1 end, parse = function() end }`})
	for name, body := range map[string]string{
		"no match": `{"x":2}`, "not JSON": `x=1`, "broken JSON": `{"x":`, "a scalar": `1`,
		"too large": `{"x":1,"y":"` + strings.Repeat("a", maxBody) + `"}`,
	} {
		if name == "too large" {
			r := httptest.NewRequest("POST", "/", strings.NewReader(body))
			if r.ContentLength = maxReport + 1; m.HTTPHandler().Match(r) {
				t.Error("a too large body is matched")
			}
			r.ContentLength = -1 // chunked: the size shows only while reading
			if inc, _ := m.HTTPHandler().Handle(r); inc != nil {
				t.Error("a too large body is taken")
			}
			if rest, _ := io.ReadAll(r.Body); string(rest) != body {
				t.Errorf("%d of %d bytes left", len(rest), len(body))
			}
			continue
		}
		if inc, _ := handle(t, m, body); inc != nil {
			t.Errorf("%s: taken as %s", name, inc.Type)
		}
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-Buggregator-Detected-Type", "http-dump")
	if m.HTTPHandler().Match(r) {
		t.Error("a request with a named type is matched")
	}
}

// Whatever a plugin does with a request it took, the event stays an HTTP dump
// that names the reason, and the next event is served.
func TestFailures(t *testing.T) {
	for _, tt := range []struct{ name, src, want string }{
		{"match error after takes", `return { api = 1, takes = { method = "POST" }, match = function(req) return req.body.a.b end, parse = function() end }`, "p.lua:1:"},
		{"parse error", plug(`error("boom")`), "boom"},
		{"no card", plug(``), "parse must return a table"},
		{"unknown block", plug(`return { blocks = { { type = "html" } } }`), `blocks[1].type "html"`},
		{"table for text", plug(`return { title = {} }`), "title must be text"},
		{"bad color", plug(`return { labels = { { text = "a", color = "pink" } } }`), "color must be one of"},
		{"too many rows", plug(`local r = {} for i = 1, 501 do r[i] = { 1 } end return { blocks = { { type = "table", columns = { "a" }, rows = r } } }`), "at most 500"},
		{"too much text", plug(`return { blocks = { { type = "text", text = string.rep("a", 600000) } } }`), "over 512 KB"},
		{"endless loop", plug(`while true do end`), "ran longer than"},
		{"endless loop in pcall", plug(`while true do pcall(function() while true do end end) end`), "ran longer than"},
		{"hard pattern", plug(`return { title = string.find(string.rep("a", 60), string.rep("a-", 30) .. "b") }`), "pattern too complex"},
		{"table growth", plug(`local t = {} while true do t[#t + 1] = { #t } end`), "128 MB"},
		{"string growth", plug(`local s = "aaaaaaaa" while true do s = s .. s end`), "128 MB"},
		{"one huge string", plug(`return { title = string.rep("a", 2000000000) }`), "128 MB"},
		{"endless recursion", plug(`local function f() return 1 + f() end return f()`), "stack overflow"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, dir := newTestModule(t, map[string]string{"p.lua": tt.src})
			if tt.want == "ran longer than" {
				m.folder.current() // loaded with the long cap
				m.workers.limit = 300 * time.Millisecond
			}
			inc, p := handle(t, m, `{"x":1}`)
			m.workers.limit = 10 * time.Second
			if inc == nil || inc.Type != "http-dump" {
				t.Fatalf("not an HTTP dump: %+v", inc)
			}
			if body := p["request"].(map[string]any)["body"]; body != `{"x":1}` {
				t.Errorf("dump body = %v", body)
			}
			e, _ := p["plugin_error"].(map[string]any)
			if msg, _ := e["message"].(string); !strings.Contains(msg, tt.want) || e["plugin"] != "p" {
				t.Errorf("plugin_error = %v, want %q of p", e, tt.want)
			}
			v := m.list().Plugins[0]
			killed := tt.want == "ran longer than" || tt.want == "128 MB"
			if (v.State == "paused") != killed || (v.Process == "asleep") != killed || v.Failed != 1 || v.Taken != 0 || v.LastError == nil || v.LastError.Event != inc.UUID || v.LastError.Via != viaHTTP || v.LastError.Message != e["message"] {
				t.Errorf("listed as %+v, last error %+v", v, v.LastError)
			}

			// A fixed file works at once, without a restart.
			writePlugin(t, dir, "p.lua", plug(`return { title = "fixed again" }`))
			if inc, p := handle(t, m, `{"x":1}`); inc == nil || inc.Type != Type || p["title"] != "fixed again" {
				t.Errorf("after the fix: %s %v", inc.Type, p)
			}
			if v := m.list().Plugins[0]; v.Failed != 1 || v.Taken != 1 || v.LastError != nil || v.LastTakenAt == nil {
				t.Errorf("after the fix listed as %+v", v)
			}
		})
	}
}

// A file that cannot be used, or a match that fails on a request nobody said
// is the plugin's, shows in the list only; the next plugin is still asked.
func TestFailuresNotOnEvents(t *testing.T) {
	const def = `match = function() return true end, parse = function() end`
	for _, tt := range []struct{ name, src, state, want string }{
		{"syntax", `return {`, "error", "p.lua"},
		{"no table", `return 1`, "error", "must return a table"},
		{"endless start", `while true do end`, "error", "ran longer than"},
		{"no api", `return { ` + def + ` }`, "error", "write api = 1"},
		{"api not a number", `return { api = "1", ` + def + ` }`, "error", "api must be 1"},
		{"newer api", `return { api = 2, blocks = {} }`, "error", "needs a newer Buggregator"},
		{"no parse", `return { api = 1, match = function() end }`, "error", "parse must be a function"},
		{"nothing taken", `return { api = 1, takes = {}, parse = function() end }`, "error", "say what the plugin takes"},
		{"unknown in takes", `return { api = 1, takes = { host = "x" }, ` + def + ` }`, "error", "takes.host is not known"},
		{"bad path", `return { api = 1, takes = { path = "/a/*/b" }, ` + def + ` }`, "error", "takes.path * is allowed only as the last"},
		{"bad method", `return { api = 1, takes = { method = { "POST" } }, ` + def + ` }`, "error", "takes.method must be"},
		{"header false", `return { api = 1, takes = { headers = { a = false } }, ` + def + ` }`, "error", `"a" must be true or the exact value`},
		{"header list", `return { api = 1, takes = { headers = { "a" } }, ` + def + ` }`, "error", "a key must be a name"},
		{"body path", `return { api = 1, takes = { body = { ["a..b"] = true } }, ` + def + ` }`, "error", "a key must be a name"},
		{"match error", `return { api = 1, match = function(req) return req.body.a.b end, parse = function() end }`, "ok", "p.lua:1:"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, dir := newTestModule(t, map[string]string{"p.lua": tt.src})
			if tt.want == "ran longer than" {
				m.workers.limit = 300 * time.Millisecond
				m.folder.current()
				m.workers.limit = 10 * time.Second
			}
			if inc, _ := handle(t, m, `{"x":1}`); inc != nil {
				t.Errorf("taken as %s", inc.Type)
			}
			v := m.list().Plugins[0]
			msg := v.Error
			if v.LastError != nil {
				msg = v.LastError.Message
			}
			if v.State != tt.state || !strings.Contains(msg, tt.want) || v.Failed != 0 {
				t.Errorf("listed as %+v, last error %+v, want %s with %q", v, v.LastError, tt.state, tt.want)
			}
			writePlugin(t, dir, "q.lua", plug(`return {}`))
			if inc, p := handle(t, m, `{"x":1}`); inc == nil || p["plugin"] != "q" {
				t.Errorf("the next plugin was not asked: %v", p)
			}
		})
	}
}

func TestTakes(t *testing.T) {
	r := func(method, target, body string, headers ...string) *http.Request {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		for i := 0; i < len(headers); i += 2 {
			r.Header.Add(headers[i], headers[i+1])
		}
		return r
	}
	for _, tt := range []struct {
		takes string
		r     *http.Request
		miss  string
	}{
		{`method = "post"`, r("POST", "/", `{}`), ""},
		{`method = "PUT"`, r("POST", "/", `{}`), "method"},
		{`path = "/hooks/{name}"`, r("POST", "/hooks/a?x=1", `{}`), ""},
		{`path = "/hooks/{name}"`, r("POST", "/hooks/a/b", `{}`), "path"},
		{`path = "/hooks/*"`, r("POST", "/hooks/a/b", `{}`), ""},
		{`headers = { ["X-Kind"] = true }`, r("POST", "/", `{}`, "x-kind", "a"), ""},
		{`headers = { ["x-kind"] = "a" }`, r("POST", "/", `{}`, "X-Kind", "a", "X-Kind", "b"), ""},
		{`headers = { ["x-kind"] = "A" }`, r("POST", "/", `{}`, "X-Kind", "a"), "headers.x-kind"},
		{`headers = { ["x-kind"] = true }`, r("POST", "/", `{}`), "headers.x-kind"},
		{`body = { ["a.b"] = true, ["l.1.id"] = 7 }`, r("POST", "/", `{"a":{"b":0},"l":[1,{"id":7}]}`), ""},
		{`body = { ["0.id"] = true }`, r("POST", "/", `[{"id":""}]`), ""},
		{`body = { ["$ref"] = "x" }`, r("POST", "/", `{"$ref":"x"}`), ""},
		{`body = { a = true }`, r("POST", "/", `{"a":null}`), "body.a"},
		{`body = { ["a.b"] = true }`, r("POST", "/", `{"a":"b"}`), "body.a.b"},
		{`body = { ["l.2"] = true }`, r("POST", "/", `{"l":[1,2]}`), "body.l.2"},
		{`body = { a = "1" }`, r("POST", "/", `{"a":1}`), "body.a"},
		{`body = { a = 1 }`, r("POST", "/", `{"a":"1"}`), "body.a"},
		{`body = { a = 1.5 }`, r("POST", "/", `{"a":1.50}`), ""},
		{`body = { a = 2 }`, r("POST", "/", `{"a":2.0}`), ""},
		{`body = { a = 9007199254740993 }`, r("POST", "/", `{"a":9007199254740992}`), "body.a"},
		{`body = { a = false }`, r("POST", "/", `{"a":false}`), ""},
		{`body = { a = false }`, r("POST", "/", `{"a":true}`), "body.a"},
		{`body = { a = "x" }`, r("POST", "/", `{"a":{}}`), "body.a"},
		{`method = "POST", path = "/a", headers = { h = "1" }, body = { k = "v" }`, r("POST", "/a", `{"k":"v"}`, "h", "1"), ""},
	} {
		t.Run(tt.takes, func(t *testing.T) {
			// match would take it: only takes can say no.
			m, _ := newTestModule(t, map[string]string{"p.lua": `return { api = 1, takes = { ` + tt.takes + ` }, match = function() return true end, parse = function() return {} end }`})
			body, _ := io.ReadAll(tt.r.Body)
			tt.r.Body = io.NopCloser(strings.NewReader(string(body)))
			entries, _ := m.folder.current()
			if e := entries[0]; e.err != "" {
				t.Fatal(e.err)
			}
			if got := entries[0].Takes.miss(tt.r.Method, tt.r.URL.Path, headerMap(tt.r.Header), func() any { return decodeBody(body) }); got != tt.miss {
				t.Errorf("miss = %q, want %q", got, tt.miss)
			}
			inc, err := m.HTTPHandler().Handle(tt.r)
			if err != nil || (inc != nil) != (tt.miss == "") {
				t.Errorf("incoming = %+v %v", inc, err)
			}
		})
	}
}

// What a file has that this version does not know does nothing, and is said.
func TestWarnings(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"p.lua": `return { api = 1, name = "x", icon = "y", match = function() return true end, parse = function() return {} end }`})
	want := []string{"icon is not known and does nothing", "name is not known and does nothing"}
	if v := m.list().Plugins[0]; v.State != "ok" || !slices.Equal(v.Warnings, want) {
		t.Errorf("%s %q", v.State, v.Warnings)
	}
}

func TestNames(t *testing.T) {
	long := strings.Repeat("a", 65)
	m, dir := newTestModule(t, map[string]string{
		"a-b.lua": plug(`return {}`), "a.lua": plug(`return { title = "first" }`), "Big.lua": plug(`return {}`), long + ".lua": plug(`return {}`),
		".hidden.lua": plug(`return {}`), "notes.txt": "x",
	})
	if err := os.Mkdir(filepath.Join(dir, "d.lua"), 0o700); err != nil {
		t.Fatal(err)
	}
	got := ""
	for _, v := range m.list().Plugins {
		got += v.Name + ":" + v.State + " "
	}
	if want := "Big:error a:ok a-b:ok " + long + ":error "; got != want {
		t.Errorf("listed %q, want %q", got, want)
	}
	if _, p := handle(t, m, `{}`); p["title"] != "first" {
		t.Errorf("not in name order: %v", p)
	}
}

func TestDecode(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"p.lua": plug(`
	  local v = json.decode(req.body.inner)
	  local bad, why = json.decode("{")
	  local more, whyMore = json.decode("1 2")
	  return { title = v.a[2] .. " " .. json.encode(json.decode("[]")), labels = { tostring(bad), why ~= nil, tostring(more), whyMore ~= nil } }`)})
	_, p := handle(t, m, `{"inner":"{\"a\":[1,2]}"}`)
	labels, _ := json.Marshal(p["labels"])
	if want := `[{"color":"gray","text":"nil"},{"color":"gray","text":"true"},{"color":"gray","text":"nil"},{"color":"gray","text":"true"}]`; p["title"] != "2 []" || string(labels) != want {
		t.Errorf("%v %s %v", p["title"], labels, p["plugin_error"])
	}
}

// Every way out of the sandbox, called: each must fail, and the file it would
// make or read shows that nothing ran.
func TestSandbox(t *testing.T) {
	made := filepath.ToSlash(filepath.Join(t.TempDir(), "made"))
	lib := filepath.ToSlash(filepath.Join(t.TempDir(), "lib.lua"))
	if err := os.WriteFile(lib, []byte(`return 1`), 0o600); err != nil {
		t.Fatal(err)
	}
	var tried []string
	for _, call := range []string{
		`io.open(MADE, "w")`, `io.popen("touch " .. MADE)`, `io.lines(LIB)`, `io.read()`, `io.write("x")`, `io.stdout:write("x")`,
		`file.read(LIB)`, `fs.open(LIB)`,
		`os.execute("touch " .. MADE)`, `os.getenv("PATH")`, `os.remove(LIB)`, `os.rename(LIB, MADE)`, `os.exit(0)`, `os.tmpname()`, `os.time()`,
		`socket.connect("127.0.0.1", 80)`, `net.dial("tcp", "127.0.0.1:80")`, `http.get("http://127.0.0.1/")`, `require("socket").tcp()`, `require("http")`,
		`require("os")`, `require("io")`, `require("debug")`, `package.loadlib(LIB, "*")`, `package.loaded.os.execute("true")`, `package.path:len()`, `module("x")`,
		`load("return 1")()`, `loadstring("return 1")()`, `loadfile(LIB)`, `dofile(LIB)`, `setfenv(1, {})`, `getfenv(0).os.time()`,
		`debug.getinfo(1)`, `debug.getregistry()`, `debug.sethook(function() end, "l")`, `debug.getupvalue(string.rep, 1)`,
		`coroutine.create(function() end)`, `channel.make()`, `collectgarbage("stop")`, `newproxy()`, `print("{}")`,
		`string.dump(function() end)`,
	} {
		tried = append(tried, fmt.Sprintf("{ %q, function() return %s end }", call, call))
	}
	m, _ := newTestModule(t, map[string]string{"p.lua": plug(fmt.Sprintf(`
	  local MADE, LIB = %q, %q
	  local open = {}
	  for _, c in ipairs({ %s }) do
	    if pcall(c[2]) then open[#open + 1] = c[1] end
	  end
	  return { title = "open: " .. table.concat(open, ", ") }`, made, lib, strings.Join(tried, ",\n")))})
	if _, p := handle(t, m, `{}`); p["title"] != "open: " {
		t.Errorf("%v %v", p["title"], p["plugin_error"])
	}
	if _, err := os.Stat(made); err == nil {
		t.Error("a file was made")
	}
	if _, err := os.Stat(lib); err != nil {
		t.Error("a file was removed")
	}
}

// No event sees what another one left behind.
func TestNothingKept(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"p.lua": plug(`
	  local left = tostring(seen) .. tostring(string.seen) .. tostring(getmetatable(req.body.l).seen)
	  seen, string.seen, getmetatable(req.body.l).seen = 1, 1, 1
	  return { title = left }`)})
	for range 2 {
		if _, p := handle(t, m, `{"l":[1]}`); p["title"] != "nilnilnil" {
			t.Errorf("left behind: %v %v", p["title"], p["plugin_error"])
		}
	}
}

// Everything a plugin can reach by name; a new entry must be looked at.
func TestSandboxGlobals(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"p.lua": plug(`
	  local names = {}
	  for k in pairs(_G) do names[#names + 1] = k end
	  table.sort(names)
	  return { title = table.concat(names, " ") }`)})
	_, p := handle(t, m, `{}`)
	want := "_G _GOPHER_LUA_VERSION _VERSION assert error getmetatable ipairs json math next pairs pcall rawequal rawget rawset select setmetatable string table tonumber tostring type unpack utf8 xml xpcall"
	if p["title"] != want {
		t.Errorf("globals = %v %v\nwant %s", p["title"], p["plugin_error"], want)
	}
}

func TestDumpsOff(t *testing.T) {
	dir := t.TempDir()
	m := New(dir, nil)
	m.workers.limit = 10 * time.Second
	writePlugin(t, dir, "p.lua", plug(`error("x")`))
	t.Cleanup(m.Close)
	if inc, _ := handle(t, m, `{}`); inc != nil {
		t.Errorf("incoming = %+v", inc)
	}
}

// One plugin loops, with and without takes, while others get events: nobody
// waits for it longer than its first events take, and nothing is lost.
func TestStuckPluginHoldsNobody(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{
		"loop.lua": `return { api = 1, takes = { body = { kind = "loop" } }, parse = function() while true do end end }`,
		"good.lua": `return { api = 1, takes = { body = { kind = "good" } }, parse = function(req) return { title = req.body.n } end }`,
	})
	m.folder.current()
	handle(t, m, `{"kind":"good"}`) // starts its process
	m.workers.limit = 500 * time.Millisecond
	var wg sync.WaitGroup
	var mu sync.Mutex
	slow, count := map[string]time.Duration{}, map[string]int{}
	for i := range 300 {
		kind := []string{"loop", "good", "none"}[i%3]
		wg.Go(func() {
			time.Sleep(time.Duration(i) * 5 * time.Millisecond)
			r := httptest.NewRequest("POST", "/", strings.NewReader(fmt.Sprintf(`{"kind":%q,"n":%d}`, kind, i)))
			start := time.Now()
			inc, err := m.HTTPHandler().Handle(r)
			took := time.Since(start)
			mu.Lock()
			defer mu.Unlock()
			slow[kind] = max(slow[kind], took)
			switch {
			case err != nil:
				count["error"]++
			case inc == nil:
				count[kind+" none"]++
			default:
				count[kind+" "+inc.Type]++
			}
		})
	}
	wg.Wait()
	t.Logf("slowest: loop %s, good %s, none %s", slow["loop"], slow["good"], slow["none"])
	if want := map[string]int{"loop http-dump": 100, "good plugin": 100, "none none": 100}; !maps.Equal(count, want) {
		t.Errorf("count = %v, want %v", count, want)
	}
	if slow["none"] > 250*time.Millisecond || slow["good"] > 400*time.Millisecond {
		t.Errorf("held up: %v", slow)
	}
	if v, _ := m.get("loop", ""); v.State != "paused" || v.Failed != 100 {
		t.Errorf("loop: %s, %d failed", v.State, v.Failed)
	}
}

func TestPauseAndStop(t *testing.T) {
	defer func(old []time.Duration) { pauses = old }(pauses)
	pauses = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond}
	m, dir := newTestModule(t, map[string]string{"p.lua": plug(`if req.body.loop then while true do end end error("plain")`)})
	m.folder.current()
	state := func() string { v, _ := m.get("p", ""); return v.State }
	kill := func() {
		m.workers.limit = 200 * time.Millisecond
		handle(t, m, `{"loop":true}`)
		m.workers.limit = 10 * time.Second
	}
	for range 5 {
		handle(t, m, `{}`)
	}
	if s := state(); s != "ok" {
		t.Fatalf("%s after plain errors", s)
	}
	for i, pause := range pauses {
		kill()
		if s := state(); s != "paused" {
			t.Fatalf("%s after failure %d", s, i+1)
		}
		time.Sleep(pause + 10*time.Millisecond)
	}
	kill()
	time.Sleep(60 * time.Millisecond)
	if s := state(); s != "stopped" {
		t.Fatalf("%s after the last failure", s)
	}
	inc, p := handle(t, m, `{}`)
	if msg := fmt.Sprint(p["plugin_error"]); inc != nil {
		t.Errorf("stopped, no takes, yet on the event: %s", msg)
	}
	if _, err := m.turn("p", true); err != nil || state() != "ok" {
		t.Errorf("turned on: %s %v", state(), err)
	}
	kill()
	writePlugin(t, dir, "p.lua", plug(`return {}`))
	if s := state(); s != "ok" {
		t.Errorf("%s after a change", s)
	}
	// A good event ends the row.
	handle(t, m, `{}`)
	m.workers.sleep = 0
	handle(t, m, `{}`)
	for i := 0; i < 100 && m.list().Plugins[0].Process != "asleep"; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if v, _ := m.get("p", ""); v.Process != "asleep" {
		t.Errorf("no sleep: %s", v.Process)
	}
	if inc, _ := handle(t, m, `{}`); inc == nil {
		t.Error("not woken")
	}
}

func TestQueue(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"p.lua": plug(`return {}`)})
	entries, _ := m.folder.current()
	l := entries[0].lane
	l.waiting.Store(maxQueue + 1)
	if res := entries[0].call(&request{Body: []byte(`{}`)}); !res.noTry || !strings.Contains(res.Error, "already wait") {
		t.Errorf("full: %+v", res)
	}
	l.waiting.Store(0)
	l.turn <- struct{}{}
	m.workers.limit = 20 * time.Millisecond
	if res := entries[0].call(&request{Body: []byte(`{}`)}); !res.noTry || !strings.Contains(res.Error, "busy with other events") {
		t.Errorf("busy: %+v", res)
	}
	if n := l.waiting.Load(); n != 0 {
		t.Errorf("%d still wait", n)
	}
}

// A process that cannot start is not started again for every request.
func TestStartFails(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"p.lua": `return { api = 1, takes = { method = "POST" }, parse = function() return {} end }`})
	m.folder.current()
	starts := 0
	m.workers.command = func() (*exec.Cmd, error) { starts++; return exec.Command("/no/such/binary"), nil }
	for range 3 {
		if inc, p := handle(t, m, `{}`); inc.Type != "http-dump" || !strings.Contains(fmt.Sprint(p["plugin_error"]), "did not start") {
			t.Fatalf("incoming = %s %v", inc.Type, p)
		}
	}
	if v := m.list().Plugins[0]; starts != 1 || v.State != "ok" || v.Failed != 3 {
		t.Errorf("%d starts, %+v", starts, v)
	}
}

// Close ends a process at work too, and nothing starts after it.
func TestClose(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"p.lua": `return { api = 1, takes = { method = "POST" }, parse = function() while true do end end }`})
	m.folder.current()
	done := make(chan *event.Incoming)
	go func() { inc, _ := handle(t, m, `{}`); done <- inc }()
	for m.list().Plugins[0].Process != "running" {
		time.Sleep(5 * time.Millisecond)
	}
	start := time.Now()
	m.Close()
	if inc := <-done; inc == nil || inc.Type != "http-dump" || time.Since(start) > 5*time.Second {
		t.Errorf("%+v after %s", inc, time.Since(start))
	}
	if _, err := m.workers.start(); err == nil {
		t.Error("started after Close")
	}
}

// api calls the REST API of m.
func api(t *testing.T, m *Module, method, path, body string) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	m.RegisterProtectedRoutes(mux, func(h http.Handler) http.Handler { return h })
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func saveBody(name, source string, overwrite bool) string {
	b, _ := json.Marshal(saveInput{Name: name, Source: source, Overwrite: overwrite})
	return string(b)
}

func TestSaveAndSwitch(t *testing.T) {
	m, dir := newTestModule(t, nil)
	m.folder.dir = filepath.Join(dir, "made", "plugins") // made with the first save
	title := func() any { _, p := handle(t, m, `{}`); return p["title"] }
	step := func(method, path, body string, status int, state string) map[string]any {
		t.Helper()
		code, out := api(t, m, method, path, body)
		if code != status || state != "" && out["state"] != state {
			t.Fatalf("%s %s: %d %v, want %d %s", method, path, code, out, status, state)
		}
		return out
	}
	one, two := plug(`return { title = "one" }`), plug(`return { title = "two" }`)
	if out := step("GET", "/api/plugins", "", 200, ""); out["enabled"] != true || out["error"] != nil || len(out["plugins"].([]any)) != 0 {
		t.Errorf("no folder yet: %v", out)
	}
	step("POST", "/api/plugins", saveBody("p", one, false), 200, "ok")
	if got := title(); got != "one" {
		t.Errorf("saved, title %v", got)
	}
	step("POST", "/api/plugins", saveBody("p", two, false), 409, "")
	step("POST", "/api/plugins", saveBody("p", `return {`, true), 422, "")
	step("POST", "/api/plugins", saveBody("../p", one, true), 422, "")
	step("POST", "/api/plugins", saveBody("try", one, true), 422, "")
	step("POST", "/api/plugins", `{`, 400, "")
	if got := title(); got != "one" {
		t.Errorf("after refused saves, title %v", got)
	}
	step("POST", "/api/plugins", saveBody("p", two, true), 200, "ok")
	if got := title(); got != "two" {
		t.Errorf("replaced, title %v", got)
	}
	got := step("GET", "/api/plugins/p", "", 200, "ok")
	versions := got["versions"].([]any)
	if got["source"] != two || len(versions) != 1 {
		t.Fatalf("p = %v", got)
	}
	id := versions[0].(map[string]any)["id"].(string)
	if out := step("GET", "/api/plugins/p?version="+id, "", 200, ""); out["source"] != one {
		t.Errorf("version %s = %v", id, out["source"])
	}
	step("GET", "/api/plugins/p?version=..%2F..%2Fp", "", 404, "")

	step("POST", "/api/plugins/p/off", "", 200, "off")
	step("POST", "/api/plugins/p/off", "", 200, "off")
	if got := title(); got != nil {
		t.Errorf("off, title %v", got)
	}
	step("POST", "/api/plugins/p/on", "", 200, "ok")
	if got := title(); got != "two" {
		t.Errorf("on, title %v", got)
	}
	step("POST", "/api/plugins/p/off", "", 200, "off")
	step("POST", "/api/plugins", saveBody("p", one, false), 409, "")
	step("POST", "/api/plugins", saveBody("p", one, true), 200, "ok") // a save turns it on
	if got := title(); got != "one" {
		t.Errorf("saved over an off one, title %v", got)
	}
	for i := range 12 {
		step("POST", "/api/plugins", saveBody("p", plug(fmt.Sprintf("return { title = %d }", i)), true), 200, "ok")
	}
	if v := step("GET", "/api/plugins/p", "", 200, "ok")["versions"].([]any); len(v) != maxVersions {
		t.Errorf("%d versions", len(v))
	}
	step("DELETE", "/api/plugins/p", "", 204, "")
	step("DELETE", "/api/plugins/p", "", 404, "")
	step("GET", "/api/plugins/p", "", 404, "")
	step("POST", "/api/plugins/p/on", "", 404, "")
	if v := m.folder.versions("p"); len(v) != maxVersions {
		t.Errorf("%d versions after the delete", len(v))
	}
	files, _ := os.ReadDir(m.folder.dir)
	if len(files) != 1 || files[0].Name() != historyDir {
		t.Errorf("left in the folder: %v", files)
	}
}

// A save counts from the next request, also while others reread the folder.
func TestSaveUnderLoad(t *testing.T) {
	m, dir := newTestModule(t, map[string]string{"other.lua": plug(`error("x")`)})
	m.folder.current()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					m.folder.current()
				}
			}
		})
	}
	for i := range 15 {
		writePlugin(t, dir, "other.lua", plug(fmt.Sprintf(`error("x%d")`, i))) // makes them reread
		if code, out := api(t, m, "POST", "/api/plugins", saveBody("a", plug(fmt.Sprintf(`return { title = %d }`, i)), true)); code != 200 {
			t.Fatalf("save %d: %d %v", i, code, out)
		}
		if _, p := handle(t, m, `{}`); p["title"] != fmt.Sprint(i) {
			t.Fatalf("after save %d: %v", i, p)
		}
	}
	close(stop)
	wg.Wait()
}

// What a plugin says besides its card is cut: 20 MB must not reach the server.
func TestLongTexts(t *testing.T) {
	m, dir := newTestModule(t, map[string]string{"p.lua": plug(`error(string.rep("x", 20 * 1024 * 1024))`)})
	inc, _ := handle(t, m, `{}`)
	if inc == nil || len(inc.Payload) > 5000 || !strings.Contains(string(inc.Payload), "(cut)") {
		t.Errorf("event of %d bytes", len(inc.Payload))
	}
	writePlugin(t, dir, "p.lua", `return { api = 1, [string.rep("k", 1000000)] = 1, match = function() end, parse = function() end }`)
	if v := m.list().Plugins[0]; v.State != "ok" || len(v.Warnings) != 1 || len(v.Warnings[0]) > 300 {
		t.Errorf("warnings: %s, %d", v.State, len(v.Warnings))
	}
	writePlugin(t, dir, "p.lua", `return { api = 1, takes = { path = "/" .. string.rep("k", 1000000) }, parse = function() end }`)
	if v := m.list().Plugins[0]; v.State != "error" || !strings.Contains(v.Error, "takes is over 8 KB") {
		t.Errorf("takes: %s %.100s", v.State, v.Error)
	}
}

// Of a.lua and a.lua.off the one that gives way is kept as a version.
func TestSwitchWithBothFiles(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"a.lua": plug(`return {}`), "a.lua.off": plug(`return { title = "old" }`)})
	if code, out := api(t, m, "POST", "/api/plugins/a/off", ""); code != 200 || out["state"] != "off" {
		t.Fatalf("%d %v", code, out)
	}
	if v := m.folder.versions("a"); len(v) != 1 {
		t.Errorf("%d versions", len(v))
	}
	e, _ := m.find("a")
	if err := os.Remove(m.folder.path("a", true)); err != nil {
		t.Fatal(err)
	}
	var refused *apiError
	if err := m.written(m.folder.turn(e, true)); !errors.As(err, &refused) || refused.status != 404 {
		t.Errorf("gone meanwhile: %v", err)
	}
}

func TestKept(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("paths of a Linux container")
	}
	const base = "1 0 0:1 / / rw - overlay overlay rw\n2 1 0:2 / /nodir/tmp rw - tmpfs tmpfs rw\n" +
		"3 1 8:1 /v/_data /nodir/data rw shared:1 - ext4 /dev/sda rw\n4 1 8:1 /pods/x/volumes/kubernetes.io~empty-dir/d /nodir/empty rw - ext4 /dev/sda rw\n" +
		`5 1 8:1 /x /nodir/my\040files rw - ext4 /dev/sda rw`
	for dir, want := range map[string]string{
		"/nodir/plugins": "false", "/nodir/data/plugins": "true", "/nodir/data": "true", "/nodir/database": "false",
		"/nodir/tmp/plugins": "false", "/nodir/empty/plugins": "false", "/nodir/my files/plugins": "true",
	} {
		if got := keptIn(dir, base); got == nil || fmt.Sprint(*got) != want {
			t.Errorf("%s: %v, want %s", dir, got, want)
		}
	}
	if got := keptIn("/nodir", ""); got != nil {
		t.Errorf("no mounts: %v", *got)
	}
}

func TestSaveNotWritable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("mode bits do not hold here")
	}
	m, dir := newTestModule(t, map[string]string{"p.lua": plug(`return {}`)})
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	for _, c := range [][3]string{{"POST", "/api/plugins", saveBody("q", plug(`return {}`), false)}, {"POST", "/api/plugins/p/off", ""}, {"DELETE", "/api/plugins/p", ""}} {
		if code, out := api(t, m, c[0], c[1], c[2]); code != 403 || !strings.Contains(fmt.Sprint(out["error"]), "cannot be written") {
			t.Errorf("%s %s: %d %v", c[0], c[1], code, out)
		}
	}
	if inc, _ := handle(t, m, `{}`); inc == nil {
		t.Error("the plugin stopped working")
	}
}

func TestOff(t *testing.T) {
	m := New("", nil)
	t.Cleanup(m.Close)
	if m.HTTPHandler() != nil {
		t.Error("takes requests")
	}
	if code, out := api(t, m, "GET", "/api/plugins", ""); code != 200 || out["enabled"] != false || out["api"] != 1.0 || len(out["plugins"].([]any)) != 0 {
		t.Errorf("list: %d %v", code, out)
	}
	for path, body := range map[string]string{"/api/plugins/try": `{"source":"x","event":"y"}`, "/api/plugins": saveBody("p", "x", false)} {
		if code, _ := api(t, m, "POST", path, body); code != 409 {
			t.Errorf("%s: %d", path, code)
		}
	}
}

func TestTry(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"p.lua": plug(`return { title = req.query.a .. req.headers["x-kind"] .. req.project .. req.path .. req.body.x }`)})
	m.dump = httpdumps.New(nil, nil).HTTPHandler()
	store := &events{}
	m.RegisterRoutes(nil, store)
	card, _ := handle(t, m, `{"x":1}`)
	r := httptest.NewRequest("POST", "/hook?a=1&b=1&b=2", strings.NewReader(`{"x":1}`))
	r.Header.Set("X-Kind", "test")
	dump, _ := m.dump.Handle(r)
	text, _ := m.dump.Handle(httptest.NewRequest("POST", "/", strings.NewReader(`x`)))
	store.list = []event.Event{
		{UUID: "card", Type: card.Type, Payload: card.Payload, Project: "default"},
		{UUID: "dump", Type: "http-dump", Payload: dump.Payload, Project: "default"},
		{UUID: "text", Type: "http-dump", Payload: text.Payload},
		{UUID: "ray", Type: "ray", Payload: []byte(`{}`)},
	}
	for _, tt := range []struct {
		name string
		in   tryInput
		code int
		want string // of taken, why, title, error
	}{
		{"saved, on a dump", tryInput{Name: "p", Event: "dump"}, 200, "true||1testdefault/hook1|"},
		{"saved, on a card", tryInput{Name: "p", Event: "card"}, 200, "true||1testdefault/hook1|"},
		{"source", tryInput{Source: plug(`return { title = req.query.b }`), Event: "dump"}, 200, "true||1|"},
		{"takes", tryInput{Source: `return { api = 1, takes = { body = { y = true } }, parse = function() end }`, Event: "dump"}, 200, "false|body.y||"},
		{"match", tryInput{Source: `return { api = 1, match = function() end, parse = function() end }`, Event: "dump"}, 200, "false|match||"},
		{"error", tryInput{Source: plug("\n error('oops')"), Event: "dump"}, 200, "true|||plugin.lua:2: oops"},
		{"does not load", tryInput{Name: "new", Source: `return {`, Event: "dump"}, 200, "false|||new.lua"},
		{"hangs", tryInput{Source: plug(`while true do end`), Event: "dump"}, 200, "true|||ran longer than"},
		{"no event", tryInput{Name: "p", Event: "none"}, 404, ""},
		{"no plugin", tryInput{Name: "q", Event: "dump"}, 404, ""},
		{"not JSON", tryInput{Name: "p", Event: "text"}, 422, ""},
		{"other type", tryInput{Name: "p", Event: "ray"}, 422, ""},
		{"nothing to try", tryInput{Event: "dump"}, 422, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "hangs" {
				m.workers.limit = 300 * time.Millisecond
				defer func() { m.workers.limit = 10 * time.Second }()
			}
			body, _ := json.Marshal(tt.in)
			code, out := api(t, m, "POST", "/api/plugins/try", string(body))
			if code != tt.code {
				t.Fatalf("%d %v", code, out)
			}
			if code != 200 {
				return
			}
			title := ""
			if c, ok := out["card"].(map[string]any); ok {
				title = c["title"].(string)
			}
			if got := fmt.Sprintf("%v|%v|%s|%v", out["taken"], out["why"], title, out["error"]); !strings.HasPrefix(got, tt.want) {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
	_, out := api(t, m, "POST", "/api/plugins/try", `{"event":"dump","source":"return { api = 1, x = 1, match = function() return true end, parse = function() return { titel = 1, blocks = { { type = \"text\", txt = 1 } } } end }"}`)
	if got := fmt.Sprint(out["warnings"]); got != "[x is not known and does nothing titel is not known and does nothing blocks[1].txt is not known and does nothing]" {
		t.Errorf("warnings = %s", got)
	}
	if v := m.list().Plugins[0]; v.Taken != 1 || v.Failed != 0 {
		t.Errorf("a try-out counts: %+v", v)
	}
}

// events is a store that only finds.
type eventStore = event.Store

type events struct {
	eventStore
	list []event.Event
}

func (s *events) FindByUUID(_ context.Context, uuid string) (*event.Event, error) {
	for _, e := range s.list {
		if e.UUID == uuid {
			return &e, nil
		}
	}
	return nil, nil
}

func TestMCPTools(t *testing.T) {
	names := func(m *Module) string {
		server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "t"}, nil)
		m.RegisterMCPTools(server)
		ct, st := sdkmcp.NewInMemoryTransports()
		if _, err := server.Connect(t.Context(), st, nil); err != nil {
			t.Fatal(err)
		}
		c, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "c"}, nil).Connect(t.Context(), ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var out []string
		for tool, err := range c.Tools(t.Context(), nil) {
			if err != nil {
				return err.Error()
			}
			out = append(out, tool.Name)
		}
		return strings.Join(out, " ")
	}
	m, _ := newTestModule(t, nil)
	if got := names(m); got != "plugin_examples plugin_get plugin_save plugin_switch plugin_try plugins_list" {
		t.Errorf("tools = %s", got)
	}
	m.SetMCPWrite(false)
	if got := names(m); got != "plugin_examples plugin_get plugin_try plugins_list" {
		t.Errorf("without writing = %s", got)
	}
}

func TestExamples(t *testing.T) {
	m := New("../../examples/plugins", httpdumps.New(nil, nil).HTTPHandler())
	m.workers.limit = 10 * time.Second
	t.Cleanup(m.Close)
	for name, want := range map[string]string{
		"stripe": "charge.succeeded", "grafana": "[FIRING:2]  (blue)", "github-actions": "",
	} {
		body, err := os.ReadFile("../../examples/plugins/requests/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/", strings.NewReader(string(body)))
		r.Header.Set("X-GitHub-Event", map[bool]string{true: "workflow_run"}[name == "github-actions"])
		inc, err := m.HTTPHandler().Handle(r)
		if err != nil || inc == nil {
			t.Fatalf("%s: %v %v", name, inc, err)
		}
		if v, _ := m.get(name, ""); v.State != "ok" || len(v.Warnings) > 0 {
			t.Errorf("%s: %+v", name, v)
		}
		var p payload
		_ = json.Unmarshal(inc.Payload, &p)
		if inc.Type != Type || p.Plugin != name || (want != "" && p.Title != want) || len(p.Blocks) < 2 {
			t.Errorf("%s: %s %.600s", name, inc.Type, inc.Payload)
		}
	}
}
