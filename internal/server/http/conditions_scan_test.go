package http_test

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func fillLogs(a *testingAPI, n int) {
	a.t.Helper()
	if testing.Short() {
		a.t.Skip("measures times; TestScan_Windows and TestScanLogs_HoldsNoQuery hold the rule")
	}
	pad := strings.Repeat("request finished in 12 ms path=/api/orders ", 1200) // 50 KB
	for i := 0; i < n; i++ {
		a.send("monolog", "shop", fmt.Sprintf(`{"message":"line %d","level_name":"INFO","channel":"app","context":{"pad":"%s"}}`, i, pad))
	}
}

// The in-memory database, the default one, has a single connection: an event
// must not wait for a list or a wait that checks the stored ones.
func TestConditions_ConditionsDoNotHoldIngest(t *testing.T) {
	a := newFullTestingAPI(t)
	fillLogs(a, 3000)
	for _, q := range [][]string{
		{"/api/events", "search", "nosuchword"},
		{"/api/events/wait", "type", "*", "match", "nosuch.word", "timeout", "5s"},
		{"/api/logs", "match", "nosuch.word"},
	} {
		done := make(chan struct{})
		go func() { defer close(done); a.get(q[0], q[1:]...) }()
		time.Sleep(100 * time.Millisecond)
		started := time.Now()
		a.send("sms", "x", `{"message":"m"}`)
		if d := time.Since(started); d > 500*time.Millisecond {
			t.Errorf("%v: storing an event took %v", q, d)
		}
		<-done
	}
}

// When the count takes the whole 5 s, a page of the oldest has 10 lines.
func TestConditions_LogsOldestGoesOn(t *testing.T) {
	a := newFullTestingAPI(t)
	fillLogs(a, 9000)
	_, body := a.get("/api/logs", "order", "oldest", "match", "^line", "limit", "100")
	if rows, _ := body["data"].([]any); len(rows) < 100 {
		t.Errorf("%d lines of 100 that match, meta %v", len(rows), body["meta"])
	}
}
