package luaplugins

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/modules/httpdumps"
)

// The test binary is its own plugin process.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == WorkerArg {
		_ = RunWorker(os.Args[2], os.Stdin, os.Stdout)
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
	m.runner.timeout = 10 * time.Second // a busy machine is no failure of a plugin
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
	return "return { match = function(req) return true end, parse = function(req) " + parse + " end }"
}

func TestCard(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"shop.lua": `return {
	  match = function(req) return req.method == "POST" and req.path == "/hook" and req.query.a == "1" and req.headers["x-kind"] == "test" end,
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
	m, _ := newTestModule(t, map[string]string{"no.lua": `return { match = function(req) return req.body.x == 1 end, parse = function() end }`})
	for name, body := range map[string]string{
		"no match": `{"x":2}`, "not JSON": `x=1`, "broken JSON": `{"x":`, "a scalar": `1`,
		"too large": `{"x":1,"y":"` + strings.Repeat("a", maxBody) + `"}`,
	} {
		if name == "too large" {
			r := httptest.NewRequest("POST", "/", strings.NewReader(body))
			if m.HTTPHandler().Match(r) {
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

// Whatever a plugin does, the event stays an HTTP dump that names the reason,
// and the next event is served.
func TestFailures(t *testing.T) {
	for _, tt := range []struct{ name, src, want string }{
		{"syntax", `return {`, "p.lua"},
		{"no functions", `return {}`, "match and parse must be functions"},
		{"endless start", `while true do end`, "ran longer than"},
		{"match error", `return { match = function(req) return req.body.a.b end, parse = function() end }`, "p.lua:1:"},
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
		{"exec", plug(`return { title = os.execute("true") }`), "nil"},
		{"files", plug(`return { title = io.open("/etc/passwd") }`), "nil"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, dir := newTestModule(t, map[string]string{"p.lua": tt.src})
			if tt.want == "ran longer than" {
				m.runner.timeout = 300 * time.Millisecond
			}
			inc, p := handle(t, m, `{"x":1}`)
			m.runner.timeout = 10 * time.Second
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

			// A fixed file works at once, without a restart.
			writePlugin(t, dir, "p.lua", plug(`return { title = "fixed again" }`))
			if inc, p := handle(t, m, `{"x":1}`); inc.Type != Type || p["title"] != "fixed again" {
				t.Errorf("after the fix: %s %v", inc.Type, p)
			}
		})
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
	want := "_G _GOPHER_LUA_VERSION _VERSION assert error getmetatable ipairs json math next pairs pcall rawequal rawget rawset select setmetatable string table tonumber tostring type unpack utf8 xpcall"
	if p["title"] != want {
		t.Errorf("globals = %v %v\nwant %s", p["title"], p["plugin_error"], want)
	}
}

func TestOrderAndErrors(t *testing.T) {
	m, dir := newTestModule(t, map[string]string{
		"a.lua": `return { match = function(req) return req.body.none.x end, parse = function() end }`,
		"b.lua": plug(`return {}`),
		"c.lua": plug(`return { title = "never" }`),
	})
	if inc, p := handle(t, m, `{}`); inc.Type != Type || p["title"] != "b" {
		t.Errorf("a failed match stops the next plugin: %s %v", inc.Type, p)
	}
	for _, f := range []string{"a.lua", "b.lua", "c.lua"} {
		os.Remove(filepath.Join(dir, f))
	}
	if inc, _ := handle(t, m, `{}`); inc != nil {
		t.Errorf("removed plugins still work: %+v", inc)
	}
}

// A worker that cannot start is not started again for every request.
func TestStartFails(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"p.lua": plug(`return {}`)})
	starts := 0
	m.runner.command = func() (*exec.Cmd, error) { starts++; return exec.Command("/no/such/binary"), nil }
	for range 3 {
		if inc, p := handle(t, m, `{}`); inc.Type != "http-dump" || p["plugin_error"] == nil {
			t.Fatalf("incoming = %s %v", inc.Type, p)
		}
	}
	if starts != 1 {
		t.Errorf("%d starts", starts)
	}
}

func TestDumpsOff(t *testing.T) {
	m := New(t.TempDir(), nil)
	writePlugin(t, m.runner.dir, "p.lua", plug(`error("x")`))
	t.Cleanup(m.Close)
	if inc, _ := handle(t, m, `{}`); inc != nil {
		t.Errorf("incoming = %+v", inc)
	}
}

func TestEventsPerSecond(t *testing.T) {
	m, _ := newTestModule(t, map[string]string{"p.lua": plug(`return {}`)})
	handle(t, m, `{}`) // starts the process
	start := time.Now()
	for range 100 {
		handle(t, m, `{"a":[1,2,3]}`)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("100 events took %s", d)
	}
}

func TestExamples(t *testing.T) {
	m := New("../../examples/plugins", httpdumps.New(nil, nil).HTTPHandler())
	m.runner.timeout = 10 * time.Second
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
		var p payload
		_ = json.Unmarshal(inc.Payload, &p)
		if inc.Type != Type || p.Plugin != name || (want != "" && p.Title != want) || len(p.Blocks) < 2 {
			t.Errorf("%s: %s %.600s", name, inc.Type, inc.Payload)
		}
	}
}
