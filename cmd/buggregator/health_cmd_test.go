package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/buggregator/server/v2/internal/testport"
)

func TestHealthCommand(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			t.Errorf("asked %s", r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte("answer"))
	}))
	defer srv.Close()
	run := func(url string) (int, string) {
		var out, errOut bytes.Buffer
		code := healthCommand([]string{"--url", url + "/"}, &out, &errOut)
		return code, out.String() + errOut.String()
	}
	if code, out := run(srv.URL); code != 0 || !strings.Contains(out, "answer") {
		t.Errorf("healthy: exit %d, %s", code, out)
	}
	status = http.StatusServiceUnavailable
	if code, out := run(srv.URL); code != 1 || !strings.Contains(out, "answer") {
		t.Errorf("unhealthy: exit %d, %s", code, out)
	}
	if code, _ := run("http://" + testport.Nobody); code != 1 {
		t.Errorf("no server: exit %d", code)
	}
}

func TestServerArgs(t *testing.T) {
	for cmdline, want := range map[string][]string{
		"buggregator\x00":                      {},
		"buggregator\x00-http-addr\x00:80\x00": {"-http-addr", ":80"},
		"/sbin/docker-init\x00--\x00/usr/local/bin/buggregator\x00-db\x00a.db\x00": {"-db", "a.db"},
		"/pause\x00": nil,
		"":           nil,
	} {
		if got := serverArgs(cmdline); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", cmdline, got, want)
		}
	}
}

func TestLocalAddr(t *testing.T) {
	for addr, want := range map[string]string{
		":8000":         "127.0.0.1:8000",
		"0.0.0.0:80":    "127.0.0.1:80",
		"[::]:80":       "127.0.0.1:80",
		"10.0.0.5:8000": "10.0.0.5:8000",
		"localhost:1":   "localhost:1",
	} {
		if got := localAddr(addr); got != want {
			t.Errorf("%s: %s, want %s", addr, got, want)
		}
	}
}
