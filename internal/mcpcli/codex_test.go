package mcpcli

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// codexFile writes the person's settings of Codex.
func (b *box) codexFile(text string) string {
	b.t.Helper()
	return b.put(filepath.Join(b.home, ".codex", "config.toml"), text)
}

func (b *box) put(path, text string) string {
	b.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		b.t.Fatal(err)
	}
	b.write(path, text)
	return path
}

func (b *box) codex() map[string]entry {
	b.t.Helper()
	s, err := newCodex(b.cli()).settings()
	if err != nil {
		b.t.Fatal(err)
	}
	return s.user
}

// However an entry is written: after attach it has our words and all else it
// had, after detach the file is the same to the byte.
func TestCodex_ExactlyBack(t *testing.T) {
	t.Parallel()
	url := mcpServer(t, 200)
	for name, c := range map[string]struct {
		text string
		args []string // of the old command, which is npx
	}{
		"with comments":          {"# mine\nmodel = \"x\" # m\n\n# files\n[mcp_servers.files] # t\ncommand = \"npx\"  # runner\nargs = [\n  \"-y\", # yes\n  \"a b\", # last\n]\nstartup_timeout_sec = 20\n\n  [mcp_servers.files.env] # env\n  API_KEY = '" + secret + "'\n\n[tui]\nx = 1 # bell\n", []string{"-y", "a b"}},
		"no args":                {"[mcp_servers.files]\n  command = 'npx' # c\n  cwd = '/x'\n", nil},
		"no args, no last line":  {"[mcp_servers.files]\ncommand='npx'", nil},
		"empty args":             {"[mcp_servers.files]\nargs = [ ]\ncommand = \"npx\"\n", nil},
		"only a comment in args": {"[mcp_servers.files]\nargs = [ # none\n]\ncommand = \"npx\"\n", nil},
		"a comma at the end":     {"[mcp_servers.files]\ncommand = \"npx\"\nargs = [ \"a\" , ]\n", []string{"a"}},
		"two spaces":             {"[mcp_servers.files]\ncommand = \"npx\"\nargs = [  \"a\",\t\"b\"]\n", []string{"a", "b"}},
		"inline":                 {"[mcp_servers]\nfiles = { command = \"npx\", args = [\"a\"], env = { K = \"v\" } } # c\n", []string{"a"}},
		"inline, no args":        {"[mcp_servers]\nfiles = { env = { K = \"v\" }, command = \"npx\" }\n", nil},
		"all inline":             {"mcp_servers = { files = { command = \"npx\" }, b = { command = \"b\" } }\n", nil},
		"dotted":                 {"mcp_servers.files.command = \"npx\"\nmcp_servers.files.cwd = \"/x\"\n", nil},
		"dotted in a table":      {"[mcp_servers]\nfiles . command = \"npx\"\n", nil},
		"quoted keys":            {"[\"mcp_servers\".'files']\n\"command\" = '''npx'''\n\"args\" = ['''a''', \"\"\"b\nc\"\"\", \"d\\\"]#\"]\n", []string{"a", "b\nc", `d"]#`}},
		"windows lines":          {"[mcp_servers.files]\r\ncommand = \"npx\"\r\ncwd = \"x\"\r\n", nil},
		"words of ours in args":  {"[mcp_servers.files]\ncommand = \"npx\"\nargs = [\"--\", \"mcp-tap\", \"--\"]\n", []string{"--", "mcp-tap", "--"}},
		"other letters":          {"# Настройки ⚙\n[mcp_servers.files]\ncommand = \"npx\" # раннер\nargs = [\"путь <&>\"]\n", []string{"путь <&>"}},
		"two of them":            {"[mcp_servers.files]\ncommand = \"npx\"\n[mcp_servers.shop]\nurl = '" + url + "' # shop\nhttp_headers = { Authorization = \"Bearer " + secret + "\" }\n", nil},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t)
			path := b.codexFile(c.text)
			before := b.codex()
			said := b.must("", "attach", "codex", "-yes")
			now := b.codex()
			got := command(t, now["files"])
			want := append([]string{b.cli().exe, "mcp-tap", "-name", "files", "-to", b.bug.url, "--", "npx"}, c.args...)
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("command = %q, not %q", got, want)
			}
			for name, was := range before {
				lost := was.missing(now[name])
				for _, f := range lost {
					if f != "command" && f != "args" && f != "url" {
						t.Errorf("%s of %s is another", f, name)
					}
				}
			}
			if before["shop"] != nil && now["shop"].text("url") != b.bug.url+"/mcp/shop" {
				t.Errorf("shop = %s", now["shop"])
			}
			b.hasNot(said+strings.Join(b.bug.told, "")+b.read(statePath(b.home)), secret)
			b.has(b.must("", "attach", "codex", "-yes"), "Nothing to change", "goes through Buggregator already")
			b.has(b.must("", "detach", "codex"), "Put back: ")
			if got := b.read(path); got != c.text {
				t.Errorf("after detach:\n%q\nwas\n%q", got, c.text)
			}
			b.has(b.must("", "detach", "codex"), "Nothing to put back")
		})
	}
}

