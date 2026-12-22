package retention

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/buggregator/server/v2/internal/storage"
)

// Over MaxBytes the cleaner goes down to this share of it, so it does not
// have to delete again on every run.
const shrinkTo = 0.9

// attachmentTables hold the size of each attachment. The files are outside
// SQLite (in memory by default), so they are added to the database size.
var attachmentTables = []string{"smtp_attachments", "http_dump_attachments"}

// size is what the stored data takes: the used pages of the database and the
// attachments. Free pages do not count: SQLite fills them before it grows.
func (c *Cleaner) size(ctx context.Context) (int64, error) {
	used, _, err := c.pages(ctx)
	if err != nil {
		return 0, err
	}
	for _, t := range attachmentTables {
		var n int64
		if err := c.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(size), 0) FROM `+t).Scan(&n); err != nil {
			return 0, err
		}
		used += n
	}
	return used, nil
}

// compactedSize is size without what deleted events left in the search index.
func (c *Cleaner) compactedSize(ctx context.Context) (int64, error) {
	if err := storage.CompactSearch(ctx, c.db); err != nil {
		return 0, err
	}
	return c.size(ctx)
}

// pages returns the used and the free bytes of the database.
func (c *Cleaner) pages(ctx context.Context) (used, free int64, err error) {
	var count, freelist, pageSize int64
	for _, p := range []struct {
		name string
		dst  *int64
	}{{"page_count", &count}, {"freelist_count", &freelist}, {"page_size", &pageSize}} {
		if err := c.db.QueryRowContext(ctx, `PRAGMA `+p.name).Scan(p.dst); err != nil {
			return 0, 0, err
		}
	}
	return (count - freelist) * pageSize, freelist * pageSize, nil
}

// shrink deletes the oldest data, events and the pruners' rows alike, until
// the size is under the limit.
func (c *Cleaner) shrink(ctx context.Context) (int, error) {
	size, err := c.size(ctx)
	if err == nil && size > c.policy.MaxBytes {
		// Events deleted before may still take space in the search index.
		size, err = c.compactedSize(ctx)
	}
	if err != nil {
		return 0, err
	}
	if size <= c.policy.MaxBytes {
		c.stuck = false
		return 0, nil
	}
	target := int64(float64(c.policy.MaxBytes) * shrinkTo)
	total := 0
	for size > target {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		// Rows differ in size: go in steps of half the excess and measure again.
		share := max(float64(size-target)/float64(size)/2, 0.01)
		cutoff, ok, err := c.oldest(ctx, share)
		if err != nil {
			return total, err
		}
		n := 0
		if ok {
			if n, err = c.deleteUntil(ctx, cutoff); err != nil {
				return total + n, err
			}
		}
		total += n
		if size, err = c.compactedSize(ctx); err != nil {
			return total, err
		}
		if n == 0 {
			break
		}
	}
	stuck := size > c.policy.MaxBytes
	if stuck && !c.stuck {
		slog.Warn("retention: over max_size_mb with nothing left to delete; pinned events are kept", "size_mb", size>>20, "max_size_mb", c.policy.MaxBytes>>20)
	}
	c.stuck = stuck
	return total, nil
}

// oldest returns the time (Unix seconds) up to which the oldest share of the
// unpinned events or of a pruner's rows goes, whichever is earlier; ok is
// false when there is nothing to delete.
func (c *Cleaner) oldest(ctx context.Context, share float64) (cutoff float64, ok bool, err error) {
	var n int
	if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE is_pinned = 0`).Scan(&n); err != nil {
		return 0, false, err
	}
	if n > 0 {
		err := c.db.QueryRowContext(ctx, `SELECT CAST(timestamp AS REAL) AS ts FROM events
			WHERE is_pinned = 0 ORDER BY ts LIMIT 1 OFFSET ?`, int(float64(n-1)*share)).Scan(&cutoff)
		if err != nil && err != sql.ErrNoRows {
			return 0, false, err
		}
		ok = err == nil
	}
	for _, p := range c.pruners {
		t, err := p.OldestShare(ctx, share)
		if err != nil {
			return 0, false, err
		}
		if t.IsZero() {
			continue
		}
		if ts := float64(t.UnixNano()) / 1e9; !ok || ts < cutoff {
			cutoff, ok = ts, true
		}
	}
	return cutoff, ok, nil
}

// deleteUntil deletes unpinned events up to and including cutoff, and the
// pruners' rows up to the end of its second (their times have no fraction).
func (c *Cleaner) deleteUntil(ctx context.Context, cutoff float64) (int, error) {
	total, err := c.deleteWhile(ctx, `SELECT uuid, COALESCE(project, '') FROM events
		WHERE is_pinned = 0 AND CAST(timestamp AS REAL) <= ? LIMIT ?`, cutoff, batch)
	if err != nil {
		return total, err
	}
	n, err := c.prune(ctx, time.Unix(int64(math.Floor(cutoff))+1, 0))
	return total + n, err
}

// reclaim gives the free pages of a database file back to the disk. A file
// without incremental auto_vacuum is rebuilt once, and only when max_size_mb
// asks for it and the file is over that; a failure waits for the next start. In memory there is nothing to do:
// SQLite reuses the free pages.
func (c *Cleaner) reclaim(ctx context.Context) error {
	var file string
	if err := c.db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file); err != nil || file == "" {
		return err
	}
	used, free, err := c.pages(ctx)
	if err != nil || free == 0 {
		return err
	}
	var mode int
	if err := c.db.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		return err
	}

	// The pragma and VACUUM have to run on one connection of the pool.
	conn, err := c.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	const incremental = 2
	switch {
	case mode == incremental:
		if err := incrementalVacuum(ctx, conn); err != nil {
			return err
		}
	case mode == 0 && !c.rebuilt && c.policy.MaxBytes > 0 && used+free > c.policy.MaxBytes:
		// VACUUM may renumber the rowids of events, and the backfills keep
		// their place by rowid: wait for them.
		var running bool
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM event_facets_backfill WHERE cursor < cutoff)
			OR EXISTS (SELECT 1 FROM event_search_backfill WHERE cursor < cutoff)`).Scan(&running); err != nil || running {
			return err
		}
		c.rebuilt = true // a failure (disk full) is not repeated every minute
		slog.Info("retention: rebuilding the database file once, so it can shrink", "file_mb", (used+free)>>20, "used_mb", used>>20)
		if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA auto_vacuum = %d`, incremental)); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `VACUUM`); err != nil {
			return err
		}
	default:
		return nil
	}
	// In WAL mode the file shrinks at a checkpoint.
	_, err = conn.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// incrementalVacuum cuts the free pages off the file, a few thousand per
// transaction, so ingestion waits for the write lock only shortly.
func incrementalVacuum(ctx context.Context, conn *sql.Conn) error {
	for prev := int64(math.MaxInt64); ; {
		var free int64
		if err := conn.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil {
			return err
		}
		if free == 0 || free >= prev {
			return nil
		}
		prev = free
		// The pragma frees one page per result row: read them all.
		rows, err := conn.QueryContext(ctx, `PRAGMA incremental_vacuum(4096)`)
		if err != nil {
			return err
		}
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
}
