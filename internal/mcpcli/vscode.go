package mcpcli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// vscode is VS Code with the person's file of its default profile.
//
// «code --add-mcp» writes it too, but loses all its comments (seen with 1.143),
// so we change the text.
type vscode struct{ textAgent }

func newVSCode(c *cli) *vscode {
	return &vscode{textAgent{c: c, path: filepath.Join(c.vscodeDir(), "mcp.json"), format: jsonFormat("servers")}}
}

func (c *cli) vscodeDir() string {
	base := firstOf(c.getenv("XDG_CONFIG_HOME"), filepath.Join(c.home, ".config"))
	switch c.goos {
	case "windows":
		base = firstOf(c.getenv("APPDATA"), filepath.Join(c.home, "AppData", "Roaming"))
	case "darwin":
		base = filepath.Join(c.home, "Library", "Application Support")
	}
	return filepath.Join(base, "Code", "User")
}

func (x *vscode) word() string  { return "vscode" }
func (x *vscode) title() string { return "VS Code" }

func (x *vscode) there() bool {
	_, err := os.Stat(filepath.Dir(x.path))
	return err == nil
}

func (x *vscode) settings() (*settings, error) {
	s := &settings{path: x.path, user: map[string]entry{}, project: map[string]entry{}, over: map[string]string{}}
	var err error
	if s.text, err = x.format.read(x.path); err != nil {
		return nil, err
	}
	for name, srv := range s.text.servers {
		s.user[name] = remoteEntry(srv.entry, "oauth")
	}
	path := filepath.Join(x.c.cwd, ".vscode", "mcp.json")
	t, err := x.format.read(path)
	if err != nil {
		return nil, err
	}
	for name, srv := range t.servers {
		if s.user[name] == nil { // else both are there, each on its own
			s.project[name], s.over[name] = remoteEntry(srv.entry, "oauth"), path
		}
	}
	return s, nil
}

func (x *vscode) refuses(s *settings, name string, e entry, from string) (why string) {
	address := strings.ToLower(e.text("url"))
	switch {
	case from == fromProject:
		return "it stands in " + s.over[name] + ", which is usually shared with others"
	case string(e["sandboxEnabled"]) == "true":
		return "it runs in a sandbox, out of which Buggregator may not be reached"
	case debugged(e):
		return "it is set up for debugging, which VS Code does only with the program itself as the command"
	case strings.HasPrefix(address, "unix:") || strings.HasPrefix(address, "pipe:"):
		return "its address is no http one"
	}
	return x.textAgent.refuses(s, name, e, from)
}

// debugged reports whether VS Code starts the program with a debugger: then it
// takes only node or python as the command (read in the code of 1.143).
func debugged(e entry) bool {
	var dev struct{ Debug map[string]any }
	return json.Unmarshal(e["dev"], &dev) == nil && dev.Debug != nil
}

func (x *vscode) tell(s *settings, _ []*change) error {
	x.c.say("Your settings in %s change, for all folders. VS Code may ask again whether you trust these servers.", s.path)
	x.c.say("Comments and the rest of that file stay as they are, and no key is copied out of it.")
	x.c.say("Servers of workspaces (.vscode/mcp.json), of other profiles and of extensions are not touched.")
	x.c.say("With Settings Sync on for MCP servers the change goes to your other machines too, until you detach.")
	copilot := filepath.Join(firstOf(x.c.getenv("COPILOT_HOME"), filepath.Join(x.c.home, ".copilot")), "mcp-config.json")
	if _, err := os.Stat(copilot); err == nil {
		x.c.say("VS Code also reads servers from %s: they are not attached.", copilot)
	}
	return nil
}
