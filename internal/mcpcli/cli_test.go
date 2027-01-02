package mcpcli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/buggregator/server/v2/internal/mcptap"
	"github.com/buggregator/server/v2/internal/mcpwire"
)

// The test binary plays all programs: Claude Code («mcp …»), the tap, and
// without arguments an MCP server.
const helper = "MCPCLI_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(helper) == "" {
		os.Exit(m.Run())
	}
	args := os.Args[1:]
	switch {
	case len(args) > 0 && args[0] == "mcp-tap":
		os.Exit(mcptap.Command(args[1:], os.Stdin, os.Stdout, os.Stderr, "test"))
	case len(args) > 0 && args[0] == "mcp":
		os.Exit(playClaude(args[1:]))
	}
	playServer()
}

// playClaude does what Claude Code 2.1.358 was seen to do with its settings.
func playClaude(args []string) int {
	fail := func(s string) int { fmt.Fprintln(os.Stderr, s); return 1 }
	if f, err := os.OpenFile(os.Getenv("FAKE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintln(f, strings.Join(args, " "))
		f.Close()
	}
	path := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), ".claude.json")
	all := map[string]any{}
	raw, _ := os.ReadFile(path)
	if len(raw) > 0 && json.Unmarshal(raw, &all) != nil {
		_ = os.Remove(path) // as the real one: it moves a broken file away
		return fail("is corrupted")
	}
	at := func(m map[string]any, name string) map[string]any {
		if m[name] == nil {
			m[name] = map[string]any{}
		}
		return m[name].(map[string]any)
	}
	dir, _ := os.Getwd()
	dir, _ = filepath.EvalSymlinks(dir)
	servers := at(at(at(all, "projects"), filepath.ToSlash(projectDir(dir))), "mcpServers")
	name := args[3] // add-json -s local <name> -
	switch args[0] {
	case "add-json":
		in, _ := io.ReadAll(os.Stdin)
		if os.Getenv("FAKE_SESSION") != "" {
			return fail("Reading the JSON from stdin is refused inside a Claude Code session, because its permission prompt would not show the server. Run the command outside the session.")
		}
		if servers[name] != nil {
			return fail("MCP server " + name + " already exists in local config")
		}
		if n := os.Getenv("FAKE_FAIL"); n == name {
			return fail("disk full")
		}
		var e map[string]any
		if json.Unmarshal(in, &e) != nil {
			return fail("Invalid configuration")
		}
		delete(e, "zzz") // a field it does not know
		servers[name] = e
	case "remove":
		if servers[name] == nil {
			return fail("No MCP server named")
		}
		delete(servers, name)
	}
	raw, _ = json.MarshalIndent(all, "", "  ")
	if os.WriteFile(path, raw, 0o600) != nil {
		return 1
	}
	switch what := args[0] + " " + name; what {
	case os.Getenv("FAKE_FAIL_AFTER"):
		return fail("keychain is locked")
	case os.Getenv("FAKE_TORN_AFTER"): // somebody writes the file just now
		_ = os.Rename(path, path+".ok")
		_ = os.WriteFile(path, []byte(`{"x`), 0o600)
	case os.Getenv("FAKE_HAND_AFTER"): // the person saves a change
		_ = os.Rename(path+".hand", path)
	}
	return 0
}

// playServer has a tool that reads, one that only adds and one that says
// nothing of itself. Each
// call is a line in FAKE_LOG.
func playServer() {
	s := mcp.NewServer(&mcp.Implementation{Name: "files", Version: "1"}, nil)
	type in struct {
		Path string `json:"path"`
	}
	tool := func(_ context.Context, r *mcp.CallToolRequest, a in) (*mcp.CallToolResult, any, error) {
		f, _ := os.OpenFile(os.Getenv("FAKE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		defer f.Close()
		fmt.Fprintln(f, "called", r.Params.Name, a.Path)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "text of " + a.Path + " with " + os.Getenv("FILES_KEY")}}}, nil, nil
	}
	mcp.AddTool(s, &mcp.Tool{Name: "read", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, tool)
	mcp.AddTool(s, &mcp.Tool{Name: "add", Annotations: &mcp.ToolAnnotations{DestructiveHint: new(bool)}}, tool)
	mcp.AddTool(s, &mcp.Tool{Name: "write"}, tool)
	_ = s.Run(context.Background(), &mcp.StdioTransport{})
}

// box is a machine of its own: a home, a project folder, a Buggregator.
type box struct {
	t         *testing.T
	home, dir string
	file, log string
	env       map[string]string
	bug       *bugg
}

func newBox(t *testing.T) *box {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &box{t: t, home: filepath.Join(root, "home"), dir: filepath.Join(root, "my project"), log: filepath.Join(root, "log"), bug: newBugg(t)}
	b.file = filepath.Join(b.home, ".claude.json")
	for _, d := range []string{b.home, b.dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b.env = map[string]string{helper: "1", "HOME": b.home, "USERPROFILE": b.home, "CLAUDE_CONFIG_DIR": b.home, "FAKE_LOG": b.log,
		"GORACE": "atexit_sleep_ms=0"} // else each program waits a second at its end with -race
	return b
}

func (b *box) write(path, text string) {
	b.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		b.t.Fatal(err)
	}
}

func (b *box) read(path string) string {
	raw, _ := os.ReadFile(path)
	return string(raw)
}

