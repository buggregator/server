package mcpcli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Where an entry stands in the settings of Claude Code. The first that has a
// name wins, with its whole entry.
const (
	fromLocal   = "local"   // ~/.claude.json, for one folder
	fromProject = "project" // .mcp.json
	fromUser    = "user"    // ~/.claude.json, for all folders
)

// entry is a server in the settings: all its fields, known to us or not.
type entry map[string]json.RawMessage

func (e entry) text(field string) string {
	var s string
	_ = json.Unmarshal(e[field], &s)
	return s
}

// command is the program of a server and its arguments.
func (e entry) command() ([]string, error) {
	program := e.text("command")
	if program == "" {
		return nil, errors.New("it has no command")
	}
	var args []string
	if raw, ok := e["args"]; ok {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, errors.New("its args are no list of words")
		}
	}
	return append([]string{program}, args...), nil
}

func (e entry) strings(field string) map[string]string {
	var m map[string]string
	_ = json.Unmarshal(e[field], &m)
	return m
}

// with is a copy with other fields.
func (e entry) with(fields map[string]any) entry {
	out := maps.Clone(e)
	for name, v := range fields {
		raw, _ := json.Marshal(v) // words and lists of them
		out[name] = raw
	}
	return out
}

// hash tells whether an entry is the same, however it is written.
func (e entry) hash() string {
	if e == nil {
		return ""
	}
	raw, _ := json.Marshal(e)
	var v any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	_ = d.Decode(&v)
	raw, _ = json.Marshal(v) // the keys in order
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// missing are the fields of e that other does not have as they are.
func (e entry) missing(other entry) []string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(e)) {
		if (entry{name: e[name]}).hash() != (entry{name: other[name]}).hash() {
			names = append(names, name)
		}
	}
	return names
}

// settings are the MCP servers an agent has in a folder.
type settings struct {
	path     string // of the file we change
	dir      string // the folder, as Claude Code names it there, "" for others
	local    map[string]entry
	project  map[string]entry
	user     map[string]entry
	rejected []string // names of .mcp.json the person said no to

	text *text             // the file, where we change its text
	over map[string]string // servers that other files lay over those of the user, and the file
}

// find is the entry the agent takes for a name.
func (s *settings) find(name string) (e entry, from string) {
	if e = s.local[name]; e != nil {
		return e, fromLocal
	}
	if e = s.project[name]; e != nil {
		return e, fromProject
	}
	if e = s.user[name]; e != nil {
		return e, fromUser
	}
	return nil, ""
}

func (s *settings) names() []string {
	all := map[string]bool{}
	for _, m := range []map[string]entry{s.local, s.project, s.user} {
		for name := range m {
			all[name] = true
		}
	}
	return slices.Sorted(maps.Keys(all))
}

// claudeDir is the folder of Claude Code's settings.
func (c *cli) claudeDir() string {
	return firstOf(c.getenv("CLAUDE_CONFIG_DIR"), filepath.Join(c.home, ".claude"))
}

func (c *cli) claudeFile() string {
	return filepath.Join(firstOf(c.getenv("CLAUDE_CONFIG_DIR"), c.home), ".claude.json")
}

