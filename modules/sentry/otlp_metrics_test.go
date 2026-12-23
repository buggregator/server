package sentry

import (
	"bytes"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func strAttr(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

const otlpMetricTime = 1795195095949113701

func otlpTestMetrics() *metricspb.MetricsData {
	intPoint := func(v int64) []*metricspb.NumberDataPoint {
		return []*metricspb.NumberDataPoint{{
			TimeUnixNano: otlpMetricTime,
			Attributes:   []*commonpb.KeyValue{strAttr("http.route", "/checkout")},
			Value:        &metricspb.NumberDataPoint_AsInt{AsInt: v},
		}}
	}
	cumulative := metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE
	return &metricspb.MetricsData{ResourceMetrics: []*metricspb.ResourceMetrics{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{strAttr("service.name", "checkout-api")}},
		ScopeMetrics: []*metricspb.ScopeMetrics{{
			Scope: &commonpb.InstrumentationScope{Name: "shop"},
			Metrics: []*metricspb.Metric{
				{Name: "orders", Unit: "{order}", Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{IsMonotonic: true, AggregationTemporality: cumulative, DataPoints: intPoint(7)}}},
				{Name: "active", Unit: "1", Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{AggregationTemporality: cumulative, DataPoints: intPoint(-2)}}},
				{Name: "cpu", Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: []*metricspb.NumberDataPoint{
					{TimeUnixNano: otlpMetricTime, Value: &metricspb.NumberDataPoint_AsDouble{AsDouble: 0.25}},
					{TimeUnixNano: otlpMetricTime, Flags: 1}, // no recorded value: skipped
				}}}},
				{Name: "duration", Unit: "ms", Data: &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
					AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA,
					DataPoints: []*metricspb.HistogramDataPoint{{
						TimeUnixNano: otlpMetricTime, Count: 4, Sum: proto.Float64(100), Min: proto.Float64(5), Max: proto.Float64(math.Inf(1)),
						ExplicitBounds: []float64{10, 50}, BucketCounts: []uint64{1, 2, 1},
					}},
				}}},
				{Name: "size", Data: &metricspb.Metric_ExponentialHistogram{ExponentialHistogram: &metricspb.ExponentialHistogram{
					DataPoints: []*metricspb.ExponentialHistogramDataPoint{{
						TimeUnixNano: otlpMetricTime, Count: 2, Sum: proto.Float64(3), Scale: 1,
						Positive: &metricspb.ExponentialHistogramDataPoint_Buckets{Offset: 3, BucketCounts: []uint64{2}},
					}},
				}}},
				{Name: "gc", Data: &metricspb.Metric_Summary{Summary: &metricspb.Summary{DataPoints: []*metricspb.SummaryDataPoint{{
					TimeUnixNano: otlpMetricTime, Count: 2, Sum: 1,
					QuantileValues: []*metricspb.SummaryDataPoint_ValueAtQuantile{{Quantile: 0.99, Value: 0.75}},
				}}}}},
			},
		}},
	}}}
}

