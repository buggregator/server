package storage_test

import (
	"strings"
	"testing"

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
