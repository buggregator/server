package sentry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/eventmatch"
	httpserver "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/internal/waitapi"
)

// waitPause is how often an open wait checks the change counter.
const waitPause = 50 * time.Millisecond

// waitLooks calls look now and after each change of the store, until it is
// done or ctx ends. It reads the change counter, one row, instead of being
// told: every write that can bring a trace or a line raises it, wherever it is.
func waitLooks(ctx context.Context, db *sql.DB, look func() (done bool, err error)) error {
	seen := int64(-1)
	for {
		started := time.Now()
		// Before the look: a change during it brings another one.
		now, err := storage.Now(ctx, db)
		if err != nil {
			return err
		}
		if now.Events.Seq != seen {
			seen = now.Events.Seq
			if done, err := look(); done || err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		// A slow look (no since on a large store) must not keep a core busy.
		case <-time.After(max(waitPause, 2*time.Since(started))):
		}
	}
}

// checkWait is what both waits refuse in a query beyond the checks of the
// lists: read as absent, as the lists do, it would widen the wait.
func checkWait(q url.Values, repeated []string, allowed ...string) error {
	allowed = append(allowed, "project", "window", "from", "to", "source", "service", "since", "count", "timeout")
	if err := waitapi.CheckParams(q, allowed...); err != nil {
		return err
	}
	if err := waitapi.CheckOnce(q, repeated...); err != nil {
		return err
	}
	for _, name := range []string{"from", "to"} {
		if q.Has(name) && parseWhen(q.Get(name)).IsZero() {
			return fmt.Errorf("%s: unix seconds or an ISO 8601 time", name)
		}
	}
	if !q.Has("window") {
		return nil
	}
	if q.Has("from") || q.Has("to") {
		return errors.New("window: leave it out with from or to")
	}
	if w := strings.TrimSpace(q.Get("window")); w != "all" {
		if d, err := httpserver.ParseWindow(w); err != nil || d <= 0 {
			return errors.New("window: a period like 15m, 1h or 7d, or all")
		}
	}
	return nil
}

// waitParams reads the parameters every wait takes; code is the status of err.
func waitParams(r *http.Request, db *sql.DB) (p waitapi.Params, code int, err error) {
	now, err := storage.Now(r.Context(), db)
	if err != nil {
		return p, http.StatusInternalServerError, err
	}
	q, err := waitapi.Query(r)
	if err != nil {
		return p, http.StatusBadRequest, err
	}
	p, err = waitapi.ParseParams(q, now)
	return p, http.StatusBadRequest, err
}

// handleTracesWait is GET /api/traces/wait: the long poll of GET /api/traces.
// It answers the newest count traces by their last change, the oldest first.
func handleTracesWait(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		err := checkWait(q, nil, "environment", "release", "name", "min_duration", "has_errors")
		var p waitapi.Params
		code := http.StatusBadRequest
		if err == nil {
			p, code, err = waitParams(r, db)
		}
		if err != nil {
			waitapi.Error(w, err.Error(), code)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), p.Timeout)
		defer cancel()
		list := r.WithContext(ctx)

		var rows []map[string]any
		bad := false
		err = waitLooks(ctx, db, func() (bool, error) {
			res, code, err := listTraces(db, list, p.Count)
			if err != nil {
				bad = code == http.StatusBadRequest
				return false, err
			}
			rows = res["data"].([]map[string]any)
			return len(rows) == p.Count, nil
		})
		if bad {
			waitapi.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		slices.Reverse(rows)
		waitapi.Answer(ctx, w, r, p, "traces", rows, err)
	}
}

// handleLogsWait is GET /api/logs/wait: the long poll of GET /api/logs. It
// answers the newest count lines by their time, the oldest first; with
// ?order=oldest the first count lines added after since.
func handleLogsWait(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		err := checkWait(q, []string{"project"}, "level", "channel", "trace_id", "span_id", "search", "match", "order")
		var p waitapi.Params
		code := http.StatusBadRequest
		if err == nil {
			p, code, err = waitParams(r, db)
		}
		var f logFilter
		if err == nil {
			f, err = parseLogFilter(r)
		}
		if err == nil {
			f.match, err = eventmatch.ParseText(q)
			if q.Has("search") {
				f.match = nil // the filter has it
			}
		}
		switch {
		case err != nil:
		case q.Has("source") && len(f.sources) == 0:
			err = errors.New("source: no value in it")
		case q.Has("level") && len(f.levels) == 0:
			err = errors.New("level: no value in it")
		}
		if err != nil {
			waitapi.Error(w, err.Error(), code)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), p.Timeout)
		defer cancel()

		if p.Oldest {
			found := waitapi.Collector[map[string]any]{Count: p.Count}
			var at event.Cursor
			if p.Since != nil {
				at = *p.Since // until a look has read something
			}
			end := false
			f.since = p.Since
			err = waitLooks(ctx, db, func() (bool, error) {
				f.from, f.to = timeWindow(r) // the window slides
				var err error
				at, end, err = walkLogs(ctx, db, f, time.Time{}, func(id string, line map[string]any) bool {
					return found.Visit(id, line, line != nil)
				})
				if found.Full() {
					return true, nil // also when the time ran out looking for more
				}
				if err == nil {
					since := at
					f.since = &since
				}
				return false, err
			})
			waitapi.AnswerPage(ctx, w, r, p, "log lines", found.Items, at, !end, err)
			return
		}

		var lines []map[string]any
		f.since = p.Since
		err = waitLooks(ctx, db, func() (bool, error) {
			f.from, f.to = timeWindow(r)
			var err error
			if f.now, err = storage.Now(ctx, db); err != nil {
				return false, err
			}
			found, err := newestLogs(ctx, db, f, p.Count, 0)
			if err != nil {
				return false, err
			}
			lines = found
			return len(lines) == p.Count, nil
		})
		slices.Reverse(lines)
		waitapi.Answer(ctx, w, r, p, "log lines", lines, err)
	}
}
