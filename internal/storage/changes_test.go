package storage_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

func mustCursor(t *testing.T, s *storage.SQLiteStore) event.Cursor {
	t.Helper()
	c, err := s.Cursor(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestListSince(t *testing.T) {
	ctx := context.Background()
	db, err := storage.OpenPooled(filepath.Join(t.TempDir(), "c.db")+"?_pragma=journal_mode(WAL)&_pragma=synchronous(OFF)", 4)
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
	s := storage.NewSQLiteStore(db)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	since := func(c event.Cursor) (string, event.Cursor) {
		t.Helper()
		// Through its text, as a client passes it.
		parsed, err := event.ParseCursor("since", c.String())
		must(err)
		page, err := s.List(ctx, event.FindOptions{Since: &parsed, PinnedFirst: true})
		must(err)
		got := ""
		for _, ev := range page.Events {
			got += ev.UUID
		}
		return got, page.Cursor
	}
	expect := func(what string, c event.Cursor, want string) event.Cursor {
		t.Helper()
		got, now := since(c)
		if got != want {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
		return now
	}

	must(s.Store(ctx, makeEvent("o", "ray", "default"))) // before the numbers
	must(s.TrackChanges(ctx))
	start, err := s.Cursor(ctx)
	must(err)
	// All events have one timestamp, older than the cursor: the place decides.
	must(s.Store(ctx, makeEvent("a", "ray", "default")))
	c := expect("a new event", start, "a")
	expect("nothing new", c, "")
	must(s.UpdatePayload(ctx, "o", json.RawMessage(`{"merged":1}`)))
	c = expect("an old event changed", c, "o")

	// The number of a deleted event is not given again.
	must(s.Store(ctx, makeEvent("b", "ray", "default")))
	c = expect("the newest", c, "b")
	must(s.Delete(ctx, "b"))
	must(s.Store(ctx, makeEvent("d", "ray", "default")))
	expect("after a delete", c, "d")

	// So many that they are read in the order of the feed, not one by one.
	many := expect("nothing since the last list", mustCursor(t, s), "")
	for i := range 2100 {
		must(s.Store(ctx, makeEvent(fmt.Sprintf("n%d", i), "ray", "many")))
	}
	page, err := s.List(ctx, event.FindOptions{Since: &many, PinnedFirst: true})
	must(err)
	if len(page.Events) != 2100 {
		t.Errorf("%d events of 2100", len(page.Events))
	}
	_, err = s.DeleteAll(ctx, event.DeleteOptions{Project: "many"})
	must(err)

	other := c
	other.Store = "ffffffff"
	expect("another store: the time decides", other, "d")
	ahead := c
	ahead.Events.Seq += 1_000_000
	expect("a restored backup: the time decides", ahead, "d")
}
