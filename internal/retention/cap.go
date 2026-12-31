package retention

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/buggregator/server/v2/internal/storage"
)

// capSlack: a table over its limit goes down by a part of the limit more, so
// not every new row deletes an old one.
const capSlack = 40

// Cap is a limit of one table's own, besides the Policy: for rows that are no
// events and come by the thousand. The writer of the table calls Grew and Trim
// after each batch; the rows are counted only when they may be over. It is not
// for concurrent use.
type Cap struct {
	DB       *sql.DB
	Table    string // its primary key is the text column id
	Time     string // column to order by, the oldest go first
	Size     string // column with the bytes a row takes, with all that goes with it
	Where    string // the rows that may go
	MaxRows  int    // 0: any number
	MaxBytes int64  // 0: any size
	// Delete deletes up to 500 rows with all that goes with them. Trim calls it
	// in storage.InBatches: the other writers get their turn.
	Delete func(ctx context.Context, ids []string) error

	counted bool
	rows    int
	bytes   int64
}

// Grew tells what was written since: at least that, more does no harm.
func (c *Cap) Grew(rows int, bytes int64) { c.rows, c.bytes = c.rows+rows, c.bytes+bytes }

func (c *Cap) over(slack bool) bool {
	rows, bytes := c.MaxRows, c.MaxBytes
	if slack {
		rows, bytes = rows-rows/capSlack, bytes-bytes/capSlack
	}
	return c.MaxRows > 0 && c.rows > rows || c.MaxBytes > 0 && c.bytes > bytes
}

// Trim deletes the oldest rows while the table is over a limit and returns how
// many went.
func (c *Cap) Trim(ctx context.Context) (int, error) {
	if c.MaxRows <= 0 && c.MaxBytes <= 0 || c.counted && !c.over(false) {
		return 0, nil
	}
	if err := c.DB.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(`+c.Size+`), 0) FROM `+c.Table).Scan(&c.rows, &c.bytes); err != nil {
		return 0, fmt.Errorf("failed to count %s: %w", c.Table, err)
	}
	c.counted = true
	if !c.over(false) {
		return 0, nil
	}
	total := 0
	err := storage.InBatches(ctx, func(size int) (bool, error) {
		ids, err := c.oldest(ctx, min(size, batch))
		if err != nil || len(ids) == 0 {
			return false, err
		}
		if err := c.Delete(ctx, ids); err != nil {
			return false, err
		}
		total += len(ids)
		return c.over(true), nil
	})
	if err != nil {
		c.counted = false
	}
	return total, err
}

// oldest are the next rows to go, up to most, and takes them off the count.
func (c *Cap) oldest(ctx context.Context, most int) ([]string, error) {
	rows, err := c.DB.QueryContext(ctx, `SELECT id, `+c.Size+` FROM `+c.Table+` WHERE `+c.Where+` ORDER BY `+c.Time+`, id LIMIT ?`, most)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for c.over(true) && rows.Next() {
		var id string
		var size int64
		if err := rows.Scan(&id, &size); err != nil {
			return nil, err
		}
		ids = append(ids, id)
		c.rows, c.bytes = c.rows-1, c.bytes-size
	}
	return ids, rows.Err()
}

// OldestShare is Pruner.OldestShare for a table whose column at holds unix
// milliseconds; where are the rows PruneBefore deletes.
func OldestShare(ctx context.Context, db *sql.DB, table, at, where string, share float64) (time.Time, error) {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE `+where).Scan(&n); err != nil || n == 0 {
		return time.Time{}, err
	}
	var ms int64
	err := db.QueryRowContext(ctx, `SELECT `+at+` FROM `+table+` WHERE `+where+` ORDER BY `+at+` LIMIT 1 OFFSET ?`, int(float64(n-1)*share)).Scan(&ms)
	if err == sql.ErrNoRows {
		return time.Time{}, nil
	}
	return time.UnixMilli(ms), err
}
