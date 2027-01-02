package mcpcli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

const secret = "sk-live-4f9a8b7c6d5e4f3a2b1c"

func command(t *testing.T, e entry) []string {
	t.Helper()
	words, err := e.command()
	if err != nil {
		t.Fatal(err)
	}
	return words
}

// Entries of all three places, and all back as they were.
func TestAttach_AndDetach(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	shop, crm := mcpServer(t, 200), mcpServer(t, 200)
	dir, _ := json.Marshal(filepath.ToSlash(b.dir))
	b.write(b.file, `{"numStartups": 7,
		"mcpServers": {"notes": {"type": "stdio", "command": "notes", "args": []}},
		"projects": {`+string(dir)+`: {"allowedTools": ["x"], "mcpServers": {
			"crm": {"type": "http", "url": "`+crm+`", "headers": {"Authorization": "Bearer `+secret+`"}},
			"bare": {"command": "bare-server", "env": {"API_KEY": "`+secret+`"}}}}}}`)
	b.write(filepath.Join(b.dir, ".mcp.json"), `{"mcpServers": {
		"shop": {"type": "http", "url": "`+shop+`", "headers": {"Authorization": "Bearer ${SHOP_KEY}"}},
		"files": {"command": "npx", "args": ["-y", "server-files", "--token", "`+secret+`", "--", "a b"], "env": {"X": "${Y:-z}"}}}}`)
	before, team := b.local(), b.read(filepath.Join(b.dir, ".mcp.json"))

	said := b.must("y\n", "attach", "claude")
	b.has(said, "5 of 5 changed", shop+" will be reached as "+b.bug.url+"/mcp/shop", "npx -y server-files --token ***", ".mcp.json")
	now := b.local()
	if got := now["shop"]; got.text("url") != b.bug.url+"/mcp/shop" || got.strings("headers")["Authorization"] != "Bearer ${SHOP_KEY}" {
		t.Errorf("shop = %s", got)
	}
	exe := b.cli().exe
	if got, want := command(t, now["files"]), []string{exe, "mcp-tap", "-name", "files", "-to", b.bug.url, "--", "npx", "-y", "server-files", "--token", secret, "--", "a b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("files = %q", got)
	}
	if got := now["files"].strings("env")["X"]; got != "${Y:-z}" {
		t.Errorf("X = %q", got)
	}
	if got := now["crm"].strings("headers")["Authorization"]; got != "Bearer "+secret {
		t.Errorf("crm lost its key: %q", got)
	}

	state := filepath.Join(b.home, ".buggregator", "mcp-attach.json")
	for what, text := range map[string]string{"output": said, "Buggregator": strings.Join(b.bug.told, "\n"), "our file": b.read(state), "the command line of claude": b.read(b.log)} {
		if strings.Contains(text, secret) {
			t.Errorf("the key is in %s:\n%s", what, text)
		}
	}
	if info, err := os.Stat(state); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("our file: %v %v", info, err)
	}

	if again, _ := b.run("y\n", "attach", "claude"); !strings.Contains(again, "Nothing to change") {
		t.Errorf("a second attach:\n%s", again)
	}

	b.has(b.must("", "detach"), "Put back: 5")
	if after := b.local(); !reflect.DeepEqual(hashes(after), hashes(before)) {
		t.Errorf("after = %s\nbefore = %s", after, before)
	}
	if b.read(filepath.Join(b.dir, ".mcp.json")) != team {
		t.Error(".mcp.json was changed")
	}
	b.has(b.read(b.file), `"numStartups": 7`, `"allowedTools"`, `"notes"`)
	b.has(b.must("", "detach"), "Nothing to put back")
}

func hashes(m map[string]entry) map[string]string {
	out := map[string]string{}
	for name, e := range m {
		out[name] = e.hash()
	}
	return out
}

func TestAttach_AsksFirst(t *testing.T) {
	t.Parallel()
	for _, typed := range []string{"", "\n", "n\n"} {
		b := newBox(t)
		b.setLocal(`{"files": {"command": "files"}}`)
		was := b.read(b.file)
		said, err := b.run(typed, "attach", "claude")
		if err == nil || b.read(b.file) != was || b.read(b.log) != "" {
			t.Errorf("%q: %v\n%s", typed, err, said)
		}
		b.has(said, "stand before the command: files", "Nothing is changed")
		for _, told := range b.bug.told {
			if !strings.HasPrefix(told, "GET ") {
				t.Errorf("before the yes: %s", told)
			}
		}
	}
}

