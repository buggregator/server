package xdebugtrace

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
)

// TestReplaceKey_FilesFollowTheEvent: a trace uploaded with the replace key
// header replaces the stored trace in place; its files are renamed to the
// kept uuid (the old ones removed), so the payload, the index and the
// startup sweep agree.
func TestReplaceKey_FilesFollowTheEvent(t *testing.T) {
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
	dir := filepath.Join(t.TempDir(), "traces")
	mod := New(dir, Limits{})
	if err := mod.OnInit(db); err != nil {
		t.Fatal(err)
	}
	store := storage.NewSQLiteStore(db)
	store.OnDelete(mod.OnEventsDeleted)
	es := serverhttp.NewEventService(store, ws.NewHub(), module.NewRegistry(), nil, db)
	ctx := context.Background()

	upload := func(body []byte, key string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		r.Header.Set(headerDetectedType, Type)
		if key != "" {
			r.Header.Set(headerReplaceKey, key)
		}
		in, err := mod.HTTPHandler().Handle(r)
		if err != nil {
			t.Fatal(err)
		}
		in.ReplaceKey = key // as the ingestion pipeline sets it from the header
		if err := es.HandleIncoming(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	files := func() []string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		sort.Strings(names)
		return names
	}

	upload([]byte(sample), "checkout")
	upload(gz(t, sample), "checkout")

	evs, _ := store.FindAll(ctx, event.FindOptions{Type: Type})
	if len(evs) != 1 {
		t.Fatalf("stored %d traces, want 1", len(evs))
	}
	kept := evs[0].UUID
	var p Payload
	if err := json.Unmarshal(evs[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.File != kept+extGzip || !p.Compressed {
		t.Errorf("payload file %q (compressed %v), want %s", p.File, p.Compressed, kept+extGzip)
	}
	want := []string{kept + extIndex, kept + extGzip}
	sort.Strings(want)
	if got := files(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("files %v, want %v", got, want)
	}

	// A restart's sweep keeps the files the event refers to.
	if err := mod.OnInit(db); err != nil {
		t.Fatal(err)
	}
	if got := files(); len(got) != 2 {
		t.Fatalf("after the sweep: files %v, want %v", got, want)
	}

	// The kept name cannot be taken (here: a directory is in the way): the
	// upload fails and the stored trace keeps its files and payload.
	blocker := filepath.Join(dir, kept+extPlain)
	if err := os.MkdirAll(filepath.Join(blocker, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(sample)))
	r.Header.Set(headerDetectedType, Type)
	r.Header.Set(headerReplaceKey, "checkout")
	if in, err := mod.HTTPHandler().Handle(r); err == nil {
		t.Fatalf("upload over a blocked name: %+v, want an error", in)
	}
	os.RemoveAll(blocker)
	if got := files(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("files after the failed replace %v, want %v", got, want)
	}

	// Without a key a trace is a new event with files of its own.
	upload([]byte(sample), "")
	if got := files(); len(got) != 4 {
		t.Errorf("files after a trace without a key: %v", got)
	}
}
