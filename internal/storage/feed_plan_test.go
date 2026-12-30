package storage_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

// A page of the feed comes from an index in its order: a sort would read the
// payloads of every event of the project first.
func TestFindAll_FeedReadsAnIndexInOrder(t *testing.T) {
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
	for _, opts := range []event.FindOptions{
		{}, {Project: "p"}, {Type: "smtp"}, {Project: "p", Type: "smtp"},
		{From: 1700000000}, {Project: "p", From: 1700000000}, {Type: "smtp", From: 1700000000},
		{Project: "p", Type: "smtp", From: 1700000000, To: 1700000100, Offset: 50},
	} {
		opts.PinnedFirst, opts.Limit = true, 100
		query, args := storage.FindAllQuery(opts)
		rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var step string
			if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, step)
		}
		rows.Close()
		if p := strings.Join(plan, "; "); !strings.Contains(p, "events_idx_feed") || strings.Contains(p, "TEMP B-TREE") ||
			opts.From > 0 && !strings.Contains(p, "<expr>") { // the window is a range of the index
			t.Errorf("%+v: %s", opts, p)
		}
	}
}

// Few events of the types and projects asked for are sorted, many are read
// along the index of the time: the answer is the same.
func TestFindAll_TypesAndProjects(t *testing.T) {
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
	ctx := context.Background()
	for i, typ := range []string{"a", "b", "c", "a", "b", "c", "a"} {
		ev := event.Event{UUID: fmt.Sprint(i), Type: typ, Project: []string{"p", "q", "r"}[i/3], Payload: json.RawMessage(`{}`),
			Timestamp: float64(1000 - i), IsPinned: i == 4}
		if err := store.Store(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	for name, few := range map[string]int{"sorted": 5000, "by time": 0} {
		restore := storage.SetFindFew(few)
		for _, tt := range []struct {
			opts event.FindOptions
			want string
		}{
			{event.FindOptions{Type: "a"}, "036"},
			{event.FindOptions{Types: []string{"a", "b"}}, "01346"},
			{event.FindOptions{Types: []string{"a", "b"}, PinnedFirst: true}, "40136"},
			{event.FindOptions{Types: []string{"a", "b"}, PinnedFirst: true, Limit: 2, Offset: 1}, "01"},
			{event.FindOptions{Projects: []string{"q", "r"}, Type: "a"}, "36"},
			{event.FindOptions{Project: "q", From: 996}, "34"},
			{event.FindOptions{Types: []string{"x"}}, ""},
		} {
			got := ""
			if _, end, err := store.Scan(ctx, tt.opts, time.Time{}, func(ev event.Event) bool { got += ev.UUID; return true }); err != nil || !end {
				t.Fatal(end, err)
			}
			if got != tt.want {
				t.Errorf("%s, %+v: %q, want %q", name, tt.opts, got, tt.want)
			}
		}
		restore()
	}
}
