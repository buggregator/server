package sentry

import (
	"encoding/hex"
	"math"
	"strconv"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// Metric types of the Sentry metrics list.
const (
	metricCounter      = "counter"
	metricGauge        = "gauge"
	metricDistribution = "distribution"
)

// otlpMetricRecords converts OTLP data points to Sentry metric rows, one row
// per point. A point whose value is not a finite number is rejected and
// counted; a point without a recorded value is skipped.
//
//	Gauge                                    gauge
//	Sum, monotonic (Counter)                 counter
//	Sum, not monotonic (UpDownCounter)       gauge: it goes up and down
//	Histogram, ExponentialHistogram, Summary distribution, value = the average;
//	                                         count, sum and buckets in attributes
//
// Values are stored as sent: a cumulative counter (the SDK default) is the
// total since the process started, told by the attribute otel.temporality.
// The charts (metric_series.go) draw the differences.
func otlpMetricRecords(md *metricspb.MetricsData) ([]MetricRecord, int64) {
	var out []MetricRecord
	var rejected int64

	for _, rm := range md.GetResourceMetrics() {
		resource := otlpAttrMap(rm.GetResource().GetAttributes())
		service, _ := resource["service.name"].(string)
		for _, sm := range rm.GetScopeMetrics() {
			scope := otlpScope(sm.GetScope())
			for _, m := range sm.GetMetrics() {
				for _, p := range otlpPoints(m) {
					if p.flags&uint32(metricspb.DataPointFlags_DATA_POINT_FLAGS_NO_RECORDED_VALUE_MASK) != 0 {
						continue
					}
					if m.GetName() == "" || math.IsNaN(p.value) || math.IsInf(p.value, 0) {
						rejected++
						continue
					}
					if len(resource) > 0 {
						p.attrs["otel.resource"] = resource
					}
					if scope != nil {
						p.attrs["otel.scope"] = scope
					}
					out = append(out, MetricRecord{
						Name:        m.GetName(),
						Type:        p.kind,
						Value:       p.value,
						Unit:        otlpUnit(m.GetUnit()),
						Timestamp:   unixNanoTS(p.time),
						Attributes:  p.attrs,
						Source:      sourceOTel,
						ServiceName: service,
						StartTS:     p.start,
						Exemplars:   p.exemplars,
					})
				}
			}
		}
	}
	return out, rejected
}

// otlpPoint is one data point of any OTLP metric kind.
type otlpPoint struct {
	kind  string
	value float64
	time  uint64
	flags uint32
	attrs map[string]any

	start     string // of a running total, ISO
	exemplars []MetricExemplar
}

func otlpPoints(m *metricspb.Metric) []otlpPoint {
	switch d := m.GetData().(type) {
	case *metricspb.Metric_Gauge:
		return otlpNumberPoints(metricGauge, "", d.Gauge.GetDataPoints())
	case *metricspb.Metric_Sum:
		kind := metricGauge
		if d.Sum.GetIsMonotonic() {
			kind = metricCounter
		}
		return otlpNumberPoints(kind, otlpTemporality(d.Sum.GetAggregationTemporality()), d.Sum.GetDataPoints())
	case *metricspb.Metric_Histogram:
		var out []otlpPoint
		for _, dp := range d.Histogram.GetDataPoints() {
			p := newOTLPPoint(metricDistribution, otlpTemporality(d.Histogram.GetAggregationTemporality()), dp)
			p.summarize(dp.GetCount(), dp.Sum, dp.Min, dp.Max)
			if len(dp.GetExplicitBounds()) > 0 {
				bounds := make([]any, 0, len(dp.GetExplicitBounds()))
				for _, b := range dp.GetExplicitBounds() {
					bounds = append(bounds, otlpDouble(b))
				}
				p.attrs["otel.bucket_bounds"] = bounds
				p.attrs["otel.bucket_counts"] = dp.GetBucketCounts()
			}
			out = append(out, p)
		}
		return out
	case *metricspb.Metric_ExponentialHistogram:
		var out []otlpPoint
		for _, dp := range d.ExponentialHistogram.GetDataPoints() {
			p := newOTLPPoint(metricDistribution, otlpTemporality(d.ExponentialHistogram.GetAggregationTemporality()), dp)
			p.summarize(dp.GetCount(), dp.Sum, dp.Min, dp.Max)
			p.attrs["otel.scale"] = dp.GetScale()
			p.attrs["otel.zero_count"] = dp.GetZeroCount()
			for name, b := range map[string]*metricspb.ExponentialHistogramDataPoint_Buckets{
				"otel.positive": dp.GetPositive(), "otel.negative": dp.GetNegative(),
			} {
				if len(b.GetBucketCounts()) > 0 {
					p.attrs[name] = map[string]any{"offset": b.GetOffset(), "bucket_counts": b.GetBucketCounts()}
				}
			}
			out = append(out, p)
		}
		return out
	case *metricspb.Metric_Summary:
		var out []otlpPoint
		for _, dp := range d.Summary.GetDataPoints() {
			p := newOTLPPoint(metricDistribution, "cumulative", dp) // by the OTLP spec
			sum := dp.GetSum()
			p.summarize(dp.GetCount(), &sum, nil, nil)
			quantiles := map[string]any{}
			for _, q := range dp.GetQuantileValues() {
				quantiles[strconv.FormatFloat(q.GetQuantile(), 'g', -1, 64)] = otlpDouble(q.GetValue())
			}
			if len(quantiles) > 0 {
				p.attrs["otel.quantiles"] = quantiles
			}
			out = append(out, p)
		}
		return out
	}
	return nil
}

func otlpNumberPoints(kind, temporality string, dps []*metricspb.NumberDataPoint) []otlpPoint {
	out := make([]otlpPoint, 0, len(dps))
	for _, dp := range dps {
		p := newOTLPPoint(kind, temporality, dp)
		switch v := dp.GetValue().(type) {
		case *metricspb.NumberDataPoint_AsInt:
			p.value = float64(v.AsInt)
		case *metricspb.NumberDataPoint_AsDouble:
			p.value = v.AsDouble
		default:
			p.value = math.NaN() // no value: rejected as not a number
		}
		out = append(out, p)
	}
	return out
}

func newOTLPPoint(kind, temporality string, dp interface {
	GetAttributes() []*commonpb.KeyValue
	GetTimeUnixNano() uint64
	GetStartTimeUnixNano() uint64
	GetFlags() uint32
}) otlpPoint {
	p := otlpPoint{kind: kind, time: dp.GetTimeUnixNano(), flags: dp.GetFlags(), attrs: otlpAttrMap(dp.GetAttributes())}
	if p.attrs == nil {
		p.attrs = map[string]any{}
	}
	if temporality != "" {
		p.attrs["otel.temporality"] = temporality
	}
	if start := dp.GetStartTimeUnixNano(); start != 0 && temporality == "cumulative" && kind != metricGauge {
		p.start = formatTS(time.Unix(0, int64(start)))
	}
	if withExemplars, ok := dp.(interface{ GetExemplars() []*metricspb.Exemplar }); ok {
		p.exemplars = otlpExemplars(withExemplars.GetExemplars())
	}
	return p
}

// maxExemplars caps the exemplars kept of one data point; SDKs send up to one
// per histogram bucket.
const maxExemplars = 20

// otlpExemplars keeps the measurements that name their trace: the link from a
// chart to the trace is what they are for.
func otlpExemplars(list []*metricspb.Exemplar) []MetricExemplar {
	var out []MetricExemplar
	for _, e := range list {
		if len(e.GetTraceId()) != 16 || len(e.GetSpanId()) != 8 || len(out) == maxExemplars {
			continue
		}
		v := e.GetAsDouble()
		if i, ok := e.GetValue().(*metricspb.Exemplar_AsInt); ok {
			v = float64(i.AsInt)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		out = append(out, MetricExemplar{
			Value: v, TS: formatTS(time.Unix(0, int64(e.GetTimeUnixNano()))),
			TraceID: hex.EncodeToString(e.GetTraceId()), SpanID: hex.EncodeToString(e.GetSpanId()),
		})
	}
	return out
}

// summarize sets the value of a distribution to its average and keeps the
// numbers it came from. Sum, min and max are optional in OTLP: SDKs leave the
// sum out when values may be negative. Then the value is the middle of min and
// max, or 0 when they are missing too; otel.value says so.
func (p *otlpPoint) summarize(count uint64, sum, lowest, highest *float64) {
	p.attrs["otel.count"] = count
	for key, v := range map[string]*float64{"otel.sum": sum, "otel.min": lowest, "otel.max": highest} {
		if v != nil {
			p.attrs[key] = otlpDouble(*v)
		}
	}
	switch {
	case count == 0:
	case sum != nil:
		p.value = *sum / float64(count)
	case lowest != nil && highest != nil:
		p.value = (*lowest + *highest) / 2
		p.attrs["otel.value"] = "middle of min and max, no sum was sent"
	default:
		p.attrs["otel.value"] = "unknown, no sum was sent"
	}
}

func otlpTemporality(t metricspb.AggregationTemporality) string {
	switch t {
	case metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA:
		return "delta"
	case metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE:
		return "cumulative"
	}
	return ""
}

// otlpUnit drops the UCUM "no unit" (1) and the braces of an annotation, so
// the list reads "5 request", not "5 {request}".
func otlpUnit(unit string) string {
	if unit == "1" {
		return ""
	}
	if n := len(unit); n > 2 && unit[0] == '{' && unit[n-1] == '}' {
		return unit[1 : n-1]
	}
	return unit
}

// otlpDouble is a double as JSON can hold it: NaN and infinities as text,
// else json.Marshal fails and every attribute of the row is lost.
func otlpDouble(v float64) any {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
	return v
}
