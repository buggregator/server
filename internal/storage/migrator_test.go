package storage_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/buggregator/server/v2/internal/storage"
)

func TestMigrator_AddSQL_and_Run(t *testing.T) {
	db := setupTestDB(t) // reuse from sqlite_test.go
	m := storage.NewMigrator(db)

	m.AddSQL("test", "001_create_test.sql", "CREATE TABLE test_table (id INTEGER PRIMARY KEY, name TEXT)")

	if err := m.Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Verify table was created
	_, err := db.Exec("INSERT INTO test_table (id, name) VALUES (1, 'hello')")
	if err != nil {
		t.Fatalf("table not created: %v", err)
	}

	// Verify migration is tracked
	var count int
	db.QueryRow("SELECT COUNT(*) FROM migrations WHERE name = ?", "test/001_create_test.sql").Scan(&count)
	if count != 1 {
		t.Errorf("migration not tracked, count = %d", count)
	}
}

func TestMigrator_SkipsAlreadyApplied(t *testing.T) {
	db := setupTestDB(t)
	m := storage.NewMigrator(db)

	m.AddSQL("test", "001_create.sql", "CREATE TABLE skip_test (id INTEGER)")
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}

	// Run again with same migration — should not fail
	m2 := storage.NewMigrator(db)
	m2.AddSQL("test", "001_create.sql", "CREATE TABLE skip_test (id INTEGER)")
	if err := m2.Run(); err != nil {
		t.Fatalf("second Run should skip: %v", err)
	}
}

func TestMigrator_SortsByName(t *testing.T) {
	db := setupTestDB(t)
	m := storage.NewMigrator(db)

	// Add in reverse order
	m.AddSQL("test", "002_add_col.sql", "ALTER TABLE ordered_test ADD COLUMN name TEXT")
	m.AddSQL("test", "001_create.sql", "CREATE TABLE ordered_test (id INTEGER PRIMARY KEY)")

	if err := m.Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Verify both applied (table exists with name column)
	_, err := db.Exec("INSERT INTO ordered_test (id, name) VALUES (1, 'test')")
	if err != nil {
		t.Fatalf("migration order incorrect: %v", err)
	}
}

func TestMigrator_MultipleStatements(t *testing.T) {
	db := setupTestDB(t)
	m := storage.NewMigrator(db)

	m.AddSQL("test", "001_multi.sql", `
		CREATE TABLE multi_a (id INTEGER);
		CREATE TABLE multi_b (id INTEGER);
	`)

	if err := m.Run(); err != nil {
		t.Fatal(err)
	}

	// Verify both tables exist
	_, err := db.Exec("INSERT INTO multi_a (id) VALUES (1)")
	if err != nil {
		t.Fatal("multi_a not created")
	}
	_, err = db.Exec("INSERT INTO multi_b (id) VALUES (1)")
	if err != nil {
		t.Fatal("multi_b not created")
	}
}

// A migration that breaks half way leaves nothing of itself, so the fixed one
// runs from its start. A new database keeps nothing at all; one in use keeps
// the migrations before the broken one.
func TestMigrator_BrokenLeavesNoHalf(t *testing.T) {
	const (
		first  = "CREATE TABLE a (id INTEGER); INSERT INTO a VALUES (1)"
		broken = "ALTER TABLE a ADD COLUMN name TEXT; UPDATE a SET name = 'x'; INSERT INTO nowhere VALUES (1)"
		fixed  = "ALTER TABLE a ADD COLUMN name TEXT; UPDATE a SET name = 'x'"
	)
	for _, tt := range []struct {
		name    string
		used    bool
		applied int
	}{
		{"new database", false, 0},
		{"database in use", true, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, err := storage.Open(filepath.Join(t.TempDir(), "b.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			run := func(second string) error {
				m := storage.NewMigrator(db)
				m.AddSQL("test", "000.sql", "CREATE TABLE before (id INTEGER)")
				if second != "" {
					m.AddSQL("test", "001.sql", first)
					m.AddSQL("test", "002.sql", second)
				}
				return m.Run()
			}
			if tt.used {
				if err := run(""); err != nil {
					t.Fatal(err)
				}
			}
			if err := run(broken); err == nil {
				t.Fatal("the broken migration passed")
			}
			if n := count(t, db, `SELECT COUNT(*) FROM migrations`); n != tt.applied {
				t.Errorf("%d migrations applied, want %d", n, tt.applied)
			}
			if n := count(t, db, `SELECT COUNT(*) FROM pragma_table_info('a') WHERE name = 'name'`); n != 0 {
				t.Error("half of the broken migration stayed")
			}
			if err := run(fixed); err != nil {
				t.Fatalf("after the fix: %v", err)
			}
			if n := count(t, db, `SELECT COUNT(*) FROM a WHERE name = 'x'`); n != 1 {
				t.Errorf("%d rows migrated, want 1", n)
			}
		})
	}
}

func TestMigrator_RegisteredTwiceRunsOnce(t *testing.T) {
	m := storage.NewMigrator(setupTestDB(t))
	for range 2 {
		m.AddSQL("test", "001.sql", "CREATE TABLE twice (id INTEGER)")
	}
	if err := m.Run(); err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
