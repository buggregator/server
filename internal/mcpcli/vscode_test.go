package mcpcli

import (
	"path/filepath"
	"testing"
)

func TestVSCode(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	open := mcpServer(t, 200)
	const key = "\"env\": {\"API_KEY\": \"" + secret + "\"}"
	text := "{\n\t// mine\n\t\"servers\": {\n\t\t\"files\": {\"type\": \"stdio\", \"command\": \"npx\", \"args\": [\"-y\", \"${input:dir}\"], " + key + "}, // tail\n" +
		"\t\t\"shop\": {\"type\": \"http\", \"url\": \"" + open + "\", \"headers\": {\"Authorization\": \"Bearer ${input:key}\"}},\n" +
		"\t\t\"both\": {\"command\": \"both\"},\n" +
		"\t\t\"box\": {\"command\": \"box\", \"sandboxEnabled\": true},\n\t\t\"dbg\": {\"command\": \"node\", \"dev\": {\"debug\": {\"type\": \"node\"}}},\n\t\t\"sock\": {\"type\": \"http\", \"url\": \"unix:///run/x.sock\"},\n" +
		"\t\t\"signed\": {\"type\": \"http\", \"url\": \"" + open + "\", \"oauth\": {\"clientId\": \"x\"}},\n\t},\n\t\"inputs\": [{\"id\": \"key\", \"type\": \"promptString\"}],\n}\n"
	path := b.put(filepath.Join(b.cli().vscodeDir(), "mcp.json"), text)
	project := b.put(filepath.Join(b.dir, ".vscode", "mcp.json"), `{"servers": {"both": {"command": "theirs"}, "team": {"command": "team"}}}`)
	copilot := b.put(filepath.Join(b.home, ".copilot", "mcp-config.json"), `{"mcpServers": {"other": {"command": "other"}}}`)
	said := b.must("", "attach", "vscode", "-yes")
	b.has(said, "also reads servers from "+copilot+": those are for «buggregator mcp attach copilot»")
	b.has(said, "3 of 3 changed", "team: left as it is, it stands in "+project, "box: left as it is, it runs in a sandbox", "dbg: left as it is, it is set up for debugging", "sock: left as it is, its address is no http one", "signed: left as it is, it wants a sign-in")
	b.hasNot(said+b.read(statePath(b.home)), secret)
	b.has(b.read(path), `"--", "npx", "-y", "${input:dir}"], `+key, b.bug.url+"/mcp/shop", `"Bearer ${input:key}"`)
	b.must("", "detach", "vscode")
	if got := b.read(path); got != text {
		t.Errorf("after detach:\n%s", got)
	}
}

func TestVSCode_Dir(t *testing.T) {
	t.Parallel()
	env := map[string]string{"APPDATA": "/roaming"}
	for goos, want := range map[string]string{"linux": "/h/.config/Code/User", "darwin": "/h/Library/Application Support/Code/User", "windows": "/roaming/Code/User"} {
		c := &cli{home: "/h", goos: goos, getenv: func(n string) string { return env[n] }}
		if got := filepath.ToSlash(c.vscodeDir()); got != want {
			t.Errorf("%s: %s", goos, got)
		}
	}
}
