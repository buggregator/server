package smtp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
)

// TestSMTP_AttachmentStaysInStorage: a MIME attachment whose name climbs out
// of the storage dir is kept under its attachment uuid inside it; download
// and the inline cid preview serve it (GHSA-8xg8-mx97-mj26).
func TestSMTP_AttachmentStaysInStorage(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "attachments")
	files := storage.NewAttachmentStore("filesystem", dir)

	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := storage.NewMigrator(db)
	if err := m.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}
	store := storage.NewSQLiteStore(db)
	es := serverhttp.NewEventService(store, ws.NewHub(), module.NewRegistry(), nil, db)
	b := &backend{eventService: es, attachments: files, db: db}
	mux := http.NewServeMux()
	serverhttp.RegisterAttachmentAPI(mux, db, files, func(h http.Handler) http.Handler { return h })

	names := []string{"../../canary.txt", "..", `..\..\canary.txt`, "report.txt"}
	for _, name := range names {
		msg := "From: app@example.com\r\nTo: ops@example.com\r\nSubject: " + name + "\r\n" +
			"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=B\r\n\r\n" +
			"--B\r\nContent-Type: text/html\r\n\r\n<img src=\"cid:img1\">\r\n" +
			"--B\r\nContent-Type: text/plain\r\nContent-ID: <img1>\r\n" +
			"Content-Disposition: inline; filename=\"" + name + "\"\r\n\r\npwned\r\n--B--\r\n"
		s := &session{backend: b}
		if err := s.Data(bytes.NewReader([]byte(msg))); err != nil {
			t.Fatal(err)
		}
	}

	evs, _ := store.FindAll(context.Background(), event.FindOptions{Type: "smtp"})
	if len(evs) != len(names) {
		t.Fatalf("stored %d events, want %d", len(evs), len(names))
	}
	for _, ev := range evs {
		var uuid, path string
		if err := db.QueryRow(`SELECT uuid, path FROM smtp_attachments WHERE event_uuid = ?`, ev.UUID).Scan(&uuid, &path); err != nil {
			t.Fatalf("event %s: %v", ev.UUID, err)
		}
		if want := ev.UUID + "/" + uuid; path != want {
			t.Errorf("stored key %q, want %q", path, want)
		}
		for _, url := range []string{
			"/api/smtp/attachments/" + ev.UUID + "/" + uuid,
			"/api/smtp/attachments/" + ev.UUID + "/preview/" + uuid,
		} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest("GET", url, nil))
			got, _ := io.ReadAll(rec.Body)
			if rec.Code != 200 || string(got) != "pwned" {
				t.Errorf("GET %s = %d %q, want 200 pwned", url, rec.Code, got)
			}
		}
		if !strings.Contains(string(ev.Payload), "/api/smtp/attachments/"+ev.UUID+"/preview/"+uuid) {
			t.Errorf("cid not replaced with the preview url in %s", ev.Payload)
		}
	}

	if _, err := os.Stat(filepath.Join(root, "canary.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("canary written outside the storage dir (stat err %v)", err)
	}
}
