package sentry

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

// The charts of these tests: 6 steps of 10 s from chartT0.
var chartT0 = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

const chartPeriod = "&from=2026-12-23T10:00:00Z&to=2026-12-23T10:01:00Z&step=10"

// chartRow is a stored point at second at of the chart.
type chartRow struct {
	at    float64
	value float64
	attrs map[string]any
	start float64 // of the running total; 0 = the SDK sent none
}

func otelAttrs(temporality string, kv ...any) map[string]any {
	out := map[string]any{"otel.resource": map[string]any{"service.name": "shop"}}
	if temporality != "" {
		out["otel.temporality"] = temporality
	}
	for i := 0; i < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

func chartTime(second float64) time.Time {
	return chartT0.Add(time.Duration(second * float64(time.Second)))
}

func storeChartRows(t *testing.T, db *sql.DB, kind, source string, rows ...chartRow) {
	t.Helper()
	var records []MetricRecord
	for _, r := range rows {
		m := MetricRecord{Name: "m", Type: kind, Value: r.value, Source: source, ServiceName: "shop", Attributes: r.attrs,
			Timestamp: unixNanoTS(uint64(chartTime(r.at).UnixNano()))}
		if r.start != 0 {
			m.StartTS = formatTS(chartTime(r.start))
		}
		records = append(records, m)
	}
	if err := storeMetrics(db, records, ""); err != nil {
		t.Fatal(err)
	}
}

func clearRows(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`DELETE FROM sentry_metrics`); err != nil {
		t.Fatal(err)
	}
}

// getChart returns the only metric of a series reply.
func getChart(t *testing.T, db *sql.DB, query string) map[string]any {
	t.Helper()
	code, body := apiGet(t, db, "/api/sentry/metrics/series?name=m"+query)
	metrics, _ := body["metrics"].([]any)
	if code != http.StatusOK || len(metrics) != 1 {
		t.Fatalf("%d %v, want one metric", code, body)
	}
	return metrics[0].(map[string]any)
}

// chartStat is label → the numbers of one stat; the summed-up rest is "(other)".
func chartStat(t *testing.T, chart map[string]any, stat string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, s := range chart["series"].([]any) {
		line := s.(map[string]any)
		label := line["label"].(string)
		if line["other"] == true {
			label = "(other)"
		}
		b, _ := json.Marshal(line[stat])
		out[label] = strings.Trim(string(b), "[]")
	}
	return out
}

func wantLines(t *testing.T, chart map[string]any, stat string, want map[string]string) {
	t.Helper()
	if got := chartStat(t, chart, stat); !reflect.DeepEqual(got, want) {
		t.Errorf("%s: got %v, want %v", stat, got, want)
	}
}

