package http_test

import (
	"fmt"
	"testing"
	"time"
)

func TestAssertNoErrors_FalseOK(t *testing.T) {
	a := newFullTestingAPI(t)
	now := time.Now().Unix()
	for _, q := range [][]string{
		{"since", fmt.Sprint(now), "until", fmt.Sprint(now - 3600)},
		{"since", fmt.Sprint(now + 3600)},
		{"since", fmt.Sprint(now * 1_000_000)}, // microseconds
	} {
		if code, body := a.get("/api/assert/no-errors", q...); code != 400 {
			t.Errorf("window %v: %d %v, want 400", q, code, body)
		}
	}
	a.send("sentry", "s1", `{"level":"critical","message":"x"}`)
	a.send("monolog", "m1", `{"level":400,"channel":"app","message":"x"}`)
	a.send("monolog", "m2", `{"level_name":"CRITICAL","channel":"app","message":{"a":1}}`)
	for _, q := range [][]string{
		{"project", "s1"},
		{"project", "m1", "include", "monolog_error"},
		{"project", "m2", "include", "monolog_error"},
	} {
		if _, body := a.get("/api/assert/no-errors", q...); body["ok"] != false {
			t.Errorf("%v: %v, want ok=false", q, body)
		}
	}
}
