package sentry

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

// clearMu lets one clear run at a time: two would work on the same rows.
var clearMu sync.Mutex

// A table is emptied and the rows that stay are put back when they are at most
// clearKeepMax and, where rows are big (errors, transactions), their payloads
// at most clearKeepBytes; else rows are deleted in batches. It is one write
// transaction, so what is written again has a bound.
var clearKeepMax = 50000

const clearKeepBytes = 20 << 20

// clearFewRows is how many rows one transaction deletes one by one.
var clearFewRows = 2000

// clearSentry deletes the Sentry rows of one project (every project when
// project is empty), keeping errors whose event is pinned when keepPinned is
// set, and rows stored after until when it is given. Foreign keys are not
// enforced, so child rows are deleted explicitly.
//
// It is many short transactions, so new events are stored while it runs, and
// rows stored after it began stay. Each transaction leaves whole data behind:
// after a break in the middle a repeated clear does the rest.
func clearSentry(ctx context.Context, db *sql.DB, project string, keepPinned bool, until event.Until) error {
	clearMu.Lock()
	defer clearMu.Unlock()
	if project == "" && !keepPinned && until == 0 {
		return clearEverything(ctx, db)
	}
	c := &clearRun{ctx: ctx, db: db, project: project}
	errPinned, fbPinned := "", ""
	if keepPinned {
		errPinned = "event_id NOT IN (SELECT uuid FROM events WHERE is_pinned = 1)"
		// Feedback on a pinned error is kept with it.
		fbPinned = "(event_id = '' OR event_id NOT IN (SELECT uuid FROM events WHERE is_pinned = 1))"
	}
	began := float64(time.Now().UnixMicro()) / 1e6
	stored := func(column string) string {
		if until == 0 {
			return fmt.Sprintf("COALESCE(stored_at, 0) <= %d", int64(began*1e6))
		}
		return storedUntil(until, column)
	}
	errTime := errorUntil(until)
	if until == 0 {
		// An error is stored before its card: one without a card yet goes by
		// its rowid.
		var last int64
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(rowid), 0) FROM sentry_error_events`).Scan(&last); err != nil {
			return err
		}
		errTime = fmt.Sprintf("rowid <= %d AND COALESCE((SELECT CAST(timestamp AS REAL) FROM events WHERE uuid = event_id), 0) <= %f", last, began)
	}

	for _, step := range []func() error{
		func() error { return c.errors(c.where(errPinned, errTime)) },
		func() error { return c.traces(c.where(stored("start_ts"))) },
		func() error { return c.rows("sentry_logs", c.where(stored("received_at"))) },
		func() error { return c.rows("sentry_metrics", c.where(stored("received_at"))) },
		func() error { return c.rows("sentry_feedback", c.where(fbPinned, stored("received_at"))) },
		func() error { return c.cronRuns(c.where(), stored("COALESCE(finished_at, started_at)")) },
	} {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// clearEverything empties whole tables, which SQLite does at once.
func clearEverything(ctx context.Context, db *sql.DB) error {
	return inTx(ctx, db, func(tx *sql.Tx) error {
		for _, t := range []string{
			"sentry_breadcrumbs", "sentry_exceptions", "sentry_error_events",
			"sentry_spans", "sentry_queue_jobs", "sentry_transactions", "sentry_traces",
			"sentry_logs", "sentry_metrics", "sentry_feedback", "cron_checkins",
		} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+t); err != nil {
				return err
			}
		}
		// Monitors stay with their settings: a ping monitor's schedule was
		// set by hand. They lose the runs, so they lose the last status too.
		_, err := tx.ExecContext(ctx, `UPDATE cron_monitors SET last_status = '', last_checkin_at = NULL`)
		return err
	})
}

// clearRun is one clear. Its conditions name the rows to delete; one with a
// "?" takes the project.
type clearRun struct {
	ctx     context.Context
	db      *sql.DB
	project string
}

// where joins the project and conds; "1" when there is nothing to join.
func (c *clearRun) where(conds ...string) string {
	all := []string{"1"}
	if c.project != "" {
		all = append(all, "project_id = ?")
	}
	for _, cond := range conds {
		if cond != "" {
			all = append(all, cond)
		}
	}
	return strings.Join(all, " AND ")
}

// args repeats the project for every "?" of query.
func (c *clearRun) args(query string) []any {
	args := make([]any, strings.Count(query, "?"))
	for i := range args {
		args[i] = c.project
	}
	return args
}

// tx runs stmts in one transaction.
func (c *clearRun) tx(stmts ...string) error {
	return inTx(c.ctx, c.db, func(tx *sql.Tx) error {
		for _, st := range stmts {
			if _, err := tx.ExecContext(c.ctx, st, c.args(st)...); err != nil {
				return err
			}
		}
		return nil
	})
}

// alone runs stmts in one transaction, as the only batch: with a pause after
// it, so that the next table does not take the lock at once.
func (c *clearRun) alone(stmts ...string) error {
	done := false
	return storage.InBatches(c.ctx, func(int) (bool, error) {
		if done {
			return false, nil
		}
		done = true
		return true, c.tx(stmts...)
	})
}

// refills reports whether to empty tables and put back the rows that stay:
// when those are few, and more than a few go. It reads without the write
// lock, and leaves the pages in the cache for the clear.
func (c *clearRun) refills(cond string, tables ...string) (bool, error) {
	manyGo := false
	for _, table := range tables {
		few, err := c.atMost(clearFewRows, table, cond)
		if err != nil {
			return false, err
		}
		manyGo = manyGo || !few
	}
	if !manyGo {
		return false, nil
	}
	keep := "(" + cond + ") IS NOT TRUE"
	for _, table := range tables {
		if few, err := c.atMost(clearKeepMax, table, keep); err != nil || !few {
			return false, err
		}
		if table != "sentry_error_events" && table != "sentry_transactions" {
			continue
		}
		query := `SELECT COALESCE(SUM(octet_length(payload)), 0) FROM ` + table + ` WHERE ` + keep
		var bytes int64
		if err := c.db.QueryRowContext(c.ctx, query, c.args(query)...).Scan(&bytes); err != nil || bytes > clearKeepBytes {
			return false, err
		}
	}
	return true, nil
}

// atMost reports whether at most n rows of table match cond.
func (c *clearRun) atMost(n int, table, cond string) (bool, error) {
	query := fmt.Sprintf(`SELECT COUNT(*) FROM (SELECT 1 FROM %s WHERE %s LIMIT %d)`, table, cond, max(n, 0)+1)
	var found int
	err := c.db.QueryRowContext(c.ctx, query, c.args(query)...).Scan(&found)
	return found <= n, err
}

// refill empties table and puts back the rows that match keep: SQLite empties
// a table at once, while a DELETE with a condition goes through every index
// row by row. The rows keep their order.
func refill(table, keep string) []string {
	return []string{
		`CREATE TEMP TABLE sentry_clear_keep AS SELECT * FROM main.` + table + ` WHERE ` + keep + ` ORDER BY rowid`,
		`DELETE FROM main.` + table,
		`INSERT INTO main.` + table + ` SELECT * FROM temp.sentry_clear_keep`,
		`DROP TABLE temp.sentry_clear_keep`,
	}
}

// rows clears a table nothing depends on.
func (c *clearRun) rows(table, cond string) error {
	ok, err := c.refills(cond, table)
	if err != nil {
		return err
	}
	if ok {
		return c.alone(refill(table, "("+cond+") IS NOT TRUE")...)
	}
	return c.sweep(table, cond, func(window string) []string {
		return []string{`DELETE FROM ` + table + ` WHERE ` + window + ` AND ` + cond}
	})
}

// errors clears errors with their exceptions and breadcrumbs.
func (c *clearRun) errors(cond string) error {
	ok, err := c.refills(cond, "sentry_error_events")
	if err != nil {
		return err
	}
	if ok {
		// Rows of no error at all stay, as in the batches.
		gone := `error_event_id NOT IN (SELECT id FROM sentry_error_events WHERE ` + cond + `)`
		return c.alone(append(append(refill("sentry_breadcrumbs", gone), refill("sentry_exceptions", gone)...),
			refill("sentry_error_events", "("+cond+") IS NOT TRUE")...)...)
	}
	return c.sweep("sentry_error_events", cond, func(window string) []string {
		ids := `(SELECT id FROM sentry_error_events WHERE ` + window + ` AND ` + cond + `)`
		return []string{
			`DELETE FROM sentry_breadcrumbs WHERE error_event_id IN ` + ids,
			`DELETE FROM sentry_exceptions WHERE error_event_id IN ` + ids,
			`DELETE FROM sentry_error_events WHERE ` + window + ` AND ` + cond,
		}
	})
}

const (
	createClearTraces = `CREATE TEMP TABLE IF NOT EXISTS sentry_clear_traces (trace_id TEXT PRIMARY KEY)`
	emptyClearTraces  = `DELETE FROM sentry_clear_traces`
	deleteOrphanJobs  = `DELETE FROM sentry_queue_jobs WHERE transaction_id NOT IN (SELECT id FROM sentry_transactions)`
)

// traces clears spans and transactions with their queue jobs. Traces are
// shared by trace_id across projects: those that lost rows are recounted, or
// dropped when nothing of them is left.
func (c *clearRun) traces(cond string) error {
	ok, err := c.refills(cond, "sentry_spans", "sentry_transactions")
	if err != nil {
		return err
	}
	keep := "(" + cond + ") IS NOT TRUE"
	if ok {
		stmts := []string{
			createClearTraces, emptyClearTraces,
			`INSERT OR IGNORE INTO sentry_clear_traces SELECT trace_id FROM sentry_spans WHERE ` + cond,
			`INSERT OR IGNORE INTO sentry_clear_traces SELECT trace_id FROM sentry_transactions WHERE ` + cond,
		}
		stmts = append(stmts, refill("sentry_spans", keep)...)
		stmts = append(stmts, refill("sentry_transactions", keep)...)
		stmts = append(stmts, refill("sentry_queue_jobs", `transaction_id IN (SELECT id FROM sentry_transactions)`)...)
		stmts = append(stmts, refill("sentry_traces", `trace_id NOT IN (SELECT trace_id FROM sentry_clear_traces)
			OR EXISTS (SELECT 1 FROM sentry_spans s WHERE s.trace_id = sentry_traces.trace_id)
			OR EXISTS (SELECT 1 FROM sentry_transactions t WHERE t.trace_id = sentry_traces.trace_id)`)...)
		return c.alone(append(stmts, tidyTracesStmts...)...)
	}
	sweep := func(table string, before ...string) error {
		return c.sweep(table, cond, func(window string) []string {
			which := ` FROM ` + table + ` WHERE ` + window + ` AND ` + cond
			stmts := []string{createClearTraces, emptyClearTraces, `INSERT OR IGNORE INTO sentry_clear_traces SELECT trace_id` + which}
			for _, st := range before {
				stmts = append(stmts, st+` (SELECT id`+which+`)`)
			}
			return append(append(stmts, `DELETE`+which), tidyTracesStmts...)
		})
	}
	if err := sweep("sentry_spans"); err != nil {
		return err
	}
	if err := sweep("sentry_transactions", `DELETE FROM sentry_queue_jobs WHERE transaction_id IN`); err != nil {
		return err
	}
	return c.alone(deleteOrphanJobs)
}

// cronRuns clears the runs of the monitors that match monitors.
func (c *clearRun) cronRuns(monitors, stored string) error {
	return c.tx(
		`DELETE FROM cron_checkins WHERE monitor_id IN (SELECT id FROM cron_monitors WHERE `+monitors+`) AND `+stored,
		// A monitor shows its newest run left; with none left, no status.
		`UPDATE cron_monitors SET
			last_status = COALESCE((SELECT status FROM cron_checkins c WHERE c.monitor_id = cron_monitors.id ORDER BY started_at DESC, id DESC LIMIT 1), ''),
			last_checkin_at = CASE WHEN EXISTS (SELECT 1 FROM cron_checkins c WHERE c.monitor_id = cron_monitors.id) THEN last_checkin_at END
			WHERE `+monitors,
	)
}

// sweep goes through the rows table has now in rowid order, a window at a
// time, and runs the statements of each window in one transaction. A window
// is so many rows read, not deleted: its time has a bound whatever matches.
// When few rows match cond, one transaction takes them all.
func (c *clearRun) sweep(table, cond string, stmts func(window string) []string) error {
	if few, err := c.atMost(clearFewRows, table, cond); err != nil {
		return err
	} else if few {
		return c.alone(stmts("1")...)
	}
	var at, last int64
	if err := c.db.QueryRowContext(c.ctx, `SELECT COALESCE(MIN(rowid), 0) - 1, COALESCE(MAX(rowid), 0) FROM `+table).Scan(&at, &last); err != nil {
		return err
	}
	return storage.InBatches(c.ctx, func(size int) (bool, error) {
		var end sql.NullInt64
		if err := c.db.QueryRowContext(c.ctx,
			`SELECT MAX(rowid) FROM (SELECT rowid FROM `+table+` WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?)`,
			at, last, size).Scan(&end); err != nil || !end.Valid {
			return false, err
		}
		if err := c.tx(stmts(fmt.Sprintf("rowid > %d AND rowid <= %d", at, end.Int64))...); err != nil {
			return false, err
		}
		at = end.Int64
		return at < last, nil
	})
}
