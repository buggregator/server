package http

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buggregator/server/v2/internal/storage"
)

// healthTimeout is how long /healthz waits for the database.
const healthTimeout = 2 * time.Second

// HealthHandler answers GET /healthz for Docker, Kubernetes and monitors, no
// login needed: 200 when events can be stored, 503 when they cannot. A
// database busy with a long write is healthy: it is not a reason to restart
// the server. A request an application sends to its event endpoint
// (http-dump@host/healthz) is not a check and goes to ingestion.
func HealthHandler(db *sql.DB, ingestion http.Handler) http.Handler {
	var (
		probe sync.Mutex   // one check at a time, a slow one is not repeated
		last  atomic.Value // its string result, for requests that come meanwhile
	)
	last.Store("")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if detectEventType(r) != nil {
			ingestion.ServeHTTP(w, r)
			return
		}
		if probe.TryLock() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer probe.Unlock()
				ctx, cancel := context.WithTimeout(context.Background(), healthTimeout)
				defer cancel()
				problem := ""
				if err := storage.CheckWritable(ctx, db); err != nil && ctx.Err() == nil {
					problem = err.Error()
				}
				last.Store(problem)
			}()
			select {
			case <-done:
			case <-time.After(healthTimeout):
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if problem := last.Load().(string); problem != "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "error", "error": problem})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
}