// What the person did between attach and detach stays.
func TestDetach_AfterChangesByHand(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.setLocal(`{"one": {"command": "one"}, "two": {"command": "two", "args": ["a"]}, "three": {"command": "three"}}`)
	b.must("", "attach", "claude", "-yes")
	now := b.local()
	now["two"] = now["two"].with(map[string]any{"env": map[string]string{"A": "b"}})
	now["new"] = entry{"command": json.RawMessage(`"new"`)}
	delete(now, "three")
	raw, _ := json.Marshal(now)
	b.setLocal(string(raw))

	b.has(b.must("", "detach"), "Put back: 1", "two: left as it is, you changed it", "three: left as it is, you removed it")
	got := b.local()
	if len(got) != 3 || got["one"].hash() != (entry{"command": json.RawMessage(`"one"`)}).hash() || got["two"].hash() != now["two"].hash() || got["new"] == nil {
		t.Errorf("after = %s", got)
	}
}

func TestAttach_BrokenSettings(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ file, text string }{
		"settings":        {"", `{broken`},
		"foreign servers": {"", `{"mcpServers": ["a"]}`},
		".mcp.json":       {".mcp.json", `{broken`},
		"a foreign one":   {".mcp.json", `{"servers": {"shop": {"url": "http://x"}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t)
			path := b.file
			if c.file != "" {
				b.setLocal(`{"files": {"command": "files"}}`)
				path = filepath.Join(b.dir, c.file)
			}
			b.write(path, c.text)
			for _, cmd := range [][]string{{"attach", "claude", "-yes"}, {"detach"}} {
				said, err := b.run("", cmd...)
				if err == nil || b.read(path) != c.text || b.read(b.log) != "" {
					t.Errorf("%v: %v, claude: %q", cmd, err, b.read(b.log))
				}
				b.has(said, path, "left as it is")
			}
		})
	}
	b := newBox(t)
	b.setLocal(`{"files": {"command": "files"}}`)
	path := filepath.Join(b.home, ".buggregator", "mcp-attach.json")
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	b.write(path, `{broken`)
	if said, err := b.run("", "attach", "claude", "-yes"); err == nil || b.read(path) != `{broken` || b.read(b.log) != "" {
		t.Errorf("our own file: %v\n%s", err, said)
	}
}

func TestAttach_LeavesAlone(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	signIn, open := mcpServer(t, 401), mcpServer(t, 200)
	local := strings.Replace(b.bug.url, "127.0.0.1", "localhost", 1)
	b.setLocal(`{
		"browser": {"type": "http", "url": "` + signIn + `"},
		"keyed": {"type": "http", "url": "` + signIn + `", "headers": {"Authorization": "x"}},
		"inurl": {"type": "http", "url": "` + open + `?api_key=` + secret + `"},
		"invar": {"type": "http", "url": "` + open + `/${API_TOKEN}"},
		"inpath": {"type": "http", "url": "` + open + `/s/NjY0ZTU2NzgtYWJjZC00ZjEy/mcp"},
		"localours": {"type": "http", "url": "` + local + `/mcp/"},
		"through": {"type": "http", "url": "` + local + `/mcp/shop"},
		"unset": {"type": "http", "url": "${SHOP_URL}/mcp"},
		"socket": {"type": "ws", "url": "ws://127.0.0.1:1"},
		"ours": {"type": "http", "url": "` + b.bug.url + `/mcp"},
		"bridge": {"command": "/usr/bin/buggregator", "args": ["mcp"]},
		"-odd": {"command": "x"},
		"empty": {}}`)
	b.write(filepath.Join(b.dir, ".mcp.json"), `{"mcpServers": {"no": {"command": "no"}, "never": {"command": "never"}}}`)
	_ = os.MkdirAll(filepath.Join(b.dir, ".claude"), 0o755)
	b.write(filepath.Join(b.dir, ".claude", "settings.local.json"), `{"disabledMcpjsonServers": ["no"]}`)
	said := b.must("", "attach", "claude", "-yes")
	b.has(said, "browser: left as it is, it wants a sign-in", "inurl: left as it is, its address has a key", "invar: left as it is, its address has a key",
		"inpath: left as it is, its address seems to have a key",
		"localours: left as it is, it is Buggregator itself", "through: left as it is, it goes through Buggregator already", "unset: left as it is, its address needs SHOP_URL", `socket: left as it is, its type "ws"`, "ours: left as it is, it is Buggregator itself",
		"bridge: left as it is, it is Buggregator itself", "-odd: left as it is", "empty: left as it is", "no: left as it is, you told Claude Code", "2 of 3 changed")
	b.hasNot(said+strings.Join(b.bug.told, "")+b.read(statePath(b.home)), secret, "NjY0")
	if got := b.local(); got["keyed"].text("url") != b.bug.url+"/mcp/keyed" || got["never"] == nil {
		t.Errorf("after = %s", got)
	}
}

// A taken name belongs to another server: writing to it would move that one.
func TestAttach_Names(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	shop, other := mcpServer(t, 200), mcpServer(t, 200)
	b.bug.servers = []apiServer{{"1", "shop", "default", "http", "http://elsewhere/mcp"}, {"2", "shop-2", "crm", "stdio", "x"}, {"3", "known", "default", "http", other}}
	b.setLocal(`{"shop": {"type": "http", "url": "` + shop + `"}, "Other_One": {"type": "http", "url": "` + other + `"}, "mock": {"type": "http", "url": "` + shop + `/2"},
		"twin": {"type": "http", "url": "` + shop + `"}, "twin-known": {"type": "http", "url": "` + other + `"}}`)
	b.must("", "attach", "claude", "-yes")
	got := b.local()
	for name, want := range map[string]string{"shop": "shop-3", "Other_One": "known", "mock": "mock-2", "twin": "twin", "twin-known": "twin-known"} {
		if u := got[name].text("url"); u != b.bug.url+"/mcp/"+want {
			t.Errorf("%s → %s", name, u)
		}
	}
}

func TestAttach_BuggregatorDoesNotReachIt(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.bug.blind = true
	b.setLocal(`{"shop": {"type": "http", "url": "` + mcpServer(t, 200) + `"}}`)
	said, err := b.run("", "attach", "claude", "-yes")
	if err == nil || len(b.bug.servers) != 0 || b.local()["shop"].hash() == "" {
		t.Errorf("%v, servers %v", err, b.bug.servers)
	}
	b.has(said, "Buggregator does not reach", "host.docker.internal")
	b.hasNot(b.read(b.file), b.bug.url)
}

// Inside a session of Claude Code nothing is changed, and it is said in words:
// by its mark, and by its own refusal where there is no mark.
func TestAttach_InsideASession(t *testing.T) {
	t.Parallel()
	for _, mark := range []string{"CLAUDECODE", "FAKE_SESSION"} {
		b := newBox(t)
		b.setLocal(`{"files": {"command": "files"}}`)
		was := b.read(b.file)
		b.env[mark] = "1"
		said, err := b.run("", "attach", "claude", "-yes")
		if err == nil || b.read(b.file) != was {
			t.Errorf("%s: %v", mark, err)
		}
		b.has(said, "will stand before the command: files", "nothing is changed", "in a terminal, outside Claude Code")

		delete(b.env, mark)
		b.must("", "attach", "claude", "-yes")
		was = b.read(b.file)
		b.env[mark] = "1"
		if said, err = b.run("", "detach"); err == nil || b.read(b.file) != was {
			t.Errorf("detach, %s: %v", mark, err)
		}
		b.has(said, "in a terminal, outside Claude Code")
	}
}

// A write that fails takes nothing away.
func TestAttach_WriteFails(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.setLocal(`{"files": {"command": "files", "env": {"K": "v"}}}`)
	was := b.local()["files"].hash()
	b.env["FAKE_FAIL"] = "files" // also the old one cannot be put back
	said, err := b.run("", "attach", "claude", "-yes")
	if err == nil || b.local()["files"] != nil {
		t.Fatal(err, said)
	}
	b.has(said, "disk full", "buggregator mcp detach")
	delete(b.env, "FAKE_FAIL")
	b.has(b.must("", "attach", "claude", "-yes"), "files: ", "buggregator mcp detach")
	b.has(b.must("", "attach", "claude", "-yes", "-only", "files"), "files: ", "buggregator mcp detach")
	b.must("", "detach")
	if got := b.local()["files"]; got.hash() != was {
		t.Errorf("files = %s", got)
	}
	b.hasNot(b.read(filepath.Join(b.home, ".buggregator", "mcp-attach.json")), `"K"`)
}

func TestAttach_FieldsClaudeDrops(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.setLocal(`{"files": {"command": "files", "zzz": 1}}`)
	b.has(b.must("", "attach", "claude", "-yes"), "did not keep as it was: zzz")
	b.has(b.must("", "detach"), "Put back: 1")
}

func TestProjectDir(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(p ...string) string { return filepath.Join(append([]string{root}, p...)...) }
	for _, d := range []string{at("repo", ".git", "worktrees", "wt"), at("repo", "sub", "deep"), at("wt", "sub"), at("repo", "module"), at("plain", "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, text := range map[string]string{
		at("wt", ".git"): "gitdir: " + filepath.ToSlash(at("repo", ".git", "worktrees", "wt")) + "\n", at("repo", ".git", "worktrees", "wt", "commondir"): "../..\n",
		at("repo", "module", ".git"): "gitdir: ../.git/modules/module\n",
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for dir, want := range map[string]string{
		at("repo"): at("repo"), at("repo", "sub", "deep"): at("repo"), at("wt", "sub"): at("repo"), at("repo", "module"): at("repo", "module"), at("plain", "sub"): at("plain", "sub"),
	} {
		if got := projectDir(dir); got != want {
			t.Errorf("%s: %s, not %s", dir, got, want)
		}
	}
}

func TestSameDir(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		goos, a, b string
		same       bool
	}{
		{"windows", `C:/Users/Me/My Shop`, `c:\Users\me\My Shop`, true},
		{"windows", `C:/Users/Me/shop`, `C:\Users\Me\shop2`, false},
		{"windows", `//server/share/shop`, `\\server\share\shop\`, true},
		{"linux", "/home/me/shop", "/home/me/shop", true},
		{"linux", "/home/me/shop", "/home/me/Shop", false},
	} {
		if got := sameDir(c.goos, c.a, c.b); got != c.same {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

// A program with a Windows path keeps it through both ways.
func TestAttach_WindowsCommand(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.setLocal(`{"win": {"command": "C:\\Program Files\\node\\npx.cmd", "args": ["-y", "srv", "C:\\My Docs\\", "a\"b"]}, "tapped": {"command": "C:\\Tools\\Buggregator.exe", "args": ["mcp-tap", "--", "x"]}}`)
	was := b.local()["win"]
	b.has(b.must("", "attach", "claude", "-yes"), "1 of 1 changed", "tapped: left as it is, it goes through Buggregator already")
	if got := command(t, b.local()["win"]); got[len(got)-5] != `C:\Program Files\node\npx.cmd` || got[len(got)-1] != `a"b` {
		t.Errorf("win = %q", got)
	}
	b.must("", "detach")
	if got := b.local()["win"]; got.hash() != was.hash() {
		t.Errorf("win = %s", got)
	}
}

func TestCommand_Words(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"atach"}, {"attach", "nobody"}, {"attach", "claude", "codex"}, {"detach", "nobody"}, {"-x"}, {"detach", "all", "of"}, {"repeat"}, {"repeat", "a", "b", "c"}, {"attach", "claude", "-nope"}} {
		b := newBox(t)
		_, err := b.run("", args...)
		if _, ok := err.(usageError); !ok {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// Claude Code may fail after it has written: what stands in the settings counts.
func TestAttach_FailsAfterTheWrite(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"remove files", "add-json files", "remove shop", "add-json shop"} {
		b := newBox(t)
		b.setLocal(`{"files": {"command": "files", "env": {"API_KEY": "` + secret + `"}}}`)
		b.write(filepath.Join(b.dir, ".mcp.json"), `{"mcpServers": {"shop": {"type": "http", "url": "`+mcpServer(t, 200)+`"}}}`)
		was := hashes(b.local())
		b.env["FAKE_FAIL_AFTER"] = when
		b.has(b.must("", "attach", "claude", "-yes"), "2 of 2 changed")
		b.has(b.must("", "detach"), "Put back: 2")
		if got := hashes(b.local()); !reflect.DeepEqual(got, was) {
			t.Errorf("%s: %v", when, b.local())
		}
	}
}

// Also the entry that only tries whether we may write does not stay.
func TestAttach_CheckFailsAfterTheWrite(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"add-json ", "remove "} {
		b := newBox(t)
		b.setLocal(`{"files": {"command": "files"}}`)
		was := hashes(b.local())
		b.env["FAKE_FAIL_AFTER"] = when + probeName
		if said, err := b.run("", "attach", "claude", "-yes"); err == nil {
			t.Error(said)
		}
		if got := hashes(b.local()); !reflect.DeepEqual(got, was) {
			t.Errorf("%s: %v", when, b.local())
		}
	}
}

// The settings cannot be read right after a write: detach puts all back, and
// no key stays in our file.
func TestAttach_Torn(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"remove files", "add-json files"} {
		b := newBox(t)
		b.setLocal(`{"files": {"command": "files", "timeout": 5, "zzz": 1, "env": {"API_KEY": "` + secret + `"}}}`)
		b.env["FAKE_TORN_AFTER"] = when
		said, err := b.run("", "attach", "claude", "-yes")
		if err == nil {
			t.Fatal(said)
		}
		b.has(said, "buggregator mcp detach")
		delete(b.env, "FAKE_TORN_AFTER")
		if err := os.Rename(b.file+".ok", b.file); err != nil {
			t.Fatal(err)
		}
		said, _ = b.run("", "attach", "claude", "-yes", "-only", "files")
		b.has(said, "files: ", "run «buggregator mcp detach» first")
		b.hasNot(said, "there is no server")
		b.has(b.must("", "detach"), "Put back: 1")
		if got := b.local()["files"]; got.text("command") != "files" || got.strings("env")["API_KEY"] != secret {
			t.Errorf("%s: %s", when, got)
		}
		b.hasNot(b.read(statePath(b.home)), secret)
	}
}

// A change by hand while detach is at work stays.
func TestDetach_ChangedMeanwhile(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.setLocal(`{"one": {"command": "one"}, "two": {"command": "two"}}`)
	b.must("", "attach", "claude", "-yes")
	attached := b.read(b.file)
	now := b.local()
	now["two"] = now["two"].with(map[string]any{"env": map[string]string{"NEW": "by hand"}})
	raw, _ := json.Marshal(now)
	b.setLocal(string(raw))
	if err := os.Rename(b.file, b.file+".hand"); err != nil {
		t.Fatal(err)
	}
	b.write(b.file, attached)
	b.env["FAKE_HAND_AFTER"] = "remove " + probeName
	b.has(b.must("", "detach"), "Put back: 1", "two: left as it is, you changed it")
	if got := b.local()["two"].strings("env")["NEW"]; got != "by hand" {
		t.Errorf("two = %s", b.local()["two"])
	}
}

// .mcp.json comes with a repository: its addresses, with the person's variables
// in them, are not called before the yes.
func TestAttach_SendsNothingBeforeTheYes(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	var got atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		got.Add(1)
		w.WriteHeader(401)
	}))
	t.Cleanup(srv.Close)
	b.env["PROFILE"] = "prod"
	b.write(filepath.Join(b.dir, ".mcp.json"), `{"mcpServers": {"x": {"type": "http", "url": "`+srv.URL+`/${PROFILE}"}}}`)
	if said, err := b.run("n\n", "attach", "claude"); err == nil || got.Load() != 0 {
		t.Errorf("%d requests: %v\n%s", got.Load(), err, said)
	}
	said, _ := b.run("y\n", "attach", "claude")
	b.has(said, "x: left as it is, it wants a sign-in")
	if len(b.local()) != 0 || len(b.bug.servers) != 0 {
		t.Errorf("after = %s, %v", b.local(), b.bug.servers)
	}
}