func TestMetricSeries_Counter(t *testing.T) {
	total := func(at, value, start float64, kv ...any) chartRow {
		return chartRow{at, value, otelAttrs("cumulative", kv...), start}
	}
	for _, tt := range []struct {
		name   string
		source string
		rows   []chartRow
		query  string
		want   map[string]string
		resets []any
	}{
		{"a running total gives differences, the point before the period included", "otel",
			[]chartRow{total(-5, 100, -9000), total(5, 103, -9000), total(15, 103, -9000), total(35, 110, -9000)},
			"", map[string]string{"": "3,0,null,7,null,null"}, nil},
		{"a first total of unknown age adds nothing", "otel",
			[]chartRow{total(5, 5000, -9000), total(15, 5001, -9000)},
			"", map[string]string{"": "0,1,null,null,null,null"}, nil},
		{"a process that has just started counts from zero", "otel",
			[]chartRow{total(5, 4, 1), total(15, 6, 1)},
			"", map[string]string{"": "4,2,null,null,null,null"}, nil},
		{"a restart told by the start time, though the total went up", "otel",
			[]chartRow{total(5, 10, -9000), total(15, 12, -9000), total(25, 40, 18)},
			"", map[string]string{"": "0,2,40,null,null,null"}, []any{float64(chartTime(25).Unix())}},
		{"a restart told by the total going down", "otel",
			[]chartRow{total(5, 10, 0), total(15, 12, 0), total(25, 3, 0)},
			"", map[string]string{"": "0,2,3,null,null,null"}, []any{float64(chartTime(25).Unix())}},
		{"one restart is marked once, however late a series shows it", "otel",
			[]chartRow{total(5, 10, -9000, "status", "ok"), total(5, 2, -9000, "status", "error"), total(25, 4, 18, "status", "ok"), total(45, 1, 18, "status", "error")},
			"", map[string]string{"": "0,null,4,null,1,null"}, []any{float64(chartTime(25).Unix())}},
		{"two processes of one name do not restart each other", "otel",
			[]chartRow{total(5, 10, -9000), total(6, 100, -8000), total(15, 12, -9000), total(16, 105, -8000), total(25, 13, -9000), total(26, 106, -8000)},
			"&step=30", map[string]string{"": "9,null"}, nil},
		{"the first error of a running process counts", "otel",
			[]chartRow{total(5, 10, -9000, "status", "ok"), total(15, 12, -9000, "status", "ok"), total(15, 1, -9000, "status", "error")},
			"&by=status", map[string]string{"ok": "0,2,null,null,null,null", "error": "null,1,null,null,null,null"}, nil},
		{"also when only the errors are asked for", "otel",
			[]chartRow{total(5, 10, -9000, "status", "ok"), total(15, 1, -9000, "status", "error")},
			"&attr.status=error", map[string]string{"": "null,1,null,null,null,null"}, nil},
		{"the sender's own otel.* attributes tell series apart", "otel",
			[]chartRow{total(-5, 100, -9000, "otel.span.sampling_result", "RECORD"), total(-4.9, 5, -9000, "otel.span.sampling_result", "DROP"),
				total(5, 110, -9000, "otel.span.sampling_result", "RECORD"), total(5.1, 6, -9000, "otel.span.sampling_result", "DROP")},
			"&by=otel.span.sampling_result", map[string]string{"RECORD": "10,null,null,null,null,null", "DROP": "1,null,null,null,null,null"}, nil},
		{"integers above 2^53 tell series apart", "otel",
			[]chartRow{total(-5, 100, -9000, "shard", int64(9007199254740992)), total(-4.9, 5, -9000, "shard", int64(9007199254740993)),
				total(5, 110, -9000, "shard", int64(9007199254740992)), total(5.1, 6, -9000, "shard", int64(9007199254740993))},
			"&by=shard", map[string]string{"9007199254740992": "10,null,null,null,null,null", "9007199254740993": "1,null,null,null,null,null"}, nil},
		{"an OpenTelemetry map with a type is no typed Sentry attribute", "otel",
			[]chartRow{{5, 3, otelAttrs("delta", "job", map[string]any{"type": "import"}), 0}},
			"&by=job", map[string]string{`{"type":"import"}`: "3,null,null,null,null,null"}, nil},
		{"changes are summed", "otel",
			[]chartRow{{5, 3, otelAttrs("delta"), 0}, {6, 4, otelAttrs("delta"), 0}, {25, 1, otelAttrs("delta"), 0}},
			"", map[string]string{"": "7,null,1,null,null,null"}, nil},
		{"Sentry sends single increments, attributes typed", "sentry",
			[]chartRow{
				{5, 1, map[string]any{"code": map[string]any{"value": 200, "type": "integer"}}, 0},
				{6, 2, map[string]any{"code": map[string]any{"value": 500, "type": "integer"}}, 0},
				{15, 5, map[string]any{"code": map[string]any{"value": 200, "type": "integer"}}, 0}},
			"&by=code", map[string]string{"200": "1,5,null,null,null,null", "500": "2,null,null,null,null,null"}, nil},
		{"the smaller lines are summed up", "sentry",
			[]chartRow{{5, 9, map[string]any{"u": "a"}, 0}, {5, 2, map[string]any{"u": "b"}, 0}, {5, 3, map[string]any{"u": "c"}, 0}},
			"&by=u&limit=1", map[string]string{"a": "9,null,null,null,null,null", "(other)": "5,null,null,null,null,null"}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := setupTestDB(t)
			storeChartRows(t, db, metricCounter, tt.source, tt.rows...)
			query := chartPeriod + tt.query
			if strings.Contains(tt.query, "step=") {
				query = strings.Replace(chartPeriod, "&step=10", "", 1) + tt.query
			}
			chart := getChart(t, db, query)
			wantLines(t, chart, "increase", tt.want)
			if tt.resets == nil {
				tt.resets = []any{}
			}
			if !reflect.DeepEqual(chart["resets"], tt.resets) {
				t.Errorf("resets %v, want %v", chart["resets"], tt.resets)
			}

			// Rows stored before the series column give the same, but for what
			// only the start time tells.
			if strings.Contains(tt.name, "start time") || strings.Contains(tt.name, "just started") || strings.Contains(tt.name, "marked once") || strings.Contains(tt.name, "two processes") {
				return
			}
			if _, err := db.Exec(`UPDATE sentry_metrics SET series = NULL, start_ts = NULL`); err != nil {
				t.Fatal(err)
			}
			wantLines(t, getChart(t, db, query), "increase", tt.want)
		})
	}
}

