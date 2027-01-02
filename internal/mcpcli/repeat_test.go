package mcpcli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A server that is a program is started from the person's settings, and called
// once.
func TestRepeat_Program(t *testing.T) {
	t.Parallel()
	b := newBox(t)
	b.env["FILES_KEY"] = secret
	exe := strings.ReplaceAll(b.cli().exe, `\`, `\\`)
	b.setLocal(`{"my-files": {"command": "` + exe + `", "args": ["mcp-tap", "-name", "files", "-to", "` + b.bug.url + `", "--", "` + exe + `"]}}`)
	b.bug.servers = []apiServer{{"1", "files", "default", "stdio", "x"}}
	kept := func(tool, arguments string) {
		b.bug.call = `{"call": {"id": "c1", "project": "default", "server": {"id": "1", "name": "files", "transport": "stdio"}, "method": "tools/call", "name": "` + tool + `", "error": null},
			"request": {"arguments": {"path": "a.txt"}}, "answer": null, "repeat": {"arguments": "` + arguments + `"}}`
	}
	calls := func() string { return b.read(b.log) }

	kept("read", "whole")
	said := b.must("", "repeat", "files", "read")
	b.has(said, "text of a.txt with ***", "ok, ")
	if calls() != "called read a.txt\n" {
		t.Errorf("calls: %q", calls())
	}
	b.bug.mu.Lock()
	if s := b.bug.sources; len(s) == 0 || slices.ContainsFunc(s, func(one string) bool { return one != "repeat" }) {
		t.Errorf("recorded as calls of %q", s)
	}
	b.bug.mu.Unlock()
	b.must("", "repeat", "c1", "-args", `{"path": "b.txt"}`)
	if !strings.HasSuffix(calls(), "\ncalled read b.txt\n") {
		t.Errorf("calls: %q", calls())
	}

	// The server says that it only adds: no question, as on the page.
	kept("add", "whole")
	b.must("", "repeat", "c1")
	if !strings.HasSuffix(calls(), "\ncalled add a.txt\n") {
		t.Errorf("calls: %q", calls())
	}

	kept("write", "whole")
	was := calls()
	said, err := b.run("n\n", "repeat", "c1")
	if err == nil || calls() != was {
		t.Errorf("without a yes: %v, %q", err, calls())
	}
	b.has(said, "does not say whether «write» changes something", "was not called")
	b.must("y\n", "repeat", "c1")
	if calls() != was+"called write a.txt\n" {
		t.Errorf("calls: %q", calls())
	}

	// A program of .mcp.json was chosen by others: -yes does not answer for it.
	settings := b.read(b.file)
	raw, _ := json.Marshal(map[string]any{"mcpServers": b.local()})
	b.setLocal(`{}`)
	b.write(filepath.Join(b.dir, ".mcp.json"), string(raw))
	was = calls()
	said, err = b.run("", "repeat", "c1", "-yes")
	if err == nil || calls() != was {
		t.Errorf("%v, %q", err, calls())
	}
	b.has(said, "stands in .mcp.json", "was not called")
	b.must("y\n", "repeat", "c1", "-yes")
	if calls() != was+"called write a.txt\n" {
		t.Errorf("calls: %q", calls())
	}
	_ = os.Remove(filepath.Join(b.dir, ".mcp.json"))
	b.write(b.file, settings)

	kept("read", "hidden")
	was = calls()
	if said, err = b.run("", "repeat", "c1"); err == nil || calls() != was {
		t.Error(err)
	}
	b.has(said, "-args")
	b.bug.call = ""
	if said, err = b.run("", "repeat", "files", "read"); err == nil {
		t.Error("no call is kept")
	}
	b.has(said, "-args")
	b.setLocal(`{}`)
	said, _ = b.run("", "repeat", "files", "read", "-args", "{}")
	b.has(said, "no server in the settings of Claude Code")
}
