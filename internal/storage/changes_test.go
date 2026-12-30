package storage_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

func newChangesStore(t *testing.T) *storage.SQLiteStore {
	t.Helper()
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
	return storage.NewSQLiteStore(db)
}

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
	s := newChangesStore(t)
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
	start := mustCursor(t, s)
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

// A walk by cursor lists every change once, in order, whatever the page: first
// the events from before the numbers by time and uuid, then the numbered ones.
func TestWalk(t *testing.T) {
	ctx := context.Background()
	s := newChangesStore(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	at := func(uuid, project string, ts float64) event.Event {
		ev := makeEvent(uuid, "ray", project)
		ev.Timestamp = ts
		return ev
	}
	// More than one window of old rows, all at one time.
	var want []string
	must(s.Store(ctx, at("z", "p", 1000)))
	want = append(want, "z")
	for i := range storage.WalkWindow + 5 {
		id := fmt.Sprintf("old%04d", i)
		must(s.Store(ctx, at(id, "p", 2000.5)))
		want = append(want, id)
	}
	must(s.Store(ctx, at("other", "q", 2000.5)))
	must(s.TrackChanges(ctx))
	must(s.Store(ctx, at("n1", "p", 1))) // an event's own time does not matter
	must(s.Store(ctx, at("n2", "p", 1)))
	must(s.UpdatePayload(ctx, "z", json.RawMessage(`{"later":1}`)))
	want = append(want[1:], "n1", "n2", "z")

	for _, limit := range []int{7, 100, 10000} {
		var got []string
		opts := event.FindOptions{Project: "p"}
		for end := false; !end; {
			n := 0
			var c event.Cursor
			var err error
			c, end, err = s.Walk(ctx, opts, time.Time{}, func(uuid string, ev *event.Event) bool {
				if ev == nil {
					return true
				}
				if n == limit {
					return false
				}
				n++
				got = append(got, uuid)
				return true
			})
			must(err)
			parsed, err := event.ParseCursor("since", c.String())
			must(err)
			opts.Since = &parsed
		}
		if !slices.Equal(got, want) {
			t.Errorf("limit %d: %d events, want %d", limit, len(got), len(want))
		}
	}

	// By time, and with a time that is over at once: a walk always moves on.
	since := event.Cursor{At: 2000_500_000}
	var got []string
	steps := 0
	for end := false; !end; steps++ {
		var c event.Cursor
		var err error
		c, end, err = s.Walk(ctx, event.FindOptions{Project: "p", Since: &since}, time.Unix(1, 0), func(uuid string, ev *event.Event) bool {
			if ev != nil {
				got = append(got, uuid)
			}
			return true
		})
		must(err)
		since = c
	}
	if !slices.Equal(got, want) || steps < 2 {
		t.Errorf("by time: %d events in %d steps, want %d", len(got), steps, len(want))
	}
}