func TestMetricSeries_CounterRate(t *testing.T) {
	db := setupTestDB(t)
	storeChartRows(t, db, metricCounter, "otel", chartRow{5, 3, otelAttrs("delta"), 0})
	chart := getChart(t, db, chartPeriod)
	wantLines(t, chart, "rate", map[string]string{"": "0.3,null,null,null,null,null"})
	if chart["from"] != float64(chartT0.Unix()) || chart["step"] != 10.0 || chart["steps"] != 6.0 || chart["partial"] != false {
		t.Errorf("grid %v %v %v %v", chart["from"], chart["step"], chart["steps"], chart["partial"])
	}
}

func TestMetricSeries_Gauge(t *testing.T) {
	db := setupTestDB(t)
	storeChartRows(t, db, metricGauge, "otel",
		chartRow{1, 10, otelAttrs("", "host", "a"), 0}, chartRow{5, 20, otelAttrs("", "host", "a"), 0}, chartRow{15, 40, otelAttrs("", "host", "b"), 0})
	chart := getChart(t, db, chartPeriod)
	for stat, want := range map[string]string{
		"avg": "15,40,null,null,null,null", "min": "10,40,null,null,null,null",
		"max": "20,40,null,null,null,null", "last": "20,40,null,null,null,null",
	} {
		wantLines(t, chart, stat, map[string]string{"": want})
	}
}

// An UpDownCounter is a level: its series add up, and changes (delta) are
// summed from the first stored one, also from before the period.
func TestMetricSeries_UpDownCounter(t *testing.T) {
	db := setupTestDB(t)
	storeChartRows(t, db, metricGauge, "otel",
		chartRow{1, 3, otelAttrs("cumulative", "pool", "a"), 0}, chartRow{2, 4, otelAttrs("cumulative", "pool", "b"), 0})
	wantLines(t, getChart(t, db, chartPeriod), "last", map[string]string{"": "7,null,null,null,null,null"})

	clearRows(t, db)
	delta := otelAttrs("delta")
	storeChartRows(t, db, metricGauge, "otel",
		chartRow{-9000, 5, delta, 0}, chartRow{-60, 2, delta, 0}, chartRow{5, -3, delta, 0}, chartRow{15, 1, delta, 0})
	wantLines(t, getChart(t, db, chartPeriod), "last", map[string]string{"": "4,5,null,null,null,null"})
}

// A series sends no change while its level stays: it still counts.
func TestMetricSeries_UpDownCounterSilentSeries(t *testing.T) {
	change := func(at, value float64, pool string) chartRow {
		return chartRow{at, value, otelAttrs("delta", "pool", pool), 0}
	}
	for _, tt := range []struct {
		name, query string
		rows        []chartRow
		want        map[string]string
	}{
		{"silent in a step", "", []chartRow{change(1, 5, "a"), change(1, 3, "b"), change(11, 1, "a")},
			map[string]string{"": "8,9,null,null,null,null"}},
		{"silent since long before the period", "", []chartRow{change(-9000, 5, "a"), change(1, 3, "b")},
			map[string]string{"": "8,null,null,null,null,null"}},
		{"a filter leaves it out", "&attr.pool=b", []chartRow{change(-9000, 5, "a"), change(1, 3, "b")},
			map[string]string{"": "3,null,null,null,null,null"}},
		{"a split keeps the lines apart", "&by=pool", []chartRow{change(-9000, 5, "a"), change(-9000, 1, "b"), change(1, 3, "b"), change(35, -2, "b")},
			map[string]string{"b": "4,null,null,2,null,null"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := setupTestDB(t)
			storeChartRows(t, db, metricGauge, "otel", tt.rows...)
			wantLines(t, getChart(t, db, chartPeriod+tt.query), "last", tt.want)
		})
	}
}

