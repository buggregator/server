package sentry

import (
	"encoding/json"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// histogram is the content of a distribution point: the numbers since its
// process started (cumulative) or since the last export (delta).
type histogram struct {
	count, sum float64
	hasSum     bool

	bounds, buckets []float64 // explicit bounds; one bucket more than bounds

	// Exponential: bucket i holds (base^i, base^(i+1)], base = 2^(2^-scale).
	exponential bool
	scale       int
	zero        float64
	positive    map[int]float64
	negative    map[int]float64
}

// otlpNumber is a number of the stored attributes: NaN and infinities are text
// there (otlpDouble).
type otlpNumber float64

func (n *otlpNumber) UnmarshalJSON(b []byte) error {
	v, err := strconv.ParseFloat(strings.Trim(string(b), `"`), 64)
	*n = otlpNumber(v)
	return err
}

type histogramAttrs struct {
	Count     *float64       `json:"otel.count"`
	Sum       *otlpNumber    `json:"otel.sum"`
	Bounds    []otlpNumber   `json:"otel.bucket_bounds"`
	Counts    []float64      `json:"otel.bucket_counts"`
	Scale     *int           `json:"otel.scale"`
	Zero      float64        `json:"otel.zero_count"`
	Positive  expBuckets     `json:"otel.positive"`
	Negative  expBuckets     `json:"otel.negative"`
	Quantiles map[string]any `json:"otel.quantiles"`
}

type expBuckets struct {
	Offset int       `json:"offset"`
	Counts []float64 `json:"bucket_counts"`
}

func (b expBuckets) byIndex() map[int]float64 {
	out := map[int]float64{}
	for i, n := range b.Counts {
		if n > 0 {
			out[b.Offset+i] = n
		}
	}
	return out
}

// readHistogram reads a stored distribution point; quantiles are those of an
// OpenTelemetry Summary. ok is false for a single measurement (Sentry).
func readHistogram(attributes string) (h histogram, quantiles map[string]any, ok bool) {
	var a histogramAttrs
	if json.Unmarshal([]byte(attributes), &a) != nil || a.Count == nil {
		return h, nil, false
	}
	h.count = *a.Count
	if a.Sum != nil && !math.IsNaN(float64(*a.Sum)) && !math.IsInf(float64(*a.Sum), 0) {
		h.sum, h.hasSum = float64(*a.Sum), true
	}
	if len(a.Bounds) > 0 && len(a.Counts) == len(a.Bounds)+1 {
		for _, b := range a.Bounds {
			h.bounds = append(h.bounds, float64(b))
		}
		h.buckets = a.Counts
	}
	if a.Scale != nil {
		h.exponential, h.scale, h.zero = true, *a.Scale, a.Zero
		h.positive, h.negative = a.Positive.byIndex(), a.Negative.byIndex()
	}
	return h, a.Quantiles, true
}

// since returns what was added after prev, an earlier total of the same
// series. ok is false when h is not a continuation of prev: something went
// down, or the buckets are cut differently.
func (h histogram) since(prev histogram) (d histogram, ok bool) {
	if h.count < prev.count || h.exponential != prev.exponential || !slices.Equal(h.bounds, prev.bounds) {
		return h, false
	}
	d = h
	d.count -= prev.count
	d.sum -= prev.sum
	d.hasSum = h.hasSum && prev.hasSum
	if len(h.buckets) > 0 {
		d.buckets = make([]float64, len(h.buckets))
		for i := range h.buckets {
			if d.buckets[i] = h.buckets[i] - prev.buckets[i]; d.buckets[i] < 0 {
				return h, false
			}
		}
	}
	if h.exponential {
		// The SDK lowers the scale (wider buckets) as the values spread.
		d.scale = min(h.scale, prev.scale)
		if d.zero -= prev.zero; d.zero < 0 {
			return h, false
		}
		if d.positive, ok = subBuckets(h.positive, prev.positive, h.scale-d.scale, prev.scale-d.scale); !ok {
			return h, false
		}
		if d.negative, ok = subBuckets(h.negative, prev.negative, h.scale-d.scale, prev.scale-d.scale); !ok {
			return h, false
		}
	}
	return d, true
}

func subBuckets(now, prev map[int]float64, shiftNow, shiftPrev int) (map[int]float64, bool) {
	out := map[int]float64{}
	for i, n := range now {
		out[i>>shiftNow] += n
	}
	for i, n := range prev {
		out[i>>shiftPrev] -= n
	}
	for i, n := range out {
		if n < 0 {
			return nil, false
		}
		if n == 0 {
			delete(out, i)
		}
	}
	return out, true
}

// interval is a bucket (lo, hi]; lo == hi is a single value.
type interval struct{ lo, hi float64 }

// spread counts measurements by interval. The intervals may overlap: series
// with different bounds or scales add up in one spread.
type spread map[interval]float64

func (s spread) add(h histogram) {
	for i, n := range h.buckets {
		if n == 0 {
			continue
		}
		iv := interval{math.Inf(-1), math.Inf(1)}
		if i > 0 {
			iv.lo = h.bounds[i-1]
		}
		if i < len(h.bounds) {
			iv.hi = h.bounds[i]
		}
		s[iv] += n
	}
	if !h.exponential {
		return
	}
	if h.zero > 0 {
		s[interval{}] += h.zero
	}
	edge := func(i int) float64 {
		return math.Min(math.Exp2(math.Ldexp(float64(i), -h.scale)), math.MaxFloat64)
	}
	for i, n := range h.positive {
		s[interval{edge(i), edge(i + 1)}] += n
	}
	for i, n := range h.negative {
		s[interval{-edge(i + 1), -edge(i)}] += n
	}
}

// closed gives an open-ended bucket finite ends, as Prometheus does: the last
// one counts as its lower bound, the first one starts at 0 or, when it lies
// below 0, counts as its upper bound.
func (iv interval) closed() interval {
	switch {
	case math.IsInf(iv.hi, 1) && math.IsInf(iv.lo, -1):
		return interval{}
	case math.IsInf(iv.hi, 1):
		return interval{iv.lo, iv.lo}
	case math.IsInf(iv.lo, -1) && iv.hi > 0:
		return interval{0, iv.hi}
	case math.IsInf(iv.lo, -1):
		return interval{iv.hi, iv.hi}
	}
	return iv
}

// quantiles returns the values below which the shares qs (ascending) of the
// measurements lie, taking a bucket's measurements as evenly spread over it.
// Nothing measured: NaN.
func (s spread) quantiles(qs ...float64) []float64 {
	out := make([]float64, len(qs))
	for i := range out {
		out[i] = math.NaN()
	}
	single := map[float64]float64{}  // measurements at an edge
	density := map[float64]float64{} // change of measurements per unit at an edge
	var total float64
	for iv, n := range s {
		iv = iv.closed()
		total += n
		if iv.lo == iv.hi {
			single[iv.lo] += n
			continue
		}
		density[iv.lo] += n / (iv.hi - iv.lo)
		density[iv.hi] -= n / (iv.hi - iv.lo)
	}
	if total == 0 {
		return out
	}
	edges := make([]float64, 0, len(single)+len(density))
	for x := range single {
		edges = append(edges, x)
	}
	for x := range density {
		if _, ok := single[x]; !ok {
			edges = append(edges, x)
		}
	}
	sort.Float64s(edges)

	seen, slope, next := 0.0, 0.0, 0
	const slack = 1e-9 // the sums are rounded
	for i, x := range edges {
		seen += single[x]
		for next < len(qs) && qs[next]*total <= seen+slack*total {
			out[next] = x
			next++
		}
		slope += density[x]
		if i+1 == len(edges) {
			break
		}
		width := edges[i+1] - x
		inside := math.Max(slope, 0) * width
		for next < len(qs) && inside > 0 && qs[next]*total <= seen+inside {
			out[next] = x + (qs[next]*total-seen)/inside*width
			next++
		}
		seen += inside
	}
	for ; next < len(qs); next++ {
		out[next] = edges[len(edges)-1]
	}
	return out
}

// into counts the measurements per bucket of bounds (as in OpenTelemetry: one
// bucket more than bounds, the upper bound belongs to its bucket).
func (s spread) into(bounds []float64) []float64 {
	out := make([]float64, len(bounds)+1)
	for iv, n := range s {
		switch {
		case math.IsInf(iv.hi, 1) && !math.IsInf(iv.lo, -1):
			out[sort.Search(len(bounds), func(i int) bool { return bounds[i] > iv.lo })] += n
			continue
		case math.IsInf(iv.lo, -1) || iv.lo == iv.hi:
			out[sort.SearchFloat64s(bounds, iv.closed().hi)] += n
			continue
		}
		lo := iv.lo
		for i := sort.Search(len(bounds), func(i int) bool { return bounds[i] > iv.lo }); i <= len(bounds) && lo < iv.hi; i++ {
			hi := iv.hi
			if i < len(bounds) {
				hi = math.Min(hi, bounds[i])
			}
			out[i] += n * (hi - lo) / (iv.hi - iv.lo)
			lo = hi
		}
	}
	for i := range out {
		out[i] = math.Round(out[i]*1000) / 1000
	}
	return out
}

const heatmapBuckets = 20

// heatmapBounds are the bounds a heatmap of these spreads is drawn with, when
// the points do not share their own: equal steps, or equal ratios when the
// values span orders of magnitude.
func heatmapBounds(spreads []spread) []float64 {
	lowest, highest := math.Inf(1), math.Inf(-1)
	for _, s := range spreads {
		for iv := range s {
			iv = iv.closed()
			lowest, highest = math.Min(lowest, iv.lo), math.Max(highest, iv.hi)
		}
	}
	if lowest > highest {
		return []float64{}
	}
	if lowest == highest {
		return []float64{lowest}
	}
	out := make([]float64, heatmapBuckets)
	for i := range out {
		share := float64(i+1) / heatmapBuckets
		if lowest > 0 && highest/lowest > 50 {
			out[i] = lowest * math.Pow(highest/lowest, share)
		} else {
			out[i] = lowest + (highest-lowest)*share
		}
	}
	out[heatmapBuckets-1] = highest
	return out
}
