package http

import (
	"net/http"

	"github.com/buggregator/server/v2/internal/waitapi"
)

// eventRoute takes no query, but the web UI up to 1.51.0 adds ?project= to it
// unescaped: refused, no event of a project named "100%" would open.
const eventRoute = "GET /api/event/{uuid}"

// ReadableQuery answers 400 to a query that cannot be decoded. URL.Query drops
// such a parameter, so a list would show, and a change would touch, more than
// was asked for. It wraps the routes of the API, never ingestion: an SDK's
// event is taken whatever its query is.
func ReadableQuery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := waitapi.Query(r); err != nil && r.Pattern != eventRoute {
			writeError(w, err.Error(), http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}