func histogramRow(at, start float64, temporality string, sum float64, counts ...uint64) chartRow {
	var count uint64
	for _, n := range counts {
		count += n
	}
	return chartRow{at, 0, otelAttrs(temporality, "otel.count", count, "otel.sum", sum,
		"otel.bucket_bounds", []any{10.0, 20.0, 40.0}, "otel.bucket_counts", counts), start}
}

func TestMetricSeries_Histogram(t *testing.T) {
	db := setupTestDB(t)
	storeChartRows(t, db, metricDistribution, "otel",
		histogramRow(5, -9000, "cumulative", 1000, 50, 50, 0, 0),
		// 10 more: all in (10, 20], 150 in total.
		histogramRow(15, -9000, "cumulative", 1150, 50, 60, 0, 0),
		// Nothing measured, then one beyond the last bound.
		histogramRow(25, -9000, "cumulative", 1150, 50, 60, 0, 0),
		histogramRow(35, -9000, "cumulative", 1200, 50, 60, 0, 1),
	)
	chart := getChart(t, db, chartPeriod+"&buckets=true")
	for stat, want := range map[string]string{
		"increase": "0,10,0,1,null,null",
		"avg":      "null,15,null,50,null,null",
		"p50":      "null,15,null,40,null,null",
		"p95":      "null,19.5,null,40,null,null",
	} {
		wantLines(t, chart, stat, map[string]string{"": want})
	}
	b, _ := json.Marshal(chart["series"].([]any)[0].(map[string]any)["buckets"])
	if want := `{"bounds":[10,20,40],"counts":[[0,0,0,0],[0,10,0,0],[0,0,0,0],[0,0,0,1],null,null]}`; string(b) != want {
		t.Errorf("buckets %s, want %s", b, want)
	}

	// The same through delta points of two series.
	clearRows(t, db)
	storeChartRows(t, db, metricDistribution, "otel",
		histogramRow(15, 0, "delta", 75, 0, 5, 0, 0), histogramRow(16, 0, "delta", 75, 0, 5, 0, 0))
	wantLines(t, getChart(t, db, chartPeriod), "p95", map[string]string{"": "null,19.5,null,null,null,null"})
}

func TestMetricSeries_SentryDistributionAndSummary(t *testing.T) {
	db := setupTestDB(t)
	var rows []chartRow
	for i := 1; i <= 100; i++ {
		rows = append(rows, chartRow{at: 5, value: float64(i)})
	}
	storeChartRows(t, db, metricDistribution, "sentry", rows...)
	chart := getChart(t, db, chartPeriod+"&buckets=1")
	for stat, want := range map[string]string{"p50": "50", "p95": "95", "p99": "99", "avg": "50.5", "increase": "100"} {
		wantLines(t, chart, stat, map[string]string{"": want + ",null,null,null,null,null"})
	}
	var n float64
	for _, c := range chart["series"].([]any)[0].(map[string]any)["buckets"].(map[string]any)["counts"].([]any)[0].([]any) {
		n += c.(float64)
	}
	if n != 100 {
		t.Errorf("heatmap holds %v measurements, want 100", n)
	}

	clearRows(t, db)
	storeChartRows(t, db, metricDistribution, "otel", chartRow{5, 0, otelAttrs("cumulative", "otel.count", 5, "otel.sum", 10.0,
		"otel.quantiles", map[string]any{"0.5": 1.5, "0.99": 9.0}), 1})
	chart = getChart(t, db, chartPeriod)
	wantLines(t, chart, "p50", map[string]string{"": "1.5,null,null,null,null,null"})
	wantLines(t, chart, "p95", map[string]string{"": "null,null,null,null,null,null"})
	wantLines(t, chart, "avg", map[string]string{"": "2,null,null,null,null,null"})

	// A restart does not make two series of one.
	storeChartRows(t, db, metricDistribution, "otel", chartRow{25, 0, otelAttrs("cumulative", "otel.count", 2, "otel.sum", 4.0,
		"otel.quantiles", map[string]any{"0.5": 2.5}), 20})
	wantLines(t, getChart(t, db, chartPeriod), "p50", map[string]string{"": "1.5,null,2.5,null,null,null"})
}

