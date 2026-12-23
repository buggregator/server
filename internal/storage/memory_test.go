package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/storage"
)

// A cancelled query makes database/sql drop its connection. The in-memory
// database must outlive it, and must still end with the pool.
func TestOpen_InMemorySurvivesCancelledQuery(t *testing.T) {
	const slow = `WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < 100000000) SELECT COUNT(*) FROM c`

	for _, dsn := range []string{
		":memory:",
		"file::memory:",
		"file::memory:?_pragma=busy_timeout(1000)",
		"file:survives?mode=memory",
	} {
		t.Run(dsn, func(t *testing.T) {
			db, err := storage.OpenPooled(dsn, 4)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.Exec(`CREATE TABLE kept (a INT); INSERT INTO kept VALUES (1)`); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			var n int
			if err := db.QueryRowContext(ctx, slow).Scan(&n); err == nil {
				t.Fatal("the slow query was not cancelled")
			}

			if err := db.QueryRow(`SELECT COUNT(*) FROM kept`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("after a cancelled query: %d rows, %v; want 1", n, err)
			}
			if _, err := db.Exec(`INSERT INTO kept VALUES (2)`); err != nil {
				t.Fatalf("write after a cancelled query: %v", err)
			}

			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			again, err := storage.OpenPooled(dsn, 4)
			if err != nil {
				t.Fatal(err)
			}
			defer again.Close()
			if err := again.QueryRow(`SELECT COUNT(*) FROM sqlite_master`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("a new database after Close has %d tables, %v; want 0", n, err)
			}
		})
	}
}

// Two unnamed in-memory databases are never the same one, even while a query
// left over from the first still runs: closing a pool does not end it.
func TestOpen_InMemoryIsItsOwnDatabase(t *testing.T) {
	for _, dsn := range []string{
		":memory:",
		"file::memory:",
		":memory:?_pragma=busy_timeout(1000)",
		"file::memory:?cache=shared",
		"file::memory:?mode=rwc",
		"file::memory:?mode=rw",
		"file::memory:#x",
	} {
		t.Run(dsn, func(t *testing.T) {
			first, err := storage.Open(dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer first.Close()
			if _, err := first.Exec(`CREATE TABLE left_over (a INT); INSERT INTO left_over VALUES (1), (2)`); err != nil {
				t.Fatal(err)
			}
			running, err := first.Query(`SELECT a FROM left_over`)
			if err != nil {
				t.Fatal(err)
			}
			defer running.Close()
			if !running.Next() {
				t.Fatal("no row", running.Err())
			}
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}

			second, err := storage.Open(dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer second.Close()
			var n int
			if err := second.QueryRow(`SELECT COUNT(*) FROM sqlite_master`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("a new database has %d tables, %v; want 0", n, err)
			}
			if _, err := second.Exec(`CREATE TABLE own (a INT)`); err != nil {
				t.Fatalf("write to a new database: %v", err)
			}
			// The size limit tells a database file from memory by this name.
			var file string
			if err := second.QueryRow(`SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file); err != nil || file != "" {
				t.Fatalf("file = %q, %v; want none", file, err)
			}
		})
	}
}
