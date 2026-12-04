package app

import (
	"os"

	"github.com/buggregator/server/v2/internal/frontend"
)

func resolveEditorConfig(file frontend.EditorConfig) frontend.EditorConfig {
	return frontend.EditorConfig{
		Name:  coalesce(os.Getenv("EDITOR_NAME"), file.Name),
		Host:  coalesce(os.Getenv("EDITOR_HOST"), file.Host),
		Local: coalesce(os.Getenv("EDITOR_LOCAL"), file.Local),
	}
}