func TestHistogram_ExponentialSince(t *testing.T) {
	// Scale 1: bucket i is (√2^i, √2^(i+1)]. Two buckets merge into one of scale 0.
	prev := histogram{count: 3, exponential: true, scale: 1, positive: map[int]float64{2: 1, 3: 2}, negative: map[int]float64{}}
	now := histogram{count: 9, exponential: true, scale: 0, positive: map[int]float64{1: 4, 5: 4}, negative: map[int]float64{-1: 1}}
	d, ok := now.since(prev)
	if !ok || d.count != 6 || !reflect.DeepEqual(d.positive, map[int]float64{1: 1, 5: 4}) || !reflect.DeepEqual(d.negative, map[int]float64{-1: 1}) {
		t.Fatalf("%v %+v", ok, d)
	}
	s := spread{}
	s.add(d)
	want := spread{{2, 4}: 1, {32, 64}: 4, {-1, -0.5}: 1}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("intervals %v, want %v", s, want)
	}
	if q := s.quantiles(0.5, 1); q[0] != 40 || q[1] != 64 {
		t.Errorf("quantiles %v, want 40 and 64", q)
	}
	if _, ok := prev.since(now); ok {
		t.Error("a smaller count continues the larger one")
	}
	if q := (spread{}).quantiles(0.5); !math.IsNaN(q[0]) {
		t.Errorf("nothing measured: %v, want NaN", q)
	}
}

func TestMetricSeries_StepAndPeriod(t *testing.T) {
	db := setupTestDB(t)
	var rows []chartRow
	for at := 0.0; at < 3600; at += 60 {
		rows = append(rows, chartRow{at, at, otelAttrs("cumulative"), -1})
	}
	storeChartRows(t, db, metricCounter, "otel", rows...)

	hour := "&from=2026-12-23T10:00:00Z&to=2026-12-23T11:00:00Z"
	if chart := getChart(t, db, hour); chart["step"] != 120.0 || chart["steps"] != 30.0 {
		t.Errorf("exports every minute: step %v × %v, want 120 × 30", chart["step"], chart["steps"])
	}
	if chart := getChart(t, db, hour+"&step=1"); chart["step"] != 5.0 {
		t.Errorf("step %v, want 5: at most %d steps", chart["step"], chartMaxSteps)
	}

	defer func(f func() time.Time) { now = f }(now)
	now = func() time.Time { return chartTime(3605) }
	chart := getChart(t, db, "&window=all")
	if chart["from"] != float64(chartT0.Unix()) || chart["partial"] != true {
		t.Errorf("window=all: from %v, partial %v", chart["from"], chart["partial"])
	}
	if chart := getChart(t, db, ""); chart["step"] != 120.0 {
		t.Errorf("the default period: step %v, want 120", chart["step"])
	}
	if code, body := apiGet(t, db, "/api/sentry/metrics/series?name=absent"); code != http.StatusOK || len(body["metrics"].([]any)) != 0 {
		t.Errorf("unknown metric: %d %v", code, body)
	}
	for _, query := range []string{"", "?name=", "?name=m&step=0", "?name=m&limit=0", "?name=m&buckets=x", "?name=m&source=x",
		"?name=m&attr.=1", `?name=m&attr.a%22b=1`, "?" + strings.Repeat("name=m&", maxChartMetrics+1)} {
		if code, _ := apiGet(t, db, "/api/sentry/metrics/series"+query); code != http.StatusBadRequest {
			t.Errorf("%.40q: %d, want 400", query, code)
		}
	}
}

