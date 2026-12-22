package httpdumps

import (
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/storage"
)

func openAttachmentDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := New(nil, db).RegisterMigrations(m); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}
	return db
}

func download(t *testing.T, mux *http.ServeMux, url string) (int, string, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", url, nil))
	body, _ := io.ReadAll(rec.Body)
	return rec.Code, string(body), rec.Header().Get("Content-Disposition")
}

// TestHandler_AttachmentStaysInStorage: a multipart file whose name climbs
// out of the storage dir is kept under its attachment uuid inside it, and
// downloads under its name (GHSA-8xg8-mx97-mj26).
func TestHandler_AttachmentStaysInStorage(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "attachments")
	files := storage.NewAttachmentStore("filesystem", dir)
	db := openAttachmentDB(t)
	h := &handler{attachments: files, db: db}
	mux := http.NewServeMux()
	serverhttp.RegisterAttachmentAPI(mux, db, files, func(h http.Handler) http.Handler { return h })

	for _, name := range []string{"../../canary.txt", "..", `..\..\canary.txt`, "report.txt"} {
		t.Run(name, func(t *testing.T) {
			body := "--B\r\nContent-Disposition: form-data; name=\"f\"; filename=\"" + name + "\"\r\n" +
				"Content-Type: text/plain\r\n\r\npwned\r\n--B--\r\n"
			r := httptest.NewRequest("POST", "/upload", strings.NewReader(body))
			r.Header.Set("Content-Type", "multipart/form-data; boundary=B")
			inc, err := h.Handle(r)
			if err != nil {
				t.Fatal(err)
			}

			var uuid, path string
			if err := db.QueryRow(`SELECT uuid, path FROM http_dump_attachments WHERE event_uuid = ?`, inc.UUID).Scan(&uuid, &path); err != nil {
				t.Fatal(err)
			}
			if want := inc.UUID + "/" + uuid; path != want {
				t.Errorf("stored key %q, want %q", path, want)
			}
			if _, err := os.Stat(filepath.Join(dir, inc.UUID, uuid)); err != nil {
				t.Errorf("file not under the storage dir: %v", err)
			}
			code, got, _ := download(t, mux, "/api/http-dump/attachments/"+inc.UUID+"/"+uuid)
			if code != 200 || got != "pwned" {
				t.Errorf("download = %d %q, want 200 pwned", code, got)
			}
		})
	}

	if _, err := os.Stat(filepath.Join(root, "canary.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("canary written outside the storage dir (stat err %v)", err)
	}
}

// TestHandler_LegacyAttachmentDownloads: an attachment stored before the fix
// under {event}/{filename} still downloads.
func TestHandler_LegacyAttachmentDownloads(t *testing.T) {
	dir := t.TempDir()
	files := storage.NewAttachmentStore("filesystem", dir)
	db := openAttachmentDB(t)
	mux := http.NewServeMux()
	serverhttp.RegisterAttachmentAPI(mux, db, files, func(h http.Handler) http.Handler { return h })

	if err := os.MkdirAll(filepath.Join(dir, "evt-old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "evt-old", "old report.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO http_dump_attachments (uuid, event_uuid, name, path, size, mime) VALUES ('att-old', 'evt-old', 'old report.txt', 'evt-old/old report.txt', 3, 'text/plain')`); err != nil {
		t.Fatal(err)
	}
	code, got, disp := download(t, mux, "/api/http-dump/attachments/evt-old/att-old")
	if code != 200 || got != "old" || !strings.Contains(disp, "old report.txt") {
		t.Errorf("download = %d %q %q, want 200 old with the name", code, got, disp)
	}
}
