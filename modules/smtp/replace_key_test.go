package smtp

import (
	"bytes"
	"context"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
)

func mailWithAttachment(key, name, content string) string {
	h := "From: app@example.com\r\nTo: ops@example.com\r\nSubject: state\r\n"
	if key != "" {
		h += "X-Buggregator-Replace-Key: " + key + "\r\n"
	}
	return h + "MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=B\r\n\r\n" +
		"--B\r\nContent-Type: text/plain\r\n\r\nstate " + content + "\r\n" +
		"--B\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=\"" + name + "\"\r\n\r\n" + content + "\r\n" +
		"--B--\r\n"
}

// TestSMTP_ReplaceKey: a message with the header replaces the stored one
// with the same key in place; its attachments replace the old ones.
func TestSMTP_ReplaceKey(t *testing.T) {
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
	files := storage.NewAttachmentStore("memory", "")
	es := serverhttp.NewEventService(store, ws.NewHub(), module.NewRegistry(), nil, db)
	b := &backend{eventService: es, attachments: files, db: db}

	deliver := func(msg string) {
		t.Helper()
		s := &session{backend: b}
		if err := s.Data(bytes.NewReader([]byte(msg))); err != nil {
			t.Fatal(err)
		}
	}
	deliver(mailWithAttachment("status", "one.txt", "one"))
	first, _ := store.FindAll(context.Background(), event.FindOptions{Type: "smtp"})
	if len(first) != 1 {
		t.Fatalf("after first mail: %d events", len(first))
	}
	deliver(mailWithAttachment("status", "two.txt", "two"))
	deliver(mailWithAttachment("", "plain.txt", "plain"))

	evs, _ := store.FindAll(context.Background(), event.FindOptions{Type: "smtp"})
	if len(evs) != 2 {
		t.Fatalf("stored %d events, want the replaced one and the plain one", len(evs))
	}
	var kept *event.Event
	for i := range evs {
		if evs[i].ReplaceKey == "status" {
			kept = &evs[i]
		}
	}
	if kept == nil || kept.UUID != first[0].UUID || !bytes.Contains(kept.Payload, []byte("state two")) {
		t.Fatalf("kept event %+v, want uuid %s with the second mail", kept, first[0].UUID)
	}

	rows, err := db.Query(`SELECT name, path FROM smtp_attachments WHERE event_uuid = ?`, kept.UUID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name, path string
		rows.Scan(&name, &path)
		names = append(names, name)
		if data, err := files.Get(path); err != nil || !bytes.Contains(data, []byte("two")) {
			t.Errorf("attachment %s: %q, %v", path, data, err)
		}
	}
	if len(names) != 1 || names[0] != "two.txt" {
		t.Errorf("attachments of the kept event %v, want [two.txt]", names)
	}
	if _, err := files.Get(kept.UUID + "/one.txt"); err == nil {
		t.Error("old attachment file one.txt still stored")
	}
}
