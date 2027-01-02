package mcpcli

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// record is one entry attach wrote. There are no keys in it, but for Before
// and an address the person chose to have stored.
type record struct {
	Agent  string `json:"agent"`         // the word of the agent
	Config string `json:"config"`        // the file it stands in
	Dir    string `json:"dir,omitempty"` // and the folder there, for Claude Code
	Name   string `json:"name"`
	From   string `json:"from"`   // where the entry it hides or replaces stood
	Server string `json:"server"` // the name in Buggregator
	Wrote  string `json:"wrote"`  // the hash of what we wrote
	// URL and NoArgs are what the new entry does not tell of the old one. In a
	// file whose text we change, URL is as it was written there, quotes included.
	URL    string `json:"url,omitempty"`
	NoArgs bool   `json:"no_args,omitempty"`
	// Tap is how many words of args stand before the old command in such a file.
	Tap int `json:"tap,omitempty"`
	// Before is the whole old entry, only while it is taken out and not written
	// anew: a crash there would lose it.
	Before entry `json:"before,omitempty"`
}

// state is what attach did, in a file only the person can read.
type state struct {
	path    string
	Version int       `json:"version"`
	Entries []*record `json:"entries"`
}

func statePath(home string) string { return filepath.Join(home, ".buggregator", "mcp-attach.json") }

func (c *cli) readState() (*state, error) {
	s := &state{path: statePath(c.home)}
	if _, err := readJSON(s.path, s); err != nil {
		return nil, err
	}
	if s.Version > 1 {
		return nil, fmt.Errorf("%s was written by a newer Buggregator: use that one", s.path)
	}
	s.Version = 1
	for _, r := range s.Entries {
		r.Agent = firstOf(r.Agent, "claude") // the first to be attached had no name there
	}
	return s, nil
}

func (s *state) save() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(s.path, append(raw, '\n'), 0o600)
}

// writeFile writes the file beside the old one first, so that there is always
// one.
func writeFile(path string, raw []byte, mode fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err == nil && mode != 0o600 {
		err = os.Chmod(f.Name(), mode)
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (s *state) find(goos string, of *settings, name string) *record {
	for _, r := range s.Entries {
		if r.Name == name && r.in(goos, of) {
			return r
		}
	}
	return nil
}

func (s *state) drop(r *record) {
	s.Entries = slices.DeleteFunc(s.Entries, func(o *record) bool { return o == r })
}

func (r *record) in(goos string, of *settings) bool {
	return sameDir(goos, r.Dir, of.dir) && sameDir(goos, r.Config, of.path)
}

// old is the entry as it was, made from the one we wrote. ours is false when now
// does not go through Buggregator as we wrote it.
func (r *record) old(now entry) (e entry, ours bool) {
	if r.URL != "" {
		return now.with(map[string]any{"url": r.URL}), strings.HasSuffix(now.text("url"), "/mcp/"+r.Server)
	}
	command, err := now.command()
	if err != nil {
		return nil, false
	}
	i := slices.Index(command, "--")
	if i < 2 || i+1 >= len(command) || command[1] != "mcp-tap" {
		return nil, false
	}
	out := now.with(map[string]any{"command": command[i+1], "args": command[i+2:]})
	if r.NoArgs {
		delete(out, "args")
	}
	return out, true
}
