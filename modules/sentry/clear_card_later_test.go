package sentry

import (
	"context"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
)

// The server stores an error's rows first and its card after them: an error
// that comes in while a clear without until runs has no card yet, and stays.
func TestClearSentry_KeepsErrorWithoutCardYet(t *testing.T) {
	for way := range clearWays {
		t.Run(way, func(t *testing.T) {
			setClearWay(t, way)
			db, _ := clearTestDB(t)
			seedProject(t, db, "shop", "old", "trace-old")
			if _, err := db.Exec(`CREATE TRIGGER arrives AFTER DELETE ON sentry_breadcrumbs BEGIN
				INSERT INTO sentry_error_events (id, event_id, project_id, fingerprint, payload) VALUES ('live', 'live', 'shop', 'f', '{}');
			END`); err != nil {
				t.Fatal(err)
			}
			if err := clearSentry(context.Background(), db, "shop", true, event.Until(0)); err != nil {
				t.Fatal(err)
			}
			if countRows(t, db, "sentry_error_events", "") != 1 || countRows(t, db, "sentry_error_events", "WHERE event_id = 'live'") != 1 {
				t.Error("want only the error stored after the clear began")
			}
		})
	}
}