// settings reads what Claude Code has in this folder. A file that cannot be
// read is an error, before anything is changed: Claude Code itself moves a
// broken one away when it is called.
func (c *cli) settings() (*settings, error) {
	s := &settings{path: c.claudeFile(), dir: projectDir(c.cwd), project: map[string]entry{}}
	var file struct {
		Servers  json.RawMessage `json:"mcpServers"`
		Projects map[string]struct {
			Servers  json.RawMessage `json:"mcpServers"`
			Rejected []string        `json:"disabledMcpjsonServers"`
		} `json:"projects"`
	}
	_, err := readJSON(s.path, &file)
	if err != nil {
		return nil, err
	}
	if s.user, err = readServers(s.path, file.Servers); err != nil {
		return nil, err
	}
	s.local = map[string]entry{}
	for dir, p := range file.Projects {
		if sameDir(c.goos, dir, s.dir) {
			if s.local, err = readServers(s.path, p.Servers); err != nil {
				return nil, err
			}
			s.rejected = p.Rejected
			break
		}
	}
	// .mcp.json of this folder and of those above it, the nearest wins.
	for dir := c.cwd; ; dir = filepath.Dir(dir) {
		var file map[string]json.RawMessage
		path := filepath.Join(dir, ".mcp.json")
		there, err := readJSON(path, &file)
		if err != nil {
			return nil, err
		}
		if there && file["mcpServers"] == nil {
			return nil, leftAsIs(path, errors.New("it has no mcpServers"))
		}
		servers, err := readServers(path, file["mcpServers"])
		if err != nil {
			return nil, err
		}
		for name, e := range servers {
			if s.project[name] == nil {
				s.project[name] = e
			}
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	for _, path := range []string{filepath.Join(c.claudeDir(), "settings.json"), filepath.Join(s.dir, ".claude", "settings.json"), filepath.Join(s.dir, ".claude", "settings.local.json")} {
		var file struct {
			Rejected []string `json:"disabledMcpjsonServers"`
		}
		if _, err := readJSON(path, &file); err != nil {
			return nil, err
		}
		s.rejected = append(s.rejected, file.Rejected...)
	}
	return s, nil
}

func leftAsIs(path string, err error) error {
	return fmt.Errorf("%s cannot be read and is left as it is: %w", path, err)
}

// readJSON reads a file when it is there. An empty one is as none.
func readJSON(path string, into any) (there bool, err error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(bytes.TrimSpace(raw)) == 0 {
		return false, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, into)
	}
	if err != nil {
		return false, leftAsIs(path, err)
	}
	return true, nil
}

func readServers(path string, raw json.RawMessage) (map[string]entry, error) {
	servers := map[string]entry{}
	if len(raw) == 0 || string(raw) == "null" {
		return servers, nil
	}
	if err := json.Unmarshal(raw, &servers); err != nil {
		return nil, leftAsIs(path, fmt.Errorf("its mcpServers are not a list of servers by name: %w", err))
	}
	return servers, nil
}

// projectDir is the folder Claude Code keeps the local settings of dir under:
// the top of the git repository, for a worktree that of the main one.
func projectDir(dir string) string {
	for top := dir; ; top = filepath.Dir(top) {
		git := filepath.Join(top, ".git")
		info, err := os.Stat(git)
		switch {
		case err == nil && info.IsDir():
			return top
		case err == nil:
			raw, _ := os.ReadFile(git)
			place, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
			if !ok {
				return top
			}
			place = under(top, strings.TrimSpace(place))
			raw, err := os.ReadFile(filepath.Join(place, "commondir"))
			if err != nil {
				return top // a submodule
			}
			common := under(place, strings.TrimSpace(string(raw)))
			if filepath.Base(common) != ".git" {
				return top
			}
			return filepath.Dir(common)
		}
		if top == filepath.Dir(top) {
			return dir
		}
	}
}

func under(dir, path string) string {
	path = filepath.FromSlash(path)
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	return filepath.Clean(path)
}

// sameDir compares folders as the settings write them: on Windows with / and in
// any case.
func sameDir(goos, a, b string) bool {
	if goos != "windows" {
		return a == b
	}
	plain := func(s string) string { return strings.TrimRight(strings.ReplaceAll(s, `\`, "/"), "/") }
	return strings.EqualFold(plain(a), plain(b))
}

var variable = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// expand puts in the variables of a value, as Claude Code does. unset are those
// that have no value.
func expand(s string, getenv func(string) string) (out string, unset []string) {
	out = variable.ReplaceAllStringFunc(s, func(found string) string {
		m := variable.FindStringSubmatch(found)
		if v := getenv(m[1]); v != "" {
			return v
		}
		if m[2] == "" {
			unset = append(unset, m[1])
			return found
		}
		return m[3]
	})
	return out, unset
}
