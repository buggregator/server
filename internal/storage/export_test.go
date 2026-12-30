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

// SetFindFew lets tests choose the plan of FindAll by types and projects.
func SetFindFew(n int) (restore func()) {
	old := findFew
	findFew = n
	return func() { findFew = old }
}

// FindAllQuery is the query FindAll runs.
func FindAllQuery(opts event.FindOptions) (string, []any) {
	return findAllQuery(opts, sinceQuery{}, sinceQuery{}, asPlanned)
}

// PlacesQuery is the query Scan runs for a window after the pinned events.
func PlacesQuery(opts event.FindOptions) (string, []any) {
	return placesQuery(opts, sinceQuery{}, sinceQuery{}, asPlanned, &scanPlace{ts: 1700000050, rowid: 7})
}

// SetScanWindow lets tests end the windows of Scan anywhere.
func SetScanWindow(n int) (restore func()) {
	old := scanWindow
	scanWindow = n
	return func() { scanWindow = old }
}
