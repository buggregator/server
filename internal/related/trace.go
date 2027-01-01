package related

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/modules/sentry"
)

// maxFeedRows bounds the feed events ReadTrace reads.
const maxFeedRows = 20_000

// Trace is where all items of a trace hang, without what is in them. Find with
// Input.Only reads those picked from it.
type Trace struct {
	sentry.TraceTree
	Types map[string]string // of the feed events, by id
}

// ReadTrace reads a trace; an unknown one is empty.
func ReadTrace(ctx context.Context, db *sql.DB, traceID string) (*Trace, error) {
	traceID = event.NormalizeFacetValue(event.FacetTrace, traceID)
	t := &Trace{Types: map[string]string{}}
	has, err := sentry.HasSignals(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("failed to look for the Sentry tables: %w", err)
	}
	if has {
		tree, err := sentry.ReadTraceTree(ctx, db, traceID)
		if err != nil {
			return nil, fmt.Errorf("failed to read trace %s: %w", traceID, err)
		}
		t.TraceTree = *tree
	}
	seen := make(map[string]bool, len(t.Rows))
	for _, r := range t.Rows {
		seen[r.ID] = true
	}
	cond, args := feedOfTrace(traceID, has)
	rows, err := db.QueryContext(ctx, `SELECT e.uuid, e.type, CAST(e.timestamp AS REAL) FROM events e WHERE e.uuid IN (`+cond+`) LIMIT ?`, append(args, maxFeedRows+1)...)
	if err != nil {
		return nil, fmt.Errorf("failed to read the events of trace %s: %w", traceID, err)
	}
	defer rows.Close()
	for rows.Next() {
		if len(t.Types) == maxFeedRows {
			t.Truncated = true
			break
		}
		var id, typ string
		var at float64
		if err := rows.Scan(&id, &typ, &at); err != nil {
			return nil, err
		}
		t.Types[id] = typ
		if !seen[id] { // else it is an exception, which knows its span
			t.Rows = append(t.Rows, sentry.TraceRow{ID: id, Start: time.UnixMicro(int64(at * 1e6))})
		}
	}
	return t, rows.Err()
}
