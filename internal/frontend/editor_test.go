package frontend

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestWithEditorConfig(t *testing.T) {
	const index = `<!doctype html><html><head><script type="module" src="/app.js"></script></head></html>`
	dist := fstest.MapFS{"index.html": {Data: []byte(index), ModTime: time.Unix(1700000000, 0)}, "app.js": {Data: []byte("app")}}
	for _, tc := range []struct {
		name string
		cfg  EditorConfig
		want map[string]string
	}{
		{"unset", EditorConfig{}, nil},
		{"editor", EditorConfig{Name: "phpstorm"}, map[string]string{"code_editor": "phpstorm"}},
		{"incomplete mapping", EditorConfig{Host: "/app"}, nil},
		{"local only", EditorConfig{Local: "/local"}, nil},
		{"mapping", EditorConfig{Host: "/app", Local: "/local"}, map[string]string{
			"custom_file_path_mapping":           `[{"source_path":"/app","target_path":"/local"}]`,
			"is_active_custom_file_path_mapping": "true",
		}},
		{"escaped editor", EditorConfig{Name: `</script><script>alert("x")</script>`}, map[string]string{"code_editor": `</script><script>alert("x")</script>`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configured, err := WithEditorConfig(dist, tc.cfg)
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			http.FileServer(http.FS(configured)).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
			body := w.Body.String()
			if w.Code != http.StatusOK {
				t.Fatalf("status: %d", w.Code)
			}
			if tc.want == nil {
				if body != index {
					t.Fatalf("unconfigured index changed: %s", body)
				}
				return
			}
			start := strings.Index(body, "Object.entries(") + len("Object.entries(")
			if w.Header().Get("Last-Modified") != "" {
				t.Fatal("generated page cached using build timestamp")
			}
			end := strings.Index(body[start:], "))") + start
			var got map[string]string
			if err := json.Unmarshal([]byte(body[start:end]), &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("preferences: %v", got)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("%s = %q, want %q", k, got[k], v)
				}
			}
			if strings.Count(body, "</script>") != 2 {
				t.Fatal("unsafe script escaping")
			}
			if strings.Index(body, "localStorage.setItem") > strings.Index(body, `type="module"`) {
				t.Fatal("bootstrap runs after SPA")
			}
			asset, err := fs.ReadFile(configured, "app.js")
			if err != nil || string(asset) != "app" {
				t.Fatalf("asset: %q, %v", asset, err)
			}
		})
	}
}

func TestWithEditorConfigMissingIndex(t *testing.T) {
	if _, err := WithEditorConfig(fstest.MapFS{}, EditorConfig{Name: "vscode"}); err == nil {
		t.Fatal("expected missing index error")
	}
}
