package sentry

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/storage"
)

// clearInOneGo is clearSentry as it was before it went in batches: one
// transaction, one DELETE with a condition per table.
func clearInOneGo(db *sql.DB, project string, keepPinned bool, until event.Until) error {
	c := &clearRun{ctx: context.Background(), db: db, project: project}
	errPinned, fbPinned := "", ""
	if keepPinned {
		errPinned = "event_id NOT IN (SELECT uuid FROM events WHERE is_pinned = 1)"
		fbPinned = "(event_id = '' OR " + errPinned + ")"
	}
	errWhere := c.where(errPinned, errorUntil(until))
	spanWhere := c.where(storedUntil(until, "start_ts"))
	rowWhere := c.where(storedUntil(until, "received_at"))
	runs := "1"
	if until > 0 {
		runs = storedUntil(until, "COALESCE(finished_at, started_at)")
	}
	stmts := []string{
		createClearTraces, emptyClearTraces,
		`INSERT OR IGNORE INTO sentry_clear_traces SELECT trace_id FROM sentry_spans WHERE ` + spanWhere,
		`INSERT OR IGNORE INTO sentry_clear_traces SELECT trace_id FROM sentry_transactions WHERE ` + spanWhere,
		`DELETE FROM sentry_breadcrumbs WHERE error_event_id IN (SELECT id FROM sentry_error_events WHERE ` + errWhere + `)`,
		`DELETE FROM sentry_exceptions WHERE error_event_id IN (SELECT id FROM sentry_error_events WHERE ` + errWhere + `)`,
		`DELETE FROM sentry_error_events WHERE ` + errWhere,
		`DELETE FROM sentry_spans WHERE ` + spanWhere,
		`DELETE FROM sentry_transactions WHERE ` + spanWhere,
		deleteOrphanJobs,
		`DELETE FROM sentry_logs WHERE ` + rowWhere,
		`DELETE FROM sentry_metrics WHERE ` + rowWhere,
		`DELETE FROM sentry_feedback WHERE ` + c.where(fbPinned, storedUntil(until, "received_at")),
	}
	if err := c.tx(append(stmts, tidyTracesStmts...)...); err != nil {
		return err
	}
	return c.cronRuns(c.where(), runs)
}

