package sentry

import (
	"database/sql"
	"encoding/json"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// metricSeries tells which points belong together: one attribute set of one
// process. A running total can only be compared with the same series before.
type metricSeries struct {
	Attributes  map[string]any `json:"attributes,omitempty"`
	Resource    any            `json:"resource,omitempty"`
	Scope       any            `json:"scope,omitempty"`
	Temporality string         `json:"temporality,omitempty"`
	Buckets     bool           `json:"buckets,omitempty"`
}

// otlpPointKeys are the attributes the OTLP mapper adds to a point. Others that
// start with "otel." are the sender's own (otel.component.name).
var otlpPointKeys = map[string]bool{
	"otel.temporality": true, "otel.resource": true, "otel.scope": true, "otel.value": true,
	"otel.count": true, "otel.sum": true, "otel.min": true, "otel.max": true,
	"otel.bucket_bounds": true, "otel.bucket_counts": true, "otel.quantiles": true,
	"otel.scale": true, "otel.zero_count": true, "otel.positive": true, "otel.negative": true,
}

// newMetricSeries takes the series out of a point's stored attributes. Typed
// Sentry attributes ({"value": …, "type": …}) become plain values.
func newMetricSeries(attributes map[string]any, source string) metricSeries {
	s := metricSeries{Attributes: map[string]any{}}
	otel := source == sourceOTel
	if otel {
		s.Temporality, _ = attributes["otel.temporality"].(string)
		s.Resource, s.Scope = attributes["otel.resource"], attributes["otel.scope"]
		_, explicit := attributes["otel.bucket_bounds"]
		_, exponential := attributes["otel.scale"]
		s.Buckets = explicit || exponential
	}
	for k, v := range attributes {
		if otel && otlpPointKeys[k] {
			continue
		}
		if typed, ok := v.(map[string]any); ok && !otel {
			if _, ok := typed["type"]; ok {
				v = typed["value"]
			}
		}
		s.Attributes[k] = v
	}
	return s
}

// key is the series as stored: JSON with sorted keys, equal for equal series.
func (s metricSeries) key() string {
	b, _ := json.Marshal(s)
	return string(b)
}

// label is an attribute as text; "" when the series does not have it.
func (s metricSeries) label(key string) string {
	switch v := s.Attributes[key].(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// seriesReader reads the series of rows, each distinct text once. A row stored
// before the series column (stored == false) gives its attributes instead.
type seriesReader map[seriesText]*readSeries

type seriesText struct{ text, source string }

type readSeries struct {
	metricSeries
	id, process string
}

func (sr seriesReader) read(text string, stored bool, source string) *readSeries {
	key := seriesText{text, source}
	if s, ok := sr[key]; ok {
		return s
	}
	s := &readSeries{id: text}
	// Numbers stay text: a float64 would make large ids equal.
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if stored {
		_ = decoder.Decode(&s.metricSeries)
	} else {
		var attributes map[string]any
		_ = decoder.Decode(&attributes)
		s.metricSeries = newMetricSeries(attributes, source)
		s.id = s.key()
	}
	process, _ := json.Marshal(s.Resource)
	s.process = string(process)
	sr[key] = s
	return s
}

// metricID is what one chart shows.
type metricID struct{ name, kind, unit, source string }

func (m metricID) less(o metricID) bool {
	for _, p := range [][2]string{{m.name, o.name}, {m.kind, o.kind}, {m.unit, o.unit}} {
		if p[0] != p[1] {
			return p[0] < p[1]
		}
	}
	return m.source < o.source
}

// metricPoint is a stored row, metricStream the rows of one series in time order.
type metricPoint struct {
	at    time.Time
	value float64
	attrs string // a distribution from OpenTelemetry only
}

type metricStream struct {
	*readSeries
	service, project string
	start            string // of the running total, when the SDK told
	points           []metricPoint
	base             float64 // gauge from changes: the level before the first point
}

func (s *metricStream) sameProcess() string {
	return s.project + "\x00" + s.service + "\x00" + s.process
}
func (s *metricStream) sameSeries() string { return s.project + "\x00" + s.service + "\x00" + s.id }

// runningTotal: the points of the stream are totals since its process started.
// OpenTelemetry says so per metric, and does by default; Sentry sends single
// measurements.
func (s *metricStream) runningTotal(source string) bool {
	return source == sourceOTel && s.Temporality != "delta"
}

type chartExemplar struct {
	T       int64   `json:"t"`
	Value   float64 `json:"value"`
	TraceID string  `json:"trace_id"`
	SpanID  string  `json:"span_id"`
	Label   string  `json:"label"`
	at      time.Time
}

// metricData is everything read for one chart.
type metricData struct {
	id        metricID
	streams   map[string]*metricStream
	exemplars []chartExemplar
}

func (m *metricData) stream(series *readSeries, service, project, start string) *metricStream {
	key := project + "\x00" + service + "\x00" + series.id + "\x00" + start
	s := m.streams[key]
	if s == nil {
		s = &metricStream{readSeries: series, service: service, project: project, start: start}
		m.streams[key] = s
	}
	return s
}

// chartNumbers are the values of one line; NaN goes out as null: no data.
type chartNumbers []float64

func (n chartNumbers) MarshalJSON() ([]byte, error) {
	b := []byte{'['}
	for i, v := range n {
		if i > 0 {
			b = append(b, ',')
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			b = append(b, "null"...)
		} else {
			b = strconv.AppendFloat(b, v, 'f', -1, 64)
		}
	}
	return append(b, ']'), nil
}

func emptyNumbers(n int) chartNumbers {
	out := make(chartNumbers, n)
	for i := range out {
		out[i] = math.NaN()
	}
	return out
}

// chartSteps are the step sizes the server picks from, in seconds.
var chartSteps = []int64{1, 2, 5, 10, 15, 30, 60, 120, 300, 600, 900, 1800, 3600, 7200, 10800, 21600, 43200, 86400, 7 * 86400, 30 * 86400}

func chartStepFor(seconds float64) int64 {
	for _, s := range chartSteps {
		if float64(s) >= seconds {
			return s
		}
	}
	return int64(math.Ceil(seconds/86400)) * 86400
}

const (
	chartTargetSteps = 120
	chartMaxSteps    = 1440
)

// chartGrid cuts the period into steps, aligned to the step.
type chartGrid struct {
	from, step int64
	n          int
	partial    bool // the last step reaches past the end of the period
}

func newChartGrid(from, to time.Time, step int64) chartGrid {
	if wide := to.Sub(from).Seconds() / chartMaxSteps; float64(step) < wide {
		step = chartStepFor(wide)
	}
	g := chartGrid{from: from.Unix() / step * step, step: step}
	span := to.Unix() - g.from
	g.n = max(int((span+step-1)/step), 1)
	g.partial = span%step != 0
	return g
}

// index is the step of a moment; false outside of the period. The second the
// period ends with belongs to it.
func (g chartGrid) index(t time.Time) (int, bool) {
	since := t.Unix() - g.from
	i := int(since / g.step)
	if since == int64(g.n)*g.step {
		i = g.n - 1
	}
	return i, since >= 0 && i < g.n
}

// interval is how often the points of a metric arrive (the median), in
// seconds; 0 when unknown or sent only when something happens.
func (m *metricData) interval() float64 {
	if m.id.source != sourceOTel {
		return 0
	}
	var gaps []float64
	for _, s := range m.streams {
		for i := 1; i < len(s.points); i++ {
			if gap := s.points[i].at.Sub(s.points[i-1].at).Seconds(); gap > 0 {
				gaps = append(gaps, gap)
			}
		}
	}
	if len(gaps) == 0 {
		return 0
	}
	sort.Float64s(gaps)
	// The clock of an export is never exact: 15.002 s is 15 s.
	return math.Round(gaps[len(gaps)/2]*10) / 10
}

// increases calls add with what each point of a stream added to its series.
//
// A running total is compared with the point before. A total that went down
// was restarted and counts from zero, and so does the first point of a stream
// that is known to be new (fresh). Otherwise the first total has an unknown
// past and adds nothing, so a chart does not open with a spike. For a point
// that follows a restart add gets the time of the point before it.
func (s *metricStream) increases(m metricID, seen firstSeen, add func(p metricPoint, d histogram, quantiles map[string]any, before time.Time)) {
	read := func(p metricPoint) (histogram, map[string]any) {
		if p.attrs != "" {
			if h, quantiles, ok := readHistogram(p.attrs); ok {
				return h, quantiles
			}
		}
		if m.kind == metricCounter {
			return histogram{count: p.value, sum: p.value, hasSum: true}, nil
		}
		return histogram{count: 1, sum: p.value, hasSum: true}, nil
	}
	if !s.runningTotal(m.source) {
		for _, p := range s.points {
			d, quantiles := read(p)
			add(p, d, quantiles, time.Time{})
		}
		return
	}
	var prev histogram
	for i, p := range s.points {
		now, quantiles := read(p)
		if i == 0 {
			if seen.fresh(s) {
				add(p, now, quantiles, time.Time{})
			} else {
				add(p, histogram{}, quantiles, time.Time{})
			}
		} else {
			d, continues := now.since(prev)
			var before time.Time
			if !continues {
				before = s.points[i-1].at
			}
			add(p, d, quantiles, before)
		}
		prev = now
	}
}

// firstSeen is when each process reported first, by its name and, apart, by
// its name and the start of its totals: two workers may share a name.
type firstSeen map[string]time.Time

func (f firstSeen) add(s *metricStream) {
	at := s.points[0].at
	for _, key := range []string{s.sameProcess(), s.sameProcess() + "\x00" + s.start} {
		if t, ok := f[key]; !ok || at.Before(t) {
			f[key] = at
		}
	}
}

// fresh tells whether the first total of a stream was counted whole while
// Buggregator listened: the process has just started, or started after its
// name was first seen, or already reported other series.
func (f firstSeen) fresh(s *metricStream) bool {
	at, start := s.points[0].at, parseTS(s.start)
	if !start.IsZero() && (at.Sub(start) <= 2*time.Minute || start.After(f[s.sameProcess()])) {
		return true
	}
	return at.Sub(f[s.sameProcess()+"\x00"+s.start]) >= time.Second
}

// restarts are the gaps the restarts of each process lie in, one per series.
type restarts map[string][][2]time.Time

func (r restarts) add(s *metricStream, before, at time.Time) {
	r[s.sameProcess()] = append(r[s.sameProcess()], [2]time.Time{before, at})
}

// times gives one time per restart: a process restarts all its series at once,
// but a rare one (status=error) shows it only with its next point.
func (r restarts) times() []int64 {
	out := []int64{}
	for _, gaps := range r {
		slices.SortFunc(gaps, func(a, b [2]time.Time) int { return a[1].Compare(b[1]) })
		var last time.Time
		for _, gap := range gaps {
			if last.IsZero() || !gap[0].Before(last) {
				last = gap[1]
				out = append(out, last.Unix())
			}
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return out[max(0, len(out)-maxChartRestarts):]
}

// chartCell collects the points of one line in one step.
type chartCell struct {
	points                int
	count, sum            float64
	noSum                 bool
	values                spread
	lowest, highest, last float64
	lastAt                time.Time
	quantiles             map[string]any
}

func (c *chartCell) gauge(at time.Time, v float64) {
	if c.points == 0 || v < c.lowest {
		c.lowest = v
	}
	if c.points == 0 || v > c.highest {
		c.highest = v
	}
	if c.points == 0 || !at.Before(c.lastAt) {
		c.last, c.lastAt = v, at
	}
	c.points++
	c.sum += v
}

// chartCells are the steps that have points: a split by a user id makes many
// lines with few points each.
type chartCells map[int]*chartCell

func (cc chartCells) at(i int) *chartCell {
	c := cc[i]
	if c == nil {
		c = &chartCell{}
		cc[i] = c
	}
	return c
}

// chartLine is one line of a chart: the series with one value of the split.
type chartLine struct {
	label  string
	other  bool
	cells  chartCells
	series map[string]bool
	weight float64
	// Up-down counters add up over their series, plain gauges do not.
	added  chartCells
	levels []*metricStream // sent as changes
}

// chartQuery is what a request asks of every metric.
type chartQuery struct {
	from, to time.Time
	step     int64 // 0: chosen here
	by       string
	limit    int
	// Not a part of the SQL: whether a series is new is told from the other
	// series of its process.
	attributes map[string]string
	buckets    bool
}

func (q chartQuery) label(s *metricStream) string {
	switch q.by {
	case "":
		return ""
	case "service":
		return s.service
	}
	return s.label(q.by)
}

func (q chartQuery) matches(s *metricStream) bool {
	for key, value := range q.attributes {
		if _, ok := s.Attributes[key]; !ok || s.label(key) != value {
			return false
		}
	}
	return true
}

const (
	maxChartExemplars = 100
	maxChartRestarts  = 100
)

// chart computes the reply for one metric.
func (m *metricData) chart(q chartQuery) map[string]any {
	step := q.step
	if step == 0 {
		// Two exports a step at least: with fewer, the jitter of the export
		// puts none in one step and two in the next.
		step = chartStepFor(math.Max(q.to.Sub(q.from).Seconds()/chartTargetSteps, 2*m.interval()))
	}
	g := newChartGrid(q.from, q.to, step)

	streams := make([]*metricStream, 0, len(m.streams))
	seenFirst := firstSeen{}
	var quiet []*metricStream // nothing in the period, only a level from before
	for _, s := range m.streams {
		if len(s.points) == 0 {
			quiet = append(quiet, s)
			continue
		}
		slices.SortStableFunc(s.points, func(a, b metricPoint) int { return a.at.Compare(b.at) })
		streams = append(streams, s)
		seenFirst.add(s)
	}
	sort.Slice(streams, func(i, j int) bool {
		a, b := streams[i], streams[j]
		if c := a.points[0].at.Compare(b.points[0].at); c != 0 {
			return c < 0
		}
		return a.sameSeries()+a.start < b.sameSeries()+b.start
	})

	lines := map[string]*chartLine{}
	resets := restarts{}
	lastSeen := map[string]time.Time{}
	var bounds []float64
	sharedBounds := true
	for _, s := range streams {
		if !q.matches(s) {
			continue
		}
		label := q.label(s)
		line := lines[label]
		if line == nil {
			line = &chartLine{label: label, cells: chartCells{}, series: map[string]bool{}}
			lines[label] = line
		}
		line.series[s.sameSeries()] = true
		if m.id.kind == metricGauge {
			line.addGauge(s, g)
			continue
		}
		// The same series under a later start: its process was restarted.
		if before, ok := lastSeen[s.sameSeries()]; ok && s.start != "" && parseTS(s.start).After(before) {
			if _, in := g.index(s.points[0].at); in {
				resets.add(s, before, s.points[0].at)
			}
		}
		if last := s.points[len(s.points)-1].at; last.After(lastSeen[s.sameSeries()]) {
			lastSeen[s.sameSeries()] = last
		}
		s.increases(m.id, seenFirst, func(p metricPoint, d histogram, quantiles map[string]any, before time.Time) {
			i, in := g.index(p.at)
			if !in {
				return
			}
			if !before.IsZero() {
				resets.add(s, before, p.at)
			}
			c := line.cells.at(i)
			c.points++
			c.count += d.count
			c.sum += d.sum
			c.noSum = c.noSum || d.count > 0 && !d.hasSum
			c.quantiles = quantiles
			line.weight += d.count
			if m.id.kind != metricDistribution || d.count == 0 {
				return
			}
			if c.values == nil {
				c.values = spread{}
			}
			if m.id.source != sourceOTel {
				c.values[interval{p.value, p.value}] += d.count
				sharedBounds = false
				return
			}
			c.values.add(d)
			if d.exponential || bounds != nil && !slices.Equal(bounds, d.bounds) {
				sharedBounds = false
			}
			bounds = d.bounds
		})
	}

	for _, s := range quiet {
		if line := lines[q.label(s)]; line != nil && q.matches(s) {
			line.addGauge(s, g)
		}
	}

	sorted := make([]*chartLine, 0, len(lines))
	for _, l := range lines {
		l.finishGauge(g)
		sorted = append(sorted, l)
	}
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].weight != sorted[j].weight {
			return sorted[i].weight > sorted[j].weight
		}
		return sorted[i].label < sorted[j].label
	})
	total := len(sorted)
	shown := map[string]bool{}
	if total > q.limit {
		rest := sorted[q.limit:]
		sorted = sorted[:q.limit]
		if m.id.kind == metricCounter {
			sorted = append(sorted, sumLines(rest))
		}
	}
	for _, l := range sorted {
		if !l.other {
			shown[l.label] = true
		}
	}

	if q.buckets && m.id.kind == metricDistribution && !sharedBounds {
		var spreads []spread
		for _, l := range sorted {
			for _, c := range l.cells {
				spreads = append(spreads, c.values)
			}
		}
		bounds = heatmapBounds(spreads)
	}
	if bounds == nil {
		bounds = []float64{}
	}
	series := make([]map[string]any, 0, len(sorted))
	for _, l := range sorted {
		out := l.stats(m.id.kind, g)
		if q.buckets && m.id.kind == metricDistribution {
			counts := make([]any, g.n)
			for i, c := range l.cells {
				counts[i] = c.values.into(bounds)
			}
			out["buckets"] = map[string]any{"bounds": bounds, "counts": counts}
		}
		series = append(series, out)
	}

	exemplars := []chartExemplar{}
	seen := map[chartExemplar]bool{}
	sort.Slice(m.exemplars, func(i, j int) bool { return m.exemplars[i].at.After(m.exemplars[j].at) })
	for _, e := range m.exemplars {
		// A running total repeats its exemplars with every export.
		if _, in := g.index(e.at); in && shown[e.Label] && !seen[e] && len(exemplars) < maxChartExemplars {
			seen[e] = true
			exemplars = append(exemplars, e)
		}
	}
	return map[string]any{
		"name": m.id.name, "type": m.id.kind, "unit": m.id.unit, "source": m.id.source,
		"from": g.from, "step": g.step, "steps": g.n, "partial": g.partial, "by": q.by,
		"series_total": total, "series": series, "resets": resets.times(), "exemplars": exemplars,
	}
}

func (l *chartLine) addGauge(s *metricStream, g chartGrid) {
	if s.Temporality == "delta" {
		l.levels = append(l.levels, s)
		return
	}
	cells := l.cells
	adds := s.Temporality != ""
	if adds {
		cells = chartCells{}
	}
	for _, p := range s.points {
		if i, in := g.index(p.at); in {
			cells.at(i).gauge(p.at, p.value)
		}
	}
	if adds {
		l.addLevels(cells)
	}
}

// addLevels adds one series of an up-down counter to the line.
func (l *chartLine) addLevels(cells chartCells) {
	if l.added == nil {
		l.added = chartCells{}
	}
	for i, c := range cells {
		sum := l.added.at(i)
		sum.sum += c.sum / float64(c.points)
		sum.lowest += c.lowest
		sum.highest += c.highest
		sum.last += c.last
		sum.points = 1
	}
}

// finishGauge adds the up-down counters sent as changes. A series is silent
// while nothing changes, so it keeps its level in every step of the line.
func (l *chartLine) finishGauge(g chartGrid) {
	if len(l.levels) > 0 {
		steps := map[int]bool{}
		for i := range l.added {
			steps[i] = true
		}
		for _, s := range l.levels {
			for _, p := range s.points {
				if i, in := g.index(p.at); in {
					steps[i] = true
				}
			}
		}
		order := make([]int, 0, len(steps))
		for i := range steps {
			order = append(order, i)
		}
		slices.Sort(order)
		for _, s := range l.levels {
			cells, level, next := chartCells{}, s.base, 0
			for _, i := range order {
				end := time.Unix(g.from+int64(i)*g.step, 0)
				for ; next < len(s.points) && s.points[next].at.Before(end); next++ {
					level += s.points[next].value
				}
				for ; next < len(s.points); next++ {
					if j, in := g.index(s.points[next].at); !in || j != i {
						break
					}
					level += s.points[next].value
					cells.at(i).gauge(s.points[next].at, level)
				}
				if cells[i] == nil {
					cells.at(i).gauge(end, level)
				}
			}
			l.addLevels(cells)
		}
	}
	if l.added != nil {
		l.cells = l.added
	}
	if l.weight != 0 {
		return
	}
	for _, c := range l.cells {
		l.weight = math.Max(l.weight, math.Max(math.Abs(c.highest), math.Abs(c.lowest)))
	}
}

func sumLines(lines []*chartLine) *chartLine {
	out := &chartLine{other: true, cells: chartCells{}}
	for _, l := range lines {
		for i, c := range l.cells {
			sum := out.cells.at(i)
			sum.points += c.points
			sum.count += c.count
		}
	}
	return out
}

func (l *chartLine) stats(kind string, g chartGrid) map[string]any {
	out := map[string]any{"label": l.label, "other": l.other}
	names := map[string][]string{
		metricGauge:        {"avg", "min", "max", "last"},
		metricDistribution: {"increase", "rate", "avg", "p50", "p95", "p99"},
	}[kind]
	if names == nil {
		names = []string{"increase", "rate"}
	}
	values := map[string]chartNumbers{}
	for _, name := range names {
		values[name] = emptyNumbers(g.n)
		out[name] = values[name]
	}
	for i, c := range l.cells {
		if kind == metricGauge {
			values["avg"][i], values["last"][i] = c.sum/float64(c.points), c.last
			values["min"][i], values["max"][i] = c.lowest, c.highest
			continue
		}
		values["increase"][i], values["rate"][i] = c.count, c.count/float64(g.step)
		if kind != metricDistribution || c.count == 0 {
			continue
		}
		if !c.noSum {
			values["avg"][i] = c.sum / c.count
		}
		if len(c.values) > 0 {
			q := c.values.quantiles(0.5, 0.95, 0.99)
			values["p50"][i], values["p95"][i], values["p99"][i] = q[0], q[1], q[2]
		} else if len(l.series) == 1 {
			// Quantiles of a Summary cannot be merged over series.
			for name, key := range map[string]string{"p50": "0.5", "p95": "0.95", "p99": "0.99"} {
				if v, ok := c.quantiles[key].(float64); ok {
					values[name][i] = v
				}
			}
		}
	}
	return out
}

// chartLookback is how far before the period points are read: the total before
// the first step is needed to tell what the step added.
const chartLookback = 15 * time.Minute

// loadMetrics reads the points of the metrics that match the conditions.
func loadMetrics(query func(string, ...any) (*sql.Rows, error), conditions []string, args []any, q chartQuery) ([]*metricData, error) {
	lower := ""
	if !q.from.IsZero() {
		step := time.Duration(max(q.step, chartStepFor(q.to.Sub(q.from).Seconds()/chartTargetSteps))) * time.Second
		lower = q.from.Add(-step - chartLookback).UTC().Format(isoSecond)
	}
	period := append(slices.Clone(conditions), "metric_ts >= ?", "metric_ts < ?")
	periodArgs := append(slices.Clone(args), lower, q.to.UTC().Add(time.Second).Format(isoSecond))
	rows, err := query(`SELECT name, type, COALESCE(unit, ''), source, COALESCE(service_name, ''), COALESCE(project_id, ''),
			COALESCE(series, attributes, ''), series IS NOT NULL, COALESCE(start_ts, ''), value, metric_ts,
			CASE WHEN type = 'distribution' AND source = 'otel' THEN COALESCE(attributes, '') ELSE '' END,
			COALESCE(trace_id, ''), COALESCE(span_id, ''), COALESCE(exemplars, '')
		FROM sentry_metrics`+whereOf(period), periodArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byID := map[metricID]*metricData{}
	reader := seriesReader{}
	changes := false // up-down counters sent as changes
	for rows.Next() {
		var id metricID
		var p metricPoint
		var service, project, text, start, ts, traceID, spanID, exemplars string
		var stored bool
		if err := rows.Scan(&id.name, &id.kind, &id.unit, &id.source, &service, &project, &text, &stored, &start, &p.value, &ts,
			&p.attrs, &traceID, &spanID, &exemplars); err != nil {
			return nil, err
		}
		if p.at = parseTS(ts); p.at.IsZero() {
			continue
		}
		m := byID[id]
		if m == nil {
			m = &metricData{id: id, streams: map[string]*metricStream{}}
			byID[id] = m
		}
		series := reader.read(text, stored, id.source)
		s := m.stream(series, service, project, start)
		changes = changes || id.kind == metricGauge && s.Temporality == "delta"
		s.points = append(s.points, p)

		if !q.matches(s) {
			continue
		}
		if traceID != "" {
			m.exemplars = append(m.exemplars, chartExemplar{Value: p.value, TraceID: traceID, SpanID: spanID, Label: q.label(s), at: p.at, T: p.at.Unix()})
		}
		if exemplars != "" {
			var list []MetricExemplar
			_ = json.Unmarshal([]byte(exemplars), &list)
			for _, e := range list {
				at := parseTS(e.TS)
				m.exemplars = append(m.exemplars, chartExemplar{Value: e.Value, TraceID: e.TraceID, SpanID: e.SpanID, Label: q.label(s), at: at, T: at.Unix()})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	if changes && lower != "" {
		if err := loadLevels(query, conditions, args, lower, byID, reader); err != nil {
			return nil, err
		}
	}

	out := make([]*metricData, 0, len(byID))
	for _, m := range byID {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id.less(out[j].id) })
	return out, nil
}

// loadLevels gives the up-down counters sent as changes their level at the
// time the points are read from: the sum of all the changes before. A series
// that has not changed since is added without points.
func loadLevels(query func(string, ...any) (*sql.Rows, error), conditions []string, args []any, before string, byID map[metricID]*metricData, reader seriesReader) error {
	conditions = append(slices.Clone(conditions), "type = 'gauge'", "source = 'otel'", "metric_ts < ?")
	rows, err := query(`SELECT name, COALESCE(unit, ''), COALESCE(service_name, ''), COALESCE(project_id, ''),
			COALESCE(series, attributes, ''), series IS NOT NULL, SUM(value)
		FROM sentry_metrics`+whereOf(conditions)+` GROUP BY 1, 2, 3, 4, 5, 6`, append(slices.Clone(args), before)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		id := metricID{kind: metricGauge, source: sourceOTel}
		var service, project, text string
		var stored bool
		var level float64
		if err := rows.Scan(&id.name, &id.unit, &service, &project, &text, &stored, &level); err != nil {
			return err
		}
		m, series := byID[id], reader.read(text, stored, id.source)
		if m == nil || series.Temporality != "delta" {
			continue
		}
		m.stream(series, service, project, "").base += level
	}
	return rows.Err()
}