func TestOTLP_Metrics(t *testing.T) {
	pb, err := proto.Marshal(otlpTestMetrics())
	if err != nil {
		t.Fatal(err)
	}
	asJSON, err := protojson.Marshal(otlpTestMetrics())
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name, path, contentType string
		body                    []byte
	}{
		{"protobuf", "/v1/metrics", "application/x-protobuf", pb},
		{"json", "/api/default/integration/otlp/v1/metrics", "application/json", asJSON},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := setupTestDB(t)
			var kinds []string
			h := &handler{db: db, notifyStored: func(_ string, k []string) { kinds = append(kinds, k...) }}
			r := httptest.NewRequest(http.MethodPost, tt.path, bytes.NewReader(tt.body))
			r.Header.Set("Content-Type", tt.contentType)
			if rec := serveOTLP(t, h, r); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "partial") {
				t.Fatalf("answer %d %q", rec.Code, rec.Body)
			}
			if len(kinds) != 1 || kinds[0] != "metric" {
				t.Errorf("announced %v, want metric", kinds)
			}

			_, body := apiGet(t, db, "/api/sentry/metrics?source=otel&service=checkout-api")
			got := map[string]map[string]any{}
			for _, m := range listData(t, body) {
				got[m["name"].(string)] = m
			}
			if len(got) != 6 || body["meta"] != nil && len(listData(t, body)) != 6 {
				t.Fatalf("%d metrics, want 6: %v", len(got), body)
			}
			for name, want := range map[string]struct {
				kind  string
				value float64
				unit  string
			}{
				"orders":   {"counter", 7, "order"},
				"active":   {"gauge", -2, ""},
				"cpu":      {"gauge", 0.25, ""},
				"duration": {"distribution", 25, "ms"},
				"size":     {"distribution", 1.5, ""},
				"gc":       {"distribution", 0.5, ""},
			} {
				m := got[name]
				if m["type"] != want.kind || m["value"] != want.value || m["unit"] != want.unit {
					t.Errorf("%s: %v %v %q, want %+v", name, m["type"], m["value"], m["unit"], want)
				}
				if m["source"] != "otel" || m["service_name"] != "checkout-api" || !strings.HasPrefix(m["metric_ts"].(string), "2026-11-20T") {
					t.Errorf("%s: source %v, service %v, time %v", name, m["source"], m["service_name"], m["metric_ts"])
				}
			}
			attrs := got["orders"]["attributes"].(map[string]any)
			if attrs["http.route"] != "/checkout" || attrs["otel.temporality"] != "cumulative" || attrs["otel.scope"] == nil {
				t.Errorf("orders attributes %v", attrs)
			}
			attrs = got["duration"]["attributes"].(map[string]any)
			if attrs["otel.count"] != 4.0 || attrs["otel.sum"] != 100.0 || attrs["otel.min"] != 5.0 || attrs["otel.max"] != "+Inf" ||
				len(attrs["otel.bucket_bounds"].([]any)) != 2 || len(attrs["otel.bucket_counts"].([]any)) != 3 {
				t.Errorf("duration attributes %v", attrs)
			}
			if q := got["gc"]["attributes"].(map[string]any)["otel.quantiles"].(map[string]any); q["0.99"] != 0.75 {
				t.Errorf("gc quantiles %v", q)
			}

			if _, body := apiGet(t, db, "/api/sentry/metrics?source=sentry"); len(listData(t, body)) != 0 {
				t.Errorf("source=sentry lists OTel metrics: %v", body)
			}
			if code, _ := apiGet(t, db, "/api/sentry/metrics?source=x"); code != http.StatusBadRequest {
				t.Errorf("unknown source: %d, want 400", code)
			}
		})
	}
}

// One NaN must not lose the batch: SQLite stores it as NULL, which the value
// column refuses.
func TestOTLP_MetricsRejectNotFinite(t *testing.T) {
	db := setupTestDB(t)
	point := func(v float64) *metricspb.Metric {
		return &metricspb.Metric{Name: "g", Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: []*metricspb.NumberDataPoint{
			{Value: &metricspb.NumberDataPoint_AsDouble{AsDouble: v}}}}}}
	}
	pb, _ := proto.Marshal(&metricspb.MetricsData{ResourceMetrics: []*metricspb.ResourceMetrics{{ScopeMetrics: []*metricspb.ScopeMetrics{{
		Metrics: []*metricspb.Metric{point(math.NaN()), point(1), point(math.Inf(-1))},
	}}}}})
	r := httptest.NewRequest(http.MethodPost, "/v1/metrics", bytes.NewReader(pb))
	r.Header.Set("Content-Type", "application/x-protobuf")
	rec := serveOTLP(t, &handler{db: db}, r)

	// partial_success{rejected_data_points: 2, error_message: …}
	if b := rec.Body.Bytes(); len(b) < 4 || b[0] != 0x0a || b[2] != 0x08 || b[3] != 2 {
		t.Errorf("answer % x, want 2 rejected", b)
	}
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM sentry_metrics`).Scan(&n)
	if n != 1 {
		t.Errorf("%d stored, want 1", n)
	}
}

func TestOTLPMetricRecords_MissingNumbers(t *testing.T) {
	histogram := func(name string, dp *metricspb.HistogramDataPoint) *metricspb.Metric {
		return &metricspb.Metric{Name: name, Data: &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{DataPoints: []*metricspb.HistogramDataPoint{dp}}}}
	}
	got, rejected := otlpMetricRecords(&metricspb.MetricsData{ResourceMetrics: []*metricspb.ResourceMetrics{{ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{
		{Name: "no value", Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: []*metricspb.NumberDataPoint{{}}}}},
		histogram("min and max", &metricspb.HistogramDataPoint{Count: 4, Min: proto.Float64(-9), Max: proto.Float64(-5)}),
		histogram("count only", &metricspb.HistogramDataPoint{Count: 4}),
		histogram("empty", &metricspb.HistogramDataPoint{Sum: proto.Float64(0)}),
	}}}}}})
	if rejected != 1 || len(got) != 3 {
		t.Fatalf("%d rejected, %d rows, want 1 and 3", rejected, len(got))
	}
	for i, want := range []struct {
		value float64
		noted bool
	}{{-7, true}, {0, true}, {0, false}} {
		if _, noted := got[i].Attributes["otel.value"]; got[i].Value != want.value || noted != want.noted {
			t.Errorf("%s: value %v, attributes %v", got[i].Name, got[i].Value, got[i].Attributes)
		}
	}
}
