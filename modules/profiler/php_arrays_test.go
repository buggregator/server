package profiler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/profiler"
)

// PHP sends no tags and an empty profile as [], and tags without names as a
// list. The profile is stored and every view of it answers. An empty profile
// is stored with zero totals and no functions.
func TestIngest_PHPArrays(t *testing.T) {
	const main = `{"main()":{"ct":1,"wt":10,"cpu":1,"mu":1,"pmu":1}}`
	for _, tc := range []struct {
		name, profile, tags string
		wantTags            string
		wantWT, wantEdges   int
	}{
		{"no tags", main, `[]`, `{}`, 10, 1},
		{"tags without names", main, `["prod","api"]`, `{"0":"prod","1":"api"}`, 10, 1},
		{"named tags", main, `{"env":"prod"}`, `{"env":"prod"}`, 10, 1},
		{"empty profile", `[]`, `[]`, `{}`, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := storage.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			store := storage.NewSQLiteStore(db)
			mux := http.NewServeMux()
			reg := module.NewRegistry()
			mod := profiler.New()
			reg.Register(mod)
			if err := reg.Init(db, mux, store); err != nil {
				t.Fatal(err)
			}
			mod.RegisterProtectedRoutes(mux, func(h http.Handler) http.Handler { return h })

			body := `{"app_name":"x","hostname":"h","date":1,"tags":` + tc.tags + `,"profile":` + tc.profile + `}`
			inc, err := mod.HTTPHandler().Handle(httptest.NewRequest(http.MethodPost, "/api/profiler/store", strings.NewReader(body)))
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Tags  json.RawMessage  `json:"tags"`
				Peaks profiler.Metrics `json:"peaks"`
				Edges map[string]any   `json:"edges"`
			}
			if err := json.Unmarshal(inc.Payload, &got); err != nil {
				t.Fatal(err)
			}
			if string(got.Tags) != tc.wantTags || int(got.Peaks.WallTime) != tc.wantWT || got.Edges == nil || len(got.Edges) != tc.wantEdges {
				t.Errorf("stored %s", inc.Payload)
			}

			ev := event.NewEvent(inc)
			if err := store.Store(context.Background(), ev); err != nil {
				t.Fatal(err)
			}
			reg.NotifyEventStored(ev)
			var n int
			if err := db.QueryRow(`SELECT COUNT(*) FROM profiles WHERE uuid = ?`, ev.UUID).Scan(&n); err != nil || n != 1 {
				t.Errorf("profiles rows = %d, %v", n, err)
			}
			for _, view := range []string{"summary", "top", "call-graph", "flame-chart"} {
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/profiler/"+ev.UUID+"/"+view, nil))
				if rec.Code != http.StatusOK || !json.Valid(rec.Body.Bytes()) {
					t.Errorf("%s: %d %s", view, rec.Code, rec.Body)
				}
			}
		})
	}
}
