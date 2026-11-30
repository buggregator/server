package profiler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/module"
	serverhttp "github.com/buggregator/server/v2/internal/server/http"
	"github.com/buggregator/server/v2/internal/server/ws"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/profiler"
)

// A profile replaced by key leaves one event and one stored profile: the
// replaced one is removed with its edges.
func TestProfiler_ReplaceKeyDropsOldProfile(t *testing.T) {
	db, err := storage.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := storage.NewSQLiteStore(db)
	reg := module.NewRegistry()
	reg.Register(profiler.New())
	if err := reg.Init(db, http.NewServeMux(), store); err != nil {
		t.Fatal(err)
	}
	es := serverhttp.NewEventService(store, ws.NewHub(), reg, nil, db)

	body := `{"app_name":"app","hostname":"h","date":1711800000,"profile":{"main()":{"wt":100,"cpu":100,"mu":1,"pmu":1,"ct":1},"main()==>f()":{"wt":50,"cpu":50,"mu":1,"pmu":1,"ct":1}}}`
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req.Header.Set("X-Profiler-Dump", "1")
		req.Header.Set("Content-Type", "application/json")
		for _, h := range reg.Handlers() {
			if h.Match(req) {
				inc, err := h.Handle(req)
				if err != nil {
					t.Fatal(err)
				}
				inc.ReplaceKey = "bench"
				if err := es.HandleIncoming(context.Background(), inc); err != nil {
					t.Fatal(err)
				}
				break
			}
		}
	}
	var events, profiles, orphanEdges int
	db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&events)
	db.QueryRow(`SELECT COUNT(*) FROM profiles`).Scan(&profiles)
	db.QueryRow(`SELECT COUNT(*) FROM profile_edges WHERE profile_uuid NOT IN (SELECT uuid FROM profiles)`).Scan(&orphanEdges)
	if events != 1 || profiles != 1 || orphanEdges != 0 {
		t.Errorf("events %d, profiles %d, orphan edges %d; want 1, 1, 0", events, profiles, orphanEdges)
	}
}