func TestCodex_AsksFirst(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	const text = "[mcp_servers.files]\ncommand = \"files\"\n"
	path := b.codexFile(text)
	said, err := b.run("n\n", "attach", "codex")
	if err == nil || b.read(path) != text || b.read(statePath(b.home)) != "" {
		t.Errorf("%v\n%s", err, said)
	}
	b.has(said, "Codex will reach", "stand before the command: files", path+" change, for all folders", "Nothing is changed")
}

func TestCodex_LeavesAlone(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	open := mcpServer(t, 200)
	other := filepath.Join(filepath.Dir(b.home), "other")
	path := b.codexFile(`
[mcp_servers.off]
command = "off"
enabled = false
[mcp_servers.far]
command = "far"
environment_id = "box"
[mcp_servers.browser]
url = "` + mcpServer(t, 401) + `"
[mcp_servers.keyed]
url = "` + mcpServer(t, 401) + `"
bearer_token_env_var = "K"
[mcp_servers.signed]
url = "` + open + `"
scopes = ["a"]
[mcp_servers.inurl]
url = "` + open + `?api_key=` + secret + `"
[mcp_servers.bridge]
command = "buggregator"
args = ["mcp"]
[mcp_servers.both]
command = "both"
[mcp_servers.there]
command = "there"
[mcp_servers.prof]
command = "prof"
[mcp_servers.managed]
command = "managed"
[mcp_servers.fine]
command = "fine"
[projects.'` + other + `']
trust_level = "trusted"
`)
	was := b.read(path)
	b.put(filepath.Join(b.dir, ".codex", "config.toml"), "[mcp_servers.both]\nargs = [\"x\"]\n[mcp_servers.team]\ncommand = \"team\"\n")
	b.put(filepath.Join(other, ".codex", "config.toml"), "[mcp_servers.there]\nargs = [\"x\"]\n")
	b.put(filepath.Join(b.home, ".codex", "work.config.toml"), "[mcp_servers.prof]\nargs = [\"x\"]\n")
	b.put(filepath.Join(b.cli().etc, "managed_config.toml"), "[mcp_servers.managed]\nargs = [\"x\"]\n")
	said := b.must("", "attach", "codex", "-yes")
	b.has(said, "off: left as it is, you switched it off", "far: left as it is, it runs on another machine", "browser: left as it is, it wants a sign-in", "signed: left as it is, it wants a sign-in",
		"inurl: left as it is, its address has a key", "bridge: left as it is, it is Buggregator itself", "both: left as it is, it stands in "+filepath.Join(b.dir, ".codex"), "team: left as it is, it stands in ",
		"there: left as it is, it stands in "+other, "prof: left as it is, it stands in ", "managed: left as it is, it stands in ", "2 of 2 changed")
	b.hasNot(said+b.read(statePath(b.home)), secret)
	b.must("", "detach")
	if b.read(path) != was {
		t.Error("the file is another")
	}

	b.put(filepath.Join(b.cli().etc, "requirements.toml"), "[mcp_servers.fine.identity]\ncommand = \"fine\"\n")
	b.has(b.must("", "attach", "codex", "-yes", "-only", "fine"), "fine: left as it is, ", "of your organisation")
}

