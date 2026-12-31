package luaplugins

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"slices"
	"strings"

	"github.com/buggregator/server/v2/examples/plugins"
)

// example is a ready plugin inside the server. Adding it saves its text into
// the plugins folder; from then on it is a plugin like any other.
type example struct {
	Name   string `json:"name"`
	Title  string `json:"title"` // the first line of About
	About  string `json:"about"` // the comment at the top of the file
	Source string `json:"source,omitempty"`
	Added  bool   `json:"added"` // a plugin of this name is there, on or off
}

// examples lists the ready plugins in name order.
func (m *Module) examples() []example {
	out := []example{}
	if m.folder == nil {
		return out
	}
	files, _ := fs.Glob(plugins.Files, "*.lua")
	for _, file := range files {
		e, err := readExample(strings.TrimSuffix(file, ".lua"))
		if err != nil {
			continue
		}
		_, err = m.find(e.Name)
		e.Added = err == nil
		out = append(out, e)
	}
	return out
}

func readExample(name string) (example, error) {
	b, err := plugins.Files.ReadFile(name + ".lua")
	if err != nil {
		return example{}, refuse(http.StatusNotFound, "no ready plugin %q", name)
	}
	e := example{Name: name, Source: unixLines(string(b))}
	var about []string
	for line := range strings.Lines(e.Source) {
		text, ok := strings.CutPrefix(line, "--")
		if !ok {
			break
		}
		about = append(about, strings.TrimRight(strings.TrimPrefix(text, " "), " \t\n"))
	}
	e.About = strings.Join(about, "\n")
	e.Title, _, _ = strings.Cut(e.About, "\n")
	return e, nil
}

// unixLines: git may check the files out with Windows line ends.
func unixLines(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// outdated tells that a plugin has an earlier text of the ready plugin of its
// name, unchanged. One the person edited is theirs and never is.
func outdated(name, source string) bool {
	now, err := readExample(name)
	source = unixLines(source)
	return err == nil && source != now.Source && slices.Contains(shipped(name), textHash(source))
}

func textHash(source string) string {
	sum := sha256.Sum256([]byte(source))
	return hex.EncodeToString(sum[:])
}

// shipped lists the hashes of all texts a ready plugin has had.
func shipped(name string) (hashes []string) {
	for line := range strings.Lines(plugins.Shipped) {
		if f := strings.Fields(line); len(f) == 2 && f[1] == name {
			hashes = append(hashes, f[0])
		}
	}
	return hashes
}
