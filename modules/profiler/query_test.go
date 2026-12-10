package profiler

import "testing"

// Each call-graph metric reads its own percentage: a counts-only profile
// opens the graph by ct, and with ct falling back to CPU (0 %) every node
// was cut by the threshold (frontend#429).
func TestGetEdgePercent(t *testing.T) {
	e := &EdgeRow{Percents: Percentages{CPU: 1, WallTime: 2, Calls: 3, Memory: 4, PeakMem: 5}}
	for _, tt := range []struct {
		metric string
		want   float64
	}{
		{"cpu", 1}, {"wt", 2}, {"ct", 3}, {"mu", 4}, {"pmu", 5}, {"", 1}, {"unknown", 1},
	} {
		if got := GetEdgePercent(e, tt.metric); got != tt.want {
			t.Errorf("GetEdgePercent(%q) = %v, want %v", tt.metric, got, tt.want)
		}
	}
}