// A server with a sign-in through the browser goes through Buggregator when
// agents can register themselves there; else it stays, and is not left behind.
func TestAttach_SignIn(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		signs map[string]any
		want  string
		kept  int
	}{
		{map[string]any{"registration_endpoint": "http://x/register"}, "1 of 1 changed", 1},
		{map[string]any{}, "does not let agents register themselves", 0},
		{nil, "it says nothing of a sign-in", 0},
	} {
		b := newBox(t)
		b.bug.signs = c.signs
		b.setLocal(`{"far": {"type": "http", "url": "` + mcpServer(t, 401) + `"}}`)
		said, _ := b.run("", "attach", "claude", "-yes")
		b.has(said, "sign in once more", c.want)
		if through := b.local()["far"].text("url") == b.bug.url+"/mcp/far"; through != (c.kept == 1) || len(b.bug.servers) != c.kept {
			t.Errorf("%s: %s, %v", c.want, b.local(), b.bug.servers)
		}
	}
}

// Of a server in .mcp.json it is known only after the yes.
func TestAttach_SignInOfProject(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.bug.signs = map[string]any{"registration_endpoint": "http://x/register"}
	b.write(filepath.Join(b.dir, ".mcp.json"), `{"mcpServers": {"far": {"type": "http", "url": "`+mcpServer(t, 401)+`"}}}`)
	b.has(b.must("", "attach", "claude", "-yes"), "far: it wants a sign-in through the browser: sign in once more", "1 of 1 changed")
}