// Codex looks for project files up to the top of the repository, and no higher.
func TestInRepository(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	deep := filepath.Join(root, "repo", "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "repo", ".git"), []byte("gitdir: x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := inRepository(deep); len(got) != 3 || got[0] != deep || got[2] != filepath.Join(root, "repo") {
		t.Errorf("%q", got)
	}
}

// What the person did between attach and detach stays, beside our words too.
func TestCodex_AfterChangesByHand(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	path := b.codexFile("[mcp_servers.one]\ncommand = \"one\"\nargs = [\"a\"]\n[mcp_servers.two]\ncommand = \"two\"\n[mcp_servers.three]\ncommand = \"three\"\n[mcp_servers.four]\ncommand = \"four\"\n")
	b.must("", "attach", "codex", "-yes")
	text := b.read(path)
	text = strings.Replace(text, `"one", "a"`, `"one", "a", "new"`, 1) + "startup_timeout_sec = 5 # mine\n"
	text = strings.Replace(text, `"-name", "two"`, `"-name", "mine"`, 1)
	i, j := strings.Index(text, "[mcp_servers.three]"), strings.Index(text, "[mcp_servers.four]")
	b.write(path, text[:i]+"[mcp_servers.three]\ncommand = \"other\"\n"+text[j:])
	b.has(b.must("", "detach"), "Put back: 2", "two: left as it is, you changed it", "three: left as it is, it does not go through Buggregator any more")
	got := b.read(path)
	b.has(got, "[mcp_servers.one]\ncommand = \"one\"\nargs = [\"a\", \"new\"]\n", `"mine"`, "command = \"other\"", "[mcp_servers.four]\ncommand = \"four\"\nstartup_timeout_sec = 5 # mine\n")
}

func TestCodex_BrokenOrForeign(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"[mcp_servers.x\n", "mcp_servers = 5\n", "[mcp_servers]\nx = 5\n", "[mcp_servers.x]\ncommand = \"a\"\ncommand = \"" + secret + "\"\n"} {
		b := newBox(t)
		path := b.codexFile(text)
		said, err := b.run("", "attach", "codex", "-yes")
		if err == nil || b.read(path) != text {
			t.Errorf("%q: %v", text, err)
		}
		b.has(said, path, "left as it is")
		b.hasNot(said, secret)
	}
}

// Settings are often a link into a folder in git: the link stays one.
func TestCodex_LinkAndMode(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("links need a right there")
	}
	b := newBox(t)
	const text = "[mcp_servers.files]\ncommand = \"files\"\n"
	path := b.codexFile("")
	real := b.put(filepath.Join(b.home, "dotfiles", "codex.toml"), text)
	if err := os.Chmod(real, 0o640); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path)
	if err := os.Symlink(real, path); err != nil {
		t.Fatal(err)
	}
	b.must("", "attach", "codex", "-yes")
	b.has(b.read(real), "mcp-tap")
	b.must("", "detach")
	info, _ := os.Lstat(path)
	mode, _ := os.Stat(real)
	if b.read(real) != text || info.Mode()&os.ModeSymlink == 0 || mode.Mode().Perm() != 0o640 {
		t.Errorf("%q %v %v", b.read(real), info.Mode(), mode.Mode())
	}
}

// As in the sandbox of Codex: nothing is changed, our own file neither.
func TestCodex_ReadOnly(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	path := b.codexFile("[mcp_servers.files]\ncommand = \"files\"\n")
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		f.Close()
		t.Skip("root writes everywhere")
	}
	said, err := b.run("", "attach", "codex", "-yes")
	if err == nil || b.read(statePath(b.home)) != "" {
		t.Error(err)
	}
	b.has(said, "nothing is changed", "in a terminal")
}

// The file is read again right before it is written.
func TestTextAgent_ChangedMeanwhile(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	path := b.codexFile("[mcp_servers.files]\ncommand = \"files\"\n")
	was, err := tomlFormat.read(path)
	if err != nil {
		t.Fatal(err)
	}
	b.write(path, "model = \"new\"\n")
	if err := newCodex(b.cli()).replace(was, []byte("old")); err == nil || b.read(path) != "model = \"new\"\n" {
		t.Errorf("%v: %q", err, b.read(path))
	}
}

func TestAttach_SaysWhatIsHere(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	said, err := b.run("", "attach")
	if err == nil {
		t.Error("nothing was attached")
	}
	b.has(said, "No program", "claude (Claude Code), codex (Codex), cursor (Cursor), vscode (VS Code), copilot (GitHub Copilot)")
	b.codexFile("[mcp_servers.a]\ncommand = \"a\"\n")
	said, _ = b.run("", "attach")
	b.has(said, "codex    Codex, MCP servers: 1", "buggregator mcp attach codex")
	b.hasNot(said, "Claude Code")
	b.setLocal(`{"files": {"command": "files"}, "b": {"command": "b"}}`)
	said, _ = b.run("", "attach", "-yes")
	b.has(said, "claude   Claude Code, MCP servers: 2", "codex    Codex, MCP servers: 1", "Nothing is changed")
	if len(b.bug.told) != 0 || b.read(b.log) != "" {
		t.Errorf("told %v", b.bug.told)
	}
}

