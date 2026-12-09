package profiler

import (
	"encoding/json"
	"testing"
)

func TestPreview_SampledFields(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		want          map[string]any
	}{
		{
			name:    "xhprof profile has no sampled fields",
			payload: `{"app_name":"app","peaks":{"wt":5},"edges":{}}`,
			want:    map[string]any{"source": nil, "sampled": nil, "edges": nil},
		},
		{
			name:    "sentry profile keeps them",
			payload: `{"app_name":"GET /","source":"sentry","sampled":true,"samples":9,"period_ns":10000000,"trace_id":"t1","transaction_id":"x1","edges":{}}`,
			want:    map[string]any{"source": "sentry", "sampled": true, "samples": 9.0, "period_ns": 1e7, "trace_id": "t1", "transaction_id": "x1", "edges": nil},
		},
		{
			name:    "trap profile keeps type, filename and count_type",
			payload: `{"app_name":"app","type":"xhprof","filename":"trap-1.xhprof","count_type":"ct","edges":{}}`,
			want:    map[string]any{"type": "xhprof", "filename": "trap-1.xhprof", "count_type": "ct", "metrics": nil, "edges": nil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := (&previewMapper{}).ToPreview(json.RawMessage(tc.payload))
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("%s = %v, want %v", k, got[k], v)
				}
			}
		})
	}
}

func TestPreview_Metrics(t *testing.T) {
	b, _ := (&previewMapper{}).ToPreview(json.RawMessage(`{"metrics":["wt","cpu"],"edges":{}}`))
	var got struct {
		Metrics []string `json:"metrics"`
	}
	json.Unmarshal(b, &got)
	if len(got.Metrics) != 2 || got.Metrics[0] != "wt" || got.Metrics[1] != "cpu" {
		t.Errorf("metrics = %v, want [wt cpu]", got.Metrics)
	}
}
