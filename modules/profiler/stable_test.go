package profiler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/module"
	"github.com/buggregator/server/v2/internal/storage"
	"github.com/buggregator/server/v2/modules/profiler"
)

// main() keeps 1000 bytes; load() takes 9000 and free() gives 8500 back.
const churnProfile = `"profile":{
	"main()":{"wt":1000,"cpu":1000,"mu":1000,"pmu":9500,"ct":1},
	"main()==>load":{"wt":300,"cpu":300,"mu":9000,"pmu":9000,"ct":4},
	"main()==>free":{"wt":100,"cpu":100,"mu":-8500,"pmu":0,"ct":4},
	"main()==>b":{"wt":100,"cpu":100,"mu":100,"pmu":100,"ct":10},
	"main()==>a":{"wt":100,"cpu":100,"mu":100,"pmu":100,"ct":20},
	"a==>c":{"wt":50,"cpu":50,"mu":50,"pmu":50,"ct":30},
	"b==>c":{"wt":50,"cpu":50,"mu":50,"pmu":50,"ct":31}}`

// profileAPI stores the profile and returns a reader of its views.
func profileAPI(t *testing.T, fields string) (payload json.RawMessage, get func(view string, into any)) {
	t.Helper()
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

	body := `{"app_name":"x","hostname":"h","date":1,` + fields + `}`
	inc, err := mod.HTTPHandler().Handle(httptest.NewRequest(http.MethodPost, "/api/profiler/store", strings.NewReader(body)))
	if err != nil {
		t.Fatal(err)
	}
	ev := event.NewEvent(inc)
	if err := store.Store(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	reg.NotifyEventStored(ev)
	return inc.Payload, func(view string, into any) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/profiler/"+ev.UUID+"/"+view, nil))
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatalf("%s: %v (%s)", view, err, rec.Body)
		}
	}
}

// The same profile sent again draws the same call graph and flame chart,
// blocks in the same order.
func TestProfile_SameDataSameOrder(t *testing.T) {
	type flame struct {
		Name     string  `json:"name"`
		Start    float64 `json:"start"`
		Children []flame `json:"children"`
	}
	var firstNodes []string
	var firstFlame []flame
	for i := 0; i < 20; i++ {
		_, get := profileAPI(t, churnProfile)
		var graph struct {
			Nodes []struct {
				Data struct {
					Name string `json:"name"`
				} `json:"data"`
			} `json:"nodes"`
		}
		get("call-graph?metric=wt", &graph)
		var nodes []string
		for _, n := range graph.Nodes {
			nodes = append(nodes, n.Data.Name)
		}
		var tree []flame
		get("flame-chart?metric=wt", &tree)
		if i == 0 {
			firstNodes, firstFlame = nodes, tree
			want := []string{"main() (1x)", "a (20x)", "b (10x)", "free (4x)", "load (4x)", "c (30x)"}
			if !reflect.DeepEqual(nodes, want) {
				t.Fatalf("nodes = %v, want %v", nodes, want)
			}
			continue
		}
		if !reflect.DeepEqual(nodes, firstNodes) {
			t.Fatalf("run %d: nodes = %v, first %v", i, nodes, firstNodes)
		}
		if !reflect.DeepEqual(tree, firstFlame) {
			t.Fatalf("run %d: flame = %v, first %v", i, tree, firstFlame)
		}
	}
}

// Memory shares are of all that was allocated, not of what main() kept.
func TestProfile_MemorySharesWithin100(t *testing.T) {
	_, get := profileAPI(t, churnProfile)
	var top struct {
		Totals    profiler.Metrics `json:"overall_totals"`
		Functions []map[string]any `json:"functions"`
	}
	get("top?metric=mu", &top)
	if top.Totals.Memory != 1000 {
		t.Errorf("total mu = %d, want main()'s 1000", top.Totals.Memory)
	}
	for _, f := range top.Functions {
		for _, k := range []string{"p_mu", "p_excl_mu", "p_pmu", "p_excl_pmu"} {
			if p := f[k].(float64); p < 0 || p > 100 {
				t.Errorf("%s %s = %v", f["function"], k, p)
			}
		}
		// Allocated: main() 300, load 9000, a 50, b 50, c 100 → 9500.
		if f["function"] == "load" && f["p_mu"] != 94.74 {
			t.Errorf("load p_mu = %v, want 94.74", f["p_mu"])
		}
	}
	var graph struct {
		Nodes []struct {
			Data struct {
				Name    string `json:"name"`
				Metrics struct {
					Percents float64 `json:"percents"`
				} `json:"metrics"`
			} `json:"data"`
		} `json:"nodes"`
	}
	get("call-graph?metric=mu", &graph)
	for _, n := range graph.Nodes {
		if n.Data.Metrics.Percents > 100 {
			t.Errorf("call graph: %s = %v%%", n.Data.Name, n.Data.Metrics.Percents)
		}
	}
}

// Calls (the card, Top functions) is every call of the profile; a sampled
// profile keeps its number of samples.
func TestProfile_CallsTotal(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		want         int64
	}{
		{"calls", churnProfile, 100},
		{"sampled", `"sampled":true,"profile":{"main()":{"wt":10,"ct":9},"main()==>a":{"wt":10,"ct":9},"a==>b":{"wt":5,"ct":4}}`, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, get := profileAPI(t, tc.fields)
			var card struct {
				Peaks profiler.Metrics `json:"peaks"`
			}
			if err := json.Unmarshal(payload, &card); err != nil {
				t.Fatal(err)
			}
			var top struct {
				Totals profiler.Metrics `json:"overall_totals"`
			}
			get("top", &top)
			if card.Peaks.Calls != tc.want || top.Totals.Calls != tc.want {
				t.Errorf("card %d, top %d, want %d", card.Peaks.Calls, top.Totals.Calls, tc.want)
			}
		})
	}
}

// Counts of these senders already include the callees: main() has them all.
// Trap's client sends an Excimer profile as plain XHProf JSON, without
// `sampled`; a pprof profile names its counts in count_type.
func TestProfile_InclusiveCountsTotal(t *testing.T) {
	for name, fields := range map[string]string{
		"trap client, Excimer": `"profile":{"main()":{"ct":100,"wt":1000,"cpu":0,"mu":0,"pmu":0},"main()==>a":{"ct":100,"wt":1000,"cpu":0,"mu":0,"pmu":0},"a==>b":{"ct":100,"wt":1000,"cpu":0,"mu":0,"pmu":0},"b==>c":{"ct":90,"wt":900,"cpu":0,"mu":0,"pmu":0}}`,
		"pprof objects":        `"type":"Pprof","metrics":[],"count_type":"alloc_objects","profile":{"main()":{"ct":100},"main()==>a":{"ct":100},"a==>b":{"ct":100},"b==>c":{"ct":90}}`,
	} {
		t.Run(name, func(t *testing.T) {
			payload, get := profileAPI(t, fields)
			var card struct {
				Peaks profiler.Metrics `json:"peaks"`
			}
			if err := json.Unmarshal(payload, &card); err != nil {
				t.Fatal(err)
			}
			var top struct {
				Totals profiler.Metrics `json:"overall_totals"`
			}
			get("top", &top)
			if card.Peaks.Calls != 100 || top.Totals.Calls != 100 {
				t.Errorf("card %d, top %d, want 100", card.Peaks.Calls, top.Totals.Calls)
			}
		})
	}
}
