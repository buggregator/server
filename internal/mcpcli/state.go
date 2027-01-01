package mcpcli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// record is one entry attach wrote. There are no keys in it, but for Before
// and an address the person chose to have stored.
type record struct {
	Config string `json:"config"` // the .claude.json it stands in
	Dir    string `json:"dir"`    // and the folder there
	Name   string `json:"name"`
	From   string `json:"from"`   // where the entry it hides or replaces stood
	Server string `json:"server"` // the name in Buggregator
	Wrote  string `json:"wrote"`  // the hash of what we wrote
	// URL and NoArgs are what the new entry does not tell of the old one.
	URL    string `json:"url,omitempty"`
	NoArgs bool   `json:"no_args,omitempty"`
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
	return s, nil
}

// save writes the file beside the old one first, so that there is always one.
func (s *state) save() error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "mcp-attach-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(raw, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path)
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
