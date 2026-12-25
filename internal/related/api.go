package related

import (
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// nearbyWindow is how close in time an item is still a clue, in seconds. The
// MCP tool looks wider (DefaultWindow): it goes over the whole request.
const nearbyWindow = 2.0

// Register adds GET /api/related; protect is the API auth middleware.
func Register(mux *http.ServeMux, db *sql.DB, protect func(http.Handler) http.Handler) {
	mux.Handle("GET /api/related", protect(handle(db)))
}

// apiItem adds the event type, by which the UI knows an event it can open.
type apiItem struct {
	*Item
	Type string `json:"type,omitempty"`
}

// handle answers with what an id ties (items) apart from what only happened
// at about the same time (nearby).
func handle(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		window := nearbyWindow
		in := Input{
			UUID:             strings.TrimSpace(q.Get("uuid")),
			TraceID:          strings.TrimSpace(q.Get("trace_id")),
			Project:          strings.TrimSpace(q.Get("project")),
			WindowSec:        &window,
			TiedProjectsOnly: true,
			AroundParts:      true,
		}
		if (in.UUID == "") == (in.TraceID == "") {
			writeError(w, "give exactly one of uuid and trace_id", http.StatusBadRequest)
			return
		}
		if v := q.Get("window_sec"); v != "" {
			sec, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(sec) || sec < 0 || sec > MaxWindow {
				writeError(w, "window_sec must be seconds from 0 to 300", http.StatusBadRequest)
				return
			}
			window = sec
		}
		if v := q.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > MaxLimit {
				writeError(w, "limit must be a whole number from 1 to 300", http.StatusBadRequest)
				return
			}
			in.Limit = n
		}
		res, err := Find(r.Context(), db, in)
		if errors.Is(err, ErrNotFound) {
			writeError(w, err.Error(), http.StatusNotFound)
			return
		}
		if err != nil {
			writeError(w, err.Error(), http.StatusInternalServerError)
			return
		}

		items, nearby := []apiItem{}, []apiItem{}
		for _, it := range res.Items {
			if it.MatchedBy == ByTime {
				nearby = append(nearby, apiItem{it, it.Type})
			} else {
				items = append(items, apiItem{it, it.Type})
			}
		}
		answer := map[string]any{
			"trace_ids":     res.TraceIDs,
			"anchor_time":   res.AnchorTime,
			"window":        nil,
			"items":         items,
			"nearby":        nearby,
			"counts":        res.Tied,
			"nearby_counts": res.Near,
			"likely_cause":  nil,
			"truncated":     res.Truncated,
			"omitted":       res.Omitted,
			"other_traces":  res.OtherTraces,
			"other_hosts":   res.OtherHosts,
		}
		if res.From != "" {
			answer["window"] = map[string]any{"from": res.From, "to": res.To}
		}
		if res.Cause != nil {
			answer["likely_cause"] = res.Cause.Brief()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}
}

func writeError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"message": msg, "code": code})
}
