package mcpcli

import (
	"os"
	"path/filepath"
)

// cursor is Cursor, its window and its terminal. No command of it adds a server
// (seen with 2026.12.29), so we change the text of the person's file.
type cursor struct{ textAgent }

func newCursor(c *cli) *cursor {
	return &cursor{textAgent{c: c, path: filepath.Join(c.home, ".cursor", "mcp.json"), format: jsonFormat("mcpServers")}}
}

func (x *cursor) word() string  { return "cursor" }
func (x *cursor) title() string { return "Cursor" }

func (x *cursor) there() bool {
	_, err := os.Stat(filepath.Dir(x.path))
	return err == nil
}

// settings has the servers of the user's file, and those of .cursor/mcp.json in
// this folder and above it: one of them hides the user's whole entry.
func (x *cursor) settings() (*settings, error) {
	s := &settings{path: x.path, user: map[string]entry{}, project: map[string]entry{}, over: map[string]string{}}
	var err error
	if s.text, err = x.format.read(x.path); err != nil {
		return nil, err
	}
	for name, srv := range s.text.servers {
		s.user[name] = remoteEntry(srv.entry, "auth")
	}
	for _, dir := range inRepository(x.c.cwd) {
		path := filepath.Join(dir, ".cursor", "mcp.json")
		if sameFile(path, x.path) {
			continue
		}
		t, err := x.format.read(path)
		if err != nil {
			return nil, err
		}
		for name, srv := range t.servers {
			if s.project[name] == nil {
				s.project[name], s.over[name] = remoteEntry(srv.entry, "auth"), path
			}
		}
	}
	return s, nil
}

// remoteEntry is an entry with the fields that attach looks at, by the names
// they have with Claude Code. signIn is the field of a sign-in.
func remoteEntry(e entry, signIn string) entry {
	add := map[string]any{}
	if e["url"] != nil && e["type"] == nil {
		add["type"] = "http"
	}
	if e[signIn] != nil {
		add["oauth"] = "set"
	}
	return e.with(add)
}

func (x *cursor) refuses(s *settings, name string, e entry, from string) (why string) {
	if from == fromProject {
		return "it stands in " + s.over[name] + ", which goes before your own settings and is usually shared with others"
	}
	return x.textAgent.refuses(s, name, e, from)
}

func (x *cursor) tell(s *settings, _ []*change) error {
	x.c.say("Your settings in %s change, for all folders.", s.path)
	x.c.say("Comments and the rest of that file stay as they are, and no key is copied out of it.")
	x.c.say("Servers of projects (.cursor/mcp.json), of plugins and of your team are not touched.")
	return nil
}