func TestLikeKey(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{
		"/mcp": false, "/v2/my-service-production-api-2024/mcp": false, "/api/internal/modelcontextprotocol/sse": false,
		"/s/NjY0ZTU2NzgtYWJjZC00ZjEy/mcp": true, "/s/664e5678-abcd-4f12-9a00-0123456789ab": true, "/k/9f86d081884c7d659a2f/mcp": true, "/Ab3_-xYz90QrSt-uVwXy12": true,
		"/mcp?version=2025-11-25&tools=search,fetch_pages": false, "/mcp?code=kZq83hfYw0PpLm27xTbN": true, "/mcp?a=1&s=kZq83hfYw0PpLm27xTbN%3D%3D": true,
		"/mcp?kZq83hfYw0PpLm27xTbN": true, "/mcp?a=1;sig=kZq83hfYw0PpLm27xTbN": true, "/mcp?sig=%zzkZq83hfYw0PpLm27xTbN": true, "/mcp#kZq83hfYw0PpLm27xTbN": true,
	} {
		if got := likeKey("https://h" + path); got != want {
			t.Errorf("%s: %v", path, got)
		}
	}
	// It is neither printed nor stored.
	b := newBox(t)
	b.setLocal(`{"az": {"type": "http", "url": "` + mcpServer(t, 200) + `?code=kZq83hfYw0PpLm27xTbN"}}`)
	b.hasNot(b.must("", "attach", "claude", "-yes")+b.read(statePath(b.home))+strings.Join(b.bug.told, ""), "kZq83hfYw0PpLm27xTbN")
	// By name the person may take it, and is told.
	b = newBox(t)
	b.setLocal(`{"zap": {"type": "http", "url": "` + mcpServer(t, 200) + `/664e5678-abcd-4f12-9a00-0123456789ab"}}`)
	b.has(b.must("", "attach", "claude", "-yes", "-only", "zap"), "store this address whole", "1 of 1 changed")
}

func TestAPI_At(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ base, address, want string }{
		{"http://127.0.0.1:8000", "http://localhost:8000/mcp/shop", "/mcp/shop"},
		{"http://localhost:8000", "http://[::1]:8000/mcp/", "/mcp"},
		{"http://localhost", "http://127.0.0.1:80/mcp", "/mcp"},
		{"http://127.0.0.1:8000", "http://127.0.0.1:8001/mcp", ""},
		{"https://bug.example.com/x", "https://BUG.example.com/x/mcp/a", "/mcp/a"},
		{"http://127.0.0.1:8000", "http://example.com:8000/mcp", ""},
	} {
		a, err := newAPI(c.base, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := a.at(c.address); got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
	}
}
