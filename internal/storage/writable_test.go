package storage

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestCheckWritable(t *testing.T) {
	file := filepath.Join(t.TempDir(), "events.db")
	db, err := OpenPooled(file, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE a (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if err := CheckWritable(context.Background(), db); err != nil {
		t.Fatalf("writable: %v", err)
	}
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 0 {
		t.Fatalf("the check changed the database: user_version %d, %v", version, err)
	}
	// The check leaves no transaction behind.
	if _, err := db.Exec("INSERT INTO a VALUES (1)"); err != nil {
		t.Fatal(err)
	}

	ro, err := OpenPooled("file:"+file+"?mode=ro", 4)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if err := CheckWritable(context.Background(), ro); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("read-only: %v", err)
	}

	mem, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	if err := CheckWritable(context.Background(), mem); err != nil {
		t.Fatalf("memory: %v", err)
	}
}

// A long write is healthy with any busy_timeout of the DSN.
func TestCheckWritableBusy(t *testing.T) {
	db, err := OpenPooled("file:"+filepath.Join(t.TempDir(), "events.db")+"?_pragma=busy_timeout(50)", 4)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if err := CheckWritable(context.Background(), db); err != nil {
		t.Errorf("busy: %v", err)
	}
	if _, err := conn.ExecContext(context.Background(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
}
