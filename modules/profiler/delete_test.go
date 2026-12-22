package profiler

import (
	"testing"

	"github.com/buggregator/server/v2/internal/storage"
)

// The profile goes with its event, a bad payload does not fail the delete, and
// the migration removes profiles whose event was deleted before the trigger.
func TestDeleteProfileWithEvent(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	profiles := func() (out string) {
		t.Helper()
		if err := db.QueryRow(`SELECT COALESCE((SELECT group_concat(uuid, ' ') FROM (SELECT uuid FROM profiles ORDER BY uuid)), '') || '|' ||
			COALESCE((SELECT group_concat(profile_uuid, ' ') FROM (SELECT profile_uuid FROM profile_edges ORDER BY profile_uuid)), '')`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	m := &Module{}
	run := func() {
		t.Helper()
		mig := storage.NewMigrator(db)
		if err := mig.AddFromFS("core", storage.CoreMigrations, "migrations"); err != nil {
			t.Fatal(err)
		}
		if err := m.RegisterMigrations(mig); err != nil {
			t.Fatal(err)
		}
		if err := mig.Run(); err != nil {
			t.Fatal(err)
		}
	}
	run()
	exec(`INSERT INTO events (uuid, type, payload, timestamp) VALUES
		('e1', 'profiler', '{"profile_uuid":"p1"}', '1'), ('e2', 'profiler', '{"profile_uuid":"p2"}', '2'),
		('bad', 'profiler', '{broken', '3'), ('none', 'profiler', '{}', '4'), ('log', 'monolog', '{"profile_uuid":"p2"}', '5')`)
	exec(`INSERT INTO profiles (uuid, name) VALUES ('p1', 'x'), ('p2', 'x'), ('orphan', 'x')`)
	exec(`INSERT INTO profile_edges (uuid, profile_uuid, "order", callee) VALUES
		('1', 'p1', 0, 'main'), ('2', 'p2', 0, 'main'), ('3', 'orphan', 0, 'main')`)

	// An older database: the migration has not run yet.
	exec(`DELETE FROM migrations WHERE name LIKE '%delete_orphan_profiles%'`)
	run()
	if got := profiles(); got != "p1 p2|p1 p2" {
		t.Fatalf("after the migration: %s", got)
	}

	if err := m.OnInit(db); err != nil {
		t.Fatal(err)
	}
	exec(`DELETE FROM events WHERE uuid IN ('e1', 'bad', 'none', 'log')`)
	if got := profiles(); got != "p2|p2" {
		t.Errorf("after the delete: %s", got)
	}
}
