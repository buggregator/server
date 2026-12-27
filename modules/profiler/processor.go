package profiler

import (
	"math"
	"sort"
	"strconv"
	"strings"
)

// Process takes raw XHProf data and produces processed edges with diffs/percentages.
// The same data always gives the same edges: ids e1, e2… follow the call
// order from the roots, the calls of one function by name.
//
// peaks are the costs of main(), but Calls counts every call of the profile.
// Where counts already include the callees (samples, pprof objects), main()
// has them all and its count stays: such a profile says it is sampled, or its
// main() counts more than the one call XHProf gives it.
func Process(incoming *IncomingProfile) (peaks Metrics, edges map[string]Edge) {
	profile := incoming.Profile

	names := make([]string, 0, len(profile))
	var calls int64
	for name, values := range profile {
		names = append(names, name)
		calls += values.Calls
	}
	sort.Strings(names)

	// Extract peaks from main().
	if main, ok := profile["main()"]; ok {
		peaks = main
	}
	if !incoming.Sampled && peaks.Calls <= 1 {
		peaks.Calls = calls
	}

	// Calculate children sum per parent.
	childrenSum := make(map[string]Metrics)
	for name, values := range profile {
		parent, _ := splitEdgeName(name)
		if parent != nil {
			sum := childrenSum[*parent]
			sum.CPU += values.CPU
			sum.WallTime += values.WallTime
			sum.Memory += values.Memory
			sum.PeakMem += values.PeakMem
			sum.Calls += values.Calls
			childrenSum[*parent] = sum
		}
	}

	// Calculate diffs (exclusive = inclusive - children).
	rows := make([]EdgeRow, len(names))
	for i, name := range names {
		values := profile[name]
		caller, callee := splitEdgeName(name)
		children := childrenSum[callee]
		rows[i] = EdgeRow{
			Caller: caller,
			Callee: callee,
			Cost:   values,
			Diff: Diffs{
				WallTime: max64(0, values.WallTime-children.WallTime),
				CPU:      max64(0, values.CPU-children.CPU),
				Memory:   max64(0, values.Memory-children.Memory),
				PeakMem:  max64(0, values.PeakMem-children.PeakMem),
				Calls:    max64(0, values.Calls-children.Calls),
			},
		}
	}

	shares := shareTotals(rows, peaks)
	order, parents := callOrder(rows)
	edges = make(map[string]Edge, len(rows))
	ids := make([]string, len(rows))
	for n, i := range order {
		ids[i] = "e" + strconv.Itoa(n+1)
		e := rows[i]
		edge := Edge{
			ID:     ids[i],
			Caller: e.Caller,
			Callee: e.Callee,
			Cost:   e.Cost,
			Diff:   e.Diff,
			Percents: Percentages{
				WallTime: pct(e.Cost.WallTime, shares.WallTime),
				CPU:      pct(e.Cost.CPU, shares.CPU),
				Memory:   pct(e.Cost.Memory, shares.Memory),
				PeakMem:  pct(e.Cost.PeakMem, shares.PeakMem),
				Calls:    pct(e.Cost.Calls, shares.Calls),
			},
		}
		if p := parents[i]; p >= 0 {
			edge.Parent = &ids[p]
		}
		edges[ids[i]] = edge
	}

	return peaks, edges
}

// callOrder lists the edges breadth first from the roots, keeping the order
// of rows among the calls of one function. parents holds, per edge, the edge
// that first reached its caller, or -1. Edges no root leads to (a cycle) come
// last.
func callOrder(rows []EdgeRow) (order, parents []int) {
	callees := make(map[string]bool, len(rows))
	children := make(map[string][]int)
	for i, e := range rows {
		callees[e.Callee] = true
		if e.Caller != nil {
			children[*e.Caller] = append(children[*e.Caller], i)
		}
	}

	parents = make([]int, len(rows))
	placed := make([]bool, len(rows))
	expanded := make(map[string]bool, len(rows))
	order = make([]int, 0, len(rows))
	visit := func(root int) {
		if placed[root] {
			return
		}
		placed[root], parents[root] = true, -1
		for queue := []int{root}; len(queue) > 0; queue = queue[1:] {
			cur := queue[0]
			order = append(order, cur)
			callee := rows[cur].Callee
			if expanded[callee] {
				continue
			}
			expanded[callee] = true
			for _, c := range children[callee] {
				if !placed[c] {
					placed[c], parents[c] = true, cur
					queue = append(queue, c)
				}
			}
		}
	}
	for i, e := range rows {
		if e.Caller == nil {
			visit(i)
		}
	}
	for i, e := range rows {
		if e.Caller != nil && !callees[*e.Caller] {
			visit(i)
		}
	}
	for i := range rows {
		visit(i)
	}
	return order, parents
}

// shareTotals is what the shares (percents) are taken of: peaks, except for
// memory. main()'s memory is what was still held at its end, and functions
// that allocate and free again take many times that; their shares are of the
// net memory each function took itself, summed (what a function frees within
// itself XHProf does not show).
func shareTotals(edges []EdgeRow, peaks Metrics) Metrics {
	type memory struct {
		incl, children, excl int64
		called               bool // false: known as a caller only, no cost of its own
	}
	sum := func(of func(*EdgeRow) (cost, excl int64)) int64 {
		funcs := make(map[string]memory)
		for i := range edges {
			e := &edges[i]
			cost, excl := of(e)
			f := funcs[e.Callee]
			f.incl += cost
			f.excl += excl
			f.called = true
			funcs[e.Callee] = f
			if e.Caller != nil {
				c := funcs[*e.Caller]
				c.children += cost
				funcs[*e.Caller] = c
			}
		}
		var total, largest int64
		for _, f := range funcs {
			if !f.called {
				continue
			}
			total += max(0, f.incl-f.children, f.excl)
			largest = max(largest, f.incl)
		}
		return max(total, largest)
	}
	peaks.Memory = max(peaks.Memory, sum(func(e *EdgeRow) (int64, int64) { return e.Cost.Memory, e.Diff.Memory }))
	peaks.PeakMem = max(peaks.PeakMem, sum(func(e *EdgeRow) (int64, int64) { return e.Cost.PeakMem, e.Diff.PeakMem }))
	return peaks
}

func splitEdgeName(name string) (*string, string) {
	parts := strings.SplitN(name, "==>", 2)
	if len(parts) == 2 {
		return &parts[0], parts[1]
	}
	return nil, parts[0]
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func pct(value, peak int64) float64 {
	if peak <= 0 || value <= 0 {
		return 0
	}
	return math.Round(float64(value)/float64(peak)*100*1000) / 1000
}
