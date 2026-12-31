package sentry

import (
	"encoding/json"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/buggregator/server/v2/internal/event"
	"github.com/buggregator/server/v2/internal/phpjson"
	"github.com/buggregator/server/v2/modules/profiler"
)

// sentryProfile is a Sentry "profile" envelope item, format v1 (sampled):
// sentry-php sends it with Excimer, in the envelope of its transaction.
// Stacks list frame indexes leaf first.
type sentryProfile struct {
	EventID     string             `json:"event_id"`
	Platform    string             `json:"platform"`
	Release     string             `json:"release"`
	Environment string             `json:"environment"`
	Timestamp   string             `json:"timestamp"`
	Transaction profileTransaction `json:"transaction"`
	Profile     struct {
		Frames []struct {
			Function string `json:"function"`
			Filename string `json:"filename"`
			AbsPath  string `json:"abs_path"`
			Lineno   int    `json:"lineno"`
		} `json:"frames"`
		Stacks  [][]int `json:"stacks"`
		Samples []struct {
			StackID  int        `json:"stack_id"`
			ThreadID flexString `json:"thread_id"`
			Elapsed  flexString `json:"elapsed_since_start_ns"`
		} `json:"samples"`
	} `json:"profile"`
}

type profileTransaction struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	TraceID        string     `json:"trace_id"`
	ActiveThreadID flexString `json:"active_thread_id"`
}

// UnmarshalJSON takes [] (an empty PHP array) as no transaction.
func (t *profileTransaction) UnmarshalJSON(data []byte) error {
	type plain profileTransaction
	return phpjson.Unmarshal(data, (*plain)(t))
}

// flexString takes a JSON string or number as its text: SDKs send
// thread_id and elapsed_since_start_ns either way.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*f = flexString(s)
		return nil
	}
	*f = flexString(strings.TrimSpace(string(b)))
	return nil
}

// profileSample is one sample: its stack (root first) and how long it
// stands for, in nanoseconds.
type profileSample struct {
	stack  []string
	weight int64
}

// sampledProfile turns the samples into XHProf edges ("parent==>child")
// with wall time only: an edge's wt is the time of the samples it is on (µs),
// its ct the number of those samples. main() is the root: wt the whole
// profile, ct every sample. A function repeated in one stack is named by
// its recursion level, as XHProf does (fn, fn@1, fn@2…). The period is the
// mean interval between samples; fewer than two samples make no profile.
func (p *sentryProfile) sampledProfile() (edges map[string]profiler.Metrics, samples int, periodNS int64) {
	type timed struct {
		stack   int
		elapsed int64
	}
	var ts []timed
	thread := p.Transaction.ActiveThreadID
	for _, s := range p.Profile.Samples {
		if thread != "" && s.ThreadID != "" && s.ThreadID != thread {
			continue
		}
		e, err := strconv.ParseInt(string(s.Elapsed), 10, 64)
		if err != nil || s.StackID < 0 || s.StackID >= len(p.Profile.Stacks) {
			continue
		}
		ts = append(ts, timed{s.StackID, e})
	}
	if len(ts) < 2 {
		return nil, 0, 0
	}
	sort.SliceStable(ts, func(i, j int) bool { return ts[i].elapsed < ts[j].elapsed })
	periodNS = (ts[len(ts)-1].elapsed - ts[0].elapsed) / int64(len(ts)-1)

	list := make([]profileSample, len(ts))
	for i, s := range ts {
		w := periodNS
		if i+1 < len(ts) {
			w = ts[i+1].elapsed - s.elapsed
		}
		list[i] = profileSample{stack: p.stackNames(p.Profile.Stacks[s.stack]), weight: w}
	}
	return sampleEdges(list), len(list), periodNS
}