// seedClear stores rows of two projects around the moment it returns: pinned
// and loose errors, own and shared traces, cron runs, rows without stored_at,
// a trace without rows, a job and a breadcrumb that lost their parent.
func seedClear(t *testing.T, db *sql.DB) event.Until {
	t.Helper()
	var until int64
	for i := range 12 {
		if i == 6 {
			time.Sleep(2 * time.Millisecond)
			until = time.Now().UnixMicro()
			time.Sleep(2 * time.Millisecond)
		}
		project := []string{"shop", "billing"}[i%2]
		id := fmt.Sprintf("e%d", i)
		seedProject(t, db, project, id, []string{"trace-" + id, "trace-shared"}[i/2%2])
		at := event.Until(time.Now().UnixMicro())
		if _, err := db.Exec(`INSERT INTO events (uuid, type, payload, timestamp, project, is_pinned) VALUES (?, 'sentry', '{}', ?, ?, ?)`,
			id, at.String(), project, i%3 == 0); err != nil {
			t.Fatal(err)
		}
		if _, err := recordCheckIn(db, cronCheckIn{Project: project, Slug: fmt.Sprint("m", i%5), CheckInID: id, Status: cronOK, Source: cronSourceSentry}, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO sentry_queue_jobs (transaction_id, trace_id, project_id) SELECT id, trace_id, project_id FROM sentry_transactions WHERE event_id = ?`, "txn-"+id); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		`UPDATE sentry_logs SET stored_at = NULL, received_at = '2020-01-01 00:00:00' WHERE body IN ('e1', 'e8')`,
		`UPDATE sentry_spans SET stored_at = NULL WHERE span_id IN ('a-e2', 'a-e9')`,
		`INSERT INTO sentry_traces (trace_id, span_count) VALUES ('trace-empty', 7)`,
		`INSERT INTO sentry_queue_jobs (transaction_id, trace_id) VALUES ('gone', 'x')`,
		`INSERT INTO sentry_breadcrumbs (id, error_event_id) VALUES ('stray', 'gone')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return event.Until(until)
}

// dump is every row of every table a clear touches, in the order of rowid.
func dump(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out strings.Builder
	for _, table := range append(slices.Clone(sentryTables), "sentry_traces", "sentry_queue_jobs", "cron_checkins", "cron_monitors") {
		rows, err := db.Query(`SELECT * FROM ` + table + ` ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			for i := range vals {
				vals[i] = new(any)
			}
			if err := rows.Scan(vals...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprint(&out, table)
			for i, v := range vals {
				fmt.Fprintf(&out, " %s=%#v", cols[i], *v.(*any))
			}
			out.WriteByte('\n')
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return out.String()
}

// clearWays are the ways a table is cleared: emptied with the kept rows put
// back, by one DELETE, in batches.
var clearWays = map[string]struct{ keepMax, fewRows int }{
	"refill": {1000, -1}, "one delete": {-10, 1000}, "batches": {-10, -1},
}

func setClearWay(t *testing.T, name string) {
	way := clearWays[name]
	keep, few, pause := clearKeepMax, clearFewRows, storage.BatchPause
	clearKeepMax, clearFewRows, storage.BatchPause = way.keepMax, way.fewRows, 0
	t.Cleanup(func() { clearKeepMax, clearFewRows, storage.BatchPause = keep, few, pause })
}

// Every way of a clear leaves exactly what one DELETE per table left.
func TestClearSentry_SameRowsAsOneDelete(t *testing.T) {
	seeded, _ := clearTestDB(t)
	until := seedClear(t, seeded)
	copyDB := func() *sql.DB {
		file := t.TempDir() + "/copy.db"
		if _, err := seeded.Exec(`VACUUM INTO ?`, file); err != nil {
			t.Fatal(err)
		}
		db, err := storage.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	all := dump(t, seeded)
	for _, project := range []string{"", "shop"} {
		for _, pinned := range []bool{false, true} {
			for _, bound := range []event.Until{0, until, event.Until(time.Now().Add(time.Hour).UnixMicro())} {
				if project == "" && !pinned && bound == 0 {
					continue // the whole tables, see NoParamsWipesAll
				}
				want := copyDB()
				if err := clearInOneGo(want, project, pinned, bound); err != nil {
					t.Fatal(err)
				}
				left := dump(t, want)
				if left == all {
					t.Fatal("the clear took nothing: the test checks nothing")
				}
				for way := range clearWays {
					t.Run(fmt.Sprintf("%s project=%q pinned=%v until=%d", way, project, pinned, bound), func(t *testing.T) {
						setClearWay(t, way)
						got := copyDB()
						if err := clearSentry(context.Background(), got, project, pinned, bound); err != nil {
							t.Fatal(err)
						}
						if d := dump(t, got); d != left {
							t.Errorf("left:\n%s\nwant:\n%s", d, left)
						}
					})
				}
			}
		}
	}
}

// A row stored while a clear without until runs stays, even when it gets the
// rowid of a row something else deleted meanwhile.
func TestClearSentry_KeepsRowsStoredMeanwhile(t *testing.T) {
	for way := range clearWays {
		t.Run(way, func(t *testing.T) {
			setClearWay(t, way)
			db, _ := clearTestDB(t)
			seedProject(t, db, "shop", "old", "trace-old")
			later := time.Now().Add(time.Minute).UnixMicro()
			if _, err := db.Exec(`INSERT INTO sentry_logs (id, level, body, project_id, stored_at) VALUES ('new', 'info', 'x', 'shop', ?)`, later); err != nil {
				t.Fatal(err)
			}
			if err := clearSentry(context.Background(), db, "shop", true, 0); err != nil {
				t.Fatal(err)
			}
			if countRows(t, db, "sentry_logs", "") != 1 || countRows(t, db, "sentry_logs", "WHERE id = 'new'") != 1 {
				t.Error("want only the row stored after the clear began")
			}
		})
	}
}

// A clear that breaks off between two batches leaves no row without its
// parent and no trace with a wrong count; the next clear does the rest.
func TestClearSentry_BreakAndRepeat(t *testing.T) {
	setClearWay(t, "batches")
	db, _ := clearTestDB(t)
	for i := range 150 { // more than one batch of errors and transactions
		seedProject(t, db, "shop", fmt.Sprint("e", i), fmt.Sprint("t", i%7))
	}
	for _, table := range []string{"sentry_error_events", "sentry_spans", "sentry_transactions"} {
		// The second batch of the table fails.
		if _, err := db.Exec(`CREATE TRIGGER stop_here BEFORE DELETE ON ` + table + ` WHEN old.rowid > 60 BEGIN SELECT RAISE(ABORT, 'stop'); END`); err != nil {
			t.Fatal(err)
		}
		before := countRows(t, db, table, "")
		if err := clearSentry(context.Background(), db, "shop", true, 0); err == nil {
			t.Fatalf("%s: the clear did not stop", table)
		}
		if n := countRows(t, db, table, ""); n == 0 || n >= before {
			t.Errorf("%s: %d of %d rows left, want a part", table, n, before)
		}
		for _, bad := range []string{
			`sentry_exceptions WHERE error_event_id NOT IN (SELECT id FROM sentry_error_events)`,
			`sentry_breadcrumbs WHERE error_event_id NOT IN (SELECT id FROM sentry_error_events)`,
			`sentry_transactions WHERE trace_id NOT IN (SELECT trace_id FROM sentry_traces)`,
			`sentry_traces t WHERE span_count <> (SELECT COUNT(*) FROM sentry_spans s WHERE s.trace_id = t.trace_id)`,
		} {
			if n := countRows(t, db, bad, ""); n != 0 {
				t.Errorf("stopped in %s: %d broken rows: %s", table, n, bad)
			}
		}
		if _, err := db.Exec(`DROP TRIGGER stop_here`); err != nil {
			t.Fatal(err)
		}
	}
	if err := clearSentry(context.Background(), db, "shop", true, 0); err != nil {
		t.Fatal(err)
	}
	for _, table := range append(slices.Clone(sentryTables), "sentry_traces") {
		if n := countRows(t, db, table, ""); n != 0 {
			t.Errorf("%s: %d rows left", table, n)
		}
	}
}

// Emptying a table and writing the kept rows again is one transaction: only
// for a clear that takes many rows and leaves little.
func TestClearSentry_RefillsOnlyWhenLittleStays(t *testing.T) {
	db, _ := clearTestDB(t)
	add := func(project string, n, size int) {
		if _, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
			INSERT INTO sentry_transactions (id, event_id, trace_id, transaction_name, project_id, payload)
			SELECT ?1 || ?2 || i, ?1 || ?2 || i, 't', 'n', ?2, CAST(zeroblob(?3) AS TEXT) FROM n`, n, project, size); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string, want bool) {
		t.Helper()
		c := &clearRun{ctx: t.Context(), db: db, project: "shop"}
		if got, err := c.refills(c.where(), "sentry_spans", "sentry_transactions"); err != nil || got != want {
			t.Errorf("%s: refills %v (%v), want %v", what, got, err, want)
		}
	}
	add("shop", 5, 10)
	add("big", 100, 10)
	check("few go", false)
	add("shop", clearFewRows+1, 10)
	check("many go, little stays", true)
	add("big", 3, clearKeepBytes/2)
	check("many go, big rows stay", false)
}
