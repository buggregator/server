package mcpcli

import (
	"path/filepath"
	"strings"
	"testing"
)

func (b *box) copilotFile(text string) string {
	b.t.Helper()
	return b.put(filepath.Join(b.home, ".copilot", "mcp-config.json"), text)
}

func TestCopilot_ExactlyBack(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	open := mcpServer(t, 200)
	const files = `"env": {"API_KEY": "` + secret + `"}, "tools": ["*"]}, // tail`
	text := "{\n  // mine\n  \"mcpServers\": {\n" +
		"    \"files\": {\"type\": \"local\", \"command\": \"npx\", \"args\": [\"-y\", \"${DIR:-/tmp}\"], " + files + "\n" +
		"    \"bare\": {\"command\": \"bare\", \"cwd\": \"/x\"},\n" +
		"    \"shop\": {\"type\": \"streamable-http\", \"url\": \"" + open + "\", \"headers\": {\"Authorization\": \"Bearer " + secret + "\"}},\n  },\n}\n"
	path := b.copilotFile(text)

	said, err := b.run("n\n", "attach", "copilot")
	if err == nil || b.read(path) != text {
		t.Errorf("without a yes: %v\n%s", err, said)
	}
	b.has(said, path+" change, for all folders and also for VS Code", "Nothing is changed")

	said = b.must("", "attach", "copilot", "-yes")
	b.has(said, "3 of 3 changed")
	now := b.read(path)
	b.has(now, `"type": "local"`, `"--", "npx", "-y", "${DIR:-/tmp}"], `+files, `"--", "bare"], "cwd"`, b.bug.url+"/mcp/shop", `"streamable-http"`)
	b.hasNot(said+strings.Join(b.bug.told, "")+b.read(statePath(b.home)), secret)
	b.has(b.must("", "attach", "copilot", "-yes"), "Nothing to change", "goes through Buggregator already")
	b.has(b.must("", "detach", "copilot"), "Put back: 3")
	if got := b.read(path); got != text {
		t.Errorf("after detach:\n%s", got)
	}
}

func TestCopilot_LeavesAlone(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	open := mcpServer(t, 200)
	b.copilotFile(`{"mcpServers": {"both": {"command": "both"}, "gh": {"command": "gh"}, "fine": {"command": "fine"},
		"signed": {"type": "http", "url": "` + open + `", "oauthClientId": "x"}, "token": {"type": "http", "url": "` + open + `", "oidc": true},
		"browser": {"type": "http", "url": "` + mcpServer(t, 401) + `"}, "var": {"type": "http", "url": "` + open + `/${X}"},
		"dollar": {"type": "http", "url": "` + open + `/$TEAM"}, "token2": {"type": "http", "url": "` + open + `", "oidc": {"redirectPort": 1}},
		"auth": {"type": "http", "url": "` + open + `", "auth": {"redirectPort": 1}}, "off": {"type": "http", "url": "` + open + `/off", "oidc": false, "auth": false}, "bom": {"command": "bom"}}}`)

	// With mcpServers or without it; what Copilot cannot read has no servers.
	project := b.put(filepath.Join(b.dir, ".mcp.json"), "\xef\xbb\xbf"+`{"both": {"command": "theirs"}, "bom": {"command": "b"}, /* c */ "inputs": [],}`)
	github := b.put(filepath.Join(b.dir, ".github", "mcp.json"), `{"mcpServers": {"gh": {"type": "local", "command": "g"}, "both": {"command": "later"}}}`)
	said := b.must("", "attach", "copilot", "-yes")
	b.has(said, "both: left as it is, it stands in "+project, "gh: left as it is, it stands in "+github, "signed: left as it is, it wants a sign-in",
		"token: left as it is, Copilot signs in to it", "browser: left as it is, it wants a sign-in", "var: left as it is, its address has a variable", "dollar: left as it is, its address has a variable",
		"token2: left as it is, Copilot signs in to it", "auth: left as it is, it wants a sign-in", "2 of 3 changed")
	b.write(project, "{broken")
	b.has(b.must("", "detach", "copilot"), "Put back: 2")
}

func TestCopilot_Home(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	other := filepath.Join(b.home, "other")
	const text = `{"mcpServers": {"a": {"command": "a"}}}`
	path, usual := b.put(filepath.Join(other, "mcp-config.json"), text), b.copilotFile(text)
	b.env["COPILOT_HOME"] = other
	b.must("", "attach", "copilot", "-yes")
	b.has(b.read(path), "mcp-tap")
	if b.read(usual) != text {
		t.Error("the other file was changed")
	}
	b.must("", "detach")
	if got := b.read(path); got != text {
		t.Error(got)
	}
}
