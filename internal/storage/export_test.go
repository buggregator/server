package storage

import (
	"time"

	"github.com/buggregator/server/v2/internal/event"
)

// SetFacetBackfillPause lets tests run the backfill without pauses.
func SetFacetBackfillPause(d time.Duration) (restore func()) {
	old := facetBackfillPause
	facetBackfillPause = d
	return func() { facetBackfillPause = old }
}

// FindAllQuery is the query FindAll runs.
func FindAllQuery(opts event.FindOptions) (string, []any) {
	return findAllQuery(opts, sinceQuery{}, sinceQuery{})
}