func TestMetricNames(t *testing.T) {
	db := setupTestDB(t)
	defer func(f func() time.Time) { now = f }(now)
	now = func() time.Time { return chartTime(60) }
	storeChartRows(t, db, metricCounter, "otel",
		chartRow{5, 10, otelAttrs("cumulative", "status", "ok"), 0}, chartRow{15, 12, otelAttrs("cumulative", "status", "ok"), 0},
		chartRow{10, 1, otelAttrs("cumulative", "status", "error"), 0})
	storeChartRows(t, db, metricDistribution, "sentry", chartRow{at: 20, value: 7}, chartRow{at: -7200, value: 8})

	_, body := apiGet(t, db, "/api/sentry/metrics/names")
	got := listData(t, body)
	if len(got) != 2 {
		t.Fatalf("%v, want 2 metrics", body)
	}
	want := map[string]any{
		"name": "m", "type": "counter", "unit": "", "source": "otel", "services": []any{"shop"}, "points": 3.0, "series": 2.0,
		"last_value": 12.0, "last_ts": "2026-12-23T10:00:15Z", "temporality": "cumulative",
		"has_buckets": false, "has_traces": false, "attributes": map[string]any{"status": []any{"error", "ok"}},
	}
	if !reflect.DeepEqual(got[0], want) {
		t.Errorf("got %v\nwant %v", got[0], want)
	}
	if got[1]["points"] != 1.0 || got[1]["has_buckets"] != true {
		t.Errorf("Sentry distribution %v, want one point of the last hour", got[1])
	}
	if _, body := apiGet(t, db, "/api/sentry/metrics/names?window=all&type=distribution"); listData(t, body)[0]["points"] != 2.0 {
		t.Errorf("window=all: %v", body)
	}
	if _, body := apiGet(t, db, "/api/sentry/metrics/names?project=other"); len(listData(t, body)) != 0 {
		t.Errorf("another project: %v", body)
	}
}

func TestMetricsList_AttributeFilter(t *testing.T) {
	db := setupTestDB(t)
	storeChartRows(t, db, metricCounter, "otel", chartRow{at: 1, value: 1, attrs: otelAttrs("delta", "http.route", "/a", "retry", true)})
	storeChartRows(t, db, metricCounter, "sentry", chartRow{at: 2, value: 2, attrs: map[string]any{"http.route": map[string]any{"value": "/a", "type": "string"}}},
		chartRow{at: 3, value: 3, attrs: map[string]any{"http.route": "/b"}})
	for query, want := range map[string]int{"attr.http.route=/a": 2, "attr.http.route=/b": 1, "attr.retry=true": 1, "attr.retry=1": 0, "attr.none=": 0} {
		if _, body := apiGet(t, db, "/api/sentry/metrics?"+query); len(listData(t, body)) != want {
			t.Errorf("%s: %d points, want %d", query, len(listData(t, body)), want)
		}
	}
}

// Exemplars link a chart to traces: stored from OTLP with the start time,
// repeated ones shown once.
func TestOTLP_MetricExemplars(t *testing.T) {
	trace, span := []byte("0123456789abcdef"), []byte("01234567")
	ts := uint64(chartTime(4).UnixNano())
	records, _ := otlpMetricRecords(&metricspb.MetricsData{ResourceMetrics: []*metricspb.ResourceMetrics{{ScopeMetrics: []*metricspb.ScopeMetrics{{
		Metrics: []*metricspb.Metric{{Name: "m", Data: &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
			AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
			DataPoints: []*metricspb.HistogramDataPoint{{
				StartTimeUnixNano: uint64(chartT0.UnixNano()), TimeUnixNano: uint64(chartTime(5).UnixNano()), Count: 2, Sum: proto.Float64(9),
				Exemplars: []*metricspb.Exemplar{
					{TimeUnixNano: ts, Value: &metricspb.Exemplar_AsInt{AsInt: 7}, TraceId: trace, SpanId: span},
					{TimeUnixNano: ts, Value: &metricspb.Exemplar_AsDouble{AsDouble: 2}}, // no trace
				},
			}},
		}}}},
	}}}}})
	if len(records) != 1 || records[0].StartTS != "2026-12-23T10:00:00Z" || len(records[0].Exemplars) != 1 {
		t.Fatalf("%+v", records)
	}
	db := setupTestDB(t)
	again := records[0]
	again.Timestamp = unixNanoTS(uint64(chartTime(15).UnixNano()))
	if err := storeMetrics(db, append(records, again), ""); err != nil {
		t.Fatal(err)
	}
	want := []any{map[string]any{"t": float64(chartTime(4).Unix()), "value": 7.0, "label": "",
		"trace_id": fmt.Sprintf("%x", trace), "span_id": fmt.Sprintf("%x", span)}}
	if got := getChart(t, db, chartPeriod)["exemplars"]; !reflect.DeepEqual(got, want) {
		t.Errorf("exemplars %v, want %v", got, want)
	}
	if _, body := apiGet(t, db, "/api/sentry/metrics/names?window=all"); listData(t, body)[0]["has_traces"] != true {
		t.Errorf("has_traces: %v", body)
	}
}
