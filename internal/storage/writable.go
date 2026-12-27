package storage

import (
	"context"
	"database/sql"
	"errors"

	sqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ErrReadOnly: the database opens but takes no writes, so every event sent to
// the server is lost.
var ErrReadOnly = errors.New("the database is read-only: new events are not stored; give the server's user write access to the database file and its directory")

// CheckWritable writes in a transaction and rolls it back. A database that
// takes no writes gives ErrReadOnly.
func CheckWritable(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return readOnly(err)
	}
	defer conn.Close()
	_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	if err == nil {
		// BEGIN alone passes: SQLite makes it a read on a read-only database.
		_, err = conn.ExecContext(ctx, "PRAGMA user_version = 1")
	}
	// Always: a cancelled BEGIN may still have taken the write lock, and the
	// connection goes back to the pool.
	_, rollbackErr := conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
	if isBusy(err) {
		return nil // another connection is writing, so the database takes writes
	}
	if err != nil {
		return readOnly(err)
	}
	return rollbackErr
}

func readOnly(err error) error {
	var se *sqlite.Error
	if errors.As(err, &se) && se.Code()&0xff == sqlite3.SQLITE_READONLY {
		return ErrReadOnly
	}
	return err
}

func isBusy(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code()&0xff == sqlite3.SQLITE_BUSY
}
