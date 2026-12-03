package frontend

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"time"
)

// EditorConfig configures the preferences consumed by the prebuilt frontend.
type EditorConfig struct {
	Name  string `yaml:"name"`
	Host  string `yaml:"host"`
	Local string `yaml:"local"`
}

// WithEditorConfig bootstraps editor preferences before the SPA starts. The
// frontend currently reads these preferences from localStorage, not the API.
// JSON encoding also escapes HTML so paths cannot terminate the script element.
func WithEditorConfig(dist fs.FS, cfg EditorConfig) (fs.FS, error) {
	values := map[string]string{}
	if cfg.Name != "" {
		values["code_editor"] = cfg.Name
	}
	if cfg.Host != "" && cfg.Local != "" {
		mapping, _ := json.Marshal([]map[string]string{{"source_path": cfg.Host, "target_path": cfg.Local}})
		values["custom_file_path_mapping"] = string(mapping)
		values["is_active_custom_file_path_mapping"] = "true"
	}
	if len(values) == 0 {
		return dist, nil
	}
	data, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		return nil, err
	}
	encoded, _ := json.Marshal(values)
	script := []byte(`<script>try { for (const [key, value] of Object.entries(` + string(encoded) + `)) { localStorage.setItem(key, value); } } catch (_) {}</script>`)
	// Insert before all module scripts, including builds with scripts in <head>.
	if pos := bytes.Index(data, []byte("<head>")); pos >= 0 {
		pos += len("<head>")
		data = append(append(append([]byte{}, data[:pos]...), script...), data[pos:]...)
	} else {
		data = append(script, data...)
	}
	return editorFS{FS: dist, index: data}, nil
}

type editorFS struct {
	fs.FS
	index []byte
}

func (f editorFS) Open(name string) (fs.File, error) {
	file, err := f.FS.Open(name)
	if err != nil || name != "index.html" {
		return file, err
	}
	info, err := file.Stat()
	file.Close()
	if err != nil {
		return nil, err
	}
	return &editorFile{Reader: bytes.NewReader(f.index), info: editorFileInfo{FileInfo: info, size: int64(len(f.index))}}, nil
}

type editorFile struct {
	*bytes.Reader
	info fs.FileInfo
}

func (f *editorFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *editorFile) Close() error               { return nil }

type editorFileInfo struct {
	fs.FileInfo
	size int64
}

func (i editorFileInfo) Size() int64 { return i.size }

// The generated page changes with configuration, independently of the asset's
// timestamp. Disable Last-Modified validation against the original build date.
func (i editorFileInfo) ModTime() time.Time { return time.Time{} }
