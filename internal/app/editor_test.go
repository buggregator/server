package app

import (
	"testing"

	"github.com/buggregator/server/v2/internal/frontend"
)

func TestResolveEditorConfig(t *testing.T) {
	file := frontend.EditorConfig{Name: "vscode", Host: "/app", Local: "/local"}
	for _, key := range []string{"EDITOR_NAME", "EDITOR_HOST", "EDITOR_LOCAL"} {
		t.Setenv(key, "")
	}
	t.Setenv("EDITOR", "vim")
	if got := resolveEditorConfig(frontend.EditorConfig{}); got != (frontend.EditorConfig{}) {
		t.Fatalf("Unix EDITOR must not configure the browser editor: %+v", got)
	}
	if got := resolveEditorConfig(file); got != file {
		t.Fatalf("YAML fallback: %+v", got)
	}
	t.Setenv("EDITOR_NAME", "phpstorm")
	t.Setenv("EDITOR_HOST", "/var/www/html")
	t.Setenv("EDITOR_LOCAL", "/Users/me/project")
	want := frontend.EditorConfig{Name: "phpstorm", Host: "/var/www/html", Local: "/Users/me/project"}
	if got := resolveEditorConfig(file); got != want {
		t.Fatalf("environment override: %+v", got)
	}
}
