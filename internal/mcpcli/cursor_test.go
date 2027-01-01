package mcpcli

import (
	"path/filepath"
	"strings"
	"testing"
)

func (b *box) cursorFile(text string) string {
	b.t.Helper()
	return b.put(filepath.Join(b.home, ".cursor", "mcp.json"), text)
}

func (b *box) cursor() map[string]entry {
	b.t.Helper()
	s, err := newCursor(b.cli()).settings()
	if err != nil {
		b.t.Fatal(err)
	}
	return s.user
}

func TestCursor_ExactlyBack(t *testing.T) {
	t.Parallel()
	url := mcpServer(t, 200)
	for name, c := range map[string]struct {
		text string
		args []string
	}{
		"with comments":         {"{\n  // mine, \"x\": {\n  \"mcpServers\": {\n    \"files\": { \"command\": \"npx\", /* c */ \"args\": [\n      \"-y\", // yes\n      \"a//b\", \"${env:X}\",\n    ], \"env\": {\"API_KEY\": \"" + secret + "\"}, \"zzz\": 1 }, // tail\n  },\n}\n", []string{"-y", "a//b", "${env:X}"}},
		"no args":               {"{\"mcpServers\": {\"files\": {\"command\": \"npx\"}}}", nil},
		"no args, more after":   {"{\r\n\t\"mcpServers\": {\r\n\t\t\"files\": {\r\n\t\t\t\"command\": \"npx\", // c\r\n\t\t\t\"env\": {}\r\n\t\t}\r\n\t}\r\n}\r\n", nil},
		"empty args":            {"{\"mcpServers\": {\"files\": {\"args\": [ ], \"command\" : \"npx\"}}}", nil},
		"comment alone in args": {"{\"mcpServers\": {\"files\": {\"args\": [ /* , */ ], \"command\": \"npx\",}}}", nil},
		"escapes":               {`{"mcpServers": {"files": {"command": "\u006epx", "args": ["a\"]//", "C:\\x\\", "путь <&>"]}}} // end`, []string{`a"]//`, `C:\x\`, "путь <&>"}},
		"two with one name":     {`{"mcpServers": {"files": {"command": "old", "args": ["z"]}, "files": {"command": "npx"}}}`, nil},
		"with a remote one":     {`{"mcpServers": {"files": {"command": "npx"}, "shop": {"url": "` + url + `" /* shop */, "headers": {"Authorization": "Bearer ` + secret + `"}}}}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBox(t)
			path := b.cursorFile(c.text)
			before := b.cursor()
			said := b.must("", "attach", "cursor", "-yes")
			now := b.cursor()
			want := append([]string{b.cli().exe, "mcp-tap", "-name", "files", "-to", b.bug.url, "--", "npx"}, c.args...)
			if got := command(t, now["files"]); strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("command = %q, not %q", got, want)
			}
			if before["shop"] != nil && (now["shop"].text("url") != b.bug.url+"/mcp/shop" || now["shop"].strings("headers")["Authorization"] != "Bearer "+secret) {
				t.Errorf("shop = %s", now["shop"])
			}
			b.hasNot(said+strings.Join(b.bug.told, "")+b.read(statePath(b.home)), secret)
			b.has(b.must("", "attach", "cursor", "-yes"), "Nothing to change", "goes through Buggregator already")
			b.has(b.must("", "detach"), "Put back: ")
			if got := b.read(path); got != c.text {
				t.Errorf("after detach:\n%q\nwas\n%q", got, c.text)
			}
		})
	}
}

// An editor may write the file anew between attach and detach.
func TestCursor_WrittenAnew(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	path := b.cursorFile(`{"mcpServers": {"a": {"command": "a"}, "b": {"command": "b", "args": ["x"]}}}`)
	was := b.cursor()
	b.must("", "attach", "cursor", "-yes")
	text := b.read(path)
	for _, s := range []string{"{", "[", ","} {
		text = strings.ReplaceAll(text, s, s+"\n   ")
	}
	b.write(path, text)
	b.has(b.must("", "detach"), "Put back: 2")
	now := b.cursor()
	if now["a"].hash() != was["a"].hash() || now["b"].hash() != was["b"].hash() {
		t.Errorf("after = %s", b.read(path))
	}
}

func TestCursor_LeavesAlone(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	open := mcpServer(t, 200)
	b.cursorFile(`{"mcpServers": {"both": {"command": "both"}, "signed": {"url": "` + open + `", "auth": {"CLIENT_ID": "x"}}, "browser": {"url": "` + mcpServer(t, 401) + `"},
		"var": {"url": "` + open + `/${env:X}"}, "fine": {"command": "fine"}}}`)
	project := b.put(filepath.Join(b.dir, ".cursor", "mcp.json"), `{"mcpServers": {"both": {"command": "theirs"}, "team": {"command": "team"}}}`)
	said := b.must("", "attach", "cursor", "-yes")
	b.has(said, "both: left as it is, it stands in "+project, "team: left as it is, it stands in "+project, "signed: left as it is, it wants a sign-in",
		"browser: left as it is, it wants a sign-in", "var: left as it is, its address has a variable", "1 of 1 changed")
}

func TestCursor_Broken(t *testing.T) {
	t.Parallel()
	for _, text := range []string{`{"mcpServers": `, `[]`, `{"mcpServers": []}`, `{"mcpServers": {"a": 5}}`, `{"mcpServers": {}} /* x`, `{"a" /* " */ 1}`, `{"mcpServers": {"a": {"command": "x"},,}}`} {
		b := newBox(t)
		path := b.cursorFile(text)
		said, err := b.run("", "attach", "cursor", "-yes")
		if err == nil || b.read(path) != text {
			t.Errorf("%q: %v", text, err)
		}
		b.has(said, path, "left as it is")
	}
}

// What a person wrote by hand between attach and detach stays, and the file
// stays one that Cursor reads.
func TestCursor_ByHand(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ old, hand, want string }{
		"comment after the key":      {`"args": [`, `"args": /* mine */ [`, `"args": /* mine */ []`},
		"line comment after the key": {`"args": [`, "\"args\": // mine\n[", "\"args\": // mine\n[]"},
		"comma after a comment":      {`"f"]`, `"f" /* mine */,]`, ""},
	} {
		b := newBox(t)
		path := b.cursorFile(`{"mcpServers": {"f": {"command": "f"}}}`)
		b.must("", "attach", "cursor", "-yes")
		hand := strings.Replace(b.read(path), c.old, c.hand, 1)
		b.write(path, hand)
		said := b.must("", "detach", "cursor")
		got := b.read(path)
		if c.want == "" { // no way back: untouched, with a reason
			b.has(said, "left as it is")
			if got != hand {
				t.Errorf("%s: %s", name, got)
			}
			continue
		}
		b.has(got, c.want)
		b.hasNot(got, "mcp-tap")
	}
}

// The entry of a record has another name now, and a new server its old one.
func TestCursor_RenamedThenAttach(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	path := b.cursorFile(`{"mcpServers": {"f": {"command": "f"}}}`)
	b.must("", "attach", "cursor", "-yes")
	b.write(path, strings.Replace(b.read(path), `{"f":`, `{"f": {"command": "new"}, "g":`, 1))
	b.has(b.must("", "attach", "cursor", "-yes"), "1 of 1 changed")
	b.has(b.must("", "detach", "cursor"), "Put back: 2")
	if got := b.read(path); got != `{"mcpServers": {"f": {"command": "new"}, "g": {"command": "f"}}}` {
		t.Error(got)
	}
}