// setLocal writes the settings of this folder, as Claude Code names it.
func (b *box) setLocal(servers string) {
	b.t.Helper()
	dir, _ := json.Marshal(filepath.ToSlash(b.dir))
	b.write(b.file, `{"numStartups": 7, "projects": {`+string(dir)+`: {"allowedTools": ["x"], "mcpServers": `+servers+`}}}`)
}

func (b *box) local() map[string]entry {
	b.t.Helper()
	s, err := b.cli().settings()
	if err != nil {
		b.t.Fatal(err)
	}
	return s.local
}

func (b *box) cli() *cli {
	exe, err := os.Executable()
	if err != nil {
		b.t.Fatal(err)
	}
	c := &cli{getenv: func(n string) string { return b.env[n] }, goos: runtime.GOOS, claude: exe, exe: exe, home: b.home, cwd: b.dir, etc: filepath.Join(filepath.Dir(b.home), "etc"), version: "test"}
	for _, name := range []string{"PATH", "SystemRoot", "TEMP", "TMP", "TMPDIR"} {
		if v := os.Getenv(name); v != "" {
			c.environ = append(c.environ, name+"="+v)
		}
	}
	for name, v := range b.env {
		c.environ = append(c.environ, name+"="+v)
	}
	return c
}

// run is one command; typed is what the person types.
func (b *box) run(typed string, args ...string) (said string, err error) {
	b.t.Helper()
	c := b.cli()
	var out bytes.Buffer
	c.stdin, c.stdout, c.stderr = bufio.NewReader(strings.NewReader(typed)), &out, &out
	if args[0] != "detach" {
		args = append(args, "-to", b.bug.url)
	}
	err = c.run(args)
	said = out.String()
	if err != nil {
		said += err.Error()
	}
	return said, err
}

func (b *box) must(typed string, args ...string) string {
	b.t.Helper()
	said, err := b.run(typed, args...)
	if err != nil {
		b.t.Fatalf("%v: %v\n%s", args, err, said)
	}
	return said
}

func (b *box) has(said string, parts ...string) {
	b.t.Helper()
	for _, p := range parts {
		if !strings.Contains(said, p) {
			b.t.Errorf("%q is not in:\n%s", p, said)
		}
	}
}

func (b *box) hasNot(said string, parts ...string) {
	b.t.Helper()
	for _, p := range parts {
		if strings.Contains(said, p) {
			b.t.Errorf("%q is in:\n%s", p, said)
		}
	}
}

// bugg plays Buggregator and keeps all it was told.
type bugg struct {
	url     string
	mu      sync.Mutex
	servers []apiServer
	told    []string
	sources []string // of the programs started
	blind   bool     // reaches no server
	call    string
	signs   map[string]any // what it says of a sign-in through it, nil: none
}

func newBugg(t *testing.T) *bugg {
	g := &bugg{}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, code int, v any) { w.WriteHeader(code); _ = json.NewEncoder(w).Encode(v) }
	mux.HandleFunc("GET /api/mcp/status", func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, map[string]any{"enabled": true}) })
	mux.HandleFunc("GET /api/mcp/servers", func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, map[string]any{"data": g.servers}) })
	mux.HandleFunc("PUT /api/mcp/servers/{name}", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ URL, Project string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		s := apiServer{ID: "id-" + r.PathValue("name"), Name: r.PathValue("name"), Project: in.Project, Transport: "http", Target: in.URL}
		g.servers = append(g.servers, s)
		reply(w, 200, s)
	})
	mux.HandleFunc("DELETE /api/mcp/servers/{id}", func(w http.ResponseWriter, r *http.Request) {
		g.servers = slices.DeleteFunc(g.servers, func(s apiServer) bool { return s.ID == r.PathValue("id") })
		reply(w, 200, map[string]any{"status": true})
	})
	mux.HandleFunc("POST /api/mcp/refresh", func(w http.ResponseWriter, _ *http.Request) {
		if g.blind {
			reply(w, 502, map[string]any{"message": "connection refused", "reason": "not_reached"})
			return
		}
		reply(w, 200, map[string]any{})
	})
	mux.HandleFunc("GET /.well-known/{about}/mcp/{rest...}", func(w http.ResponseWriter, _ *http.Request) {
		if g.signs == nil {
			reply(w, 502, map[string]any{"error": "server_error", "error_description": "it says nothing of a sign-in"})
			return
		}
		reply(w, 200, g.signs)
	})
	mux.HandleFunc("GET /api/mcp/calls", func(w http.ResponseWriter, _ *http.Request) {
		list := []any{}
		if g.call != "" {
			list = append(list, map[string]any{"id": "c1"})
		}
		reply(w, 200, map[string]any{"data": list})
	})
	mux.HandleFunc("GET /api/mcp/calls/c1", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, g.call) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		g.mu.Lock()
		defer g.mu.Unlock()
		if r.URL.Path == mcpwire.Path {
			var head mcpwire.Frame
			if err := json.NewDecoder(r.Body).Decode(&head); err != nil {
				t.Error(err)
			}
			g.sources = append(g.sources, head.Source)
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		g.told = append(g.told, r.Method+" "+r.URL.String()+" "+string(body))
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

// mcpServer is an HTTP server that answers with this status.
func mcpServer(t *testing.T, status int) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the key was sent where it need not be")
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/mcp"
}
