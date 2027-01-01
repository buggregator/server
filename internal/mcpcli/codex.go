package mcpcli

import (
	"cmp"
	"os"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"
)

// codex is Codex: the terminal, the app and the IDE extension read one file.
//
// «codex mcp add» writes it too, but over a taken name it loses the keys, the
// other fields and the comments of the entry (seen with 0.177.4). So we change
// the text.
type codex struct{ textAgent }

func newCodex(c *cli) *codex {
	return &codex{textAgent{c: c, path: filepath.Join(c.codexDir(), "config.toml"), format: tomlFormat}}
}

func (c *cli) codexDir() string {
	return firstOf(c.getenv("CODEX_HOME"), filepath.Join(c.home, ".codex"))
}

func (x *codex) word() string  { return "codex" }
func (x *codex) title() string { return "Codex" }

func (x *codex) there() bool {
	_, err := os.Stat(filepath.Dir(x.path))
	return err == nil
}

// inRepository is a folder and those above it up to the top of its git
// repository, as Codex looks for its project files; outside of one it is the
// folder alone.
func inRepository(dir string) []string {
	dirs := []string{dir}
	for top := dir; ; top = filepath.Dir(top) {
		if top != dir {
			dirs = append(dirs, top)
		}
		if _, err := os.Stat(filepath.Join(top, ".git")); err == nil {
			return dirs
		}
		if top == filepath.Dir(top) {
			return dirs[:1]
		}
	}
}

// settings has the servers of the user's file, and as those of the project the
// ones of .codex/config.toml in this folder and above it.
func (x *codex) settings() (*settings, error) {
	s := &settings{path: x.path, project: map[string]entry{}, over: map[string]string{}}
	var err error
	if s.text, err = tomlFormat.read(x.path); err != nil {
		return nil, err
	}
	s.user = map[string]entry{}
	for name, srv := range s.text.servers {
		s.user[name] = codexEntry(srv.entry)
	}

	// Codex lays these files and the user's one over each other, key by key: a
	// program of ours with the arguments of another entry would not start, and
	// one whose arguments stand elsewhere would lose them.
	etc := x.c.codexEtc()
	over := []string{filepath.Join(etc, "config.toml"), filepath.Join(etc, "managed_config.toml")}
	profiles, _ := filepath.Glob(filepath.Join(x.c.codexDir(), "*.config.toml"))
	over = append(over, profiles...)
	for _, dir := range inRepository(x.c.cwd) {
		path := filepath.Join(dir, ".codex", "config.toml")
		if !sameFile(path, x.path) {
			t, err := tomlFormat.read(path)
			if err != nil {
				return nil, err
			}
			for name, srv := range t.servers {
				if s.project[name] == nil {
					s.project[name], s.over[name] = codexEntry(srv.entry), path
				}
			}
		}
	}
	var file struct {
		Projects map[string]any `toml:"projects"`
	}
	_ = toml.Unmarshal(s.text.raw, &file) // it was read above
	for dir := range file.Projects {
		over = append(over, filepath.Join(dir, ".codex", "config.toml"))
	}
	for _, path := range over {
		if sameFile(path, x.path) {
			continue
		}
		t, err := tomlFormat.read(path)
		if err != nil {
			continue // it does not work with Codex either, and is not of this folder
		}
		for name := range t.servers {
			s.over[name] = cmp.Or(s.over[name], path)
		}
	}
	return s, nil
}

func (c *cli) codexEtc() string {
	if c.etc == "" && c.goos == "windows" {
		return filepath.Join(c.getenv("ProgramData"), "OpenAI", "Codex")
	}
	return firstOf(c.etc, "/etc/codex")
}

// codexEntry is an entry with the fields that attach looks at, by the names
// they have with Claude Code.
func codexEntry(e entry) entry {
	add := map[string]any{}
	if e["url"] != nil {
		add["type"] = "http"
	}
	if e["http_headers"] != nil || e["env_http_headers"] != nil || e["bearer_token_env_var"] != nil {
		add["headers"] = map[string]string{"Authorization": "set"}
	}
	if e["http_headers_helper"] != nil {
		add["headersHelper"] = "set"
	}
	if e["oauth"] != nil || e["scopes"] != nil || e["oauth_resource"] != nil || e.text("auth") == "chatgpt" {
		add["oauth"] = "set"
	}
	return e.with(add)
}

func (x *codex) refuses(s *settings, name string, e entry, from string) (why string) {
	switch place := firstOf(e.text("environment_id"), "local"); {
	case from == fromProject:
		return "it stands in " + s.over[name] + ", which goes before your own settings and is usually shared with others"
	case s.over[name] != "":
		return "it stands in " + s.over[name] + " too, and Codex makes one server of both"
	case string(e["enabled"]) == "false":
		return "you switched it off"
	case place != "local":
		return "it runs on another machine (" + place + ")"
	}
	var rules struct {
		Servers map[string]any `toml:"mcp_servers"`
	}
	path := filepath.Join(x.c.codexEtc(), "requirements.toml")
	if raw, err := os.ReadFile(path); err == nil && (toml.Unmarshal(raw, &rules) != nil || rules.Servers != nil) {
		return path + " of your organisation allows servers by their command or address only"
	}
	return x.textAgent.refuses(s, name, e, from)
}

func (x *codex) tell(s *settings, _ []*change) error {
	x.c.say("Your settings in %s change, for all folders, the Codex app and its IDE extension.", s.path)
	x.c.say("Comments and the rest of that file stay as they are, and no key is copied out of it.")
	x.c.say("Servers of projects (.codex/config.toml) and of plugins are not touched.")
	return nil
}
