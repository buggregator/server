package mcpcli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
)

// copilot is GitHub Copilot in the terminal; VS Code reads its file too.
//
// «copilot mcp add» writes it as well, but loses all its comments and refuses a
// taken name (seen with 1.0.129), so we change the text.
type copilot struct{ textAgent }

func newCopilot(c *cli) *copilot {
	return &copilot{textAgent{c: c, path: c.copilotFile(), format: jsonFormat("mcpServers")}}
}

func (c *cli) copilotFile() string {
	return filepath.Join(firstOf(c.getenv("COPILOT_HOME"), filepath.Join(c.home, ".copilot")), "mcp-config.json")
}

func (x *copilot) word() string  { return "copilot" }
func (x *copilot) title() string { return "GitHub Copilot" }

func (x *copilot) there() bool {
	_, err := os.Stat(filepath.Dir(x.path))
	return err == nil
}

// settings has the servers of the user's file, and those of the project in this
// folder and above it: one of them hides the user's whole entry.
func (x *copilot) settings() (*settings, error) {
	s := &settings{path: x.path, user: map[string]entry{}, project: map[string]entry{}, over: map[string]string{}}
	var err error
	if s.text, err = x.format.read(x.path); err != nil {
		return nil, err
	}
	for name, srv := range s.text.servers {
		s.user[name] = copilotEntry(srv.entry)
	}
	for _, dir := range inRepository(x.c.cwd) {
		for _, file := range []string{".mcp.json", filepath.Join(".github", "mcp.json")} {
			path := filepath.Join(dir, file)
			if sameFile(path, x.path) {
				continue
			}
			for name, e := range projectServers(path) {
				if s.project[name] == nil {
					s.project[name], s.over[name] = copilotEntry(e), path
				}
			}
		}
	}
	return s, nil
}

// projectServers reads a project file of Copilot: its servers stand in
// mcpServers or at the top. One that cannot be read has none, as for Copilot.
func projectServers(path string) map[string]entry {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")) // Copilot reads such a file
	var top map[string]json.RawMessage
	if json.Unmarshal(plainJSON(raw), &top) != nil {
		return nil
	}
	if list, ok := top["mcpServers"]; ok {
		top = nil
		_ = json.Unmarshal(list, &top)
	}
	servers := map[string]entry{}
	for name, raw := range top {
		var e entry
		if json.Unmarshal(raw, &e) == nil && (e["command"] != nil || e["url"] != nil) {
			servers[name] = e
		}
	}
	return servers
}

// copilotEntry is an entry with the fields that attach looks at, by the names
// they have with Claude Code.
func copilotEntry(e entry) entry {
	e = remoteEntry(e, "oauthClientId")
	if e["url"] != nil && set(e["auth"]) {
		e = e.with(map[string]any{"oauth": "set"})
	}
	if e.text("type") == "local" {
		e = e.with(map[string]any{"type": "stdio"})
	}
	return e
}

// set reports whether a field that is true, or has settings of its own, is on.
func set(raw json.RawMessage) bool {
	return raw != nil && string(raw) != "false" && string(raw) != "null"
}

// dollar is a variable without brackets, which Copilot puts in too, also in an
// address (seen with 1.0.129).
var dollar = regexp.MustCompile(`\$[A-Za-z_]`)

func (x *copilot) refuses(s *settings, name string, e entry, from string) (why string) {
	switch {
	case from == fromProject:
		return "it stands in " + s.over[name] + ", which goes before your own settings and is usually shared with others"
	case e["url"] != nil && set(e["oidc"]):
		return "Copilot signs in to it with a token of its own, which would go to Buggregator"
	case dollar.MatchString(e.text("url")):
		return "its address has a variable in it"
	}
	return x.textAgent.refuses(s, name, e, from)
}

func (x *copilot) tell(s *settings, _ []*change) error {
	x.c.say("Your settings in %s change, for all folders and also for VS Code, which reads this file.", s.path)
	x.c.say("Comments and the rest of that file stay as they are, and no key is copied out of it.")
	x.c.say("Servers of projects (.mcp.json, .github/mcp.json) and of plugins are not touched.")
	x.c.say("Where your company allows only certain MCP servers, Copilot may block a changed one, until you detach.")
	return nil
}
