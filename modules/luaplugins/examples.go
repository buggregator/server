package luaplugins

import (
	"io/fs"
	"net/http"
	"strings"

	"github.com/buggregator/server/v2/examples/plugins"
)

// example is a ready plugin inside the server. Adding it saves its text into
// the plugins folder; from then on it is a plugin like any other.
type example struct {
	Name   string `json:"name"`
	Title  string `json:"title"` // the first line of About, without a colon at its end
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
	// Git may check the files out with Windows line ends.
	e := example{Name: name, Source: strings.ReplaceAll(string(b), "\r\n", "\n")}
	var about []string
	for line := range strings.Lines(e.Source) {
		text, ok := strings.CutPrefix(line, "--")
		if !ok {
			break
		}
		about = append(about, strings.TrimSpace(text))
	}
	e.About = strings.Join(about, "\n")
	e.Title, _, _ = strings.Cut(e.About, "\n")
	e.Title = strings.TrimSuffix(e.Title, ":")
	return e, nil
}
