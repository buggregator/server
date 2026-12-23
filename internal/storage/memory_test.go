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
