package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
)

var memoryDatabases atomic.Int64

// ownMemoryDSN gives an unnamed in-memory database (":memory:",
// "file::memory:…") a name no other one in this process has.
//
// The shared cache finds a database by its name, so all unnamed ones were the
// same database: a second pool saw the tables, rows and locks of the first,
// also of a closed one with a query still running. A database named in the DSN
// ("file:x?mode=memory") keeps its name.
func ownMemoryDSN(dsn string) string {
	if dsn == ":memory:" {
		dsn = "file::memory:?_pragma=journal_mode(WAL)"
	}
	rest, ok := strings.CutPrefix(strings.TrimPrefix(dsn, "file:"), ":memory:")
	if !ok {
		return dsn
	}
	rest, _, _ = strings.Cut(rest, "#") // SQLite ignores what follows it
	dsn = "file:buggregator-" + strconv.FormatInt(memoryDatabases.Add(1), 10) + "?"
	if params := strings.TrimPrefix(rest, "?"); params != "" {
		dsn += params + "&"
	}
	// Last: SQLite takes the last mode, and any other one makes this a file.
	return dsn + "mode=memory"
}

// memoryConnector opens connections to a shared in-memory database and holds
// one more itself, outside the pool.
//
// SQLite deletes an in-memory database when its last connection closes, and
// database/sql closes a connection whose query was cancelled: the client left
// or a timeout ended. With the pool's only connection, all events and tables
// went with it. The one held here never runs a query, so it is never closed
// before the pool is.
type memoryConnector struct {
	driver driver.Driver
	dsn    string
	keep   driver.Conn
}

func (c *memoryConnector) Connect(context.Context) (driver.Conn, error) {
	return c.driver.Open(c.dsn)
}

func (c *memoryConnector) Driver() driver.Driver { return c.driver }

// Close is called by sql.DB.Close, after it closed the pool.
func (c *memoryConnector) Close() error { return c.keep.Close() }

// keepInMemory replaces db, not used yet, with a pool whose in-memory database
// lives until the pool is closed.
func keepInMemory(db *sql.DB, dsn string) (*sql.DB, error) {
	drv := db.Driver()
	if err := db.Close(); err != nil {
		return nil, err
	}
	dsn = sharedCacheDSN(dsn)
	keep, err := drv.Open(dsn)
	if err != nil {
		return nil, fmt.Errorf("open in-memory database: %w", err)
	}
	return sql.OpenDB(&memoryConnector{driver: drv, dsn: dsn, keep: keep}), nil
}

// sharedCacheDSN adds cache=shared to an in-memory DSN that does not set the
// cache: without it every connection gets an empty database of its own.
func sharedCacheDSN(dsn string) string {
	if strings.Contains(dsn, "cache=") {
		return dsn
	}
	if !strings.HasPrefix(dsn, "file:") {
		dsn = "file:" + dsn
	}
	if strings.Contains(dsn, "?") {
		return dsn + "&cache=shared"
	}
	return dsn + "?cache=shared"
}
