package sentry

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/buggregator/server/v2/modules/profiler"
)

// The sentry-php 4.39 recording (Excimer): a transaction and its profile in
// one envelope become a profiler event, linked from the trace.
func TestSDKFixture_PHPProfile(t *testing.T) {
	db, _ := clearTestDB(t) // with the core events table
	h := &handler{db: db, profiles: true}
	inc, err := h.Handle(sdkFixtures(t, "profile-php")["01-transaction-profile.json"].request(t))
	if err != nil {
		t.Fatal(err)
	}
	if inc == nil || inc.Type != "profiler" {
		t.Fatalf("want a profiler event, got %+v", inc)
	}
	var p struct {
		ProfileUUID   string                   `json:"profile_uuid"`
		AppName       string                   `json:"app_name"`
		Source        string                   `json:"source"`
		Sampled       bool                     `json:"sampled"`
		PeriodNS      int64                    `json:"period_ns"`
		Samples       int                      `json:"samples"`
		TraceID       string                   `json:"trace_id"`
		TransactionID string                   `json:"transaction_id"`
		Transaction   string                   `json:"transaction"`
		Tags          map[string]string        `json:"tags"`
		Peaks         profiler.Metrics         `json:"peaks"`
		Edges         map[string]profiler.Edge `json:"edges"`
	}
	if err := json.Unmarshal(inc.Payload, &p); err != nil {
		t.Fatal(err)
	}
	const traceID, txID = "66a71c16b1df4c9eb325b23c14e80243", "c071a06fa18d443b8485d1c1e406e715"
	if p.ProfileUUID != inc.UUID || p.Source != "sentry" || !p.Sampled || p.Samples != 9 ||
		p.TraceID != traceID || p.TransactionID != txID || p.Transaction != "GET /report" || p.AppName != "GET /report" {
		t.Errorf("payload = %+v", p)
	}
	if p.PeriodNS < 5e6 || p.PeriodNS > 20e6 {
		t.Errorf("period_ns = %d, want about 10ms", p.PeriodNS)
	}
	if p.Tags["sentry.trace_id"] != traceID || p.Tags["environment"] != "local" || p.Tags["release"] != "1.0.0" || p.Tags["platform"] != "php" {
		t.Errorf("tags = %v", p.Tags)
	}
	if p.Peaks.Calls != 9 || p.Peaks.WallTime <= 0 {
		t.Errorf("peaks = %+v", p.Peaks)
	}
	callees := map[string]bool{}
	for _, e := range p.Edges {
		callees[e.Callee] = true
		if e.Cost.WallTime > p.Peaks.WallTime {
			t.Errorf("edge %s wt %d over the total %d", e.Callee, e.Cost.WallTime, p.Peaks.WallTime)
		}
	}
	for _, fn := range []string{"main()", "/t.php", "handleRequest", "fib", "fib@1", "hashWork", "sortWork"} {
		if !callees[fn] {
			t.Errorf("no node %q in %v", fn, callees)
		}
	}

	// The transaction is stored as before and links to the profile while
	// its event exists.
	r := httptest.NewRequest("GET", "/api/sentry/traces/"+traceID, nil)
	profileOf := func() *string {
		res, _, err := traceDetail(db, r, traceID)
		if err != nil {
			t.Fatal(err)
		}
		return res["transaction"].(map[string]any)["profile_uuid"].(*string)
	}
	if got := profileOf(); got != nil {
		t.Errorf("profile_uuid before the event is stored = %q, want nil", *got)
	}
	if _, err := db.Exec(`INSERT INTO events (uuid, type, payload, timestamp, project, is_pinned) VALUES (?, 'profiler', '{}', '1', 'default', 0)`, inc.UUID); err != nil {
		t.Fatal(err)
	}
	if got := profileOf(); got == nil || *got != inc.UUID {
		t.Errorf("profile_uuid = %v, want %s", got, inc.UUID)
	}
}

// Without the profiler module the profile is dropped as before.
func TestProfile_ProfilerOff(t *testing.T) {
	db := setupTestDB(t)
	h := &handler{db: db}
	inc, err := h.Handle(sdkFixtures(t, "profile-php")["01-transaction-profile.json"].request(t))
	if err != nil || inc != nil {
		t.Fatalf("got %+v, %v; want no event", inc, err)
	}
}

func TestSampledProfile(t *testing.T) {
	// Frames: 0 main.php, 1 a, 2 b. Stacks are leaf first.
	const frames = `"frames":[{"function":"main.php"},{"function":"a"},{"filename":"lib.php","lineno":7}]`
	for _, tc := range []struct {
		name     string
		profile  string
		want     map[string]profiler.Metrics
		samples  int
		periodNS int64
	}{
		{
			name: "weights from the next sample, last one the mean",
			profile: `{` + frames + `,"stacks":[[1,0],[2,1,0]],"samples":[
				{"stack_id":0,"thread_id":"0","elapsed_since_start_ns":1000000},
				{"stack_id":1,"thread_id":"0","elapsed_since_start_ns":4000000},
				{"stack_id":1,"thread_id":"0","elapsed_since_start_ns":5000000}]}`,
			want: map[string]profiler.Metrics{
				"main()":            {WallTime: 6000, Calls: 3},
				"main()==>main.php": {WallTime: 6000, Calls: 3},
				"main.php==>a":      {WallTime: 6000, Calls: 3},
				"a==>lib.php:7":     {WallTime: 3000, Calls: 2},
			},
			samples: 3, periodNS: 2000000,
		},
		{
			name: "recursion levels, elapsed as strings, out of order",
			profile: `{` + frames + `,"stacks":[[1,1,1,0]],"samples":[
				{"stack_id":0,"thread_id":0,"elapsed_since_start_ns":"20"},
				{"stack_id":0,"thread_id":0,"elapsed_since_start_ns":"10000"}]}`,
			want: map[string]profiler.Metrics{
				"main()":            {WallTime: 19, Calls: 2},
				"main()==>main.php": {WallTime: 19, Calls: 2},
				"main.php==>a":      {WallTime: 19, Calls: 2},
				"a==>a@1":           {WallTime: 19, Calls: 2},
				"a@1==>a@2":         {WallTime: 19, Calls: 2},
			},
			samples: 2, periodNS: 9980,
		},
		{
			name:    "one sample is no profile",
			profile: `{` + frames + `,"stacks":[[1,0]],"samples":[{"stack_id":0,"elapsed_since_start_ns":5}]}`,
		},
		{
			name: "other threads and bad stacks are skipped",
			profile: `{` + frames + `,"stacks":[[1,0]],"samples":[
				{"stack_id":0,"thread_id":"1","elapsed_since_start_ns":0},
				{"stack_id":7,"thread_id":"0","elapsed_since_start_ns":1000},
				{"stack_id":0,"thread_id":"0","elapsed_since_start_ns":2000}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p sentryProfile
			raw := `{"transaction":{"active_thread_id":"0"},"profile":` + tc.profile + `}`
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				t.Fatal(err)
			}
			edges, samples, period := p.sampledProfile()
			if !reflect.DeepEqual(edges, tc.want) && !(len(edges) == 0 && len(tc.want) == 0) {
				t.Errorf("edges = %v\nwant %v", edges, tc.want)
			}
			if samples != tc.samples || period != tc.periodNS {
				t.Errorf("samples, period = %d, %d; want %d, %d", samples, period, tc.samples, tc.periodNS)
			}
		})
	}
}