// stackNames gives the function names of a leaf-first stack, root first.
func (p *sentryProfile) stackNames(frames []int) []string {
	out := make([]string, 0, len(frames))
	for i := len(frames) - 1; i >= 0; i-- {
		idx := frames[i]
		if idx < 0 || idx >= len(p.Profile.Frames) {
			continue
		}
		f := p.Profile.Frames[idx]
		name := f.Function
		if name == "" {
			file := f.Filename
			if file == "" {
				file = f.AbsPath
			}
			name = file + ":" + strconv.Itoa(f.Lineno)
		}
		out = append(out, name)
	}
	return out
}

// sampleEdges sums samples into XHProf edges; see sampledProfile.
func sampleEdges(samples []profileSample) map[string]profiler.Metrics {
	wtNS := map[string]int64{}
	ct := map[string]int64{}
	var total int64
	for _, s := range samples {
		total += s.weight
		levels := map[string]int{}
		parent := "main()"
		for _, fn := range s.stack {
			name := fn
			if n := levels[fn]; n > 0 {
				name = fn + "@" + strconv.Itoa(n)
			}
			levels[fn]++
			key := parent + "==>" + name
			wtNS[key] += s.weight
			ct[key]++
			parent = name
		}
	}
	edges := make(map[string]profiler.Metrics, len(wtNS)+1)
	edges["main()"] = profiler.Metrics{WallTime: total / 1000, Calls: int64(len(samples))}
	for key, ns := range wtNS {
		edges[key] = profiler.Metrics{WallTime: ns / 1000, Calls: ct[key]}
	}
	return edges
}

// linkProfile names the profiler event on its transaction row, so the
// trace links to it. The transaction comes in the same envelope, stored
// already.
func (h *handler) linkProfile(ev *event.Incoming) {
	var p struct {
		TransactionID string `json:"transaction_id"`
	}
	if h.db == nil || json.Unmarshal(ev.Payload, &p) != nil || p.TransactionID == "" {
		return
	}
	if _, err := h.db.Exec(`UPDATE sentry_transactions SET profile_uuid = ? WHERE event_id = ?`, ev.UUID, p.TransactionID); err != nil {
		slog.Warn("sentry: failed to link profile to its transaction", "err", err)
	}
}

// profileEvent converts a Sentry profile item into a "profiler" event. It
// returns nil when the item is not a sampled profile with two samples or
// more.
func profileEvent(payload []byte, project string) *event.Incoming {
	var p sentryProfile
	if err := json.Unmarshal(payload, &p); err != nil {
		slog.Warn("sentry: failed to parse profile", "err", err)
		return nil
	}
	edges, samples, period := p.sampledProfile()
	if edges == nil {
		return nil
	}
	peaks, processed := profiler.Process(&profiler.IncomingProfile{Profile: edges, Sampled: true})

	var date int64
	if t, err := time.Parse(time.RFC3339Nano, p.Timestamp); err == nil {
		date = t.Unix()
	} else {
		date = time.Now().Unix()
	}
	tags := map[string]any{
		"sentry.trace_id":       p.Transaction.TraceID,
		"sentry.transaction_id": p.Transaction.ID,
	}
	for k, v := range map[string]string{"environment": p.Environment, "release": p.Release, "platform": p.Platform} {
		if v != "" {
			tags[k] = v
		}
	}
	name := p.Transaction.Name
	if strings.TrimSpace(name) == "" {
		name = "sentry profile"
	}

	uuid := event.GenerateUUID()
	b, _ := json.Marshal(map[string]any{
		"profile_uuid":   uuid,
		"app_name":       name,
		"hostname":       "",
		"date":           date,
		"tags":           tags,
		"peaks":          peaks,
		"edges":          processed,
		"total_edges":    len(processed),
		"source":         "sentry",
		"sampled":        true,
		"period_ns":      period,
		"samples":        samples,
		"trace_id":       p.Transaction.TraceID,
		"transaction_id": p.Transaction.ID,
		"transaction":    p.Transaction.Name,
	})
	return &event.Incoming{UUID: uuid, Type: "profiler", Payload: b, Project: project}
}