// Without a name detach is for all programs, and a broken one does not keep the
// others.
func TestDetach_All(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	const text = "[mcp_servers.files]\ncommand = \"files\"\n"
	path := b.codexFile(text)
	b.setLocal(`{"files": {"command": "files"}}`)
	was := b.local()["files"].hash()
	b.must("", "attach", "claude", "-yes")
	b.must("", "attach", "codex", "-yes")
	b.has(b.must("", "detach", "claude"), "Start Claude Code again in this folder")
	b.has(b.read(path), "mcp-tap")
	b.must("", "attach", "claude", "-yes")
	good := b.read(b.file)
	b.write(b.file, "{broken")
	said, err := b.run("", "detach")
	if err == nil || b.read(path) != text {
		t.Errorf("%v\n%s", err, said)
	}
	b.write(b.file, good)
	b.must("", "detach")
	if b.local()["files"].hash() != was {
		t.Errorf("claude = %s", b.local())
	}
}

// The file of the whole machine lies under the person's one, key by key.
func TestCodex_MachineFile(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	machine := b.put(filepath.Join(b.cli().etc, "config.toml"), "[mcp_servers.f]\nargs = [\"--root\", \"/data\"]\n")
	const text = "[mcp_servers.f]\ncommand = \"/opt/f\"\n"
	path := b.codexFile(text)
	b.has(b.must("", "attach", "codex", "-yes"), "f: left as it is, it stands in "+machine+" too")
	if b.read(path) != text {
		t.Error(b.read(path))
	}
}

// The person took the file away, or Codex as a whole.
func TestCodex_FileGone(t *testing.T) {
	t.Parallel()
	for _, gone := range []string{"config.toml", ""} {
		b := newBox(t)
		path := b.codexFile("[mcp_servers.files]\ncommand = \"files\"\n")
		b.must("", "attach", "codex", "-yes")
		if err := os.RemoveAll(filepath.Join(filepath.Dir(path), gone)); err != nil {
			t.Fatal(err)
		}
		b.has(b.must("", "detach"), "files: left as it is, you removed it")
		b.has(b.must("", "detach"), "Nothing to put back")
	}
}

// Comments and a new name given by hand after attach.
func TestCodex_HandInOurWords(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ text, old, new, want, said string }{
		"comment, no args before":            {"[mcp_servers.f]\ncommand = \"f\"\n", `"f"]`, "\"f\", # by hand\n]", "[mcp_servers.f]\ncommand = \"f\"\nargs = [ # by hand\n]\n", "Put back: 1"},
		"comment after our words":            {"[mcp_servers.f]\ncommand = \"f\"\nargs = [\"a\"]\n", `"f", "a"`, "\"f\", # by hand\n\"a\"", "[mcp_servers.f]\ncommand = \"f\"\nargs = [# by hand\n\"a\"]\n", "Put back: 1"},
		"comment among our words":            {"[mcp_servers.f]\ncommand = \"f\"\nargs = [\"a\"]\n", `"--",`, "\"--\", # by hand\n", "", "f: left as it is, there is a comment"},
		"a comma at the end":                 {"[mcp_servers.f]\ncommand = \"f\"\nargs = []\n", `"f"]`, `"f",]`, "[mcp_servers.f]\ncommand = \"f\"\nargs = []\n", "Put back: 1"},
		"another name":                       {"[mcp_servers.f]\ncommand = \"f\"\n", "servers.f]", "servers.g]", "[mcp_servers.g]\ncommand = \"f\"\n", "Put back: 1"},
		"another name, a new one of the old": {"[mcp_servers.f]\ncommand = \"f\"\n", "[mcp_servers.f]", "[mcp_servers.f]\ncommand = \"new\"\n[mcp_servers.g]", "[mcp_servers.f]\ncommand = \"new\"\n[mcp_servers.g]\ncommand = \"f\"\n", "Put back: 1"},
	} {
		b := newBox(t)
		path := b.codexFile(c.text)
		b.must("", "attach", "codex", "-yes")
		hand := strings.Replace(b.read(path), c.old, c.new, 1)
		b.write(path, hand)
		b.has(b.must("", "detach"), c.said)
		if got, want := b.read(path), firstOf(c.want, hand); got != want {
			t.Errorf("%s:\n%q, not\n%q", name, got, want)
		}
	}
}
