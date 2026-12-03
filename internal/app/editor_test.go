package app

import (
	"testing"

	"github.com/buggregator/server/v2/internal/frontend"
)

func TestResolveEditorConfig(t *testing.T) {
	file := frontend.EditorConfig{Name: "vscode", Host: "/app", Local: "/local"}
	for _, key := range []string{"BUGGRERATOR_EDITOR", "BUGGRERATOR_EDITOR_HOST", "BUGGRERATOR_EDITOR_LOCAL"} {
		t.Setenv(key, "")
	}
	if got := resolveEditorConfig(file); got != file {
		t.Fatalf("YAML fallback: %+v", got)
	}
	t.Setenv("BUGGRERATOR_EDITOR", "phpstorm")
	t.Setenv("BUGGRERATOR_EDITOR_HOST", "/var/www/html")
	t.Setenv("BUGGRERATOR_EDITOR_LOCAL", "/Users/me/project")
	want := frontend.EditorConfig{Name: "phpstorm", Host: "/var/www/html", Local: "/Users/me/project"}
	if got := resolveEditorConfig(file); got != want {
		t.Fatalf("environment override: %+v", got)
	}
}
