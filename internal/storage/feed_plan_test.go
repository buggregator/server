package storage_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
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
		if p := queryPlan(t, db, storage.FindAllQuery, opts); !strings.Contains(p, "events_idx_feed") || strings.Contains(p, "TEMP B-TREE") ||
			opts.From > 0 && !strings.Contains(p, "<expr>") { // the window is a range of the index
			t.Errorf("%+v: %s", opts, p)
		}
		opts.Offset = 0 // Scan has none
		// Both halves end at their limit without a sort; only the window is sorted.
		if p := queryPlan(t, db, storage.PlacesQuery, opts); len(alongFeed.FindAllString(p, -1)) != 2 {
			t.Errorf("scan past the pinned, %+v: %s", opts, p)
		}
	}
}

var alongFeed = regexp.MustCompile(`SEARCH events USING INDEX events_idx_feed[^;]*; SCAN `)

func queryPlan(t *testing.T, db *sql.DB, build func(event.FindOptions) (string, []any), opts event.FindOptions) string {
	t.Helper()
	query, args := build(opts)
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, step)
	}
	return strings.Join(plan, "; ")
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
			listed, err := store.FindAll(ctx, tt.opts)
			if err != nil {
				t.Fatal(err)
			}
			got, scanned := "", tt.want
			for _, ev := range listed {
				got += ev.UUID
			}
			if tt.opts.Limit == 0 { // Scan has no pages
				scanned = ""
				if _, end, err := store.Scan(ctx, tt.opts, time.Time{}, func(ev event.Event) bool { scanned += ev.UUID; return true }); err != nil || !end {
					t.Fatal(end, err)
				}
			}
			if got != tt.want || scanned != tt.want {
				t.Errorf("%s, %+v: %q listed, %q scanned, want %q", name, tt.opts, got, scanned, tt.want)
			}
		}
		restore()
	}
}

// A scan reads in windows: over any of their ends the order and the answer are
// those of the list, and events are stored while it checks one.
func TestScan_Windows(t *testing.T) {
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
	if err := store.TrackChanges(ctx); err != nil {
		t.Fatal(err)
	}
	add := func(uuid, typ string, at float64, pinned bool) {
		if err := store.Store(ctx, event.Event{UUID: uuid, Type: typ, Project: "p", Payload: json.RawMessage(`{}`), Timestamp: at, IsPinned: pinned}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 23 { // many at the same time
		add(fmt.Sprint(i), []string{"a", "b"}[i%2], float64(1000+i/4), i%5 == 0)
	}
	t.Cleanup(storage.SetFindFew(0))
	for _, opts := range []event.FindOptions{
		{}, {PinnedFirst: true}, {Type: "a"}, {Type: "a", PinnedFirst: true}, {Types: []string{"a", "x"}, PinnedFirst: true},
		{From: 1002, To: 1004}, {From: 1002, To: 1004, PinnedFirst: true}, {Project: "p", Type: "b", PinnedFirst: true}, {Type: "x", PinnedFirst: true},
	} {
		scan := func(window, at int, during func()) string {
			defer storage.SetScanWindow(window)()
			var got []string
			now, end, err := store.Scan(ctx, opts, time.Time{}, func(ev event.Event) bool {
				if len(got) == at && during != nil {
					during()
				}
				got = append(got, ev.UUID)
				return true
			})
			if err != nil || !end || now.Store == "" {
				t.Fatal(now, end, err)
			}
			return strings.Join(got, " ")
		}
		want := scan(1000, 0, nil)
		listed, err := store.FindAll(ctx, opts)
		if err != nil || len(listed) != len(strings.Fields(want)) {
			t.Fatalf("%+v: %d listed, %q scanned, %v", opts, len(listed), want, err)
		}
		for i, uuid := range strings.Fields(want) {
			if opts.PinnedFirst && i > 0 && listed[i].IsPinned && !listed[i-1].IsPinned {
				t.Fatalf("%+v: %s", opts, uuid)
			}
		}
		for _, window := range []int{1, 2, 3, 7} {
			if got := scan(window, 0, nil); got != want {
				t.Errorf("%+v by %d: %q, want %q", opts, window, got, want)
			}
		}
		if want != "" {
			if got := scan(2, 0, func() { add("new", "a", 1003, false) }); got != want {
				t.Errorf("%+v: %q with an event stored meanwhile, want %q", opts, got, want)
			}
			if err := store.Delete(ctx, "new"); err != nil {
				t.Fatal(err)
			}
			// A pin set or taken off meanwhile neither hides an event nor repeats it.
			for i := range 23 {
				uuid := fmt.Sprint(i)
				toggle, back := store.Pin, store.Unpin
				if i%5 == 0 {
					toggle, back = back, toggle
				}
				for _, at := range []int{0, 3, 6} {
					got := scan(2, at, func() {
						if err := toggle(ctx, uuid); err != nil {
							t.Fatal(err)
						}
					})
					if sorted(got) != sorted(want) {
						t.Errorf("%+v: %q with the pin of %s changed after %d, want the events of %q", opts, got, uuid, at, want)
					}
					if err := back(ctx, uuid); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
	}
}

func sorted(uuids string) string {
	list := strings.Fields(uuids)
	slices.Sort(list)
	return strings.Join(list, " ")
}
