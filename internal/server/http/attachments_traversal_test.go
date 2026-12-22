package http_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/storage"
)

// TestAttachmentAPI_NoReadOutsideStorage: the download and preview routes take
// only ids from the URL (looked up in the database); a traversal in the URL, or
// a stored path that leads outside the storage directory, never reads a file.
func TestAttachmentAPI_NoReadOutsideStorage(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "attachments")
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, table := range []string{"smtp_attachments", "http_dump_attachments"} {
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS ` + table + ` (
			uuid TEXT PRIMARY KEY, event_uuid TEXT NOT NULL, name TEXT NOT NULL, path TEXT NOT NULL,
			size INTEGER NOT NULL DEFAULT 0, mime TEXT NOT NULL DEFAULT '', content_id TEXT DEFAULT ''
		)`); err != nil {
			t.Fatal(err)
		}
		// A row whose stored path leads outside the storage directory.
		if _, err := db.Exec(`INSERT INTO `+table+` (uuid, event_uuid, name, path, mime) VALUES ('bad', 'ev', 'secret.txt', '../secret.txt', 'text/plain')`); err != nil {
			t.Fatal(err)
		}
	}

	store := storage.NewAttachmentStore("filesystem", dir)
	mux := http.NewServeMux()
	serverhttp.RegisterAttachmentAPI(mux, db, store, func(next http.Handler) http.Handler { return next })

	var urls []string
	for _, prefix := range []string{"/api/smtp/attachments", "/api/http-dump/attachments", "/api/http-dumps/attachments"} {
		urls = append(urls,
			prefix+"/ev/bad",
			prefix+"/ev/preview/bad",
			prefix+"/ev/..%2F..%2Fsecret.txt",
			prefix+"/ev/preview/..%2F..%2Fsecret.txt",
			prefix+"/..%2F..%2F/secret.txt",
			prefix+"/ev/../../secret.txt",
		)
	}
	for _, u := range urls {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
		if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "top-secret") {
			t.Errorf("GET %s: status %d, body %q; want no file outside storage", u, rec.Code, rec.Body.String())
		}
	}
}
