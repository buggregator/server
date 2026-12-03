package app

import (
	"os"

	"github.com/buggregator/server/v2/internal/frontend"
)

func resolveEditorConfig(file frontend.EditorConfig) frontend.EditorConfig {
	return frontend.EditorConfig{
		Name:  coalesce(os.Getenv("BUGGRERATOR_EDITOR"), file.Name),
		Host:  coalesce(os.Getenv("BUGGRERATOR_EDITOR_HOST"), file.Host),
		Local: coalesce(os.Getenv("BUGGRERATOR_EDITOR_LOCAL"), file.Local),
	}
}
